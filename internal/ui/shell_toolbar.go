package ui

import (
	s "github.com/egoist/mygo/style"
	mgo "github.com/egoist/mygo/ui"

	"linux-file-look/internal/app"
)

// shellCrumbKey is what the breadcrumb row redraws for: the connection state
// and the committed remote path.
type shellCrumbKey struct {
	connected bool
	path      string
}

// shellToolbar builds the navigation toolbar, the editable address area and
// the error line under it for one tab. Address editing state is local to this
// component.
func shellToolbar(a *app.App, tab *app.BrowserTab, connUI *connectionUI, thumbUI *thumbnailUI) {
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

	// leaveEdit ends editing without submitting: the uncommitted draft and any
	// error go, and the breadcrumbs show again. The committed path and the
	// history are left alone.
	leaveEdit := func() {
		editing.Set(false)
		draft.Set("")
		editErr.Set("")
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
							leaveEdit()
							return true
						}
						return false
					})
					// Focus leaving the field—Tab, a click on another control,
					// the list or the sidebar, or the window losing the
					// keyboard—cancels editing and restores the breadcrumbs.
					// It runs inside the focus change, so the press that moved
					// the focus still clicks its own target.
					input.OnFocusLeave(leaveEdit)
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
			toolbarCommandButton(icoPhoto, "缩略图", "图片缩略图（可选 helper）设置与缓存",
				func() bool { return a.Phase.Get() != app.PhaseConnected },
				func() { thumbUI.Open.Set(true) })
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
