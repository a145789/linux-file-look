package app

import (
	"context"
	"fmt"
	"strings"
	"time"

	"linux-file-look/internal/buildinfo"
	"linux-file-look/internal/config"
)

const (
	defaultUpdateInitialDelay  = 8 * time.Second
	defaultUpdateCheckInterval = 6 * time.Hour
	updateCheckTimeout         = 30 * time.Second
	updateInstallTimeout       = 10 * time.Minute
	updateProgressInterval     = 100 * time.Millisecond
)

// UpdateRelease describes a newer signed version returned by UpdateClient.
type UpdateRelease struct {
	Version string
	Notes   string
	Date    time.Time
	Install func(ctx context.Context, progress func(downloaded, total int64)) error
}

// UpdateClient is the narrow boundary wrapping mygo.Updater so package app
// stays decoupled from network I/O and the desktop runtime.
type UpdateClient interface {
	Enabled() bool
	CurrentVersion() string
	SetPrereleases(on bool)
	RolledBack() string
	Check(ctx context.Context) (*UpdateRelease, error)
	Relaunch()
}

// UpdatePhase describes the current self-update lifecycle state.
type UpdatePhase int

const (
	UpdateDisabled UpdatePhase = iota
	UpdateIdle
	UpdateChecking
	UpdateAvailable
	UpdateDownloading
	UpdateReady
	UpdateError
)

// UpdateStatus is an immutable snapshot published through App.UpdateState.
type UpdateStatus struct {
	Phase            UpdatePhase
	Enabled          bool
	CurrentVersion   string
	Commit           string
	BuildDate        string
	AvailableVersion string
	ReleaseNotes     string
	ReleaseDate      time.Time
	Downloaded       int64
	Total            int64
	LastCheckedAt    time.Time
	Error            string
	SilentApplied    bool
	RolledBackFrom   string
	AutoCheck        bool
	SilentUpdate     bool
	Prereleases      bool
}

type updateRuntime struct {
	updater        UpdateClient
	buildInfo      buildinfo.Metadata
	updateInitWait time.Duration
	updateInterval time.Duration
	updateStarted  bool
	updateTimer    func()
	updateOpCancel context.CancelFunc
	updatePending  *UpdateRelease
	updateNotified string
}

func (a *App) initUpdater(opts Options) {
	a.updater = opts.Updater
	a.buildInfo = opts.BuildInfo
	if a.buildInfo.Version == "" {
		ver := ""
		if opts.Updater != nil {
			ver = opts.Updater.CurrentVersion()
		}
		a.buildInfo = buildinfo.Resolve(ver)
	}
	if opts.UpdateInitialDelay > 0 {
		a.updateInitWait = opts.UpdateInitialDelay
	} else {
		a.updateInitWait = defaultUpdateInitialDelay
	}
	if opts.UpdateCheckInterval > 0 {
		a.updateInterval = opts.UpdateCheckInterval
	} else {
		a.updateInterval = defaultUpdateCheckInterval
	}

	autoCheck, silentUpdate, prereleases := config.EffectiveUpdateConfig(a.cfg.Updates)
	enabled := a.updater != nil && a.updater.Enabled()
	phase := UpdateDisabled
	if enabled {
		phase = UpdateIdle
	}
	curVer := strings.TrimPrefix(strings.TrimSpace(a.buildInfo.Version), "v")
	if a.updater != nil {
		if v := strings.TrimPrefix(strings.TrimSpace(a.updater.CurrentVersion()), "v"); v != "" {
			curVer = v
		}
	}
	if curVer == "" {
		curVer = "dev"
	}
	a.UpdateState.Set(UpdateStatus{
		Phase:          phase,
		Enabled:        enabled,
		CurrentVersion: curVer,
		Commit:         a.buildInfo.Commit,
		BuildDate:      a.buildInfo.BuildDate,
		AutoCheck:      autoCheck,
		SilentUpdate:   silentUpdate,
		Prereleases:    prereleases,
	})
}

func (a *App) stopUpdater() {
	if a.updateTimer != nil {
		a.updateTimer()
		a.updateTimer = nil
	}
	if a.updateOpCancel != nil {
		a.updateOpCancel()
		a.updateOpCancel = nil
	}
	if a.rootCancel != nil {
		a.rootCancel()
	}
}

// BuildInfo returns the resolved build metadata and repository links.
func (a *App) BuildInfo() buildinfo.Metadata {
	return a.buildInfo
}

func (a *App) updateStatus(fn func(*UpdateStatus)) {
	st := a.UpdateState.Peek()
	fn(&st)
	a.UpdateState.Set(st)
}

func (a *App) ensureUpdateConfig() *config.UpdateConfig {
	if a.cfg.Updates == nil {
		autoCheck, silentUpdate, prereleases := config.EffectiveUpdateConfig(nil)
		a.cfg.Updates = &config.UpdateConfig{
			AutoCheck:    &autoCheck,
			SilentUpdate: &silentUpdate,
			Prereleases:  prereleases,
		}
	}
	return a.cfg.Updates
}

// StartAutoUpdateCheck runs once per process after the startup window opens.
// It checks whether the previous update rolled back, syncs prerelease mode,
// and schedules periodic background update checks when enabled.
func (a *App) StartAutoUpdateCheck() {
	if a.closed || a.updateStarted {
		return
	}
	a.updateStarted = true
	if a.updater == nil {
		return
	}
	if rb := strings.TrimPrefix(strings.TrimSpace(a.updater.RolledBack()), "v"); rb != "" {
		a.updateStatus(func(st *UpdateStatus) {
			st.RolledBackFrom = rb
		})
		a.Notify(
			NoticeWarning,
			"已自动回滚异常更新",
			fmt.Sprintf("版本 v%s 启动异常，已恢复到上一版本并跳过该版本。", rb),
		)
	}
	st := a.UpdateState.Peek()
	a.updater.SetPrereleases(st.Prereleases)
	if !st.Enabled {
		return
	}
	if st.AutoCheck {
		a.scheduleNextUpdateCheck(a.updateInitWait)
	}
}

func (a *App) cancelUpdateTimer() {
	if a.updateTimer != nil {
		a.updateTimer()
		a.updateTimer = nil
	}
}

func (a *App) scheduleNextUpdateCheck(delay time.Duration) {
	a.cancelUpdateTimer()
	if a.closed || a.updater == nil {
		return
	}
	st := a.UpdateState.Peek()
	if !st.Enabled || !st.AutoCheck {
		return
	}
	a.dispatchMu.RLock()
	after := a.after
	a.dispatchMu.RUnlock()
	if after == nil {
		return
	}
	a.updateTimer = after(delay, func() {
		a.dispatch(func() {
			if a.closed {
				return
			}
			a.updateTimer = nil
			cur := a.UpdateState.Peek()
			if !cur.Enabled || !cur.AutoCheck {
				return
			}
			a.CheckForUpdates(false)
			a.scheduleNextUpdateCheck(a.updateInterval)
		})
	})
}

// CheckForUpdates checks the configured signed update feed. When manual is
// false (background check) and silent updates are enabled, a found release
// begins downloading and installing automatically in the background.
func (a *App) CheckForUpdates(manual bool) {
	if a.closed || a.updater == nil {
		return
	}
	st := a.UpdateState.Peek()
	if !st.Enabled {
		if manual {
			a.Notify(NoticeInfo, "当前构建未启用自动更新", "开发构建或便携运行环境请从 GitHub Releases 手动下载更新。")
		}
		return
	}
	if st.Phase == UpdateChecking || st.Phase == UpdateDownloading {
		return
	}
	if st.Phase == UpdateReady {
		if manual {
			a.Notify(NoticeInfo, "更新已就绪", fmt.Sprintf("v%s 已安装，重启应用后生效。", st.AvailableVersion))
		}
		return
	}

	a.updater.SetPrereleases(st.Prereleases)
	a.updateStatus(func(s *UpdateStatus) {
		s.Phase = UpdateChecking
		s.Error = ""
		s.Downloaded = 0
		s.Total = 0
	})

	ctx, cancel := context.WithTimeout(a.rootCtx, updateCheckTimeout)
	if a.updateOpCancel != nil {
		a.updateOpCancel()
	}
	a.updateOpCancel = cancel
	updater := a.updater
	curVer := st.CurrentVersion

	a.background.Add(1)
	go func() {
		defer a.background.Done()
		defer cancel()
		rel, err := updater.Check(ctx)
		a.dispatch(func() {
			if a.closed {
				return
			}
			a.updateOpCancel = nil
			now := time.Now()
			if err != nil {
				a.logf("update check failed: %v", err)
				if manual {
					a.updateStatus(func(s *UpdateStatus) {
						s.Phase = UpdateError
						s.LastCheckedAt = now
						s.Error = "检查更新失败：" + err.Error()
					})
				} else {
					a.updateStatus(func(s *UpdateStatus) {
						s.Phase = UpdateIdle
						s.LastCheckedAt = now
					})
				}
				return
			}
			if rel == nil {
				a.updatePending = nil
				a.updateStatus(func(s *UpdateStatus) {
					s.Phase = UpdateIdle
					s.LastCheckedAt = now
					s.AvailableVersion = ""
					s.ReleaseNotes = ""
					s.ReleaseDate = time.Time{}
					s.Downloaded = 0
					s.Total = 0
					s.Error = ""
					s.SilentApplied = false
				})
				if manual {
					a.Notify(NoticeInfo, "已是最新版本", "当前运行 v"+curVer)
				}
				return
			}
			cleanVer := strings.TrimPrefix(strings.TrimSpace(rel.Version), "v")
			a.updatePending = rel
			a.updateStatus(func(s *UpdateStatus) {
				s.LastCheckedAt = now
				s.AvailableVersion = cleanVer
				s.ReleaseNotes = strings.TrimSpace(rel.Notes)
				s.ReleaseDate = rel.Date
				s.Downloaded = 0
				s.Total = 0
				s.Error = ""
				s.SilentApplied = false
			})
			if !manual && a.UpdateState.Peek().SilentUpdate {
				a.startUpdateInstall(true)
				return
			}
			a.updateStatus(func(s *UpdateStatus) {
				s.Phase = UpdateAvailable
			})
			if !manual && a.updateNotified != cleanVer {
				a.updateNotified = cleanVer
				a.Notify(NoticeInfo, "发现新版本 v"+cleanVer, "打开「设置 → 应用更新」查看更新说明并安装。")
			}
		})
	}()
}

// InstallUpdate downloads and installs the pending update manually.
func (a *App) InstallUpdate() {
	a.startUpdateInstall(false)
}

func (a *App) startUpdateInstall(silent bool) {
	if a.closed || a.updater == nil || a.updatePending == nil || a.updatePending.Install == nil {
		return
	}
	st := a.UpdateState.Peek()
	if !st.Enabled || st.Phase == UpdateDownloading || st.Phase == UpdateReady {
		return
	}
	rel := a.updatePending
	cleanVer := strings.TrimPrefix(strings.TrimSpace(rel.Version), "v")

	a.updateStatus(func(s *UpdateStatus) {
		s.Phase = UpdateDownloading
		s.AvailableVersion = cleanVer
		s.Downloaded = 0
		s.Total = 0
		s.Error = ""
		s.SilentApplied = silent
	})

	ctx, cancel := context.WithTimeout(a.rootCtx, updateInstallTimeout)
	if a.updateOpCancel != nil {
		a.updateOpCancel()
	}
	a.updateOpCancel = cancel

	a.background.Add(1)
	go func() {
		defer a.background.Done()
		defer cancel()
		var lastReport time.Time
		err := rel.Install(ctx, func(downloaded, total int64) {
			now := time.Now()
			if total > 0 && downloaded < total && !lastReport.IsZero() && now.Sub(lastReport) < updateProgressInterval {
				return
			}
			lastReport = now
			a.dispatch(func() {
				if a.closed {
					return
				}
				cur := a.UpdateState.Peek()
				if cur.Phase != UpdateDownloading {
					return
				}
				cur.Downloaded = downloaded
				cur.Total = total
				a.UpdateState.Set(cur)
			})
		})
		a.dispatch(func() {
			if a.closed {
				return
			}
			a.updateOpCancel = nil
			if err != nil {
				a.logf("update install failed (silent=%v): %v", silent, err)
				if silent {
					a.updateStatus(func(s *UpdateStatus) {
						s.Phase = UpdateAvailable
						s.Downloaded = 0
						s.Total = 0
						s.SilentApplied = false
					})
				} else {
					a.updateStatus(func(s *UpdateStatus) {
						s.Phase = UpdateError
						s.Error = "安装更新失败：" + err.Error()
						s.SilentApplied = false
					})
				}
				return
			}
			a.updateStatus(func(s *UpdateStatus) {
				s.Phase = UpdateReady
				s.Error = ""
				s.SilentApplied = silent
				if s.Total > 0 {
					s.Downloaded = s.Total
				}
			})
			if silent {
				a.Notify(NoticeSuccess, "已静默准备更新 v"+cleanVer, "下次启动自动生效，也可在「设置」中立即重启。")
			} else {
				a.Notify(NoticeSuccess, "更新已安装：v"+cleanVer, "点击「立即重启」或下次启动时生效。")
			}
		})
	}()
}

// RelaunchToUpdate restarts the application when an update is ready.
func (a *App) RelaunchToUpdate() {
	if a.closed || a.updater == nil {
		return
	}
	if a.UpdateState.Peek().Phase != UpdateReady {
		return
	}
	a.updater.Relaunch()
}

// SetUpdateAutoCheck enables or disables background update checks.
func (a *App) SetUpdateAutoCheck(on bool) {
	if a.closed {
		return
	}
	cfg := a.ensureUpdateConfig()
	v := on
	cfg.AutoCheck = &v
	a.updateStatus(func(s *UpdateStatus) {
		s.AutoCheck = on
	})
	if on {
		a.scheduleNextUpdateCheck(a.updateInitWait)
	} else {
		a.cancelUpdateTimer()
	}
	a.savePreference("update auto check")
}

// SetUpdateSilent enables or disables silent background download & install.
func (a *App) SetUpdateSilent(on bool) {
	if a.closed {
		return
	}
	cfg := a.ensureUpdateConfig()
	v := on
	cfg.SilentUpdate = &v
	a.updateStatus(func(s *UpdateStatus) {
		s.SilentUpdate = on
	})
	a.savePreference("update silent")
}

// SetUpdatePrereleases toggles receiving prerelease versions (e.g. beta).
func (a *App) SetUpdatePrereleases(on bool) {
	if a.closed {
		return
	}
	cfg := a.ensureUpdateConfig()
	cfg.Prereleases = on
	a.updateStatus(func(s *UpdateStatus) {
		s.Prereleases = on
	})
	if a.updater != nil {
		a.updater.SetPrereleases(on)
	}
	a.savePreference("update prereleases")
}
