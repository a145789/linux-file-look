package ui

import (
	"slices"

	mgo "github.com/egoist/mygo/ui"

	"linux-file-look/internal/app"
)

// tabMenuBuilder returns the context-menu builder for tab in win. Items that
// need another tab or a tab on one side stay visible but disabled when that
// condition does not hold. Actions target the right-clicked tab, whether or
// not it is the active tab.
func tabMenuBuilder(a *app.App, win *app.BrowserWindow, tab *app.BrowserTab, mgr *windowManager) func(*mgo.Menu) {
	return func(m *mgo.Menu) {
		tabs := win.Tabs.Peek()
		idx := slices.Index(tabs, tab)
		exists := idx >= 0

		m.Item("复制标签页").
			Disabled(!exists).
			OnClick(func() { a.DuplicateTab(tab) })
		m.Item("在新窗口打开").
			Disabled(!exists).
			OnClick(func() { mgr.duplicateTabInNewWindow(tab) })
		m.Item("独立窗口打开").
			Disabled(!exists).
			OnClick(func() { mgr.moveTabToNewWindow(win, tab) })

		m.Separator()
		m.Item("关闭其他标签页").
			Disabled(!exists || len(tabs) <= 1).
			OnClick(func() { win.CloseOtherTabs(tab) })
		m.Item("关闭左侧标签页").
			Disabled(!exists || idx <= 0).
			OnClick(func() { win.CloseTabsToLeft(tab) })
		m.Item("关闭右侧标签页").
			Disabled(!exists || idx >= len(tabs)-1).
			OnClick(func() { win.CloseTabsToRight(tab) })
	}
}
