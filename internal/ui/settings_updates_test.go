package ui

import (
	"context"
	"path/filepath"
	"sync"
	"testing"
	"time"

	mgo "github.com/egoist/mygo/ui"

	"linux-file-look/internal/app"
	"linux-file-look/internal/buildinfo"
	"linux-file-look/internal/config"
)

type uiFakeUpdater struct {
	mu            sync.Mutex
	enabled       bool
	version       string
	prereleases   bool
	relaunchCalls int
	checkFn       func(ctx context.Context) (*app.UpdateRelease, error)
}

func (f *uiFakeUpdater) Enabled() bool          { return f.enabled }
func (f *uiFakeUpdater) CurrentVersion() string { return f.version }
func (f *uiFakeUpdater) SetPrereleases(on bool) {
	f.mu.Lock()
	f.prereleases = on
	f.mu.Unlock()
}
func (f *uiFakeUpdater) RolledBack() string { return "" }
func (f *uiFakeUpdater) Check(ctx context.Context) (*app.UpdateRelease, error) {
	f.mu.Lock()
	fn := f.checkFn
	f.mu.Unlock()
	if fn == nil {
		return nil, nil
	}
	return fn(ctx)
}
func (f *uiFakeUpdater) Relaunch() {
	f.mu.Lock()
	f.relaunchCalls++
	f.mu.Unlock()
}

func uiUpdateMount(t *testing.T, upd *uiFakeUpdater, cfg config.Config) *shellTestHarness {
	t.Helper()
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	if err := config.Save(cfgPath, cfg); err != nil {
		t.Fatalf("save config: %v", err)
	}
	fs := shellTestNewFS()
	connector := &shellTestConnector{fs: fs}
	secrets := newShellTestSecrets()
	a, err := app.New(app.Options{
		ConfigPath:          cfgPath,
		KnownHostsPath:      filepath.Join(dir, "known_hosts"),
		Secrets:             secrets,
		Connector:           connector,
		Updater:             upd,
		BuildInfo:           buildinfo.Metadata{Version: "0.1.0", Commit: "deadbee", RepoURL: buildinfo.RepoURL, ReleasesURL: buildinfo.ReleasesURL, ChangelogURL: buildinfo.ChangelogURL},
		UpdateInitialDelay:  time.Hour,
		UpdateCheckInterval: time.Hour,
	})
	if err != nil {
		t.Fatalf("app.New: %v", err)
	}
	h := &shellTestHarness{
		t: t, dir: dir, cfgPath: cfgPath, a: a, fs: fs,
		connector: connector, secrets: secrets, width: 1000, height: 760,
	}
	h.tt = mgo.NewTester(Root(a), h.width, h.height)
	t.Cleanup(func() {
		if !h.closed {
			h.tt.Close()
		}
		a.Shutdown()
	})
	h.tt.Frame()
	return h
}

func TestSettingsUpdatesPrefsCheckInstallRelaunch(t *testing.T) {
	upd := &uiFakeUpdater{
		enabled: true,
		version: "0.1.0",
		checkFn: func(ctx context.Context) (*app.UpdateRelease, error) {
			return &app.UpdateRelease{
				Version: "0.2.0",
				Notes:   "- 全新拖拽体验\n- 支持静默更新",
				Install: func(ctx context.Context, progress func(downloaded, total int64)) error {
					progress(1024, 2048)
					progress(2048, 2048)
					return nil
				},
			}, nil
		},
	}
	h := uiUpdateMount(t, upd, config.Default())
	tt := h.tt

	if err := tt.Click("设置"); err != nil {
		t.Fatalf("open settings: %v", err)
	}
	tt.Frame()
	// Scroll the settings dialog body down so the update section is inside the viewport.
	tt.Scroll(mgo.Point{X: 500, Y: 380}, 0, 1000)
	tt.Frame()
	if !tt.HasExactText("应用更新") || !tt.HasText("v0.1.0 (deadbee)") {
		t.Fatalf("update section/version missing; texts=%q", tt.Texts())
	}

	clickSettingsControl := func(label string) {
		t.Helper()
		if err := tt.Click(label); err == nil {
			return
		}
		tt.Scroll(mgo.Point{X: 500, Y: 380}, 0, 1000)
		tt.Frame()
		if err := tt.Click(label); err != nil {
			t.Fatalf("click %q: %v (bounds=%s)", label, err, shellTestAccessSummary(tt))
		}
	}

	// Toggle preferences and confirm persistence.
	clickSettingsControl("启用接收预发布版本")
	clickSettingsControl("启用后台静默更新")
	clickSettingsControl("启用自动检查更新")
	tt.Frame()
	saved := h.savedConfig()
	auto, silent, pre := config.EffectiveUpdateConfig(saved.Updates)
	if auto || silent || !pre {
		t.Fatalf("saved update prefs = (%v,%v,%v), want (false,false,true)", auto, silent, pre)
	}

	// Manual check -> available -> release notes -> install -> relaunch.
	clickSettingsControl("检查更新")
	h.waitFor("update available", func() bool {
		return h.a.UpdateState.Peek().Phase == app.UpdateAvailable
	})
	tt.Frame()
	if !tt.HasText("全新拖拽体验") || !tt.HasExactText("下载并安装") {
		t.Fatalf("release notes or install button missing; texts=%q", tt.Texts())
	}
	clickSettingsControl("下载并安装")
	h.waitFor("update ready", func() bool {
		return h.a.UpdateState.Peek().Phase == app.UpdateReady
	})
	tt.Frame()
	if !tt.HasExactText("立即重启") {
		t.Fatalf("relaunch button missing; texts=%q", tt.Texts())
	}
	clickSettingsControl("立即重启")
	upd.mu.Lock()
	relaunch := upd.relaunchCalls
	upd.mu.Unlock()
	if relaunch != 1 {
		t.Fatalf("relaunchCalls = %d, want 1", relaunch)
	}

	if err := tt.Click("完成"); err != nil {
		t.Fatalf("close settings: %v", err)
	}
	shellTestCheckDiagnostics(t, tt)
}

func TestSettingsSilentUpdateUpdatesSidebarTooltip(t *testing.T) {
	upd := &uiFakeUpdater{
		enabled: true,
		version: "0.1.0",
		checkFn: func(ctx context.Context) (*app.UpdateRelease, error) {
			return &app.UpdateRelease{
				Version: "0.1.1",
				Notes:   "- 修复小问题",
				Install: func(ctx context.Context, progress func(downloaded, total int64)) error {
					progress(100, 100)
					return nil
				},
			}, nil
		},
	}
	h := uiUpdateMount(t, upd, config.Default())
	tt := h.tt

	h.a.CheckForUpdates(false)
	h.waitFor("silent update ready", func() bool {
		return h.a.UpdateState.Peek().Phase == app.UpdateReady
	})
	tt.Frame()
	btn := shellTestButton(t, tt, "设置")
	if btn.Description != "更新已就绪，点击打开设置重启应用" {
		t.Fatalf("settings button tooltip = %q, want ready tooltip", btn.Description)
	}
	shellTestCheckDiagnostics(t, tt)
}
