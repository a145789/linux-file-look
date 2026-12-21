package app

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"testing"

	"github.com/egoist/mygo/ui"

	"linux-file-look/internal/remote"
)

func tabActionDebug(tabs []*BrowserTab) []string {
	out := make([]string, 0, len(tabs))
	for _, tab := range tabs {
		if tab == nil {
			out = append(out, "<nil>")
			continue
		}
		out = append(out, tab.ID+":"+tab.CurrentPath.Peek())
	}
	return out
}

func TestDuplicateTabCopiesSnapshotAndStaysIndependent(t *testing.T) {
	f := newBrowserFixture(t)
	f.env.connectOK()
	a := f.a
	win := a.BrowserWindows()[0]
	source := win.ActiveTabPeek()

	source.NavigateTo(f.docs)
	f.env.waitTabReady("source docs ready", source, f.docs)
	source.NavigateTo(f.sub)
	f.env.waitTabReady("source sub ready", source, f.sub)
	source.Back()
	f.env.waitTabReady("source back at docs", source, f.docs)
	notePath := f.docs + "/note.txt"
	source.Selected.Replace(notePath)
	source.SyncSelection([]string{notePath})
	customSort := ui.SortOrder{Column: "size", Descending: true}
	source.SortOrder.Set(customSort)
	source.ViewMode.Set(ViewLargeIcons)
	listsBefore := len(f.fsys.listCallSnapshot())

	clone := a.DuplicateTab(source)
	if clone == nil || clone == source || clone.ID == "" || clone.ID == source.ID {
		t.Fatalf("DuplicateTab returned %+v, want a fresh distinct tab", clone)
	}
	if clone.app != a || clone.window != win {
		t.Fatalf("duplicate ownership app=%v window=%v, want source app/window", clone.app, clone.window)
	}
	if got := win.Tabs.Peek(); len(got) != 2 || got[0] != source || got[1] != clone {
		t.Fatalf("tabs after DuplicateTab = %v, want [source clone] adjacent", got)
	}
	if win.Active.Peek() != 1 || win.ActiveTabPeek() != clone {
		t.Fatalf("active after DuplicateTab = %d (%v), want 1 (clone)", win.Active.Peek(), win.ActiveTabPeek())
	}
	if a.legacyTab != source || len(a.BrowserWindows()) != 1 {
		t.Fatal("duplicating a tab changed the compatibility tab or opened another window")
	}

	if clone.CurrentPath.Peek() != f.docs || clone.NavPhase.Peek() != NavReady || clone.NavError.Peek() != "" {
		t.Fatalf("duplicate state path=%q nav=%v err=%q, want ready docs", clone.CurrentPath.Peek(), clone.NavPhase.Peek(), clone.NavError.Peek())
	}
	if !reflect.DeepEqual(clone.Entries.Peek(), source.Entries.Peek()) || len(clone.Entries.Peek()) != 2 {
		t.Fatalf("duplicate entries = %v, want source docs listing", entryNames(clone.Entries.Peek()))
	}
	if !reflect.DeepEqual(clone.back, source.back) || !reflect.DeepEqual(clone.forward, source.forward) {
		t.Fatalf("duplicate history back=%v forward=%v, want copied back=%v forward=%v", clone.back, clone.forward, source.back, source.forward)
	}
	if !clone.CanBack.Peek() || !clone.CanForward.Peek() || clone.SortOrder.Peek() != customSort {
		t.Fatalf("duplicate history flags/sort = %v/%v/%+v, want copied state", clone.CanBack.Peek(), clone.CanForward.Peek(), clone.SortOrder.Peek())
	}
	if got := clone.ViewMode.Peek(); got != ViewLargeIcons {
		t.Fatalf("duplicate view mode = %v, want large icons inherited from source", got)
	}
	if got := clone.Selected.PeekKeys(); !reflect.DeepEqual(got, []string{notePath}) {
		t.Fatalf("duplicate selection = %v, want [%s]", got, notePath)
	}
	if !reflect.DeepEqual(clone.lastSelection, []string{notePath}) {
		t.Fatalf("duplicate lastSelection = %v, want [%s]", clone.lastSelection, notePath)
	}
	if got := len(f.fsys.listCallSnapshot()); got != listsBefore {
		t.Fatalf("duplicating a ready tab listed remotely: calls %d -> %d", listsBefore, got)
	}

	// Changing the copy's selection, sort and navigation leaves the source
	// and its history/selection snapshot untouched.
	otherPath := f.docs + "/sub"
	clone.Selected.Replace(otherPath)
	clone.SyncSelection([]string{otherPath})
	clone.SortOrder.Set(DefaultSortOrder())
	clone.ViewMode.Set(ViewList)
	clone.NavigateTo(f.etc)
	f.env.waitTabReady("duplicate navigated to etc", clone, f.etc)
	if source.CurrentPath.Peek() != f.docs || source.NavPhase.Peek() != NavReady {
		t.Fatalf("navigating duplicate changed source: path=%q nav=%v", source.CurrentPath.Peek(), source.NavPhase.Peek())
	}
	if !reflect.DeepEqual(source.back, []string{f.home}) || !reflect.DeepEqual(source.forward, []string{f.sub}) {
		t.Fatalf("navigating duplicate changed source history: back=%v forward=%v", source.back, source.forward)
	}
	if got := source.Selected.PeekKeys(); !reflect.DeepEqual(got, []string{notePath}) || source.SortOrder.Peek() != customSort || source.ViewMode.Peek() != ViewLargeIcons {
		t.Fatalf("changing duplicate leaked into source selection/sort/view: %v / %+v / %v", got, source.SortOrder.Peek(), source.ViewMode.Peek())
	}
	if !reflect.DeepEqual(clone.back, []string{f.home, f.docs}) || clone.CanForward.Peek() {
		t.Fatalf("duplicate did not navigate from its copied history: back=%v canForward=%v", clone.back, clone.CanForward.Peek())
	}

	// Closing the copy leaves the source as the sole live tab.
	win.CloseTab(1)
	if !clone.closed || source.closed {
		t.Fatalf("closing duplicate closed flags clone=%v source=%v, want true/false", clone.closed, source.closed)
	}
	if got := win.Tabs.Peek(); len(got) != 1 || got[0] != source || win.ActiveTabPeek() != source {
		t.Fatalf("window after closing duplicate: tabs=%v active=%v", got, win.ActiveTabPeek())
	}
}

func TestDuplicateLoadingTabStartsIndependentLoad(t *testing.T) {
	f := newBrowserFixture(t)
	f.env.connectOK()
	a := f.a
	win := a.BrowserWindows()[0]
	source := win.ActiveTabPeek()

	entered := make(chan context.Context, 2)
	release := make(chan struct{})
	var releaseOnce sync.Once
	defer closeChannelOnce(release, &releaseOnce)
	f.fsys.setListHook(func(ctx context.Context, dir string) ([]remote.Entry, error) {
		if dir != f.etc {
			return nil, errors.New("unexpected List " + dir)
		}
		entered <- ctx
		<-release // ignore cancellation: the closed-tab guard must reject late results
		return []remote.Entry{fileEntry(f.etc+"/hosts", []byte("hosts-data"), f.mod)}, nil
	})

	source.NavigateTo(f.etc)
	sourceCtx := waitValue(t, entered, "source etc List entered")
	clone := a.DuplicateTab(source)
	if clone == nil {
		t.Fatal("DuplicateTab while loading returned nil")
	}
	cloneCtx := waitValue(t, entered, "duplicate etc List entered")
	if cloneCtx == sourceCtx {
		t.Fatal("duplicate shared the source tab's List context")
	}
	if !clone.CanBack.Peek() || len(clone.back) != 1 || clone.back[0] != f.home {
		t.Fatalf("loading duplicate did not copy history: back=%v canBack=%v", clone.back, clone.CanBack.Peek())
	}
	if source.NavPhase.Peek() != NavLoading || clone.NavPhase.Peek() != NavLoading || clone.CurrentPath.Peek() != f.etc {
		t.Fatalf("loading states source=%v clone=%v path=%q, want both loading /etc", source.NavPhase.Peek(), clone.NavPhase.Peek(), clone.CurrentPath.Peek())
	}

	// Closing the source cancels only its load. Its worker ignores context and
	// returns later; the duplicate's context stays alive and its result lands.
	win.CloseTab(0)
	select {
	case <-sourceCtx.Done():
	default:
		t.Fatal("closing source did not cancel its List context")
	}
	select {
	case <-cloneCtx.Done():
		t.Fatal("closing source canceled the duplicate's independent load")
	default:
	}
	closeChannelOnce(release, &releaseOnce)
	f.env.waitTabReady("duplicate etc ready after source closed", clone, f.etc)
	if got := entryNames(clone.Entries.Peek()); !reflect.DeepEqual(got, []string{"hosts"}) {
		t.Fatalf("duplicate entries after load = %v, want [hosts]", got)
	}
	if !source.closed || clone.closed {
		t.Fatalf("tab closed flags source=%v clone=%v, want true/false", source.closed, clone.closed)
	}
	if got := win.Tabs.Peek(); len(got) != 1 || got[0] != clone || a.legacyTab != clone {
		t.Fatalf("surviving tabs/legacy = %v/%v, want the duplicate", got, a.legacyTab)
	}
	if source.NavPhase.Peek() != NavLoading || len(source.Entries.Peek()) != 0 {
		t.Fatalf("late source result changed closed source: nav=%v entries=%v", source.NavPhase.Peek(), entryNames(source.Entries.Peek()))
	}
}

func TestDuplicateTabInNewWindowLeavesSourceUntouched(t *testing.T) {
	f := newBrowserFixture(t)
	f.env.connectOK()
	a := f.a
	sourceWin := a.BrowserWindows()[0]
	source := sourceWin.ActiveTabPeek()
	source.NavigateTo(f.docs)
	f.env.waitTabReady("source docs ready", source, f.docs)
	notePath := f.docs + "/note.txt"
	source.Selected.Replace(notePath)
	source.SyncSelection([]string{notePath})
	customSort := ui.SortOrder{Column: "type", Descending: true}
	source.SortOrder.Set(customSort)
	listsBefore := len(f.fsys.listCallSnapshot())

	nw := a.DuplicateTabInNewWindow(source)
	if nw == nil || nw == sourceWin {
		t.Fatalf("DuplicateTabInNewWindow returned %v, want a fresh window", nw)
	}
	if got := a.BrowserWindows(); len(got) != 2 || got[0] != sourceWin || got[1] != nw {
		t.Fatalf("BrowserWindows = %v, want [source new]", got)
	}
	tabs := nw.Tabs.Peek()
	if len(tabs) != 1 || tabs[0] == nil || tabs[0] == source || tabs[0].window != nw || nw.Active.Peek() != 0 {
		t.Fatalf("new window state tabs=%v active=%d, want one fresh active copy", tabs, nw.Active.Peek())
	}
	clone := tabs[0]
	if clone.CurrentPath.Peek() != f.docs || clone.NavPhase.Peek() != NavReady || len(clone.Entries.Peek()) != 2 {
		t.Fatalf("new-window copy state path=%q nav=%v entries=%v, want ready docs snapshot", clone.CurrentPath.Peek(), clone.NavPhase.Peek(), entryNames(clone.Entries.Peek()))
	}
	if got := clone.Selected.PeekKeys(); !reflect.DeepEqual(got, []string{notePath}) || clone.SortOrder.Peek() != customSort {
		t.Fatalf("new-window copy selection/sort = %v / %+v, want copied state", got, clone.SortOrder.Peek())
	}
	if len(clone.back) != 1 || clone.back[0] != f.home || clone.CanBack.Peek() != true {
		t.Fatalf("new-window copy history = back=%v canBack=%v, want [home]", clone.back, clone.CanBack.Peek())
	}
	if got := len(f.fsys.listCallSnapshot()); got != listsBefore {
		t.Fatalf("copying a ready tab into a new window listed remotely: calls %d -> %d", listsBefore, got)
	}
	if got := sourceWin.Tabs.Peek(); len(got) != 1 || got[0] != source || sourceWin.ActiveTabPeek() != source {
		t.Fatalf("source window changed: tabs=%v active=%v", got, sourceWin.ActiveTabPeek())
	}
	if source.CurrentPath.Peek() != f.docs || source.closed || len(source.Selected.PeekKeys()) != 1 {
		t.Fatalf("source tab changed by new-window copy: path=%q closed=%v selected=%v", source.CurrentPath.Peek(), source.closed, source.Selected.PeekKeys())
	}

	clone.NavigateTo(f.etc)
	f.env.waitTabReady("new-window copy navigated to etc", clone, f.etc)
	if source.CurrentPath.Peek() != f.docs || source.NavPhase.Peek() != NavReady || len(source.Entries.Peek()) != 2 {
		t.Fatalf("navigating new-window copy changed source: path=%q nav=%v entries=%d", source.CurrentPath.Peek(), source.NavPhase.Peek(), len(source.Entries.Peek()))
	}
	if a.legacyTab != source || a.Phase.Peek() != PhaseConnected {
		t.Fatal("new-window copy changed the source window's legacy tab or shared connection")
	}

	a.RemoveBrowserWindow(nw)
	if got := a.BrowserWindows(); len(got) != 1 || got[0] != sourceWin {
		t.Fatalf("BrowserWindows after closing copied window = %v, want [source]", got)
	}
	if !clone.closed || source.closed || source.NavPhase.Peek() != NavReady {
		t.Fatalf("closing copied window disturbed source: copy.closed=%v source.closed=%v nav=%v", clone.closed, source.closed, source.NavPhase.Peek())
	}
}

func TestDuplicateTabRejectsClosedOrForeignTabs(t *testing.T) {
	f := newBrowserFixture(t)
	f.env.connectOK()
	a := f.a
	win := a.BrowserWindows()[0]
	closed := win.AddTab()
	f.env.waitTabReady("tab before close", closed, f.home)
	win.CloseTab(1)

	if got := a.DuplicateTab(nil); got != nil {
		t.Fatalf("DuplicateTab(nil) = %v, want nil", got)
	}
	if got := a.DuplicateTab(closed); got != nil {
		t.Fatalf("DuplicateTab(closed) = %v, want nil", got)
	}
	if got := a.DuplicateTabInNewWindow(nil); got != nil {
		t.Fatalf("DuplicateTabInNewWindow(nil) = %v, want nil", got)
	}
	if got := a.DuplicateTabInNewWindow(closed); got != nil {
		t.Fatalf("DuplicateTabInNewWindow(closed) = %v, want nil", got)
	}
	foreign := newBrowserTab(a)
	if got := a.DuplicateTab(foreign); got != nil {
		t.Fatalf("DuplicateTab(foreign) = %v, want nil", got)
	}
	if got := a.DuplicateTabInNewWindow(foreign); got != nil {
		t.Fatalf("DuplicateTabInNewWindow(foreign) = %v, want nil", got)
	}
	if got := a.BrowserWindows(); len(got) != 1 || got[0] != win {
		t.Fatalf("invalid duplication changed windows: %v", got)
	}
	if got := win.Tabs.Peek(); len(got) != 1 || got[0] == closed || win.ActiveTabPeek() != got[0] {
		t.Fatalf("invalid duplication changed source tabs: %v", got)
	}

	a.Shutdown()
	if got := a.DuplicateTab(win.ActiveTabPeek()); got != nil {
		t.Fatalf("DuplicateTab after Shutdown = %v, want nil", got)
	}
	if got := a.DuplicateTabInNewWindow(win.ActiveTabPeek()); got != nil {
		t.Fatalf("DuplicateTabInNewWindow after Shutdown = %v, want nil", got)
	}
}

func TestCloseSiblingTabsKeepsTargetAndAdjustsActive(t *testing.T) {
	cases := []struct {
		name        string
		keep        int
		active      int
		wantRemain  []int
		wantActive  int
		wantLegacy  int
		closeAction func(*BrowserWindow, *BrowserTab)
	}{
		{
			name: "close others keeps inactive target and selects it", keep: 2, active: 3,
			wantRemain: []int{2}, wantActive: 2, wantLegacy: 2,
			closeAction: func(w *BrowserWindow, keep *BrowserTab) { w.CloseOtherTabs(keep) },
		},
		{
			name: "close others around legacy target", keep: 0, active: 0,
			wantRemain: []int{0}, wantActive: 0, wantLegacy: 0,
			closeAction: func(w *BrowserWindow, keep *BrowserTab) { w.CloseOtherTabs(keep) },
		},
		{
			name: "close left keeps active tab to the right", keep: 2, active: 3,
			wantRemain: []int{2, 3}, wantActive: 3, wantLegacy: 2,
			closeAction: func(w *BrowserWindow, keep *BrowserTab) { w.CloseTabsToLeft(keep) },
		},
		{
			name: "close left selects target when active was closed", keep: 1, active: 0,
			wantRemain: []int{1, 2, 3}, wantActive: 1, wantLegacy: 1,
			closeAction: func(w *BrowserWindow, keep *BrowserTab) { w.CloseTabsToLeft(keep) },
		},
		{
			name: "close right preserves active tab to the left", keep: 1, active: 0,
			wantRemain: []int{0, 1}, wantActive: 0, wantLegacy: 0,
			closeAction: func(w *BrowserWindow, keep *BrowserTab) { w.CloseTabsToRight(keep) },
		},
		{
			name: "close right selects target when active was closed", keep: 1, active: 3,
			wantRemain: []int{0, 1}, wantActive: 1, wantLegacy: 0,
			closeAction: func(w *BrowserWindow, keep *BrowserTab) { w.CloseTabsToRight(keep) },
		},
		{
			name: "close right around target at left edge", keep: 0, active: 1,
			wantRemain: []int{0}, wantActive: 0, wantLegacy: 0,
			closeAction: func(w *BrowserWindow, keep *BrowserTab) { w.CloseTabsToRight(keep) },
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newBrowserFixture(t)
			f.env.connectOK()
			a := f.a
			win := a.BrowserWindows()[0]
			tabs := make([]*BrowserTab, 4)
			tabs[0] = win.ActiveTabPeek()
			for i := 1; i < len(tabs); i++ {
				tabs[i] = win.AddTab()
				f.env.waitTabReady("setup tab ready", tabs[i], f.home)
			}
			win.Active.Set(tc.active)

			tc.closeAction(win, tabs[tc.keep])

			wantRemain := make([]*BrowserTab, 0, len(tc.wantRemain))
			remains := make(map[*BrowserTab]bool, len(tc.wantRemain))
			for _, idx := range tc.wantRemain {
				wantRemain = append(wantRemain, tabs[idx])
				remains[tabs[idx]] = true
			}
			gotTabs := win.Tabs.Peek()
			if len(gotTabs) != len(wantRemain) {
				t.Fatalf("tabs after close = %v, want %d tabs (%v)", tabActionDebug(gotTabs), len(wantRemain), tabActionDebug(wantRemain))
			}
			for i := range wantRemain {
				if gotTabs[i] != wantRemain[i] {
					t.Fatalf("tabs after close = %v, want %v", tabActionDebug(gotTabs), tabActionDebug(wantRemain))
				}
			}
			for i, tab := range tabs {
				if wantClosed := !remains[tab]; tab.closed != wantClosed {
					t.Errorf("tab %d closed=%v, want %v", i, tab.closed, wantClosed)
				}
			}
			wantActiveTab := tabs[tc.wantActive]
			if win.ActiveTabPeek() != wantActiveTab || win.Active.Peek() < 0 || win.Active.Peek() >= len(gotTabs) {
				t.Fatalf("active after close = %d (%v), want %v", win.Active.Peek(), win.ActiveTabPeek(), wantActiveTab)
			}
			if a.legacyTab != tabs[tc.wantLegacy] {
				t.Fatalf("legacy tab after close = %v, want tab %d", a.legacyTab, tc.wantLegacy)
			}
			if got := a.BrowserWindows(); len(got) != 1 || got[0] != win {
				t.Fatalf("bulk tab close changed windows: %v", got)
			}
			if a.Phase.Peek() != PhaseConnected {
				t.Fatalf("bulk tab close changed phase: %v", a.Phase.Peek())
			}
			// The kept tab remains fully usable and independent.
			wantActiveTab.Refresh()
			f.env.waitTabReady("kept tab refresh", wantActiveTab, f.home)
		})
	}
}

func TestCloseSiblingTabsNoops(t *testing.T) {
	f := newBrowserFixture(t)
	f.env.connectOK()
	a := f.a
	win := a.BrowserWindows()[0]
	tabs := make([]*BrowserTab, 4)
	tabs[0] = win.ActiveTabPeek()
	for i := 1; i < len(tabs); i++ {
		tabs[i] = win.AddTab()
		f.env.waitTabReady("setup tab ready", tabs[i], f.home)
	}
	win.Active.Set(1)
	beforeTabs := append([]*BrowserTab(nil), win.Tabs.Peek()...)
	beforeActive := win.Active.Peek()
	assertUnchanged := func(what string) {
		t.Helper()
		got := win.Tabs.Peek()
		if len(got) != len(beforeTabs) {
			t.Fatalf("%s changed tabs: %v, want %v", what, tabActionDebug(got), tabActionDebug(beforeTabs))
		}
		for i := range got {
			if got[i] != beforeTabs[i] {
				t.Fatalf("%s changed tab order/identity: %v, want %v", what, tabActionDebug(got), tabActionDebug(beforeTabs))
			}
		}
		for i, tab := range got {
			if tab.closed {
				t.Fatalf("%s closed tab %d", what, i)
			}
		}
		if win.Active.Peek() != beforeActive || win.ActiveTabPeek() != beforeTabs[beforeActive] {
			t.Fatalf("%s changed active index/tab: %d (%v), want %d", what, win.Active.Peek(), win.ActiveTabPeek(), beforeActive)
		}
	}

	// End boundaries have nothing to close and do not change Active.
	win.CloseTabsToLeft(tabs[0])
	assertUnchanged("CloseTabsToLeft(first)")
	win.CloseTabsToRight(tabs[len(tabs)-1])
	assertUnchanged("CloseTabsToRight(last)")
	// Invalid targets are no-ops for every action.
	win.CloseOtherTabs(nil)
	win.CloseTabsToLeft(nil)
	win.CloseTabsToRight(nil)
	assertUnchanged("nil bulk-close targets")
	foreign := newBrowserTab(a)
	win.CloseOtherTabs(foreign)
	win.CloseTabsToLeft(foreign)
	win.CloseTabsToRight(foreign)
	assertUnchanged("foreign bulk-close targets")

	// A one-tab window has no other tabs to close.
	other := newBrowserFixture(t)
	onlyWin := other.a.BrowserWindows()[0]
	only := onlyWin.ActiveTabPeek()
	onlyWin.CloseOtherTabs(only)
	if got := onlyWin.Tabs.Peek(); len(got) != 1 || got[0] != only || only.closed || onlyWin.ActiveTabPeek() != only {
		t.Fatalf("CloseOtherTabs on only tab changed window: tabs=%v closed=%v active=%v", got, only.closed, onlyWin.ActiveTabPeek())
	}
}
