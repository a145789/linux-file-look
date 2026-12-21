package app

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"linux-file-look/internal/remote"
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

	// A disconnect while staging surfaces a canceled/failed callback and the
	// staged item is dropped so a later attempt after reconnect can retry.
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
	env.pumpUntil("staging canceled callback", func() bool { return disconnectDone == 1 })
	if gotErr == nil || len(gotFiles) != 0 {
		t.Fatalf("canceled staging callback = %v, %v", gotFiles, gotErr)
	}
}

func TestStagedLocalNameSanitizesWindowsNames(t *testing.T) {
	cases := []struct{ in, want string }{
		{"photo.png", "photo.png"},
		{"a:b*c?.txt", "a_b_c_.txt"},
		{"trailing. ", "trailing"},
		{"CON", "_CON"},
		{"con.txt", "_con.txt"},
		{"..", "file"},
		{"", "file"},
	}
	for _, tc := range cases {
		if got := stagedLocalName(tc.in); got != tc.want {
			t.Errorf("stagedLocalName(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
