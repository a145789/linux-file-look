package ui

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	iofs "io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	mygo "github.com/egoist/mygo"
	mgo "github.com/egoist/mygo/ui"

	"linux-file-look/internal/app"
	"linux-file-look/internal/config"
	"linux-file-look/internal/remote"
	"linux-file-look/internal/remote/sftpfs"
)

// ---------------------------------------------------------------------------
// Test doubles
// ---------------------------------------------------------------------------

type shellTestSecrets struct {
	mu   sync.Mutex
	data map[string]string
}

func newShellTestSecrets() *shellTestSecrets {
	return &shellTestSecrets{data: map[string]string{}}
}

func (s *shellTestSecrets) Get(key string) (string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.data[key]
	return v, ok, nil
}

func (s *shellTestSecrets) Set(key, value string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data[key] = value
	return nil
}

func (s *shellTestSecrets) Delete(key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.data, key)
	return nil
}

// shellTestReader is a read-only remote.Reader over an in-memory slice.
type shellTestReader struct {
	*bytes.Reader
}

func (r *shellTestReader) Close() error { return nil }

type shellTestFS struct {
	mu         sync.Mutex
	home       string
	dirs       map[string][]remote.Entry
	files      map[string][]byte
	listErrors map[string]error
	listCalls  int
	// Optional gate to hold one directory's List open, to observe the loading
	// state deterministically.
	blockListDir string
	blockListCh  chan struct{}
	listStarted  chan struct{}

	// Optional hook for remote upload writes (drag-in tests).
	uploadWriteHook func(ctx context.Context, p string, b []byte) (int, error)
	// Optional interactive shell hook.
	shellOpenHook func(ctx context.Context, dir string) (remote.ShellConn, error)
}

func shellTestNewFS() *shellTestFS {
	now := time.Date(2026, 12, 20, 10, 30, 0, 0, time.UTC)
	file := func(p string, size int64, mtime time.Time) remote.Entry {
		return remote.Entry{
			Path: p, Name: path.Base(p), Size: size, ModTime: mtime,
			Mode: 0o644, Type: "file",
		}
	}
	dir := func(p string, mtime time.Time) remote.Entry {
		return remote.Entry{
			Path: p, Name: path.Base(p), IsDir: true, ModTime: mtime,
			Mode: iofs.ModeDir | 0o755, Type: "dir",
		}
	}
	logText := "hello log\nsecond line\n"
	fs := &shellTestFS{
		home:       "/home/u",
		dirs:       map[string][]remote.Entry{},
		files:      map[string][]byte{},
		listErrors: map[string]error{},
	}
	fs.dirs["/"] = []remote.Entry{
		dir("/home", now),
		dir("/var", now),
	}
	fs.dirs["/home"] = []remote.Entry{dir("/home/u", now)}
	fs.dirs["/home/u"] = []remote.Entry{
		dir("/home/u/docs", now),
		file("/home/u/app.log", int64(len(logText)), now.Add(-time.Hour)),
		{Path: "/home/u/link", Name: "link", IsSymlink: true, Size: 12, ModTime: now, Mode: iofs.ModeSymlink | 0o777, Type: "symlink"},
		file("/home/u/.bashrc", int64(len("# bashrc\n")), now.Add(-2*time.Hour)),
	}
	fs.dirs["/home/u/docs"] = []remote.Entry{
		file("/home/u/docs/readme.txt", int64(len("read me\n")), now.Add(-3*time.Hour)),
	}
	fs.dirs["/var"] = []remote.Entry{
		dir("/var/log", now),
	}
	fs.dirs["/var/log"] = []remote.Entry{}
	fs.files["/home/u/app.log"] = []byte(logText)
	fs.files["/home/u/.bashrc"] = []byte("# bashrc\n")
	fs.files["/home/u/docs/readme.txt"] = []byte("read me\n")
	return fs
}

func (f *shellTestFS) setDir(dir string, entries ...remote.Entry) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dirs[dir] = entries
}

func (f *shellTestFS) setListError(dir string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err == nil {
		delete(f.listErrors, dir)
	} else {
		f.listErrors[dir] = err
	}
}

func (f *shellTestFS) listCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.listCalls
}

func (f *shellTestFS) RealPath(ctx context.Context, p string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	if p == "" || p == "." {
		return f.home, nil
	}
	if !strings.HasPrefix(p, "/") {
		return path.Join(f.home, p), nil
	}
	return path.Clean(p), nil
}

func (f *shellTestFS) List(ctx context.Context, dir string) ([]remote.Entry, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f.mu.Lock()
	f.listCalls++
	if err, ok := f.listErrors[dir]; ok {
		f.mu.Unlock()
		return nil, err
	}
	entries, ok := f.dirs[dir]
	blockDir, block, started := f.blockListDir, f.blockListCh, f.listStarted
	f.mu.Unlock()
	if !ok {
		return nil, remote.Wrap(remote.KindNotExist, "list", errors.New("no such directory"))
	}
	out := slices.Clone(entries)
	if block != nil && dir == blockDir {
		if started != nil {
			select {
			case started <- struct{}{}:
			default:
			}
		}
		select {
		case <-block:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return out, nil
}

func (f *shellTestFS) Stat(ctx context.Context, p string) (remote.Entry, error) {
	if err := ctx.Err(); err != nil {
		return remote.Entry{}, err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	cleaned := path.Clean(p)
	for dir, entries := range f.dirs {
		for _, e := range entries {
			if e.Path != cleaned {
				continue
			}
			if e.IsSymlink && cleaned == "/home/u/link" {
				// The sample link points at the docs folder.
				for _, target := range f.dirs["/home/u"] {
					if target.Path == "/home/u/docs" {
						out := target
						return out, nil
					}
				}
			}
			out := e
			out.IsSymlink = false
			return out, nil
		}
		_ = dir
	}
	return remote.Entry{}, remote.Wrap(remote.KindNotExist, "stat", errors.New("no such file"))
}

func (f *shellTestFS) Open(ctx context.Context, p string) (remote.Reader, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	f.mu.Lock()
	data, ok := f.files[p]
	f.mu.Unlock()
	if !ok {
		return nil, remote.Wrap(remote.KindNotExist, "open", errors.New("no such file"))
	}
	return &shellTestReader{bytes.NewReader(slices.Clone(data))}, nil
}

type shellTestCloser struct{}

func (shellTestCloser) Close() error { return nil }

type shellTestConnector struct {
	mu      sync.Mutex
	fs      *shellTestFS
	err     error
	warning string
	block   chan struct{}
	notice  chan struct{}
	calls   int
}

func (c *shellTestConnector) Connect(ctx context.Context, cfg sftpfs.Config, prompt sftpfs.HostKeyPrompt) (remote.FS, io.Closer, string, error) {
	c.mu.Lock()
	c.calls++
	fs, err, warning, block, notice := c.fs, c.err, c.warning, c.block, c.notice
	c.mu.Unlock()
	if notice != nil {
		select {
		case notice <- struct{}{}:
		default:
		}
	}
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return nil, nil, "", ctx.Err()
		}
	}
	if err != nil {
		return nil, nil, "", err
	}
	if fs == nil {
		return nil, nil, "", remote.Wrap(remote.KindRefused, "dial", errors.New("no test filesystem"))
	}
	return fs, shellTestCloser{}, warning, nil
}

func (c *shellTestConnector) setErr(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.err = err
}

func (c *shellTestConnector) setWarning(warning string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.warning = warning
}

// ---------------------------------------------------------------------------
// Harness
// ---------------------------------------------------------------------------

type shellTestHarness struct {
	t          *testing.T
	dir        string
	cfgPath    string
	initialRaw string
	a          *app.App
	tt         *mgo.Tester
	fs         *shellTestFS
	connector  *shellTestConnector
	secrets    *shellTestSecrets
	width      float32
	height     float32
	closed     bool
}

func shellTestMount(t *testing.T, fs *shellTestFS, cfg config.Config, width, height float32) *shellTestHarness {
	t.Helper()
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	if err := config.Save(cfgPath, cfg); err != nil {
		t.Fatalf("save initial config: %v", err)
	}
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("read initial config: %v", err)
	}
	connector := &shellTestConnector{fs: fs}
	secrets := newShellTestSecrets()
	a, err := app.New(app.Options{
		ConfigPath:     cfgPath,
		KnownHostsPath: filepath.Join(dir, "known_hosts"),
		Secrets:        secrets,
		Connector:      connector,
	})
	if err != nil {
		t.Fatalf("app.New: %v", err)
	}
	h := &shellTestHarness{
		t: t, dir: dir, cfgPath: cfgPath, initialRaw: string(raw), a: a, fs: fs,
		connector: connector, secrets: secrets, width: width, height: height,
	}
	tt := mgo.NewTester(Root(a), width, height)
	h.tt = tt
	t.Cleanup(func() {
		if !h.closed {
			tt.Close()
		}
		a.Shutdown()
	})
	h.tt.Frame()
	return h
}

func (h *shellTestHarness) waitFor(what string, cond func() bool) {
	h.t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		h.tt.Frame()
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			h.t.Fatalf("timed out waiting for %s; phase=%v nav=%v path=%q texts=%q",
				what, h.a.Phase.Peek(), h.a.NavPhase.Peek(), h.a.CurrentPath.Peek(), h.tt.Texts())
		}
		time.Sleep(time.Millisecond)
	}
}

func (h *shellTestHarness) connect(host, user string, port int) {
	h.t.Helper()
	_, err := h.a.SubmitConnection(app.ConnectionInput{
		Host: host, Port: port, Username: user,
		AuthMethod: config.AuthPassword, Password: "pw",
	})
	if err != nil {
		h.t.Fatalf("SubmitConnection: %v", err)
	}
	h.waitFor("connected and ready", func() bool {
		return h.a.Phase.Peek() == app.PhaseConnected && h.a.NavPhase.Peek() == app.NavReady
	})
}

func (h *shellTestHarness) savedConfig() config.Config {
	h.t.Helper()
	cfg, warning, err := config.Load(h.cfgPath)
	if err != nil || warning != "" {
		h.t.Fatalf("load config: warning=%q err=%v", warning, err)
	}
	return cfg
}

func shellTestCheckInside(t *testing.T, b mgo.Rect, w, h float32, what string) {
	t.Helper()
	if b.W <= 0 || b.H <= 0 {
		t.Errorf("%s has no visible box: %+v", what, b)
		return
	}
	if b.X < -0.5 || b.Y < -0.5 || b.X+b.W > w+0.5 || b.Y+b.H > h+0.5 {
		t.Errorf("%s is outside the %.0fx%.0f window: %+v", what, w, h, b)
	}
}

func shellTestButton(t *testing.T, tt *mgo.Tester, name string) mgo.AccessInfo {
	t.Helper()
	info, ok := tt.AccessByRole(mgo.RoleButton, name)
	if !ok {
		t.Fatalf("button %q not found; access: %s", name, shellTestAccessSummary(tt))
	}
	return info
}

func shellTestAccessSummary(tt *mgo.Tester) string {
	var parts []string
	for _, info := range tt.AccessAll() {
		parts = append(parts, string(info.Role)+":"+info.Name)
	}
	return strings.Join(parts, " | ")
}

func shellTestCheckDiagnostics(t *testing.T, tt *mgo.Tester) {
	t.Helper()
	if u := tt.Untracked(); len(u) > 0 {
		t.Errorf("untracked signal reads: %v", u)
	}
	if w := tt.OwnedWrites(); len(w) > 0 {
		t.Errorf("signal writes in owned scopes: %v", w)
	}
	if s := tt.StaticEffects(); len(s) > 0 {
		t.Errorf("watches that read no signal: %v", s)
	}
}

func shellTestOverlaps(a, b mgo.Rect) bool {
	return a.X < b.X+b.W && b.X < a.X+a.W && a.Y < b.Y+b.H && b.Y < a.Y+a.H
}

func shellTestMenuItems(tt *mgo.Tester) map[string]bool {
	menu := tt.SystemMenu()
	out := map[string]bool{}
	if menu == nil {
		return out
	}
	for _, it := range menu.Items {
		out[it.Label] = it.Enabled
	}
	return out
}

func shellTestMenuChecked(tt *mgo.Tester, label string) bool {
	menu := tt.SystemMenu()
	if menu == nil {
		return false
	}
	for _, it := range menu.Items {
		if it.Label == label {
			return it.Checked
		}
	}
	return false
}

// shellTestWantDisabled checks the enabled/disabled state of a named button.
func shellTestWantDisabled(t *testing.T, tt *mgo.Tester, name string, wantDisabled bool) {
	t.Helper()
	info := shellTestButton(t, tt, name)
	if info.Disabled != wantDisabled {
		t.Errorf("button %q disabled=%v, want %v", name, info.Disabled, wantDisabled)
	}
}

// shellTestDoubleClick sends a single click followed by a double click at p,
// as a user's double click arrives from the system (the click count starts
// over on another element).
func shellTestDoubleClick(tt *mgo.Tester, p mgo.Point) {
	tt.ClickCount(p, 1)
	tt.ClickCount(p, 2)
}

// ---------------------------------------------------------------------------
// Tests
// ---------------------------------------------------------------------------

func TestShellRootDisconnectedState(t *testing.T) {
	fs := shellTestNewFS()
	h := shellTestMount(t, fs, config.Default(), 900, 560)
	tt := h.tt

	if !tt.HasText("连接到 Linux 主机后，可在这里只读浏览远程文件。") {
		t.Errorf("missing disconnected empty-state hint; texts: %q", tt.Texts())
	}
	if !tt.HasExactText("新建连接") {
		t.Errorf("missing primary 新建连接 action; texts: %q", tt.Texts())
	}
	if !tt.HasExactText("未连接") {
		t.Errorf("missing 未连接 placeholder/status; texts: %q", tt.Texts())
	}
	if !tt.HasExactText("还没有保存的连接") {
		t.Errorf("missing empty profiles hint; texts: %q", tt.Texts())
	}
	if tt.Checked("隐藏文件") {
		t.Errorf("隐藏文件 toggle should start unchecked")
	}
	if !tt.HasExactText("隐藏文件") || !tt.HasExactText("下载") || !tt.HasExactText("连接") {
		t.Errorf("toolbar labels missing; texts: %q", tt.Texts())
	}
	if tt.HasExactText("预览") {
		t.Errorf("the legacy in-window 预览 toggle must be gone; texts: %q", tt.Texts())
	}

	// The browser window starts with a tab strip: a tab list holding the
	// fresh, not-yet-navigated tab, and the "+" new-tab button.
	tabList, ok := tt.AccessByRole(mgo.RoleTabList, "标签页")
	if !ok {
		t.Fatalf("tab strip (tab list 标签页) missing; access: %s", shellTestAccessSummary(tt))
	}
	shellTestCheckInside(t, tabList.Bounds, 900, 560, "tab strip")
	newTab := shellTestButton(t, tt, "新建标签页")
	if newTab.Disabled {
		t.Errorf("新建标签页 button should be enabled while disconnected")
	}
	shellTestCheckInside(t, newTab.Bounds, 900, 560, "新建标签页 button")
	if tab, ok := tt.AccessByRole(mgo.RoleTab, "新标签页"); !ok {
		t.Errorf("fresh tab should be titled 新标签页; access: %s", shellTestAccessSummary(tt))
	} else {
		shellTestCheckInside(t, tab.Bounds, 900, 560, "new tab")
		if !tab.Selected {
			t.Errorf("the fresh tab should be the selected tab")
		}
		if tab.Bounds.X < tabList.Bounds.X-0.5 || tab.Bounds.X+tab.Bounds.W > tabList.Bounds.X+tabList.Bounds.W+0.5 {
			t.Errorf("tab %+v is outside its tab list %+v", tab.Bounds, tabList.Bounds)
		}
		if newTab.Bounds.X < tab.Bounds.X+tab.Bounds.W-0.5 {
			t.Errorf("新建标签页 %+v overlaps the tab %+v", newTab.Bounds, tab.Bounds)
		}
	}

	for _, tc := range []struct {
		name     string
		disabled bool
	}{
		{"后退", true}, {"前进", true}, {"上一级", true}, {"刷新", true},
		{"隐藏文件", false}, {"下载", true}, {"连接", false},
		{"家目录", true}, {"根目录 /", true}, {"管理连接…", false}, {"新建连接", false},
	} {
		if tc.name == "隐藏文件" {
			// Found by its visible text; it has no Label.
			continue
		}
		info := shellTestButton(t, tt, tc.name)
		if info.Disabled != tc.disabled {
			t.Errorf("button %q disabled=%v, want %v", tc.name, info.Disabled, tc.disabled)
		}
		shellTestCheckInside(t, info.Bounds, 900, 560, "button "+tc.name)
	}

	// The hidden-files toggle takes its accessible name from its visible text.
	for _, tc := range []struct {
		name     string
		disabled bool
	}{
		{"隐藏文件", false},
	} {
		info := shellTestButton(t, tt, tc.name)
		if info.Disabled != tc.disabled {
			t.Errorf("button %q disabled=%v, want %v", tc.name, info.Disabled, tc.disabled)
		}
		shellTestCheckInside(t, info.Bounds, 900, 560, "button "+tc.name)
	}

	// Key controls sit inside the minimum window and do not overlap each other.
	names := []string{"后退", "前进", "上一级", "刷新", "隐藏文件", "下载", "连接"}
	boxes := make([]mgo.Rect, len(names))
	for i, name := range names {
		boxes[i] = shellTestButton(t, tt, name).Bounds
		shellTestCheckInside(t, boxes[i], 900, 560, "toolbar "+name)
	}
	for i, b := range boxes {
		if tabList.Bounds.Y+tabList.Bounds.H > b.Y+0.5 {
			t.Errorf("tab strip %+v overlaps toolbar button %q %+v", tabList.Bounds, names[i], b)
		}
		if newTab.Bounds.Y+newTab.Bounds.H > b.Y+0.5 {
			t.Errorf("新建标签页 %+v overlaps toolbar button %q %+v", newTab.Bounds, names[i], b)
		}
	}
	for i := 0; i < len(boxes); i++ {
		for j := i + 1; j < len(boxes); j++ {
			if boxes[i].X < boxes[j].X+boxes[j].W && boxes[j].X < boxes[i].X+boxes[i].W &&
				boxes[i].Y < boxes[j].Y+boxes[j].H && boxes[j].Y < boxes[i].Y+boxes[i].H {
				t.Errorf("toolbar buttons %q and %q overlap: %+v %+v", names[i], names[j], boxes[i], boxes[j])
			}
		}
	}
	if r, ok := tt.Find("地址栏"); !ok {
		t.Errorf("address bar not found")
	} else {
		shellTestCheckInside(t, r, 900, 560, "address bar")
		for i, b := range boxes {
			if r.X < b.X+b.W && b.X < r.X+r.W && r.Y < b.Y+b.H && b.Y < r.Y+r.H {
				t.Errorf("address bar %+v overlaps toolbar button %q %+v", r, names[i], b)
			}
		}
	}

	// Mounting the window must not rewrite config.json without a user change.
	if raw, err := os.ReadFile(h.cfgPath); err != nil || string(raw) != h.initialRaw {
		t.Errorf("mounting the view changed config.json: err=%v\nbefore: %s\nafter:  %s", err, h.initialRaw, raw)
	}

	// Ctrl+L is a no-op while disconnected (there is no remote path to edit).
	tt.Key(mgo.Ctrl, mgo.KeyL)
	tt.Frame()
	if tt.HasExactText("远程路径") {
		t.Errorf("Ctrl+L must not open the address editor while disconnected")
	}

	// No-op command guards: with nothing selected/available these return
	// without touching the native dialog or clipboard.
	startDownloadDialogForTab(h.a, h.a.BrowserWindows()[0].ActiveTabPeek())
	copySelectedPaths(h.a, h.a.BrowserWindows()[0].ActiveTabPeek())

	shellTestCheckDiagnostics(t, tt)
}

func TestShellConnectionDialogOpensFromAllEntries(t *testing.T) {
	fs := shellTestNewFS()
	h := shellTestMount(t, fs, config.Default(), 1000, 640)
	tt := h.tt

	if err := tt.Click("连接"); err != nil {
		t.Fatalf("click toolbar 连接: %v", err)
	}
	if !tt.HasExactText("连接管理") {
		t.Fatalf("toolbar 连接 did not open the connection manager; texts: %q", tt.Texts())
	}
	// The dialog is modal: its own title and fields show, the shell behind is inert.
	if _, ok := tt.AccessByRole(mgo.RoleDialog, "连接管理"); !ok {
		t.Errorf("connection manager dialog not exposed as RoleDialog; access: %s", shellTestAccessSummary(tt))
	}
	tt.Key(0, mgo.KeyEscape)
	tt.Frame()
	if tt.HasExactText("连接管理") {
		t.Fatalf("Escape did not close the connection manager")
	}

	if err := tt.Click("管理连接…"); err != nil {
		t.Fatalf("click sidebar 管理连接…: %v", err)
	}
	if !tt.HasExactText("连接管理") {
		t.Fatalf("sidebar 管理连接… did not open the connection manager; texts: %q", tt.Texts())
	}
	tt.Key(0, mgo.KeyEscape)
	tt.Frame()
	if tt.HasExactText("连接管理") {
		t.Fatalf("Escape did not close the connection manager (sidebar entry)")
	}

	if err := tt.Click("新建连接"); err != nil {
		t.Fatalf("click empty-state 新建连接: %v", err)
	}
	if !tt.HasExactText("连接管理") {
		t.Fatalf("empty-state 新建连接 did not open the connection manager; texts: %q", tt.Texts())
	}
	tt.Key(0, mgo.KeyEscape)
	tt.Frame()

	if h.a.Phase.Peek() != app.PhaseDisconnected || h.connector.calls != 0 {
		t.Errorf("opening the manager must not connect; phase=%v calls=%d", h.a.Phase.Peek(), h.connector.calls)
	}
	shellTestCheckDiagnostics(t, tt)
}

func TestShellFooterGroupsConnectManageAndSettings(t *testing.T) {
	fs := shellTestNewFS()
	h := shellTestMount(t, fs, config.Default(), 900, 560)
	tt := h.tt

	countButtons := func(name string) int {
		t.Helper()
		n := 0
		for _, info := range tt.AccessAll() {
			if info.Role == mgo.RoleButton && info.Name == name {
				n++
			}
		}
		return n
	}
	for _, name := range []string{"连接", "管理连接…", "设置"} {
		if got := countButtons(name); got != 1 {
			t.Fatalf("button %q count = %d, want exactly one in the sidebar footer; access: %s",
				name, got, shellTestAccessSummary(tt))
		}
	}

	home := shellTestButton(t, tt, "家目录")
	connect := shellTestButton(t, tt, "连接")
	manage := shellTestButton(t, tt, "管理连接…")
	settings := shellTestButton(t, tt, "设置")
	download := shellTestButton(t, tt, "下载")
	for _, info := range []mgo.AccessInfo{connect, manage, settings} {
		shellTestCheckInside(t, info.Bounds, 900, 560, "sidebar footer "+info.Name)
		if info.Bounds.X+info.Bounds.W > 205 {
			t.Errorf("footer button %q is not in the 200 DIP sidebar: %+v", info.Name, info.Bounds)
		}
		if info.Bounds.Y <= download.Bounds.Y+download.Bounds.H {
			t.Errorf("footer button %q stayed in the top toolbar: footer=%+v download=%+v", info.Name, info.Bounds, download.Bounds)
		}
	}
	if !(home.Bounds.Y+home.Bounds.H <= connect.Bounds.Y &&
		connect.Bounds.Y+connect.Bounds.H <= manage.Bounds.Y &&
		manage.Bounds.Y+manage.Bounds.H <= settings.Bounds.Y) {
		t.Errorf("footer order should be 连接, 管理连接…, 设置 below the places: home=%+v connect=%+v manage=%+v settings=%+v",
			home.Bounds, connect.Bounds, manage.Bounds, settings.Bounds)
	}

	h.connect("h.example", "u", 22)
	disconnect := shellTestButton(t, tt, "断开")
	if disconnect.Disabled {
		t.Errorf("sidebar 断开 should be enabled while connected")
	}
	if disconnect.Bounds.X+disconnect.Bounds.W > 205 {
		t.Errorf("connected-state disconnect button left the sidebar: %+v", disconnect.Bounds)
	}
	if got := countButtons("连接"); got != 0 {
		t.Errorf("connected sidebar should replace 连接 with 断开; 连接 count=%d", got)
	}
	if err := tt.Click("设置"); err != nil {
		t.Fatalf("open settings from the sidebar footer: %v", err)
	}
	if !tt.HasExactText("默认连接") || !tt.HasExactText("远端加速与缩略图助手") {
		t.Fatalf("sidebar 设置 did not open the settings dialog; texts=%q", tt.Texts())
	}
	tt.Key(0, mgo.KeyEscape)
	tt.Frame()
	shellTestCheckDiagnostics(t, tt)
}

func TestShellSidebarProfiles(t *testing.T) {
	fs := shellTestNewFS()
	cfg := config.Default()
	cfg.Connections = []config.Connection{
		{ID: "p1", Name: "alpha", Host: "a.example", Port: 22, Username: "alice", AuthMethod: config.AuthPassword, RememberSecret: true},
		{ID: "p2", Name: "beta", Host: "b.example", Port: 2222, Username: "bob", AuthMethod: config.AuthPassword, RememberSecret: false},
	}
	h := shellTestMount(t, fs, cfg, 900, 560)
	tt := h.tt

	if !tt.HasExactText("alpha") || !tt.HasExactText("beta") {
		t.Fatalf("saved profiles not listed as inactive; texts: %q", tt.Texts())
	}
	if tt.Checked("alpha") || tt.Checked("beta") {
		t.Errorf("no profile should be active before connecting")
	}
	if tt.Checked("隐藏文件") {
		t.Errorf("preferences from config not reflected")
	}
	if tt.HasExactText("预览") {
		t.Errorf("the legacy 预览 toggle must not be rendered; texts: %q", tt.Texts())
	}

	// Active connection gets the filled marker. This is a pure binding test of
	// the sidebar row; the app sets ActiveProfile itself while connecting.
	active := cfg.Connections[1]
	h.a.ActiveProfile.Set(&active)
	tt.Frame()
	if !tt.Checked("beta") || tt.Checked("alpha") {
		t.Errorf("active marker not updated; texts: %q", tt.Texts())
	}
	h.a.ActiveProfile.Set(nil)
	tt.Frame()
	if tt.Checked("beta") {
		t.Errorf("active marker not cleared; texts: %q", tt.Texts())
	}
	if h.connector.calls != 0 {
		t.Errorf("listing profiles must not connect")
	}
	shellTestCheckDiagnostics(t, tt)
}

func TestShellConfigPreferencesApplied(t *testing.T) {
	fs := shellTestNewFS()
	cfg := config.Default()
	cfg.ShowHidden = true
	// PreviewVisible is a leftover of the old single-pane layout. The new
	// layout has no preview pane to hide, so the stored value must not remove
	// anything from the browser window.
	cfg.PreviewVisible = false
	h := shellTestMount(t, fs, cfg, 900, 560)
	tt := h.tt

	if !tt.Checked("隐藏文件") {
		t.Errorf("隐藏文件 toggle should follow config ShowHidden=true")
	}
	if tt.HasExactText("预览") || tt.HasExactText("隐藏预览窗") {
		t.Errorf("legacy preview-pane controls must not be rendered; texts: %q", tt.Texts())
	}
	if raw, err := os.ReadFile(h.cfgPath); err != nil || string(raw) != h.initialRaw {
		t.Errorf("mounting must not rewrite config.json: err=%v", err)
	}
	h.connect("h.example", "u", 22)
	if !tt.HasExactText(".bashrc") {
		t.Errorf("ShowHidden=true from config should list dotfiles; texts: %q", tt.Texts())
	}
	// The list fills the space beside the sidebar; the legacy preference does
	// not reserve a preview column or hide entries.
	table, ok := tt.Find("文件列表")
	if !ok || table.W <= 0 {
		t.Errorf("file table missing with legacy PreviewVisible=false")
	} else if table.W < 900-200-20 {
		t.Errorf("file table %+v does not use the room beside the sidebar", table)
	}
	shellTestCheckDiagnostics(t, tt)
}

func TestShellConnectedTableNavigation(t *testing.T) {
	fs := shellTestNewFS()
	h := shellTestMount(t, fs, config.Default(), 1280, 800)
	tt := h.tt

	h.connect("h.example", "u", 2222)

	if !tt.HasText("已连接 u@h.example:2222 · 只读") {
		t.Errorf("status bar missing connected text; texts: %q", tt.Texts())
	}
	if !tt.HasText("3 项") {
		t.Errorf("status bar should count 3 visible entries; texts: %q", tt.Texts())
	}
	if !tt.HasText("文件列表") {
		t.Errorf("file table missing; texts: %q", tt.Texts())
	}
	for _, want := range []string{"docs", "app.log", "link"} {
		if !tt.HasExactText(want) {
			t.Errorf("row text %q missing; texts: %q", want, tt.Texts())
		}
	}
	if tt.HasText(".bashrc") {
		t.Errorf("hidden entry must not show by default")
	}
	for _, want := range []string{"名称", "修改时间", "类型", "大小"} {
		if !tt.HasExactText(want) {
			t.Errorf("column title %q missing; texts: %q", want, tt.Texts())
		}
	}
	// Breadcrumb shows the absolute path segments (as buttons) and the toolbar
	// reflects state.
	for _, crumb := range []string{"/", "home", "u"} {
		if _, ok := tt.AccessByRole(mgo.RoleButton, crumb); !ok {
			t.Errorf("breadcrumb button %q missing; access: %s", crumb, shellTestAccessSummary(tt))
		}
	}
	if tt.HasExactText("未连接") {
		t.Errorf("placeholder 未连接 must not show while connected")
	}
	// Toolbar state while connected.
	shellTestWantDisabled(t, tt, "后退", true)
	shellTestWantDisabled(t, tt, "前进", true)
	shellTestWantDisabled(t, tt, "上一级", false)
	shellTestWantDisabled(t, tt, "刷新", false)
	shellTestWantDisabled(t, tt, "下载", true)
	shellTestWantDisabled(t, tt, "家目录", false)
	shellTestWantDisabled(t, tt, "根目录 /", false)
	shellTestWantDisabled(t, tt, "管理连接…", true)
	if info := shellTestButton(t, tt, "断开"); info.Disabled {
		t.Errorf("断开 button should be enabled while connected")
	}

	// Selecting a file updates the status counts and the download command.
	// It no longer renders a preview pane inside the browser window: previews
	// open in their own viewer window.
	if err := tt.Click("app.log"); err != nil {
		t.Fatalf("click app.log row: %v", err)
	}
	tt.Frame()
	if got := sortedStringKeys(h.a.Selected.PeekKeys()); !slices.Equal(got, []string{"/home/u/app.log"}) {
		t.Fatalf("selection = %v, want [/home/u/app.log]", got)
	}
	if !tt.HasText("已选 1 项") {
		t.Errorf("status bar missing selected count; texts: %q", tt.Texts())
	}
	shellTestWantDisabled(t, tt, "下载", false)
	tt.Advance(500 * time.Millisecond)
	tt.Frame()
	if tt.HasText("hello log") || tt.HasText("选择文件以预览") {
		t.Errorf("browser window must not embed a preview pane; texts: %q", tt.Texts())
	}
	if len(h.a.Viewers()) != 0 {
		t.Errorf("selecting a file must not open a viewer window: %v", h.a.Viewers())
	}

	// Clicking the folder row selects it (and cannot download); pressing
	// Enter enters the directory.
	if err := tt.Click("docs"); err != nil {
		t.Fatalf("click docs row: %v", err)
	}
	tt.Frame()
	if got := sortedStringKeys(h.a.Selected.PeekKeys()); !slices.Equal(got, []string{"/home/u/docs"}) {
		t.Fatalf("selection after clicking folder = %v", got)
	}
	// A selected folder cannot be downloaded.
	shellTestWantDisabled(t, tt, "下载", true)
	tt.Key(0, mgo.KeyEnter)
	h.waitFor("enter docs", func() bool {
		return h.a.CurrentPath.Peek() == "/home/u/docs" && h.a.NavPhase.Peek() == app.NavReady
	})
	if !tt.HasText("readme.txt") || tt.HasText("app.log") {
		t.Errorf("table not replaced by docs folder; texts: %q", tt.Texts())
	}
	if !tt.HasText("1 项") {
		t.Errorf("count not updated for docs; texts: %q", tt.Texts())
	}
	shellTestWantDisabled(t, tt, "后退", false)
	shellTestWantDisabled(t, tt, "上一级", false)

	// Breadcrumb click navigates to the prefix.
	if err := tt.Click("home"); err != nil {
		t.Fatalf("click breadcrumb home: %v", err)
	}
	h.waitFor("breadcrumb to /home", func() bool {
		return h.a.CurrentPath.Peek() == "/home" && h.a.NavPhase.Peek() == app.NavReady
	})
	if _, ok := tt.AccessByRole(mgo.RoleButton, "home"); !ok {
		t.Errorf("breadcrumb after navigating to /home should show home; access: %s", shellTestAccessSummary(tt))
	}
	if !tt.HasExactText("u") {
		t.Errorf("table under /home should list u; texts: %q", tt.Texts())
	}
	if tt.HasExactText("远程路径") {
		t.Errorf("clicking a breadcrumb button must not open the address editor")
	}

	// Sidebar shortcuts.
	if err := tt.Click("根目录 /"); err != nil {
		t.Fatalf("click 根目录 /: %v", err)
	}
	h.waitFor("root", func() bool {
		return h.a.CurrentPath.Peek() == "/" && h.a.NavPhase.Peek() == app.NavReady
	})
	shellTestWantDisabled(t, tt, "上一级", true)
	if err := tt.Click("家目录"); err != nil {
		t.Fatalf("click 家目录: %v", err)
	}
	h.waitFor("home", func() bool {
		return h.a.CurrentPath.Peek() == "/home/u" && h.a.NavPhase.Peek() == app.NavReady
	})

	// History buttons.
	if err := tt.Click("后退"); err != nil {
		t.Fatalf("click 后退: %v", err)
	}
	h.waitFor("back", func() bool {
		return h.a.CurrentPath.Peek() == "/" && h.a.NavPhase.Peek() == app.NavReady
	})
	shellTestWantDisabled(t, tt, "前进", false)
	if err := tt.Click("前进"); err != nil {
		t.Fatalf("click 前进: %v", err)
	}
	h.waitFor("forward", func() bool {
		return h.a.CurrentPath.Peek() == "/home/u" && h.a.NavPhase.Peek() == app.NavReady
	})
	shellTestWantDisabled(t, tt, "前进", true)

	shellTestCheckDiagnostics(t, tt)
}

func TestShellAddressEditing(t *testing.T) {
	fs := shellTestNewFS()
	h := shellTestMount(t, fs, config.Default(), 1000, 640)
	tt := h.tt
	h.connect("h.example", "u", 22)

	// Ctrl+L enters edit mode with the current path fully selected.
	tt.Key(mgo.Ctrl, mgo.KeyL)
	tt.Frame()
	if !tt.HasExactText("远程路径") {
		t.Fatalf("Ctrl+L did not show the address field; texts: %q", tt.Texts())
	}
	if active, _ := tt.TextInputActive(); !active {
		t.Errorf("address field should take text input after Ctrl+L")
	}
	if !tt.Focused("远程路径") {
		t.Errorf("address field should be focused after Ctrl+L")
	}
	field, ok := tt.AccessByRole(mgo.RoleTextField, "远程路径")
	if !ok {
		t.Fatalf("address field not accessible; access: %s", shellTestAccessSummary(tt))
	}
	if field.Value != "/home/u" {
		t.Errorf("address field value = %q, want /home/u", field.Value)
	}
	if tt.HasExactText("home") {
		// The breadcrumb is replaced by the input while editing (no button and
		// no row named home is shown for /home/u).
		t.Errorf("breadcrumb text should not show while editing; texts: %q", tt.Texts())
	}

	// Typing replaces the selected text. A relative path is rejected and the
	// draft and error stay visible.
	tt.Type("relative/path")
	tt.Key(0, mgo.KeyEnter)
	tt.Frame()
	if !tt.HasText("只支持以 / 开头的绝对路径") {
		t.Errorf("relative path error not shown; texts: %q", tt.Texts())
	}
	if h.a.CurrentPath.Peek() != "/home/u" {
		t.Errorf("invalid address changed the current path to %q", h.a.CurrentPath.Peek())
	}
	field, ok = tt.AccessByRole(mgo.RoleTextField, "远程路径")
	if !ok {
		t.Fatalf("address field closed after an invalid path")
	}
	if field.Value != "relative/path" {
		t.Errorf("draft not kept after invalid submit: %q", field.Value)
	}
	if !tt.Focused("远程路径") {
		t.Errorf("address field lost focus after invalid submit")
	}

	// Empty input is rejected too.
	tt.Key(mgo.Cmd, mgo.KeyA)
	tt.Type("")
	tt.Key(0, mgo.KeyEnter)
	tt.Frame()
	if !tt.HasText("路径不能为空") {
		t.Errorf("empty path error not shown; texts: %q", tt.Texts())
	}

	// A valid absolute path navigates and leaves editing mode.
	tt.Key(mgo.Cmd, mgo.KeyA)
	tt.Type("/var")
	tt.Key(0, mgo.KeyEnter)
	h.waitFor("/var ready", func() bool {
		return h.a.CurrentPath.Peek() == "/var" && h.a.NavPhase.Peek() == app.NavReady
	})
	if tt.HasExactText("远程路径") {
		t.Errorf("address field should close after a successful submit")
	}
	if _, ok := tt.Find("远程路径"); ok {
		t.Errorf("address field still mounted after submit")
	}
	if _, ok := tt.AccessByRole(mgo.RoleButton, "var"); !ok {
		t.Errorf("breadcrumb should show var after navigating; access: %s", shellTestAccessSummary(tt))
	}
	if !tt.HasExactText("log") {
		t.Errorf("table should list the log folder under /var; texts: %q", tt.Texts())
	}
	if tt.HasText("只支持以 / 开头的绝对路径") || tt.HasText("路径不能为空") {
		t.Errorf("address error line should clear after successful submit")
	}

	// Enter on a nonexistent absolute path closes the editor and reports the
	// failure in the list pane, not as a path syntax error.
	tt.Key(mgo.Ctrl, mgo.KeyL)
	tt.Frame()
	tt.Type("/does/not/exist")
	tt.Key(0, mgo.KeyEnter)
	h.waitFor("nav error", func() bool {
		return h.a.NavPhase.Peek() == app.NavError
	})
	if h.a.CurrentPath.Peek() != "/does/not/exist" {
		t.Errorf("failed target path not kept: %q", h.a.CurrentPath.Peek())
	}
	if !tt.HasText("无法加载此文件夹") || !tt.HasText("目录不存在或已被移除。") {
		t.Errorf("list error state missing; texts: %q", tt.Texts())
	}
	if tt.HasExactText("远程路径") {
		t.Errorf("address editor should close when a syntactically valid path starts loading")
	}
	if tt.HasText("log") && tt.HasExactText("log") {
		t.Errorf("old folder rows must not stay visible during a nav error")
	}
	if !tt.HasExactText("重试") {
		t.Errorf("nav error retry button missing")
	}

	// Escape cancels editing without changing the path.
	tt.Key(mgo.Ctrl, mgo.KeyL)
	tt.Frame()
	tt.Type("/somewhere/else")
	tt.Key(0, mgo.KeyEscape)
	tt.Frame()
	if tt.HasExactText("远程路径") {
		t.Errorf("Escape did not leave address editing")
	}
	if h.a.CurrentPath.Peek() != "/does/not/exist" {
		t.Errorf("Escape changed the current path to %q", h.a.CurrentPath.Peek())
	}

	// Clicking the address row's blank area enters editing as well.
	r, ok := tt.Find("地址栏")
	if !ok {
		t.Fatalf("address bar not found")
	}
	tt.ClickAt(mgo.Point{X: r.X + r.W - 8, Y: r.Y + r.H/2})
	tt.Frame()
	if !tt.HasExactText("远程路径") {
		t.Errorf("clicking the address bar did not enter editing; texts: %q", tt.Texts())
	}
	// Ctrl+L while already editing reloads the committed path and selects it.
	tt.Type("garbage")
	tt.Key(mgo.Ctrl, mgo.KeyL)
	tt.Frame()
	field, ok = tt.AccessByRole(mgo.RoleTextField, "远程路径")
	if !ok || field.Value != "/does/not/exist" {
		t.Errorf("Ctrl+L while editing should reset the draft to the committed path; ok=%v value=%q", ok, field.Value)
	}
	// Cancel and recover to /var.
	tt.Key(0, mgo.KeyEscape)
	tt.Frame()
	tt.Key(mgo.Ctrl, mgo.KeyL)
	tt.Frame()
	tt.Type("/var")
	tt.Key(0, mgo.KeyEnter)
	h.waitFor("/var recovered", func() bool {
		return h.a.CurrentPath.Peek() == "/var" && h.a.NavPhase.Peek() == app.NavReady
	})

	// An invalid draft is cleared when the connection phase changes (here a
	// user disconnect): editing closes and the error line goes away.
	tt.Key(mgo.Ctrl, mgo.KeyL)
	tt.Frame()
	tt.Type("still/relative")
	tt.Key(0, mgo.KeyEnter)
	tt.Frame()
	if !tt.HasText("只支持以 / 开头的绝对路径") {
		t.Fatalf("invalid address error not shown before disconnect")
	}
	if err := tt.Click("断开"); err != nil {
		t.Fatalf("click 断开 while editing: %v", err)
	}
	tt.Frame()
	if h.a.Phase.Peek() != app.PhaseDisconnected {
		t.Fatalf("disconnect did not happen; phase=%v", h.a.Phase.Peek())
	}
	if tt.HasExactText("远程路径") || tt.HasText("只支持以 / 开头的绝对路径") {
		t.Errorf("phase change should close address editing and clear its error; texts: %q", tt.Texts())
	}
	if !tt.HasExactText("未连接") {
		t.Errorf("placeholder 未连接 missing after disconnect; texts: %q", tt.Texts())
	}
	// Escape in normal (non-full-screen) mode is harmless.
	tt.Key(0, mgo.KeyEscape)
	tt.Frame()
	if h.a.Phase.Peek() != app.PhaseDisconnected {
		t.Errorf("Escape outside full screen should not change the connection state")
	}

	shellTestCheckDiagnostics(t, tt)
}

func TestShellBannerAndDisconnectedStates(t *testing.T) {
	fs := shellTestNewFS()
	h := shellTestMount(t, fs, config.Default(), 1000, 640)
	tt := h.tt

	// An ordinary error banner without an action.
	h.a.ShowError("出错了")
	tt.Frame()
	if !tt.HasText("出错了") || !tt.HasText("错误") || !tt.HasText("通知横幅") {
		t.Errorf("error banner not shown; texts: %q", tt.Texts())
	}
	if _, ok := tt.AccessByRole(mgo.RoleButton, "重试"); ok {
		t.Errorf("banner without an action must not show 重试")
	}
	if err := tt.Click("关闭"); err != nil {
		t.Fatalf("click banner 关闭: %v", err)
	}
	tt.Frame()
	if tt.HasText("出错了") {
		t.Errorf("banner not dismissed")
	}
	// The toolbar remains reachable after the banner was shown and dismissed.
	shellTestWantDisabled(t, tt, "连接", false)

	// Connect, then lose the transport: disconnected banner with 重连, empty
	// state with 重连 + 管理连接…, status 已断开.
	h.connect("h.example", "u", 22)
	fs.setListError("/home/u", remote.Wrap(remote.KindDisconnected, "list", errors.New("connection reset")))
	if err := tt.Click("刷新"); err != nil {
		t.Fatalf("click 刷新: %v", err)
	}
	h.waitFor("dropped", func() bool {
		return h.a.Phase.Peek() == app.PhaseDisconnected && h.a.Dropped.Peek()
	})
	if !tt.HasText("连接已断开") || !tt.HasText("连接断开") {
		t.Errorf("disconnected banner missing; texts: %q", tt.Texts())
	}
	if !tt.HasExactText("已断开") {
		t.Errorf("status bar should say 已断开; texts: %q", tt.Texts())
	}
	if !tt.HasExactText("重连") || !tt.HasExactText("管理连接…") {
		t.Errorf("dropped empty state should offer 重连 and 管理连接…; texts: %q", tt.Texts())
	}
	if tt.HasText("app.log") {
		t.Errorf("old folder rows must not remain after disconnect; texts: %q", tt.Texts())
	}
	if info := shellTestButton(t, tt, "连接"); info.Disabled {
		t.Errorf("toolbar 连接 should be enabled after disconnect")
	}
	shellTestWantDisabled(t, tt, "管理连接…", false) // only the sidebar button remains reachable without ambiguity
	shellTestCheckInside(t, shellTestButton(t, tt, "重连").Bounds, 1000, 640, "banner/empty 重连")

	// The banner 重连 runs the app's reconnect and restores the folder.
	fs.setListError("/home/u", nil)
	if err := tt.Click("重连"); err != nil {
		t.Fatalf("click banner 重连: %v", err)
	}
	h.waitFor("reconnected", func() bool {
		return h.a.Phase.Peek() == app.PhaseConnected && h.a.NavPhase.Peek() == app.NavReady && h.a.CurrentPath.Peek() == "/home/u"
	})
	if !tt.HasText("app.log") {
		t.Errorf("entries not reloaded after reconnect; texts: %q", tt.Texts())
	}
	if tt.HasText("连接已断开") {
		t.Errorf("disconnected banner should clear after reconnect")
	}
	if !tt.HasText("已连接 u@h.example:22 · 只读") {
		t.Errorf("status not connected after reconnect; texts: %q", tt.Texts())
	}

	// Disconnect by the user: 未连接 (not 已断开), 新建连接, no retry banner.
	if err := tt.Click("断开"); err != nil {
		t.Fatalf("click 断开: %v", err)
	}
	h.waitFor("disconnected by user", func() bool {
		return h.a.Phase.Peek() == app.PhaseDisconnected
	})
	if !tt.HasExactText("未连接") || tt.HasExactText("已断开") {
		t.Errorf("manual disconnect should show 未连接 only; texts: %q", tt.Texts())
	}
	if !tt.HasExactText("新建连接") || tt.HasExactText("重连") {
		t.Errorf("manual disconnect empty state should offer 新建连接 only; texts: %q", tt.Texts())
	}
	if tt.HasText("连接已断开") {
		t.Errorf("no disconnected banner after a user-initiated disconnect")
	}

	// A failed connection attempt keeps retry available: 重连 + 管理连接… plus
	// an error banner with 重试 and 关闭.
	h.connector.setErr(remote.Wrap(remote.KindAuth, "auth", errors.New("auth failed")))
	if _, err := h.a.SubmitConnection(app.ConnectionInput{
		Host: "bad.example", Port: 22, Username: "u", AuthMethod: config.AuthPassword, Password: "wrong",
	}); err != nil {
		t.Fatalf("SubmitConnection (failing): %v", err)
	}
	h.waitFor("failed connect", func() bool {
		return h.a.Phase.Peek() == app.PhaseDisconnected && h.a.RetryAvailable.Peek()
	})
	if !tt.HasText("认证失败") {
		t.Errorf("auth failure banner missing; texts: %q", tt.Texts())
	}
	if !tt.HasExactText("重试") || !tt.HasExactText("关闭") {
		t.Errorf("failed connect banner should offer 重试 and 关闭; texts: %q", tt.Texts())
	}
	if !tt.HasExactText("重连") || !tt.HasExactText("管理连接…") {
		t.Errorf("failed connect empty state should offer 重连 and 管理连接…; texts: %q", tt.Texts())
	}
	if !tt.HasExactText("未连接") {
		t.Errorf("failed connect status should be 未连接; texts: %q", tt.Texts())
	}
	if err := tt.Click("关闭"); err != nil {
		t.Fatalf("close failure banner: %v", err)
	}
	tt.Frame()
	if tt.HasText("认证失败") {
		t.Errorf("failure banner did not close")
	}
	if !tt.HasExactText("重连") || !tt.HasExactText("管理连接…") {
		t.Errorf("retry affordances must survive closing the banner; texts: %q", tt.Texts())
	}

	shellTestCheckDiagnostics(t, tt)
}

func TestShellLoadingAndEmptyStates(t *testing.T) {
	fs := shellTestNewFS()
	// /var/log exists but is empty.
	h := shellTestMount(t, fs, config.Default(), 1000, 640)
	tt := h.tt

	// Connecting state with a connector that stays pending.
	release := make(chan struct{})
	h.connector.mu.Lock()
	h.connector.block = release
	h.connector.mu.Unlock()
	if _, err := h.a.SubmitConnection(app.ConnectionInput{
		Host: "slow.example", Port: 22, Username: "u", AuthMethod: config.AuthPassword, Password: "pw",
	}); err != nil {
		t.Fatalf("SubmitConnection: %v", err)
	}
	tt.Frame()
	if !tt.HasText("正在连接…") {
		t.Errorf("connecting text missing; texts: %q", tt.Texts())
	}
	if info, ok := tt.AccessByRole(mgo.RoleButton, "取消"); !ok || info.Disabled {
		t.Errorf("toolbar connect button should read 取消 and be enabled while connecting; ok=%v info=%+v", ok, info)
	}
	if _, ok := tt.AccessByRole(mgo.RoleButton, "连接"); ok {
		t.Errorf("toolbar button must not read 连接 while connecting")
	}
	if shellTestButton(t, tt, "取消").Disabled {
		t.Errorf("取消 (disconnect while connecting) should be enabled")
	}
	shellTestWantDisabled(t, tt, "管理连接…", true)
	shellTestWantDisabled(t, tt, "家目录", true)
	shellTestWantDisabled(t, tt, "根目录 /", true)
	shellTestWantDisabled(t, tt, "刷新", true)

	// Cancel the pending connection from the toolbar.
	if err := tt.Click("取消"); err != nil {
		t.Fatalf("click 取消: %v", err)
	}
	h.waitFor("canceled connect", func() bool {
		return h.a.Phase.Peek() == app.PhaseDisconnected
	})
	close(release)
	if !tt.HasText("新建连接") {
		t.Errorf("canceled connect should return to disconnected state; texts: %q", tt.Texts())
	}

	// Slow list shows loading without old rows.
	h.connector.mu.Lock()
	h.connector.block = nil
	h.connector.mu.Unlock()

	h.connect("h.example", "u", 22)
	if err := tt.Click("根目录 /"); err != nil {
		t.Fatalf("click 根目录 /: %v", err)
	}
	h.waitFor("root ready", func() bool {
		return h.a.CurrentPath.Peek() == "/" && h.a.NavPhase.Peek() == app.NavReady
	})
	r, ok := tt.Find("var")
	if !ok {
		t.Fatalf("var row not found; texts: %q", tt.Texts())
	}
	// Hold List(/var) open so the loading state is observable.
	gate := make(chan struct{})
	started := make(chan struct{}, 1)
	fs.mu.Lock()
	fs.blockListDir = "/var"
	fs.blockListCh = gate
	fs.listStarted = started
	fs.mu.Unlock()

	shellTestDoubleClick(tt, r.Center())
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatalf("List(/var) did not start; phase=%v nav=%v texts=%q", h.a.Phase.Peek(), h.a.NavPhase.Peek(), tt.Texts())
	}
	tt.Frame()
	if !tt.HasExactText("正在加载…") {
		t.Errorf("loading indicator missing; texts: %q", tt.Texts())
	}
	if h.a.CurrentPath.Peek() != "/var" {
		t.Errorf("target path not committed to the breadcrumb while loading: %q", h.a.CurrentPath.Peek())
	}
	if tt.HasText("文件列表") {
		t.Errorf("loading state must not keep the old folder's rows; texts: %q", tt.Texts())
	}
	if !tt.HasText("0 项") {
		t.Errorf("status should count 0 entries while loading; texts: %q", tt.Texts())
	}
	close(gate)
	fs.mu.Lock()
	fs.blockListDir, fs.blockListCh, fs.listStarted = "", nil, nil
	fs.mu.Unlock()
	h.waitFor("/var ready", func() bool {
		return h.a.CurrentPath.Peek() == "/var" && h.a.NavPhase.Peek() == app.NavReady
	})
	r, ok = tt.Find("log")
	if !ok {
		t.Fatalf("log row not found; texts: %q", tt.Texts())
	}
	shellTestDoubleClick(tt, r.Center())
	h.waitFor("/var/log ready", func() bool {
		return h.a.CurrentPath.Peek() == "/var/log" && h.a.NavPhase.Peek() == app.NavReady
	})
	if !tt.HasExactText("此文件夹为空") {
		t.Errorf("empty folder state missing; texts: %q", tt.Texts())
	}
	if !tt.HasText("0 项") {
		t.Errorf("status should show 0 项 for the empty folder; texts: %q", tt.Texts())
	}
	if tt.HasText("文件列表") {
		t.Errorf("empty folder should not show the file table")
	}
	shellTestCheckDiagnostics(t, tt)
}

func TestShellSortingAndHiddenToggle(t *testing.T) {
	fs := shellTestNewFS()
	now := time.Date(2026, 12, 20, 10, 30, 0, 0, time.UTC)
	fs.setDir("/home/u",
		remote.Entry{Path: "/home/u/b_dir", Name: "b_dir", IsDir: true, Mode: iofs.ModeDir | 0o755, ModTime: now},
		remote.Entry{Path: "/home/u/A_dir", Name: "A_dir", IsDir: true, Mode: iofs.ModeDir | 0o755, ModTime: now},
		remote.Entry{Path: "/home/u/z.txt", Name: "z.txt", Size: 8, Mode: 0o644, ModTime: now},
		remote.Entry{Path: "/home/u/B.txt", Name: "B.txt", Size: 2048, Mode: 0o644, ModTime: now},
		remote.Entry{Path: "/home/u/.hidden", Name: ".hidden", Size: 1, Mode: 0o644, ModTime: now},
	)
	fs.files["/home/u/z.txt"] = []byte("zzzzzzzz")
	fs.files["/home/u/B.txt"] = bytes.Repeat([]byte("B"), 2048)
	fs.files["/home/u/.hidden"] = []byte("h")

	h := shellTestMount(t, fs, config.Default(), 1280, 800)
	tt := h.tt
	h.connect("h.example", "u", 22)

	rowY := func(text string) float32 {
		t.Helper()
		r, ok := tt.Find(text)
		if !ok {
			t.Fatalf("row %q not found; texts: %q", text, tt.Texts())
		}
		return r.Y
	}
	ascending := []string{"A_dir", "b_dir", "B.txt", "z.txt"}
	for i := 1; i < len(ascending); i++ {
		if rowY(ascending[i-1]) >= rowY(ascending[i]) {
			t.Errorf("default order wrong: %q (y=%v) should be above %q (y=%v)", ascending[i-1], rowY(ascending[i-1]), ascending[i], rowY(ascending[i]))
		}
	}
	if !tt.HasText("4 项") {
		t.Errorf("expected 4 visible entries; texts: %q", tt.Texts())
	}

	// Clicking the 名称 header flips to descending; folders still come first.
	if err := tt.Click("名称"); err != nil {
		t.Fatalf("click 名称 header: %v", err)
	}
	tt.Frame()
	descending := []string{"b_dir", "A_dir", "z.txt", "B.txt"}
	for i := 1; i < len(descending); i++ {
		if rowY(descending[i-1]) >= rowY(descending[i]) {
			t.Errorf("descending order wrong: %q should be above %q; texts: %q", descending[i-1], descending[i], tt.Texts())
		}
	}

	// Size values are formatted (base 1024) and folders show a dash.
	if !tt.HasExactText("2.00 KB") {
		t.Errorf("size cell for B.txt missing; texts: %q", tt.Texts())
	}

	// Clicking 大小 sorts by the stable "size" column ID: ascending then
	// descending; folders stay first, ties break by name.
	if err := tt.Click("大小"); err != nil {
		t.Fatalf("click 大小 header: %v", err)
	}
	tt.Frame()
	sizeAsc := []string{"A_dir", "b_dir", "z.txt", "B.txt"}
	for i := 1; i < len(sizeAsc); i++ {
		if rowY(sizeAsc[i-1]) >= rowY(sizeAsc[i]) {
			t.Errorf("size ascending order wrong: %q should be above %q; texts: %q", sizeAsc[i-1], sizeAsc[i], tt.Texts())
		}
	}
	if err := tt.Click("大小"); err != nil {
		t.Fatalf("click 大小 header again: %v", err)
	}
	tt.Frame()
	sizeDesc := []string{"b_dir", "A_dir", "B.txt", "z.txt"}
	for i := 1; i < len(sizeDesc); i++ {
		if rowY(sizeDesc[i-1]) >= rowY(sizeDesc[i]) {
			t.Errorf("size descending order wrong: %q should be above %q; texts: %q", sizeDesc[i-1], sizeDesc[i], tt.Texts())
		}
	}

	// Refreshing keeps the chosen sort order and the folder's rows come back.
	before := fs.listCount()
	if err := tt.Click("刷新"); err != nil {
		t.Fatalf("click 刷新: %v", err)
	}
	h.waitFor("refresh complete", func() bool {
		return fs.listCount() > before && h.a.NavPhase.Peek() == app.NavReady
	})
	for i := 1; i < len(sizeDesc); i++ {
		if rowY(sizeDesc[i-1]) >= rowY(sizeDesc[i]) {
			t.Errorf("refresh lost the sort order: %q should be above %q; texts: %q", sizeDesc[i-1], sizeDesc[i], tt.Texts())
		}
	}

	// Hidden files toggle: shows dotfiles and persists the preference.
	if err := tt.Click("隐藏文件"); err != nil {
		t.Fatalf("click 隐藏文件: %v", err)
	}
	tt.Frame()
	if !h.a.ShowHidden.Peek() || !tt.Checked("隐藏文件") {
		t.Errorf("隐藏文件 toggle did not turn on")
	}
	if !tt.HasExactText(".hidden") || !tt.HasText("5 项") {
		t.Errorf("hidden file not listed/counted; texts: %q", tt.Texts())
	}
	if cfg := h.savedConfig(); !cfg.ShowHidden {
		t.Errorf("ShowHidden was not persisted")
	}
	if err := tt.Click("隐藏文件"); err != nil {
		t.Fatalf("click 隐藏文件 again: %v", err)
	}
	tt.Frame()
	if h.a.ShowHidden.Peek() || tt.HasExactText(".hidden") {
		t.Errorf("隐藏文件 toggle did not hide the dotfile again")
	}

	// The old 预览 toggle that collapsed a split pane is gone: the list keeps
	// the full width beside the sidebar and the preference is not persisted
	// under a new name. (PreviewVisible in config is a legacy field the UI no
	// longer reads or writes.)
	table, ok := tt.Find("文件列表")
	if !ok {
		t.Fatalf("file table not found")
	}
	if table.W < 1280-200-20 {
		t.Errorf("file table %+v does not span the content area beside the sidebar", table)
	}
	if tt.HasExactText("预览") || tt.HasExactText("隐藏预览窗") {
		t.Errorf("legacy preview-pane controls must be gone; texts: %q", tt.Texts())
	}
	if cfg := h.savedConfig(); !cfg.PreviewVisible {
		t.Errorf("toggling unrelated preferences must not change the legacy PreviewVisible field")
	}

	shellTestCheckDiagnostics(t, tt)
}

func TestShellContextMenu(t *testing.T) {
	fs := shellTestNewFS()
	h := shellTestMount(t, fs, config.Default(), 1280, 800)
	tt := h.tt
	h.connect("h.example", "u", 22)

	forbidden := []string{"改名", "重命名", "删除", "上传", "新建", "新建文件夹"}

	// Cell menu on a file row: right-clicking an unselected row chooses it.
	if err := tt.RightClick("app.log"); err != nil {
		t.Fatalf("right-click app.log row: %v", err)
	}
	tt.Frame()
	menu := tt.Menu()
	want := []string{"预览", "下载到本地…", "复制文件", "复制远程路径", "排序方式", "刷新", "隐藏文件", "断开"}
	if !slices.Equal(menu, want) {
		t.Fatalf("file cell menu = %q, want %q", menu, want)
	}
	for _, bad := range forbidden {
		for _, label := range menu {
			if strings.Contains(label, bad) {
				t.Errorf("context menu exposes forbidden item %q", label)
			}
		}
	}
	if got := sortedStringKeys(h.a.Selected.PeekKeys()); !slices.Equal(got, []string{"/home/u/app.log"}) {
		t.Errorf("right-click on unselected row should select it; selection = %v", got)
	}
	items := shellTestMenuItems(tt)
	if !items["预览"] || !items["下载到本地…"] || !items["复制文件"] || !items["复制远程路径"] || !items["刷新"] || !items["断开"] {
		t.Errorf("enabled states wrong with a selected ordinary file: %v", items)
	}
	if shellTestMenuChecked(tt, "隐藏文件") {
		t.Errorf("隐藏文件 should not be checked yet")
	}

	// Choosing a checkable item toggles the state and closes the menu.
	if err := tt.ChooseMenuItem("隐藏文件"); err != nil {
		t.Fatalf("choose 隐藏文件: %v", err)
	}
	tt.Frame()
	if !h.a.ShowHidden.Peek() {
		t.Errorf("menu 隐藏文件 did not toggle ShowHidden")
	}
	if !tt.HasExactText(".bashrc") {
		t.Errorf("hidden file did not appear after menu toggle; texts: %q", tt.Texts())
	}

	// Folder row: first item becomes 打开.
	if err := tt.RightClick("docs"); err != nil {
		t.Fatalf("right-click docs row: %v", err)
	}
	tt.Frame()
	if got := tt.Menu(); len(got) == 0 || got[0] != "打开" {
		t.Errorf("folder menu first item = %v, want 打开; menu=%q", got, tt.Menu())
	}
	if checked := shellTestMenuChecked(tt, "隐藏文件"); !checked {
		t.Errorf("隐藏文件 should now be checked in the menu")
	}
	// Blank area of the list pane: the same menu; the selected entry is the
	// folder (right-clicked above), so the first item is 打开.
	table, ok := tt.Find("文件列表")
	if !ok {
		t.Fatalf("file table not found")
	}
	blank := mgo.Point{X: table.X + table.W/2, Y: table.Y + table.H - 12}
	tt.RightClickAt(blank)
	tt.Frame()
	menu = tt.Menu()
	want = []string{"打开", "在新窗口打开", "打开 Shell", "固定到快速访问", "下载到本地…", "复制文件", "复制远程路径", "排序方式", "刷新", "隐藏文件", "断开"}
	if !slices.Equal(menu, want) {
		t.Fatalf("blank-area menu = %q, want %q", menu, want)
	}
	items = shellTestMenuItems(tt)
	if !items["打开"] || items["下载到本地…"] || items["复制文件"] {
		t.Errorf("folder selected: 打开 should be enabled and 下载 disabled; items=%v", items)
	}

	// With no selection, the blank-area menu disables the open/preview item.
	h.a.Selected.Clear()
	tt.Frame()
	tt.RightClickAt(blank)
	tt.Frame()
	items = shellTestMenuItems(tt)
	if _, ok := items["打开/预览"]; !ok {
		t.Errorf("blank-area menu without a single selection should show disabled 打开/预览; menu=%q", tt.Menu())
	} else if items["打开/预览"] {
		t.Errorf("打开/预览 should be disabled without a target")
	}
	if items["下载到本地…"] || items["复制远程路径"] {
		t.Errorf("download and copy must be disabled without a selection; items=%v", items)
	}
	tt.CloseMenu()
	tt.Frame()

	// Disconnected: everything that needs a session is disabled, 连接… opens
	// the connection manager and preference toggles stay usable.
	h.a.Disconnect()
	tt.Frame()
	if !tt.HasExactText("新建连接") {
		t.Fatalf("expected disconnected state; texts: %q", tt.Texts())
	}
	if err := tt.RightClick("连接到 Linux 主机后，可在这里只读浏览远程文件。"); err != nil {
		t.Fatalf("right-click disconnected empty state: %v", err)
	}
	tt.Frame()
	menu = tt.Menu()
	want = []string{"打开/预览", "在新窗口打开", "打开 Shell", "固定到快速访问", "下载到本地…", "复制文件", "复制远程路径", "排序方式", "刷新", "隐藏文件", "连接…"}
	if !slices.Equal(menu, want) {
		t.Fatalf("disconnected menu = %q, want %q", menu, want)
	}
	items = shellTestMenuItems(tt)
	for _, disabled := range []string{"打开/预览", "在新窗口打开", "打开 Shell", "固定到快速访问", "下载到本地…", "复制文件", "复制远程路径", "刷新"} {
		if enabled, ok := items[disabled]; !ok || enabled {
			t.Errorf("%q should be disabled while disconnected; menu=%v", disabled, items)
		}
	}
	for _, enabled := range []string{"隐藏文件", "连接…"} {
		if !items[enabled] {
			t.Errorf("%q should be enabled while disconnected; menu=%v", enabled, items)
		}
	}
	if err := tt.ChooseMenuItem("连接…"); err != nil {
		t.Fatalf("choose 连接…: %v", err)
	}
	tt.Frame()
	if !tt.HasExactText("连接管理") {
		t.Errorf("menu 连接… did not open the connection manager")
	}

	shellTestCheckDiagnostics(t, tt)
}

func TestShellStatusBarDownload(t *testing.T) {
	fs := shellTestNewFS()
	h := shellTestMount(t, fs, config.Default(), 900, 560)
	tt := h.tt
	h.connect("h.example", "u", 22)

	if tt.HasExactText("取消") || tt.HasText("下载进度") || tt.HasText("big.iso") {
		t.Errorf("download controls must be hidden while idle; texts: %q", tt.Texts())
	}

	// Known total progress.
	h.a.Download.Set(&app.DownloadState{Name: "big.iso", Dest: `C:\tmp\big.iso`, Written: 3 * 1024 * 1024, Total: 12 * 1024 * 1024})
	tt.Frame()
	if !tt.HasExactText("big.iso") {
		t.Errorf("download file name not shown; texts: %q", tt.Texts())
	}
	if !tt.HasText("3.00 MB / 12.0 MB") {
		t.Errorf("download amount not shown; texts: %q", tt.Texts())
	}
	prog, ok := tt.AccessByRole(mgo.RoleProgress, "下载进度")
	if !ok {
		t.Fatalf("download progress bar not accessible; access: %s", shellTestAccessSummary(tt))
	}
	if prog.Bounds.W <= 0 || prog.Bounds.H <= 0 {
		t.Errorf("progress bar has no visible box: %+v", prog.Bounds)
	}
	shellTestCheckInside(t, prog.Bounds, 900, 560, "download progress bar")
	if cancel := shellTestButton(t, tt, "取消"); cancel.Disabled {
		t.Errorf("取消 should be enabled during a download")
	}
	shellTestCheckInside(t, shellTestButton(t, tt, "取消").Bounds, 900, 560, "download cancel")

	// Cancel goes through app.CancelDownload: the state flips to canceling.
	if err := tt.Click("取消"); err != nil {
		t.Fatalf("click 取消: %v", err)
	}
	tt.Frame()
	d := h.a.Download.Peek()
	if d == nil || !d.Canceling {
		t.Fatalf("CancelDownload did not mark the download canceling: %+v", d)
	}
	if !tt.HasExactText("取消中…") {
		t.Errorf("cancel button should read 取消中…; texts: %q", tt.Texts())
	}
	if info := shellTestButton(t, tt, "取消中…"); !info.Disabled {
		t.Errorf("取消中… must be disabled")
	}

	// Unknown total: indeterminate progress and 未知大小 text.
	h.a.Download.Set(&app.DownloadState{Name: "stream.bin", Written: 5000, UnknownTotal: true})
	tt.Frame()
	if !tt.HasText("4.88 KB / 未知大小") {
		t.Errorf("unknown-total amount not shown; texts: %q", tt.Texts())
	}
	if info := shellTestButton(t, tt, "取消"); info.Disabled {
		t.Errorf("取消 should be enabled again for the new state")
	}

	// Idle again: right side is empty and status counts still work.
	h.a.Download.Set(nil)
	tt.Frame()
	if tt.HasText("stream.bin") || tt.HasExactText("取消") {
		t.Errorf("download controls must disappear when idle; texts: %q", tt.Texts())
	}
	if _, ok := tt.AccessByRole(mgo.RoleProgress, "下载进度"); ok {
		t.Errorf("progress bar should unmount when idle")
	}

	// Counts: select mixed rows (1 ordinary file + 1 symlink) -> 下载 enabled.
	h.a.Selected.Replace("/home/u/app.log", "/home/u/link")
	tt.Frame()
	if !tt.HasText("3 项 · 已选 2 项") {
		t.Errorf("selection count missing; texts: %q", tt.Texts())
	}
	shellTestWantDisabled(t, tt, "下载", false)

	// Only non-ordinary items (folder + symlink) -> 下载 disabled.
	h.a.Selected.Replace("/home/u/docs", "/home/u/link")
	tt.Frame()
	if !tt.HasText("3 项 · 已选 2 项") {
		t.Errorf("non-ordinary selection count missing; texts: %q", tt.Texts())
	}
	shellTestWantDisabled(t, tt, "下载", true)

	// Count-only bindings still follow the selection: one ordinary file
	// enables download, clearing removes the count and disables it again.
	h.a.Selected.Replace("/home/u/app.log")
	tt.Frame()
	if !tt.HasText("3 项 · 已选 1 项") {
		t.Errorf("single-selection count missing; texts: %q", tt.Texts())
	}
	shellTestWantDisabled(t, tt, "下载", false)
	h.a.Selected.Clear()
	tt.Frame()
	if !tt.HasText("3 项") || tt.HasText("已选") {
		t.Errorf("count after clearing selection is wrong; texts: %q", tt.Texts())
	}
	shellTestWantDisabled(t, tt, "下载", true)

	shellTestCheckDiagnostics(t, tt)
}

func TestShellMinimumWindowLayout(t *testing.T) {
	fs := shellTestNewFS()
	h := shellTestMount(t, fs, config.Default(), 900, 560)
	tt := h.tt
	h.connect("very-long-host-name.example.internal", "someuser", 22222)

	// Tab strip, toolbar, sidebar and status bar controls stay reachable at
	// the minimum window size.
	for _, name := range []string{"后退", "前进", "上一级", "刷新", "隐藏文件", "下载", "断开", "家目录", "根目录 /", "管理连接…"} {
		info := shellTestButton(t, tt, name)
		shellTestCheckInside(t, info.Bounds, 900, 560, "button "+name)
	}
	tabList, ok := tt.AccessByRole(mgo.RoleTabList, "标签页")
	if !ok {
		t.Fatalf("tab strip missing at the minimum size; access: %s", shellTestAccessSummary(tt))
	}
	shellTestCheckInside(t, tabList.Bounds, 900, 560, "tab strip at 900x560")
	newTab := shellTestButton(t, tt, "新建标签页")
	shellTestCheckInside(t, newTab.Bounds, 900, 560, "新建标签页 at 900x560")
	tab, ok := tt.AccessByRole(mgo.RoleTab, "u")
	if !ok {
		t.Fatalf("connected tab title u missing; access: %s", shellTestAccessSummary(tt))
	}
	shellTestCheckInside(t, tab.Bounds, 900, 560, "tab at 900x560")
	if !tab.Selected {
		t.Errorf("the connected tab should be selected")
	}
	if shellTestOverlaps(tab.Bounds, newTab.Bounds) {
		t.Errorf("tab %+v overlaps 新建标签页 %+v", tab.Bounds, newTab.Bounds)
	}
	toolbarNames := []string{"后退", "前进", "上一级", "刷新", "隐藏文件", "下载", "断开"}
	for i, a := range toolbarNames {
		ra := shellTestButton(t, tt, a).Bounds
		if shellTestOverlaps(tabList.Bounds, ra) || shellTestOverlaps(newTab.Bounds, ra) {
			t.Errorf("tab strip %+v / 新建标签页 %+v overlaps toolbar button %q %+v", tabList.Bounds, newTab.Bounds, a, ra)
		}
		for _, b := range toolbarNames[i+1:] {
			rb := shellTestButton(t, tt, b).Bounds
			if shellTestOverlaps(ra, rb) {
				t.Errorf("toolbar buttons %q %+v and %q %+v overlap", a, ra, b, rb)
			}
		}
	}

	// Sidebar takes 200 DIP on the left; the list fills the rest. There is no
	// split divider or preview column any more.
	if b := shellTestButton(t, tt, "家目录").Bounds; b.X+b.W > 205 {
		t.Errorf("sidebar buttons should stay within the 200 DIP sidebar: %+v", b)
	}
	if _, ok := tt.Find("Divider"); ok {
		t.Errorf("legacy split divider must not exist in the tabbed browser layout")
	}
	table, ok := tt.Find("文件列表")
	if !ok {
		t.Fatalf("file table missing at the minimum size; texts: %q", tt.Texts())
	}
	shellTestCheckInside(t, table, 900, 560, "file table at 900x560")
	if table.X < 199.5 {
		t.Errorf("file table %+v overlaps the 200 DIP sidebar", table)
	}
	if table.Y < 36+50-0.5 {
		t.Errorf("file table %+v overlaps the tab strip/toolbar rows", table)
	}
	if b := shellTestButton(t, tt, "家目录").Bounds; shellTestOverlaps(table, b) {
		t.Errorf("file table %+v overlaps sidebar button %+v", table, b)
	}

	// The status text is truncated with SingleLine rather than pushing the bar
	// outside the window.
	left, ok := tt.Find("已连接 someuser@very-long-host-name.example.internal:22222 · 只读")
	if !ok {
		// The Text is labelled by its content; it should still be found.
		t.Errorf("connected status text not found")
	} else {
		shellTestCheckInside(t, left, 900, 560, "status text")
	}

	// Long download names also stay inside the window.
	h.a.Download.Set(&app.DownloadState{
		Name:    "a-very-long-download-file-name-that-should-not-push-the-status-bar.tar.gz",
		Written: 1024, Total: 4096,
	})
	tt.Frame()
	shellTestCheckInside(t, shellTestButton(t, tt, "取消").Bounds, 900, 560, "cancel at 900")
	if info, ok := tt.AccessByRole(mgo.RoleProgress, "下载进度"); ok {
		shellTestCheckInside(t, info.Bounds, 900, 560, "progress at 900")
		cancel := shellTestButton(t, tt, "取消").Bounds
		counts, hasCounts := tt.Find("3 项")
		if !hasCounts {
			t.Errorf("status counts missing with a download at 900x560; texts: %q", tt.Texts())
		} else if shellTestOverlaps(counts, info.Bounds) || shellTestOverlaps(counts, cancel) {
			t.Errorf("status counts %+v overlap the download card: progress %+v cancel %+v", counts, info.Bounds, cancel)
		}
		if shellTestOverlaps(info.Bounds, cancel) {
			t.Errorf("download progress %+v overlaps cancel %+v", info.Bounds, cancel)
		}
	} else {
		t.Errorf("progress bar missing with download at 900x560")
	}
	shellTestCheckDiagnostics(t, tt)
}

func TestShellTableLayoutPersistence(t *testing.T) {
	fs := shellTestNewFS()
	h := shellTestMount(t, fs, config.Default(), 1280, 800)
	tt := h.tt
	// Mounting alone must not write the layout back to config.json.
	if raw, err := os.ReadFile(h.cfgPath); err != nil || string(raw) != h.initialRaw {
		t.Errorf("mounting changed config.json: err=%v\nbefore: %s\nafter:  %s", err, h.initialRaw, raw)
	}
	h.connect("h.example", "u", 22)

	layout := mgo.TableLayout{
		Order:  []string{"size", "type", "modified", "name"},
		Widths: map[string]float32{"name": 220, "modified": 160, "type": 100, "size": 90},
	}
	h.a.SaveTableLayout(layout)
	tt.Frame()

	cfg := h.savedConfig()
	var got mgo.TableLayout
	if err := json.Unmarshal(cfg.TableColumns, &got); err != nil {
		t.Fatalf("saved table_columns is not a TableLayout: %v (%s)", err, cfg.TableColumns)
	}
	if !got.Equal(layout) {
		t.Errorf("saved table layout = %+v, want %+v", got, layout)
	}

	// The table follows the new column order.
	x := func(title string) float32 {
		t.Helper()
		r, ok := tt.Find(title)
		if !ok {
			t.Fatalf("column title %q not found; texts: %q", title, tt.Texts())
		}
		return r.X
	}
	if !(x("大小") < x("类型") && x("类型") < x("修改时间") && x("修改时间") < x("名称")) {
		t.Errorf("table columns did not follow the saved order: size=%v type=%v modified=%v name=%v",
			x("大小"), x("类型"), x("修改时间"), x("名称"))
	}
	shellTestCheckDiagnostics(t, tt)
}

// TestShellTableLayoutUserChangePersists is the user-driven counterpart of
// TestShellTableLayoutPersistence: dragging a column edge in the real table
// changes the table's layout, and the browser window must persist that change
// to config.json through the app.
func TestShellTableLayoutUserChangePersists(t *testing.T) {
	fs := shellTestNewFS()
	h := shellTestMount(t, fs, config.Default(), 1280, 800)
	tt := h.tt
	h.connect("h.example", "u", 22)

	before := h.a.TableLayout.Peek()
	head, ok := tt.Find("修改时间")
	if !ok {
		t.Fatalf("column header 修改时间 not found; texts: %q", tt.Texts())
	}
	// Drag the right edge of the column header 30 DIPs to the right, in two
	// moves as a pointer does (the table saves on release).
	x, y := head.X+head.W-2, head.Y+head.H/2
	tt.Press(mgo.Point{X: x, Y: y}, 0)
	tt.MoveTo(mgo.Point{X: x + 10, Y: y})
	tt.MoveTo(mgo.Point{X: x + 30, Y: y})
	tt.Release(mgo.Point{X: x + 30, Y: y})
	tt.Frame()
	after := h.a.TableLayout.Peek()
	if after.Equal(before) {
		t.Fatalf("dragging the 修改时间 header edge did not change the table layout; header=%+v layout=%+v", head, after)
	}
	if got := after.Widths["modified"]; got < 175 {
		t.Errorf("table layout after dragging 30 DIPs = %+v, want modified width about 178", after)
	}
	cfg := h.savedConfig()
	if len(cfg.TableColumns) == 0 {
		t.Fatalf("table layout changed in memory to %+v but config.json has no table_columns: the browser window does not forward user layout changes to app.SaveTableLayout", after)
	}
	var saved mgo.TableLayout
	if err := json.Unmarshal(cfg.TableColumns, &saved); err != nil {
		t.Fatalf("saved table_columns is not a TableLayout: %v (%s)", err, cfg.TableColumns)
	}
	if !saved.Equal(after) {
		t.Fatalf("config.json table_columns = %+v, but the table's layout is %+v: user layout changes are not persisted through app.SaveTableLayout", saved, after)
	}
	shellTestCheckDiagnostics(t, tt)
}

func TestShellBannerKindsAndActions(t *testing.T) {
	fs := shellTestNewFS()
	h := shellTestMount(t, fs, config.Default(), 1000, 640)
	tt := h.tt

	for _, c := range []struct {
		kind app.BannerKind
		text string
	}{
		{app.BannerWarning, "警告"},
		{app.BannerError, "错误"},
		{app.BannerDisconnected, "连接断开"},
	} {
		h.a.Banner.Set(&app.Banner{Kind: c.kind, Message: "消息-" + c.text})
		tt.Frame()
		if !tt.HasText("消息-"+c.text) || !tt.HasExactText(c.text) {
			t.Errorf("banner %q not shown with its kind label; texts: %q", c.kind, tt.Texts())
		}
		close := shellTestButton(t, tt, "关闭")
		shellTestCheckInside(t, close.Bounds, 1000, 640, "banner 关闭")
		if err := tt.Click("关闭"); err != nil {
			t.Fatalf("click banner 关闭: %v", err)
		}
		tt.Frame()
		if tt.HasText("消息-" + c.text) {
			t.Errorf("banner %q not dismissed by 关闭", c.kind)
		}
	}

	for _, c := range []struct {
		action app.BannerAction
		label  string
	}{
		{app.ActionReconnect, "重连"},
		{app.ActionRetryConnect, "重试"},
	} {
		h.a.Banner.Set(&app.Banner{Kind: app.BannerWarning, Message: "需要操作", Action: c.action})
		tt.Frame()
		info, ok := tt.AccessByRole(mgo.RoleButton, c.label)
		if !ok || info.Disabled {
			t.Errorf("banner action %q missing or disabled (ok=%v info=%+v)", c.label, ok, info)
		}
		shellTestCheckInside(t, info.Bounds, 1000, 640, "banner action "+c.label)
		if err := tt.Click("关闭"); err != nil {
			t.Fatalf("click banner 关闭: %v", err)
		}
		tt.Frame()
	}

	h.a.Banner.Set(&app.Banner{Kind: app.BannerWarning, Message: "仅消息"})
	tt.Frame()
	for _, label := range []string{"重连", "重试"} {
		if _, ok := tt.AccessByRole(mgo.RoleButton, label); ok {
			t.Errorf("banner with ActionNone must not show %q", label)
		}
	}
	h.a.DismissBanner()
	tt.Frame()
	if tt.HasText("仅消息") {
		t.Errorf("DismissBanner did not clear the banner")
	}
	shellTestCheckDiagnostics(t, tt)
}

func TestShellCleanupOfLastWindowShutsDownApp(t *testing.T) {
	fs := shellTestNewFS()
	h := shellTestMount(t, fs, config.Default(), 900, 560)
	h.tt.Close()
	h.closed = true
	_, err := h.a.SubmitConnection(app.ConnectionInput{
		Host: "h.example", Port: 22, Username: "u", AuthMethod: config.AuthPassword, Password: "pw",
	})
	if err == nil || !strings.Contains(err.Error(), "退出") {
		t.Errorf("after the window closed, the root cleanup should have shut the app down; SubmitConnection err=%v", err)
	}
	if _, ok := windowManagers.Load(h.a); ok {
		t.Errorf("window manager still registered after the last directory window closed")
	}
}

func TestFilterShowHiddenReactivityFocusSeqAndEscapeFromList(t *testing.T) {
	fs := shellTestNewFS()
	h := shellTestMount(t, fs, config.Default(), 1100, 700)
	tt := h.tt
	win := h.a.BrowserWindows()[0]
	h.connect("h.example", "u", 22)
	tab := win.ActiveTabPeek()

	// Ctrl+F opens the filter bar and bumps FilterFocusSeq.
	tt.Key(mgo.Ctrl, mgo.KeyF)
	tt.Frame()
	if !tab.FilterOpen.Peek() {
		t.Fatal("Ctrl+F did not open the filter bar")
	}
	seq1 := tab.FilterFocusSeq.Peek()
	if seq1 == 0 {
		t.Fatal("Ctrl+F did not increment FilterFocusSeq")
	}

	// Active filter shows 1 / 3 with hidden files off; toggling ShowHidden
	// updates the denominator immediately to 1 / 4.
	tab.SetFilterQuery("app")
	tt.Frame()
	if !tt.HasExactText("1 / 3") {
		t.Fatalf("expected filter counter 1 / 3 with hidden off; texts=%q", tt.Texts())
	}
	h.a.SetShowHidden(true)
	tt.Frame()
	if !tt.HasExactText("1 / 4") {
		t.Fatalf("expected filter counter 1 / 4 after ShowHidden=true; texts=%q", tt.Texts())
	}
	h.a.SetShowHidden(false)
	tt.Frame()
	if !tt.HasExactText("1 / 3") {
		t.Fatalf("expected filter counter 1 / 3 after ShowHidden=false; texts=%q", tt.Texts())
	}

	// Pressing Ctrl+F while already open bumps FilterFocusSeq again.
	tt.Key(mgo.Ctrl, mgo.KeyF)
	tt.Frame()
	if got := tab.FilterFocusSeq.Peek(); got != seq1+1 {
		t.Fatalf("second Ctrl+F seq = %d, want %d", got, seq1+1)
	}

	// Escape handled via handleFileViewKey closes the filter bar.
	if !handleFileViewKey(h.a, tab, mgo.KeyEvent{Key: mgo.KeyEscape}) {
		t.Fatal("handleFileViewKey did not consume Escape while filter open")
	}
	tt.Frame()
	if tab.FilterOpen.Peek() || tab.FilterQuery.Peek() != "" {
		t.Fatalf("Escape did not clear/close filter: open=%v query=%q", tab.FilterOpen.Peek(), tab.FilterQuery.Peek())
	}
	if handleFileViewKey(h.a, tab, mgo.KeyEvent{Key: mgo.KeyEscape}) {
		t.Fatal("handleFileViewKey unexpectedly consumed Escape while filter closed")
	}
	shellTestCheckDiagnostics(t, tt)
}

func TestShellMultiFileDownloadUI(t *testing.T) {
	oldSave := saveDownloadDialog
	oldOpenDir := openDirectoryDialog
	t.Cleanup(func() {
		saveDownloadDialog = oldSave
		openDirectoryDialog = oldOpenDir
		downloadDialogOpen.Store(false)
	})

	destDir := t.TempDir()
	var saveCalls, dirCalls atomic.Int32
	var gotOpts mygo.OpenDialogOptions
	var optsMu sync.Mutex
	saveDownloadDialog = func(opts mygo.SaveDialogOptions) (string, error) {
		saveCalls.Add(1)
		return "", nil
	}
	openDirectoryDialog = func(opts mygo.OpenDialogOptions) ([]string, error) {
		optsMu.Lock()
		gotOpts = opts
		optsMu.Unlock()
		dirCalls.Add(1)
		return []string{destDir}, nil
	}

	fs := shellTestNewFS()
	now := time.Date(2026, 12, 20, 10, 30, 0, 0, time.UTC)
	fs.files["/home/u/notes.txt"] = []byte("note-body")
	fs.dirs["/home/u"] = append(fs.dirs["/home/u"], remote.Entry{
		Path: "/home/u/notes.txt", Name: "notes.txt", Size: int64(len("note-body")),
		ModTime: now, Mode: 0o644, Type: "file",
	})

	h := shellTestMount(t, fs, config.Default(), 1100, 700)
	tt := h.tt
	h.connect("h.example", "u", 22)

	// Multi-select two ordinary files + symlink.
	h.a.Selected.Replace("/home/u/app.log", "/home/u/notes.txt", "/home/u/link")
	tt.Frame()
	shellTestWantDisabled(t, tt, "下载", false)

	// Right-clicking a folder outside the multi-selection disables 下载到本地….
	if err := tt.RightClick("docs"); err != nil {
		t.Fatalf("right-click docs: %v", err)
	}
	tt.Frame()
	if items := shellTestMenuItems(tt); items["下载到本地…"] {
		t.Errorf("right-clicking unselected folder should disable 下载到本地…; items=%v", items)
	}
	tt.CloseMenu()
	tt.Frame()

	// Restore multi-selection and trigger download from the toolbar button.
	h.a.Selected.Replace("/home/u/app.log", "/home/u/notes.txt", "/home/u/link")
	tt.Frame()
	if err := tt.Click("下载"); err != nil {
		t.Fatalf("click 下载: %v", err)
	}
	h.waitFor("toolbar multi-file folder dialog completed", func() bool {
		return dirCalls.Load() == 1 && h.a.Download.Peek() == nil &&
			fileExists(filepath.Join(destDir, "app.log")) &&
			fileExists(filepath.Join(destDir, "notes.txt"))
	})
	if saveCalls.Load() != 0 {
		t.Fatalf("multi-file download unexpectedly called saveDownloadDialog %d times", saveCalls.Load())
	}
	optsMu.Lock()
	optsSnap := gotOpts
	optsMu.Unlock()
	if !optsSnap.Directory || !optsSnap.CreateDirectories || !strings.Contains(optsSnap.Title, "2 个文件") {
		t.Fatalf("unexpected openDirectoryDialog opts = %+v", optsSnap)
	}
	if h.a.LastDownloadDir() != destDir {
		t.Errorf("LastDownloadDir = %q, want %q", h.a.LastDownloadDir(), destDir)
	}

	// Trigger multi-file download from context menu on an item inside the selection.
	destDir2 := t.TempDir()
	openDirectoryDialog = func(opts mygo.OpenDialogOptions) ([]string, error) {
		dirCalls.Add(1)
		return []string{destDir2}, nil
	}
	if err := tt.RightClick("app.log"); err != nil {
		t.Fatalf("right-click app.log inside multi-selection: %v", err)
	}
	tt.Frame()
	if items := shellTestMenuItems(tt); !items["下载到本地…"] {
		t.Fatalf("right-clicking selected file in multi-selection should enable 下载到本地…; items=%v", items)
	}
	if err := tt.ChooseMenuItem("下载到本地…"); err != nil {
		t.Fatalf("choose 下载到本地…: %v", err)
	}
	h.waitFor("menu multi-file download completed", func() bool {
		return dirCalls.Load() == 2 && h.a.Download.Peek() == nil &&
			fileExists(filepath.Join(destDir2, "app.log")) &&
			fileExists(filepath.Join(destDir2, "notes.txt"))
	})
	if saveCalls.Load() != 0 {
		t.Fatalf("menu multi-file download unexpectedly called saveDownloadDialog %d times", saveCalls.Load())
	}

	// Status bar shows 1/3 badge for batch download.
	h.a.Download.Set(&app.DownloadState{
		Name:     "a.bin",
		Dest:     filepath.Join(destDir, "a.bin"),
		BatchDir: destDir,
		Index:    1,
		Count:    3,
		Written:  1024,
		Total:    4096,
	})
	tt.Frame()
	if !tt.HasExactText("1/3") {
		t.Errorf("batch download badge 1/3 missing from status bar; texts=%q", tt.Texts())
	}
	h.a.Download.Set(nil)
	tt.Frame()

	shellTestCheckDiagnostics(t, tt)
}

func fileExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}
