package app

import (
	"context"
	"io/fs"
	"reflect"
	"sync"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"linux-file-look/internal/remote"
)

func TestNavigationHistoryUpRefreshAndRoot(t *testing.T) {
	home := "/home/alice"
	docs := home + "/docs"
	readme := docs + "/readme.md"
	mod := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	fsys := newFakeFS(home)
	fsys.setFile(readme, []byte("# readme"))
	fsys.setFile(home+"/a.txt", []byte("a"))
	fsys.setFile(home+"/b.txt", []byte("b"))
	fsys.setFile("/etc/hosts", []byte("127.0.0.1 localhost"))
	fsys.setDir("/", dirEntry("/home", mod), dirEntry("/etc", mod))
	fsys.setDir("/home", dirEntry(home, mod))
	fsys.setDir(home, dirEntry(docs, mod), fileEntry(home+"/a.txt", []byte("a"), mod), fileEntry(home+"/b.txt", []byte("b"), mod))
	fsys.setDir(docs, fileEntry(readme, []byte("# readme"), mod))
	fsys.setDir("/etc", fileEntry("/etc/hosts", []byte("127.0.0.1 localhost"), mod))
	env := newTestEnv(t, fsys)
	a := env.app
	env.connectOK()

	if a.CurrentPath.Peek() != home || a.NavPhase.Peek() != NavReady || len(a.Entries.Peek()) != 3 {
		t.Fatalf("initial listing path=%q nav=%v entries=%d", a.CurrentPath.Peek(), a.NavPhase.Peek(), len(a.Entries.Peek()))
	}
	if a.CanBack.Peek() || a.CanForward.Peek() {
		t.Fatal("initial page should be the bottom of history")
	}
	callsAtHome := fsys.listCallSnapshot()
	a.Back()
	a.Forward()
	if a.CurrentPath.Peek() != home || a.NavPhase.Peek() != NavReady {
		t.Fatalf("Back/Forward at first page changed state: path=%q nav=%v", a.CurrentPath.Peek(), a.NavPhase.Peek())
	}
	if got := fsys.listCallSnapshot(); !reflect.DeepEqual(got, callsAtHome) {
		t.Fatalf("no-op history calls triggered List: %v -> %v", callsAtHome, got)
	}

	if err := a.OpenAddress("  //home//alice/docs/ "); err != nil {
		t.Fatalf("OpenAddress(docs): %v", err)
	}
	env.pumpUntil("docs ready", func() bool {
		return a.CurrentPath.Peek() == docs && a.NavPhase.Peek() == NavReady && len(a.Entries.Peek()) == 1
	})
	if !a.CanBack.Peek() || a.CanForward.Peek() {
		t.Fatalf("history after opening docs: back=%v forward=%v, want true/false", a.CanBack.Peek(), a.CanForward.Peek())
	}

	a.Back()
	env.pumpUntil("back to home", func() bool {
		return a.CurrentPath.Peek() == home && a.NavPhase.Peek() == NavReady && len(a.Entries.Peek()) == 3
	})
	if a.CanBack.Peek() || !a.CanForward.Peek() {
		t.Fatalf("history after Back: back=%v forward=%v, want false/true", a.CanBack.Peek(), a.CanForward.Peek())
	}

	a.Forward()
	env.pumpUntil("forward to docs", func() bool {
		return a.CurrentPath.Peek() == docs && a.NavPhase.Peek() == NavReady && len(a.Entries.Peek()) == 1
	})
	if a.CanForward.Peek() || !a.CanBack.Peek() {
		t.Fatalf("history after Forward: back=%v forward=%v, want true/false", a.CanBack.Peek(), a.CanForward.Peek())
	}

	// Return to home, then enter a new directory while docs is in the forward
	// stack. The new navigation must discard that forward entry.
	a.Back()
	env.pumpUntil("back home before new navigation", func() bool {
		return a.CurrentPath.Peek() == home && a.NavPhase.Peek() == NavReady
	})
	if !a.CanForward.Peek() {
		t.Fatal("docs should be in forward stack before new navigation")
	}
	if err := a.OpenAddress("/etc"); err != nil {
		t.Fatalf("OpenAddress(/etc): %v", err)
	}
	env.pumpUntil("/etc ready", func() bool {
		return a.CurrentPath.Peek() == "/etc" && a.NavPhase.Peek() == NavReady && len(a.Entries.Peek()) == 1
	})
	if a.CanForward.Peek() {
		t.Fatal("entering a new directory did not clear forward stack")
	}
	a.Back()
	env.pumpUntil("back home from etc", func() bool {
		return a.CurrentPath.Peek() == home && a.NavPhase.Peek() == NavReady
	})
	if !a.CanForward.Peek() {
		t.Fatal("Back did not populate forward stack")
	}
	a.Forward()
	env.pumpUntil("forward to etc", func() bool {
		return a.CurrentPath.Peek() == "/etc" && a.NavPhase.Peek() == NavReady
	})

	if err := a.OpenAddress("/"); err != nil {
		t.Fatalf("OpenAddress(/): %v", err)
	}
	env.pumpUntil("root ready", func() bool {
		return a.CurrentPath.Peek() == "/" && a.NavPhase.Peek() == NavReady && len(a.Entries.Peek()) == 2
	})
	a.Back()
	env.pumpUntil("back to etc before Up", func() bool {
		return a.CurrentPath.Peek() == "/etc" && a.NavPhase.Peek() == NavReady
	})
	if !a.CanForward.Peek() {
		t.Fatal("root should be in forward stack before Up")
	}
	a.Up()
	env.pumpUntil("Up from /etc goes to root", func() bool {
		tab := a.primaryTab()
		return a.CurrentPath.Peek() == "/" && a.NavPhase.Peek() == NavReady && tab != nil && tab.navCancel == nil
	})
	if a.CanForward.Peek() {
		t.Fatal("Up navigation did not clear the forward stack")
	}

	// Up at root is a strict no-op: no new load and no history change.
	callsBefore := len(fsys.listCallSnapshot())
	backBefore, forwardBefore := a.CanBack.Peek(), a.CanForward.Peek()
	a.Up()
	if a.CurrentPath.Peek() != "/" || a.CanBack.Peek() != backBefore || a.CanForward.Peek() != forwardBefore {
		t.Fatalf("Up at root changed state: path=%q back=%v forward=%v", a.CurrentPath.Peek(), a.CanBack.Peek(), a.CanForward.Peek())
	}
	if calls := fsys.listCallSnapshot(); len(calls) != callsBefore {
		t.Fatalf("Up at root issued List: %v", calls)
	}

	// Refresh reloads in place and keeps history flags intact.
	newPath := "/new-after-refresh.txt"
	fsys.setFile(newPath, []byte("fresh"))
	fsys.setDir("/", dirEntry("/home", mod), dirEntry("/etc", mod), fileEntry(newPath, []byte("fresh"), mod))
	a.Refresh()
	env.pumpUntil("root refreshed", func() bool {
		_, ok := findEntry(a.Entries.Peek(), newPath)
		return a.CurrentPath.Peek() == "/" && a.NavPhase.Peek() == NavReady && ok
	})
	if !a.CanBack.Peek() || a.CanForward.Peek() {
		t.Fatalf("Refresh changed history flags: back=%v forward=%v", a.CanBack.Peek(), a.CanForward.Peek())
	}
	if fsys.listCount("/") != 3 {
		t.Fatalf("List(/) count=%d, want 3 (initial, Up, Refresh): %v", fsys.listCount("/"), fsys.listCallSnapshot())
	}
}

func TestOpenAddressRejectsRelativeAndFailedTargetsEnterHistory(t *testing.T) {
	home := "/home/alice"
	mod := time.Date(2026, 9, 2, 12, 0, 0, 0, time.UTC)
	fsys := newFakeFS(home)
	fsys.setFile(home+"/a.txt", []byte("a"))
	fsys.setDir(home, fileEntry(home+"/a.txt", []byte("a"), mod))
	env := newTestEnv(t, fsys)
	a := env.app
	env.connectOK()
	initialEntries := append([]remote.Entry(nil), a.Entries.Peek()...)
	callsBefore := fsys.listCallSnapshot()

	for _, raw := range []string{"relative/path", ".", "   ", "\t"} {
		err := a.OpenAddress(raw)
		if err == nil {
			t.Errorf("OpenAddress(%q) unexpectedly succeeded", raw)
		}
		if a.CurrentPath.Peek() != home || a.NavPhase.Peek() != NavReady {
			t.Fatalf("invalid address %q changed current directory: path=%q nav=%v", raw, a.CurrentPath.Peek(), a.NavPhase.Peek())
		}
		if !reflect.DeepEqual(a.Entries.Peek(), initialEntries) {
			t.Fatalf("invalid address %q changed entries", raw)
		}
		if a.CanBack.Peek() || a.CanForward.Peek() {
			t.Fatalf("invalid address %q changed history flags", raw)
		}
	}
	if got := fsys.listCallSnapshot(); !reflect.DeepEqual(got, callsBefore) {
		t.Fatalf("invalid addresses triggered List: %v -> %v", callsBefore, got)
	}

	missing := "/does/not/exist"
	if err := a.OpenAddress(missing); err != nil {
		t.Fatalf("OpenAddress(valid absolute missing): %v", err)
	}
	env.pumpUntil("missing directory error", func() bool {
		return a.CurrentPath.Peek() == missing && a.NavPhase.Peek() == NavError
	})
	if a.NavError.Peek() != "目录不存在或已被移除。" {
		t.Fatalf("NavError = %q", a.NavError.Peek())
	}
	if got := a.Entries.Peek(); got == nil || len(got) != 0 {
		t.Fatalf("failed target entries = %#v, want non-nil empty", got)
	}
	if a.Selected.PeekLen() != 0 || len(a.Viewers()) != 0 {
		t.Fatalf("failed target left selection/viewers populated: selected=%d viewers=%v", a.Selected.PeekLen(), a.Viewers())
	}
	if !a.CanBack.Peek() || a.CanForward.Peek() {
		t.Fatalf("failed target history flags back=%v forward=%v, want true/false", a.CanBack.Peek(), a.CanForward.Peek())
	}
	if a.Banner.Peek() != nil {
		t.Fatalf("directory error should be inline, not a banner: %#v", a.Banner.Peek())
	}
	if a.Phase.Peek() != PhaseConnected {
		t.Fatalf("path-not-found error changed connection phase to %v", a.Phase.Peek())
	}

	a.Back()
	env.pumpUntil("back from failed target", func() bool {
		return a.CurrentPath.Peek() == home && a.NavPhase.Peek() == NavReady && len(a.Entries.Peek()) == 1
	})
	if a.NavError.Peek() != "" || !a.CanForward.Peek() {
		t.Fatalf("after Back: navError=%q forward=%v", a.NavError.Peek(), a.CanForward.Peek())
	}
	a.Forward()
	env.pumpUntil("forward to failed target", func() bool {
		return a.CurrentPath.Peek() == missing && a.NavPhase.Peek() == NavError
	})
	if fsys.listCount(missing) != 2 {
		t.Fatalf("failed target List count=%d, want 2 (initial + Forward)", fsys.listCount(missing))
	}

	a.Back()
	env.pumpUntil("back home again", func() bool {
		return a.CurrentPath.Peek() == home && a.NavPhase.Peek() == NavReady
	})

	forbidden := "/forbidden"
	fsys.setListError(forbidden, remote.Wrap(remote.KindPermission, "list", fs.ErrPermission))
	if err := a.OpenAddress(forbidden); err != nil {
		t.Fatalf("OpenAddress(forbidden): %v", err)
	}
	env.pumpUntil("permission error state", func() bool {
		return a.CurrentPath.Peek() == forbidden && a.NavPhase.Peek() == NavError
	})
	if a.NavError.Peek() != "没有权限读取此目录。" {
		t.Fatalf("permission NavError = %q", a.NavError.Peek())
	}
	if len(a.Entries.Peek()) != 0 {
		t.Fatalf("permission failure left old entries visible: %#v", a.Entries.Peek())
	}
	if a.Phase.Peek() != PhaseConnected {
		t.Fatalf("permission failure disconnected app: phase=%v", a.Phase.Peek())
	}

	a.Disconnect()
	if err := a.OpenAddress("/"); err == nil {
		t.Fatal("OpenAddress while disconnected unexpectedly succeeded")
	}
	if a.CurrentPath.Peek() != "" {
		t.Fatalf("OpenAddress while disconnected changed path to %q", a.CurrentPath.Peek())
	}
}

func TestStaleDirectoryListResultCannotOverwriteLatestNavigation(t *testing.T) {
	home := "/home/alice"
	slow := home + "/slow"
	fast := home + "/fast"
	slowFile := slow + "/slow.txt"
	fastFile := fast + "/fast.txt"
	mod := time.Date(2026, 9, 3, 12, 0, 0, 0, time.UTC)
	fsys := newFakeFS(home)
	fsys.setFile(home+"/a.txt", []byte("a"))
	fsys.setDir(home, fileEntry(home+"/a.txt", []byte("a"), mod))
	env := newTestEnv(t, fsys)
	a := env.app
	env.connectOK()

	entered := make(chan struct{})
	release := make(chan struct{})
	ctxCh := make(chan context.Context, 1)
	var enterOnce, releaseOnce sync.Once
	defer closeChannelOnce(release, &releaseOnce)
	fsys.setListHook(func(ctx context.Context, dir string) ([]remote.Entry, error) {
		switch dir {
		case slow:
			closeChannelOnce(entered, &enterOnce)
			ctxCh <- ctx
			<-release // deliberately ignores cancellation: the UI guard must reject it
			return []remote.Entry{fileEntry(slowFile, []byte("slow"), mod)}, nil
		case fast:
			return []remote.Entry{fileEntry(fastFile, []byte("fast"), mod)}, nil
		default:
			return nil, remote.Wrap(remote.KindNotExist, "list", fs.ErrNotExist)
		}
	})

	if err := a.OpenAddress(slow); err != nil {
		t.Fatalf("OpenAddress(slow): %v", err)
	}
	waitClosed(t, entered, "slow List entered")
	slowCtx := waitValue(t, ctxCh, "slow List context")
	if a.CurrentPath.Peek() != slow || a.NavPhase.Peek() != NavLoading || len(a.Entries.Peek()) != 0 {
		t.Fatalf("while slow load pending: path=%q nav=%v entries=%d", a.CurrentPath.Peek(), a.NavPhase.Peek(), len(a.Entries.Peek()))
	}

	if err := a.OpenAddress(fast); err != nil {
		t.Fatalf("OpenAddress(fast): %v", err)
	}
	select {
	case <-slowCtx.Done():
	default:
		t.Fatal("starting a new navigation did not cancel the previous List context")
	}
	env.pumpUntil("fast directory ready", func() bool {
		_, ok := findEntry(a.Entries.Peek(), fastFile)
		return a.CurrentPath.Peek() == fast && a.NavPhase.Peek() == NavReady && ok
	})
	postedBefore := env.sched.postedCount()

	closeChannelOnce(release, &releaseOnce)
	env.waitDrain("late slow List callback", postedBefore+1)

	if a.CurrentPath.Peek() != fast || a.NavPhase.Peek() != NavReady {
		t.Fatalf("late slow result changed navigation: path=%q nav=%v", a.CurrentPath.Peek(), a.NavPhase.Peek())
	}
	if got, want := entryNames(a.Entries.Peek()), []string{"fast.txt"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("entries after late slow result = %v, want %v", got, want)
	}
	if a.NavError.Peek() != "" || a.Banner.Peek() != nil || len(a.Viewers()) != 0 {
		t.Fatalf("late result polluted state: navError=%q banner=%#v viewers=%v", a.NavError.Peek(), a.Banner.Peek(), a.Viewers())
	}
	if got := fsys.listCount(slow); got != 1 || fsys.listCount(fast) != 1 {
		t.Fatalf("List counts slow=%d fast=%d, want 1 each", got, fsys.listCount(fast))
	}
}

type refreshCase struct {
	env   *testEnv
	fsys  *fakeFS
	a     *App
	home  string
	aPath string
	bPath string
	docs  string
	mod   time.Time
}

func newRefreshCase(t *testing.T) *refreshCase {
	t.Helper()
	home := "/home/alice"
	aPath := home + "/a.txt"
	bPath := home + "/b.txt"
	docs := home + "/docs"
	inner := docs + "/inner.txt"
	mod := time.Date(2026, 9, 4, 12, 0, 0, 0, time.UTC)
	fsys := newFakeFS(home)
	fsys.setFile(aPath, []byte("alpha"))
	fsys.setFile(bPath, []byte("beta"))
	fsys.setFile(inner, []byte("inner"))
	fsys.setDir(docs, fileEntry(inner, []byte("inner"), mod))
	fsys.setDir(home,
		fileEntry(aPath, []byte("alpha"), mod),
		fileEntry(bPath, []byte("beta"), mod),
		dirEntry(docs, mod),
	)
	env := newTestEnv(t, fsys)
	env.connectOK()
	return &refreshCase{env: env, fsys: fsys, a: env.app, home: home, aPath: aPath, bPath: bPath, docs: docs, mod: mod}
}

func (c *refreshCase) waitReady(desc string) {
	c.env.pumpUntil(desc, func() bool {
		return c.a.CurrentPath.Peek() == c.home && c.a.NavPhase.Peek() == NavReady
	})
}

func TestRefreshKeepsSelectionIntersectionWithoutDrivingViewers(t *testing.T) {
	t.Run("single ordinary file kept and existing viewer stays on its own snapshot", func(t *testing.T) {
		c := newRefreshCase(t)
		v := c.env.activateViewer(c.aPath)
		m := c.env.waitViewer("initial a viewer", v, PreviewReady)
		if m.Text != "alpha" || m.Name != "a.txt" {
			t.Fatalf("initial viewer = %+v", m)
		}
		// Keep the same length: a viewer keeps the entry metadata (including
		// Size) captured when it was opened; Retry re-reads bytes with it.
		updated := []byte("ALPHA")
		c.fsys.setFile(c.aPath, updated)
		c.fsys.setDir(c.home,
			fileEntry(c.aPath, updated, c.mod),
			fileEntry(c.bPath, []byte("beta"), c.mod),
			dirEntry(c.docs, c.mod),
		)
		opensBefore := c.fsys.openCount(c.aPath)
		backBefore, forwardBefore := c.a.CanBack.Peek(), c.a.CanForward.Peek()

		c.a.Refresh()
		if c.a.NavPhase.Peek() != NavLoading {
			t.Fatalf("Refresh did not enter loading synchronously: %v", c.a.NavPhase.Peek())
		}
		if got := v.Preview.Peek(); got == nil || got.Phase != PreviewReady || got.Text != "alpha" {
			t.Fatalf("Refresh changed the open viewer: %+v", got)
		}
		c.waitReady("refresh ready")
		if got := selectedPaths(c.a); !reflect.DeepEqual(got, []string{c.aPath}) {
			t.Fatalf("selection after refresh = %v, want [%s]", got, c.aPath)
		}
		if !reflect.DeepEqual(c.a.lastSelection, []string{c.aPath}) {
			t.Fatalf("lastSelection after refresh = %v", c.a.lastSelection)
		}
		if got := c.fsys.openCount(c.aPath); got != opensBefore {
			t.Fatalf("refresh re-read the open viewer: opens=%d want %d", got, opensBefore)
		}
		if got := c.env.sched.activeTimers(); got != 0 {
			t.Fatalf("refresh scheduled timers: %d, want 0", got)
		}
		if c.a.CanBack.Peek() != backBefore || c.a.CanForward.Peek() != forwardBefore {
			t.Fatalf("Refresh changed history: back=%v forward=%v, want unchanged %v/%v", c.a.CanBack.Peek(), c.a.CanForward.Peek(), backBefore, forwardBefore)
		}
		if got := c.a.Viewers(); len(got) != 1 || got[0] != v {
			t.Fatalf("Refresh changed viewers: %v", got)
		}

		// Refreshing the listing never reloads viewer windows; Retry is the
		// explicit way to pick up new file content.
		v.Retry()
		if p := v.Preview.Peek(); p == nil || p.Phase != PreviewLoading || p.Name != "a.txt" {
			t.Fatalf("viewer right after Retry = %+v, want loading a.txt", p)
		}
		refreshed := c.env.waitViewer("refreshed viewer", v, PreviewReady)
		if refreshed.Name != "a.txt" || refreshed.Text != "ALPHA" || refreshed.Truncated || refreshed.Empty || !refreshed.CanDownload {
			t.Fatalf("refreshed viewer = %+v, want updated text", refreshed)
		}
		if got := c.fsys.openCount(c.aPath); got != opensBefore+1 {
			t.Fatalf("open count after explicit Retry = %d, want %d", got, opensBefore+1)
		}
	})

	t.Run("multiple selected files survive without opening viewers", func(t *testing.T) {
		c := newRefreshCase(t)
		v := c.env.activateViewer(c.aPath)
		c.env.waitViewer("initial viewer", v, PreviewReady)
		c.a.Selected.Replace(c.aPath, c.bPath)
		c.a.SelectionChanged([]string{c.bPath, c.aPath})
		opensA, opensB := c.fsys.openCount(c.aPath), c.fsys.openCount(c.bPath)
		before := v.Preview.Peek()

		c.a.Refresh()
		c.waitReady("refresh ready with multiple selected")
		if got, want := selectedPaths(c.a), []string{c.aPath, c.bPath}; !reflect.DeepEqual(got, want) {
			t.Fatalf("selection after refresh = %v, want %v", got, want)
		}
		if !reflect.DeepEqual(c.a.lastSelection, []string{c.aPath, c.bPath}) {
			t.Fatalf("lastSelection = %v", c.a.lastSelection)
		}
		if got := c.env.sched.activeTimers(); got != 0 {
			t.Fatalf("multi-selection refresh scheduled timers: %d", got)
		}
		if got := c.a.Viewers(); len(got) != 1 || got[0] != v {
			t.Fatalf("multi-selection refresh changed viewers: %v", got)
		}
		if after := v.Preview.Peek(); after != before {
			t.Fatalf("multi-selection refresh changed viewer preview: %+v -> %+v", before, after)
		}
		if c.fsys.openCount(c.aPath) != opensA || c.fsys.openCount(c.bPath) != opensB || opensB != 0 {
			t.Fatalf("refresh opened files: a=%d b=%d (before %d/%d)", c.fsys.openCount(c.aPath), c.fsys.openCount(c.bPath), opensA, opensB)
		}
	})

	t.Run("single selected directory survives without opening a viewer", func(t *testing.T) {
		c := newRefreshCase(t)
		c.a.Selected.Replace(c.docs)
		c.a.SelectionChanged([]string{c.docs})
		c.a.Refresh()
		c.waitReady("refresh ready with directory selected")
		if got := selectedPaths(c.a); !reflect.DeepEqual(got, []string{c.docs}) {
			t.Fatalf("directory selection after refresh = %v", got)
		}
		if len(c.a.Viewers()) != 0 || c.env.sched.activeTimers() != 0 || len(c.fsys.openCallSnapshot()) != 0 {
			t.Fatalf("directory refresh opened a viewer: viewers=%v timers=%d opens=%v", c.a.Viewers(), c.env.sched.activeTimers(), c.fsys.openCallSnapshot())
		}
	})

	t.Run("vanished selection is pruned and open viewer is left alone", func(t *testing.T) {
		c := newRefreshCase(t)
		v := c.env.activateViewer(c.aPath)
		c.env.waitViewer("initial viewer", v, PreviewReady)
		opensBefore := c.fsys.openCount(c.aPath)
		c.fsys.setDir(c.home,
			fileEntry(c.bPath, []byte("beta"), c.mod),
			dirEntry(c.docs, c.mod),
		)
		c.a.Refresh()
		c.waitReady("refresh ready after selected file vanished")
		if got := selectedPaths(c.a); len(got) != 0 {
			t.Fatalf("vanished selection was retained: %v", got)
		}
		if len(c.a.lastSelection) != 0 {
			t.Fatalf("lastSelection = %v after vanished selection, want empty", c.a.lastSelection)
		}
		if c.fsys.openCount(c.aPath) != opensBefore || len(c.a.Viewers()) != 1 || c.a.ViewerForPath(c.aPath) != v {
			t.Fatalf("vanished selection disturbed viewer: opens=%d viewers=%v", c.fsys.openCount(c.aPath), c.a.Viewers())
		}
		if got := v.Preview.Peek(); got == nil || got.Phase != PreviewReady || got.Text != "alpha" {
			t.Fatalf("open viewer changed after its file left the listing: %+v", got)
		}
	})

	t.Run("one of two selected files remaining keeps only that selection", func(t *testing.T) {
		c := newRefreshCase(t)
		c.a.Selected.Replace(c.aPath, c.bPath)
		c.a.SelectionChanged([]string{c.aPath, c.bPath})
		c.fsys.setDir(c.home,
			fileEntry(c.bPath, []byte("beta"), c.mod),
			dirEntry(c.docs, c.mod),
		)
		c.a.Refresh()
		c.waitReady("refresh ready with one of two selected remaining")
		if got, want := selectedPaths(c.a), []string{c.bPath}; !reflect.DeepEqual(got, want) {
			t.Fatalf("selection after intersection = %v, want only b.txt", got)
		}
		if !reflect.DeepEqual(c.a.lastSelection, []string{c.bPath}) {
			t.Fatalf("lastSelection = %v, want only b.txt", c.a.lastSelection)
		}
		if len(c.a.Viewers()) != 0 || c.env.sched.activeTimers() != 0 {
			t.Fatalf("refresh opened viewers or scheduled timers: viewers=%v timers=%d", c.a.Viewers(), c.env.sched.activeTimers())
		}
		if c.fsys.openCount(c.aPath) != 0 || c.fsys.openCount(c.bPath) != 0 {
			t.Fatalf("refresh read selected files: a=%d b=%d", c.fsys.openCount(c.aPath), c.fsys.openCount(c.bPath))
		}
	})
}

func TestSetShowHiddenPersistsFiltersAndLeavesViewersIndependent(t *testing.T) {
	home := "/home/alice"
	mod := time.Date(2026, 9, 5, 12, 0, 0, 0, time.UTC)
	hiddenText := home + "/.secret.txt"
	hiddenClip := home + "/.clip.mp4"
	hiddenDir := home + "/.config"
	visible := home + "/visible.txt"
	hiddenTextData := []byte("hidden text")
	hiddenClipData := []byte("0123456789-clip-data")
	visibleData := []byte("visible text")
	fsys := newFakeFS(home)
	fsys.setFile(hiddenText, hiddenTextData)
	fsys.setFile(hiddenClip, hiddenClipData)
	fsys.setFile(visible, visibleData)
	fsys.setDir(home,
		fileEntry(hiddenText, hiddenTextData, mod),
		dirEntry(hiddenDir, mod),
		fileEntry(hiddenClip, hiddenClipData, mod),
		fileEntry(visible, visibleData, mod),
	)
	env := newTestEnv(t, fsys)
	a := env.app
	env.connectOK()

	if got, want := entryNames(a.Entries.Peek()), []string{"visible.txt"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("default filtered entries = %v, want %v", got, want)
	}
	a.SetShowHidden(true)
	if !a.ShowHidden.Peek() {
		t.Fatal("ShowHidden signal not set to true")
	}
	if got := len(a.Entries.Peek()); got != 4 {
		t.Fatalf("visible entries after showing hidden = %d, want 4", got)
	}
	if !env.savedConfig().ShowHidden {
		t.Fatal("show_hidden=true was not persisted")
	}

	a.ActivateEntry(env.entryAt(hiddenClip))
	clipViewer := a.ViewerForPath(hiddenClip)
	if clipViewer == nil {
		t.Fatal("activating the hidden video did not open a viewer")
	}
	m := env.waitViewer("hidden video viewer", clipViewer, PreviewReady)
	if m.Kind != PreviewVideo || m.Token == "" || m.VideoURL == "" {
		t.Fatalf("hidden video viewer = %#v, want ready video token", m)
	}
	oldURL, oldToken := m.VideoURL, m.Token
	if status, body := httpGetOK(t, oldURL); status != 200 || !reflect.DeepEqual(body, hiddenClipData) {
		t.Fatalf("active hidden video GET = (%d,%q), want 200 with data", status, body)
	}
	env.pumpUntil("hidden video reader closed", func() bool { return fsys.allReadersClosed() })

	a.SetShowHidden(false)
	if a.ShowHidden.Peek() {
		t.Fatal("ShowHidden signal not cleared")
	}
	if got, want := entryNames(a.Entries.Peek()), []string{"visible.txt"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("entries after hiding again = %v, want %v", got, want)
	}
	if got := selectedPaths(a); len(got) != 0 {
		t.Fatalf("hidden selection was not removed: %v", got)
	}
	if len(a.lastSelection) != 0 {
		t.Fatalf("lastSelection = %v, want empty after hidden removal", a.lastSelection)
	}
	// Hiding dotfiles filters listings and selections only. An already open
	// independent viewer is a separate window and keeps its token and content.
	if a.ViewerForPath(hiddenClip) != clipViewer || clipViewer.closed || clipViewer.token != oldToken {
		t.Fatalf("hiding hidden files disturbed the open viewer: %v closed=%v token=%q", a.Viewers(), clipViewer.closed, clipViewer.token)
	}
	if p := clipViewer.Preview.Peek(); p == nil || p.Phase != PreviewReady || p.Kind != PreviewVideo || p.Token != oldToken || p.VideoURL != oldURL {
		t.Fatalf("hidden-file filter changed viewer preview: %#v", p)
	}
	if status, body := httpGetOK(t, oldURL); status != 200 || !reflect.DeepEqual(body, hiddenClipData) {
		t.Fatalf("hidden video GET after filter change = (%d,%q), want 200 with data", status, body)
	}
	env.pumpUntil("hidden video reader closed after second GET", func() bool { return fsys.allReadersClosed() })
	if saved := env.savedConfig(); saved.ShowHidden {
		t.Fatal("show_hidden=false was not persisted")
	}

	// A mixed selection loses only the hidden member; selection changes alone
	// never open viewers or read files.
	a.SetShowHidden(true)
	if len(a.Entries.Peek()) != 4 {
		t.Fatalf("entries after re-showing hidden = %d, want 4", len(a.Entries.Peek()))
	}
	a.Selected.Replace(hiddenText, visible)
	a.SelectionChanged([]string{visible, hiddenText})
	if got := a.Viewers(); len(got) != 1 || got[0] != clipViewer {
		t.Fatalf("selection with hidden file opened viewers: %v", got)
	}
	a.SetShowHidden(false)
	if got := selectedPaths(a); !reflect.DeepEqual(got, []string{visible}) {
		t.Fatalf("selection after hiding mixed set = %v, want [%s]", got, visible)
	}
	if !reflect.DeepEqual(a.lastSelection, []string{visible}) {
		t.Fatalf("lastSelection after hiding mixed set = %v", a.lastSelection)
	}
	if got := a.Viewers(); len(got) != 1 || got[0] != clipViewer {
		t.Fatalf("hiding mixed selection changed viewers: %v", got)
	}
	if env.sched.activeTimers() != 0 {
		t.Fatalf("hiding mixed selection scheduled timers: %d", env.sched.activeTimers())
	}
	if fsys.openCount(hiddenText) != 0 || fsys.openCount(hiddenClip) != 1 || fsys.openCount(visible) != 0 {
		t.Fatalf("unexpected open counts hiddenText=%d hiddenClip=%d visible=%d, want 0/1/0", fsys.openCount(hiddenText), fsys.openCount(hiddenClip), fsys.openCount(visible))
	}
	if saved := env.savedConfig(); saved.ShowHidden {
		t.Fatal("show_hidden=false was not persisted after mixed selection")
	}

	// Closing the viewer explicitly revokes its stream token.
	clipViewer.Close()
	if status, _ := httpGetOK(t, oldURL); status != 404 {
		t.Fatalf("closed viewer token status = %d, want 404", status)
	}
	if len(a.Viewers()) != 0 {
		t.Fatalf("viewers remain after explicit close: %v", a.Viewers())
	}
}

func TestActivateEntryDirectoryFileAndSpecial(t *testing.T) {
	home := "/home/alice"
	docs := home + "/docs"
	notePath := home + "/note.txt"
	fifoPath := home + "/fifo"
	innerPath := docs + "/inner.txt"
	noteData := []byte("hello note")
	innerData := []byte("inner")
	mod := time.Date(2026, 9, 8, 12, 0, 0, 0, time.UTC)
	fsys := newFakeFS(home)
	fsys.setFile(notePath, noteData)
	fsys.setFile(innerPath, innerData)
	fsys.setDir(home,
		dirEntry(docs, mod),
		fileEntry(notePath, noteData, mod),
		remote.Entry{Path: fifoPath, Name: "fifo", ModTime: mod, Mode: fs.ModeNamedPipe | 0o600, Type: "other"},
	)
	fsys.setDir(docs, fileEntry(innerPath, innerData, mod))
	env := newTestEnv(t, fsys)
	a := env.app
	env.connectOK()

	a.ActivateEntry(env.entryAt(notePath))
	if got := a.ViewerForPath(notePath); got != nil {
		t.Fatalf("text activation created a viewer before preflight completed: %+v", got)
	}
	env.pumpUntil("text preflight opened the note viewer", func() bool { return a.ViewerForPath(notePath) != nil })
	noteViewer := a.ViewerForPath(notePath)
	m := noteViewer.Preview.Peek()
	if m == nil || m.Phase != PreviewReady || m.Kind != PreviewText {
		t.Fatalf("activated note viewer = %+v, want ready text from its preflight", m)
	}
	if m.Name != "note.txt" || m.Kind != PreviewText || m.Text != "hello note" || !m.CanDownload || !noteViewer.CanDownload() {
		t.Fatalf("activated file viewer = %+v CanDownload=%v", m, noteViewer.CanDownload())
	}
	if got := selectedPaths(a); !reflect.DeepEqual(got, []string{notePath}) {
		t.Fatalf("activated file selection = %v, want [%s]", got, notePath)
	}
	if env.sched.activeTimers() != 0 {
		t.Fatal("ordinary file preflight used a debounce timer")
	}

	docsEntry := env.entryAt(docs)
	if !docsEntry.IsDir {
		t.Fatalf("docs entry missing or not directory: %+v", docsEntry)
	}
	a.ActivateEntry(docsEntry)
	if got := a.Viewers(); len(got) != 1 || got[0] != noteViewer || a.ViewerForPath(notePath) != noteViewer {
		t.Fatalf("directory activation disturbed the independent viewer: %v", got)
	}
	if p := noteViewer.Preview.Peek(); p == nil || p.Phase != PreviewReady || p.Text != "hello note" {
		t.Fatalf("directory activation changed the open viewer: %+v", p)
	}
	if a.Selected.PeekLen() != 0 || len(a.lastSelection) != 0 {
		t.Fatalf("switching directory did not clear selection: selected=%d last=%v", a.Selected.PeekLen(), a.lastSelection)
	}
	if a.CurrentPath.Peek() != docs || a.NavPhase.Peek() != NavLoading {
		t.Fatalf("directory activation state path=%q nav=%v", a.CurrentPath.Peek(), a.NavPhase.Peek())
	}
	env.pumpUntil("docs listing ready", func() bool {
		return a.CurrentPath.Peek() == docs && a.NavPhase.Peek() == NavReady && len(a.Entries.Peek()) == 1
	})
	if a.Entries.Peek()[0].Name != "inner.txt" || a.ViewerForPath(notePath) != noteViewer || a.ViewerForPath(innerPath) != nil {
		t.Fatalf("docs listing/viewer state = entries:%v viewers:%v", entryNames(a.Entries.Peek()), a.Viewers())
	}
	if !a.CanBack.Peek() {
		t.Fatal("directory activation did not add previous directory to history")
	}

	a.Back()
	env.pumpUntil("back home", func() bool {
		return a.CurrentPath.Peek() == home && a.NavPhase.Peek() == NavReady && len(a.Entries.Peek()) == 3
	})
	if got := a.Viewers(); len(got) != 1 || got[0] != noteViewer || noteViewer.Preview.Peek().Phase != PreviewReady {
		t.Fatalf("Back disturbed the independent viewer: %v", got)
	}

	fifoEntry := env.entryAt(fifoPath)
	opensBefore := len(fsys.openCallSnapshot())
	a.ActivateEntry(fifoEntry)
	b := a.Banner.Peek()
	if b == nil || b.Kind != BannerError || !containsAll(b.Message, "fifo", "不是普通文件") || b.Action != ActionNone {
		t.Fatalf("special-file banner = %#v", b)
	}
	if a.Selected.PeekLen() != 0 || len(a.Viewers()) != 1 || a.ViewerForPath(fifoPath) != nil {
		t.Fatalf("special-file activation changed selection/viewers: selected=%d viewers=%v", a.Selected.PeekLen(), a.Viewers())
	}
	if len(fsys.openCallSnapshot()) != opensBefore {
		t.Fatalf("special file was opened: %v", fsys.openCallSnapshot())
	}
	if a.Phase.Peek() != PhaseConnected || a.NavPhase.Peek() != NavReady {
		t.Fatalf("special-file activation broke state: phase=%v nav=%v", a.Phase.Peek(), a.NavPhase.Peek())
	}
}

func TestActivateEntrySymlinkFollowsTargetsAndReportsErrors(t *testing.T) {
	home := "/home/alice"
	linkDir := home + "/link-docs"
	realDir := home + "/real-docs"
	linkFile := home + "/link-note.txt"
	realFile := home + "/real-note.txt"
	broken := home + "/broken"
	forbidden := home + "/forbidden-link"
	specialLink := home + "/pipe-link"
	regular := home + "/regular.txt"
	inside := linkDir + "/inside.txt"
	linkData := []byte("linked note body")
	regularData := []byte("regular body")
	mod := time.Date(2026, 9, 9, 12, 0, 0, 0, time.UTC)

	fsys := newFakeFS(home)
	fsys.setFile(linkFile, linkData)
	fsys.setFile(regular, regularData)
	fsys.setFile(inside, []byte("inside"))
	fsys.setDir(home,
		symlinkEntry(linkDir, mod),
		symlinkEntry(linkFile, mod),
		symlinkEntry(broken, mod),
		symlinkEntry(forbidden, mod),
		symlinkEntry(specialLink, mod),
		fileEntry(regular, regularData, mod),
	)
	fsys.setDir(linkDir, fileEntry(inside, []byte("inside"), mod))
	fsys.setStat(linkDir, remote.Entry{Path: realDir, Name: "real-docs", IsDir: true, Mode: fs.ModeDir | 0o755})
	fsys.setStat(linkFile, remote.Entry{Path: realFile, Name: "real-note.txt", Size: int64(len(linkData)), Mode: 0o644})
	fsys.setStatError(broken, remote.Wrap(remote.KindNotExist, "stat", fs.ErrNotExist))
	fsys.setStatError(forbidden, remote.Wrap(remote.KindPermission, "stat", fs.ErrPermission))
	fsys.setStat(specialLink, remote.Entry{Path: home + "/fifo-target", Mode: fs.ModeNamedPipe | 0o600})

	env := newTestEnv(t, fsys)
	a := env.app
	env.connectOK()
	entryOf := func(p string) remote.Entry {
		t.Helper()
		e, ok := findEntry(a.Entries.Peek(), p)
		if !ok {
			t.Fatalf("entry %q missing from %v", p, entryNames(a.Entries.Peek()))
		}
		return e
	}

	// Symlink to a directory: Stat is followed and the link path is navigated.
	a.ActivateEntry(entryOf(linkDir))
	env.pumpUntil("symlink directory listing ready", func() bool {
		return a.CurrentPath.Peek() == linkDir && a.NavPhase.Peek() == NavReady && len(a.Entries.Peek()) == 1
	})
	if fsys.statCount(linkDir) != 1 || a.Entries.Peek()[0].Name != "inside.txt" || len(a.Viewers()) != 0 {
		t.Fatalf("symlink dir state stat=%d entries=%v viewers=%v", fsys.statCount(linkDir), entryNames(a.Entries.Peek()), a.Viewers())
	}
	if a.Selected.PeekLen() != 0 {
		t.Fatalf("symlink dir activation left selection: %d", a.Selected.PeekLen())
	}
	a.Back()
	env.pumpUntil("back home after symlink dir", func() bool {
		return a.CurrentPath.Peek() == home && a.NavPhase.Peek() == NavReady && len(a.Entries.Peek()) == 6
	})

	// Symlink to a regular file: the viewer shows the target bytes under the
	// link name and path; it remains a symlink and is not downloadable.
	a.ActivateEntry(entryOf(linkFile))
	env.pumpUntil("symlink file viewer opened", func() bool { return a.ViewerForPath(linkFile) != nil })
	linkViewer := a.ViewerForPath(linkFile)
	m := env.waitViewer("symlink file viewer", linkViewer, PreviewReady)
	if fsys.statCount(linkFile) != 1 {
		t.Fatalf("Stat(linkFile) count=%d, want 1", fsys.statCount(linkFile))
	}
	if m.Name != "link-note.txt" || m.Kind != PreviewText || m.Text != "linked note body" || m.CanDownload || linkViewer.CanDownload() {
		t.Fatalf("symlink file viewer = %+v CanDownload=%v", m, linkViewer.CanDownload())
	}
	if entry := linkViewer.Entry(); entry.Path != linkFile || entry.Name != "link-note.txt" || !entry.IsSymlink || entry.IsDir {
		t.Fatalf("symlink viewer entry = %+v, want link path/name flagged as symlink", entry)
	}
	if got := selectedPaths(a); !reflect.DeepEqual(got, []string{linkFile}) {
		t.Fatalf("symlink file selection = %v, want [%s]", got, linkFile)
	}
	if a.CanDownload() {
		t.Fatal("CanDownload true for selected symlink")
	}
	if fsys.openCount(linkFile) != 1 || fsys.openCount(realFile) != 0 {
		t.Fatalf("symlink viewer opened link=%d target=%d, want 1 and 0", fsys.openCount(linkFile), fsys.openCount(realFile))
	}

	// Close the viewer and clear the selection so error assertions start with
	// no viewers and nothing selected.
	linkViewer.Close()
	if len(a.Viewers()) != 0 || a.ViewerForPath(linkFile) != nil || !linkViewer.closed {
		t.Fatalf("closing symlink viewer left state: viewers=%v closed=%v", a.Viewers(), linkViewer.closed)
	}
	a.Selected.Clear()
	a.SelectionChanged(nil)

	a.ActivateEntry(entryOf(broken))
	env.pumpUntil("broken symlink banner", func() bool { return a.Banner.Peek() != nil })
	b := a.Banner.Peek()
	if b.Kind != BannerError || !containsAll(b.Message, "broken", "路径不存在") {
		t.Fatalf("broken symlink banner = %#v", b)
	}
	if a.Phase.Peek() != PhaseConnected || a.NavPhase.Peek() != NavReady || len(a.Viewers()) != 0 {
		t.Fatalf("broken symlink damaged state: phase=%v nav=%v viewers=%v", a.Phase.Peek(), a.NavPhase.Peek(), a.Viewers())
	}
	if fsys.statCount(broken) != 1 {
		t.Fatalf("Stat(broken) count=%d, want 1", fsys.statCount(broken))
	}
	a.DismissBanner()

	a.ActivateEntry(entryOf(forbidden))
	env.pumpUntil("forbidden symlink banner", func() bool { return a.Banner.Peek() != nil })
	b = a.Banner.Peek()
	if b.Kind != BannerError || !containsAll(b.Message, "forbidden-link", "权限不足") {
		t.Fatalf("forbidden symlink banner = %#v", b)
	}
	if a.Phase.Peek() != PhaseConnected || a.NavPhase.Peek() != NavReady || len(a.Viewers()) != 0 {
		t.Fatalf("permission error damaged state: phase=%v nav=%v viewers=%v", a.Phase.Peek(), a.NavPhase.Peek(), a.Viewers())
	}
	a.DismissBanner()

	a.ActivateEntry(entryOf(specialLink))
	env.pumpUntil("special symlink target banner", func() bool { return a.Banner.Peek() != nil })
	b = a.Banner.Peek()
	if b.Kind != BannerError || !containsAll(b.Message, "pipe-link", "目标不是普通文件") {
		t.Fatalf("special symlink banner = %#v", b)
	}
	if fsys.openCount(specialLink) != 0 {
		t.Fatal("special symlink target was opened")
	}
	if len(a.Viewers()) != 0 {
		t.Fatalf("special symlink target opened a viewer: %v", a.Viewers())
	}
	a.DismissBanner()

	// The controller remains usable after all error cases. Reopening the file
	// after its viewer was closed creates a fresh viewer instance.
	a.ActivateEntry(entryOf(linkFile))
	env.pumpUntil("symlink viewer reopened", func() bool { return a.ViewerForPath(linkFile) != nil })
	reopened := a.ViewerForPath(linkFile)
	if reopened == linkViewer {
		t.Fatal("reopening a closed symlink viewer reused the closed instance")
	}
	m = env.waitViewer("symlink viewer after errors", reopened, PreviewReady)
	if m.Text != "linked note body" || m.Name != "link-note.txt" || a.CanDownload() || reopened.CanDownload() || fsys.statCount(linkFile) != 2 {
		t.Fatalf("recovered symlink viewer = %+v CanDownload=%v stat=%d", m, reopened.CanDownload(), fsys.statCount(linkFile))
	}
	if got := a.Viewers(); len(got) != 1 || got[0] != reopened {
		t.Fatalf("Viewers() after reopening symlink = %v, want only the new viewer", got)
	}
}

func TestSyncSelectionSortsAndAdoptsSnapshot(t *testing.T) {
	a := &App{}
	tab := newBrowserTab(a)
	a.legacyTab = tab
	keys := []string{"/z.txt", "/a.txt", "/m.txt"}
	want := []string{"/a.txt", "/m.txt", "/z.txt"}

	tab.SyncSelection(keys)
	if !reflect.DeepEqual(keys, want) {
		t.Fatalf("SyncSelection did not sort its owned slice in place: %v", keys)
	}
	if !reflect.DeepEqual(tab.lastSelection, want) || !reflect.DeepEqual(a.lastSelection, want) {
		t.Fatalf("snapshots = tab:%v legacy:%v, want %v", tab.lastSelection, a.lastSelection, want)
	}
	if &tab.lastSelection[0] != &keys[0] || &a.lastSelection[0] != &keys[0] {
		t.Fatal("SyncSelection copied the owned slice instead of adopting it")
	}

	// An equal re-sync adopts the fresh slice, releasing the old snapshot.
	again := []string{"/z.txt", "/m.txt", "/a.txt"}
	tab.SyncSelection(again)
	if !reflect.DeepEqual(tab.lastSelection, want) {
		t.Fatalf("snapshot after equal re-sync = %v, want %v", tab.lastSelection, want)
	}
	if &tab.lastSelection[0] != &again[0] || &a.lastSelection[0] != &again[0] {
		t.Fatal("equal re-sync retained the old snapshot instead of adopting the fresh slice")
	}
}

func TestSelectionChangedCopiesCallerSlice(t *testing.T) {
	a := &App{}
	tab := newBrowserTab(a)
	a.legacyTab = tab
	caller := []string{"/z.txt", "/a.txt"}
	original := append([]string(nil), caller...)

	a.SelectionChanged(caller)
	if !reflect.DeepEqual(caller, original) {
		t.Fatalf("SelectionChanged modified the caller's slice: %v, want %v", caller, original)
	}
	want := []string{"/a.txt", "/z.txt"}
	if !reflect.DeepEqual(tab.lastSelection, want) || !reflect.DeepEqual(a.lastSelection, want) {
		t.Fatalf("snapshots = tab:%v legacy:%v, want %v", tab.lastSelection, a.lastSelection, want)
	}
}

func TestTabEntriesShareReadOnlyListingWhenNothingFiltered(t *testing.T) {
	home := "/home/alice"
	mod := time.Date(2026, 9, 10, 12, 0, 0, 0, time.UTC)
	aPath := home + "/a.txt"
	bPath := home + "/b.md"
	docs := home + "/docs"
	fsys := newFakeFS(home)
	fsys.setFile(aPath, []byte("alpha"))
	fsys.setFile(bPath, []byte("# beta"))
	fsys.setDir(home,
		fileEntry(bPath, []byte("# beta"), mod),
		dirEntry(docs, mod),
		fileEntry(aPath, []byte("alpha"), mod),
	)
	env := newTestEnv(t, fsys)
	a := env.app
	env.connectOK()
	tab := a.primaryTab()

	entries := tab.Entries.Peek()
	if len(entries) == 0 || &entries[0] != &tab.allEntries[0] {
		t.Fatal("unfiltered directory did not share Entries with allEntries")
	}
	before := append([]remote.Entry(nil), entries...)
	sorted := SortEntries(entries, ui.SortOrder{Column: "type", Descending: true})
	if len(sorted) == 0 {
		t.Fatal("SortEntries returned no entries")
	}
	sorted[0].Name = "changed sorted copy"
	if !reflect.DeepEqual(tab.Entries.Peek(), before) || !reflect.DeepEqual(tab.allEntries, before) {
		t.Fatal("mutating the sorted copy changed the shared read-only listing")
	}

	a.SetShowHidden(true)
	shown := tab.Entries.Peek()
	if len(shown) != len(before) || &shown[0] != &tab.allEntries[0] {
		t.Fatal("showing hidden entries copied an unfiltered listing")
	}
	if got := entryPaths(tab.Entries.Peek()); !reflect.DeepEqual(got, entryPaths(before)) {
		t.Fatalf("tab entries after showing hidden = %v, want %v", got, entryPaths(before))
	}
}

func TestClosedTabNavigationMethodsAreNoOps(t *testing.T) {
	f := newBrowserFixture(t)
	f.env.connectOK()
	a := f.a
	main := a.BrowserWindows()[0]
	tab := main.ActiveTabPeek()
	tab.NavigateTo(f.docs)
	f.env.waitTabReady("closed-tab history docs", tab, f.docs)
	tab.NavigateTo(f.sub)
	f.env.waitTabReady("closed-tab history sub", tab, f.sub)
	tab.Back()
	f.env.waitTabReady("closed-tab history back to docs", tab, f.docs)
	if len(tab.back) != 1 || len(tab.forward) != 1 || !tab.CanBack.Peek() || !tab.CanForward.Peek() {
		t.Fatalf("history fixture back=%v forward=%v flags=%v/%v", tab.back, tab.forward, tab.CanBack.Peek(), tab.CanForward.Peek())
	}

	main.CloseTab(0)
	if !tab.closed {
		t.Fatal("CloseTab did not mark tab closed")
	}
	wantPath := tab.CurrentPath.Peek()
	wantEntries := append([]remote.Entry(nil), tab.Entries.Peek()...)
	wantBack := append([]string(nil), tab.back...)
	wantForward := append([]string(nil), tab.forward...)
	wantCanBack, wantCanForward := tab.CanBack.Peek(), tab.CanForward.Peek()
	listCallsBefore := append([]string(nil), f.fsys.listCallSnapshot()...)
	viewersBefore := len(a.Viewers())

	if err := tab.OpenAddress(f.etc); err == nil {
		t.Fatal("closed tab OpenAddress unexpectedly succeeded")
	}
	tab.Back()
	tab.Forward()
	tab.Up()
	tab.Refresh()
	tab.GoHome()
	tab.GoRoot()
	tab.NavigateTo(f.etc)
	tab.OpenAddress(f.etc + "\x00bad")

	if tab.CurrentPath.Peek() != wantPath || tab.NavPhase.Peek() != NavReady || tab.NavError.Peek() != "" {
		t.Fatalf("closed tab navigation changed state: path=%q phase=%v err=%q", tab.CurrentPath.Peek(), tab.NavPhase.Peek(), tab.NavError.Peek())
	}
	if !reflect.DeepEqual(tab.back, wantBack) || !reflect.DeepEqual(tab.forward, wantForward) || tab.CanBack.Peek() != wantCanBack || tab.CanForward.Peek() != wantCanForward {
		t.Fatalf("closed tab navigation changed history: back=%v forward=%v flags=%v/%v", tab.back, tab.forward, tab.CanBack.Peek(), tab.CanForward.Peek())
	}
	if !reflect.DeepEqual(tab.Entries.Peek(), wantEntries) {
		t.Fatalf("closed tab navigation changed entries: %v", entryNames(tab.Entries.Peek()))
	}
	if got := f.fsys.listCallSnapshot(); !reflect.DeepEqual(got, listCallsBefore) {
		t.Fatalf("closed tab navigation triggered List: %v -> %v", listCallsBefore, got)
	}
	if len(a.Viewers()) != viewersBefore || a.Download.Peek() != nil {
		t.Fatalf("closed tab navigation opened work: viewers=%d download=%#v", len(a.Viewers()), a.Download.Peek())
	}
}

func TestNavigationRejectsNULPaths(t *testing.T) {
	f := newBrowserFixture(t)
	f.env.connectOK()
	a := f.a
	tab := a.primaryTab()
	wantPath := tab.CurrentPath.Peek()
	wantEntries := append([]remote.Entry(nil), tab.Entries.Peek()...)
	wantBack := append([]string(nil), tab.back...)
	wantForward := append([]string(nil), tab.forward...)
	listCallsBefore := append([]string(nil), f.fsys.listCallSnapshot()...)
	const bad = "/home/alice/\x00bad"

	if err := a.OpenAddress(bad); err == nil {
		t.Fatal("App.OpenAddress with NUL unexpectedly succeeded")
	}
	if err := tab.OpenAddress(bad); err == nil {
		t.Fatal("BrowserTab.OpenAddress with NUL unexpectedly succeeded")
	}
	tab.NavigateTo(bad)
	tab.NavigateTo(bad + "/..")

	if tab.CurrentPath.Peek() != wantPath || tab.NavPhase.Peek() != NavReady || tab.NavError.Peek() != "" {
		t.Fatalf("NUL navigation changed state: path=%q phase=%v err=%q", tab.CurrentPath.Peek(), tab.NavPhase.Peek(), tab.NavError.Peek())
	}
	if !reflect.DeepEqual(tab.Entries.Peek(), wantEntries) || !reflect.DeepEqual(tab.back, wantBack) || !reflect.DeepEqual(tab.forward, wantForward) {
		t.Fatalf("NUL navigation changed listing/history: entries=%v back=%v forward=%v", entryNames(tab.Entries.Peek()), tab.back, tab.forward)
	}
	if got := f.fsys.listCallSnapshot(); !reflect.DeepEqual(got, listCallsBefore) {
		t.Fatalf("NUL navigation triggered List: %v -> %v", listCallsBefore, got)
	}
}

func TestOpenAddressTildeAndFileRedirect(t *testing.T) {
	f := newBrowserFixture(t)
	mod := time.Date(2026, 9, 2, 12, 0, 0, 0, time.UTC)
	f.fsys.setDir("/home/alice/logs", fileEntry("/home/alice/logs/app.log", []byte("hi"), mod))
	f.fsys.setFile("/home/alice/logs/app.log", []byte("hi"))
	f.env.connectOK()
	tab := f.a.primaryTab()

	if err := tab.OpenAddress("~/logs"); err != nil {
		t.Fatalf("OpenAddress(~/logs): %v", err)
	}
	f.env.pumpUntil("~/logs loaded", func() bool {
		return tab.CurrentPath.Peek() == "/home/alice/logs" && tab.NavPhase.Peek() == NavReady
	})

	// Navigating to an ordinary file path redirects to its parent and selects it.
	if err := tab.OpenAddress("/home/alice/logs/app.log"); err != nil {
		t.Fatalf("OpenAddress(file): %v", err)
	}
	f.env.pumpUntil("redirected to parent and selected file", func() bool {
		return tab.CurrentPath.Peek() == "/home/alice/logs" && tab.NavPhase.Peek() == NavReady &&
			tab.Selected.PeekLen() == 1 && tab.Selected.PeekKeys()[0] == "/home/alice/logs/app.log"
	})
	// Redirecting from a directory to a file inside that same directory must
	// not leave a duplicate parent entry on top of the Back stack.
	if len(tab.back) != 1 || tab.back[0] != "/home/alice" {
		t.Fatalf("back stack after same-parent file redirect = %v, want [/home/alice]", tab.back)
	}
	if !tab.CanBack.Peek() {
		t.Fatal("expected CanBack to remain true for /home/alice")
	}
}

func TestInterruptedFileRedirectDoesNotLeakSelectionTarget(t *testing.T) {
	f := newBrowserFixture(t)
	mod := time.Date(2026, 9, 2, 12, 0, 0, 0, time.UTC)
	logs := "/home/alice/logs"
	appLog := logs + "/app.log"
	f.fsys.setDir(logs, fileEntry(appLog, []byte("hi"), mod))
	f.fsys.setFile(appLog, []byte("hi"))
	f.env.connectOK()
	tab := f.a.primaryTab()

	logsEntered := make(chan struct{})
	logsRelease := make(chan struct{})
	var enterOnce, releaseOnce sync.Once
	defer closeChannelOnce(logsRelease, &releaseOnce)
	f.fsys.setListHook(func(ctx context.Context, dir string) ([]remote.Entry, error) {
		if dir == appLog {
			return nil, remote.Wrap(remote.KindOther, "list", fs.ErrInvalid)
		}
		if dir == logs {
			closeChannelOnce(logsEntered, &enterOnce)
			select {
			case <-logsRelease:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return []remote.Entry{fileEntry(appLog, []byte("hi"), mod)}, nil
		}
		if dir == f.etc {
			return []remote.Entry{fileEntry(f.etc+"/hosts", []byte("127.0.0.1 localhost"), mod)}, nil
		}
		return nil, remote.Wrap(remote.KindNotExist, "list", fs.ErrNotExist)
	})

	if err := tab.OpenAddress(appLog); err != nil {
		t.Fatalf("OpenAddress(appLog): %v", err)
	}
	f.env.pumpUntil("redirect parent load entered", func() bool {
		select {
		case <-logsEntered:
			return true
		default:
			return false
		}
	})

	// Interrupt the redirect load by navigating elsewhere before it finishes.
	tab.NavigateTo(f.etc)
	f.env.waitTabReady("etc loaded", tab, f.etc)
	closeChannelOnce(logsRelease, &releaseOnce)
	if tab.Selected.PeekLen() != 0 {
		t.Fatalf("interrupted redirect leaked selection into /etc: %v", tab.Selected.PeekKeys())
	}

	// Navigating to logs afterward must not inherit the old app.log selection.
	tab.NavigateTo(logs)
	f.env.waitTabReady("logs loaded normally", tab, logs)
	if tab.Selected.PeekLen() != 0 {
		t.Fatalf("subsequent load of logs inherited stale selectAfterLoad: %v", tab.Selected.PeekKeys())
	}
}
