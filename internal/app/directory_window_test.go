package app

import (
	"reflect"
	"testing"
)

// directoryWindowEntryNames lists a tab's loaded entry names, kept local so
// this file does not depend on helpers owned by other test files beyond
// browserFixture.
func directoryWindowEntryNames(tab *BrowserTab) []string {
	var out []string
	for _, e := range tab.Entries.Peek() {
		out = append(out, e.Name)
	}
	return out
}

// TestOpenDirectoryInNewWindowCreatesIndependentWindow covers the app-layer
// contract of the context menu's "在新窗口打开": a new peer BrowserWindow with
// a single new tab loads dir on the App's existing session, while the source
// window, its tabs and their history/selection stay untouched. Each window
// then browses independently, survives the shared disconnect/reconnect, and
// closing one does not disturb another.
func TestOpenDirectoryInNewWindowCreatesIndependentWindow(t *testing.T) {
	f := newBrowserFixture(t)
	f.env.connectOK()
	a := f.a
	main := a.BrowserWindows()[0]
	t0 := main.ActiveTabPeek()
	t0.Selected.Replace(f.docs + "/note.txt")
	t0.SyncSelection([]string{f.docs + "/note.txt"})
	t0.NavigateTo(f.docs)
	f.env.waitTabReady("main tab at docs", t0, f.docs)
	t0.Selected.Replace(f.docs + "/note.txt")
	t0.SyncSelection([]string{f.docs + "/note.txt"})

	wantMainTabs := append([]*BrowserTab(nil), main.Tabs.Peek()...)
	wantMainActive := main.Active.Peek()
	wantBack := append([]string(nil), t0.back...)
	sessionFS := a.sessionFS
	if len(wantBack) != 1 || wantBack[0] != f.home {
		t.Fatalf("history fixture: t0.back = %v, want [%s]", wantBack, f.home)
	}
	if got := f.env.connector.callCount(); got != 1 {
		t.Fatalf("connector calls after initial connect = %d, want 1", got)
	}

	// Open /etc in a new window through the app method the UI menu calls.
	nw := a.OpenDirectoryInNewWindow(f.etc)
	if nw == nil || nw == main {
		t.Fatalf("OpenDirectoryInNewWindow returned %+v, want a new peer window", nw)
	}
	if nw.ID == "" || nw.ID == main.ID || nw.app != a {
		t.Fatalf("new window identity: id=%q app=%v", nw.ID, nw.app)
	}
	if got := a.BrowserWindows(); len(got) != 2 || got[0] != main || got[1] != nw || a.BrowserWindows()[0] != main {
		t.Fatalf("BrowserWindows() = %v, want [first nw] in creation order", got)
	}
	newTabs := nw.Tabs.Peek()
	if len(newTabs) != 1 || newTabs[0] == nil {
		t.Fatalf("new window tabs = %v, want exactly one new tab", newTabs)
	}
	nt := newTabs[0]
	if nt == t0 || nt.ID == "" || nt.ID == t0.ID || nt.window != nw || nt.app != a {
		t.Fatalf("new tab identity: %+v, want fresh tab owned by the new window", nt)
	}
	if nw.Active.Peek() != 0 || nw.ActiveTabPeek() != nt || nw.ActiveTab() != nt {
		t.Fatalf("new window active = %d (%v), want 0 (new tab)", nw.Active.Peek(), nw.ActiveTabPeek())
	}
	if nt.CurrentPath.Peek() != f.etc || nt.NavPhase.Peek() != NavLoading {
		t.Fatalf("new tab immediately after open: path=%q nav=%v, want %q loading", nt.CurrentPath.Peek(), nt.NavPhase.Peek(), f.etc)
	}
	if nt.CanBack.Peek() || nt.CanForward.Peek() || len(nt.back) != 0 || len(nt.forward) != 0 || len(nt.Selected.PeekKeys()) != 0 {
		t.Fatalf("new tab inherited state: back=%v forward=%v histories=%d/%d selection=%v", nt.CanBack.Peek(), nt.CanForward.Peek(), len(nt.back), len(nt.forward), nt.Selected.PeekKeys())
	}
	if a.sessionFS != sessionFS || a.Phase.Peek() != PhaseConnected || a.legacyTab != t0 || a.Selected != t0.Selected {
		t.Fatal("opening a new window changed the shared session or the legacy binding")
	}
	if got := f.env.connector.callCount(); got != 1 {
		t.Fatalf("opening a directory window reconnected: connector calls = %d, want 1", got)
	}

	// The new window's tab loads the requested directory to completion.
	f.env.waitTabReady("new window /etc ready", nt, f.etc)
	if got, want := directoryWindowEntryNames(nt), []string{"hosts"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("new tab entries = %v, want %v", got, want)
	}

	// The source window, its active tab index and t0's state are untouched.
	if got := main.Tabs.Peek(); !reflect.DeepEqual(got, wantMainTabs) {
		t.Fatalf("main tabs after opening new window = %v, want %v", got, wantMainTabs)
	}
	if main.Active.Peek() != wantMainActive || main.ActiveTabPeek() != t0 {
		t.Fatalf("main active after opening new window = %d (%v), want %d (t0)", main.Active.Peek(), main.ActiveTabPeek(), wantMainActive)
	}
	if t0.CurrentPath.Peek() != f.docs || t0.NavPhase.Peek() != NavReady || t0.window != main {
		t.Fatalf("main tab state changed: path=%q nav=%v window=%v", t0.CurrentPath.Peek(), t0.NavPhase.Peek(), t0.window)
	}
	if !reflect.DeepEqual(t0.back, wantBack) || !t0.CanBack.Peek() || t0.CanForward.Peek() {
		t.Fatalf("main tab history changed: back=%v forward=%v flags=%v/%v", t0.back, t0.forward, t0.CanBack.Peek(), t0.CanForward.Peek())
	}
	if got := selectedPaths(a); !reflect.DeepEqual(got, []string{f.docs + "/note.txt"}) {
		t.Fatalf("main selection after opening new window = %v, want [%s]", got, f.docs+"/note.txt")
	}

	// The new tab browses on its own: its history, selection and listing do
	// not leak into the main tab (and the other way round).
	nt.NavigateTo(f.sub)
	f.env.waitTabReady("new window tab at sub", nt, f.sub)
	if !nt.CanBack.Peek() || nt.CanForward.Peek() || len(nt.back) != 1 || nt.back[0] != f.etc {
		t.Fatalf("new tab history after navigating = back=%v forward=%v flags=%v/%v, want [%s]", nt.back, nt.forward, nt.CanBack.Peek(), nt.CanForward.Peek(), f.etc)
	}
	if t0.CurrentPath.Peek() != f.docs || !reflect.DeepEqual(t0.back, wantBack) || len(t0.Selected.PeekKeys()) != 1 {
		t.Fatalf("main tab changed by new window navigation: path=%q back=%v selected=%v", t0.CurrentPath.Peek(), t0.back, t0.Selected.PeekKeys())
	}
	nt.Back()
	f.env.waitTabReady("new window tab back at etc", nt, f.etc)
	if nt.CurrentPath.Peek() != f.etc || !nt.CanForward.Peek() || len(nt.forward) != 1 || nt.forward[0] != f.sub {
		t.Fatalf("new tab history after Back: path=%q back=%v forward=%v flags=%v/%v", nt.CurrentPath.Peek(), nt.back, nt.forward, nt.CanBack.Peek(), nt.CanForward.Peek())
	}
	nt.Selected.Replace(f.etc + "/hosts")
	nt.SyncSelection([]string{f.etc + "/hosts"})
	if got := selectedPaths(a); !reflect.DeepEqual(got, []string{f.docs + "/note.txt"}) {
		t.Fatalf("new tab selection leaked into the app's primary selection: %v", got)
	}
	if got := sortedKeys(nt.Selected.PeekKeys()); !reflect.DeepEqual(got, []string{f.etc + "/hosts"}) {
		t.Fatalf("new tab selection = %v, want [%s]", got, f.etc+"/hosts")
	}

	// Back in the main tab: only its own history and selection move.
	t0.Back()
	f.env.waitTabReady("main tab back at home", t0, f.home)
	if t0.CurrentPath.Peek() != f.home || len(t0.back) != 0 || len(t0.forward) != 1 || t0.forward[0] != f.docs || t0.CanBack.Peek() || !t0.CanForward.Peek() {
		t.Fatalf("main tab history after Back: path=%q back=%v forward=%v flags=%v/%v", t0.CurrentPath.Peek(), t0.back, t0.forward, t0.CanBack.Peek(), t0.CanForward.Peek())
	}
	if len(t0.Selected.PeekKeys()) != 0 {
		t.Fatalf("main tab selection after navigating = %v, want empty", t0.Selected.PeekKeys())
	}
	if nt.CurrentPath.Peek() != f.etc || nt.NavPhase.Peek() != NavReady || len(nt.back) != 0 || len(nt.forward) != 1 || len(nt.Selected.PeekKeys()) != 1 {
		t.Fatalf("new window tab changed by main tab Back: path=%q nav=%v back=%v forward=%v selected=%v", nt.CurrentPath.Peek(), nt.NavPhase.Peek(), nt.back, nt.forward, nt.Selected.PeekKeys())
	}
	nt.Forward()
	f.env.waitTabReady("new window tab forward to sub", nt, f.sub)
	if nt.CurrentPath.Peek() != f.sub || len(nt.back) != 1 || nt.back[0] != f.etc || !nt.CanBack.Peek() || nt.CanForward.Peek() {
		t.Fatalf("new tab history after Forward: path=%q back=%v forward=%v flags=%v/%v", nt.CurrentPath.Peek(), nt.back, nt.forward, nt.CanBack.Peek(), nt.CanForward.Peek())
	}
	if t0.CurrentPath.Peek() != f.home || t0.NavPhase.Peek() != NavReady || len(t0.forward) != 1 {
		t.Fatalf("main tab changed by new window Forward: path=%q nav=%v forward=%v", t0.CurrentPath.Peek(), t0.NavPhase.Peek(), t0.forward)
	}

	// A second directory window is a third independent window; its path is
	// cleaned and it shares the very same session.
	nw2 := a.OpenDirectoryInNewWindow(f.sub + "/")
	if nw2 == nil || nw2 == main || nw2 == nw {
		t.Fatalf("second OpenDirectoryInNewWindow returned %+v, want a fresh peer window", nw2)
	}
	if got := a.BrowserWindows(); len(got) != 3 || got[0] != main || got[1] != nw || got[2] != nw2 {
		t.Fatalf("BrowserWindows() = %v, want [main nw nw2]", got)
	}
	nt2 := nw2.ActiveTabPeek()
	if nt2 == nil || nt2 == nt || nt2 == t0 || len(nw2.Tabs.Peek()) != 1 || nw2.Active.Peek() != 0 {
		t.Fatalf("second window tabs/active wrong: tabs=%v active=%d", nw2.Tabs.Peek(), nw2.Active.Peek())
	}
	if nt2.CurrentPath.Peek() != f.sub {
		t.Fatalf("second window path = %q, want cleaned %q", nt2.CurrentPath.Peek(), f.sub)
	}
	f.env.waitTabReady("second directory window ready at sub", nt2, f.sub)
	if got := directoryWindowEntryNames(nt2); !reflect.DeepEqual(got, []string{"deep.txt"}) {
		t.Fatalf("second window entries = %v, want [deep.txt]", got)
	}
	if got := f.env.connector.callCount(); got != 1 {
		t.Fatalf("second directory window reconnected: connector calls = %d, want 1", got)
	}
	if nt.CurrentPath.Peek() != f.sub || len(nt.forward) != 0 || t0.CurrentPath.Peek() != f.home || len(t0.back) != 0 {
		t.Fatalf("opening the second window disturbed existing tabs: nt=%q/%v t0=%q/%v", nt.CurrentPath.Peek(), nt.forward, t0.CurrentPath.Peek(), t0.back)
	}

	// Closing the second window removes only that window and cancels its tab;
	// the startup window and the first new window keep browsing.
	a.RemoveBrowserWindow(nw2)
	if got := a.BrowserWindows(); len(got) != 2 || got[0] != main || got[1] != nw {
		t.Fatalf("BrowserWindows() after closing nw2 = %v, want [main nw]", got)
	}
	if !nt2.closed {
		t.Error("closing the window did not close its tab")
	}
	if nt.closed || t0.closed || nt.CurrentPath.Peek() != f.sub || t0.CurrentPath.Peek() != f.home {
		t.Fatalf("closing nw2 disturbed other tabs: nt.closed=%v t0.closed=%v nt=%q t0=%q", nt.closed, t0.closed, nt.CurrentPath.Peek(), t0.CurrentPath.Peek())
	}
	nt.Refresh()
	f.env.waitTabReady("first new window refresh after closing nw2", nt, f.sub)
	if t0.NavPhase.Peek() != NavReady || t0.CurrentPath.Peek() != f.home {
		t.Fatalf("main tab changed by refreshing the other window: path=%q nav=%v", t0.CurrentPath.Peek(), t0.NavPhase.Peek())
	}

	// Invalid requests create nothing: relative or empty paths.
	for _, bad := range []string{"", "relative/dir", "home/alice"} {
		if got := a.OpenDirectoryInNewWindow(bad); got != nil {
			t.Errorf("OpenDirectoryInNewWindow(%q) = %v, want nil", bad, got)
		}
	}
	if got := a.BrowserWindows(); len(got) != 2 {
		t.Fatalf("invalid OpenDirectoryInNewWindow calls changed windows: %v", got)
	}

	// The windows share the session's lifecycle: disconnect clears every tab,
	// and the request is refused while disconnected.
	a.Disconnect()
	if a.Phase.Peek() != PhaseDisconnected {
		t.Fatalf("Phase after Disconnect = %v, want PhaseDisconnected", a.Phase.Peek())
	}
	if got := a.OpenDirectoryInNewWindow(f.etc); got != nil {
		t.Fatalf("OpenDirectoryInNewWindow while disconnected = %v, want nil", got)
	}
	if got := a.BrowserWindows(); len(got) != 2 {
		t.Fatalf("disconnected request changed windows: %v", got)
	}
	if nt.CurrentPath.Peek() != "" || t0.CurrentPath.Peek() != "" || nt.NavPhase.Peek() != NavIdle || t0.NavPhase.Peek() != NavIdle {
		t.Fatalf("disconnect did not clear every window's tabs: nt=%q/%v t0=%q/%v", nt.CurrentPath.Peek(), nt.NavPhase.Peek(), t0.CurrentPath.Peek(), t0.NavPhase.Peek())
	}

	// Reconnecting once loads both windows again on the new shared session,
	// each at its own last directory: the new window is a full browser window.
	f.env.submitOK(defaultTestInput())
	f.env.pumpUntil("reconnected with both windows ready", func() bool {
		return a.Phase.Peek() == PhaseConnected &&
			t0.CurrentPath.Peek() == f.home && t0.NavPhase.Peek() == NavReady &&
			nt.CurrentPath.Peek() == f.sub && nt.NavPhase.Peek() == NavReady
	})
	if got := f.env.connector.callCount(); got != 2 {
		t.Fatalf("connector calls after reconnect = %d, want 2 (one shared session)", got)
	}
	if got, want := directoryWindowEntryNames(nt), []string{"deep.txt"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("new window entries after reconnect = %v, want %v", got, want)
	}
	if got, want := len(t0.Entries.Peek()), 5; got != want {
		t.Fatalf("main window entries after reconnect = %d, want %d", got, want)
	}
	// A fresh connection starts every tab with a clean history, as for any
	// other tab; the new window's tab keeps its own last directory.
	if nt.CanBack.Peek() || nt.CanForward.Peek() || len(nt.back) != 0 || len(nt.forward) != 0 {
		t.Fatalf("new window history after reconnect = back=%v forward=%v, want both empty", nt.back, nt.forward)
	}

	// Shutdown refuses further windows.
	a.Shutdown()
	if got := a.OpenDirectoryInNewWindow(f.etc); got != nil {
		t.Fatalf("OpenDirectoryInNewWindow after Shutdown = %v, want nil", got)
	}
}

// TestClosingPeerKeepsViewerUntilLastWindow checks the preview boundary of
// peer-window cleanup: closing a non-last directory window leaves the app and
// its already-open preview alone, while closing the last directory window
// shuts the app down and closes its viewers through the normal Shutdown path.
func TestClosingPeerKeepsViewerUntilLastWindow(t *testing.T) {
	f := newBrowserFixture(t)
	f.env.connectOK()
	a := f.a
	initial := a.BrowserWindows()[0]
	clipEntry, ok := findEntry(a.Entries.Peek(), f.home+"/clip.mp4")
	if !ok {
		t.Fatal("fixture is missing clip.mp4")
	}
	viewer := a.OpenViewer(clipEntry)
	if viewer == nil || len(a.Viewers()) != 1 {
		t.Fatalf("opening clip.mp4 created %v, want one viewer", a.Viewers())
	}

	peer := a.OpenDirectoryInNewWindow(f.etc)
	if peer == nil {
		t.Fatal("opening a peer window failed")
	}
	f.env.waitTabReady("peer ready with viewer open", peer.ActiveTabPeek(), f.etc)

	a.RemoveBrowserWindow(initial)
	if got := a.BrowserWindows(); len(got) != 1 || got[0] != peer {
		t.Fatalf("BrowserWindows after closing startup peer = %v, want only the other peer", got)
	}
	if viewer.closed || a.ViewerForPath(clipEntry.Path) != viewer || len(a.Viewers()) != 1 {
		t.Fatal("closing a non-last directory window closed its viewer")
	}
	if a.Phase.Peek() != PhaseConnected || a.sessionFS == nil {
		t.Fatal("closing a non-last directory window closed the shared session")
	}

	a.RemoveBrowserWindow(peer)
	if got := a.BrowserWindows(); len(got) != 0 {
		t.Fatalf("BrowserWindows after closing last peer = %v, want none", got)
	}
	if !viewer.closed || a.ViewerForPath(clipEntry.Path) != nil || len(a.Viewers()) != 0 {
		t.Fatalf("closing the last directory window left its viewer open: closed=%v viewers=%v", viewer.closed, a.Viewers())
	}
	if a.sessionFS != nil || a.sessionCloser != nil {
		t.Fatal("closing the last directory window left the shared session open")
	}
	if got := a.OpenDirectoryInNewWindow(f.etc); got != nil {
		t.Fatalf("OpenDirectoryInNewWindow after closing last peer = %v, want nil", got)
	}
}
