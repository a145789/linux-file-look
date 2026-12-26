package ui

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"

	mygo "github.com/egoist/mygo"
	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/transfer"
	mgo "github.com/egoist/mygo/ui"

	"linux-file-look/internal/app"
	"linux-file-look/internal/remote"
)

// Root returns the view function for the startup browser window. Every
// browser window has the same view, tab strip and lifecycle; all share the
// App's single connection and viewer registry.
//
// The view runs once as the window opens and builds the shell from MyGo's
// default controls. What changes afterwards is driven by bindings, mgo.Show /
// mgo.For / mgo.DynamicOn and watches; every command goes through the app
// model, never to SFTP directly.
func Root(a *app.App) func() {
	windows := a.BrowserWindows()
	if len(windows) == 0 {
		return func() {}
	}
	return browserRoot(a, windows[0], true)
}

// browserRoot builds one peer browser window's view. replayStartup is true
// only for the startup window so it shows notices published before its view
// existed; it does not grant any ownership or closing privilege.
func browserRoot(a *app.App, win *app.BrowserWindow, replayStartup bool) func() {
	return func() {
		c := mgo.Current()
		applyExplorerTheme()
		installNotices(a, win.ID, replayStartup)
		mgr := managerFor(a)
		mgr.attachDispatcher(win.ID, c.Post, c.After)
		if replayStartup {
			// Run after the window's dispatcher is installed and the initial
			// view is built. App performs each action at most once per process.
			c.Post(func() {
				_ = a.AutoConnectDefault()
				a.StartAutoUpdateCheck()
			})
		}
		native := mygo.CurrentWindow()
		if native != nil {
			mgr.attachBrowser(win, native)
		}

		connUI := newConnectionUI(a, win.ID)
		connUI.Dialogs()
		settingsUI := newSettingsUI(a)
		settingsUI.Dialogs()
		uploadUI := newUploadUI(a, win.ID)
		uploadUI.Dialogs()
		dragCtl := newFileDragController(a, win, native)
		dropOver := mgo.NewSignal(false)

		if native != nil {
			var forceClose atomic.Bool
			offClose := native.OnClose(func(e *mygo.CloseEvent) {
				if e.Quitting || forceClose.Load() || len(a.BrowserWindows()) > 1 {
					return
				}
				if a.ActiveBusySummary() == "" {
					return
				}
				e.PreventDefault()
				connUI.requestCloseWindow(func() {
					forceClose.Store(true)
					if !native.IsDestroyed() {
						native.Close()
					}
				})
			})
			mgo.OnCleanup(offClose)
		}

		mgo.OnCleanup(func() {
			dragCtl.close()
			uploadUI.close()
			connUI.close()
			mgr.browserClosed(win)
		})
		// Persist the table's column order and widths as the user changes
		// them. The layout is shared by every browser window, and every window
		// keeps saving it while it lives; closing any one window cannot stop
		// persistence for the others. The first callback only observes the
		// layout loaded from config.
		layoutLoaded := false
		mgo.WatchFunc(func() mgo.TableLayout {
			return a.TableLayout.Get()
		}, func(layout, _ mgo.TableLayout) {
			if !layoutLoaded {
				layoutLoaded = true
				return
			}
			a.SaveTableLayout(layout)
		}, mgo.TableLayout.Equal)
		browserShortcuts(a, win, mgr)
		// The upload overlay belongs to the current connection and active
		// tab; disconnect or switching tabs clears any hover state left over.
		activeTab := mgo.NewMemo(win.ActiveTab)
		mgo.Watch(func() app.Phase { return a.Phase.Get() }, func(phase, prev app.Phase) {
			if phase != prev && phase != app.PhaseConnected {
				dropOver.Set(false)
			}
		})
		mgo.Watch(activeTab.Get, func(tab, prev *app.BrowserTab) {
			if tab != prev {
				dropOver.Set(false)
			}
		})

		if native != nil {
			mgo.Watch(func() string { return browserWindowTitleFor(activeTab.Get()) }, func(title, _ string) {
				if title != "" {
					native.SetTitle(title)
				}
			})
		}

		root := mgo.Column().Style(
			s.Width(s.Fill), s.Height(s.Fill), s.Background(colPreviewBg),
		)
		root.OnPointer(func(ev mgo.PointerEvent) {
			if ev.Kind == mgo.PointerPress && ev.Button == 0 && ev.Mods == 0 {
				if tab := win.ActiveTabPeek(); tab != nil {
					tab.ClearSelection()
				}
			}
		})
		// Files dragged in from Windows Explorer or the desktop are uploaded
		// to the active tab's currently displayed directory. The handlers sit
		// on the window root so a drop anywhere in the content area counts.
		// Cache the hover verdict across consecutive mouse-move frames while
		// (phase, tab, navPhase, offer.Files) stay unchanged so IsStagedDragPath
		// does not hit EvalSymlinks on every frame at 60-120 Hz.
		type dragOverCache struct {
			valid    bool
			phase    app.Phase
			tab      *app.BrowserTab
			navPhase app.NavPhase
			files    []string
			accepted bool
		}
		var hoverCache dragOverCache
		clearHoverCache := func() {
			hoverCache = dragOverCache{}
		}
		root.OnDataDragOver(func(offer transfer.Offer, over bool) {
			if !over {
				clearHoverCache()
				dropOver.Set(false)
				return
			}
			phase := a.Phase.Peek()
			tab := win.ActiveTabPeek()
			var navPhase app.NavPhase
			if tab != nil && !tab.Closed() {
				navPhase = tab.NavPhase.Peek()
			}
			if hoverCache.valid &&
				hoverCache.phase == phase &&
				hoverCache.tab == tab &&
				hoverCache.navPhase == navPhase &&
				slices.Equal(hoverCache.files, offer.Files) {
				dropOver.Set(hoverCache.accepted)
				return
			}
			accepted := acceptsUploadDrag(a, win, offer.Files, true)
			hoverCache = dragOverCache{
				valid:    true,
				phase:    phase,
				tab:      tab,
				navPhase: navPhase,
				files:    slices.Clone(offer.Files),
				accepted: accepted,
			}
			dropOver.Set(accepted)
		}).OnDataDrop(transfer.DropOptions{
			Formats:    []transfer.Format{transfer.FileList},
			Operations: transfer.Copy,
		}, func(drop transfer.Drop) {
			clearHoverCache()
			dropOver.Set(false)
			files, err := drop.Data.Files()
			if err != nil || len(files) == 0 {
				return
			}
			handleBrowserDrop(a, win, files)
		}).OnFileDragOver(func(over bool) {
			if !over {
				clearHoverCache()
				dropOver.Set(false)
				return
			}
			dropOver.Set(acceptsUploadDrag(a, win, nil, true))
		}).OnFileDrop(func(files []string) {
			clearHoverCache()
			dropOver.Set(false)
			handleBrowserDrop(a, win, files)
		})
		root.Children(func() {
			browserTabBar(a, win, activeTab, mgr)
			shellBanner(a, win.ID)
			// The sidebar is made once per window, outside the active-tab
			// branch, so switching tabs never rebuilds it (nor loses its
			// scroll position). Toolbar, list pane and status bar follow the
			// active tab; each binds the active tab on its own.
			mgo.Column().Style(s.Width(s.Fill), s.Grow(1), s.MinHeight(0)).Children(func() {
				mgo.DynamicOn(activeTab.Get, func(tab *app.BrowserTab) {
					if tab != nil {
						shellToolbar(a, tab)
					}
				})
				mgo.Row().Style(
					s.Width(s.Fill), s.Grow(1), s.MinHeight(0), s.Align(s.Stretch),
				).Children(func() {
					shellSidebar(a, win, activeTab, connUI, settingsUI)
					mgo.Box().Style(s.Grow(1), s.MinWidth(0), s.Height(s.Fill)).Children(func() {
						mgo.DynamicOn(activeTab.Get, func(tab *app.BrowserTab) {
							if tab == nil {
								mgo.Box().Style(s.Width(s.Fill), s.Height(s.Fill), s.Background(s.Palette.Surface))
								return
							}
							shellListPane(a, win, tab, connUI, settingsUI, dropOver, dragCtl)
						})
					})
				})
				mgo.DynamicOn(activeTab.Get, func(tab *app.BrowserTab) {
					if tab != nil {
						shellStatusBar(a, tab)
					}
				})
			})
		})
	}
}

// saveDownloadDialog is the native Save dialog used by the single-file download
// flow. Tests replace it to exercise the async path without opening a modal.
var saveDownloadDialog = func(opts mygo.SaveDialogOptions) (string, error) {
	return mygo.Dialog.Save(opts)
}

// openDirectoryDialog is the native folder picker used by the multi-file
// download flow. Tests replace it to exercise the async path without a modal.
var openDirectoryDialog = func(opts mygo.OpenDialogOptions) ([]string, error) {
	return mygo.Dialog.Open(opts)
}

// downloadDialogOpen guards against stacking several native Save dialogs:
// one download dialog runs at a time per process. It is UI-thread state,
// reset before the posted callback returns on every exit path.
var downloadDialogOpen atomic.Bool

// startDownloadDialogForEntry asks for a local destination with the native
// Save dialog and starts downloading entry to it.
//
// The native dialog blocks until the user answers, so it runs on its own
// goroutine; the result returns to the window that opened it through that
// window's context.
func startDownloadDialogForEntry(a *app.App, entry remote.Entry) {
	if a == nil || !downloadDialogOpen.CompareAndSwap(false, true) {
		return
	}
	ctx := mgo.Current()
	win := mygo.CurrentWindow()
	// Capture the connection generation before the modal dialog opens. The
	// answer may arrive after a disconnect/reconnect to another host; the
	// download must never silently read the same path from a different session.
	gen := a.SessionGen()
	lastDir := a.LastDownloadDir()
	go func() {
		posted := false
		defer func() {
			if !posted {
				downloadDialogOpen.Store(false)
			}
		}()
		defaultPath := entry.Name
		if lastDir != "" {
			if info, err := os.Stat(lastDir); err == nil && info.IsDir() {
				defaultPath = filepath.Join(lastDir, entry.Name)
			}
		}
		if defaultPath == entry.Name {
			if downloads, err := mygo.App.Path(mygo.PathDownloads); err == nil && downloads != "" {
				defaultPath = filepath.Join(downloads, entry.Name)
			}
		}
		path, err := saveDownloadDialog(mygo.SaveDialogOptions{
			Parent:      win,
			Title:       "下载到本地",
			DefaultPath: defaultPath,
		})
		finish := func() {
			downloadDialogOpen.Store(false)
			if err != nil {
				a.ShowError("无法打开保存对话框：" + err.Error())
				return
			}
			if path == "" {
				return // canceled: nothing changes
			}
			if gen == a.SessionGen() {
				if dir := filepath.Dir(path); filepath.IsAbs(dir) {
					a.SetLastDownloadDir(dir)
				}
			}
			// StartDownloadEntryForGen drops a stale generation silently (no
			// banner, no download); live failures still reach the app's banner.
			_ = a.StartDownloadEntryForGen(gen, entry, path)
		}
		if postThroughWindowManager(a, finish) {
			posted = true
			return
		}
		if win != nil && win.IsDestroyed() {
			// The initiating window closed and no live browser dispatcher
			// remains; let the defer clear downloadDialogOpen.
			return
		}
		ctx.Post(finish)
		posted = true
	}()
}

// startDownloadDialogForEntries opens a Save dialog for a single file or a
// folder picker for multiple files.
func startDownloadDialogForEntries(a *app.App, entries []remote.Entry) {
	if len(entries) == 0 {
		return
	}
	if len(entries) == 1 {
		startDownloadDialogForEntry(a, entries[0])
		return
	}
	if a == nil || !downloadDialogOpen.CompareAndSwap(false, true) {
		return
	}
	cloned := slices.Clone(entries)
	ctx := mgo.Current()
	win := mygo.CurrentWindow()
	gen := a.SessionGen()
	lastDir := a.LastDownloadDir()
	go func() {
		posted := false
		defer func() {
			if !posted {
				downloadDialogOpen.Store(false)
			}
		}()
		defaultDir := ""
		if lastDir != "" {
			if info, err := os.Stat(lastDir); err == nil && info.IsDir() {
				defaultDir = lastDir
			}
		}
		if defaultDir == "" {
			if downloads, err := mygo.App.Path(mygo.PathDownloads); err == nil && downloads != "" {
				defaultDir = downloads
			}
		}
		paths, err := openDirectoryDialog(mygo.OpenDialogOptions{
			Parent:            win,
			Title:             fmt.Sprintf("选择保存文件夹（共 %d 个文件）", len(cloned)),
			DefaultPath:       defaultDir,
			Directory:         true,
			CreateDirectories: true,
		})
		finish := func() {
			downloadDialogOpen.Store(false)
			if err != nil {
				a.ShowError("无法打开选择文件夹对话框：" + err.Error())
				return
			}
			if len(paths) == 0 || paths[0] == "" {
				return // canceled: nothing changes
			}
			dir := paths[0]
			if gen == a.SessionGen() && filepath.IsAbs(dir) {
				a.SetLastDownloadDir(dir)
			}
			_ = a.StartDownloadEntriesForGen(gen, cloned, dir)
		}
		if postThroughWindowManager(a, finish) {
			posted = true
			return
		}
		if win != nil && win.IsDestroyed() {
			return
		}
		ctx.Post(finish)
		posted = true
	}()
}

// downloadMenuCandidates resolves ordinary files for the context menu's
// "下载到本地…" action, mirroring copyCandidates.
func downloadMenuCandidates(tab *app.BrowserTab, target *remote.Entry) ([]remote.Entry, int) {
	if tab == nil {
		return nil, 0
	}
	keys := tab.Selected.PeekKeys()
	if target != nil && (len(keys) <= 1 || !tab.Selected.PeekHas(target.Path)) {
		if app.IsOrdinaryFile(*target) {
			return []remote.Entry{*target}, 0
		}
		return nil, 1
	}
	return tab.DownloadCandidates()
}

// startDownloadDialogForMenu starts the download dialog for the context menu's
// target entry or multi-selection.
func startDownloadDialogForMenu(a *app.App, tab *app.BrowserTab, target *remote.Entry) {
	if a == nil || tab == nil || a.Phase.Peek() != app.PhaseConnected || tab.NavPhase.Peek() != app.NavReady || a.Download.Peek() != nil {
		return
	}
	entries, skipped := downloadMenuCandidates(tab, target)
	if len(entries) == 0 {
		return
	}
	if skipped > 0 {
		a.Notify(app.NoticeInfo, fmt.Sprintf("已忽略 %d 个文件夹或非常规项", skipped), "")
	}
	startDownloadDialogForEntries(a, entries)
}

// startDownloadDialogForTab starts the download dialog for the selected
// ordinary files of tab (Save dialog for one file, folder picker for many).
func startDownloadDialogForTab(a *app.App, tab *app.BrowserTab) {
	if a == nil || tab == nil || a.Phase.Peek() != app.PhaseConnected || a.Download.Peek() != nil {
		return
	}
	entries, skipped := tab.DownloadCandidates()
	if len(entries) == 0 {
		return
	}
	if skipped > 0 {
		a.Notify(app.NoticeInfo, fmt.Sprintf("已忽略 %d 个文件夹或非常规项", skipped), "")
	}
	startDownloadDialogForEntries(a, entries)
}

// startDownloadDialogForViewer starts the dialog for a viewer's own file.
func startDownloadDialogForViewer(a *app.App, v *app.Viewer) {
	if v == nil || !v.CanDownload() {
		return
	}
	startDownloadDialogForEntry(a, v.Entry())
}

// writeClipboardText writes to the system clipboard. Tests replace this seam
// so copy feedback can be exercised without a running native app.
var writeClipboardText = mygo.Clipboard.WriteText

// copySelectedPaths writes the selected remote absolute paths of tab to the
// system clipboard, one per line, and publishes a passive notice. When nothing
// is selected and the tab has a loaded directory, it copies the current
// directory path instead.
func copySelectedPaths(a *app.App, tab *app.BrowserTab) {
	if tab == nil {
		return
	}
	paths := sortedStringKeys(tab.Selected.PeekKeys())
	if len(paths) == 0 {
		cur := tab.CurrentPath.Peek()
		if cur == "" || a.Phase.Peek() != app.PhaseConnected {
			return
		}
		writeClipboardText(cur)
		a.Notify(app.NoticeInfo, "已复制当前目录路径", cur)
		return
	}
	writeClipboardText(strings.Join(paths, "\n"))
	a.Notify(app.NoticeInfo, "已复制远程路径", "")
}

// sortedStringKeys returns a sorted copy of keys.
func sortedStringKeys(keys []string) []string {
	out := append([]string(nil), keys...)
	slices.Sort(out)
	return out
}

// shellBanner shows the app's current message as a Fluent-style info bar above
// the content. It takes no room when the banner is nil, so it never covers
// the controls below.
func shellBanner(a *app.App, windowID string) {
	mgo.DynamicOn(func() *app.Banner { return a.Banner.Get() }, func(b *app.Banner) {
		if b == nil {
			return
		}
		kindColor, kindBg, kindIcon := shellBannerLook(b.Kind)
		mgo.Row().Role(mgo.RoleAlert).Label("通知横幅").Style(
			s.Width(s.Fill), s.Padding(8, 12), s.Gap(10), s.Align(s.Center),
			s.Background(kindBg),
			s.BorderWidth(0, 0, 1, 0), s.BorderColor(colDivider),
		).Children(func() {
			mgo.Icon(kindIcon).Style(s.FontSize(17), s.TextColor(kindColor), s.NoShrink(true))
			mgo.Text(shellBannerKindLabel(b.Kind)).
				Style(s.TextColor(kindColor), s.FontWeight(s.Semibold), s.NoWrap(true), s.Shrink(0))
			mgo.Text(b.Message).Style(s.Grow(1), s.LineHeight(1.35)).Tooltip(b.Message)
			switch b.Action {
			case app.ActionReconnect:
				mgo.PrimaryButton("重连").Tooltip("使用同一连接资料重新连接").
					OnClick(func() { a.RunBannerActionForWindow(windowID) }).
					Style(s.NoWrap(true), s.Shrink(0), s.Height(28), s.Padding(0, 12), s.Radius(6))
			case app.ActionRetryConnect:
				mgo.PrimaryButton("重试").Tooltip("使用刚才的连接资料重试").
					OnClick(func() { a.RunBannerActionForWindow(windowID) }).
					Style(s.NoWrap(true), s.Shrink(0), s.Height(28), s.Padding(0, 12), s.Radius(6))
			}
			mgo.Button("").Label("关闭").Tooltip("关闭此通知").
				OnClick(a.DismissBanner).
				Style(styleGhostIconButton, s.Width(28), s.Height(28)).Children(func() {
				mgo.Icon(icoClose).Style(s.FontSize(15), s.NoShrink(true))
			})
		})
	})
}

func shellBannerKindLabel(kind app.BannerKind) string {
	switch kind {
	case app.BannerError:
		return "错误"
	case app.BannerWarning:
		return "警告"
	case app.BannerDisconnected:
		return "连接断开"
	default:
		return "提示"
	}
}

func shellBannerLook(kind app.BannerKind) (fg, bg s.Color, icon *mgo.SVG) {
	switch kind {
	case app.BannerError:
		return s.Palette.Danger, colBannerErrorBg, icoAlertCircle
	case app.BannerWarning, app.BannerDisconnected:
		return s.Palette.Warning, colBannerWarnBg, icoAlertTriangle
	default:
		return s.Palette.Text, colBannerInfoBg, icoInfo
	}
}
