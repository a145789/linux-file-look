package app

import (
	"context"
	"errors"
	"io/fs"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"linux-file-look/internal/remote"
)

func noticeSeqOf(a *App) uint64 {
	if n := a.Notice.Peek(); n != nil {
		return n.Seq
	}
	return 0
}

func waitNoticeAfter(env *testEnv, after uint64, desc string) *Notice {
	env.t.Helper()
	env.pumpUntil(desc, func() bool {
		n := env.app.Notice.Peek()
		return n != nil && n.Seq > after
	})
	return env.app.Notice.Peek()
}

func TestKnownBinaryPreviewRejectedWithTargetedNotice(t *testing.T) {
	home := "/home/alice"
	zipPath := home + "/archive.zip"
	zipData := []byte("PK\x03\x04 deliberately ASCII known-binary extension")
	fsys := newFakeFS(home)
	fsys.setFile(zipPath, zipData)
	fsys.setDir(home, fileEntry(zipPath, zipData, time.Time{}))
	env := newTestEnv(t, fsys)
	a := env.app
	env.connectOK()
	var opened []viewerOpenCall
	a.SetViewerHooks(func(v *Viewer, created bool) { opened = append(opened, viewerOpenCall{v, created}) }, nil)
	tab := a.primaryTab()

	// Known binary extensions are rejected synchronously from ActivateEntry,
	// targeted at the browser window that initiated the open.
	a.ActivateEntry(env.entryAt(zipPath))
	n := a.Notice.Peek()
	if n == nil || n.Kind != NoticeInfo || n.Title != "不支持预览此类型" || n.Description != "“archive.zip”无法在应用内预览。" || n.WindowID != tab.window.ID {
		t.Fatalf("known binary Notice = %#v, want info targeted at %q", n, tab.window.ID)
	}
	if len(a.Viewers()) != 0 || a.ViewerForPath(zipPath) != nil || len(opened) != 0 {
		t.Fatalf("known binary created a viewer or hook call: viewers=%v opened=%+v", a.Viewers(), opened)
	}
	if got := fsys.openCount(zipPath); got != 0 {
		t.Fatalf("known binary Open count=%d, want 0", got)
	}
	if a.Banner.Peek() != nil {
		t.Fatalf("known binary rejection used top banner: %#v", a.Banner.Peek())
	}

	// The direct synchronous API applies the same policy; without a browser
	// window it publishes an app-wide notice and still returns nil.
	prev := n.Seq
	if v := a.OpenViewer(env.entryAt(zipPath)); v != nil {
		t.Fatalf("OpenViewer(archive.zip) = %v, want nil", v)
	}
	n = a.Notice.Peek()
	if n == nil || n.Seq <= prev || n.Kind != NoticeInfo || n.Title != "不支持预览此类型" || n.Description != "“archive.zip”无法在应用内预览。" || n.WindowID != "" {
		t.Fatalf("direct known binary Notice = %#v", n)
	}
	if len(a.Viewers()) != 0 || len(opened) != 0 || fsys.openCount(zipPath) != 0 || a.Banner.Peek() != nil {
		t.Fatalf("direct known binary rejection side effects: viewers=%v opened=%+v opens=%d banner=%#v", a.Viewers(), opened, fsys.openCount(zipPath), a.Banner.Peek())
	}
}

func TestTextCandidatePreflightRejectsSniffedBinaryBeforeViewer(t *testing.T) {
	home := "/home/alice"
	cases := []struct {
		name string
		file string
		data []byte
	}{
		{"txt extension", "payload.txt", []byte("looks like text\x00but is binary")},
		{"no extension", "README", []byte{0xff, 0xfe, 0xfd, 0xfc, 0xfb, 0x00, 'a', 'b'}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := home + "/" + tc.file
			fsys := newFakeFS(home)
			fsys.setFile(path, tc.data)
			fsys.setDir(home, fileEntry(path, tc.data, time.Time{}))
			env := newTestEnv(t, fsys)
			a := env.app
			env.connectOK()
			var opened []viewerOpenCall
			a.SetViewerHooks(func(v *Viewer, created bool) { opened = append(opened, viewerOpenCall{v, created}) }, nil)

			entered := make(chan struct{})
			release := make(chan struct{})
			var enterOnce, releaseOnce sync.Once
			var reads atomic.Int32
			defer closeChannelOnce(release, &releaseOnce)
			fsys.setReaderHook(path, func(ctx context.Context, r *fakeReader, p []byte, off int64) (int, error) {
				if reads.Add(1) == 1 {
					closeChannelOnce(entered, &enterOnce)
					<-release // hold the preflight before any verdict
				}
				return readAtBytes(r.data, p, off)
			})

			a.ActivateEntry(env.entryAt(path))
			waitClosed(t, entered, "text preflight read entered")
			if a.ViewerForPath(path) != nil || len(a.Viewers()) != 0 || len(opened) != 0 || a.Notice.Peek() != nil {
				t.Fatalf("pending preflight exposed a viewer/notice: viewers=%v opened=%+v notice=%#v", a.Viewers(), opened, a.Notice.Peek())
			}
			if a.Selected.PeekLen() != 1 {
				t.Fatalf("activation did not select the candidate synchronously: selected=%d", a.Selected.PeekLen())
			}

			closeChannelOnce(release, &releaseOnce)
			n := waitNoticeAfter(env, 0, "sniffed binary notice")
			if n.Kind != NoticeInfo || n.Title != "不支持预览此类型" || n.Description != "“"+tc.file+"”无法在应用内预览。" || n.WindowID != a.primaryTab().window.ID {
				t.Fatalf("sniffed binary Notice = %#v", n)
			}
			if a.ViewerForPath(path) != nil || len(a.Viewers()) != 0 || len(opened) != 0 {
				t.Fatalf("sniffed binary created viewer/hook: viewers=%v opened=%+v", a.Viewers(), opened)
			}
			if got := fsys.openCount(path); got != 1 {
				t.Fatalf("preflight Open count=%d, want 1", got)
			}
			env.pumpUntil("preflight reader closed", func() bool { return fsys.allReadersClosed() })
			if a.Banner.Peek() != nil {
				t.Fatalf("sniffed binary rejection used top banner: %#v", a.Banner.Peek())
			}
		})
	}
}

func TestEmptyTextCandidateStillOpensViewerFromSinglePreflightRead(t *testing.T) {
	home := "/home/alice"
	emptyTxt := home + "/empty.txt"
	emptyBare := home + "/EMPTY"
	fsys := newFakeFS(home)
	fsys.setFile(emptyTxt, []byte{})
	fsys.setFile(emptyBare, []byte{})
	fsys.setDir(home,
		fileEntry(emptyTxt, []byte{}, time.Time{}),
		fileEntry(emptyBare, []byte{}, time.Time{}),
	)
	env := newTestEnv(t, fsys)
	a := env.app
	env.connectOK()
	var opened []viewerOpenCall
	a.SetViewerHooks(func(v *Viewer, created bool) { opened = append(opened, viewerOpenCall{v, created}) }, nil)

	for i, path := range []string{emptyTxt, emptyBare} {
		a.ActivateEntry(env.entryAt(path))
		if got := a.ViewerForPath(path); got != nil {
			t.Fatalf("empty candidate %q created a viewer before its preflight was pumped", path)
		}
		env.pumpUntil("empty viewer "+path, func() bool { return a.ViewerForPath(path) != nil })
		v := a.ViewerForPath(path)
		m := v.Preview.Peek()
		if m == nil || m.Phase != PreviewReady || m.Kind != PreviewText || !m.Empty || m.Message != "空文件" || m.Text != "" || m.Truncated || !m.CanDownload || m.CanRetry {
			t.Fatalf("empty viewer %q = %+v", path, m)
		}
		if !v.CanDownload() {
			t.Fatalf("empty viewer %q should allow download", path)
		}
		if got := fsys.openCount(path); got != 1 {
			t.Fatalf("empty file %q Open count=%d, want 1 (preflight only)", path, got)
		}
		if len(opened) != i+1 || opened[i].v != v || !opened[i].created {
			t.Fatalf("empty file hooks = %+v, want newly created viewer at %d", opened, i)
		}
		if a.Notice.Peek() != nil || a.Banner.Peek() != nil {
			t.Fatalf("empty file raised notice/banner: notice=%#v banner=%#v", a.Notice.Peek(), a.Banner.Peek())
		}
	}
}

func TestSupportedTypesOpenNormallyAndExistingViewerStillFocuses(t *testing.T) {
	home := "/home/alice"
	notePath := home + "/note.txt"
	mdPath := home + "/guide.md"
	picPath := home + "/pic.png"
	clipPath := home + "/clip.mp4"
	noteData := []byte("hello note body")
	mdData := []byte("# Guide\n\n**bold**")
	picData := testPNG(t, 2, 2)
	clipData := []byte("video bytes")
	fsys := newFakeFS(home)
	fsys.setFile(notePath, noteData)
	fsys.setFile(mdPath, mdData)
	fsys.setFile(picPath, picData)
	fsys.setFile(clipPath, clipData)
	fsys.setDir(home,
		fileEntry(notePath, noteData, time.Time{}),
		fileEntry(mdPath, mdData, time.Time{}),
		fileEntry(picPath, picData, time.Time{}),
		fileEntry(clipPath, clipData, time.Time{}),
	)
	env := newTestEnv(t, fsys)
	a := env.app
	env.connectOK()
	var opened []viewerOpenCall
	a.SetViewerHooks(func(v *Viewer, created bool) { opened = append(opened, viewerOpenCall{v, created}) }, nil)

	noteEntry := env.entryAt(notePath)
	noteViewer := env.activateViewer(notePath)
	m := env.waitViewer("supported text", noteViewer, PreviewReady)
	if m.Kind != PreviewText || m.Text != string(noteData) || !m.CanDownload || noteViewer.CanDownload() != true {
		t.Fatalf("supported text viewer = %+v", m)
	}
	if len(opened) != 1 || opened[0].v != noteViewer || !opened[0].created || fsys.openCount(notePath) != 1 || a.Notice.Peek() != nil {
		t.Fatalf("text preflight side effects: opened=%+v opens=%d notice=%#v", opened, fsys.openCount(notePath), a.Notice.Peek())
	}

	// Same path again, both via the direct API and tab activation: focus the
	// existing viewer, call the hook with created=false, read nothing new.
	if got := a.OpenViewer(noteEntry); got != noteViewer {
		t.Fatalf("OpenViewer(same text) = %v, want %v", got, noteViewer)
	}
	a.ActivateEntry(noteEntry)
	if len(opened) != 3 || opened[1].v != noteViewer || opened[1].created || opened[2].v != noteViewer || opened[2].created {
		t.Fatalf("focus hooks = %+v, want existing viewer with created=false twice", opened)
	}
	if fsys.openCount(notePath) != 1 || len(a.Viewers()) != 1 || a.Notice.Peek() != nil {
		t.Fatalf("same-path focus reread or notified: opens=%d viewers=%v notice=%#v", fsys.openCount(notePath), a.Viewers(), a.Notice.Peek())
	}

	// Even if the file later becomes sniffed-binary on disk, an already open
	// viewer is still focused and never rejected or reread.
	fsys.setFile(notePath, []byte{0, 1, 2, 3})
	a.ActivateEntry(noteEntry)
	if len(opened) != 4 || opened[3].v != noteViewer || opened[3].created {
		t.Fatalf("focus after file changed = %+v, want existing viewer with created=false", opened[3])
	}
	if fsys.openCount(notePath) != 1 || a.Notice.Peek() != nil || noteViewer.Preview.Peek().Text != string(noteData) {
		t.Fatalf("existing viewer disturbed after file changed: opens=%d notice=%#v preview=%+v", fsys.openCount(notePath), a.Notice.Peek(), noteViewer.Preview.Peek())
	}

	// Markdown remains parsed in the preflight result and opens from one read.
	mdViewer := env.activateViewer(mdPath)
	mm := env.waitViewer("markdown preflight", mdViewer, PreviewReady)
	if mm.Kind != PreviewText || !mm.Markdown || mm.MarkdownText == nil || mm.Text != string(mdData) || fsys.openCount(mdPath) != 1 {
		t.Fatalf("markdown from preflight = %+v opens=%d", mm, fsys.openCount(mdPath))
	}

	// Images and videos keep their synchronous open path.
	a.ActivateEntry(env.entryAt(picPath))
	picViewer := a.ViewerForPath(picPath)
	if picViewer == nil {
		t.Fatal("image did not open synchronously")
	}
	pm := env.waitViewer("image ready", picViewer, PreviewReady)
	if pm.Kind != PreviewImage || pm.Image == nil || pm.ImageWidth != 2 || pm.ImageHeight != 2 || !picViewer.CanDownload() {
		t.Fatalf("image viewer = %+v", pm)
	}
	a.ActivateEntry(env.entryAt(clipPath))
	clipViewer := a.ViewerForPath(clipPath)
	if clipViewer == nil {
		t.Fatal("video did not open synchronously")
	}
	vm := env.waitViewer("video ready", clipViewer, PreviewReady)
	if vm.Kind != PreviewVideo || vm.Token == "" || vm.VideoURL == "" || !clipViewer.CanDownload() {
		t.Fatalf("video viewer = %+v", vm)
	}
	if fsys.openCount(picPath) != 1 || fsys.openCount(clipPath) != 0 {
		t.Fatalf("image/video open counts = %d/%d, want 1/0", fsys.openCount(picPath), fsys.openCount(clipPath))
	}
	if len(a.Viewers()) != 4 || len(opened) != 7 || a.Notice.Peek() != nil || a.Banner.Peek() != nil {
		t.Fatalf("supported types final state: viewers=%d opened=%d notice=%#v banner=%#v", len(a.Viewers()), len(opened), a.Notice.Peek(), a.Banner.Peek())
	}
}

func TestOpenPreviewEntriesBatchReportsSkippedCountOnce(t *testing.T) {
	home := "/home/alice"
	goodA := home + "/a-good.txt"
	goodB := home + "/b-good.txt"
	fakeText := home + "/disguised.dat"
	zipPath := home + "/archive.zip"
	blobPath := home + "/blob.bin"
	picPath := home + "/pic.png"
	docsPath := home + "/docs"
	linkPath := home + "/link.txt"
	fifoPath := home + "/fifo"
	goodAData := []byte("alpha body")
	goodBData := []byte("beta body")
	fakeData := []byte("plain prefix\x00binary payload")
	zipData := []byte("ASCII zip is still known binary")
	blobData := []byte{1, 2, 3, 4}
	picData := testPNG(t, 2, 2)

	fsys := newFakeFS(home)
	for path, data := range map[string][]byte{
		goodA: goodAData, goodB: goodBData, fakeText: fakeData,
		zipPath: zipData, blobPath: blobData, picPath: picData,
	} {
		fsys.setFile(path, data)
	}
	fsys.setDir(home,
		fileEntry(goodA, goodAData, time.Time{}),
		fileEntry(fakeText, fakeData, time.Time{}),
		fileEntry(zipPath, zipData, time.Time{}),
		fileEntry(goodB, goodBData, time.Time{}),
		fileEntry(picPath, picData, time.Time{}),
		fileEntry(blobPath, blobData, time.Time{}),
		dirEntry(docsPath, time.Time{}),
		symlinkEntry(linkPath, time.Time{}),
		remote.Entry{Path: fifoPath, Name: "fifo", Mode: fs.ModeNamedPipe | 0o600, Type: "other"},
	)
	env := newTestEnv(t, fsys)
	a := env.app
	env.connectOK()
	var opened []viewerOpenCall
	a.SetViewerHooks(func(v *Viewer, created bool) { opened = append(opened, viewerOpenCall{v, created}) }, nil)
	tab := a.primaryTab()
	entries := []remote.Entry{
		env.entryAt(goodA), env.entryAt(fakeText), env.entryAt(zipPath),
		env.entryAt(goodB), env.entryAt(picPath), env.entryAt(docsPath),
		env.entryAt(linkPath), env.entryAt(fifoPath),
	}

	// Hold the sniffed-binary probe so the batch cannot report its final count
	// until every asynchronous candidate has settled.
	entered := make(chan struct{})
	release := make(chan struct{})
	var enterOnce, releaseOnce sync.Once
	var fakeReads atomic.Int32
	defer closeChannelOnce(release, &releaseOnce)
	fsys.setReaderHook(fakeText, func(ctx context.Context, r *fakeReader, p []byte, off int64) (int, error) {
		if fakeReads.Add(1) == 1 {
			closeChannelOnce(entered, &enterOnce)
			<-release
		}
		return readAtBytes(r.data, p, off)
	})

	out := a.OpenPreviewEntriesForTab(tab, entries)
	waitClosed(t, entered, "batch sniffed binary read entered")
	if len(out) != 1 || out[0] != a.ViewerForPath(picPath) {
		t.Fatalf("synchronous batch viewers = %v, want only the image", out)
	}
	if a.Notice.Peek() != nil || a.ViewerForPath(fakeText) != nil || a.ViewerForPath(goodA) != nil || a.ViewerForPath(goodB) != nil {
		t.Fatalf("batch emitted notice or created text viewers before probes settled: notice=%#v viewers=%v", a.Notice.Peek(), a.Viewers())
	}
	if len(opened) != 1 || opened[0].v != out[0] || !opened[0].created {
		t.Fatalf("hooks while text probes pending = %+v, want only the image", opened)
	}

	closeChannelOnce(release, &releaseOnce)
	env.pumpUntil("partial batch settled", func() bool {
		n := a.Notice.Peek()
		return n != nil && a.ViewerForPath(goodA) != nil && a.ViewerForPath(goodB) != nil
	})
	env.pumpUntil("partial batch queue drained", func() bool { return env.sched.pendingCount() == 0 })
	n := a.Notice.Peek()
	if n.Kind != NoticeInfo || n.Seq != 1 || n.Title != "已跳过 2 个不支持预览的文件" || n.Description != "其余文件已在新窗口中打开或聚焦。" || n.WindowID != tab.window.ID {
		t.Fatalf("partial batch Notice = %#v, want one info notice for 2 skipped files", n)
	}
	vA, vB := a.ViewerForPath(goodA), a.ViewerForPath(goodB)
	if vA == nil || vB == nil || a.ViewerForPath(fakeText) != nil || a.ViewerForPath(zipPath) != nil {
		t.Fatalf("batch viewer registry wrong: viewers=%v", a.Viewers())
	}
	if len(a.Viewers()) != 3 || a.Viewers()[0] != out[0] || len(opened) != 3 {
		t.Fatalf("partial batch opened wrong viewers/hooks: viewers=%v hooks=%+v", a.Viewers(), opened)
	}
	for i, want := range []*Viewer{out[0], vA, vB} {
		found := false
		for _, call := range opened {
			if call.v == want && call.created {
				found = true
			}
		}
		if !found {
			t.Fatalf("hook %d did not report created viewer %v created=true; hooks=%+v", i, want, opened)
		}
	}
	if env.waitViewer("batch text A", vA, PreviewReady).Text != string(goodAData) || env.waitViewer("batch text B", vB, PreviewReady).Text != string(goodBData) {
		t.Fatalf("batch text viewers did not materialize their preflight content")
	}
	if fsys.openCount(fakeText) != 1 || fsys.openCount(goodA) != 1 || fsys.openCount(goodB) != 1 || fsys.openCount(picPath) != 1 || fsys.openCount(zipPath) != 0 {
		t.Fatalf("batch open counts fake=%d goodA=%d goodB=%d pic=%d zip=%d, want 1/1/1/1/0", fsys.openCount(fakeText), fsys.openCount(goodA), fsys.openCount(goodB), fsys.openCount(picPath), fsys.openCount(zipPath))
	}
	if fsys.openCount(docsPath) != 0 || fsys.openCount(linkPath) != 0 || fsys.openCount(fifoPath) != 0 {
		t.Fatalf("non-file entries were opened: %v", fsys.openCallSnapshot())
	}

	// Repeating the action reuses the three viewers, starts one fresh probe
	// for the sniffed file, and emits one new notice with the same count.
	prev := n.Seq
	out2 := a.OpenPreviewEntriesForTab(tab, entries)
	if len(out2) != 3 || out2[0] != vA || out2[1] != vB || out2[2] != out[0] {
		t.Fatalf("second batch sync viewers = %v, want existing [goodA goodB image]", out2)
	}
	n = waitNoticeAfter(env, prev, "second batch skip notice")
	if n.Kind != NoticeInfo || n.Title != "已跳过 2 个不支持预览的文件" || n.Description != "其余文件已在新窗口中打开或聚焦。" || n.WindowID != tab.window.ID {
		t.Fatalf("second batch Notice = %#v", n)
	}
	if len(a.Viewers()) != 3 || fsys.openCount(goodA) != 1 || fsys.openCount(goodB) != 1 || fsys.openCount(picPath) != 1 {
		t.Fatalf("second batch reread supported viewers: viewers=%d opens=%d/%d/%d", len(a.Viewers()), fsys.openCount(goodA), fsys.openCount(goodB), fsys.openCount(picPath))
	}

	// All unsupported, mixing a sniffed-binary candidate and a known binary:
	// no viewer is created and one notice reports both skipped files.
	prev = n.Seq
	viewerCount, hookCount := len(a.Viewers()), len(opened)
	if got := a.OpenPreviewEntriesForTab(tab, []remote.Entry{env.entryAt(fakeText), env.entryAt(zipPath), env.entryAt(docsPath), env.entryAt(linkPath), env.entryAt(fifoPath)}); len(got) != 0 {
		t.Fatalf("all-unsupported batch returned viewers: %v", got)
	}
	n = waitNoticeAfter(env, prev, "all-unsupported sniffed batch notice")
	if n.Kind != NoticeInfo || n.Title != "已跳过 2 个不支持预览的文件" || n.Description != "所选文件均不支持预览，未打开新窗口。" || n.WindowID != tab.window.ID {
		t.Fatalf("all-unsupported sniffed Notice = %#v", n)
	}
	if len(a.Viewers()) != viewerCount || len(opened) != hookCount || a.ViewerForPath(fakeText) != nil || a.ViewerForPath(zipPath) != nil {
		t.Fatalf("all-unsupported sniffed batch created viewer/hook: viewers=%v hooks=%+v", a.Viewers(), opened)
	}
	if fsys.openCount(zipPath) != 0 || fsys.openCount(fakeText) != 3 {
		t.Fatalf("all-unsupported sniffed open counts zip=%d fake=%d, want 0/3", fsys.openCount(zipPath), fsys.openCount(fakeText))
	}

	// All known binaries settle synchronously: one notice, no viewer.
	prev = n.Seq
	if got := a.OpenPreviewEntriesForTab(tab, []remote.Entry{env.entryAt(zipPath), env.entryAt(blobPath)}); len(got) != 0 {
		t.Fatalf("all-known-binary batch returned viewers: %v", got)
	}
	n = a.Notice.Peek()
	if n == nil || n.Seq <= prev || n.Kind != NoticeInfo || n.Title != "已跳过 2 个不支持预览的文件" || n.Description != "所选文件均不支持预览，未打开新窗口。" || n.WindowID != tab.window.ID {
		t.Fatalf("all-known-binary Notice = %#v", n)
	}
	if len(a.Viewers()) != viewerCount || len(opened) != hookCount || fsys.openCount(zipPath) != 0 || fsys.openCount(blobPath) != 0 || a.Banner.Peek() != nil {
		t.Fatalf("all-known-binary side effects: viewers=%v hooks=%+v opens=%d/%d banner=%#v", a.Viewers(), opened, fsys.openCount(zipPath), fsys.openCount(blobPath), a.Banner.Peek())
	}
}

func TestPendingPreflightCanceledWithoutNotice(t *testing.T) {
	home := "/home/alice"
	binaryPath := home + "/slow.txt"
	goodPath := home + "/good.txt"
	binaryData := []byte("starts as text\x00then binary")
	goodData := []byte("good body")
	newEnv := func(t *testing.T) (*testEnv, *fakeFS, *App, remote.Entry, remote.Entry) {
		t.Helper()
		fsys := newFakeFS(home)
		fsys.setFile(binaryPath, binaryData)
		fsys.setFile(goodPath, goodData)
		fsys.setDir(home,
			fileEntry(binaryPath, binaryData, time.Time{}),
			fileEntry(goodPath, goodData, time.Time{}),
		)
		env := newTestEnv(t, fsys)
		env.connectOK()
		return env, fsys, env.app, env.entryAt(binaryPath), env.entryAt(goodPath)
	}
	// blockRead holds the first read until release, ignoring cancellation.
	blockRead := func(fsys *fakeFS, path string) (entered chan struct{}, release func()) {
		entered = make(chan struct{})
		releaseCh := make(chan struct{})
		var releaseOnce sync.Once
		release = func() { releaseOnce.Do(func() { close(releaseCh) }) }
		var enterOnce sync.Once
		fsys.setReaderHook(path, func(ctx context.Context, r *fakeReader, p []byte, off int64) (int, error) {
			enterOnce.Do(func() { close(entered) })
			<-releaseCh
			return readAtBytes(r.data, p, off)
		})
		return entered, release
	}

	t.Run("new activation supersedes", func(t *testing.T) {
		env, fsys, a, binaryEntry, goodEntry := newEnv(t)
		var opened []viewerOpenCall
		a.SetViewerHooks(func(v *Viewer, created bool) { opened = append(opened, viewerOpenCall{v, created}) }, nil)
		entered, release := blockRead(fsys, binaryPath)
		defer release()
		a.ActivateEntry(binaryEntry)
		waitClosed(t, entered, "slow preflight entered")

		a.ActivateEntry(goodEntry)
		env.pumpUntil("superseding text viewer", func() bool { return a.ViewerForPath(goodPath) != nil })
		release()
		env.pumpUntil("late superseded preflight drained", func() bool {
			return env.sched.pendingCount() == 0 && fsys.allReadersClosed()
		})
		if a.Notice.Peek() != nil || a.ViewerForPath(binaryPath) != nil || a.ViewerForPath(goodPath) == nil {
			t.Fatalf("superseded preflight polluted state: notice=%#v viewers=%v", a.Notice.Peek(), a.Viewers())
		}
		if len(a.Viewers()) != 1 || len(opened) != 1 || opened[0].v != a.ViewerForPath(goodPath) || !opened[0].created {
			t.Fatalf("superseded preflight hooks/viewers wrong: opened=%+v viewers=%v", opened, a.Viewers())
		}
		if fsys.openCount(binaryPath) != 1 || fsys.openCount(goodPath) != 1 || a.Banner.Peek() != nil || a.Phase.Peek() != PhaseConnected {
			t.Fatalf("superseded preflight side effects: opens=%d/%d banner=%#v phase=%v", fsys.openCount(binaryPath), fsys.openCount(goodPath), a.Banner.Peek(), a.Phase.Peek())
		}
	})

	t.Run("closing the initiating tab cancels", func(t *testing.T) {
		env, fsys, a, binaryEntry, _ := newEnv(t)
		var opened []viewerOpenCall
		a.SetViewerHooks(func(v *Viewer, created bool) { opened = append(opened, viewerOpenCall{v, created}) }, nil)
		main := a.BrowserWindows()[0]
		tab := main.AddTab()
		env.waitTabReady("second tab ready", tab, home)
		entered, release := blockRead(fsys, binaryPath)
		defer release()
		tab.ActivateEntry(binaryEntry)
		waitClosed(t, entered, "detached-tab preflight entered")
		if tab.activateCancel == nil {
			t.Fatal("pending text preflight has no tab cancel hook")
		}
		for i, candidate := range main.Tabs.Peek() {
			if candidate == tab {
				main.CloseTab(i)
				break
			}
		}
		if !tab.closed || tab.activateCancel != nil {
			t.Fatalf("closing tab left preflight state: closed=%v cancelNil=%v", tab.closed, tab.activateCancel == nil)
		}
		release()
		env.pumpUntil("closed-tab preflight drained", func() bool {
			return env.sched.pendingCount() == 0 && fsys.allReadersClosed()
		})
		if a.Notice.Peek() != nil || len(a.Viewers()) != 0 || len(opened) != 0 {
			t.Fatalf("closed-tab preflight leaked side effects: notice=%#v viewers=%v opened=%+v", a.Notice.Peek(), a.Viewers(), opened)
		}
		if a.Banner.Peek() != nil || a.Phase.Peek() != PhaseConnected || fsys.openCount(binaryPath) != 1 {
			t.Fatalf("closed-tab preflight side effects: banner=%#v phase=%v opens=%d", a.Banner.Peek(), a.Phase.Peek(), fsys.openCount(binaryPath))
		}
	})

	t.Run("closing the initiating tab cancels a pending batch", func(t *testing.T) {
		env, fsys, a, binaryEntry, goodEntry := newEnv(t)
		var opened []viewerOpenCall
		a.SetViewerHooks(func(v *Viewer, created bool) { opened = append(opened, viewerOpenCall{v, created}) }, nil)
		main := a.BrowserWindows()[0]
		tab := main.AddTab()
		env.waitTabReady("batch cancel tab ready", tab, home)
		entered, release := blockRead(fsys, binaryPath)
		defer release()
		if out := a.OpenPreviewEntriesForTab(tab, []remote.Entry{binaryEntry, goodEntry}); len(out) != 0 {
			t.Fatalf("pending text batch returned synchronous viewers: %v", out)
		}
		waitClosed(t, entered, "pending batch preflight entered")
		for i, candidate := range main.Tabs.Peek() {
			if candidate == tab {
				main.CloseTab(i)
				break
			}
		}
		release()
		env.pumpUntil("closed-tab batch drained", func() bool {
			return env.sched.pendingCount() == 0 && fsys.allReadersClosed()
		})
		if a.Notice.Peek() != nil || len(a.Viewers()) != 0 || len(opened) != 0 || a.ViewerForPath(binaryPath) != nil || a.ViewerForPath(goodPath) != nil {
			t.Fatalf("closed-tab batch leaked side effects: notice=%#v viewers=%v opened=%+v", a.Notice.Peek(), a.Viewers(), opened)
		}
		if a.Banner.Peek() != nil || a.Phase.Peek() != PhaseConnected || fsys.openCount(binaryPath) != 1 {
			t.Fatalf("closed-tab batch side effects: banner=%#v phase=%v opens=%d", a.Banner.Peek(), a.Phase.Peek(), fsys.openCount(binaryPath))
		}
	})

	t.Run("manual disconnect cancels", func(t *testing.T) {
		env, fsys, a, binaryEntry, _ := newEnv(t)
		var opened []viewerOpenCall
		a.SetViewerHooks(func(v *Viewer, created bool) { opened = append(opened, viewerOpenCall{v, created}) }, nil)
		entered, release := blockRead(fsys, binaryPath)
		defer release()
		a.ActivateEntry(binaryEntry)
		waitClosed(t, entered, "pre-disconnect preflight entered")
		a.Disconnect()
		if a.Phase.Peek() != PhaseDisconnected {
			t.Fatalf("Disconnect left phase=%v", a.Phase.Peek())
		}
		release()
		env.pumpUntil("disconnect preflight drained", func() bool {
			return env.sched.pendingCount() == 0 && fsys.allReadersClosed()
		})
		if a.Notice.Peek() != nil || a.ViewerForPath(binaryPath) != nil || len(a.Viewers()) != 0 || len(opened) != 0 {
			t.Fatalf("disconnect let preflight deliver: notice=%#v viewers=%v opened=%+v", a.Notice.Peek(), a.Viewers(), opened)
		}
		if a.Banner.Peek() != nil || fsys.openCount(binaryPath) != 1 {
			t.Fatalf("manual disconnect preflight side effects: banner=%#v opens=%d", a.Banner.Peek(), fsys.openCount(binaryPath))
		}
	})

	t.Run("transport failure during preflight disconnects without notice", func(t *testing.T) {
		env, fsys, a, binaryEntry, _ := newEnv(t)
		var opened []viewerOpenCall
		a.SetViewerHooks(func(v *Viewer, created bool) { opened = append(opened, viewerOpenCall{v, created}) }, nil)
		fsys.setOpenError(binaryPath, remote.Wrap(remote.KindDisconnected, "open", errors.New("transport reset")))
		a.ActivateEntry(binaryEntry)
		env.pumpUntil("transport drop during preflight", func() bool {
			return a.Phase.Peek() == PhaseDisconnected && a.Dropped.Peek()
		})
		env.pumpUntil("transport preflight drained", func() bool { return env.sched.pendingCount() == 0 && fsys.allReadersClosed() })
		if a.Notice.Peek() != nil || len(a.Viewers()) != 0 || len(opened) != 0 {
			t.Fatalf("transport failure delivered preview rejection: notice=%#v viewers=%v opened=%+v", a.Notice.Peek(), a.Viewers(), opened)
		}
		if b := a.Banner.Peek(); b == nil || b.Kind != BannerDisconnected || b.Action != ActionReconnect {
			t.Fatalf("transport failure banner = %#v, want disconnect/reconnect", b)
		}
	})

	t.Run("shutdown cancels", func(t *testing.T) {
		env, fsys, a, binaryEntry, _ := newEnv(t)
		var opened []viewerOpenCall
		a.SetViewerHooks(func(v *Viewer, created bool) { opened = append(opened, viewerOpenCall{v, created}) }, nil)
		entered := make(chan struct{})
		var enterOnce sync.Once
		fsys.setReaderHook(binaryPath, func(ctx context.Context, r *fakeReader, p []byte, off int64) (int, error) {
			enterOnce.Do(func() { close(entered) })
			<-ctx.Done()
			return 0, ctx.Err()
		})
		a.ActivateEntry(binaryEntry)
		waitClosed(t, entered, "pre-shutdown preflight entered")
		a.Shutdown()
		for env.sched.runOne() {
		}
		if a.Notice.Peek() != nil || len(a.Viewers()) != 0 || len(opened) != 0 {
			t.Fatalf("shutdown allowed preflight delivery: notice=%#v viewers=%v opened=%+v", a.Notice.Peek(), a.Viewers(), opened)
		}
		if !fsys.allReadersClosed() {
			t.Fatalf("shutdown left preflight reader open: %v", fsys.readerSnapshot())
		}
	})
}

func TestPreflightReadErrorOpensRetryableViewerOnce(t *testing.T) {
	home := "/home/alice"
	path := home + "/report.txt"
	data := []byte("recovered report body")
	fsys := newFakeFS(home)
	fsys.setFile(path, data)
	fsys.setDir(home, fileEntry(path, data, time.Time{}))
	fsys.setOpenError(path, remote.Wrap(remote.KindPermission, "open", fs.ErrPermission))
	env := newTestEnv(t, fsys)
	a := env.app
	env.connectOK()
	var opened []viewerOpenCall
	a.SetViewerHooks(func(v *Viewer, created bool) { opened = append(opened, viewerOpenCall{v, created}) }, nil)

	a.ActivateEntry(env.entryAt(path))
	env.pumpUntil("permission error viewer materialized", func() bool { return a.ViewerForPath(path) != nil })
	v := a.ViewerForPath(path)
	m := v.Preview.Peek()
	if m == nil || m.Phase != PreviewError || m.Kind != PreviewText || !m.CanRetry || !m.CanDownload || m.Message != "没有权限读取该文件。" {
		t.Fatalf("error viewer after preflight = %+v", m)
	}
	if fsys.openCount(path) != 1 || len(opened) != 1 || opened[0].v != v || !opened[0].created || a.Notice.Peek() != nil {
		t.Fatalf("error viewer/preflight side effects: opens=%d opened=%+v notice=%#v", fsys.openCount(path), opened, a.Notice.Peek())
	}
	if !fsys.allReadersClosed() {
		t.Fatalf("failed preflight reader still open: %v", fsys.readerSnapshot())
	}

	fsys.setOpenError(path, nil)
	v.Retry()
	ready := env.waitViewer("retry after failed preflight", v, PreviewReady)
	if ready.Kind != PreviewText || ready.Text != string(data) || ready.CanRetry || fsys.openCount(path) != 2 {
		t.Fatalf("retried viewer = %+v opens=%d, want recovered text after one retry read", ready, fsys.openCount(path))
	}
	if len(a.Viewers()) != 1 || len(opened) != 1 || a.Notice.Peek() != nil || a.Banner.Peek() != nil {
		t.Fatalf("retry side effects: viewers=%v opened=%+v notice=%#v banner=%#v", a.Viewers(), opened, a.Notice.Peek(), a.Banner.Peek())
	}
}

func TestPendingTextProbeCoalescesByPathAcrossRequests(t *testing.T) {
	home := "/home/alice"
	path := home + "/slow.txt"
	data := []byte("plain text body")
	fsys := newFakeFS(home)
	fsys.setFile(path, data)
	fsys.setDir(home, fileEntry(path, data, time.Time{}))
	env := newTestEnv(t, fsys)
	a := env.app
	env.connectOK()
	var opened []viewerOpenCall
	a.SetViewerHooks(func(v *Viewer, created bool) { opened = append(opened, viewerOpenCall{v, created}) }, nil)

	entered := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	releaseFn := func() { closeChannelOnce(release, &releaseOnce) }
	var enterOnce sync.Once
	defer releaseFn()
	fsys.setReaderHook(path, func(ctx context.Context, r *fakeReader, p []byte, off int64) (int, error) {
		enterOnce.Do(func() { close(entered) })
		<-release
		return readAtBytes(r.data, p, off)
	})
	// Two direct requests for the same pending path coalesce into one probe
	// and one viewer; the duplicate does not stack another hook call.
	if got := a.OpenViewer(env.entryAt(path)); got != nil {
		t.Fatalf("first pending OpenViewer returned %v", got)
	}
	waitClosed(t, entered, "coalesced preflight entered")
	if got := a.OpenViewer(env.entryAt(path)); got != nil {
		t.Fatalf("second pending OpenViewer returned %v", got)
	}
	if got := len(a.previewPending); got != 1 {
		t.Fatalf("pending probes = %d, want 1", got)
	}
	releaseFn()
	env.pumpUntil("coalesced preflight materialized", func() bool { return a.ViewerForPath(path) != nil })
	env.pumpUntil("coalesced preflight drained", func() bool { return env.sched.pendingCount() == 0 })
	if len(opened) != 1 || opened[0].v != a.ViewerForPath(path) || !opened[0].created {
		t.Fatalf("coalesced hooks = %+v, want one created viewer", opened)
	}
	if fsys.openCount(path) != 1 || len(a.Viewers()) != 1 || a.Notice.Peek() != nil {
		t.Fatalf("coalesced side effects: opens=%d viewers=%v notice=%#v", fsys.openCount(path), a.Viewers(), a.Notice.Peek())
	}
	if strings.TrimSpace(a.ViewerForPath(path).Preview.Peek().Text) != string(data) {
		t.Fatalf("coalesced viewer text = %q", a.ViewerForPath(path).Preview.Peek().Text)
	}
}

func TestRepeatedActivationOfPendingTextCandidateReadsOnce(t *testing.T) {
	home := "/home/alice"
	path := home + "/repeat.txt"
	data := []byte("plain repeated activation text")
	fsys := newFakeFS(home)
	fsys.setFile(path, data)
	fsys.setDir(home, fileEntry(path, data, time.Time{}))
	env := newTestEnv(t, fsys)
	a := env.app
	env.connectOK()
	var opened []viewerOpenCall
	a.SetViewerHooks(func(v *Viewer, created bool) { opened = append(opened, viewerOpenCall{v, created}) }, nil)

	entered := make(chan struct{})
	release := make(chan struct{})
	var enterOnce sync.Once
	var releaseOnce sync.Once
	releaseFn := func() { closeChannelOnce(release, &releaseOnce) }
	defer releaseFn()
	fsys.setReaderHook(path, func(ctx context.Context, r *fakeReader, p []byte, off int64) (int, error) {
		enterOnce.Do(func() { close(entered) })
		<-release
		return readAtBytes(r.data, p, off)
	})

	entry := env.entryAt(path)
	a.ActivateEntry(entry)
	waitClosed(t, entered, "repeat preflight entered")
	// Repeated activation/Enter of the same pending path reuses the in-flight
	// preflight and does not cancel or duplicate the eventual viewer.
	a.ActivateEntry(entry)
	a.ActivateEntry(entry)
	if len(a.previewPending) != 1 || a.ViewerForPath(path) != nil || len(opened) != 0 || a.Notice.Peek() != nil {
		t.Fatalf("repeated pending activation changed state: pending=%d viewers=%v opened=%+v notice=%#v", len(a.previewPending), a.Viewers(), opened, a.Notice.Peek())
	}
	releaseFn()
	env.pumpUntil("repeat preflight settled", func() bool { return a.ViewerForPath(path) != nil })
	env.pumpUntil("repeat preflight drained", func() bool { return env.sched.pendingCount() == 0 })
	if fsys.openCount(path) != 1 || len(a.Viewers()) != 1 || len(opened) != 1 || opened[0].v != a.ViewerForPath(path) || !opened[0].created {
		t.Fatalf("repeated activation read/opened more than once: opens=%d viewers=%v opened=%+v", fsys.openCount(path), a.Viewers(), opened)
	}
	if got := a.ViewerForPath(path).Preview.Peek(); got == nil || got.Phase != PreviewReady || got.Text != string(data) || a.Notice.Peek() != nil {
		t.Fatalf("repeated activation viewer/notice = %+v / %#v", got, a.Notice.Peek())
	}
}
