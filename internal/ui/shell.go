package ui

import (
	"path/filepath"
	"slices"
	"strings"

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
		applyExplorerTheme(c)
		installNotices(a, win.ID, replayStartup)
		mgr := managerFor(a)
		mgr.attachDispatcher(win.ID, c.Post, c.After)
		if replayStartup {
			// Run after the window's dispatcher is installed and the initial
			// view is built. App performs this at most once per process.
			c.Post(func() { _ = a.AutoConnectDefault() })
		}
		native := mygo.CurrentWindow()
		if native != nil {
			mgr.attachBrowser(win, native)
		}

		connUI := newConnectionUI(a)
		connUI.Dialogs()
		settingsUI := newSettingsUI(a)
		settingsUI.Dialogs()
		uploadUI := newUploadUI(a, win.ID)
		uploadUI.Dialogs()
		dragCtl := newFileDragController(a, win, native)
		dropOver := mgo.NewSignal(false)

		mgo.OnCleanup(func() {
			dragCtl.close()
			uploadUI.close()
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
		browserShortcuts(win, mgr)

		if native != nil {
			mgo.Watch(func() string { return browserWindowTitle(win) }, func(title, _ string) {
				if title != "" {
					native.SetTitle(title)
				}
			})
		}

		root := mgo.Column().Style(
			s.Width(s.Fill), s.Height(s.Fill), s.Background(colPreviewBg),
		)
		// Files dragged in from Windows Explorer or the desktop are uploaded
		// to the active tab's currently displayed directory. The handlers sit
		// on the window root so a drop anywhere in the content area counts.
		root.OnDataDragOver(func(offer transfer.Offer, over bool) {
			dropOver.Set(over && a.Phase.Peek() == app.PhaseConnected && win.ActiveTabPeek() != nil)
		}).OnDataDrop(transfer.DropOptions{
			Formats:    []transfer.Format{transfer.FileList},
			Operations: transfer.Copy,
		}, func(drop transfer.Drop) {
			dropOver.Set(false)
			files, err := drop.Data.Files()
			if err != nil || len(files) == 0 {
				return
			}
			handleBrowserDrop(a, win, files)
		}).OnFileDragOver(func(over bool) {
			dropOver.Set(over && a.Phase.Peek() == app.PhaseConnected && win.ActiveTabPeek() != nil)
		}).OnFileDrop(func(files []string) {
			dropOver.Set(false)
			handleBrowserDrop(a, win, files)
		})
		root.Children(func() {
			browserTabBar(a, win, mgr)
			shellBanner(a)
			mgo.DynamicOn(func() *app.BrowserTab {
				return win.ActiveTab()
			}, func(tab *app.BrowserTab) {
				if tab == nil {
					mgo.Box().Style(s.Width(s.Fill), s.Grow(1), s.Background(s.Palette.Surface))
					return
				}
				mgo.Column().Style(s.Width(s.Fill), s.Grow(1), s.MinHeight(0)).Children(func() {
					shellToolbar(a, tab, connUI, settingsUI)
					mgo.Row().Style(
						s.Width(s.Fill), s.Grow(1), s.MinHeight(0), s.Align(s.Stretch),
					).Children(func() {
						shellSidebar(a, tab, connUI)
						mgo.Box().Style(s.Grow(1), s.MinWidth(0), s.Height(s.Fill)).Children(func() {
							shellListPane(a, tab, connUI, dropOver, dragCtl)
						})
					})
					shellStatusBar(a, tab)
				})
			})
		})
	}
}

// startDownloadDialogForEntry asks for a local destination with the native
// Save dialog and starts downloading entry to it.
//
// The native dialog blocks until the user answers, so it runs on its own
// goroutine; the result returns to the window that opened it through that
// window's context.
func startDownloadDialogForEntry(a *app.App, entry remote.Entry) {
	ctx := mgo.Current()
	win := mygo.CurrentWindow()
	defaultPath := entry.Name
	if downloads, err := mygo.App.Path(mygo.PathDownloads); err == nil && downloads != "" {
		defaultPath = filepath.Join(downloads, entry.Name)
	}
	go func() {
		path, err := mygo.Dialog.Save(mygo.SaveDialogOptions{
			Parent:      win,
			Title:       "下载到本地",
			DefaultPath: defaultPath,
		})
		ctx.Post(func() {
			if err != nil {
				a.ShowError("无法打开保存对话框：" + err.Error())
				return
			}
			if path == "" {
				return // canceled: nothing changes
			}
			// StartDownloadEntry re-checks the connection and running
			// download; failures are reported through the app's banner.
			_ = a.StartDownloadEntry(entry, path)
		})
	}()
}

// startDownloadDialogForTab starts the download dialog for the single selected
// ordinary file of tab.
func startDownloadDialogForTab(a *app.App, tab *app.BrowserTab) {
	if tab == nil {
		return
	}
	entry, ok := tab.DownloadCandidate()
	if !ok {
		return
	}
	startDownloadDialogForEntry(a, entry)
}

// startDownloadDialog starts the dialog for the legacy primary tab, using
// the first remaining browser only as a compatibility fallback.
func startDownloadDialog(a *app.App) {
	if wins := a.BrowserWindows(); len(wins) > 0 {
		if t := wins[0].ActiveTabPeek(); t != nil {
			startDownloadDialogForTab(a, t)
		}
	}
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
// system clipboard, one per line, and publishes a passive notice.
func copySelectedPaths(a *app.App, tab *app.BrowserTab) {
	if tab == nil {
		return
	}
	paths := sortedStringKeys(tab.Selected.PeekKeys())
	if len(paths) == 0 {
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
func shellBanner(a *app.App) {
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
					OnClick(a.RunBannerAction).
					Style(s.NoWrap(true), s.Shrink(0), s.Height(28), s.Padding(0, 12), s.Radius(6))
			case app.ActionRetryConnect:
				mgo.PrimaryButton("重试").Tooltip("使用刚才的连接资料重试").
					OnClick(a.RunBannerAction).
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
