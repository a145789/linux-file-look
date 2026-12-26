package ui

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	mgo "github.com/egoist/mygo/ui"

	"linux-file-look/internal/app"
	"linux-file-look/internal/config"
	"linux-file-look/internal/thumbhelper"
)

func TestSettingsDefaultConnectionSelectionPersists(t *testing.T) {
	fs := shellTestNewFS()
	cfg := config.Default()
	cfg.Connections = []config.Connection{
		{ID: "alpha", Name: "Alpha", Host: "a.example", Port: 22, Username: "alice", AuthMethod: config.AuthPassword, RememberSecret: true},
		{ID: "beta", Name: "Beta", Host: "b.example", Port: 2222, Username: "bob", AuthMethod: config.AuthPassword, StartPath: "/var/log", RememberSecret: true},
	}
	h := shellTestMount(t, fs, cfg, 900, 560)
	tt := h.tt
	h.secrets.Set("conn/beta/password", "saved-beta-password")
	if tt.HasExactText("缩略图") {
		t.Fatalf("toolbar should not show a separate thumbnail entry; texts=%q", tt.Texts())
	}
	if err := tt.Click("设置"); err != nil {
		t.Fatalf("open settings: %v", err)
	}
	if !tt.HasExactText("设置") || !tt.HasExactText("默认连接") || !tt.HasExactText("远端加速与缩略图助手") {
		t.Fatalf("settings sections missing; texts=%q", tt.Texts())
	}
	if !tt.HasExactText("不自动连接") {
		t.Fatalf("default connection starts as 不自动连接; texts=%q", tt.Texts())
	}
	if sw, ok := tt.AccessByRole(mgo.RoleSwitch, "启用远端加速与缩略图助手"); !ok || !sw.Disabled {
		t.Fatalf("helper switch should be present and disabled before connecting: ok=%v info=%+v", ok, sw)
	}
	if err := tt.Click("默认连接"); err != nil {
		t.Fatalf("open default connection select: %v", err)
	}
	if err := tt.Click("Beta"); err != nil {
		t.Fatalf("choose Beta: %v", err)
	}
	tt.Frame()
	saved := h.savedConfig()
	if saved.DefaultConnectionID != "beta" {
		t.Fatalf("saved DefaultConnectionID = %q, want beta; texts=%q", saved.DefaultConnectionID, tt.Texts())
	}
	if !tt.HasText("已保存密码，启动时将自动连接") || !tt.HasText("起始目录 /var/log") {
		t.Fatalf("default connection details missing; texts=%q", tt.Texts())
	}
	if err := tt.Click("默认连接"); err != nil {
		t.Fatalf("reopen default connection select: %v", err)
	}
	if err := tt.Click("不自动连接"); err != nil {
		t.Fatalf("choose 不自动连接: %v", err)
	}
	tt.Frame()
	if saved := h.savedConfig(); saved.DefaultConnectionID != "" {
		t.Fatalf("saved DefaultConnectionID after clearing = %q, want empty", saved.DefaultConnectionID)
	}
	if err := tt.Click("完成"); err != nil {
		t.Fatalf("close settings: %v", err)
	}
	shellTestCheckDiagnostics(t, tt)
}

func TestStartupAutoConnectsDefaultAndEntersDirectory(t *testing.T) {
	fs := shellTestNewFS()
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	fs.setDir("/var/log", uiFileEntry("/var/log/app.log", 22, now))
	cfg := config.Default()
	cfg.DefaultConnectionID = "office"
	cfg.Connections = []config.Connection{{
		ID: "office", Name: "Office", Host: "office.example", Port: 2222,
		Username: "alice", AuthMethod: config.AuthPassword, StartPath: "/var/log", RememberSecret: true,
	}}
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	if err := config.Save(cfgPath, cfg); err != nil {
		t.Fatalf("save config: %v", err)
	}
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("read config: %v", err)
	}
	connector := &shellTestConnector{fs: fs}
	secrets := newShellTestSecrets()
	secrets.Set("conn/office/password", "office-password")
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
		connector: connector, secrets: secrets, width: 1000, height: 700,
	}
	h.tt = mgo.NewTester(Root(a), h.width, h.height)
	t.Cleanup(func() {
		if !h.closed {
			h.tt.Close()
		}
		a.Shutdown()
	})
	h.tt.Frame()
	h.waitFor("default connection auto-connected and listed /var/log", func() bool {
		return a.Phase.Peek() == app.PhaseConnected && a.NavPhase.Peek() == app.NavReady
	})
	if connector.calls != 1 {
		t.Fatalf("startup connector calls = %d, want 1", connector.calls)
	}
	if got := a.CurrentPath.Peek(); got != "/var/log" {
		t.Fatalf("startup path = %q, want /var/log", got)
	}
	if !h.tt.HasExactText("app.log") || !h.tt.HasText("已连接 alice@office.example:2222 · 只读") {
		t.Fatalf("startup directory/status missing; texts=%q", h.tt.Texts())
	}
	if h.tt.Checked("Office") != true {
		t.Fatalf("default profile should be marked active; texts=%q", h.tt.Texts())
	}
	shellTestCheckDiagnostics(t, h.tt)
}

func TestSettingsShowsHelperUnavailableStatusAndRetry(t *testing.T) {
	fs := shellTestNewFS()
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	fs.setDir("/home/u", append(fs.dirs["/home/u"], uiFileEntry("/home/u/photo.png", 100, now))...)
	p := newUIThumbProvider(func(ctx context.Context, req thumbhelper.Request) (thumbhelper.Result, error) {
		return thumbhelper.Result{Status: thumbhelper.StatusOK, Format: thumbhelper.FormatPNG, Width: 8, Height: 6, Data: uiThumbPNG(t)}, nil
	})
	p.startErr = errors.New("exec denied")
	h := uiThumbMount(t, fs, p, 1000, 900)
	tt := h.tt
	h.connect("sftp.example.test", "alice", 22)
	if err := tt.Click("设置"); err != nil {
		t.Fatalf("open settings: %v", err)
	}
	if err := tt.Click("启用远端加速与缩略图助手"); err != nil {
		t.Fatalf("toggle helper on: %v", err)
	}
	if err := tt.Click("同意并启用"); err != nil {
		t.Fatalf("agree: %v", err)
	}
	h.waitFor("helper start failure shown", func() bool {
		st := h.a.ThumbnailState.Peek()
		return st.Enabled && !st.Active && !st.Starting
	})
	tt.Frame()
	if !tt.HasExactText("未运行") || !tt.HasText("未获取（helper 未运行）") || !tt.HasExactText("重试启用") {
		t.Fatalf("failed helper status missing; texts=%q", tt.Texts())
	}
	if !tt.Checked("启用远端加速与缩略图助手") {
		t.Fatal("enabled preference should keep the switch on after a start failure")
	}
	p.mu.Lock()
	p.startErr = nil
	p.mu.Unlock()
	if err := tt.Click("重试启用"); err != nil {
		t.Fatalf("retry helper: %v", err)
	}
	h.waitFor("helper active after retry", func() bool {
		return h.a.ThumbnailState.Peek().Active
	})
	tt.Frame()
	if !tt.HasExactText("运行中") || !tt.HasText("ui-build-1") {
		t.Fatalf("active helper status missing after retry; texts=%q", tt.Texts())
	}
	if err := tt.Click("完成"); err != nil {
		t.Fatalf("close settings: %v", err)
	}
	shellTestCheckDiagnostics(t, tt)
}

func TestSettingsThumbnailQualitySelectorPersistsAndRestarts(t *testing.T) {
	fs := shellTestNewFS()
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	fs.setDir("/home/u", append(fs.dirs["/home/u"], uiFileEntry("/home/u/photo.png", 100, now))...)
	p := newUIThumbProvider(func(ctx context.Context, req thumbhelper.Request) (thumbhelper.Result, error) {
		return thumbhelper.Result{Status: thumbhelper.StatusOK, Format: thumbhelper.FormatPNG, Width: 8, Height: 6, Data: uiThumbPNG(t)}, nil
	})
	h := uiThumbMount(t, fs, p, 1000, 900)
	tt := h.tt
	h.connect("sftp.example.test", "alice", 22)
	if err := tt.Click("设置"); err != nil {
		t.Fatalf("open settings: %v", err)
	}
	if !tt.HasExactText("缩略图画质") {
		t.Fatalf("thumbnail quality row missing; texts=%q", tt.Texts())
	}
	if !tt.Checked("中") || tt.Checked("低") || tt.Checked("高") {
		t.Fatalf("expected default quality 中 to be checked; texts=%q", tt.Texts())
	}
	if !tt.HasText("最大边 256 px") {
		t.Fatalf("medium quality hint missing; texts=%q", tt.Texts())
	}
	if err := tt.Click("高"); err != nil {
		t.Fatalf("click 高: %v", err)
	}
	tt.Frame()
	if !tt.Checked("高") || !tt.HasText("最大边 384 px") {
		t.Fatalf("high quality state missing; texts=%q", tt.Texts())
	}
	if saved := h.savedConfig(); saved.Thumbnail == nil || saved.Thumbnail.Quality != config.ThumbnailQualityHigh {
		t.Fatalf("saved quality = %+v, want high", saved.Thumbnail)
	}
	if p.startCount() != 0 {
		t.Fatalf("changing quality while disabled started helper %d times", p.startCount())
	}
	// Enable helper and switch to 低; helper should restart.
	if err := tt.Click("启用远端加速与缩略图助手"); err != nil {
		t.Fatalf("toggle helper on: %v", err)
	}
	if err := tt.Click("同意并启用"); err != nil {
		t.Fatalf("agree: %v", err)
	}
	h.waitFor("helper active", func() bool { return h.a.ThumbnailState.Peek().Active })
	if p.startCount() != 1 {
		t.Fatalf("starts = %d, want 1", p.startCount())
	}
	if err := tt.Click("低"); err != nil {
		t.Fatalf("click 低: %v", err)
	}
	h.waitFor("helper restarted after switching quality", func() bool {
		return p.startCount() == 2 && h.a.ThumbnailState.Peek().Active
	})
	tt.Frame()
	if !tt.Checked("低") || !tt.HasText("最大边 128 px") {
		t.Fatalf("low quality state missing; texts=%q", tt.Texts())
	}
	if saved := h.savedConfig(); saved.Thumbnail == nil || saved.Thumbnail.Quality != config.ThumbnailQualityLow {
		t.Fatalf("saved quality = %+v, want low", saved.Thumbnail)
	}
	if err := tt.Click("完成"); err != nil {
		t.Fatalf("close settings: %v", err)
	}
	shellTestCheckDiagnostics(t, tt)
}

func TestLargeIconsHelperDiscoveryBannerAndDismiss(t *testing.T) {
	fs := shellTestNewFS()
	now := time.Date(2026, 12, 21, 10, 0, 0, 0, time.UTC)
	fs.setDir("/home/u", append(fs.dirs["/home/u"], uiFileEntry("/home/u/photo.png", 100, now))...)
	p := newUIThumbProvider(func(ctx context.Context, req thumbhelper.Request) (thumbhelper.Result, error) {
		return thumbhelper.Result{Status: thumbhelper.StatusOK, Format: thumbhelper.FormatPNG, Width: 8, Height: 6, Data: uiThumbPNG(t)}, nil
	})
	h := uiThumbMount(t, fs, p, 1000, 720)
	tt := h.tt
	h.connect("sftp.example.test", "alice", 22)

	// Banner stays hidden in list view.
	if tt.HasText("开启可选远端助手可显示图片缩略图并加速浏览") {
		t.Fatal("discovery banner should not show in list view")
	}
	if err := tt.Click("大图标视图"); err != nil {
		t.Fatalf("switch to grid view: %v", err)
	}
	tt.Frame()
	if !tt.HasText("开启可选远端助手可显示图片缩略图并加速浏览") {
		t.Fatalf("discovery banner missing in large icons view with images; texts=%q", tt.Texts())
	}
	if err := tt.Click("前往设置"); err != nil {
		t.Fatalf("click 前往设置: %v", err)
	}
	tt.Frame()
	if !tt.HasExactText("远端加速与缩略图助手") {
		t.Fatalf("settings dialog did not open from banner; texts=%q", tt.Texts())
	}
	if err := tt.Click("完成"); err != nil {
		t.Fatalf("close settings: %v", err)
	}
	tt.Frame()
	if err := tt.Click("不再提示"); err != nil {
		t.Fatalf("click 不再提示: %v", err)
	}
	tt.Frame()
	if tt.HasText("开启可选远端助手可显示图片缩略图并加速浏览") {
		t.Fatal("discovery banner did not hide after dismiss")
	}
	if !h.savedConfig().HelperPromptDismissed {
		t.Fatal("HelperPromptDismissed was not persisted")
	}
	shellTestCheckDiagnostics(t, tt)
}
