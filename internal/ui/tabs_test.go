package ui

import (
	"slices"
	"testing"

	mgo "github.com/egoist/mygo/ui"

	"linux-file-look/internal/app"
	"linux-file-look/internal/config"
)

// ---------------------------------------------------------------------------
// Tab helpers
// ---------------------------------------------------------------------------

// tabsInfo returns the accessible tab nodes in tab-strip order.
func tabsInfo(tt *mgo.Tester) []mgo.AccessInfo {
	var out []mgo.AccessInfo
	for _, info := range tt.AccessAll() {
		if info.Role == mgo.RoleTab {
			out = append(out, info)
		}
	}
	return out
}

// tabsTitles returns the visible titles of the tabs in strip order.
func tabsTitles(tt *mgo.Tester) []string {
	var out []string
	for _, info := range tabsInfo(tt) {
		out = append(out, info.Name)
	}
	return out
}

func tabsDebug(tabs []*app.BrowserTab) []string {
	var out []string
	for _, t := range tabs {
		if t == nil {
			out = append(out, "<nil>")
			continue
		}
		out = append(out, t.ID+":"+t.CurrentPath.Peek())
	}
	return out
}

// tabsActiveTitle returns the title of the chosen tab, or false when no tab
// reports itself chosen.
func tabsActiveTitle(tt *mgo.Tester) (string, bool) {
	for _, info := range tabsInfo(tt) {
		if info.Selected {
			return info.Name, true
		}
	}
	return "", false
}

// tabsRect returns the first tab titled title.
func tabsRect(t *testing.T, tt *mgo.Tester, title string) mgo.Rect {
	t.Helper()
	info, ok := tt.AccessByRole(mgo.RoleTab, title)
	if !ok {
		t.Fatalf("tab %q not found; access: %s", title, shellTestAccessSummary(tt))
	}
	if info.Bounds.W <= 0 || info.Bounds.H <= 0 {
		t.Fatalf("tab %q has no visible box: %+v", title, info.Bounds)
	}
	return info.Bounds
}

// tabsClickClose clicks the centre of a tab's close button. The button has no
// visible or accessible label (it is hidden from assistive technology), so it
// is reached by its known place: an 18x18 box inset 5 DIP from the tab's right
// edge and centred vertically.
func tabsClickClose(tt *mgo.Tester, tab mgo.Rect) {
	tt.ClickAt(mgo.Point{X: tab.X + tab.W - 14, Y: tab.Y + tab.H/2})
	tt.Frame()
}

// tabsDragTab drags the pointer from from to to in steps, as a user drags a
// tab: press, move past the drag threshold, move onto the target, release.
func tabsDragTab(tt *mgo.Tester, from, to mgo.Point) {
	tt.Press(from, 0)
	tt.MoveTo(mgo.Point{X: from.X + 8, Y: from.Y + 8})
	tt.MoveTo(to)
	tt.Release(to)
	tt.Frame()
}

// tabsNewTabAtHome presses Ctrl+T and waits for the new last tab to finish
// loading the remote home directory.
func tabsNewTabAtHome(t *testing.T, h *shellTestHarness) *app.BrowserTab {
	t.Helper()
	tt, win := h.tt, h.a.BrowserWindows()[0]
	tt.Key(mgo.Ctrl, mgo.KeyT)
	h.waitFor("new tab ready at home", func() bool {
		tabs := win.Tabs.Peek()
		if len(tabs) == 0 {
			return false
		}
		active := win.Active.Peek()
		if active != len(tabs)-1 {
			return false
		}
		tab := tabs[active]
		return tab.CurrentPath.Peek() == "/home/u" && tab.NavPhase.Peek() == app.NavReady
	})
	return win.ActiveTabPeek()
}

// tabsNavigateToRoot selects 根目录 / in the sidebar for the active tab.
func tabsNavigateToRoot(t *testing.T, h *shellTestHarness, tab *app.BrowserTab) {
	t.Helper()
	tt, win := h.tt, h.a.BrowserWindows()[0]
	if err := tt.Click("根目录 /"); err != nil {
		t.Fatalf("click 根目录 /: %v", err)
	}
	h.waitFor("active tab at /", func() bool {
		return win.ActiveTabPeek() == tab && tab.CurrentPath.Peek() == "/" && tab.NavPhase.Peek() == app.NavReady
	})
}

// tabsOpenAtVar adds a tab (Ctrl+T) and navigates it to /var through the UI:
// sidebar 根目录 /, then double-clicking the var row.
func tabsOpenAtVar(t *testing.T, h *shellTestHarness) *app.BrowserTab {
	t.Helper()
	tt, win := h.tt, h.a.BrowserWindows()[0]
	tab := tabsNewTabAtHome(t, h)
	tabsNavigateToRoot(t, h, tab)
	row, ok := tt.Find("var")
	if !ok {
		t.Fatalf("var row not found; texts: %q", tt.Texts())
	}
	shellTestDoubleClick(tt, row.Center())
	h.waitFor("active tab at /var", func() bool {
		return win.ActiveTabPeek() == tab && tab.CurrentPath.Peek() == "/var" && tab.NavPhase.Peek() == app.NavReady
	})
	return tab
}

// ---------------------------------------------------------------------------
// Tests
// ---------------------------------------------------------------------------

// The tab strip is its own row at the top of the browser window: a fresh tab
// is titled 新标签页 before navigation, shows 标签页 as its list label, sits in
// one row next to the "+" button, and does not overlap the toolbar. Adding a
// tab with the "+" button and with Ctrl+T appends and selects it; its title
// follows the active tab's current directory.
func TestTabsStripAndNewTabActions(t *testing.T) {
	fs := shellTestNewFS()
	h := shellTestMount(t, fs, config.Default(), 1000, 640)
	tt := h.tt
	win := h.a.BrowserWindows()[0]

	// Disconnected: one fresh tab, titled neutrally and chosen.
	list, ok := tt.AccessByRole(mgo.RoleTabList, "标签页")
	if !ok {
		t.Fatalf("tab list 标签页 missing; access: %s", shellTestAccessSummary(tt))
	}
	shellTestCheckInside(t, list.Bounds, 1000, 640, "tab list")
	if got := tabsTitles(tt); !slices.Equal(got, []string{"新标签页"}) {
		t.Fatalf("disconnected tab titles = %q, want [新标签页]", got)
	}
	if title, ok := tabsActiveTitle(tt); !ok || title != "新标签页" {
		t.Errorf("chosen disconnected tab = %q (ok=%v), want 新标签页", title, ok)
	}
	if len(win.Tabs.Peek()) != 1 || win.Active.Peek() != 0 {
		t.Errorf("model tabs=%d active=%d, want 1 tab, active 0", len(win.Tabs.Peek()), win.Active.Peek())
	}
	newTab := shellTestButton(t, tt, "新建标签页")
	if newTab.Disabled {
		t.Errorf("新建标签页 (+) must be enabled while disconnected")
	}
	shellTestCheckInside(t, newTab.Bounds, 1000, 640, "新建标签页")
	fresh := tabsRect(t, tt, "新标签页")
	if shellTestOverlaps(fresh, newTab.Bounds) {
		t.Errorf("fresh tab %+v overlaps 新建标签页 %+v", fresh, newTab.Bounds)
	}
	if newTab.Bounds.X < fresh.X+fresh.W-0.5 {
		t.Errorf("新建标签页 %+v should sit to the right of the tab %+v", newTab.Bounds, fresh)
	}
	addr, ok := tt.Find("地址栏")
	if !ok {
		t.Fatalf("address bar not found")
	}
	// The strip is a full row above the toolbar: the tall list bounds and the
	// tab itself end above the address bar, and never overlap toolbar buttons.
	if list.Bounds.Y+list.Bounds.H > addr.Y+0.5 {
		t.Errorf("tab list %+v overlaps the toolbar row (address bar %+v)", list.Bounds, addr)
	}
	if shellTestOverlaps(fresh, addr) || shellTestOverlaps(newTab.Bounds, addr) {
		t.Errorf("tab row overlaps the address bar: tab %+v + %+v address %+v", fresh, newTab.Bounds, addr)
	}
	for _, name := range []string{"后退", "前进", "上一级", "刷新", "隐藏文件", "下载", "连接"} {
		b := shellTestButton(t, tt, name).Bounds
		if shellTestOverlaps(list.Bounds, b) || shellTestOverlaps(fresh, b) || shellTestOverlaps(newTab.Bounds, b) {
			t.Errorf("tab strip overlaps toolbar button %q %+v (list %+v tab %+v plus %+v)", name, b, list.Bounds, fresh, newTab.Bounds)
		}
	}

	// Connected: the one tab's title becomes the base name of the remote
	// directory, /home/u -> u, and the listing loads into it.
	h.connect("h.example", "u", 22)
	if got := tabsTitles(tt); !slices.Equal(got, []string{"u"}) {
		t.Fatalf("connected tab titles = %q, want [u]", got)
	}
	uTab, ok := tt.AccessByRole(mgo.RoleTab, "u")
	if !ok || !uTab.Selected {
		t.Errorf("tab u = %+v ok=%v, want present and chosen", uTab, ok)
	}
	if !tt.HasExactText("app.log") || !tt.HasText("3 项") {
		t.Errorf("first tab did not load /home/u; texts: %q", tt.Texts())
	}

	// Clicking "+" adds a second tab, selects it and starts it at the home
	// directory; the first tab stays as it was.
	if err := tt.Click("新建标签页"); err != nil {
		t.Fatalf("click 新建标签页: %v", err)
	}
	h.waitFor("second tab ready at home", func() bool {
		tabs := win.Tabs.Peek()
		return len(tabs) == 2 && win.Active.Peek() == 1 &&
			tabs[1].CurrentPath.Peek() == "/home/u" && tabs[1].NavPhase.Peek() == app.NavReady
	})
	if got := tabsTitles(tt); !slices.Equal(got, []string{"u", "u"}) {
		t.Fatalf("tab titles after + = %q, want [u u]", got)
	}
	infos := tabsInfo(tt)
	if len(infos) != 2 || infos[0].Selected || !infos[1].Selected {
		t.Errorf("chosen state after +: %+v, want only the second tab chosen", infos)
	}

	// The new tab is the active one: navigating it to / retitles only it.
	if err := tt.Click("根目录 /"); err != nil {
		t.Fatalf("click 根目录 /: %v", err)
	}
	h.waitFor("second tab at /", func() bool {
		active := win.ActiveTabPeek()
		return win.Active.Peek() == 1 && active != nil &&
			active.CurrentPath.Peek() == "/" && active.NavPhase.Peek() == app.NavReady
	})
	if got := tabsTitles(tt); !slices.Equal(got, []string{"u", "/"}) {
		t.Fatalf("tab titles after root navigation = %q, want [u /]", got)
	}
	if title, ok := tabsActiveTitle(tt); !ok || title != "/" {
		t.Errorf("chosen tab title = %q (ok=%v), want /", title, ok)
	}
	tabs := win.Tabs.Peek()
	if tabs[0].CurrentPath.Peek() != "/home/u" || tabs[0].NavPhase.Peek() != app.NavReady {
		t.Errorf("first tab changed by navigating the second: path=%q nav=%v", tabs[0].CurrentPath.Peek(), tabs[0].NavPhase.Peek())
	}

	// Ctrl+T adds and selects a third tab at home.
	tt.Key(mgo.Ctrl, mgo.KeyT)
	h.waitFor("third tab ready at home", func() bool {
		tabs := win.Tabs.Peek()
		return len(tabs) == 3 && win.Active.Peek() == 2 &&
			tabs[2].CurrentPath.Peek() == "/home/u" && tabs[2].NavPhase.Peek() == app.NavReady
	})
	if got := tabsTitles(tt); !slices.Equal(got, []string{"u", "/", "u"}) {
		t.Fatalf("tab titles after Ctrl+T = %q, want [u / u]", got)
	}
	infos = tabsInfo(tt)
	if len(infos) != 3 {
		t.Fatalf("accessible tabs = %d, want 3", len(infos))
	}
	for i, info := range infos {
		if info.Selected != (i == 2) {
			t.Errorf("tab %d (%q) selected=%v, want %v", i, info.Name, info.Selected, i == 2)
		}
	}
	// The three tabs share one horizontal row, left to right, inside the strip.
	r0, r1, r2 := infos[0].Bounds, infos[1].Bounds, infos[2].Bounds
	if !(r0.X+r0.W <= r1.X+0.5 && r1.X+r1.W <= r2.X+0.5) {
		t.Errorf("tabs are not laid out left to right in strip order: %+v %+v %+v", r0, r1, r2)
	}
	if r0.Y != r1.Y || r1.Y != r2.Y {
		t.Errorf("tabs are not on one row: y=%v,%v,%v", r0.Y, r1.Y, r2.Y)
	}
	shellTestCheckDiagnostics(t, tt)
}

// Tabs close through Ctrl+W, Delete on the focused tab, and the (label-less)
// close button on a tab. Each route selects the same neighbour the app model
// chooses, and closing the only remaining tab of the last directory window
// closes that window and shuts the app down.
func TestTabsCloseByShortcutDeleteAndButton(t *testing.T) {
	fs := shellTestNewFS()
	h := shellTestMount(t, fs, config.Default(), 1100, 700)
	tt := h.tt
	win := h.a.BrowserWindows()[0]
	h.connect("h.example", "u", 22)

	tab0 := win.Tabs.Peek()[0]  // u at /home/u
	tab1 := tabsOpenAtVar(t, h) // var at /var, chosen
	if got := tabsTitles(tt); !slices.Equal(got, []string{"u", "var"}) {
		t.Fatalf("tab titles = %q, want [u var]", got)
	}

	// A third tab at home is active and last; Ctrl+W closes it and chooses
	// the previous tab (var at /var).
	tab2 := tabsNewTabAtHome(t, h)
	if got := tabsTitles(tt); !slices.Equal(got, []string{"u", "var", "u"}) {
		t.Fatalf("tab titles with third tab = %q, want [u var u]", got)
	}
	tt.Key(mgo.Ctrl, mgo.KeyW)
	tt.Frame()
	if got := win.Tabs.Peek(); !slices.Equal(got, []*app.BrowserTab{tab0, tab1}) {
		t.Fatalf("tabs after Ctrl+W = %v, want [tab0 tab1]", got)
	}
	if win.Active.Peek() != 1 || win.ActiveTabPeek() != tab1 {
		t.Errorf("active after Ctrl+W = %d (%v), want 1 (var tab)", win.Active.Peek(), win.ActiveTabPeek())
	}
	if got := tabsTitles(tt); !slices.Equal(got, []string{"u", "var"}) {
		t.Errorf("visible tab titles after Ctrl+W = %q, want [u var]", got)
	}
	if title, ok := tabsActiveTitle(tt); !ok || title != "var" {
		t.Errorf("chosen visible tab after Ctrl+W = %q (ok=%v), want var", title, ok)
	}
	if !tt.HasExactText("log") || tt.HasText("app.log") || !tt.HasText("1 项") {
		t.Errorf("list/status not bound to the var tab after Ctrl+W; texts: %q", tt.Texts())
	}
	_ = tab2

	// Delete on the focused 标签页 closes it; the remaining first tab (u at
	// /home/u) becomes active and shows its own listing.
	if err := tt.Focus("var"); err != nil {
		t.Fatalf("focus tab var: %v", err)
	}
	tt.Key(0, mgo.KeyDelete)
	tt.Frame()
	if got := win.Tabs.Peek(); len(got) != 1 || got[0] != tab0 {
		t.Fatalf("tabs after Delete = %v, want [tab0]", got)
	}
	if win.Active.Peek() != 0 || win.ActiveTabPeek() != tab0 {
		t.Errorf("active after Delete = %d (%v), want 0 (u tab)", win.Active.Peek(), win.ActiveTabPeek())
	}
	if got := tabsTitles(tt); !slices.Equal(got, []string{"u"}) {
		t.Errorf("visible tab titles after Delete = %q, want [u]", got)
	}
	if !tt.HasExactText("app.log") || !tt.HasExactText("docs") || !tt.HasText("3 项") {
		t.Errorf("list/status not bound to /home/u after Delete; texts: %q", tt.Texts())
	}
	if info, ok := tt.AccessByRole(mgo.RoleTab, "u"); !ok || !info.Selected {
		t.Errorf("remaining tab u should be chosen; info=%+v ok=%v", info, ok)
	}

	// Close button on an inactive tab: tabs are [u (inactive), var (active)];
	// clicking the close button of u closes u and keeps var active.
	keep := tabsOpenAtVar(t, h)
	if got := tabsTitles(tt); !slices.Equal(got, []string{"u", "var"}) {
		t.Fatalf("tab titles before closing inactive tab = %q, want [u var]", got)
	}
	tabs := win.Tabs.Peek()
	if tabs[0] != tab0 || tabs[1] != keep || win.Active.Peek() != 1 {
		t.Fatalf("tabs before close-button test = %v active=%d, want [tab0 keep], active 1", tabs, win.Active.Peek())
	}
	tabsClickClose(tt, tabsRect(t, tt, "u"))
	if got := win.Tabs.Peek(); len(got) != 1 || got[0] != keep {
		t.Fatalf("tabs after closing inactive u = %v, want [keep]", got)
	}
	if win.Active.Peek() != 0 || win.ActiveTabPeek() != keep {
		t.Errorf("active after closing inactive tab = %d (%v), want 0 (var)", win.Active.Peek(), win.ActiveTabPeek())
	}
	if got := tabsTitles(tt); !slices.Equal(got, []string{"var"}) {
		t.Errorf("visible tab titles after closing inactive tab = %q, want [var]", got)
	}
	if title, ok := tabsActiveTitle(tt); !ok || title != "var" {
		t.Errorf("chosen tab after closing inactive tab = %q (ok=%v), want var", title, ok)
	}
	if !tt.HasExactText("log") || !tt.HasText("1 项") {
		t.Errorf("list/status not bound to var after closing the inactive tab; texts: %q", tt.Texts())
	}

	// Close button on the active last tab: a new tab retitled "/" by navigating
	// to root is closed with its close button; the earlier var tab comes back.
	closing := tabsNewTabAtHome(t, h)
	tabsNavigateToRoot(t, h, closing)
	if got := tabsTitles(tt); !slices.Equal(got, []string{"var", "/"}) {
		t.Fatalf("tab titles before closing active tab = %q, want [var /]", got)
	}
	infos := tabsInfo(tt)
	if len(infos) != 2 || !infos[1].Selected {
		t.Fatalf("chosen state before closing active tab = %+v", infos)
	}
	tabsClickClose(tt, infos[1].Bounds)
	if got := win.Tabs.Peek(); len(got) != 1 || got[0] != keep {
		t.Fatalf("tabs after closing active tab = %v, want [keep]", got)
	}
	if win.Active.Peek() != 0 || win.ActiveTabPeek() != keep {
		t.Errorf("active after closing active tab = %d (%v), want 0 (var)", win.Active.Peek(), win.ActiveTabPeek())
	}
	if got := tabsTitles(tt); !slices.Equal(got, []string{"var"}) {
		t.Errorf("visible tab titles after closing active tab = %q, want [var]", got)
	}
	if !tt.HasExactText("log") || !tt.HasText("1 项") {
		t.Errorf("list/status not restored to var after closing the active tab; texts: %q", tt.Texts())
	}

	// Closing the only tab of a window closes that window. Here it is the
	// last directory window, so its tab stops and the app shuts down.
	old := win.Tabs.Peek()[0]
	tt.Key(mgo.Ctrl, mgo.KeyW)
	tt.Frame()
	if got := h.a.BrowserWindows(); len(got) != 0 {
		t.Fatalf("BrowserWindows after closing the last tab = %v, want none", got)
	}
	if got := win.Tabs.Peek(); len(got) != 0 || win.ActiveTabPeek() != nil {
		t.Fatalf("closed window tabs = %v active=%v, want empty", got, win.ActiveTabPeek())
	}
	old.Refresh()
	old.NavigateTo("/home/u")
	tt.Frame()
	if old.CurrentPath.Peek() != "/var" || old.NavPhase.Peek() != app.NavReady {
		t.Errorf("closed last window's tab still worked: path=%q nav=%v", old.CurrentPath.Peek(), old.NavPhase.Peek())
	}
	if got := h.a.OpenDirectoryInNewWindow("/var"); got != nil {
		t.Errorf("OpenDirectoryInNewWindow after closing last tab = %v, want nil", got)
	}
	shellTestCheckDiagnostics(t, tt)
}

// Each tab owns its directory, listing, history, selection and toolbar state.
// Two tabs navigated to different directories show their own files, status
// counts, breadcrumbs and enabled toolbar actions when chosen in the strip.
func TestTabsKeepIndependentStateAndBindings(t *testing.T) {
	fs := shellTestNewFS()
	h := shellTestMount(t, fs, config.Default(), 1280, 800)
	tt := h.tt
	win := h.a.BrowserWindows()[0]
	h.connect("h.example", "u", 22)

	tabU := win.Tabs.Peek()[0]
	// Select one row in the first tab.
	if err := tt.Click("app.log"); err != nil {
		t.Fatalf("click app.log: %v", err)
	}
	tt.Frame()
	if got := sortedStringKeys(tabU.Selected.PeekKeys()); !slices.Equal(got, []string{"/home/u/app.log"}) {
		t.Fatalf("selection in first tab = %v, want [/home/u/app.log]", got)
	}
	if !tt.HasText("3 项 · 已选 1 项") {
		t.Errorf("status bar missing the first tab's selected count; texts: %q", tt.Texts())
	}
	shellTestWantDisabled(t, tt, "下载", false)

	// Second tab: home, then root, then /var.
	tabVar := tabsNewTabAtHome(t, h)
	if tabVar == tabU {
		t.Fatalf("new tab reused the first tab")
	}
	if got := sortedStringKeys(tabVar.Selected.PeekKeys()); len(got) != 0 {
		t.Errorf("new tab inherited selection %v", got)
	}
	tabsNavigateToRoot(t, h, tabVar)
	varRow, ok := tt.Find("var")
	if !ok {
		t.Fatalf("var row not found; texts: %q", tt.Texts())
	}
	shellTestDoubleClick(tt, varRow.Center())
	h.waitFor("second tab at /var", func() bool {
		return win.ActiveTabPeek() == tabVar && tabVar.CurrentPath.Peek() == "/var" && tabVar.NavPhase.Peek() == app.NavReady
	})
	if got := tabsTitles(tt); !slices.Equal(got, []string{"u", "var"}) {
		t.Fatalf("tab titles = %q, want [u var]", got)
	}

	// Bindings while the var tab is active: its listing, count, breadcrumb
	// and toolbar state - not the first tab's.
	if !tt.HasExactText("log") || tt.HasExactText("app.log") || tt.HasExactText("docs") {
		t.Errorf("file table not showing /var; texts: %q", tt.Texts())
	}
	if !tt.HasText("1 项") || tt.HasText("3 项") {
		t.Errorf("status counts not showing the var tab's 1 item; texts: %q", tt.Texts())
	}
	if _, ok := tt.AccessByRole(mgo.RoleButton, "var"); !ok {
		t.Errorf("breadcrumb should show var; access: %s", shellTestAccessSummary(tt))
	}
	if _, ok := tt.AccessByRole(mgo.RoleButton, "home"); ok {
		t.Errorf("breadcrumb for /var must not show home from the other tab; access: %s", shellTestAccessSummary(tt))
	}
	shellTestWantDisabled(t, tt, "后退", false) // / -> /var
	shellTestWantDisabled(t, tt, "前进", true)
	shellTestWantDisabled(t, tt, "上一级", false)
	shellTestWantDisabled(t, tt, "下载", true) // var tab has no selection

	// Click the first tab in the strip: its own directory, rows, selection
	// and toolbar state come back.
	infos := tabsInfo(tt)
	if len(infos) != 2 || infos[0].Name != "u" || infos[1].Name != "var" {
		t.Fatalf("tabs in strip = %+v, want u then var", infos)
	}
	tt.ClickAt(infos[0].Bounds.Center())
	tt.Frame()
	if win.Active.Peek() != 0 || win.ActiveTabPeek() != tabU {
		t.Fatalf("clicking the u tab chose index %d (%v), want tabU", win.Active.Peek(), win.ActiveTabPeek())
	}
	if tabU.CurrentPath.Peek() != "/home/u" || tabU.NavPhase.Peek() != app.NavReady {
		t.Errorf("first tab lost its directory: path=%q nav=%v", tabU.CurrentPath.Peek(), tabU.NavPhase.Peek())
	}
	if tabVar.CurrentPath.Peek() != "/var" || tabVar.NavPhase.Peek() != app.NavReady {
		t.Errorf("second tab lost its directory while inactive: path=%q nav=%v", tabVar.CurrentPath.Peek(), tabVar.NavPhase.Peek())
	}
	if !tt.HasExactText("app.log") || !tt.HasExactText("docs") || tt.HasExactText("log") {
		t.Errorf("file table not restored to /home/u; texts: %q", tt.Texts())
	}
	if !tt.HasText("3 项 · 已选 1 项") {
		t.Errorf("selection/count not restored for the first tab; texts: %q", tt.Texts())
	}
	shellTestWantDisabled(t, tt, "下载", false)
	shellTestWantDisabled(t, tt, "后退", true)
	shellTestWantDisabled(t, tt, "前进", true)
	if _, ok := tt.AccessByRole(mgo.RoleButton, "home"); !ok {
		t.Errorf("breadcrumb should show home for the first tab; access: %s", shellTestAccessSummary(tt))
	}
	if _, ok := tt.AccessByRole(mgo.RoleButton, "var"); ok {
		t.Errorf("breadcrumb for /home/u must not show var from the other tab; access: %s", shellTestAccessSummary(tt))
	}

	// Toolbar 上一级 navigates only the active first tab to /home; the var tab
	// keeps its own directory, listing and history.
	if err := tt.Click("上一级"); err != nil {
		t.Fatalf("click 上一级: %v", err)
	}
	h.waitFor("first tab up at /home", func() bool {
		return win.Active.Peek() == 0 && tabU.CurrentPath.Peek() == "/home" && tabU.NavPhase.Peek() == app.NavReady
	})
	if tabVar.CurrentPath.Peek() != "/var" || tabVar.NavPhase.Peek() != app.NavReady {
		t.Errorf("var tab changed by toolbar action on the first tab: path=%q nav=%v", tabVar.CurrentPath.Peek(), tabVar.NavPhase.Peek())
	}
	if len(tabVar.Selected.PeekKeys()) != 0 {
		t.Errorf("var tab gained selection %v", tabVar.Selected.PeekKeys())
	}
	if got := tabsTitles(tt); !slices.Equal(got, []string{"home", "var"}) {
		t.Errorf("tab titles after navigating the first tab = %q, want [home var]", got)
	}

	// Switch back to the var tab: its state is intact and unaffected by the
	// other tab's navigation.
	infos = tabsInfo(tt)
	tt.ClickAt(infos[1].Bounds.Center())
	tt.Frame()
	if win.Active.Peek() != 1 || win.ActiveTabPeek() != tabVar {
		t.Fatalf("clicking the var tab chose index %d (%v), want tabVar", win.Active.Peek(), win.ActiveTabPeek())
	}
	if tabVar.CurrentPath.Peek() != "/var" || !tt.HasExactText("log") || !tt.HasText("1 项") {
		t.Errorf("var tab state not restored: path=%q texts=%q", tabVar.CurrentPath.Peek(), tt.Texts())
	}
	if _, ok := tt.AccessByRole(mgo.RoleButton, "home"); ok {
		t.Errorf("breadcrumb for /var shows home after switching back; access: %s", shellTestAccessSummary(tt))
	}
	shellTestWantDisabled(t, tt, "后退", false)
	shellTestWantDisabled(t, tt, "前进", true)
	shellTestWantDisabled(t, tt, "下载", true)
	shellTestCheckDiagnostics(t, tt)
}

// Dragging a tab within the strip reorders the window's Tabs and the dragged
// tab becomes the active one at its new index. Dropping before the first tab
// and past the last tab both work, and a middle tab dragged past the last
// moves behind it.
func TestTabsDragReorder(t *testing.T) {
	fs := shellTestNewFS()
	h := shellTestMount(t, fs, config.Default(), 1100, 700)
	tt := h.tt
	win := h.a.BrowserWindows()[0]
	h.connect("h.example", "u", 22)

	t0 := win.Tabs.Peek()[0] // u at /home/u
	t1 := tabsNewTabAtHome(t, h)
	tabsNavigateToRoot(t, h, t1) // "/"
	t2 := tabsOpenAtVar(t, h)    // "var"
	if got := tabsTitles(tt); !slices.Equal(got, []string{"u", "/", "var"}) {
		t.Fatalf("tab titles = %q, want [u / var]", got)
	}
	if win.Active.Peek() != 2 {
		t.Fatalf("active before reorder = %d, want 2", win.Active.Peek())
	}

	// Drag the active last tab (var) to just inside the first tab's left edge:
	// it moves before the first tab and stays active at index 0.
	varRect := tabsRect(t, tt, "var")
	firstRect := tabsRect(t, tt, "u")
	target := mgo.Point{X: firstRect.X + 4, Y: firstRect.Y + firstRect.H/2}
	tabsDragTab(tt, varRect.Center(), target)
	if got := win.Tabs.Peek(); !slices.Equal(got, []*app.BrowserTab{t2, t0, t1}) {
		t.Fatalf("tabs after dragging var to the front = %v, want [t2 t0 t1] = %v (from=%+v to=%+v)", tabsDebug(got), tabsDebug([]*app.BrowserTab{t2, t0, t1}), varRect, target)
	}
	if win.Active.Peek() != 0 || win.ActiveTabPeek() != t2 {
		t.Errorf("active after dragging var to the front = %d (%v), want 0 (t2)", win.Active.Peek(), win.ActiveTabPeek())
	}
	if got := tabsTitles(tt); !slices.Equal(got, []string{"var", "u", "/"}) {
		t.Errorf("visible titles after dragging var to the front = %q, want [var u /]", got)
	}
	if title, ok := tabsActiveTitle(tt); !ok || title != "var" {
		t.Errorf("chosen visible tab = %q (ok=%v), want var", title, ok)
	}

	// Drag the active first tab (var) past the right edge of the last tab:
	// it moves to the end and remains active at index 2.
	infos := tabsInfo(tt)
	if len(infos) != 3 {
		t.Fatalf("accessible tabs = %d, want 3", len(infos))
	}
	lastRect := infos[2].Bounds
	target = mgo.Point{X: lastRect.X + lastRect.W + 10, Y: lastRect.Y + lastRect.H/2}
	tabsDragTab(tt, infos[0].Bounds.Center(), target)
	if got := win.Tabs.Peek(); !slices.Equal(got, []*app.BrowserTab{t0, t1, t2}) {
		t.Fatalf("tabs after dragging var to the end = %v, want [t0 t1 t2] = %v", tabsDebug(got), tabsDebug([]*app.BrowserTab{t0, t1, t2}))
	}
	if win.Active.Peek() != 2 || win.ActiveTabPeek() != t2 {
		t.Errorf("active after dragging var to the end = %d (%v), want 2 (t2)", win.Active.Peek(), win.ActiveTabPeek())
	}
	if got := tabsTitles(tt); !slices.Equal(got, []string{"u", "/", "var"}) {
		t.Fatalf("visible titles after dragging var to the end = %q, want [u / var]", got)
	}

	// Drag the middle tab ("/") past the last tab's middle: it moves behind
	// var and becomes active at index 2.
	infos = tabsInfo(tt)
	from := infos[1].Bounds.Center()
	last := infos[2].Bounds
	target = mgo.Point{X: last.X + last.W*0.85, Y: last.Y + last.H/2}
	tabsDragTab(tt, from, target)
	if got := win.Tabs.Peek(); !slices.Equal(got, []*app.BrowserTab{t0, t2, t1}) {
		t.Fatalf("tabs after dragging / past var = %v, want [t0 t2 t1] = %v", tabsDebug(got), tabsDebug([]*app.BrowserTab{t0, t2, t1}))
	}
	if win.Active.Peek() != 2 || win.ActiveTabPeek() != t1 {
		t.Errorf("active after dragging / = %d (%v), want 2 (t1)", win.Active.Peek(), win.ActiveTabPeek())
	}
	if got := tabsTitles(tt); !slices.Equal(got, []string{"u", "var", "/"}) {
		t.Errorf("visible titles after dragging / = %q, want [u var /]", got)
	}
	// The dragged tab's own content is still bound: "/" lists home and var.
	if t1.CurrentPath.Peek() != "/" || t2.CurrentPath.Peek() != "/var" || t0.CurrentPath.Peek() != "/home/u" {
		t.Errorf("paths changed by reordering: t0=%q t1=%q t2=%q", t0.CurrentPath.Peek(), t1.CurrentPath.Peek(), t2.CurrentPath.Peek())
	}
	if !tt.HasExactText("home") || !tt.HasExactText("var") || tt.HasText("app.log") {
		t.Errorf("list not bound to the dragged active tab (/); texts: %q", tt.Texts())
	}

	// Clicking the first tab after reordering still selects t0 and shows its
	// own listing.
	infos = tabsInfo(tt)
	tt.ClickAt(infos[0].Bounds.Center())
	tt.Frame()
	if win.Active.Peek() != 0 || win.ActiveTabPeek() != t0 {
		t.Errorf("clicking the first tab after reorder chose %d (%v), want 0 (t0)", win.Active.Peek(), win.ActiveTabPeek())
	}
	if !tt.HasExactText("app.log") || !tt.HasText("3 项") {
		t.Errorf("first tab's listing not shown after reorder; texts: %q", tt.Texts())
	}
	shellTestCheckDiagnostics(t, tt)
}

// Dragging a tab outside the window tears it into a peer browser window: the
// manager removes it from the source, preserves its path and listing in the
// destination, and closes any source left empty, including the startup window.
// Closing a peer's last tab removes only that window; the same rule reaches
// the last directory window, which shuts the app down.
func TestTabsDragOutCreatesBrowserWindow(t *testing.T) {
	fs := shellTestNewFS()
	h := shellTestMount(t, fs, config.Default(), 1000, 640)
	tt := h.tt
	a, win := h.a, h.a.BrowserWindows()[0]
	h.connect("h.example", "u", 22)

	t0 := win.Tabs.Peek()[0]  // u at /home/u
	t1 := tabsOpenAtVar(t, h) // var at /var, active
	if got := tabsTitles(tt); !slices.Equal(got, []string{"u", "var"}) {
		t.Fatalf("tab titles before drag-out = %q, want [u var]", got)
	}
	before := t1.Entries.Peek()

	// Let the active tab go past the right edge of the test window.
	rect := tabsRect(t, tt, "var")
	outside := mgo.Point{X: 1030, Y: rect.Y + rect.H/2}
	tabsDragTab(tt, rect.Center(), outside)

	wins := a.BrowserWindows()
	if len(wins) != 2 {
		t.Fatalf("BrowserWindows after drag-out = %d, want 2 (main + detached)", len(wins))
	}
	if wins[0] != win {
		t.Errorf("main window is no longer first in BrowserWindows")
	}
	det := wins[1]
	if det == nil || det == win {
		t.Fatalf("detached window is not a new window: %v", det)
	}
	if detTabs := det.Tabs.Peek(); len(detTabs) != 1 || detTabs[0] != t1 {
		t.Fatalf("detached window tabs = %v, want [t1]", detTabs)
	}
	if det.Active.Peek() != 0 || det.ActiveTabPeek() != t1 {
		t.Errorf("detached window active = %d (%v), want 0 (t1)", det.Active.Peek(), det.ActiveTabPeek())
	}
	if t1.CurrentPath.Peek() != "/var" || t1.NavPhase.Peek() != app.NavReady {
		t.Errorf("detached tab lost its path/phase: path=%q nav=%v", t1.CurrentPath.Peek(), t1.NavPhase.Peek())
	}
	if got := t1.Entries.Peek(); !slices.Equal(got, before) || len(got) != 1 || got[0].Name != "log" {
		t.Errorf("detached tab listing = %+v, want the preserved /var listing %+v", got, before)
	}
	// The source window lost the detached tab and kept the other one active.
	if got := win.Tabs.Peek(); len(got) != 1 || got[0] != t0 {
		t.Fatalf("main window tabs after drag-out = %v, want [t0]", got)
	}
	if win.Active.Peek() != 0 || win.ActiveTabPeek() != t0 {
		t.Errorf("main window active after drag-out = %d (%v), want 0 (t0)", win.Active.Peek(), win.ActiveTabPeek())
	}
	if got := tabsTitles(tt); !slices.Equal(got, []string{"u"}) {
		t.Errorf("main window visible tabs after drag-out = %q, want [u]", got)
	}
	if !tt.HasExactText("app.log") || !tt.HasText("3 项") {
		t.Errorf("main window not bound to its remaining tab after drag-out; texts: %q", tt.Texts())
	}

	// The Tester never had a native window: the manager only updated models.
	mgr := managerFor(a)
	mgr.mu.Lock()
	native, nativeBrowsers, nativeViewers := mgr.native, len(mgr.browsers), len(mgr.viewers)
	mgr.mu.Unlock()
	if native || nativeBrowsers != 0 || nativeViewers != 0 {
		t.Errorf("Tester path registered native windows: native=%v browsers=%d viewers=%d", native, nativeBrowsers, nativeViewers)
	}
	if len(a.Viewers()) != 0 {
		t.Errorf("tearing out a tab opened viewers: %v", a.Viewers())
	}

	// Closing the detached window's only tab through the manager closes that
	// window (it has no native window, so the app model drops it) without
	// touching the main window.
	mainTabsBefore := append([]*app.BrowserTab(nil), win.Tabs.Peek()...)
	mgr.closeTab(det, 0)
	if got := a.BrowserWindows(); len(got) != 1 || got[0] != win {
		t.Fatalf("BrowserWindows after closing the detached window's last tab = %v, want [main]", got)
	}
	if got := det.Tabs.Peek(); len(got) != 0 || det.ActiveTabPeek() != nil {
		t.Errorf("closed detached window still has tabs: %v active=%v", got, det.ActiveTabPeek())
	}
	if got := win.Tabs.Peek(); !slices.Equal(got, mainTabsBefore) {
		t.Errorf("main window tabs changed by closing the detached window: %v", got)
	}
	_ = t0

	// The startup window now has one tab. Dragging that sole tab out closes
	// the empty source and leaves only the destination holding the same live
	// tab with its state intact; no replacement tab is created.
	only := win.Tabs.Peek()[0]
	rect = tabsRect(t, tt, "u")
	outside = mgo.Point{X: 1030, Y: rect.Y + rect.H/2}
	tabsDragTab(tt, rect.Center(), outside)

	wins = a.BrowserWindows()
	if len(wins) != 1 {
		t.Fatalf("BrowserWindows after dragging the sole startup tab out = %v, want only the destination", wins)
	}
	det2 := wins[0]
	if det2 == nil || det2 == win || det2 == det {
		t.Fatalf("second detached window invalid: %v", det2)
	}
	if got := det2.Tabs.Peek(); len(got) != 1 || got[0] != only || det2.Active.Peek() != 0 {
		t.Fatalf("second detached window = tabs %v active=%d, want [only], active 0", got, det2.Active.Peek())
	}
	if only.CurrentPath.Peek() != "/home/u" || only.NavPhase.Peek() != app.NavReady || len(only.Entries.Peek()) == 0 {
		t.Errorf("dragged-out sole tab lost its state: path=%q nav=%v entries=%d", only.CurrentPath.Peek(), only.NavPhase.Peek(), len(only.Entries.Peek()))
	}
	if got := win.Tabs.Peek(); len(got) != 0 || win.ActiveTabPeek() != nil {
		t.Fatalf("empty source window after drag-out = tabs %v active=%v, want empty", got, win.ActiveTabPeek())
	}
	if a.Phase.Peek() != app.PhaseConnected {
		t.Errorf("dragging the solely held tab out shut the shared session down: phase=%v", a.Phase.Peek())
	}

	// Closing the destination's only tab closes the last directory window and
	// shuts the app down; the closed tab cannot resume work.
	mgr.closeTab(det2, 0)
	if got := a.BrowserWindows(); len(got) != 0 {
		t.Errorf("BrowserWindows after closing the last window's tab = %v, want none", got)
	}
	only.Refresh()
	if only.CurrentPath.Peek() != "/home/u" || only.NavPhase.Peek() != app.NavReady {
		t.Errorf("closed last tab restarted work: path=%q nav=%v", only.CurrentPath.Peek(), only.NavPhase.Peek())
	}
	if got := a.OpenDirectoryInNewWindow("/var"); got != nil {
		t.Errorf("OpenDirectoryInNewWindow after last window closed = %v, want nil", got)
	}
	shellTestCheckDiagnostics(t, tt)
}

// The window manager's guards: nil and invalid arguments are no-ops, while
// valid closes apply to every window alike. Closing the startup window leaves
// a peer and the session alive; closing the last peer through the manager
// removes the model-only window and shuts the app down.
func TestWindowManagerGuardsWithoutNativeWindow(t *testing.T) {
	fs := shellTestNewFS()
	h := shellTestMount(t, fs, config.Default(), 1000, 640)
	tt := h.tt
	a, win := h.a, h.a.BrowserWindows()[0]
	h.connect("h.example", "u", 22)
	mgr := managerFor(a)
	t0 := win.Tabs.Peek()[0]

	// Nil arguments, invalid indexes and tabs that are not in the window
	// change nothing.
	mgr.detachTab(nil, t0, mgo.Point{})
	mgr.detachTab(win, nil, mgo.Point{})
	mgr.closeTab(win, 99)
	mgr.closeTab(win, -1)
	mgr.closeTab(nil, 0)
	mgr.closeBrowserWindow(nil)
	mgr.browserClosed(nil)
	if got := a.BrowserWindows(); len(got) != 1 || got[0] != win {
		t.Errorf("invalid manager calls changed windows: %v", got)
	}
	if got := win.Tabs.Peek(); len(got) != 1 || got[0] != t0 || win.Active.Peek() != 0 {
		t.Errorf("invalid manager calls changed tabs: %v active=%d", got, win.Active.Peek())
	}

	// Detaching the startup window's only tab leaves it empty and moves the
	// live tab to a peer. Closing the empty startup window removes only it:
	// the peer stays connected and the app can still open another window.
	det := win.DetachTab(t0)
	if det == nil {
		t.Fatalf("DetachTab returned nil for the startup window's tab")
	}
	if got := a.BrowserWindows(); len(got) != 2 || got[1] != det {
		t.Fatalf("windows after manual detach = %v", got)
	}
	if got := win.Tabs.Peek(); len(got) != 0 || win.ActiveTabPeek() != nil {
		t.Fatalf("empty source window after losing its only tab: %v active=%v", got, win.ActiveTabPeek())
	}
	if got := det.Tabs.Peek(); len(got) != 1 || got[0] != t0 || det.ActiveTabPeek() != t0 {
		t.Fatalf("destination window = tabs %v active=%v, want [t0]", got, det.ActiveTabPeek())
	}
	mgr.closeBrowserWindow(win)
	if got := a.BrowserWindows(); len(got) != 1 || got[0] != det {
		t.Fatalf("closing the empty startup window left %v, want only its peer", got)
	}
	if a.Phase.Peek() != app.PhaseConnected {
		t.Fatalf("closing the startup window changed the shared phase to %v", a.Phase.Peek())
	}
	extra := mgr.openDirectoryInNewWindow("/var")
	if extra == nil {
		t.Fatal("app refused a new window after its startup window was closed")
	}
	if got := a.BrowserWindows(); len(got) != 2 || got[0] != det || got[1] != extra {
		t.Fatalf("windows after opening a peer post-close = %v, want [det extra]", got)
	}
	mgr.closeBrowserWindow(extra)
	if got := a.BrowserWindows(); len(got) != 1 || got[0] != det {
		t.Fatalf("closing the extra peer changed surviving windows: %v", got)
	}

	// The last window is removable too. Its tabs stop and the app refuses new
	// windows, with no manager left registered for the closed app.
	mgr.closeBrowserWindow(det)
	if got := a.BrowserWindows(); len(got) != 0 {
		t.Fatalf("BrowserWindows after closing last window = %v, want none", got)
	}
	if _, ok := windowManagers.Load(a); ok {
		t.Fatal("window manager still registered after last window closed")
	}
	t0.Refresh()
	if t0.CurrentPath.Peek() != "/home/u" || t0.NavPhase.Peek() != app.NavReady {
		t.Fatalf("closed last window's tab still worked: path=%q nav=%v", t0.CurrentPath.Peek(), t0.NavPhase.Peek())
	}
	if got := a.OpenDirectoryInNewWindow("/var"); got != nil {
		t.Fatalf("OpenDirectoryInNewWindow after closing last window = %v, want nil", got)
	}
	shellTestCheckDiagnostics(t, tt)
	tt.Close()
	h.closed = true
}

func TestKeyBackAndKeyForwardShortcuts(t *testing.T) {
	fs := shellTestNewFS()
	h := shellTestMount(t, fs, config.Default(), 1000, 640)
	tt := h.tt
	win := h.a.BrowserWindows()[0]
	h.connect("h.example", "u", 22)
	tab := win.ActiveTabPeek()

	tab.NavigateTo("/var")
	h.waitFor("at /var", func() bool {
		return tab.CurrentPath.Peek() == "/var" && tab.NavPhase.Peek() == app.NavReady
	})

	tt.Key(0, mgo.KeyBack)
	h.waitFor("KeyBack returns to /home/u", func() bool {
		return tab.CurrentPath.Peek() == "/home/u" && tab.NavPhase.Peek() == app.NavReady
	})

	tt.Key(0, mgo.KeyForward)
	h.waitFor("KeyForward returns to /var", func() bool {
		return tab.CurrentPath.Peek() == "/var" && tab.NavPhase.Peek() == app.NavReady
	})
	shellTestCheckDiagnostics(t, tt)
}
