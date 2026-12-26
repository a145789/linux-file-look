package app

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"linux-file-look/internal/config"
	"linux-file-look/internal/remote"
	"linux-file-look/internal/remote/sftpfs"
)

func TestNewDefaultsWithoutStartingConnection(t *testing.T) {
	env := newTestEnv(t, nil)
	a := env.app

	if got := a.Profiles.Peek(); got == nil || len(got) != 0 {
		t.Fatalf("Profiles = %#v, want non-nil empty slice", got)
	}
	if a.LastConnectionID.Peek() != "" {
		t.Fatalf("LastConnectionID = %q, want empty", a.LastConnectionID.Peek())
	}
	if a.Phase.Peek() != PhaseDisconnected {
		t.Fatalf("Phase = %v, want disconnected", a.Phase.Peek())
	}
	if a.ActiveProfile.Peek() != nil {
		t.Fatalf("ActiveProfile = %#v, want nil", a.ActiveProfile.Peek())
	}
	if a.HomePath.Peek() != "" || a.CurrentPath.Peek() != "" {
		t.Fatalf("paths = (%q,%q), want both empty", a.HomePath.Peek(), a.CurrentPath.Peek())
	}
	if got := a.Entries.Peek(); got == nil || len(got) != 0 {
		t.Fatalf("Entries = %#v, want non-nil empty slice", got)
	}
	if a.NavPhase.Peek() != NavIdle || a.NavError.Peek() != "" {
		t.Fatalf("nav = (%v,%q), want idle and no error", a.NavPhase.Peek(), a.NavError.Peek())
	}
	if a.ShowHidden.Peek() {
		t.Fatal("ShowHidden default should be false")
	}
	layout := a.TableLayout.Peek()
	if layout.Widths == nil || len(layout.Widths) != 0 || len(layout.Order) != 0 {
		t.Fatalf("TableLayout default = %#v, want empty layout with non-nil widths", layout)
	}
	if a.Selected.PeekLen() != 0 {
		t.Fatalf("Selected len = %d, want 0", a.Selected.PeekLen())
	}
	if got := a.Viewers(); len(got) != 0 {
		t.Fatalf("initial viewers = %v, want none", got)
	}
	main := a.BrowserWindows()[0]
	if main == nil || len(a.BrowserWindows()) != 1 || a.BrowserWindows()[0] != main {
		t.Fatalf("initial windows = %v, main=%v, want just the main window", a.BrowserWindows(), main)
	}
	if tabs := main.Tabs.Peek(); len(tabs) != 1 || tabs[0] == nil || main.Active.Peek() != 0 || main.ActiveTabPeek() != tabs[0] {
		t.Fatalf("initial main tabs=%v active=%d, want one active tab", tabs, main.Active.Peek())
	}
	if a.legacyTab != main.Tabs.Peek()[0] || a.CurrentPath != a.legacyTab.CurrentPath || a.Entries != a.legacyTab.Entries {
		t.Fatal("legacy compatibility signals are not bound to the initial tab")
	}
	if a.Download.Peek() != nil || a.Banner.Peek() != nil || a.Notice.Peek() != nil || a.PendingHostKey.Peek() != nil {
		t.Fatalf("initial transient state not empty: download=%#v banner=%#v notice=%#v hostkey=%#v", a.Download.Peek(), a.Banner.Peek(), a.Notice.Peek(), a.PendingHostKey.Peek())
	}
	if a.CanBack.Peek() || a.CanForward.Peek() || a.RetryAvailable.Peek() || a.Dropped.Peek() {
		t.Fatalf("initial booleans not false: back=%v forward=%v retry=%v dropped=%v", a.CanBack.Peek(), a.CanForward.Peek(), a.RetryAvailable.Peek(), a.Dropped.Peek())
	}
	if _, ok := a.InitialConnection(); ok {
		t.Fatal("InitialConnection reported a profile for an empty config")
	}
	if saved := a.HasSavedSecret(config.Connection{ID: "x", RememberSecret: true}); saved.Password || saved.Passphrase {
		t.Fatalf("HasSavedSecret = %+v, want none", saved)
	}
	if env.connector.callCount() != 0 {
		t.Fatalf("connector called %d times during New, want 0", env.connector.callCount())
	}
	if _, err := os.Stat(env.cfgPath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("New should not create a config file; stat err=%v", err)
	}
}

func TestNewLoadsSavedConfigButDoesNotAutoConnect(t *testing.T) {
	raw := `{
  "schema_version": 1,
  "last_connection_id": "two",
  "show_hidden": true,
  "table_columns": {"order":["name","size"],"widths":{"name":120}},
  "connections": [
    {"id":"one","name":"First","host":"a.example","port":22,"username":"u1","auth_method":"password","remember_secret":false},
    {"id":"two","name":"Second","host":"b.example","port":2200,"username":"u2","auth_method":"key","key_path":"/home/u2/.ssh/id_ed25519","start_path":"logs","remember_secret":true}
  ]
}`
	env := newTestEnvWithRawConfig(t, nil, raw)
	a := env.app

	profiles := a.Profiles.Peek()
	if len(profiles) != 2 || profiles[0].ID != "one" || profiles[1].ID != "two" {
		t.Fatalf("Profiles = %#v, want the two saved profiles", profiles)
	}
	if a.LastConnectionID.Peek() != "two" {
		t.Fatalf("LastConnectionID = %q, want two", a.LastConnectionID.Peek())
	}
	initial, ok := a.InitialConnection()
	if !ok || initial.ID != "two" || initial.Name != "Second" || initial.Port != 2200 {
		t.Fatalf("InitialConnection = (%+v,%v), want saved profile two", initial, ok)
	}
	if c, ok := a.ConnectionByID("one"); !ok || c.Username != "u1" {
		t.Fatalf("ConnectionByID(one) = (%+v,%v)", c, ok)
	}
	if _, ok := a.ConnectionByID("missing"); ok {
		t.Fatal("ConnectionByID(missing) unexpectedly found a profile")
	}
	if !a.ShowHidden.Peek() {
		t.Fatal("ShowHidden preference = false, want persisted true")
	}
	layout := a.TableLayout.Peek()
	if len(layout.Order) != 2 || layout.Order[0] != "name" || layout.Order[1] != "size" || layout.Widths["name"] != 120 {
		t.Fatalf("TableLayout = %#v, want persisted order and widths", layout)
	}
	if a.Phase.Peek() != PhaseDisconnected || a.ActiveProfile.Peek() != nil {
		t.Fatalf("startup phase = %v active=%#v, want disconnected/nil", a.Phase.Peek(), a.ActiveProfile.Peek())
	}
	if env.connector.callCount() != 0 {
		t.Fatalf("connector called %d times at startup, want 0", env.connector.callCount())
	}
}

func TestNewClearsDanglingLastConnectionWhenNoProfilesExist(t *testing.T) {
	for _, raw := range []string{
		`{"schema_version":1,"last_connection_id":"ghost","connections":[]}`,
		`{"schema_version":1,"last_connection_id":"ghost","connections":[{"id":"real","name":"Real","host":"real.example","port":22,"username":"u","auth_method":"password"}]}`,
	} {
		env := newTestEnvWithRawConfig(t, nil, raw)
		if got := env.app.LastConnectionID.Peek(); got != "" {
			t.Fatalf("LastConnectionID = %q, want dangling id cleared (config %s)", got, raw)
		}
		if _, ok := env.app.InitialConnection(); ok {
			t.Fatal("InitialConnection found the dangling id")
		}
	}
}

func TestNewCorruptConfigWarnsAndUsesDefaults(t *testing.T) {
	env := newTestEnvWithRawConfig(t, nil, `{"connections": [ this is not json`)
	a := env.app
	if a.Phase.Peek() != PhaseDisconnected {
		t.Fatalf("Phase = %v, want disconnected", a.Phase.Peek())
	}
	if got := a.Profiles.Peek(); len(got) != 0 {
		t.Fatalf("Profiles = %#v, want empty defaults", got)
	}
	if a.ShowHidden.Peek() {
		t.Fatal("default preferences not restored after corrupt config: ShowHidden=true")
	}
	n := a.Notice.Peek()
	if n == nil || n.Kind != NoticeWarning || n.Title != config.MsgConfigUnreadable || n.Description != "" || n.Seq == 0 {
		t.Fatalf("Notice = %#v, want warning %q", n, config.MsgConfigUnreadable)
	}
	if b := a.Banner.Peek(); b != nil {
		t.Fatalf("corrupt config warning must not use the top banner: %#v", b)
	}
	backups, err := filepath.Glob(env.cfgPath + ".corrupt-*")
	if err != nil || len(backups) != 1 {
		t.Fatalf("corrupt config backups = %v (err=%v), want exactly one", backups, err)
	}
	if env.connector.callCount() != 0 {
		t.Fatalf("connector called %d times, want 0", env.connector.callCount())
	}
}

func TestNewValidatesRequiredOptions(t *testing.T) {
	secrets := newFakeSecrets()
	connector := &fakeConnector{}
	cases := []struct {
		name string
		opts Options
		want string
	}{
		{"missing secrets", Options{Connector: connector, ConfigPath: "x.json"}, "secret store"},
		{"missing connector", Options{Secrets: secrets, ConfigPath: "x.json"}, "connector"},
		{"missing config path", Options{Secrets: secrets, Connector: connector}, "config path"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			a, err := New(tc.opts)
			if err == nil || a != nil {
				t.Fatalf("New = (%v,%v), want nil app and error", a, err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q does not mention %q", err, tc.want)
			}
		})
	}
}

func TestSubmitConnectionPasswordPersistsProfileAndCredentials(t *testing.T) {
	fsys := newFakeFS("/home/tester")
	mod := time.Date(2026, 6, 1, 10, 0, 0, 0, time.UTC)
	fsys.setFile("/var/log/messages.txt", []byte("log entry"))
	fsys.setDir("/var/log", fileEntry("/var/log/messages.txt", []byte("log entry"), mod))
	env := newTestEnv(t, fsys)
	a := env.app

	in := ConnectionInput{
		Name:           "   ",
		Host:           "  sftp.example.test  ",
		Port:           2222,
		Username:       " alice ",
		AuthMethod:     " PASSWORD ",
		Password:       "s3cr3t-password!",
		StartPath:      "  /var/log  ",
		RememberSecret: true,
	}
	if warning, err := a.SubmitConnection(in); warning != "" || err != nil {
		t.Fatalf("SubmitConnection warning=%q err=%v", warning, err)
	}
	profiles := a.Profiles.Peek()
	if len(profiles) != 1 {
		t.Fatalf("Profiles len=%d, want 1", len(profiles))
	}
	profile := profiles[0]
	if profile.ID == "" || len(profile.ID) != 16 {
		t.Fatalf("generated profile ID = %q, want 16 hex characters", profile.ID)
	}
	if profile.Name != "alice@sftp.example.test" || profile.Host != "sftp.example.test" || profile.Port != 2222 || profile.Username != "alice" || profile.AuthMethod != config.AuthPassword || profile.StartPath != "/var/log" || !profile.RememberSecret {
		t.Fatalf("saved profile = %+v", profile)
	}
	if a.LastConnectionID.Peek() != profile.ID {
		t.Fatalf("LastConnectionID = %q, want %q", a.LastConnectionID.Peek(), profile.ID)
	}
	if a.Phase.Peek() != PhaseConnecting {
		t.Fatalf("Phase immediately after submit = %v, want connecting", a.Phase.Peek())
	}
	if a.ActiveProfile.Peek() == nil || a.ActiveProfile.Peek().ID != profile.ID {
		t.Fatalf("ActiveProfile = %#v, want profile %s", a.ActiveProfile.Peek(), profile.ID)
	}

	pwKey, ppKey := config.SecretKeys(profile.ID)
	if got, ok := env.secrets.value(pwKey); !ok || got != "s3cr3t-password!" {
		t.Fatalf("saved password = (%q,%v), want exact secret", got, ok)
	}
	if _, ok := env.secrets.value(ppKey); ok {
		t.Fatal("password auth unexpectedly saved a key passphrase")
	}
	saved := a.HasSavedSecret(profile)
	if !saved.Password || saved.Passphrase {
		t.Fatalf("HasSavedSecret = %+v, want password only", saved)
	}

	raw := env.configRaw()
	if strings.Contains(raw, "s3cr3t-password!") || strings.Contains(raw, `"password":`) || strings.Contains(raw, `"key_passphrase"`) {
		t.Fatalf("config file leaks secret fields: %s", raw)
	}
	onDisk := env.savedConfig()
	if len(onDisk.Connections) != 1 || onDisk.Connections[0] != profile || onDisk.LastConnectionID != profile.ID {
		t.Fatalf("persisted config = %+v, want profile %+v", onDisk, profile)
	}

	env.pumpUntil("connector called", func() bool { return env.connector.callCount() == 1 })
	call := env.connector.call(0)
	if _, hasDeadline := call.ctx.Deadline(); hasDeadline {
		t.Fatal("connector context has an overall deadline; host-key confirmation may take longer than dialTimeout")
	}
	cfg := call.cfg
	if cfg.Host != "sftp.example.test" || cfg.Port != 2222 || cfg.Username != "alice" || cfg.AuthMethod != config.AuthPassword {
		t.Fatalf("connector config = %+v", cfg)
	}
	if cfg.Password != "s3cr3t-password!" || cfg.KeyPassphrase != "" || cfg.KeyPath != "" {
		t.Fatalf("connector secrets/auth fields not mapped correctly: %+v", cfg)
	}
	if cfg.KnownHostsPath != env.knownHostsPath {
		t.Fatalf("KnownHostsPath = %q, want %q", cfg.KnownHostsPath, env.knownHostsPath)
	}
	if cfg.Timeout != 15*time.Second {
		t.Fatalf("Timeout = %v, want default 15s", cfg.Timeout)
	}

	env.waitConnected("password connection")
	if a.Phase.Peek() != PhaseConnected || a.HomePath.Peek() != "/home/tester" || a.CurrentPath.Peek() != "/var/log" {
		t.Fatalf("connected state phase=%v home=%q current=%q", a.Phase.Peek(), a.HomePath.Peek(), a.CurrentPath.Peek())
	}
	if got := a.Entries.Peek(); len(got) != 1 || got[0].Name != "messages.txt" {
		t.Fatalf("initial entries = %#v, want messages.txt", got)
	}
	if env.closer.count() != 0 {
		t.Fatalf("session closed %d times while connected", env.closer.count())
	}
	select {
	case <-call.ctx.Done():
		t.Fatal("connector context was canceled while the session is still active")
	default:
	}
	if strings.Contains(env.logs.String(), "s3cr3t-password!") {
		t.Fatalf("logs contain password: %s", env.logs.String())
	}
}

func TestSubmitConnectionKeyAuthMapsPassphraseAndNormalizesPaths(t *testing.T) {
	fsys := newFakeFS("/home/tester")
	fsys.setReal("/home/tester/logs", "/srv/./data/../logs/")
	fsys.setDir("/srv/logs", fileEntry("/srv/logs/app.log", []byte("x"), time.Time{}))
	fsys.setFile("/srv/logs/app.log", []byte("x"))
	env := newTestEnv(t, fsys)
	a := env.app

	keyPath := filepath.Join(t.TempDir(), "id_ed25519")
	keyContents := "-----BEGIN PRIVATE KEY-----\nPRIVATE-KEY-MATERIAL-MUST-NOT-LEAK\n-----END PRIVATE KEY-----\n"
	if err := os.WriteFile(keyPath, []byte(keyContents), 0o600); err != nil {
		t.Fatalf("write key fixture: %v", err)
	}
	pwKey, ppKey := config.SecretKeys("key-conn")
	env.secrets.put(pwKey, "stale-password-from-old-profile")

	in := ConnectionInput{
		ID:             "key-conn",
		Name:           "Key server",
		Host:           "keys.example.test",
		Port:           22,
		Username:       "bob",
		AuthMethod:     " KEY ",
		Password:       "must-not-be-used",
		KeyPath:        "  " + keyPath + "  ",
		KeyPassphrase:  "private-phrase-42",
		StartPath:      "logs",
		RememberSecret: true,
	}
	env.submitOK(in)
	env.pumpUntil("connector called", func() bool { return env.connector.callCount() == 1 })
	cfg := env.connector.call(0).cfg
	if cfg.AuthMethod != config.AuthKey || cfg.KeyPath != keyPath || cfg.KeyPassphrase != "private-phrase-42" || cfg.Password != "" {
		t.Fatalf("connector key config = %+v", cfg)
	}
	if cfg.KnownHostsPath != env.knownHostsPath || cfg.Timeout != 15*time.Second {
		t.Fatalf("connector paths/timeout = known_hosts:%q timeout:%v", cfg.KnownHostsPath, cfg.Timeout)
	}

	profile := a.Profiles.Peek()[0]
	if profile.ID != "key-conn" || profile.KeyPath != keyPath || profile.AuthMethod != config.AuthKey || profile.StartPath != "logs" || !profile.RememberSecret {
		t.Fatalf("key profile = %+v", profile)
	}
	if got, ok := env.secrets.value(ppKey); !ok || got != "private-phrase-42" {
		t.Fatalf("saved passphrase = (%q,%v)", got, ok)
	}
	if _, ok := env.secrets.value(pwKey); ok {
		t.Fatal("key auth left stale password credential behind")
	}
	if saved := a.HasSavedSecret(profile); saved.Password || !saved.Passphrase {
		t.Fatalf("HasSavedSecret = %+v, want passphrase only", saved)
	}
	raw := env.configRaw()
	if strings.Contains(raw, "private-phrase-42") || strings.Contains(raw, "PRIVATE-KEY-MATERIAL") || strings.Contains(raw, "must-not-be-used") {
		t.Fatalf("config leaks key or passphrase: %s", raw)
	}

	env.waitConnected("key connection")
	if a.HomePath.Peek() != "/home/tester" || a.CurrentPath.Peek() != "/srv/logs" {
		t.Fatalf("normalized paths home=%q current=%q, want /home/tester and /srv/logs", a.HomePath.Peek(), a.CurrentPath.Peek())
	}
	if got := a.Entries.Peek(); len(got) != 1 || got[0].Name != "app.log" {
		t.Fatalf("entries in resolved start directory = %#v", got)
	}
	logs := env.logs.String()
	if strings.Contains(logs, "private-phrase-42") || strings.Contains(logs, "PRIVATE-KEY-MATERIAL") || strings.Contains(logs, "must-not-be-used") {
		t.Fatalf("logs contain key material or passphrase: %s", logs)
	}
}

func TestSubmitConnectionPasswordReuseReplaceEditAndForget(t *testing.T) {
	fsys := newFakeFS("/home/tester")
	fsys.setDir("/home/tester", fileEntry("/home/tester/file.txt", []byte("x"), time.Time{}))
	fsys.setFile("/home/tester/file.txt", []byte("x"))
	env := newTestEnv(t, fsys)
	a := env.app
	pwKey, ppKey := config.SecretKeys("p-conn")

	first := defaultTestInput()
	first.ID = "p-conn"
	first.Name = "Original"
	first.Password = "first-secret"
	first.RememberSecret = true
	env.submitOK(first)
	env.waitConnected("first password connection")
	if got, ok := env.secrets.value(pwKey); !ok || got != "first-secret" {
		t.Fatalf("first saved password = (%q,%v)", got, ok)
	}
	a.Disconnect()

	// Blank password on an existing remembered profile reuses the saved value.
	setsBefore := env.secrets.opCount("set", pwKey)
	getsBefore := env.secrets.opCount("get", pwKey)
	reuse := defaultTestInput()
	reuse.ID = "p-conn"
	reuse.Name = "Original"
	reuse.Password = ""
	reuse.RememberSecret = true
	env.submitOK(reuse)
	env.waitConnected("reused password connection")
	if env.connector.callCount() != 2 {
		t.Fatalf("connector call count = %d, want 2", env.connector.callCount())
	}
	if got := env.connector.call(1).cfg.Password; got != "first-secret" {
		t.Fatalf("reused connector password = %q, want first-secret", got)
	}
	if got := env.secrets.opCount("set", pwKey); got != setsBefore {
		t.Fatalf("blank reuse performed %d new Set calls, want none", got-setsBefore)
	}
	if got := env.secrets.opCount("get", pwKey); got != getsBefore+1 {
		t.Fatalf("blank reuse Get count delta = %d, want 1", got-getsBefore)
	}
	if got, ok := env.secrets.value(pwKey); !ok || got != "first-secret" {
		t.Fatalf("password after reuse = (%q,%v), want unchanged", got, ok)
	}
	a.Disconnect()

	// Entering a new value replaces the credential and editing the same ID
	// updates the profile in place.
	replace := reuse
	replace.Name = "Renamed"
	replace.Host = "sftp2.example.test"
	replace.Port = 2200
	replace.Password = "second-secret"
	env.submitOK(replace)
	env.waitConnected("replaced password connection")
	if env.connector.callCount() != 3 {
		t.Fatalf("connector call count = %d, want 3", env.connector.callCount())
	}
	cfg := env.connector.call(2).cfg
	if cfg.Password != "second-secret" || cfg.Host != "sftp2.example.test" || cfg.Port != 2200 {
		t.Fatalf("replacement connector config = %+v", cfg)
	}
	if got, ok := env.secrets.value(pwKey); !ok || got != "second-secret" {
		t.Fatalf("replaced password = (%q,%v), want second-secret", got, ok)
	}
	profiles := a.Profiles.Peek()
	if len(profiles) != 1 || profiles[0].ID != "p-conn" || profiles[0].Name != "Renamed" || profiles[0].Port != 2200 || profiles[0].Host != "sftp2.example.test" {
		t.Fatalf("edited profiles = %+v, want one updated profile", profiles)
	}
	onDisk := env.savedConfig()
	if len(onDisk.Connections) != 1 || onDisk.Connections[0].Name != "Renamed" || onDisk.LastConnectionID != "p-conn" {
		t.Fatalf("edited persisted config = %+v", onDisk)
	}
	a.Disconnect()

	// Unchecking remember removes both old credential slots, while the current
	// attempt still uses the newly entered password.
	env.secrets.put(ppKey, "stale-passphrase")
	forget := replace
	forget.Password = "ephemeral-secret"
	forget.RememberSecret = false
	env.submitOK(forget)
	env.waitConnected("forgotten password connection")
	if env.connector.callCount() != 4 {
		t.Fatalf("connector call count = %d, want 4", env.connector.callCount())
	}
	if got := env.connector.call(3).cfg.Password; got != "ephemeral-secret" {
		t.Fatalf("ephemeral connector password = %q", got)
	}
	if _, ok := env.secrets.value(pwKey); ok {
		t.Fatal("password credential still present after remember was unchecked")
	}
	if _, ok := env.secrets.value(ppKey); ok {
		t.Fatal("passphrase credential still present after remember was unchecked")
	}
	profile := a.Profiles.Peek()[0]
	if profile.RememberSecret {
		t.Fatal("profile still says RememberSecret=true")
	}
	a.Disconnect()

	// Once forgotten, a blank password cannot be reused.
	blankAgain := forget
	blankAgain.Password = ""
	blankAgain.RememberSecret = true
	warning, err := a.SubmitConnection(blankAgain)
	if err == nil || warning != "" {
		t.Fatalf("blank password after forget = (warning %q, err %v), want error", warning, err)
	}
	if !strings.Contains(err.Error(), "请输入密码") {
		t.Fatalf("unexpected error: %v", err)
	}
	if env.connector.callCount() != 4 {
		t.Fatalf("connector called after rejected blank password: count=%d", env.connector.callCount())
	}
	if got := len(a.Profiles.Peek()); got != 1 {
		t.Fatalf("Profiles len = %d after rejected edit, want 1", got)
	}
	if a.Profiles.Peek()[0].RememberSecret {
		t.Fatal("rejected submit unexpectedly re-enabled RememberSecret")
	}
}

func TestSubmitConnectionKeyPassphraseReuseReplaceAndForget(t *testing.T) {
	fsys := newFakeFS("/home/tester")
	fsys.setDir("/home/tester", fileEntry("/home/tester/file.txt", []byte("x"), time.Time{}))
	fsys.setFile("/home/tester/file.txt", []byte("x"))
	env := newTestEnv(t, fsys)
	a := env.app
	keyPath := filepath.Join(t.TempDir(), "id_test")
	if err := os.WriteFile(keyPath, []byte("dummy private key"), 0o600); err != nil {
		t.Fatalf("write key: %v", err)
	}
	pwKey, ppKey := config.SecretKeys("k-conn")

	first := defaultTestInput()
	first.ID = "k-conn"
	first.AuthMethod = config.AuthKey
	first.Password = "password-must-be-ignored"
	first.KeyPath = keyPath
	first.KeyPassphrase = "first-phrase"
	first.RememberSecret = true
	env.submitOK(first)
	env.waitConnected("first key connection")
	if got, ok := env.secrets.value(ppKey); !ok || got != "first-phrase" {
		t.Fatalf("first saved passphrase = (%q,%v)", got, ok)
	}
	if _, ok := env.secrets.value(pwKey); ok {
		t.Fatal("password slot was not cleared for key auth")
	}
	a.Disconnect()

	reuse := first
	reuse.KeyPassphrase = ""
	env.submitOK(reuse)
	env.waitConnected("reused passphrase connection")
	if env.connector.callCount() != 2 || env.connector.call(1).cfg.KeyPassphrase != "first-phrase" {
		t.Fatalf("reused passphrase connector call = %d config=%+v", env.connector.callCount(), env.connector.call(1).cfg)
	}
	if got := env.secrets.valueMust(t, ppKey); got != "first-phrase" {
		t.Fatalf("passphrase after reuse = %q", got)
	}
	a.Disconnect()

	replace := reuse
	replace.KeyPassphrase = "second-phrase"
	env.submitOK(replace)
	env.waitConnected("replaced passphrase connection")
	if env.connector.callCount() != 3 || env.connector.call(2).cfg.KeyPassphrase != "second-phrase" {
		t.Fatalf("replacement passphrase config = %+v", env.connector.call(2).cfg)
	}
	if got, ok := env.secrets.value(ppKey); !ok || got != "second-phrase" {
		t.Fatalf("replaced passphrase = (%q,%v)", got, ok)
	}
	a.Disconnect()

	env.secrets.put(pwKey, "stale-password")
	forget := replace
	forget.KeyPassphrase = "ephemeral-phrase"
	forget.RememberSecret = false
	env.submitOK(forget)
	env.waitConnected("forgotten passphrase connection")
	if env.connector.callCount() != 4 || env.connector.call(3).cfg.KeyPassphrase != "ephemeral-phrase" {
		t.Fatalf("ephemeral passphrase config call=%d cfg=%+v", env.connector.callCount(), env.connector.call(3).cfg)
	}
	if _, ok := env.secrets.value(pwKey); ok {
		t.Fatal("password slot still exists after key forget")
	}
	if _, ok := env.secrets.value(ppKey); ok {
		t.Fatal("passphrase slot still exists after key forget")
	}
	if a.Profiles.Peek()[0].RememberSecret {
		t.Fatal("key profile still remembers its secret")
	}
}

func TestSubmitConnectionKeyPathChangeDoesNotReuseOldPassphrase(t *testing.T) {
	fsys := newFakeFS("/home/tester")
	fsys.setDir("/home/tester", fileEntry("/home/tester/file.txt", []byte("x"), time.Time{}))
	fsys.setFile("/home/tester/file.txt", []byte("x"))
	env := newTestEnv(t, fsys)
	a := env.app
	dir := t.TempDir()
	oldKey := filepath.Join(dir, "id_old")
	newKey := filepath.Join(dir, "id_new")
	for _, path := range []string{oldKey, newKey} {
		if err := os.WriteFile(path, []byte("dummy private key"), 0o600); err != nil {
			t.Fatalf("write key %s: %v", path, err)
		}
	}
	_, ppKey := config.SecretKeys("key-switch")

	first := defaultTestInput()
	first.ID = "key-switch"
	first.AuthMethod = config.AuthKey
	first.KeyPath = oldKey
	first.KeyPassphrase = "old-key-phrase"
	first.RememberSecret = true
	env.submitOK(first)
	env.waitConnected("old key connection")
	a.Disconnect()

	// Switching to a different key file while leaving the passphrase blank
	// means the new key has no passphrase; the old key's saved secret must
	// neither reach the connector nor remain stored as this profile's secret.
	switched := first
	switched.KeyPath = newKey
	switched.KeyPassphrase = ""
	env.submitOK(switched)
	env.waitConnected("new key connection without passphrase")
	if env.connector.callCount() != 2 {
		t.Fatalf("connector calls = %d, want 2", env.connector.callCount())
	}
	call := env.connector.call(1)
	if call.cfg.KeyPath != newKey || call.cfg.KeyPassphrase != "" {
		t.Fatalf("switched key config = %+v, want new key and empty passphrase", call.cfg)
	}
	if value, ok := env.secrets.value(ppKey); ok {
		t.Fatalf("stale passphrase %q kept after switching key path", value)
	}
	a.Disconnect()

	// A passphrase entered for the new key is saved under the same profile.
	switched.KeyPassphrase = "new-key-phrase"
	env.submitOK(switched)
	env.waitConnected("new key connection with fresh passphrase")
	if got := env.connector.call(2).cfg.KeyPassphrase; got != "new-key-phrase" {
		t.Fatalf("fresh passphrase at connector = %q, want new-key-phrase", got)
	}
	if got := env.secrets.valueMust(t, ppKey); got != "new-key-phrase" {
		t.Fatalf("fresh stored passphrase = %q, want new-key-phrase", got)
	}
}

func (s *fakeSecrets) valueMust(t *testing.T, key string) string {
	t.Helper()
	value, ok := s.value(key)
	if !ok {
		t.Fatalf("secret %q not present", key)
	}
	return value
}

func TestSubmitConnectionSecretSetFailureWarnsAndStillConnects(t *testing.T) {
	env := newTestEnv(t, nil)
	a := env.app
	pwKey, _ := config.SecretKeys("fail-save")
	env.secrets.failSet(pwKey, errors.New("credential vault unavailable"))

	in := defaultTestInput()
	in.ID = "fail-save"
	in.Password = "memory-password"
	in.RememberSecret = true
	warning, err := a.SubmitConnection(in)
	if err != nil {
		t.Fatalf("SubmitConnection error = %v, want nil", err)
	}
	if warning != "凭据未保存，本次仍可使用" {
		t.Fatalf("warning = %q, want credential-not-saved warning", warning)
	}
	if n := a.Notice.Peek(); n == nil || n.Kind != NoticeWarning || n.Title != warning {
		t.Fatalf("Notice = %#v, want credential warning %q", n, warning)
	}
	if len(a.Profiles.Peek()) != 1 || a.LastConnectionID.Peek() != "fail-save" {
		t.Fatalf("profile was not saved despite secret failure: profiles=%+v last=%q", a.Profiles.Peek(), a.LastConnectionID.Peek())
	}
	if _, ok := env.secrets.value(pwKey); ok {
		t.Fatal("failed Set nonetheless stored a credential")
	}
	env.waitConnected("connection after secret save failure")
	if env.connector.callCount() != 1 || env.connector.call(0).cfg.Password != "memory-password" {
		t.Fatalf("connection did not use in-memory password: calls=%d cfg=%+v", env.connector.callCount(), env.connector.call(0).cfg)
	}
	if strings.Contains(env.configRaw(), "memory-password") || strings.Contains(env.logs.String(), "memory-password") {
		t.Fatal("in-memory password leaked into config or logs")
	}
}

func TestSubmitConnectionReuseReadFailureIsReported(t *testing.T) {
	env := newTestEnv(t, nil)
	a := env.app
	pwKey, _ := config.SecretKeys("get-fail")

	in := defaultTestInput()
	in.ID = "get-fail"
	in.Password = "saved-password"
	in.RememberSecret = true
	env.submitOK(in)
	env.waitConnected("initial connection")
	a.Disconnect()

	env.secrets.failGet(pwKey, errors.New("credential vault locked"))
	reuse := in
	reuse.Password = ""
	warning, err := a.SubmitConnection(reuse)
	if err == nil || warning != "" {
		t.Fatalf("reuse with failing Get = (warning %q, err %v), want error", warning, err)
	}
	if !strings.Contains(err.Error(), "无法读取已保存的密码") {
		t.Fatalf("unexpected error: %v", err)
	}
	if env.connector.callCount() != 1 {
		t.Fatalf("connector call count = %d, want unchanged 1", env.connector.callCount())
	}
	if a.Phase.Peek() != PhaseDisconnected {
		t.Fatalf("Phase = %v after failed reuse", a.Phase.Peek())
	}
	if got, ok := env.secrets.value(pwKey); !ok || got != "saved-password" {
		t.Fatalf("credential changed by failed read: (%q,%v)", got, ok)
	}

	env.secrets.failGet(pwKey, nil)
	env.submitOK(reuse)
	env.waitConnected("reuse after vault recovered")
	if env.connector.callCount() != 2 || env.connector.call(1).cfg.Password != "saved-password" {
		t.Fatalf("connection after recovery calls=%d cfg=%+v", env.connector.callCount(), env.connector.call(1).cfg)
	}
}

func TestSubmitConnectionValidationDoesNotPersistOrDial(t *testing.T) {
	env := newTestEnv(t, nil)
	a := env.app
	missingKey := filepath.Join(env.dir, "missing-key")
	keyDir := filepath.Join(env.dir, "key-dir")
	if err := os.Mkdir(keyDir, 0o700); err != nil {
		t.Fatalf("mkdir key dir: %v", err)
	}
	cases := []struct {
		name   string
		mutate func(*ConnectionInput)
		want   string
	}{
		{"blank host", func(in *ConnectionInput) { in.Host = " \t " }, "主机地址"},
		{"port zero", func(in *ConnectionInput) { in.Port = 0 }, "端口"},
		{"port negative", func(in *ConnectionInput) { in.Port = -1 }, "端口"},
		{"port too large", func(in *ConnectionInput) { in.Port = 65536 }, "端口"},
		{"blank username", func(in *ConnectionInput) { in.Username = "  " }, "用户名"},
		{"unknown auth method", func(in *ConnectionInput) { in.AuthMethod = "agent" }, "认证方式"},
		{"empty password", func(in *ConnectionInput) { in.Password = "" }, "密码"},
		{"key path empty", func(in *ConnectionInput) { in.AuthMethod = config.AuthKey; in.KeyPath = "  " }, "私钥"},
		{"key path missing", func(in *ConnectionInput) { in.AuthMethod = config.AuthKey; in.KeyPath = missingKey }, "私钥文件不存在"},
		{"key path directory", func(in *ConnectionInput) { in.AuthMethod = config.AuthKey; in.KeyPath = keyDir }, "普通文件"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := defaultTestInput()
			tc.mutate(&in)
			warning, err := a.SubmitConnection(in)
			if err == nil || warning != "" {
				t.Fatalf("SubmitConnection = (warning %q, err %v), want validation error", warning, err)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q does not contain %q", err, tc.want)
			}
			if len(a.Profiles.Peek()) != 0 || a.LastConnectionID.Peek() != "" {
				t.Fatalf("invalid input saved a profile: %+v", a.Profiles.Peek())
			}
			if a.Phase.Peek() != PhaseDisconnected {
				t.Fatalf("Phase = %v, want disconnected", a.Phase.Peek())
			}
			if env.connector.callCount() != 0 {
				t.Fatalf("connector called %d times for invalid input", env.connector.callCount())
			}
			if _, err := os.Stat(env.cfgPath); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("invalid input created config file; stat err=%v", err)
			}
			if ops := env.secrets.operations(); len(ops) != 0 {
				t.Fatalf("invalid input touched secrets: %+v", ops)
			}
		})
	}
}

func TestInvalidEditDoesNotOverwriteSavedProfileOrSecret(t *testing.T) {
	env := newTestEnv(t, nil)
	a := env.app
	pwKey, _ := config.SecretKeys("keep-me")
	in := defaultTestInput()
	in.ID = "keep-me"
	in.Password = "original-password"
	in.RememberSecret = true
	env.submitOK(in)
	env.waitConnected("initial connection")
	a.Disconnect()

	rawBefore := env.configRaw()
	callsBefore := env.connector.callCount()
	opsBefore := len(env.secrets.operations())

	bad := in
	bad.Host = "   "
	bad.Password = "new-password"
	bad.RememberSecret = false
	if warning, err := a.SubmitConnection(bad); err == nil || warning != "" {
		t.Fatalf("invalid edit = (warning %q, err %v), want error", warning, err)
	}
	if env.connector.callCount() != callsBefore {
		t.Fatal("invalid edit started a connection attempt")
	}
	if env.configRaw() != rawBefore {
		t.Fatal("invalid edit rewrote config file")
	}
	if len(env.secrets.operations()) != opsBefore {
		t.Fatal("invalid edit changed credentials")
	}
	profiles := a.Profiles.Peek()
	if len(profiles) != 1 || profiles[0].Host != in.Host || !profiles[0].RememberSecret {
		t.Fatalf("profile changed by invalid edit: %+v", profiles)
	}
	if got, ok := env.secrets.value(pwKey); !ok || got != "original-password" {
		t.Fatalf("password changed by invalid edit: (%q,%v)", got, ok)
	}
}

func TestDeleteConnectionRemovesProfileSecretsAndLastID(t *testing.T) {
	fsys := newFakeFS("/home/tester")
	fsys.setDir("/home/tester", fileEntry("/home/tester/a.txt", []byte("a"), time.Time{}))
	fsys.setFile("/home/tester/a.txt", []byte("a"))
	env := newTestEnv(t, fsys)
	a := env.app
	pwA, ppA := config.SecretKeys("conn-a")
	pwB, ppB := config.SecretKeys("conn-b")

	inA := defaultTestInput()
	inA.ID = "conn-a"
	inA.Password = "password-a"
	inA.RememberSecret = true
	env.submitOK(inA)
	env.waitConnected("connect A")
	env.secrets.put(ppA, "stale-pp-a")
	a.Disconnect()

	inB := defaultTestInput()
	inB.ID = "conn-b"
	inB.Name = "Server B"
	inB.Password = "password-b"
	inB.RememberSecret = true
	env.submitOK(inB)
	env.waitConnected("connect B")
	env.secrets.put(ppB, "stale-pp-b")
	if a.LastConnectionID.Peek() != "conn-b" {
		t.Fatalf("LastConnectionID = %q, want conn-b", a.LastConnectionID.Peek())
	}

	// Connected sessions cannot be deleted.
	if err := a.DeleteConnection("conn-b"); err == nil || !strings.Contains(err.Error(), "断开") {
		t.Fatalf("DeleteConnection while connected error = %v, want disconnect-required error", err)
	}
	if len(a.Profiles.Peek()) != 2 || env.connector.callCount() != 2 {
		t.Fatal("rejected delete changed profiles or reconnected")
	}
	a.Disconnect()

	// Deleting the non-last profile keeps the other profile and last id.
	if err := a.DeleteConnection("conn-a"); err != nil {
		t.Fatalf("DeleteConnection(conn-a): %v", err)
	}
	profiles := a.Profiles.Peek()
	if len(profiles) != 1 || profiles[0].ID != "conn-b" {
		t.Fatalf("profiles after deleting A = %+v", profiles)
	}
	if a.LastConnectionID.Peek() != "conn-b" {
		t.Fatalf("LastConnectionID after deleting non-last = %q, want conn-b", a.LastConnectionID.Peek())
	}
	if _, ok := env.secrets.value(pwA); ok {
		t.Fatal("A password remains after delete")
	}
	if _, ok := env.secrets.value(ppA); ok {
		t.Fatal("A passphrase remains after delete")
	}
	if got, ok := env.secrets.value(pwB); !ok || got != "password-b" {
		t.Fatalf("B password changed by deleting A: (%q,%v)", got, ok)
	}
	if got, ok := env.secrets.value(ppB); !ok || got != "stale-pp-b" {
		t.Fatalf("B passphrase changed by deleting A: (%q,%v)", got, ok)
	}
	disk := env.savedConfig()
	if len(disk.Connections) != 1 || disk.Connections[0].ID != "conn-b" || disk.LastConnectionID != "conn-b" {
		t.Fatalf("disk config after deleting A = %+v", disk)
	}

	if err := a.DeleteConnection("does-not-exist"); err == nil || !strings.Contains(err.Error(), "不存在") {
		t.Fatalf("DeleteConnection(missing) error = %v", err)
	}
	if len(a.Profiles.Peek()) != 1 {
		t.Fatal("deleting missing id changed profiles")
	}

	// Deleting the last profile clears last_connection_id and both credentials.
	if err := a.DeleteConnection("conn-b"); err != nil {
		t.Fatalf("DeleteConnection(conn-b): %v", err)
	}
	if profiles := a.Profiles.Peek(); profiles == nil || len(profiles) != 0 {
		t.Fatalf("profiles after deleting last = %#v, want non-nil empty", profiles)
	}
	if a.LastConnectionID.Peek() != "" {
		t.Fatalf("LastConnectionID = %q after deleting last profile", a.LastConnectionID.Peek())
	}
	if _, ok := env.secrets.value(pwB); ok {
		t.Fatal("B password remains after delete")
	}
	if _, ok := env.secrets.value(ppB); ok {
		t.Fatal("B passphrase remains after delete")
	}
	disk = env.savedConfig()
	if len(disk.Connections) != 0 || disk.LastConnectionID != "" {
		t.Fatalf("disk config after deleting all = %+v", disk)
	}
	if a.RetryAvailable.Peek() {
		t.Fatal("retry remained available after deleting profile")
	}
}

func TestDeleteConnectionRejectedWhileConnecting(t *testing.T) {
	env := newTestEnv(t, nil)
	a := env.app
	started := make(chan struct{})
	var once sync.Once
	env.connector.set(func(ctx context.Context, cfg sftpfs.Config, prompt sftpfs.HostKeyPrompt) (remote.FS, io.Closer, string, error) {
		closeChannelOnce(started, &once)
		<-ctx.Done()
		return nil, nil, "", ctx.Err()
	})
	in := defaultTestInput()
	in.ID = "busy-conn"
	in.Password = "busy-password"
	in.RememberSecret = true
	env.submitOK(in)
	waitClosed(t, started, "blocking connector")

	if err := a.DeleteConnection("busy-conn"); err == nil || !strings.Contains(err.Error(), "断开") {
		t.Fatalf("DeleteConnection while connecting error = %v, want disconnect-required error", err)
	}
	if len(a.Profiles.Peek()) != 1 || a.Phase.Peek() != PhaseConnecting {
		t.Fatalf("rejected delete changed state: profiles=%+v phase=%v", a.Profiles.Peek(), a.Phase.Peek())
	}
	if got, ok := env.secrets.value("conn/busy-conn/password"); !ok || got != "busy-password" {
		t.Fatalf("secret removed by rejected delete: (%q,%v)", got, ok)
	}

	postedBefore := env.sched.postedCount()
	a.Disconnect()
	if a.Phase.Peek() != PhaseDisconnected {
		t.Fatalf("Phase after canceling connect = %v", a.Phase.Peek())
	}
	a.background.Wait()
	env.pumpUntil("canceled connector postings drained", func() bool { return env.sched.pendingCount() == 0 })
	if got := env.sched.postedCount(); got != postedBefore {
		t.Fatalf("canceled connector posted %d late callbacks, want 0", got-postedBefore)
	}
	if err := a.DeleteConnection("busy-conn"); err != nil {
		t.Fatalf("DeleteConnection after disconnect: %v", err)
	}
	if len(a.Profiles.Peek()) != 0 {
		t.Fatalf("profile was not deleted: %+v", a.Profiles.Peek())
	}
	if _, ok := env.secrets.value("conn/busy-conn/password"); ok {
		t.Fatal("secret remains after delete")
	}
}

func TestHostKeyPromptTrustConnects(t *testing.T) {
	env := newTestEnv(t, nil)
	a := env.app
	trustedCh := make(chan bool, 1)
	env.connector.set(func(ctx context.Context, cfg sftpfs.Config, prompt sftpfs.HostKeyPrompt) (remote.FS, io.Closer, string, error) {
		trusted, err := prompt(ctx, sftpfs.HostKeyInfo{
			Host:        "sftp.example.test",
			Port:        2222,
			Algorithm:   "ssh-ed25519",
			Fingerprint: "SHA256:abcdef0123456789",
		})
		trustedCh <- trusted
		if err != nil {
			return nil, nil, "", err
		}
		if !trusted {
			return nil, nil, "", remote.Wrap(remote.KindHostKeyUnknown, "hostkey", errors.New("not trusted"))
		}
		return env.fsys, env.closer, "", nil
	})
	in := defaultTestInput()
	in.Port = 2222
	env.submitOK(in)
	env.pumpUntil("pending host-key prompt", func() bool { return a.PendingHostKey.Peek() != nil })
	req := a.PendingHostKey.Peek()
	if req.Host != "sftp.example.test" || req.Port != 2222 || req.HostPort != "sftp.example.test:2222" || req.Algorithm != "ssh-ed25519" || req.Fingerprint != "SHA256:abcdef0123456789" {
		t.Fatalf("HostKeyRequest = %+v", req)
	}
	if a.Phase.Peek() != PhaseConnecting {
		t.Fatalf("Phase while prompt pending = %v, want connecting", a.Phase.Peek())
	}
	select {
	case v := <-trustedCh:
		t.Fatalf("connector decision arrived before AnswerHostKey: %v", v)
	default:
	}

	a.AnswerHostKey(true)
	if v := waitValue(t, trustedCh, "trusted host-key decision"); !v {
		t.Fatal("connector received trusted=false after AnswerHostKey(true)")
	}
	if a.PendingHostKey.Peek() != nil {
		t.Fatal("PendingHostKey not cleared by AnswerHostKey")
	}
	env.waitConnected("connection after trusting host key")
	if a.Phase.Peek() != PhaseConnected || a.Banner.Peek() != nil || a.RetryAvailable.Peek() {
		t.Fatalf("state after trust: phase=%v banner=%#v retry=%v", a.Phase.Peek(), a.Banner.Peek(), a.RetryAvailable.Peek())
	}
	if env.connector.callCount() != 1 || env.closer.count() != 0 {
		t.Fatalf("connector calls=%d closer closes=%d", env.connector.callCount(), env.closer.count())
	}
}

func TestHostKeyPromptRejectCancelsWithoutRetryOrBanner(t *testing.T) {
	env := newTestEnv(t, nil)
	a := env.app
	trustedCh := make(chan bool, 1)
	env.connector.set(func(ctx context.Context, cfg sftpfs.Config, prompt sftpfs.HostKeyPrompt) (remote.FS, io.Closer, string, error) {
		trusted, err := prompt(ctx, sftpfs.HostKeyInfo{Host: "unknown.example.test", Port: 22, Algorithm: "ssh-rsa", Fingerprint: "SHA256:reject-me"})
		trustedCh <- trusted
		if err != nil {
			return nil, nil, "", err
		}
		if !trusted {
			return nil, nil, "", remote.Wrap(remote.KindHostKeyUnknown, "hostkey", errors.New("rejected by user"))
		}
		return env.fsys, env.closer, "", nil
	})
	in := defaultTestInput()
	in.ID = "host-reject"
	in.RememberSecret = true
	env.submitOK(in)
	env.pumpUntil("pending host-key prompt", func() bool { return a.PendingHostKey.Peek() != nil })
	a.AnswerHostKey(false)
	if v := waitValue(t, trustedCh, "rejected host-key decision"); v {
		t.Fatal("connector received trusted=true after AnswerHostKey(false)")
	}
	env.pumpUntil("connect cancellation", func() bool { return a.Phase.Peek() == PhaseDisconnected })
	if a.PendingHostKey.Peek() != nil {
		t.Fatal("PendingHostKey still set after rejection")
	}
	if a.RetryAvailable.Peek() || a.Banner.Peek() != nil || a.ActiveProfile.Peek() != nil || a.Dropped.Peek() {
		t.Fatalf("rejected host key left error/retry state: retry=%v banner=%#v active=%#v dropped=%v", a.RetryAvailable.Peek(), a.Banner.Peek(), a.ActiveProfile.Peek(), a.Dropped.Peek())
	}
	if len(a.Profiles.Peek()) != 1 {
		t.Fatalf("profile should remain saved for editing: %+v", a.Profiles.Peek())
	}
	if err := a.Reconnect(); err == nil {
		t.Fatal("Reconnect succeeded after host-key rejection")
	}
	if env.connector.callCount() != 1 || env.closer.count() != 0 {
		t.Fatalf("connector calls=%d closer closes=%d, want 1 and 0", env.connector.callCount(), env.closer.count())
	}
}

func TestDisconnectCancelsPendingHostKeyPrompt(t *testing.T) {
	env := newTestEnv(t, nil)
	a := env.app
	resultCh := make(chan error, 1)
	env.connector.set(func(ctx context.Context, cfg sftpfs.Config, prompt sftpfs.HostKeyPrompt) (remote.FS, io.Closer, string, error) {
		trusted, err := prompt(ctx, sftpfs.HostKeyInfo{Host: "unknown.example.test", Port: 22, Algorithm: "ssh-ed25519", Fingerprint: "SHA256:cancel"})
		if trusted {
			return nil, nil, "", errors.New("prompt unexpectedly trusted")
		}
		resultCh <- err
		if err != nil {
			return nil, nil, "", err
		}
		return nil, nil, "", errors.New("prompt returned without decision")
	})
	env.submitOK(defaultTestInput())
	env.pumpUntil("pending host-key prompt", func() bool { return a.PendingHostKey.Peek() != nil })
	postedBefore := env.sched.postedCount()
	a.Disconnect()
	if a.Phase.Peek() != PhaseDisconnected || a.PendingHostKey.Peek() != nil {
		t.Fatalf("Disconnect left phase=%v pending=%#v", a.Phase.Peek(), a.PendingHostKey.Peek())
	}
	err := waitValue(t, resultCh, "prompt cancellation")
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("prompt error = %v, want context.Canceled", err)
	}
	env.waitDrain("canceled prompt callback", postedBefore+1)
	if a.Phase.Peek() != PhaseDisconnected || a.Banner.Peek() != nil || a.PendingHostKey.Peek() != nil || a.RetryAvailable.Peek() {
		t.Fatalf("late prompt callbacks changed state: phase=%v banner=%#v pending=%#v retry=%v", a.Phase.Peek(), a.Banner.Peek(), a.PendingHostKey.Peek(), a.RetryAvailable.Peek())
	}
	if env.connector.callCount() != 1 {
		t.Fatalf("connector called %d times, want 1", env.connector.callCount())
	}
	// Resolving a dialog that is no longer pending is a harmless no-op.
	a.AnswerHostKey(true)
}

func TestStaleConnectorSuccessAfterDisconnectClosesReturnedSession(t *testing.T) {
	env := newTestEnv(t, nil)
	a := env.app
	started := make(chan struct{})
	release := make(chan struct{})
	var startOnce, releaseOnce sync.Once
	defer closeChannelOnce(release, &releaseOnce)
	env.connector.set(func(ctx context.Context, cfg sftpfs.Config, prompt sftpfs.HostKeyPrompt) (remote.FS, io.Closer, string, error) {
		closeChannelOnce(started, &startOnce)
		<-release // deliberately ignore cancellation and return a late success
		return env.fsys, env.closer, "", nil
	})
	env.submitOK(defaultTestInput())
	waitClosed(t, started, "blocking connector")
	postedBefore := env.sched.postedCount()
	a.Disconnect()
	if a.Phase.Peek() != PhaseDisconnected {
		t.Fatalf("Phase after Disconnect while connecting = %v", a.Phase.Peek())
	}
	closeChannelOnce(release, &releaseOnce)
	// The late result is closed in the background before any dispatch; a
	// stopped UI queue (or shutdown) is never needed to release the session.
	env.waitCloserCount(1)
	if env.closer.count() != 1 {
		t.Fatalf("late session closer close count = %d, want exactly 1", env.closer.count())
	}
	env.pumpUntil("stale connector postings drained", func() bool { return env.sched.pendingCount() == 0 })
	if got := env.sched.postedCount(); got != postedBefore {
		t.Fatalf("late canceled connector posted %d callbacks, want 0", got-postedBefore)
	}
	if a.Phase.Peek() != PhaseDisconnected || a.ActiveProfile.Peek() != nil || a.sessionFS != nil || a.sessionCloser != nil {
		t.Fatalf("late connector success was installed after Disconnect: phase=%v active=%#v fs=%#v closer=%#v", a.Phase.Peek(), a.ActiveProfile.Peek(), a.sessionFS, a.sessionCloser)
	}
	if a.CurrentPath.Peek() != "" || a.HomePath.Peek() != "" || a.NavPhase.Peek() != NavIdle || a.Banner.Peek() != nil || a.RetryAvailable.Peek() {
		t.Fatalf("late connector success changed state: path=%q home=%q nav=%v banner=%#v retry=%v", a.CurrentPath.Peek(), a.HomePath.Peek(), a.NavPhase.Peek(), a.Banner.Peek(), a.RetryAvailable.Peek())
	}
	if got := len(env.fsys.realCallSnapshot()); got != 0 {
		t.Fatalf("late connector started initial resolution with %d RealPath calls", got)
	}
}

func TestDeleteConnectionClearsRetryStateAfterFailedConnect(t *testing.T) {
	env := newTestEnv(t, nil)
	a := env.app
	env.connector.set(func(ctx context.Context, cfg sftpfs.Config, prompt sftpfs.HostKeyPrompt) (remote.FS, io.Closer, string, error) {
		return nil, nil, "", remote.Wrap(remote.KindAuth, "dial", errors.New("bad auth"))
	})
	in := defaultTestInput()
	in.ID = "failed-del"
	in.RememberSecret = true
	in.Password = "failed-secret"
	env.submitOK(in)
	env.pumpUntil("failed connect retry state", func() bool {
		return a.Phase.Peek() == PhaseDisconnected && a.RetryAvailable.Peek() && a.Banner.Peek() != nil
	})
	if err := a.DeleteConnection("failed-del"); err != nil {
		t.Fatalf("DeleteConnection after failed connect: %v", err)
	}
	if len(a.Profiles.Peek()) != 0 || a.LastConnectionID.Peek() != "" {
		t.Fatalf("profile/last not cleared: %+v / %q", a.Profiles.Peek(), a.LastConnectionID.Peek())
	}
	if a.RetryAvailable.Peek() || a.Banner.Peek() != nil {
		t.Fatalf("failed-profile delete left retry state: retry=%v banner=%#v", a.RetryAvailable.Peek(), a.Banner.Peek())
	}
	if _, ok := env.secrets.value("conn/failed-del/password"); ok {
		t.Fatal("failed-profile delete left password credential")
	}
	if err := a.Reconnect(); err == nil {
		t.Fatal("Reconnect succeeded after deleting retrying profile")
	}
	if env.connector.callCount() != 1 {
		t.Fatalf("connector called again after delete: %d", env.connector.callCount())
	}
}

func TestConnectorReturningNilFSClosesOrphanCloserAndFailsCleanly(t *testing.T) {
	env := newTestEnv(t, nil)
	a := env.app
	env.connector.set(func(ctx context.Context, cfg sftpfs.Config, prompt sftpfs.HostKeyPrompt) (remote.FS, io.Closer, string, error) {
		return nil, env.closer, "", nil
	})
	in := defaultTestInput()
	in.ID = "nil-fs"
	in.RememberSecret = true
	env.submitOK(in)
	env.pumpUntil("nil session failure state", func() bool {
		return a.Phase.Peek() == PhaseDisconnected && a.RetryAvailable.Peek() && a.Banner.Peek() != nil
	})
	b := a.Banner.Peek()
	if b.Kind != BannerError || !strings.Contains(b.Message, "no session returned") || b.Action != ActionRetryConnect {
		t.Fatalf("nil-FS banner = %#v", b)
	}
	if env.closer.count() != 1 {
		t.Fatalf("orphan closer closed %d times, want exactly 1", env.closer.count())
	}
	if a.ActiveProfile.Peek() != nil || a.sessionFS != nil || a.sessionCloser != nil || a.HomePath.Peek() != "" || a.CurrentPath.Peek() != "" {
		t.Fatalf("nil-FS success leaked active state: active=%#v fs=%#v closer=%#v home=%q current=%q", a.ActiveProfile.Peek(), a.sessionFS, a.sessionCloser, a.HomePath.Peek(), a.CurrentPath.Peek())
	}
	if len(a.Profiles.Peek()) != 1 || a.Profiles.Peek()[0].ID != "nil-fs" {
		t.Fatalf("profile was not retained for retry: %+v", a.Profiles.Peek())
	}
}

func TestConnectErrorsMapToFriendlyBannerAndRetainProfile(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want string
	}{
		{"auth", remote.Wrap(remote.KindAuth, "dial", errors.New("permission denied")), "认证失败"},
		{"key passphrase", remote.Wrap(remote.KindKeyPassphrase, "dial", errors.New("incorrect passphrase")), "私钥或口令错误"},
		{"host key mismatch", remote.Wrap(remote.KindHostKeyMismatch, "dial", errors.New("changed key")), "主机密钥不一致，已拒绝"},
		{"refused", remote.Wrap(remote.KindRefused, "dial", errors.New("connection refused")), "拒绝连接"},
		{"classified timeout", remote.Wrap(remote.KindTimeout, "dial", errors.New("i/o timeout")), "连接超时，请检查主机地址、端口和网络。"},
		{"context deadline", context.DeadlineExceeded, "连接超时，请检查主机地址、端口和网络。"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnv(t, nil)
			a := env.app
			connectErr := tc.err
			env.connector.set(func(ctx context.Context, cfg sftpfs.Config, prompt sftpfs.HostKeyPrompt) (remote.FS, io.Closer, string, error) {
				return nil, nil, "", connectErr
			})
			in := defaultTestInput()
			in.ID = "fail-id"
			in.Password = "pw-secret-not-in-error"
			in.RememberSecret = true
			env.submitOK(in)
			env.pumpUntil("failed connect state", func() bool {
				return a.Phase.Peek() == PhaseDisconnected && a.RetryAvailable.Peek() && a.Banner.Peek() != nil
			})
			b := a.Banner.Peek()
			if b.Kind != BannerError || b.Message != tc.want || b.Action != ActionRetryConnect {
				t.Fatalf("Banner = %#v, want error %q with retry action", b, tc.want)
			}
			if a.ActiveProfile.Peek() != nil || a.HomePath.Peek() != "" || a.CurrentPath.Peek() != "" || len(a.Entries.Peek()) != 0 || a.NavPhase.Peek() != NavIdle || a.Dropped.Peek() {
				t.Fatalf("failed connect left stale active view: active=%#v home=%q current=%q entries=%d nav=%v dropped=%v", a.ActiveProfile.Peek(), a.HomePath.Peek(), a.CurrentPath.Peek(), len(a.Entries.Peek()), a.NavPhase.Peek(), a.Dropped.Peek())
			}
			profiles := a.Profiles.Peek()
			if len(profiles) != 1 || profiles[0].ID != "fail-id" || profiles[0].Host != in.Host || !profiles[0].RememberSecret {
				t.Fatalf("saved profile lost after failure: %+v", profiles)
			}
			disk := env.savedConfig()
			if len(disk.Connections) != 1 || disk.LastConnectionID != "fail-id" {
				t.Fatalf("disk config after failed connect = %+v", disk)
			}
			if env.connector.callCount() != 1 {
				t.Fatalf("connector called %d times, want 1", env.connector.callCount())
			}
			if _, ok := env.secrets.value("conn/fail-id/password"); !ok {
				t.Fatal("saved credential was removed on connection failure")
			}
			if strings.Contains(b.Message, "pw-secret-not-in-error") || strings.Contains(env.logs.String(), "pw-secret-not-in-error") {
				t.Fatal("credential leaked into banner or logs")
			}
		})
	}
}

func TestConnectFailureCanRetryWithSameProfileAndMemoryCredentials(t *testing.T) {
	env := newTestEnv(t, nil)
	a := env.app
	env.connector.set(func(ctx context.Context, cfg sftpfs.Config, prompt sftpfs.HostKeyPrompt) (remote.FS, io.Closer, string, error) {
		return nil, nil, "", remote.Wrap(remote.KindAuth, "dial", errors.New("bad credentials"))
	})
	in := defaultTestInput()
	in.ID = "retry-1"
	in.Password = "memory-only-password"
	in.RememberSecret = false
	env.submitOK(in)
	env.pumpUntil("initial auth failure", func() bool { return a.Phase.Peek() == PhaseDisconnected && a.RetryAvailable.Peek() })
	if _, ok := env.secrets.value("conn/retry-1/password"); ok {
		t.Fatal("RememberSecret=false unexpectedly saved a password")
	}

	env.connector.set(func(ctx context.Context, cfg sftpfs.Config, prompt sftpfs.HostKeyPrompt) (remote.FS, io.Closer, string, error) {
		return env.fsys, env.closer, "", nil
	})
	a.RunBannerAction()
	env.waitConnected("retry through banner action")
	if env.connector.callCount() != 2 {
		t.Fatalf("connector call count = %d, want 2", env.connector.callCount())
	}
	first, second := env.connector.call(0).cfg, env.connector.call(1).cfg
	if second.Password != "memory-only-password" || second.Host != first.Host || second.Port != first.Port || second.Username != first.Username || second.KnownHostsPath != first.KnownHostsPath {
		t.Fatalf("retry config = %+v, want same profile and in-memory password as %+v", second, first)
	}
	if len(a.Profiles.Peek()) != 1 || a.RetryAvailable.Peek() || a.Banner.Peek() != nil || a.Dropped.Peek() {
		t.Fatalf("state after successful retry: profiles=%d retry=%v banner=%#v dropped=%v", len(a.Profiles.Peek()), a.RetryAvailable.Peek(), a.Banner.Peek(), a.Dropped.Peek())
	}
	if env.closer.count() != 0 {
		t.Fatalf("new session closer already closed %d times", env.closer.count())
	}
}

func TestConnectedSessionNormalizesPathsAndShowsHostKeyWarning(t *testing.T) {
	fsys := newFakeFS("home//tester/.")
	fsys.setReal("/home/tester/logs", "/srv/./data/../logs/")
	fsys.setDir("/srv/logs", fileEntry("/srv/logs/a.txt", []byte("a"), time.Time{}))
	fsys.setFile("/srv/logs/a.txt", []byte("a"))
	env := newTestEnv(t, fsys)
	a := env.app
	const warning = sftpfs.HostKeyNotSavedWarning
	env.connector.set(func(ctx context.Context, cfg sftpfs.Config, prompt sftpfs.HostKeyPrompt) (remote.FS, io.Closer, string, error) {
		return fsys, env.closer, warning, nil
	})
	in := defaultTestInput()
	in.StartPath = "  logs  "
	env.submitOK(in)
	env.waitConnected("connected with host-key warning")

	if a.HomePath.Peek() != "/home/tester" || a.CurrentPath.Peek() != "/srv/logs" {
		t.Fatalf("normalized paths: home=%q current=%q", a.HomePath.Peek(), a.CurrentPath.Peek())
	}
	if fsys.listCount("/srv/logs") != 1 {
		t.Fatalf("List(/srv/logs) count=%d, want 1; calls=%v", fsys.listCount("/srv/logs"), fsys.listCallSnapshot())
	}
	if got := a.Entries.Peek(); len(got) != 1 || got[0].Name != "a.txt" {
		t.Fatalf("entries = %#v, want loaded from normalized target", got)
	}
	n := a.Notice.Peek()
	if n == nil || n.Kind != NoticeWarning || n.Title != warning || n.Description != "" {
		t.Fatalf("Notice = %#v, want host-key save warning", n)
	}
	if b := a.Banner.Peek(); b != nil {
		t.Fatalf("host-key save warning must not use the top banner: %#v", b)
	}
	if got := env.connector.call(0).cfg; got.Password != in.Password || got.KnownHostsPath != env.knownHostsPath || got.Timeout != 15*time.Second {
		t.Fatalf("connector config = %+v", got)
	}
}

func TestSingleConnectionLimitAndManualDisconnectClearsRetry(t *testing.T) {
	env := newTestEnv(t, nil)
	a := env.app
	env.connectOK()
	if env.connector.callCount() != 1 || env.closer.count() != 0 {
		t.Fatalf("initial connect calls=%d closes=%d", env.connector.callCount(), env.closer.count())
	}
	opsBefore := len(env.secrets.operations())
	if warning, err := a.SubmitConnection(defaultTestInput()); err == nil || warning != "" {
		t.Fatalf("second SubmitConnection = (warning %q, err %v), want rejection", warning, err)
	}
	if env.connector.callCount() != 1 || len(a.Profiles.Peek()) != 1 || len(env.secrets.operations()) != opsBefore {
		t.Fatal("rejected second connection changed connector, profiles, or secrets")
	}
	if err := a.Reconnect(); err == nil {
		t.Fatal("Reconnect while connected unexpectedly succeeded")
	}

	a.Disconnect()
	if a.Phase.Peek() != PhaseDisconnected || a.ActiveProfile.Peek() != nil {
		t.Fatalf("after Disconnect phase=%v active=%#v", a.Phase.Peek(), a.ActiveProfile.Peek())
	}
	env.waitCloserCount(1)
	if a.HomePath.Peek() != "" || a.CurrentPath.Peek() != "" || len(a.Entries.Peek()) != 0 || a.NavPhase.Peek() != NavIdle || a.NavError.Peek() != "" {
		t.Fatalf("directory state not cleared: home=%q current=%q entries=%d nav=%v err=%q", a.HomePath.Peek(), a.CurrentPath.Peek(), len(a.Entries.Peek()), a.NavPhase.Peek(), a.NavError.Peek())
	}
	if a.Selected.PeekLen() != 0 || len(a.Viewers()) != 0 || a.Download.Peek() != nil {
		t.Fatalf("selection/viewers/download not cleared: selected=%d viewers=%v download=%#v", a.Selected.PeekLen(), a.Viewers(), a.Download.Peek())
	}
	if a.Banner.Peek() != nil || a.PendingHostKey.Peek() != nil || a.RetryAvailable.Peek() || a.Dropped.Peek() || a.CanBack.Peek() || a.CanForward.Peek() {
		t.Fatalf("transient state not cleared: banner=%#v pending=%#v retry=%v dropped=%v back=%v forward=%v", a.Banner.Peek(), a.PendingHostKey.Peek(), a.RetryAvailable.Peek(), a.Dropped.Peek(), a.CanBack.Peek(), a.CanForward.Peek())
	}
	if env.closer.count() != 1 {
		t.Fatalf("closer close count = %d, want 1", env.closer.count())
	}
	if err := a.Reconnect(); err == nil {
		t.Fatal("Reconnect after manual disconnect unexpectedly succeeded")
	}
	a.Disconnect()
	if env.closer.count() != 1 || env.connector.callCount() != 1 {
		t.Fatal("second Disconnect or failed Reconnect changed resources")
	}
	if len(a.Profiles.Peek()) != 1 {
		t.Fatalf("manual disconnect removed saved profile: %+v", a.Profiles.Peek())
	}
}

func TestListTransportErrorCancelsWorkAndReconnectResumesDirectory(t *testing.T) {
	home := "/home/tester"
	docs := home + "/docs"
	bigPath := docs + "/big.bin"
	notesPath := docs + "/notes.txt"
	reportPath := docs + "/report.txt"
	mod := time.Date(2026, 7, 1, 8, 0, 0, 0, time.UTC)
	bigData := bytes.Repeat([]byte("D"), 192*1024)
	notesData := []byte("notes waiting in preview")
	reportData := []byte("report after reconnect")
	fsys := newFakeFS(home)
	fsys.setFile(bigPath, bigData)
	fsys.setFile(notesPath, notesData)
	fsys.setFile(reportPath, reportData)
	fsys.setDir(home, dirEntry(docs, mod))
	fsys.setDir(docs,
		fileEntry(bigPath, bigData, mod),
		fileEntry(notesPath, notesData, mod),
		fileEntry(reportPath, reportData, mod),
	)

	downloadEntered := make(chan struct{})
	var downloadOnce sync.Once
	fsys.setReaderHook(bigPath, func(ctx context.Context, r *fakeReader, p []byte, off int64) (int, error) {
		closeChannelOnce(downloadEntered, &downloadOnce)
		<-ctx.Done()
		return 0, ctx.Err()
	})
	previewEntered := make(chan struct{})
	var previewOnce sync.Once
	fsys.setReaderHook(notesPath, func(ctx context.Context, r *fakeReader, p []byte, off int64) (int, error) {
		closeChannelOnce(previewEntered, &previewOnce)
		<-ctx.Done()
		return 0, ctx.Err()
	})

	env := newTestEnv(t, fsys)
	a := env.app
	env.connectOK()
	if env.connector.callCount() != 1 {
		t.Fatalf("initial connector calls=%d", env.connector.callCount())
	}
	if a.HomePath.Peek() != home {
		t.Fatalf("HomePath=%q, want %q", a.HomePath.Peek(), home)
	}
	if err := a.OpenAddress(docs); err != nil {
		t.Fatalf("OpenAddress(docs): %v", err)
	}
	env.pumpUntil("docs loaded", func() bool {
		return a.CurrentPath.Peek() == docs && a.NavPhase.Peek() == NavReady && len(a.Entries.Peek()) == 3
	})

	// Hold an in-flight download on its blocking read.
	a.Selected.Replace(bigPath)
	if !a.CanDownload() {
		t.Fatal("CanDownload should be true for a single selected ordinary file")
	}
	dest := filepath.Join(env.dir, "saved.bin")
	part := dest + ".part"
	if err := os.WriteFile(dest, []byte("keep-original-download"), 0o600); err != nil {
		t.Fatalf("write existing destination: %v", err)
	}
	if err := a.StartDownload(dest); err != nil {
		t.Fatalf("StartDownload: %v", err)
	}
	waitClosed(t, downloadEntered, "blocking download read")
	if a.Download.Peek() == nil {
		t.Fatal("Download state missing while download is blocked")
	}

	// Start a text preview preflight for another file while the download is
	// still blocked. The viewer is not created until the sniff read settles.
	notesEntry, ok := findEntry(a.Entries.Peek(), notesPath)
	if !ok {
		t.Fatalf("notes entry missing from listing: %+v", a.Entries.Peek())
	}
	a.ActivateEntry(notesEntry)
	waitClosed(t, previewEntered, "blocking viewer read")
	if got := a.ViewerForPath(notesPath); got != nil {
		t.Fatalf("text preflight created a viewer before its read finished: %+v", got)
	}
	if a.Notice.Peek() != nil {
		t.Fatalf("pending preflight emitted a notice before reading: %#v", a.Notice.Peek())
	}
	if a.Download.Peek() == nil {
		t.Fatal("opening a viewer cleared the active download")
	}

	// A transport error from List must drop the session and cancel both tasks.
	fsys.setListError(docs, remote.Wrap(remote.KindDisconnected, "list", errors.New("transport reset")))
	a.Refresh()
	env.pumpUntil("disconnected state after List transport error", func() bool {
		return a.Phase.Peek() == PhaseDisconnected && a.Banner.Peek() != nil
	})
	a.background.Wait()
	env.pumpUntil("stale callbacks drained", func() bool { return env.sched.pendingCount() == 0 })

	b := a.Banner.Peek()
	if b == nil || b.Kind != BannerDisconnected || b.Message != "连接已断开" || b.Action != ActionReconnect {
		t.Fatalf("Banner = %#v, want disconnected banner with reconnect action", b)
	}
	if !a.RetryAvailable.Peek() || !a.Dropped.Peek() || a.ActiveProfile.Peek() != nil {
		t.Fatalf("drop state retry=%v dropped=%v active=%#v", a.RetryAvailable.Peek(), a.Dropped.Peek(), a.ActiveProfile.Peek())
	}
	if a.CurrentPath.Peek() != "" || a.HomePath.Peek() != "" || len(a.Entries.Peek()) != 0 || a.NavPhase.Peek() != NavIdle || a.NavError.Peek() != "" || a.Selected.PeekLen() != 0 {
		t.Fatalf("directory state not cleared on transport error: current=%q home=%q entries=%d nav=%v err=%q selected=%d", a.CurrentPath.Peek(), a.HomePath.Peek(), len(a.Entries.Peek()), a.NavPhase.Peek(), a.NavError.Peek(), a.Selected.PeekLen())
	}
	if a.CanBack.Peek() || a.CanForward.Peek() {
		t.Fatal("history flags remain set after disconnect")
	}
	if a.Download.Peek() != nil || len(a.Viewers()) != 0 || a.ViewerForPath(notesPath) != nil || a.Notice.Peek() != nil {
		t.Fatalf("in-flight tasks not cleared: download=%#v viewers=%v notices=%#v", a.Download.Peek(), a.Viewers(), a.Notice.Peek())
	}
	if pathExists(part) {
		t.Fatal("partial download file remains after transport disconnect")
	}
	if got := fileText(t, dest); got != "keep-original-download" {
		t.Fatalf("existing destination was modified: %q", got)
	}
	if !fsys.allReadersClosed() {
		t.Fatalf("in-flight readers not closed: %d readers", len(fsys.readerSnapshot()))
	}
	if b := a.Banner.Peek(); b == nil || b.Kind != BannerDisconnected {
		t.Fatalf("stale download/preview callback polluted banner: %#v", b)
	}
	if env.closer.count() != 1 {
		t.Fatalf("session closer count = %d, want 1 after transport drop", env.closer.count())
	}
	if a.Download.Peek() != nil {
		t.Fatal("stale download completion populated state after disconnect")
	}

	// Reconnect uses the same profile + in-memory credential, resumes the
	// pre-disconnect directory, and does not replay the download or reopen the
	// viewer that was closed by the drop.
	fsys.setListError(docs, nil)
	a.RunBannerAction()
	env.waitConnected("reconnect after transport error")
	if env.connector.callCount() != 2 {
		t.Fatalf("connector call count = %d, want 2", env.connector.callCount())
	}
	firstCfg, secondCfg := env.connector.call(0).cfg, env.connector.call(1).cfg
	if secondCfg.Host != firstCfg.Host || secondCfg.Port != firstCfg.Port || secondCfg.Username != firstCfg.Username || secondCfg.Password != "test-password" || secondCfg.KnownHostsPath != env.knownHostsPath {
		t.Fatalf("reconnect config = %+v, want same profile + in-memory password as %+v", secondCfg, firstCfg)
	}
	if _, ok := env.secrets.value("conn/" + a.Profiles.Peek()[0].ID + "/password"); ok {
		t.Fatal("RememberSecret=false reconnect unexpectedly persisted password")
	}
	if a.CurrentPath.Peek() != docs || a.HomePath.Peek() != home {
		t.Fatalf("reconnect paths current=%q home=%q, want %q/%q", a.CurrentPath.Peek(), a.HomePath.Peek(), docs, home)
	}
	if got := a.Entries.Peek(); len(got) != 3 {
		t.Fatalf("entries after reconnect = %d, want 3", len(got))
	}
	if a.Banner.Peek() != nil || a.RetryAvailable.Peek() || a.Dropped.Peek() || a.CanBack.Peek() || a.CanForward.Peek() {
		t.Fatalf("state after reconnect banner=%#v retry=%v dropped=%v back=%v forward=%v", a.Banner.Peek(), a.RetryAvailable.Peek(), a.Dropped.Peek(), a.CanBack.Peek(), a.CanForward.Peek())
	}
	if a.Download.Peek() != nil || len(a.Viewers()) != 0 || a.ViewerForPath(notesPath) != nil || a.Selected.PeekLen() != 0 || a.Notice.Peek() != nil {
		t.Fatalf("reconnect auto-restored transient work: download=%#v viewers=%v selected=%d notices=%#v", a.Download.Peek(), a.Viewers(), a.Selected.PeekLen(), a.Notice.Peek())
	}
	if got := fsys.openCount(bigPath); got != 1 {
		t.Fatalf("download file opened %d times, want 1 (no automatic replay)", got)
	}
	if got := fsys.openCount(notesPath); got != 1 {
		t.Fatalf("preview file opened %d times, want 1 (no automatic replay)", got)
	}
}

func TestReconnectFailureKeepsResumePathAndRetryState(t *testing.T) {
	home := "/home/tester"
	docs := home + "/docs"
	reportPath := docs + "/report.txt"
	mod := time.Date(2026, 8, 2, 9, 0, 0, 0, time.UTC)
	fsys := newFakeFS(home)
	fsys.setFile(reportPath, []byte("ok"))
	fsys.setDir(home, dirEntry(docs, mod))
	fsys.setDir(docs, fileEntry(reportPath, []byte("ok"), mod))
	env := newTestEnv(t, fsys)
	a := env.app
	env.connectOK()
	if err := a.OpenAddress(docs); err != nil {
		t.Fatalf("OpenAddress: %v", err)
	}
	env.pumpUntil("docs ready", func() bool { return a.CurrentPath.Peek() == docs && a.NavPhase.Peek() == NavReady })

	fsys.setListError(docs, remote.Wrap(remote.KindDisconnected, "list", errors.New("link lost")))
	a.Refresh()
	env.pumpUntil("initial transport disconnect", func() bool { return a.Phase.Peek() == PhaseDisconnected && a.RetryAvailable.Peek() })
	if env.connector.callCount() != 1 {
		t.Fatalf("connector calls after drop=%d", env.connector.callCount())
	}
	fsys.setListError(docs, nil)

	env.connector.set(func(ctx context.Context, cfg sftpfs.Config, prompt sftpfs.HostKeyPrompt) (remote.FS, io.Closer, string, error) {
		return nil, nil, "", remote.Wrap(remote.KindAuth, "dial", errors.New("still rejecting"))
	})
	if err := a.Reconnect(); err != nil {
		t.Fatalf("first Reconnect returned synchronous error: %v", err)
	}
	env.pumpUntil("failed reconnect state", func() bool {
		b := a.Banner.Peek()
		return a.Phase.Peek() == PhaseDisconnected && a.RetryAvailable.Peek() && b != nil && b.Kind == BannerError
	})
	b := a.Banner.Peek()
	if b.Message != "认证失败" || b.Action != ActionRetryConnect {
		t.Fatalf("Banner after failed reconnect = %#v", b)
	}
	if env.connector.callCount() != 2 || env.connector.call(1).cfg.Password != "test-password" {
		t.Fatalf("failed reconnect calls=%d cfg=%+v", env.connector.callCount(), env.connector.call(1).cfg)
	}
	if a.Dropped.Peek() || a.RetryAvailable.Peek() == false || a.ActiveProfile.Peek() != nil {
		t.Fatalf("state after failed reconnect dropped=%v retry=%v active=%#v", a.Dropped.Peek(), a.RetryAvailable.Peek(), a.ActiveProfile.Peek())
	}
	if len(a.Profiles.Peek()) != 1 {
		t.Fatal("failed reconnect lost saved profile")
	}

	env.connector.set(func(ctx context.Context, cfg sftpfs.Config, prompt sftpfs.HostKeyPrompt) (remote.FS, io.Closer, string, error) {
		return fsys, env.closer, "", nil
	})
	if err := a.Reconnect(); err != nil {
		t.Fatalf("second Reconnect returned synchronous error: %v", err)
	}
	env.waitConnected("successful retry of reconnect")
	if env.connector.callCount() != 3 {
		t.Fatalf("connector calls=%d, want 3", env.connector.callCount())
	}
	cfg := env.connector.call(2).cfg
	if cfg.Password != "test-password" || cfg.Host != "sftp.example.test" || cfg.Username != "alice" {
		t.Fatalf("third connector config = %+v", cfg)
	}
	if a.CurrentPath.Peek() != docs || a.NavPhase.Peek() != NavReady || len(a.Entries.Peek()) != 1 {
		t.Fatalf("resume state current=%q nav=%v entries=%d", a.CurrentPath.Peek(), a.NavPhase.Peek(), len(a.Entries.Peek()))
	}
	if a.Banner.Peek() != nil || a.RetryAvailable.Peek() || a.Dropped.Peek() {
		t.Fatalf("successful retry left banner=%#v retry=%v dropped=%v", a.Banner.Peek(), a.RetryAvailable.Peek(), a.Dropped.Peek())
	}
}

func TestSaveTableLayoutPersistsAndUpdatesSignal(t *testing.T) {
	env := newTestEnv(t, nil)
	a := env.app
	layout := ui.TableLayout{Order: []string{"size", "name", "modified", "type"}, Widths: map[string]float32{"name": 240.5, "size": 100}}
	a.SaveTableLayout(layout)
	if got := a.TableLayout.Peek(); !got.Equal(layout) {
		t.Fatalf("TableLayout signal = %#v, want %#v", got, layout)
	}
	disk := env.savedConfig()
	if !strings.Contains(string(disk.TableColumns), `"name"`) && !strings.Contains(string(disk.TableColumns), `"Name"`) {
		t.Fatalf("persisted TableColumns = %s, want layout JSON", disk.TableColumns)
	}
	env2 := newTestEnvWithRawConfig(t, nil, env.configRaw())
	if got := env2.app.TableLayout.Peek(); !got.Equal(layout) {
		t.Fatalf("reloaded TableLayout = %#v, want %#v", got, layout)
	}
}

func TestSubmitConnectionTargetChangeResetsPasswordReuseAndThumbnailConsent(t *testing.T) {
	raw := `{
  "schema_version": 1,
  "last_connection_id": "edit-target",
  "connections": [
    {"id":"edit-target","name":"Edit","host":"old.example","port":22,"username":"alice","auth_method":"password","remember_secret":true,"thumbnails_enabled":true,"thumbnails_build_id":"build-old"}
  ]
}`
	env := newTestEnvWithRawConfig(t, nil, raw)
	a := env.app
	pwKey, _ := config.SecretKeys("edit-target")
	env.secrets.put(pwKey, "old-secret")
	base := ConnectionInput{
		ID:             "edit-target",
		Name:           "Edit",
		Host:           "old.example",
		Port:           22,
		Username:       "alice",
		AuthMethod:     config.AuthPassword,
		Password:       "",
		RememberSecret: true,
	}

	// Same target and non-root user keep both the saved password and helper
	// consent.
	env.submitOK(base)
	env.waitConnected("same target reused saved password")
	if got := env.connector.call(0).cfg.Password; got != "old-secret" {
		t.Fatalf("same-target connector password = %q, want old-secret", got)
	}
	profile := a.Profiles.Peek()[0]
	if !profile.ThumbnailsEnabled || profile.ThumbnailsBuildID != "build-old" {
		t.Fatalf("same-target profile lost thumbnail consent: %+v", profile)
	}
	a.Disconnect()
	env.waitCloserCount(1)

	changes := []struct {
		name string
		in   ConnectionInput
	}{
		{"host", func() ConnectionInput {
			in := base
			in.Host = "new.example"
			return in
		}()},
		{"port", func() ConnectionInput {
			in := base
			in.Port = 2222
			return in
		}()},
		{"username", func() ConnectionInput {
			in := base
			in.Username = "bob"
			return in
		}()},
	}
	for _, tc := range changes {
		_, err := a.SubmitConnection(tc.in)
		if err == nil || !strings.Contains(err.Error(), "请输入密码") {
			t.Fatalf("changed %s with blank password error = %v, want password required", tc.name, err)
		}
		if env.connector.callCount() != 1 {
			t.Fatalf("changed %s dialed with blank password: calls=%d", tc.name, env.connector.callCount())
		}
		got := a.Profiles.Peek()[0]
		if got.Host != "old.example" || got.Port != 22 || got.Username != "alice" || !got.ThumbnailsEnabled || got.ThumbnailsBuildID != "build-old" {
			t.Fatalf("rejected %s change mutated saved profile: %+v", tc.name, got)
		}
	}

	// Explicit new password for a changed target saves and connects, but the
	// old helper authorization is not inherited.
	changed := base
	changed.Host = "new.example"
	changed.Port = 2222
	changed.Password = "new-secret"
	env.submitOK(changed)
	env.waitConnected("changed target connected with fresh password")
	if got := env.connector.call(1).cfg; got.Host != "new.example" || got.Port != 2222 || got.Username != "alice" || got.Password != "new-secret" {
		t.Fatalf("changed-target connector config = %+v", got)
	}
	got := a.Profiles.Peek()[0]
	if got.Host != "new.example" || got.Port != 2222 || got.ThumbnailsEnabled || got.ThumbnailsBuildID != "" {
		t.Fatalf("changed-target profile kept old state: %+v", got)
	}
	disk := env.savedConfig()
	if len(disk.Connections) != 1 || disk.Connections[0].ThumbnailsEnabled || disk.Connections[0].ThumbnailsBuildID != "" {
		t.Fatalf("persisted changed-target profile kept thumbnail consent: %+v", disk.Connections)
	}
	if value, ok := env.secrets.value(pwKey); !ok || value != "new-secret" {
		t.Fatalf("saved password after target change = (%q,%v), want new-secret", value, ok)
	}
}

func TestSubmitConnectionRootResetsThumbnailConsent(t *testing.T) {
	raw := `{
  "schema_version": 1,
  "last_connection_id": "root-conn",
  "connections": [
    {"id":"root-conn","name":"Root","host":"root.example","port":22,"username":"root","auth_method":"password","remember_secret":true,"thumbnails_enabled":true,"thumbnails_build_id":"build-root"}
  ]
}`
	env := newTestEnvWithRawConfig(t, nil, raw)
	a := env.app
	env.secrets.put("conn/root-conn/password", "root-secret")
	in := ConnectionInput{
		ID:             "root-conn",
		Name:           "Root",
		Host:           "root.example",
		Port:           22,
		Username:       "root",
		AuthMethod:     config.AuthPassword,
		Password:       "",
		RememberSecret: true,
	}
	env.submitOK(in)
	env.waitConnected("root target connected")
	if got := env.connector.call(0).cfg.Password; got != "root-secret" {
		t.Fatalf("same-target root password = %q, want reused secret", got)
	}
	got := a.Profiles.Peek()[0]
	if got.ThumbnailsEnabled || got.ThumbnailsBuildID != "" {
		t.Fatalf("root profile kept thumbnail consent: %+v", got)
	}
	disk := env.savedConfig()
	if len(disk.Connections) != 1 || disk.Connections[0].ThumbnailsEnabled || disk.Connections[0].ThumbnailsBuildID != "" {
		t.Fatalf("persisted root profile kept thumbnail consent: %+v", disk.Connections)
	}
}

func setHostKeyPromptConnector(env *testEnv, fsys *fakeFS) {
	env.connector.set(func(ctx context.Context, cfg sftpfs.Config, prompt sftpfs.HostKeyPrompt) (remote.FS, io.Closer, string, error) {
		trusted, err := prompt(ctx, sftpfs.HostKeyInfo{
			Host:        cfg.Host,
			Port:        cfg.Port,
			Algorithm:   "ssh-ed25519",
			Fingerprint: "SHA256:window-owner",
		})
		if err != nil {
			return nil, nil, "", err
		}
		if !trusted {
			return nil, nil, "", remote.Wrap(remote.KindHostKeyUnknown, "hostkey", errors.New("rejected"))
		}
		return fsys, env.closer, "", nil
	})
}

func newTwoWindowConnectedEnv(t *testing.T) (*testEnv, *fakeFS, *BrowserWindow, *BrowserWindow) {
	t.Helper()
	home := "/home/tester"
	fsys := newFakeFS(home)
	fsys.setDir(home)
	env := newTestEnv(t, fsys)
	env.connectOK()
	a := env.app
	mainWin := a.BrowserWindows()[0]
	peer := a.OpenDirectoryInNewWindow(home)
	if peer == nil {
		t.Fatal("OpenDirectoryInNewWindow returned nil")
	}
	env.waitTabReady("peer window ready for host-key ownership", peer.ActiveTabPeek(), home)
	return env, fsys, mainWin, peer
}

func TestHostKeyPromptWindowOwnershipAndLegacySubmit(t *testing.T) {
	env, fsys, mainWin, peer := newTwoWindowConnectedEnv(t)
	a := env.app
	a.Disconnect()
	env.waitCloserCount(1)
	setHostKeyPromptConnector(env, fsys)
	in := defaultTestInput()
	in.ID = "window-owned"
	in.RememberSecret = false

	if _, err := a.SubmitConnectionForWindow(peer.ID, in); err != nil {
		t.Fatalf("SubmitConnectionForWindow: %v", err)
	}
	env.pumpUntil("host-key prompt from peer window", func() bool { return a.PendingHostKey.Peek() != nil })
	if req := a.PendingHostKey.Peek(); req.WindowID != peer.ID {
		t.Fatalf("HostKeyRequest.WindowID = %q, want peer window %q", req.WindowID, peer.ID)
	}
	a.AnswerHostKey(true)
	env.waitConnected("connected from peer-window submit")
	a.Disconnect()
	env.waitCloserCount(2)

	setHostKeyPromptConnector(env, fsys)
	if _, err := a.SubmitConnection(in); err != nil {
		t.Fatalf("legacy SubmitConnection: %v", err)
	}
	env.pumpUntil("host-key prompt from legacy submit", func() bool { return a.PendingHostKey.Peek() != nil })
	if req := a.PendingHostKey.Peek(); req.WindowID != mainWin.ID {
		t.Fatalf("legacy SubmitConnection WindowID = %q, want first window %q", req.WindowID, mainWin.ID)
	}
	a.AnswerHostKey(true)
	env.waitConnected("connected from legacy submit")
}

func TestAutoConnectDefaultHostKeyPromptBelongsToFirstWindow(t *testing.T) {
	raw := `{
  "schema_version": 1,
  "default_connection_id": "office",
  "connections": [
    {"id":"office","name":"Office","host":"office.example","port":22,"username":"alice","auth_method":"password","remember_secret":true}
  ]
}`
	env := newTestEnvWithRawConfig(t, nil, raw)
	a := env.app
	env.secrets.put("conn/office/password", "saved-secret")
	first := a.BrowserWindows()[0]
	setHostKeyPromptConnector(env, env.fsys)
	if err := a.AutoConnectDefault(); err != nil {
		t.Fatalf("AutoConnectDefault: %v", err)
	}
	env.pumpUntil("auto-connect host-key prompt", func() bool { return a.PendingHostKey.Peek() != nil })
	if req := a.PendingHostKey.Peek(); req.WindowID != first.ID {
		t.Fatalf("auto-connect HostKeyRequest.WindowID = %q, want first window %q", req.WindowID, first.ID)
	}
	a.AnswerHostKey(true)
	env.waitConnected("auto-connected through first window")
}

func TestReconnectAndBannerActionsUseTargetWindow(t *testing.T) {
	t.Run("ReconnectForWindow", func(t *testing.T) {
		env, fsys, _, peer := newTwoWindowConnectedEnv(t)
		a := env.app
		a.handleTransportError(a.gen, remote.Wrap(remote.KindDisconnected, "read", errors.New("lost")))
		setHostKeyPromptConnector(env, fsys)
		if err := a.ReconnectForWindow(peer.ID); err != nil {
			t.Fatalf("ReconnectForWindow: %v", err)
		}
		env.pumpUntil("ReconnectForWindow host-key prompt", func() bool { return a.PendingHostKey.Peek() != nil })
		if req := a.PendingHostKey.Peek(); req.WindowID != peer.ID {
			t.Fatalf("ReconnectForWindow prompt WindowID = %q, want %q", req.WindowID, peer.ID)
		}
		a.AnswerHostKey(true)
		env.waitConnected("reconnected through peer window")
	})

	t.Run("RunBannerActionForWindow ActionReconnect", func(t *testing.T) {
		env, fsys, _, peer := newTwoWindowConnectedEnv(t)
		a := env.app
		a.handleTransportError(a.gen, remote.Wrap(remote.KindDisconnected, "read", errors.New("lost")))
		if b := a.Banner.Peek(); b == nil || b.Action != ActionReconnect {
			t.Fatalf("transport drop banner = %#v, want reconnect action", b)
		}
		setHostKeyPromptConnector(env, fsys)
		a.RunBannerActionForWindow(peer.ID)
		env.pumpUntil("banner reconnect host-key prompt", func() bool { return a.PendingHostKey.Peek() != nil })
		if req := a.PendingHostKey.Peek(); req.WindowID != peer.ID {
			t.Fatalf("ActionReconnect prompt WindowID = %q, want %q", req.WindowID, peer.ID)
		}
		a.AnswerHostKey(true)
		env.waitConnected("reconnected through banner action")
	})

	t.Run("RunBannerActionForWindow ActionRetryConnect", func(t *testing.T) {
		env, fsys, _, peer := newTwoWindowConnectedEnv(t)
		a := env.app
		a.Disconnect()
		env.waitCloserCount(1)
		env.connector.set(func(ctx context.Context, cfg sftpfs.Config, prompt sftpfs.HostKeyPrompt) (remote.FS, io.Closer, string, error) {
			return nil, nil, "", remote.Wrap(remote.KindAuth, "dial", errors.New("bad auth"))
		})
		failIn := defaultTestInput()
		failIn.ID = "retry-window"
		failIn.Password = "pw"
		failIn.RememberSecret = false
		env.submitOK(failIn)
		env.pumpUntil("retry-connect banner", func() bool {
			b := a.Banner.Peek()
			return a.Phase.Peek() == PhaseDisconnected && a.RetryAvailable.Peek() && b != nil && b.Action == ActionRetryConnect
		})
		setHostKeyPromptConnector(env, fsys)
		a.RunBannerActionForWindow(peer.ID)
		env.pumpUntil("banner retry host-key prompt", func() bool { return a.PendingHostKey.Peek() != nil })
		if req := a.PendingHostKey.Peek(); req.WindowID != peer.ID {
			t.Fatalf("ActionRetryConnect prompt WindowID = %q, want %q", req.WindowID, peer.ID)
		}
		a.AnswerHostKey(true)
		env.waitConnected("retry-connect through banner action")
	})

	t.Run("legacy Reconnect and RunBannerAction default to first window", func(t *testing.T) {
		env, fsys, mainWin, _ := newTwoWindowConnectedEnv(t)
		a := env.app
		a.handleTransportError(a.gen, remote.Wrap(remote.KindDisconnected, "read", errors.New("lost")))
		setHostKeyPromptConnector(env, fsys)
		if err := a.Reconnect(); err != nil {
			t.Fatalf("legacy Reconnect: %v", err)
		}
		env.pumpUntil("legacy Reconnect host-key prompt", func() bool { return a.PendingHostKey.Peek() != nil })
		if req := a.PendingHostKey.Peek(); req.WindowID != mainWin.ID {
			t.Fatalf("legacy Reconnect prompt WindowID = %q, want first window %q", req.WindowID, mainWin.ID)
		}
		a.AnswerHostKey(true)
		env.waitConnected("reconnected through legacy Reconnect")
		a.handleTransportError(a.gen, remote.Wrap(remote.KindDisconnected, "read", errors.New("lost again")))
		setHostKeyPromptConnector(env, fsys)
		a.RunBannerAction()
		env.pumpUntil("legacy RunBannerAction host-key prompt", func() bool { return a.PendingHostKey.Peek() != nil })
		if req := a.PendingHostKey.Peek(); req.WindowID != mainWin.ID {
			t.Fatalf("legacy RunBannerAction prompt WindowID = %q, want first window %q", req.WindowID, mainWin.ID)
		}
		a.AnswerHostKey(true)
		env.waitConnected("reconnected through legacy RunBannerAction")
	})
}

func TestHostKeyPromptContextCancelDoesNotWriteAfterShutdown(t *testing.T) {
	env := newTestEnv(t, nil)
	a := env.app
	env.connector.set(func(ctx context.Context, cfg sftpfs.Config, prompt sftpfs.HostKeyPrompt) (remote.FS, io.Closer, string, error) {
		_, err := prompt(ctx, sftpfs.HostKeyInfo{Host: cfg.Host, Port: cfg.Port, Algorithm: "ssh-ed25519", Fingerprint: "SHA256:shutdown"})
		return nil, nil, "", err
	})
	env.submitOK(defaultTestInput())
	env.pumpUntil("prompt before shutdown", func() bool { return a.PendingHostKey.Peek() != nil })
	req := a.PendingHostKey.Peek()
	postedBefore := env.sched.postedCount()
	a.Shutdown()
	env.waitQuiet("prompt context-cancel callback posted", func() bool {
		return env.sched.postedCount() > postedBefore
	})
	for env.sched.runOne() {
	}
	if got := a.PendingHostKey.Peek(); got != req {
		t.Fatalf("post-Shutdown prompt callback wrote signal: got %#v, want %#v", got, req)
	}
}

func TestNonShutdownCloseIsAsyncAndShutdownWaitsForIt(t *testing.T) {
	home := "/home/tester"
	fsys := newFakeFS(home)
	fsys.setDir(home)
	env := newTestEnv(t, fsys)
	a := env.app
	closeEntered := make(chan struct{})
	releaseClose := make(chan struct{})
	var enterOnce, releaseOnce sync.Once
	release := func() { closeChannelOnce(releaseClose, &releaseOnce) }
	defer release()
	env.closer.onClose = func() {
		enterOnce.Do(func() { close(closeEntered) })
		<-releaseClose
	}
	env.connectOK()
	streamAddr := a.stream.Addr()

	disconnectDone := make(chan struct{})
	go func() {
		a.Disconnect()
		close(disconnectDone)
	}()
	waitClosed(t, disconnectDone, "Disconnect must not block on socket Close")
	waitClosed(t, closeEntered, "background session Close entered")

	shutdownDone := make(chan struct{})
	go func() {
		a.Shutdown()
		close(shutdownDone)
	}()
	env.waitQuiet("stream listener closed before background wait", func() bool {
		conn, err := net.DialTimeout("tcp", streamAddr, 100*time.Millisecond)
		if err == nil {
			_ = conn.Close()
			return false
		}
		return true
	})
	select {
	case <-shutdownDone:
		t.Fatal("Shutdown returned while a tracked background session Close was still blocked")
	default:
	}
	release()
	waitClosed(t, shutdownDone, "Shutdown waited for background session Close")
	if env.closer.count() != 1 {
		t.Fatalf("session closer calls = %d, want 1", env.closer.count())
	}
}

func TestShutdownClearsUploadStateWithoutWritingSignals(t *testing.T) {
	env := newTestEnv(t, nil)
	a := env.app
	activeCanceled, queuedCanceled := false, false
	active := &uploadBatch{id: 1, cancel: func() { activeCanceled = true }}
	queued := &uploadBatch{id: 2, cancel: func() { queuedCanceled = true }}
	a.uploadActive = active
	a.uploadQueue = []*uploadBatch{queued}
	uploadBefore := &UploadState{Name: "active.txt"}
	promptBefore := &UploadPrompt{ID: 1, WindowID: "win-1"}
	a.Upload.Set(uploadBefore)
	a.UploadPrompt.Set(promptBefore)
	a.Shutdown()
	if !activeCanceled || !queuedCanceled {
		t.Fatalf("Shutdown upload cancellation active=%v queued=%v, want both true", activeCanceled, queuedCanceled)
	}
	if a.uploadActive != nil || a.uploadQueue != nil {
		t.Fatalf("Shutdown left upload fields active=%v queue=%v", a.uploadActive, a.uploadQueue)
	}
	if a.Upload.Peek() != uploadBefore || a.UploadPrompt.Peek() != promptBefore {
		t.Fatalf("Shutdown wrote upload signals: upload=%#v prompt=%#v", a.Upload.Peek(), a.UploadPrompt.Peek())
	}
}

func TestSaveConnectionAndOneClickConnectSwitch(t *testing.T) {
	home := "/home/alice"
	fsys := newFakeFS(home)
	env := newTestEnv(t, fsys)
	a := env.app

	p1, _, err := a.SaveConnection(ConnectionInput{
		Name: "One", Host: "one.example", Port: 22, Username: "alice",
		AuthMethod: config.AuthPassword, Password: "pw1", RememberSecret: true,
	})
	if err != nil {
		t.Fatalf("SaveConnection one: %v", err)
	}
	if a.Phase.Peek() != PhaseDisconnected || env.connector.callCount() != 0 {
		t.Fatalf("SaveConnection should not connect")
	}
	p2, _, err := a.SaveConnection(ConnectionInput{
		Name: "Two", Host: "two.example", Port: 22, Username: "bob",
		AuthMethod: config.AuthPassword, RememberSecret: false,
	})
	if err != nil {
		t.Fatalf("SaveConnection two (no password): %v", err)
	}

	// Profile without saved password returns needsDialog=true without dialing.
	need, err := a.ConnectSavedProfileForWindow("win-1", p2.ID)
	if err != nil || !need || env.connector.callCount() != 0 {
		t.Fatalf("ConnectSavedProfileForWindow(no pw) = (%v, %v), calls=%d", need, err, env.connector.callCount())
	}

	// Profile with saved password connects directly.
	need, err = a.ConnectSavedProfileForWindow("win-1", p1.ID)
	if err != nil || need {
		t.Fatalf("ConnectSavedProfileForWindow(saved pw) = (%v, %v)", need, err)
	}
	env.pumpUntil("connected p1", func() bool { return a.Phase.Peek() == PhaseConnected })

	// Switching to a profile without saved password disconnects first and asks for dialog.
	need, err = a.SwitchConnectionForWindow("win-1", p2.ID)
	if err != nil || !need || a.Phase.Peek() != PhaseDisconnected {
		t.Fatalf("SwitchConnectionForWindow(no pw) = (%v, %v), phase=%v", need, err, a.Phase.Peek())
	}
}

func TestSaveConnectionDeletesPasswordOnTargetChangeAndOfflineWarning(t *testing.T) {
	env := newTestEnv(t, nil)
	a := env.app

	p, warn, err := a.SaveConnection(ConnectionInput{
		ID: "save-target", Name: "Orig", Host: "old.example", Port: 22, Username: "alice",
		AuthMethod: config.AuthPassword, Password: "old-secret", RememberSecret: true,
	})
	if err != nil || warn != "" {
		t.Fatalf("initial SaveConnection = (warn %q, err %v)", warn, err)
	}
	pwKey, _ := config.SecretKeys(p.ID)
	if got, ok := env.secrets.value(pwKey); !ok || got != "old-secret" {
		t.Fatalf("initial saved password = (%q, %v), want old-secret", got, ok)
	}

	// Changing host without supplying a new password must delete the old host's secret.
	_, warn, err = a.SaveConnection(ConnectionInput{
		ID: p.ID, Name: "Moved", Host: "new.example", Port: 22, Username: "alice",
		AuthMethod: config.AuthPassword, Password: "", RememberSecret: true,
	})
	if err != nil || warn != "" {
		t.Fatalf("target-change SaveConnection = (warn %q, err %v)", warn, err)
	}
	if _, ok := env.secrets.value(pwKey); ok {
		t.Fatal("old target password survived offline host change without a new password")
	}

	// Offline save secret failure must not claim "本次仍可使用".
	env.secrets.failSet(pwKey, errors.New("vault unavailable"))
	_, warn, err = a.SaveConnection(ConnectionInput{
		ID: p.ID, Name: "Moved", Host: "new.example", Port: 22, Username: "alice",
		AuthMethod: config.AuthPassword, Password: "new-secret", RememberSecret: true,
	})
	if err != nil {
		t.Fatalf("SaveConnection with failing Set returned err: %v", err)
	}
	const wantWarn = "连接资料已保存，但凭据未能写入系统凭据管理器"
	if warn != wantWarn {
		t.Fatalf("offline SaveConnection warning = %q, want %q", warn, wantWarn)
	}
	if n := a.Notice.Peek(); n == nil || n.Kind != NoticeWarning || n.Title != wantWarn {
		t.Fatalf("offline SaveConnection Notice = %#v, want warning %q", n, wantWarn)
	}
}
