package stream

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"linux-file-look/internal/remote"
)

func newCachedTestEnv(t *testing.T, fs *fakeFS, remotePath, cacheKey string) *testEnv {
	t.Helper()
	svc, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ts := httptest.NewServer(svc.Handler())
	t.Cleanup(ts.Close)
	t.Cleanup(func() {
		if err := svc.Close(); err != nil {
			t.Errorf("svc.Close: %v", err)
		}
	})
	svc.baseURL = ts.URL
	tok, err := svc.ActivateCached(fs, remotePath, fs.size, cacheKey)
	if err != nil {
		t.Fatalf("ActivateCached: %v", err)
	}
	return &testEnv{
		svc:    svc,
		ts:     ts,
		fs:     fs,
		tok:    tok,
		client: &http.Client{Timeout: 10 * time.Second},
	}
}

func totalReadCalls(fs *fakeFS) int {
	total := 0
	for _, s := range fs.readerSnaps() {
		total += s.ReadCalls
	}
	return total
}

func TestCacheFullPlaybackAndRangeSeeks(t *testing.T) {
	// Multiple blocks plus a partial trailing block.
	const size = 3*cacheBlockSize + 12345
	fs := &fakeFS{size: size}
	env := newCachedTestEnv(t, fs, "/media/movie.mp4", "gen1\x00/media/movie.mp4\x00size\x001")

	resp, body := doRequest(t, env.client, http.MethodGet, env.tok.URL, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("full GET status = %d, want 200", resp.StatusCode)
	}
	if !bytes.Equal(body, patternBytes(0, size)) {
		t.Fatalf("full GET body mismatch (len=%d)", len(body))
	}
	waitFor(t, 2*time.Second, "reader close", func() bool {
		opens, closes, active := fs.counts()
		return opens == 1 && closes == 1 && active == 0
	})
	opensAfterFull, _, _ := fs.counts()
	readsAfterFull := totalReadCalls(fs)
	if opensAfterFull != 1 || readsAfterFull == 0 {
		t.Fatalf("after full GET: opens=%d reads=%d, want 1/>0", opensAfterFull, readsAfterFull)
	}

	// Scrub across start, middle, block boundary, and tail: zero extra remote I/O.
	seeks := []struct {
		header string
		start  int64
		length int
	}{
		{"bytes=0-1023", 0, 1024},
		{fmt.Sprintf("bytes=%d-%d", cacheBlockSize-100, cacheBlockSize+100), cacheBlockSize - 100, 201},
		{fmt.Sprintf("bytes=%d-%d", 2*cacheBlockSize+500, 2*cacheBlockSize+1500), 2*cacheBlockSize + 500, 1001},
		{"bytes=-5000", size - 5000, 5000},
		{fmt.Sprintf("bytes=%d-", cacheBlockSize), cacheBlockSize, size - cacheBlockSize},
	}
	for _, tc := range seeks {
		resp, got := doRequest(t, env.client, http.MethodGet, env.tok.URL, map[string]string{"Range": tc.header})
		if resp.StatusCode != http.StatusPartialContent {
			t.Fatalf("Range %s status = %d, want 206", tc.header, resp.StatusCode)
		}
		if want := patternBytes(tc.start, tc.length); !bytes.Equal(got, want) {
			t.Fatalf("Range %s body mismatch: got %d bytes, want %d bytes", tc.header, len(got), tc.length)
		}
	}

	opensAfterSeeks, closesAfterSeeks, active := fs.counts()
	readsAfterSeeks := totalReadCalls(fs)
	if opensAfterSeeks != opensAfterFull || readsAfterSeeks != readsAfterFull || closesAfterSeeks != opensAfterFull || active != 0 {
		t.Fatalf("seeks triggered remote I/O: opens %d->%d reads %d->%d closes=%d active=%d",
			opensAfterFull, opensAfterSeeks, readsAfterFull, readsAfterSeeks, closesAfterSeeks, active)
	}
}

func TestCachePartialWatchAndSeek(t *testing.T) {
	const size = 5 * cacheBlockSize
	fs := &fakeFS{size: size}
	env := newCachedTestEnv(t, fs, "/media/clip.mp4", "partial-key")

	// Watch part of block 0 (fetches & caches full block 0).
	resp, got := doRequest(t, env.client, http.MethodGet, env.tok.URL, map[string]string{"Range": "bytes=0-10000"})
	if resp.StatusCode != http.StatusPartialContent || !bytes.Equal(got, patternBytes(0, 10001)) {
		t.Fatalf("initial range failed: status=%d len=%d", resp.StatusCode, len(got))
	}
	waitFor(t, 2*time.Second, "open 1 closed", func() bool { _, c, a := fs.counts(); return c == 1 && a == 0 })
	if opens, _, _ := fs.counts(); opens != 1 {
		t.Fatalf("opens = %d, want 1", opens)
	}

	// Seek back inside block 0: pure cache hit.
	resp, got = doRequest(t, env.client, http.MethodGet, env.tok.URL, map[string]string{"Range": "bytes=50000-80000"})
	if resp.StatusCode != http.StatusPartialContent || !bytes.Equal(got, patternBytes(50000, 30001)) {
		t.Fatalf("cached seek failed: status=%d len=%d", resp.StatusCode, len(got))
	}
	if opens, _, _ := fs.counts(); opens != 1 {
		t.Fatalf("cached seek opened remote: opens = %d, want 1", opens)
	}

	// Seek forward to unwatched block 3: fetches & caches block 3.
	off := int64(3*cacheBlockSize + 4096)
	resp, got = doRequest(t, env.client, http.MethodGet, env.tok.URL, map[string]string{"Range": fmt.Sprintf("bytes=%d-%d", off, off+2047)})
	if resp.StatusCode != http.StatusPartialContent || !bytes.Equal(got, patternBytes(off, 2048)) {
		t.Fatalf("forward seek failed: status=%d len=%d", resp.StatusCode, len(got))
	}
	waitFor(t, 2*time.Second, "open 2 closed", func() bool { _, c, a := fs.counts(); return c == 2 && a == 0 })
	if opens, _, _ := fs.counts(); opens != 2 {
		t.Fatalf("forward seek opens = %d, want 2", opens)
	}

	// Seek back to block 3 and block 0: both hit cache with 0 new opens.
	for _, r := range []struct {
		hdr   string
		start int64
		n     int
	}{
		{fmt.Sprintf("bytes=%d-%d", 3*cacheBlockSize, 3*cacheBlockSize+1023), 3 * cacheBlockSize, 1024},
		{fmt.Sprintf("bytes=0-%d", cacheBlockSize-1), 0, cacheBlockSize},
	} {
		resp, got = doRequest(t, env.client, http.MethodGet, env.tok.URL, map[string]string{"Range": r.hdr})
		if resp.StatusCode != http.StatusPartialContent || !bytes.Equal(got, patternBytes(r.start, r.n)) {
			t.Fatalf("re-seek %s failed: status=%d len=%d", r.hdr, resp.StatusCode, len(got))
		}
	}
	if opens, _, _ := fs.counts(); opens != 2 {
		t.Fatalf("re-seeks opened remote: opens = %d, want 2", opens)
	}
}

func TestCacheRevokeReactivateAndKeyIsolation(t *testing.T) {
	const size = 2 * cacheBlockSize
	fs := &fakeFS{size: size}
	const keyA = "1\x00/media/a.mp4\x00524288\x00100"
	env := newCachedTestEnv(t, fs, "/media/a.mp4", keyA)

	resp, body := doRequest(t, env.client, http.MethodGet, env.tok.URL, nil)
	if resp.StatusCode != http.StatusOK || !bytes.Equal(body, patternBytes(0, size)) {
		t.Fatalf("first GET failed: status=%d len=%d", resp.StatusCode, len(body))
	}
	waitFor(t, 2*time.Second, "reader closed", func() bool { _, c, a := fs.counts(); return c == 1 && a == 0 })

	// Revoke and re-activate with the exact same cacheKey: cache hit.
	env.svc.Revoke(env.tok.ID)
	tok2, err := env.svc.ActivateCached(fs, "/media/a.mp4", size, keyA)
	if err != nil {
		t.Fatalf("re-activate: %v", err)
	}
	resp, body = doRequest(t, env.client, http.MethodGet, tok2.URL, nil)
	if resp.StatusCode != http.StatusOK || !bytes.Equal(body, patternBytes(0, size)) {
		t.Fatalf("re-activated GET failed: status=%d len=%d", resp.StatusCode, len(body))
	}
	if opens, _, _ := fs.counts(); opens != 1 {
		t.Fatalf("re-activate same key opened remote: opens=%d, want 1", opens)
	}

	// Different cacheKey (e.g., mtime or generation changed): cache miss.
	const keyB = "1\x00/media/a.mp4\x00524288\x00200"
	tok3, err := env.svc.ActivateCached(fs, "/media/a.mp4", size, keyB)
	if err != nil {
		t.Fatalf("activate keyB: %v", err)
	}
	resp, body = doRequest(t, env.client, http.MethodGet, tok3.URL, nil)
	if resp.StatusCode != http.StatusOK || !bytes.Equal(body, patternBytes(0, size)) {
		t.Fatalf("keyB GET failed: status=%d len=%d", resp.StatusCode, len(body))
	}
	waitFor(t, 2*time.Second, "keyB reader closed", func() bool { _, c, a := fs.counts(); return c == 2 && a == 0 })
	if opens, _, _ := fs.counts(); opens != 2 {
		t.Fatalf("different key should miss cache: opens=%d, want 2", opens)
	}
}

func TestCacheSlotMappingAvoidsNTFSZeroFill(t *testing.T) {
	// 100 MiB virtual file; only read the final 256 KiB.
	const size = 100 << 20
	fs := &fakeFS{size: size}
	env := newCachedTestEnv(t, fs, "/media/huge.mp4", "huge-key")

	start := int64(size - cacheBlockSize)
	resp, got := doRequest(t, env.client, http.MethodGet, env.tok.URL, map[string]string{
		"Range": fmt.Sprintf("bytes=%d-%d", start, size-1),
	})
	if resp.StatusCode != http.StatusPartialContent {
		t.Fatalf("tail range status = %d, want 206", resp.StatusCode)
	}
	if !bytes.Equal(got, patternBytes(start, cacheBlockSize)) {
		t.Fatalf("tail range bytes mismatch")
	}
	waitFor(t, 2*time.Second, "reader closed", func() bool { _, c, a := fs.counts(); return c == 1 && a == 0 })

	env.svc.cache.mu.RLock()
	entry := env.svc.cache.entries["huge-key"]
	env.svc.cache.mu.RUnlock()
	if entry == nil {
		t.Fatal("cache entry missing")
	}
	entry.mu.Lock()
	diskPath := entry.path
	entry.mu.Unlock()
	info, err := os.Stat(diskPath)
	if err != nil {
		t.Fatalf("stat cache file: %v", err)
	}
	if info.Size() > cacheBlockSize {
		t.Fatalf("cache file size = %d bytes, want <= %d (slot mapping must not zero-fill)", info.Size(), cacheBlockSize)
	}

	// Second read of the tail hits cache with 0 extra remote opens.
	resp, got = doRequest(t, env.client, http.MethodGet, env.tok.URL, map[string]string{
		"Range": fmt.Sprintf("bytes=%d-%d", size-1024, size-1),
	})
	if resp.StatusCode != http.StatusPartialContent || !bytes.Equal(got, patternBytes(size-1024, 1024)) {
		t.Fatalf("cached tail seek failed: status=%d len=%d", resp.StatusCode, len(got))
	}
	if opens, _, _ := fs.counts(); opens != 1 {
		t.Fatalf("cached tail seek opened remote: opens=%d, want 1", opens)
	}
}

func TestCachePerEntrySlotReuse(t *testing.T) {
	c := newStreamCache()
	c.maxEntryBytes = 2 * cacheBlockSize
	c.maxTotalBytes = 10 * cacheBlockSize
	t.Cleanup(c.close)

	const size = 4 * cacheBlockSize
	entry := c.acquire("reuse-key", size)
	if entry == nil {
		t.Fatal("acquire returned nil")
	}
	defer c.release(entry)

	for b := uint32(0); b < 4; b++ {
		entry.writeBlock(b, patternBytes(int64(b)*cacheBlockSize, cacheBlockSize))
	}
	// FIFO cap of 2 slots: blocks 0 and 1 evicted, blocks 2 and 3 retained.
	if entry.hasBlock(0) || entry.hasBlock(1) {
		t.Fatalf("expected oldest blocks 0 and 1 to be evicted")
	}
	if !entry.hasBlock(2) || !entry.hasBlock(3) {
		t.Fatalf("expected newest blocks 2 and 3 to remain cached")
	}
	buf := make([]byte, cacheBlockSize)
	for _, b := range []uint32{2, 3} {
		n, ok := entry.readBlock(b, buf)
		if !ok || n != cacheBlockSize || !bytes.Equal(buf, patternBytes(int64(b)*cacheBlockSize, cacheBlockSize)) {
			t.Fatalf("retained block %d corrupted (ok=%v n=%d)", b, ok, n)
		}
	}
	entry.mu.Lock()
	diskPath := entry.path
	entry.mu.Unlock()
	info, err := os.Stat(diskPath)
	if err != nil {
		t.Fatalf("stat cache file: %v", err)
	}
	if info.Size() != 2*cacheBlockSize {
		t.Fatalf("temp file size = %d, want %d", info.Size(), 2*cacheBlockSize)
	}
}

func TestCacheGlobalLRUEvictionAndRefCount(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	c := newStreamCache()
	c.maxEntryBytes = 2 * cacheBlockSize
	c.maxTotalBytes = 2 * cacheBlockSize
	c.maxEntries = 3
	c.now = func() time.Time { return now }
	t.Cleanup(c.close)

	e1 := c.acquire("k1", cacheBlockSize)
	e1.writeBlock(0, patternBytes(0, cacheBlockSize))
	e1.mu.Lock()
	path1 := e1.path
	e1.mu.Unlock()
	// Keep e1 referenced across eviction!
	now = now.Add(time.Second)
	e2 := c.acquire("k2", cacheBlockSize)
	e2.writeBlock(0, patternBytes(100, cacheBlockSize))
	c.release(e2)

	// Adding e3 exceeds maxTotalBytes (3 > 2): oldest unreferenced (e2) is evicted first.
	now = now.Add(time.Second)
	e3 := c.acquire("k3", cacheBlockSize)
	e3.writeBlock(0, patternBytes(200, cacheBlockSize))
	// Keep e3 referenced so the next insertion must evict the oldest referenced entry (e1).

	c.mu.RLock()
	_, has1 := c.entries["k1"]
	_, has2 := c.entries["k2"]
	_, has3 := c.entries["k3"]
	c.mu.RUnlock()
	if !has1 || has2 || !has3 {
		t.Fatalf("after eviction: has1=%v has2=%v has3=%v, want true/false/true", has1, has2, has3)
	}

	// Now add e4: both e1 and e3 are referenced; e1 is older and gets
	// evicted from map, while its temp file stays alive until release(e1).
	now = now.Add(time.Second)
	e4 := c.acquire("k4", cacheBlockSize)
	e4.writeBlock(0, patternBytes(300, cacheBlockSize))
	c.release(e4)
	c.release(e3)

	c.mu.RLock()
	_, has1 = c.entries["k1"]
	c.mu.RUnlock()
	if has1 {
		t.Fatal("expected k1 to be evicted from index")
	}
	if _, err := os.Stat(path1); err != nil {
		t.Fatalf("referenced evicted file should remain open/present until release: %v", err)
	}
	buf := make([]byte, cacheBlockSize)
	if n, ok := e1.readBlock(0, buf); !ok || n != cacheBlockSize || !bytes.Equal(buf, patternBytes(0, cacheBlockSize)) {
		t.Fatalf("active ref read failed after eviction (ok=%v n=%d)", ok, n)
	}

	// Releasing last ref closes and removes the temp file immediately.
	c.release(e1)
	if _, err := os.Stat(path1); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("evicted file should be removed after last release, stat err=%v", err)
	}
}

func TestCacheTTLExpirationClearAndClose(t *testing.T) {
	var mu sync.Mutex
	cur := time.Unix(1_700_000_000, 0)
	svc, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	svc.cache.ttl = 5 * time.Minute
	svc.cache.now = func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return cur
	}
	ts := httptest.NewServer(svc.Handler())
	t.Cleanup(ts.Close)
	svc.baseURL = ts.URL
	client := &http.Client{Timeout: 10 * time.Second}

	fs := &fakeFS{size: cacheBlockSize}
	tok, err := svc.ActivateCached(fs, "/media/ttl.mp4", fs.size, "ttl-key")
	if err != nil {
		t.Fatalf("ActivateCached: %v", err)
	}
	resp, _ := doRequest(t, client, http.MethodGet, tok.URL, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET status = %d", resp.StatusCode)
	}
	waitFor(t, 2*time.Second, "reader closed", func() bool { _, c, a := fs.counts(); return c == 1 && a == 0 })

	svc.cache.mu.RLock()
	dir := svc.cache.dir
	entry := svc.cache.entries["ttl-key"]
	svc.cache.mu.RUnlock()
	if dir == "" || entry == nil {
		t.Fatalf("expected cache dir and entry to exist (dir=%q entry=%v)", dir, entry)
	}
	entry.mu.Lock()
	filePath := entry.path
	entry.mu.Unlock()

	// Advance past TTL and sweep: file is removed and next GET misses.
	mu.Lock()
	cur = cur.Add(6 * time.Minute)
	mu.Unlock()
	svc.cache.sweepExpired(cur)
	if _, err := os.Stat(filePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expired file should be deleted, err=%v", err)
	}

	// Fetch again, then ClearCache removes files and directory while service stays usable.
	resp, _ = doRequest(t, client, http.MethodGet, tok.URL, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("post-expiry GET status = %d", resp.StatusCode)
	}
	waitFor(t, 2*time.Second, "reader 2 closed", func() bool { _, c, a := fs.counts(); return c == 2 && a == 0 })
	svc.cache.mu.RLock()
	dir2 := svc.cache.dir
	svc.cache.mu.RUnlock()
	svc.ClearCache()
	if _, err := os.Stat(dir2); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ClearCache should remove temp dir %q, err=%v", dir2, err)
	}

	// Service still works after ClearCache, then Close deletes dir3 completely.
	resp, _ = doRequest(t, client, http.MethodGet, tok.URL, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("post-clear GET status = %d", resp.StatusCode)
	}
	waitFor(t, 2*time.Second, "reader 3 closed", func() bool { _, c, a := fs.counts(); return c == 3 && a == 0 })
	svc.cache.mu.RLock()
	dir3 := svc.cache.dir
	svc.cache.mu.RUnlock()
	if err := svc.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := os.Stat(dir3); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("Close should remove temp dir %q, err=%v", dir3, err)
	}
}

func TestCacheReadErrorAndCancelDoNotCachePartialBlocks(t *testing.T) {
	t.Run("wrapped EOF error", func(t *testing.T) {
		const size = cacheBlockSize
		var fail atomic.Bool
		fail.Store(true)
		wrappedEOF := remote.Wrap(remote.KindDisconnected, "read", io.EOF)
		fs := &fakeFS{
			size: size,
			readHook: func(_ *fakeReader, p []byte, off int64) (int, error) {
				if fail.Load() {
					n := len(p) / 2
					copy(p[:n], patternBytes(off, n))
					return n, wrappedEOF
				}
				return fillPattern(size, off, p)
			},
		}
		env := newCachedTestEnv(t, fs, "/media/err.mp4", "err-key")
		rec := &errorRecorder{}
		env.svc.SetErrorHandler(rec.handle)

		req, _ := http.NewRequest(http.MethodGet, env.tok.URL, nil)
		resp, err := env.client.Do(req)
		if err == nil {
			_, err = io.ReadAll(resp.Body)
			resp.Body.Close()
		}
		if err == nil {
			t.Fatal("expected failed/aborted GET on wrapped EOF")
		}
		waitFor(t, 2*time.Second, "error handler called", func() bool { return rec.count() == 1 })
		if !errors.Is(rec.snapshot()[0].err, wrappedEOF) {
			t.Fatalf("error handler got %v, want %v", rec.snapshot()[0].err, wrappedEOF)
		}

		// Block 0 must not be cached, and no temp dir should have been created.
		env.svc.cache.mu.RLock()
		dir := env.svc.cache.dir
		entry := env.svc.cache.entries["err-key"]
		env.svc.cache.mu.RUnlock()
		if entry != nil && entry.hasBlock(0) {
			t.Fatal("errored block must not be cached")
		}
		if dir != "" {
			entries, _ := os.ReadDir(dir)
			if len(entries) != 0 {
				t.Fatalf("expected no cache files after failed read, found %d", len(entries))
			}
		}

		// Once remote recovers, retry fetches cleanly and caches block 0.
		fail.Store(false)
		resp, body := doRequest(t, env.client, http.MethodGet, env.tok.URL, nil)
		if resp.StatusCode != http.StatusOK || !bytes.Equal(body, patternBytes(0, size)) {
			t.Fatalf("recovery GET failed: status=%d len=%d", resp.StatusCode, len(body))
		}
		if opens, _, _ := fs.counts(); opens != 2 {
			t.Fatalf("recovery should re-open remote: opens=%d, want 2", opens)
		}
	})

	t.Run("canceled read", func(t *testing.T) {
		const size = cacheBlockSize
		fs := &fakeFS{
			size: size,
			readHook: func(_ *fakeReader, p []byte, off int64) (int, error) {
				n := len(p) / 2
				copy(p[:n], patternBytes(off, n))
				return n, context.Canceled
			},
		}
		c := newStreamCache()
		t.Cleanup(c.close)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		entry := c.acquire("cancel-key", size)
		cr := &cachedReaderAt{
			entry:    entry,
			fileSize: size,
			ctx:      ctx,
			openRemote: func() (remote.Reader, error) {
				return fs.Open(ctx, "/media/cancel.mp4")
			},
		}
		buf := make([]byte, size)
		_, err := cr.ReadAt(buf, 0)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("ReadAt err = %v, want context.Canceled", err)
		}
		if entry.hasBlock(0) {
			t.Fatal("canceled partial block must not be cached")
		}
		_ = cr.Close()
		c.mu.RLock()
		dir := c.dir
		c.mu.RUnlock()
		if dir != "" {
			t.Fatalf("expected lazy temp dir not to be created on canceled read, got %q", dir)
		}
	})

	t.Run("short bare EOF before file end", func(t *testing.T) {
		const size = 2 * cacheBlockSize
		fs := &fakeFS{
			size: size,
			readHook: func(_ *fakeReader, p []byte, off int64) (int, error) {
				n := cacheBlockSize / 2
				if n > len(p) {
					n = len(p)
				}
				copy(p[:n], patternBytes(off, n))
				return n, io.EOF
			},
		}
		c := newStreamCache()
		t.Cleanup(c.close)
		entry := c.acquire("short-eof-key", size)
		cr := &cachedReaderAt{
			entry:    entry,
			fileSize: size,
			ctx:      context.Background(),
			openRemote: func() (remote.Reader, error) {
				return fs.Open(context.Background(), "/media/short.mp4")
			},
		}
		buf := make([]byte, cacheBlockSize)
		n, err := cr.ReadAt(buf, 0)
		if err != io.EOF || n != cacheBlockSize/2 {
			t.Fatalf("ReadAt = (%d, %v), want (%d, io.EOF)", n, err, cacheBlockSize/2)
		}
		if entry.hasBlock(0) {
			t.Fatal("short EOF block before file end must not be cached")
		}
		_ = cr.Close()
	})
}

func TestCacheUncachedOpenErrorReturns502AndHEADIsUncached(t *testing.T) {
	openErr := errors.New("boom")
	fs := &fakeFS{
		size: cacheBlockSize,
		openHook: func(_ context.Context, _ int, _ string) error {
			return openErr
		},
	}
	env := newCachedTestEnv(t, fs, "/media/missing.mp4", "missing-key")
	rec := &errorRecorder{}
	env.svc.SetErrorHandler(rec.handle)

	resp, _ := doRequest(t, env.client, http.MethodGet, env.tok.URL, nil)
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("uncached Open error status = %d, want 502", resp.StatusCode)
	}
	if rec.count() != 1 {
		t.Fatalf("expected error handler called once, got %d", rec.count())
	}
	env.svc.cache.mu.RLock()
	dir := env.svc.cache.dir
	env.svc.cache.mu.RUnlock()
	if dir != "" {
		t.Fatalf("expected no temp dir created on Open error, got %q", dir)
	}

	// HEAD does not populate cache even when remote succeeds.
	fs2 := &fakeFS{size: cacheBlockSize}
	tok2, err := env.svc.ActivateCached(fs2, "/media/head.mp4", fs2.size, "head-key")
	if err != nil {
		t.Fatalf("ActivateCached: %v", err)
	}
	resp, body := doRequest(t, env.client, http.MethodHead, tok2.URL, nil)
	if resp.StatusCode != http.StatusOK || len(body) != 0 {
		t.Fatalf("HEAD status=%d bodyLen=%d, want 200/0", resp.StatusCode, len(body))
	}
	env.svc.cache.mu.RLock()
	_, hasHead := env.svc.cache.entries["head-key"]
	env.svc.cache.mu.RUnlock()
	if hasHead {
		t.Fatal("HEAD should not create a cache entry")
	}
	if opens, closes, active := fs2.counts(); opens != 1 || closes != 1 || active != 0 {
		t.Fatalf("HEAD counts = %d/%d/%d, want 1/1/0", opens, closes, active)
	}
}

func TestCacheMaxEntriesEviction(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	c := newStreamCache()
	c.maxEntries = 2
	c.maxTotalBytes = 10 * cacheBlockSize
	c.now = func() time.Time { return now }
	t.Cleanup(c.close)

	e1 := c.acquire("e1", 100)
	e1.writeBlock(0, patternBytes(0, 100))
	c.release(e1)

	now = now.Add(time.Second)
	e2 := c.acquire("e2", 100)
	e2.writeBlock(0, patternBytes(10, 100))
	c.release(e2)

	now = now.Add(time.Second)
	e3 := c.acquire("e3", 100)
	e3.writeBlock(0, patternBytes(20, 100))
	c.release(e3)

	c.mu.RLock()
	_, h1 := c.entries["e1"]
	_, h2 := c.entries["e2"]
	_, h3 := c.entries["e3"]
	dir := c.dir
	c.mu.RUnlock()
	if h1 || !h2 || !h3 {
		t.Fatalf("maxEntries eviction: h1=%v h2=%v h3=%v, want false/true/true", h1, h2, h3)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("readdir %q: %v", dir, err)
	}
	if len(entries) != 2 {
		t.Fatalf("expected 2 cache files on disk, got %d (%v)", len(entries), filepath.Join(dir, "..."))
	}
}
