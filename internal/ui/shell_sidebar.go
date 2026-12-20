package ui

import (
	"fmt"

	s "github.com/egoist/mygo/style"
	mgo "github.com/egoist/mygo/ui"

	"linux-file-look/internal/app"
	"linux-file-look/internal/config"
)

// shellSidebar is the compact navigation pane: places first, then Quick
// Access and saved connections in one scrolling region, with connection
// management anchored at the bottom. Navigation commands act on the active
// tab.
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
		// Quick Access and the saved connections share one scrolling pane so
		// any number of pinned directories stays reachable without pushing
		// the profile list or 管理连接… out of the window.
		mgo.ScrollView().Style(s.Grow(1), s.MinHeight(0), s.Width(s.Fill)).Children(func() {
			shellQuickAccessSection(a, tab)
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
