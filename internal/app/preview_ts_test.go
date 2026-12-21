package app

import (
	"io/fs"
	"reflect"
	"testing"
	"time"

	"linux-file-look/internal/preview"
	"linux-file-look/internal/remote"
)

// fakeTSVideoData is binary content shaped like MPEG-TS packets (sync byte
// 0x47 every 188 bytes). The NUL bytes and high bytes are enough for the text
// preflight to classify it as binary.
func fakeTSVideoData() []byte {
	data := make([]byte, 188*2)
	for i := 0; i < len(data); i += 188 {
		data[i] = 0x47
		data[i+1] = 0x40
		data[i+2] = 0x00
		data[i+3] = 0x10
		for j := i + 4; j < i+188; j++ {
			data[j] = byte(j * 37)
		}
	}
	return data
}

func TestTSContentProbeSelectsTextViewerOrVideoViewer(t *testing.T) {
	home := "/home/alice"
	mod := time.Date(2026, 10, 9, 8, 0, 0, 0, time.UTC)
	textPath := home + "/app.ts"
	videoPath := home + "/clip.ts"
	emptyPath := home + "/empty.ts"
	textData := []byte("const answer: number = 42\n")
	videoData := fakeTSVideoData()
	emptyData := []byte{}

	fsys := newFakeFS(home)
	fsys.setFile(textPath, textData)
	fsys.setFile(videoPath, videoData)
	fsys.setFile(emptyPath, emptyData)
	fsys.setDir(home,
		fileEntry(textPath, textData, mod),
		fileEntry(videoPath, videoData, mod),
		fileEntry(emptyPath, emptyData, mod),
	)
	env := newTestEnv(t, fsys)
	a := env.app
	env.connectOK()
	var opened []viewerOpenCall
	a.SetViewerHooks(func(v *Viewer, created bool) { opened = append(opened, viewerOpenCall{v, created}) }, nil)

	// TypeScript source: the .ts candidate is preflighted, not opened as video.
	textViewer := env.activateViewer(textPath)
	textModel := env.waitViewer("TypeScript text viewer", textViewer, PreviewReady)
	if textModel.Kind != PreviewText || textModel.Name != "app.ts" || textModel.Text != string(textData) || textModel.Truncated || textModel.Empty {
		t.Fatalf("text .ts viewer = %+v", textModel)
	}
	if textViewer.Kind() != preview.KindText || textViewer.token != "" || textModel.Token != "" || textModel.VideoURL != "" {
		t.Fatalf("text .ts viewer kind/token: kind=%v token=%q model=%+v", textViewer.Kind(), textViewer.token, textModel)
	}
	if fsys.openCount(textPath) != 1 || !textViewer.CanDownload() || a.Notice.Peek() != nil || a.Banner.Peek() != nil {
		t.Fatalf("text .ts side effects: opens=%d CanDownload=%v notice=%#v banner=%#v", fsys.openCount(textPath), textViewer.CanDownload(), a.Notice.Peek(), a.Banner.Peek())
	}

	// MPEG-TS video: binary preflight verdict opens the streaming video viewer.
	videoViewer := env.activateViewer(videoPath)
	videoModel := env.waitViewer("MPEG-TS video viewer", videoViewer, PreviewReady)
	if videoModel.Kind != PreviewVideo || videoModel.Name != "clip.ts" || videoModel.Token == "" || videoModel.VideoURL == "" || videoModel.Text != "" {
		t.Fatalf("video .ts viewer = %+v", videoModel)
	}
	if videoViewer.Kind() != preview.KindVideo || videoViewer.token != videoModel.Token || !videoViewer.CanDownload() {
		t.Fatalf("video .ts viewer kind/token/download: kind=%v token=%q CanDownload=%v", videoViewer.Kind(), videoViewer.token, videoViewer.CanDownload())
	}
	if fsys.openCount(videoPath) != 1 {
		t.Fatalf("video .ts Open count=%d, want 1 preflight read and no stream open before GET", fsys.openCount(videoPath))
	}
	if a.Notice.Peek() != nil || a.Banner.Peek() != nil {
		t.Fatalf("video .ts raised notice/banner: notice=%#v banner=%#v", a.Notice.Peek(), a.Banner.Peek())
	}
	if status, body := httpGetOK(t, videoModel.VideoURL); status != 200 || !reflect.DeepEqual(body, videoData) {
		t.Fatalf("GET video .ts = (%d, %d bytes), want 200 with %d bytes", status, len(body), len(videoData))
	}
	env.pumpUntil("video .ts stream reader closed", func() bool { return fsys.allReadersClosed() })
	opensAfterStream := fsys.openCount(videoPath)
	if opensAfterStream != 2 {
		t.Fatalf("video .ts Open count after one GET=%d, want 2 (preflight + stream request)", opensAfterStream)
	}

	// Retry of an already-resolved video .ts stays on the video path and does
	// not re-run the text preflight.
	oldToken, oldURL := videoModel.Token, videoModel.VideoURL
	videoViewer.Retry()
	retried := env.waitViewer("retried video .ts viewer", videoViewer, PreviewReady)
	if retried.Kind != PreviewVideo || retried.Token == "" || retried.Token == oldToken || retried.VideoURL == oldURL || videoViewer.Kind() != preview.KindVideo {
		t.Fatalf("retried video .ts viewer = %+v kind=%v, want fresh token and video kind", retried, videoViewer.Kind())
	}
	if fsys.openCount(videoPath) != opensAfterStream {
		t.Fatalf("video .ts retry ran a text preflight: Open count=%d, want %d", fsys.openCount(videoPath), opensAfterStream)
	}
	if status, _ := httpGetOK(t, oldURL); status != 404 {
		t.Fatalf("old video .ts token status=%d, want 404", status)
	}

	// Empty .ts is a text candidate, not a video.
	emptyViewer := env.activateViewer(emptyPath)
	emptyModel := env.waitViewer("empty .ts viewer", emptyViewer, PreviewReady)
	if emptyModel.Kind != PreviewText || !emptyModel.Empty || emptyModel.Message != "空文件" || emptyViewer.Kind() != preview.KindText {
		t.Fatalf("empty .ts viewer = %+v kind=%v", emptyModel, emptyViewer.Kind())
	}
	if fsys.openCount(emptyPath) != 1 {
		t.Fatalf("empty .ts Open count=%d, want 1", fsys.openCount(emptyPath))
	}

	if len(a.Viewers()) != 3 || len(opened) != 3 {
		t.Fatalf("viewers=%d opened=%+v, want 3 created viewers", len(a.Viewers()), opened)
	}
	for _, call := range opened {
		if !call.created {
			t.Fatalf("viewer hook call = %+v, want created=true", call)
		}
	}
	if a.Notice.Peek() != nil || a.Banner.Peek() != nil {
		t.Fatalf("final .ts state raised notice/banner: notice=%#v banner=%#v", a.Notice.Peek(), a.Banner.Peek())
	}
}

func TestTSReadErrorRetryResolvesByContent(t *testing.T) {
	home := "/home/alice"
	mod := time.Date(2026, 10, 10, 8, 0, 0, 0, time.UTC)
	textPath := home + "/retry-text.ts"
	videoPath := home + "/retry-video.ts"
	textData := []byte("export const value = 1\n")
	videoData := fakeTSVideoData()

	fsys := newFakeFS(home)
	fsys.setFile(textPath, textData)
	fsys.setFile(videoPath, videoData)
	fsys.setDir(home,
		fileEntry(textPath, textData, mod),
		fileEntry(videoPath, videoData, mod),
	)
	fsys.setOpenError(textPath, remote.Wrap(remote.KindPermission, "open", fs.ErrPermission))
	fsys.setOpenError(videoPath, remote.Wrap(remote.KindPermission, "open", fs.ErrPermission))
	env := newTestEnv(t, fsys)
	a := env.app
	env.connectOK()

	// A failed preflight read still materializes a retryable text viewer.
	textViewer := env.activateViewer(textPath)
	failedText := env.waitViewer("failed text .ts viewer", textViewer, PreviewError)
	if failedText.Kind != PreviewText || !failedText.CanRetry || failedText.Message != "没有权限读取该文件。" || textViewer.Kind() != preview.KindText {
		t.Fatalf("failed text .ts viewer = %+v kind=%v", failedText, textViewer.Kind())
	}
	fsys.setOpenError(textPath, nil)
	textViewer.Retry()
	recoveredText := env.waitViewer("recovered text .ts viewer", textViewer, PreviewReady)
	if recoveredText.Kind != PreviewText || recoveredText.Text != string(textData) || textViewer.Kind() != preview.KindText {
		t.Fatalf("recovered text .ts viewer = %+v kind=%v", recoveredText, textViewer.Kind())
	}
	if fsys.openCount(textPath) != 2 || a.Notice.Peek() != nil {
		t.Fatalf("text .ts retry side effects: opens=%d notice=%#v", fsys.openCount(textPath), a.Notice.Peek())
	}

	// Retry of a failed .ts whose content is binary promotes it to video.
	videoViewer := env.activateViewer(videoPath)
	failedVideo := env.waitViewer("failed video .ts viewer", videoViewer, PreviewError)
	if failedVideo.Kind != PreviewText || !failedVideo.CanRetry || videoViewer.Kind() != preview.KindText {
		t.Fatalf("failed video .ts viewer = %+v kind=%v", failedVideo, videoViewer.Kind())
	}
	fsys.setOpenError(videoPath, nil)
	videoViewer.Retry()
	recoveredVideo := env.waitViewer("promoted video .ts viewer", videoViewer, PreviewReady)
	if recoveredVideo.Kind != PreviewVideo || recoveredVideo.Token == "" || recoveredVideo.VideoURL == "" || videoViewer.Kind() != preview.KindVideo {
		t.Fatalf("promoted video .ts viewer = %+v kind=%v", recoveredVideo, videoViewer.Kind())
	}
	if fsys.openCount(videoPath) != 2 {
		t.Fatalf("video .ts retry Open count=%d, want 2 (failed preflight + retry read)", fsys.openCount(videoPath))
	}
	if status, body := httpGetOK(t, recoveredVideo.VideoURL); status != 200 || !reflect.DeepEqual(body, videoData) {
		t.Fatalf("GET promoted video .ts = (%d, %d bytes), want 200 with %d bytes", status, len(body), len(videoData))
	}
	env.pumpUntil("promoted video .ts stream reader closed", func() bool { return fsys.allReadersClosed() })
	if a.Notice.Peek() != nil || a.Banner.Peek() != nil || a.Phase.Peek() != PhaseConnected {
		t.Fatalf("promoted video .ts side effects: notice=%#v banner=%#v phase=%v", a.Notice.Peek(), a.Banner.Peek(), a.Phase.Peek())
	}
}

func TestTSBatchPreviewCountsBinaryVideoAsOpened(t *testing.T) {
	home := "/home/alice"
	mod := time.Date(2026, 10, 11, 8, 0, 0, 0, time.UTC)
	textPath := home + "/a-text.ts"
	videoPath := home + "/b-video.ts"
	zipPath := home + "/c-skip.zip"
	textData := []byte("interface User { id: number }\n")
	videoData := fakeTSVideoData()
	zipData := []byte("ASCII zip is still known binary")

	fsys := newFakeFS(home)
	fsys.setFile(textPath, textData)
	fsys.setFile(videoPath, videoData)
	fsys.setFile(zipPath, zipData)
	fsys.setDir(home,
		fileEntry(textPath, textData, mod),
		fileEntry(videoPath, videoData, mod),
		fileEntry(zipPath, zipData, mod),
	)
	env := newTestEnv(t, fsys)
	a := env.app
	env.connectOK()
	var opened []viewerOpenCall
	a.SetViewerHooks(func(v *Viewer, created bool) { opened = append(opened, viewerOpenCall{v, created}) }, nil)
	tab := a.primaryTab()

	entries := []remote.Entry{env.entryAt(textPath), env.entryAt(videoPath), env.entryAt(zipPath)}
	if out := a.OpenPreviewEntriesForTab(tab, entries); len(out) != 0 {
		t.Fatalf("pending .ts batch returned synchronous viewers: %v", out)
	}
	env.pumpUntil("batch .ts viewers and notice settled", func() bool {
		return a.ViewerForPath(textPath) != nil && a.ViewerForPath(videoPath) != nil && a.Notice.Peek() != nil
	})
	env.pumpUntil("batch .ts queue drained", func() bool { return env.sched.pendingCount() == 0 })

	n := a.Notice.Peek()
	if n == nil || n.Kind != NoticeInfo || n.Title != "已跳过 1 个不支持预览的文件" || n.Description != "其余文件已在新窗口中打开或聚焦。" || n.WindowID != tab.window.ID {
		t.Fatalf("batch .ts Notice = %#v, want one skipped file (zip only)", n)
	}
	textViewer, videoViewer := a.ViewerForPath(textPath), a.ViewerForPath(videoPath)
	textModel := env.waitViewer("batch text .ts viewer", textViewer, PreviewReady)
	videoModel := env.waitViewer("batch video .ts viewer", videoViewer, PreviewReady)
	if textModel.Kind != PreviewText || textModel.Text != string(textData) || textViewer.Kind() != preview.KindText {
		t.Fatalf("batch text .ts viewer = %+v kind=%v", textModel, textViewer.Kind())
	}
	if videoModel.Kind != PreviewVideo || videoModel.Token == "" || videoModel.VideoURL == "" || videoViewer.Kind() != preview.KindVideo {
		t.Fatalf("batch video .ts viewer = %+v kind=%v", videoModel, videoViewer.Kind())
	}
	if a.ViewerForPath(zipPath) != nil || len(a.Viewers()) != 2 {
		t.Fatalf("batch viewers = %v, want only text and video .ts", a.Viewers())
	}
	if len(opened) != 2 {
		t.Fatalf("batch viewer hooks = %+v, want two created viewers", opened)
	}
	for _, call := range opened {
		if !call.created {
			t.Fatalf("batch hook call = %+v, want created=true", call)
		}
	}
	if fsys.openCount(textPath) != 1 || fsys.openCount(videoPath) != 1 || fsys.openCount(zipPath) != 0 {
		t.Fatalf("batch .ts open counts text=%d video=%d zip=%d, want 1/1/0", fsys.openCount(textPath), fsys.openCount(videoPath), fsys.openCount(zipPath))
	}
	if !fsys.allReadersClosed() {
		t.Fatalf("batch .ts readers left open: %v", fsys.readerSnapshot())
	}
	if a.Banner.Peek() != nil {
		t.Fatalf("batch .ts raised banner: %#v", a.Banner.Peek())
	}
}
