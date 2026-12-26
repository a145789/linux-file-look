package ui

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	mgo "github.com/egoist/mygo/ui"

	"linux-file-look/internal/app"
	"linux-file-look/internal/config"
	"linux-file-look/internal/remote"
	"linux-file-look/internal/remote/sftpfs"
)

// connTestSecrets is an in-memory SecretStore. Values are only kept here so
// tests can prove what the dialog did and did not persist.
type connTestSecrets struct {
	mu       sync.Mutex
	data     map[string]string
	setCalls int
	deleteN  int
	setErr   error
}

func newConnTestSecrets() *connTestSecrets {
	return &connTestSecrets{data: map[string]string{}}
}

func (s *connTestSecrets) Get(key string) (string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.data[key]
	return v, ok, nil
}

func (s *connTestSecrets) Set(key, value string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.setCalls++
	if s.setErr != nil {
		return s.setErr
	}
	s.data[key] = value
	return nil
}

func (s *connTestSecrets) Delete(key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.deleteN++
	delete(s.data, key)
	return nil
}

func (s *connTestSecrets) put(key, value string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data[key] = value
}

func (s *connTestSecrets) value(key string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.data[key]
	return v, ok
}

func (s *connTestSecrets) len() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.data)
}

func (s *connTestSecrets) writes() (setCalls, deleteCalls int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.setCalls, s.deleteN
}

// connTestConnector records every dial and either runs fn or fails fast.
type connTestConnector struct {
	mu       sync.Mutex
	connects int
	configs  []sftpfs.Config
	fn       func(ctx context.Context, cfg sftpfs.Config, prompt sftpfs.HostKeyPrompt) (remote.FS, io.Closer, string, error)
}

func (f *connTestConnector) Connect(ctx context.Context, cfg sftpfs.Config, prompt sftpfs.HostKeyPrompt) (remote.FS, io.Closer, string, error) {
	f.mu.Lock()
	f.connects++
	f.configs = append(f.configs, cfg)
	fn := f.fn
	f.mu.Unlock()
	if fn != nil {
		return fn(ctx, cfg, prompt)
	}
	return nil, nil, "", remote.Wrap(remote.KindRefused, "dial", errors.New("test connection refused"))
}

func (f *connTestConnector) calls() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.connects
}

func (f *connTestConnector) lastConfig() sftpfs.Config {
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.configs) == 0 {
		return sftpfs.Config{}
	}
	return f.configs[len(f.configs)-1]
}

type connTestHarness struct {
	t         *testing.T
	dir       string
	cfgPath   string
	a         *app.App
	conn      *connectionUI
	tt        *mgo.Tester
	secrets   *connTestSecrets
	connector *connTestConnector
}

func connTestMount(
	t *testing.T,
	cfg config.Config,
	secrets *connTestSecrets,
	connect func(ctx context.Context, cfg sftpfs.Config, prompt sftpfs.HostKeyPrompt) (remote.FS, io.Closer, string, error),
) *connTestHarness {
	t.Helper()
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	if err := config.Save(cfgPath, cfg); err != nil {
		t.Fatalf("save initial config: %v", err)
	}
	connector := &connTestConnector{fn: connect}
	a, err := app.New(app.Options{
		ConfigPath:     cfgPath,
		KnownHostsPath: filepath.Join(dir, "known_hosts"),
		Secrets:        secrets,
		Connector:      connector,
	})
	if err != nil {
		t.Fatalf("app.New: %v", err)
	}
	h := &connTestHarness{
		t:         t,
		dir:       dir,
		cfgPath:   cfgPath,
		a:         a,
		secrets:   secrets,
		connector: connector,
	}
	tt := mgo.NewTester(func() {
		ctx := mgo.Current()
		a.Attach(ctx.Post, ctx.After)
		installNotices(a, "", true)
		windowID := ""
		if wins := a.BrowserWindows(); len(wins) > 0 {
			windowID = wins[0].ID
		}
		h.conn = newConnectionUI(a, windowID)
		h.conn.Dialogs()
		mgo.OnCleanup(func() { a.Shutdown() })
	}, 900, 560)
	h.tt = tt
	t.Cleanup(func() {
		tt.Close()
		a.Shutdown()
	})
	return h
}

func (h *connTestHarness) openManager() {
	h.t.Helper()
	h.conn.Open.Set(true)
	h.tt.Frame()
	if !h.tt.HasExactText("连接管理") {
		h.t.Fatalf("connection manager did not open; texts: %q", h.tt.Texts())
	}
}

func (h *connTestHarness) rawConfig() string {
	h.t.Helper()
	b, err := os.ReadFile(h.cfgPath)
	if err != nil {
		h.t.Fatalf("read config: %v", err)
	}
	return string(b)
}

func (h *connTestHarness) savedConfig() config.Config {
	h.t.Helper()
	cfg, warning, err := config.Load(h.cfgPath)
	if err != nil || warning != "" {
		h.t.Fatalf("load config: warning=%q err=%v", warning, err)
	}
	return cfg
}

// waitFor pumps frames while background work posts to the main thread. The
// virtual clock advances with each frame; callers only use it for short waits.
func (h *connTestHarness) waitFor(what string, cond func() bool) {
	h.t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		h.tt.Frame()
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			h.t.Fatalf("timed out waiting for %s; texts: %q", what, h.tt.Texts())
		}
		time.Sleep(time.Millisecond)
	}
}

func (h *connTestHarness) field(name string) mgo.AccessInfo {
	h.t.Helper()
	info, ok := h.tt.AccessByRole(mgo.RoleTextField, name)
	if !ok {
		h.t.Fatalf("text field %q not found; access: %v", name, connTestAccessSummary(h.tt))
	}
	return info
}

func (h *connTestHarness) clickField(name string) {
	h.t.Helper()
	info := h.field(name)
	b := info.Bounds
	if b.W <= 0 || b.H <= 0 {
		h.t.Fatalf("text field %q is not visible (bounds %+v); texts: %q", name, b, h.tt.Texts())
	}
	h.tt.ClickAt(b.Center())
}

func (h *connTestHarness) typeInto(name, text string) {
	h.t.Helper()
	h.clickField(name)
	h.tt.Type(text)
}

func (h *connTestHarness) replaceField(name, text string) {
	h.t.Helper()
	h.clickField(name)
	h.tt.Key(mgo.Cmd, mgo.KeyA)
	h.tt.Type(text)
}

// scrollForm scrolls the right-hand form's ScrollView. Positive dy reveals
// lower fields.
func (h *connTestHarness) scrollForm(dy float32) {
	h.t.Helper()
	r, ok := h.tt.Find("连接资料")
	if !ok {
		h.t.Fatalf("form title not found; texts: %q", h.tt.Texts())
	}
	h.tt.Scroll(mgo.Point{X: r.X + r.W/2, Y: r.Y + 150}, 0, dy)
}

func (h *connTestHarness) radioChecked(name string) bool {
	info, ok := h.tt.AccessByRole(mgo.RoleRadio, name)
	return ok && info.Checked
}

func (h *connTestHarness) checkboxChecked(name string) bool {
	info, ok := h.tt.AccessByRole(mgo.RoleCheckBox, name)
	return ok && info.Checked
}

func (h *connTestHarness) button(name string) (mgo.AccessInfo, bool) {
	return h.tt.AccessByRole(mgo.RoleButton, name)
}

func connTestAccessSummary(tt *mgo.Tester) string {
	var parts []string
	for _, info := range tt.AccessAll() {
		parts = append(parts, string(rune(0))+string(info.Role)+":"+info.Name)
	}
	return strings.Join(parts, " | ")
}

func connTestProfile(id, name, host string, port int, username string) config.Connection {
	return config.Connection{
		ID:             id,
		Name:           name,
		Host:           host,
		Port:           port,
		Username:       username,
		AuthMethod:     config.AuthPassword,
		RememberSecret: true,
	}
}

func connTestCheckInsideWindow(t *testing.T, tt *mgo.Tester, info mgo.AccessInfo, what string) {
	t.Helper()
	b := info.Bounds
	c := b.Center()
	if b.W <= 0 || b.H <= 0 || c.X < 0 || c.Y < 0 || c.X >= 900 || c.Y >= 560 {
		t.Errorf("%s is not reachable at 900×560: bounds %+v", what, b)
	}
}

func TestConnParsePort(t *testing.T) {
	valid := map[string]int{
		"22":       22,
		"1":        1,
		"65535":    65535,
		" 2222 ":   2222,
		"\t2222\n": 2222,
	}
	for in, want := range valid {
		got, err := connParsePort(in)
		if err != nil || got != want {
			t.Errorf("connParsePort(%q) = %d, %v; want %d, nil", in, got, err, want)
		}
	}
	invalid := []string{"", "abc", "0", "65536", "-1", "22.0", "1e2", "２２", "22 22"}
	for _, in := range invalid {
		got, err := connParsePort(in)
		if err == nil || got != 0 {
			t.Errorf("connParsePort(%q) = %d, %v; want error", in, got, err)
			continue
		}
		if err.Error() != "端口必须是 1–65535 的数字" {
			t.Errorf("connParsePort(%q) error = %q, want Chinese range message", in, err.Error())
		}
	}
}

func TestConnectionDialogInitialSelectionAndLayout(t *testing.T) {
	cfg := config.Default()
	cfg.LastConnectionID = "a"
	cfg.Connections = []config.Connection{
		connTestProfile("a", "server-a", "10.0.0.5", 2222, "viewer"),
		{
			ID: "b", Name: "", Host: "example.com", Port: 22, Username: "root",
			AuthMethod: config.AuthKey, KeyPath: "/home/root/.ssh/id_ed25519",
			StartPath: "/var/log", RememberSecret: false,
		},
	}
	secrets := newConnTestSecrets()
	pwA, _ := config.SecretKeys("a")
	secrets.put(pwA, "saved-a-password")

	h := connTestMount(t, cfg, secrets, nil)
	h.openManager()

	if h.connector.calls() != 0 {
		t.Fatalf("opening the manager must not connect; connector calls = %d", h.connector.calls())
	}
	for _, want := range []string{
		"连接管理", "已保存的连接", "连接资料", "server-a", "viewer@10.0.0.5:2222",
		"root@example.com:22", "新建连接", "删除连接", "连接", "取消",
	} {
		if !h.tt.HasText(want) {
			t.Errorf("manager is missing %q; texts: %q", want, h.tt.Texts())
		}
	}
	if got := h.field("名称").Value; got != "server-a" {
		t.Errorf("名称 = %q, want server-a", got)
	}
	if got := h.field("主机").Value; got != "10.0.0.5" {
		t.Errorf("主机 = %q, want 10.0.0.5", got)
	}
	if got := h.field("端口").Value; got != "2222" {
		t.Errorf("端口 = %q, want 2222", got)
	}
	if got := h.field("用户名").Value; got != "viewer" {
		t.Errorf("用户名 = %q, want viewer", got)
	}
	pw := h.field("密码")
	if !pw.Password {
		t.Errorf("密码 field must be masked")
	}
	if pw.Value != "" {
		t.Errorf("密码 field must start empty for a saved profile, got %q", pw.Value)
	}
	if pw.Placeholder != "已保存，留空沿用" {
		t.Errorf("密码 placeholder = %q, want 已保存，留空沿用", pw.Placeholder)
	}
	if !h.radioChecked("密码") || h.radioChecked("私钥文件") {
		t.Errorf("密码 radio should be selected: 密码=%v 私钥文件=%v", h.radioChecked("密码"), h.radioChecked("私钥文件"))
	}
	if !h.checkboxChecked("记住密码/口令") {
		t.Errorf("记住密码/口令 should follow the profile's RememberSecret=true")
	}

	// Main actions must be visible and enabled at the minimum window size.
	for _, name := range []string{"连接", "取消", "删除连接"} {
		info, ok := h.button(name)
		if !ok {
			t.Fatalf("button %q not found in the accessibility tree", name)
		}
		if info.Disabled {
			t.Errorf("button %q should be enabled while disconnected", name)
		}
		connTestCheckInsideWindow(t, h.tt, info, "button "+name)
	}

	// Tab must reach the primary action inside the modal without leaving it.
	reached := h.tt.Focused("连接")
	for i := 0; i < 48 && !reached; i++ {
		h.tt.Key(0, mgo.KeyTab)
		reached = h.tt.Focused("连接")
	}
	if !reached {
		t.Errorf("Tab did not reach the 连接 button")
	}

	for _, issue := range h.tt.Untracked() {
		t.Errorf("untracked read: %s", issue)
	}
	for _, issue := range h.tt.OwnedWrites() {
		t.Errorf("owned write: %s", issue)
	}
	for _, issue := range h.tt.StaticEffects() {
		t.Errorf("static effect: %s", issue)
	}
}

func TestConnectionDialogNewBlankCancelDiscardsDraft(t *testing.T) {
	cfg := config.Default()
	cfg.LastConnectionID = "a"
	cfg.Connections = []config.Connection{connTestProfile("a", "server-a", "10.0.0.5", 2222, "viewer")}
	secrets := newConnTestSecrets()
	pwA, _ := config.SecretKeys("a")
	secrets.put(pwA, "saved-a-password")

	h := connTestMount(t, cfg, secrets, nil)
	before := h.rawConfig()
	h.openManager()

	h.tt.Click("新建连接")
	if h.conn.editingID.Peek() != "" {
		t.Errorf("新建连接 left editingID = %q", h.conn.editingID.Peek())
	}
	if _, ok := h.button("删除连接"); ok {
		t.Errorf("删除连接 must be hidden for a new connection")
	}
	for name, want := range map[string]string{"名称": "", "主机": "", "端口": "22", "用户名": ""} {
		if got := h.field(name).Value; got != want {
			t.Errorf("%s = %q after 新建连接, want %q", name, got, want)
		}
	}
	pw := h.field("密码")
	if pw.Value != "" || pw.Placeholder != "请输入密码" || !pw.Password {
		t.Errorf("密码 field after 新建连接: value=%q placeholder=%q password=%v", pw.Value, pw.Placeholder, pw.Password)
	}
	if !h.radioChecked("密码") {
		t.Errorf("new draft should use password auth")
	}
	if !h.checkboxChecked("记住密码/口令") {
		t.Errorf("new draft should remember secrets by default")
	}

	h.typeInto("主机", "unsaved.example")
	h.typeInto("用户名", "nobody")
	h.typeInto("密码", "cancel-secret-marker")
	if got := h.conn.password.Peek(); got != "cancel-secret-marker" {
		t.Fatalf("password draft = %q, want typed marker", got)
	}

	// Editing the local draft must never touch config.json or Secrets.
	if got := h.rawConfig(); got != before {
		t.Errorf("draft edits changed config.json before submit")
	}
	if strings.Contains(h.rawConfig(), "cancel-secret-marker") {
		t.Errorf("config.json leaked a password")
	}
	if setCalls, _ := secrets.writes(); setCalls != 0 {
		t.Errorf("draft edits wrote secrets: setCalls=%d", setCalls)
	}

	// Escape closes the manager and discards the draft.
	h.tt.Key(0, mgo.KeyEscape)
	if h.conn.Open.Peek() {
		t.Errorf("Escape did not close the connection manager")
	}
	if h.tt.HasText("连接资料") {
		t.Errorf("manager still shows after Escape")
	}
	if h.conn.password.Peek() != "" || h.conn.keyPassphrase.Peek() != "" {
		t.Errorf("typed secrets were kept after closing: password=%q passphrase=%q", h.conn.password.Peek(), h.conn.keyPassphrase.Peek())
	}
	if h.rawConfig() != before {
		t.Errorf("Escape changed config.json")
	}
	if strings.Contains(h.rawConfig(), "cancel-secret-marker") || strings.Contains(h.rawConfig(), "unsaved.example") {
		t.Errorf("Escape persisted draft fields into config.json")
	}
	if setCalls, _ := secrets.writes(); setCalls != 0 {
		t.Errorf("Escape wrote secrets: setCalls=%d", setCalls)
	}
	if v, ok := secrets.value(pwA); !ok || v != "saved-a-password" {
		t.Errorf("Escape changed the stored password: %q, %v", v, ok)
	}
	if h.connector.calls() != 0 {
		t.Errorf("Escape must not connect; calls=%d", h.connector.calls())
	}

	// Reopening resets to the last used saved connection, not the discarded draft.
	h.openManager()
	if got := h.field("名称").Value; got != "server-a" {
		t.Errorf("reopened 名称 = %q, want server-a", got)
	}
	if got := h.field("主机").Value; got != "10.0.0.5" {
		t.Errorf("reopened 主机 = %q, want 10.0.0.5", got)
	}
	if got := h.field("密码").Placeholder; got != "已保存，留空沿用" {
		t.Errorf("reopened 密码 placeholder = %q, want saved marker", got)
	}
	if got := h.field("密码").Value; got != "" {
		t.Errorf("reopened 密码 value = %q, want empty", got)
	}

	// The 取消 button behaves like Escape: closes and saves nothing.
	h.tt.Click("新建连接")
	h.typeInto("名称", "scratch-name")
	h.typeInto("主机", "scratch.example")
	h.tt.Click("取消")
	if h.conn.Open.Peek() || h.tt.HasText("连接资料") {
		t.Errorf("取消 did not close the manager")
	}
	if h.rawConfig() != before {
		t.Errorf("取消 changed config.json")
	}
	if h.connector.calls() != 0 {
		t.Errorf("取消 must not connect; calls=%d", h.connector.calls())
	}
	h.openManager()
	if got := h.field("名称").Value; got != "server-a" {
		t.Errorf("after 取消, reopened 名称 = %q, want server-a", got)
	}
}

func TestConnectionDialogCreatePasswordConnection(t *testing.T) {
	secrets := newConnTestSecrets()
	h := connTestMount(t, config.Default(), secrets, nil)
	before := h.rawConfig()
	h.openManager()

	if !h.tt.HasExactText("暂无已保存的连接") {
		t.Errorf("empty profile list should show 暂无已保存的连接; texts: %q", h.tt.Texts())
	}
	if _, ok := h.button("删除连接"); ok {
		t.Errorf("删除连接 must be hidden for a blank new draft")
	}
	if h.field("端口").Value != "22" {
		t.Errorf("default port = %q, want 22", h.field("端口").Value)
	}

	h.typeInto("名称", "prod-box")
	h.typeInto("主机", "srv.example.test")
	h.replaceField("端口", "2222")
	h.typeInto("用户名", "alice")
	pw := h.field("密码")
	if !pw.Password || pw.Placeholder != "请输入密码" {
		t.Errorf("new password field: password=%v placeholder=%q", pw.Password, pw.Placeholder)
	}
	h.typeInto("密码", "pw-marker-123")

	if h.rawConfig() != before {
		t.Errorf("typing in the form changed config.json before 连接")
	}
	if setCalls, _ := secrets.writes(); setCalls != 0 {
		t.Errorf("typing in the form wrote secrets: setCalls=%d", setCalls)
	}

	h.tt.Click("连接")

	if h.conn.Open.Peek() || h.tt.HasText("连接资料") {
		t.Errorf("successful 连接 should close the manager")
	}
	cfg := h.savedConfig()
	if len(cfg.Connections) != 1 {
		t.Fatalf("saved %d connections, want 1: %+v", len(cfg.Connections), cfg.Connections)
	}
	profile := cfg.Connections[0]
	if profile.ID == "" || cfg.LastConnectionID != profile.ID {
		t.Errorf("profile ID=%q, LastConnectionID=%q", profile.ID, cfg.LastConnectionID)
	}
	if profile.Name != "prod-box" || profile.Host != "srv.example.test" || profile.Port != 2222 ||
		profile.Username != "alice" || profile.AuthMethod != config.AuthPassword || !profile.RememberSecret {
		t.Errorf("unexpected saved profile: %+v", profile)
	}
	raw := h.rawConfig()
	if strings.Contains(raw, "pw-marker-123") {
		t.Errorf("config.json contains the password")
	}
	pwKey, ppKey := config.SecretKeys(profile.ID)
	if v, ok := secrets.value(pwKey); !ok || v != "pw-marker-123" {
		t.Errorf("saved password = %q, %v; want marker", v, ok)
	}
	if _, ok := secrets.value(ppKey); ok {
		t.Errorf("password auth should not store a passphrase")
	}

	h.waitFor("connector call", func() bool { return h.connector.calls() == 1 })
	h.waitFor("phase disconnected", func() bool { return h.a.Phase.Peek() == app.PhaseDisconnected })
	got := h.connector.lastConfig()
	if got.Host != "srv.example.test" || got.Port != 2222 || got.Username != "alice" ||
		got.AuthMethod != config.AuthPassword || got.Password != "pw-marker-123" {
		t.Errorf("connector config = %+v", got)
	}
	if got.KnownHostsPath != filepath.Join(h.dir, "known_hosts") {
		t.Errorf("KnownHostsPath = %q", got.KnownHostsPath)
	}
	if h.conn.password.Peek() != "" {
		t.Errorf("password draft was not cleared after closing: %q", h.conn.password.Peek())
	}
	if h.tt.HasText("pw-marker-123") {
		t.Errorf("typed password appears in visible texts")
	}
}

func TestConnectionDialogValidationKeepsDraft(t *testing.T) {
	secrets := newConnTestSecrets()
	h := connTestMount(t, config.Default(), secrets, nil)
	before := h.rawConfig()
	h.openManager()

	h.tt.Click("连接")
	if !h.tt.HasExactText("请输入主机地址") {
		t.Errorf("empty host should show 请输入主机地址; texts: %q", h.tt.Texts())
	}
	if !h.conn.Open.Peek() || !h.tt.HasText("连接资料") {
		t.Errorf("dialog should stay open after a validation error")
	}
	if strings.Contains(h.rawConfig(), "srv.example.test") || len(h.savedConfig().Connections) != 0 {
		t.Errorf("failed validation saved a connection")
	}

	h.typeInto("主机", "srv.example.test")
	h.replaceField("端口", "not-a-port")
	h.tt.Click("连接")
	if !h.tt.HasExactText("端口必须是 1–65535 的数字") {
		t.Errorf("bad port should show the local Chinese error; texts: %q", h.tt.Texts())
	}
	if got := h.field("主机").Value; got != "srv.example.test" {
		t.Errorf("draft lost host after bad port: %q", got)
	}
	if got := h.field("端口").Value; got != "not-a-port" {
		t.Errorf("draft should keep the invalid port text for editing, got %q", got)
	}
	if h.connector.calls() != 0 || h.conn.savedPassword.Peek() {
		t.Errorf("invalid port must not reach the app: calls=%d savedPassword=%v", h.connector.calls(), h.conn.savedPassword.Peek())
	}

	for _, bad := range []string{"0", "65536", "-1"} {
		h.replaceField("端口", bad)
		h.tt.Click("连接")
		if !h.tt.HasExactText("端口必须是 1–65535 的数字") {
			t.Errorf("port %q should show the range error; texts: %q", bad, h.tt.Texts())
		}
		if len(h.savedConfig().Connections) != 0 {
			t.Errorf("port %q must not save a profile", bad)
		}
	}

	h.replaceField("端口", "22")
	h.typeInto("用户名", "bob")
	h.tt.Click("连接")
	if !h.tt.HasExactText("请输入密码") {
		t.Errorf("missing password should show the app's error; texts: %q", h.tt.Texts())
	}
	if !h.conn.Open.Peek() || h.tt.HasText("凭据未保存") {
		t.Errorf("missing password should leave the dialog open without a credential warning")
	}
	if len(h.savedConfig().Connections) != 0 || h.connector.calls() != 0 {
		t.Errorf("missing password must not save or connect")
	}

	h.scrollForm(240)
	h.typeInto("密码", "good-pass")
	h.tt.Click("连接")
	if h.conn.Open.Peek() {
		t.Errorf("valid draft should close the manager")
	}
	if len(h.savedConfig().Connections) != 1 {
		t.Errorf("valid draft saved %d connections, want 1", len(h.savedConfig().Connections))
	}
	if h.rawConfig() == before {
		t.Errorf("submit did not update config.json")
	}
	h.waitFor("connector call", func() bool { return h.connector.calls() == 1 })
	if got := h.connector.lastConfig().Password; got != "good-pass" {
		t.Errorf("connector password = %q, want good-pass", got)
	}
	if strings.Contains(h.rawConfig(), "good-pass") {
		t.Errorf("config.json leaked the password")
	}
}

func TestConnectionDialogReusesSavedPassword(t *testing.T) {
	cfg := config.Default()
	cfg.LastConnectionID = "a"
	cfg.Connections = []config.Connection{connTestProfile("a", "server-a", "10.0.0.5", 22, "viewer")}
	secrets := newConnTestSecrets()
	pwKey, _ := config.SecretKeys("a")
	secrets.put(pwKey, "stored-secret")

	h := connTestMount(t, cfg, secrets, nil)
	h.openManager()
	pw := h.field("密码")
	if pw.Placeholder != "已保存，留空沿用" || pw.Value != "" {
		t.Fatalf("saved password placeholder: %q value=%q", pw.Placeholder, pw.Value)
	}
	h.tt.Click("连接")
	if h.conn.Open.Peek() {
		t.Errorf("reusing a saved password should connect and close the manager")
	}
	h.waitFor("connector call", func() bool { return h.connector.calls() == 1 })
	if got := h.connector.lastConfig().Password; got != "stored-secret" {
		t.Errorf("connector password = %q, want stored-secret", got)
	}
	if v, ok := secrets.value(pwKey); !ok || v != "stored-secret" {
		t.Errorf("saved password changed after reuse: %q, %v", v, ok)
	}
	cfgAfter := h.savedConfig()
	if len(cfgAfter.Connections) != 1 || cfgAfter.Connections[0].ID != "a" {
		t.Errorf("reuse should update in place, got %+v", cfgAfter.Connections)
	}
	if strings.Contains(h.rawConfig(), "stored-secret") {
		t.Errorf("config.json leaked the stored password")
	}
}

func TestConnectionDialogCredentialSaveWarning(t *testing.T) {
	secrets := newConnTestSecrets()
	secrets.setErr = errors.New("credential manager unavailable")
	h := connTestMount(t, config.Default(), secrets, nil)
	h.openManager()

	h.typeInto("主机", "warn.example")
	h.typeInto("用户名", "u")
	h.typeInto("密码", "memory-only-pass")
	h.tt.Click("连接")

	if h.conn.Open.Peek() {
		t.Errorf("connection should still start and close the manager when only saving the credential failed")
	}
	if !h.tt.HasText("凭据未保存，本次仍可使用") {
		h.tt.Frame()
	}
	if !h.tt.HasText("凭据未保存，本次仍可使用") {
		t.Errorf("missing credential warning toast; texts: %q", h.tt.Texts())
	}
	cfg := h.savedConfig()
	if len(cfg.Connections) != 1 {
		t.Fatalf("profile was not saved on credential warning: %+v", cfg.Connections)
	}
	pwKey, _ := config.SecretKeys(cfg.Connections[0].ID)
	if _, ok := secrets.value(pwKey); ok {
		t.Errorf("secret store should not contain the password after a failed Set")
	}
	h.waitFor("connector call", func() bool { return h.connector.calls() == 1 })
	if got := h.connector.lastConfig().Password; got != "memory-only-pass" {
		t.Errorf("this session should still use the typed password, got %q", got)
	}
}

func TestConnectionDialogRememberUnchecked(t *testing.T) {
	secrets := newConnTestSecrets()
	h := connTestMount(t, config.Default(), secrets, nil)
	h.openManager()

	h.typeInto("主机", "nosave.example")
	h.typeInto("用户名", "u")
	h.typeInto("密码", "one-time-pass")
	h.scrollForm(260)
	if err := h.tt.Click("记住密码/口令"); err != nil {
		t.Fatalf("click 记住密码/口令: %v", err)
	}
	if h.checkboxChecked("记住密码/口令") {
		t.Fatalf("clicking 记住密码/口令 did not uncheck it")
	}
	h.tt.Click("连接")
	if h.conn.Open.Peek() {
		t.Fatalf("dialog should close after connecting")
	}
	cfg := h.savedConfig()
	if len(cfg.Connections) != 1 {
		t.Fatalf("saved %d connections, want 1", len(cfg.Connections))
	}
	profile := cfg.Connections[0]
	if profile.RememberSecret {
		t.Errorf("RememberSecret should be false")
	}
	h.waitFor("connector call", func() bool { return h.connector.calls() == 1 })
	if got := h.connector.lastConfig().Password; got != "one-time-pass" {
		t.Errorf("in-memory password = %q, want one-time-pass", got)
	}
	if secrets.len() != 0 {
		var keys []string
		secrets.mu.Lock()
		for k := range secrets.data {
			keys = append(keys, k)
		}
		secrets.mu.Unlock()
		t.Errorf("unchecked remember wrote secrets: %v", keys)
	}
	if strings.Contains(h.rawConfig(), "one-time-pass") {
		t.Errorf("config.json leaked the password")
	}
	h.waitFor("phase disconnected", func() bool { return h.a.Phase.Peek() == app.PhaseDisconnected })

	h.openManager()
	if got := h.field("密码").Placeholder; got != "请输入密码" {
		t.Errorf("after unchecked remember, placeholder = %q, want 请输入密码", got)
	}
	if h.checkboxChecked("记住密码/口令") {
		t.Errorf("reopened unchecked profile should show remember unchecked")
	}
	if got := h.field("密码").Value; got != "" {
		t.Errorf("reopened password field must be empty, got %q", got)
	}
}

func TestConnectionDialogKeyAuth(t *testing.T) {
	secrets := newConnTestSecrets()
	keyDir := t.TempDir()
	keyFile := filepath.Join(keyDir, "id_ed25519")
	if err := os.WriteFile(keyFile, []byte("-----BEGIN OPENSSH PRIVATE KEY-----\ndummy key for validation\n-----END OPENSSH PRIVATE KEY-----\n"), 0o600); err != nil {
		t.Fatalf("write dummy key: %v", err)
	}
	h := connTestMount(t, config.Default(), secrets, nil)
	h.openManager()

	if _, ok := h.tt.AccessByRole(mgo.RoleTextField, "密码"); !ok {
		t.Fatalf("password field should show for password auth")
	}
	h.tt.Click("私钥文件")
	if !h.radioChecked("私钥文件") || h.radioChecked("密码") {
		t.Fatalf("key auth radio should be selected: 私钥文件=%v 密码=%v", h.radioChecked("私钥文件"), h.radioChecked("密码"))
	}
	if _, ok := h.tt.AccessByRole(mgo.RoleTextField, "密码"); ok {
		t.Errorf("password field should be hidden for key auth")
	}
	keyField := h.field("私钥文件")
	if keyField.Password || keyField.Value != "" {
		t.Errorf("key path field: password=%v value=%q", keyField.Password, keyField.Value)
	}
	if _, ok := h.button("浏览…"); !ok {
		t.Errorf("浏览… button is missing in key auth mode")
	}
	pass := h.field("私钥口令（可选）")
	if !pass.Password || pass.Placeholder != "私钥无口令时留空" || pass.Value != "" {
		t.Errorf("unsaved passphrase field: password=%v placeholder=%q value=%q", pass.Password, pass.Placeholder, pass.Value)
	}

	h.typeInto("主机", "key.example")
	h.typeInto("用户名", "keyuser")
	h.typeInto("私钥文件", keyFile)
	h.scrollForm(220)
	h.typeInto("私钥口令（可选）", "pp-marker-456")
	if got := h.conn.keyPassphrase.Peek(); got != "pp-marker-456" {
		t.Fatalf("key passphrase draft = %q", got)
	}
	if strings.Contains(h.rawConfig(), "pp-marker-456") {
		t.Errorf("config.json leaked the passphrase before submit")
	}
	h.tt.Click("连接")
	if h.conn.Open.Peek() {
		t.Fatalf("key connection should close the manager")
	}
	cfg := h.savedConfig()
	if len(cfg.Connections) != 1 {
		t.Fatalf("saved %d connections, want 1", len(cfg.Connections))
	}
	profile := cfg.Connections[0]
	if profile.AuthMethod != config.AuthKey || profile.KeyPath != keyFile || !profile.RememberSecret {
		t.Errorf("unexpected saved key profile: %+v", profile)
	}
	pwKey, ppKey := config.SecretKeys(profile.ID)
	if _, ok := secrets.value(pwKey); ok {
		t.Errorf("key auth should not store a password")
	}
	if v, ok := secrets.value(ppKey); !ok || v != "pp-marker-456" {
		t.Errorf("saved passphrase = %q, %v", v, ok)
	}
	raw := h.rawConfig()
	if strings.Contains(raw, "pp-marker-456") || strings.Contains(raw, "dummy key for validation") {
		t.Errorf("config.json leaked key material or passphrase")
	}
	h.waitFor("connector call", func() bool { return h.connector.calls() == 1 })
	got := h.connector.lastConfig()
	if got.AuthMethod != config.AuthKey || got.KeyPath != keyFile || got.KeyPassphrase != "pp-marker-456" || got.Password != "" {
		t.Errorf("connector key config = %+v", got)
	}
	h.waitFor("phase disconnected", func() bool { return h.a.Phase.Peek() == app.PhaseDisconnected })

	// Reopening selects the saved key profile: blank passphrase reuses the
	// stored one, and the placeholder says so.
	h.openManager()
	if !h.radioChecked("私钥文件") || h.radioChecked("密码") {
		t.Errorf("reopened profile should use key auth")
	}
	if got := h.field("私钥文件").Value; got != keyFile {
		t.Errorf("reopened 私钥文件 = %q, want %q", got, keyFile)
	}
	pass2 := h.field("私钥口令（可选）")
	if pass2.Value != "" || pass2.Placeholder != "已保存，留空沿用" || !pass2.Password {
		t.Errorf("reopened passphrase: value=%q placeholder=%q password=%v", pass2.Value, pass2.Placeholder, pass2.Password)
	}
	h.tt.Click("连接")
	if h.conn.Open.Peek() {
		t.Fatalf("reusing a saved passphrase should connect and close")
	}
	h.waitFor("second connector call", func() bool { return h.connector.calls() == 2 })
	if got := h.connector.lastConfig().KeyPassphrase; got != "pp-marker-456" {
		t.Errorf("reused passphrase = %q, want pp-marker-456", got)
	}
	if len(h.savedConfig().Connections) != 1 {
		t.Errorf("editing/reusing should not duplicate the profile")
	}
}

func TestConnectionDialogSelectSavedAndDelete(t *testing.T) {
	cfg := config.Default()
	cfg.LastConnectionID = "a"
	b := connTestProfile("b", "server-b", "b.example", 2200, "root")
	b.StartPath = "/srv"
	cfg.Connections = []config.Connection{
		connTestProfile("a", "server-a", "a.example", 22, "viewer"),
		b,
	}
	secrets := newConnTestSecrets()
	pwA, ppA := config.SecretKeys("a")
	pwB, ppB := config.SecretKeys("b")
	secrets.put(pwA, "pw-a")
	secrets.put(ppA, "pp-a-stale")
	secrets.put(pwB, "pw-b")

	h := connTestMount(t, cfg, secrets, nil)
	h.openManager()

	if got := h.field("名称").Value; got != "server-a" {
		t.Fatalf("initial selection = %q, want server-a", got)
	}
	// Select another saved row: the form follows it, secrets stay blank.
	h.tt.Click("server-b")
	if got := h.conn.editingID.Peek(); got != "b" {
		t.Errorf("editingID after selecting server-b = %q", got)
	}
	for name, want := range map[string]string{"名称": "server-b", "主机": "b.example", "端口": "2200", "用户名": "root"} {
		if got := h.field(name).Value; got != want {
			t.Errorf("%s after selecting server-b = %q, want %q", name, got, want)
		}
	}
	if got := h.field("密码"); got.Value != "" || got.Placeholder != "已保存，留空沿用" {
		t.Errorf("server-b password field: value=%q placeholder=%q", got.Value, got.Placeholder)
	}
	if !h.checkboxChecked("记住密码/口令") {
		t.Errorf("server-b should keep RememberSecret checked")
	}

	// Edit and connect: the profile is updated in place. Because the target
	// host changed, the old host's saved password is not reused; the user
	// types the new target's password (app-side P1-7 rule).
	h.replaceField("主机", "changed.example")
	h.replaceField("密码", "pw-b-new")
	h.tt.Click("连接")
	if h.conn.Open.Peek() {
		t.Fatalf("connect after editing should close the manager")
	}
	cfgAfter := h.savedConfig()
	if len(cfgAfter.Connections) != 2 {
		t.Fatalf("editing should not append; got %d connections: %+v", len(cfgAfter.Connections), cfgAfter.Connections)
	}
	if cfgAfter.LastConnectionID != "b" {
		t.Errorf("LastConnectionID = %q, want b", cfgAfter.LastConnectionID)
	}
	for _, p := range cfgAfter.Connections {
		switch p.ID {
		case "a":
			if p.Host != "a.example" || p.Name != "server-a" {
				t.Errorf("profile a was modified: %+v", p)
			}
		case "b":
			if p.Host != "changed.example" || p.Name != "server-b" || p.StartPath != "/srv" || p.Port != 2200 {
				t.Errorf("profile b was not updated correctly: %+v", p)
			}
		default:
			t.Errorf("unexpected profile %+v", p)
		}
	}
	h.waitFor("connector call", func() bool { return h.connector.calls() == 1 })
	if got := h.connector.lastConfig(); got.Host != "changed.example" || got.Password != "pw-b-new" {
		t.Errorf("connector config after edit = %+v", got)
	}
	if v, ok := secrets.value(pwB); !ok || v != "pw-b-new" {
		t.Errorf("saved password for b changed: %q, %v", v, ok)
	}
	h.waitFor("phase disconnected", func() bool { return h.a.Phase.Peek() == app.PhaseDisconnected })

	h.openManager()
	if got := h.field("主机").Value; got != "changed.example" {
		t.Errorf("reopened host = %q, want changed.example", got)
	}

	// Delete asks first and does nothing until confirmed.
	h.tt.Click("删除连接")
	if !h.tt.HasExactText("删除连接“server-b”及其已保存凭据？") {
		t.Errorf("missing inline delete confirmation; texts: %q", h.tt.Texts())
	}
	if len(h.savedConfig().Connections) != 2 {
		t.Fatalf("clicking 删除连接 deleted before confirmation")
	}
	if _, ok := secrets.value(pwB); !ok {
		t.Errorf("clicking 删除连接 removed credentials before confirmation")
	}
	// Canceling the confirmation keeps the dialog and the profile.
	h.tt.Click("取消")
	if h.tt.HasText("删除连接“server-b”") {
		t.Errorf("confirming 取消 should hide the inline confirmation")
	}
	if !h.tt.HasText("连接资料") || h.conn.editingID.Peek() != "b" {
		t.Errorf("canceling the delete confirmation should keep the manager open on b")
	}
	if len(h.savedConfig().Connections) != 2 {
		t.Errorf("canceling the delete confirmation removed a profile")
	}

	h.tt.Click("删除连接")
	h.tt.Click("确认删除")
	cfgAfter = h.savedConfig()
	if len(cfgAfter.Connections) != 1 || cfgAfter.Connections[0].ID != "a" {
		t.Fatalf("after deleting b, connections = %+v", cfgAfter.Connections)
	}
	if cfgAfter.LastConnectionID != "" {
		t.Errorf("deleting the last connection should clear LastConnectionID, got %q", cfgAfter.LastConnectionID)
	}
	for _, key := range []string{pwB, ppB} {
		if _, ok := secrets.value(key); ok {
			t.Errorf("secret %q was not deleted", key)
		}
	}
	if v, ok := secrets.value(pwA); !ok || v != "pw-a" {
		t.Errorf("deleting b touched a's secret: %q, %v", v, ok)
	}
	// Default draft after deletion: no last connection remains, so blank new.
	if h.conn.editingID.Peek() != "" || h.conn.savedPassword.Peek() || h.conn.savedPassphrase.Peek() {
		t.Errorf("after delete expected blank draft, editingID=%q savedPassword=%v savedPassphrase=%v",
			h.conn.editingID.Peek(), h.conn.savedPassword.Peek(), h.conn.savedPassphrase.Peek())
	}
	if got := h.field("主机").Value; got != "" {
		t.Errorf("after delete host = %q, want empty new draft", got)
	}
	if got := h.field("端口").Value; got != "22" {
		t.Errorf("after delete port = %q, want 22", got)
	}
	if _, ok := h.button("删除连接"); ok {
		t.Errorf("删除连接 should be hidden on the blank draft after delete")
	}
	if !h.tt.HasText("server-a") || !h.tt.HasText("连接资料") {
		t.Errorf("deleting b should keep the manager open with server-a listed")
	}

	// Selecting the remaining profile and confirming again empties the list.
	h.tt.Click("server-a")
	if h.conn.editingID.Peek() != "a" {
		t.Fatalf("selecting server-a failed: editingID=%q", h.conn.editingID.Peek())
	}
	h.tt.Click("删除连接")
	if !h.tt.HasExactText("删除连接“server-a”及其已保存凭据？") {
		t.Errorf("missing confirmation for server-a; texts: %q", h.tt.Texts())
	}
	h.tt.Click("确认删除")
	cfgAfter = h.savedConfig()
	if len(cfgAfter.Connections) != 0 {
		t.Errorf("connections after deleting all = %+v", cfgAfter.Connections)
	}
	for _, key := range []string{pwA, ppA} {
		if _, ok := secrets.value(key); ok {
			t.Errorf("secret %q was not deleted", key)
		}
	}
	if !h.tt.HasExactText("暂无已保存的连接") {
		t.Errorf("empty list should show 暂无已保存的连接; texts: %q", h.tt.Texts())
	}
	if !h.tt.HasText("连接资料") {
		t.Errorf("deleting the last profile should leave the manager open on a new draft")
	}
	if h.conn.editingID.Peek() != "" || h.field("主机").Value != "" {
		t.Errorf("new draft expected after deleting the last profile")
	}
}

func TestConnectionDialogDisabledWhileNotDisconnected(t *testing.T) {
	cfg := config.Default()
	cfg.LastConnectionID = "a"
	cfg.Connections = []config.Connection{connTestProfile("a", "server-a", "a.example", 22, "viewer")}
	secrets := newConnTestSecrets()
	pwA, _ := config.SecretKeys("a")
	secrets.put(pwA, "pw-a")

	h := connTestMount(t, cfg, secrets, nil)
	h.openManager()
	h.a.Phase.Set(app.PhaseConnected)
	h.tt.Frame()

	if !h.tt.HasText("请先断开连接") {
		t.Errorf("connected phase should show 请先断开连接; texts: %q", h.tt.Texts())
	}
	connectInfo, ok := h.button("连接")
	if !ok || !connectInfo.Disabled {
		t.Errorf("连接 should be disabled while connected: ok=%v disabled=%v", ok, connectInfo.Disabled)
	}
	deleteInfo, ok := h.button("删除连接")
	if !ok || !deleteInfo.Disabled {
		t.Errorf("删除连接 should be disabled while connected: ok=%v disabled=%v", ok, deleteInfo.Disabled)
	}
	cancelInfo, ok := h.button("取消")
	if !ok || cancelInfo.Disabled {
		t.Errorf("取消 should stay enabled while connected: ok=%v disabled=%v", ok, cancelInfo.Disabled)
	}

	// Pressing the disabled buttons does nothing.
	h.tt.ClickAt(deleteInfo.Bounds.Center())
	h.tt.ClickAt(connectInfo.Bounds.Center())
	if h.conn.confirmDelete.Peek() || h.tt.HasText("删除连接“server-a”") {
		t.Errorf("disabled 删除连接 should not show the confirmation")
	}
	if len(h.savedConfig().Connections) != 1 || h.connector.calls() != 0 || h.conn.formError.Peek() != "" {
		t.Errorf("disabled actions had an effect: connections=%d calls=%d error=%q",
			len(h.savedConfig().Connections), h.connector.calls(), h.conn.formError.Peek())
	}
	if !h.conn.Open.Peek() {
		t.Errorf("manager should still be open")
	}

	h.tt.Click("取消")
	if h.conn.Open.Peek() {
		t.Errorf("取消 should close the manager even while connected")
	}
	h.a.Phase.Set(app.PhaseDisconnected)
	h.tt.Frame()
	h.openManager()
	connectInfo, ok = h.button("连接")
	if !ok || connectInfo.Disabled {
		t.Errorf("连接 should re-enable when disconnected")
	}
	if h.tt.HasText("请先断开连接") {
		t.Errorf("hint should disappear when disconnected")
	}
}

type connTestHostResult struct {
	trusted bool
	err     error
}

const (
	connTestHostPort      = "node.example.test:2222"
	connTestHostAlgorithm = "ssh-ed25519"
	connTestFingerprint   = "SHA256:abcdefghijklmnopqrstuvwxyz0123456789ABCDEFG"
)

func connTestPromptConnector(results chan<- connTestHostResult) func(ctx context.Context, cfg sftpfs.Config, prompt sftpfs.HostKeyPrompt) (remote.FS, io.Closer, string, error) {
	return func(ctx context.Context, cfg sftpfs.Config, prompt sftpfs.HostKeyPrompt) (remote.FS, io.Closer, string, error) {
		trusted, err := prompt(ctx, sftpfs.HostKeyInfo{
			Host:        "node.example.test",
			Port:        2222,
			Algorithm:   connTestHostAlgorithm,
			Fingerprint: connTestFingerprint,
		})
		select {
		case results <- connTestHostResult{trusted: trusted, err: err}:
		default:
		}
		if err != nil {
			return nil, nil, "", err
		}
		if !trusted {
			return nil, nil, "", remote.Wrap(remote.KindHostKeyUnknown, "hostkey", errors.New("host key rejected"))
		}
		return nil, nil, "", remote.Wrap(remote.KindAuth, "auth", errors.New("stop after trust"))
	}
}

func connTestRecvResult(t *testing.T, ch <-chan connTestHostResult) connTestHostResult {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(3 * time.Second):
		t.Fatalf("timed out waiting for the host-key prompt to be answered")
		return connTestHostResult{}
	}
}

func connTestStartHostPrompt(t *testing.T, results chan connTestHostResult) *connTestHarness {
	t.Helper()
	h := connTestMount(t, config.Default(), newConnTestSecrets(), connTestPromptConnector(results))
	_, err := h.a.SubmitConnection(app.ConnectionInput{
		Host: "node.example.test", Port: 2222, Username: "tester",
		AuthMethod: config.AuthPassword, Password: "prompt-pw", RememberSecret: false,
	})
	if err != nil {
		t.Fatalf("SubmitConnection: %v", err)
	}
	h.waitFor("host-key dialog", func() bool {
		return h.conn.hostOpen.Peek() && h.tt.HasExactText("首次连接此主机")
	})
	if h.conn.hostReq.Peek() == nil {
		t.Fatalf("hostReq is nil while the host-key dialog is open")
	}
	if h.a.PendingHostKey.Peek() == nil {
		t.Fatalf("PendingHostKey is nil while the host-key dialog is open")
	}
	for _, want := range []string{
		"首次连接此主机",
		"无法确认此主机的真实性。请核对下面的指纹后再决定是否信任。",
		connTestHostPort, connTestHostAlgorithm, connTestFingerprint,
		"信任后，此主机的密钥将记录到应用的 known_hosts；如果指纹不一致，之后连接会被拒绝。",
		"取消", "信任并连接",
	} {
		if !h.tt.HasText(want) {
			t.Errorf("host-key dialog is missing %q; texts: %q", want, h.tt.Texts())
		}
	}
	if h.tt.HasText("仍然连接") || h.tt.HasText("仍要连接") {
		t.Errorf("host-key dialog must not offer a way to bypass a key mismatch")
	}
	return h
}

func connTestExpectClosedAfterDecision(t *testing.T, h *connTestHarness, trusted bool) {
	t.Helper()
	if h.conn.hostOpen.Peek() {
		t.Errorf("hostOpen should be false after the decision")
	}
	if h.a.PendingHostKey.Peek() != nil {
		t.Errorf("PendingHostKey should be cleared after the decision")
	}
	if h.tt.HasExactText("首次连接此主机") || h.tt.HasText("信任并连接") {
		t.Errorf("host-key dialog should be closed after the decision; texts: %q", h.tt.Texts())
	}
	h.waitFor("phase disconnected", func() bool { return h.a.Phase.Peek() == app.PhaseDisconnected })
	if trusted {
		return
	}
	// A rejected or canceled host key ends quietly, like the app's failConnect.
	if banner := h.a.Banner.Peek(); banner != nil {
		t.Errorf("declining the host key should not leave an error banner, got %+v", banner)
	}
}

func TestHostKeyDialogTrust(t *testing.T) {
	results := make(chan connTestHostResult, 4)
	h := connTestStartHostPrompt(t, results)

	info, ok := h.button("信任并连接")
	if !ok {
		t.Fatalf("信任并连接 button not found")
	}
	connTestCheckInsideWindow(t, h.tt, info, "button 信任并连接")
	if info.Disabled {
		t.Errorf("信任并连接 should be enabled")
	}

	if err := h.tt.Click("信任并连接"); err != nil {
		t.Fatalf("click 信任并连接: %v", err)
	}
	res := connTestRecvResult(t, results)
	if !res.trusted || res.err != nil {
		t.Fatalf("prompt decision = trusted:%v err:%v; want trusted", res.trusted, res.err)
	}
	connTestExpectClosedAfterDecision(t, h, true)
	if len(results) != 0 {
		t.Errorf("prompt was answered more than once: %d extra results", len(results))
	}
	if strings.Contains(h.rawConfig(), "prompt-pw") {
		t.Errorf("config.json leaked the password")
	}
}

func TestHostKeyDialogCancelButton(t *testing.T) {
	results := make(chan connTestHostResult, 4)
	h := connTestStartHostPrompt(t, results)

	if err := h.tt.Click("取消"); err != nil {
		t.Fatalf("click 取消: %v", err)
	}
	res := connTestRecvResult(t, results)
	if res.trusted || res.err != nil {
		t.Fatalf("prompt decision = trusted:%v err:%v; want rejected with nil error", res.trusted, res.err)
	}
	connTestExpectClosedAfterDecision(t, h, false)
	if len(results) != 0 {
		t.Errorf("prompt was answered more than once: %d extra results", len(results))
	}
}

func TestHostKeyDialogEscapeDeclines(t *testing.T) {
	results := make(chan connTestHostResult, 4)
	h := connTestStartHostPrompt(t, results)

	h.tt.Key(0, mgo.KeyEscape)

	// The dial goroutine must be released even though MyGo closes the dialog
	// itself on Escape; otherwise this receive times out.
	res := connTestRecvResult(t, results)
	if res.trusted || res.err != nil {
		t.Fatalf("Escape decision = trusted:%v err:%v; want false, nil", res.trusted, res.err)
	}
	connTestExpectClosedAfterDecision(t, h, false)
	if len(results) != 0 {
		t.Errorf("Escape caused more than one answer: %d extra results", len(results))
	}
	for _, issue := range h.tt.Untracked() {
		t.Errorf("untracked read: %s", issue)
	}
	for _, issue := range h.tt.OwnedWrites() {
		t.Errorf("owned write: %s", issue)
	}
	for _, issue := range h.tt.StaticEffects() {
		t.Errorf("static effect: %s", issue)
	}
}

func TestHostKeyDialogOutsideClickDeclines(t *testing.T) {
	results := make(chan connTestHostResult, 4)
	h := connTestStartHostPrompt(t, results)

	// The panel is centered at about 520 DIPs wide; (5, 5) is on the backdrop.
	h.tt.ClickAt(mgo.Point{X: 5, Y: 5})

	res := connTestRecvResult(t, results)
	if res.trusted || res.err != nil {
		t.Fatalf("outside-click decision = trusted:%v err:%v; want false, nil", res.trusted, res.err)
	}
	connTestExpectClosedAfterDecision(t, h, false)
	if len(results) != 0 {
		t.Errorf("outside click caused more than one answer: %d extra results", len(results))
	}
}

func TestHostKeyDialogAppClearingPendingClosesQuietly(t *testing.T) {
	results := make(chan connTestHostResult, 4)
	h := connTestStartHostPrompt(t, results)

	// Simulate the app dropping the request (for example a timeout): the
	// dialog closes without sending a second, contradictory answer.
	h.a.PendingHostKey.Set(nil)
	h.tt.Frame()
	if h.conn.hostOpen.Peek() || h.tt.HasText("信任并连接") {
		t.Fatalf("clearing PendingHostKey should close the host-key dialog")
	}
	if len(results) != 0 {
		t.Fatalf("clearing PendingHostKey must not answer the prompt")
	}
	// Canceling the connection context releases the dial goroutine.
	h.a.Disconnect()
	res := connTestRecvResult(t, results)
	if res.trusted || res.err == nil {
		t.Errorf("a canceled dialog context should release the prompt with ctx error, got trusted=%v err=%v", res.trusted, res.err)
	}
}

func TestConnectionDialogSaveOnlyPreservesSecretWarning(t *testing.T) {
	secrets := newConnTestSecrets()
	secrets.setErr = errors.New("vault unavailable")
	h := connTestMount(t, config.Default(), secrets, nil)
	h.openManager()

	h.typeInto("主机", "offline.example")
	h.typeInto("用户名", "alice")
	h.typeInto("密码", "secret-pw")
	h.conn.saveOnly()
	h.tt.Frame()

	const wantWarn = "连接资料已保存，但凭据未能写入系统凭据管理器"
	n := h.a.Notice.Peek()
	if n == nil || n.Kind != app.NoticeWarning || n.Title != wantWarn {
		t.Fatalf("saveOnly Notice = %#v, want warning %q", n, wantWarn)
	}
	if h.tt.HasText("已保存连接资料") {
		t.Errorf("saveOnly overwrote credential warning with success toast; texts: %q", h.tt.Texts())
	}
	if len(h.savedConfig().Connections) != 1 {
		t.Fatalf("profile was not saved on secret Set error: %+v", h.savedConfig().Connections)
	}
	for _, issue := range h.tt.Untracked() {
		t.Errorf("untracked read: %s", issue)
	}
	for _, issue := range h.tt.StaticEffects() {
		t.Errorf("static effect: %s", issue)
	}
}

func TestSwitchHostDialogShowsBusySummaryAndBusyEscClearsAction(t *testing.T) {
	cfg := config.Default()
	cfg.Connections = []config.Connection{connTestProfile("b", "server-b", "b.example", 22, "bob")}
	h := connTestMount(t, cfg, newConnTestSecrets(), nil)
	h.tt.Frame()

	// Active transfer and pending drag copy appear in switchHostDialog.
	h.a.Download.Set(&app.DownloadState{Name: "big.bin"})
	h.a.DragCopy.Set(&app.DragCopyState{Count: 1, Ready: false})
	target := cfg.Connections[0]
	h.conn.switchTarget.Set(&target)
	h.conn.switchOpen.Set(true)
	h.tt.Frame()

	if !h.tt.HasText("正在进行的下载任务") {
		t.Errorf("switchHostDialog missing download busy summary; texts: %q", h.tt.Texts())
	}
	if !h.tt.HasText("正在准备复制的文件") {
		t.Errorf("switchHostDialog missing drag-copy busy summary; texts: %q", h.tt.Texts())
	}
	h.tt.Key(0, mgo.KeyEscape)
	h.tt.Frame()

	// Escape dismissing busyGuardDialog must clear busyAction.
	called := false
	h.conn.requestCloseWindow(func() { called = true })
	h.tt.Frame()
	if !h.conn.busyOpen.Peek() || h.conn.busyAction == nil {
		t.Fatalf("busyGuardDialog did not open with action: open=%v actionNil=%v", h.conn.busyOpen.Peek(), h.conn.busyAction == nil)
	}
	h.tt.Key(0, mgo.KeyEscape)
	h.tt.Frame()
	if h.conn.busyOpen.Peek() {
		t.Fatal("Escape did not close busyGuardDialog")
	}
	if h.conn.busyAction != nil {
		t.Fatal("Escape dismiss did not clear busyAction")
	}
	if called {
		t.Fatal("Escape dismiss ran busyAction")
	}
	for _, issue := range h.tt.Untracked() {
		t.Errorf("untracked read: %s", issue)
	}
	for _, issue := range h.tt.StaticEffects() {
		t.Errorf("static effect: %s", issue)
	}
}
