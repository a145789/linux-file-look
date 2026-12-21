package app

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"linux-file-look/internal/remote"
)

type readCallRecord struct {
	off int64
	n   int
}

// TestDownloadUsesLargeBoundedChunkAndMonotonicProgress verifies that a
// multi-chunk download issues 1 MiB ReadAt requests (within the 512 KiB-1 MiB
// budget), clamps the final known tail, and reports progress monotonically
// under the independent 100 ms / 1 MiB throttle.
func TestDownloadUsesLargeBoundedChunkAndMonotonicProgress(t *testing.T) {
	if downloadReadChunk < 512<<10 || downloadReadChunk > 1<<20 {
		t.Fatalf("downloadReadChunk = %d, want within 512 KiB..1 MiB", downloadReadChunk)
	}
	home := "/home/alice"
	mod := time.Date(2026, 12, 1, 8, 0, 0, 0, time.UTC)
	srcPath := home + "/large.bin"
	const tail = 100
	total := int64(3*downloadReadChunk + tail)
	data := make([]byte, total)
	for i := range data {
		data[i] = byte(i*7 + i/251)
	}
	fsys := newFakeFS(home)
	fsys.setFile(srcPath, data)
	fsys.setDir(home, fileEntry(srcPath, data, mod))

	var mu sync.Mutex
	var calls []readCallRecord
	fsys.setReaderHook(srcPath, func(ctx context.Context, r *fakeReader, p []byte, off int64) (int, error) {
		mu.Lock()
		calls = append(calls, readCallRecord{off: off, n: len(p)})
		mu.Unlock()
		return readAtBytes(r.data, p, off)
	})
	env := newTestEnv(t, fsys)
	a := env.app
	env.connectOK()
	a.Selected.Replace(srcPath)
	dest := filepath.Join(t.TempDir(), "large.out")
	part := dest + ".part"

	if err := a.StartDownload(dest); err != nil {
		t.Fatalf("StartDownload: %v", err)
	}

	// Drive UI closures one at a time so every observed Written value can be
	// checked for monotonicity.
	var progress []int64
	var lastWritten int64
	deadline := time.Now().Add(defaultWait)
	for {
		for env.sched.runOne() {
			if d := a.Download.Peek(); d != nil {
				if d.Written < lastWritten {
					t.Fatalf("download progress went backwards: %d -> %d", lastWritten, d.Written)
				}
				lastWritten = d.Written
				if len(progress) == 0 || progress[len(progress)-1] != d.Written {
					progress = append(progress, d.Written)
				}
			}
		}
		n := a.Notice.Peek()
		if a.Download.Peek() == nil && n != nil && n.Kind == NoticeSuccess && n.Description == "已保存到 "+dest {
			break
		}
		if banner := a.Banner.Peek(); banner != nil && banner.Kind == BannerError {
			t.Fatalf("download failed: %s", banner.Message)
		}
		if time.Now().After(deadline) {
			t.Fatalf("download timed out (state=%+v banner=%+v)", a.Download.Peek(), a.Banner.Peek())
		}
		time.Sleep(time.Millisecond)
	}

	got, err := os.ReadFile(dest)
	if err != nil {
		t.Fatalf("read downloaded file: %v", err)
	}
	if !bytes.Equal(got, data) {
		t.Fatalf("downloaded content mismatch: got %d bytes, want %d", len(got), len(data))
	}
	if pathExists(part) {
		t.Fatal(".part remains after successful download")
	}
	if !fsys.allReadersClosed() {
		t.Fatal("remote reader remains open after download")
	}

	mu.Lock()
	recorded := append([]readCallRecord(nil), calls...)
	mu.Unlock()
	// Pipelined reads are issued concurrently, so record order is scheduling
	// dependent; sort by offset to verify the planned read sequence.
	sort.Slice(recorded, func(i, j int) bool { return recorded[i].off < recorded[j].off })
	if len(recorded) < 5 {
		t.Fatalf("ReadAt calls = %+v, want initial read, full chunks, tail and probe", recorded)
	}
	if recorded[0].off != 0 || recorded[0].n != downloadInitialChunk {
		t.Fatalf("first ReadAt = %+v, want small initial read at 0 len %d", recorded[0], downloadInitialChunk)
	}
	last := recorded[len(recorded)-1]
	if last.off != total || last.n != downloadTailProbe {
		t.Fatalf("last ReadAt = %+v, want tail probe at %d len %d", last, total, downloadTailProbe)
	}
	var covered int64
	for i, rec := range recorded {
		if rec.n > downloadReadChunk {
			t.Fatalf("ReadAt #%d requested %d bytes > bounded chunk %d", i, rec.n, downloadReadChunk)
		}
		if rec.off < 0 || rec.off > total {
			t.Fatalf("ReadAt #%d offset = %d, outside [0,%d]", i, rec.off, total)
		}
		if rec.off < total {
			if rec.off != covered {
				t.Fatalf("data ReadAt #%d offset = %d, want %d (all=%+v)", i, rec.off, covered, recorded)
			}
			covered += int64(rec.n)
			if covered > total {
				t.Fatalf("data reads covered %d bytes, want %d", covered, total)
			}
		}
	}
	if covered != total {
		t.Fatalf("data reads covered %d bytes, want %d", covered, total)
	}

	// Progress must be monotonic and throttle at the independent 100 ms /
	// 1 MiB budget rather than posting once per sub-block.
	if len(progress) < 2 {
		t.Fatalf("progress updates = %v, want multiple throttled updates", progress)
	}
	for i := 1; i < len(progress); i++ {
		if progress[i] < progress[i-1] {
			t.Fatalf("progress sequence not monotonic: %v", progress)
		}
	}
	if progress[0] != downloadInitialChunk {
		t.Fatalf("first posted progress = %d, want first read size %d (all=%v)", progress[0], downloadInitialChunk, progress)
	}
	if lastProgress := progress[len(progress)-1]; lastProgress <= 0 || lastProgress > total {
		t.Fatalf("last posted progress = %d, want within (0,%d] (all=%v)", lastProgress, total, progress)
	}
	if len(progress) > 6 {
		t.Fatalf("progress updates = %d (%v), want throttled (about one per MiB)", len(progress), progress)
	}
}

func TestDownloadShortReadsAreRetriedAndCompleted(t *testing.T) {
	home := "/home/alice"
	mod := time.Date(2026, 12, 2, 8, 0, 0, 0, time.UTC)
	srcPath := home + "/short.bin"
	total := downloadReadChunk + 5000
	data := make([]byte, total)
	for i := range data {
		data[i] = byte(i*13 + 5)
	}
	fsys := newFakeFS(home)
	fsys.setFile(srcPath, data)
	fsys.setDir(home, fileEntry(srcPath, data, mod))

	var mu sync.Mutex
	callCount := 0
	maxLen := 0
	fsys.setReaderHook(srcPath, func(ctx context.Context, r *fakeReader, p []byte, off int64) (int, error) {
		mu.Lock()
		callCount++
		if len(p) > maxLen {
			maxLen = len(p)
		}
		mu.Unlock()
		if off >= int64(len(r.data)) {
			return 0, io.EOF
		}
		n := len(p)
		if n > 1000 {
			n = 1000 // legitimate short read with no error
		}
		if rem := int64(len(r.data)) - off; int64(n) > rem {
			n = int(rem)
		}
		copy(p[:n], r.data[off:off+int64(n)])
		return n, nil
	})
	env := newTestEnv(t, fsys)
	a := env.app
	env.connectOK()
	a.Selected.Replace(srcPath)
	dest := filepath.Join(t.TempDir(), "short.out")
	if err := a.StartDownload(dest); err != nil {
		t.Fatalf("StartDownload: %v", err)
	}
	notice := downloadWaitNotice(env, NoticeSuccess, "short-read download completion")
	if notice.Description != "已保存到 "+dest {
		t.Fatalf("completion notice = %#v", notice)
	}
	got, err := os.ReadFile(dest)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("short-read output mismatch: len=%d err=%v want=%d", len(got), err, len(data))
	}
	if pathExists(dest + ".part") {
		t.Fatal(".part remains after short-read completion")
	}
	mu.Lock()
	defer mu.Unlock()
	if callCount <= 2 {
		t.Fatalf("short-read hook calls = %d, want repeated reads", callCount)
	}
	if maxLen > downloadReadChunk {
		t.Fatalf("max ReadAt request = %d, want <= %d", maxLen, downloadReadChunk)
	}
}

func TestDownloadZeroProgressFailsCleanly(t *testing.T) {
	home := "/home/alice"
	mod := time.Date(2026, 12, 3, 8, 0, 0, 0, time.UTC)
	srcPath := home + "/stuck.bin"
	data := bytes.Repeat([]byte("z"), 4096)
	fsys := newFakeFS(home)
	fsys.setFile(srcPath, data)
	fsys.setDir(home, fileEntry(srcPath, data, mod))
	fsys.setReaderHook(srcPath, func(ctx context.Context, r *fakeReader, p []byte, off int64) (int, error) {
		return 0, nil // zero progress with no error
	})
	env := newTestEnv(t, fsys)
	a := env.app
	env.connectOK()
	a.Selected.Replace(srcPath)
	dest := filepath.Join(t.TempDir(), "stuck.out")
	part := dest + ".part"
	const original = "KEEP ON ZERO PROGRESS"
	if err := os.WriteFile(dest, []byte(original), 0o600); err != nil {
		t.Fatalf("write dest: %v", err)
	}
	if err := a.StartDownload(dest); err != nil {
		t.Fatalf("StartDownload: %v", err)
	}
	banner := downloadWaitFinished(env, BannerError, "zero-progress failure")
	if !bytes.Contains([]byte(banner.Message), []byte("下载失败：")) {
		t.Fatalf("zero-progress banner = %#v", banner)
	}
	if pathExists(part) {
		t.Fatal(".part remains after zero-progress failure")
	}
	if got := fileText(t, dest); got != original {
		t.Fatalf("destination damaged by zero-progress failure: %q", got)
	}
	if !fsys.allReadersClosed() || a.Phase.Peek() != PhaseConnected || a.Download.Peek() != nil || !a.CanDownload() {
		t.Fatalf("state after zero progress: closed=%v phase=%v download=%#v canDownload=%v",
			fsys.allReadersClosed(), a.Phase.Peek(), a.Download.Peek(), a.CanDownload())
	}
}

func TestDownloadPipelinesTwoBoundedReads(t *testing.T) {
	home := "/home/alice"
	mod := time.Date(2026, 12, 5, 8, 0, 0, 0, time.UTC)
	srcPath := home + "/pipelined.bin"
	total := int64(3*downloadReadChunk + 123)
	data := make([]byte, total)
	for i := range data {
		data[i] = byte(i*17 + 3)
	}
	fsys := newFakeFS(home)
	fsys.setFile(srcPath, data)
	fsys.setDir(home, fileEntry(srcPath, data, mod))

	var active, maxActive atomic.Int32
	bothInFlight := make(chan struct{})
	var barrierOnce sync.Once
	fsys.setReaderHook(srcPath, func(ctx context.Context, r *fakeReader, p []byte, off int64) (int, error) {
		cur := active.Add(1)
		for {
			prev := maxActive.Load()
			if cur <= prev || maxActive.CompareAndSwap(prev, cur) {
				break
			}
		}
		if cur >= 2 {
			barrierOnce.Do(func() { close(bothInFlight) })
		}
		// The first read is issued alone; the next two reads are pipelined.
		// Only those wait at the barrier so a non-pipelined implementation
		// fails after the bounded timeout instead of hanging.
		if off > 0 && off < 2*downloadReadChunk {
			select {
			case <-bothInFlight:
			case <-time.After(2 * time.Second):
			case <-ctx.Done():
				active.Add(-1)
				return 0, ctx.Err()
			}
		}
		n, err := readAtBytes(r.data, p, off)
		active.Add(-1)
		return n, err
	})
	env := newTestEnv(t, fsys)
	a := env.app
	env.connectOK()
	a.Selected.Replace(srcPath)
	dest := filepath.Join(t.TempDir(), "pipelined.out")
	if err := a.StartDownload(dest); err != nil {
		t.Fatalf("StartDownload: %v", err)
	}
	notice := downloadWaitNotice(env, NoticeSuccess, "pipelined download completion")
	if notice.Description != "已保存到 "+dest {
		t.Fatalf("completion notice = %#v", notice)
	}
	got, err := os.ReadFile(dest)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("pipelined output mismatch: len=%d err=%v want=%d", len(got), err, len(data))
	}
	if pathExists(dest + ".part") {
		t.Fatal(".part remains after pipelined download")
	}
	if got := maxActive.Load(); got != 2 {
		t.Fatalf("max concurrent ReadAt calls = %d, want 2 (bounded pipeline)", got)
	}
	if got := active.Load(); got != 0 {
		t.Fatalf("active reads after completion = %d, want 0", got)
	}
	if !fsys.allReadersClosed() {
		t.Fatal("reader remains open after pipelined download")
	}
}

func TestDownloadWrappedEOFIsNotNormalEOF(t *testing.T) {
	home := "/home/alice"
	mod := time.Date(2026, 12, 4, 8, 0, 0, 0, time.UTC)

	cases := []struct {
		name      string
		listedLen int64
	}{
		{"known size", int64(downloadReadChunk + 100)},
		{"unknown size", -1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			srcPath := home + "/lost.bin"
			data := bytes.Repeat([]byte("L"), downloadReadChunk+100)
			fsys := newFakeFS(home)
			fsys.setFile(srcPath, data)
			fsys.setDir(home, fileEntryWithSize(srcPath, tc.listedLen, mod))
			wrapped := remote.Wrap(remote.KindDisconnected, "read", fmt.Errorf("ssh: connection lost: %w", io.EOF))
			fsys.setReaderHook(srcPath, func(ctx context.Context, r *fakeReader, p []byte, off int64) (int, error) {
				if off == 0 {
					return readAtBytes(r.data, p, off)
				}
				return 0, wrapped
			})
			env := newTestEnv(t, fsys)
			a := env.app
			env.connectOK()
			a.Selected.Replace(srcPath)
			dest := filepath.Join(t.TempDir(), "lost.out")
			part := dest + ".part"
			const original = "KEEP ON WRAPPED EOF"
			if err := os.WriteFile(dest, []byte(original), 0o600); err != nil {
				t.Fatalf("write dest: %v", err)
			}
			if err := a.StartDownload(dest); err != nil {
				t.Fatalf("StartDownload: %v", err)
			}
			env.pumpUntil("wrapped EOF disconnect", func() bool {
				b := a.Banner.Peek()
				return a.Phase.Peek() == PhaseDisconnected && b != nil && b.Kind == BannerDisconnected && a.Download.Peek() == nil
			})
			a.background.Wait()
			env.pumpUntil("stale callbacks drained", func() bool { return env.sched.pendingCount() == 0 })
			if pathExists(part) {
				t.Fatal(".part remains after wrapped EOF disconnect")
			}
			if got := fileText(t, dest); got != original {
				t.Fatalf("destination modified by wrapped EOF failure: %q", got)
			}
			if !fsys.allReadersClosed() {
				t.Fatal("reader remains open after wrapped EOF failure")
			}
			n := a.Notice.Peek()
			if n != nil && n.Kind == NoticeSuccess {
				t.Fatalf("wrapped EOF was reported as a successful download: %#v", n)
			}
		})
	}
}
