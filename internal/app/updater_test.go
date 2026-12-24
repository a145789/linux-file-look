package app

import (
	"context"
	"errors"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"linux-file-look/internal/buildinfo"
	"linux-file-look/internal/config"
)

type fakeUpdater struct {
	mu            sync.Mutex
	enabled       bool
	version       string
	prereleases   bool
	rolledBack    string
	checkCalls    int
	relaunchCalls int
	checkFn       func(ctx context.Context) (*UpdateRelease, error)
}

func (f *fakeUpdater) Enabled() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.enabled
}

func (f *fakeUpdater) CurrentVersion() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.version
}

func (f *fakeUpdater) SetPrereleases(on bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.prereleases = on
}

func (f *fakeUpdater) RolledBack() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	rb := f.rolledBack
	f.rolledBack = ""
	return rb
}

func (f *fakeUpdater) Check(ctx context.Context) (*UpdateRelease, error) {
	f.mu.Lock()
	f.checkCalls++
	fn := f.checkFn
	f.mu.Unlock()
	if fn == nil {
		return nil, nil
	}
	return fn(ctx)
}

func (f *fakeUpdater) Relaunch() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.relaunchCalls++
}

func newUpdaterTestApp(t *testing.T, upd UpdateClient, rawCfg string) (*testEnv, *App) {
	t.Helper()
	if rawCfg == "" {
		rawCfg = `{"schema_version":1,"connections":[]}`
	}
	env := newTestEnvWithRawConfig(t, nil, rawCfg)
	// Replace app with one wired to the fake updater.
	env.app.Shutdown()
	a, err := New(Options{
		ConfigPath:          env.cfgPath,
		KnownHostsPath:      env.knownHostsPath,
		Secrets:             env.secrets,
		Connector:           env.connector,
		Logger:              log.New(env.logs, "", 0),
		Updater:             upd,
		BuildInfo:           buildinfo.Metadata{Version: "0.1.0", Commit: "abc1234", RepoURL: buildinfo.RepoURL, ReleasesURL: buildinfo.ReleasesURL, ChangelogURL: buildinfo.ChangelogURL},
		UpdateInitialDelay:  15 * time.Millisecond,
		UpdateCheckInterval: 50 * time.Millisecond,
	})
	if err != nil {
		t.Fatalf("app.New with updater: %v", err)
	}
	a.Attach(env.sched.post, env.sched.after)
	env.app = a
	return env, a
}

func TestUpdaterDisabledWhenNil(t *testing.T) {
	env := newTestEnv(t, nil)
	st := env.app.UpdateState.Peek()
	if st.Enabled || st.Phase != UpdateDisabled {
		t.Fatalf("UpdateState = %+v, want disabled", st)
	}
	env.app.StartAutoUpdateCheck()
	env.app.CheckForUpdates(true)
	env.app.RelaunchToUpdate()
}

func TestUpdaterRollbackNoticeOnce(t *testing.T) {
	upd := &fakeUpdater{enabled: true, version: "0.1.0", rolledBack: "0.2.0"}
	_, a := newUpdaterTestApp(t, upd, "")
	a.StartAutoUpdateCheck()
	st := a.UpdateState.Peek()
	if st.RolledBackFrom != "0.2.0" {
		t.Fatalf("RolledBackFrom = %q, want 0.2.0", st.RolledBackFrom)
	}
	n := a.Notice.Peek()
	if n == nil || n.Kind != NoticeWarning || !strings.Contains(n.Title, "回滚") || !strings.Contains(n.Description, "0.2.0") {
		t.Fatalf("rollback notice = %+v", n)
	}
}

func TestUpdaterAutoCheckSilentInstallAndRelaunch(t *testing.T) {
	var installed atomic.Bool
	upd := &fakeUpdater{
		enabled: true,
		version: "0.1.0",
		checkFn: func(ctx context.Context) (*UpdateRelease, error) {
			return &UpdateRelease{
				Version: "0.2.0",
				Notes:   "- 新增静默更新",
				Install: func(ctx context.Context, progress func(downloaded, total int64)) error {
					progress(50, 100)
					progress(100, 100)
					installed.Store(true)
					return nil
				},
			}, nil
		},
	}
	env, a := newUpdaterTestApp(t, upd, "")
	a.CheckForUpdates(false)
	env.pumpUntil("silent update ready", func() bool {
		return a.UpdateState.Peek().Phase == UpdateReady
	})
	st := a.UpdateState.Peek()
	if !installed.Load() || !st.SilentApplied || st.AvailableVersion != "0.2.0" {
		t.Fatalf("unexpected UpdateState after silent install: %+v installed=%v", st, installed.Load())
	}
	if n := a.Notice.Peek(); n == nil || n.Kind != NoticeSuccess || !strings.Contains(n.Title, "静默准备更新") {
		t.Fatalf("silent ready notice = %+v", n)
	}
	a.RelaunchToUpdate()
	upd.mu.Lock()
	relaunch := upd.relaunchCalls
	upd.mu.Unlock()
	if relaunch != 1 {
		t.Fatalf("Relaunch called %d times, want 1", relaunch)
	}
}

func TestUpdaterSilentInstallFailureFallsBackToAvailable(t *testing.T) {
	upd := &fakeUpdater{
		enabled: true,
		version: "0.1.0",
		checkFn: func(ctx context.Context) (*UpdateRelease, error) {
			return &UpdateRelease{
				Version: "0.2.0",
				Notes:   "notes",
				Install: func(ctx context.Context, progress func(downloaded, total int64)) error {
					return errors.New("network dropped")
				},
			}, nil
		},
	}
	env, a := newUpdaterTestApp(t, upd, "")
	a.CheckForUpdates(false)
	env.pumpUntil("silent install falls back to UpdateAvailable", func() bool {
		return a.UpdateState.Peek().Phase == UpdateAvailable
	})
	st := a.UpdateState.Peek()
	if st.Error != "" || st.SilentApplied {
		t.Fatalf("silent failure should stay quiet: %+v", st)
	}
}

func TestUpdaterManualCheckUpToDateAndErrorAndInstall(t *testing.T) {
	upd := &fakeUpdater{enabled: true, version: "0.1.0"}
	env, a := newUpdaterTestApp(t, upd, "")

	// Up to date
	a.CheckForUpdates(true)
	env.pumpUntil("manual up to date", func() bool {
		return a.UpdateState.Peek().Phase == UpdateIdle && !a.UpdateState.Peek().LastCheckedAt.IsZero()
	})
	if n := a.Notice.Peek(); n == nil || !strings.Contains(n.Title, "已是最新版本") {
		t.Fatalf("up-to-date notice = %+v", n)
	}

	// Error
	upd.mu.Lock()
	upd.checkFn = func(ctx context.Context) (*UpdateRelease, error) {
		return nil, errors.New("boom")
	}
	upd.mu.Unlock()
	a.CheckForUpdates(true)
	env.pumpUntil("manual check error", func() bool {
		return a.UpdateState.Peek().Phase == UpdateError
	})
	if !strings.Contains(a.UpdateState.Peek().Error, "boom") {
		t.Fatalf("unexpected error: %q", a.UpdateState.Peek().Error)
	}

	// Available -> manual install -> ready
	upd.mu.Lock()
	upd.checkFn = func(ctx context.Context) (*UpdateRelease, error) {
		return &UpdateRelease{
			Version: "0.3.0",
			Notes:   "- 修复问题",
			Install: func(ctx context.Context, progress func(downloaded, total int64)) error {
				progress(2048, 4096)
				progress(4096, 4096)
				return nil
			},
		}, nil
	}
	upd.mu.Unlock()
	a.CheckForUpdates(true)
	env.pumpUntil("manual check available", func() bool {
		return a.UpdateState.Peek().Phase == UpdateAvailable
	})
	a.InstallUpdate()
	env.pumpUntil("manual install ready", func() bool {
		return a.UpdateState.Peek().Phase == UpdateReady
	})
	st := a.UpdateState.Peek()
	if st.SilentApplied || st.AvailableVersion != "0.3.0" || st.Downloaded != 4096 {
		t.Fatalf("unexpected manual ready state: %+v", st)
	}
}

func TestUpdaterPreferencesPersistAndPropagate(t *testing.T) {
	upd := &fakeUpdater{enabled: true, version: "0.1.0"}
	env, a := newUpdaterTestApp(t, upd, "")

	a.SetUpdateAutoCheck(false)
	a.SetUpdateSilent(false)
	a.SetUpdatePrereleases(true)

	disk := env.savedConfig()
	auto, silent, pre := config.EffectiveUpdateConfig(disk.Updates)
	if auto || silent || !pre {
		t.Fatalf("persisted update config = (%v,%v,%v), want (false,false,true)", auto, silent, pre)
	}
	upd.mu.Lock()
	gotPre := upd.prereleases
	upd.mu.Unlock()
	if !gotPre {
		t.Fatal("SetUpdatePrereleases(true) did not propagate to UpdateClient")
	}
}
