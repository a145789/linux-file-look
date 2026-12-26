package ui

import (
	"fmt"

	s "github.com/egoist/mygo/style"
	mgo "github.com/egoist/mygo/ui"

	"linux-file-look/internal/app"
	"linux-file-look/internal/config"
)

// shellSidebar is the compact navigation pane: places first, then Quick
// Access and saved connections in one scrolling region, with connect,
// connection management and settings anchored together at the bottom.
// Navigation commands act on the window's current active tab; the sidebar is
// built once per window so switching tabs keeps its scroll position and
// element identity.
func shellSidebar(a *app.App, win *app.BrowserWindow, activeTab *mgo.Memo[*app.BrowserTab], connUI *connectionUI, settingsUI *settingsUI) {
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
		navRowButton(icoHome, "家目录", "前往远程家目录", connectedDisabled, func() {
			if tab := win.ActiveTabPeek(); tab != nil {
				tab.GoHome()
			}
		})
		navRowButton(icoDrive, "根目录 /", "前往远程根目录 /", connectedDisabled, func() {
			if tab := win.ActiveTabPeek(); tab != nil {
				tab.GoRoot()
			}
		})

		mgo.Box().Style(s.Width(s.Fill), s.Height(1), s.NoShrink(true), s.Background(colDivider), s.Margin(6, 8))
		// Quick Access and the saved connections share one scrolling pane so
		// any number of pinned directories stays reachable without pushing
		// the profile list or 管理连接… out of the window.
		mgo.ScrollView().Style(s.Grow(1), s.MinHeight(0), s.Width(s.Fill)).Children(func() {
			shellQuickAccessSection(a, win, activeTab)
			sectionLabel("已保存的连接")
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
				rowDisabled := func() bool {
					ph := a.Phase.Get()
					return ph == app.PhaseConnecting || ph == app.PhaseDisconnecting
				}
				rowTip := func() string {
					ph := a.Phase.Get()
					if ph == app.PhaseConnected {
						if active() {
							return summary + "（当前连接）"
						}
						return "点击切换到 " + summary
					}
					return summary
				}
				mgo.Button("").Label(name).Checked(active).
					Tooltip(rowTip).
					Disabled(rowDisabled).
					OnClick(func() { connUI.connectOrOpenProfile(profile) }).
					ContextMenu(func(m *mgo.Menu) {
						ph := a.Phase.Peek()
						isActive := false
						if ap := a.ActiveProfile.Peek(); ap != nil && ap.ID == profile.ID {
							isActive = true
						}
						connectLabel := "连接"
						if ph == app.PhaseConnected && !isActive {
							connectLabel = "切换到此连接"
						}
						m.Item(connectLabel).
							Disabled(ph == app.PhaseConnecting || ph == app.PhaseDisconnecting || (ph == app.PhaseConnected && isActive)).
							OnClick(func() { connUI.connectOrOpenProfile(profile) })
						m.Item("编辑连接…").
							Disabled(ph != app.PhaseDisconnected).
							OnClick(func() { connUI.openProfile(profile) })
					}).
					Style(styleNavRow, s.Dynamic(func() s.Attr {
						if active() {
							return styleAccentActive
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
		sidebarConnectButton(a, connUI)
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
		mgo.Button("").Label("设置").
			Tooltip(func() string {
				switch a.UpdateState.Get().Phase {
				case app.UpdateAvailable:
					return "发现新版本，点击打开设置查看更新"
				case app.UpdateReady:
					return "更新已就绪，点击打开设置重启应用"
				default:
					return "默认连接、缩略图 helper 与软件更新设置"
				}
			}).
			OnClick(func() { settingsUI.Open.Set(true) }).
			Style(styleNavRow).Children(func() {
			mgo.Icon(icoGear).Style(s.FontSize(17), s.NoShrink(true))
			mgo.Text("设置").Style(
				s.Grow(1), s.MinWidth(0), s.NoWrap(true), s.SingleLine(true),
			)
			mgo.Show(func() bool {
				ph := a.UpdateState.Get().Phase
				return ph == app.UpdateAvailable || ph == app.UpdateReady
			}, func() {
				dotColor := func() s.Color {
					if a.UpdateState.Get().Phase == app.UpdateReady {
						return s.Palette.Success
					}
					return s.Palette.Accent
				}
				mgo.Box().Style(
					s.Width(7), s.Height(7), s.Radius(4), s.NoShrink(true),
					s.Background(dotColor),
				).AccessHidden(true)
			})
		})
	})
}

// sidebarConnectButton is the sidebar's connection command. It connects
// through the connection manager when disconnected, cancels an in-progress
// attempt, and disconnects an active session.
func sidebarConnectButton(a *app.App, connUI *connectionUI) {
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
			case app.PhaseConnected:
				connUI.requestDisconnect()
			case app.PhaseConnecting:
				a.Disconnect()
			case app.PhaseDisconnected:
				connUI.Open.Set(true)
			}
		}).Style(styleNavRow, s.Dynamic(func() s.Attr {
		if a.Phase.Get() == app.PhaseDisconnected {
			return styleAccentActive
		}
		return s.Attr{}
	})).Children(func() {
		mgo.Icon(func() *mgo.SVG {
			switch a.Phase.Get() {
			case app.PhaseConnecting:
				return icoClose
			case app.PhaseConnected, app.PhaseDisconnecting:
				return icoPower
			default:
				return icoPlug
			}
		}).Style(s.FontSize(17), s.NoShrink(true))
		mgo.Text(connectText).Style(
			s.Grow(1), s.MinWidth(0), s.NoWrap(true), s.SingleLine(true), s.FontWeight(s.Medium),
		)
	})
}
