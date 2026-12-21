package ui

import (
	"slices"
	"testing"

	"linux-file-look/internal/app"
	"linux-file-look/internal/config"
)

func tabMenuSetup(t *testing.T, targets ...string) (*shellTestHarness, *app.BrowserWindow, []*app.BrowserTab) {
	t.Helper()
	h := shellTestMount(t, shellTestNewFS(), config.Default(), 1200, 760)
	h.connect("h.example", "u", 22)
	win := h.a.BrowserWindows()[0]
	tabs := make([]*app.BrowserTab, 0, len(targets))
	for i, target := range targets {
		var tab *app.BrowserTab
		if i == 0 {
			tab = win.ActiveTabPeek()
		} else {
			tab = tabsNewTabAtHome(t, h)
		}
		if target != "/home/u" {
			tab.NavigateTo(target)
			h.waitFor("tab ready at "+target, func() bool {
				return tab.CurrentPath.Peek() == target && tab.NavPhase.Peek() == app.NavReady
			})
		}
		tabs = append(tabs, tab)
	}
	h.tt.Frame()
	return h, win, tabs
}

func tabMenuOpen(t *testing.T, h *shellTestHarness, title string) {
	t.Helper()
	rect := tabsRect(t, h.tt, title)
	h.tt.RightClickAt(rect.Center())
	h.tt.Frame()
}

func TestTabContextMenuItemsAndBoundaryStates(t *testing.T) {
	h, win, tabs := tabMenuSetup(t, "/home/u", "/var")
	tt, a := h.tt, h.a
	wantMenu := []string{
		"复制标签页", "在新窗口打开", "独立窗口打开", "-",
		"关闭其他标签页", "关闭左侧标签页", "关闭右侧标签页",
	}
	checkState := func(what string, disabled map[string]bool) {
		t.Helper()
		got := tt.Menu()
		if !slices.Equal(got, wantMenu) {
			t.Fatalf("%s menu = %q, want %q", what, got, wantMenu)
		}
		items := shellTestMenuItems(tt)
		for label, wantDisabled := range disabled {
			enabled, present := items[label]
			if !present {
				t.Errorf("%s menu is missing %q", what, label)
				continue
			}
			if enabled == wantDisabled {
				t.Errorf("%s menu item %q enabled=%v, want disabled=%v", what, label, enabled, wantDisabled)
			}
		}
	}
	allEnabled := func() map[string]bool {
		return map[string]bool{
			"复制标签页": false, "在新窗口打开": false, "独立窗口打开": false,
			"关闭其他标签页": false, "关闭左侧标签页": false, "关闭右侧标签页": false,
		}
	}

	// Right-clicking the inactive left tab targets it without activating it.
	if got, ok := tabsActiveTitle(tt); !ok || got != "var" {
		t.Fatalf("active before right-click = %q (ok=%v), want var", got, ok)
	}
	tabMenuOpen(t, h, "u")
	states := allEnabled()
	states["关闭左侧标签页"] = true
	checkState("left tab", states)
	tt.CloseMenu()
	tt.Frame()
	if win.ActiveTabPeek() != tabs[1] || win.Active.Peek() != 1 {
		t.Fatalf("right-click changed active tab index/tab: %d (%v), want 1 (var)", win.Active.Peek(), win.ActiveTabPeek())
	}

	// The rightmost tab cannot close tabs to its right.
	tabMenuOpen(t, h, "var")
	states = allEnabled()
	states["关闭右侧标签页"] = true
	checkState("right tab", states)
	tt.CloseMenu()
	tt.Frame()

	// A lone tab has nothing beside it to close; copy and move stay enabled.
	win.CloseTab(1)
	tt.Frame()
	if got := tabsTitles(tt); !slices.Equal(got, []string{"u"}) {
		t.Fatalf("titles before lone-tab menu = %q, want [u]", got)
	}
	tabMenuOpen(t, h, "u")
	states = allEnabled()
	states["关闭其他标签页"] = true
	states["关闭左侧标签页"] = true
	states["关闭右侧标签页"] = true
	checkState("lone tab", states)
	tt.CloseMenu()
	tt.Frame()
	if got := a.BrowserWindows(); len(got) != 1 || len(win.Tabs.Peek()) != 1 || win.ActiveTabPeek() != tabs[0] {
		t.Fatalf("menu inspection changed window/tabs: windows=%v tabs=%v", got, win.Tabs.Peek())
	}
	shellTestCheckDiagnostics(t, tt)
}

func TestTabContextMenuDuplicateStaysInWindow(t *testing.T) {
	h, win, tabs := tabMenuSetup(t, "/home/u", "/var")
	tt, a := h.tt, h.a
	original, other := tabs[0], tabs[1]
	original.Selected.Replace("/home/u/app.log")
	original.SyncSelection([]string{"/home/u/app.log"})
	tt.Frame()

	tabMenuOpen(t, h, "u")
	if err := tt.ChooseMenuItem("复制标签页"); err != nil {
		t.Fatalf("choose 复制标签页: %v", err)
	}
	tt.Frame()

	if got := a.BrowserWindows(); len(got) != 1 || got[0] != win {
		t.Fatalf("duplicate tab changed windows: %v", got)
	}
	gotTabs := win.Tabs.Peek()
	if len(gotTabs) != 3 || gotTabs[0] != original || gotTabs[2] != other {
		t.Fatalf("tabs after duplicate = %v, want [original copy other]", gotTabs)
	}
	clone := gotTabs[1]
	if clone == nil || clone == original || clone == other {
		t.Fatalf("duplicate = %v, want a fresh tab", clone)
	}
	if win.Active.Peek() != 1 || win.ActiveTabPeek() != clone {
		t.Fatalf("active after duplicate = %d (%v), want 1 (copy)", win.Active.Peek(), win.ActiveTabPeek())
	}
	if clone.CurrentPath.Peek() != "/home/u" || clone.NavPhase.Peek() != app.NavReady || len(clone.Entries.Peek()) != 3 {
		t.Fatalf("duplicate state path=%q nav=%v entries=%d, want ready home snapshot", clone.CurrentPath.Peek(), clone.NavPhase.Peek(), len(clone.Entries.Peek()))
	}
	if clone.Selected.PeekLen() != 1 || clone.Selected.PeekHas("/home/u/app.log") != true {
		t.Fatalf("duplicate selection = %v, want copied app.log", clone.Selected.PeekKeys())
	}
	if original.CurrentPath.Peek() != "/home/u" || original.NavPhase.Peek() != app.NavReady || original.Selected.PeekLen() != 1 {
		t.Fatalf("source changed after duplicate: path=%q nav=%v selected=%v", original.CurrentPath.Peek(), original.NavPhase.Peek(), original.Selected.PeekKeys())
	}
	if other.CurrentPath.Peek() != "/var" || other.NavPhase.Peek() != app.NavReady {
		t.Fatalf("neighbor changed after duplicate: path=%q nav=%v", other.CurrentPath.Peek(), other.NavPhase.Peek())
	}
	if got := tabsTitles(tt); !slices.Equal(got, []string{"u", "u", "var"}) {
		t.Fatalf("visible titles after duplicate = %q, want [u u var]", got)
	}
	if !tt.HasExactText("app.log") || !tt.HasText("3 项") {
		t.Fatalf("view is not showing the active copy's home listing; texts: %q", tt.Texts())
	}
	shellTestCheckDiagnostics(t, tt)
}

func TestTabContextMenuCopyOpensNewWindow(t *testing.T) {
	h, win, tabs := tabMenuSetup(t, "/home/u", "/var")
	tt, a := h.tt, h.a
	original, other := tabs[0], tabs[1]
	original.Selected.Replace("/home/u/app.log")
	original.SyncSelection([]string{"/home/u/app.log"})
	callsBefore := directoryWindowConnectorCalls(h)
	tt.Frame()

	tabMenuOpen(t, h, "u")
	if err := tt.ChooseMenuItem("在新窗口打开"); err != nil {
		t.Fatalf("choose 在新窗口打开: %v", err)
	}
	tt.Frame()

	wins := a.BrowserWindows()
	if len(wins) != 2 || wins[0] != win {
		t.Fatalf("BrowserWindows after copy-to-window = %v, want [source new]", wins)
	}
	nw := wins[1]
	if nw == nil || nw == win {
		t.Fatalf("new window = %v, want a distinct peer", nw)
	}
	newTabs := nw.Tabs.Peek()
	if len(newTabs) != 1 || newTabs[0] == nil || newTabs[0] == original || nw.Active.Peek() != 0 {
		t.Fatalf("new window state tabs=%v active=%d, want one fresh active copy", newTabs, nw.Active.Peek())
	}
	clone := newTabs[0]
	if clone.CurrentPath.Peek() != "/home/u" || clone.NavPhase.Peek() != app.NavReady || len(clone.Entries.Peek()) != 3 {
		t.Fatalf("new-window copy state path=%q nav=%v entries=%d, want ready home snapshot", clone.CurrentPath.Peek(), clone.NavPhase.Peek(), len(clone.Entries.Peek()))
	}
	if clone.Selected.PeekLen() != 1 || !clone.Selected.PeekHas("/home/u/app.log") {
		t.Fatalf("new-window copy selection = %v, want copied app.log", clone.Selected.PeekKeys())
	}

	// The source window keeps both tabs, its active tab, and the original.
	if got := win.Tabs.Peek(); len(got) != 2 || got[0] != original || got[1] != other {
		t.Fatalf("source tabs changed by copy-to-window: %v", got)
	}
	if win.Active.Peek() != 1 || win.ActiveTabPeek() != other {
		t.Fatalf("source active changed by copy-to-window: %d (%v)", win.Active.Peek(), win.ActiveTabPeek())
	}
	if original.CurrentPath.Peek() != "/home/u" || original.NavPhase.Peek() != app.NavReady || len(original.Selected.PeekKeys()) != 1 {
		t.Fatalf("source tab changed by copy-to-window: path=%q nav=%v selected=%v", original.CurrentPath.Peek(), original.NavPhase.Peek(), original.Selected.PeekKeys())
	}
	if got := tabsTitles(tt); !slices.Equal(got, []string{"u", "var"}) {
		t.Fatalf("source titles after copy-to-window = %q, want [u var]", got)
	}
	if got := directoryWindowConnectorCalls(h); got != callsBefore {
		t.Fatalf("copy-to-window opened a new SSH connection: calls %d -> %d", callsBefore, got)
	}
	shellTestCheckDiagnostics(t, tt)
}

func TestTabContextMenuIndependentWindowMovesClickedTab(t *testing.T) {
	h, win, tabs := tabMenuSetup(t, "/home/u", "/var")
	tt, a := h.tt, h.a
	moving, other := tabs[0], tabs[1]
	callsBefore := directoryWindowConnectorCalls(h)

	// Move the inactive clicked tab, not the active neighbor.
	tabMenuOpen(t, h, "u")
	if err := tt.ChooseMenuItem("独立窗口打开"); err != nil {
		t.Fatalf("choose 独立窗口打开: %v", err)
	}
	tt.Frame()

	wins := a.BrowserWindows()
	if len(wins) != 2 || wins[0] != win {
		t.Fatalf("BrowserWindows after independent move = %v, want [source new]", wins)
	}
	moved := wins[1]
	if moved == nil || moved == win {
		t.Fatalf("independent destination = %v, want a new peer", moved)
	}
	if got := moved.Tabs.Peek(); len(got) != 1 || got[0] != moving || moved.Active.Peek() != 0 || moved.ActiveTabPeek() != moving {
		t.Fatalf("destination state tabs=%v active=%d, want the same moved tab active", got, moved.Active.Peek())
	}
	if moving.CurrentPath.Peek() != "/home/u" || moving.NavPhase.Peek() != app.NavReady || len(moving.Entries.Peek()) != 3 {
		t.Fatalf("moved tab lost state: path=%q nav=%v entries=%d", moving.CurrentPath.Peek(), moving.NavPhase.Peek(), len(moving.Entries.Peek()))
	}
	if got := win.Tabs.Peek(); len(got) != 1 || got[0] != other || win.ActiveTabPeek() != other {
		t.Fatalf("source state after moving one tab: tabs=%v active=%v, want [var]", got, win.ActiveTabPeek())
	}
	if got := tabsTitles(tt); !slices.Equal(got, []string{"var"}) {
		t.Fatalf("source titles after independent move = %q, want [var]", got)
	}
	if got := directoryWindowConnectorCalls(h); got != callsBefore {
		t.Fatalf("independent move opened a new SSH connection: calls %d -> %d", callsBefore, got)
	}

	// Moving the source's final tab closes that now-empty source and keeps the
	// destination and shared connection alive.
	tabMenuOpen(t, h, "var")
	if err := tt.ChooseMenuItem("独立窗口打开"); err != nil {
		t.Fatalf("choose 独立窗口打开 for last tab: %v", err)
	}
	tt.Frame()
	wins = a.BrowserWindows()
	if len(wins) != 2 || wins[0] != moved {
		t.Fatalf("BrowserWindows after moving last source tab = %v, want [first destination second destination]", wins)
	}
	lastDestination := wins[1]
	if lastDestination == nil || lastDestination == moved || lastDestination == win {
		t.Fatalf("second destination = %v, want a fresh peer", lastDestination)
	}
	if got := lastDestination.Tabs.Peek(); len(got) != 1 || got[0] != other || lastDestination.ActiveTabPeek() != other {
		t.Fatalf("second destination tabs/active wrong: %v / %v", got, lastDestination.ActiveTabPeek())
	}
	if got := win.Tabs.Peek(); len(got) != 0 || win.ActiveTabPeek() != nil {
		t.Fatalf("emptied source still has tabs: %v", got)
	}
	if a.Phase.Peek() != app.PhaseConnected || moving.CurrentPath.Peek() != "/home/u" || moving.NavPhase.Peek() != app.NavReady ||
		other.CurrentPath.Peek() != "/var" || other.NavPhase.Peek() != app.NavReady {
		t.Fatalf("moving final tab disturbed peer/session: phase=%v moving=%q/%v other=%q/%v", a.Phase.Peek(), moving.CurrentPath.Peek(), moving.NavPhase.Peek(), other.CurrentPath.Peek(), other.NavPhase.Peek())
	}
	if got := directoryWindowConnectorCalls(h); got != callsBefore {
		t.Fatalf("moving final tab opened a new SSH connection: calls %d -> %d", callsBefore, got)
	}
}

func TestTabContextMenuCloseSiblings(t *testing.T) {
	targets := []string{"/home/u", "/home/u/docs", "/var", "/var/log"}
	titles := []string{"u", "docs", "var", "log"}
	cases := []struct {
		name       string
		active     int
		click      int
		item       string
		wantSel    []int
		wantTitles []string
		wantActive int
		wantText   string
	}{
		{
			name: "close other tabs around inactive target", active: 3, click: 1, item: "关闭其他标签页",
			wantSel: []int{1}, wantTitles: []string{"docs"}, wantActive: 1, wantText: "readme.txt",
		},
		{
			name: "close tabs left of target keeps active on right", active: 3, click: 2, item: "关闭左侧标签页",
			wantSel: []int{2, 3}, wantTitles: []string{"var", "log"}, wantActive: 3, wantText: "0 项",
		},
		{
			name: "close tabs right of target keeps active on left", active: 0, click: 1, item: "关闭右侧标签页",
			wantSel: []int{0, 1}, wantTitles: []string{"u", "docs"}, wantActive: 0, wantText: "app.log",
		},
		{
			name: "close tabs right selects target when active is closed", active: 3, click: 1, item: "关闭右侧标签页",
			wantSel: []int{0, 1}, wantTitles: []string{"u", "docs"}, wantActive: 1, wantText: "readme.txt",
		},
		{
			name: "close tabs left selects target when active is closed", active: 0, click: 2, item: "关闭左侧标签页",
			wantSel: []int{2, 3}, wantTitles: []string{"var", "log"}, wantActive: 2, wantText: "log",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			h, win, tabs := tabMenuSetup(t, targets...)
			tt, a := h.tt, h.a
			win.Active.Set(tc.active)
			tt.Frame()
			tabMenuOpen(t, h, titles[tc.click])
			if err := tt.ChooseMenuItem(tc.item); err != nil {
				t.Fatalf("choose %s: %v", tc.item, err)
			}
			tt.Frame()

			wantTabs := make([]*app.BrowserTab, 0, len(tc.wantSel))
			wanted := make(map[*app.BrowserTab]bool, len(tc.wantSel))
			for _, idx := range tc.wantSel {
				wantTabs = append(wantTabs, tabs[idx])
				wanted[tabs[idx]] = true
			}
			gotTabs := win.Tabs.Peek()
			if len(gotTabs) != len(wantTabs) {
				t.Fatalf("tabs after %s = %d, want %d", tc.item, len(gotTabs), len(wantTabs))
			}
			for i := range wantTabs {
				if gotTabs[i] != wantTabs[i] {
					t.Fatalf("tab %d after %s is not the expected surviving tab", i, tc.item)
				}
			}
			if win.ActiveTabPeek() != tabs[tc.wantActive] || win.Active.Peek() < 0 || win.Active.Peek() >= len(gotTabs) {
				t.Fatalf("active after %s = %d (%v), want tab %d", tc.item, win.Active.Peek(), win.ActiveTabPeek(), tc.wantActive)
			}
			if got := tabsTitles(tt); !slices.Equal(got, tc.wantTitles) {
				t.Fatalf("visible titles after %s = %q, want %q", tc.item, got, tc.wantTitles)
			}
			if title, ok := tabsActiveTitle(tt); !ok || title != titles[tc.wantActive] {
				t.Fatalf("chosen visible tab after %s = %q (ok=%v), want %q", tc.item, title, ok, titles[tc.wantActive])
			}
			if !tt.HasExactText(tc.wantText) {
				t.Fatalf("active listing after %s does not show %q; texts: %q", tc.item, tc.wantText, tt.Texts())
			}
			if got := a.BrowserWindows(); len(got) != 1 || got[0] != win {
				t.Fatalf("bulk close changed windows: %v", got)
			}
			if a.Phase.Peek() != app.PhaseConnected {
				t.Fatalf("bulk close disturbed the shared connection: phase=%v", a.Phase.Peek())
			}
			// Closed tabs stay closed even if an old reference requests work.
			for i, tab := range tabs {
				if wanted[tab] {
					continue
				}
				pathBefore := tab.CurrentPath.Peek()
				phaseBefore := tab.NavPhase.Peek()
				tab.Refresh()
				if tab.CurrentPath.Peek() != pathBefore || tab.NavPhase.Peek() != phaseBefore {
					t.Errorf("closed tab %d restarted work on Refresh: %q/%v -> %q/%v", i, pathBefore, phaseBefore, tab.CurrentPath.Peek(), tab.NavPhase.Peek())
				}
			}
			shellTestCheckDiagnostics(t, tt)
		})
	}
}
