package app

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"linux-file-look/internal/remote"
	"linux-file-look/internal/remote/sftpfs"
)

func TestEnsureDragOutStagesCachesAndCleansUp(t *testing.T) {
	home := "/home/tester"
	mod := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	data := bytes.Repeat([]byte("remote-drag-payload-"), 40000) // ~840 KiB
	filePath := home + "/report.bin"
	fsys := newFakeFS(home)
	fsys.setFile(filePath, data)
	fsys.setDir(home, fileEntry(filePath, data, mod))
	env := newTestEnv(t, fsys)
	a := env.app
	env.connectOK()
	entry := env.entryAt(filePath)

	var got []DragOutFile
	var gotErr error
	calls := 0
	files, err, pending := a.EnsureDragOut([]remote.Entry{entry}, func(f []DragOutFile, e error) {
		calls++
		got, gotErr = f, e
	})
	if err != nil || !pending || len(files) != 0 {
		t.Fatalf("first EnsureDragOut = %v, %v, pending=%v", files, err, pending)
	}
	env.pumpUntil("drag staging ready", func() bool { return calls == 1 })
	if gotErr != nil || len(got) != 1 {
		t.Fatalf("onReady = %v, %v", got, gotErr)
	}
	local := got[0].LocalPath
	if filepath.Base(local) != "report.bin" {
		t.Errorf("staged base name = %q, want report.bin", filepath.Base(local))
	}
	if content, rerr := os.ReadFile(local); rerr != nil || !bytes.Equal(content, data) {
		t.Fatalf("staged content mismatch: len=%d err=%v", len(content), rerr)
	}
	if opens := len(fsys.openCallSnapshot()); opens != 1 {
		t.Errorf("remote Open calls = %d, want 1", opens)
	}
	// A second request for the same identity is served from the cache.
	again, err, pending := a.EnsureDragOut([]remote.Entry{entry}, nil)
	if err != nil || pending || len(again) != 1 || again[0].LocalPath != local {
		t.Fatalf("cached EnsureDragOut = %v, %v, pending=%v", again, err, pending)
	}
	if opens := len(fsys.openCallSnapshot()); opens != 1 {
		t.Errorf("cached request reopened remote file: %d opens", opens)
	}
	// A changed identity (size or mtime) stages a new copy.
	changed := entry
	changed.Size = entry.Size - 1
	fsys.setFile(filePath, data[:len(data)-1])
	files, err, pending = a.EnsureDragOut([]remote.Entry{changed}, func(f []DragOutFile, e error) {
		got, gotErr = f, e
		calls++
	})
	if err != nil || !pending {
		t.Fatalf("changed EnsureDragOut = %v, %v, pending=%v", files, err, pending)
	}
	env.pumpUntil("changed staging ready", func() bool { return calls == 2 })
	if gotErr != nil || len(got) != 1 || got[0].LocalPath == local {
		t.Fatalf("changed staged file = %v, %v", got, gotErr)
	}
	if content, rerr := os.ReadFile(got[0].LocalPath); rerr != nil || len(content) != len(data)-1 {
		t.Fatalf("changed staged content len=%d err=%v", len(content), rerr)
	}

	// Shutdown removes the staging directory and its files.
	a.Shutdown()
	if _, err := os.Stat(local); !os.IsNotExist(err) {
		t.Errorf("staging file still exists after Shutdown: %v", err)
	}
	if _, err := os.Stat(got[0].LocalPath); !os.IsNotExist(err) {
		t.Errorf("changed staging file still exists after Shutdown: %v", err)
	}
}

func TestEnsureDragOutRejectsNonOrdinaryAndReportsFailures(t *testing.T) {
	home := "/home/tester"
	mod := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	filePath := home + "/missing.bin"
	dirPath := home + "/docs"
	fsys := newFakeFS(home)
	fsys.setDir(home, dirEntry(dirPath, mod))
	env := newTestEnv(t, fsys)
	a := env.app
	env.connectOK()

	// Disconnected guard.
	if _, err, pending := a.EnsureDragOut(nil, nil); err != nil || pending {
		t.Fatalf("empty entries = err %v pending %v", err, pending)
	}
	if _, err, pending := a.EnsureDragOut([]remote.Entry{dirEntry(dirPath, mod)}, nil); err == nil || pending {
		t.Fatalf("directory drag-out must be rejected, err=%v pending=%v", err, pending)
	}

	// A failing remote open is reported and the item can be retried.
	entry := fileEntry(filePath, []byte("data"), mod)
	var gotErr error
	var gotFiles []DragOutFile
	done := 0
	_, err, pending := a.EnsureDragOut([]remote.Entry{entry}, func(f []DragOutFile, e error) {
		gotFiles, gotErr = f, e
		done++
	})
	if err != nil || !pending {
		t.Fatalf("failing EnsureDragOut = err %v pending %v", err, pending)
	}
	env.pumpUntil("staging failure reported", func() bool { return done == 1 })
	if gotErr == nil || len(gotFiles) != 0 {
		t.Fatalf("failure callback = %v, %v", gotFiles, gotErr)
	}
	if remote.KindOf(gotErr) != remote.KindNotExist {
		t.Errorf("staging error kind = %q (%v)", remote.KindOf(gotErr), gotErr)
	}
	// Now make the file available: the failed item was dropped from the cache.
	fsys.setFile(filePath, []byte("data"))
	_, err, pending = a.EnsureDragOut([]remote.Entry{entry}, func(f []DragOutFile, e error) {
		gotFiles, gotErr = f, e
		done++
	})
	if err != nil || !pending {
		t.Fatalf("retry EnsureDragOut = err %v pending %v", err, pending)
	}
	env.pumpUntil("staging retry ready", func() bool { return done == 2 })
	if gotErr != nil || len(gotFiles) != 1 {
		t.Fatalf("retry callback = %v, %v", gotFiles, gotErr)
	}

	// A disconnect while staging cancels the in-flight copy and its stale
	// callback is dropped instead of reaching the UI after the session ended.
	slowPath := home + "/slow.bin"
	slowData := bytes.Repeat([]byte("s"), 64<<10)
	fsys.setFile(slowPath, slowData)
	fsys.setDir(home, dirEntry(dirPath, mod), fileEntry(filePath, []byte("data"), mod), fileEntry(slowPath, slowData, mod))
	slowEntry := fileEntry(slowPath, slowData, mod)
	entered := make(chan struct{}, 1)
	fsys.setOpenHook(slowPath, func(ctx context.Context, p string) (remote.Reader, error) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-ctx.Done()
		return nil, ctx.Err()
	})
	disconnectDone := 0
	_, err, pending = a.EnsureDragOut([]remote.Entry{slowEntry}, func(f []DragOutFile, e error) {
		gotFiles, gotErr = f, e
		disconnectDone++
	})
	if err != nil || !pending {
		t.Fatalf("slow EnsureDragOut = err %v pending %v", err, pending)
	}
	env.pumpUntil("staging open entered", func() bool {
		select {
		case <-entered:
			return true
		default:
			return false
		}
	})
	a.Disconnect()
	a.background.Wait()
	env.pumpUntil("staging canceled callbacks drained", func() bool { return env.sched.pendingCount() == 0 })
	if disconnectDone != 0 {
		t.Fatalf("stale drag callback invoked %d times after disconnect", disconnectDone)
	}
}

func TestStagedLocalNameSanitizesWindowsNames(t *testing.T) {
	cases := []struct{ in, want string }{
		{"photo.png", "photo.png"},
		{"a:b*c?.txt", "a_b_c_.txt"},
		{"trailing. ", "trailing"},
		{"CON", "_CON"},
		{"con.txt", "_con.txt"},
		{"CON .txt", "_CON .txt"},
		{"nul   .log", "_nul   .log"},
		{"..", "file"},
		{"", "file"},
	}
	for _, tc := range cases {
		if got := stagedLocalName(tc.in); got != tc.want {
			t.Errorf("stagedLocalName(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestEnsureDragOutCacheIsolatedAcrossReconnect(t *testing.T) {
	home := "/home/tester"
	mod := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	filePath := home + "/same.txt"
	dataA := []byte("host-A-payload")
	dataB := []byte("host-B-payload")
	if len(dataA) != len(dataB) {
		t.Fatal("fixture bug: payloads must have equal length")
	}
	fsysA := newFakeFS(home)
	fsysA.setFile(filePath, dataA)
	fsysA.setDir(home, fileEntry(filePath, dataA, mod))
	env := newTestEnv(t, fsysA)
	a := env.app
	env.connectOK()
	entry := fileEntry(filePath, dataA, mod)

	var firstFiles []DragOutFile
	firstDone := 0
	_, err, pending := a.EnsureDragOut([]remote.Entry{entry}, func(f []DragOutFile, e error) {
		firstFiles = f
		if e != nil {
			t.Errorf("first drag staging error: %v", e)
		}
		firstDone++
	})
	if err != nil || !pending {
		t.Fatalf("first EnsureDragOut = err %v pending %v", err, pending)
	}
	env.pumpUntil("host A drag staging", func() bool { return firstDone == 1 })
	localA := firstFiles[0].LocalPath
	if got, rerr := os.ReadFile(localA); rerr != nil || !bytes.Equal(got, dataA) {
		t.Fatalf("host A staged content = %q, %v", got, rerr)
	}
	genA := a.SessionGen()

	a.Disconnect()
	a.dragStage.mu.Lock()
	indexed := len(a.dragStage.items)
	a.dragStage.mu.Unlock()
	if indexed != 0 {
		t.Fatalf("disconnect kept %d drag cache entries", indexed)
	}
	if _, statErr := os.Stat(localA); statErr != nil {
		t.Fatalf("delivered drag copy removed before Shutdown: %v", statErr)
	}

	fsysB := newFakeFS(home)
	fsysB.setFile(filePath, dataB)
	fsysB.setDir(home, fileEntry(filePath, dataB, mod))
	env.connector.set(func(ctx context.Context, cfg sftpfs.Config, prompt sftpfs.HostKeyPrompt) (remote.FS, io.Closer, string, error) {
		return fsysB, env.closer, "", nil
	})
	env.submitOK(defaultTestInput())
	env.waitConnected("host B connected")
	if got := a.SessionGen(); got <= genA {
		t.Fatalf("SessionGen after reconnect = %d, want > %d", got, genA)
	}

	var secondFiles []DragOutFile
	secondDone := 0
	_, err, pending = a.EnsureDragOut([]remote.Entry{entry}, func(f []DragOutFile, e error) {
		secondFiles = f
		if e != nil {
			t.Errorf("second drag staging error: %v", e)
		}
		secondDone++
	})
	if err != nil || !pending {
		t.Fatalf("second EnsureDragOut = err %v pending %v", err, pending)
	}
	env.pumpUntil("host B drag staging", func() bool { return secondDone == 1 })
	localB := secondFiles[0].LocalPath
	if localB == localA {
		t.Fatalf("reconnected host reused old staged path %q", localB)
	}
	if got, rerr := os.ReadFile(localB); rerr != nil || !bytes.Equal(got, dataB) {
		t.Fatalf("host B staged content = %q, %v, want %q", got, rerr, dataB)
	}
	if got, rerr := os.ReadFile(localA); rerr != nil || !bytes.Equal(got, dataA) {
		t.Fatalf("host A delivered copy changed after reconnect: %q, %v", got, rerr)
	}
	if opens := fsysB.openCount(filePath); opens != 1 {
		t.Fatalf("host B opens = %d, want 1 (cache from host A must not be reused)", opens)
	}

	a.Shutdown()
	for _, p := range []string{localA, localB} {
		if _, statErr := os.Stat(p); !os.IsNotExist(statErr) {
			t.Errorf("staged file %q still exists after Shutdown: %v", p, statErr)
		}
	}
}

func TestEnsureDragOutClonesEntriesForBackgroundWork(t *testing.T) {
	home := "/home/tester"
	mod := time.Date(2026, 12, 2, 10, 0, 0, 0, time.UTC)
	filePath := home + "/original.bin"
	data := []byte("original staged data")
	fsys := newFakeFS(home)
	fsys.setFile(filePath, data)
	fsys.setDir(home, fileEntry(filePath, data, mod))
	env := newTestEnv(t, fsys)
	a := env.app
	env.connectOK()

	entered := make(chan struct{})
	release := make(chan struct{})
	var enterOnce, releaseOnce sync.Once
	defer closeChannelOnce(release, &releaseOnce)
	fsys.setReaderHook(filePath, func(ctx context.Context, r *fakeReader, p []byte, off int64) (int, error) {
		enterOnce.Do(func() { close(entered) })
		<-release
		return readAtBytes(r.data, p, off)
	})

	original := fileEntry(filePath, data, mod)
	entries := []remote.Entry{original}
	var got []DragOutFile
	var gotErr error
	done := 0
	_, err, pending := a.EnsureDragOut(entries, func(f []DragOutFile, e error) {
		got, gotErr = f, e
		done++
	})
	if err != nil || !pending {
		t.Fatalf("EnsureDragOut = err %v pending %v", err, pending)
	}
	waitClosed(t, entered, "drag staging read entered")
	entries[0] = remote.Entry{
		Path:    home + "/mutated.txt",
		Name:    "mutated.txt",
		Size:    123456,
		ModTime: mod.Add(time.Hour),
		Mode:    0o644,
	}
	closeChannelOnce(release, &releaseOnce)
	env.pumpUntil("drag staging callback", func() bool { return done == 1 })
	if gotErr != nil || len(got) != 1 {
		t.Fatalf("drag callback = %v, %v", got, gotErr)
	}
	if got[0].Entry != original {
		t.Fatalf("drag output entry = %+v, want cloned original %+v", got[0].Entry, original)
	}
}

func TestEnsureDragOutDropsQueuedCallbackAfterGenerationChange(t *testing.T) {
	home := "/home/tester"
	mod := time.Date(2026, 12, 2, 11, 0, 0, 0, time.UTC)
	filePath := home + "/queued.txt"
	data := []byte("queued drag callback")
	fsys := newFakeFS(home)
	fsys.setFile(filePath, data)
	fsys.setDir(home, fileEntry(filePath, data, mod))
	env := newTestEnv(t, fsys)
	a := env.app
	env.connectOK()
	entry := fileEntry(filePath, data, mod)

	postedBefore := env.sched.postedCount()
	calls := 0
	_, err, pending := a.EnsureDragOut([]remote.Entry{entry}, func(f []DragOutFile, e error) {
		calls++
	})
	if err != nil || !pending {
		t.Fatalf("EnsureDragOut = err %v pending %v", err, pending)
	}
	env.waitQuiet("drag completion posted", func() bool {
		return env.sched.postedCount() >= postedBefore+1
	})
	stale := env.sched.takeQueued()
	if len(stale) == 0 {
		t.Fatal("no posted drag completion callback to hold")
	}

	a.Disconnect()
	// Reconnect and become connected again before delivering the stale
	// callback: the generation guard alone must reject it.
	env.submitOK(defaultTestInput())
	env.waitConnected("reconnected before stale drag callback")
	for _, fn := range stale {
		fn()
	}
	if calls != 0 {
		t.Fatalf("stale drag callback ran %d times after reconnect", calls)
	}
}

func TestIsStagedDragPathCanonicalContainment(t *testing.T) {
	home := "/home/tester"
	mod := time.Date(2026, 12, 2, 12, 0, 0, 0, time.UTC)
	filePath := home + "/path-check.txt"
	data := []byte("staged path check")
	fsys := newFakeFS(home)
	fsys.setFile(filePath, data)
	fsys.setDir(home, fileEntry(filePath, data, mod))
	env := newTestEnv(t, fsys)
	a := env.app
	env.connectOK()

	entry := fileEntry(filePath, data, mod)
	var staged []DragOutFile
	done := 0
	_, err, pending := a.EnsureDragOut([]remote.Entry{entry}, func(f []DragOutFile, e error) {
		staged = f
		done++
	})
	if err != nil || !pending {
		t.Fatalf("EnsureDragOut = err %v pending %v", err, pending)
	}
	env.pumpUntil("staged file for path checks", func() bool { return done == 1 })
	local := staged[0].LocalPath
	a.dragStage.mu.Lock()
	root := a.dragStage.root
	a.dragStage.mu.Unlock()
	if root == "" {
		t.Fatal("drag staging root is empty")
	}

	for _, p := range []string{local, root, filepath.Dir(local), filepath.Join(root, "f1", "..", filepath.Base(filepath.Dir(local)), filepath.Base(local))} {
		if !a.IsStagedDragPath(p) {
			t.Errorf("IsStagedDragPath(%q) = false, want true (root %q)", p, root)
		}
	}
	sibling := filepath.Join(filepath.Dir(root), filepath.Base(root)+"-sibling", filepath.Base(local))
	unrelated := filepath.Join(t.TempDir(), filepath.Base(local))
	for _, p := range []string{sibling, unrelated, "", "bad\x00path"} {
		if a.IsStagedDragPath(p) {
			t.Errorf("IsStagedDragPath(%q) = true, want false", p)
		}
	}
	if runtime.GOOS == "windows" {
		if !a.IsStagedDragPath(strings.ToUpper(local)) {
			t.Errorf("IsStagedDragPath(case variant %q) = false, want true on Windows", strings.ToUpper(local))
		}
		if !a.IsStagedDragPath(strings.ToLower(local)) {
			t.Errorf("IsStagedDragPath(lowercase variant %q) = false, want true on Windows", strings.ToLower(local))
		}
	}
	alias := filepath.Join(t.TempDir(), "root-alias")
	if err := os.Symlink(root, alias); err == nil {
		aliased := filepath.Join(alias, filepath.Base(filepath.Dir(local)), filepath.Base(local))
		if !a.IsStagedDragPath(aliased) {
			t.Errorf("IsStagedDragPath(symlink alias %q) = false, want true", aliased)
		}
	}
}

func TestDragStagerClosedPreventsRecreationAfterCleanup(t *testing.T) {
	home := "/home/tester"
	mod := time.Date(2026, 12, 2, 13, 0, 0, 0, time.UTC)
	filePath := home + "/closed.txt"
	data := []byte("closed stager")
	fsys := newFakeFS(home)
	fsys.setFile(filePath, data)
	fsys.setDir(home, fileEntry(filePath, data, mod))
	env := newTestEnv(t, fsys)
	a := env.app
	env.connectOK()
	entry := fileEntry(filePath, data, mod)

	done := 0
	_, err, pending := a.EnsureDragOut([]remote.Entry{entry}, func(f []DragOutFile, e error) {
		done++
	})
	if err != nil || !pending {
		t.Fatalf("EnsureDragOut = err %v pending %v", err, pending)
	}
	env.pumpUntil("staged before cleanup", func() bool { return done == 1 })
	a.dragStage.mu.Lock()
	oldRoot := a.dragStage.root
	a.dragStage.mu.Unlock()

	a.cleanupDragStaging()
	a.dragStage.mu.Lock()
	closed, rootNow, itemCount := a.dragStage.closed, a.dragStage.root, len(a.dragStage.items)
	a.dragStage.mu.Unlock()
	if !closed || rootNow != "" || itemCount != 0 {
		t.Fatalf("cleanup state closed=%v root=%q items=%d", closed, rootNow, itemCount)
	}
	if _, statErr := os.Stat(oldRoot); !os.IsNotExist(statErr) {
		t.Fatalf("staging root still exists after cleanup: %v", statErr)
	}

	if _, err, pending := a.EnsureDragOut([]remote.Entry{entry}, nil); err == nil || pending {
		t.Fatalf("EnsureDragOut after cleanup = err %v pending %v, want error", err, pending)
	}
	item := &dragStageItem{
		key:       "closed",
		entry:     entry,
		localPath: filepath.Join(oldRoot, "f999", "closed.txt"),
		done:      make(chan struct{}),
	}
	if err := a.stageDragFile(context.Background(), fsys, item); err == nil {
		t.Fatal("stageDragFile after cleanup unexpectedly succeeded")
	}
	if _, statErr := os.Stat(oldRoot); !os.IsNotExist(statErr) {
		t.Fatalf("stageDragFile recreated staging root after cleanup: %v", statErr)
	}
}

func TestUniqueStagedLocalNamesResolvesCollisions(t *testing.T) {
	entries := []remote.Entry{
		{Name: "README.txt"},
		{Name: "readme.txt"},
		{Name: "README.TXT"},
		{Name: "a:b?.log"},
		{Name: "a_b_.log"},
		{Name: ".gitignore"},
		{Name: ".GITIGNORE"},
		{Name: "CON"},
		{Name: "con"},
	}
	got := uniqueStagedLocalNames(entries)
	want := []string{
		"README.txt",
		"readme (2).txt",
		"README (3).TXT",
		"a_b_.log",
		"a_b_ (2).log",
		".gitignore",
		".GITIGNORE (2)",
		"_CON",
		"_con (2)",
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("uniqueStagedLocalNames[%d] = %q, want %q (all=%v)", i, got[i], want[i], got)
		}
	}
}

func TestCachedDragOutAndPrepareDragStream(t *testing.T) {
	home := "/home/tester"
	mod := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)
	dataA := bytes.Repeat([]byte("virtual-stream-A-"), 5000)
	dataB := []byte("small-B")
	pathA := home + "/a.bin"
	pathB := home + "/b.txt"
	dirPath := home + "/folder"
	fsys := newFakeFS(home)
	fsys.setFile(pathA, dataA)
	fsys.setFile(pathB, dataB)
	fsys.setDir(home, fileEntry(pathA, dataA, mod), fileEntry(pathB, dataB, mod), dirEntry(dirPath, mod))
	env := newTestEnv(t, fsys)
	a := env.app
	env.connectOK()

	entryA := fileEntry(pathA, dataA, mod)
	entryB := fileEntry(pathB, dataB, mod)
	if _, ok := a.CachedDragOut([]remote.Entry{entryA}); ok {
		t.Fatal("uncached file reported cached")
	}
	if _, err := a.PrepareDragStream(nil); err == nil {
		t.Fatal("empty PrepareDragStream should fail")
	}
	if _, err := a.PrepareDragStream([]remote.Entry{dirEntry(dirPath, mod)}); err == nil {
		t.Fatal("directory PrepareDragStream should fail")
	}

	batch, err := a.PrepareDragStream([]remote.Entry{entryA, entryB})
	if err != nil {
		t.Fatalf("PrepareDragStream: %v", err)
	}
	// Stream A with small reads (simulating IStream::Read chunks) — must read
	// exact bytes and keep SFTP ReadAt buffered/minimal.
	rc, err := batch.OpenFile(context.Background(), 0)
	if err != nil {
		t.Fatalf("OpenFile(0): %v", err)
	}
	var outA bytes.Buffer
	chunk := make([]byte, 4096)
	for {
		n, rerr := rc.Read(chunk)
		if n > 0 {
			outA.Write(chunk[:n])
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			t.Fatalf("Read(0): %v", rerr)
		}
	}
	_ = rc.Close()
	if !bytes.Equal(outA.Bytes(), dataA) {
		t.Fatalf("stream A mismatch: got %d bytes, want %d", outA.Len(), len(dataA))
	}

	// Size change detected at EOF.
	fsys.setFile(pathB, append([]byte(nil), dataB...))
	changed := entryB
	changed.Size = entryB.Size + 5
	batchChanged, err := a.PrepareDragStream([]remote.Entry{changed})
	if err != nil {
		t.Fatalf("PrepareDragStream changed: %v", err)
	}
	rcChanged, err := batchChanged.OpenFile(context.Background(), 0)
	if err != nil {
		t.Fatalf("OpenFile changed: %v", err)
	}
	if _, rerr := io.ReadAll(rcChanged); rerr == nil {
		t.Fatal("expected size-change error on EOF")
	}
	_ = rcChanged.Close()

	// Cancel aborts stream read.
	entered := make(chan struct{}, 1)
	fsys.setReaderHook(pathA, func(ctx context.Context, r *fakeReader, p []byte, off int64) (int, error) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-ctx.Done()
		return 0, ctx.Err()
	})
	cctx, ccancel := context.WithCancel(context.Background())
	rcCancel, err := batch.OpenFile(cctx, 0)
	if err != nil {
		t.Fatalf("OpenFile cancel: %v", err)
	}
	errCh := make(chan error, 1)
	go func() {
		_, rerr := rcCancel.Read(make([]byte, 128))
		errCh <- rerr
	}()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for reader hook")
	}
	ccancel()
	select {
	case rerr := <-errCh:
		if rerr == nil {
			t.Fatal("expected canceled error from Read")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("canceled stream Read did not return")
	}
	_ = rcCancel.Close()

	// ReportError ignores cancellation and reports non-cancel error once.
	batch.ReportError(0, context.Canceled)
	env.pumpUntil("no notice for canceled", func() bool { return env.sched.pendingCount() == 0 })
	if n := a.Notice.Peek(); n != nil {
		t.Fatalf("unexpected notice for canceled error: %#v", n)
	}
	batch.ReportError(0, io.ErrUnexpectedEOF)
	batch.ReportError(1, io.ErrClosedPipe)
	env.pumpUntil("warning notice posted once", func() bool {
		n := a.Notice.Peek()
		return n != nil && n.Title == "拖出文件失败"
	})
	firstSeq := a.Notice.Peek().Seq
	env.pumpUntil("second ReportError drained", func() bool { return env.sched.pendingCount() == 0 })
	if a.Notice.Peek().Seq != firstSeq {
		t.Fatalf("ReportError spammed multiple notices: %d -> %d", firstSeq, a.Notice.Peek().Seq)
	}
}

func TestStartCopyFilesProgressCancelCachedAndTeardown(t *testing.T) {
	home := "/home/tester"
	mod := time.Date(2026, 12, 3, 10, 0, 0, 0, time.UTC)
	data := bytes.Repeat([]byte("copy-files-data-"), 4000)
	filePath := home + "/report.bin"
	fsys := newFakeFS(home)
	fsys.setFile(filePath, data)
	fsys.setDir(home, fileEntry(filePath, data, mod))
	env := newTestEnv(t, fsys)
	a := env.app
	env.connectOK()
	entry := fileEntry(filePath, data, mod)

	// Start a slow copy and cancel it cleanly.
	entered := make(chan struct{}, 1)
	fsys.setReaderHook(filePath, func(ctx context.Context, r *fakeReader, p []byte, off int64) (int, error) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-ctx.Done()
		return 0, ctx.Err()
	})
	var cancelErr error
	cancelDone := 0
	if err := a.StartCopyFiles([]remote.Entry{entry}, func(files []DragOutFile, err error) {
		cancelErr = err
		cancelDone++
	}); err != nil {
		t.Fatalf("StartCopyFiles(slow): %v", err)
	}
	if dc := a.DragCopy.Peek(); dc == nil || dc.Ready || dc.Count != 1 {
		t.Fatalf("DragCopy initial state = %#v", dc)
	}
	env.pumpUntil("copy read entered", func() bool {
		select {
		case <-entered:
			return true
		default:
			return false
		}
	})
	a.CancelCopyFiles()
	env.pumpUntil("copy canceled callback", func() bool { return cancelDone == 1 })
	if cancelErr == nil {
		t.Fatal("expected canceled error")
	}
	if a.DragCopy.Peek() != nil {
		t.Fatalf("DragCopy not cleared after cancel: %#v", a.DragCopy.Peek())
	}

	// Remove hook and copy to completion.
	fsys.setReaderHook(filePath, nil)
	var readyFiles []DragOutFile
	readyDone := 0
	if err := a.StartCopyFiles([]remote.Entry{entry}, func(files []DragOutFile, err error) {
		if err != nil {
			t.Errorf("StartCopyFiles unexpected error: %v", err)
		}
		readyFiles = files
		readyDone++
	}); err != nil {
		t.Fatalf("StartCopyFiles(ok): %v", err)
	}
	env.pumpUntil("copy finished", func() bool { return readyDone == 1 })
	if len(readyFiles) != 1 {
		t.Fatalf("readyFiles = %v", readyFiles)
	}
	if dc := a.DragCopy.Peek(); dc == nil || !dc.Ready || len(dc.Files) != 1 {
		t.Fatalf("DragCopy ready state = %#v", dc)
	}
	if cached, ok := a.CachedDragOut([]remote.Entry{entry}); !ok || len(cached) != 1 || cached[0].LocalPath != readyFiles[0].LocalPath {
		t.Fatalf("CachedDragOut after copy = %v, %v", cached, ok)
	}

	// Dismissing the ready chip clears DragCopy while keeping the cached file.
	a.ClearCopyFiles()
	if a.DragCopy.Peek() != nil {
		t.Fatal("ClearCopyFiles did not clear ready DragCopy")
	}
	if cached, ok := a.CachedDragOut([]remote.Entry{entry}); !ok || len(cached) != 1 {
		t.Fatalf("ClearCopyFiles dropped cached file: %v, %v", cached, ok)
	}

	// Calling StartCopyFiles on a cached file completes synchronously.
	syncDone := 0
	if err := a.StartCopyFiles([]remote.Entry{entry}, func(files []DragOutFile, err error) {
		syncDone++
		if err != nil || len(files) != 1 {
			t.Errorf("sync cached StartCopyFiles = %v, %v", files, err)
		}
	}); err != nil {
		t.Fatalf("cached StartCopyFiles: %v", err)
	}
	if syncDone != 1 {
		t.Fatalf("cached StartCopyFiles did not invoke onReady synchronously")
	}
	// Disconnect clears DragCopy.
	a.Disconnect()
	if a.DragCopy.Peek() != nil {
		t.Fatal("Disconnect did not clear DragCopy")
	}
}
