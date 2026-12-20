package ui

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	mygo "github.com/egoist/mygo"
	s "github.com/egoist/mygo/style"
	mgo "github.com/egoist/mygo/ui"

	"linux-file-look/internal/app"
	"linux-file-look/internal/config"
	"linux-file-look/internal/remote"
)

// Root returns the view function for Linux File Look's main browser window.
// Each browser window (main or detached) has its own tab strip; all windows
// share the App's single connection and viewer registry.
//
// The view runs once as the window opens and builds the shell from MyGo's
// default controls. What changes afterwards is driven by bindings, mgo.Show /
// mgo.For / mgo.DynamicOn and watches; every command goes through the app
// model, never to SFTP directly.
func Root(a *app.App) func() {
	return browserRoot(a, a.MainWindow(), true)
}

func browserRoot(a *app.App, win *app.BrowserWindow, isMain bool) func() {
	return func() {
		c := mgo.Current()
		applyExplorerTheme(c)
		if isMain {
			a.Attach(c.Post, c.After)
		}
		mgr := managerFor(a)
		native := mygo.CurrentWindow()
		if native != nil {
			mgr.attachBrowser(win, native)
		}

		connUI := newConnectionUI(a)
		connUI.Dialogs()

		if isMain {
			mgo.OnCleanup(func() { mgr.mainWindowClosed() })
			// Persist the table's column order and widths as the user changes
			// them. Only the main window owns this preference; the first run
			// only observes the layout loaded from config.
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
		} else {
			mgo.OnCleanup(func() { mgr.detachedBrowserClosed(win) })
		}
		browserShortcuts(win, mgr)

		if native != nil {
			mgo.Watch(func() string { return browserWindowTitle(win) }, func(title, _ string) {
				if title != "" {
					native.SetTitle(title)
				}
			})
		}

		mgo.Column().Style(
			s.Width(s.Fill), s.Height(s.Fill), s.Background(colPreviewBg),
		).Children(func() {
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
					shellToolbar(a, tab, connUI)
					mgo.Row().Style(
						s.Width(s.Fill), s.Grow(1), s.MinHeight(0), s.Align(s.Stretch),
					).Children(func() {
						shellSidebar(a, tab, connUI)
						mgo.Box().Style(s.Grow(1), s.MinWidth(0), s.Height(s.Fill)).Children(func() {
							shellListPane(a, tab, connUI)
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

// startDownloadDialog starts the dialog for the legacy primary tab.
func startDownloadDialog(a *app.App) {
	if t := a.MainWindow().ActiveTabPeek(); t != nil {
		startDownloadDialogForTab(a, t)
	}
}

// startDownloadDialogForViewer starts the dialog for a viewer's own file.
func startDownloadDialogForViewer(a *app.App, v *app.Viewer) {
	if v == nil || !v.CanDownload() {
		return
	}
	startDownloadDialogForEntry(a, v.Entry())
}

// copySelectedPaths writes the selected remote absolute paths of tab to the
// system clipboard, one per line, and shows a short toast.
func copySelectedPaths(tab *app.BrowserTab) {
	if tab == nil {
		return
	}
	paths := sortedStringKeys(tab.Selected.PeekKeys())
	if len(paths) == 0 {
		return
	}
	mygo.Clipboard.WriteText(strings.Join(paths, "\n"))
	mgo.Current().Toast("已复制远程路径")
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
	case app.BannerSuccess:
		return "成功"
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
	case app.BannerSuccess:
		return s.Palette.Success, colBannerSuccessBg, icoCheckCircle
	case app.BannerInfo:
		return s.Palette.Accent, colBannerInfoBg, icoInfo
	default:
		return s.Palette.Text, colBannerInfoBg, icoInfo
	}
}

// shellCrumbKey is what the breadcrumb row redraws for: the connection state
// and the committed remote path.
type shellCrumbKey struct {
	connected bool
	path      string
}

// shellToolbar builds the navigation toolbar, the editable address area and
// the error line under it for one tab. Address editing state is local to this
// component.
func shellToolbar(a *app.App, tab *app.BrowserTab, connUI *connectionUI) {
	editing := mgo.NewSignal(false)
	draft := mgo.NewSignal("")
	editErr := mgo.NewSignal("")
	var addressInput *mgo.TextInputElement

	submit := func() {
		if err := tab.OpenAddress(draft.Peek()); err != nil {
			// Keep the typed text and editing mode so the user can fix it.
			editErr.Set(err.Error())
			return
		}
		editErr.Set("")
		editing.Set(false)
	}

	startEdit := func() {
		if a.Phase.Peek() != app.PhaseConnected {
			return
		}
		editing.Set(true)
		draft.Set(tab.CurrentPath.Peek())
		editErr.Set("")
		mgo.Flush()
		if addressInput != nil {
			addressInput.Focus()
			addressInput.SetTextSelection(0, len([]rune(draft.Peek())))
		}
	}

	// Leaving editing when the connection phase changes avoids submitting a
	// stale path after disconnect/reconnect; the next Ctrl+L reloads the path.
	mgo.Watch(a.Phase.Get, func(phase, prev app.Phase) {
		if phase == prev {
			return
		}
		editing.Set(false)
		editErr.Set("")
	})

	// Ctrl+L works from anywhere in the window, including while a text field
	// has focus.
	mgo.Shortcut(mgo.Ctrl, mgo.KeyL, startEdit)

	mgo.Column().Style(s.Width(s.Fill), s.Background(colNavPane)).Children(func() {
		mgo.Row().Style(
			s.Width(s.Fill), s.Height(50), s.Padding(0, 10), s.Gap(6), s.Align(s.Center),
			s.Background(colNavPane),
			s.BorderWidth(0, 0, 1, 0), s.BorderColor(colDivider),
		).Children(func() {
			// Navigation cluster: compact icon controls.
			mgo.Row().Style(s.Gap(2), s.Align(s.Center), s.NoShrink(true)).Children(func() {
				ghostIconButton(icoBack, "后退", "后退（Alt+←）", func() bool {
					return a.Phase.Get() != app.PhaseConnected || !tab.CanBack.Get()
				}, func() { tab.Back() })
				ghostIconButton(icoForward, "前进", "前进（Alt+→）", func() bool {
					return a.Phase.Get() != app.PhaseConnected || !tab.CanForward.Get()
				}, func() { tab.Forward() })
				ghostIconButton(icoUp, "上一级", "上一级（Alt+↑）", func() bool {
					if a.Phase.Get() != app.PhaseConnected {
						return true
					}
					p := tab.CurrentPath.Get()
					return p == "" || p == "/"
				}, func() { tab.Up() })
				ghostIconButton(icoRefresh, "刷新", "刷新当前目录（F5）", func() bool {
					return a.Phase.Get() != app.PhaseConnected || tab.CurrentPath.Get() == ""
				}, func() { tab.Refresh() })
			})

			// Address bar: a rounded surface with breadcrumb buttons. Clicking
			// its blank space or pressing Ctrl+L turns it into a path field.
			mgo.Row().Label("地址栏").
				Tooltip("点击地址栏或按 Ctrl+L，输入远程绝对路径").
				OnClick(startEdit).
				Style(
					s.Grow(1), s.Basis(0), s.MinWidth(130), s.Height(34),
					s.Align(s.Center), s.Padding(0, 5),
					s.Background(colInputBg),
					s.BorderWidth(1), s.BorderColor(colDivider), s.Radius(8),
					s.Hover(s.BorderColor(colDividerStrong)),
					s.FocusWithin(s.BorderColor(s.Palette.Accent)),
				).Children(func() {
				mgo.Show(editing, func() {
					input := mgo.TextInput(draft)
					input.Label("远程路径")
					input.Placeholder("输入绝对路径，例如 /var/log")
					input.OnSubmit(submit)
					input.OnKey(func(ev mgo.KeyEvent) bool {
						if ev.Key == mgo.KeyEscape {
							editing.Set(false)
							editErr.Set("")
							return true
						}
						return false
					})
					input.Style(
						s.Width(s.Fill), s.MinWidth(0), s.Height(30), s.MinHeight(28),
						s.Padding(0, 5), s.Background(s.Transparent), s.BorderWidth(0), s.Radius(6),
					)
					addressInput = input
				}, func() {
					mgo.Row().Style(
						s.Width(s.Fill), s.Overflow(s.Clip), s.Align(s.Center), s.Gap(1),
					).Children(func() {
						mgo.DynamicOn(func() shellCrumbKey {
							return shellCrumbKey{
								connected: a.Phase.Get() == app.PhaseConnected,
								path:      tab.CurrentPath.Get(),
							}
						}, func(k shellCrumbKey) {
							if !k.connected {
								mgo.Icon(icoPlug).Style(
									s.FontSize(15), s.TextColor(s.Palette.TextMuted), s.NoShrink(true),
								)
								mgo.Text("未连接").Style(
									s.TextColor(s.Palette.TextMuted), s.NoWrap(true), s.Padding(0, 4),
								)
								return
							}
							crumbs := app.Breadcrumbs(k.path)
							for i, crumb := range crumbs {
								if i > 0 {
									mgo.Icon(icoChevronRight).Style(
										s.FontSize(12), s.TextColor(s.Palette.TextMuted), s.NoShrink(true),
									)
								}
								target := crumb.Path
								label := crumb.Label
								isCurrent := i == len(crumbs)-1
								btn := mgo.Button(label).Label(label).Tooltip(target).
									OnClick(func() { tab.NavigateTo(target) }).
									Style(styleCrumbButton)
								if isCurrent {
									btn.Style(s.FontWeight(s.Semibold))
								}
							}
						})
					})
				})
			})

			toolbarToggleButton(icoEye, "隐藏文件", "显示或隐藏以 . 开头的文件",
				func() bool { return a.ShowHidden.Get() },
				func() { a.SetShowHidden(!a.ShowHidden.Peek()) })
			toolbarCommandButton(icoDownload, "下载", "下载当前选中的单个文件到本地",
				func() bool { return !tab.CanDownload() }, func() { startDownloadDialogForTab(a, tab) })

			connectText := func() string {
				switch a.Phase.Get() {
				case app.PhaseConnecting:
					return "取消"
				case app.PhaseConnected:
					return "断开"
				case app.PhaseDisconnecting:
					return "断开中…"
				default:
					return "连接"
				}
			}
			connectTip := func() string {
				switch a.Phase.Get() {
				case app.PhaseConnecting, app.PhaseConnected:
					return "断开当前连接"
				case app.PhaseDisconnecting:
					return "正在断开当前连接"
				default:
					return "打开连接管理，连接到 Linux 主机"
				}
			}
			mgo.Button("").Label(connectText).Tooltip(connectTip).
				Disabled(func() bool { return a.Phase.Get() == app.PhaseDisconnecting }).
				OnClick(func() {
					switch a.Phase.Peek() {
					case app.PhaseConnected, app.PhaseConnecting:
						a.Disconnect()
					case app.PhaseDisconnected:
						connUI.Open.Set(true)
					}
				}).Children(func() {
				mgo.Icon(func() *mgo.SVG {
					switch a.Phase.Get() {
					case app.PhaseConnecting:
						return icoClose
					case app.PhaseConnected, app.PhaseDisconnecting:
						return icoPower
					default:
						return icoPlug
					}
				}).Style(s.FontSize(16), s.NoShrink(true))
				mgo.Text(connectText).Style(s.NoWrap(true), s.FontWeight(s.Medium))
			}).Style(
				s.Height(32), s.Padding(0, 12), s.Gap(6), s.Shrink(0),
				s.Align(s.Center), s.Justify(s.Center), s.Radius(8), s.BorderWidth(1),
				s.Dynamic(func() s.Attr {
					if a.Phase.Get() == app.PhaseDisconnected {
						return s.Of(
							s.Background(s.Palette.Accent), s.BorderColor(s.Palette.Accent),
							s.TextColor(s.Palette.AccentText),
							s.Hover(s.Background(s.Palette.AccentHover)),
							s.Pressed(s.Background(s.Palette.AccentPressed)),
						)
					}
					return s.Of(
						s.Background(s.Palette.Surface), s.BorderColor(colDivider),
						s.TextColor(s.Palette.Text),
						s.Hover(s.Background(colNavHover)), s.Pressed(s.Background(colNavPressed)),
					)
				}),
			)
		})

		// Inline error under the command bar: the input stays mounted with its text.
		mgo.Show(func() bool { return editErr.Get() != "" }, func() {
			mgo.Row().Style(
				s.Width(s.Fill), s.Padding(8, 12), s.Gap(8), s.Align(s.Center),
				s.Background(colBannerErrorBg),
				s.BorderWidth(0, 0, 1, 0), s.BorderColor(colDivider),
			).Children(func() {
				mgo.Icon(icoAlertCircle).Style(
					s.FontSize(15), s.TextColor(s.Palette.Danger), s.NoShrink(true),
				)
				mgo.Text(editErr).Style(s.TextColor(s.Palette.Danger), s.LineHeight(1.35))
			})
		})
	})
}

// shellSidebar is the compact navigation pane: places first, then saved
// connections, with connection management anchored at the bottom. Navigation
// commands act on the active tab.
func shellSidebar(a *app.App, tab *app.BrowserTab, connUI *connectionUI) {
	mgo.Column().Style(
		s.Width(200), s.Shrink(0), s.Height(s.Fill),
		s.Background(colNavPane),
		s.BorderWidth(0, 1, 0, 0), s.BorderColor(colDivider),
		s.Padding(8, 10), s.Gap(3),
	).Children(func() {
		sectionLabel := func(text string) {
			mgo.Text(text).Style(
				s.FontSize(12), s.FontWeight(s.Semibold), s.TextColor(s.Palette.TextMuted),
				s.Padding(6, 8, 4, 8), s.NoWrap(true),
			)
		}
		sectionLabel("位置")
		connectedDisabled := func() bool { return a.Phase.Get() != app.PhaseConnected }
		navRowButton(icoHome, "家目录", "前往远程家目录", connectedDisabled, func() { tab.GoHome() })
		navRowButton(icoDrive, "根目录 /", "前往远程根目录 /", connectedDisabled, func() { tab.GoRoot() })

		mgo.Box().Style(s.Width(s.Fill), s.Height(1), s.NoShrink(true), s.Background(colDivider), s.Margin(6, 8))
		sectionLabel("已保存的连接")

		mgo.ScrollView().Style(s.Grow(1), s.MinHeight(0), s.Width(s.Fill)).Children(func() {
			mgo.Show(func() bool { return len(a.Profiles.Get()) == 0 }, func() {
				mgo.Text("还没有保存的连接").Style(
					s.FontSize(12), s.TextColor(s.Palette.TextMuted), s.Padding(4, 8),
				)
			})
			mgo.For(a.Profiles, func(p config.Connection) string { return p.ID }, func(p config.Connection) {
				profile := p
				name := config.DisplayName(profile)
				summary := fmt.Sprintf("%s@%s:%d", profile.Username, profile.Host, profile.Port)
				active := func() bool {
					ap := a.ActiveProfile.Get()
					return ap != nil && ap.ID == profile.ID
				}
				mgo.Button("").Label(name).Tooltip(summary).Checked(active).
					OnClick(func() { connUI.loadProfile(profile) }).
					Style(styleNavRow, s.Dynamic(func() s.Attr {
						if active() {
							return s.Of(
								s.Background(colAccentSoft), s.TextColor(s.Palette.Accent),
								s.Hover(s.Background(colAccentSoftHover)), s.Pressed(s.Background(colAccentSoftPress)),
							)
						}
						return s.Attr{}
					})).Children(func() {
					mgo.Icon(icoServer).Style(s.FontSize(16), s.NoShrink(true))
					mgo.Text(name).Style(
						s.Grow(1), s.MinWidth(0), s.NoWrap(true), s.SingleLine(true),
					)
					mgo.Show(active, func() {
						mgo.Box().Style(
							s.Width(6), s.Height(6), s.Radius(3), s.NoShrink(true),
							s.Background(s.Palette.Accent),
						).AccessHidden(true)
					})
				})
			})
		})

		mgo.Box().Style(s.Width(s.Fill), s.Height(1), s.NoShrink(true), s.Background(colDivider), s.Margin(4, 8))
		mgo.Button("").Label("管理连接…").
			Tooltip(func() string {
				if a.Phase.Get() != app.PhaseDisconnected {
					return "请先断开当前连接，再管理连接"
				}
				return "新建、编辑或删除已保存的连接"
			}).
			Disabled(func() bool { return a.Phase.Get() != app.PhaseDisconnected }).
			OnClick(func() { connUI.Open.Set(true) }).
			Style(styleNavRow).Children(func() {
			mgo.Icon(icoSliders).Style(s.FontSize(17), s.NoShrink(true))
			mgo.Text("管理连接…").Style(
				s.Grow(1), s.MinWidth(0), s.NoWrap(true), s.SingleLine(true),
			)
		})
	})
}

// shellListState is what the middle pane redraws for. It carries only the
// coarse state; entry contents, sort order and selection are bindings.
type shellListState struct {
	phase app.Phase
	nav   app.NavPhase
	empty bool
	retry bool
}

// shellListPane is the middle pane for one tab: one state driven by the
// connection phase, the tab's navigation phase and whether the folder is
// empty. The context menu on the pane covers its blank areas; the table's
// cells have the same menu.
func shellListPane(a *app.App, tab *app.BrowserTab, connUI *connectionUI) {
	// Mirror the table's selection into the tab. The tab's Selected set is
	// the source of truth; SyncSelection ignores the redundant notifications.
	mgo.WatchFunc(func() []string {
		keys := tab.Selected.Keys()
		slices.Sort(keys)
		return keys
	}, func(keys, _ []string) {
		tab.SyncSelection(keys)
	}, slices.Equal)

	mgo.Column().Style(
		s.Width(s.Fill), s.Height(s.Fill),
		s.Background(s.Palette.Surface),
	).ContextMenu(shellMenuBuilder(a, tab, connUI, nil)).Children(func() {
		mgo.DynamicOn(func() shellListState {
			st := shellListState{phase: a.Phase.Get()}
			switch st.phase {
			case app.PhaseConnected:
				st.nav = tab.NavPhase.Get()
				if st.nav == app.NavReady {
					st.empty = len(tab.Entries.Get()) == 0
				}
			case app.PhaseDisconnected:
				st.retry = a.RetryAvailable.Get() || a.Dropped.Get()
			}
			return st
		}, func(st shellListState) {
			switch st.phase {
			case app.PhaseConnecting:
				shellBusyPane("正在连接…", "正在连接")
			case app.PhaseDisconnecting:
				shellBusyPane("正在断开…", "正在断开")
			case app.PhaseConnected:
				switch st.nav {
				case app.NavError:
					shellNavErrorPane(a, tab)
				case app.NavReady:
					if st.empty {
						shellEmptyFolderPane()
					} else {
						shellFileTable(a, tab, connUI)
					}
				default:
					// Idle and Loading: never keep the old folder's rows.
					shellBusyPane("正在加载…", "正在加载")
				}
			default:
				shellDisconnectedPane(a, connUI, st.retry)
			}
		})
	})
}

// shellStatePanel is the shared layout for Explorer-style empty and error
// states: a soft icon tile, a clear title, supporting copy, and optional
// actions, centered in the content pane.
func shellStatePanel(icon *mgo.SVG, iconFg, iconBg s.Color, title string, description func() string, actions func()) {
	mgo.Column().Style(
		s.Width(s.Fill), s.Height(s.Fill), s.Align(s.Center), s.Justify(s.Center), s.Padding(24),
		s.Background(s.Palette.Surface),
	).Children(func() {
		mgo.Column().Style(
			s.Width(s.Fill), s.MaxWidth(380), s.Align(s.Center), s.Gap(8),
		).Children(func() {
			mgo.Box().Style(
				s.Width(64), s.Height(64), s.Radius(16), s.Background(iconBg),
				s.Align(s.Center), s.Justify(s.Center), s.MarginBottom(4), s.NoShrink(true),
			).Children(func() {
				mgo.Icon(icon).Style(s.FontSize(30), s.TextColor(iconFg), s.NoShrink(true))
			})
			mgo.Text(title).Style(
				s.FontSize(16), s.FontWeight(s.Semibold), s.TextAlign(s.Center), s.LineHeight(1.35),
			)
			if description != nil {
				mgo.Text(description).Style(
					s.FontSize(13), s.TextColor(s.Palette.TextMuted),
					s.TextAlign(s.Center), s.LineHeight(1.5),
				)
			}
			if actions != nil {
				mgo.Box().Style(s.MarginTop(6)).Children(actions)
			}
		})
	})
}

func shellBusyPane(text, spinnerLabel string) {
	mgo.Column().Style(
		s.Width(s.Fill), s.Height(s.Fill), s.Align(s.Center), s.Justify(s.Center),
		s.Gap(12), s.Padding(24), s.Background(s.Palette.Surface),
	).Children(func() {
		mgo.Box().Style(
			s.Width(56), s.Height(56), s.Radius(16), s.Background(colAccentTint),
			s.Align(s.Center), s.Justify(s.Center),
		).Children(func() {
			mgo.Spinner().Label(spinnerLabel)
		})
		mgo.Text(text).Style(s.FontSize(13), s.TextColor(s.Palette.TextMuted), s.TextAlign(s.Center))
	})
}

func shellEmptyFolderPane() {
	shellStatePanel(icoFolderOutline, s.Palette.Accent, colAccentSoft,
		"此文件夹为空", func() string { return "这个目录中没有可显示的条目。" }, nil)
}

func shellDisconnectedPane(a *app.App, connUI *connectionUI, retry bool) {
	shellStatePanel(icoPlug, s.Palette.Accent, colAccentSoft,
		"连接到 Linux 主机", func() string { return "连接到 Linux 主机后，可在这里只读浏览远程文件。" }, func() {
			mgo.Row().Style(s.Gap(8), s.Justify(s.Center), s.Wrap(true)).Children(func() {
				if retry {
					compactPrimaryButton("重连", func() { _ = a.Reconnect() }).
						Tooltip("使用同一连接资料重新连接")
					compactSecondaryButton("管理连接…", func() { connUI.Open.Set(true) }).
						Tooltip("新建、编辑或删除已保存的连接")
				} else {
					compactPrimaryButton("新建连接", func() { connUI.Open.Set(true) }).
						Tooltip("添加一个 SSH/SFTP 连接")
				}
			})
		})
}

func shellNavErrorPane(a *app.App, tab *app.BrowserTab) {
	shellStatePanel(icoAlertTriangle, s.Palette.Danger, colDangerSoft,
		"无法加载此文件夹", tab.NavError.Get, func() {
			compactPrimaryButton("重试", func() { tab.Refresh() }).Tooltip("重新加载当前目录")
		})
}

// shellFileTable is the virtualized details table for the active tab's folder.
func shellFileTable(a *app.App, tab *app.BrowserTab, connUI *connectionUI) {
	sorted := mgo.NewMemoFunc(func() []remote.Entry {
		return app.SortEntries(tab.Entries.Get(), tab.SortOrder.Get())
	}, slices.Equal)

	cols := []mgo.TableColumn{
		{ID: "name", Title: "名称", Width: 0, MinWidth: 150, Sortable: true},
		{ID: "modified", Title: "修改时间", Width: 148, MinWidth: 112, Sortable: true},
		{ID: "type", Title: "类型", Width: 92, MinWidth: 68, Sortable: true},
		{ID: "size", Title: "大小", Width: 88, MinWidth: 64, Align: s.End, Sortable: true},
	}

	cell := func(e remote.Entry, col int) {
		switch col {
		case 0:
			mgo.Row().Style(s.Grow(1), s.MinWidth(0), s.Align(s.Center), s.Gap(8)).Children(func() {
				fileVisual(e.Name, e.IsDir, e.IsSymlink, 19)
				mgo.Text(e.Name).Tooltip(e.Name).
					Style(s.Grow(1), s.MinWidth(0), s.NoWrap(true), s.SingleLine(true))
			})
		case 1:
			mgo.Text(app.FormatModified(e.ModTime)).Style(s.NoWrap(true), s.SingleLine(true), s.Opacity(0.82))
		case 2:
			mgo.Text(app.EntryTypeLabel(e)).Style(s.NoWrap(true), s.SingleLine(true), s.Opacity(0.82))
		case 3:
			mgo.Text(app.FormatSize(e.Size, e.IsDir)).Style(s.NoWrap(true), s.SingleLine(true), s.Opacity(0.82))
		}
	}

	mgo.Column().Style(
		s.Width(s.Fill), s.Height(s.Fill), s.Padding(6, 8, 0, 8),
		s.Background(s.Palette.Surface),
	).Children(func() {
		tb := mgo.Table(sorted, func(e remote.Entry) string { return e.Path }, cols, cell).
			Sort(tab.SortOrder).
			SelectMany(tab.Selected).
			Columns(a.TableLayout).
			RoundRows().
			RowHeight(38).
			RowLabel(func(e remote.Entry) string { return e.Name }).
			Label("文件列表").
			OnActivate(tab.ActivateEntry).
			CellMenu(func(m *mgo.Menu, e remote.Entry, col int) {
				entry := e
				shellMenuBuilder(a, tab, connUI, &entry)(m)
			}).
			HeaderMenu(func(m *mgo.Menu, col int) {
				shellMenuBuilder(a, tab, connUI, nil)(m)
			}).
			Style(s.Width(s.Fill), s.Height(s.Fill))
		tb.Rows.SelectionColor(colRowSelected).SelectionTextColor(colRowSelectedText)
	})
}

// selectedPreviewableEntries returns the selected ordinary files of tab that
// have a previewer (text candidates, images or videos), in listing order.
func selectedPreviewableEntries(tab *app.BrowserTab) []remote.Entry {
	keys := tab.Selected.PeekKeys()
	if len(keys) == 0 {
		return nil
	}
	set := make(map[string]struct{}, len(keys))
	for _, k := range keys {
		set[k] = struct{}{}
	}
	var out []remote.Entry
	for _, e := range tab.Entries.Peek() {
		if _, ok := set[e.Path]; !ok {
			continue
		}
		if app.IsPreviewableEntry(e) {
			out = append(out, e)
		}
	}
	return out
}

// shellMenuBuilder returns the context-menu builder shared by table cells and
// blank areas of a tab's list pane. target is the entry under the pointer for
// a cell menu, or nil for the pane itself. State is read with Peek when the
// menu opens, as menus do not follow signals while they show.
func shellMenuBuilder(a *app.App, tab *app.BrowserTab, connUI *connectionUI, target *remote.Entry) func(m *mgo.Menu) {
	return func(m *mgo.Menu) {
		phase := a.Phase.Peek()
		nav := tab.NavPhase.Peek()
		connected := phase == app.PhaseConnected

		entry := remote.Entry{}
		hasTarget := false
		if target != nil {
			entry, hasTarget = *target, true
		} else if connected && nav == app.NavReady {
			keys := tab.Selected.PeekKeys()
			if len(keys) == 1 {
				for _, e := range tab.Entries.Peek() {
					if e.Path == keys[0] {
						entry, hasTarget = e, true
						break
					}
				}
			}
		}

		openLabel := "打开/预览"
		if hasTarget {
			if entry.IsDir {
				openLabel = "打开"
			} else {
				openLabel = "预览"
			}
		}
		m.Item(openLabel).
			Disabled(!hasTarget || !connected || nav != app.NavReady).
			OnClick(func() {
				if hasTarget {
					tab.ActivateEntry(entry)
				}
			})

		if connected && nav == app.NavReady {
			if entries := selectedPreviewableEntries(tab); len(entries) > 1 {
				m.Item(fmt.Sprintf("在新窗口预览所选（%d 个）", len(entries))).
					OnClick(func() { a.OpenPreviewEntries(entries) })
			}
		}

		m.Item("下载到本地…").
			Disabled(!tab.CanDownload()).
			OnClick(func() { startDownloadDialogForTab(a, tab) })

		m.Item("复制远程路径").
			Disabled(!connected || len(tab.Selected.PeekKeys()) == 0).
			OnClick(func() { copySelectedPaths(tab) })

		m.Item("刷新").
			Disabled(!connected).
			OnClick(func() { tab.Refresh() })

		m.Item("隐藏文件").
			Checked(a.ShowHidden.Peek()).
			OnClick(func() { a.SetShowHidden(!a.ShowHidden.Peek()) })

		switch phase {
		case app.PhaseDisconnected:
			m.Item("连接…").OnClick(func() { connUI.Open.Set(true) })
		case app.PhaseConnected, app.PhaseConnecting:
			m.Item("断开").OnClick(a.Disconnect)
		default:
			// Disconnecting: no action until the session is closed.
			m.Item("断开中…").Disabled(true)
		}
	}
}

// shellStatusBar is the quiet footer: a status dot and connection text at the
// start, item and selection counts beside it, and the active download in a
// compact progress card at the end.
func shellStatusBar(a *app.App, tab *app.BrowserTab) {
	mgo.Row().Style(
		s.Width(s.Fill), s.Height(30), s.NoShrink(true), s.Padding(0, 12), s.Gap(8), s.Align(s.Center),
		s.Background(colNavPane),
		s.BorderWidth(1, 0, 0, 0), s.BorderColor(colDivider),
		s.FontSize(12),
	).Children(func() {
		mgo.Box().Style(
			s.Width(7), s.Height(7), s.Radius(4), s.NoShrink(true),
			s.Background(func() s.Color {
				switch a.Phase.Get() {
				case app.PhaseConnected:
					return s.Palette.Success
				case app.PhaseConnecting, app.PhaseDisconnecting:
					return s.Palette.Warning
				default:
					if a.Dropped.Get() {
						return s.Palette.Warning
					}
					return s.Palette.TextMuted
				}
			}),
		).AccessHidden(true)
		mgo.Text(func() string { return shellConnectionStatusText(a) }).
			Tooltip(func() string { return shellConnectionStatusText(a) }).
			Style(s.NoWrap(true), s.SingleLine(true), s.MaxWidth(260), s.TextColor(s.Palette.TextMuted))
		mgo.Box().Style(s.Width(1), s.Height(12), s.NoShrink(true), s.Background(colDivider)).AccessHidden(true)
		mgo.Text(func() string { return shellCountsText(a, tab) }).
			Style(s.NoWrap(true), s.TextColor(s.Palette.TextMuted))
		mgo.Row().Style(s.Grow(1), s.Justify(s.End), s.Align(s.Center), s.Gap(8)).Children(func() {
			mgo.Show(func() bool { return a.Download.Get() != nil }, func() {
				mgo.Row().Style(
					s.Height(24), s.Padding(0, 8), s.Gap(7), s.Align(s.Center), s.NoShrink(true),
					s.Background(s.Palette.Surface), s.BorderWidth(1), s.BorderColor(colDivider), s.Radius(6),
				).Children(func() {
					mgo.Text(func() string {
						if d := a.Download.Get(); d != nil {
							return shellEllipsizeMiddle(d.Name, 18)
						}
						return ""
					}).Style(
						s.NoShrink(true), s.NoWrap(true), s.SingleLine(true), s.FontWeight(s.Medium),
					).
						Tooltip(func() string {
							if d := a.Download.Get(); d != nil {
								return d.Dest
							}
							return ""
						})
					mgo.Text(func() string {
						d := a.Download.Get()
						if d != nil {
							return shellDownloadAmount(d)
						}
						return ""
					}).Style(s.NoWrap(true), s.TextColor(s.Palette.TextMuted))
					mgo.ProgressBar(func() float64 {
						if d := a.Download.Get(); d != nil {
							return shellDownloadProgress(d)
						}
						return 0
					}).Label("下载进度").Style(s.Width(72), s.Shrink(0))
					mgo.Button(func() string {
						if d := a.Download.Get(); d != nil && d.Canceling {
							return "取消中…"
						}
						return "取消"
					}).Tooltip("取消当前下载").
						Disabled(func() bool {
							d := a.Download.Get()
							return d == nil || d.Canceling
						}).
						OnClick(a.CancelDownload).
						Style(
							s.NoWrap(true), s.Shrink(0), s.Height(20), s.Padding(0, 7), s.Radius(5),
							s.Background(s.Transparent), s.BorderWidth(0),
							s.Hover(s.Background(colNavHover)), s.Pressed(s.Background(colNavPressed)),
						)
				})
			})
		})
	})
}

func shellConnectionStatusText(a *app.App) string {
	switch a.Phase.Get() {
	case app.PhaseConnecting:
		return "连接中…"
	case app.PhaseDisconnecting:
		return "正在断开…"
	case app.PhaseConnected:
		p := a.ActiveProfile.Get()
		if p == nil {
			return "已连接 · 只读"
		}
		host := p.Host
		if strings.Contains(host, ":") && !strings.HasPrefix(host, "[") {
			host = "[" + host + "]"
		}
		return fmt.Sprintf("已连接 %s@%s:%d · 只读", p.Username, host, p.Port)
	default:
		if a.Dropped.Get() {
			return "已断开"
		}
		return "未连接"
	}
}

func shellCountsText(a *app.App, tab *app.BrowserTab) string {
	if a.Phase.Get() != app.PhaseConnected {
		return ""
	}
	switch tab.NavPhase.Get() {
	case app.NavReady, app.NavLoading:
	default:
		return ""
	}
	s := fmt.Sprintf("%d 项", len(tab.Entries.Get()))
	if n := len(tab.Selected.Keys()); n > 0 {
		s += fmt.Sprintf(" · 已选 %d 项", n)
	}
	return s
}

func shellDownloadAmount(d *app.DownloadState) string {
	written := app.FormatSize(d.Written, false)
	if d.UnknownTotal || d.Total <= 0 {
		return written + " / 未知大小"
	}
	return written + " / " + app.FormatSize(d.Total, false)
}

// shellEllipsizeMiddle shortens a long file name while keeping both the
// beginning and the extension visible. The full name is still available as
// the tooltip.
func shellEllipsizeMiddle(text string, maxRunes int) string {
	runes := []rune(text)
	if len(runes) <= maxRunes || maxRunes < 3 {
		return text
	}
	head := (maxRunes - 1) / 2
	tail := maxRunes - 1 - head
	return string(runes[:head]) + "…" + string(runes[len(runes)-tail:])
}

func shellDownloadProgress(d *app.DownloadState) float64 {
	if d.UnknownTotal {
		return -1
	}
	if d.Total <= 0 {
		if d.Written > 0 {
			return 1
		}
		return 0
	}
	ratio := float64(d.Written) / float64(d.Total)
	if ratio < 0 {
		return 0
	}
	if ratio > 1 {
		return 1
	}
	return ratio
}
