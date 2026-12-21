package app

import (
	"os"
	"strings"
	"testing"
	"time"

	"linux-file-look/internal/config"
)

func TestDefaultConnectionPersistsClearsAndIsClearedOnDelete(t *testing.T) {
	raw := `{
  "schema_version": 1,
  "last_connection_id": "b",
  "connections": [
    {"id":"a","name":"Alpha","host":"a.example","port":22,"username":"alice","auth_method":"password","remember_secret":true},
    {"id":"b","name":"Beta","host":"b.example","port":22,"username":"bob","auth_method":"password","remember_secret":true}
  ]
}`
	env := newTestEnvWithRawConfig(t, nil, raw)
	a := env.app
	if a.DefaultConnectionID.Peek() != "" {
		t.Fatalf("DefaultConnectionID = %q, want empty", a.DefaultConnectionID.Peek())
	}
	if err := a.SetDefaultConnection("missing"); err == nil || !strings.Contains(err.Error(), "不存在") {
		t.Fatalf("SetDefaultConnection(missing) err = %v", err)
	}
	if a.DefaultConnectionID.Peek() != "" {
		t.Fatal("invalid default changed signal")
	}
	if err := a.SetDefaultConnection("a"); err != nil {
		t.Fatalf("SetDefaultConnection(a): %v", err)
	}
	if a.DefaultConnectionID.Peek() != "a" {
		t.Fatalf("DefaultConnectionID = %q, want a", a.DefaultConnectionID.Peek())
	}
	if a.LastConnectionID.Peek() != "b" {
		t.Fatalf("setting default changed last connection to %q", a.LastConnectionID.Peek())
	}
	disk := env.savedConfig()
	if disk.DefaultConnectionID != "a" || disk.LastConnectionID != "b" {
		t.Fatalf("saved default/last = %q/%q, want a/b", disk.DefaultConnectionID, disk.LastConnectionID)
	}
	if p, ok := a.DefaultConnection(); !ok || p.ID != "a" {
		t.Fatalf("DefaultConnection = (%+v,%v), want a", p, ok)
	}
	if err := a.SetDefaultConnection(""); err != nil {
		t.Fatalf("clear default: %v", err)
	}
	if a.DefaultConnectionID.Peek() != "" || env.savedConfig().DefaultConnectionID != "" {
		t.Fatal("default connection was not cleared")
	}
	if err := a.SetDefaultConnection("a"); err != nil {
		t.Fatalf("set default again: %v", err)
	}
	if err := a.DeleteConnection("a"); err != nil {
		t.Fatalf("DeleteConnection(a): %v", err)
	}
	if a.DefaultConnectionID.Peek() != "" {
		t.Fatalf("deleting default left signal %q", a.DefaultConnectionID.Peek())
	}
	if disk := env.savedConfig(); disk.DefaultConnectionID != "" || len(disk.Connections) != 1 || disk.Connections[0].ID != "b" {
		t.Fatalf("disk after deleting default = %+v", disk)
	}
	if env.connector.callCount() != 0 {
		t.Fatalf("changing default dialed %d times", env.connector.callCount())
	}
}

func TestNewClearsDanglingDefaultConnection(t *testing.T) {
	raw := `{"schema_version":1,"default_connection_id":"ghost","connections":[{"id":"real","name":"Real","host":"r.example","port":22,"username":"u","auth_method":"password","remember_secret":true}]}`
	env := newTestEnvWithRawConfig(t, nil, raw)
	if got := env.app.DefaultConnectionID.Peek(); got != "" {
		t.Fatalf("DefaultConnectionID = %q, want dangling id cleared", got)
	}
	if _, ok := env.app.DefaultConnection(); ok {
		t.Fatal("DefaultConnection returned dangling id")
	}
	if env.connector.callCount() != 0 {
		t.Fatalf("New dialed %d times", env.connector.callCount())
	}
}

func TestAutoConnectDefaultUsesSavedSecretAndEntersStartPath(t *testing.T) {
	fsys := newFakeFS("/home/tester")
	now := time.Date(2026, 12, 21, 9, 0, 0, 0, time.UTC)
	fsys.setDir("/var/log", fileEntry("/var/log/app.log", []byte("log"), now))
	raw := `{
  "schema_version": 1,
  "last_connection_id": "",
  "default_connection_id": "office",
  "connections": [
    {"id":"office","name":"Office","host":"office.example","port":2222,"username":"alice","auth_method":"password","start_path":"/var/log","remember_secret":true}
  ]
}`
	env := newTestEnvWithRawConfig(t, fsys, raw)
	env.secrets.put("conn/office/password", "saved-secret")
	a := env.app
	if a.Phase.Peek() != PhaseDisconnected || env.connector.callCount() != 0 {
		t.Fatal("New connected before AutoConnectDefault was invoked")
	}
	if err := a.AutoConnectDefault(); err != nil {
		t.Fatalf("AutoConnectDefault: %v", err)
	}
	if a.Phase.Peek() != PhaseConnecting {
		t.Fatalf("Phase = %v, want connecting", a.Phase.Peek())
	}
	env.waitConnected("auto-connected default and listed start directory")
	if got := a.CurrentPath.Peek(); got != "/var/log" {
		t.Fatalf("CurrentPath = %q, want /var/log", got)
	}
	if a.ActiveProfile.Peek() == nil || a.ActiveProfile.Peek().ID != "office" {
		t.Fatalf("ActiveProfile = %+v", a.ActiveProfile.Peek())
	}
	if env.connector.callCount() != 1 {
		t.Fatalf("connector calls = %d, want 1", env.connector.callCount())
	}
	call := env.connector.call(0)
	if call.cfg.Password != "saved-secret" || call.cfg.Host != "office.example" || call.cfg.Port != 2222 || call.cfg.Username != "alice" {
		t.Fatalf("auto-connect config = %+v", call.cfg)
	}
	if strings.Contains(env.configRaw(), "saved-secret") || strings.Contains(env.logs.String(), "saved-secret") {
		t.Fatal("auto-connect leaked saved password")
	}
	// A second call in the same process is a no-op, even after a disconnect.
	a.Disconnect()
	if err := a.AutoConnectDefault(); err != nil {
		t.Fatalf("second AutoConnectDefault: %v", err)
	}
	if env.connector.callCount() != 1 || a.Phase.Peek() != PhaseDisconnected {
		t.Fatalf("second auto-connect dialed=%d phase=%v", env.connector.callCount(), a.Phase.Peek())
	}
}

func TestAutoConnectDefaultMissingSavedPasswordShowsBanner(t *testing.T) {
	raw := `{
  "schema_version": 1,
  "default_connection_id": "office",
  "connections": [
    {"id":"office","name":"Office","host":"office.example","port":22,"username":"alice","auth_method":"password","remember_secret":true}
  ]
}`
	env := newTestEnvWithRawConfig(t, nil, raw)
	a := env.app
	err := a.AutoConnectDefault()
	if err == nil || !strings.Contains(err.Error(), "密码") {
		t.Fatalf("AutoConnectDefault err = %v, want missing-password error", err)
	}
	if env.connector.callCount() != 0 || a.Phase.Peek() != PhaseDisconnected {
		t.Fatalf("missing password still dialed: calls=%d phase=%v", env.connector.callCount(), a.Phase.Peek())
	}
	b := a.Banner.Peek()
	if b == nil || b.Kind != BannerError || b.Action != ActionNone || !strings.Contains(b.Message, "无法自动连接“Office”") || !strings.Contains(b.Message, "记住密码") {
		t.Fatalf("auto-connect banner = %+v", b)
	}
	if strings.Contains(env.logs.String(), "secret-value") {
		t.Fatal("auto-connect log leaked a secret")
	}
	// The failed automatic attempt is not retried in a loop.
	if err := a.AutoConnectDefault(); err != nil {
		t.Fatalf("second AutoConnectDefault: %v", err)
	}
	if env.connector.callCount() != 0 {
		t.Fatalf("second call dialed %d times", env.connector.callCount())
	}
}

func TestAutoConnectDefaultNotConfiguredIsNoop(t *testing.T) {
	env := newTestEnv(t, nil)
	if err := env.app.AutoConnectDefault(); err != nil {
		t.Fatalf("AutoConnectDefault without default: %v", err)
	}
	if env.connector.callCount() != 0 || env.app.Phase.Peek() != PhaseDisconnected {
		t.Fatalf("no-default auto-connect dialed=%d phase=%v", env.connector.callCount(), env.app.Phase.Peek())
	}
}

func TestDefaultConnectionConfigRoundTrip(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/config.json"
	cfg := config.Default()
	cfg.DefaultConnectionID = "saved-1"
	cfg.Connections = []config.Connection{{
		ID: "saved-1", Name: "Saved", Host: "s.example", Port: 22, Username: "u",
		AuthMethod: config.AuthPassword, RememberSecret: true,
	}}
	if err := config.Save(path, cfg); err != nil {
		t.Fatalf("Save: %v", err)
	}
	got, warning, err := config.Load(path)
	if err != nil || warning != "" {
		t.Fatalf("Load: warning=%q err=%v", warning, err)
	}
	if got.DefaultConnectionID != "saved-1" {
		t.Fatalf("DefaultConnectionID = %q, want saved-1", got.DefaultConnectionID)
	}
	// The preference is omitted when empty, keeping legacy files unchanged.
	empty := config.Default()
	if raw := mustMarshalConfig(t, empty); strings.Contains(raw, "default_connection_id") {
		t.Fatalf("empty default connection serialized: %s", raw)
	}
}

func mustMarshalConfig(t *testing.T, cfg config.Config) string {
	t.Helper()
	dir := t.TempDir()
	path := dir + "/config.json"
	if err := config.Save(path, cfg); err != nil {
		t.Fatalf("Save: %v", err)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read config: %v", err)
	}
	return string(data)
}
