package app

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"linux-file-look/internal/remote"
)

// browserFixture is a connected-ready tree with four directories worth of
// files:
//
//	/                      -> home, etc
//	/home/alice            -> a.txt, b.txt, c.txt, clip.mp4, docs/
//	/home/alice/docs       -> note.txt, sub/
//	/home/alice/docs/sub   -> deep.txt
//	/etc                   -> hosts
type browserFixture struct {
	env  *testEnv
	a    *App
	fsys *fakeFS
	home string
	docs string
	sub  string
	etc  string
	mod  time.Time
}

func newBrowserFixture(t *testing.T) *browserFixture {
	t.Helper()
	home := "/home/alice"
	docs := home + "/docs"
	sub := docs + "/sub"
	etc := "/etc"
	mod := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	aData := []byte("alpha")
	bData := []byte("bravo")
	cData := []byte("charlie")
	clipData := []byte("clip-bytes")
	noteData := []byte("docs note")
	deepData := []byte("deep")
	hostsData := []byte("127.0.0.1 localhost")

	fsys := newFakeFS(home)
	fsys.setFile(home+"/a.txt", aData)
	fsys.setFile(home+"/b.txt", bData)
	fsys.setFile(home+"/c.txt", cData)
	fsys.setFile(home+"/clip.mp4", clipData)
	fsys.setFile(docs+"/note.txt", noteData)
	fsys.setFile(sub+"/deep.txt", deepData)
	fsys.setFile(etc+"/hosts", hostsData)
	fsys.setDir("/", dirEntry("/home", mod), dirEntry(etc, mod))
	fsys.setDir("/home", dirEntry(home, mod))
	fsys.setDir(home,
		fileEntry(home+"/a.txt", aData, mod),
		fileEntry(home+"/b.txt", bData, mod),
		fileEntry(home+"/c.txt", cData, mod),
		fileEntry(home+"/clip.mp4", clipData, mod),
		dirEntry(docs, mod),
	)
	fsys.setDir(docs,
		fileEntry(docs+"/note.txt", noteData, mod),
		dirEntry(sub, mod),
	)
	fsys.setDir(sub, fileEntry(sub+"/deep.txt", deepData, mod))
	fsys.setDir(etc, fileEntry(etc+"/hosts", hostsData, mod))
	env := newTestEnv(t, fsys)
	return &browserFixture{env: env, a: env.app, fsys: fsys, home: home, docs: docs, sub: sub, etc: etc, mod: mod}
}

func TestAddTabWhileDisconnectedLoadsOnConnect(t *testing.T) {
	f := newBrowserFixture(t)
	a := f.a
	main := a.BrowserWindows()[0]
	t0 := main.ActiveTabPeek()
	if t0 == nil || main.Active.Peek() != 0 {
		t.Fatalf("initial main window tabs=%v active=%d", main.Tabs.Peek(), main.Active.Peek())
	}
	if len(f.fsys.listCallSnapshot()) != 0 || t0.CurrentPath.Peek() != "" || t0.NavPhase.Peek() != NavIdle || len(t0.Entries.Peek()) != 0 {
		t.Fatalf("disconnected initial tab is not idle: path=%q nav=%v lists=%v", t0.CurrentPath.Peek(), t0.NavPhase.Peek(), f.fsys.listCallSnapshot())
	}

	t1 := main.AddTab()
	if t1 == nil || t1 == t0 || t1.ID == t0.ID || t1.ID == "" {
		t.Fatalf("AddTab returned invalid tab %+v (initial %+v)", t1, t0)
	}
	if t1.window != main || t1.app != a {
		t.Fatalf("new tab window=%v app=%v, want main window and app", t1.window, t1.app)
	}
	if got := main.Tabs.Peek(); len(got) != 2 || got[0] != t0 || got[1] != t1 {
		t.Fatalf("main tabs after AddTab = %v, want [t0 t1]", got)
	}
	if main.Active.Peek() != 1 || main.ActiveTabPeek() != t1 || main.ActiveTab() != t1 {
		t.Fatalf("active after AddTab = %d (%v), want new tab at 1", main.Active.Peek(), main.ActiveTabPeek())
	}
	if t1.CurrentPath.Peek() != "" || t1.NavPhase.Peek() != NavIdle || len(t1.Entries.Peek()) != 0 || t1.Selected.PeekLen() != 0 {
		t.Fatalf("new tab while disconnected is not empty/idle: path=%q nav=%v entries=%d selected=%d", t1.CurrentPath.Peek(), t1.NavPhase.Peek(), len(t1.Entries.Peek()), t1.Selected.PeekLen())
	}
	if got := f.fsys.listCallSnapshot(); len(got) != 0 {
		t.Fatalf("AddTab while disconnected triggered List: %v", got)
	}
	if a.legacyTab != t0 || a.CurrentPath != t0.CurrentPath {
		t.Fatal("AddTab changed the legacy tab binding")
	}

	// Connecting loads every existing tab; the legacy tab resumes the start
	// target and the new tab starts at the remote home.
	f.env.connectOK()
	f.env.waitTabReady("new tab loaded after connect", t1, f.home)
	for _, tab := range []*BrowserTab{t0, t1} {
		if tab.CurrentPath.Peek() != f.home || tab.NavPhase.Peek() != NavReady || len(tab.Entries.Peek()) != 5 {
			t.Fatalf("tab %s after connect: path=%q nav=%v entries=%v", tab.ID, tab.CurrentPath.Peek(), tab.NavPhase.Peek(), entryNames(tab.Entries.Peek()))
		}
		if got := entryNames(tab.Entries.Peek()); !reflect.DeepEqual(got, []string{"a.txt", "b.txt", "c.txt", "clip.mp4", "docs"}) {
			t.Fatalf("tab %s entries = %v", tab.ID, got)
		}
	}
	if f.fsys.listCount(f.home) != 2 {
		t.Fatalf("List(home) calls = %d, want 2 (one per tab)", f.fsys.listCount(f.home))
	}
	if len(a.Viewers()) != 0 {
		t.Fatalf("loading tabs opened viewers: %v", a.Viewers())
	}
}

func TestAddTabConnectedStartsAtHomeAndActivates(t *testing.T) {
	f := newBrowserFixture(t)
	f.env.connectOK()
	a := f.a
	main := a.BrowserWindows()[0]
	t0 := main.ActiveTabPeek()
	if err := a.OpenAddress(f.docs); err != nil {
		t.Fatalf("OpenAddress(docs): %v", err)
	}
	f.env.waitTabReady("legacy tab docs ready", t0, f.docs)

	t1 := main.AddTab()
	if t1 == nil || t1 == t0 || t1.window != main {
		t.Fatalf("AddTab returned %+v", t1)
	}
	if main.Active.Peek() != 1 || main.ActiveTabPeek() != t1 {
		t.Fatalf("active tab = %d (%v), want the new tab", main.Active.Peek(), main.ActiveTabPeek())
	}
	if t1.CurrentPath.Peek() != f.home || t1.NavPhase.Peek() != NavReady || len(t1.Entries.Peek()) != 5 {
		t.Fatalf("new tab did not render cached home immediately: path=%q nav=%v entries=%d", t1.CurrentPath.Peek(), t1.NavPhase.Peek(), len(t1.Entries.Peek()))
	}
	f.env.waitTabReady("new tab home ready", t1, f.home)
	if got := entryNames(t1.Entries.Peek()); !reflect.DeepEqual(got, []string{"a.txt", "b.txt", "c.txt", "clip.mp4", "docs"}) {
		t.Fatalf("new tab entries = %v, want home listing", got)
	}
	if t0.CurrentPath.Peek() != f.docs || t0.NavPhase.Peek() != NavReady || len(t0.Entries.Peek()) != 2 {
		t.Fatalf("legacy tab changed when adding a tab: path=%q nav=%v entries=%d", t0.CurrentPath.Peek(), t0.NavPhase.Peek(), len(t0.Entries.Peek()))
	}

	// A third tab created while the legacy tab shows docs still starts at home.
	t2 := main.AddTab()
	if t2 == nil || t2 == t1 || t2 == t0 {
		t.Fatalf("second AddTab returned %+v", t2)
	}
	if main.Active.Peek() != 2 || main.ActiveTabPeek() != t2 || len(main.Tabs.Peek()) != 3 {
		t.Fatalf("main window after second AddTab: tabs=%d active=%d", len(main.Tabs.Peek()), main.Active.Peek())
	}
	if t2.CurrentPath.Peek() != f.home || t2.NavPhase.Peek() != NavReady || len(t2.Entries.Peek()) != 5 {
		t.Fatalf("third tab did not render cached home immediately: path=%q nav=%v entries=%d", t2.CurrentPath.Peek(), t2.NavPhase.Peek(), len(t2.Entries.Peek()))
	}
	f.env.waitTabReady("third tab home ready", t2, f.home)
	if got := entryNames(t2.Entries.Peek()); len(got) != 5 {
		t.Fatalf("third tab entries = %v, want 5 home entries", got)
	}
	if a.legacyTab != t0 || a.CurrentPath.Peek() != f.docs {
		t.Fatalf("legacy binding moved after AddTab: legacy=%v path=%q", a.legacyTab, a.CurrentPath.Peek())
	}
}

func TestMoveTabReordersTabsAndKeepsLegacyBinding(t *testing.T) {
	f := newBrowserFixture(t)
	f.env.connectOK()
	a := f.a
	main := a.BrowserWindows()[0]
	t0 := main.ActiveTabPeek()
	t1 := main.AddTab()
	t2 := main.AddTab()
	f.env.waitTabReady("t1 home ready", t1, f.home)
	f.env.waitTabReady("t2 home ready", t2, f.home)
	if main.Active.Peek() != 2 || main.ActiveTabPeek() != t2 {
		t.Fatalf("active before reorder = %d (%v), want t2", main.Active.Peek(), main.ActiveTabPeek())
	}

	// Moving t0 before original index 2 places it between t1 and t2.
	main.MoveTab(0, 2)
	if got, want := main.Tabs.Peek(), []*BrowserTab{t1, t0, t2}; !reflect.DeepEqual(got, want) {
		t.Fatalf("tabs after MoveTab(0,2) = %v, want %v", got, want)
	}
	if main.Active.Peek() != 2 || main.ActiveTabPeek() != t2 {
		t.Fatalf("MoveTab changed Active: %d (%v), want 2 (t2)", main.Active.Peek(), main.ActiveTabPeek())
	}

	// Moving the last tab to the front.
	main.MoveTab(2, 0)
	if got, want := main.Tabs.Peek(), []*BrowserTab{t2, t1, t0}; !reflect.DeepEqual(got, want) {
		t.Fatalf("tabs after MoveTab(2,0) = %v, want %v", got, want)
	}
	// Moving the first tab to len(tabs) means the end.
	main.MoveTab(0, 3)
	if got, want := main.Tabs.Peek(), []*BrowserTab{t1, t0, t2}; !reflect.DeepEqual(got, want) {
		t.Fatalf("tabs after MoveTab(0,len) = %v, want %v", got, want)
	}
	// Invalid source indexes are no-ops; moving a tab onto its own position
	// keeps the order as well.
	main.MoveTab(-1, 0)
	main.MoveTab(3, 0)
	main.MoveTab(1, 1)
	if got, want := main.Tabs.Peek(), []*BrowserTab{t1, t0, t2}; !reflect.DeepEqual(got, want) {
		t.Fatalf("invalid MoveTab changed order: %v, want %v", got, want)
	}
	for i, tab := range main.Tabs.Peek() {
		if tab.window != main {
			t.Fatalf("tab %d has window %v after reorder, want main", i, tab.window)
		}
	}

	// The legacy binding is by tab identity, not by index: legacy App methods
	// still drive t0 even though it now sits at index 1 and t2 is Active.
	if a.legacyTab != t0 {
		t.Fatalf("legacyTab = %v, want original t0", a.legacyTab)
	}
	if err := a.OpenAddress(f.etc); err != nil {
		t.Fatalf("OpenAddress(/etc): %v", err)
	}
	f.env.waitTabReady("legacy tab /etc ready", t0, f.etc)
	if a.CurrentPath != t0.CurrentPath || a.CurrentPath.Peek() != f.etc {
		t.Fatalf("legacy signals not pointing at t0 /etc: path=%q", a.CurrentPath.Peek())
	}
	if t1.CurrentPath.Peek() != f.home || t2.CurrentPath.Peek() != f.home {
		t.Fatalf("reorder broke sibling tab paths: t1=%q t2=%q", t1.CurrentPath.Peek(), t2.CurrentPath.Peek())
	}
	if got := main.Tabs.Peek(); !reflect.DeepEqual(got, []*BrowserTab{t1, t0, t2}) {
		t.Fatalf("navigation changed tab order: %v", got)
	}
}

func TestCloseTabAdjustsActiveAndClosesLastTab(t *testing.T) {
	f := newBrowserFixture(t)
	f.env.connectOK()
	a := f.a
	main := a.BrowserWindows()[0]
	t0 := main.ActiveTabPeek()
	t1 := main.AddTab()
	t2 := main.AddTab()
	f.env.waitTabReady("t1 home ready", t1, f.home)
	f.env.waitTabReady("t2 home ready", t2, f.home)
	if err := t1.OpenAddress(f.docs); err != nil {
		t.Fatalf("t1 OpenAddress(docs): %v", err)
	}
	f.env.waitTabReady("t1 docs ready", t1, f.docs)
	if err := t2.OpenAddress(f.etc); err != nil {
		t.Fatalf("t2 OpenAddress(etc): %v", err)
	}
	f.env.waitTabReady("t2 etc ready", t2, f.etc)
	if main.Active.Peek() != 2 || main.ActiveTabPeek() != t2 {
		t.Fatalf("active before closing = %d (%v), want t2", main.Active.Peek(), main.ActiveTabPeek())
	}

	// Closing a non-active tab before the active one shifts Active left and
	// keeps the same chosen tab.
	main.CloseTab(1)
	if !t1.closed {
		t.Fatal("closed tab t1 is not marked closed")
	}
	if got, want := main.Tabs.Peek(), []*BrowserTab{t0, t2}; !reflect.DeepEqual(got, want) {
		t.Fatalf("tabs after CloseTab(1) = %v, want %v", got, want)
	}
	if main.Active.Peek() != 1 || main.ActiveTabPeek() != t2 || main.ActiveTab() != t2 {
		t.Fatalf("active after closing non-active earlier tab = %d (%v), want 1 (t2)", main.Active.Peek(), main.ActiveTabPeek())
	}
	if t0.closed || t2.closed || t2.CurrentPath.Peek() != f.etc || t2.NavPhase.Peek() != NavReady || t0.CurrentPath.Peek() != f.home {
		t.Fatalf("surviving tabs disturbed: t0(closed=%v path=%q) t2(closed=%v path=%q nav=%v)", t0.closed, t0.CurrentPath.Peek(), t2.closed, t2.CurrentPath.Peek(), t2.NavPhase.Peek())
	}
	if a.legacyTab != t0 {
		t.Fatal("closing a non-legacy tab changed the legacy tab binding")
	}

	// Out-of-range indexes are no-ops.
	main.CloseTab(-1)
	main.CloseTab(2)
	if got := main.Tabs.Peek(); len(got) != 2 || got[0] != t0 || got[1] != t2 || main.Active.Peek() != 1 {
		t.Fatalf("invalid CloseTab changed state: tabs=%v active=%d", got, main.Active.Peek())
	}

	// Closing the active middle tab chooses the tab that takes its index.
	t3 := main.AddTab()
	f.env.waitTabReady("t3 home ready", t3, f.home)
	if main.Active.Peek() != 2 || main.ActiveTabPeek() != t3 {
		t.Fatalf("active before closing t2 = %d (%v), want t3", main.Active.Peek(), main.ActiveTabPeek())
	}
	main.Active.Set(1) // choose t2 explicitly
	main.CloseTab(1)
	if !t2.closed {
		t.Fatal("closed active middle tab t2 is not marked closed")
	}
	if got, want := main.Tabs.Peek(), []*BrowserTab{t0, t3}; !reflect.DeepEqual(got, want) {
		t.Fatalf("tabs after closing active middle tab = %v, want %v", got, want)
	}
	if main.Active.Peek() != 1 || main.ActiveTabPeek() != t3 {
		t.Fatalf("active after closing middle tab = %d (%v), want 1 (t3)", main.Active.Peek(), main.ActiveTabPeek())
	}
	if t0.closed || t3.closed || t3.CurrentPath.Peek() != f.home || t3.NavPhase.Peek() != NavReady {
		t.Fatalf("tabs disturbed by closing middle tab: t0.closed=%v t3.closed=%v t3.path=%q t3.nav=%v", t0.closed, t3.closed, t3.CurrentPath.Peek(), t3.NavPhase.Peek())
	}

	// Closing the active last tab chooses the new last tab.
	main.Active.Set(1)
	main.CloseTab(1)
	if !t3.closed {
		t.Fatal("closed active last tab t3 is not marked closed")
	}
	if got := main.Tabs.Peek(); len(got) != 1 || got[0] != t0 {
		t.Fatalf("tabs after closing active last tab = %v, want [t0]", got)
	}
	if main.Active.Peek() != 0 || main.ActiveTabPeek() != t0 || t0.closed || t0.CurrentPath.Peek() != f.home || a.legacyTab != t0 {
		t.Fatalf("state after closing active last tab: active=%d t0.closed=%v t0.path=%q legacy=%v", main.Active.Peek(), t0.closed, t0.CurrentPath.Peek(), a.legacyTab)
	}

	// Closing a non-active tab after the active one leaves Active alone.
	t4 := main.AddTab()
	f.env.waitTabReady("t4 home ready", t4, f.home)
	main.Active.Set(0)
	main.CloseTab(1)
	if !t4.closed {
		t.Fatal("closed non-active trailing tab t4 is not marked closed")
	}
	if got := main.Tabs.Peek(); len(got) != 1 || got[0] != t0 || main.Active.Peek() != 0 || main.ActiveTabPeek() != t0 || t0.closed {
		t.Fatalf("state after closing trailing tab: tabs=%v active=%d t0.closed=%v", got, main.Active.Peek(), t0.closed)
	}

	// Closing any window's last tab leaves it empty for the UI layer to close;
	// no replacement tab is created, and the compatibility layer stops
	// pointing at the closed tab when nothing else is open.
	main.CloseTab(0)
	if !t0.closed {
		t.Fatal("closed legacy last tab t0 is not marked closed")
	}
	if got := main.Tabs.Peek(); len(got) != 0 {
		t.Fatalf("tabs after closing last tab = %v, want empty window for the UI layer to close", got)
	}
	if main.Active.Peek() != 0 || main.ActiveTabPeek() != nil || main.ActiveTab() != nil {
		t.Fatalf("empty window active state = %d (%v), want 0 (nil)", main.Active.Peek(), main.ActiveTabPeek())
	}
	if a.legacyTab != nil || a.primaryTab() != nil {
		t.Fatalf("legacy tab after closing the only tab = %v/%v, want nil", a.legacyTab, a.primaryTab())
	}
	if len(a.Viewers()) != 0 {
		t.Fatalf("closing the last tab opened viewers: %v", a.Viewers())
	}
}

func TestCloseTabDetachedWindowBecomesEmpty(t *testing.T) {
	f := newBrowserFixture(t)
	f.env.connectOK()
	a := f.a
	main := a.BrowserWindows()[0]
	t0 := main.ActiveTabPeek()
	t1 := main.AddTab()
	f.env.waitTabReady("t1 home ready", t1, f.home)
	nw := main.DetachTab(t1)
	if nw == nil {
		t.Fatal("DetachTab returned nil")
	}
	if got := main.Tabs.Peek(); len(got) != 1 || got[0] != t0 || main.Active.Peek() != 0 {
		t.Fatalf("main window after detaching t1: tabs=%v active=%d", got, main.Active.Peek())
	}
	if err := t1.OpenAddress(f.docs); err != nil {
		t.Fatalf("detached tab OpenAddress(docs): %v", err)
	}
	f.env.waitTabReady("detached tab docs ready", t1, f.docs)

	// The last tab of any window is removed without a replacement.
	nw.CloseTab(0)
	if len(nw.Tabs.Peek()) != 0 || nw.Active.Peek() != 0 || nw.ActiveTab() != nil || nw.ActiveTabPeek() != nil {
		t.Fatalf("empty detached window state: tabs=%v active=%d ActiveTab=%v ActiveTabPeek=%v", nw.Tabs.Peek(), nw.Active.Peek(), nw.ActiveTab(), nw.ActiveTabPeek())
	}
	if !t1.closed {
		t.Fatal("closed detached tab is not marked closed")
	}
	if len(nw.Tabs.Peek()) != 0 {
		t.Fatal("closing the last tab of a window created a replacement tab")
	}
	if got := main.Tabs.Peek(); len(got) != 1 || got[0] != t0 || t0.closed || main.Active.Peek() != 0 || a.legacyTab != t0 {
		t.Fatalf("main window disturbed by closing detached tab: tabs=%v active=%d t0.closed=%v", got, main.Active.Peek(), t0.closed)
	}
	// The model keeps the window until the UI layer removes it.
	if got := a.BrowserWindows(); len(got) != 2 || got[0] != main || got[1] != nw {
		t.Fatalf("BrowserWindows() = %v, want [main nw] before RemoveBrowserWindow", got)
	}
	a.RemoveBrowserWindow(nw)
	if got := a.BrowserWindows(); len(got) != 1 || got[0] != main || a.BrowserWindows()[0] != main {
		t.Fatalf("BrowserWindows() after removing detached window = %v", got)
	}
	// Closing an empty window again is a harmless no-op.
	nw.CloseTab(0)
	if len(nw.Tabs.Peek()) != 0 || nw.Active.Peek() != 0 {
		t.Fatalf("CloseTab on empty detached window changed state: tabs=%v active=%d", nw.Tabs.Peek(), nw.Active.Peek())
	}
}

func TestDetachTabPreservesStateAndRegistersWindow(t *testing.T) {
	f := newBrowserFixture(t)
	f.env.connectOK()
	a := f.a
	main := a.BrowserWindows()[0]
	t0 := main.ActiveTabPeek()
	tB := main.AddTab()
	tC := main.AddTab()
	f.env.waitTabReady("tB home ready", tB, f.home)
	f.env.waitTabReady("tC home ready", tC, f.home)

	// Give tB non-trivial state: history home -> docs -> sub -> Back to docs,
	// a selection and a custom sort order.
	tB.NavigateTo(f.docs)
	f.env.waitTabReady("tB docs ready", tB, f.docs)
	tB.NavigateTo(f.sub)
	f.env.waitTabReady("tB sub ready", tB, f.sub)
	tB.Back()
	f.env.waitTabReady("tB back to docs", tB, f.docs)
	if !tB.CanBack.Peek() || !tB.CanForward.Peek() {
		t.Fatalf("history fixture for tB: back=%v forward=%v, want both true", tB.CanBack.Peek(), tB.CanForward.Peek())
	}
	notePath := f.docs + "/note.txt"
	tB.Selected.Replace(notePath)
	tB.SyncSelection([]string{notePath})
	customSort := ui.SortOrder{Column: "size", Descending: true}
	tB.SortOrder.Set(customSort)

	wantID := tB.ID
	wantPath := tB.CurrentPath.Peek()
	wantEntries := append([]remote.Entry(nil), tB.Entries.Peek()...)
	wantAllEntries := append([]remote.Entry(nil), tB.allEntries...)
	wantBack := append([]string(nil), tB.back...)
	wantForward := append([]string(nil), tB.forward...)
	wantLastSelection := append([]string(nil), tB.lastSelection...)
	if len(wantEntries) != 2 || len(wantAllEntries) != 2 || len(wantBack) != 1 || len(wantForward) != 1 || len(wantLastSelection) != 1 {
		t.Fatalf("unexpected fixture state: entries=%d all=%d back=%v forward=%v lastSel=%v", len(wantEntries), len(wantAllEntries), wantBack, wantForward, wantLastSelection)
	}
	main.Active.Set(1) // tB chosen

	nw := main.DetachTab(tB)
	if nw == nil || nw == main {
		t.Fatalf("DetachTab returned %+v, want a new peer window", nw)
	}
	if nw.ID == "" || nw.ID == main.ID || nw.ID == tB.ID || nw.app != a {
		t.Fatalf("detached window identity: id=%q app=%v", nw.ID, nw.app)
	}
	if got := nw.Tabs.Peek(); len(got) != 1 || got[0] != tB {
		t.Fatalf("detached window tabs = %v, want [tB]", got)
	}
	if nw.Active.Peek() != 0 || nw.ActiveTabPeek() != tB || nw.ActiveTab() != tB {
		t.Fatalf("detached window active = %d (%v), want 0 (tB)", nw.Active.Peek(), nw.ActiveTabPeek())
	}
	if tB.window != nw {
		t.Fatalf("detached tab window = %v, want new window", tB.window)
	}
	if got := a.BrowserWindows(); len(got) != 2 || got[0] != main || got[1] != nw || a.BrowserWindows()[0] != main {
		t.Fatalf("BrowserWindows() = %v, want [first nw] in creation order", got)
	}

	// Source window keeps t0 and tC in order; the active index now selects tC.
	if got, want := main.Tabs.Peek(), []*BrowserTab{t0, tC}; !reflect.DeepEqual(got, want) {
		t.Fatalf("source tabs after detach = %v, want %v", got, want)
	}
	if main.Active.Peek() != 1 || main.ActiveTabPeek() != tC || main.ActiveTab() != tC {
		t.Fatalf("source active after detaching chosen tB = %d (%v), want 1 (tC)", main.Active.Peek(), main.ActiveTabPeek())
	}
	if t0.window != main || tC.window != main || a.legacyTab != t0 || a.CurrentPath != t0.CurrentPath {
		t.Fatal("detaching tB changed sibling windows or the legacy binding")
	}

	// All browsing state travels with tB.
	if tB.ID != wantID || tB.closed || tB.NavPhase.Peek() != NavReady {
		t.Fatalf("detached tab identity/status: id=%q closed=%v nav=%v", tB.ID, tB.closed, tB.NavPhase.Peek())
	}
	if tB.CurrentPath.Peek() != wantPath || tB.CurrentPath.Peek() != f.docs {
		t.Fatalf("detached path = %q, want %q", tB.CurrentPath.Peek(), wantPath)
	}
	if got := entryNames(tB.Entries.Peek()); !reflect.DeepEqual(got, entryNames(wantEntries)) {
		t.Fatalf("detached entries = %v, want %v", got, entryNames(wantEntries))
	}
	if got := entryNames(tB.allEntries); !reflect.DeepEqual(got, entryNames(wantAllEntries)) {
		t.Fatalf("detached allEntries = %v, want %v", got, entryNames(wantAllEntries))
	}
	if !reflect.DeepEqual(tB.back, wantBack) || !reflect.DeepEqual(tB.forward, wantForward) {
		t.Fatalf("detached history back=%v forward=%v, want %v/%v", tB.back, tB.forward, wantBack, wantForward)
	}
	if !tB.CanBack.Peek() || !tB.CanForward.Peek() {
		t.Fatalf("detached history flags back=%v forward=%v, want true/true", tB.CanBack.Peek(), tB.CanForward.Peek())
	}
	if got := sortedKeys(tB.Selected.PeekKeys()); !reflect.DeepEqual(got, []string{notePath}) {
		t.Fatalf("detached selection = %v, want [%s]", got, notePath)
	}
	if !reflect.DeepEqual(tB.lastSelection, wantLastSelection) {
		t.Fatalf("detached lastSelection = %v, want %v", tB.lastSelection, wantLastSelection)
	}
	if got := tB.SortOrder.Peek(); got != customSort {
		t.Fatalf("detached sort order = %+v, want %+v", got, customSort)
	}

	// Invalid detach requests return nil and change nothing.
	if main.DetachTab(nil) != nil {
		t.Fatal("DetachTab(nil) returned a window")
	}
	if main.DetachTab(tB) != nil {
		t.Fatal("DetachTab of a tab no longer in the source window returned a window")
	}
	if got := a.BrowserWindows(); len(got) != 2 {
		t.Fatalf("invalid DetachTab changed windows: %v", got)
	}

	// The detached tab remains fully operational in its own window.
	tB.Forward()
	f.env.waitTabReady("detached tB forward to sub", tB, f.sub)
	if tB.CurrentPath.Peek() != f.sub || len(tB.forward) != 0 || !tB.CanBack.Peek() {
		t.Fatalf("detached Forward state: path=%q forward=%v back=%v", tB.CurrentPath.Peek(), tB.forward, tB.CanBack.Peek())
	}
	tB.Back()
	f.env.waitTabReady("detached tB back to docs", tB, f.docs)
	if tB.CurrentPath.Peek() != f.docs || !tB.CanForward.Peek() {
		t.Fatalf("detached Back state: path=%q forward=%v", tB.CurrentPath.Peek(), tB.forward)
	}
	if t0.CurrentPath.Peek() != f.home || tC.CurrentPath.Peek() != f.home || t0.NavPhase.Peek() != NavReady || tC.NavPhase.Peek() != NavReady {
		t.Fatalf("source tabs changed by detached tab navigation: t0=%q/%v tC=%q/%v", t0.CurrentPath.Peek(), t0.NavPhase.Peek(), tC.CurrentPath.Peek(), tC.NavPhase.Peek())
	}
}

func TestDetachTabActiveIndexAndLegacyRebinding(t *testing.T) {
	t.Run("detaching the legacy tab before the active index rebinds legacy", func(t *testing.T) {
		f := newBrowserFixture(t)
		f.env.connectOK()
		a := f.a
		main := a.BrowserWindows()[0]
		t0 := main.ActiveTabPeek()
		t1 := main.AddTab()
		t2 := main.AddTab()
		f.env.waitTabReady("t1 home ready", t1, f.home)
		f.env.waitTabReady("t2 home ready", t2, f.home)
		main.Active.Set(2) // t2 chosen

		nw := main.DetachTab(t0)
		if nw == nil {
			t.Fatal("DetachTab(t0) returned nil")
		}
		if got, want := main.Tabs.Peek(), []*BrowserTab{t1, t2}; !reflect.DeepEqual(got, want) {
			t.Fatalf("main tabs after detaching legacy t0 = %v, want %v", got, want)
		}
		if main.Active.Peek() != 1 || main.ActiveTabPeek() != t2 {
			t.Fatalf("main active after detaching index 0 = %d (%v), want 1 (t2)", main.Active.Peek(), main.ActiveTabPeek())
		}
		if got := nw.Tabs.Peek(); len(got) != 1 || got[0] != t0 || nw.Active.Peek() != 0 || t0.window != nw || t0.closed {
			t.Fatalf("detached legacy tab state: tabs=%v active=%d window=%v closed=%v", got, nw.Active.Peek(), t0.window, t0.closed)
		}
		if a.legacyTab != t1 || a.CurrentPath != t1.CurrentPath || a.Entries != t1.Entries || a.Selected != t1.Selected || a.CanBack != t1.CanBack || a.CanForward != t1.CanForward {
			t.Fatal("legacy layer was not rebound to the first remaining main tab")
		}
		if err := a.OpenAddress(f.etc); err != nil {
			t.Fatalf("OpenAddress(/etc) through rebound legacy tab: %v", err)
		}
		f.env.waitTabReady("rebound legacy tab loads /etc", t1, f.etc)
		if t0.CurrentPath.Peek() != f.home || t0.NavPhase.Peek() != NavReady || t2.CurrentPath.Peek() != f.home {
			t.Fatalf("legacy navigation leaked into detached/other tabs: t0=%q t2=%q", t0.CurrentPath.Peek(), t2.CurrentPath.Peek())
		}
	})

	t.Run("detaching a non-active tab after the active index keeps Active", func(t *testing.T) {
		f := newBrowserFixture(t)
		f.env.connectOK()
		a := f.a
		main := a.BrowserWindows()[0]
		t0 := main.ActiveTabPeek()
		t1 := main.AddTab()
		t2 := main.AddTab()
		f.env.waitTabReady("t1 home ready", t1, f.home)
		f.env.waitTabReady("t2 home ready", t2, f.home)
		main.Active.Set(0)

		nw := main.DetachTab(t2)
		if nw == nil || nw.Active.Peek() != 0 || len(nw.Tabs.Peek()) != 1 || nw.Tabs.Peek()[0] != t2 {
			t.Fatalf("DetachTab(t2) returned %+v", nw)
		}
		if got, want := main.Tabs.Peek(), []*BrowserTab{t0, t1}; !reflect.DeepEqual(got, want) {
			t.Fatalf("main tabs after detaching trailing t2 = %v, want %v", got, want)
		}
		if main.Active.Peek() != 0 || main.ActiveTabPeek() != t0 || a.legacyTab != t0 {
			t.Fatalf("main active/legacy after detaching trailing tab: active=%d legacy=%v", main.Active.Peek(), a.legacyTab)
		}
		if t2.window != nw || t2.closed {
			t.Fatalf("detached trailing tab window=%v closed=%v", t2.window, t2.closed)
		}
	})

	t.Run("detaching the active last tab chooses the new last tab", func(t *testing.T) {
		f := newBrowserFixture(t)
		f.env.connectOK()
		a := f.a
		main := a.BrowserWindows()[0]
		t0 := main.ActiveTabPeek()
		t1 := main.AddTab()
		f.env.waitTabReady("t1 home ready", t1, f.home)
		main.Active.Set(1)

		nw := main.DetachTab(t1)
		if nw == nil || nw.Active.Peek() != 0 || len(nw.Tabs.Peek()) != 1 || nw.Tabs.Peek()[0] != t1 {
			t.Fatalf("DetachTab(t1) returned %+v", nw)
		}
		if got := main.Tabs.Peek(); len(got) != 1 || got[0] != t0 || main.Active.Peek() != 0 || main.ActiveTabPeek() != t0 {
			t.Fatalf("main window after detaching active last tab: tabs=%v active=%d", got, main.Active.Peek())
		}
		if a.legacyTab != t0 || t0.closed || t1.closed {
			t.Fatalf("legacy/closed state after detaching active last tab: legacy=%v t0.closed=%v t1.closed=%v", a.legacyTab, t0.closed, t1.closed)
		}
	})

	t.Run("detaching within a detached window moves the tab to another window", func(t *testing.T) {
		f := newBrowserFixture(t)
		f.env.connectOK()
		a := f.a
		main := a.BrowserWindows()[0]
		t0 := main.ActiveTabPeek()
		t1 := main.AddTab()
		f.env.waitTabReady("t1 home ready", t1, f.home)
		nw := main.DetachTab(t1)
		if nw == nil {
			t.Fatal("initial DetachTab(t1) returned nil")
		}
		t2 := nw.AddTab()
		if t2 == nil || t2 == t1 || t2 == t0 {
			t.Fatalf("AddTab on detached window returned %+v", t2)
		}
		f.env.waitTabReady("t2 home ready in detached window", t2, f.home)
		if nw.Active.Peek() != 1 || nw.ActiveTabPeek() != t2 {
			t.Fatalf("detached window active after AddTab = %d (%v), want 1 (t2)", nw.Active.Peek(), nw.ActiveTabPeek())
		}
		nw.Active.Set(0) // t1 chosen

		nw2 := nw.DetachTab(t1)
		if nw2 == nil || nw2 == nw || nw2 == main {
			t.Fatalf("second DetachTab returned %+v, want another peer window", nw2)
		}
		if got := nw2.Tabs.Peek(); len(got) != 1 || got[0] != t1 || nw2.Active.Peek() != 0 || t1.window != nw2 {
			t.Fatalf("nw2 state: tabs=%v active=%d t1.window=%v", got, nw2.Active.Peek(), t1.window)
		}
		if got := nw.Tabs.Peek(); len(got) != 1 || got[0] != t2 || nw.Active.Peek() != 0 || nw.ActiveTabPeek() != t2 {
			t.Fatalf("source detached window after moving t1 away: tabs=%v active=%d", got, nw.Active.Peek())
		}
		if got := a.BrowserWindows(); len(got) != 3 || got[0] != main || got[1] != nw || got[2] != nw2 {
			t.Fatalf("BrowserWindows() = %v, want [main nw nw2]", got)
		}
		if a.BrowserWindows()[0] != main || a.legacyTab != t0 || len(main.Tabs.Peek()) != 1 || main.Tabs.Peek()[0] != t0 {
			t.Fatal("moving tabs between detached windows changed the main window or legacy binding")
		}
	})
}

func TestDetachOnlyTabLeavesSourceEmptyAndKeepsLiveLegacyTab(t *testing.T) {
	f := newBrowserFixture(t)
	f.env.connectOK()
	a := f.a
	main := a.BrowserWindows()[0]
	old := main.ActiveTabPeek()
	if err := a.OpenAddress(f.docs); err != nil {
		t.Fatalf("OpenAddress(docs): %v", err)
	}
	f.env.waitTabReady("legacy docs ready before detach", old, f.docs)
	notePath := f.docs + "/note.txt"
	old.Selected.Replace(notePath)
	old.SyncSelection([]string{notePath})
	customSort := ui.SortOrder{Column: "type", Descending: true}
	old.SortOrder.Set(customSort)

	nw := main.DetachTab(old)
	if nw == nil {
		t.Fatal("DetachTab(old) returned nil")
	}
	if tabs := main.Tabs.Peek(); len(tabs) != 0 {
		t.Fatalf("source tabs after detaching its only tab = %v, want empty for the UI layer to close", tabs)
	}
	if main.Active.Peek() != 0 || main.ActiveTabPeek() != nil || main.ActiveTab() != nil {
		t.Fatalf("empty source active state = %d (%v), want 0 (nil)", main.Active.Peek(), main.ActiveTabPeek())
	}
	if old.window != nw || old.closed {
		t.Fatalf("moved tab window=%v closed=%v, want destination %v and live", old.window, old.closed, nw)
	}
	if got := nw.Tabs.Peek(); len(got) != 1 || got[0] != old || nw.Active.Peek() != 0 || nw.ActiveTabPeek() != old {
		t.Fatalf("detached window state: tabs=%v active=%d", got, nw.Active.Peek())
	}
	if got := a.BrowserWindows(); len(got) != 2 || got[0] != main || got[1] != nw {
		t.Fatalf("BrowserWindows() = %v, want [main nw]", got)
	}
	if a.legacyTab != old || a.CurrentPath != old.CurrentPath || a.Entries != old.Entries || a.Selected != old.Selected || a.CanBack != old.CanBack || a.CanForward != old.CanForward {
		t.Fatal("legacy compatibility layer does not follow the only live tab into its new window")
	}

	// The detached tab keeps its path, selection and sort order.
	if old.CurrentPath.Peek() != f.docs || old.NavPhase.Peek() != NavReady {
		t.Fatalf("detached old tab path=%q nav=%v, want docs ready", old.CurrentPath.Peek(), old.NavPhase.Peek())
	}
	if got := sortedKeys(old.Selected.PeekKeys()); !reflect.DeepEqual(got, []string{notePath}) {
		t.Fatalf("detached old tab selection = %v, want [%s]", got, notePath)
	}
	if !reflect.DeepEqual(old.lastSelection, []string{notePath}) || old.SortOrder.Peek() != customSort {
		t.Fatalf("detached old tab lastSelection=%v sort=%+v", old.lastSelection, old.SortOrder.Peek())
	}

	// Legacy wrappers drive the only live tab, now living in the new window.
	if err := a.OpenAddress(f.etc); err != nil {
		t.Fatalf("OpenAddress(/etc) via legacy wrapper: %v", err)
	}
	f.env.waitTabReady("legacy wrapper drives the moved tab", old, f.etc)
	if old.CurrentPath.Peek() != f.etc || a.CurrentPath.Peek() != f.etc {
		t.Fatalf("moved tab path=%q legacy=%q, want /etc", old.CurrentPath.Peek(), a.CurrentPath.Peek())
	}
}

func TestRemoveBrowserWindowCancelsPendingTabWork(t *testing.T) {
	t.Run("pending directory list", func(t *testing.T) {
		f := newBrowserFixture(t)
		f.env.connectOK()
		a := f.a
		main := a.BrowserWindows()[0]
		t0 := main.ActiveTabPeek()
		t1 := main.AddTab()
		f.env.waitTabReady("t1 home ready", t1, f.home)
		dw := main.DetachTab(t1)
		if dw == nil {
			t.Fatal("DetachTab(t1) returned nil")
		}

		entered := make(chan struct{})
		release := make(chan struct{})
		ctxCh := make(chan context.Context, 1)
		var enterOnce, releaseOnce sync.Once
		defer closeChannelOnce(release, &releaseOnce)
		f.fsys.setListHook(func(ctx context.Context, dir string) ([]remote.Entry, error) {
			if dir != f.docs {
				return nil, errors.New("unexpected List " + dir)
			}
			closeChannelOnce(entered, &enterOnce)
			ctxCh <- ctx
			<-release // ignore cancellation to prove the closed guard rejects it
			return []remote.Entry{fileEntry(f.docs+"/note.txt", []byte("docs note"), f.mod)}, nil
		})

		t1.NavigateTo(f.docs)
		waitClosed(t, entered, "detached tab List entered")
		listCtx := waitValue(t, ctxCh, "detached tab List context")
		if t1.CurrentPath.Peek() != f.docs || t1.NavPhase.Peek() != NavLoading || len(t1.Entries.Peek()) != 0 {
			t.Fatalf("pending detached list state: path=%q nav=%v entries=%d", t1.CurrentPath.Peek(), t1.NavPhase.Peek(), len(t1.Entries.Peek()))
		}

		a.RemoveBrowserWindow(dw)
		if !t1.closed {
			t.Fatal("RemoveBrowserWindow did not close the window's tab")
		}
		select {
		case <-listCtx.Done():
		default:
			t.Fatal("RemoveBrowserWindow did not cancel the pending List context")
		}
		if t1.navCancel != nil {
			t.Fatal("RemoveBrowserWindow left navCancel set")
		}
		if got := a.BrowserWindows(); len(got) != 1 || got[0] != main || a.BrowserWindows()[0] != main {
			t.Fatalf("BrowserWindows() after RemoveBrowserWindow = %v", got)
		}
		if t0.closed || t0.CurrentPath.Peek() != f.home || t0.NavPhase.Peek() != NavReady || a.legacyTab != t0 {
			t.Fatalf("main tab disturbed by removing detached window: closed=%v path=%q nav=%v", t0.closed, t0.CurrentPath.Peek(), t0.NavPhase.Peek())
		}

		postedBefore := f.env.sched.postedCount()
		closeChannelOnce(release, &releaseOnce)
		f.env.waitDrain("late List result from removed window", postedBefore+1)
		if t1.CurrentPath.Peek() != f.docs || t1.NavPhase.Peek() != NavLoading || len(t1.Entries.Peek()) != 0 || t1.NavError.Peek() != "" {
			t.Fatalf("late result from removed window was applied: path=%q nav=%v entries=%v err=%q", t1.CurrentPath.Peek(), t1.NavPhase.Peek(), entryNames(t1.Entries.Peek()), t1.NavError.Peek())
		}

		// Removing again or removing nil is harmless.
		a.RemoveBrowserWindow(dw)
		a.RemoveBrowserWindow(nil)
		if got := a.BrowserWindows(); len(got) != 1 || got[0] != main {
			t.Fatalf("BrowserWindows() after repeated RemoveBrowserWindow = %v", got)
		}
	})

	t.Run("pending symlink resolution", func(t *testing.T) {
		f := newBrowserFixture(t)
		link := f.home + "/late-link.txt"
		linkData := []byte("linked body")
		f.fsys.setFile(link, linkData)
		f.fsys.setDir(f.home,
			fileEntry(f.home+"/a.txt", []byte("alpha"), f.mod),
			fileEntry(f.home+"/b.txt", []byte("bravo"), f.mod),
			fileEntry(f.home+"/c.txt", []byte("charlie"), f.mod),
			fileEntry(f.home+"/clip.mp4", []byte("clip-bytes"), f.mod),
			dirEntry(f.docs, f.mod),
			symlinkEntry(link, f.mod),
		)
		f.env.connectOK()
		a := f.a
		main := a.BrowserWindows()[0]
		t1 := main.AddTab()
		f.env.waitTabReady("t1 home ready with symlink", t1, f.home)
		dw := main.DetachTab(t1)
		if dw == nil {
			t.Fatal("DetachTab(t1) returned nil")
		}

		entered := make(chan struct{})
		release := make(chan struct{})
		statCtxCh := make(chan context.Context, 1)
		var enterOnce, releaseOnce sync.Once
		defer closeChannelOnce(release, &releaseOnce)
		f.fsys.mu.Lock()
		f.fsys.statHook = func(ctx context.Context, p string) (remote.Entry, error) {
			if p != link {
				return remote.Entry{}, errors.New("unexpected Stat " + p)
			}
			closeChannelOnce(entered, &enterOnce)
			statCtxCh <- ctx
			<-release // ignore cancellation; the closed-tab guard must reject it
			return remote.Entry{Path: f.home + "/real-note.txt", Name: "real-note.txt", Size: int64(len(linkData)), Mode: 0o644}, nil
		}
		f.fsys.mu.Unlock()

		linkEntry, ok := findEntry(t1.Entries.Peek(), link)
		if !ok || !linkEntry.IsSymlink {
			t.Fatalf("symlink entry missing from detached listing: %v", entryNames(t1.Entries.Peek()))
		}
		t1.ActivateEntry(linkEntry)
		waitClosed(t, entered, "detached tab symlink Stat entered")
		statCtx := waitValue(t, statCtxCh, "detached tab Stat context")
		if t1.activateCancel == nil {
			t.Fatal("pending symlink resolution has no cancel function")
		}

		a.RemoveBrowserWindow(dw)
		if !t1.closed {
			t.Fatal("RemoveBrowserWindow did not close the tab doing symlink resolution")
		}
		select {
		case <-statCtx.Done():
		default:
			t.Fatal("RemoveBrowserWindow did not cancel the pending symlink Stat context")
		}
		if t1.activateCancel != nil {
			t.Fatal("RemoveBrowserWindow left activateCancel set")
		}

		postedBefore := f.env.sched.postedCount()
		closeChannelOnce(release, &releaseOnce)
		f.env.waitDrain("late symlink result from removed window", postedBefore+1)
		if len(a.Viewers()) != 0 || a.ViewerForPath(link) != nil {
			t.Fatalf("late symlink result from removed window opened a viewer: %v", a.Viewers())
		}
		if got := a.BrowserWindows(); len(got) != 1 || got[0] != main {
			t.Fatalf("BrowserWindows() after removing window with pending symlink = %v", got)
		}
	})
}

func TestMultiTabNavigationSelectionAndSortAreIndependent(t *testing.T) {
	f := newBrowserFixture(t)
	f.env.connectOK()
	a := f.a
	main := a.BrowserWindows()[0]
	t0 := main.ActiveTabPeek()
	tB := main.AddTab()
	f.env.waitTabReady("tB home ready", tB, f.home)

	// Navigate each tab independently.
	t0.NavigateTo(f.docs)
	f.env.waitTabReady("t0 docs ready", t0, f.docs)
	if tB.CurrentPath.Peek() != f.home || tB.NavPhase.Peek() != NavReady || len(tB.Entries.Peek()) != 5 {
		t.Fatalf("tB changed when t0 navigated: path=%q nav=%v entries=%d", tB.CurrentPath.Peek(), tB.NavPhase.Peek(), len(tB.Entries.Peek()))
	}
	tB.NavigateTo(f.etc)
	f.env.waitTabReady("tB etc ready", tB, f.etc)
	if t0.CurrentPath.Peek() != f.docs || t0.NavPhase.Peek() != NavReady || t0.CanBack.Peek() != true || t0.CanForward.Peek() {
		t.Fatalf("t0 changed when tB navigated: path=%q nav=%v back=%v forward=%v", t0.CurrentPath.Peek(), t0.NavPhase.Peek(), t0.CanBack.Peek(), t0.CanForward.Peek())
	}
	if got, want := entryNames(t0.Entries.Peek()), []string{"note.txt", "sub"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("t0 entries = %v, want %v", got, want)
	}
	if got, want := entryNames(tB.Entries.Peek()), []string{"hosts"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("tB entries = %v, want %v", got, want)
	}

	// Back/Forward are per tab.
	t0.Back()
	f.env.waitTabReady("t0 back home", t0, f.home)
	if t0.CanBack.Peek() || !t0.CanForward.Peek() {
		t.Fatalf("t0 history after Back: back=%v forward=%v, want false/true", t0.CanBack.Peek(), t0.CanForward.Peek())
	}
	if tB.CurrentPath.Peek() != f.etc || !tB.CanBack.Peek() || tB.CanForward.Peek() {
		t.Fatalf("tB history changed by t0.Back: path=%q back=%v forward=%v", tB.CurrentPath.Peek(), tB.CanBack.Peek(), tB.CanForward.Peek())
	}
	if a.CurrentPath.Peek() != f.home {
		t.Fatalf("legacy CurrentPath = %q, want t0 at home", a.CurrentPath.Peek())
	}
	tB.Back()
	f.env.waitTabReady("tB back home", tB, f.home)
	if tB.CanBack.Peek() || !tB.CanForward.Peek() {
		t.Fatalf("tB history after Back: back=%v forward=%v, want false/true", tB.CanBack.Peek(), tB.CanForward.Peek())
	}
	if t0.CurrentPath.Peek() != f.home || !t0.CanForward.Peek() {
		t.Fatalf("t0 history changed by tB.Back: path=%q forward=%v", t0.CurrentPath.Peek(), t0.CanForward.Peek())
	}
	t0.Forward()
	f.env.waitTabReady("t0 forward docs", t0, f.docs)
	if tB.CurrentPath.Peek() != f.home || !tB.CanForward.Peek() || tB.CanBack.Peek() {
		t.Fatalf("tB changed by t0.Forward: path=%q back=%v forward=%v", tB.CurrentPath.Peek(), tB.CanBack.Peek(), tB.CanForward.Peek())
	}
	tB.Forward()
	f.env.waitTabReady("tB forward etc", tB, f.etc)
	if t0.CurrentPath.Peek() != f.docs || t0.CanForward.Peek() || !t0.CanBack.Peek() {
		t.Fatalf("t0 changed by tB.Forward: path=%q back=%v forward=%v", t0.CurrentPath.Peek(), t0.CanBack.Peek(), t0.CanForward.Peek())
	}

	// Refresh reloads only the tab it was called on.
	etcListsBefore := f.fsys.listCount(f.etc)
	docsListsBefore := f.fsys.listCount(f.docs)
	t0.Refresh()
	if t0.NavPhase.Peek() != NavLoading {
		t.Fatalf("t0.Refresh did not enter loading synchronously: %v", t0.NavPhase.Peek())
	}
	if tB.NavPhase.Peek() != NavReady || tB.CurrentPath.Peek() != f.etc || len(tB.Entries.Peek()) != 1 {
		t.Fatalf("tB changed by t0.Refresh: path=%q nav=%v entries=%d", tB.CurrentPath.Peek(), tB.NavPhase.Peek(), len(tB.Entries.Peek()))
	}
	f.env.waitTabReady("t0 refreshed docs", t0, f.docs)
	if got := f.fsys.listCount(f.docs); got != docsListsBefore+1 {
		t.Fatalf("List(docs) count after t0.Refresh = %d, want %d", got, docsListsBefore+1)
	}
	if got := f.fsys.listCount(f.etc); got != etcListsBefore {
		t.Fatalf("t0.Refresh listed /etc: count=%d, want %d", got, etcListsBefore)
	}
	tB.Refresh()
	f.env.waitTabReady("tB refreshed etc", tB, f.etc)
	if got := f.fsys.listCount(f.etc); got != etcListsBefore+1 {
		t.Fatalf("List(etc) count after tB.Refresh = %d, want %d", got, etcListsBefore+1)
	}
	if got := f.fsys.listCount(f.docs); got != docsListsBefore+1 {
		t.Fatalf("tB.Refresh listed docs: count=%d, want %d", got, docsListsBefore+1)
	}
	if t0.CurrentPath.Peek() != f.docs || t0.NavPhase.Peek() != NavReady {
		t.Fatalf("t0 changed by tB.Refresh: path=%q nav=%v", t0.CurrentPath.Peek(), t0.NavPhase.Peek())
	}

	// Selection and download state are per tab; legacy wrappers read only t0.
	notePath := f.docs + "/note.txt"
	hostsPath := f.etc + "/hosts"
	t0.Selected.Replace(notePath)
	t0.SyncSelection([]string{notePath})
	tB.Selected.Replace(hostsPath)
	tB.SyncSelection([]string{hostsPath})
	if a.Selected != t0.Selected || t0.Selected == tB.Selected {
		t.Fatal("Selected sets are not distinct per tab / legacy set is not t0's")
	}
	if got := selectedPaths(a); !reflect.DeepEqual(got, []string{notePath}) {
		t.Fatalf("legacy Selected = %v, want [%s]", got, notePath)
	}
	if got := sortedKeys(tB.Selected.PeekKeys()); !reflect.DeepEqual(got, []string{hostsPath}) {
		t.Fatalf("tB Selected = %v, want [%s]", got, hostsPath)
	}
	if !reflect.DeepEqual(t0.lastSelection, []string{notePath}) || !reflect.DeepEqual(a.lastSelection, []string{notePath}) {
		t.Fatalf("legacy/t0 lastSelection = %v / %v, want [%s]", t0.lastSelection, a.lastSelection, notePath)
	}
	if !reflect.DeepEqual(tB.lastSelection, []string{hostsPath}) {
		t.Fatalf("tB lastSelection = %v, want [%s]", tB.lastSelection, hostsPath)
	}
	if !a.CanDownload() || !t0.CanDownload() || !tB.CanDownload() {
		t.Fatalf("CanDownload with single selected file in each tab: legacy=%v t0=%v tB=%v", a.CanDownload(), t0.CanDownload(), tB.CanDownload())
	}
	if cand, ok := a.DownloadCandidate(); !ok || cand.Path != notePath {
		t.Fatalf("legacy DownloadCandidate = (%+v,%v), want t0's note.txt", cand, ok)
	}
	if cand, ok := tB.DownloadCandidate(); !ok || cand.Path != hostsPath {
		t.Fatalf("tB DownloadCandidate = (%+v,%v), want hosts.txt", cand, ok)
	}
	tB.Selected.Clear()
	tB.SyncSelection(nil)
	if tB.CanDownload() {
		t.Fatal("tB.CanDownload true after clearing tB selection")
	}
	if _, ok := tB.DownloadCandidate(); ok {
		t.Fatal("tB.DownloadCandidate found a file after clearing tB selection")
	}
	if !a.CanDownload() || a.Selected.PeekLen() != 1 || tB.Selected.PeekLen() != 0 {
		t.Fatalf("clearing tB selection disturbed t0/legacy: legacy=%v selected=%d tB.selected=%d", a.CanDownload(), a.Selected.PeekLen(), tB.Selected.PeekLen())
	}
	if cand, ok := a.DownloadCandidate(); !ok || cand.Path != notePath {
		t.Fatalf("legacy DownloadCandidate after clearing tB = (%+v,%v), want note.txt", cand, ok)
	}

	// SortOrder is an independent signal per tab.
	if got := t0.SortOrder.Peek(); got != DefaultSortOrder() || tB.SortOrder.Peek() != DefaultSortOrder() {
		t.Fatalf("default SortOrder t0=%+v tB=%+v", got, tB.SortOrder.Peek())
	}
	customT0 := ui.SortOrder{Column: "size", Descending: true}
	t0.SortOrder.Set(customT0)
	if got := t0.SortOrder.Peek(); got != customT0 {
		t.Fatalf("t0.SortOrder = %+v, want %+v", got, customT0)
	}
	if got := tB.SortOrder.Peek(); got != DefaultSortOrder() {
		t.Fatalf("t0.SortOrder leaked into tB: %+v", got)
	}
	customTB := ui.SortOrder{Column: "modified", Descending: true}
	tB.SortOrder.Set(customTB)
	if got := t0.SortOrder.Peek(); got != customT0 {
		t.Fatalf("tB.SortOrder changed t0: %+v, want %+v", got, customT0)
	}
	if got := tB.SortOrder.Peek(); got != customTB {
		t.Fatalf("tB.SortOrder = %+v, want %+v", got, customTB)
	}

	// Legacy navigation wrappers target t0 even though tB is the chosen tab.
	main.Active.Set(1)
	if err := a.OpenAddress(f.sub); err != nil {
		t.Fatalf("legacy OpenAddress(sub): %v", err)
	}
	f.env.waitTabReady("legacy wrapper navigates t0 to sub", t0, f.sub)
	if tB.CurrentPath.Peek() != f.etc || tB.NavPhase.Peek() != NavReady {
		t.Fatalf("legacy navigation changed tB: path=%q nav=%v", tB.CurrentPath.Peek(), tB.NavPhase.Peek())
	}
	if got, want := entryNames(tB.Entries.Peek()), []string{"hosts"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("tB entries after legacy navigation = %v, want %v", got, want)
	}
	if got, want := entryNames(t0.Entries.Peek()), []string{"deep.txt"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("t0 entries = %v, want %v", got, want)
	}
	if a.CurrentPath != t0.CurrentPath || a.CurrentPath.Peek() != f.sub || a.CanBack.Peek() != true {
		t.Fatalf("legacy state after OpenAddress(sub): path=%q back=%v", a.CurrentPath.Peek(), a.CanBack.Peek())
	}
	if main.Active.Peek() != 1 || main.ActiveTabPeek() != tB {
		t.Fatalf("legacy navigation changed the chosen tab: active=%d (%v)", main.Active.Peek(), main.ActiveTabPeek())
	}
}

func TestSetShowHiddenFiltersEveryTabAndPrunesSelections(t *testing.T) {
	f := newBrowserFixture(t)
	hiddenHome := f.home + "/.secret.txt"
	hiddenDocs := f.docs + "/.hidden.txt"
	f.fsys.setFile(hiddenHome, []byte("h1"))
	f.fsys.setFile(hiddenDocs, []byte("h2"))
	f.fsys.setDir(f.home,
		fileEntry(f.home+"/a.txt", []byte("alpha"), f.mod),
		fileEntry(f.home+"/b.txt", []byte("bravo"), f.mod),
		fileEntry(f.home+"/c.txt", []byte("charlie"), f.mod),
		fileEntry(f.home+"/clip.mp4", []byte("clip-bytes"), f.mod),
		fileEntry(hiddenHome, []byte("h1"), f.mod),
		dirEntry(f.docs, f.mod),
	)
	f.fsys.setDir(f.docs,
		fileEntry(f.docs+"/note.txt", []byte("docs note"), f.mod),
		fileEntry(hiddenDocs, []byte("h2"), f.mod),
		dirEntry(f.sub, f.mod),
	)
	f.env.connectOK()
	a := f.a
	main := a.BrowserWindows()[0]
	t0 := main.ActiveTabPeek()
	t1 := main.AddTab()
	f.env.waitTabReady("t1 home ready", t1, f.home)
	if err := t1.OpenAddress(f.docs); err != nil {
		t.Fatalf("t1 OpenAddress(docs): %v", err)
	}
	f.env.waitTabReady("t1 docs ready", t1, f.docs)

	// Hidden entries are filtered in every tab by default.
	if _, ok := findEntry(t0.Entries.Peek(), hiddenHome); ok {
		t.Fatal("hidden home entry visible with ShowHidden=false")
	}
	if _, ok := findEntry(t1.Entries.Peek(), hiddenDocs); ok {
		t.Fatal("hidden docs entry visible with ShowHidden=false")
	}
	if len(t0.Entries.Peek()) != 5 || len(t1.Entries.Peek()) != 2 {
		t.Fatalf("default visible counts: t0=%d t1=%d, want 5/2", len(t0.Entries.Peek()), len(t1.Entries.Peek()))
	}

	a.SetShowHidden(true)
	if !a.ShowHidden.Peek() || !f.env.savedConfig().ShowHidden {
		t.Fatalf("ShowHidden true not signalled/persisted: signal=%v", a.ShowHidden.Peek())
	}
	if _, ok := findEntry(t0.Entries.Peek(), hiddenHome); !ok {
		t.Fatalf("t0 entries after showing hidden = %v, want .secret.txt", entryNames(t0.Entries.Peek()))
	}
	if _, ok := findEntry(t1.Entries.Peek(), hiddenDocs); !ok {
		t.Fatalf("t1 entries after showing hidden = %v, want .hidden.txt", entryNames(t1.Entries.Peek()))
	}
	if len(t0.Entries.Peek()) != 6 || len(t1.Entries.Peek()) != 3 {
		t.Fatalf("visible counts after showing hidden: t0=%d t1=%d, want 6/3", len(t0.Entries.Peek()), len(t1.Entries.Peek()))
	}

	// Mixed selections in both tabs: hidden + visible entries.
	aPath := f.home + "/a.txt"
	notePath := f.docs + "/note.txt"
	t0.Selected.Replace(hiddenHome, aPath)
	t0.SyncSelection([]string{hiddenHome, aPath})
	t1.Selected.Replace(hiddenDocs, notePath)
	t1.SyncSelection([]string{hiddenDocs, notePath})
	if got, want := selectedPaths(a), sortedKeys([]string{hiddenHome, aPath}); !reflect.DeepEqual(got, want) {
		t.Fatalf("t0 selection before hiding = %v, want %v", got, want)
	}
	if got, want := sortedKeys(t1.Selected.PeekKeys()), sortedKeys([]string{hiddenDocs, notePath}); !reflect.DeepEqual(got, want) {
		t.Fatalf("t1 selection before hiding = %v, want %v", got, want)
	}

	a.SetShowHidden(false)
	if a.ShowHidden.Peek() || f.env.savedConfig().ShowHidden {
		t.Fatal("ShowHidden=false not signalled/persisted")
	}
	if _, ok := findEntry(t0.Entries.Peek(), hiddenHome); ok {
		t.Fatal("hidden home entry still listed with ShowHidden=false")
	}
	if _, ok := findEntry(t1.Entries.Peek(), hiddenDocs); ok {
		t.Fatal("hidden docs entry still listed with ShowHidden=false")
	}
	if got := len(t0.Entries.Peek()); got != 5 {
		t.Fatalf("t0 visible entries after hide = %d, want 5", got)
	}
	if got := len(t1.Entries.Peek()); got != 2 {
		t.Fatalf("t1 visible entries after hide = %d, want 2", got)
	}

	// Only hidden selections are pruned in every tab.
	if got := selectedPaths(a); !reflect.DeepEqual(got, []string{aPath}) {
		t.Fatalf("t0 selection after hiding = %v, want [%s]", got, aPath)
	}
	if got := sortedKeys(t0.Selected.PeekKeys()); !reflect.DeepEqual(got, []string{aPath}) {
		t.Fatalf("t0.Selected after hiding = %v, want [%s]", got, aPath)
	}
	if !reflect.DeepEqual(t0.lastSelection, []string{aPath}) || !reflect.DeepEqual(a.lastSelection, []string{aPath}) {
		t.Fatalf("legacy/t0 lastSelection after hiding = %v / %v, want [%s]", a.lastSelection, t0.lastSelection, aPath)
	}
	if got := sortedKeys(t1.Selected.PeekKeys()); !reflect.DeepEqual(got, []string{notePath}) {
		t.Fatalf("t1.Selected after hiding = %v, want [%s]", got, notePath)
	}
	if !reflect.DeepEqual(t1.lastSelection, []string{notePath}) {
		t.Fatalf("t1.lastSelection after hiding = %v, want [%s]", t1.lastSelection, notePath)
	}
	if t0.CurrentPath.Peek() != f.home || t1.CurrentPath.Peek() != f.docs || t0.NavPhase.Peek() != NavReady || t1.NavPhase.Peek() != NavReady {
		t.Fatalf("hiding changed tab paths/phases: t0=%q/%v t1=%q/%v", t0.CurrentPath.Peek(), t0.NavPhase.Peek(), t1.CurrentPath.Peek(), t1.NavPhase.Peek())
	}

	// Re-showing hidden entries refilters both tabs without resurrecting the
	// pruned selections or opening viewers.
	a.SetShowHidden(true)
	if _, ok := findEntry(t0.Entries.Peek(), hiddenHome); !ok {
		t.Fatalf("t0 did not re-list hidden entry: %v", entryNames(t0.Entries.Peek()))
	}
	if _, ok := findEntry(t1.Entries.Peek(), hiddenDocs); !ok {
		t.Fatalf("t1 did not re-list hidden entry: %v", entryNames(t1.Entries.Peek()))
	}
	if got := len(t0.Selected.PeekKeys()); got != 1 {
		t.Fatalf("t0 selection after re-showing hidden has %d entries, want 1", got)
	}
	if got := len(t1.Selected.PeekKeys()); got != 1 {
		t.Fatalf("t1 selection after re-showing hidden has %d entries, want 1", got)
	}
	if len(a.Viewers()) != 0 || len(f.fsys.openCallSnapshot()) != 0 {
		t.Fatalf("toggling ShowHidden opened viewers/files: viewers=%v opens=%v", a.Viewers(), f.fsys.openCallSnapshot())
	}
}

func TestMultiTabDisconnectClearsAndReconnectRestoresPaths(t *testing.T) {
	f := newBrowserFixture(t)
	f.env.connectOK()
	a := f.a
	main := a.BrowserWindows()[0]
	t0 := main.ActiveTabPeek()
	tB := main.AddTab()
	tC := main.AddTab()
	tD := main.AddTab()
	f.env.waitTabReady("tB home ready", tB, f.home)
	f.env.waitTabReady("tC home ready", tC, f.home)
	f.env.waitTabReady("tD home ready", tD, f.home)
	t0.NavigateTo(f.docs)
	f.env.waitTabReady("t0 docs ready", t0, f.docs)
	tB.NavigateTo(f.etc)
	f.env.waitTabReady("tB etc ready", tB, f.etc)
	tC.NavigateTo(f.sub)
	f.env.waitTabReady("tC sub ready", tC, f.sub)
	// tD never navigates: AddTab started it at home and lastPath stayed home.
	if tD.CurrentPath.Peek() != f.home || tD.NavPhase.Peek() != NavReady || len(tD.Entries.Peek()) != 5 {
		t.Fatalf("tD home state: path=%q nav=%v entries=%d", tD.CurrentPath.Peek(), tD.NavPhase.Peek(), len(tD.Entries.Peek()))
	}

	// Two viewers open at disconnect time: one video (with a live token) and
	// one text viewer, opened from entries of non-legacy tabs.
	clipPath := f.home + "/clip.mp4"
	notePath := f.docs + "/note.txt"
	clipEntry, ok := findEntry(tD.Entries.Peek(), clipPath)
	if !ok {
		t.Fatalf("clip entry missing from tD listing: %v", entryNames(tD.Entries.Peek()))
	}
	tD.ActivateEntry(clipEntry)
	videoViewer := a.ViewerForPath(clipPath)
	if videoViewer == nil {
		t.Fatal("activating clip.mp4 in tD did not open a viewer")
	}
	vm := f.env.waitViewer("video viewer before disconnect", videoViewer, PreviewReady)
	if vm.Kind != PreviewVideo || vm.Token == "" || vm.VideoURL == "" {
		t.Fatalf("video viewer before disconnect = %+v", vm)
	}
	videoURL := vm.VideoURL
	noteEntry, ok := findEntry(t0.Entries.Peek(), notePath)
	if !ok {
		t.Fatalf("note entry missing from t0 listing: %v", entryNames(t0.Entries.Peek()))
	}
	if got := a.OpenViewer(noteEntry); got != nil {
		t.Fatalf("cold OpenViewer(note.txt) returned %v before text preflight finished", got)
	}
	f.env.pumpUntil("note text viewer after preflight", func() bool { return a.ViewerForPath(notePath) != nil })
	textViewer := a.ViewerForPath(notePath)
	tm := f.env.waitViewer("text viewer before disconnect", textViewer, PreviewReady)
	if tm.Kind != PreviewText || tm.Text != "docs note" {
		t.Fatalf("text viewer before disconnect = %+v", tm)
	}
	if got := len(a.Viewers()); got != 2 {
		t.Fatalf("open viewers before disconnect = %d, want 2", got)
	}
	if status, body := httpGetOK(t, videoURL); status != 200 || string(body) != "clip-bytes" {
		t.Fatalf("video GET before disconnect = (%d,%q), want 200 clip-bytes", status, body)
	}
	f.env.pumpUntil("viewer readers closed before disconnect", func() bool { return f.fsys.allReadersClosed() })
	openClipBefore := f.fsys.openCount(clipPath)
	openNoteBefore := f.fsys.openCount(notePath)

	// Selections, history and lastPath on every tab.
	t0.Selected.Replace(f.docs + "/note.txt")
	t0.SyncSelection([]string{f.docs + "/note.txt"})
	tB.Selected.Replace(f.etc + "/hosts")
	tB.SyncSelection([]string{f.etc + "/hosts"})
	tC.Selected.Replace(f.sub + "/deep.txt")
	tC.SyncSelection([]string{f.sub + "/deep.txt"})
	tD.Selected.Replace(f.home + "/a.txt")
	tD.SyncSelection([]string{f.home + "/a.txt"})
	if !t0.CanBack.Peek() || !tB.CanBack.Peek() || !tC.CanBack.Peek() {
		t.Fatalf("history fixture: back t0=%v tB=%v tC=%v, want all true", t0.CanBack.Peek(), tB.CanBack.Peek(), tC.CanBack.Peek())
	}

	// A transport error from a non-legacy tab drops the whole session.
	f.fsys.setListError(f.sub, remote.Wrap(remote.KindDisconnected, "list", errors.New("transport dropped")))
	tC.Refresh()
	f.env.pumpUntil("disconnected after transport error in tC", func() bool {
		return a.Phase.Peek() == PhaseDisconnected && a.RetryAvailable.Peek() && a.Dropped.Peek()
	})
	a.background.Wait()
	f.env.pumpUntil("stale callbacks drained after disconnect", func() bool { return f.env.sched.pendingCount() == 0 })

	if a.ActiveProfile.Peek() != nil || !a.RetryAvailable.Peek() || !a.Dropped.Peek() {
		t.Fatalf("drop state active=%#v retry=%v dropped=%v", a.ActiveProfile.Peek(), a.RetryAvailable.Peek(), a.Dropped.Peek())
	}
	tabs := main.Tabs.Peek()
	if len(tabs) != 4 || tabs[0] != t0 || tabs[1] != tB || tabs[2] != tC || tabs[3] != tD {
		t.Fatalf("disconnect changed tab membership/order: %v", tabs)
	}
	for i, tab := range tabs {
		if tab.CurrentPath.Peek() != "" || tab.NavPhase.Peek() != NavIdle || tab.NavError.Peek() != "" || len(tab.Entries.Peek()) != 0 || len(tab.allEntries) != 0 || tab.Selected.PeekLen() != 0 || len(tab.lastSelection) != 0 || tab.CanBack.Peek() || tab.CanForward.Peek() || len(tab.back) != 0 || len(tab.forward) != 0 {
			t.Fatalf("tab %d not reset by disconnect: path=%q nav=%v err=%q entries=%d all=%d selected=%d last=%v back=%v forward=%v", i, tab.CurrentPath.Peek(), tab.NavPhase.Peek(), tab.NavError.Peek(), len(tab.Entries.Peek()), len(tab.allEntries), tab.Selected.PeekLen(), tab.lastSelection, tab.back, tab.forward)
		}
	}
	if a.CurrentPath.Peek() != "" || a.HomePath.Peek() != "" || a.NavPhase.Peek() != NavIdle || a.NavError.Peek() != "" || len(a.Entries.Peek()) != 0 || a.Selected.PeekLen() != 0 || len(a.lastSelection) != 0 || a.CanBack.Peek() || a.CanForward.Peek() {
		t.Fatalf("legacy state not cleared by disconnect: path=%q home=%q nav=%v err=%q entries=%d selected=%d last=%v back=%v forward=%v", a.CurrentPath.Peek(), a.HomePath.Peek(), a.NavPhase.Peek(), a.NavError.Peek(), len(a.Entries.Peek()), a.Selected.PeekLen(), a.lastSelection, a.CanBack.Peek(), a.CanForward.Peek())
	}
	if t0.lastPath != f.docs || tB.lastPath != f.etc || tC.lastPath != f.sub || tD.lastPath != f.home {
		t.Fatalf("lastPath after disconnect: t0=%q tB=%q tC=%q tD=%q, want docs/etc/sub/home", t0.lastPath, tB.lastPath, tC.lastPath, tD.lastPath)
	}
	if a.legacyTab != t0 || main.Active.Peek() != 3 || main.ActiveTabPeek() != tD {
		t.Fatalf("disconnect changed legacy binding or active tab: legacy=%v active=%d (%v)", a.legacyTab, main.Active.Peek(), main.ActiveTabPeek())
	}

	// Every viewer is closed and its token is revoked by the disconnect.
	if got := len(a.Viewers()); got != 0 {
		t.Fatalf("viewers still open after disconnect: %v", a.Viewers())
	}
	if a.ViewerForPath(clipPath) != nil || a.ViewerForPath(notePath) != nil {
		t.Fatalf("viewer paths still registered after disconnect: clip=%v note=%v", a.ViewerForPath(clipPath), a.ViewerForPath(notePath))
	}
	if !videoViewer.closed || videoViewer.token != "" || !textViewer.closed {
		t.Fatalf("viewer closed state: video.closed=%v video.token=%q text.closed=%v", videoViewer.closed, videoViewer.token, textViewer.closed)
	}
	if status, _ := httpGetOK(t, videoURL); status != 404 {
		t.Fatalf("video token after disconnect status=%d, want 404", status)
	}

	// Reconnect: legacy tab resumes the resume directory (docs); other tabs
	// resume their own lastPath (etc, sub, home).
	f.fsys.setListError(f.sub, nil)
	if err := a.Reconnect(); err != nil {
		t.Fatalf("Reconnect: %v", err)
	}
	f.env.waitConnected("legacy tab resumed after reconnect")
	f.env.waitTabReady("tB etc restored", tB, f.etc)
	f.env.waitTabReady("tC sub restored", tC, f.sub)
	f.env.waitTabReady("tD home restored", tD, f.home)
	if a.CurrentPath.Peek() != f.docs || a.HomePath.Peek() != f.home || a.NavPhase.Peek() != NavReady {
		t.Fatalf("legacy state after reconnect: path=%q home=%q nav=%v", a.CurrentPath.Peek(), a.HomePath.Peek(), a.NavPhase.Peek())
	}
	if t0.CurrentPath.Peek() != f.docs {
		t.Fatalf("t0 resumed %q, want resume directory %q", t0.CurrentPath.Peek(), f.docs)
	}
	if got, want := entryNames(t0.Entries.Peek()), []string{"note.txt", "sub"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("t0 entries after reconnect = %v, want %v", got, want)
	}
	if got, want := entryNames(tB.Entries.Peek()), []string{"hosts"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("tB entries after reconnect = %v, want %v (lastPath etc)", got, want)
	}
	if got, want := entryNames(tC.Entries.Peek()), []string{"deep.txt"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("tC entries after reconnect = %v, want %v (lastPath sub)", got, want)
	}
	if got := entryNames(tD.Entries.Peek()); len(got) != 5 {
		t.Fatalf("tD entries after reconnect = %v, want home listing (lastPath home)", got)
	}
	for i, tab := range main.Tabs.Peek() {
		if tab.NavPhase.Peek() != NavReady || tab.NavError.Peek() != "" || tab.Selected.PeekLen() != 0 || len(tab.lastSelection) != 0 || tab.CanBack.Peek() || tab.CanForward.Peek() || len(tab.back) != 0 || len(tab.forward) != 0 {
			t.Fatalf("tab %d state after reconnect: nav=%v err=%q selected=%d last=%v back=%v forward=%v", i, tab.NavPhase.Peek(), tab.NavError.Peek(), tab.Selected.PeekLen(), tab.lastSelection, tab.back, tab.forward)
		}
	}
	if got := len(a.Viewers()); got != 0 || a.ViewerForPath(clipPath) != nil || a.ViewerForPath(notePath) != nil {
		t.Fatalf("reconnect restored viewers: %v", a.Viewers())
	}
	if a.Banner.Peek() != nil || a.RetryAvailable.Peek() || a.Dropped.Peek() {
		t.Fatalf("state after reconnect: banner=%#v retry=%v dropped=%v", a.Banner.Peek(), a.RetryAvailable.Peek(), a.Dropped.Peek())
	}
	if a.legacyTab != t0 || main.Active.Peek() != 3 || main.ActiveTabPeek() != tD {
		t.Fatalf("reconnect changed legacy binding/active tab: legacy=%v active=%d (%v)", a.legacyTab, main.Active.Peek(), main.ActiveTabPeek())
	}
	if f.fsys.openCount(clipPath) != openClipBefore || f.fsys.openCount(notePath) != openNoteBefore {
		t.Fatalf("reconnect re-read viewer files: clip=%d (want %d) note=%d (want %d)", f.fsys.openCount(clipPath), openClipBefore, f.fsys.openCount(notePath), openNoteBefore)
	}
}

func TestLegacyAppWrappersStayOnLegacyTab(t *testing.T) {
	f := newBrowserFixture(t)
	f.env.connectOK()
	a := f.a
	main := a.BrowserWindows()[0]
	t0 := main.ActiveTabPeek()
	tB := main.AddTab()
	f.env.waitTabReady("tB home ready", tB, f.home)
	main.Active.Set(1) // tB is the chosen tab; legacy wrappers must ignore Active.

	tB.NavigateTo(f.docs)
	f.env.waitTabReady("tB docs ready", tB, f.docs)
	if err := a.OpenAddress(f.etc); err != nil {
		t.Fatalf("legacy OpenAddress(/etc): %v", err)
	}
	f.env.waitTabReady("legacy OpenAddress drives t0", t0, f.etc)
	if tB.CurrentPath.Peek() != f.docs || tB.NavPhase.Peek() != NavReady {
		t.Fatalf("legacy OpenAddress changed tB: path=%q nav=%v", tB.CurrentPath.Peek(), tB.NavPhase.Peek())
	}
	if a.CurrentPath.Peek() != f.etc || a.CurrentPath != t0.CurrentPath || a.Entries != t0.Entries || a.Selected != t0.Selected || a.CanBack != t0.CanBack || a.CanForward != t0.CanForward {
		t.Fatal("legacy signals are not bound to t0 after navigating")
	}

	// Legacy Refresh/Back/Forward act on t0 only.
	docsListsBefore := f.fsys.listCount(f.docs)
	etcListsBefore := f.fsys.listCount(f.etc)
	a.Refresh()
	if t0.NavPhase.Peek() != NavLoading || tB.NavPhase.Peek() != NavReady {
		t.Fatalf("legacy Refresh phases: t0=%v tB=%v, want loading/ready", t0.NavPhase.Peek(), tB.NavPhase.Peek())
	}
	f.env.waitTabReady("legacy Refresh reloads t0 /etc", t0, f.etc)
	if got := f.fsys.listCount(f.etc); got != etcListsBefore+1 {
		t.Fatalf("List(etc) count after legacy Refresh = %d, want %d", got, etcListsBefore+1)
	}
	if got := f.fsys.listCount(f.docs); got != docsListsBefore {
		t.Fatalf("legacy Refresh listed tB's docs: count=%d, want %d", got, docsListsBefore)
	}
	a.Back()
	f.env.waitTabReady("legacy Back on t0", t0, f.home)
	if tB.CurrentPath.Peek() != f.docs || !tB.CanBack.Peek() || tB.CanForward.Peek() {
		t.Fatalf("legacy Back changed tB: path=%q back=%v forward=%v", tB.CurrentPath.Peek(), tB.CanBack.Peek(), tB.CanForward.Peek())
	}
	if !t0.CanForward.Peek() || t0.CurrentPath.Peek() != f.home || a.CurrentPath.Peek() != f.home {
		t.Fatalf("legacy Back state: t0=%q canForward=%v legacy=%q", t0.CurrentPath.Peek(), t0.CanForward.Peek(), a.CurrentPath.Peek())
	}
	a.Forward()
	f.env.waitTabReady("legacy Forward on t0", t0, f.etc)
	if tB.CurrentPath.Peek() != f.docs || tB.NavPhase.Peek() != NavReady {
		t.Fatalf("legacy Forward changed tB: path=%q nav=%v", tB.CurrentPath.Peek(), tB.NavPhase.Peek())
	}

	// Legacy selection/download wrappers read t0's selection, never tB's.
	hostsPath := f.etc + "/hosts"
	notePath := f.docs + "/note.txt"
	tB.Selected.Replace(notePath)
	tB.SyncSelection([]string{notePath})
	if a.Selected.PeekLen() != 0 {
		t.Fatalf("tB selection leaked into legacy Selected: %v", a.Selected.PeekKeys())
	}
	t0.Selected.Replace(hostsPath)
	t0.SyncSelection([]string{hostsPath})
	if got := selectedPaths(a); !reflect.DeepEqual(got, []string{hostsPath}) {
		t.Fatalf("legacy Selected = %v, want [%s]", got, hostsPath)
	}
	if !reflect.DeepEqual(t0.lastSelection, []string{hostsPath}) || !reflect.DeepEqual(a.lastSelection, []string{hostsPath}) {
		t.Fatalf("legacy/t0 lastSelection = %v / %v, want [%s]", a.lastSelection, t0.lastSelection, hostsPath)
	}
	if !a.CanDownload() || !t0.CanDownload() || !tB.CanDownload() {
		t.Fatalf("CanDownload with single file selected in each tab: legacy=%v t0=%v tB=%v", a.CanDownload(), t0.CanDownload(), tB.CanDownload())
	}
	if cand, ok := a.DownloadCandidate(); !ok || cand.Path != hostsPath {
		t.Fatalf("legacy DownloadCandidate = (%+v,%v), want t0's hosts", cand, ok)
	}
	if cand, ok := tB.DownloadCandidate(); !ok || cand.Path != notePath {
		t.Fatalf("tB DownloadCandidate = (%+v,%v), want note.txt", cand, ok)
	}
	// Clearing the legacy selection leaves tB's selection and download action.
	a.Selected.Clear()
	a.SelectionChanged(nil)
	if a.CanDownload() {
		t.Fatal("legacy CanDownload true after clearing legacy selection")
	}
	if _, ok := a.DownloadCandidate(); ok {
		t.Fatal("legacy DownloadCandidate returned a file after clearing legacy selection")
	}
	if !tB.CanDownload() || tB.Selected.PeekLen() != 1 {
		t.Fatalf("clearing legacy selection disturbed tB: CanDownload=%v selected=%d", tB.CanDownload(), tB.Selected.PeekLen())
	}
	if cand, ok := tB.DownloadCandidate(); !ok || cand.Path != notePath {
		t.Fatalf("tB DownloadCandidate after clearing legacy selection = (%+v,%v), want note.txt", cand, ok)
	}
	tB.Selected.Clear()
	tB.SyncSelection(nil)
	if tB.CanDownload() {
		t.Fatal("tB.CanDownload true after clearing tB selection")
	}

	// Closing the legacy tab rebinds the wrappers to the remaining main tab.
	main.CloseTab(0)
	if !t0.closed {
		t.Fatal("closed legacy tab t0 is not marked closed")
	}
	if got := main.Tabs.Peek(); len(got) != 1 || got[0] != tB || main.Active.Peek() != 0 || main.ActiveTabPeek() != tB {
		t.Fatalf("main window after closing t0: tabs=%v active=%d", got, main.Active.Peek())
	}
	if a.legacyTab != tB || a.CurrentPath != tB.CurrentPath || a.Entries != tB.Entries || a.Selected != tB.Selected || a.CanBack != tB.CanBack || a.CanForward != tB.CanForward {
		t.Fatal("legacy layer not rebound to tB after closing t0")
	}
	if a.CurrentPath.Peek() != f.docs || tB.CurrentPath.Peek() != f.docs {
		t.Fatalf("rebound legacy path = %q, want tB docs %q", a.CurrentPath.Peek(), f.docs)
	}
	a.Refresh()
	if tB.NavPhase.Peek() != NavLoading {
		t.Fatalf("legacy Refresh after rebind did not load tB: %v", tB.NavPhase.Peek())
	}
	f.env.waitTabReady("rebound legacy Refresh drives tB", tB, f.docs)
	if err := a.OpenAddress(f.sub); err != nil {
		t.Fatalf("legacy OpenAddress after rebind: %v", err)
	}
	f.env.waitTabReady("rebound legacy tab navigates to sub", tB, f.sub)
	if a.CurrentPath.Peek() != f.sub || tB.CurrentPath.Peek() != f.sub {
		t.Fatalf("rebound legacy navigation path: legacy=%q tB=%q, want %q", a.CurrentPath.Peek(), tB.CurrentPath.Peek(), f.sub)
	}
}

func TestRemoveBrowserWindowRejectsItsPendingUploadPrompt(t *testing.T) {
	f := newBrowserFixture(t)
	f.env.connectOK()
	a := f.a
	main := a.BrowserWindows()[0]
	peer := a.OpenDirectoryInNewWindow(f.etc)
	if peer == nil {
		t.Fatal("OpenDirectoryInNewWindow returned nil")
	}
	f.env.waitTabReady("peer ready before upload prompt rejection", peer.ActiveTabPeek(), f.etc)

	answer := make(chan UploadConflictDecision, 1)
	prompt := &UploadPrompt{
		ID:       9,
		WindowID: peer.ID,
		Dir:      f.etc,
		Files:    1,
		answer:   answer,
	}
	a.UploadPrompt.Set(prompt)
	a.RemoveBrowserWindow(peer)
	select {
	case got := <-answer:
		if got != UploadDecisionCancel {
			t.Fatalf("RemoveBrowserWindow answered %v, want UploadDecisionCancel", got)
		}
	default:
		t.Fatal("RemoveBrowserWindow did not reject the closing window's UploadPrompt")
	}
	if a.UploadPrompt.Peek() != nil {
		t.Fatalf("UploadPrompt remains pending after window removal: %#v", a.UploadPrompt.Peek())
	}
	if got := a.BrowserWindows(); len(got) != 1 || got[0] != main {
		t.Fatalf("BrowserWindows after removing prompt window = %v, want main only", got)
	}
	if a.Phase.Peek() != PhaseConnected || a.sessionFS == nil {
		t.Fatalf("removing peer disturbed shared session: phase=%v fs=%v", a.Phase.Peek(), a.sessionFS)
	}
}

func TestOpenDirectoryInNewWindowRejectsNULPath(t *testing.T) {
	f := newBrowserFixture(t)
	f.env.connectOK()
	a := f.a
	before := a.BrowserWindows()
	if got := a.OpenDirectoryInNewWindow(f.etc + "\x00evil"); got != nil {
		t.Fatalf("OpenDirectoryInNewWindow(NUL path) = %v, want nil", got)
	}
	after := a.BrowserWindows()
	if len(after) != len(before) || after[0] != before[0] {
		t.Fatalf("NUL path changed browser windows: before=%v after=%v", before, after)
	}
	if got := f.fsys.listCount(f.etc); got != 0 {
		t.Fatalf("NUL path triggered List(%q): %d calls", f.etc, got)
	}
}

func TestDuplicateTabResetsFilterEntriesAndFocusFilter(t *testing.T) {
	f := newBrowserFixture(t)
	hidden := f.home + "/.secret"
	f.fsys.setFile(hidden, []byte("secret"))
	f.fsys.setDir(f.home,
		fileEntry(f.home+"/a.txt", []byte("alpha"), f.mod),
		fileEntry(f.home+"/b.txt", []byte("bravo"), f.mod),
		fileEntry(f.home+"/c.txt", []byte("charlie"), f.mod),
		fileEntry(hidden, []byte("secret"), f.mod),
		dirEntry(f.docs, f.mod),
	)
	f.env.connectOK()
	a := f.a
	src := a.BrowserWindows()[0].ActiveTabPeek()
	src.FocusFilter()
	if !src.FilterOpen.Peek() || src.FilterFocusSeq.Peek() != 1 {
		t.Fatalf("first FocusFilter: open=%v seq=%d, want true/1", src.FilterOpen.Peek(), src.FilterFocusSeq.Peek())
	}
	src.FocusFilter()
	if src.FilterFocusSeq.Peek() != 2 {
		t.Fatalf("second FocusFilter seq=%d, want 2", src.FilterFocusSeq.Peek())
	}
	src.SetFilterQuery("a.txt")
	if got := entryNames(src.Entries.Peek()); !reflect.DeepEqual(got, []string{"a.txt"}) {
		t.Fatalf("filtered src entries = %v, want [a.txt]", got)
	}

	dup := a.DuplicateTab(src)
	if dup == nil {
		t.Fatal("DuplicateTab returned nil")
	}
	if dup.FilterOpen.Peek() || dup.FilterQuery.Peek() != "" {
		t.Fatalf("dup filter state = open:%v query:%q, want closed/empty", dup.FilterOpen.Peek(), dup.FilterQuery.Peek())
	}
	if got, want := entryNames(dup.Entries.Peek()), []string{"a.txt", "b.txt", "c.txt", "docs"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("dup entries with ShowHidden=false = %v, want %v", got, want)
	}

	a.SetShowHidden(true)
	dup2 := a.DuplicateTab(src)
	if got, want := entryNames(dup2.Entries.Peek()), []string{"a.txt", "b.txt", "c.txt", ".secret", "docs"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("dup2 entries with ShowHidden=true = %v, want %v", got, want)
	}
}

func TestCloseTabsExceptRecordsClosedTabsForRestore(t *testing.T) {
	f := newBrowserFixture(t)
	f.env.connectOK()
	win := f.a.BrowserWindows()[0]
	t0 := win.ActiveTabPeek()
	t1 := win.OpenTabAt(f.docs)
	f.env.waitTabReady("t1 docs", t1, f.docs)
	t2 := win.OpenTabAt(f.etc)
	f.env.waitTabReady("t2 etc", t2, f.etc)
	t3 := win.OpenTabAt(f.sub)
	f.env.waitTabReady("t3 sub", t3, f.sub)

	win.CloseOtherTabs(t2)
	if got := win.Tabs.Peek(); len(got) != 1 || got[0] != t2 {
		t.Fatalf("tabs after CloseOtherTabs = %v, want [t2]", got)
	}
	_ = t0
	// Batch closed tabs were t0 (/home/alice), t1 (/home/alice/docs), t3 (/home/alice/docs/sub).
	for i, want := range []string{f.sub, f.docs, f.home} {
		reopened := win.ReopenClosedTab()
		if reopened == nil {
			t.Fatalf("ReopenClosedTab %d returned nil, want %s", i, want)
		}
		if reopened.CurrentPath.Peek() != want {
			t.Fatalf("ReopenClosedTab %d path = %q, want %q", i, reopened.CurrentPath.Peek(), want)
		}
		f.env.waitTabReady("reopened "+want, reopened, want)
	}
	if win.ReopenClosedTab() != nil {
		t.Fatal("expected closedTabs stack to be empty")
	}
}
