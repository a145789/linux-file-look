package app

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"linux-file-look/internal/remote"
	"linux-file-look/internal/remote/sftpfs"
)

func downloadWaitFinished(env *testEnv, kind BannerKind, desc string) *Banner {
	env.t.Helper()
	env.pumpUntil(desc, func() bool {
		b := env.app.Banner.Peek()
		return env.app.Download.Peek() == nil && b != nil && b.Kind == kind
	})
	return env.app.Banner.Peek()
}

func downloadWaitNotice(env *testEnv, kind NoticeKind, desc string) *Notice {
	env.t.Helper()
	env.pumpUntil(desc, func() bool {
		n := env.app.Notice.Peek()
		return env.app.Download.Peek() == nil && n != nil && n.Kind == kind
	})
	return env.app.Notice.Peek()
}

func TestStartDownloadGuards(t *testing.T) {
	home := "/home/alice"
	mod := time.Date(2026, 11, 1, 8, 0, 0, 0, time.UTC)
	aPath := home + "/a.bin"
	bPath := home + "/b.bin"
	dirPath := home + "/docs"
	linkPath := home + "/link.bin"
	fifoPath := home + "/fifo"
	aData, bData := []byte("aaa"), []byte("bbb")
	fsys := newFakeFS(home)
	fsys.setFile(aPath, aData)
	fsys.setFile(bPath, bData)
	fsys.setDir(home,
		fileEntry(aPath, aData, mod),
		fileEntry(bPath, bData, mod),
		dirEntry(dirPath, mod),
		symlinkEntry(linkPath, mod),
		remote.Entry{Path: fifoPath, Name: "fifo", ModTime: mod, Mode: fs.ModeNamedPipe | 0o600, Type: "other"},
	)
	env := newTestEnv(t, fsys)
	a := env.app
	outDir := t.TempDir()

	// Disconnected state.
	dest := filepath.Join(outDir, "disconnected.bin")
	if a.CanDownload() {
		t.Fatal("CanDownload true while disconnected")
	}
	if _, ok := a.DownloadCandidate(); ok {
		t.Fatal("DownloadCandidate found file while disconnected")
	}
	if err := a.StartDownload(dest); err == nil || !strings.Contains(err.Error(), "未连接") {
		t.Fatalf("StartDownload while disconnected error = %v", err)
	}
	b := a.Banner.Peek()
	if b == nil || b.Kind != BannerError || b.Message != "当前未连接，无法下载。" || b.Action != ActionNone {
		t.Fatalf("disconnected download banner = %#v", b)
	}
	if pathExists(dest) || pathExists(dest+".part") {
		t.Fatal("disconnected download created local files")
	}

	env.connectOK()
	if a.Banner.Peek() != nil {
		t.Fatalf("connect did not clear prior error banner: %#v", a.Banner.Peek())
	}

	// No selection.
	dest = filepath.Join(outDir, "none.bin")
	if a.CanDownload() {
		t.Fatal("CanDownload true without selection")
	}
	if _, ok := a.DownloadCandidate(); ok {
		t.Fatal("DownloadCandidate found unselected file")
	}
	if err := a.StartDownload(dest); err == nil || !strings.Contains(err.Error(), "只选择一个普通文件") {
		t.Fatalf("no-selection StartDownload error = %v", err)
	}
	b = a.Banner.Peek()
	if b == nil || b.Kind != BannerError || !strings.Contains(b.Message, "请只选择一个普通文件再下载") {
		t.Fatalf("no-selection banner = %#v", b)
	}
	if pathExists(dest) || pathExists(dest+".part") {
		t.Fatal("no-selection download created local files")
	}

	nonOrdinary := []struct {
		name string
		keys []string
	}{
		{"multiple files", []string{aPath, bPath}},
		{"directory", []string{dirPath}},
		{"symlink", []string{linkPath}},
		{"special fifo", []string{fifoPath}},
	}
	for _, tc := range nonOrdinary {
		t.Run(tc.name, func(t *testing.T) {
			a.Selected.Replace(tc.keys...)
			wantCanDownload := tc.name == "multiple files"
			if a.CanDownload() != wantCanDownload {
				t.Fatalf("CanDownload = %v for %s selection, want %v", a.CanDownload(), tc.name, wantCanDownload)
			}
			if _, ok := a.DownloadCandidate(); ok {
				t.Fatalf("DownloadCandidate returned entry for %s selection", tc.name)
			}
			dest := filepath.Join(outDir, strings.ReplaceAll(tc.name, " ", "-")+".bin")
			if err := a.StartDownload(dest); err == nil {
				t.Fatalf("StartDownload accepted %s selection", tc.name)
			}
			b := a.Banner.Peek()
			want := "只能下载单个普通文件。"
			if tc.name == "multiple files" {
				want = "请只选择一个普通文件再下载。"
			}
			if b == nil || b.Kind != BannerError || b.Message != want || a.Download.Peek() != nil {
				t.Fatalf("banner/download for %s = %#v / %#v", tc.name, b, a.Download.Peek())
			}
			if pathExists(dest) || pathExists(dest+".part") {
				t.Fatalf("%s download created local files", tc.name)
			}
		})
	}

	a.Selected.Replace(aPath)
	candidate, ok := a.DownloadCandidate()
	if !ok || candidate.Path != aPath || candidate.Name != "a.bin" {
		t.Fatalf("DownloadCandidate for single ordinary = (%+v,%v)", candidate, ok)
	}
	if !a.CanDownload() {
		t.Fatal("CanDownload false for single selected ordinary file")
	}

	// Invalid destination string.
	if err := a.StartDownload(""); err == nil || !strings.Contains(err.Error(), "保存路径无效") {
		t.Fatalf("empty destination error = %v", err)
	}
	if b := a.Banner.Peek(); b == nil || !strings.Contains(b.Message, "保存路径无效") || a.Download.Peek() != nil {
		t.Fatalf("empty destination state = banner:%#v download:%#v", b, a.Download.Peek())
	}

	// Uncreatable part file (parent directory missing): clean synchronous error.
	badDest := filepath.Join(env.dir, "no-such-parent", "out.bin")
	if err := a.StartDownload(badDest); err == nil {
		t.Fatal("StartDownload with missing parent succeeded")
	}
	b = a.Banner.Peek()
	if b == nil || b.Kind != BannerError || !strings.Contains(b.Message, "无法创建本地文件：") {
		t.Fatalf("missing-parent banner = %#v", b)
	}
	if a.Download.Peek() != nil {
		t.Fatalf("failed StartDownload still set active download: %#v", a.Download.Peek())
	}
	if pathExists(badDest) || pathExists(badDest+".part") {
		t.Fatal("missing-parent attempt left files behind")
	}
	if !a.CanDownload() {
		t.Fatal("failed local start should leave the single-file selection downloadable")
	}
}

func TestStartDownloadSuccessAndProgressThrottle(t *testing.T) {
	home := "/home/alice"
	mod := time.Date(2026, 11, 2, 8, 0, 0, 0, time.UTC)
	srcPath := home + "/big.dat"
	data := bytes.Repeat([]byte("0123456789abcdef"), (4<<20)/16)
	fsys := newFakeFS(home)
	fsys.setFile(srcPath, data)
	fsys.setDir(home, fileEntry(srcPath, data, mod))
	env := newTestEnv(t, fsys)
	a := env.app
	env.connectOK()
	a.Selected.Replace(srcPath)
	dest := filepath.Join(t.TempDir(), "saved.dat")
	part := dest + ".part"
	postedBefore := env.sched.postedCount()

	if err := a.StartDownload(dest); err != nil {
		t.Fatalf("StartDownload: %v", err)
	}
	d := a.Download.Peek()
	if d == nil || d.Name != "big.dat" || d.Dest != dest || d.Written != 0 || d.Total != int64(len(data)) || d.UnknownTotal || d.Canceling {
		t.Fatalf("initial DownloadState = %#v", d)
	}
	if a.CanDownload() {
		t.Fatal("CanDownload stayed true while a download was active")
	}

	notice := downloadWaitNotice(env, NoticeSuccess, "successful download completion")
	if notice.Title != "下载完成" || notice.Description != "已保存到 "+dest {
		t.Fatalf("success notice = %#v", notice)
	}
	if banner := a.Banner.Peek(); banner != nil {
		t.Fatalf("download completion raised a top banner: %#v", banner)
	}
	if got := fileText(t, dest); len(got) != len(data) || !bytes.Equal([]byte(got), data) {
		t.Fatalf("downloaded file differs: got %d bytes, want %d", len(got), len(data))
	}
	if pathExists(part) {
		t.Fatal(".part file remains after successful rename")
	}
	if fsys.openCount(srcPath) != 1 {
		t.Fatalf("remote Open count = %d, want 1", fsys.openCount(srcPath))
	}
	if !fsys.allReadersClosed() {
		t.Fatal("remote reader remains open after successful download")
	}
	if !a.CanDownload() {
		t.Fatal("CanDownload should be available again after completion")
	}

	// A 4 MiB file is read in downloadReadChunk-sized chunks. Progress posts
	// stay throttled by the independent 100 ms / 1 MiB budget, so the app
	// must not post one UI update per read chunk or per old 64 KiB block.
	posts := env.sched.postedCount() - postedBefore
	const chunks = (4 << 20) / downloadReadChunk
	maxProgress := int((4<<20 + downloadProgressBytes - 1) / downloadProgressBytes)
	if posts > maxProgress+2 || posts >= 20 {
		t.Fatalf("download posted %d UI callbacks for %d read chunks, want throttled progress (<= %d)", posts, chunks, maxProgress+2)
	}
	if len(data) <= downloadReadChunk {
		t.Fatal("test fixture must be larger than one read chunk")
	}
}

func TestDownloadCancelPreservesExistingTargetAndKeepsUIResponsive(t *testing.T) {
	home := "/home/alice"
	docs := home + "/docs"
	bigPath := home + "/big.bin"
	otherPath := home + "/other.txt"
	innerPath := docs + "/inner.txt"
	mod := time.Date(2026, 11, 3, 8, 0, 0, 0, time.UTC)
	bigData := bytes.Repeat([]byte("B"), downloadReadChunk+64*1024)
	otherData := []byte("other preview while downloading")
	innerData := []byte("inside docs")
	fsys := newFakeFS(home)
	fsys.setFile(bigPath, bigData)
	fsys.setFile(otherPath, otherData)
	fsys.setFile(innerPath, innerData)
	fsys.setDir(home,
		dirEntry(docs, mod),
		fileEntry(bigPath, bigData, mod),
		fileEntry(otherPath, otherData, mod),
	)
	fsys.setDir(docs, fileEntry(innerPath, innerData, mod))

	secondRead := make(chan struct{})
	var secondOnce sync.Once
	fsys.setReaderHook(bigPath, func(ctx context.Context, r *fakeReader, p []byte, off int64) (int, error) {
		if off > 0 {
			closeChannelOnce(secondRead, &secondOnce)
			<-ctx.Done()
			return 0, ctx.Err()
		}
		return readAtBytes(r.data, p, off)
	})
	env := newTestEnv(t, fsys)
	a := env.app
	env.connectOK()
	a.Selected.Replace(bigPath)

	dest := filepath.Join(t.TempDir(), "existing.bin")
	part := dest + ".part"
	const original = "ORIGINAL TARGET MUST SURVIVE"
	if err := os.WriteFile(dest, []byte(original), 0o600); err != nil {
		t.Fatalf("write existing destination: %v", err)
	}
	if err := a.StartDownload(dest); err != nil {
		t.Fatalf("StartDownload: %v", err)
	}
	waitClosed(t, secondRead, "second remote read blocks")
	env.pumpUntil("first chunk progress", func() bool {
		d := a.Download.Peek()
		return d != nil && d.Written == downloadInitialChunk && d.Total == int64(len(bigData)) && !d.UnknownTotal && !d.Canceling
	})
	partData, err := os.ReadFile(part)
	if err != nil {
		t.Fatalf("read partial file while blocked: %v", err)
	}
	if len(partData) != downloadInitialChunk || !bytes.Equal(partData, bigData[:downloadInitialChunk]) {
		t.Fatalf("partial file has %d bytes, want first %d bytes", len(partData), downloadInitialChunk)
	}

	// Active download disables a second one without disturbing the first.
	if a.CanDownload() {
		t.Fatal("CanDownload true during active download")
	}
	if _, ok := a.DownloadCandidate(); ok {
		t.Fatal("DownloadCandidate returned true during active download")
	}
	otherDest := filepath.Join(t.TempDir(), "rejected.bin")
	if err := a.StartDownload(otherDest); err == nil || !strings.Contains(err.Error(), "已有下载任务") {
		t.Fatalf("second StartDownload error = %v", err)
	}
	if b := a.Banner.Peek(); b == nil || b.Kind != BannerError || !strings.Contains(b.Message, "已有下载任务正在进行") {
		t.Fatalf("active-download rejection banner = %#v", b)
	}
	if pathExists(otherDest) || pathExists(otherDest+".part") {
		t.Fatal("rejected second download created files")
	}
	if d := a.Download.Peek(); d == nil || d.Dest != dest || d.Written != downloadInitialChunk {
		t.Fatalf("rejected second start disturbed active state: %#v", d)
	}

	// The UI stays usable: open a viewer for another file, then navigate, all
	// while the first download remains blocked mid-stream.
	otherViewer := env.activateViewer(otherPath)
	m := env.waitViewer("viewer during active download", otherViewer, PreviewReady)
	if m.Name != "other.txt" || m.Text != string(otherData) || m.Kind != PreviewText {
		t.Fatalf("viewer during download = %+v", m)
	}
	if !otherViewer.CanDownload() {
		t.Fatal("other.txt viewer should allow downloading its ordinary file")
	}
	if d := a.Download.Peek(); d == nil || d.Dest != dest || d.Written != downloadInitialChunk || d.Canceling {
		t.Fatalf("opening a viewer disturbed active download: %#v", d)
	}

	if err := a.OpenAddress(docs); err != nil {
		t.Fatalf("OpenAddress during download: %v", err)
	}
	env.pumpUntil("navigation ready during active download", func() bool {
		return a.CurrentPath.Peek() == docs && a.NavPhase.Peek() == NavReady && len(a.Entries.Peek()) == 1
	})
	if a.Download.Peek() == nil || a.Download.Peek().Dest != dest {
		t.Fatalf("navigation cleared active download: %#v", a.Download.Peek())
	}
	if !pathExists(part) {
		t.Fatal("part file disappeared while download still active")
	}

	bannerBeforeCancel := a.Banner.Peek()
	a.CancelDownload()
	d := a.Download.Peek()
	if d == nil || !d.Canceling || d.Dest != dest || d.Written != downloadInitialChunk {
		t.Fatalf("DownloadState after CancelDownload = %#v, want active with Canceling=true", d)
	}
	notice := downloadWaitNotice(env, NoticeInfo, "canceled download cleanup")
	if notice.Title != "下载已取消" || notice.Description != "" {
		t.Fatalf("cancel notice = %#v", notice)
	}
	if banner := a.Banner.Peek(); banner != bannerBeforeCancel {
		t.Fatalf("download cancellation changed the top banner: %#v -> %#v", bannerBeforeCancel, banner)
	}
	if pathExists(part) {
		t.Fatal(".part file remains after cancellation")
	}
	if got := fileText(t, dest); got != original {
		t.Fatalf("existing destination changed after cancel: %q", got)
	}
	if !fsys.allReadersClosed() {
		t.Fatal("remote reader open after cancellation")
	}
	if a.Phase.Peek() != PhaseConnected || a.CurrentPath.Peek() != docs || a.NavPhase.Peek() != NavReady {
		t.Fatalf("cancel changed session/navigation: phase=%v path=%q nav=%v", a.Phase.Peek(), a.CurrentPath.Peek(), a.NavPhase.Peek())
	}
	if got := otherViewer.Preview.Peek(); got == nil || got.Phase != PreviewReady || got.Text != string(otherData) || a.Download.Peek() != nil {
		t.Fatalf("post-cancel state viewer=%#v download=%#v", got, a.Download.Peek())
	}

	// Calling cancel again after completion is harmless.
	noticeAfter := a.Notice.Peek()
	a.CancelDownload()
	if n := a.Notice.Peek(); n != noticeAfter {
		t.Fatalf("second CancelDownload changed final notice: %#v -> %#v", noticeAfter, n)
	}
	if a.Banner.Peek() != bannerBeforeCancel {
		t.Fatalf("second CancelDownload changed the top banner: %#v -> %#v", bannerBeforeCancel, a.Banner.Peek())
	}
}

func TestDownloadSizeMismatchAndRemoteOpenErrorsAreClean(t *testing.T) {
	home := "/home/alice"
	mod := time.Date(2026, 11, 4, 8, 0, 0, 0, time.UTC)

	mismatchCases := []struct {
		name      string
		data      []byte
		listedLen int64
		want      []string
	}{
		{"remote shorter than listed", []byte("short"), 5 + 10, []string{"下载失败：", "远程文件大小已变化", "期望 15", "实际读取 5"}},
		{"remote longer than listed", bytes.Repeat([]byte("L"), 100), 10, []string{"下载失败：", "远程文件大小已变化", "期望 10", "实际读取 100"}},
	}
	for _, tc := range mismatchCases {
		t.Run(tc.name, func(t *testing.T) {
			srcPath := home + "/changed.dat"
			fsys := newFakeFS(home)
			fsys.setFile(srcPath, tc.data)
			fsys.setDir(home, fileEntryWithSize(srcPath, tc.listedLen, mod))
			env := newTestEnv(t, fsys)
			a := env.app
			env.connectOK()
			a.Selected.Replace(srcPath)

			dest := filepath.Join(t.TempDir(), "kept.bin")
			part := dest + ".part"
			const original = "ORIGINAL CONTENT"
			if err := os.WriteFile(dest, []byte(original), 0o600); err != nil {
				t.Fatalf("write dest: %v", err)
			}
			if err := a.StartDownload(dest); err != nil {
				t.Fatalf("StartDownload: %v", err)
			}
			if d := a.Download.Peek(); d == nil || d.Total != tc.listedLen || d.UnknownTotal {
				t.Fatalf("initial DownloadState = %#v, want known total %d", d, tc.listedLen)
			}
			banner := downloadWaitFinished(env, BannerError, "size mismatch failure")
			if banner.Action != ActionNone || !containsAll(banner.Message, tc.want...) {
				t.Fatalf("mismatch banner = %#v, want substrings %v", banner, tc.want)
			}
			if pathExists(part) {
				t.Fatal(".part remains after size mismatch failure")
			}
			if got := fileText(t, dest); got != original {
				t.Fatalf("existing destination was damaged on mismatch: %q", got)
			}
			if !fsys.allReadersClosed() {
				t.Fatal("reader open after mismatch failure")
			}
			if a.Phase.Peek() != PhaseConnected || a.Download.Peek() != nil || !a.CanDownload() {
				t.Fatalf("state after mismatch: phase=%v download=%#v canDownload=%v", a.Phase.Peek(), a.Download.Peek(), a.CanDownload())
			}
		})
	}

	t.Run("remote permission open failure", func(t *testing.T) {
		srcPath := home + "/secret.dat"
		data := []byte("cannot read this")
		fsys := newFakeFS(home)
		fsys.setFile(srcPath, data)
		fsys.setDir(home, fileEntry(srcPath, data, mod))
		fsys.setOpenError(srcPath, remote.Wrap(remote.KindPermission, "open", fs.ErrPermission))
		env := newTestEnv(t, fsys)
		a := env.app
		env.connectOK()
		a.Selected.Replace(srcPath)
		dest := filepath.Join(t.TempDir(), "secret.bin")
		part := dest + ".part"
		const original = "KEEP ON OPEN ERROR"
		if err := os.WriteFile(dest, []byte(original), 0o600); err != nil {
			t.Fatalf("write dest: %v", err)
		}
		if err := a.StartDownload(dest); err != nil {
			t.Fatalf("StartDownload: %v", err)
		}
		banner := downloadWaitFinished(env, BannerError, "remote open error")
		if banner.Message != "下载失败：没有权限读取远程文件。" || banner.Action != ActionNone {
			t.Fatalf("open-error banner = %#v", banner)
		}
		if pathExists(part) {
			t.Fatal("part remains after remote Open error")
		}
		if got := fileText(t, dest); got != original {
			t.Fatalf("destination damaged after remote Open error: %q", got)
		}
		if a.Phase.Peek() != PhaseConnected || a.Banner.Peek().Action != ActionNone {
			t.Fatalf("open error unexpectedly disconnected app: phase=%v banner=%#v", a.Phase.Peek(), a.Banner.Peek())
		}
	})
}

func TestDownloadLocalTargetFailuresLeaveNoPartial(t *testing.T) {
	home := "/home/alice"
	mod := time.Date(2026, 11, 5, 8, 0, 0, 0, time.UTC)
	data := []byte("local target payload")
	path := home + "/data.bin"

	t.Run("destination is an existing directory", func(t *testing.T) {
		fsys := newFakeFS(home)
		fsys.setFile(path, data)
		fsys.setDir(home, fileEntry(path, data, mod))
		env := newTestEnv(t, fsys)
		a := env.app
		env.connectOK()
		a.Selected.Replace(path)

		destDir := filepath.Join(env.dir, "existing-dir")
		if err := os.Mkdir(destDir, 0o700); err != nil {
			t.Fatalf("mkdir destination directory: %v", err)
		}
		sentinel := filepath.Join(destDir, "keep.txt")
		if err := os.WriteFile(sentinel, []byte("keep directory contents"), 0o600); err != nil {
			t.Fatalf("write directory sentinel: %v", err)
		}
		part := destDir + ".part"
		if err := a.StartDownload(destDir); err != nil {
			t.Fatalf("StartDownload async rename failure should not fail synchronously: %v", err)
		}
		banner := downloadWaitFinished(env, BannerError, "rename onto directory failure")
		if !strings.HasPrefix(banner.Message, "下载失败：") || banner.Action != ActionNone {
			t.Fatalf("directory target banner = %#v", banner)
		}
		if pathExists(part) {
			t.Fatal(".part remains after rename onto directory failed")
		}
		info, err := os.Stat(destDir)
		if err != nil || !info.IsDir() {
			t.Fatalf("destination directory was replaced/removed: info=%v err=%v", info, err)
		}
		if got := fileText(t, sentinel); got != "keep directory contents" {
			t.Fatalf("directory contents modified: %q", got)
		}
		if !fsys.allReadersClosed() || a.Phase.Peek() != PhaseConnected || !a.CanDownload() {
			t.Fatalf("state after local rename failure: readersClosed=%v phase=%v canDownload=%v", fsys.allReadersClosed(), a.Phase.Peek(), a.CanDownload())
		}
	})

	t.Run("part path occupied by a directory", func(t *testing.T) {
		fsys := newFakeFS(home)
		fsys.setFile(path, data)
		fsys.setDir(home, fileEntry(path, data, mod))
		env := newTestEnv(t, fsys)
		a := env.app
		env.connectOK()
		a.Selected.Replace(path)

		dest := filepath.Join(t.TempDir(), "blocked.bin")
		partDir := dest + ".part"
		if err := os.Mkdir(partDir, 0o700); err != nil {
			t.Fatalf("mkdir blocking part dir: %v", err)
		}
		if err := a.StartDownload(dest); err == nil {
			t.Fatal("StartDownload succeeded although .part path is a directory")
		}
		banner := a.Banner.Peek()
		if banner == nil || banner.Kind != BannerError || !strings.Contains(banner.Message, "无法创建本地文件：") {
			t.Fatalf("blocked part banner = %#v", banner)
		}
		if a.Download.Peek() != nil || fsys.openCount(path) != 0 {
			t.Fatalf("blocked local open started a remote download: state=%#v opens=%d", a.Download.Peek(), fsys.openCount(path))
		}
		if !pathExists(partDir) || pathExists(dest) {
			t.Fatal("blocked local path was modified")
		}
	})
}

func TestDownloadUnknownTotalSucceedsWithIndeterminateProgress(t *testing.T) {
	home := "/home/alice"
	mod := time.Date(2026, 11, 6, 8, 0, 0, 0, time.UTC)
	srcPath := home + "/unknown-size.bin"
	data := append(bytes.Repeat([]byte("u"), downloadReadChunk), []byte("remaining-tail")...)
	fsys := newFakeFS(home)
	fsys.setFile(srcPath, data)
	fsys.setDir(home, fileEntryWithSize(srcPath, -1, mod))

	entered := make(chan struct{})
	release := make(chan struct{})
	var enterOnce, releaseOnce sync.Once
	defer closeChannelOnce(release, &releaseOnce)
	fsys.setReaderHook(srcPath, func(ctx context.Context, r *fakeReader, p []byte, off int64) (int, error) {
		if off > 0 {
			closeChannelOnce(entered, &enterOnce)
			select {
			case <-release:
			case <-ctx.Done():
				return 0, ctx.Err()
			}
		}
		return readAtBytes(r.data, p, off)
	})
	env := newTestEnv(t, fsys)
	a := env.app
	env.connectOK()
	a.Selected.Replace(srcPath)
	dest := filepath.Join(t.TempDir(), "unknown-size.out")
	part := dest + ".part"

	if err := a.StartDownload(dest); err != nil {
		t.Fatalf("StartDownload: %v", err)
	}
	d := a.Download.Peek()
	if d == nil || !d.UnknownTotal || d.Total != -1 || d.Written != 0 || d.Name != "unknown-size.bin" {
		t.Fatalf("initial unknown-size DownloadState = %#v", d)
	}
	waitClosed(t, entered, "second read of unknown-size file")
	env.pumpUntil("unknown-size progress update", func() bool {
		d := a.Download.Peek()
		return d != nil && d.Written == downloadInitialChunk && d.UnknownTotal && d.Total == 0 && !d.Canceling
	})
	if !pathExists(part) {
		t.Fatal(".part missing while unknown-size download is blocked")
	}

	closeChannelOnce(release, &releaseOnce)
	notice := downloadWaitNotice(env, NoticeSuccess, "unknown-size download completion")
	if notice.Title != "下载完成" || notice.Description != "已保存到 "+dest {
		t.Fatalf("unknown-size success notice = %#v", notice)
	}
	if banner := a.Banner.Peek(); banner != nil {
		t.Fatalf("unknown-size completion raised a top banner: %#v", banner)
	}
	if got := fileText(t, dest); !bytes.Equal([]byte(got), data) {
		t.Fatalf("unknown-size output mismatch: got %d bytes want %d", len(got), len(data))
	}
	if pathExists(part) {
		t.Fatal(".part remains after unknown-size success")
	}
	if !fsys.allReadersClosed() {
		t.Fatal("unknown-size reader left open")
	}
}

func TestDownloadCanceledAfterFinalReadDoesNotRenameOrReplaceTarget(t *testing.T) {
	home := "/home/alice"
	mod := time.Date(2026, 11, 10, 8, 0, 0, 0, time.UTC)
	srcPath := home + "/final.bin"
	data := []byte("complete payload read before cancel")
	fsys := newFakeFS(home)
	fsys.setFile(srcPath, data)
	fsys.setDir(home, fileEntry(srcPath, data, mod))

	entered := make(chan struct{})
	release := make(chan struct{})
	var enterOnce, releaseOnce sync.Once
	defer closeChannelOnce(release, &releaseOnce)
	fsys.setReaderHook(srcPath, func(ctx context.Context, r *fakeReader, p []byte, off int64) (int, error) {
		closeChannelOnce(entered, &enterOnce)
		<-release // ignore ctx and return a successful final read with io.EOF
		return readAtBytes(r.data, p, off)
	})
	env := newTestEnv(t, fsys)
	a := env.app
	env.connectOK()
	a.Selected.Replace(srcPath)
	dest := filepath.Join(t.TempDir(), "target.bin")
	part := dest + ".part"
	const original = "ORIGINAL MUST NOT BE REPLACED"
	if err := os.WriteFile(dest, []byte(original), 0o600); err != nil {
		t.Fatalf("write dest: %v", err)
	}
	if err := a.StartDownload(dest); err != nil {
		t.Fatalf("StartDownload: %v", err)
	}
	waitClosed(t, entered, "final remote read entered")
	// Cancel while ReadAt is in flight. The reader deliberately ignores ctx
	// and returns bytes+io.EOF, so only the post-EOF ctx check prevents Sync
	// and Rename from committing a cancel-requested download.
	a.CancelDownload()
	if d := a.Download.Peek(); d == nil || !d.Canceling {
		t.Fatalf("DownloadState after CancelDownload = %#v, want Canceling=true", d)
	}
	closeChannelOnce(release, &releaseOnce)
	notice := downloadWaitNotice(env, NoticeInfo, "post-EOF cancellation cleanup")
	if notice.Title != "下载已取消" || notice.Description != "" {
		t.Fatalf("post-EOF cancel notice = %#v", notice)
	}
	if banner := a.Banner.Peek(); banner != nil {
		t.Fatalf("post-EOF cancellation raised a top banner: %#v", banner)
	}
	if pathExists(part) {
		t.Fatal(".part remains after cancellation raced with final read")
	}
	if got := fileText(t, dest); got != original {
		t.Fatalf("cancel-requested download replaced destination: %q", got)
	}
	if !fsys.allReadersClosed() {
		t.Fatal("remote reader remains open after post-EOF cancel")
	}
	if a.Phase.Peek() != PhaseConnected || a.Download.Peek() != nil || !a.CanDownload() {
		t.Fatalf("state after post-EOF cancel phase=%v download=%#v canDownload=%v", a.Phase.Peek(), a.Download.Peek(), a.CanDownload())
	}
}

func TestDownloadTransportReadErrorDisconnectsAndCanReconnect(t *testing.T) {
	home := "/home/alice"
	mod := time.Date(2026, 11, 7, 9, 0, 0, 0, time.UTC)
	srcPath := home + "/big.bin"
	data := bytes.Repeat([]byte("R"), downloadReadChunk+64*1024)
	fsys := newFakeFS(home)
	fsys.setFile(srcPath, data)
	fsys.setDir(home, fileEntry(srcPath, data, mod))

	fsys.setReaderHook(srcPath, func(ctx context.Context, r *fakeReader, p []byte, off int64) (int, error) {
		if off > 0 {
			return 0, remote.Wrap(remote.KindDisconnected, "read", errors.New("socket reset mid-download"))
		}
		return readAtBytes(r.data, p, off)
	})
	env := newTestEnv(t, fsys)
	a := env.app
	env.connectOK()
	a.Selected.Replace(srcPath)
	dest := filepath.Join(t.TempDir(), "existing.bin")
	part := dest + ".part"
	const original = "ORIGINAL ON READ DISCONNECT"
	if err := os.WriteFile(dest, []byte(original), 0o600); err != nil {
		t.Fatalf("write dest: %v", err)
	}
	if err := a.StartDownload(dest); err != nil {
		t.Fatalf("StartDownload: %v", err)
	}
	env.pumpUntil("download transport disconnect", func() bool {
		b := a.Banner.Peek()
		return a.Phase.Peek() == PhaseDisconnected && b != nil && b.Kind == BannerDisconnected && a.Download.Peek() == nil
	})
	a.background.Wait()
	env.pumpUntil("stale callbacks drained after download drop", func() bool { return env.sched.pendingCount() == 0 })

	b := a.Banner.Peek()
	if b.Message != "连接已断开" || b.Action != ActionReconnect || !a.RetryAvailable.Peek() || !a.Dropped.Peek() || a.ActiveProfile.Peek() != nil {
		t.Fatalf("download drop state banner=%#v retry=%v dropped=%v active=%#v", b, a.RetryAvailable.Peek(), a.Dropped.Peek(), a.ActiveProfile.Peek())
	}
	if a.CurrentPath.Peek() != "" || a.HomePath.Peek() != "" || len(a.Entries.Peek()) != 0 || a.Selected.PeekLen() != 0 || len(a.Viewers()) != 0 {
		t.Fatalf("download drop left directory state: path=%q home=%q entries=%d selected=%d viewers=%v", a.CurrentPath.Peek(), a.HomePath.Peek(), len(a.Entries.Peek()), a.Selected.PeekLen(), a.Viewers())
	}
	if pathExists(part) {
		t.Fatal(".part remains after download-triggered disconnect")
	}
	if got := fileText(t, dest); got != original {
		t.Fatalf("destination modified by failed transport download: %q", got)
	}
	if !fsys.allReadersClosed() {
		t.Fatal("remote reader open after download transport failure")
	}
	if env.closer.count() != 1 || env.connector.callCount() != 1 {
		t.Fatalf("resource counts after drop closer=%d connector=%d", env.closer.count(), env.connector.callCount())
	}

	if err := a.Reconnect(); err != nil {
		t.Fatalf("Reconnect after download transport failure: %v", err)
	}
	env.waitConnected("reconnect after download transport failure")
	if env.connector.callCount() != 2 || a.Phase.Peek() != PhaseConnected || a.CurrentPath.Peek() != home || a.NavPhase.Peek() != NavReady {
		t.Fatalf("state after reconnect calls=%d phase=%v path=%q nav=%v", env.connector.callCount(), a.Phase.Peek(), a.CurrentPath.Peek(), a.NavPhase.Peek())
	}
	if a.Download.Peek() != nil || a.Banner.Peek() != nil || a.RetryAvailable.Peek() || a.Dropped.Peek() {
		t.Fatalf("reconnect auto-replayed or kept stale state: download=%#v banner=%#v retry=%v dropped=%v", a.Download.Peek(), a.Banner.Peek(), a.RetryAvailable.Peek(), a.Dropped.Peek())
	}
	if got := fsys.openCount(srcPath); got != 1 {
		t.Fatalf("download auto-replayed after reconnect: Open count=%d", got)
	}
}

func TestDisconnectCancelsDownloadAndCleansPartial(t *testing.T) {
	home := "/home/alice"
	mod := time.Date(2026, 11, 7, 8, 0, 0, 0, time.UTC)
	srcPath := home + "/big.bin"
	data := bytes.Repeat([]byte("D"), downloadReadChunk+64*1024)
	fsys := newFakeFS(home)
	fsys.setFile(srcPath, data)
	fsys.setDir(home, fileEntry(srcPath, data, mod))

	secondRead := make(chan struct{})
	var secondOnce sync.Once
	fsys.setReaderHook(srcPath, func(ctx context.Context, r *fakeReader, p []byte, off int64) (int, error) {
		if off > 0 {
			closeChannelOnce(secondRead, &secondOnce)
			<-ctx.Done()
			return 0, ctx.Err()
		}
		return readAtBytes(r.data, p, off)
	})
	env := newTestEnv(t, fsys)
	a := env.app
	env.connectOK()
	a.Selected.Replace(srcPath)
	dest := filepath.Join(t.TempDir(), "keep.bin")
	part := dest + ".part"
	const original = "PRESERVE ON DISCONNECT"
	if err := os.WriteFile(dest, []byte(original), 0o600); err != nil {
		t.Fatalf("write dest: %v", err)
	}
	if err := a.StartDownload(dest); err != nil {
		t.Fatalf("StartDownload: %v", err)
	}
	waitClosed(t, secondRead, "second read before disconnect")
	env.pumpUntil("download progress before disconnect", func() bool {
		d := a.Download.Peek()
		return d != nil && d.Written == downloadInitialChunk
	})
	if !pathExists(part) {
		t.Fatal(".part missing before disconnect")
	}

	a.Disconnect()
	if a.Phase.Peek() != PhaseDisconnected || a.Download.Peek() != nil {
		t.Fatalf("Disconnect state phase=%v download=%#v", a.Phase.Peek(), a.Download.Peek())
	}
	env.waitCloserCount(1)
	if env.closer.count() != 1 {
		t.Fatalf("closer count after Disconnect=%d, want 1", env.closer.count())
	}
	a.background.Wait()
	env.pumpUntil("stale canceled download callback drained", func() bool { return env.sched.pendingCount() == 0 })
	if pathExists(part) {
		t.Fatal(".part remains after Disconnect cleanup")
	}
	if got := fileText(t, dest); got != original {
		t.Fatalf("destination changed by disconnect cleanup: %q", got)
	}
	if !fsys.allReadersClosed() {
		t.Fatal("download reader remains open after Disconnect")
	}
	if a.Banner.Peek() != nil {
		t.Fatalf("manual Disconnect allowed stale download callback to set banner: %#v", a.Banner.Peek())
	}
	if a.Phase.Peek() != PhaseDisconnected || a.Download.Peek() != nil {
		t.Fatal("stale download callback changed state after Disconnect")
	}
}

func TestShutdownCancelsDownloadReleasesStreamAndRemovesPartial(t *testing.T) {
	home := "/home/alice"
	mod := time.Date(2026, 11, 8, 8, 0, 0, 0, time.UTC)
	bigPath := home + "/big.bin"
	clipPath := home + "/clip.mp4"
	bigData := bytes.Repeat([]byte("S"), downloadReadChunk+64*1024)
	clipData := []byte("clip-bytes-for-shutdown")
	fsys := newFakeFS(home)
	fsys.setFile(bigPath, bigData)
	fsys.setFile(clipPath, clipData)
	fsys.setDir(home,
		fileEntry(bigPath, bigData, mod),
		fileEntry(clipPath, clipData, mod),
	)

	secondRead := make(chan struct{})
	var secondOnce sync.Once
	fsys.setReaderHook(bigPath, func(ctx context.Context, r *fakeReader, p []byte, off int64) (int, error) {
		if off > 0 {
			closeChannelOnce(secondRead, &secondOnce)
			<-ctx.Done()
			return 0, ctx.Err()
		}
		return readAtBytes(r.data, p, off)
	})
	env := newTestEnv(t, fsys)
	a := env.app
	env.connectOK()
	a.Selected.Replace(bigPath)
	dest := filepath.Join(t.TempDir(), "shutdown-dest.bin")
	part := dest + ".part"
	const original = "PRESERVE ON SHUTDOWN"
	if err := os.WriteFile(dest, []byte(original), 0o600); err != nil {
		t.Fatalf("write dest: %v", err)
	}
	if err := a.StartDownload(dest); err != nil {
		t.Fatalf("StartDownload: %v", err)
	}
	waitClosed(t, secondRead, "download blocks before shutdown")
	env.pumpUntil("download progress before shutdown", func() bool {
		d := a.Download.Peek()
		return d != nil && d.Written == downloadInitialChunk
	})

	clipEntry, ok := findEntry(a.Entries.Peek(), clipPath)
	if !ok {
		t.Fatal("clip entry missing")
	}
	a.ActivateEntry(clipEntry)
	clipViewer := a.ViewerForPath(clipPath)
	if clipViewer == nil {
		t.Fatal("ActivateEntry(clip.mp4) did not open a viewer")
	}
	m := env.waitViewer("video ready before shutdown", clipViewer, PreviewReady)
	if m.Kind != PreviewVideo || m.VideoURL == "" || m.Token == "" {
		t.Fatalf("video viewer before shutdown = %+v", m)
	}
	videoURL := m.VideoURL
	if status, body := httpGetOK(t, videoURL); status != 200 || !bytes.Equal(body, clipData) {
		t.Fatalf("video GET before shutdown = (%d,%q)", status, body)
	}
	addr := a.stream.Addr()
	if !strings.HasPrefix(addr, "127.0.0.1:") {
		t.Fatalf("stream address = %q, want IPv4 loopback", addr)
	}
	if !pathExists(part) || a.Download.Peek() == nil || a.ViewerForPath(clipPath) != clipViewer || clipViewer.Preview.Peek().Phase != PreviewReady || clipViewer.token == "" {
		t.Fatalf("pre-shutdown active work missing: part=%v download=%#v viewer=%v token=%q", pathExists(part), a.Download.Peek(), a.ViewerForPath(clipPath), clipViewer.token)
	}

	a.Shutdown()
	if !a.closed {
		t.Fatal("Shutdown did not mark app closed")
	}
	if got := a.Viewers(); len(got) != 0 || a.ViewerForPath(clipPath) != nil || !clipViewer.closed || clipViewer.token != "" {
		t.Fatalf("Shutdown left viewers open: viewers=%v closed=%v token=%q", got, clipViewer.closed, clipViewer.token)
	}
	if pathExists(part) {
		t.Fatal(".part remains after Shutdown")
	}
	if got := fileText(t, dest); got != original {
		t.Fatalf("destination changed by Shutdown cleanup: %q", got)
	}
	if !fsys.allReadersClosed() {
		t.Fatal("background reader still open after Shutdown returned")
	}
	logs := env.logs.String()
	if strings.Contains(logs, "background cleanup timed out") || !strings.Contains(logs, "shutdown complete") {
		t.Fatalf("shutdown did not finish cleanly; logs:\n%s", logs)
	}
	if _, _, err := httpGetResult(videoURL); err == nil {
		t.Fatalf("video stream URL still served after Shutdown: %s", videoURL)
	}
	conn, err := net.DialTimeout("tcp", addr, 500*time.Millisecond)
	if err == nil {
		_ = conn.Close()
		t.Fatalf("stream listener %s still accepting connections after Shutdown", addr)
	}
	// Idempotent second shutdown and closed-state guards.
	a.Shutdown()
	if err := a.StartDownload(filepath.Join(t.TempDir(), "after-shutdown.bin")); err == nil || !strings.Contains(err.Error(), "应用正在退出") {
		t.Fatalf("StartDownload after Shutdown error = %v", err)
	}
}

func TestOldDownloadCallbacksCannotPolluteNewDownload(t *testing.T) {
	home := "/home/alice"
	mod := time.Date(2026, 11, 9, 8, 0, 0, 0, time.UTC)
	oldPath := home + "/old.bin"
	newPath := home + "/new.bin"
	oldData := []byte("old-small-result")
	newData := bytes.Repeat([]byte("N"), 128*1024+7)
	fsys := newFakeFS(home)
	fsys.setFile(oldPath, oldData)
	fsys.setFile(newPath, newData)
	fsys.setDir(home,
		fileEntry(oldPath, oldData, mod),
		fileEntry(newPath, newData, mod),
	)

	newEntered := make(chan struct{})
	newRelease := make(chan struct{})
	var enterOnce, releaseOnce sync.Once
	defer closeChannelOnce(newRelease, &releaseOnce)
	fsys.setReaderHook(newPath, func(ctx context.Context, r *fakeReader, p []byte, off int64) (int, error) {
		if off == 0 {
			closeChannelOnce(newEntered, &enterOnce)
			select {
			case <-newRelease:
			case <-ctx.Done():
				return 0, ctx.Err()
			}
		}
		return readAtBytes(r.data, p, off)
	})
	env := newTestEnv(t, fsys)
	a := env.app
	env.connectOK()
	a.Selected.Replace(oldPath)

	oldDest := filepath.Join(t.TempDir(), "old.out")
	oldPart := oldDest + ".part"
	postedBefore := env.sched.postedCount()
	if err := a.StartDownload(oldDest); err != nil {
		t.Fatalf("start old download: %v", err)
	}
	// The tiny old download posts exactly two closures: a progress update and
	// the final completion. Hold both in the queue without executing them.
	env.waitQuiet("old download progress and completion queued", func() bool {
		return env.sched.postedCount() >= postedBefore+2 && pathExists(oldDest)
	})
	a.background.Wait()
	stale := env.sched.takeQueued()
	if len(stale) != 2 {
		t.Fatalf("held old callbacks = %d, want progress + completion (2)", len(stale))
	}
	if got := fileText(t, oldDest); !bytes.Equal([]byte(got), oldData) {
		t.Fatalf("old download output = %q, want %q", got, oldData)
	}
	if pathExists(oldPart) {
		t.Fatal("old .part remains after successful rename")
	}

	// Disconnect clears the active state; reconnect prepares a brand new task
	// while the old closures are still held outside the scheduler.
	a.Disconnect()
	if a.Phase.Peek() != PhaseDisconnected || a.Download.Peek() != nil {
		t.Fatalf("Disconnect state phase=%v download=%#v", a.Phase.Peek(), a.Download.Peek())
	}
	env.submitOK(defaultTestInput())
	env.waitConnected("reconnect before new download")
	a.Selected.Replace(newPath)
	newDest := filepath.Join(t.TempDir(), "new.out")
	newPart := newDest + ".part"
	if err := a.StartDownload(newDest); err != nil {
		t.Fatalf("start new download: %v", err)
	}
	waitClosed(t, newEntered, "new download blocks on first read")
	active := a.Download.Peek()
	if active == nil || active.Name != "new.bin" || active.Dest != newDest || active.Written != 0 || active.Total != int64(len(newData)) || active.UnknownTotal || active.Canceling {
		t.Fatalf("active new DownloadState = %#v", active)
	}
	if a.Banner.Peek() != nil {
		t.Fatalf("unexpected banner before stale callbacks: %#v", a.Banner.Peek())
	}

	// Deliver the old progress and completion closures late.
	noticeBeforeStale := a.Notice.Peek()
	stale[0]()
	stale[1]()
	afterStale := a.Download.Peek()
	if afterStale == nil || afterStale.Name != "new.bin" || afterStale.Dest != newDest || afterStale.Total != int64(len(newData)) || afterStale.Canceling {
		t.Fatalf("old progress/completion polluted new DownloadState: %#v", afterStale)
	}
	if a.Banner.Peek() != nil {
		t.Fatalf("old completion polluted banner during new task: %#v", a.Banner.Peek())
	}
	if a.Notice.Peek() != noticeBeforeStale {
		t.Fatalf("old completion polluted notices during new task: %#v -> %#v", noticeBeforeStale, a.Notice.Peek())
	}
	if a.Phase.Peek() != PhaseConnected || a.CurrentPath.Peek() != home || a.NavPhase.Peek() != NavReady {
		t.Fatalf("stale callbacks changed session/nav: phase=%v path=%q nav=%v", a.Phase.Peek(), a.CurrentPath.Peek(), a.NavPhase.Peek())
	}
	if !pathExists(newPart) {
		t.Fatal("stale callbacks removed or renamed the new task's .part")
	}

	closeChannelOnce(newRelease, &releaseOnce)
	notice := downloadWaitNotice(env, NoticeSuccess, "new download completes after stale callbacks")
	if notice.Title != "下载完成" || notice.Description != "已保存到 "+newDest {
		t.Fatalf("new success notice = %#v", notice)
	}
	if banner := a.Banner.Peek(); banner != nil {
		t.Fatalf("new completion raised a top banner: %#v", banner)
	}
	if got := fileText(t, newDest); !bytes.Equal([]byte(got), newData) {
		t.Fatalf("new downloaded output mismatch: got %d bytes want %d", len(got), len(newData))
	}
	if pathExists(newPart) {
		t.Fatal("new .part remains after completion")
	}
	if got := fileText(t, oldDest); !bytes.Equal([]byte(got), oldData) {
		t.Fatalf("old destination altered: %q", got)
	}
	if !fsys.allReadersClosed() {
		t.Fatal("reader left open after stale-callback scenario")
	}
}

// TestClosingDownloadInitiatorWindowLeavesSharedDownloadRunning verifies that
// closing one directory window cancels only that window's tabs. The shared
// session and an already-running app-level download keep going for peer
// windows, and the completion notice is still published.
func TestClosingDownloadInitiatorWindowLeavesSharedDownloadRunning(t *testing.T) {
	home := "/home/alice"
	mod := time.Date(2026, 11, 20, 8, 0, 0, 0, time.UTC)
	srcPath := home + "/shared.bin"
	data := bytes.Repeat([]byte("0123456789abcdef"), (downloadReadChunk+64*1024)/16)
	fsys := newFakeFS(home)
	fsys.setFile(srcPath, data)
	fsys.setDir(home, fileEntry(srcPath, data, mod))

	entered := make(chan struct{})
	release := make(chan struct{})
	var enterOnce, releaseOnce sync.Once
	defer closeChannelOnce(release, &releaseOnce)
	fsys.setReaderHook(srcPath, func(ctx context.Context, r *fakeReader, p []byte, off int64) (int, error) {
		if off > 0 {
			closeChannelOnce(entered, &enterOnce)
			select {
			case <-release:
			case <-ctx.Done():
				return 0, ctx.Err()
			}
		}
		return readAtBytes(r.data, p, off)
	})

	env := newTestEnv(t, fsys)
	a := env.app
	env.connectOK()
	initial := a.BrowserWindows()[0]
	a.Selected.Replace(srcPath)
	dest := filepath.Join(t.TempDir(), "shared.out")
	part := dest + ".part"
	if err := a.StartDownload(dest); err != nil {
		t.Fatalf("StartDownload: %v", err)
	}
	waitClosed(t, entered, "shared download blocks on its second read")
	env.pumpUntil("first chunk of shared download", func() bool {
		d := a.Download.Peek()
		return d != nil && d.Name == "shared.bin" && d.Dest == dest && d.Written == downloadInitialChunk && !d.Canceling
	})

	peer := a.OpenDirectoryInNewWindow(home)
	if peer == nil {
		t.Fatal("opening a peer window failed")
	}
	peerTab := peer.ActiveTabPeek()
	env.pumpUntil("peer window ready while download is blocked", func() bool {
		return peerTab != nil && peerTab.CurrentPath.Peek() == home && peerTab.NavPhase.Peek() == NavReady
	})
	session := a.sessionFS

	a.RemoveBrowserWindow(initial)
	if got := a.BrowserWindows(); len(got) != 1 || got[0] != peer {
		t.Fatalf("BrowserWindows after closing the initiating window = %v, want only the peer", got)
	}
	if a.Phase.Peek() != PhaseConnected || a.sessionFS != session {
		t.Fatalf("closing the initiating window changed the shared session: phase=%v", a.Phase.Peek())
	}
	if a.legacyTab != peerTab {
		t.Fatal("compatibility tab did not move to the surviving peer")
	}
	if d := a.Download.Peek(); d == nil || d.Dest != dest || d.Written != downloadInitialChunk || d.Canceling {
		t.Fatalf("closing the initiating window disturbed the download: %#v", d)
	}
	if !pathExists(part) {
		t.Fatal("partial download disappeared when only its initiator window closed")
	}

	closeChannelOnce(release, &releaseOnce)
	notice := downloadWaitNotice(env, NoticeSuccess, "shared download completes after window close")
	if notice.Title != "下载完成" || notice.Description != "已保存到 "+dest {
		t.Fatalf("completion notice = %#v", notice)
	}
	if got := fileText(t, dest); !bytes.Equal([]byte(got), data) {
		t.Fatalf("shared download output differs: got %d bytes, want %d", len(got), len(data))
	}
	if pathExists(part) {
		t.Fatal("partial file remains after completion")
	}
	if !fsys.allReadersClosed() {
		t.Fatal("download reader remains open after completion")
	}
}

type blockingReadCloseReader struct {
	entered   chan struct{}
	release   chan struct{}
	closedCh  chan struct{}
	enterOnce sync.Once
	closeOnce sync.Once
}

func (r *blockingReadCloseReader) ReadAt(p []byte, off int64) (int, error) {
	r.enterOnce.Do(func() { close(r.entered) })
	<-r.release
	return 0, context.Canceled
}

func (r *blockingReadCloseReader) Close() error {
	r.closeOnce.Do(func() { close(r.closedCh) })
	return nil
}

func TestDownloadWaitsForReadChildrenAfterReaderClose(t *testing.T) {
	home := "/home/alice"
	mod := time.Date(2026, 11, 21, 8, 0, 0, 0, time.UTC)
	srcPath := home + "/blocked.bin"
	reader := &blockingReadCloseReader{
		entered:  make(chan struct{}),
		release:  make(chan struct{}),
		closedCh: make(chan struct{}),
	}
	fsys := newFakeFS(home)
	fsys.setDir(home, fileEntryWithSize(srcPath, 1024, mod))
	fsys.setOpenHook(srcPath, func(ctx context.Context, p string) (remote.Reader, error) {
		return reader, nil
	})
	env := newTestEnv(t, fsys)
	a := env.app
	env.connectOK()
	a.Selected.Replace(srcPath)
	dest := filepath.Join(t.TempDir(), "blocked.out")
	if err := a.StartDownload(dest); err != nil {
		t.Fatalf("StartDownload: %v", err)
	}
	waitClosed(t, reader.entered, "download read child entered")
	postedBefore := env.sched.postedCount()
	a.CancelDownload()
	waitClosed(t, reader.closedCh, "download reader Close called")

	bgDone := make(chan struct{})
	go func() {
		a.background.Wait()
		close(bgDone)
	}()
	select {
	case <-bgDone:
		close(reader.release)
		t.Fatal("download background finished while its read child was still blocked")
	case <-time.After(50 * time.Millisecond):
	}
	if got := env.sched.postedCount(); got != postedBefore {
		close(reader.release)
		t.Fatalf("download completion posted before read child exit: %d -> %d", postedBefore, got)
	}
	close(reader.release)
	waitClosed(t, bgDone, "download background after read child exits")
	env.waitDrain("download cancellation callback", postedBefore+1)
	if pathExists(dest) || pathExists(dest+".part") {
		t.Fatalf("canceled download left output files: dest=%v part=%v", pathExists(dest), pathExists(dest+".part"))
	}
}

func TestStartDownloadEntryForGenRejectsStaleGeneration(t *testing.T) {
	home := "/home/alice"
	mod := time.Date(2026, 11, 22, 8, 0, 0, 0, time.UTC)
	srcPath := home + "/same-name.bin"
	dataA := []byte("host A content")
	dataB := []byte("host B content")
	if len(dataA) != len(dataB) {
		t.Fatal("fixture bug: payloads must have equal length")
	}
	fsysA := newFakeFS(home)
	fsysA.setFile(srcPath, dataA)
	fsysA.setDir(home, fileEntry(srcPath, dataA, mod))
	env := newTestEnv(t, fsysA)
	a := env.app
	env.connectOK()
	genA := a.SessionGen()
	a.Disconnect()
	env.waitCloserCount(1)
	staleWhileDisconnected := filepath.Join(t.TempDir(), "stale-disconnected.out")
	if err := a.StartDownloadEntryForGen(genA, fileEntry(srcPath, dataA, mod), staleWhileDisconnected); err == nil {
		t.Fatal("stale generation while disconnected unexpectedly succeeded")
	}
	if a.Banner.Peek() != nil || a.Download.Peek() != nil || pathExists(staleWhileDisconnected) || pathExists(staleWhileDisconnected+".part") {
		t.Fatalf("stale disconnected result touched state: banner=%#v download=%#v exists=%v", a.Banner.Peek(), a.Download.Peek(), pathExists(staleWhileDisconnected))
	}

	fsysB := newFakeFS(home)
	fsysB.setFile(srcPath, dataB)
	fsysB.setDir(home, fileEntry(srcPath, dataB, mod))
	env.connector.set(func(ctx context.Context, cfg sftpfs.Config, prompt sftpfs.HostKeyPrompt) (remote.FS, io.Closer, string, error) {
		return fsysB, env.closer, "", nil
	})
	env.submitOK(defaultTestInput())
	env.waitConnected("host B connected")
	genB := a.SessionGen()
	if genB == genA {
		t.Fatalf("SessionGen did not advance after reconnect: %d", genB)
	}
	entry := fileEntry(srcPath, dataB, mod)
	staleDest := filepath.Join(t.TempDir(), "stale.out")
	if err := a.StartDownloadEntryForGen(genA, entry, staleDest); err == nil || !strings.Contains(err.Error(), "连接已变更") {
		t.Fatalf("stale StartDownloadEntryForGen error = %v, want generation rejection", err)
	}
	if a.Download.Peek() != nil || fsysB.openCount(srcPath) != 0 || pathExists(staleDest) || pathExists(staleDest+".part") {
		t.Fatalf("stale generation started download: state=%#v opens=%d exists=%v", a.Download.Peek(), fsysB.openCount(srcPath), pathExists(staleDest))
	}
	if a.Banner.Peek() != nil {
		t.Fatalf("stale generation raised banner: %#v", a.Banner.Peek())
	}

	directDest := filepath.Join(t.TempDir(), "direct.out")
	if err := a.StartDownloadEntryForGen(genB, entry, directDest); err != nil {
		t.Fatalf("current-generation StartDownloadEntryForGen: %v", err)
	}
	downloadWaitNotice(env, NoticeSuccess, "current generation direct download")
	if got := fileText(t, directDest); got != string(dataB) {
		t.Fatalf("current generation download content = %q, want host B", got)
	}

	legacyDest := filepath.Join(t.TempDir(), "legacy.out")
	if err := a.StartDownloadEntry(entry, legacyDest); err != nil {
		t.Fatalf("legacy StartDownloadEntry: %v", err)
	}
	downloadWaitNotice(env, NoticeSuccess, "legacy wrapper download")
	if got := fileText(t, legacyDest); got != string(dataB) {
		t.Fatalf("legacy wrapper download content = %q, want host B", got)
	}
}

func TestSpeedTrackerSubtractsStartBytesOnShortInitialSample(t *testing.T) {
	var st speedTracker
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	if got := st.sample(t0, 64<<10); got != 0 {
		t.Fatalf("first sample rate = %v, want 0", got)
	}
	// 100 ms later with 10 KiB additional bytes -> 100 KiB/s, NOT (74 KiB / 0.1s).
	t1 := t0.Add(100 * time.Millisecond)
	got := st.sample(t1, (64<<10)+(10<<10))
	want := float64(10<<10) / 0.1
	if got < want*0.99 || got > want*1.01 {
		t.Fatalf("short initial sample rate = %v, want %v", got, want)
	}
}

func TestMultiFileDownloadCandidatesAndCanDownload(t *testing.T) {
	home := "/home/alice"
	mod := time.Date(2026, 12, 2, 8, 0, 0, 0, time.UTC)
	aPath := home + "/a.txt"
	bPath := home + "/b.txt"
	dirPath := home + "/docs"
	linkPath := home + "/link"
	fifoPath := home + "/fifo"
	fsys := newFakeFS(home)
	fsys.setFile(aPath, []byte("aaa"))
	fsys.setFile(bPath, []byte("bbb"))
	fsys.setDir(home,
		dirEntry(dirPath, mod),
		fileEntry(aPath, []byte("aaa"), mod),
		symlinkEntry(linkPath, mod),
		fileEntry(bPath, []byte("bbb"), mod),
		remote.Entry{Path: fifoPath, Name: "fifo", ModTime: mod, Mode: fs.ModeNamedPipe | 0o600, Type: "other"},
	)
	env := newTestEnv(t, fsys)
	a := env.app
	tab := a.BrowserWindows()[0].ActiveTabPeek()

	// Disconnected.
	if tab.CanDownload() {
		t.Fatal("CanDownload true while disconnected")
	}
	if got, skipped := tab.DownloadCandidates(); len(got) != 0 || skipped != 0 {
		t.Fatalf("DownloadCandidates while disconnected = (%v, %d)", got, skipped)
	}

	env.connectOK()

	// Only non-ordinary items.
	tab.Selected.Replace(dirPath, linkPath, fifoPath)
	if tab.CanDownload() {
		t.Fatal("CanDownload true when only non-ordinary items are selected")
	}
	if got, skipped := tab.DownloadCandidates(); len(got) != 0 || skipped != 3 {
		t.Fatalf("DownloadCandidates non-ordinary = (%d, %d), want (0, 3)", len(got), skipped)
	}

	// Mixed selection: preserves listing order and counts skipped items.
	tab.Selected.Replace(fifoPath, bPath, dirPath, aPath, linkPath)
	if !tab.CanDownload() {
		t.Fatal("CanDownload false for mixed selection with ordinary files")
	}
	got, skipped := tab.DownloadCandidates()
	if skipped != 3 || len(got) != 2 || got[0].Path != aPath || got[1].Path != bPath {
		t.Fatalf("DownloadCandidates mixed = (%+v, %d), want [a.txt, b.txt] skipped=3", got, skipped)
	}

	// All ordinary files.
	tab.Selected.Replace(bPath, aPath)
	if !tab.CanDownload() {
		t.Fatal("CanDownload false for multiple ordinary files")
	}
	got, skipped = tab.DownloadCandidates()
	if skipped != 0 || len(got) != 2 || got[0].Path != aPath || got[1].Path != bPath {
		t.Fatalf("DownloadCandidates all ordinary = (%+v, %d), want [a.txt, b.txt] skipped=0", got, skipped)
	}

	// Busy download disables CanDownload and DownloadCandidates.
	a.Download.Set(&DownloadState{Name: "active.bin"})
	if tab.CanDownload() {
		t.Fatal("CanDownload true while a download is active")
	}
	if got, skipped := tab.DownloadCandidates(); len(got) != 0 || skipped != 0 {
		t.Fatalf("DownloadCandidates while busy = (%v, %d), want (nil, 0)", got, skipped)
	}
	a.Download.Set(nil)
}

func TestStartDownloadEntriesSuccessAndCollisions(t *testing.T) {
	home := "/home/alice"
	mod := time.Date(2026, 12, 3, 8, 0, 0, 0, time.UTC)
	readmeUpper := home + "/README.txt"
	readmeLower := home + "/readme.txt"
	filePath := home + "/file.txt"
	otherPath := home + "/other.txt"
	readmeUpperData := []byte("UPPER")
	readmeLowerData := []byte("lower")
	fileData := []byte("new file payload")
	otherData := []byte("other payload")
	fsys := newFakeFS(home)
	fsys.setFile(readmeUpper, readmeUpperData)
	fsys.setFile(readmeLower, readmeLowerData)
	fsys.setFile(filePath, fileData)
	fsys.setFile(otherPath, otherData)
	entries := []remote.Entry{
		fileEntry(readmeUpper, readmeUpperData, mod),
		fileEntry(readmeLower, readmeLowerData, mod),
		fileEntry(filePath, fileData, mod),
		fileEntry(otherPath, otherData, mod),
	}
	fsys.setDir(home, entries...)

	env := newTestEnv(t, fsys)
	a := env.app
	env.connectOK()

	destDir := t.TempDir()
	// Pre-populate collisions on disk: an existing file.txt and an in-flight other.txt.part.
	if err := os.WriteFile(filepath.Join(destDir, "file.txt"), []byte("EXISTING"), 0o600); err != nil {
		t.Fatalf("write existing file.txt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(destDir, "other.txt.part"), []byte("PARTIAL"), 0o600); err != nil {
		t.Fatalf("write existing other.txt.part: %v", err)
	}

	var wantTotal int64
	for _, e := range entries {
		wantTotal += e.Size
	}

	if err := a.StartDownloadEntriesForGen(a.SessionGen(), entries, destDir); err != nil {
		t.Fatalf("StartDownloadEntriesForGen: %v", err)
	}
	d := a.Download.Peek()
	if d == nil || d.Name != "README.txt" || d.BatchDir != destDir || d.Index != 1 || d.Count != 4 || d.Total != wantTotal || d.UnknownTotal {
		t.Fatalf("initial batch DownloadState = %#v", d)
	}

	notice := downloadWaitNotice(env, NoticeSuccess, "batch download completion")
	if notice.Title != "已下载 4 个文件" || notice.Description != "已保存到 "+destDir || notice.RevealPath != destDir || notice.ActionLabel != "在文件夹中显示" {
		t.Fatalf("batch success notice = %#v", notice)
	}
	if a.Banner.Peek() != nil {
		t.Fatalf("batch completion set unexpected banner: %#v", a.Banner.Peek())
	}
	if !fsys.allReadersClosed() {
		t.Fatal("remote readers remain open after batch completion")
	}

	wantFiles := map[string]string{
		"README.txt":     "UPPER",
		"readme (2).txt": "lower",
		"file.txt":       "EXISTING",
		"file (2).txt":   "new file payload",
		"other (2).txt":  "other payload",
		"other.txt.part": "PARTIAL",
	}
	for name, want := range wantFiles {
		p := filepath.Join(destDir, name)
		if got := fileText(t, p); got != want {
			t.Errorf("%s content = %q, want %q", name, got, want)
		}
	}
	if pathExists(filepath.Join(destDir, "README.txt.part")) || pathExists(filepath.Join(destDir, "readme (2).txt.part")) || pathExists(filepath.Join(destDir, "file (2).txt.part")) || pathExists(filepath.Join(destDir, "other (2).txt.part")) {
		t.Fatal("unexpected .part file left after batch completion")
	}

	// Edge case: README.txt already exists locally AND batch contains README.txt + readme (2).txt.
	edgeDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(edgeDir, "README.txt"), []byte("PRE"), 0o600); err != nil {
		t.Fatalf("write edge README.txt: %v", err)
	}
	readme2 := home + "/readme (2).txt"
	readme2Data := []byte("SECOND")
	fsys.setFile(readme2, readme2Data)
	edgeEntries := []remote.Entry{
		fileEntry(readmeUpper, readmeUpperData, mod),
		fileEntry(readme2, readme2Data, mod),
	}
	if err := a.StartDownloadEntriesForGen(a.SessionGen(), edgeEntries, edgeDir); err != nil {
		t.Fatalf("StartDownloadEntriesForGen edge: %v", err)
	}
	downloadWaitNotice(env, NoticeSuccess, "edge batch download completion")
	if got := fileText(t, filepath.Join(edgeDir, "README.txt")); got != "PRE" {
		t.Errorf("existing README.txt overwritten: %q", got)
	}
	if got := fileText(t, filepath.Join(edgeDir, "README (2).txt")); got != "UPPER" {
		t.Errorf("README (2).txt = %q, want UPPER", got)
	}
	if got := fileText(t, filepath.Join(edgeDir, "readme (2) (2).txt")); got != "SECOND" {
		t.Errorf("readme (2) (2).txt = %q, want SECOND", got)
	}
}

func TestStartDownloadEntriesCancelMidBatch(t *testing.T) {
	home := "/home/alice"
	mod := time.Date(2026, 12, 4, 8, 0, 0, 0, time.UTC)
	firstPath := home + "/one.txt"
	secondPath := home + "/two.bin"
	firstData := []byte("first-file-ok")
	secondData := bytes.Repeat([]byte("2"), downloadReadChunk+1024)
	fsys := newFakeFS(home)
	fsys.setFile(firstPath, firstData)
	fsys.setFile(secondPath, secondData)
	entries := []remote.Entry{
		fileEntry(firstPath, firstData, mod),
		fileEntry(secondPath, secondData, mod),
	}
	fsys.setDir(home, entries...)

	secondBlocked := make(chan struct{})
	var once sync.Once
	fsys.setReaderHook(secondPath, func(ctx context.Context, r *fakeReader, p []byte, off int64) (int, error) {
		closeChannelOnce(secondBlocked, &once)
		<-ctx.Done()
		return 0, ctx.Err()
	})

	env := newTestEnv(t, fsys)
	a := env.app
	env.connectOK()
	destDir := t.TempDir()

	if err := a.StartDownloadEntriesForGen(a.SessionGen(), entries, destDir); err != nil {
		t.Fatalf("StartDownloadEntriesForGen: %v", err)
	}
	waitClosed(t, secondBlocked, "second file blocked")
	env.pumpUntil("batch state advanced to 2/2", func() bool {
		d := a.Download.Peek()
		return d != nil && d.Index == 2 && d.Count == 2 && d.Name == "two.bin" && d.BatchDir == destDir
	})

	a.CancelDownload()
	notice := downloadWaitNotice(env, NoticeInfo, "batch cancel notice")
	if notice.Title != "下载已取消" || notice.Description != "已完成 1/2 个文件" {
		t.Fatalf("batch cancel notice = %#v", notice)
	}
	if a.Banner.Peek() != nil {
		t.Fatalf("batch cancel raised banner: %#v", a.Banner.Peek())
	}
	if got := fileText(t, filepath.Join(destDir, "one.txt")); got != string(firstData) {
		t.Errorf("completed file one.txt = %q, want %q", got, firstData)
	}
	if pathExists(filepath.Join(destDir, "two.bin")) || pathExists(filepath.Join(destDir, "two.bin.part")) {
		t.Fatal("canceled second file or its .part remains on disk")
	}
	if !fsys.allReadersClosed() {
		t.Fatal("remote readers remain open after batch cancel")
	}
}

func TestStartDownloadEntriesStaleGen(t *testing.T) {
	home := "/home/alice"
	mod := time.Date(2026, 12, 5, 8, 0, 0, 0, time.UTC)
	aPath := home + "/a.txt"
	bPath := home + "/b.txt"
	fsys := newFakeFS(home)
	fsys.setFile(aPath, []byte("a"))
	fsys.setFile(bPath, []byte("b"))
	entries := []remote.Entry{fileEntry(aPath, []byte("a"), mod), fileEntry(bPath, []byte("b"), mod)}
	fsys.setDir(home, entries...)

	env := newTestEnv(t, fsys)
	a := env.app
	env.connectOK()
	gen1 := a.SessionGen()
	a.Disconnect()
	env.waitCloserCount(1)
	env.submitOK(defaultTestInput())
	env.waitConnected("reconnected")
	if a.SessionGen() == gen1 {
		t.Fatal("SessionGen did not advance")
	}

	destDir := t.TempDir()
	if err := a.StartDownloadEntriesForGen(gen1, entries, destDir); err == nil || !strings.Contains(err.Error(), "连接已变更") {
		t.Fatalf("stale StartDownloadEntriesForGen err = %v", err)
	}
	if a.Banner.Peek() != nil || a.Download.Peek() != nil || fsys.openCount(aPath) != 0 || fsys.openCount(bPath) != 0 {
		t.Fatalf("stale batch request touched state: banner=%#v download=%#v", a.Banner.Peek(), a.Download.Peek())
	}
	if dirEntries, err := os.ReadDir(destDir); err != nil || len(dirEntries) != 0 {
		t.Fatalf("stale batch request wrote local files: %v err=%v", dirEntries, err)
	}
}

func TestStartDownloadEntriesPerFileErrorAndDisconnect(t *testing.T) {
	home := "/home/alice"
	mod := time.Date(2026, 12, 6, 8, 0, 0, 0, time.UTC)
	firstPath := home + "/ok.txt"
	secondPath := home + "/fail.txt"
	firstData := []byte("saved-first")
	secondData := []byte("cannot-read")

	t.Run("per-file permission error", func(t *testing.T) {
		fsys := newFakeFS(home)
		fsys.setFile(firstPath, firstData)
		fsys.setFile(secondPath, secondData)
		fsys.setOpenError(secondPath, remote.Wrap(remote.KindPermission, "open", fs.ErrPermission))
		entries := []remote.Entry{fileEntry(firstPath, firstData, mod), fileEntry(secondPath, secondData, mod)}
		fsys.setDir(home, entries...)

		env := newTestEnv(t, fsys)
		a := env.app
		env.connectOK()
		destDir := t.TempDir()
		if err := a.StartDownloadEntriesForGen(a.SessionGen(), entries, destDir); err != nil {
			t.Fatalf("StartDownloadEntriesForGen: %v", err)
		}
		banner := downloadWaitFinished(env, BannerError, "batch per-file error")
		if banner.Action != ActionNone || !containsAll(banner.Message, "fail.txt", "已完成 1/2", "没有权限读取远程文件") {
			t.Fatalf("batch error banner = %#v", banner)
		}
		if got := fileText(t, filepath.Join(destDir, "ok.txt")); got != string(firstData) {
			t.Errorf("completed file ok.txt = %q, want %q", got, firstData)
		}
		if pathExists(filepath.Join(destDir, "fail.txt")) || pathExists(filepath.Join(destDir, "fail.txt.part")) {
			t.Fatal("failed file or its .part remains")
		}
		if a.Phase.Peek() != PhaseConnected || !fsys.allReadersClosed() {
			t.Fatalf("unexpected state after per-file error: phase=%v closed=%v", a.Phase.Peek(), fsys.allReadersClosed())
		}
	})

	t.Run("disconnect mid-batch", func(t *testing.T) {
		fsys := newFakeFS(home)
		fsys.setFile(firstPath, firstData)
		fsys.setFile(secondPath, secondData)
		fsys.setReaderHook(secondPath, func(ctx context.Context, r *fakeReader, p []byte, off int64) (int, error) {
			return 0, remote.Wrap(remote.KindDisconnected, "read", errors.New("lost link"))
		})
		entries := []remote.Entry{fileEntry(firstPath, firstData, mod), fileEntry(secondPath, secondData, mod)}
		fsys.setDir(home, entries...)

		env := newTestEnv(t, fsys)
		a := env.app
		env.connectOK()
		destDir := t.TempDir()
		if err := a.StartDownloadEntriesForGen(a.SessionGen(), entries, destDir); err != nil {
			t.Fatalf("StartDownloadEntriesForGen: %v", err)
		}
		env.pumpUntil("batch disconnect", func() bool {
			b := a.Banner.Peek()
			return a.Phase.Peek() == PhaseDisconnected && b != nil && b.Kind == BannerDisconnected && a.Download.Peek() == nil
		})
		a.background.Wait()
		if b := a.Banner.Peek(); b.Action != ActionReconnect {
			t.Fatalf("disconnect banner = %#v, want ActionReconnect", b)
		}
		if got := fileText(t, filepath.Join(destDir, "ok.txt")); got != string(firstData) {
			t.Errorf("completed file ok.txt = %q, want %q", got, firstData)
		}
		if pathExists(filepath.Join(destDir, "fail.txt")) || pathExists(filepath.Join(destDir, "fail.txt.part")) {
			t.Fatal("disconnected file or its .part remains")
		}
		if !fsys.allReadersClosed() {
			t.Fatal("remote readers remain open after batch disconnect")
		}
	})
}
