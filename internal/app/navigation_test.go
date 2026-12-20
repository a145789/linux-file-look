package app

import (
	"context"
	"io/fs"
	"reflect"
	"sync"
	"testing"
	"time"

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
		return a.CurrentPath.Peek() == "/" && a.NavPhase.Peek() == NavReady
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

	for _, raw := range []string{"relative/path", ".", "~", "~/logs", "   ", "\t"} {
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
	if a.Selected.PeekLen() != 0 || a.Preview.Peek().Phase != PreviewIdle {
		t.Fatal("failed target left selection/preview populated")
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
	if a.NavError.Peek() != "" || a.Banner.Peek() != nil || a.Preview.Peek().Phase != PreviewIdle {
		t.Fatalf("late result polluted state: navError=%q banner=%#v preview=%v", a.NavError.Peek(), a.Banner.Peek(), a.Preview.Peek().Phase)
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

func TestRefreshKeepsSelectionIntersectionAndReschedulesPreview(t *testing.T) {
	t.Run("single ordinary file kept reloads its content after debounce", func(t *testing.T) {
		c := newRefreshCase(t)
		entry, ok := findEntry(c.a.Entries.Peek(), c.aPath)
		if !ok {
			t.Fatal("fixture missing a.txt entry")
		}
		c.a.ActivateEntry(entry)
		m := c.env.waitPreview("initial a preview", PreviewReady)
		if m.Text != "alpha" || m.Name != "a.txt" {
			t.Fatalf("initial preview = %+v", m)
		}
		updated := []byte("alpha refreshed")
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
		if c.a.Preview.Peek().Phase != PreviewIdle {
			t.Fatalf("Refresh did not clear preview at start: %v", c.a.Preview.Peek().Phase)
		}
		c.waitReady("refresh ready")
		if got := c.a.SelectedPaths(); !reflect.DeepEqual(got, []string{c.aPath}) {
			t.Fatalf("selection after refresh = %v, want [%s]", got, c.aPath)
		}
		if !reflect.DeepEqual(c.a.lastSelection, []string{c.aPath}) {
			t.Fatalf("lastSelection after refresh = %v", c.a.lastSelection)
		}
		if c.a.Preview.Peek().Phase != PreviewIdle {
			t.Fatalf("preview started before debounce elapsed: %v", c.a.Preview.Peek().Phase)
		}
		if got := c.schedActiveTimers(); got != 1 {
			t.Fatalf("active debounce timers after refresh = %d, want 1", got)
		}
		c.env.sched.advance(149 * time.Millisecond)
		if c.a.Preview.Peek().Phase != PreviewIdle || c.fsys.openCount(c.aPath) != opensBefore {
			t.Fatalf("preview started 1ms early: phase=%v opens=%d", c.a.Preview.Peek().Phase, c.fsys.openCount(c.aPath))
		}
		c.env.sched.advance(1 * time.Millisecond)
		if c.a.Preview.Peek().Phase != PreviewLoading {
			t.Fatalf("preview phase right after debounce = %v, want loading", c.a.Preview.Peek().Phase)
		}
		m = c.env.waitPreview("refreshed preview", PreviewReady)
		if m.Name != "a.txt" || m.Text != "alpha refreshed" || m.Truncated || m.Empty || !m.CanDownload {
			t.Fatalf("refreshed preview = %+v, want updated text", m)
		}
		if got := c.fsys.openCount(c.aPath); got != opensBefore+1 {
			t.Fatalf("open count after refreshed preview = %d, want %d", got, opensBefore+1)
		}
		if c.a.CanBack.Peek() != backBefore || c.a.CanForward.Peek() != forwardBefore {
			t.Fatalf("Refresh changed history: back=%v forward=%v, want unchanged %v/%v", c.a.CanBack.Peek(), c.a.CanForward.Peek(), backBefore, forwardBefore)
		}
	})

	t.Run("multiple selected files survive but preview is cleared", func(t *testing.T) {
		c := newRefreshCase(t)
		entry, _ := findEntry(c.a.Entries.Peek(), c.aPath)
		c.a.ActivateEntry(entry)
		c.env.waitPreview("initial preview", PreviewReady)
		c.a.Selected.Replace(c.aPath, c.bPath)
		c.a.SelectionChanged([]string{c.bPath, c.aPath})
		if c.a.Preview.Peek().Phase != PreviewIdle {
			t.Fatalf("multi-selection did not clear preview: %v", c.a.Preview.Peek().Phase)
		}
		opensA, opensB := c.fsys.openCount(c.aPath), c.fsys.openCount(c.bPath)

		c.a.Refresh()
		c.waitReady("refresh ready with multiple selected")
		if got, want := c.a.SelectedPaths(), []string{c.aPath, c.bPath}; !reflect.DeepEqual(got, want) {
			t.Fatalf("selection after refresh = %v, want %v", got, want)
		}
		if !reflect.DeepEqual(c.a.lastSelection, []string{c.aPath, c.bPath}) {
			t.Fatalf("lastSelection = %v", c.a.lastSelection)
		}
		if c.a.Preview.Peek().Phase != PreviewIdle || c.schedActiveTimers() != 0 {
			t.Fatalf("multi-selection refresh scheduled preview: phase=%v timers=%d", c.a.Preview.Peek().Phase, c.schedActiveTimers())
		}
		c.env.sched.advance(200 * time.Millisecond)
		if c.a.Preview.Peek().Phase != PreviewIdle || c.fsys.openCount(c.aPath) != opensA || c.fsys.openCount(c.bPath) != opensB {
			t.Fatal("multi-selection refresh preview fired unexpectedly")
		}
	})

	t.Run("single selected directory survives without preview", func(t *testing.T) {
		c := newRefreshCase(t)
		c.a.Selected.Replace(c.docs)
		c.a.SelectionChanged([]string{c.docs})
		c.a.Refresh()
		c.waitReady("refresh ready with directory selected")
		if got := c.a.SelectedPaths(); !reflect.DeepEqual(got, []string{c.docs}) {
			t.Fatalf("directory selection after refresh = %v", got)
		}
		if c.a.Preview.Peek().Phase != PreviewIdle || c.schedActiveTimers() != 0 {
			t.Fatalf("directory refresh scheduled preview: phase=%v timers=%d", c.a.Preview.Peek().Phase, c.schedActiveTimers())
		}
		c.env.sched.advance(200 * time.Millisecond)
		if c.a.Preview.Peek().Phase != PreviewIdle || len(c.fsys.openCallSnapshot()) != 0 {
			t.Fatalf("directory refresh opened a preview: %v", c.fsys.openCallSnapshot())
		}
	})

	t.Run("vanished selection is pruned and preview stays cleared", func(t *testing.T) {
		c := newRefreshCase(t)
		entry, _ := findEntry(c.a.Entries.Peek(), c.aPath)
		c.a.ActivateEntry(entry)
		c.env.waitPreview("initial preview", PreviewReady)
		opensBefore := c.fsys.openCount(c.aPath)
		c.fsys.setDir(c.home,
			fileEntry(c.bPath, []byte("beta"), c.mod),
			dirEntry(c.docs, c.mod),
		)
		c.a.Refresh()
		c.waitReady("refresh ready after selected file vanished")
		if got := c.a.SelectedPaths(); len(got) != 0 {
			t.Fatalf("vanished selection was retained: %v", got)
		}
		if len(c.a.lastSelection) != 0 {
			t.Fatalf("lastSelection = %v after vanished selection, want empty", c.a.lastSelection)
		}
		if c.a.Preview.Peek().Phase != PreviewIdle || c.schedActiveTimers() != 0 {
			t.Fatalf("vanished selection scheduled preview: phase=%v timers=%d", c.a.Preview.Peek().Phase, c.schedActiveTimers())
		}
		c.env.sched.advance(200 * time.Millisecond)
		if c.a.Preview.Peek().Phase != PreviewIdle || c.fsys.openCount(c.aPath) != opensBefore {
			t.Fatal("vanished selection reopened preview")
		}
	})

	t.Run("one of two selected files remaining is previewed", func(t *testing.T) {
		c := newRefreshCase(t)
		c.a.Selected.Replace(c.aPath, c.bPath)
		c.a.SelectionChanged([]string{c.aPath, c.bPath})
		if c.a.Preview.Peek().Phase != PreviewIdle {
			t.Fatal("multi selection unexpectedly previewed")
		}
		c.fsys.setDir(c.home,
			fileEntry(c.bPath, []byte("beta"), c.mod),
			dirEntry(c.docs, c.mod),
		)
		c.a.Refresh()
		c.waitReady("refresh ready with one of two selected remaining")
		if got := c.a.SelectedPaths(); !reflect.DeepEqual(got, []string{c.bPath}) {
			t.Fatalf("selection after intersection = %v, want only b.txt", got)
		}
		if !reflect.DeepEqual(c.a.lastSelection, []string{c.bPath}) {
			t.Fatalf("lastSelection = %v, want only b.txt", c.a.lastSelection)
		}
		if c.a.Preview.Peek().Phase != PreviewIdle || c.schedActiveTimers() != 1 {
			t.Fatalf("single remaining file was not scheduled: phase=%v timers=%d", c.a.Preview.Peek().Phase, c.schedActiveTimers())
		}
		c.env.sched.advance(150 * time.Millisecond)
		m := c.env.waitPreview("preview of remaining file", PreviewReady)
		if m.Name != "b.txt" || m.Text != "beta" || c.fsys.openCount(c.bPath) != 1 {
			t.Fatalf("remaining file preview = %+v, opens=%d", m, c.fsys.openCount(c.bPath))
		}
		if c.fsys.openCount(c.aPath) != 0 {
			t.Fatal("vanished file was opened")
		}
	})
}

func (c *refreshCase) schedActiveTimers() int {
	return c.env.sched.activeTimers()
}

func TestSetShowHiddenPersistsFiltersAndRevokesHiddenPreview(t *testing.T) {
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

	clipEntry, ok := findEntry(a.Entries.Peek(), hiddenClip)
	if !ok {
		t.Fatalf("hidden video missing after enabling hidden files: %v", entryNames(a.Entries.Peek()))
	}
	a.ActivateEntry(clipEntry)
	m := a.Preview.Peek()
	if m == nil || m.Phase != PreviewReady || m.Kind != PreviewVideo || m.Token == "" {
		t.Fatalf("hidden video preview = %#v, want ready video token", m)
	}
	oldURL := m.VideoURL
	if status, body := httpGetOK(t, oldURL); status != 200 || !reflect.DeepEqual(body, hiddenClipData) {
		t.Fatalf("active hidden video GET = (%d,%q), want 200 with data", status, body)
	}

	a.SetShowHidden(false)
	if a.ShowHidden.Peek() {
		t.Fatal("ShowHidden signal not cleared")
	}
	if got, want := entryNames(a.Entries.Peek()), []string{"visible.txt"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("entries after hiding again = %v, want %v", got, want)
	}
	if got := a.SelectedPaths(); len(got) != 0 {
		t.Fatalf("hidden selection was not removed: %v", got)
	}
	if len(a.lastSelection) != 0 {
		t.Fatalf("lastSelection = %v, want empty after hidden removal", a.lastSelection)
	}
	if p := a.Preview.Peek(); p == nil || p.Phase != PreviewIdle {
		t.Fatalf("hidden file preview was not cleared: %#v", p)
	}
	if a.previewToken != "" {
		t.Fatalf("previewToken = %q after hiding, want empty", a.previewToken)
	}
	if status, _ := httpGetOK(t, oldURL); status != 404 {
		t.Fatalf("revoked hidden video URL status = %d, want 404", status)
	}
	if env.savedConfig().ShowHidden {
		t.Fatal("show_hidden=false was not persisted")
	}

	// A mixed selection loses only the hidden member; the remaining visible
	// ordinary file gets a fresh debounced preview.
	a.SetShowHidden(true)
	if len(a.Entries.Peek()) != 4 {
		t.Fatalf("entries after re-showing hidden = %d, want 4", len(a.Entries.Peek()))
	}
	a.Selected.Replace(hiddenText, visible)
	a.SelectionChanged([]string{visible, hiddenText})
	if a.Preview.Peek().Phase != PreviewIdle {
		t.Fatal("multi selection with hidden file unexpectedly previewed")
	}
	a.SetShowHidden(false)
	if got := a.SelectedPaths(); !reflect.DeepEqual(got, []string{visible}) {
		t.Fatalf("selection after hiding mixed set = %v, want [%s]", got, visible)
	}
	if !reflect.DeepEqual(a.lastSelection, []string{visible}) {
		t.Fatalf("lastSelection after hiding mixed set = %v", a.lastSelection)
	}
	if a.Preview.Peek().Phase != PreviewIdle || env.sched.activeTimers() != 1 {
		t.Fatalf("remaining visible file not scheduled after hide: phase=%v timers=%d", a.Preview.Peek().Phase, env.sched.activeTimers())
	}
	env.sched.advance(149 * time.Millisecond)
	if a.Preview.Peek().Phase != PreviewIdle {
		t.Fatal("visible preview fired before debounce elapsed")
	}
	env.sched.advance(1 * time.Millisecond)
	m = env.waitPreview("visible preview after hiding hidden peer", PreviewReady)
	if m.Name != "visible.txt" || m.Kind != PreviewText || m.Text != "visible text" || !m.CanDownload {
		t.Fatalf("visible preview = %+v", m)
	}
	if fsys.openCount(hiddenText) != 0 || fsys.openCount(hiddenClip) != 1 || fsys.openCount(visible) != 1 {
		t.Fatalf("unexpected open counts hiddenText=%d hiddenClip=%d visible=%d", fsys.openCount(hiddenText), fsys.openCount(hiddenClip), fsys.openCount(visible))
	}
	if env.savedConfig().ShowHidden {
		t.Fatal("show_hidden=false was not persisted after mixed selection")
	}
}

func TestPreviewVisibleTogglePersistsRevokesTokenAndReschedules(t *testing.T) {
	home := "/home/alice"
	mod := time.Date(2026, 9, 6, 12, 0, 0, 0, time.UTC)
	clipPath := home + "/clip.mp4"
	notePath := home + "/note.txt"
	clipData := []byte("video-bytes-123")
	noteData := []byte("note body")
	fsys := newFakeFS(home)
	fsys.setFile(clipPath, clipData)
	fsys.setFile(notePath, noteData)
	fsys.setDir(home,
		fileEntry(clipPath, clipData, mod),
		fileEntry(notePath, noteData, mod),
	)
	env := newTestEnv(t, fsys)
	a := env.app
	env.connectOK()
	clipEntry, ok := findEntry(a.Entries.Peek(), clipPath)
	if !ok {
		t.Fatal("clip entry missing")
	}
	a.ActivateEntry(clipEntry)
	m := a.Preview.Peek()
	if m == nil || m.Phase != PreviewReady || m.Kind != PreviewVideo || m.Token == "" {
		t.Fatalf("video preview = %#v, want ready with token", m)
	}
	firstURL, firstToken := m.VideoURL, m.Token
	if status, body := httpGetOK(t, firstURL); status != 200 || !reflect.DeepEqual(body, clipData) {
		t.Fatalf("video GET = (%d,%q), want 200 and clip data", status, body)
	}

	a.TogglePreviewVisible()
	if a.PreviewVisible.Peek() {
		t.Fatal("TogglePreviewVisible did not hide preview")
	}
	if p := a.Preview.Peek(); p == nil || p.Phase != PreviewIdle {
		t.Fatalf("hiding preview left content: %#v", p)
	}
	if a.previewToken != "" {
		t.Fatalf("previewToken = %q after hiding preview", a.previewToken)
	}
	if env.savedConfig().PreviewVisible {
		t.Fatal("preview_visible=false was not persisted")
	}
	if got := a.SelectedPaths(); !reflect.DeepEqual(got, []string{clipPath}) {
		t.Fatalf("hiding preview changed selection: %v", got)
	}
	if status, _ := httpGetOK(t, firstURL); status != 404 {
		t.Fatalf("old token status after hiding preview = %d, want 404", status)
	}

	// Selection changes made while the pane is hidden must not start preview.
	a.SelectionChanged([]string{notePath})
	if env.sched.activeTimers() != 0 {
		t.Fatal("selection while preview hidden scheduled a timer")
	}
	env.sched.advance(200 * time.Millisecond)
	if a.Preview.Peek().Phase != PreviewIdle || fsys.openCount(notePath) != 0 {
		t.Fatalf("hidden pane previewed note: phase=%v opens=%d", a.Preview.Peek().Phase, fsys.openCount(notePath))
	}
	// Restore selection of the video while still hidden, then show the pane.
	a.SelectionChanged([]string{clipPath})
	if env.sched.activeTimers() != 0 || a.Preview.Peek().Phase != PreviewIdle {
		t.Fatal("hidden pane scheduled preview for restored video selection")
	}
	a.SetPreviewVisible(true)
	if !a.PreviewVisible.Peek() {
		t.Fatal("SetPreviewVisible(true) did not update signal")
	}
	if env.savedConfig().PreviewVisible == false {
		t.Fatal("preview_visible=true was not persisted")
	}
	if a.Preview.Peek().Phase != PreviewIdle || env.sched.activeTimers() != 1 {
		t.Fatalf("showing pane did not schedule debounce: phase=%v timers=%d", a.Preview.Peek().Phase, env.sched.activeTimers())
	}
	env.sched.advance(149 * time.Millisecond)
	if a.Preview.Peek().Phase != PreviewIdle {
		t.Fatal("preview started early after showing pane")
	}
	env.sched.advance(1 * time.Millisecond)
	m = env.waitPreview("video preview after showing pane", PreviewReady)
	if m.Kind != PreviewVideo || m.Token == "" || m.Token == firstToken || m.VideoURL == firstURL {
		t.Fatalf("new video preview = %#v, want fresh token", m)
	}
	if status, _ := httpGetOK(t, firstURL); status != 404 {
		t.Fatalf("revoked first token status = %d, want 404", status)
	}
	if status, body := httpGetOK(t, m.VideoURL); status != 200 || !reflect.DeepEqual(body, clipData) {
		t.Fatalf("new video URL GET = (%d,%q), want 200 and clip data", status, body)
	}
}

func TestSelectionChangedDebouncesAndOnlySchedulesOrdinaryFiles(t *testing.T) {
	home := "/home/alice"
	mod := time.Date(2026, 9, 7, 12, 0, 0, 0, time.UTC)
	aPath := home + "/a.txt"
	bPath := home + "/b.txt"
	dirPath := home + "/docs"
	linkPath := home + "/link.txt"
	fifoPath := home + "/fifo"
	aData, bData := []byte("alpha"), []byte("beta")
	linkData := []byte("should not open link")
	fsys := newFakeFS(home)
	fsys.setFile(aPath, aData)
	fsys.setFile(bPath, bData)
	fsys.setFile(linkPath, linkData)
	fsys.setDir(home,
		fileEntry(aPath, aData, mod),
		fileEntry(bPath, bData, mod),
		dirEntry(dirPath, mod),
		symlinkEntry(linkPath, mod),
		remote.Entry{Path: fifoPath, Name: "fifo", Size: 0, ModTime: mod, Mode: fs.ModeNamedPipe | 0o600, Type: "other"},
	)
	env := newTestEnv(t, fsys)
	a := env.app
	env.connectOK()

	a.SelectionChanged([]string{aPath})
	if a.Preview.Peek().Phase != PreviewIdle {
		t.Fatalf("preview started synchronously for selection: %v", a.Preview.Peek().Phase)
	}
	if got := env.sched.activeTimers(); got != 1 {
		t.Fatalf("active timers after selecting a.txt = %d, want 1", got)
	}
	env.sched.advance(149 * time.Millisecond)
	if a.Preview.Peek().Phase != PreviewIdle || fsys.openCount(aPath) != 0 {
		t.Fatalf("preview fired before 150ms: phase=%v opens=%d", a.Preview.Peek().Phase, fsys.openCount(aPath))
	}
	env.sched.advance(1 * time.Millisecond)
	if a.Preview.Peek().Phase != PreviewLoading {
		t.Fatalf("phase immediately after 150ms = %v, want loading", a.Preview.Peek().Phase)
	}
	m := env.waitPreview("a.txt preview", PreviewReady)
	if m.Name != "a.txt" || m.Kind != PreviewText || m.Text != "alpha" || !m.CanDownload {
		t.Fatalf("a.txt preview = %+v", m)
	}
	if got := fsys.openCount(aPath); got != 1 {
		t.Fatalf("a.txt opens = %d, want 1", got)
	}

	// Selecting b starts a new debounce; selecting a again before it elapses
	// cancels b's timer and its old preview request.
	a.SelectionChanged([]string{bPath})
	if a.Preview.Peek().Phase != PreviewIdle || env.sched.activeTimers() != 1 {
		t.Fatalf("selecting b did not clear and schedule: phase=%v timers=%d", a.Preview.Peek().Phase, env.sched.activeTimers())
	}
	env.sched.advance(100 * time.Millisecond)
	if a.Preview.Peek().Phase != PreviewIdle || fsys.openCount(bPath) != 0 {
		t.Fatal("b preview started before its debounce")
	}
	a.SelectionChanged([]string{aPath})
	env.sched.advance(149 * time.Millisecond)
	if a.Preview.Peek().Phase != PreviewIdle || fsys.openCount(aPath) != 1 {
		t.Fatalf("rescheduled a preview fired early: phase=%v opens=%d", a.Preview.Peek().Phase, fsys.openCount(aPath))
	}
	env.sched.advance(1 * time.Millisecond)
	m = env.waitPreview("rescheduled a preview", PreviewReady)
	if m.Name != "a.txt" || m.Text != "alpha" {
		t.Fatalf("rescheduled preview = %+v", m)
	}
	if fsys.openCount(aPath) != 2 || fsys.openCount(bPath) != 0 {
		t.Fatalf("open counts a=%d b=%d, want 2 and 0", fsys.openCount(aPath), fsys.openCount(bPath))
	}

	aNoOpen, bNoOpen := fsys.openCount(aPath), fsys.openCount(bPath)
	nonPreviewSelections := []struct {
		name string
		keys []string
	}{
		{"two files", []string{aPath, bPath}},
		{"directory", []string{dirPath}},
		{"symlink", []string{linkPath}},
		{"special fifo", []string{fifoPath}},
		{"empty selection", nil},
	}
	for _, tc := range nonPreviewSelections {
		t.Run(tc.name, func(t *testing.T) {
			a.SelectionChanged(tc.keys)
			if p := a.Preview.Peek(); p.Phase != PreviewIdle || p.Kind != PreviewNone {
				t.Fatalf("selection %v left preview %#v, want idle", tc.keys, p)
			}
			if got := env.sched.activeTimers(); got != 0 {
				t.Fatalf("selection %v scheduled %d timers", tc.keys, got)
			}
			env.sched.advance(200 * time.Millisecond)
			if a.Preview.Peek().Phase != PreviewIdle {
				t.Fatalf("selection %v started preview after debounce", tc.keys)
			}
			if fsys.openCount(aPath) != aNoOpen || fsys.openCount(bPath) != bNoOpen || fsys.openCount(linkPath) != 0 || fsys.openCount(fifoPath) != 0 {
				t.Fatalf("selection %v opened an unexpected file: opens=%v", tc.keys, fsys.openCallSnapshot())
			}
		})
	}

	// Repeating the already-known selection does not clear or restart a ready
	// preview.
	a.SelectionChanged([]string{aPath})
	env.sched.advance(150 * time.Millisecond)
	env.waitPreview("a preview before duplicate selection", PreviewReady)
	opensBefore := fsys.openCount(aPath)
	a.SelectionChanged([]string{aPath})
	if a.Preview.Peek().Phase != PreviewReady || a.Preview.Peek().Text != "alpha" || env.sched.activeTimers() != 0 || fsys.openCount(aPath) != opensBefore {
		t.Fatalf("duplicate SelectionChanged disturbed ready preview: %#v timers=%d opens=%d", a.Preview.Peek(), env.sched.activeTimers(), fsys.openCount(aPath))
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

	noteEntry, ok := findEntry(a.Entries.Peek(), notePath)
	if !ok {
		t.Fatal("note entry missing")
	}
	a.ActivateEntry(noteEntry)
	if a.Preview.Peek().Phase != PreviewLoading {
		t.Fatalf("ordinary file activation preview phase = %v, want immediate loading (no debounce)", a.Preview.Peek().Phase)
	}
	m := env.waitPreview("activated regular file", PreviewReady)
	if m.Name != "note.txt" || m.Kind != PreviewText || m.Text != "hello note" || !m.CanDownload {
		t.Fatalf("activated file preview = %+v", m)
	}
	if got := a.SelectedPaths(); !reflect.DeepEqual(got, []string{notePath}) {
		t.Fatalf("activated file selection = %v, want [%s]", got, notePath)
	}
	if env.sched.activeTimers() != 0 {
		t.Fatal("ordinary file activation used a debounce timer instead of immediate preview")
	}

	docsEntry, ok := findEntry(a.Entries.Peek(), docs)
	if !ok || !docsEntry.IsDir {
		t.Fatalf("docs entry missing or not directory: %+v", docsEntry)
	}
	a.ActivateEntry(docsEntry)
	if p := a.Preview.Peek(); p == nil || p.Phase != PreviewIdle {
		t.Fatalf("switching directory did not immediately clear preview: %#v", p)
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
	if a.Entries.Peek()[0].Name != "inner.txt" || a.Preview.Peek().Phase != PreviewIdle {
		t.Fatalf("docs listing/preview state = entries:%v preview:%v", entryNames(a.Entries.Peek()), a.Preview.Peek().Phase)
	}
	if !a.CanBack.Peek() {
		t.Fatal("directory activation did not add previous directory to history")
	}

	a.Back()
	env.pumpUntil("back home", func() bool {
		return a.CurrentPath.Peek() == home && a.NavPhase.Peek() == NavReady && len(a.Entries.Peek()) == 3
	})
	if a.Preview.Peek().Phase != PreviewIdle {
		t.Fatal("Back unexpectedly showed a preview")
	}

	fifoEntry, ok := findEntry(a.Entries.Peek(), fifoPath)
	if !ok {
		t.Fatal("fifo entry missing")
	}
	opensBefore := len(fsys.openCallSnapshot())
	a.ActivateEntry(fifoEntry)
	b := a.Banner.Peek()
	if b == nil || b.Kind != BannerError || !containsAll(b.Message, "fifo", "不是普通文件") || b.Action != ActionNone {
		t.Fatalf("special-file banner = %#v", b)
	}
	if a.Selected.PeekLen() != 0 || a.Preview.Peek().Phase != PreviewIdle {
		t.Fatalf("special-file activation changed selection/preview: selected=%d preview=%v", a.Selected.PeekLen(), a.Preview.Peek().Phase)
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
	if fsys.statCount(linkDir) != 1 || a.Entries.Peek()[0].Name != "inside.txt" || a.Preview.Peek().Phase != PreviewIdle {
		t.Fatalf("symlink dir state stat=%d entries=%v preview=%v", fsys.statCount(linkDir), entryNames(a.Entries.Peek()), a.Preview.Peek().Phase)
	}
	if a.Selected.PeekLen() != 0 {
		t.Fatalf("symlink dir activation left selection: %d", a.Selected.PeekLen())
	}
	a.Back()
	env.pumpUntil("back home after symlink dir", func() bool {
		return a.CurrentPath.Peek() == home && a.NavPhase.Peek() == NavReady && len(a.Entries.Peek()) == 6
	})

	// Symlink to a regular file: preview the target bytes under the link name
	// and path; it remains a symlink and is therefore not downloadable.
	a.ActivateEntry(entryOf(linkFile))
	m := env.waitPreview("symlink file preview", PreviewReady)
	if fsys.statCount(linkFile) != 1 {
		t.Fatalf("Stat(linkFile) count=%d, want 1", fsys.statCount(linkFile))
	}
	if m.Name != "link-note.txt" || m.Kind != PreviewText || m.Text != "linked note body" || m.CanDownload {
		t.Fatalf("symlink file preview = %+v", m)
	}
	if got := a.SelectedPaths(); !reflect.DeepEqual(got, []string{linkFile}) {
		t.Fatalf("symlink file selection = %v, want [%s]", got, linkFile)
	}
	if a.CanDownload() {
		t.Fatal("CanDownload true for selected symlink")
	}
	if fsys.openCount(linkFile) != 1 || fsys.openCount(realFile) != 0 {
		t.Fatalf("symlink preview opened link=%d target=%d, want 1 and 0", fsys.openCount(linkFile), fsys.openCount(realFile))
	}

	// Clear the active preview so error assertions start from idle.
	a.Selected.Clear()
	a.SelectionChanged(nil)
	if a.Preview.Peek().Phase != PreviewIdle {
		t.Fatal("clearing selection did not clear preview before symlink errors")
	}

	a.ActivateEntry(entryOf(broken))
	env.pumpUntil("broken symlink banner", func() bool { return a.Banner.Peek() != nil })
	b := a.Banner.Peek()
	if b.Kind != BannerError || !containsAll(b.Message, "broken", "路径不存在") {
		t.Fatalf("broken symlink banner = %#v", b)
	}
	if a.Phase.Peek() != PhaseConnected || a.NavPhase.Peek() != NavReady || a.Preview.Peek().Phase != PreviewIdle {
		t.Fatalf("broken symlink damaged state: phase=%v nav=%v preview=%v", a.Phase.Peek(), a.NavPhase.Peek(), a.Preview.Peek().Phase)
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
	if a.Phase.Peek() != PhaseConnected || a.NavPhase.Peek() != NavReady {
		t.Fatalf("permission error damaged state: phase=%v nav=%v", a.Phase.Peek(), a.NavPhase.Peek())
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
	a.DismissBanner()

	// The controller remains usable after all error cases.
	a.ActivateEntry(entryOf(linkFile))
	m = env.waitPreview("symlink preview after errors", PreviewReady)
	if m.Text != "linked note body" || a.CanDownload() || fsys.statCount(linkFile) != 2 {
		t.Fatalf("recovered symlink preview = %+v stat=%d", m, fsys.statCount(linkFile))
	}
}
