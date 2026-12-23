package app

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/png"
	"io"
	"io/fs"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"linux-file-look/internal/preview"
	"linux-file-look/internal/remote"
)

func testPNG(t *testing.T, width, height int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			img.SetRGBA(x, y, color.RGBA{R: uint8(40 + x*20), G: uint8(80 + y*30), B: 160, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode PNG fixture: %v", err)
	}
	return buf.Bytes()
}

func TestViewerTextVariants(t *testing.T) {
	home := "/home/alice"
	mod := time.Date(2026, 10, 1, 8, 0, 0, 0, time.UTC)
	notePath := home + "/note.txt"
	emptyPath := home + "/empty.log"
	hugePath := home + "/huge.txt"
	nulPath := home + "/blob.dat"
	zipPath := home + "/archive.zip"
	legacyPath := home + "/legacy.cfg"

	noteData := []byte("hello\n世界\n")
	emptyData := []byte{}
	hugeData := append(bytes.Repeat([]byte("a"), preview.TextLimit), []byte("TAIL")...)
	nulData := []byte{'a', 'b', 0, 'c'}
	zipData := []byte("PK\x03\x04 this is deliberately ASCII to prove known-binary classification")
	legacyData := append([]byte("01234567890123456789"), 0xff, 'x')

	fsys := newFakeFS(home)
	fsys.setFile(notePath, noteData)
	fsys.setFile(emptyPath, emptyData)
	fsys.setFile(hugePath, hugeData)
	fsys.setFile(nulPath, nulData)
	fsys.setFile(zipPath, zipData)
	fsys.setFile(legacyPath, legacyData)
	fsys.setDir(home,
		fileEntry(notePath, noteData, mod),
		fileEntry(emptyPath, emptyData, mod),
		fileEntry(hugePath, hugeData, mod),
		fileEntry(nulPath, nulData, mod),
		fileEntry(zipPath, zipData, mod),
		fileEntry(legacyPath, legacyData, mod),
	)
	env := newTestEnv(t, fsys)
	a := env.app
	env.connectOK()

	t.Run("utf8 text ready", func(t *testing.T) {
		v := env.activateViewer(notePath)
		if env.app.ViewerForPath(notePath) != v || len(env.app.Viewers()) != 1 {
			t.Fatalf("viewer not registered for %q: %v", notePath, env.app.Viewers())
		}
		if got := v.Entry(); got.Path != notePath || got.Name != "note.txt" || !v.CanDownload() {
			t.Fatalf("viewer entry=%+v CanDownload=%v", got, v.CanDownload())
		}
		m := env.waitViewer("note viewer", v, PreviewReady)
		if m.Kind != PreviewText || !m.HasEntry || m.Name != "note.txt" || m.TypeLabel != "TXT" || m.Size != int64(len(noteData)) {
			t.Fatalf("text viewer metadata = %+v", m)
		}
		if m.Text != string(noteData) || m.Truncated || m.Empty || m.Message != "" || !m.CanDownload || m.CanRetry || m.Image != nil || m.VideoURL != "" || m.Token != "" {
			t.Fatalf("text viewer content/flags = %+v", m)
		}
	})

	t.Run("empty file", func(t *testing.T) {
		v := env.activateViewer(emptyPath)
		if !v.CanDownload() {
			t.Fatal("empty ordinary file viewer should allow download")
		}
		m := env.waitViewer("empty viewer", v, PreviewReady)
		if m.Kind != PreviewText || m.Name != "empty.log" || m.TypeLabel != "LOG" || m.Size != 0 || !m.Empty || m.Message != "空文件" || m.Text != "" || m.Truncated || !m.CanDownload || m.CanRetry {
			t.Fatalf("empty viewer = %+v", m)
		}
		if fsys.openCount(emptyPath) != 1 {
			t.Fatalf("empty file Open count=%d, want 1", fsys.openCount(emptyPath))
		}
	})

	t.Run("large text truncated at limit", func(t *testing.T) {
		v := env.activateViewer(hugePath)
		m := env.waitViewer("huge text viewer", v, PreviewReady)
		if m.Kind != PreviewText || !m.Truncated || m.Empty || !m.CanDownload || m.CanRetry {
			t.Fatalf("large text viewer flags = %+v", m)
		}
		if len(m.Text) != preview.TextLimit || strings.Contains(m.Text, "TAIL") || m.Size != int64(len(hugeData)) {
			t.Fatalf("large text len=%d size=%d tailPresent=%v, want capped at %d", len(m.Text), m.Size, strings.Contains(m.Text, "TAIL"), preview.TextLimit)
		}
	})

	t.Run("unknown extension containing NUL is binary", func(t *testing.T) {
		a.ActivateEntry(env.entryAt(nulPath))
		env.pumpUntil("NUL binary notice", func() bool {
			n := a.Notice.Peek()
			return n != nil && n.Kind == NoticeInfo && n.Title == "不支持预览此类型"
		})
		n := a.Notice.Peek()
		if n.Description != "“blob.dat”无法在应用内预览。" || a.ViewerForPath(nulPath) != nil {
			t.Fatalf("NUL binary activation = notice %#v, viewer %v", n, a.ViewerForPath(nulPath))
		}
		if got := fsys.openCount(nulPath); got != 1 {
			t.Fatalf("NUL candidate Open count=%d, want 1 preflight read and no viewer reread", got)
		}
		if a.Banner.Peek() != nil {
			t.Fatalf("binary rejection used a top banner: %#v", a.Banner.Peek())
		}
	})

	t.Run("known binary extension rejected without opening", func(t *testing.T) {
		opensBefore := fsys.openCount(zipPath)
		prev := a.Notice.Peek()
		a.ActivateEntry(env.entryAt(zipPath))
		n := a.Notice.Peek()
		if n == nil || n == prev || n.Kind != NoticeInfo || n.Title != "不支持预览此类型" || n.Description != "“archive.zip”无法在应用内预览。" {
			t.Fatalf("known binary notice = %#v", n)
		}
		if a.ViewerForPath(zipPath) != nil {
			t.Fatal("known binary extension created a viewer")
		}
		if fsys.openCount(zipPath) != opensBefore || opensBefore != 0 {
			t.Fatalf("known binary was opened: count=%d before=%d", fsys.openCount(zipPath), opensBefore)
		}
	})

	t.Run("invalid UTF-8 replaced in text", func(t *testing.T) {
		v := env.activateViewer(legacyPath)
		m := env.waitViewer("legacy invalid UTF-8 viewer", v, PreviewReady)
		if m.Kind != PreviewText || m.Text != "01234567890123456789\uFFFDx" || m.Truncated || m.Empty || !m.CanDownload {
			t.Fatalf("invalid UTF-8 viewer = %+v", m)
		}
	})

	if got := len(env.app.Viewers()); got != 4 {
		t.Fatalf("open viewers = %d, want 4 (note, empty, huge, legacy)", got)
	}
	if env.app.ViewerForPath(".invalid") != nil {
		t.Fatal("ViewerForPath found a viewer for an unrelated path")
	}
	if !fsys.allReadersClosed() {
		t.Fatalf("viewer readers left open: %v", fsys.readerSnapshot())
	}
}

func TestViewerImageVariants(t *testing.T) {
	home := "/home/alice"
	mod := time.Date(2026, 10, 2, 8, 0, 0, 0, time.UTC)
	validPath := home + "/pic.png"
	corruptPath := home + "/corrupt.png"
	fakePath := home + "/fake.png"
	hugePath := home + "/huge.jpg"

	validData := testPNG(t, 3, 2)
	corruptData := []byte{0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0x00, 0x00, 0x00}
	fakeData := []byte("this is definitely not a PNG file")

	fsys := newFakeFS(home)
	fsys.setFile(validPath, validData)
	fsys.setFile(corruptPath, corruptData)
	fsys.setFile(fakePath, fakeData)
	// huge.jpg intentionally has no file data: the size check must reject it
	// using metadata alone, before any allocation or remote Open.
	fsys.setDir(home,
		fileEntry(validPath, validData, mod),
		fileEntry(corruptPath, corruptData, mod),
		fileEntry(fakePath, fakeData, mod),
		fileEntryWithSize(hugePath, preview.ImageMaxBytes+1, mod),
	)
	env := newTestEnv(t, fsys)
	env.connectOK()

	t.Run("valid PNG becomes bitmap", func(t *testing.T) {
		v := env.activateViewer(validPath)
		m := env.waitViewer("valid PNG viewer", v, PreviewReady)
		if m.Kind != PreviewImage || m.Name != "pic.png" || m.TypeLabel != "PNG" || m.Image == nil || m.ImageWidth != 3 || m.ImageHeight != 2 || m.Size != int64(len(validData)) {
			t.Fatalf("valid image viewer = %+v", m)
		}
		if w, h := m.Image.Size(); w != 3 || h != 2 {
			t.Fatalf("bitmap size = %dx%d, want 3x2", w, h)
		}
		if !m.CanDownload || m.CanRetry || m.Text != "" || m.VideoURL != "" || m.Message != "" || !m.HasEntry || !v.CanDownload() {
			t.Fatalf("valid image flags = %+v viewer.CanDownload=%v", m, v.CanDownload())
		}
	})

	t.Run("corrupt image reports decode error without retry", func(t *testing.T) {
		v := env.activateViewer(corruptPath)
		m := env.waitViewer("corrupt PNG viewer", v, PreviewError)
		if m.Kind != PreviewImage || m.Name != "corrupt.png" || m.Image != nil || m.Message != "图片已损坏或无法解码" || m.CanRetry || !m.CanDownload || !m.HasEntry {
			t.Fatalf("corrupt image viewer = %+v", m)
		}
	})

	t.Run("non-image bytes with image extension", func(t *testing.T) {
		v := env.activateViewer(fakePath)
		m := env.waitViewer("fake PNG viewer", v, PreviewError)
		want := "图片格式不支持（仅支持 JPEG、PNG、GIF、WebP 和 BMP），无法预览"
		if m.Kind != PreviewImage || m.Name != "fake.png" || m.Message != want || m.CanRetry || !m.CanDownload || m.Image != nil {
			t.Fatalf("fake image viewer = %+v, want message %q", m, want)
		}
	})

	t.Run("oversized metadata rejected before Open", func(t *testing.T) {
		opensBefore := fsys.openCount(hugePath)
		v := env.activateViewer(hugePath)
		m := env.waitViewer("oversized image viewer", v, PreviewError)
		if m.Kind != PreviewImage || m.Name != "huge.jpg" || m.TypeLabel != "JPG" || m.Size != preview.ImageMaxBytes+1 || m.Image != nil {
			t.Fatalf("oversized image viewer = %+v", m)
		}
		if m.Message != "图片文件过大（上限 64 MiB），无法预览。" || m.CanRetry || !m.CanDownload || !v.CanDownload() {
			t.Fatalf("oversized image flags/message = %+v", m)
		}
		if fsys.openCount(hugePath) != opensBefore || opensBefore != 0 {
			t.Fatalf("oversized image was opened: count=%d before=%d", fsys.openCount(hugePath), opensBefore)
		}
	})

	if fsys.openCount(validPath) != 1 || fsys.openCount(corruptPath) != 1 || fsys.openCount(fakePath) != 1 || fsys.openCount(hugePath) != 0 {
		t.Fatalf("unexpected image open counts valid=%d corrupt=%d fake=%d huge=%d", fsys.openCount(validPath), fsys.openCount(corruptPath), fsys.openCount(fakePath), fsys.openCount(hugePath))
	}
	if !fsys.allReadersClosed() {
		t.Fatalf("image viewer readers left open: %v", fsys.readerSnapshot())
	}
}

func TestRunPreviewTaskPreparesImageBitmap(t *testing.T) {
	home := "/home/alice"
	imagePath := home + "/wide.png"
	data := testPNG(t, 5000, 8)
	fsys := newFakeFS(home)
	fsys.setFile(imagePath, data)
	entry := fileEntry(imagePath, data, time.Date(2026, 10, 2, 8, 0, 0, 0, time.UTC))

	type outcome struct {
		result *previewTaskResult
		err    error
	}
	done := make(chan outcome, 1)
	// The task is CPU-bound preparation, as in Viewer.reload's background goroutine.
	a := &App{previewRuntime: previewRuntime{previewSlots: make(chan struct{}, previewTaskSlots)}}
	go func() {
		result, err := a.runPreviewTaskWithHelper(context.Background(), &previewGate{}, 0, fsys, entry, preview.KindImage, nil, 0)
		done <- outcome{result: result, err: err}
	}()

	var got outcome
	select {
	case got = <-done:
	case <-time.After(defaultWait):
		t.Fatal("runPreviewTaskWithHelper did not finish")
	}
	if got.err != nil {
		t.Fatalf("runPreviewTaskWithHelper: %v", got.err)
	}
	if got.result == nil || got.result.bitmap == nil {
		t.Fatalf("runPreviewTaskWithHelper result = %+v, want prepared bitmap", got.result)
	}
	if got.result.imageWidth != 5000 || got.result.imageHeight != 8 {
		t.Fatalf("original dimensions = %dx%d, want 5000x8", got.result.imageWidth, got.result.imageHeight)
	}
	if w, h := got.result.bitmap.Size(); w != preview.ImageDisplayMaxSide || h != 6 {
		t.Fatalf("bitmap size = %dx%d, want 4096x6", w, h)
	}
	if !fsys.allReadersClosed() {
		t.Fatalf("image task readers left open: %v", fsys.readerSnapshot())
	}
}

func TestViewerImageKeepsOriginalDimensionsWhenBitmapIsDownscaled(t *testing.T) {
	home := "/home/alice"
	mod := time.Date(2026, 10, 2, 8, 0, 0, 0, time.UTC)
	imagePath := home + "/wide.png"
	data := testPNG(t, 5000, 8)
	fsys := newFakeFS(home)
	fsys.setFile(imagePath, data)
	fsys.setDir(home, fileEntry(imagePath, data, mod))
	env := newTestEnv(t, fsys)
	env.connectOK()

	v := env.activateViewer(imagePath)
	m := env.waitViewer("wide image viewer", v, PreviewReady)
	if m.Kind != PreviewImage || m.Image == nil || m.Name != "wide.png" || m.TypeLabel != "PNG" {
		t.Fatalf("wide image viewer = %+v", m)
	}
	if m.ImageWidth != 5000 || m.ImageHeight != 8 {
		t.Fatalf("header dimensions = %dx%d, want original 5000x8", m.ImageWidth, m.ImageHeight)
	}
	if w, h := m.Image.Size(); w != 4096 || h != 6 {
		t.Fatalf("display bitmap size = %dx%d, want 4096x6", w, h)
	}
	if m.Size != int64(len(data)) || !m.CanDownload || m.CanRetry || m.Message != "" {
		t.Fatalf("wide image metadata/flags = %+v", m)
	}
	if !fsys.allReadersClosed() {
		t.Fatalf("image viewer readers left open: %v", fsys.readerSnapshot())
	}
}

// TestViewerVideoTokensAndIndependentRevocation keeps the URL/token shape
// checks of the old single preview pane, but validates the new lifetime rule:
// every video viewer owns an independent token. Opening a second video or
// closing the first viewer never revokes the other viewer's stream.
func TestViewerVideoTokensAndIndependentRevocation(t *testing.T) {
	home := "/home/alice"
	mod := time.Date(2026, 10, 3, 8, 0, 0, 0, time.UTC)
	clipPath := home + "/clip.mp4"
	otherPath := home + "/other.m4v"
	clipData := []byte("0123456789-clip")
	otherData := []byte("abcdefghij-other")
	fsys := newFakeFS(home)
	fsys.setFile(clipPath, clipData)
	fsys.setFile(otherPath, otherData)
	fsys.setDir(home,
		fileEntry(clipPath, clipData, mod),
		fileEntry(otherPath, otherData, mod),
	)
	env := newTestEnv(t, fsys)
	a := env.app
	env.connectOK()

	v1 := env.activateViewer(clipPath)
	first := env.waitViewer("first video viewer", v1, PreviewReady)
	if first.Kind != PreviewVideo || !first.HasEntry || first.Name != "clip.mp4" || first.TypeLabel != "MP4" || first.Size != int64(len(clipData)) || !first.CanDownload || first.CanRetry || first.Image != nil || first.Text != "" {
		t.Fatalf("first video viewer = %+v", first)
	}
	if first.Token == "" || len(first.Token) < 32 || first.VideoURL == "" {
		t.Fatalf("video token/url = %q / %q, want random URL-safe token and URL", first.Token, first.VideoURL)
	}
	if v1.token != first.Token || !v1.CanDownload() {
		t.Fatalf("viewer private token=%q preview token=%q CanDownload=%v", v1.token, first.Token, v1.CanDownload())
	}
	parsed, err := url.Parse(first.VideoURL)
	if err != nil {
		t.Fatalf("parse video URL: %v", err)
	}
	if parsed.Scheme != "http" || parsed.Hostname() != "127.0.0.1" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || parsed.Path != "/v/"+first.Token {
		t.Fatalf("video URL = %q, parsed=%+v, want http://127.0.0.1:<port>/v/<token>", first.VideoURL, parsed)
	}
	if port, err := strconv.Atoi(parsed.Port()); err != nil || port <= 0 {
		t.Fatalf("video URL port = %q, want assigned loopback port", parsed.Port())
	}
	if strings.Contains(first.VideoURL, "clip") || strings.Contains(first.VideoURL, home) || strings.Contains(first.VideoURL, "alice") || strings.Contains(first.VideoURL, "/home") {
		t.Fatalf("video URL leaks remote path/name: %q", first.VideoURL)
	}
	if status, body := httpGetOK(t, first.VideoURL); status != 200 || !reflect.DeepEqual(body, clipData) {
		t.Fatalf("GET first video = (%d,%q), want 200 with clip bytes", status, body)
	}
	env.pumpUntil("first stream reader closed", func() bool { return fsys.allReadersClosed() })

	// Opening a second video gives it a fresh token and leaves the first one
	// serving its own bytes.
	v2 := env.activateViewer(otherPath)
	second := env.waitViewer("second video viewer", v2, PreviewReady)
	if second.Kind != PreviewVideo || second.Name != "other.m4v" || second.Token == "" || second.Token == first.Token || second.VideoURL == first.VideoURL {
		t.Fatalf("second video viewer = %+v, want fresh token distinct from %q", second, first.Token)
	}
	if strings.Contains(second.VideoURL, "other") || strings.Contains(second.VideoURL, "alice") || strings.Contains(second.VideoURL, "/home") {
		t.Fatalf("second video URL leaks remote path/name: %q", second.VideoURL)
	}
	if status, body := httpGetOK(t, first.VideoURL); status != 200 || !reflect.DeepEqual(body, clipData) {
		t.Fatalf("GET first video after opening second = (%d,%q), want 200 with clip bytes", status, body)
	}
	if status, body := httpGetOK(t, second.VideoURL); status != 200 || !reflect.DeepEqual(body, otherData) {
		t.Fatalf("GET second video = (%d,%q), want 200 with other bytes", status, body)
	}
	env.pumpUntil("video stream readers closed after first GETs", func() bool { return fsys.allReadersClosed() })
	if got := a.Viewers(); len(got) != 2 || got[0] != v1 || got[1] != v2 {
		t.Fatalf("Viewers() = %v, want [v1 v2]", got)
	}

	// Closing one viewer revokes only its own token.
	v1.Close()
	if !v1.closed || v1.token != "" {
		t.Fatalf("closed viewer state closed=%v token=%q", v1.closed, v1.token)
	}
	if status, _ := httpGetOK(t, first.VideoURL); status != 404 {
		t.Fatalf("closed viewer token status=%d, want 404", status)
	}
	if status, body := httpGetOK(t, second.VideoURL); status != 200 || !reflect.DeepEqual(body, otherData) {
		t.Fatalf("surviving viewer GET after sibling close = (%d,%q), want 200 with other bytes", status, body)
	}
	env.pumpUntil("surviving stream reader closed", func() bool { return fsys.allReadersClosed() })
	if got := a.Viewers(); len(got) != 1 || got[0] != v2 {
		t.Fatalf("Viewers() after closing v1 = %v, want [v2]", got)
	}
	if a.ViewerForPath(clipPath) != nil || a.ViewerForPath(otherPath) != v2 {
		t.Fatalf("ViewerForPath after closing v1: clip=%v other=%v", a.ViewerForPath(clipPath), a.ViewerForPath(otherPath))
	}

	// Retry on the surviving video replaces only its token; the old URL is
	// revoked immediately, then the background Stat refreshes the size before
	// the new URL is registered.
	oldSecondURL, oldSecondToken := second.VideoURL, second.Token
	v2.Retry()
	if p := v2.Preview.Peek(); p == nil || p.Phase != PreviewLoading || p.Kind != PreviewVideo || p.Token != "" || p.VideoURL != "" {
		t.Fatalf("video viewer right after Retry = %+v, want loading with revoked token", p)
	}
	if status, _ := httpGetOK(t, oldSecondURL); status != 404 {
		t.Fatalf("old video token after Retry status=%d, want 404", status)
	}
	reloaded := env.waitViewer("video ready after Retry Stat", v2, PreviewReady)
	if reloaded.Kind != PreviewVideo || reloaded.Token == "" || reloaded.Token == oldSecondToken || reloaded.Token == first.Token || reloaded.VideoURL == oldSecondURL {
		t.Fatalf("retried video viewer = %+v, want a fresh token distinct from %q and %q", reloaded, oldSecondToken, first.Token)
	}
	if status, body := httpGetOK(t, reloaded.VideoURL); status != 200 || !reflect.DeepEqual(body, otherData) {
		t.Fatalf("retried video GET = (%d,%q), want 200 with other bytes", status, body)
	}
	env.pumpUntil("retried stream reader closed", func() bool { return fsys.allReadersClosed() })
	if status, _ := httpGetOK(t, first.VideoURL); status != 404 {
		t.Fatalf("closed viewer token became valid again: status=%d", status)
	}

	v2.Close()
	if status, _ := httpGetOK(t, reloaded.VideoURL); status != 404 {
		t.Fatalf("closed second viewer token status=%d, want 404", status)
	}
	if len(a.Viewers()) != 0 || a.ViewerForPath(otherPath) != nil {
		t.Fatalf("viewers remain after closing all: %v", a.Viewers())
	}
	if !fsys.allReadersClosed() {
		t.Fatalf("video stream readers left open: %v", fsys.readerSnapshot())
	}
}

func TestViewerPlaybackFailedHandlesOnlyCurrentVideoToken(t *testing.T) {
	home := "/home/alice"
	mod := time.Date(2026, 10, 4, 8, 0, 0, 0, time.UTC)
	clipPath := home + "/clip.mp4"
	clipData := []byte("fake-mp4-stream-bytes")
	fsys := newFakeFS(home)
	fsys.setFile(clipPath, clipData)
	fsys.setDir(home, fileEntry(clipPath, clipData, mod))
	env := newTestEnv(t, fsys)
	env.connectOK()
	v := env.activateViewer(clipPath)
	ready := env.waitViewer("video ready", v, PreviewReady)
	token, videoURL := ready.Token, ready.VideoURL
	if token == "" || videoURL == "" {
		t.Fatalf("ready video missing token/url: %+v", ready)
	}

	// A stale token error must be ignored and must not revoke the live token.
	v.PlaybackFailed("stale-token", errors.New("late decoder error"))
	if p := v.Preview.Peek(); p.Phase != PreviewReady || p.Token != token || p.VideoURL != videoURL || v.token != token {
		t.Fatalf("stale playback error changed viewer: %+v token=%q", p, v.token)
	}
	if status, _ := httpGetOK(t, videoURL); status != 200 {
		t.Fatalf("live stream revoked by stale error: status=%d", status)
	}
	env.pumpUntil("live stream reader closed", func() bool { return fsys.allReadersClosed() })

	// Empty tokens are ignored as well.
	v.PlaybackFailed("", errors.New("empty token"))
	if p := v.Preview.Peek(); p.Phase != PreviewReady || p.Token != token || v.token != token {
		t.Fatalf("empty-token playback error changed viewer: %+v token=%q", p, v.token)
	}

	v.PlaybackFailed(token, errors.New("no system decoder"))
	m := v.Preview.Peek()
	if m == nil || m.Phase != PreviewError || m.Kind != PreviewVideo || m.Message != "无法播放此视频（可能缺少系统解码器）" {
		t.Fatalf("playback failure viewer = %+v", m)
	}
	if m.Token != "" || m.VideoURL != "" || m.CanRetry || !m.CanDownload || !m.HasEntry || m.Name != "clip.mp4" || m.Size != int64(len(clipData)) || m.Kind != PreviewVideo {
		t.Fatalf("playback failure fields = %+v", m)
	}
	if v.token != "" || !v.CanDownload() {
		t.Fatalf("viewer token=%q CanDownload=%v after playback failure", v.token, v.CanDownload())
	}
	if status, _ := httpGetOK(t, videoURL); status != 404 {
		t.Fatalf("failed video token status=%d, want 404", status)
	}

	// Repeated errors are harmless no-ops.
	v.PlaybackFailed(token, errors.New("duplicate"))
	v.PlaybackFailed("", errors.New("empty"))
	after := v.Preview.Peek()
	if after == nil || after.Phase != PreviewError || after.Message != m.Message || after.Name != "clip.mp4" || after.Token != "" {
		t.Fatalf("duplicate playback errors changed viewer: %+v", after)
	}

	// Retry after a playback failure issues a fresh token in the same viewer.
	v.Retry()
	retried := env.waitViewer("video ready after Retry", v, PreviewReady)
	if retried.Kind != PreviewVideo || retried.Token == "" || retried.Token == token || retried.VideoURL == videoURL {
		t.Fatalf("retried video viewer = %+v, want fresh token distinct from %q", retried, token)
	}
	if status, _ := httpGetOK(t, videoURL); status != 404 {
		t.Fatalf("failed token became valid after Retry: status=%d", status)
	}
	if status, body := httpGetOK(t, retried.VideoURL); status != 200 || !reflect.DeepEqual(body, clipData) {
		t.Fatalf("retried video GET = (%d,%q), want 200 and clip data", status, body)
	}
	env.pumpUntil("retried stream reader closed", func() bool { return fsys.allReadersClosed() })
}

func TestViewerRetryRestartsFailedRead(t *testing.T) {
	home := "/home/alice"
	mod := time.Date(2026, 10, 5, 8, 0, 0, 0, time.UTC)
	reportPath := home + "/report.txt"
	reportData := []byte("recovered report body")
	fsys := newFakeFS(home)
	fsys.setFile(reportPath, reportData)
	fsys.setDir(home, fileEntry(reportPath, reportData, mod))
	fsys.setOpenError(reportPath, remote.Wrap(remote.KindPermission, "open", fs.ErrPermission))
	env := newTestEnv(t, fsys)
	a := env.app
	env.connectOK()

	v := env.activateViewer(reportPath)
	failed := env.waitViewer("permission failure viewer", v, PreviewError)
	if failed.Kind != PreviewText || !failed.CanRetry || !failed.CanDownload || failed.Name != "report.txt" || failed.Message != "没有权限读取该文件。" || failed.HasEntry != true {
		t.Fatalf("failed viewer = %+v", failed)
	}
	if fsys.openCount(reportPath) != 1 || v.cancel != nil || !v.CanDownload() {
		t.Fatalf("failed viewer resources: opens=%d cancelNil=%v CanDownload=%v", fsys.openCount(reportPath), v.cancel == nil, v.CanDownload())
	}

	fsys.setOpenError(reportPath, nil)
	v.Retry()
	if p := v.Preview.Peek(); p == nil || p.Phase != PreviewLoading || p.Name != "report.txt" || !p.CanDownload {
		t.Fatalf("viewer right after Retry = %+v, want loading report.txt", p)
	}
	m := env.waitViewer("retry succeeded", v, PreviewReady)
	if m.Kind != PreviewText || m.Name != "report.txt" || m.Text != string(reportData) || m.CanRetry || m.Truncated || m.Empty || !m.CanDownload {
		t.Fatalf("retried viewer = %+v", m)
	}
	if fsys.openCount(reportPath) != 2 {
		t.Fatalf("open count after retry = %d, want 2", fsys.openCount(reportPath))
	}
	if !fsys.allReadersClosed() {
		t.Fatalf("retry viewer reader not closed: %v", fsys.readerSnapshot())
	}

	// Missing-file errors use the same recoverable error path.
	missingPath := home + "/moved.txt"
	missingData := []byte("not there")
	fsys.setFile(missingPath, missingData)
	fsys.setDir(home, fileEntry(reportPath, reportData, mod), fileEntry(missingPath, missingData, mod))
	a.Refresh()
	env.pumpUntil("listing with missing entry", func() bool {
		return a.NavPhase.Peek() == NavReady && len(a.Entries.Peek()) == 2
	})
	fsys.setOpenError(missingPath, remote.Wrap(remote.KindNotExist, "open", fs.ErrNotExist))
	mv := env.activateViewer(missingPath)
	missing := env.waitViewer("missing file viewer error", mv, PreviewError)
	if missing.Message != "文件不存在或已被移除。" || !missing.CanRetry || missing.Kind != PreviewText || !missing.CanDownload || !mv.CanDownload() {
		t.Fatalf("missing-file viewer = %+v CanDownload=%v", missing, mv.CanDownload())
	}
	// The earlier viewer for report.txt is still open and unaffected.
	if got := v.Preview.Peek(); got == nil || got.Phase != PreviewReady || got.Name != "report.txt" || got.Text != string(reportData) {
		t.Fatalf("sibling viewer changed after opening missing file: %+v", got)
	}
}

// TestViewerRetryDiscardsLateSupersededAttempt verifies the per-viewer
// request generation: an older read that was superseded by Retry must not
// overwrite the newer attempt's result when its callback finally arrives.
func TestViewerRetryDiscardsLateSupersededAttempt(t *testing.T) {
	home := "/home/alice"
	mod := time.Date(2026, 10, 6, 8, 0, 0, 0, time.UTC)
	slowPath := home + "/slow.txt"
	initialData := []byte("INITIAL INITIAL INITIAL ")
	oldData := []byte("OLD OLD OLD OLD OLD ")
	newData := []byte("NEW NEW NEW NEW NEW ")
	if len(oldData) != len(newData) {
		t.Fatal("fixture bug: attempt payloads must have equal length")
	}
	fsys := newFakeFS(home)
	fsys.setFile(slowPath, initialData)
	fsys.setDir(home, fileEntry(slowPath, initialData, mod))
	env := newTestEnv(t, fsys)
	a := env.app
	env.connectOK()

	// The first open uses the text preflight and materializes the viewer from
	// that same read, so the viewer exists before the superseded Retry reads.
	v := env.activateViewer(slowPath)
	first := env.waitViewer("initial viewer before superseded retry", v, PreviewReady)
	if first.Kind != PreviewText || first.Name != "slow.txt" || first.Text != string(initialData) {
		t.Fatalf("initial viewer = %+v", first)
	}
	if fsys.openCount(slowPath) != 1 {
		t.Fatalf("initial Open count = %d, want 1 (preflight only)", fsys.openCount(slowPath))
	}

	entered := make(chan struct{})
	release := make(chan struct{})
	var enterOnce, releaseOnce sync.Once
	var reads atomic.Int32
	defer closeChannelOnce(release, &releaseOnce)
	fsys.setReaderHook(slowPath, func(ctx context.Context, r *fakeReader, p []byte, off int64) (int, error) {
		if reads.Add(1) == 1 {
			closeChannelOnce(entered, &enterOnce)
			<-release // ignore cancellation to force a genuinely late successful read
			return readAtBytes(oldData, p, off)
		}
		return readAtBytes(newData, p, off)
	})

	v.Retry()
	env.pumpUntil("blocked retry read entered", func() bool {
		select {
		case <-entered:
			return true
		default:
			return false
		}
	})
	if p := v.Preview.Peek(); p == nil || p.Phase != PreviewLoading || p.Name != "slow.txt" || p.Kind != PreviewText {
		t.Fatalf("viewer while retry blocked = %+v", p)
	}
	v.Retry()
	if p := v.Preview.Peek(); p == nil || p.Phase != PreviewLoading || p.Name != "slow.txt" {
		t.Fatalf("viewer right after Retry = %+v, want loading slow.txt", p)
	}
	second := env.waitViewer("second attempt ready", v, PreviewReady)
	if second.Kind != PreviewText || second.Name != "slow.txt" || second.Text != string(newData) || second.Truncated || second.Empty {
		t.Fatalf("second attempt viewer = %+v", second)
	}
	if fsys.openCount(slowPath) != 3 {
		t.Fatalf("open count after superseding read = %d, want 3 (preflight + two retries)", fsys.openCount(slowPath))
	}

	postedBefore := env.sched.postedCount()
	closeChannelOnce(release, &releaseOnce)
	env.waitDrain("late superseded attempt callback", postedBefore+1)

	after := v.Preview.Peek()
	if after == nil || after.Phase != PreviewReady || after.Kind != PreviewText || after.Name != "slow.txt" || after.Text != string(newData) {
		t.Fatalf("late superseded attempt overwrote newer result: %+v", after)
	}
	if fsys.openCount(slowPath) != 3 {
		t.Fatalf("late attempt reopened file: count=%d", fsys.openCount(slowPath))
	}
	if !fsys.allReadersClosed() {
		t.Fatalf("superseded readers left open: %v", fsys.readerSnapshot())
	}
	if a.Banner.Peek() != nil {
		t.Fatalf("superseded attempt raised banner: %#v", a.Banner.Peek())
	}
	if a.Notice.Peek() != nil {
		t.Fatalf("superseded attempt raised notice: %#v", a.Notice.Peek())
	}
	if got := a.Viewers(); len(got) != 1 || got[0] != v {
		t.Fatalf("Viewers() = %v, want only the original viewer", got)
	}
}

func TestReconnectDoesNotAdmitOldViewerResult(t *testing.T) {
	home := "/home/alice"
	mod := time.Date(2026, 10, 7, 8, 0, 0, 0, time.UTC)
	slowPath := home + "/slow.txt"
	freshPath := home + "/fresh.txt"
	initialSlow := []byte("INITIAL_SLOW_RESULT")
	slowData := []byte("OLD_GENERATION_RESULT")
	freshData := []byte("fresh result")
	fsys := newFakeFS(home)
	fsys.setFile(slowPath, initialSlow)
	fsys.setFile(freshPath, freshData)
	fsys.setDir(home,
		fileEntry(slowPath, initialSlow, mod),
		fileEntry(freshPath, freshData, mod),
	)
	env := newTestEnv(t, fsys)
	a := env.app
	env.connectOK()

	// A text viewer is materialized by the preflight; the blocked read below
	// is a Retry of that already-existing viewer, so there is a Viewer to close
	// when the connection drops.
	old := env.activateViewer(slowPath)
	initial := env.waitViewer("initial slow viewer before retry", old, PreviewReady)
	if initial.Text != string(initialSlow) {
		t.Fatalf("initial slow viewer = %+v", initial)
	}
	if fsys.openCount(slowPath) != 1 {
		t.Fatalf("initial Open(slow.txt) count = %d, want 1 (preflight)", fsys.openCount(slowPath))
	}

	entered := make(chan struct{})
	release := make(chan struct{})
	var enterOnce, releaseOnce sync.Once
	defer closeChannelOnce(release, &releaseOnce)
	fsys.setReaderHook(slowPath, func(ctx context.Context, r *fakeReader, p []byte, off int64) (int, error) {
		closeChannelOnce(entered, &enterOnce)
		<-release // survive cancellation so only generation/closed guards can reject it
		return readAtBytes(r.data, p, off)
	})

	// The viewer's Retry is now the old-generation attempt: its read gets the
	// renamed slowData content (the fixture data did not change; the hook
	// returns the same length), and it blocks until released below.
	fsys.setFile(slowPath, slowData)
	old.Retry()
	env.pumpUntil("old-generation viewer read entered", func() bool {
		select {
		case <-entered:
			return true
		default:
			return false
		}
	})
	if p := old.Preview.Peek(); p == nil || p.Phase != PreviewLoading || p.Name != "slow.txt" {
		t.Fatalf("old viewer while blocked = %+v", p)
	}

	fsys.setListError(home, remote.Wrap(remote.KindDisconnected, "list", errors.New("link dropped")))
	a.Refresh()
	env.pumpUntil("disconnect while old viewer still blocked", func() bool {
		return a.Phase.Peek() == PhaseDisconnected && a.RetryAvailable.Peek()
	})
	if got := a.Viewers(); len(got) != 0 {
		t.Fatalf("disconnect left viewers open: %v", got)
	}
	if a.ViewerForPath(slowPath) != nil || !old.closed || old.token != "" {
		t.Fatalf("disconnect did not close old viewer: closed=%v token=%q", old.closed, old.token)
	}
	env.waitCloserCount(1)
	if env.closer.count() != 1 {
		t.Fatalf("transport disconnect closer count=%d, want 1", env.closer.count())
	}

	// Reconnect while the old viewer goroutine is still alive: the new
	// connection generation must not revive viewers or admit the stale result.
	fsys.setListError(home, nil)
	if err := a.Reconnect(); err != nil {
		t.Fatalf("Reconnect: %v", err)
	}
	env.waitConnected("reconnected while old viewer blocked")
	if got := a.Viewers(); len(got) != 0 || a.ViewerForPath(slowPath) != nil {
		t.Fatalf("reconnect restored transient viewers: %v", got)
	}
	fresh := env.activateViewer(freshPath)
	fm := env.waitViewer("fresh viewer after reconnect", fresh, PreviewReady)
	if fm.Name != "fresh.txt" || fm.Text != "fresh result" || fm.Kind != PreviewText {
		t.Fatalf("fresh viewer = %+v", fm)
	}

	postedBefore := env.sched.postedCount()
	closeChannelOnce(release, &releaseOnce)
	env.waitDrain("late viewer result from lost generation", postedBefore+1)
	after := fresh.Preview.Peek()
	if after == nil || after.Phase != PreviewReady || after.Name != "fresh.txt" || after.Text != "fresh result" || after.Kind != PreviewText {
		t.Fatalf("old-generation viewer result polluted reconnected state: %+v", after)
	}
	if stale := old.Preview.Peek(); stale != nil && stale.Phase == PreviewReady {
		t.Fatalf("closed viewer accepted a stale result: %+v", stale)
	}
	if a.Phase.Peek() != PhaseConnected || a.CurrentPath.Peek() != home || a.NavPhase.Peek() != NavReady {
		t.Fatalf("stale viewer changed connection/nav: phase=%v path=%q nav=%v", a.Phase.Peek(), a.CurrentPath.Peek(), a.NavPhase.Peek())
	}
	if a.Banner.Peek() != nil {
		t.Fatalf("late old result raised a banner: %#v", a.Banner.Peek())
	}
	if a.Notice.Peek() != nil {
		t.Fatalf("late old result raised a notice: %#v", a.Notice.Peek())
	}
	if fsys.openCount(slowPath) != 2 || fsys.openCount(freshPath) != 1 {
		t.Fatalf("unexpected opens slow=%d fresh=%d", fsys.openCount(slowPath), fsys.openCount(freshPath))
	}
	if got := a.Viewers(); len(got) != 1 || got[0] != fresh {
		t.Fatalf("Viewers() after stale callback = %v, want only fresh viewer", got)
	}
	if !fsys.allReadersClosed() {
		t.Fatalf("old-generation viewer reader not closed after release: %v", fsys.readerSnapshot())
	}
}

func TestStreamOpenErrorMovesActiveVideoToPlaybackError(t *testing.T) {
	home := "/home/alice"
	mod := time.Date(2026, 10, 8, 8, 0, 0, 0, time.UTC)
	clipPath := home + "/clip.mp4"
	clipData := []byte("video bytes never opened")
	fsys := newFakeFS(home)
	fsys.setFile(clipPath, clipData)
	fsys.setDir(home, fileEntry(clipPath, clipData, mod))
	fsys.setOpenError(clipPath, remote.Wrap(remote.KindPermission, "open", fs.ErrPermission))
	env := newTestEnv(t, fsys)
	a := env.app
	env.connectOK()

	v := env.activateViewer(clipPath)
	ready := env.waitViewer("video ready before stream error", v, PreviewReady)
	if ready.Kind != PreviewVideo || ready.VideoURL == "" || ready.Token == "" {
		t.Fatalf("video viewer = %+v", ready)
	}
	if fsys.openCount(clipPath) != 0 {
		t.Fatal("video viewer opened file before an HTTP request")
	}
	status, _, err := httpGetResult(ready.VideoURL)
	if err != nil {
		t.Fatalf("GET video with denied remote open: %v", err)
	}
	if status != 502 {
		t.Fatalf("GET video with denied remote open status=%d, want 502", status)
	}
	m := env.waitViewer("playback error from stream callback", v, PreviewError)
	if m.Kind != PreviewVideo || m.Name != "clip.mp4" || m.Message != "无法播放此视频（可能缺少系统解码器）" || m.Token != "" || m.VideoURL != "" || m.CanRetry || !m.CanDownload {
		t.Fatalf("video viewer after stream error = %+v", m)
	}
	if v.token != "" {
		t.Fatalf("viewer token=%q after stream error, want revoked", v.token)
	}
	if status, _ := httpGetOK(t, ready.VideoURL); status != 404 {
		t.Fatalf("errored video token status=%d, want 404", status)
	}
	if a.Phase.Peek() != PhaseConnected || a.Banner.Peek() != nil {
		t.Fatalf("non-disconnect stream error changed connection state: phase=%v banner=%#v", a.Phase.Peek(), a.Banner.Peek())
	}
	if fsys.openCount(clipPath) != 1 {
		t.Fatalf("remote Open count after one failed HTTP request = %d, want 1", fsys.openCount(clipPath))
	}
	if got := a.Viewers(); len(got) != 1 || got[0] != v {
		t.Fatalf("stream error removed the viewer: %v", got)
	}
}

func TestPreviewBaseDownloadFlagTracksOrdinaryFile(t *testing.T) {
	// Directories, symlinks, special files and selection paths that are not
	// ordinary files must not expose a download action in preview state.
	entry := remote.Entry{Path: "/home/alice/movie.mp4", Name: "movie.mp4", Size: 42, Mode: 0o644}
	m := previewBase(entry, true)
	if !m.CanDownload || !m.HasEntry || m.Name != "movie.mp4" || m.TypeLabel != "MP4" || m.Size != 42 {
		t.Fatalf("previewBase = %+v", m)
	}
	if m2 := previewBase(entry, false); m2.CanDownload {
		t.Fatalf("non-ordinary previewBase CanDownload=true: %+v", m2)
	}
}

func TestViewerRetryRefreshesChangedTextSize(t *testing.T) {
	home := "/home/alice"
	mod := time.Date(2026, 10, 12, 8, 0, 0, 0, time.UTC)
	path := home + "/report.txt"
	fsys := newFakeFS(home)
	fsys.setFile(path, []byte("x"))
	fsys.setDir(home, fileEntryWithSize(path, 1, mod))
	fsys.setOpenError(path, remote.Wrap(remote.KindPermission, "open", fs.ErrPermission))
	env := newTestEnv(t, fsys)
	env.connectOK()

	v := env.activateViewer(path)
	failed := env.waitViewer("initial failed text viewer", v, PreviewError)
	if failed.Size != 1 || !failed.CanRetry {
		t.Fatalf("initial failed viewer = %+v", failed)
	}
	newData := []byte("recovered report body with a new and larger size")
	fsys.setFile(path, newData)
	fsys.setOpenError(path, nil)
	v.Retry()
	if p := v.Preview.Peek(); p == nil || p.Phase != PreviewLoading {
		t.Fatalf("viewer right after Retry = %+v, want loading", p)
	}
	m := env.waitViewer("text viewer after Stat + Retry", v, PreviewReady)
	if m.Kind != PreviewText || m.Text != string(newData) || m.Size != int64(len(newData)) || m.Truncated || !v.CanDownload() {
		t.Fatalf("retried text viewer = %+v, want fresh size and full content", m)
	}
	if got := v.Entry().Size; got != int64(len(newData)) {
		t.Fatalf("refreshed viewer entry size = %d, want %d", got, len(newData))
	}
	if got := fsys.statCount(path); got != 1 {
		t.Fatalf("Retry Stat count = %d, want 1", got)
	}
	if got := fsys.openCount(path); got != 2 {
		t.Fatalf("Retry Open count = %d, want 2 (failed preflight + retry read)", got)
	}
}

func TestViewerRetryRefreshesChangedImageSizeAndLimits(t *testing.T) {
	t.Run("smaller listed size then larger valid image", func(t *testing.T) {
		home := "/home/alice"
		mod := time.Date(2026, 10, 13, 8, 0, 0, 0, time.UTC)
		path := home + "/picture.png"
		data := testPNG(t, 4, 3)
		fsys := newFakeFS(home)
		fsys.setFile(path, data)
		fsys.setDir(home, fileEntryWithSize(path, 1, mod))
		fsys.setOpenError(path, remote.Wrap(remote.KindPermission, "open", fs.ErrPermission))
		env := newTestEnv(t, fsys)
		env.connectOK()
		v := env.activateViewer(path)
		failed := env.waitViewer("failed image before size refresh", v, PreviewError)
		if failed.Kind != PreviewImage || !failed.CanRetry || failed.Size != 1 {
			t.Fatalf("initial failed image = %+v", failed)
		}
		fsys.setOpenError(path, nil)
		v.Retry()
		if p := v.Preview.Peek(); p == nil || p.Phase != PreviewLoading || p.Kind != PreviewImage {
			t.Fatalf("image viewer right after Retry = %+v, want loading", p)
		}
		m := env.waitViewer("image ready after size refresh", v, PreviewReady)
		if m.Kind != PreviewImage || m.Image == nil || m.ImageWidth != 4 || m.ImageHeight != 3 || m.Size != int64(len(data)) {
			t.Fatalf("retried image = %+v, want 4x3 bitmap with size %d", m, len(data))
		}
		if got := v.Entry().Size; got != int64(len(data)) {
			t.Fatalf("refreshed image entry size = %d, want %d", got, len(data))
		}
		if fsys.statCount(path) != 1 || fsys.openCount(path) != 2 {
			t.Fatalf("image Retry calls stat=%d open=%d, want 1/2", fsys.statCount(path), fsys.openCount(path))
		}
	})

	t.Run("grow past ImageMaxBytes is rejected before Open", func(t *testing.T) {
		home := "/home/alice"
		mod := time.Date(2026, 10, 13, 9, 0, 0, 0, time.UTC)
		path := home + "/growing.png"
		data := testPNG(t, 3, 2)
		fsys := newFakeFS(home)
		fsys.setFile(path, data)
		fsys.setDir(home, fileEntryWithSize(path, 1, mod))
		fsys.setOpenError(path, remote.Wrap(remote.KindPermission, "open", fs.ErrPermission))
		env := newTestEnv(t, fsys)
		env.connectOK()
		v := env.activateViewer(path)
		env.waitViewer("failed image before oversize Retry", v, PreviewError)
		fsys.setOpenError(path, nil)
		fsys.setStat(path, fileEntryWithSize(path, preview.ImageMaxBytes+1, mod))
		v.Retry()
		tooLarge := env.waitViewer("oversized image after Stat Retry", v, PreviewError)
		if tooLarge.Message != "图片文件过大（上限 64 MiB），无法预览。" || tooLarge.CanRetry || tooLarge.Size != preview.ImageMaxBytes+1 {
			t.Fatalf("oversized retry viewer = %+v", tooLarge)
		}
		if got := fsys.openCount(path); got != 1 {
			t.Fatalf("oversized retry Open count = %d, want 1 (initial failed attempt only)", got)
		}
		if got := v.Entry().Size; got != preview.ImageMaxBytes+1 {
			t.Fatalf("oversized refreshed entry size = %d, want %d", got, preview.ImageMaxBytes+1)
		}

		fsys.setFile(path, data)
		fsys.setStat(path, fileEntry(path, data, mod))
		v.Retry()
		recovered := env.waitViewer("image recovered after shrinking below limit", v, PreviewReady)
		if recovered.Kind != PreviewImage || recovered.Image == nil || recovered.Size != int64(len(data)) {
			t.Fatalf("recovered image = %+v", recovered)
		}
		if fsys.statCount(path) != 2 || fsys.openCount(path) != 2 {
			t.Fatalf("recovered image calls stat=%d open=%d, want 2/2", fsys.statCount(path), fsys.openCount(path))
		}
	})
}

func TestViewerRetryRefreshesChangedVideoSize(t *testing.T) {
	home := "/home/alice"
	mod := time.Date(2026, 10, 14, 8, 0, 0, 0, time.UTC)
	path := home + "/clip.mp4"
	oldData := []byte("old-video")
	newData := bytes.Repeat([]byte("V-video-"), 1024)
	fsys := newFakeFS(home)
	fsys.setFile(path, oldData)
	fsys.setDir(home, fileEntry(path, oldData, mod))
	env := newTestEnv(t, fsys)
	env.connectOK()
	v := env.activateViewer(path)
	first := env.waitViewer("initial video viewer", v, PreviewReady)
	if first.Kind != PreviewVideo || first.Size != int64(len(oldData)) {
		t.Fatalf("initial video viewer = %+v", first)
	}
	fsys.setFile(path, newData)
	v.Retry()
	if p := v.Preview.Peek(); p == nil || p.Phase != PreviewLoading || p.Kind != PreviewVideo || p.Token != "" {
		t.Fatalf("video viewer right after Retry = %+v, want loading", p)
	}
	if status, _ := httpGetOK(t, first.VideoURL); status != 404 {
		t.Fatalf("old video URL after Retry status=%d, want 404", status)
	}
	retried := env.waitViewer("video ready after size refresh", v, PreviewReady)
	if retried.Kind != PreviewVideo || retried.Size != int64(len(newData)) || retried.Token == "" || retried.Token == first.Token || retried.VideoURL == first.VideoURL {
		t.Fatalf("retried video viewer = %+v, want fresh token and new size %d", retried, len(newData))
	}
	if got := v.Entry().Size; got != int64(len(newData)) {
		t.Fatalf("refreshed video entry size = %d, want %d", got, len(newData))
	}
	if status, body := httpGetOK(t, retried.VideoURL); status != 200 || !bytes.Equal(body, newData) {
		t.Fatalf("retried video GET = status %d, %d bytes, want 200 and %d bytes", status, len(body), len(newData))
	}
	env.pumpUntil("retried video stream reader closed", func() bool { return fsys.allReadersClosed() })
	if fsys.statCount(path) != 1 {
		t.Fatalf("video Retry Stat count = %d, want 1", fsys.statCount(path))
	}
}

func TestViewerRetryDiscardsStaleOrCanceledStatResult(t *testing.T) {
	home := "/home/alice"
	mod := time.Date(2026, 10, 15, 8, 0, 0, 0, time.UTC)
	path := home + "/stat-race.txt"
	initialData := []byte("initial")
	newData := []byte("new content after resize")

	t.Run("superseded Retry", func(t *testing.T) {
		fsys := newFakeFS(home)
		fsys.setFile(path, initialData)
		fsys.setDir(home, fileEntry(path, initialData, mod))
		env := newTestEnv(t, fsys)
		env.connectOK()
		v := env.activateViewer(path)
		env.waitViewer("initial viewer before stat race", v, PreviewReady)
		fsys.setFile(path, newData)
		firstEntered := make(chan struct{})
		releaseFirst := make(chan struct{})
		var firstOnce, releaseOnce sync.Once
		release := func() { closeChannelOnce(releaseFirst, &releaseOnce) }
		defer release()
		var stats atomic.Int32
		fsys.mu.Lock()
		fsys.statHook = func(ctx context.Context, p string) (remote.Entry, error) {
			if stats.Add(1) == 1 {
				firstOnce.Do(func() { close(firstEntered) })
				<-releaseFirst // ignore cancellation: late stat callback must be rejected by req
				return fileEntryWithSize(p, 3, mod), nil
			}
			return fileEntry(p, newData, mod), nil
		}
		fsys.mu.Unlock()

		v.Retry()
		waitClosed(t, firstEntered, "first retry Stat entered")
		v.Retry()
		ready := env.waitViewer("second retry Stat complete", v, PreviewReady)
		if ready.Kind != PreviewText || ready.Text != string(newData) || ready.Size != int64(len(newData)) {
			t.Fatalf("second retry viewer = %+v", ready)
		}
		opensBefore := fsys.openCount(path)
		postedBefore := env.sched.postedCount()
		release()
		env.waitDrain("late superseded Stat callback", postedBefore+1)
		after := v.Preview.Peek()
		if after == nil || after.Phase != PreviewReady || after.Text != string(newData) || after.Size != int64(len(newData)) {
			t.Fatalf("late superseded Stat polluted viewer: %+v", after)
		}
		if fsys.openCount(path) != opensBefore {
			t.Fatalf("late superseded Stat reopened file: %d -> %d", opensBefore, fsys.openCount(path))
		}
		if stats.Load() != 2 {
			t.Fatalf("Stat calls = %d, want 2", stats.Load())
		}
	})

	t.Run("closed viewer", func(t *testing.T) {
		fsys := newFakeFS(home)
		fsys.setFile(path, initialData)
		fsys.setDir(home, fileEntry(path, initialData, mod))
		env := newTestEnv(t, fsys)
		env.connectOK()
		v := env.activateViewer(path)
		env.waitViewer("initial viewer before closed Stat", v, PreviewReady)
		entered := make(chan struct{})
		release := make(chan struct{})
		var enterOnce, releaseOnce sync.Once
		releaseFn := func() { closeChannelOnce(release, &releaseOnce) }
		defer releaseFn()
		fsys.mu.Lock()
		fsys.statHook = func(ctx context.Context, p string) (remote.Entry, error) {
			enterOnce.Do(func() { close(entered) })
			<-release
			return fileEntry(p, newData, mod), nil
		}
		fsys.mu.Unlock()

		v.Retry()
		waitClosed(t, entered, "closed viewer retry Stat entered")
		v.Close()
		opensBefore := fsys.openCount(path)
		postedBefore := env.sched.postedCount()
		releaseFn()
		env.waitDrain("closed viewer late Stat callback", postedBefore+1)
		if p := v.Preview.Peek(); p == nil || p.Phase != PreviewLoading {
			t.Fatalf("closed viewer accepted late Stat result: %+v", p)
		}
		if fsys.openCount(path) != opensBefore {
			t.Fatalf("closed viewer late Stat opened file: %d -> %d", opensBefore, fsys.openCount(path))
		}
		if got := env.app.ViewerForPath(path); got != nil {
			t.Fatalf("closed viewer remains registered: %v", env.app.ViewerForPath(path))
		}
	})
}

type fixedReadAtResult struct {
	n   int
	err error
}

func (r fixedReadAtResult) ReadAt(p []byte, off int64) (int, error) {
	return r.n, r.err
}

func TestReadAtFullRejectsInvalidReadCounts(t *testing.T) {
	cases := []struct {
		name string
		n    int
		err  error
	}{
		{"negative count", -1, nil},
		{"count larger than buffer", 9, nil},
		{"negative with EOF", -1, io.EOF},
		{"oversized with EOF", 9, io.EOF},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			buf := make([]byte, 8)
			err := readAtFull(context.Background(), fixedReadAtResult{n: tc.n, err: tc.err}, buf)
			if err == nil {
				t.Fatalf("readAtFull(n=%d, err=%v) succeeded, want invalid-count error", tc.n, tc.err)
			}
		})
	}
}

func TestRunPreviewTaskRejectsOversizedImageBeforeOpen(t *testing.T) {
	home := "/home/alice"
	path := home + "/huge.png"
	fsys := newFakeFS(home)
	entry := fileEntryWithSize(path, preview.ImageMaxBytes+1, time.Time{})
	a := &App{previewRuntime: previewRuntime{previewSlots: make(chan struct{}, previewTaskSlots)}}
	result, err := a.runPreviewTaskWithHelper(context.Background(), &previewGate{}, 0, fsys, entry, preview.KindImage, nil, 0)
	if result != nil || !errors.Is(err, preview.ErrImageTooLarge) {
		t.Fatalf("runPreviewTaskWithHelper oversized image = (%+v, %v), want nil and ErrImageTooLarge", result, err)
	}
	if got := fsys.openCount(path); got != 0 {
		t.Fatalf("oversized image fallback opened remote file %d times", got)
	}
}

func TestRequestPreviewRejectsNilSessionFS(t *testing.T) {
	home := "/home/alice"
	mod := time.Date(2026, 10, 16, 8, 0, 0, 0, time.UTC)
	textData := []byte("text")
	imageData := []byte("image")
	videoData := []byte("video")
	fsys := newFakeFS(home)
	fsys.setFile(home+"/a.txt", textData)
	fsys.setFile(home+"/a.png", imageData)
	fsys.setFile(home+"/a.mp4", videoData)
	fsys.setDir(home,
		fileEntry(home+"/a.txt", textData, mod),
		fileEntry(home+"/a.png", imageData, mod),
		fileEntry(home+"/a.mp4", videoData, mod),
	)
	env := newTestEnv(t, fsys)
	env.connectOK()
	a := env.app
	entries := []remote.Entry{
		fileEntry(home+"/a.txt", textData, mod),
		fileEntry(home+"/a.png", imageData, mod),
		fileEntry(home+"/a.mp4", videoData, mod),
	}
	a.sessionFS = nil
	for _, entry := range entries {
		if v, l := a.requestPreview(entry, true, "", nil, nil); v != nil || l != nil {
			t.Fatalf("requestPreview(%s) with nil session = (%v,%v), want nil,nil", entry.Path, v, l)
		}
		if v := a.OpenViewer(entry); v != nil {
			t.Fatalf("OpenViewer(%s) with nil session = %v, want nil", entry.Path, v)
		}
	}
	if got := a.OpenPreviewEntries(entries); len(got) != 0 {
		t.Fatalf("OpenPreviewEntries with nil session = %v, want none", got)
	}
	if len(a.Viewers()) != 0 || len(a.previewPending) != 0 || len(a.previewBatches) != 0 {
		t.Fatalf("nil session created preview state: viewers=%v pending=%d batches=%d", a.Viewers(), len(a.previewPending), len(a.previewBatches))
	}
	if a.Notice.Peek() != nil || a.Banner.Peek() != nil {
		t.Fatalf("nil session preview raised feedback: notice=%#v banner=%#v", a.Notice.Peek(), a.Banner.Peek())
	}
}
