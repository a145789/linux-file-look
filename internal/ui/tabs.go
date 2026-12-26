package ui

import (
	"path"

	s "github.com/egoist/mygo/style"
	mgo "github.com/egoist/mygo/ui"

	"linux-file-look/internal/app"
)

var (
	styleTabStrip = s.Of(
		s.Width(s.Fill), s.Height(36), s.Padding(0, 6), s.Gap(4), s.NoShrink(true),
		s.Align(s.Center), s.Background(colNavPane),
		s.BorderWidth(0, 0, 1, 0), s.BorderColor(colDivider),
	)
	styleTab = s.Of(
		s.Height(30), s.Padding(0, 5, 0, 9), s.Gap(6), s.NoShrink(true),
		s.Align(s.Center), s.Justify(s.Start), s.Radius(7),
		s.Background(s.Transparent), s.BorderWidth(0),
		s.Hover(s.Background(colNavHover)), s.Pressed(s.Background(colNavPressed)),
	)
	styleNewTabButton = s.Of(
		s.Width(28), s.Height(28), s.Padding(0), s.Gap(0), s.Shrink(0),
		s.Align(s.Center), s.Justify(s.Center), s.Radius(6),
		s.Background(s.Transparent), s.BorderWidth(0),
		s.Hover(s.Background(colNavHover)), s.Pressed(s.Background(colNavPressed)),
	)
	styleTabCloseButton = s.Of(
		s.Width(18), s.Height(18), s.Padding(0), s.Gap(0), s.Shrink(0),
		s.Align(s.Center), s.Justify(s.Center), s.Radius(4),
		s.Background(s.Transparent),
		s.Hover(s.Background(colNavPressed)),
	)
	styleTabActive = s.Of(
		s.Background(colTabActive), s.TextColor(s.Palette.Text),
		s.FontWeight(s.Medium),
		s.Hover(s.Background(colTabActive)),
	)
	styleTabInactive = s.Of(s.TextColor(s.Palette.TextMuted))
)

// tabTitle returns the short title of a tab: the base name of its current
// remote directory, or a neutral label before it has navigated.
func tabTitle(t *app.BrowserTab) string {
	if t == nil {
		return "新标签页"
	}
	p := t.CurrentPath.Get()
	return tabTitleForPath(p)
}

func tabTitleForPath(p string) string {
	if p == "" {
		return "新标签页"
	}
	if p == "/" {
		return "/"
	}
	base := path.Base(p)
	if base == "" || base == "." || base == "/" {
		return p
	}
	return base
}

// tabPathTooltip returns the full remote path as the tab's tooltip.
func tabPathTooltip(t *app.BrowserTab) string {
	if t == nil {
		return ""
	}
	p := t.CurrentPath.Get()
	if p == "" {
		return "新标签页"
	}
	return p
}

func browserWindowTitleFor(t *app.BrowserTab) string {
	if t == nil {
		return "Linux File Look"
	}
	p := t.CurrentPath.Get()
	if p == "" {
		return "Linux File Look"
	}
	return tabTitleForPath(p) + " — Linux File Look"
}

// browserTabBar is the Explorer-style tab strip: one tab per browser tab,
// a close button on each tab, a "+" button for a new tab, drag to reorder
// within the strip, drag a tab out of the window to open it in a new browser
// window, and a per-tab context menu for copying, moving and closing tabs.
func browserTabBar(a *app.App, win *app.BrowserWindow, activeTab *mgo.Memo[*app.BrowserTab], mgr *windowManager) {
	var strip mgo.Element
	mgo.Row().Ref(&strip).Style(styleTabStrip).Children(func() {
		// TabsBase adds its List to the current parent, so it must be made
		// inside this row (not before it).
		tabs := mgo.TabsBase(win.Active)
		tabs.Reorder(func(from, to int) {
			win.MoveTab(from, to)
		})
		tabs.OnClose(func(i int) {
			mgr.closeTab(win, i)
		})
		// The list is only as wide as its tabs, so "+" sits right beside the
		// last one instead of at the far end of the strip. When the tabs no
		// longer fit, the list gives up width (TabsBase's row is NoShrink by
		// default) and scrolls sideways, while "+" keeps its 28 DIPs.
		tabs.List.Label("标签页").Style(
			s.NoShrink(false), s.Shrink(1), s.MinWidth(0), s.Height(s.Fill),
			s.Direction(s.Horizontal), s.Gap(2), s.Align(s.Center),
			s.Overflow(s.ScrollX),
		).Children(func() {
			mgo.For(win.Tabs, func(t *app.BrowserTab) string { return t.ID }, func(t *app.BrowserTab) {
				tab := t
				tabEl := tabs.Tab().
					Label(func() string { return tabTitle(tab) }).
					Tooltip(func() string { return tabPathTooltip(tab) }).
					Style(styleTab, s.Dynamic(func() s.Attr {
						if activeTab.Get() == tab {
							return styleTabActive
						}
						return styleTabInactive
					})).
					ContextMenu(tabMenuBuilder(a, win, tab, mgr)).
					OnPointer(func(ev mgo.PointerEvent) {
						if ev.Kind == mgo.PointerRelease && ev.Button == 2 {
							tabs := win.Tabs.Peek()
							for i, item := range tabs {
								if item == tab {
									mgr.closeTab(win, i)
									return
								}
							}
						}
					}).
					OnDragMissed(func(at mgo.Point) {
						// The list ends at the last tab, so a drop just past it
						// lands on "+" or on the strip's empty tail. Inside
						// the strip that still means "behind the last tab";
						// only a drop elsewhere tears the tab into a window.
						if strip.Bounds().Contains(at) {
							mgr.moveTabToEnd(win, tab)
							return
						}
						mgr.detachTab(win, tab, at)
					}).
					Children(func() {
						mgo.Icon(icoFolderOutline).Style(
							s.FontSize(15), s.NoShrink(true), s.TextColor(s.Palette.Accent),
						)
						mgo.Text(func() string { return tabTitle(tab) }).Style(
							s.Grow(1), s.MinWidth(30), s.MaxWidth(170),
							s.NoWrap(true), s.SingleLine(true), s.FontSize(13),
						)
						tabs.CloseButton().
							Tooltip("关闭标签页").
							Style(styleTabCloseButton).
							Children(func() {
								mgo.Icon(icoClose).Style(s.FontSize(11), s.NoShrink(true))
							})
					})
				// With more tabs than fit, adding one appends the chosen tab
				// past the right edge: bring it into the list's viewport so
				// the new tab (and its close button) is visible at once.
				mgo.Watch(func() bool { return activeTab.Get() == tab }, func(active, _ bool) {
					if active {
						tabEl.ScrollIntoView(mgo.ScrollIntoViewOptions{NearestContainer: true})
					}
				})
			})
		})

		mgo.Button("").Label("新建标签页").Tooltip("新建标签页（Ctrl+T）").
			OnClick(func() { win.AddTab() }).
			Style(styleNewTabButton).Children(func() {
			mgo.Icon(icoPlus).Style(s.FontSize(15), s.NoShrink(true))
		})
	})
}

// browserShortcuts installs the window-local tab and navigation shortcuts of
// one browser window. Ctrl+T adds a tab; Ctrl+W closes the active tab.
// Alt+Left/Right/Up and F5 navigate the active tab, but only while connected
// and only when the window has a live active tab (so they never act on a
// stale or closed tab).
func browserShortcuts(a *app.App, win *app.BrowserWindow, mgr *windowManager) {
	mgo.Shortcut(mgo.Ctrl, mgo.KeyT, func() {
		win.AddTab()
	})
	mgo.Shortcut(mgo.Ctrl, mgo.KeyW, func() {
		i := win.Active.Peek()
		if i >= 0 && i < len(win.Tabs.Peek()) {
			mgr.closeTab(win, i)
		}
	})
	navTab := func() *app.BrowserTab {
		if a == nil || a.Phase.Peek() != app.PhaseConnected {
			return nil
		}
		tab := win.ActiveTabPeek()
		if tab == nil || tab.Closed() {
			return nil
		}
		return tab
	}
	mgo.Shortcut(mgo.Alt, mgo.KeyLeft, func() {
		if tab := navTab(); tab != nil {
			tab.Back()
		}
	})
	mgo.Shortcut(mgo.Alt, mgo.KeyRight, func() {
		if tab := navTab(); tab != nil {
			tab.Forward()
		}
	})
	mgo.Shortcut(0, mgo.KeyBack, func() {
		if tab := navTab(); tab != nil {
			tab.Back()
		}
	})
	mgo.Shortcut(0, mgo.KeyForward, func() {
		if tab := navTab(); tab != nil {
			tab.Forward()
		}
	})
	mgo.Shortcut(mgo.Alt, mgo.KeyUp, func() {
		if tab := navTab(); tab != nil {
			tab.Up()
		}
	})
	mgo.Shortcut(0, mgo.KeyF5, func() {
		if tab := navTab(); tab != nil {
			tab.Refresh()
		}
	})
	mgo.Shortcut(mgo.Ctrl, mgo.KeyF, func() {
		if tab := navTab(); tab != nil {
			tab.FocusFilter()
		}
	})
	mgo.Shortcut(mgo.Ctrl|mgo.Shift, mgo.KeyC, func() {
		if tab := navTab(); tab != nil {
			copySelectedPaths(a, tab)
		}
	})
	mgo.Shortcut(mgo.Ctrl, mgo.KeyH, func() {
		a.SetShowHidden(!a.ShowHidden.Peek())
	})
	mgo.Shortcut(mgo.Ctrl|mgo.Shift, mgo.KeyT, func() {
		win.ReopenClosedTab()
	})
	cycleTab := func(delta int) {
		tabs := win.Tabs.Peek()
		if len(tabs) <= 1 {
			return
		}
		cur := win.Active.Peek()
		next := (cur + delta + len(tabs)) % len(tabs)
		win.Active.Set(next)
	}
	mgo.Shortcut(mgo.Ctrl, mgo.KeyTab, func() { cycleTab(1) })
	mgo.Shortcut(mgo.Ctrl|mgo.Shift, mgo.KeyTab, func() { cycleTab(-1) })
	for i := 1; i <= 9; i++ {
		idx := i
		key := mgo.Key1 + mgo.Key(i-1)
		mgo.Shortcut(mgo.Ctrl, key, func() {
			tabs := win.Tabs.Peek()
			if len(tabs) == 0 {
				return
			}
			if idx == 9 {
				win.Active.Set(len(tabs) - 1)
				return
			}
			if idx-1 < len(tabs) {
				win.Active.Set(idx - 1)
			}
		})
	}
}
