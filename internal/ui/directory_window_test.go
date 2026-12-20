package ui

import (
	"slices"
	"strings"
	"testing"

	mgo "github.com/egoist/mygo/ui"

	"linux-file-look/internal/app"
	"linux-file-look/internal/config"
)

// directoryWindowMenuState returns the enabled state of label in the system
// menu currently shown, and whether the item is present at all.
func directoryWindowMenuState(tt *mgo.Tester, label string) (enabled, present bool) {
	enabled, present = shellTestMenuItems(tt)[label]
	return enabled, present
}

// directoryWindowAccessSummary lists the buttons of the system menu as
// "label(enabled)" for failure messages.
func directoryWindowMenuSummary(tt *mgo.Tester) string {
	items := shellTestMenuItems(tt)
	parts := make([]string, 0, len(items))
	for _, label := range tt.Menu() {
		state := "disabled"
		if items[label] {
			state = "enabled"
		}
		parts = append(parts, label+"("+state+")")
	}
	return strings.Join(parts, ", ")
}

// directoryWindowSelected returns the active tab's selected paths, sorted.
func directoryWindowSelected(tab *app.BrowserTab) []string {
	return sortedStringKeys(tab.Selected.PeekKeys())
}

// directoryWindowEntryNames returns the names of a tab's loaded entries.
func directoryWindowEntryNames(tab *app.BrowserTab) []string {
	var out []string
	for _, e := range tab.Entries.Peek() {
		out = append(out, e.Name)
	}
	return out
}

// directoryWindowConnectorCalls reports how many SSH/SFTP connections the
// harness has opened. Directory windows must all share the first one.
func directoryWindowConnectorCalls(h *shellTestHarness) int {
	h.connector.mu.Lock()
	defer h.connector.mu.Unlock()
	return h.connector.calls
}

// TestDirectoryCellMenuOpensInNewWindow drives the directory-row context menu
// at 1280 DIP: a directory cell offers "在新窗口打开" right after "打开", and
// choosing it creates an independent BrowserWindow whose single tab loads that
// directory on the shared connection. The main window, its active tab, its
// history and its selection stay as they were; closing the new window removes
// only that window. Under the Tester no native window is registered, yet the
// new window is fully present in the app model.
func TestDirectoryCellMenuOpensInNewWindow(t *testing.T) {
	fs := shellTestNewFS()
	h := shellTestMount(t, fs, config.Default(), 1280, 800)
	tt := h.tt
	a, win := h.a, h.a.MainWindow()
	h.connect("h.example", "u", 22)

	// Give the main tab history home -> u and a selection.
	if err := tt.Click("上一级"); err != nil {
		t.Fatalf("click 上一级: %v", err)
	}
	h.waitFor("main tab at /home", func() bool {
		tab := win.ActiveTabPeek()
		return tab != nil && tab.CurrentPath.Peek() == "/home" && tab.NavPhase.Peek() == app.NavReady
	})
	row, ok := tt.Find("u")
	if !ok {
		t.Fatalf("u row not found in /home; texts: %q", tt.Texts())
	}
	shellTestDoubleClick(tt, row.Center())
	h.waitFor("main tab back at /home/u", func() bool {
		tab := win.ActiveTabPeek()
		return tab != nil && tab.CurrentPath.Peek() == "/home/u" && tab.NavPhase.Peek() == app.NavReady
	})
	if err := tt.Click("app.log"); err != nil {
		t.Fatalf("click app.log: %v", err)
	}
	tt.Frame()
	mainTab := win.ActiveTabPeek()
	if got := directoryWindowSelected(mainTab); !slices.Equal(got, []string{"/home/u/app.log"}) {
		t.Fatalf("main selection = %v, want [/home/u/app.log]", got)
	}
	if !mainTab.CanBack.Peek() || mainTab.CanForward.Peek() {
		t.Fatalf("main history fixture: back=%v forward=%v, want true/false", mainTab.CanBack.Peek(), mainTab.CanForward.Peek())
	}
	mainTabs := append([]*app.BrowserTab(nil), win.Tabs.Peek()...)
	mainActive := win.Active.Peek()
	mainEntries := directoryWindowEntryNames(mainTab)

	// Right-click the docs directory: the standard table right-click selects
	// the row, and the menu offers 打开 then 在新窗口打开, both enabled.
	if err := tt.RightClick("docs"); err != nil {
		t.Fatalf("right-click docs row: %v", err)
	}
	tt.Frame()
	menu := tt.Menu()
	if len(menu) < 2 || menu[0] != "打开" || menu[1] != "在新窗口打开" {
		t.Fatalf("directory cell menu = %q, want 打开 followed by 在新窗口打开", menu)
	}
	if enabled, present := directoryWindowMenuState(tt, "在新窗口打开"); !present || !enabled {
		t.Fatalf("directory cell 在新窗口打开 present=%v enabled=%v; menu: %s", present, enabled, directoryWindowMenuSummary(tt))
	}
	// The existing actions are still there with their usual states.
	if enabled, _ := directoryWindowMenuState(tt, "下载到本地…"); enabled {
		t.Errorf("下载到本地… should stay disabled for a directory selection; menu: %s", directoryWindowMenuSummary(tt))
	}
	for _, label := range []string{"刷新", "隐藏文件", "断开", "复制远程路径"} {
		if enabled, present := directoryWindowMenuState(tt, label); !present || !enabled {
			t.Errorf("%q should stay enabled with a selected directory; menu: %s", label, directoryWindowMenuSummary(tt))
		}
	}
	// Right-clicking the row chose it (existing table behavior); from here on
	// the main tab's state must not change any more.
	if got := directoryWindowSelected(mainTab); !slices.Equal(got, []string{"/home/u/docs"}) {
		t.Fatalf("right-click docs selection = %v, want [/home/u/docs]", got)
	}
	beforePath := mainTab.CurrentPath.Peek()
	beforeBack, beforeForward := mainTab.CanBack.Peek(), mainTab.CanForward.Peek()
	beforeSelection := directoryWindowSelected(mainTab)
	connectorCalls := directoryWindowConnectorCalls(h)

	if err := tt.ChooseMenuItem("在新窗口打开"); err != nil {
		t.Fatalf("choose 在新窗口打开: %v", err)
	}
	tt.Frame()

	// The app model has a new, non-main BrowserWindow with one new tab set
	// to the directory that was right-clicked.
	wins := a.BrowserWindows()
	if len(wins) != 2 || wins[0] != win {
		t.Fatalf("BrowserWindows after open = %v, want [main new]", wins)
	}
	nw := wins[1]
	if nw == nil || nw == win {
		t.Fatalf("new window = %v, want a distinct window", nw)
	}
	newTabs := nw.Tabs.Peek()
	if len(newTabs) != 1 || newTabs[0] == nil || newTabs[0] == mainTab {
		t.Fatalf("new window tabs = %v, want one fresh tab", newTabs)
	}
	newTab := newTabs[0]
	if nw.Active.Peek() != 0 || nw.ActiveTabPeek() != newTab {
		t.Fatalf("new window active = %d (%v), want 0 (new tab)", nw.Active.Peek(), nw.ActiveTabPeek())
	}
	if newTab.CurrentPath.Peek() != "/home/u/docs" {
		t.Errorf("new tab path = %q, want /home/u/docs", newTab.CurrentPath.Peek())
	}
	if len(newTab.Selected.PeekKeys()) != 0 || newTab.CanBack.Peek() || newTab.CanForward.Peek() {
		t.Errorf("new tab should start with its own empty selection and history: selected=%v back=%v forward=%v",
			newTab.Selected.PeekKeys(), newTab.CanBack.Peek(), newTab.CanForward.Peek())
	}
	if got := directoryWindowConnectorCalls(h); got != connectorCalls {
		t.Errorf("opening the directory window opened a new connection: calls %d -> %d", connectorCalls, got)
	}
	if a.Phase.Peek() != app.PhaseConnected || a.MainWindow() != win {
		t.Errorf("app phase/main window changed: phase=%v main=%v", a.Phase.Peek(), a.MainWindow())
	}

	// It loads to completion and lists the directory.
	h.waitFor("new window tab ready at /home/u/docs", func() bool {
		return newTab.CurrentPath.Peek() == "/home/u/docs" && newTab.NavPhase.Peek() == app.NavReady
	})
	if got := directoryWindowEntryNames(newTab); !slices.Equal(got, []string{"readme.txt"}) {
		t.Errorf("new window entries = %v, want [readme.txt]", got)
	}

	// The main window is exactly as it was: same tab objects, active index,
	// path, history, selection and listing. The Tester still shows it alone.
	if got := win.Tabs.Peek(); len(got) != len(mainTabs) || got[0] != mainTabs[0] {
		t.Errorf("main window tabs changed: %v, want %v", got, mainTabs)
	}
	if win.Active.Peek() != mainActive || win.ActiveTabPeek() != mainTab {
		t.Errorf("main active changed: %d (%v), want %d (main tab)", win.Active.Peek(), win.ActiveTabPeek(), mainActive)
	}
	if mainTab.CurrentPath.Peek() != beforePath || mainTab.CanBack.Peek() != beforeBack || mainTab.CanForward.Peek() != beforeForward {
		t.Errorf("main tab navigation state changed: path=%q back=%v forward=%v, want %q/%v/%v",
			mainTab.CurrentPath.Peek(), mainTab.CanBack.Peek(), mainTab.CanForward.Peek(), beforePath, beforeBack, beforeForward)
	}
	if got := directoryWindowSelected(mainTab); !slices.Equal(got, beforeSelection) {
		t.Errorf("main selection changed to %v, want %v", got, beforeSelection)
	}
	if got := directoryWindowEntryNames(mainTab); !slices.Equal(got, mainEntries) {
		t.Errorf("main entries changed to %v, want %v", got, mainEntries)
	}
	if !tt.HasExactText("app.log") || !tt.HasExactText("docs") || tt.HasExactText("readme.txt") {
		t.Errorf("main window listing changed in the Tester; texts: %q", tt.Texts())
	}
	if titles := tabsTitles(tt); !slices.Equal(titles, []string{"u"}) {
		t.Errorf("main window tab strip titles = %q, want [u]", titles)
	}

	// The Tester never had a native window: the manager only holds the model
	// through the app, and registers no native browser window.
	mgr := managerFor(a)
	mgr.mu.Lock()
	native, nativeBrowsers, nativeViewers := mgr.native, len(mgr.browsers), len(mgr.viewers)
	mgr.mu.Unlock()
	if native || nativeBrowsers != 0 || nativeViewers != 0 {
		t.Errorf("Tester path registered native windows: native=%v browsers=%d viewers=%d", native, nativeBrowsers, nativeViewers)
	}

	// Closing the new window removes only it and cancels its tab; the main
	// window keeps working, and the closed window's tab refuses navigation.
	mgr.closeBrowserWindow(nw)
	tt.Frame()
	if got := a.BrowserWindows(); len(got) != 1 || got[0] != win {
		t.Fatalf("BrowserWindows after closing the new window = %v, want [main]", got)
	}
	if got := win.Tabs.Peek(); len(got) != 1 || got[0] != mainTab || win.Active.Peek() != mainActive {
		t.Errorf("closing the new window changed the main window: tabs=%v active=%d", got, win.Active.Peek())
	}
	newTab.NavigateTo("/var")
	tt.Frame()
	if newTab.CurrentPath.Peek() != "/home/u/docs" {
		t.Errorf("closed window's tab still navigated to %q", newTab.CurrentPath.Peek())
	}
	if err := tt.Click("上一级"); err != nil {
		t.Fatalf("click 上一级 in main window after closing the new window: %v", err)
	}
	h.waitFor("main tab up at /home after closing the new window", func() bool {
		return win.ActiveTabPeek() == mainTab && mainTab.CurrentPath.Peek() == "/home" && mainTab.NavPhase.Peek() == app.NavReady
	})
	shellTestCheckDiagnostics(t, tt)
}

// TestDirectoryBlankMenuTargetsSelectedOrDefault drives the list pane's blank
// area menu: with a single selected directory it opens that directory; with
// no selection, a single selected file or multiple selections it opens the
// tab's current directory. File cells never offer the item, and the disabled
// state shows while disconnected. Each opened window loads on the shared
// connection without touching the main window.
func TestDirectoryBlankMenuTargetsSelectedOrDefault(t *testing.T) {
	fs := shellTestNewFS()
	h := shellTestMount(t, fs, config.Default(), 1100, 720)
	tt := h.tt
	a, win := h.a, h.a.MainWindow()
	h.connect("h.example", "u", 22)
	mainTab := win.ActiveTabPeek()

	blankPoint := func() mgo.Point {
		table, ok := tt.Find("文件列表")
		if !ok {
			t.Fatalf("file table not found; texts: %q", tt.Texts())
		}
		return mgo.Point{X: table.X + table.W/2, Y: table.Y + table.H - 12}
	}
	openFromBlank := func(what, wantDir string, wantEntries []string) *app.BrowserWindow {
		t.Helper()
		tt.RightClickAt(blankPoint())
		tt.Frame()
		enabled, present := directoryWindowMenuState(tt, "在新窗口打开")
		if !present || !enabled {
			t.Fatalf("%s: 在新窗口打开 present=%v enabled=%v; menu: %s", what, present, enabled, directoryWindowMenuSummary(tt))
		}
		before := len(a.BrowserWindows())
		if err := tt.ChooseMenuItem("在新窗口打开"); err != nil {
			t.Fatalf("%s: choose 在新窗口打开: %v", what, err)
		}
		tt.Frame()
		wins := a.BrowserWindows()
		if len(wins) != before+1 {
			t.Fatalf("%s: BrowserWindows = %d, want %d", what, len(wins), before+1)
		}
		nw := wins[len(wins)-1]
		if nw == nil || nw == win || len(nw.Tabs.Peek()) != 1 || nw.Active.Peek() != 0 {
			t.Fatalf("%s: new window malformed: %v", what, nw)
		}
		nt := nw.ActiveTabPeek()
		if nt.CurrentPath.Peek() != wantDir {
			t.Errorf("%s: new tab path = %q, want %q", what, nt.CurrentPath.Peek(), wantDir)
		}
		h.waitFor(what+": new tab ready", func() bool {
			return nt.CurrentPath.Peek() == wantDir && nt.NavPhase.Peek() == app.NavReady
		})
		if got := directoryWindowEntryNames(nt); !slices.Equal(got, wantEntries) {
			t.Errorf("%s: new window entries = %v, want %v", what, got, wantEntries)
		}
		if len(nt.Selected.PeekKeys()) != 0 || nt.CanBack.Peek() || nt.CanForward.Peek() {
			t.Errorf("%s: new tab inherited history/selection: selected=%v back=%v forward=%v", what, nt.Selected.PeekKeys(), nt.CanBack.Peek(), nt.CanForward.Peek())
		}
		// The main window is untouched in every case.
		if got := win.Tabs.Peek(); len(got) != 1 || got[0] != mainTab || win.Active.Peek() != 0 || win.ActiveTabPeek() != mainTab {
			t.Errorf("%s: main window changed: tabs=%v active=%d", what, got, win.Active.Peek())
		}
		if mainTab.CurrentPath.Peek() != "/home/u" || mainTab.NavPhase.Peek() != app.NavReady {
			t.Errorf("%s: main tab changed: path=%q nav=%v", what, mainTab.CurrentPath.Peek(), mainTab.NavPhase.Peek())
		}
		if got := directoryWindowConnectorCalls(h); got != 1 {
			t.Errorf("%s: connector calls = %d, want 1 shared connection", what, got)
		}
		return nw
	}
	closeWindow := func(nw *app.BrowserWindow) {
		t.Helper()
		managerFor(a).closeBrowserWindow(nw)
		tt.Frame()
		if got := a.BrowserWindows(); len(got) != 1 || got[0] != win {
			t.Fatalf("after closing the directory window: BrowserWindows = %v, want [main]", got)
		}
	}
	homeEntries := []string{"docs", "app.log", "link"}

	// 1) No selection: the blank-area menu acts on the current directory.
	menu := func() []string {
		tt.RightClickAt(blankPoint())
		tt.Frame()
		return tt.Menu()
	}
	gotMenu := menu()
	wantNoSelection := []string{"打开/预览", "在新窗口打开", "固定到快速访问", "下载到本地…", "复制远程路径", "刷新", "隐藏文件", "断开"}
	if !slices.Equal(gotMenu, wantNoSelection) {
		t.Fatalf("blank menu without selection = %q, want %q", gotMenu, wantNoSelection)
	}
	tt.CloseMenu()
	tt.Frame()
	closeWindow(openFromBlank("no selection", "/home/u", homeEntries))

	// 2) A single selected directory: the blank-area menu opens that directory.
	if err := tt.Click("docs"); err != nil {
		t.Fatalf("click docs: %v", err)
	}
	tt.Frame()
	if got := directoryWindowSelected(mainTab); !slices.Equal(got, []string{"/home/u/docs"}) {
		t.Fatalf("selection after clicking docs = %v, want [/home/u/docs]", got)
	}
	gotMenu = menu()
	if len(gotMenu) < 2 || gotMenu[0] != "打开" || gotMenu[1] != "在新窗口打开" {
		t.Fatalf("blank menu with docs selected = %q, want 打开 then 在新窗口打开", gotMenu)
	}
	tt.CloseMenu()
	tt.Frame()
	closeWindow(openFromBlank("selected directory", "/home/u/docs", []string{"readme.txt"}))
	if got := directoryWindowSelected(mainTab); !slices.Equal(got, []string{"/home/u/docs"}) {
		t.Errorf("main selection changed by opening the selected directory: %v", got)
	}

	// 3) A single selected file: the blank-area menu is the folder's menu, so
	// it opens the current directory, not the file.
	if err := tt.Click("app.log"); err != nil {
		t.Fatalf("click app.log: %v", err)
	}
	tt.Frame()
	if got := directoryWindowSelected(mainTab); !slices.Equal(got, []string{"/home/u/app.log"}) {
		t.Fatalf("selection after clicking app.log = %v, want [/home/u/app.log]", got)
	}
	gotMenu = menu()
	if len(gotMenu) < 2 || gotMenu[0] != "预览" || gotMenu[1] != "在新窗口打开" {
		t.Fatalf("blank menu with app.log selected = %q, want 预览 then 在新窗口打开", gotMenu)
	}
	tt.CloseMenu()
	tt.Frame()
	closeWindow(openFromBlank("selected file falls back to current directory", "/home/u", homeEntries))
	if got := directoryWindowSelected(mainTab); !slices.Equal(got, []string{"/home/u/app.log"}) {
		t.Errorf("main selection changed by opening the current directory: %v", got)
	}

	// 4) Multiple selected entries: the current directory again.
	mainTab.Selected.Replace("/home/u/docs", "/home/u/app.log")
	tt.Frame()
	windowsBefore := len(a.BrowserWindows())
	closeWindow(openFromBlank("multiple selection falls back to current directory", "/home/u", homeEntries))
	if windowsBefore != 1 {
		t.Errorf("windows before multiple-selection open = %d, want 1", windowsBefore)
	}

	// 5) A file cell's menu does not offer 在新窗口打开 and keeps its old
	// items, enabled states and order.
	mainTab.Selected.Replace("/home/u/app.log")
	tt.Frame()
	if err := tt.RightClick("app.log"); err != nil {
		t.Fatalf("right-click app.log row: %v", err)
	}
	tt.Frame()
	wantFileMenu := []string{"预览", "下载到本地…", "复制远程路径", "刷新", "隐藏文件", "断开"}
	if got := tt.Menu(); !slices.Equal(got, wantFileMenu) {
		t.Fatalf("file cell menu = %q, want %q", got, wantFileMenu)
	}
	for _, label := range tt.Menu() {
		if strings.Contains(label, "新窗口") {
			t.Errorf("file cell menu offers %q; 在新窗口打开 must be a directory-only action", label)
		}
	}
	if enabled, _ := directoryWindowMenuState(tt, "下载到本地…"); !enabled {
		t.Errorf("file cell menu: 下载到本地… should stay enabled for a selected ordinary file")
	}
	tt.CloseMenu()
	tt.Frame()

	// 6) Disconnected: the blank-area menu still carries the item, disabled,
	// and the other menu items keep their disconnected states.
	h.a.Disconnect()
	tt.Frame()
	if h.a.Phase.Peek() != app.PhaseDisconnected {
		t.Fatalf("Phase after Disconnect = %v, want PhaseDisconnected", h.a.Phase.Peek())
	}
	if err := tt.RightClick("连接到 Linux 主机后，可在这里只读浏览远程文件。"); err != nil {
		t.Fatalf("right-click disconnected empty state: %v", err)
	}
	tt.Frame()
	wantDisconnected := []string{"打开/预览", "在新窗口打开", "固定到快速访问", "下载到本地…", "复制远程路径", "刷新", "隐藏文件", "连接…"}
	if got := tt.Menu(); !slices.Equal(got, wantDisconnected) {
		t.Fatalf("disconnected menu = %q, want %q", got, wantDisconnected)
	}
	if enabled, present := directoryWindowMenuState(tt, "在新窗口打开"); !present || enabled {
		t.Errorf("disconnected 在新窗口打开 present=%v enabled=%v, want present and disabled; menu: %s", present, enabled, directoryWindowMenuSummary(tt))
	}
	if got := len(a.BrowserWindows()); got != 1 {
		t.Errorf("windows after disconnect = %d, want 1", got)
	}
	tt.CloseMenu()
	tt.Frame()
	shellTestCheckDiagnostics(t, tt)
}

// TestDirectoryWindowCleanupWithMainWindow checks the manager's lifetime
// rules for directory windows under the Tester: closing one detaches only its
// own model; closing the main window runs the unified cleanup (every tab's
// work is stopped, the app shuts down and its manager is forgotten), and no
// more directory windows can be opened afterwards.
func TestDirectoryWindowCleanupWithMainWindow(t *testing.T) {
	fs := shellTestNewFS()
	h := shellTestMount(t, fs, config.Default(), 1000, 640)
	tt := h.tt
	a, win := h.a, h.a.MainWindow()
	h.connect("h.example", "u", 22)
	mgr := managerFor(a)

	openDocs := func() *app.BrowserWindow {
		t.Helper()
		if err := tt.RightClick("docs"); err != nil {
			t.Fatalf("right-click docs: %v", err)
		}
		tt.Frame()
		if err := tt.ChooseMenuItem("在新窗口打开"); err != nil {
			t.Fatalf("choose 在新窗口打开: %v", err)
		}
		tt.Frame()
		wins := a.BrowserWindows()
		nw := wins[len(wins)-1]
		if nw == nil || nw == win || len(wins) < 2 {
			t.Fatalf("no new window after choosing 在新窗口打开: %v", wins)
		}
		tab := nw.ActiveTabPeek()
		h.waitFor("directory window ready at docs", func() bool {
			return tab != nil && tab.CurrentPath.Peek() == "/home/u/docs" && tab.NavPhase.Peek() == app.NavReady
		})
		return nw
	}
	first := openDocs()
	second := openDocs()
	if first == second {
		t.Fatalf("two opens returned the same window %v", first)
	}
	if got := a.BrowserWindows(); len(got) != 3 || got[0] != win || got[1] != first || got[2] != second {
		t.Fatalf("BrowserWindows = %v, want [main first second]", got)
	}
	firstTab, secondTab := first.ActiveTabPeek(), second.ActiveTabPeek()

	// Closing the first directory window leaves the main window and the
	// second directory window intact.
	mgr.closeBrowserWindow(first)
	tt.Frame()
	if got := a.BrowserWindows(); len(got) != 2 || got[0] != win || got[1] != second {
		t.Fatalf("BrowserWindows after closing first = %v, want [main second]", got)
	}
	if secondTab.CurrentPath.Peek() != "/home/u/docs" || secondTab.NavPhase.Peek() != app.NavReady {
		t.Errorf("closing the first directory window disturbed the second: path=%q nav=%v", secondTab.CurrentPath.Peek(), secondTab.NavPhase.Peek())
	}
	if firstTab.CurrentPath.Peek() != "/home/u/docs" || a.Phase.Peek() != app.PhaseConnected {
		t.Errorf("closing the first directory window changed the app: first=%q phase=%v", firstTab.CurrentPath.Peek(), a.Phase.Peek())
	}
	firstTab.Refresh()
	tt.Frame()
	if firstTab.NavPhase.Peek() != app.NavReady {
		t.Errorf("closed window's tab restarted work: nav=%v", firstTab.NavPhase.Peek())
	}

	// Closing the main window is the app's unified cleanup: the manager goes
	// away with the app, other windows' work stops, and new windows are
	// refused because the app has shut down.
	tt.Close()
	h.closed = true
	if _, ok := windowManagers.Load(a); ok {
		t.Errorf("window manager still registered after the main window closed")
	}
	if got := a.OpenDirectoryInNewWindow("/var"); got != nil {
		t.Errorf("OpenDirectoryInNewWindow after closing the main window = %v, want nil", got)
	}
	secondTab.Refresh()
	secondTab.NavigateTo("/var")
	if secondTab.CurrentPath.Peek() != "/home/u/docs" || secondTab.NavPhase.Peek() != app.NavReady {
		t.Errorf("directory window's tab still worked after the main window closed: path=%q nav=%v", secondTab.CurrentPath.Peek(), secondTab.NavPhase.Peek())
	}
}
