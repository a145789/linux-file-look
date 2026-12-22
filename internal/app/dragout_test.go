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
