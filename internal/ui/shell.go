package ui

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/egoist/mygo"
	s "github.com/egoist/mygo/style"
	mgo "github.com/egoist/mygo/ui"

	"linux-file-look/internal/app"
	"linux-file-look/internal/config"
	"linux-file-look/internal/remote"
)

// Root returns the view function for Linux File Look's main window.
//
// The view runs once as the window opens and builds the whole shell from
// MyGo's default controls. What changes afterwards is driven by bindings,
// mgo.Show / mgo.For / mgo.DynamicOn and watches; every command goes through
// the app model, never to SFTP directly.
func Root(a *app.App) func() {
	return func() {
		c := mgo.Current()
		a.Attach(c.Post, c.After)

		ctrl := newPreviewController(a)
		connUI := newConnectionUI(a)
		mgo.OnCleanup(func() {
			ctrl.Close()
			a.Shutdown()
		})
		connUI.Dialogs()

		// Mirror the table's selection into the app. The app's Selected set is
		// the single source of truth; the watch only reports changes.
		var lastSelection []string
		mgo.WatchFunc(func() []string {
			keys := a.Selected.Keys()
			slices.Sort(keys)
			return keys
		}, func(keys, _ []string) {
			if lastSelection != nil && slices.Equal(keys, lastSelection) {
				return
			}
			lastSelection = slices.Clone(keys)
			a.SelectionChanged(keys)
		}, slices.Equal)

		// Persist the table's column order and widths as the user changes
		// them. The first run only observes the layout loaded from config;
		// saving then would rewrite config.json without a user change.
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

		// Window-wide shortcuts. Text fields take Enter and Escape themselves;
		// MyGo holds shortcuts outside an open modal dialog.
		mgo.Shortcut(mgo.Alt, mgo.KeyLeft, a.Back)
		mgo.Shortcut(mgo.Alt, mgo.KeyRight, a.Forward)
		mgo.Shortcut(mgo.Alt, mgo.KeyUp, a.Up)
		mgo.Shortcut(0, mgo.KeyF5, a.Refresh)
		mgo.Shortcut(0, mgo.KeyEscape, func() {
			if ctrl.Fullscreen.Peek() {
				ctrl.ExitFullscreen()
			}
		})

		// Width of the preview pane (the split's measured second pane). Kept
		// outside the Show branches so entering and leaving full screen keeps
		// the width the user dragged.
		splitWidth := mgo.NewSignal[float32](420)

		mgo.Show(ctrl.Fullscreen, func() {
			// Full screen shows only the preview pane; its own controls
			// (including leave full screen) live in previewPane, and Escape
			// is handled by the shortcut above.
			previewPane(a, ctrl)
		}, func() {
			mgo.Column().Style(s.Width(s.Fill), s.Height(s.Fill)).Children(func() {
				shellBanner(a)
				shellToolbar(a, connUI)
				mgo.Row().Style(
					s.Width(s.Fill), s.Grow(1), s.MinHeight(0), s.Align(s.Stretch),
				).Children(func() {
					shellSidebar(a, connUI)
					mgo.Split(splitWidth, func() {
						shellListPane(a, connUI)
					}, func() {
						previewPane(a, ctrl)
					}).
						Second().
						Collapsed(func() bool { return !a.PreviewVisible.Get() }).
						Reset(420).
						Limits(mgo.SplitLimits{FirstMin: 160, SecondMin: 260, SecondMax: 560}).
						Style(s.Grow(1), s.Height(s.Fill))
				})
				shellStatusBar(a)
			})
		})
	}
}

// startDownloadDialog asks for a local destination with the native Save dialog
// and then starts downloading the single selected ordinary file.
//
// The native dialog blocks until the user answers, so it runs on its own
// goroutine; the result returns to the UI thread through the window context.
func startDownloadDialog(a *app.App) {
	entry, ok := a.DownloadCandidate()
	if !ok {
		return
	}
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
			// StartDownload re-checks the connection, selection and running
			// download; failures are reported through the app's banner.
			_ = a.StartDownload(path)
		})
	}()
}

// copySelectedPaths writes the selected remote absolute paths to the system
// clipboard, one per line, and shows a short toast.
func copySelectedPaths(a *app.App) {
	paths := a.SelectedPaths()
	if len(paths) == 0 {
		return
	}
	mygo.Clipboard.WriteText(strings.Join(paths, "\n"))
	mgo.Current().Toast("已复制远程路径")
}

// shellBanner shows the app's current message above the toolbar. It takes no
// room when the banner is nil, so it never covers the controls below.
func shellBanner(a *app.App) {
	mgo.DynamicOn(func() *app.Banner { return a.Banner.Get() }, func(b *app.Banner) {
		if b == nil {
			return
		}
		kindColor := shellBannerColor(b.Kind)
		mgo.Row().Role(mgo.RoleAlert).Label("通知横幅").Style(
			s.Width(s.Fill), s.Padding(10, 8), s.Gap(8), s.Align(s.Center),
			s.Background(s.Palette.Surface),
			s.BorderWidth(0, 0, 1, 0), s.BorderColor(s.Palette.Border),
		).Children(func() {
			mgo.Text("●").Style(s.TextColor(kindColor), s.NoWrap(true))
			mgo.Text(shellBannerKindLabel(b.Kind)).
				Style(s.TextColor(kindColor), s.FontWeight(s.Bold), s.NoWrap(true))
			mgo.Text(b.Message).Style(s.Grow(1), s.LineHeight(1.35)).Tooltip(b.Message)
			switch b.Action {
			case app.ActionReconnect:
				mgo.PrimaryButton("重连").Tooltip("使用同一连接资料重新连接").
					OnClick(a.RunBannerAction).Style(s.NoWrap(true), s.Shrink(0))
			case app.ActionRetryConnect:
				mgo.PrimaryButton("重试").Tooltip("使用刚才的连接资料重试").
					OnClick(a.RunBannerAction).Style(s.NoWrap(true), s.Shrink(0))
			}
			mgo.Button("关闭").Tooltip("关闭此通知").
				OnClick(a.DismissBanner).Style(s.NoWrap(true), s.Shrink(0))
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

func shellBannerColor(kind app.BannerKind) s.Color {
	switch kind {
	case app.BannerError:
		return s.Palette.Danger
	case app.BannerWarning, app.BannerDisconnected:
		return s.Palette.Warning
	case app.BannerSuccess:
		return s.Palette.Success
	case app.BannerInfo:
		return s.Palette.Accent
	default:
		return s.Palette.Text
	}
}

// shellCrumbKey is what the breadcrumb row redraws for: the connection state
// and the committed remote path.
type shellCrumbKey struct {
	connected bool
	path      string
}

// shellToolbar builds the navigation toolbar, the editable address area and
// the error line under it. Address editing state is local to this component.
func shellToolbar(a *app.App, connUI *connectionUI) {
	editing := mgo.NewSignal(false)
	draft := mgo.NewSignal("")
	editErr := mgo.NewSignal("")
	var addressInput *mgo.TextInputElement

	submit := func() {
		if err := a.OpenAddress(draft.Peek()); err != nil {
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
		draft.Set(a.CurrentPath.Peek())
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

	// Ctrl+L works from anywhere in the normal (non-full-screen) shell,
	// including while a text field has focus.
	mgo.Shortcut(mgo.Ctrl, mgo.KeyL, startEdit)

	mgo.Row().Style(
		s.Width(s.Fill), s.Padding(8, 6), s.Gap(6), s.Align(s.Center),
		s.Background(s.Palette.Background),
		s.BorderWidth(0, 0, 1, 0), s.BorderColor(s.Palette.Border),
	).Children(func() {
		nav := func(text, label, tip string, disabled func() bool, click func()) {
			mgo.Button(text).Label(label).Tooltip(tip).Disabled(disabled).OnClick(click).
				Style(s.NoWrap(true), s.Shrink(0))
		}
		nav("← 后退", "后退", "后退（Alt+←）", func() bool {
			return a.Phase.Get() != app.PhaseConnected || !a.CanBack.Get()
		}, a.Back)
		nav("→ 前进", "前进", "前进（Alt+→）", func() bool {
			return a.Phase.Get() != app.PhaseConnected || !a.CanForward.Get()
		}, a.Forward)
		nav("↑ 上一级", "上一级", "上一级（Alt+↑）", func() bool {
			if a.Phase.Get() != app.PhaseConnected {
				return true
			}
			p := a.CurrentPath.Get()
			return p == "" || p == "/"
		}, a.Up)
		nav("刷新", "刷新", "刷新当前目录（F5）", func() bool {
			return a.Phase.Get() != app.PhaseConnected || a.CurrentPath.Get() == ""
		}, a.Refresh)

		// Address area: clicking the row (or its blank space) enters editing;
		// buttons inside it take their own clicks and do not trigger the row.
		mgo.Row().Label("地址栏").
			Tooltip("点击地址栏或按 Ctrl+L，输入远程绝对路径").
			OnClick(startEdit).
			Style(
				s.Grow(1), s.Basis(0), s.MinWidth(100), s.MinHeight(32),
				s.Align(s.Center), s.Padding(0, 6),
				s.Background(s.Palette.Surface),
				s.BorderWidth(1), s.BorderColor(s.Palette.Border), s.Radius(6),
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
				input.Style(s.Width(s.Fill), s.MinWidth(0))
				addressInput = input
			}, func() {
				mgo.Row().Style(
					s.Width(s.Fill), s.Overflow(s.Clip), s.Align(s.Center), s.Gap(2),
				).Children(func() {
					mgo.DynamicOn(func() shellCrumbKey {
						return shellCrumbKey{
							connected: a.Phase.Get() == app.PhaseConnected,
							path:      a.CurrentPath.Get(),
						}
					}, func(k shellCrumbKey) {
						if !k.connected {
							mgo.Text("未连接").Style(s.TextColor(s.Palette.TextMuted), s.NoWrap(true))
							return
						}
						for i, crumb := range app.Breadcrumbs(k.path) {
							if i > 0 {
								mgo.Text("›").Style(s.TextColor(s.Palette.TextMuted), s.NoWrap(true))
							}
							target := crumb.Path
							mgo.Button(crumb.Label).Tooltip(target).
								OnClick(func() { a.NavigateTo(target) }).
								Style(s.NoWrap(true), s.Shrink(0))
						}
					})
				})
			})
		})

		mgo.Button("隐藏文件").Checked(func() bool { return a.ShowHidden.Get() }).
			Tooltip("显示或隐藏以 . 开头的文件").
			OnClick(func() { a.SetShowHidden(!a.ShowHidden.Peek()) }).
			Style(s.NoWrap(true), s.Shrink(0))
		mgo.Button("预览").Checked(func() bool { return a.PreviewVisible.Get() }).
			Tooltip("显示或隐藏预览窗").
			OnClick(a.TogglePreviewVisible).
			Style(s.NoWrap(true), s.Shrink(0))
		mgo.Button("下载").Disabled(func() bool { return !a.CanDownload() }).
			Tooltip("下载当前选中的单个文件到本地").
			OnClick(func() { startDownloadDialog(a) }).
			Style(s.NoWrap(true), s.Shrink(0))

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
		mgo.Button(connectText).Label(connectText).Tooltip(connectTip).
			Disabled(func() bool { return a.Phase.Get() == app.PhaseDisconnecting }).
			OnClick(func() {
				switch a.Phase.Peek() {
				case app.PhaseConnected, app.PhaseConnecting:
					a.Disconnect()
				case app.PhaseDisconnected:
					connUI.Open.Set(true)
				}
			}).
			Style(s.NoWrap(true), s.Shrink(0))
	})

	// Inline error under the toolbar: the input stays mounted with its text.
	mgo.Show(func() bool { return editErr.Get() != "" }, func() {
		mgo.Row().Style(
			s.Width(s.Fill), s.Padding(8, 4), s.Background(s.Palette.Surface),
			s.BorderWidth(0, 0, 1, 0), s.BorderColor(s.Palette.Border),
		).Children(func() {
			mgo.Text(editErr).Style(s.TextColor(s.Palette.Danger), s.LineHeight(1.35))
		})
	})
}

// shellSidebar is the fixed-width connections column: profiles, shortcuts to
// the remote home and root directories, and the connection manager entry.
func shellSidebar(a *app.App, connUI *connectionUI) {
	mgo.Column().Style(
		s.Width(200), s.Shrink(0), s.Height(s.Fill),
		s.Background(s.Palette.Surface),
		s.BorderWidth(0, 1, 0, 0), s.BorderColor(s.Palette.Border),
		s.Padding(8), s.Gap(6),
	).Children(func() {
		mgo.Text("连接").Style(s.FontWeight(s.Bold))

		mgo.ScrollView().Style(s.Grow(1), s.MinHeight(0), s.Width(s.Fill)).Children(func() {
			mgo.Show(func() bool { return len(a.Profiles.Get()) == 0 }, func() {
				mgo.Text("还没有保存的连接").Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
			})
			mgo.For(a.Profiles, func(p config.Connection) string { return p.ID }, func(p config.Connection) {
				profile := p
				label := func() string {
					name := config.DisplayName(profile)
					if active := a.ActiveProfile.Get(); active != nil && active.ID == profile.ID {
						return "● " + name
					}
					return "○ " + name
				}
				mgo.Text(label).Tooltip(func() string { return config.DisplayName(profile) }).Style(
					s.Width(s.Fill), s.Padding(4, 4), s.NoWrap(true), s.SingleLine(true),
				)
			})
		})

		connectedDisabled := func() bool { return a.Phase.Get() != app.PhaseConnected }
		mgo.Button("家目录").Tooltip("前往远程家目录").Disabled(connectedDisabled).
			OnClick(a.GoHome).Style(s.Width(s.Fill), s.NoWrap(true))
		mgo.Button("根目录 /").Tooltip("前往远程根目录 /").Disabled(connectedDisabled).
			OnClick(a.GoRoot).Style(s.Width(s.Fill), s.NoWrap(true))
		mgo.Button("管理连接…").
			Tooltip(func() string {
				if a.Phase.Get() != app.PhaseDisconnected {
					return "请先断开当前连接，再管理连接"
				}
				return "新建、编辑或删除已保存的连接"
			}).
			Disabled(func() bool { return a.Phase.Get() != app.PhaseDisconnected }).
			OnClick(func() { connUI.Open.Set(true) }).
			Style(s.Width(s.Fill), s.NoWrap(true))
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

// shellListPane is the middle pane: one state driven by the connection phase,
// the navigation phase and whether the folder is empty. The context menu on
// the pane covers its blank areas; the table's cells have the same menu.
func shellListPane(a *app.App, connUI *connectionUI) {
	// Sort order lives beside the list pane, not inside the table: refreshing a
	// folder or leaving and returning through loading keeps the chosen order.
	order := mgo.NewSignal(app.DefaultSortOrder())
	mgo.Column().Style(
		s.Width(s.Fill), s.Height(s.Fill),
		s.Background(s.Palette.Background),
	).ContextMenu(shellMenuBuilder(a, connUI, nil)).Children(func() {
		mgo.DynamicOn(func() shellListState {
			st := shellListState{phase: a.Phase.Get()}
			switch st.phase {
			case app.PhaseConnected:
				st.nav = a.NavPhase.Get()
				if st.nav == app.NavReady {
					st.empty = len(a.Entries.Get()) == 0
				}
			case app.PhaseDisconnected:
				st.retry = a.RetryAvailable.Get() || a.Dropped.Get()
			}
			return st
		}, func(st shellListState) {
			switch st.phase {
			case app.PhaseConnecting:
				shellBusyPane("正在连接…")
			case app.PhaseDisconnecting:
				shellBusyPane("正在断开…")
			case app.PhaseConnected:
				switch st.nav {
				case app.NavError:
					shellNavErrorPane(a)
				case app.NavReady:
					if st.empty {
						shellMessagePane("此文件夹为空")
					} else {
						shellFileTable(a, connUI, order)
					}
				default:
					// Idle and Loading: never keep the old folder's rows.
					shellBusyPane("正在加载…")
				}
			default:
				shellDisconnectedPane(a, connUI, st.retry)
			}
		})
	})
}

func shellBusyPane(text string) {
	mgo.Column().Style(
		s.Width(s.Fill), s.Height(s.Fill), s.Align(s.Center), s.Justify(s.Center),
		s.Gap(10), s.Padding(16),
	).Children(func() {
		mgo.Spinner()
		mgo.Text(text).Style(s.TextColor(s.Palette.TextMuted), s.TextAlign(s.Center))
	})
}

func shellMessagePane(text string) {
	mgo.Column().Style(
		s.Width(s.Fill), s.Height(s.Fill), s.Align(s.Center), s.Justify(s.Center), s.Padding(16),
	).Children(func() {
		mgo.Text(text).Style(s.TextColor(s.Palette.TextMuted), s.TextAlign(s.Center))
	})
}

func shellDisconnectedPane(a *app.App, connUI *connectionUI, retry bool) {
	mgo.Column().Style(
		s.Width(s.Fill), s.Height(s.Fill), s.Align(s.Center), s.Justify(s.Center),
		s.Gap(12), s.Padding(20),
	).Children(func() {
		mgo.Box().Style(s.Width(s.Fill)).Children(func() {
			mgo.Text("连接到 Linux 主机后，可在这里只读浏览远程文件。").
				Style(s.TextColor(s.Palette.TextMuted), s.TextAlign(s.Center), s.LineHeight(1.4))
		})
		mgo.Row().Style(s.Gap(8), s.Justify(s.Center), s.Wrap(true)).Children(func() {
			if retry {
				mgo.PrimaryButton("重连").Tooltip("使用同一连接资料重新连接").
					OnClick(func() { _ = a.Reconnect() })
				mgo.Button("管理连接…").Tooltip("新建、编辑或删除已保存的连接").
					OnClick(func() { connUI.Open.Set(true) })
			} else {
				mgo.PrimaryButton("新建连接").Tooltip("添加一个 SSH/SFTP 连接").
					OnClick(func() { connUI.Open.Set(true) })
			}
		})
	})
}

func shellNavErrorPane(a *app.App) {
	mgo.Column().Style(
		s.Width(s.Fill), s.Height(s.Fill), s.Align(s.Center), s.Justify(s.Center),
		s.Gap(10), s.Padding(20),
	).Children(func() {
		mgo.Text("无法加载此文件夹").Style(s.FontWeight(s.Bold))
		mgo.Box().Style(s.Width(s.Fill)).Children(func() {
			mgo.Text(a.NavError).Style(s.TextColor(s.Palette.Danger), s.TextAlign(s.Center), s.LineHeight(1.4))
		})
		mgo.Button("重试").Tooltip("重新加载当前目录").OnClick(a.Refresh)
	})
}

// shellFileTable is the virtualized details table for the current folder.
func shellFileTable(a *app.App, connUI *connectionUI, order *mgo.Signal[mgo.SortOrder]) {
	sorted := mgo.NewMemoFunc(func() []remote.Entry {
		return app.SortEntries(a.Entries.Get(), order.Get())
	}, slices.Equal)

	cols := []mgo.TableColumn{
		{ID: "name", Title: "名称", Width: 0, MinWidth: 140, Sortable: true},
		{ID: "modified", Title: "修改时间", Width: 150, MinWidth: 110, Sortable: true},
		{ID: "type", Title: "类型", Width: 96, MinWidth: 64, Sortable: true},
		{ID: "size", Title: "大小", Width: 88, MinWidth: 64, Align: s.End, Sortable: true},
	}

	cell := func(e remote.Entry, col int) {
		switch col {
		case 0:
			prefix := "  "
			switch {
			case e.IsDir:
				prefix = "▸ "
			case e.IsSymlink:
				prefix = "↪ "
			}
			mgo.Text(prefix+e.Name).Tooltip(e.Name).
				Style(s.NoWrap(true), s.SingleLine(true))
		case 1:
			mgo.Text(app.FormatModified(e.ModTime)).Style(s.NoWrap(true))
		case 2:
			mgo.Text(app.EntryTypeLabel(e)).Style(s.NoWrap(true))
		case 3:
			mgo.Text(app.FormatSize(e.Size, e.IsDir)).Style(s.NoWrap(true))
		}
	}

	mgo.Table(sorted, func(e remote.Entry) string { return e.Path }, cols, cell).
		Sort(order).
		SelectMany(a.Selected).
		Columns(a.TableLayout).
		RowLabel(func(e remote.Entry) string { return e.Name }).
		Label("文件列表").
		OnActivate(a.ActivateEntry).
		CellMenu(func(m *mgo.Menu, e remote.Entry, col int) {
			entry := e
			shellMenuBuilder(a, connUI, &entry)(m)
		}).
		HeaderMenu(func(m *mgo.Menu, col int) {
			shellMenuBuilder(a, connUI, nil)(m)
		}).
		Style(s.Width(s.Fill), s.Height(s.Fill))
}

// shellMenuBuilder returns the context-menu builder shared by table cells and
// blank areas of the list pane. target is the entry under the pointer for a
// cell menu, or nil for the pane itself. State is read with Peek when the menu
// opens, as menus do not follow signals while they show.
func shellMenuBuilder(a *app.App, connUI *connectionUI, target *remote.Entry) func(m *mgo.Menu) {
	return func(m *mgo.Menu) {
		phase := a.Phase.Peek()
		nav := a.NavPhase.Peek()
		connected := phase == app.PhaseConnected

		entry := remote.Entry{}
		hasTarget := false
		if target != nil {
			entry, hasTarget = *target, true
		} else if connected && nav == app.NavReady {
			keys := a.Selected.PeekKeys()
			if len(keys) == 1 {
				for _, e := range a.Entries.Peek() {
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
					a.ActivateEntry(entry)
				}
			})

		m.Item("下载到本地…").
			Disabled(!a.CanDownload()).
			OnClick(func() { startDownloadDialog(a) })

		m.Item("复制远程路径").
			Disabled(!connected || len(a.Selected.PeekKeys()) == 0).
			OnClick(func() { copySelectedPaths(a) })

		m.Item("刷新").
			Disabled(!connected).
			OnClick(a.Refresh)

		m.Item("隐藏文件").
			Checked(a.ShowHidden.Peek()).
			OnClick(func() { a.SetShowHidden(!a.ShowHidden.Peek()) })

		previewVisible := a.PreviewVisible.Peek()
		previewLabel := "显示预览窗"
		if previewVisible {
			previewLabel = "隐藏预览窗"
		}
		m.Item(previewLabel).Checked(previewVisible).OnClick(a.TogglePreviewVisible)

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

// shellStatusBar is the bottom line: connection state at the start, item and
// selection counts in the middle, and the active download at the end.
func shellStatusBar(a *app.App) {
	mgo.Row().Style(
		s.Width(s.Fill), s.Padding(8, 4), s.Gap(10), s.Align(s.Center),
		s.Background(s.Palette.Surface),
		s.BorderWidth(1, 0, 0, 0), s.BorderColor(s.Palette.Border),
		s.FontSize(12),
	).Children(func() {
		mgo.Text(func() string { return shellConnectionStatusText(a) }).
			Tooltip(func() string { return shellConnectionStatusText(a) }).
			Style(s.NoWrap(true), s.SingleLine(true), s.MaxWidth(260), s.TextColor(s.Palette.TextMuted))
		mgo.Text(func() string { return shellCountsText(a) }).
			Style(s.NoWrap(true), s.TextColor(s.Palette.TextMuted))
		mgo.Row().Style(s.Grow(1), s.Justify(s.End), s.Align(s.Center), s.Gap(8)).Children(func() {
			mgo.Show(func() bool { return a.Download.Get() != nil }, func() {
				mgo.Text(func() string {
					if d := a.Download.Get(); d != nil {
						return d.Name
					}
					return ""
				}).Style(s.NoWrap(true), s.SingleLine(true), s.MaxWidth(120)).
					Tooltip(func() string {
						if d := a.Download.Get(); d != nil {
							return d.Dest
						}
						return ""
					})
				mgo.Text(func() string {
					if d := a.Download.Get(); d != nil {
						return shellDownloadAmount(d)
					}
					return ""
				}).Style(s.NoWrap(true))
				mgo.ProgressBar(func() float64 {
					if d := a.Download.Get(); d != nil {
						return shellDownloadProgress(d)
					}
					return 0
				}).Label("下载进度").Style(s.Width(80), s.Shrink(0))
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
					Style(s.NoWrap(true), s.Shrink(0))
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

func shellCountsText(a *app.App) string {
	if a.Phase.Get() != app.PhaseConnected {
		return ""
	}
	switch a.NavPhase.Get() {
	case app.NavReady, app.NavLoading:
	default:
		return ""
	}
	s := fmt.Sprintf("%d 项", len(a.Entries.Get()))
	if n := len(a.Selected.Keys()); n > 0 {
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
