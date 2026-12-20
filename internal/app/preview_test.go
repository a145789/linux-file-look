package app

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/png"
	"io/fs"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"sync"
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

func TestPreviewTextVariants(t *testing.T) {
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
	env.connectOK()

	t.Run("utf8 text ready", func(t *testing.T) {
		env.selectDebounced(notePath)
		m := env.waitPreview("note preview", PreviewReady)
		if m.Kind != PreviewText || !m.HasEntry || m.Name != "note.txt" || m.TypeLabel != "TXT" || m.Size != int64(len(noteData)) {
			t.Fatalf("text preview metadata = %+v", m)
		}
		if m.Text != string(noteData) || m.Truncated || m.Empty || m.Message != "" || !m.CanDownload || m.CanRetry || m.Image != nil || m.VideoURL != "" || m.Token != "" {
			t.Fatalf("text preview content/flags = %+v", m)
		}
	})

	t.Run("empty file", func(t *testing.T) {
		env.selectDebounced(emptyPath)
		m := env.waitPreview("empty preview", PreviewReady)
		if m.Kind != PreviewText || m.Name != "empty.log" || m.TypeLabel != "LOG" || m.Size != 0 || !m.Empty || m.Message != "空文件" || m.Text != "" || m.Truncated || !m.CanDownload || m.CanRetry {
			t.Fatalf("empty preview = %+v", m)
		}
		if fsys.openCount(emptyPath) != 1 {
			t.Fatalf("empty file Open count=%d, want 1", fsys.openCount(emptyPath))
		}
	})

	t.Run("large text truncated at limit", func(t *testing.T) {
		env.selectDebounced(hugePath)
		m := env.waitPreview("huge text preview", PreviewReady)
		if m.Kind != PreviewText || !m.Truncated || m.Empty || !m.CanDownload || m.CanRetry {
			t.Fatalf("large text preview flags = %+v", m)
		}
		if len(m.Text) != preview.TextLimit || strings.Contains(m.Text, "TAIL") || m.Size != int64(len(hugeData)) {
			t.Fatalf("large text len=%d size=%d tailPresent=%v, want capped at %d", len(m.Text), m.Size, strings.Contains(m.Text, "TAIL"), preview.TextLimit)
		}
	})

	t.Run("unknown extension containing NUL is binary", func(t *testing.T) {
		env.selectDebounced(nulPath)
		m := env.waitPreview("NUL binary preview", PreviewUnsupported)
		if m.Kind != PreviewOther || m.Message != "不支持预览此类型" || m.Name != "blob.dat" || m.TypeLabel != "DAT" || !m.CanDownload || m.CanRetry || m.Text != "" || !m.HasEntry {
			t.Fatalf("NUL binary preview = %+v", m)
		}
	})

	t.Run("known binary extension rejected without opening", func(t *testing.T) {
		opensBefore := fsys.openCount(zipPath)
		env.selectDebounced(zipPath)
		m := env.waitPreview("known binary preview", PreviewUnsupported)
		if m.Kind != PreviewOther || m.Message != "不支持预览此类型" || m.Name != "archive.zip" || m.TypeLabel != "ZIP" || !m.CanDownload || m.CanRetry {
			t.Fatalf("known binary preview = %+v", m)
		}
		if fsys.openCount(zipPath) != opensBefore {
			t.Fatalf("known binary was opened: count=%d", fsys.openCount(zipPath))
		}
	})

	t.Run("invalid UTF-8 replaced in text", func(t *testing.T) {
		env.selectDebounced(legacyPath)
		m := env.waitPreview("legacy invalid UTF-8 preview", PreviewReady)
		if m.Kind != PreviewText || m.Text != "01234567890123456789\uFFFDx" || m.Truncated || m.Empty || !m.CanDownload {
			t.Fatalf("invalid UTF-8 preview = %+v", m)
		}
	})

	if !fsys.allReadersClosed() {
		t.Fatalf("preview readers left open: %v", fsys.readerSnapshot())
	}
}

func TestPreviewImageVariants(t *testing.T) {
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
		env.selectDebounced(validPath)
		m := env.waitPreview("valid PNG preview", PreviewReady)
		if m.Kind != PreviewImage || m.Name != "pic.png" || m.TypeLabel != "PNG" || m.Image == nil || m.ImageWidth != 3 || m.ImageHeight != 2 || m.Size != int64(len(validData)) {
			t.Fatalf("valid image preview = %+v", m)
		}
		if w, h := m.Image.Size(); w != 3 || h != 2 {
			t.Fatalf("bitmap size = %dx%d, want 3x2", w, h)
		}
		if !m.CanDownload || m.CanRetry || m.Text != "" || m.VideoURL != "" || m.Message != "" || !m.HasEntry {
			t.Fatalf("valid image flags = %+v", m)
		}
	})

	t.Run("corrupt image reports decode error without retry", func(t *testing.T) {
		env.selectDebounced(corruptPath)
		m := env.waitPreview("corrupt PNG preview", PreviewError)
		if m.Kind != PreviewImage || m.Name != "corrupt.png" || m.Image != nil || m.Message != "图片已损坏或无法解码" || m.CanRetry || !m.CanDownload || !m.HasEntry {
			t.Fatalf("corrupt image preview = %+v", m)
		}
	})

	t.Run("non-image bytes with image extension", func(t *testing.T) {
		env.selectDebounced(fakePath)
		m := env.waitPreview("fake PNG preview", PreviewError)
		want := "图片格式不支持（仅支持 JPEG、PNG、GIF、WebP 和 BMP），无法预览"
		if m.Kind != PreviewImage || m.Name != "fake.png" || m.Message != want || m.CanRetry || !m.CanDownload || m.Image != nil {
			t.Fatalf("fake image preview = %+v, want message %q", m, want)
		}
	})

	t.Run("oversized metadata rejected before Open", func(t *testing.T) {
		opensBefore := fsys.openCount(hugePath)
		env.selectDebounced(hugePath)
		m := env.waitPreview("oversized image preview", PreviewError)
		if m.Kind != PreviewImage || m.Name != "huge.jpg" || m.TypeLabel != "JPG" || m.Size != preview.ImageMaxBytes+1 || m.Image != nil {
			t.Fatalf("oversized image preview = %+v", m)
		}
		if m.Message != "图片文件过大（上限 64 MiB），无法预览。" || m.CanRetry || !m.CanDownload {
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
		t.Fatalf("image preview readers left open: %v", fsys.readerSnapshot())
	}
}

func TestPreviewVideoURLTokensAndRevocation(t *testing.T) {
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

	env.selectDebounced(clipPath)
	first := env.waitPreview("first video preview", PreviewReady)
	if first.Kind != PreviewVideo || !first.HasEntry || first.Name != "clip.mp4" || first.TypeLabel != "MP4" || first.Size != int64(len(clipData)) || !first.CanDownload || first.CanRetry || first.Image != nil || first.Text != "" {
		t.Fatalf("first video preview = %+v", first)
	}
	if first.Token == "" || len(first.Token) < 32 || first.VideoURL == "" {
		t.Fatalf("video token/url = %q / %q, want random URL-safe token and URL", first.Token, first.VideoURL)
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

	// Switching preview revokes the previous token immediately, before the new
	// selection's debounce even fires.
	a.SelectionChanged([]string{otherPath})
	if a.Preview.Peek().Phase != PreviewIdle || a.previewToken != "" {
		t.Fatalf("switching video did not clear/revoke immediately: preview=%#v token=%q", a.Preview.Peek(), a.previewToken)
	}
	if status, _ := httpGetOK(t, first.VideoURL); status != 404 {
		t.Fatalf("old token after switch status=%d, want 404", status)
	}
	env.sched.advance(150 * time.Millisecond)
	second := env.waitPreview("second video preview", PreviewReady)
	if second.Kind != PreviewVideo || second.Name != "other.m4v" || second.Token == "" || second.Token == first.Token || second.VideoURL == first.VideoURL {
		t.Fatalf("second video preview = %+v, want fresh token", second)
	}
	if status, body := httpGetOK(t, second.VideoURL); status != 200 || !reflect.DeepEqual(body, otherData) {
		t.Fatalf("GET second video = (%d,%q), want 200 with other bytes", status, body)
	}
	if status, _ := httpGetOK(t, first.VideoURL); status != 404 {
		t.Fatalf("first token became valid again: status=%d", status)
	}
	env.pumpUntil("second stream reader closed", func() bool { return fsys.allReadersClosed() })

	// Clearing the selection revokes the active token.
	a.SelectionChanged(nil)
	if a.Preview.Peek().Phase != PreviewIdle || a.previewToken != "" {
		t.Fatalf("clearing selection did not clear/revoke video: preview=%#v token=%q", a.Preview.Peek(), a.previewToken)
	}
	if status, _ := httpGetOK(t, second.VideoURL); status != 404 {
		t.Fatalf("token after clearing selection status=%d, want 404", status)
	}

	env.selectDebounced(clipPath)
	third := env.waitPreview("third video preview", PreviewReady)
	if third.Kind != PreviewVideo || third.Token == "" || third.Token == first.Token || third.Token == second.Token {
		t.Fatalf("third video preview = %+v, want new token", third)
	}
	// Hiding the whole preview pane revokes the active token and persists.
	a.SetPreviewVisible(false)
	if a.PreviewVisible.Peek() || a.Preview.Peek().Phase != PreviewIdle || a.previewToken != "" {
		t.Fatalf("hiding preview left active token: visible=%v preview=%#v token=%q", a.PreviewVisible.Peek(), a.Preview.Peek(), a.previewToken)
	}
	if status, _ := httpGetOK(t, third.VideoURL); status != 404 {
		t.Fatalf("token after hiding preview status=%d, want 404", status)
	}
	if env.savedConfig().PreviewVisible {
		t.Fatal("preview_visible=false was not saved when revoking stream")
	}
	if !fsys.allReadersClosed() {
		t.Fatalf("video stream readers left open: %v", fsys.readerSnapshot())
	}
}

func TestPreviewPlaybackFailedHandlesOnlyCurrentVideoToken(t *testing.T) {
	home := "/home/alice"
	mod := time.Date(2026, 10, 4, 8, 0, 0, 0, time.UTC)
	clipPath := home + "/clip.mp4"
	clipData := []byte("fake-mp4-stream-bytes")
	fsys := newFakeFS(home)
	fsys.setFile(clipPath, clipData)
	fsys.setDir(home, fileEntry(clipPath, clipData, mod))
	env := newTestEnv(t, fsys)
	a := env.app
	env.connectOK()
	env.selectDebounced(clipPath)
	ready := env.waitPreview("video ready", PreviewReady)
	token, videoURL := ready.Token, ready.VideoURL
	if token == "" || videoURL == "" {
		t.Fatalf("ready video missing token/url: %+v", ready)
	}

	// A stale token error must be ignored and must not revoke the live token.
	a.PreviewPlaybackFailed("stale-token", errors.New("late decoder error"))
	if p := a.Preview.Peek(); p.Phase != PreviewReady || p.Token != token || p.VideoURL != videoURL {
		t.Fatalf("stale playback error changed preview: %+v", p)
	}
	if status, _ := httpGetOK(t, videoURL); status != 200 {
		t.Fatalf("live stream revoked by stale error: status=%d", status)
	}
	env.pumpUntil("live stream reader closed", func() bool { return fsys.allReadersClosed() })

	a.PreviewPlaybackFailed(token, errors.New("no system decoder"))
	m := a.Preview.Peek()
	if m == nil || m.Phase != PreviewError || m.Kind != PreviewVideo || m.Message != "无法播放此视频（可能缺少系统解码器）" {
		t.Fatalf("playback failure preview = %+v", m)
	}
	if m.Token != "" || m.VideoURL != "" || m.CanRetry || !m.CanDownload || !m.HasEntry || m.Name != "clip.mp4" || m.Size != int64(len(clipData)) || m.Kind != PreviewVideo {
		t.Fatalf("playback failure fields = %+v", m)
	}
	if a.previewToken != "" {
		t.Fatalf("previewToken=%q after playback failure, want empty", a.previewToken)
	}
	if status, _ := httpGetOK(t, videoURL); status != 404 {
		t.Fatalf("failed video token status=%d, want 404", status)
	}

	// Repeated and empty-token errors are harmless no-ops.
	a.PreviewPlaybackFailed(token, errors.New("duplicate"))
	a.PreviewPlaybackFailed("", errors.New("empty"))
	after := a.Preview.Peek()
	if after == nil || after.Phase != PreviewError || after.Message != m.Message || after.Name != "clip.mp4" || after.Token != "" {
		t.Fatalf("duplicate playback errors changed preview: %+v", after)
	}
}

func TestRetryPreviewRestartsFailedRead(t *testing.T) {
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

	env.selectDebounced(reportPath)
	failed := env.waitPreview("permission failure preview", PreviewError)
	if failed.Kind != PreviewText || !failed.CanRetry || !failed.CanDownload || failed.Name != "report.txt" || failed.Message != "没有权限读取该文件。" || failed.HasEntry != true {
		t.Fatalf("failed preview = %+v", failed)
	}
	if fsys.openCount(reportPath) != 1 || a.previewCancel != nil {
		t.Fatalf("failed preview resources: opens=%d cancelNil=%v", fsys.openCount(reportPath), a.previewCancel == nil)
	}

	fsys.setOpenError(reportPath, nil)
	a.RetryPreview()
	if p := a.Preview.Peek(); p == nil || p.Phase != PreviewLoading || p.Name != "report.txt" || !p.CanDownload {
		t.Fatalf("preview right after RetryPreview = %+v, want loading report.txt", p)
	}
	m := env.waitPreview("retry succeeded", PreviewReady)
	if m.Kind != PreviewText || m.Name != "report.txt" || m.Text != string(reportData) || m.CanRetry || m.Truncated || m.Empty || !m.CanDownload {
		t.Fatalf("retried preview = %+v", m)
	}
	if fsys.openCount(reportPath) != 2 {
		t.Fatalf("open count after retry = %d, want 2", fsys.openCount(reportPath))
	}
	if !fsys.allReadersClosed() {
		t.Fatalf("retry preview reader not closed: %v", fsys.readerSnapshot())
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
	env.selectDebounced(missingPath)
	missing := env.waitPreview("missing file preview error", PreviewError)
	if missing.Message != "文件不存在或已被移除。" || !missing.CanRetry || missing.Kind != PreviewText || !missing.CanDownload {
		t.Fatalf("missing-file preview = %+v", missing)
	}
}

func TestRapidPreviewSwitchingDiscardsLateOldImage(t *testing.T) {
	home := "/home/alice"
	mod := time.Date(2026, 10, 6, 8, 0, 0, 0, time.UTC)
	slowPath := home + "/slow.png"
	middlePath := home + "/middle.txt"
	finalPath := home + "/final.txt"
	slowData := testPNG(t, 4, 3)
	middleData := []byte("middle text")
	finalData := []byte("final text")
	fsys := newFakeFS(home)
	fsys.setFile(slowPath, slowData)
	fsys.setFile(middlePath, middleData)
	fsys.setFile(finalPath, finalData)
	fsys.setDir(home,
		fileEntry(slowPath, slowData, mod),
		fileEntry(middlePath, middleData, mod),
		fileEntry(finalPath, finalData, mod),
	)

	entered := make(chan struct{})
	release := make(chan struct{})
	var enterOnce, releaseOnce sync.Once
	defer closeChannelOnce(release, &releaseOnce)
	fsys.setReaderHook(slowPath, func(ctx context.Context, r *fakeReader, p []byte, off int64) (int, error) {
		closeChannelOnce(entered, &enterOnce)
		<-release // ignore cancellation to force a genuinely late successful decode
		return readAtBytes(r.data, p, off)
	})
	env := newTestEnv(t, fsys)
	a := env.app
	env.connectOK()

	env.selectDebounced(slowPath)
	waitClosed(t, entered, "slow image read entered")
	if p := a.Preview.Peek(); p == nil || p.Phase != PreviewLoading || p.Name != "slow.png" || p.Kind != PreviewImage {
		t.Fatalf("slow preview while blocked = %+v", p)
	}

	a.SelectionChanged([]string{middlePath})
	if a.Preview.Peek().Phase != PreviewIdle {
		t.Fatalf("switching to middle text left preview %v", a.Preview.Peek().Phase)
	}
	env.sched.advance(150 * time.Millisecond)
	middle := env.waitPreview("middle text ready", PreviewReady)
	if middle.Kind != PreviewText || middle.Name != "middle.txt" || middle.Text != "middle text" {
		t.Fatalf("middle preview = %+v", middle)
	}

	a.SelectionChanged([]string{finalPath})
	if a.Preview.Peek().Phase != PreviewIdle {
		t.Fatalf("switching to final text left preview %v", a.Preview.Peek().Phase)
	}
	env.sched.advance(150 * time.Millisecond)
	final := env.waitPreview("final text ready", PreviewReady)
	if final.Kind != PreviewText || final.Name != "final.txt" || final.Text != "final text" {
		t.Fatalf("final preview = %+v", final)
	}

	postedBefore := env.sched.postedCount()
	closeChannelOnce(release, &releaseOnce)
	env.waitDrain("late slow image callback", postedBefore+1)

	after := a.Preview.Peek()
	if after == nil || after.Phase != PreviewReady || after.Kind != PreviewText || after.Name != "final.txt" || after.Text != "final text" || after.Image != nil {
		t.Fatalf("late slow image overwrote final preview: %+v", after)
	}
	if fsys.openCount(slowPath) != 1 || fsys.openCount(middlePath) != 1 || fsys.openCount(finalPath) != 1 {
		t.Fatalf("unexpected opens slow=%d middle=%d final=%d", fsys.openCount(slowPath), fsys.openCount(middlePath), fsys.openCount(finalPath))
	}
	if !fsys.allReadersClosed() {
		t.Fatalf("rapid-switch readers left open: %v", fsys.readerSnapshot())
	}
	if a.Banner.Peek() != nil {
		t.Fatalf("rapid switching raised banner: %#v", a.Banner.Peek())
	}
}

func TestReconnectDoesNotAdmitOldPreviewResult(t *testing.T) {
	home := "/home/alice"
	mod := time.Date(2026, 10, 7, 8, 0, 0, 0, time.UTC)
	slowPath := home + "/slow.txt"
	freshPath := home + "/fresh.txt"
	slowData := []byte("OLD_GENERATION_RESULT")
	freshData := []byte("fresh result")
	fsys := newFakeFS(home)
	fsys.setFile(slowPath, slowData)
	fsys.setFile(freshPath, freshData)
	fsys.setDir(home,
		fileEntry(slowPath, slowData, mod),
		fileEntry(freshPath, freshData, mod),
	)

	entered := make(chan struct{})
	release := make(chan struct{})
	var enterOnce, releaseOnce sync.Once
	defer closeChannelOnce(release, &releaseOnce)
	fsys.setReaderHook(slowPath, func(ctx context.Context, r *fakeReader, p []byte, off int64) (int, error) {
		closeChannelOnce(entered, &enterOnce)
		<-release // survive cancellation so only generation guards can reject it
		return readAtBytes(r.data, p, off)
	})
	env := newTestEnv(t, fsys)
	a := env.app
	env.connectOK()

	env.selectDebounced(slowPath)
	waitClosed(t, entered, "old-generation preview read entered")

	fsys.setListError(home, remote.Wrap(remote.KindDisconnected, "list", errors.New("link dropped")))
	a.Refresh()
	env.pumpUntil("disconnect while old preview still blocked", func() bool {
		return a.Phase.Peek() == PhaseDisconnected && a.RetryAvailable.Peek()
	})
	if p := a.Preview.Peek(); p == nil || p.Phase != PreviewIdle || a.previewToken != "" {
		t.Fatalf("disconnect did not clear preview: %#v", p)
	}
	if env.closer.count() != 1 {
		t.Fatalf("transport disconnect closer count=%d, want 1", env.closer.count())
	}

	// Reconnect while the old preview goroutine is still alive: this verifies
	// that a new connection generation can proceed without the stale result
	// leaking into it.
	fsys.setListError(home, nil)
	if err := a.Reconnect(); err != nil {
		t.Fatalf("Reconnect: %v", err)
	}
	env.waitConnected("reconnected while old preview blocked")
	if p := a.Preview.Peek(); p.Phase != PreviewIdle {
		t.Fatalf("reconnect restored transient preview: %#v", p)
	}
	env.selectDebounced(freshPath)
	fresh := env.waitPreview("fresh preview after reconnect", PreviewReady)
	if fresh.Name != "fresh.txt" || fresh.Text != "fresh result" || fresh.Kind != PreviewText {
		t.Fatalf("fresh preview = %+v", fresh)
	}

	postedBefore := env.sched.postedCount()
	closeChannelOnce(release, &releaseOnce)
	env.waitDrain("late preview result from lost generation", postedBefore+1)
	after := a.Preview.Peek()
	if after == nil || after.Phase != PreviewReady || after.Name != "fresh.txt" || after.Text != "fresh result" || after.Kind != PreviewText {
		t.Fatalf("old-generation preview polluted reconnected state: %+v", after)
	}
	if a.Phase.Peek() != PhaseConnected || a.CurrentPath.Peek() != home || a.NavPhase.Peek() != NavReady {
		t.Fatalf("stale preview changed connection/nav: phase=%v path=%q nav=%v", a.Phase.Peek(), a.CurrentPath.Peek(), a.NavPhase.Peek())
	}
	if a.Banner.Peek() != nil {
		t.Fatalf("late old result raised a banner: %#v", a.Banner.Peek())
	}
	if fsys.openCount(slowPath) != 1 {
		t.Fatalf("old slow file reopened: count=%d", fsys.openCount(slowPath))
	}
	if !fsys.allReadersClosed() {
		t.Fatalf("old-generation preview reader not closed after release: %v", fsys.readerSnapshot())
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

	env.selectDebounced(clipPath)
	ready := env.waitPreview("video ready before stream error", PreviewReady)
	if ready.Kind != PreviewVideo || ready.VideoURL == "" || ready.Token == "" {
		t.Fatalf("video preview = %+v", ready)
	}
	if fsys.openCount(clipPath) != 0 {
		t.Fatal("video preview opened file before an HTTP request")
	}
	status, _, err := httpGetResult(ready.VideoURL)
	if err != nil {
		t.Fatalf("GET video with denied remote open: %v", err)
	}
	if status != 502 {
		t.Fatalf("GET video with denied remote open status=%d, want 502", status)
	}
	m := env.waitPreview("playback error from stream callback", PreviewError)
	if m.Kind != PreviewVideo || m.Name != "clip.mp4" || m.Message != "无法播放此视频（可能缺少系统解码器）" || m.Token != "" || m.VideoURL != "" || m.CanRetry || !m.CanDownload {
		t.Fatalf("video preview after stream error = %+v", m)
	}
	if a.previewToken != "" {
		t.Fatalf("previewToken=%q after stream error, want revoked", a.previewToken)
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
