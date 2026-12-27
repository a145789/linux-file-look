package app

import (
	"context"
	"fmt"
	"io/fs"
	"reflect"
	"sync"
	"testing"
	"time"

	"linux-file-look/internal/remote"
)

func makeTestEntries(dir string, count int, mod time.Time) []remote.Entry {
	entries := make([]remote.Entry, count)
	for i := range entries {
		name := fmt.Sprintf("f_%05d.txt", i)
		p := dir + "/" + name
		if dir == "/" {
			p = "/" + name
		}
		entries[i] = remote.Entry{
			Path:    p,
			Name:    name,
			Size:    int64(i + 1),
			ModTime: mod,
			Mode:    0o644,
			Type:    "file",
		}
	}
	return entries
}

func TestWindowDirCacheLimitsAndSubtree(t *testing.T) {
	mod := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)

	t.Run("dir count LRU limit", func(t *testing.T) {
		c := newWindowDirCache()
		for i := 0; i < dirCacheMaxDirs; i++ {
			dir := fmt.Sprintf("/d%d", i)
			c.Put(dir, makeTestEntries(dir, 1, mod))
		}
		if c.Len() != dirCacheMaxDirs {
			t.Fatalf("Len=%d, want %d", c.Len(), dirCacheMaxDirs)
		}
		// Touch /d0 so /d1 becomes the LRU victim.
		if _, ok := c.Get("/d0"); !ok {
			t.Fatal("expected /d0 hit")
		}
		c.Put("/new", makeTestEntries("/new", 1, mod))
		if c.Len() != dirCacheMaxDirs {
			t.Fatalf("Len after insert=%d, want %d", c.Len(), dirCacheMaxDirs)
		}
		if _, ok := c.Get("/d0"); !ok {
			t.Fatal("touched /d0 should remain cached")
		}
		if _, ok := c.Get("/d1"); ok {
			t.Fatal("LRU /d1 should have been evicted")
		}
	})

	t.Run("total entry budget", func(t *testing.T) {
		c := newWindowDirCache()
		// 20_000 + 10_000 > 25_000, so inserting /b must evict /a.
		c.Put("/a", makeTestEntries("/a", 15_000, mod))
		evicted := c.Put("/b", makeTestEntries("/b", 15_000, mod))
		if evicted != 15_000 {
			t.Fatalf("evicted=%d, want 15000", evicted)
		}
		if c.Len() != 1 || c.TotalEntries() != 15_000 {
			t.Fatalf("after budget eviction len=%d total=%d", c.Len(), c.TotalEntries())
		}
		if _, ok := c.Get("/a"); ok {
			t.Fatal("/a should be evicted to respect total entry budget")
		}
		if _, ok := c.Get("/b"); !ok {
			t.Fatal("/b should stay cached")
		}
	})

	t.Run("single dir cap skips caching and removes stale entry", func(t *testing.T) {
		c := newWindowDirCache()
		c.Put("/small", makeTestEntries("/small", 5, mod))
		c.Put("/huge", makeTestEntries("/huge", 10, mod))
		evicted := c.Put("/huge", makeTestEntries("/huge", dirCacheMaxSingleDirEntries+1, mod))
		if evicted != 10 {
			t.Fatalf("expected stale /huge (10 entries) removed, got evicted=%d", evicted)
		}
		if _, ok := c.Get("/huge"); ok {
			t.Fatal("/huge over single-dir cap must not be cached")
		}
		if _, ok := c.Get("/small"); !ok {
			t.Fatal("oversized /huge must not evict /small")
		}
	})

	t.Run("DeleteSubtree respects path boundaries", func(t *testing.T) {
		c := newWindowDirCache()
		for _, p := range []string{"/a", "/a/sub", "/a/sub/deep", "/ab", "/abc/x"} {
			c.Put(p, makeTestEntries(p, 2, mod))
		}
		if evicted := c.DeleteSubtree("/a"); evicted != 6 {
			t.Fatalf("DeleteSubtree(/a) evicted=%d, want 6", evicted)
		}
		for _, gone := range []string{"/a", "/a/sub", "/a/sub/deep"} {
			if _, ok := c.Get(gone); ok {
				t.Errorf("%q should be deleted", gone)
			}
		}
		for _, kept := range []string{"/ab", "/abc/x"} {
			if _, ok := c.Get(kept); !ok {
				t.Errorf("%q should not be deleted by DeleteSubtree(/a)", kept)
			}
		}
	})

	t.Run("entriesEqual compares ModTime.Equal", func(t *testing.T) {
		loc1 := time.FixedZone("Z1", 0)
		loc2 := time.FixedZone("Z2", 3600)
		t1 := time.Date(2026, 12, 20, 12, 0, 0, 0, loc1)
		t2 := t1.In(loc2)
		a := makeTestEntries("/d", 1, t1)
		b := makeTestEntries("/d", 1, t2)
		if !entriesEqual(a, b) {
			t.Fatal("entries with equal instant in different locations should match")
		}
		b[0].Size++
		if entriesEqual(a, b) {
			t.Fatal("entries with different Size should not match")
		}
	})
}

func TestScrollMemoryLRUAndPerView(t *testing.T) {
	m := newScrollMemory()
	for i := 0; i < scrollMemoryMaxEntries; i++ {
		m.Set(fmt.Sprintf("/p%d", i), ViewList, float32(i+10))
	}
	if y, ok := m.Get("/p0", ViewList); !ok || y != 10 {
		t.Fatalf("expected /p0 list offset 10, got %v %v", y, ok)
	}
	m.Set("/p0", ViewLargeIcons, 250)
	if _, ok := m.Get("/p1", ViewList); ok {
		t.Fatal("expected /p1 evicted after 65th entry")
	}
	if y, ok := m.Get("/p0", ViewList); !ok || y != 10 {
		t.Fatalf("list offset should be independent of grid offset: %v %v", y, ok)
	}
	if y, ok := m.Get("/p0", ViewLargeIcons); !ok || y != 250 {
		t.Fatalf("grid offset mismatch: %v %v", y, ok)
	}
	// Explicit 0 overwrites prior non-zero offset.
	m.Set("/p0", ViewList, 0)
	if y, ok := m.Get("/p0", ViewList); !ok || y != 0 {
		t.Fatalf("expected explicit 0 stored, got %v %v", y, ok)
	}
	cp := m.Clone()
	cp.Set("/p0", ViewLargeIcons, 999)
	if y, _ := m.Get("/p0", ViewLargeIcons); y != 250 {
		t.Fatalf("mutating clone disturbed original: %v", y)
	}
}

func TestDirCacheIsolationSeedingAndClose(t *testing.T) {
	f := newBrowserFixture(t)
	f.env.connectOK()
	a := f.a
	w0 := a.BrowserWindows()[0]
	t0 := w0.ActiveTabPeek()

	if _, ok := w0.dirCache.Get(f.home); !ok {
		t.Fatal("w0 cache should hold initial home directory")
	}
	// Second tab in same window reuses cached listing immediately.
	t1 := w0.AddTab()
	if t1.NavPhase.Peek() != NavReady || len(t1.Entries.Peek()) != 5 {
		t.Fatalf("same-window new tab should hit cache: nav=%v entries=%d", t1.NavPhase.Peek(), len(t1.Entries.Peek()))
	}
	f.env.waitTabReady("t1 home revalidated", t1, f.home)

	// New peer window starts with its own isolated cache seeded only with its directory.
	w1 := a.OpenDirectoryInNewWindow(f.docs)
	if w1 == nil {
		t.Fatal("OpenDirectoryInNewWindow returned nil")
	}
	if _, ok := w1.dirCache.Get(f.home); ok {
		t.Fatal("peer window must not inherit w0 cache")
	}
	f.env.waitTabReady("w1 docs ready", w1.ActiveTabPeek(), f.docs)
	if _, ok := w1.dirCache.Get(f.docs); !ok {
		t.Fatal("w1 cache should hold docs")
	}
	if _, ok := w0.dirCache.Get(f.docs); ok {
		t.Fatal("w0 cache must not contain w1's docs")
	}

	// DuplicateTabInNewWindow seeds destination window cache with ready snapshot.
	w2 := a.DuplicateTabInNewWindow(t0)
	if w2 == nil {
		t.Fatal("DuplicateTabInNewWindow returned nil")
	}
	if _, ok := w2.dirCache.Get(f.home); !ok {
		t.Fatal("DuplicateTabInNewWindow should seed nw cache with home")
	}

	// DetachTab seeds destination window cache with ready snapshot.
	t1.NavigateTo(f.etc)
	f.env.waitTabReady("t1 etc ready", t1, f.etc)
	w3 := w0.DetachTab(t1)
	if w3 == nil {
		t.Fatal("DetachTab returned nil")
	}
	if _, ok := w3.dirCache.Get(f.etc); !ok {
		t.Fatal("DetachTab should seed nw cache with etc")
	}

	// Closing a window clears its cache without disturbing peers.
	a.RemoveBrowserWindow(w3)
	if w3.dirCache.Len() != 0 {
		t.Fatalf("closed window cache not cleared: len=%d", w3.dirCache.Len())
	}
	if _, ok := w0.dirCache.Get(f.home); !ok {
		t.Fatal("closing w3 disturbed w0 cache")
	}

	// Disconnect clears all remaining window caches and scroll memories.
	t0.scrollMem.Set(f.home, ViewList, 120)
	a.Disconnect()
	for _, w := range a.BrowserWindows() {
		if w.dirCache.Len() != 0 {
			t.Fatalf("window %s cache not cleared on disconnect", w.ID)
		}
		for _, tab := range w.Tabs.Peek() {
			if _, ok := tab.scrollMem.Get(f.home, ViewList); ok {
				t.Fatal("scroll memory not cleared on disconnect")
			}
		}
	}
}

func TestDirCacheSWRFlowAndInvalidation(t *testing.T) {
	f := newBrowserFixture(t)
	f.env.connectOK()
	a := f.a
	tab := a.primaryTab()

	tab.NavigateTo(f.docs)
	f.env.waitTabReady("docs ready", tab, f.docs)

	// Block background List for f.home to inspect instant cache hit + SWR states.
	entered := make(chan struct{})
	release := make(chan struct{})
	var enterOnce, releaseOnce sync.Once
	defer closeChannelOnce(release, &releaseOnce)
	var hookEntries []remote.Entry
	var hookErr error
	var hookMu sync.Mutex
	f.fsys.setListHook(func(ctx context.Context, dir string) ([]remote.Entry, error) {
		if dir != f.home {
			return nil, remote.Wrap(remote.KindNotExist, "list", fs.ErrNotExist)
		}
		closeChannelOnce(entered, &enterOnce)
		select {
		case <-release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		hookMu.Lock()
		defer hookMu.Unlock()
		return hookEntries, hookErr
	})

	// 1. Instant hit + unchanged revalidation preserves user selection.
	cachedHome, _ := tab.window.dirCache.Get(f.home)
	hookEntries = append([]remote.Entry(nil), cachedHome...)
	tab.Back()
	if tab.CurrentPath.Peek() != f.home || tab.NavPhase.Peek() != NavReady || len(tab.Entries.Peek()) != 5 {
		t.Fatalf("Back to cached home not instant: path=%q nav=%v entries=%d", tab.CurrentPath.Peek(), tab.NavPhase.Peek(), len(tab.Entries.Peek()))
	}
	waitClosed(t, entered, "home SWR started")
	selPath := f.home + "/a.txt"
	tab.Selected.Replace(selPath)
	tab.SyncSelection([]string{selPath})
	closeChannelOnce(release, &releaseOnce)
	f.env.waitTabReady("home SWR unchanged settled", tab, f.home)
	if got := tab.Selected.PeekKeys(); !reflect.DeepEqual(got, []string{selPath}) {
		t.Fatalf("unchanged SWR lost selection: %v", got)
	}

	// 2. Changed revalidation updates list while keeping filter & surviving selection.
	entered = make(chan struct{})
	release = make(chan struct{})
	enterOnce, releaseOnce = sync.Once{}, sync.Once{}
	tab.NavigateTo(f.docs) // clear hook won't be hit because we'll reset hook below
	f.fsys.setListHook(nil)
	f.env.waitTabReady("docs ready again", tab, f.docs)

	f.fsys.setListHook(func(ctx context.Context, dir string) ([]remote.Entry, error) {
		if dir != f.home {
			return nil, remote.Wrap(remote.KindNotExist, "list", fs.ErrNotExist)
		}
		closeChannelOnce(entered, &enterOnce)
		select {
		case <-release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		hookMu.Lock()
		defer hookMu.Unlock()
		return hookEntries, hookErr
	})
	updated := append([]remote.Entry(nil), cachedHome...)
	updated = append(updated, fileEntry(f.home+"/added.txt", []byte("hi"), f.mod))
	hookMu.Lock()
	hookEntries = updated
	hookErr = nil
	hookMu.Unlock()

	tab.Back()
	if tab.NavPhase.Peek() != NavReady || len(tab.Entries.Peek()) != 5 {
		t.Fatalf("expected instant stale home (5 entries), got nav=%v len=%d", tab.NavPhase.Peek(), len(tab.Entries.Peek()))
	}
	waitClosed(t, entered, "home changed SWR started")
	tab.SetFilterQuery("a")
	tab.Selected.Replace(f.home + "/a.txt")
	tab.SyncSelection([]string{f.home + "/a.txt"})
	closeChannelOnce(release, &releaseOnce)
	f.env.waitTabReady("home SWR updated settled", tab, f.home)
	if got := entryNames(tab.Entries.Peek()); !reflect.DeepEqual(got, []string{"a.txt", "added.txt"}) {
		t.Fatalf("changed SWR with filter = %v, want [a.txt added.txt]", got)
	}
	if got := tab.Selected.PeekKeys(); !reflect.DeepEqual(got, []string{f.home + "/a.txt"}) {
		t.Fatalf("changed SWR lost surviving selection: %v", got)
	}

	// 3. Revalidation error purges cache and enters NavError.
	tab.ClearFilter()
	f.fsys.setListHook(nil)
	tab.NavigateTo(f.docs)
	f.env.waitTabReady("docs before error SWR", tab, f.docs)
	entered = make(chan struct{})
	release = make(chan struct{})
	enterOnce, releaseOnce = sync.Once{}, sync.Once{}
	hookMu.Lock()
	hookEntries = nil
	hookErr = remote.Wrap(remote.KindPermission, "list", fs.ErrPermission)
	hookMu.Unlock()
	f.fsys.setListHook(func(ctx context.Context, dir string) ([]remote.Entry, error) {
		if dir != f.home {
			return nil, remote.Wrap(remote.KindNotExist, "list", fs.ErrNotExist)
		}
		closeChannelOnce(entered, &enterOnce)
		select {
		case <-release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		hookMu.Lock()
		defer hookMu.Unlock()
		return hookEntries, hookErr
	})
	tab.Back()
	if tab.NavPhase.Peek() != NavReady {
		t.Fatalf("expected instant cached home before error SWR, got %v", tab.NavPhase.Peek())
	}
	waitClosed(t, entered, "home error SWR started")
	closeChannelOnce(release, &releaseOnce)
	f.env.pumpUntil("home SWR error state", func() bool {
		return tab.CurrentPath.Peek() == f.home && tab.NavPhase.Peek() == NavError
	})
	if _, ok := tab.window.dirCache.Get(f.home); ok {
		t.Fatal("failed revalidation should purge cached directory")
	}

	// 4. Refresh bypasses and invalidates cache.
	f.fsys.setListHook(nil)
	tab.window.dirCache.Put(f.docs, cachedHome)
	tab.NavigateTo(f.docs)
	f.env.waitTabReady("docs ready before refresh", tab, f.docs)
	tab.Refresh()
	if tab.NavPhase.Peek() != NavLoading {
		t.Fatalf("Refresh should bypass cache and enter NavLoading, got %v", tab.NavPhase.Peek())
	}
	f.env.waitTabReady("docs refreshed", tab, f.docs)

	// 5. Upload completion invalidates subtree across all windows.
	w1 := a.OpenDirectoryInNewWindow(f.docs)
	f.env.waitTabReady("w1 docs ready", w1.ActiveTabPeek(), f.docs)
	tab.window.dirCache.Put(f.docs, makeTestEntries(f.docs, 1, f.mod))
	tab.window.dirCache.Put(f.docs+"/sub", makeTestEntries(f.docs+"/sub", 1, f.mod))
	w1.dirCache.Put(f.docs+"/sub", makeTestEntries(f.docs+"/sub", 1, f.mod))
	a.refreshTabsForDir(f.docs)
	if _, ok := tab.window.dirCache.Get(f.docs + "/sub"); ok {
		t.Fatal("upload invalidation did not clear cached subtree in w0")
	}
	if _, ok := w1.dirCache.Get(f.docs + "/sub"); ok {
		t.Fatal("upload invalidation did not clear cached subtree in w1")
	}
	f.env.waitTabReady("w0 docs refreshed after upload", tab, f.docs)
	f.env.waitTabReady("w1 docs refreshed after upload", w1.ActiveTabPeek(), f.docs)
}
