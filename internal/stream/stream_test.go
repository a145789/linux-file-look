package stream

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"math"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"linux-file-look/internal/remote"
)

// maxStreamRead bounds any single ReadAt issued by the content read layer.
// It is the prefetch chunk size (bounded read-ahead), not the old 32-64 KiB
// per-ServeContent-read limit.
const maxStreamRead = streamPrefetchChunk

func wantHeader(t *testing.T, h http.Header, key, want string) {
	t.Helper()
	if got := h.Get(key); got != want {
		t.Errorf("header %s = %q, want %q", key, got, want)
	}
}

func wantNoHeader(t *testing.T, h http.Header, key string) {
	t.Helper()
	if got := h.Values(key); len(got) != 0 {
		t.Errorf("header %s = %q, want absent", key, got)
	}
}

func TestContentTypeFor(t *testing.T) {
	cases := []struct {
		name   string
		path   string
		exact  string
		prefix string
	}{
		{name: "mp4", path: "/movies/clip.mp4", exact: "video/mp4"},
		{name: "m4v", path: "clip.M4V", exact: "video/mp4"},
		{name: "mov", path: "/a/b/clip.Mov", exact: "video/quicktime"},
		{name: "webm", path: "clip.webm", exact: "video/webm"},
		{name: "mkv", path: "/dir.v2/电影 (1).MKV", exact: "video/x-matroska"},
		{name: "avi", path: "clip.AVI", exact: "video/x-msvideo"},
		{name: "ts", path: "stream.ts", exact: "video/mp2t"},
		{name: "ts upper", path: "stream.TS", exact: "video/mp2t"},
		{name: "m2ts", path: "/bluray/00001.m2ts", exact: "video/mp2t"},
		{name: "mp3", path: "/music/song.mp3", exact: "audio/mpeg"},
		{name: "mp3 upper", path: "SONG.MP3", exact: "audio/mpeg"},
		{name: "wav", path: "/music/sound.wav", exact: "audio/wav"},
		{name: "m4a", path: "/music/track.m4a", exact: "audio/mp4"},
		{name: "m4b", path: "/books/chapter.M4B", exact: "audio/mp4"},
		{name: "aac", path: "/music/track.aac", exact: "audio/aac"},
		{name: "flac", path: "/music/lossless.flac", exact: "audio/flac"},
		{name: "ogg", path: "/music/track.ogg", exact: "audio/ogg"},
		{name: "opus", path: "/music/voice.opus", exact: "audio/opus"},
		{name: "wma", path: "/music/legacy.wma", exact: "audio/x-ms-wma"},
		{name: "aif", path: "/music/clip.aif", exact: "audio/aiff"},
		{name: "aiff", path: "/music/clip.AIFF", exact: "audio/aiff"},
		{name: "mka", path: "/music/audio.mka", exact: "audio/x-matroska"},
		{name: "txt via mime", path: "/notes/readme.txt", prefix: "text/plain"},
		{name: "no extension", path: "/bin/ls", exact: "application/octet-stream"},
		{name: "dotfile", path: "/home/u/.bashrc", exact: "application/octet-stream"},
		{name: "unknown extension", path: "/x/file.zzznotreal", exact: "application/octet-stream"},
		{name: "last extension wins", path: "/x/video.mp4.zzznotreal", exact: "application/octet-stream"},
		{name: "empty path", path: "", exact: "application/octet-stream"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := ContentTypeFor(tc.path)
			if tc.exact != "" && got != tc.exact {
				t.Fatalf("ContentTypeFor(%q) = %q, want %q", tc.path, got, tc.exact)
			}
			if tc.prefix != "" && !strings.HasPrefix(got, tc.prefix) {
				t.Fatalf("ContentTypeFor(%q) = %q, want prefix %q", tc.path, got, tc.prefix)
			}
		})
	}
}

func TestFullGET(t *testing.T) {
	const size = 1000
	fs := &fakeFS{size: size}
	env := newTestEnv(t, fs, "/media/My Clip.MP4")
	errRec := &errorRecorder{}
	env.svc.SetErrorHandler(errRec.handle)

	resp, body := doRequest(t, env.client, http.MethodGet, env.tok.URL, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if want := patternBytes(0, size); !bytes.Equal(body, want) {
		t.Fatalf("body mismatch: got %d bytes, want %d matching bytes", len(body), size)
	}
	wantHeader(t, resp.Header, "Content-Length", "1000")
	wantHeader(t, resp.Header, "Accept-Ranges", "bytes")
	wantHeader(t, resp.Header, "Cache-Control", "no-store")
	wantHeader(t, resp.Header, "Content-Type", "video/mp4")
	wantNoHeader(t, resp.Header, "Content-Range")

	waitFor(t, 2*time.Second, "reader close", func() bool { _, closes, _ := fs.counts(); return closes == 1 })
	opens, closes, active, _ := fs.countsAll()
	if opens != 1 || closes != 1 || active != 0 {
		t.Fatalf("opens=%d closes=%d active=%d, want 1/1/0", opens, closes, active)
	}
	snaps := fs.readerSnaps()
	if len(snaps) != 1 {
		t.Fatalf("readers created = %d, want 1", len(snaps))
	}
	if snaps[0].Offsets[0] != 0 || snaps[0].TotalRead != size || snaps[0].ReadCalls == 0 {
		t.Fatalf("reader stats = %+v, want first offset 0 and total read %d", snaps[0], size)
	}
	if snaps[0].MaxChunk > maxStreamRead {
		t.Fatalf("max read chunk = %d, want <= %d", snaps[0].MaxChunk, maxStreamRead)
	}
	if got := openedPaths(fs); len(got) != 1 || got[0] != "/media/My Clip.MP4" {
		t.Fatalf("Open paths = %v, want [/media/My Clip.MP4]", got)
	}
	if errRec.count() != 0 {
		t.Fatalf("error handler called unexpectedly: %+v", errRec.snapshot())
	}
}

func TestRangeGET(t *testing.T) {
	// Each case runs against a 100-byte fake file.
	cases := []struct {
		name   string
		header string
		start  int64
		length int64
	}{
		{"closed", "bytes=0-9", 0, 10},
		{"closed middle", "bytes=10-19", 10, 10},
		{"closed end clamped", "bytes=90-200", 90, 10},
		{"open ended", "bytes=50-", 50, 50},
		{"suffix", "bytes=-10", 90, 10},
		{"suffix equal to size", "bytes=-100", 0, 100},
		{"suffix larger than size", "bytes=-500", 0, 100},
		{"open ended whole file is 206", "bytes=0-", 0, 100},
		{"single first byte", "bytes=0-0", 0, 1},
		{"single last byte", "bytes=99-99", 99, 1},
		{"leading zeros", "bytes=00000000000000000000000000005-009", 5, 5},
		{"whitespace around value", "  bytes= 1-3  ", 1, 3},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			const size = 100
			fs := &fakeFS{size: size}
			env := newTestEnv(t, fs, "/videos/clip.mp4")
			errRec := &errorRecorder{}
			env.svc.SetErrorHandler(errRec.handle)

			resp, body := doRequest(t, env.client, http.MethodGet, env.tok.URL, map[string]string{"Range": tc.header})
			if resp.StatusCode != http.StatusPartialContent {
				t.Fatalf("status = %d, want 206", resp.StatusCode)
			}
			if want := patternBytes(tc.start, int(tc.length)); !bytes.Equal(body, want) {
				t.Fatalf("body mismatch for %q: got %d bytes, want %d bytes", tc.header, len(body), tc.length)
			}
			wantRange := fmt.Sprintf("bytes %d-%d/%d", tc.start, tc.start+tc.length-1, size)
			wantHeader(t, resp.Header, "Content-Range", wantRange)
			wantHeader(t, resp.Header, "Content-Length", strconv.FormatInt(tc.length, 10))
			wantHeader(t, resp.Header, "Accept-Ranges", "bytes")
			wantHeader(t, resp.Header, "Cache-Control", "no-store")
			wantHeader(t, resp.Header, "Content-Type", "video/mp4")

			waitFor(t, 2*time.Second, "reader close", func() bool { _, closes, _ := fs.counts(); return closes == 1 })
			opens, closes, active, _ := fs.countsAll()
			if opens != 1 || closes != 1 || active != 0 {
				t.Fatalf("opens=%d closes=%d active=%d, want 1/1/0", opens, closes, active)
			}
			snaps := fs.readerSnaps()
			s := snaps[0]
			if s.Offsets[0] != tc.start {
				t.Fatalf("first ReadAt offset = %d, want %d", s.Offsets[0], tc.start)
			}
			if s.TotalRead != tc.length {
				t.Fatalf("total read = %d, want %d", s.TotalRead, tc.length)
			}
			limit := tc.start + tc.length
			var sum int64
			for i, off := range s.Offsets {
				if off < tc.start || off+int64(s.Lens[i]) > limit {
					t.Fatalf("ReadAt #%d [%d,+%d] outside requested range [%d,%d)", i, off, s.Lens[i], tc.start, limit)
				}
				sum += int64(s.Lens[i])
			}
			if sum != tc.length {
				t.Fatalf("requested read lengths sum = %d, want %d", sum, tc.length)
			}
			if s.ReadCalls == 0 {
				t.Fatal("ReadAt was never called")
			}
			if s.MaxChunk > maxStreamRead {
				t.Fatalf("max chunk = %d, want <= %d", s.MaxChunk, maxStreamRead)
			}
			if errRec.count() != 0 {
				t.Fatalf("error handler called: %+v", errRec.snapshot())
			}
		})
	}
}

func TestInvalidRangeGET(t *testing.T) {
	headers := []string{
		"bytes=100-",
		"bytes=100-200",
		"bytes=101-102",
		"bytes=50-40",
		"bytes=10-9",
		"bytes=abc-def",
		"bytes=0-x",
		"bytes=x-1",
		"bytes=-",
		"bytes=--1",
		"bytes=0-1-2",
		"bytes=1",
		"items=0-1",
		"bytes 0-1",
		"bytes=0-1=2",
		"bytes=99999999999999999999999999999-",
		"bytes=0-1,abc",
	}
	for _, h := range headers {
		t.Run(h, func(t *testing.T) {
			fs := &fakeFS{size: 100}
			env := newTestEnv(t, fs, "/videos/clip.mp4")
			errRec := &errorRecorder{}
			env.svc.SetErrorHandler(errRec.handle)

			resp, body := doRequest(t, env.client, http.MethodGet, env.tok.URL, map[string]string{"Range": h})
			if resp.StatusCode != http.StatusRequestedRangeNotSatisfiable {
				t.Fatalf("status = %d, want 416", resp.StatusCode)
			}
			if !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/plain") {
				t.Errorf("Content-Type = %q, want text/plain", resp.Header.Get("Content-Type"))
			}
			if len(body) == 0 {
				t.Error("GET 416 response has an empty body")
			}
			if strings.HasPrefix(h, "bytes=100-") || strings.HasPrefix(h, "bytes=101-") {
				wantHeader(t, resp.Header, "Content-Range", "bytes */100")
			}
			opens, closes, active := fs.counts()
			if opens != 1 || closes != 1 || active != 0 {
				t.Fatalf("invalid Range lifecycle: opens=%d closes=%d active=%d, want 1/1/0", opens, closes, active)
			}
			if s := fs.readerSnaps()[0]; s.ReadCalls != 0 {
				t.Fatalf("invalid Range read %d times, want no file reads", s.ReadCalls)
			}
			if errRec.count() != 0 {
				t.Fatalf("error handler called on 416: %+v", errRec.snapshot())
			}
		})
	}
}

func TestEmptyFileRanges(t *testing.T) {
	for _, h := range []string{"bytes=0-", "bytes=0-0", "bytes=-1", "bytes=0-1,2-3", "items=0-1"} {
		t.Run(h, func(t *testing.T) {
			fs := &fakeFS{size: 0}
			env := newTestEnv(t, fs, "/empty.mp4")
			resp, body := doRequest(t, env.client, http.MethodGet, env.tok.URL, map[string]string{"Range": h})
			if resp.StatusCode != http.StatusRequestedRangeNotSatisfiable {
				t.Fatalf("status = %d, want 416", resp.StatusCode)
			}
			wantHeader(t, resp.Header, "Content-Range", "bytes */0")
			wantHeader(t, resp.Header, "Content-Length", strconv.Itoa(len(body)))
			if len(body) == 0 {
				t.Fatal("GET 416 response has empty body")
			}
			if opens, closes, _ := fs.counts(); opens != 0 || closes != 0 {
				t.Fatalf("416 must not open the empty file: opens=%d closes=%d", opens, closes)
			}
		})
	}
}

func TestEmptyFileNoRange(t *testing.T) {
	fs := &fakeFS{size: 0}
	env := newTestEnv(t, fs, "/empty.mp4")
	errRec := &errorRecorder{}
	env.svc.SetErrorHandler(errRec.handle)

	resp, body := doRequest(t, env.client, http.MethodGet, env.tok.URL, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if len(body) != 0 {
		t.Fatalf("body length = %d, want 0", len(body))
	}
	wantHeader(t, resp.Header, "Content-Length", "0")
	wantHeader(t, resp.Header, "Accept-Ranges", "bytes")
	wantHeader(t, resp.Header, "Cache-Control", "no-store")
	wantHeader(t, resp.Header, "Content-Type", "video/mp4")
	wantNoHeader(t, resp.Header, "Content-Range")

	waitFor(t, 2*time.Second, "reader close", func() bool { _, closes, _ := fs.counts(); return closes == 1 })
	opens, closes, active, _ := fs.countsAll()
	if opens != 1 || closes != 1 || active != 0 {
		t.Fatalf("opens=%d closes=%d active=%d, want 1/1/0", opens, closes, active)
	}
	snaps := fs.readerSnaps()
	if snaps[0].ReadCalls != 0 || snaps[0].TotalRead != 0 {
		t.Fatalf("empty file must not be read: %+v", snaps[0])
	}
	if errRec.count() != 0 {
		t.Fatalf("error handler called: %+v", errRec.snapshot())
	}
}

func TestMultiRangeUsesMultipart(t *testing.T) {
	const size = 100
	fs := &fakeFS{size: size}
	env := newTestEnv(t, fs, "/videos/clip.mp4")
	resp, body := doRequest(t, env.client, http.MethodGet, env.tok.URL, map[string]string{"Range": "bytes=0-1, 4-5"})
	if resp.StatusCode != http.StatusPartialContent {
		t.Fatalf("status = %d, want 206", resp.StatusCode)
	}
	mediaType, params, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || mediaType != "multipart/byteranges" || params["boundary"] == "" {
		t.Fatalf("Content-Type = %q, want multipart/byteranges with boundary", resp.Header.Get("Content-Type"))
	}
	mr := multipart.NewReader(bytes.NewReader(body), params["boundary"])
	for i, span := range []struct {
		start, length int
		contentRange  string
	}{
		{0, 2, "bytes 0-1/100"},
		{4, 2, "bytes 4-5/100"},
	} {
		part, err := mr.NextPart()
		if err != nil {
			t.Fatalf("part %d: %v", i, err)
		}
		if got := part.Header.Get("Content-Range"); got != span.contentRange {
			t.Fatalf("part %d Content-Range = %q, want %q", i, got, span.contentRange)
		}
		got, err := io.ReadAll(part)
		if err != nil {
			t.Fatalf("read part %d: %v", i, err)
		}
		if want := patternBytes(int64(span.start), span.length); !bytes.Equal(got, want) {
			t.Fatalf("part %d body = %v, want %v", i, got, want)
		}
	}
	if _, err := mr.NextPart(); !errors.Is(err, io.EOF) {
		t.Fatalf("extra multipart part or read error: %v", err)
	}
	waitFor(t, 2*time.Second, "reader close", func() bool { _, closes, _ := fs.counts(); return closes == 1 })
	if opens, closes, active := fs.counts(); opens != 1 || closes != 1 || active != 0 {
		t.Fatalf("opens=%d closes=%d active=%d, want 1/1/0", opens, closes, active)
	}
}

func TestHEADBehavior(t *testing.T) {
	cases := []struct {
		name       string
		size       int64
		header     string
		wantStatus int
		wantLen    string
		wantRange  string
		wantOpen   bool
	}{
		{"no range", 100, "", 200, "100", "", true},
		{"range", 100, "bytes=10-19", 206, "10", "bytes 10-19/100", true},
		{"suffix range", 100, "bytes=-10", 206, "10", "bytes 90-99/100", true},
		{"invalid range", 100, "bytes=50-10", 416, "", "", true},
		{"empty file no range", 0, "", 200, "0", "", true},
		{"empty file with range", 0, "bytes=0-", 416, "32", "bytes */0", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			fs := &fakeFS{size: tc.size}
			env := newTestEnv(t, fs, "/videos/clip.mp4")
			var hdr map[string]string
			if tc.header != "" {
				hdr = map[string]string{"Range": tc.header}
			}
			resp, body := doRequest(t, env.client, http.MethodHead, env.tok.URL, hdr)
			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("status = %d, want %d", resp.StatusCode, tc.wantStatus)
			}
			if len(body) != 0 {
				t.Fatalf("HEAD body length = %d, want 0", len(body))
			}
			switch tc.wantStatus {
			case 200, 206:
				wantHeader(t, resp.Header, "Content-Length", tc.wantLen)
				wantHeader(t, resp.Header, "Accept-Ranges", "bytes")
				wantHeader(t, resp.Header, "Cache-Control", "no-store")
				wantHeader(t, resp.Header, "Content-Type", "video/mp4")
				if tc.wantRange == "" {
					wantNoHeader(t, resp.Header, "Content-Range")
				} else {
					wantHeader(t, resp.Header, "Content-Range", tc.wantRange)
				}
			case 416:
				if tc.wantLen != "" {
					wantHeader(t, resp.Header, "Content-Length", tc.wantLen)
				}
				if tc.wantRange == "" {
					wantNoHeader(t, resp.Header, "Content-Range")
				} else {
					wantHeader(t, resp.Header, "Content-Range", tc.wantRange)
				}
			}

			wantOpens := 0
			if tc.wantOpen {
				wantOpens = 1
			}
			waitFor(t, 2*time.Second, "reader lifecycle", func() bool {
				opens, closes, _ := fs.counts()
				return opens == wantOpens && closes == wantOpens
			})
			if opens, closes, active, _ := fs.countsAll(); opens != wantOpens || closes != wantOpens || active != 0 {
				t.Fatalf("opens=%d closes=%d active=%d, want %d/%d/0", opens, closes, active, wantOpens, wantOpens)
			}
			for _, s := range fs.readerSnaps() {
				if s.ReadCalls != 0 {
					t.Fatalf("HEAD must not read file data: %+v", s)
				}
			}
		})
	}
}

func TestUnknownTokenAndRoutes(t *testing.T) {
	fs := &fakeFS{size: 100}
	env := newTestEnv(t, fs, "/videos/clip.mp4")
	errRec := &errorRecorder{}
	env.svc.SetErrorHandler(errRec.handle)
	base := env.ts.URL
	id := env.tok.ID
	flipped := "A" + id[1:]
	if id[0] == 'A' {
		flipped = "B" + id[1:]
	}

	paths := []string{
		"/",
		"/v",
		"/v/",
		"/v/" + id + "x",
		"/v/" + id + "/",
		"/v/" + id + "/extra",
		"/v/" + id + ".mp4",
		"/v/" + id + "%20",
		"/v/" + id + "%2Fextra",
		"/v/" + id[:len(id)-1],
		"/v/" + flipped,
		"/vv/" + id,
		"/V/" + id,
		"/" + id,
		"/v/not-a-token",
	}
	for _, p := range paths {
		t.Run("GET "+p, func(t *testing.T) {
			resp, body := doRequest(t, env.client, http.MethodGet, base+p, nil)
			if resp.StatusCode != http.StatusNotFound {
				t.Fatalf("status = %d, want 404", resp.StatusCode)
			}
			if string(body) != "not found\n" {
				t.Fatalf("body = %q, want %q", body, "not found\n")
			}
			wantHeader(t, resp.Header, "Content-Length", "10")
			wantHeader(t, resp.Header, "Cache-Control", "no-store")
			if strings.Contains(string(body), id) {
				t.Fatalf("404 body leaks token")
			}
		})
	}

	// Unknown token with a malformed Range is still a 404, not a 416.
	resp, _ := doRequest(t, env.client, http.MethodGet, base+"/v/not-a-token", map[string]string{"Range": "bytes=abc"})
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown token with bad Range: status = %d, want 404", resp.StatusCode)
	}

	// HEAD unknown token: same headers, no body.
	resp, body := doRequest(t, env.client, http.MethodHead, base+"/v/"+id+"x", nil)
	if resp.StatusCode != http.StatusNotFound || len(body) != 0 {
		t.Fatalf("HEAD unknown: status=%d body=%d bytes, want 404/empty", resp.StatusCode, len(body))
	}
	wantHeader(t, resp.Header, "Content-Length", "10")

	if opens, closes, _ := fs.counts(); opens != 0 || closes != 0 {
		t.Fatalf("404 responses opened the remote file: opens=%d closes=%d", opens, closes)
	}
	if errRec.count() != 0 {
		t.Fatalf("error handler called on 404: %+v", errRec.snapshot())
	}

	// A query string is not part of the path; the token still matches.
	resp, body = doRequest(t, env.client, http.MethodGet, env.tok.URL+"?foo=bar&x=1", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("valid token with query: status = %d, want 200", resp.StatusCode)
	}
	if want := patternBytes(0, 100); !bytes.Equal(body, want) {
		t.Fatalf("valid token with query: body mismatch")
	}
	waitFor(t, 2*time.Second, "reader close", func() bool { _, closes, _ := fs.counts(); return closes == 1 })
	if opens, closes, active := fs.counts(); opens != 1 || closes != 1 || active != 0 {
		t.Fatalf("opens=%d closes=%d active=%d, want 1/1/0", opens, closes, active)
	}
}

func TestRevoke(t *testing.T) {
	fs := &fakeFS{size: 100}
	env := newTestEnv(t, fs, "/videos/clip.mp4")
	errRec := &errorRecorder{}
	env.svc.SetErrorHandler(errRec.handle)

	resp, _ := doRequest(t, env.client, http.MethodGet, env.tok.URL, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("initial GET status = %d", resp.StatusCode)
	}
	waitFor(t, 2*time.Second, "first close", func() bool { _, closes, _ := fs.counts(); return closes == 1 })

	// Non-matching revokes do not affect the current token.
	svc := env.svc
	svc.Revoke("")
	svc.Revoke("bogus")
	svc.Revoke(strings.Repeat("A", len(env.tok.ID)))
	resp, _ = doRequest(t, env.client, http.MethodHead, env.tok.URL, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("HEAD after non-matching Revoke: status = %d, want 200", resp.StatusCode)
	}
	wantHeader(t, resp.Header, "Content-Length", "100")
	waitFor(t, 2*time.Second, "second close", func() bool { _, closes, _ := fs.counts(); return closes == 2 })

	// Matching revoke invalidates the token immediately.
	svc.Revoke(env.tok.ID)
	before := len(fs.readerSnaps())
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		resp, body := doRequest(t, env.client, method, env.tok.URL, nil)
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("%s after Revoke: status = %d, want 404", method, resp.StatusCode)
		}
		if method == http.MethodGet && string(body) != "not found\n" {
			t.Fatalf("GET after Revoke body = %q", body)
		}
		if method == http.MethodHead && len(body) != 0 {
			t.Fatalf("HEAD after Revoke returned %d body bytes", len(body))
		}
	}
	if got := len(fs.readerSnaps()); got != before {
		t.Fatalf("requests after Revoke opened the file: readers %d -> %d", before, got)
	}
	if got := fs.readerSnaps()[0].TotalRead; got != 100 {
		t.Fatalf("existing reader totalRead = %d, want 100", got)
	}

	// Repeated revokes are harmless.
	svc.Revoke(env.tok.ID)
	svc.Revoke(env.tok.ID)
	svc.RevokeAll()
	svc.RevokeAll()

	// The revoked token stays dead; a fresh activation works again.
	resp, _ = doRequest(t, env.client, http.MethodGet, env.tok.URL, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("revoked token resurrected: status = %d", resp.StatusCode)
	}
	next, err := svc.Activate(fs, "/next.mp4", 64)
	if err != nil {
		t.Fatalf("Activate after Revoke: %v", err)
	}
	if next.URL != env.ts.URL+"/v/"+next.ID {
		t.Fatalf("next.URL = %q, want %q", next.URL, env.ts.URL+"/v/"+next.ID)
	}
	resp, body := doRequest(t, env.client, http.MethodGet, next.URL, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("new token status = %d, want 200", resp.StatusCode)
	}
	if want := patternBytes(0, 64); !bytes.Equal(body, want) {
		t.Fatalf("new token body mismatch")
	}
	waitFor(t, 2*time.Second, "all readers closed", func() bool {
		opens, closes, _, _ := fs.countsAll()
		return opens == closes
	})
	if active := func() int { _, _, a, _ := fs.countsAll(); return a }(); active != 0 {
		t.Fatalf("active readers after requests = %d, want 0", active)
	}
	if errRec.count() != 0 {
		t.Fatalf("error handler called: %+v", errRec.snapshot())
	}
}

func TestActivateKeepsPreviousToken(t *testing.T) {
	fs1 := &fakeFS{size: 100}
	env := newTestEnv(t, fs1, "/secret/location/private-movie.mp4")
	errRec := &errorRecorder{}
	env.svc.SetErrorHandler(errRec.handle)
	oldTok := env.tok

	fs2 := &fakeFS{size: 50}
	newTok := env.activate(t, fs2, "/second/clip.webm")
	if newTok.ID == oldTok.ID {
		t.Fatalf("new token ID equals old token ID")
	}
	if strings.Contains(newTok.URL, "second") || strings.Contains(newTok.URL, "webm") {
		t.Fatalf("URL leaks remote path: %q", newTok.URL)
	}

	// Both the pre-existing token and the newly activated token serve their
	// own FS and file with GET, HEAD, and Range.
	check := func(t *testing.T, tok Token, fs *fakeFS, remotePath, wantType string) {
		t.Helper()
		resp, body := doRequest(t, env.client, http.MethodGet, tok.URL, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET: status = %d, want 200", resp.StatusCode)
		}
		if want := patternBytes(0, int(fs.size)); !bytes.Equal(body, want) {
			t.Fatalf("GET body mismatch: got %d bytes, want %d", len(body), fs.size)
		}
		wantHeader(t, resp.Header, "Content-Type", wantType)
		wantHeader(t, resp.Header, "Content-Length", strconv.FormatInt(fs.size, 10))
		wantHeader(t, resp.Header, "Accept-Ranges", "bytes")

		resp, body = doRequest(t, env.client, http.MethodHead, tok.URL, nil)
		if resp.StatusCode != http.StatusOK || len(body) != 0 {
			t.Fatalf("HEAD: status=%d body=%d, want 200/empty", resp.StatusCode, len(body))
		}
		wantHeader(t, resp.Header, "Content-Type", wantType)
		wantHeader(t, resp.Header, "Content-Length", strconv.FormatInt(fs.size, 10))

		resp, body = doRequest(t, env.client, http.MethodGet, tok.URL, map[string]string{"Range": "bytes=10-29"})
		if resp.StatusCode != http.StatusPartialContent {
			t.Fatalf("Range GET: status = %d, want 206", resp.StatusCode)
		}
		if want := patternBytes(10, 20); !bytes.Equal(body, want) {
			t.Fatalf("Range GET body = %v, want %v", body, want)
		}
		wantHeader(t, resp.Header, "Content-Type", wantType)
		wantHeader(t, resp.Header, "Content-Range", fmt.Sprintf("bytes 10-29/%d", fs.size))
		wantHeader(t, resp.Header, "Content-Length", "20")

		waitFor(t, 2*time.Second, "readers closed", func() bool {
			opens, closes, active := fs.counts()
			return opens == 3 && closes == 3 && active == 0
		})
		if got := openedPaths(fs); len(got) != 3 {
			t.Fatalf("Open calls = %v, want 3 opens", got)
		} else {
			for i, p := range got {
				if p != remotePath {
					t.Fatalf("Open #%d path = %q, want %q", i, p, remotePath)
				}
			}
		}
	}

	check(t, oldTok, fs1, "/secret/location/private-movie.mp4", "video/mp4")
	check(t, newTok, fs2, "/second/clip.webm", "video/webm")
	if errRec.count() != 0 {
		t.Fatalf("error handler called: %+v", errRec.snapshot())
	}
}

func TestActivateValidationPreservesTokens(t *testing.T) {
	fsA := &fakeFS{size: 100}
	env := newTestEnv(t, fsA, "/a.mp4")
	svc := env.svc
	errRec := &errorRecorder{}
	svc.SetErrorHandler(errRec.handle)

	fsB := &fakeFS{size: 80}
	tokA := env.tok
	tokB := env.activate(t, fsB, "/b.mp4")

	checkAlive := func(t *testing.T, after string) {
		t.Helper()
		resp, body := doRequest(t, env.client, http.MethodGet, tokA.URL, nil)
		if resp.StatusCode != http.StatusOK || !bytes.Equal(body, patternBytes(0, 100)) {
			t.Fatalf("token A after %s: status=%d len=%d, want 200/100 matching bytes", after, resp.StatusCode, len(body))
		}
		resp, body = doRequest(t, env.client, http.MethodGet, tokB.URL, nil)
		if resp.StatusCode != http.StatusOK || !bytes.Equal(body, patternBytes(0, 80)) {
			t.Fatalf("token B after %s: status=%d len=%d, want 200/80 matching bytes", after, resp.StatusCode, len(body))
		}
	}
	checkAlive(t, "both activations")

	invalid := []struct {
		name string
		fs   remote.FS
		path string
		size int64
	}{
		{"nil fs", nil, "/invalid-nil.mp4", 10},
		{"nil fs zero size", nil, "/invalid-nil-zero.mp4", 0},
		{"minus one", fsA, "/invalid-minus-one.mp4", -1},
		{"minus one hundred", fsA, "/invalid-minus-100.mp4", -100},
		{"minimum int64", fsA, "/invalid-min.mp4", math.MinInt64},
		{"nil fs and negative size", nil, "/invalid-both.mp4", -1},
	}
	for _, tc := range invalid {
		t.Run(tc.name, func(t *testing.T) {
			tok, err := svc.Activate(tc.fs, tc.path, tc.size)
			if err == nil {
				t.Fatalf("Activate(%s) succeeded, want error", tc.name)
			}
			if tok != (Token{}) {
				t.Fatalf("Activate(%s) returned token %+v with error %v", tc.name, tok, err)
			}
			checkAlive(t, "failed Activate("+tc.name+")")
		})
	}

	// Zero size stays valid and is added alongside, not in place of, old tokens.
	zeroFS := &fakeFS{size: 0}
	tokZero := env.activate(t, zeroFS, "/empty.mp4")
	resp, body := doRequest(t, env.client, http.MethodGet, tokZero.URL, nil)
	if resp.StatusCode != http.StatusOK || len(body) != 0 {
		t.Fatalf("zero-size token: status=%d body=%d, want 200/empty", resp.StatusCode, len(body))
	}
	waitFor(t, 2*time.Second, "zero size reader closed", func() bool { _, closes, _ := zeroFS.counts(); return closes == 1 })
	checkAlive(t, "zero-size activation")

	for _, fs := range []*fakeFS{fsA, fsB} {
		for _, p := range openedPaths(fs) {
			if strings.HasPrefix(p, "/invalid-") {
				t.Fatalf("rejected Activate opened %q", p)
			}
		}
	}
	svc.mu.RLock()
	activeCount := len(svc.active)
	_, hasA := svc.active[tokA.ID]
	_, hasB := svc.active[tokB.ID]
	_, hasZero := svc.active[tokZero.ID]
	svc.mu.RUnlock()
	if activeCount != 3 || !hasA || !hasB || !hasZero {
		t.Fatalf("active tokens = %d (hasA=%v hasB=%v hasZero=%v), want 3 with all IDs registered", activeCount, hasA, hasB, hasZero)
	}
	for name, fs := range map[string]*fakeFS{"A": fsA, "B": fsB, "zero": zeroFS} {
		waitFor(t, 2*time.Second, name+" readers closed", func() bool {
			opens, closes, active := fs.counts()
			return opens > 0 && opens == closes && active == 0
		})
	}
	if errRec.count() != 0 {
		t.Fatalf("error handler called: %+v", errRec.snapshot())
	}
}

func TestTokenFormatAndUniqueness(t *testing.T) {
	fs := &fakeFS{size: 16}
	env := newTestEnv(t, fs, "/secret/location/private-movie.mp4")
	errRec := &errorRecorder{}
	env.svc.SetErrorHandler(errRec.handle)
	tok := env.tok

	if env.svc.BaseURL() != env.ts.URL {
		t.Fatalf("BaseURL() = %q, want %q", env.svc.BaseURL(), env.ts.URL)
	}
	if len(tok.ID) != 32 {
		t.Fatalf("token ID length = %d, want 32", len(tok.ID))
	}
	decoded, err := base64.RawURLEncoding.DecodeString(tok.ID)
	if err != nil {
		t.Fatalf("token ID is not raw URL-safe base64: %v", err)
	}
	if len(decoded) < 16 {
		t.Fatalf("token entropy = %d bytes, want >= 16", len(decoded))
	}
	if strings.ContainsAny(tok.ID, "+/=") {
		t.Fatalf("token ID %q contains non-URL-safe characters", tok.ID)
	}
	for i := 0; i < len(tok.ID); i++ {
		c := tok.ID[i]
		ok := c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-' || c == '_'
		if !ok {
			t.Fatalf("token ID %q has invalid character %q", tok.ID, c)
		}
	}
	if tok.URL != env.ts.URL+"/v/"+tok.ID {
		t.Fatalf("URL = %q, want %q", tok.URL, env.ts.URL+"/v/"+tok.ID)
	}
	for _, leak := range []string{"secret", "private", "movie", "mp4", "/secret/"} {
		if strings.Contains(tok.URL, leak) {
			t.Fatalf("token URL %q leaks remote path fragment %q", tok.URL, leak)
		}
	}

	// Many sequential activations each mint a fresh ID, and every token stays
	// registered and usable rather than replacing its predecessors.
	seen := map[string]bool{tok.ID: true}
	tokens := []Token{tok}
	files := []*fakeFS{fs}
	paths := []string{"/secret/location/private-movie.mp4"}
	sizes := []int64{16}
	for i := 0; i < 40; i++ {
		size := int64(32 + i)
		nextFS := &fakeFS{size: size}
		remotePath := fmt.Sprintf("/dir/private-%d.mp4", i)
		next := env.activate(t, nextFS, remotePath)
		if len(next.ID) != 32 || seen[next.ID] {
			t.Fatalf("Activate #%d produced duplicate or malformed token ID %q", i, next.ID)
		}
		seen[next.ID] = true
		decoded, err := base64.RawURLEncoding.DecodeString(next.ID)
		if err != nil || len(decoded) < 16 {
			t.Fatalf("Activate #%d token ID %q is not >=16 bytes of raw URL-safe base64: decoded=%d err=%v", i, next.ID, len(decoded), err)
		}
		if next.URL != env.ts.URL+"/v/"+next.ID {
			t.Fatalf("Activate #%d URL = %q", i, next.URL)
		}
		if strings.Contains(next.URL, fmt.Sprintf("private-%d", i)) ||
			strings.Contains(next.URL, "/dir/") || strings.Contains(next.URL, "mp4") {
			t.Fatalf("Activate #%d URL leaks remote path: %q", i, next.URL)
		}
		tokens = append(tokens, next)
		files = append(files, nextFS)
		paths = append(paths, remotePath)
		sizes = append(sizes, size)
	}

	env.svc.mu.RLock()
	registered := len(env.svc.active)
	for _, tok := range tokens {
		if env.svc.active[tok.ID] == nil {
			env.svc.mu.RUnlock()
			t.Fatalf("token %q is not registered under its ID", tok.ID)
		}
	}
	env.svc.mu.RUnlock()
	if registered != len(tokens) {
		t.Fatalf("registered tokens = %d, want %d", registered, len(tokens))
	}

	// Every token still resolves to its own file, path, and size.
	for i, tok := range tokens {
		resp, body := doRequest(t, env.client, http.MethodHead, tok.URL, nil)
		if resp.StatusCode != http.StatusOK || len(body) != 0 {
			t.Fatalf("token #%d HEAD: status=%d body=%d, want 200/empty", i, resp.StatusCode, len(body))
		}
		wantHeader(t, resp.Header, "Content-Length", strconv.FormatInt(sizes[i], 10))
		wantHeader(t, resp.Header, "Content-Type", "video/mp4")
		waitFor(t, 2*time.Second, "HEAD reader closed", func() bool {
			_, closes, active := files[i].counts()
			return closes == 1 && active == 0
		})
		if got := openedPaths(files[i]); len(got) != 1 || got[0] != paths[i] {
			t.Fatalf("token #%d opened paths = %v, want [%s]", i, got, paths[i])
		}
	}

	// Range reads on the oldest and newest tokens prove both ends of the
	// activation history remain live and serve their own byte patterns.
	for _, idx := range []int{0, len(tokens) - 1} {
		resp, body := doRequest(t, env.client, http.MethodGet, tokens[idx].URL, map[string]string{"Range": "bytes=1-4"})
		if resp.StatusCode != http.StatusPartialContent {
			t.Fatalf("token #%d Range status = %d, want 206", idx, resp.StatusCode)
		}
		if want := patternBytes(1, 4); !bytes.Equal(body, want) {
			t.Fatalf("token #%d Range body = %v, want %v", idx, body, want)
		}
		wantHeader(t, resp.Header, "Content-Range", fmt.Sprintf("bytes 1-4/%d", sizes[idx]))
	}
	if len(seen) != len(tokens) {
		t.Fatalf("unique IDs = %d, tokens = %d", len(seen), len(tokens))
	}
	for _, f := range files {
		waitFor(t, 2*time.Second, "all token readers closed", func() bool {
			opens, closes, active := f.counts()
			return opens > 0 && opens == closes && active == 0
		})
	}
	if errRec.count() != 0 {
		t.Fatalf("error handler called: %+v", errRec.snapshot())
	}
}

func TestConcurrentActivateKeepsAllTokens(t *testing.T) {
	const n = 16
	initialFS := &fakeFS{size: 64}
	env := newTestEnv(t, initialFS, "/initial.mp4")
	errRec := &errorRecorder{}
	env.svc.SetErrorHandler(errRec.handle)

	type activation struct {
		tok  Token
		fs   *fakeFS
		path string
		size int64
	}
	results := make([]activation, n)
	errs := make([]error, n)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		size := int64(100 + i)
		fs := &fakeFS{size: size}
		results[i].fs = fs
		results[i].path = fmt.Sprintf("/dir/f%d.mp4", i)
		results[i].size = size
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			results[i].tok, errs[i] = env.svc.Activate(results[i].fs, results[i].path, results[i].size)
		}(i)
	}
	close(start)
	wg.Wait()

	seen := map[string]bool{env.tok.ID: true}
	for i := range results {
		tok := results[i].tok
		if errs[i] != nil {
			t.Fatalf("Activate #%d: %v", i, errs[i])
		}
		if len(tok.ID) != 32 || strings.ContainsAny(tok.ID, "+/=") {
			t.Fatalf("Activate #%d malformed token ID %q", i, tok.ID)
		}
		if seen[tok.ID] {
			t.Fatalf("duplicate token ID %q from concurrent Activate", tok.ID)
		}
		seen[tok.ID] = true
		if tok.URL != env.ts.URL+"/v/"+tok.ID {
			t.Fatalf("Activate #%d URL = %q, want %q", i, tok.URL, env.ts.URL+"/v/"+tok.ID)
		}
	}
	if len(seen) != n+1 {
		t.Fatalf("unique token IDs = %d, want %d", len(seen), n+1)
	}

	env.svc.mu.RLock()
	registered := len(env.svc.active)
	_, hasInitial := env.svc.active[env.tok.ID]
	for i := range results {
		if env.svc.active[results[i].tok.ID] == nil {
			env.svc.mu.RUnlock()
			t.Fatalf("concurrent token #%d is not registered under its ID", i)
		}
	}
	env.svc.mu.RUnlock()
	if !hasInitial || registered != n+1 {
		t.Fatalf("registered tokens = %d (initial=%v), want %d including initial", registered, hasInitial, n+1)
	}

	check := func(t *testing.T, tok Token, fs *fakeFS, path string, size int64) {
		t.Helper()
		resp, body := doRequest(t, env.client, http.MethodGet, tok.URL, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("GET %s: status = %d, want 200", path, resp.StatusCode)
		}
		if want := patternBytes(0, int(size)); !bytes.Equal(body, want) {
			t.Fatalf("GET %s: body mismatch (got %d bytes, want %d)", path, len(body), size)
		}
		wantHeader(t, resp.Header, "Content-Length", strconv.FormatInt(size, 10))
		wantHeader(t, resp.Header, "Content-Type", "video/mp4")
		waitFor(t, 2*time.Second, "reader closed", func() bool {
			opens, closes, active := fs.counts()
			return opens == 1 && closes == 1 && active == 0
		})
		if got := openedPaths(fs); len(got) != 1 || got[0] != path {
			t.Fatalf("GET %s: opened paths = %v, want [%s]", path, got, path)
		}
	}
	check(t, env.tok, initialFS, "/initial.mp4", initialFS.size)
	for i := range results {
		res := results[i]
		check(t, res.tok, res.fs, res.path, res.size)
	}
	if errRec.count() != 0 {
		t.Fatalf("error handler called: %+v", errRec.snapshot())
	}
}

func TestPerRequestLifecycle(t *testing.T) {
	fs := &fakeFS{size: 500}
	env := newTestEnv(t, fs, "/videos/clip.mp4")
	errRec := &errorRecorder{}
	env.svc.SetErrorHandler(errRec.handle)

	// 1. Full GET.
	resp, body := doRequest(t, env.client, http.MethodGet, env.tok.URL, nil)
	if resp.StatusCode != http.StatusOK || !bytes.Equal(body, patternBytes(0, 500)) {
		t.Fatalf("full GET failed: status=%d len=%d", resp.StatusCode, len(body))
	}
	waitFor(t, 2*time.Second, "request 1 close", func() bool { _, c, _ := fs.counts(); return c == 1 })

	// 2. Range GET opens a new reader at the requested offset.
	resp, body = doRequest(t, env.client, http.MethodGet, env.tok.URL, map[string]string{"Range": "bytes=100-199"})
	if resp.StatusCode != http.StatusPartialContent || !bytes.Equal(body, patternBytes(100, 100)) {
		t.Fatalf("range GET failed: status=%d len=%d", resp.StatusCode, len(body))
	}
	waitFor(t, 2*time.Second, "request 2 close", func() bool { _, c, _ := fs.counts(); return c == 2 })

	// 3. HEAD still opens and closes its own reader, without reading.
	resp, body = doRequest(t, env.client, http.MethodHead, env.tok.URL, nil)
	if resp.StatusCode != http.StatusOK || len(body) != 0 {
		t.Fatalf("HEAD failed: status=%d body=%d", resp.StatusCode, len(body))
	}
	waitFor(t, 2*time.Second, "request 3 close", func() bool { _, c, _ := fs.counts(); return c == 3 })

	// 4. Invalid Range opens and closes its own handle but performs no reads.
	resp, _ = doRequest(t, env.client, http.MethodGet, env.tok.URL, map[string]string{"Range": "bytes=500-"})
	if resp.StatusCode != http.StatusRequestedRangeNotSatisfiable {
		t.Fatalf("invalid range status = %d, want 416", resp.StatusCode)
	}
	waitFor(t, 2*time.Second, "request 4 close", func() bool { _, c, _ := fs.counts(); return c == 4 })
	// 5. Unknown token does not open.
	resp, _ = doRequest(t, env.client, http.MethodGet, env.ts.URL+"/v/nope", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown token status = %d, want 404", resp.StatusCode)
	}
	// 6. Another valid GET opens a fifth, distinct reader.
	resp, _ = doRequest(t, env.client, http.MethodGet, env.tok.URL, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("second full GET status = %d", resp.StatusCode)
	}
	waitFor(t, 2*time.Second, "request 5 close", func() bool { _, c, _ := fs.counts(); return c == 5 })

	opens, closes, active, _ := fs.countsAll()
	if opens != 5 || closes != 5 || active != 0 {
		t.Fatalf("opens=%d closes=%d active=%d, want 5/5/0", opens, closes, active)
	}
	snaps := fs.readerSnaps()
	if len(snaps) != 5 {
		t.Fatalf("readers created = %d, want 5", len(snaps))
	}
	ids := map[int]bool{}
	for i, s := range snaps {
		if ids[s.ID] {
			t.Fatalf("reader ID %d reused", s.ID)
		}
		ids[s.ID] = true
		if i != 2 && i != 3 && s.ReadCalls == 0 {
			t.Fatalf("reader #%d never read data", i)
		}
	}
	wantStarts := []int64{0, 100, 0, 0, 0}
	wantTotals := []int64{500, 100, 0, 0, 500}
	for i, s := range snaps {
		if i == 2 || i == 3 {
			// HEAD and invalid-Range readers: opened and closed, never read.
			if s.ReadCalls != 0 || s.TotalRead != 0 || len(s.Offsets) != 0 {
				t.Fatalf("reader #%d = %+v, want no reads", i, s)
			}
			continue
		}
		if s.Offsets[0] != wantStarts[i] || s.TotalRead != wantTotals[i] {
			t.Fatalf("reader #%d = offsets[0]=%d total=%d, want %d/%d", i, s.Offsets[0], s.TotalRead, wantStarts[i], wantTotals[i])
		}
	}
	if errRec.count() != 0 {
		t.Fatalf("error handler called: %+v", errRec.snapshot())
	}
}

func TestHandlerClosesBeforeReturning(t *testing.T) {
	const size = 300
	fs := &fakeFS{size: size}
	svc, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	t.Cleanup(func() { _ = svc.Close() })
	tok, err := svc.Activate(fs, "/videos/clip.mp4", size)
	if err != nil {
		t.Fatalf("Activate: %v", err)
	}
	handler := svc.Handler()

	// GET: handler returns only after the reader has been closed.
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, tok.URL, nil))
	if rec.Code != http.StatusOK || !bytes.Equal(rec.Body.Bytes(), patternBytes(0, size)) {
		t.Fatalf("direct GET: code=%d body=%d bytes", rec.Code, rec.Body.Len())
	}
	if opens, closes, active := fs.counts(); opens != 1 || closes != 1 || active != 0 {
		t.Fatalf("after direct GET returned: opens=%d closes=%d active=%d, want 1/1/0", opens, closes, active)
	}

	// HEAD: opens and closes without reading.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodHead, tok.URL, nil))
	if rec.Code != http.StatusOK || rec.Body.Len() != 0 {
		t.Fatalf("direct HEAD: code=%d body=%d bytes", rec.Code, rec.Body.Len())
	}
	if opens, closes, active := fs.counts(); opens != 2 || closes != 2 || active != 0 {
		t.Fatalf("after direct HEAD returned: opens=%d closes=%d active=%d, want 2/2/0", opens, closes, active)
	}
	if snaps := fs.readerSnaps(); snaps[1].ReadCalls != 0 {
		t.Fatalf("HEAD reader read %d times", snaps[1].ReadCalls)
	}

	// Range GET on the direct handler.
	req := httptest.NewRequest(http.MethodGet, tok.URL, nil)
	req.Header.Set("Range", "bytes=10-19")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusPartialContent || !bytes.Equal(rec.Body.Bytes(), patternBytes(10, 10)) {
		t.Fatalf("direct Range GET: code=%d body=%q", rec.Code, rec.Body.Bytes())
	}
	wantHeader(t, rec.Header(), "Content-Range", "bytes 10-19/300")
	if opens, closes, active := fs.counts(); opens != 3 || closes != 3 || active != 0 {
		t.Fatalf("after direct Range GET: opens=%d closes=%d active=%d, want 3/3/0", opens, closes, active)
	}
	if snaps := fs.readerSnaps(); snaps[2].Offsets[0] != 10 || snaps[2].TotalRead != 10 {
		t.Fatalf("Range GET reader = %+v", snaps[2])
	}

	// Invalid Range: 416; ServeContent is invoked with an open reader, so the
	// per-request handle is opened and closed without reading remote data.
	req = httptest.NewRequest(http.MethodGet, tok.URL, nil)
	req.Header.Set("Range", "bytes=999-")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusRequestedRangeNotSatisfiable {
		t.Fatalf("direct invalid Range: code=%d, want 416", rec.Code)
	}
	if opens, closes, active := fs.counts(); opens != 4 || closes != 4 || active != 0 {
		t.Fatalf("after direct invalid Range: opens=%d closes=%d active=%d, want 4/4/0", opens, closes, active)
	}
	if s := fs.readerSnaps()[3]; s.ReadCalls != 0 || s.TotalRead != 0 {
		t.Fatalf("invalid Range reader = %+v, want no reads", s)
	}

	// Non-GET/HEAD method on the valid URL.
	req = httptest.NewRequest("post", tok.URL, nil)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusMethodNotAllowed {
		t.Fatalf("direct lowercase post: code=%d, want 405", rec.Code)
	}
	wantHeader(t, rec.Header(), "Allow", "GET, HEAD")
}

func TestHEADHeadersMatchGET(t *testing.T) {
	type scenario struct {
		name    string
		size    int64
		path    string
		header  map[string]string
		rawURL  func(env *testEnv) string
		openErr bool
	}
	scenarios := []scenario{
		{name: "200 full", size: 100, path: "/videos/clip.mp4"},
		{name: "206 range", size: 100, path: "/videos/clip.mp4", header: map[string]string{"Range": "bytes=10-19"}},
		{name: "206 suffix", size: 100, path: "/videos/clip.mp4", header: map[string]string{"Range": "bytes=-10"}},
		{name: "416 invalid range", size: 100, path: "/videos/clip.mp4", header: map[string]string{"Range": "bytes=50-40"}},
		{name: "200 empty file", size: 0, path: "/empty.mp4"},
		{name: "416 empty file range", size: 0, path: "/empty.mp4", header: map[string]string{"Range": "bytes=0-"}},
		{name: "404 unknown token", size: 100, path: "/videos/clip.mp4", rawURL: func(env *testEnv) string { return env.ts.URL + "/v/does-not-exist" }},
		{name: "502 open error", size: 100, path: "/videos/clip.mp4", openErr: true},
	}
	keys := []string{"Content-Type", "Content-Length", "Cache-Control", "Accept-Ranges", "Content-Range", "Allow"}
	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			fs := &fakeFS{size: sc.size}
			if sc.openErr {
				fs.openHook = func(ctx context.Context, call int, p string) error {
					return errors.New("open failed for header comparison")
				}
			}
			env := newTestEnv(t, fs, sc.path)
			env.svc.SetErrorHandler(func(string, error) {})
			url := env.tok.URL
			if sc.rawURL != nil {
				url = sc.rawURL(env)
			}

			makeReq := func(method string) *http.Request {
				req := httptest.NewRequest(method, url, nil)
				for k, v := range sc.header {
					req.Header.Set(k, v)
				}
				return req
			}
			getRec := httptest.NewRecorder()
			env.svc.Handler().ServeHTTP(getRec, makeReq(http.MethodGet))
			headRec := httptest.NewRecorder()
			env.svc.Handler().ServeHTTP(headRec, makeReq(http.MethodHead))

			if getRec.Code != headRec.Code {
				t.Fatalf("status GET=%d HEAD=%d", getRec.Code, headRec.Code)
			}
			for _, k := range keys {
				g, h := getRec.Header().Values(k), headRec.Header().Values(k)
				if strings.Join(g, "|") != strings.Join(h, "|") {
					t.Errorf("header %s differs: GET=%q HEAD=%q", k, g, h)
				}
			}
			if headRec.Body.Len() != 0 {
				t.Errorf("HEAD wrote a %d-byte body", headRec.Body.Len())
			}
			if getRec.Code == http.StatusOK && !sc.openErr && len(sc.header) == 0 {
				if !bytes.Equal(getRec.Body.Bytes(), patternBytes(0, int(sc.size))) {
					t.Errorf("GET success body mismatch")
				}
			}
			if sc.openErr {
				if getRec.Code != http.StatusBadGateway {
					t.Errorf("open error GET status = %d, want 502", getRec.Code)
				}
				if headRec.Body.Len() != 0 {
					t.Errorf("HEAD open error wrote a body")
				}
			}
			// Every direct handler call has already closed its reader (if any).
			opens, closes, active := fs.counts()
			if active != 0 {
				t.Errorf("after direct GET+HEAD: opens=%d closes=%d active=%d", opens, closes, active)
			}
			if sc.openErr {
				if opens != 2 || closes != 0 {
					t.Errorf("open error calls: opens=%d closes=%d, want 2/0", opens, closes)
				}
			} else if opens != closes {
				t.Errorf("after direct GET+HEAD: opens=%d closes=%d, want equal", opens, closes)
			}
		})
	}
}

func TestMethodNotAllowed(t *testing.T) {
	fs := &fakeFS{size: 100}
	env := newTestEnv(t, fs, "/videos/clip.mp4")
	errRec := &errorRecorder{}
	env.svc.SetErrorHandler(errRec.handle)

	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodPatch, http.MethodOptions} {
		t.Run(method, func(t *testing.T) {
			resp, body := doRequest(t, env.client, method, env.tok.URL, nil)
			if resp.StatusCode != http.StatusMethodNotAllowed {
				t.Fatalf("status = %d, want 405", resp.StatusCode)
			}
			wantHeader(t, resp.Header, "Allow", "GET, HEAD")
			wantHeader(t, resp.Header, "Content-Length", strconv.Itoa(len(body)))
			wantHeader(t, resp.Header, "Cache-Control", "no-store")
			if string(body) != "method not allowed\n" {
				t.Fatalf("body = %q", body)
			}
		})
	}

	// Method check precedes route lookup: an unknown path with POST is 405.
	resp, _ := doRequest(t, env.client, http.MethodPost, env.ts.URL+"/", nil)
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST / status = %d, want 405", resp.StatusCode)
	}
	wantHeader(t, resp.Header, "Allow", "GET, HEAD")

	if opens, closes, _ := fs.counts(); opens != 0 || closes != 0 {
		t.Fatalf("405 opened the remote file: opens=%d closes=%d", opens, closes)
	}
	if errRec.count() != 0 {
		t.Fatalf("error handler called on 405: %+v", errRec.snapshot())
	}
}

func TestOpenFailureNotifiesAndReturns502(t *testing.T) {
	errOpen := errors.New("sftp open boom")
	var fail atomic.Bool
	fail.Store(true)
	fs := &fakeFS{size: 100}
	fs.openHook = func(ctx context.Context, call int, p string) error {
		if fail.Load() {
			return errOpen
		}
		return nil
	}
	env := newTestEnv(t, fs, "/videos/clip.mp4")
	rec := &errorRecorder{}
	env.svc.SetErrorHandler(rec.handle)

	// GET: 502 and one notification with the token ID and wrapped cause.
	resp, body := doRequest(t, env.client, http.MethodGet, env.tok.URL, nil)
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("GET status = %d, want 502", resp.StatusCode)
	}
	if string(body) != "bad gateway\n" {
		t.Fatalf("GET body = %q", body)
	}
	wantHeader(t, resp.Header, "Content-Length", "12")
	wantHeader(t, resp.Header, "Cache-Control", "no-store")
	wantNoHeader(t, resp.Header, "Accept-Ranges")
	calls := rec.snapshot()
	if len(calls) != 1 {
		t.Fatalf("error handler calls = %d, want 1", len(calls))
	}
	checkNotified := func(c errorCall, wantErr error) {
		t.Helper()
		if c.tokenID != env.tok.ID {
			t.Errorf("notified token ID = %q, want %q", c.tokenID, env.tok.ID)
		}
		if !errors.Is(c.err, wantErr) {
			t.Errorf("notified error = %v, want wrapping %v", c.err, wantErr)
		}
		if c.err == nil || strings.Contains(c.err.Error(), env.tok.ID) || strings.Contains(c.err.Error(), env.tok.URL) {
			t.Errorf("notified error leaks token: %v", c.err)
		}
	}
	checkNotified(calls[0], errOpen)

	// HEAD: same 502 and headers, empty body, also notified.
	resp, body = doRequest(t, env.client, http.MethodHead, env.tok.URL, nil)
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("HEAD status = %d, want 502", resp.StatusCode)
	}
	if len(body) != 0 {
		t.Fatalf("HEAD 502 body length = %d, want 0", len(body))
	}
	wantHeader(t, resp.Header, "Content-Length", "12")
	wantHeader(t, resp.Header, "Cache-Control", "no-store")
	calls = rec.snapshot()
	if len(calls) != 2 {
		t.Fatalf("error handler calls after HEAD = %d, want 2", len(calls))
	}
	checkNotified(calls[1], errOpen)
	if opens, closes, active := fs.counts(); opens != 2 || closes != 0 || active != 0 {
		t.Fatalf("after failed opens: opens=%d closes=%d active=%d, want 2/0/0", opens, closes, active)
	}

	// Recovery: once Open succeeds the token works and no notification fires.
	fail.Store(false)
	resp, body = doRequest(t, env.client, http.MethodGet, env.tok.URL, nil)
	if resp.StatusCode != http.StatusOK || !bytes.Equal(body, patternBytes(0, 100)) {
		t.Fatalf("recovered GET: status=%d len=%d", resp.StatusCode, len(body))
	}
	waitFor(t, 2*time.Second, "recovered reader closed", func() bool { opens, closes, _ := fs.counts(); return opens == 3 && closes == 1 })
	if rec.count() != 2 {
		t.Fatalf("error handler called on successful request: %+v", rec.snapshot())
	}

	// Revoked token never reaches Open and never notifies.
	env.svc.Revoke(env.tok.ID)
	resp, _ = doRequest(t, env.client, http.MethodGet, env.tok.URL, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("revoked token status = %d, want 404", resp.StatusCode)
	}
	if opens, _, _ := fs.counts(); opens != 3 {
		t.Fatalf("revoked token opened the file: opens=%d", opens)
	}
	if rec.count() != 2 {
		t.Fatalf("error handler called for revoked token: %+v", rec.snapshot())
	}
}

func TestErrorHandlerPreservesRemoteErrorKind(t *testing.T) {
	cause := errors.New("ssh: connection lost")
	fs := &fakeFS{size: 300000}
	fs.openHook = func(ctx context.Context, call int, p string) error {
		return remote.Wrap(remote.KindDisconnected, "Open", cause)
	}
	env := newTestEnv(t, fs, "/videos/clip.mp4")
	rec := &errorRecorder{}
	env.svc.SetErrorHandler(rec.handle)

	checkDisconnect := func(call errorCall) {
		t.Helper()
		if call.tokenID != env.tok.ID {
			t.Errorf("notified token ID = %q, want %q", call.tokenID, env.tok.ID)
		}
		if !remote.IsDisconnect(call.err) {
			t.Errorf("notified error %v does not classify as disconnected", call.err)
		}
		if got := remote.KindOf(call.err); got != remote.KindDisconnected {
			t.Errorf("remote.KindOf(notified error) = %q, want %q", got, remote.KindDisconnected)
		}
		if remote.IsCanceled(call.err) {
			t.Errorf("notified error %v misclassified as canceled", call.err)
		}
		if !errors.Is(call.err, cause) {
			t.Errorf("notified error %v does not unwrap to cause %v", call.err, cause)
		}
	}

	// Open failure.
	resp, _ := doRequest(t, env.client, http.MethodGet, env.tok.URL, nil)
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("open failure status = %d, want 502", resp.StatusCode)
	}
	calls := rec.snapshot()
	if len(calls) != 1 {
		t.Fatalf("error handler calls = %d, want 1", len(calls))
	}
	checkDisconnect(calls[0])

	// Read failure: the same wrapping preserves the remote classification and
	// keeps the app's IsDisconnect(err) check working through %w.
	fs.openHook = nil
	fs.readHook = func(r *fakeReader, p []byte, off int64) (int, error) {
		if r.callCount() == 1 {
			return fillPattern(fs.size, off, p)
		}
		return 0, remote.Wrap(remote.KindDisconnected, "ReadAt", cause)
	}
	req, err := http.NewRequest(http.MethodGet, env.tok.URL, nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	resp, err = env.client.Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	_, readErr := io.ReadAll(resp.Body)
	resp.Body.Close()
	if readErr == nil {
		t.Fatal("read failure response completed cleanly")
	}
	waitFor(t, 2*time.Second, "read failure notification", func() bool { return rec.count() == 2 })
	calls = rec.snapshot()
	checkDisconnect(calls[1])
}

func TestReadFailureNotifiesAbortsAndCloses(t *testing.T) {
	t.Run("mid-stream read error", func(t *testing.T) {
		errRead := errors.New("sftp read boom")
		const size = 300000
		fs := &fakeFS{size: size}
		fs.readHook = func(r *fakeReader, p []byte, off int64) (int, error) {
			if r.callCount() == 1 {
				// First 64 KiB chunk succeeds and flushes headers + body.
				return fillPattern(fs.size, off, p)
			}
			n := copy(p, patternBytes(off, 1000))
			return n, errRead
		}
		env := newTestEnv(t, fs, "/videos/clip.mp4")
		rec := &errorRecorder{}
		env.svc.SetErrorHandler(rec.handle)

		req, err := http.NewRequest(http.MethodGet, env.tok.URL, nil)
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		resp, err := env.client.Do(req)
		if err != nil {
			t.Fatalf("Do: %v (headers should have been received)", err)
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			t.Fatalf("status = %d, want 200 (headers were already written before the read failed)", resp.StatusCode)
		}
		wantHeader(t, resp.Header, "Content-Length", strconv.Itoa(size))
		wantHeader(t, resp.Header, "Accept-Ranges", "bytes")
		got, readErr := io.ReadAll(resp.Body)
		resp.Body.Close()
		if readErr == nil {
			t.Fatalf("aborted response read cleanly (%d bytes); want a read error", len(got))
		}
		if len(got) == size {
			t.Fatalf("received full advertised length despite read failure")
		}
		if len(got) == 0 {
			t.Fatal("received no bytes before the read failure")
		}
		if !bytes.Equal(got, patternBytes(0, len(got))) {
			t.Fatalf("received prefix does not match file content")
		}

		waitFor(t, 2*time.Second, "notification and close", func() bool { return rec.count() == 1 })
		waitFor(t, 2*time.Second, "reader close", func() bool { _, closes, _ := fs.counts(); return closes == 1 })
		opens, closes, active := fs.counts()
		if opens != 1 || closes != 1 || active != 0 {
			t.Fatalf("opens=%d closes=%d active=%d, want 1/1/0", opens, closes, active)
		}
		call := rec.snapshot()[0]
		if call.tokenID != env.tok.ID {
			t.Errorf("notified token ID = %q, want %q", call.tokenID, env.tok.ID)
		}
		if !errors.Is(call.err, errRead) {
			t.Errorf("notified error = %v, want wrapping %v", call.err, errRead)
		}
		if strings.Contains(call.err.Error(), env.tok.ID) || strings.Contains(call.err.Error(), env.tok.URL) {
			t.Errorf("notified error leaks token: %v", call.err)
		}
		time.Sleep(20 * time.Millisecond)
		if rec.count() != 1 {
			t.Fatalf("error handler called %d times, want 1", rec.count())
		}
	})

	t.Run("early EOF is unexpected, notified and aborted", func(t *testing.T) {
		const size = 300000
		fs := &fakeFS{size: size}
		fs.readHook = func(r *fakeReader, p []byte, off int64) (int, error) {
			if r.callCount() == 1 {
				return fillPattern(fs.size, off, p)
			}
			return 0, io.EOF
		}
		env := newTestEnv(t, fs, "/videos/clip.mp4")
		rec := &errorRecorder{}
		env.svc.SetErrorHandler(rec.handle)

		req, err := http.NewRequest(http.MethodGet, env.tok.URL, nil)
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		resp, err := env.client.Do(req)
		if err != nil {
			t.Fatalf("Do: %v", err)
		}
		if resp.StatusCode != http.StatusOK {
			resp.Body.Close()
			t.Fatalf("status = %d, want 200", resp.StatusCode)
		}
		got, readErr := io.ReadAll(resp.Body)
		resp.Body.Close()
		if readErr == nil {
			t.Fatalf("truncated response read cleanly (%d bytes); want error", len(got))
		}
		if len(got) >= size {
			t.Fatalf("received %d bytes, want truncated", len(got))
		}

		waitFor(t, 2*time.Second, "notification and close", func() bool { return rec.count() == 1 })
		waitFor(t, 2*time.Second, "reader close", func() bool { _, closes, _ := fs.counts(); return closes == 1 })
		call := rec.snapshot()[0]
		if call.tokenID != env.tok.ID {
			t.Errorf("notified token ID = %q, want %q", call.tokenID, env.tok.ID)
		}
		if !errors.Is(call.err, io.ErrUnexpectedEOF) {
			t.Errorf("notified error = %v, want wrapping io.ErrUnexpectedEOF", call.err)
		}
		if opens, closes, active := fs.counts(); opens != 1 || closes != 1 || active != 0 {
			t.Fatalf("opens=%d closes=%d active=%d, want 1/1/0", opens, closes, active)
		}
	})
}

func TestClientCancelWhileReadingBlockedClosesHandle(t *testing.T) {
	const size = 1 << 20
	fs := &fakeFS{size: size}
	entered := make(chan struct{}, 1)
	fs.readHook = func(r *fakeReader, p []byte, off int64) (int, error) {
		select {
		case entered <- struct{}{}:
		default:
		}
		// Deliberately ignore r.ctx: only Close can unblock this ReadAt.
		<-r.closed
		return 0, net.ErrClosed
	}
	env := newTestEnv(t, fs, "/videos/slow.mp4")
	rec := &errorRecorder{}
	env.svc.SetErrorHandler(rec.handle)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, env.tok.URL, nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	type outcome struct {
		status int
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		resp, err := env.client.Do(req)
		if err != nil {
			done <- outcome{err: err}
			return
		}
		_, readErr := io.ReadAll(resp.Body)
		resp.Body.Close()
		done <- outcome{status: resp.StatusCode, err: readErr}
	}()

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("ReadAt was never entered")
	}
	if opens, closes, active := fs.counts(); opens != 1 || closes != 0 || active != 1 {
		t.Fatalf("while blocked: opens=%d closes=%d active=%d, want 1/0/1", opens, closes, active)
	}

	// Canceling the client request must close the blocked remote reader.
	cancel()
	select {
	case out := <-done:
		if out.err == nil {
			t.Fatalf("canceled request completed cleanly (status %d)", out.status)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("canceled request did not finish; remote reader was not released")
	}
	waitFor(t, 2*time.Second, "reader close after client cancel", func() bool {
		_, closes, active := fs.counts()
		return closes == 1 && active == 0
	})
	if opens, _, _ := fs.counts(); opens != 1 {
		t.Fatalf("opens=%d, want 1", opens)
	}
	if rec.count() != 0 {
		t.Fatalf("error handler called on client cancellation: %+v", rec.snapshot())
	}
}

func TestClientCancelDuringOpenReturnsQuietly(t *testing.T) {
	fs := &fakeFS{size: 100}
	env := newTestEnv(t, fs, "/videos/clip.mp4")
	rec := &errorRecorder{}
	env.svc.SetErrorHandler(rec.handle)

	entered := make(chan struct{}, 1)
	fs.openHook = func(ctx context.Context, call int, p string) error {
		if call != 1 {
			return nil
		}
		select {
		case entered <- struct{}{}:
		default:
		}
		<-ctx.Done()
		return ctx.Err()
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	req := httptest.NewRequest(http.MethodGet, env.tok.URL, nil).WithContext(ctx)
	recorder := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		env.svc.Handler().ServeHTTP(recorder, req)
		close(done)
	}()

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("Open was never entered")
	}
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("handler did not return after the request context was canceled")
	}
	if recorder.Body.Len() != 0 || len(recorder.Header()) != 0 {
		t.Fatalf("canceled Open wrote a response: body=%d headers=%v", recorder.Body.Len(), recorder.Header())
	}
	opens, closes, active := fs.counts()
	if opens != 1 || closes != 0 || active != 0 {
		t.Fatalf("opens=%d closes=%d active=%d, want 1/0/0", opens, closes, active)
	}
	if rec.count() != 0 {
		t.Fatalf("error handler called on client cancellation during Open: %+v", rec.snapshot())
	}

	// The token itself remains usable for the next request.
	resp, body := doRequest(t, env.client, http.MethodGet, env.tok.URL, nil)
	if resp.StatusCode != http.StatusOK || !bytes.Equal(body, patternBytes(0, 100)) {
		t.Fatalf("token after canceled Open: status=%d len=%d", resp.StatusCode, len(body))
	}
	waitFor(t, 2*time.Second, "subsequent reader closed", func() bool { _, closes, _ := fs.counts(); return closes == 1 })
	if rec.count() != 0 {
		t.Fatalf("error handler called on successful request: %+v", rec.snapshot())
	}
}

func TestRevokeCancelsInFlightRequest(t *testing.T) {
	const size = 1 << 20
	fs := &fakeFS{size: size}
	entered := make(chan struct{}, 1)
	fs.readHook = func(r *fakeReader, p []byte, off int64) (int, error) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-r.closed
		return 0, net.ErrClosed
	}
	env := newTestEnv(t, fs, "/videos/slow.mp4")
	rec := &errorRecorder{}
	env.svc.SetErrorHandler(rec.handle)

	req, err := http.NewRequest(http.MethodGet, env.tok.URL, nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		resp, err := env.client.Do(req)
		if err != nil {
			done <- err
			return
		}
		_, readErr := io.ReadAll(resp.Body)
		resp.Body.Close()
		if readErr == nil {
			readErr = errors.New("in-flight stream completed cleanly")
		}
		done <- readErr
	}()

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("ReadAt was never entered")
	}
	env.svc.Revoke(env.tok.ID)
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("in-flight request unexpectedly succeeded after Revoke")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("in-flight request did not finish after Revoke; handle was not released")
	}
	waitFor(t, 2*time.Second, "reader close after Revoke", func() bool {
		_, closes, active := fs.counts()
		return closes == 1 && active == 0
	})
	if opens, _, _ := fs.counts(); opens != 1 {
		t.Fatalf("opens=%d, want 1", opens)
	}
	if rec.count() != 0 {
		t.Fatalf("error handler called on revoked token: %+v", rec.snapshot())
	}

	// The token stays dead for new requests and opens nothing.
	resp, _ := doRequest(t, env.client, http.MethodGet, env.tok.URL, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("revoked token new request: status = %d, want 404", resp.StatusCode)
	}
	if opens, _, _ := fs.counts(); opens != 1 {
		t.Fatalf("revoked token opened the file again: opens=%d", opens)
	}
}

func TestRevokeDuringOpenReturns404NoNotify(t *testing.T) {
	fs := &fakeFS{size: 100}
	env := newTestEnv(t, fs, "/videos/clip.mp4")
	rec := &errorRecorder{}
	env.svc.SetErrorHandler(rec.handle)

	entered := make(chan struct{}, 1)
	fs.openHook = func(ctx context.Context, call int, p string) error {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-ctx.Done()
		return ctx.Err()
	}

	handler := env.svc.Handler()
	recorder := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, env.tok.URL, nil)
	done := make(chan struct{})
	go func() {
		handler.ServeHTTP(recorder, req)
		close(done)
	}()

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("Open was never entered")
	}
	env.svc.Revoke(env.tok.ID)
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("handler did not return after Revoke canceled Open")
	}
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("revoked during Open: code = %d, want 404", recorder.Code)
	}
	opens, closes, active := fs.counts()
	if opens != 1 || closes != 0 || active != 0 {
		t.Fatalf("opens=%d closes=%d active=%d, want 1/0/0", opens, closes, active)
	}
	if rec.count() != 0 {
		t.Fatalf("error handler called for revoked Open: %+v", rec.snapshot())
	}
}

func TestRevokeAfterOpenIgnoresReturnedReader(t *testing.T) {
	fs := &fakeFS{size: 100, openReturnsDespiteCancel: true}
	env := newTestEnv(t, fs, "/videos/clip.mp4")
	rec := &errorRecorder{}
	env.svc.SetErrorHandler(rec.handle)

	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()
	fs.openHook = func(ctx context.Context, call int, p string) error {
		if call == 1 {
			select {
			case entered <- struct{}{}:
			default:
			}
			<-release
		}
		return nil
	}

	handler := env.svc.Handler()
	recorder := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, env.tok.URL, nil)
	done := make(chan struct{})
	go func() {
		handler.ServeHTTP(recorder, req)
		close(done)
	}()

	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("Open was never entered")
	}
	// Activating another stream does not disturb the blocked request. Revoking
	// only the original token is what invalidates it while Open still returns.
	newFS := &fakeFS{size: 50}
	newTok := env.activate(t, newFS, "/videos/new.webm")
	env.svc.Revoke(env.tok.ID)
	unblock()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("handler did not return after Revoke")
	}
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("revocation during Open: code = %d, want 404", recorder.Code)
	}
	if got := recorder.Body.String(); got != "not found\n" {
		t.Fatalf("revocation during Open body = %q, want %q", got, "not found\n")
	}
	opens, closes, active := fs.counts()
	if opens != 1 || closes != 1 || active != 0 {
		t.Fatalf("opens=%d closes=%d active=%d, want 1/1/0", opens, closes, active)
	}
	if snaps := fs.readerSnaps(); snaps[0].ReadCalls != 0 || snaps[0].TotalRead != 0 {
		t.Fatalf("reader returned after revocation was read: %+v", snaps[0])
	}
	if rec.count() != 0 {
		t.Fatalf("error handler called for revocation: %+v", rec.snapshot())
	}

	// The token activated during the old request's Open is still live.
	resp, body := doRequest(t, env.client, http.MethodGet, newTok.URL, nil)
	if resp.StatusCode != http.StatusOK || !bytes.Equal(body, patternBytes(0, 50)) {
		t.Fatalf("new token after old-token revocation: status=%d len=%d", resp.StatusCode, len(body))
	}
	wantHeader(t, resp.Header, "Content-Type", "video/webm")
	waitFor(t, 2*time.Second, "new reader closed", func() bool { opens, closes, _ := newFS.counts(); return opens == 1 && closes == 1 })
}

func TestActivateDoesNotCancelInFlightToken(t *testing.T) {
	const size = 1 << 20
	fs1 := &fakeFS{size: size}
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()
	fs1.readHook = func(r *fakeReader, p []byte, off int64) (int, error) {
		if r.callCount() == 1 {
			select {
			case entered <- struct{}{}:
			default:
			}
			select {
			case <-release:
				return fillPattern(fs1.size, off, p)
			case <-r.closed:
				return 0, net.ErrClosed
			case <-r.ctx.Done():
				return 0, r.ctx.Err()
			}
		}
		return fillPattern(fs1.size, off, p)
	}
	env := newTestEnv(t, fs1, "/videos/old.mp4")
	rec := &errorRecorder{}
	env.svc.SetErrorHandler(rec.handle)
	oldTok := env.tok

	type outcome struct {
		status int
		body   []byte
		err    error
	}
	done := make(chan outcome, 1)
	go func() {
		req, err := http.NewRequest(http.MethodGet, oldTok.URL, nil)
		if err != nil {
			done <- outcome{err: err}
			return
		}
		resp, err := env.client.Do(req)
		if err != nil {
			done <- outcome{err: err}
			return
		}
		body, readErr := io.ReadAll(resp.Body)
		resp.Body.Close()
		done <- outcome{status: resp.StatusCode, body: body, err: readErr}
	}()

	waitForSignal(t, entered, "old stream ReadAt entry")

	// A new activation while the old request is blocked must neither revoke
	// the old token nor interrupt its in-flight Open/Read.
	fs2 := &fakeFS{size: 64}
	newTok := env.activate(t, fs2, "/videos/new.mp4")
	resp, body := doRequest(t, env.client, http.MethodGet, newTok.URL, nil)
	if resp.StatusCode != http.StatusOK || !bytes.Equal(body, patternBytes(0, 64)) {
		t.Fatalf("new token GET while old request is blocked: status=%d len=%d", resp.StatusCode, len(body))
	}
	waitFor(t, 2*time.Second, "new token reader closed", func() bool { _, closes, _ := fs2.counts(); return closes == 1 })

	// Revoking another token must not disturb the old token or its in-flight
	// request either.
	env.svc.Revoke(newTok.ID)
	time.Sleep(20 * time.Millisecond)
	select {
	case out := <-done:
		t.Fatalf("old in-flight request finished after activating/revoking another token: %+v", out)
	default:
	}
	if opens, closes, active := fs1.counts(); opens != 1 || closes != 0 || active != 1 {
		t.Fatalf("old request while still blocked: opens=%d closes=%d active=%d, want 1/0/1", opens, closes, active)
	}
	resp, _ = doRequest(t, env.client, http.MethodGet, newTok.URL, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("revoked other token: status = %d, want 404", resp.StatusCode)
	}
	if opens, closes, active := fs2.counts(); opens != 1 || closes != 1 || active != 0 {
		t.Fatalf("new fs after revoking new token: opens=%d closes=%d active=%d, want 1/1/0", opens, closes, active)
	}

	// Releasing the original read lets it complete normally with the old
	// token still active.
	unblock()
	out := receiveWithin(t, done, "old in-flight GET")
	if out.err != nil {
		t.Fatalf("old in-flight request failed after other token changes: %v", out.err)
	}
	if out.status != http.StatusOK {
		t.Fatalf("old in-flight GET status = %d, want 200", out.status)
	}
	if want := patternBytes(0, size); !bytes.Equal(out.body, want) {
		t.Fatalf("old in-flight body mismatch: got %d bytes, want %d", len(out.body), size)
	}
	waitFor(t, 2*time.Second, "old reader closed", func() bool {
		_, closes, active := fs1.counts()
		return closes == 1 && active == 0
	})
	if rec.count() != 0 {
		t.Fatalf("error handler called: %+v", rec.snapshot())
	}

	// The old token remains usable for later requests as well.
	resp, body = doRequest(t, env.client, http.MethodHead, oldTok.URL, nil)
	if resp.StatusCode != http.StatusOK || len(body) != 0 {
		t.Fatalf("old token HEAD after other token changes: status=%d body=%d, want 200/empty", resp.StatusCode, len(body))
	}
	wantHeader(t, resp.Header, "Content-Length", strconv.Itoa(size))
	waitFor(t, 2*time.Second, "old HEAD reader closed", func() bool {
		opens, closes, active := fs1.counts()
		return opens == 2 && closes == 2 && active == 0
	})
}

func TestCloseAbortsInFlightAndIsIdempotent(t *testing.T) {
	const size = 1 << 20
	fs1 := &fakeFS{size: size}
	entered1 := make(chan struct{}, 1)
	fs1.readHook = func(r *fakeReader, p []byte, off int64) (int, error) {
		select {
		case entered1 <- struct{}{}:
		default:
		}
		<-r.closed
		return 0, net.ErrClosed
	}
	env := newTestEnv(t, fs1, "/videos/slow1.mp4")
	tok1 := env.tok

	fs2 := &fakeFS{size: size}
	entered2 := make(chan struct{}, 1)
	fs2.readHook = func(r *fakeReader, p []byte, off int64) (int, error) {
		select {
		case entered2 <- struct{}{}:
		default:
		}
		<-r.closed
		return 0, net.ErrClosed
	}
	tok2 := env.activate(t, fs2, "/videos/slow2.mp4")
	rec := &errorRecorder{}
	env.svc.SetErrorHandler(rec.handle)

	type outcome struct {
		status int
		err    error
	}
	start := func(tok Token) <-chan outcome {
		done := make(chan outcome, 1)
		go func() {
			req, err := http.NewRequest(http.MethodGet, tok.URL, nil)
			if err != nil {
				done <- outcome{err: err}
				return
			}
			resp, err := env.client.Do(req)
			if err != nil {
				done <- outcome{err: err}
				return
			}
			_, readErr := io.ReadAll(resp.Body)
			resp.Body.Close()
			if readErr == nil {
				readErr = errors.New("in-flight stream completed cleanly")
			}
			done <- outcome{status: resp.StatusCode, err: readErr}
		}()
		return done
	}
	done1 := start(tok1)
	done2 := start(tok2)
	waitForSignal(t, entered1, "first token ReadAt entry")
	waitForSignal(t, entered2, "second token ReadAt entry")
	for name, fs := range map[string]*fakeFS{"first": fs1, "second": fs2} {
		if opens, closes, active := fs.counts(); opens != 1 || closes != 0 || active != 1 {
			t.Fatalf("%s token while blocked: opens=%d closes=%d active=%d, want 1/0/1", name, opens, closes, active)
		}
	}

	closeDone := make(chan error, 1)
	go func() { closeDone <- env.svc.Close() }()
	if err := receiveWithin(t, closeDone, "Close"); err != nil {
		t.Fatalf("Close: %v", err)
	}
	for i, done := range []<-chan outcome{done1, done2} {
		out := receiveWithin(t, done, "in-flight request after Close")
		if out.err == nil {
			t.Fatalf("in-flight request #%d succeeded cleanly after Close (status %d)", i, out.status)
		}
	}
	for name, fs := range map[string]*fakeFS{"first": fs1, "second": fs2} {
		waitFor(t, 2*time.Second, name+" reader closed by Close", func() bool {
			opens, closes, active := fs.counts()
			return opens == 1 && closes == 1 && active == 0
		})
	}
	if rec.count() != 0 {
		t.Fatalf("error handler called on Close: %+v", rec.snapshot())
	}

	// Every token is gone from the handler after Close, for both GET and HEAD.
	for i, tok := range []Token{tok1, tok2} {
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			recorder := httptest.NewRecorder()
			env.svc.Handler().ServeHTTP(recorder, httptest.NewRequest(method, tok.URL, nil))
			if recorder.Code != http.StatusNotFound {
				t.Fatalf("token #%d %s after Close: code = %d, want 404", i, method, recorder.Code)
			}
			if method == http.MethodGet && recorder.Body.String() != "not found\n" {
				t.Fatalf("token #%d GET after Close body = %q, want %q", i, recorder.Body.String(), "not found\n")
			}
			if method == http.MethodHead && recorder.Body.Len() != 0 {
				t.Fatalf("token #%d HEAD after Close wrote %d body bytes", i, recorder.Body.Len())
			}
		}
	}
	for name, fs := range map[string]*fakeFS{"first": fs1, "second": fs2} {
		if opens, closes, active := fs.counts(); opens != 1 || closes != 1 || active != 0 {
			t.Fatalf("%s fs after post-Close 404s: opens=%d closes=%d active=%d, want 1/1/0", name, opens, closes, active)
		}
	}

	// Idempotent Close returns the same nil result.
	if err := env.svc.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}

	// Activate refuses to revive a closed service, even with invalid arguments.
	for _, tc := range []struct {
		name string
		fs   remote.FS
		size int64
	}{
		{"valid", fs1, 10},
		{"nil fs", nil, 10},
		{"negative size", fs1, -1},
		{"nil fs and negative size", nil, -1},
	} {
		if _, err := env.svc.Activate(tc.fs, "/x.mp4", tc.size); !errors.Is(err, ErrClosed) {
			t.Fatalf("Activate(%s) after Close = %v, want ErrClosed", tc.name, err)
		}
	}
	// Revoke/RevokeAll/SetErrorHandler remain safe.
	env.svc.Revoke(env.tok.ID)
	env.svc.Revoke(tok2.ID)
	env.svc.RevokeAll()
	env.svc.SetErrorHandler(nil)
}

func TestErrorHandlerThreadSafeAndReplaceable(t *testing.T) {
	errFail := errors.New("open always fails")
	fs := &fakeFS{size: 10}
	fs.openHook = func(ctx context.Context, call int, p string) error { return errFail }
	env := newTestEnv(t, fs, "/videos/clip.mp4")

	rec1 := &errorRecorder{}
	rec2 := &errorRecorder{}
	env.svc.SetErrorHandler(rec1.handle)
	resp, _ := doRequest(t, env.client, http.MethodGet, env.tok.URL, nil)
	if resp.StatusCode != http.StatusBadGateway || rec1.count() != 1 || rec2.count() != 0 {
		t.Fatalf("first handler: status=%d rec1=%d rec2=%d", resp.StatusCode, rec1.count(), rec2.count())
	}
	env.svc.SetErrorHandler(rec2.handle)
	resp, _ = doRequest(t, env.client, http.MethodGet, env.tok.URL, nil)
	if resp.StatusCode != http.StatusBadGateway || rec1.count() != 1 || rec2.count() != 1 {
		t.Fatalf("second handler: status=%d rec1=%d rec2=%d", resp.StatusCode, rec1.count(), rec2.count())
	}
	env.svc.SetErrorHandler(nil)
	resp, _ = doRequest(t, env.client, http.MethodGet, env.tok.URL, nil)
	if resp.StatusCode != http.StatusBadGateway || rec1.count() != 1 || rec2.count() != 1 {
		t.Fatalf("nil handler: status=%d rec1=%d rec2=%d", resp.StatusCode, rec1.count(), rec2.count())
	}

	// Hammer SetErrorHandler while failing requests are in flight.
	rec3 := &errorRecorder{}
	env.svc.SetErrorHandler(rec3.handle)
	const workers = 8
	const togglers = 4
	const iterations = 40
	var wg sync.WaitGroup
	errCh := make(chan error, workers*iterations)
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			client := &http.Client{Timeout: 10 * time.Second}
			for i := 0; i < iterations; i++ {
				req, err := http.NewRequest(http.MethodGet, env.tok.URL, nil)
				if err != nil {
					errCh <- err
					return
				}
				resp, err := client.Do(req)
				if err != nil {
					errCh <- err
					return
				}
				_, _ = io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
				if resp.StatusCode != http.StatusBadGateway {
					errCh <- fmt.Errorf("status = %d, want 502", resp.StatusCode)
					return
				}
			}
		}()
	}
	for g := 0; g < togglers; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < iterations; i++ {
				env.svc.SetErrorHandler(nil)
				env.svc.SetErrorHandler(rec3.handle)
			}
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Errorf("concurrent request failed: %v", err)
	}

	// A single failing request after settling increments the count by exactly one.
	env.svc.SetErrorHandler(rec3.handle)
	before := rec3.count()
	resp, _ = doRequest(t, env.client, http.MethodGet, env.tok.URL, nil)
	if resp.StatusCode != http.StatusBadGateway {
		t.Fatalf("settled status = %d, want 502", resp.StatusCode)
	}
	if after := rec3.count(); after != before+1 {
		t.Fatalf("error handler count %d -> %d, want +1", before, after)
	}
}

func TestLoopbackRealListenerAndClose(t *testing.T) {
	const size = 2048
	fs := &fakeFS{size: size}
	svc, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	closed := false
	defer func() {
		if !closed {
			_ = svc.Close()
		}
	}()

	addr := svc.Addr()
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		t.Fatalf("Addr() = %q is not host:port: %v", addr, err)
	}
	if host != "127.0.0.1" {
		t.Fatalf("listening host = %q, want 127.0.0.1 (must not bind wildcard/LAN)", host)
	}
	if p, err := strconv.Atoi(port); err != nil || p <= 0 || p > 65535 {
		t.Fatalf("listening port = %q is not an assigned port", port)
	}
	if svc.BaseURL() != "http://"+addr {
		t.Fatalf("BaseURL() = %q, want %q", svc.BaseURL(), "http://"+addr)
	}
	if !strings.HasPrefix(svc.BaseURL(), "http://127.0.0.1:") {
		t.Fatalf("BaseURL() = %q, want loopback IPv4 URL", svc.BaseURL())
	}
	tcpAddr, ok := svc.ln.Addr().(*net.TCPAddr)
	if !ok || !tcpAddr.IP.Equal(net.IPv4(127, 0, 0, 1)) || tcpAddr.IP.IsUnspecified() {
		t.Fatalf("listener address = %#v, want 127.0.0.1 only", svc.ln.Addr())
	}
	if svc.srv.ReadHeaderTimeout <= 0 || svc.srv.ReadHeaderTimeout > 30*time.Second {
		t.Fatalf("ReadHeaderTimeout = %v, want a sane positive value", svc.srv.ReadHeaderTimeout)
	}

	tok, err := svc.Activate(fs, "/dir/电影 (1).mkv", size)
	if err != nil {
		t.Fatalf("Activate: %v", err)
	}
	if tok.URL != "http://"+addr+"/v/"+tok.ID {
		t.Fatalf("token URL = %q, want %q", tok.URL, "http://"+addr+"/v/"+tok.ID)
	}
	for _, leak := range []string{"dir", "mkv", "电影"} {
		if strings.Contains(tok.URL, leak) {
			t.Fatalf("token URL %q leaks remote path fragment %q", tok.URL, leak)
		}
	}

	client := &http.Client{Timeout: 10 * time.Second}
	resp, body := doRequest(t, client, http.MethodGet, tok.URL, nil)
	if resp.StatusCode != http.StatusOK || !bytes.Equal(body, patternBytes(0, size)) {
		t.Fatalf("real listener full GET: status=%d len=%d", resp.StatusCode, len(body))
	}
	wantHeader(t, resp.Header, "Content-Type", "video/x-matroska")
	wantHeader(t, resp.Header, "Content-Length", strconv.Itoa(size))

	resp, body = doRequest(t, client, http.MethodGet, tok.URL, map[string]string{"Range": "bytes=100-199"})
	if resp.StatusCode != http.StatusPartialContent || !bytes.Equal(body, patternBytes(100, 100)) {
		t.Fatalf("real listener range GET: status=%d len=%d", resp.StatusCode, len(body))
	}
	wantHeader(t, resp.Header, "Content-Range", "bytes 100-199/2048")
	wantHeader(t, resp.Header, "Content-Type", "video/x-matroska")

	resp, body = doRequest(t, client, http.MethodHead, tok.URL, nil)
	if resp.StatusCode != http.StatusOK || len(body) != 0 {
		t.Fatalf("real listener HEAD: status=%d body=%d", resp.StatusCode, len(body))
	}
	wantHeader(t, resp.Header, "Content-Length", strconv.Itoa(size))
	waitFor(t, 2*time.Second, "all real-listener readers closed", func() bool {
		opens, closes, _, _ := fs.countsAll()
		return opens == 3 && closes == 3
	})

	// Close is idempotent and waits for Serve to exit.
	if err := svc.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	closed = true
	if err := svc.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	select {
	case <-svc.done:
	default:
		t.Fatal("Serve goroutine still running after Close returned")
	}

	// No listener remains: TCP dial fails, HTTP GET fails, and the port can
	// be bound again by a fresh listener.
	if conn, err := net.DialTimeout("tcp4", addr, 500*time.Millisecond); err == nil {
		conn.Close()
		t.Fatalf("dial %s succeeded after Close; listener still accepting", addr)
	}
	fresh := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	defer fresh.CloseIdleConnections()
	req, err := http.NewRequest(http.MethodGet, tok.URL, nil)
	if err != nil {
		t.Fatalf("NewRequest after Close: %v", err)
	}
	if resp, err := fresh.Do(req); err == nil {
		resp.Body.Close()
		t.Fatalf("GET after Close succeeded; listener still serving")
	}

	// Closed service rejects activation; revokes are safe; the handler no
	// longer serves the old token.
	if _, err := svc.Activate(fs, "/x.mp4", 10); !errors.Is(err, ErrClosed) {
		t.Fatalf("Activate after Close = %v, want ErrClosed", err)
	}
	svc.Revoke(tok.ID)
	svc.RevokeAll()
	recorder := httptest.NewRecorder()
	svc.Handler().ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, tok.URL, nil))
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("handler after Close: code = %d, want 404", recorder.Code)
	}
}

func TestCloseReleasesListenerEvenWhenRacingServe(t *testing.T) {
	for i := 0; i < 20; i++ {
		svc, err := New()
		if err != nil {
			t.Fatalf("iteration %d: New: %v", i, err)
		}
		addr := svc.Addr()
		if err := svc.Close(); err != nil {
			t.Fatalf("iteration %d: Close: %v", i, err)
		}
		if err := svc.Close(); err != nil {
			t.Fatalf("iteration %d: second Close: %v", i, err)
		}
		select {
		case <-svc.done:
		default:
			t.Fatalf("iteration %d: Serve did not exit before Close returned", i)
		}
		ln, err := net.Listen("tcp4", addr)
		if err != nil {
			t.Fatalf("iteration %d: listener on %s leaked after immediate Close: %v", i, addr, err)
		}
		ln.Close()
	}
}

func TestConcurrentRequestsUseIndependentReaders(t *testing.T) {
	const (
		n    = 8
		part = 4096
		size = 1 << 20
	)
	fs := &fakeFS{size: size}
	arrived := make(chan int, n)
	barrier := make(chan struct{})
	var barrierOnce sync.Once
	release := func() { barrierOnce.Do(func() { close(barrier) }) }
	defer release()
	fs.readHook = func(r *fakeReader, p []byte, off int64) (int, error) {
		if r.callCount() == 1 {
			arrived <- r.id
			select {
			case <-barrier:
			case <-r.closed:
				return 0, net.ErrClosed
			case <-r.ctx.Done():
				return 0, r.ctx.Err()
			}
		}
		return fillPattern(fs.size, off, p)
	}
	env := newTestEnv(t, fs, "/videos/big.mp4")
	rec := &errorRecorder{}
	env.svc.SetErrorHandler(rec.handle)

	type span struct {
		start  int64
		length int64
	}
	spans := make([]span, n)
	for i := range spans {
		spans[i] = span{start: int64(i)*100000 + 53, length: part}
	}
	type result struct {
		idx    int
		status int
		body   []byte
		err    error
	}
	results := make(chan result, n)
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			sp := spans[i]
			req, err := http.NewRequest(http.MethodGet, env.tok.URL, nil)
			if err != nil {
				results <- result{idx: i, err: err}
				return
			}
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", sp.start, sp.start+sp.length-1))
			resp, err := env.client.Do(req)
			if err != nil {
				results <- result{idx: i, err: err}
				return
			}
			body, readErr := io.ReadAll(resp.Body)
			resp.Body.Close()
			if readErr != nil {
				results <- result{idx: i, err: readErr}
				return
			}
			results <- result{idx: i, status: resp.StatusCode, body: body}
		}(i)
	}

	// Wait until every request has opened its own reader and is blocked in
	// its own first ReadAt.
	for k := 0; k < n; k++ {
		select {
		case <-arrived:
		case <-time.After(5 * time.Second):
			release()
			wg.Wait()
			t.Fatalf("only %d/%d requests reached ReadAt concurrently", k, n)
		}
	}
	opens, closes, active, maxActive := fs.countsAll()
	if opens != n || closes != 0 || active != n || maxActive != n {
		release()
		wg.Wait()
		t.Fatalf("while all blocked: opens=%d closes=%d active=%d maxActive=%d, want %d/0/%d/%d", opens, closes, active, maxActive, n, n, n)
	}

	release()
	wg.Wait()
	close(results)
	got := 0
	for res := range results {
		got++
		if res.err != nil {
			t.Errorf("request %d: %v", res.idx, res.err)
			continue
		}
		if res.status != http.StatusPartialContent {
			t.Errorf("request %d: status = %d, want 206", res.idx, res.status)
			continue
		}
		sp := spans[res.idx]
		if want := patternBytes(sp.start, int(sp.length)); !bytes.Equal(res.body, want) {
			t.Errorf("request %d: body mismatch (got %d bytes, want %d)", res.idx, len(res.body), sp.length)
		}
	}
	if got != n {
		t.Fatalf("results = %d, want %d", got, n)
	}

	waitFor(t, 2*time.Second, "all concurrent readers closed", func() bool {
		opens, closes, _ := fs.counts()
		return opens == n && closes == n
	})
	opens, closes, active, maxActive = fs.countsAll()
	if opens != n || closes != n || active != 0 || maxActive != n {
		t.Fatalf("final: opens=%d closes=%d active=%d maxActive=%d, want %d/%d/0/%d", opens, closes, active, maxActive, n, n, n)
	}
	if rec.count() != 0 {
		t.Fatalf("error handler called: %+v", rec.snapshot())
	}

	snaps := fs.readerSnaps()
	if len(snaps) != n {
		t.Fatalf("readers created = %d, want %d", len(snaps), n)
	}
	starts := map[int64]int{}
	for _, sp := range spans {
		starts[sp.start] = int(sp.length)
	}
	seenIDs := map[int]bool{}
	seenStarts := map[int64]bool{}
	for _, s := range snaps {
		if seenIDs[s.ID] {
			t.Fatalf("reader ID %d reused across concurrent requests", s.ID)
		}
		seenIDs[s.ID] = true
		if s.ReadCalls != 1 || len(s.Offsets) != 1 || len(s.Lens) != 1 {
			t.Fatalf("reader %d: ReadCalls=%d offsets=%v lens=%v, want one read of its own range", s.ID, s.ReadCalls, s.Offsets, s.Lens)
		}
		wantLen, ok := starts[s.Offsets[0]]
		if !ok {
			t.Fatalf("reader %d first offset %d matches no requested range start", s.ID, s.Offsets[0])
		}
		if seenStarts[s.Offsets[0]] {
			t.Fatalf("two readers started at the same offset %d", s.Offsets[0])
		}
		seenStarts[s.Offsets[0]] = true
		if s.Lens[0] != wantLen || s.TotalRead != int64(wantLen) {
			t.Fatalf("reader %d read lens=%v total=%d, want %d", s.ID, s.Lens, s.TotalRead, wantLen)
		}
		if s.MaxChunk > maxStreamRead {
			t.Fatalf("reader %d max chunk %d > %d", s.ID, s.MaxChunk, maxStreamRead)
		}
	}
	if len(seenStarts) != n {
		t.Fatalf("distinct reader starts = %d, want %d", len(seenStarts), n)
	}
}

func TestStreamingBoundedBuffer(t *testing.T) {
	t.Run("full read uses bounded chunks", func(t *testing.T) {
		// Larger than one prefetch chunk so bounded, repeated read-ahead is
		// exercised rather than a single full-file ReadAt.
		const size = 5 << 20
		fs := &fakeFS{size: size}
		env := newTestEnv(t, fs, "/videos/clip.mp4")
		resp, body := doRequest(t, env.client, http.MethodGet, env.tok.URL, nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", resp.StatusCode)
		}
		if !bytes.Equal(body, patternBytes(0, size)) {
			t.Fatalf("body mismatch (%d bytes)", len(body))
		}
		waitFor(t, 2*time.Second, "reader closed", func() bool { _, closes, _ := fs.counts(); return closes == 1 })
		s := fs.readerSnaps()[0]
		if s.TotalRead != size {
			t.Fatalf("totalRead=%d, want %d", s.TotalRead, size)
		}
		minCalls := int((size + maxStreamRead - 1) / maxStreamRead)
		if s.ReadCalls < minCalls {
			t.Fatalf("ReadCalls=%d, want at least %d bounded reads", s.ReadCalls, minCalls)
		}
		if s.Lens[0] != streamPrefetchInitial {
			t.Fatalf("first ReadAt len = %d, want %d (small first fill)", s.Lens[0], streamPrefetchInitial)
		}
		if s.MaxChunk <= 0 || s.MaxChunk > maxStreamRead {
			t.Fatalf("maxChunk=%d, want 1..%d", s.MaxChunk, maxStreamRead)
		}
		var next int64
		for i, off := range s.Offsets {
			if off != next {
				t.Fatalf("read #%d offset=%d, want %d", i, off, next)
			}
			if s.Lens[i] <= 0 || s.Lens[i] > maxStreamRead {
				t.Fatalf("read #%d len=%d, want 1..%d", i, s.Lens[i], maxStreamRead)
			}
			next += int64(s.Lens[i])
		}
		if next != size {
			t.Fatalf("sum of read lengths=%d, want %d", next, size)
		}
	})

	t.Run("large file does not read ahead unboundedly", func(t *testing.T) {
		const size = 64 << 20 // 64 MiB virtual file
		// Consume less than the first bounded fill so the next ReadAt starts
		// beyond the consumed prefix and blocks in the hook.
		const prefixLen = streamPrefetchInitial / 2
		fs := &fakeFS{size: size}
		blocked := make(chan struct{}, 1)
		fs.readHook = func(r *fakeReader, p []byte, off int64) (int, error) {
			if off >= prefixLen {
				select {
				case blocked <- struct{}{}:
				default:
				}
				select {
				case <-r.closed:
					return 0, net.ErrClosed
				case <-r.ctx.Done():
					return 0, r.ctx.Err()
				}
			}
			return fillPattern(fs.size, off, p)
		}
		env := newTestEnv(t, fs, "/videos/huge.mp4")
		rec := &errorRecorder{}
		env.svc.SetErrorHandler(rec.handle)

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, env.tok.URL, nil)
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		resp, err := env.client.Do(req)
		if err != nil {
			t.Fatalf("Do: %v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", resp.StatusCode)
		}
		wantHeader(t, resp.Header, "Content-Length", strconv.FormatInt(size, 10))

		// Once the server reaches the first read beyond the prefix, its hook
		// blocks: it must not read ahead through the whole 64 MiB file.
		prefix := make([]byte, prefixLen)
		if _, err := io.ReadFull(resp.Body, prefix); err != nil {
			t.Fatalf("reading prefix: %v", err)
		}
		if !bytes.Equal(prefix, patternBytes(0, prefixLen)) {
			t.Fatal("prefix content mismatch")
		}
		select {
		case <-blocked:
		case <-time.After(5 * time.Second):
			t.Fatal("server never reached a read beyond the consumed prefix")
		}
		snap := fs.readerSnaps()[0]
		if len(snap.Lens) < 2 {
			t.Fatalf("ReadAt calls = %d, want first small fill plus blocked second fill", len(snap.Lens))
		}
		if snap.Lens[0] != streamPrefetchInitial {
			t.Fatalf("first ReadAt len = %d, want %d", snap.Lens[0], streamPrefetchInitial)
		}
		if snap.Lens[1] > streamPrefetchChunk {
			t.Fatalf("second ReadAt len = %d, want <= %d", snap.Lens[1], streamPrefetchChunk)
		}
		if snap.TotalRead >= prefixLen+maxStreamRead {
			t.Fatalf("remote read-ahead = %d bytes after consuming %d; want < %d", snap.TotalRead, prefixLen, prefixLen+maxStreamRead)
		}
		if snap.TotalRead > int64(streamPrefetchInitial+streamPrefetchChunk) {
			t.Fatalf("remote read-ahead = %d bytes exceeds bounded prefetch %d", snap.TotalRead, streamPrefetchInitial+streamPrefetchChunk)
		}
		if snap.TotalRead >= size/2 {
			t.Fatalf("remote read-ahead = %d bytes, far too close to file size %d", snap.TotalRead, size)
		}
		if snap.MaxChunk <= 0 || snap.MaxChunk > maxStreamRead {
			t.Fatalf("max read chunk = %d, want 1..%d", snap.MaxChunk, maxStreamRead)
		}
		for _, n := range snap.Lens {
			if n > maxStreamRead {
				t.Fatalf("ReadAt requested %d bytes > bounded chunk %d", n, maxStreamRead)
			}
		}
		if opens, closes, active := fs.counts(); opens != 1 || closes != 0 || active != 1 {
			t.Fatalf("while streaming: opens=%d closes=%d active=%d, want 1/0/1", opens, closes, active)
		}

		// Canceling the client releases the blocked ReadAt via Close.
		cancel()
		resp.Body.Close()
		waitFor(t, 2*time.Second, "large stream reader closed", func() bool {
			_, closes, active := fs.counts()
			return closes == 1 && active == 0
		})
		if rec.count() != 0 {
			t.Fatalf("error handler called on client cancellation: %+v", rec.snapshot())
		}
	})
}

func TestHugeSizeOverflowHEAD(t *testing.T) {
	fs := &fakeFS{size: math.MaxInt64}
	env := newTestEnv(t, fs, "/videos/huge.mp4")
	const maxStr = "9223372036854775807"

	cases := []struct {
		name       string
		header     string
		wantStatus int
		wantRange  string
		wantLen    string
		wantOpens  int
	}{
		{"no range", "", 200, "", maxStr, 1},
		{"last byte", "bytes=9223372036854775806-", 206, "bytes 9223372036854775806-9223372036854775806/" + maxStr, "1", 2},
		{"largest suffix", "bytes=-9223372036854775807", 206, "bytes 0-9223372036854775806/" + maxStr, maxStr, 3},
		{"overflow end", "bytes=0-9223372036854775808", 416, "", "", 4},
		{"overflow suffix", "bytes=-9223372036854775809", 416, "", "", 5},
		{"overflow start", "bytes=9223372036854775808-", 416, "", "", 6},
		{"start equals size", "bytes=9223372036854775807-9223372036854775807", 416, "bytes */" + maxStr, "", 7},
		{"reversed", "bytes=5-4", 416, "", "", 8},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var hdr map[string]string
			if tc.header != "" {
				hdr = map[string]string{"Range": tc.header}
			}
			resp, body := doRequest(t, env.client, http.MethodHead, env.tok.URL, hdr)
			if resp.StatusCode != tc.wantStatus {
				t.Fatalf("status = %d, want %d", resp.StatusCode, tc.wantStatus)
			}
			if len(body) != 0 {
				t.Fatalf("HEAD body length = %d, want 0", len(body))
			}
			if tc.wantRange == "" {
				wantNoHeader(t, resp.Header, "Content-Range")
			} else {
				wantHeader(t, resp.Header, "Content-Range", tc.wantRange)
			}
			if tc.wantStatus != 416 {
				wantHeader(t, resp.Header, "Content-Length", tc.wantLen)
				wantHeader(t, resp.Header, "Accept-Ranges", "bytes")
				wantHeader(t, resp.Header, "Content-Type", "video/mp4")
			}
			waitFor(t, 2*time.Second, "HEAD readers closed", func() bool {
				opens, closes, _ := fs.counts()
				return opens == tc.wantOpens && closes == tc.wantOpens
			})
		})
	}
	if opens, closes, active, _ := fs.countsAll(); opens != 8 || closes != 8 || active != 0 {
		t.Fatalf("opens=%d closes=%d active=%d, want 8/8/0", opens, closes, active)
	}
	for _, s := range fs.readerSnaps() {
		if s.ReadCalls != 0 {
			t.Fatalf("huge-size HEAD performed %d reads, want 0", s.ReadCalls)
		}
	}
}

func TestRevokeTargetsOnlyMatchingToken(t *testing.T) {
	fsA := &fakeFS{size: 100}
	fsB := &fakeFS{size: 150}
	env := newTestEnv(t, fsA, "/videos/a.mp4")
	tokA := env.tok
	tokB := env.activate(t, fsB, "/videos/b.webm")
	rec := &errorRecorder{}
	env.svc.SetErrorHandler(rec.handle)

	mutate := func(id string) string {
		if id[0] == 'A' {
			return "B" + id[1:]
		}
		return "A" + id[1:]
	}
	wrongIDs := []string{
		"",
		"bogus",
		tokA.ID[:len(tokA.ID)-1],
		tokA.ID + "x",
		mutate(tokA.ID),
		mutate(tokB.ID),
	}
	for _, id := range wrongIDs {
		env.svc.Revoke(id)
	}

	// Non-matching revokes leave both independently active tokens untouched.
	resp, body := doRequest(t, env.client, http.MethodHead, tokA.URL, nil)
	if resp.StatusCode != http.StatusOK || len(body) != 0 {
		t.Fatalf("token A HEAD after non-matching revokes: status=%d body=%d, want 200/empty", resp.StatusCode, len(body))
	}
	wantHeader(t, resp.Header, "Content-Length", "100")
	wantHeader(t, resp.Header, "Content-Type", "video/mp4")
	resp, body = doRequest(t, env.client, http.MethodHead, tokB.URL, nil)
	if resp.StatusCode != http.StatusOK || len(body) != 0 {
		t.Fatalf("token B HEAD after non-matching revokes: status=%d body=%d, want 200/empty", resp.StatusCode, len(body))
	}
	wantHeader(t, resp.Header, "Content-Length", "150")
	wantHeader(t, resp.Header, "Content-Type", "video/webm")

	env.svc.Revoke(tokA.ID)
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		resp, body := doRequest(t, env.client, method, tokA.URL, nil)
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("revoked token A %s: status = %d, want 404", method, resp.StatusCode)
		}
		if method == http.MethodGet && string(body) != "not found\n" {
			t.Fatalf("revoked token A GET body = %q, want %q", body, "not found\n")
		}
		if method == http.MethodHead && len(body) != 0 {
			t.Fatalf("revoked token A HEAD wrote %d body bytes", len(body))
		}
	}
	if opens, closes, active := fsA.counts(); opens != 1 || closes != 1 || active != 0 {
		t.Fatalf("fsA after revoking A: opens=%d closes=%d active=%d, want 1/1/0", opens, closes, active)
	}

	// B still serves full, HEAD, and Range requests from its own file.
	resp, body = doRequest(t, env.client, http.MethodGet, tokB.URL, nil)
	if resp.StatusCode != http.StatusOK || !bytes.Equal(body, patternBytes(0, 150)) {
		t.Fatalf("token B GET after revoking A: status=%d len=%d, want 200/150 matching bytes", resp.StatusCode, len(body))
	}
	wantHeader(t, resp.Header, "Content-Type", "video/webm")
	wantHeader(t, resp.Header, "Content-Length", "150")
	resp, body = doRequest(t, env.client, http.MethodHead, tokB.URL, nil)
	if resp.StatusCode != http.StatusOK || len(body) != 0 {
		t.Fatalf("token B HEAD after revoking A: status=%d body=%d, want 200/empty", resp.StatusCode, len(body))
	}
	wantHeader(t, resp.Header, "Content-Length", "150")
	resp, body = doRequest(t, env.client, http.MethodGet, tokB.URL, map[string]string{"Range": "bytes=10-29"})
	if resp.StatusCode != http.StatusPartialContent || !bytes.Equal(body, patternBytes(10, 20)) {
		t.Fatalf("token B Range after revoking A: status=%d body=%v, want 206/pattern bytes", resp.StatusCode, body)
	}
	wantHeader(t, resp.Header, "Content-Range", "bytes 10-29/150")
	waitFor(t, 2*time.Second, "token B readers closed", func() bool {
		opens, closes, active := fsB.counts()
		return opens == 4 && closes == 4 && active == 0
	})
	for _, p := range openedPaths(fsB) {
		if p != "/videos/b.webm" {
			t.Fatalf("token B opened %q, want only /videos/b.webm", p)
		}
	}

	// Revoking A again is harmless; revoking B leaves both dead.
	env.svc.Revoke(tokA.ID)
	env.svc.Revoke(tokB.ID)
	for _, tok := range []Token{tokA, tokB} {
		resp, _ := doRequest(t, env.client, http.MethodGet, tok.URL, nil)
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("token %q after its revoke: status = %d, want 404", tok.ID, resp.StatusCode)
		}
	}
	if opensA, closesA, activeA := fsA.counts(); opensA != 1 || closesA != 1 || activeA != 0 {
		t.Fatalf("fsA after all revokes: opens=%d closes=%d active=%d, want 1/1/0", opensA, closesA, activeA)
	}
	if opensB, closesB, activeB := fsB.counts(); opensB != 4 || closesB != 4 || activeB != 0 {
		t.Fatalf("fsB after all revokes: opens=%d closes=%d active=%d, want 4/4/0", opensB, closesB, activeB)
	}
	if rec.count() != 0 {
		t.Fatalf("error handler called: %+v", rec.snapshot())
	}
}

func TestRevokeCancelsOnlyItsInFlightRequests(t *testing.T) {
	t.Run("blocked ReadAt", func(t *testing.T) {
		const size = 1 << 20
		fsA := &fakeFS{size: size}
		fsB := &fakeFS{size: size}
		enteredA := make(chan struct{}, 1)
		enteredB := make(chan struct{}, 1)
		releaseB := make(chan struct{})
		var releaseOnce sync.Once
		unblockB := func() { releaseOnce.Do(func() { close(releaseB) }) }
		defer unblockB()

		fsA.readHook = func(r *fakeReader, p []byte, off int64) (int, error) {
			if r.callCount() == 1 {
				select {
				case enteredA <- struct{}{}:
				default:
				}
				<-r.closed
				return 0, net.ErrClosed
			}
			return fillPattern(size, off, p)
		}
		fsB.readHook = func(r *fakeReader, p []byte, off int64) (int, error) {
			if r.callCount() == 1 {
				select {
				case enteredB <- struct{}{}:
				default:
				}
				select {
				case <-releaseB:
					return fillPattern(size, off, p)
				case <-r.closed:
					return 0, net.ErrClosed
				case <-r.ctx.Done():
					return 0, r.ctx.Err()
				}
			}
			return fillPattern(size, off, p)
		}

		env := newTestEnv(t, fsA, "/videos/a.mp4")
		tokA := env.tok
		tokB := env.activate(t, fsB, "/videos/b.mp4")
		rec := &errorRecorder{}
		env.svc.SetErrorHandler(rec.handle)

		doneA := startStreamGET(env.client, tokA)
		doneB := startStreamGET(env.client, tokB)
		waitForSignal(t, enteredA, "A ReadAt entry")
		waitForSignal(t, enteredB, "B ReadAt entry")
		for name, fs := range map[string]*fakeFS{"A": fsA, "B": fsB} {
			if opens, closes, active := fs.counts(); opens != 1 || closes != 0 || active != 1 {
				t.Fatalf("%s while blocked: opens=%d closes=%d active=%d, want 1/0/1", name, opens, closes, active)
			}
		}

		env.svc.Revoke(tokA.ID)
		outA := receiveWithin(t, doneA, "A request after Revoke")
		if outA.err == nil {
			t.Fatalf("revoked A request completed cleanly (status %d, %d body bytes)", outA.status, len(outA.body))
		}
		waitFor(t, 2*time.Second, "A reader closed by Revoke", func() bool {
			opens, closes, active := fsA.counts()
			return opens == 1 && closes == 1 && active == 0
		})
		if rec.count() != 0 {
			t.Fatalf("error handler called for revoked A: %+v", rec.snapshot())
		}

		// B's own in-flight request must remain blocked and open.
		time.Sleep(20 * time.Millisecond)
		select {
		case out := <-doneB:
			t.Fatalf("B in-flight request finished when only A was revoked: %+v", out)
		default:
		}
		if opens, closes, active := fsB.counts(); opens != 1 || closes != 0 || active != 1 {
			t.Fatalf("B in-flight after revoking A: opens=%d closes=%d active=%d, want 1/0/1", opens, closes, active)
		}

		// B also accepts an independent HEAD while its first request is stalled.
		resp, body := doRequest(t, env.client, http.MethodHead, tokB.URL, nil)
		if resp.StatusCode != http.StatusOK || len(body) != 0 {
			t.Fatalf("B HEAD while B GET is blocked: status=%d body=%d, want 200/empty", resp.StatusCode, len(body))
		}
		wantHeader(t, resp.Header, "Content-Length", strconv.Itoa(size))
		waitFor(t, 2*time.Second, "B HEAD reader closed", func() bool {
			opens, closes, active := fsB.counts()
			return opens == 2 && closes == 1 && active == 1
		})

		// A stays dead for new requests and opens nothing.
		resp, _ = doRequest(t, env.client, http.MethodGet, tokA.URL, nil)
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("revoked A new GET: status = %d, want 404", resp.StatusCode)
		}
		if opens, closes, active := fsA.counts(); opens != 1 || closes != 1 || active != 0 {
			t.Fatalf("fsA after new 404: opens=%d closes=%d active=%d, want 1/1/0", opens, closes, active)
		}

		// Let B's original response drain; it must complete with full content.
		unblockB()
		outB := receiveWithin(t, doneB, "B request after release")
		if outB.err != nil {
			t.Fatalf("B in-flight request failed after A was revoked: %v", outB.err)
		}
		if outB.status != http.StatusOK {
			t.Fatalf("B in-flight status = %d, want 200", outB.status)
		}
		if want := patternBytes(0, size); !bytes.Equal(outB.body, want) {
			t.Fatalf("B in-flight body mismatch: got %d bytes, want %d", len(outB.body), size)
		}
		waitFor(t, 2*time.Second, "B in-flight reader closed", func() bool {
			opens, closes, active := fsB.counts()
			return opens == 2 && closes == 2 && active == 0
		})

		// B remains usable after A's in-flight request was torn down.
		resp, body = doRequest(t, env.client, http.MethodGet, tokB.URL, map[string]string{"Range": "bytes=123-456"})
		if resp.StatusCode != http.StatusPartialContent || !bytes.Equal(body, patternBytes(123, 334)) {
			t.Fatalf("B Range after revoking A: status=%d len=%d, want 206/334 matching bytes", resp.StatusCode, len(body))
		}
		wantHeader(t, resp.Header, "Content-Range", fmt.Sprintf("bytes 123-456/%d", size))
		resp, body = doRequest(t, env.client, http.MethodGet, tokA.URL, nil)
		if resp.StatusCode != http.StatusNotFound || len(body) == 0 {
			t.Fatalf("A after all B traffic: status=%d body=%d, want 404 with body", resp.StatusCode, len(body))
		}
		waitFor(t, 2*time.Second, "B final reader closed", func() bool {
			opens, closes, active := fsB.counts()
			return opens == 3 && closes == 3 && active == 0
		})
		if opens, closes, active := fsA.counts(); opens != 1 || closes != 1 || active != 0 {
			t.Fatalf("fsA final: opens=%d closes=%d active=%d, want 1/1/0", opens, closes, active)
		}
		if rec.count() != 0 {
			t.Fatalf("error handler called: %+v", rec.snapshot())
		}
	})

	t.Run("blocked Open", func(t *testing.T) {
		fsA := &fakeFS{size: 100}
		fsB := &fakeFS{size: 300}
		enteredA := make(chan struct{}, 1)
		enteredB := make(chan struct{}, 1)
		releaseB := make(chan struct{})
		var releaseOnce sync.Once
		unblockB := func() { releaseOnce.Do(func() { close(releaseB) }) }
		defer unblockB()

		fsA.openHook = func(ctx context.Context, call int, p string) error {
			if call == 1 {
				select {
				case enteredA <- struct{}{}:
				default:
				}
				<-ctx.Done()
				return ctx.Err()
			}
			return nil
		}
		fsB.openHook = func(ctx context.Context, call int, p string) error {
			if call == 1 {
				select {
				case enteredB <- struct{}{}:
				default:
				}
				select {
				case <-releaseB:
					return nil
				case <-ctx.Done():
					return ctx.Err()
				}
			}
			return nil
		}

		env := newTestEnv(t, fsA, "/open/a.mp4")
		tokA := env.tok
		tokB := env.activate(t, fsB, "/open/b.mp4")
		rec := &errorRecorder{}
		env.svc.SetErrorHandler(rec.handle)
		handler := env.svc.Handler()

		type handlerOutcome struct {
			code int
			body []byte
		}
		start := func(tok Token) <-chan handlerOutcome {
			done := make(chan handlerOutcome, 1)
			go func() {
				recorder := httptest.NewRecorder()
				handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, tok.URL, nil))
				done <- handlerOutcome{code: recorder.Code, body: recorder.Body.Bytes()}
			}()
			return done
		}
		doneA := start(tokA)
		doneB := start(tokB)
		waitForSignal(t, enteredA, "A Open entry")
		waitForSignal(t, enteredB, "B Open entry")
		for name, fs := range map[string]*fakeFS{"A": fsA, "B": fsB} {
			opens, closes, active := fs.counts()
			if opens != 1 || closes != 0 || active != 0 || len(fs.readerSnaps()) != 0 {
				t.Fatalf("%s while Open blocked: opens=%d closes=%d active=%d readers=%d, want 1/0/0/0", name, opens, closes, active, len(fs.readerSnaps()))
			}
		}

		env.svc.Revoke(tokA.ID)
		outA := receiveWithin(t, doneA, "A handler after Revoke")
		if outA.code != http.StatusNotFound {
			t.Fatalf("A revoked during Open: code = %d, want 404", outA.code)
		}
		if string(outA.body) != "not found\n" {
			t.Fatalf("A revoked during Open body = %q, want %q", outA.body, "not found\n")
		}
		if opens, closes, active := fsA.counts(); opens != 1 || closes != 0 || active != 0 {
			t.Fatalf("fsA after revoked Open: opens=%d closes=%d active=%d, want 1/0/0", opens, closes, active)
		}
		if rec.count() != 0 {
			t.Fatalf("error handler called for revoked Open: %+v", rec.snapshot())
		}

		// B's Open remains pending until its own operation is released.
		time.Sleep(20 * time.Millisecond)
		select {
		case out := <-doneB:
			t.Fatalf("B handler finished when only A was revoked: %+v", out)
		default:
		}
		if opens, closes, active := fsB.counts(); opens != 1 || closes != 0 || active != 0 {
			t.Fatalf("fsB while B Open still blocked: opens=%d closes=%d active=%d, want 1/0/0", opens, closes, active)
		}
		unblockB()
		outB := receiveWithin(t, doneB, "B handler after release")
		if outB.code != http.StatusOK || !bytes.Equal(outB.body, patternBytes(0, 300)) {
			t.Fatalf("B after releasing Open: code=%d len=%d, want 200/300 matching bytes", outB.code, len(outB.body))
		}
		waitFor(t, 2*time.Second, "B Open reader closed", func() bool {
			opens, closes, active := fsB.counts()
			return opens == 1 && closes == 1 && active == 0
		})

		// B is still live; A stays 404 and never opens again.
		resp, body := doRequest(t, env.client, http.MethodHead, tokB.URL, nil)
		if resp.StatusCode != http.StatusOK || len(body) != 0 {
			t.Fatalf("B HEAD after revoking A: status=%d body=%d, want 200/empty", resp.StatusCode, len(body))
		}
		wantHeader(t, resp.Header, "Content-Length", "300")
		waitFor(t, 2*time.Second, "B HEAD reader closed", func() bool {
			opens, closes, active := fsB.counts()
			return opens == 2 && closes == 2 && active == 0
		})
		resp, body = doRequest(t, env.client, http.MethodGet, tokA.URL, nil)
		if resp.StatusCode != http.StatusNotFound || len(body) == 0 {
			t.Fatalf("A after revoked Open: status=%d body=%d, want 404 with body", resp.StatusCode, len(body))
		}
		if opens, closes, active := fsA.counts(); opens != 1 || closes != 0 || active != 0 {
			t.Fatalf("fsA final after Open isolation: opens=%d closes=%d active=%d, want 1/0/0", opens, closes, active)
		}
		if rec.count() != 0 {
			t.Fatalf("error handler called: %+v", rec.snapshot())
		}
	})
}

func TestRevokeAllCancelsAllTokens(t *testing.T) {
	const size = 1 << 20
	fsA := &fakeFS{size: size}
	enteredA := make(chan struct{}, 1)
	fsA.readHook = func(r *fakeReader, p []byte, off int64) (int, error) {
		if r.callCount() == 1 {
			select {
			case enteredA <- struct{}{}:
			default:
			}
			<-r.closed
			return 0, net.ErrClosed
		}
		return fillPattern(size, off, p)
	}
	env := newTestEnv(t, fsA, "/videos/a.mp4")
	tokA := env.tok
	fsB := &fakeFS{size: 200}
	tokB := env.activate(t, fsB, "/videos/b.mp4")
	fsC := &fakeFS{size: 0}
	tokC := env.activate(t, fsC, "/empty.mp4")
	rec := &errorRecorder{}
	env.svc.SetErrorHandler(rec.handle)

	doneA := startStreamGET(env.client, tokA)
	waitForSignal(t, enteredA, "A ReadAt entry")
	env.svc.RevokeAll()
	outA := receiveWithin(t, doneA, "A request after RevokeAll")
	if outA.err == nil {
		t.Fatalf("A in-flight request completed cleanly after RevokeAll (status %d, %d bytes)", outA.status, len(outA.body))
	}
	waitFor(t, 2*time.Second, "A reader closed by RevokeAll", func() bool {
		opens, closes, active := fsA.counts()
		return opens == 1 && closes == 1 && active == 0
	})
	if rec.count() != 0 {
		t.Fatalf("error handler called for RevokeAll: %+v", rec.snapshot())
	}

	all := []Token{tokA, tokB, tokC}
	for i, tok := range all {
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			resp, body := doRequest(t, env.client, method, tok.URL, nil)
			if resp.StatusCode != http.StatusNotFound {
				t.Fatalf("token #%d %s after RevokeAll: status = %d, want 404", i, method, resp.StatusCode)
			}
			if method == http.MethodGet && string(body) != "not found\n" {
				t.Fatalf("token #%d GET after RevokeAll body = %q, want %q", i, body, "not found\n")
			}
			if method == http.MethodHead && len(body) != 0 {
				t.Fatalf("token #%d HEAD after RevokeAll wrote %d body bytes", i, len(body))
			}
		}
	}
	for name, fs := range map[string]*fakeFS{"A": fsA, "B": fsB, "C": fsC} {
		opens, closes, active := fs.counts()
		wantOpens := 0
		if name == "A" {
			wantOpens = 1
		}
		if opens != wantOpens || closes != wantOpens || active != 0 {
			t.Fatalf("%s after RevokeAll 404s: opens=%d closes=%d active=%d, want %d/%d/0", name, opens, closes, active, wantOpens, wantOpens)
		}
	}
	env.svc.mu.RLock()
	registered := len(env.svc.active)
	env.svc.mu.RUnlock()
	if registered != 0 {
		t.Fatalf("registered tokens after RevokeAll = %d, want 0", registered)
	}

	// RevokeAll is repeatable and does not close the service.
	env.svc.RevokeAll()
	env.svc.RevokeAll()
	fsD := &fakeFS{size: 32}
	tokD := env.activate(t, fsD, "/after-revoke-all.webm")
	resp, body := doRequest(t, env.client, http.MethodGet, tokD.URL, nil)
	if resp.StatusCode != http.StatusOK || !bytes.Equal(body, patternBytes(0, 32)) {
		t.Fatalf("token activated after RevokeAll: status=%d len=%d, want 200/32 matching bytes", resp.StatusCode, len(body))
	}
	wantHeader(t, resp.Header, "Content-Type", "video/webm")
	waitFor(t, 2*time.Second, "new token reader closed", func() bool {
		opens, closes, active := fsD.counts()
		return opens == 1 && closes == 1 && active == 0
	})
	env.svc.mu.RLock()
	registered = len(env.svc.active)
	_, hasD := env.svc.active[tokD.ID]
	env.svc.mu.RUnlock()
	if registered != 1 || !hasD {
		t.Fatalf("registered tokens after new activation = %d (has new=%v), want 1", registered, hasD)
	}
	if rec.count() != 0 {
		t.Fatalf("error handler called: %+v", rec.snapshot())
	}
}

func TestRevokeAndCloseUnblockBlockedBodyWrites(t *testing.T) {
	type handlerResult struct {
		panicked any
	}
	runHandler := func(handler http.Handler, tok Token, w http.ResponseWriter) <-chan handlerResult {
		done := make(chan handlerResult, 1)
		go func() {
			var p any
			func() {
				defer func() { p = recover() }()
				handler.ServeHTTP(w, httptest.NewRequest(http.MethodGet, tok.URL, nil))
			}()
			done <- handlerResult{panicked: p}
		}()
		return done
	}

	t.Run("Revoke only the revoked token's blocked write", func(t *testing.T) {
		const sizeA = 1 << 20
		const sizeB = 512
		fsA := &fakeFS{size: sizeA}
		env := newTestEnv(t, fsA, "/videos/a.mp4")
		tokA := env.tok
		fsB := &fakeFS{size: sizeB}
		tokB := env.activate(t, fsB, "/videos/b.mp4")
		rec := &errorRecorder{}
		env.svc.SetErrorHandler(rec.handle)
		handler := env.svc.Handler()

		wa := newBlockingResponseWriter()
		wb := newBlockingResponseWriter()
		defer wa.expire()
		defer wb.release()
		doneA := runHandler(handler, tokA, wa)
		doneB := runHandler(handler, tokB, wb)
		waitForSignal(t, wa.started, "A blocked body write")
		waitForSignal(t, wb.started, "B blocked body write")
		for name, fs := range map[string]*fakeFS{"A": fsA, "B": fsB} {
			if opens, closes, active := fs.counts(); opens != 1 || closes != 0 || active != 1 {
				t.Fatalf("%s while body write blocked: opens=%d closes=%d active=%d, want 1/0/1", name, opens, closes, active)
			}
		}

		env.svc.Revoke(tokA.ID)
		outA := receiveWithin(t, doneA, "A handler after Revoke")
		if outA.panicked != http.ErrAbortHandler {
			t.Fatalf("A blocked body write after Revoke panicked with %v, want http.ErrAbortHandler", outA.panicked)
		}
		waitFor(t, 2*time.Second, "A reader closed after blocked write", func() bool {
			opens, closes, active := fsA.counts()
			return opens == 1 && closes == 1 && active == 0
		})
		if rec.count() != 0 {
			t.Fatalf("error handler called for revoked blocked write: %+v", rec.snapshot())
		}

		// B's blocked body write is independent: neither canceled nor expired.
		time.Sleep(20 * time.Millisecond)
		select {
		case out := <-doneB:
			t.Fatalf("B blocked write finished when only A was revoked: %+v", out)
		default:
		}
		select {
		case <-wb.expired:
			t.Fatal("revoking A expired B's write deadline")
		default:
		}
		if opens, closes, active := fsB.counts(); opens != 1 || closes != 0 || active != 1 {
			t.Fatalf("B while A was revoked: opens=%d closes=%d active=%d, want 1/0/1", opens, closes, active)
		}

		// Once B's blocked write is allowed to complete, the full response succeeds.
		wb.release()
		outB := receiveWithin(t, doneB, "B handler after write release")
		if outB.panicked != nil {
			t.Fatalf("B handler panicked after its write was released: %v", outB.panicked)
		}
		if status, written := wb.state(); status != http.StatusOK || written != sizeB {
			t.Fatalf("B completed response: status=%d written=%d, want 200/%d", status, written, sizeB)
		}
		waitFor(t, 2*time.Second, "B reader closed after released write", func() bool {
			opens, closes, active := fsB.counts()
			return opens == 1 && closes == 1 && active == 0
		})

		// A stays dead; B serves normal traffic after A was revoked.
		resp, _ := doRequest(t, env.client, http.MethodGet, tokA.URL, nil)
		if resp.StatusCode != http.StatusNotFound {
			t.Fatalf("A after blocked-write revocation: status = %d, want 404", resp.StatusCode)
		}
		resp, body := doRequest(t, env.client, http.MethodGet, tokB.URL, nil)
		if resp.StatusCode != http.StatusOK || !bytes.Equal(body, patternBytes(0, sizeB)) {
			t.Fatalf("B GET after A was revoked: status=%d len=%d, want 200/%d matching bytes", resp.StatusCode, len(body), sizeB)
		}
		wantHeader(t, resp.Header, "Content-Length", strconv.Itoa(sizeB))
		waitFor(t, 2*time.Second, "B normal reader closed", func() bool {
			opens, closes, active := fsB.counts()
			return opens == 2 && closes == 2 && active == 0
		})
		if opens, closes, active := fsA.counts(); opens != 1 || closes != 1 || active != 0 {
			t.Fatalf("fsA after 404: opens=%d closes=%d active=%d, want 1/1/0", opens, closes, active)
		}
		if rec.count() != 0 {
			t.Fatalf("error handler called: %+v", rec.snapshot())
		}
	})

	t.Run("Close cancels every blocked write", func(t *testing.T) {
		const size = 1 << 20
		fsA := &fakeFS{size: size}
		env := newTestEnv(t, fsA, "/videos/a.mp4")
		tokA := env.tok
		fsB := &fakeFS{size: 512}
		tokB := env.activate(t, fsB, "/videos/b.mp4")
		rec := &errorRecorder{}
		env.svc.SetErrorHandler(rec.handle)
		handler := env.svc.Handler()

		wa := newBlockingResponseWriter()
		wb := newBlockingResponseWriter()
		defer wa.expire()
		defer wb.expire()
		doneA := runHandler(handler, tokA, wa)
		doneB := runHandler(handler, tokB, wb)
		waitForSignal(t, wa.started, "A blocked body write")
		waitForSignal(t, wb.started, "B blocked body write")

		closeDone := make(chan error, 1)
		go func() { closeDone <- env.svc.Close() }()
		if err := receiveWithin(t, closeDone, "Close with blocked body writes"); err != nil {
			t.Fatalf("Close: %v", err)
		}
		for i, done := range []<-chan handlerResult{doneA, doneB} {
			out := receiveWithin(t, done, "blocked-write handler after Close")
			if out.panicked != http.ErrAbortHandler {
				t.Fatalf("blocked-write handler #%d after Close panicked with %v, want http.ErrAbortHandler", i, out.panicked)
			}
		}
		for name, fs := range map[string]*fakeFS{"A": fsA, "B": fsB} {
			waitFor(t, 2*time.Second, name+" reader closed by Close", func() bool {
				opens, closes, active := fs.counts()
				return opens == 1 && closes == 1 && active == 0
			})
		}
		if rec.count() != 0 {
			t.Fatalf("error handler called on Close: %+v", rec.snapshot())
		}
		for i, tok := range []Token{tokA, tokB} {
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, httptest.NewRequest(http.MethodGet, tok.URL, nil))
			if recorder.Code != http.StatusNotFound {
				t.Fatalf("token #%d after Close: code = %d, want 404", i, recorder.Code)
			}
		}
		if _, err := env.svc.Activate(fsA, "/x.mp4", 10); !errors.Is(err, ErrClosed) {
			t.Fatalf("Activate after Close = %v, want ErrClosed", err)
		}
		if err := env.svc.Close(); err != nil {
			t.Fatalf("second Close: %v", err)
		}
	})
}

func TestRevokeUnblocksRealLoopbackBodyWrite(t *testing.T) {
	const size = 1 << 30 // 1 GiB virtual file; the client never drains it.
	fsA := &fakeFS{size: size}
	svc, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ts := httptest.NewUnstartedServer(svc.Handler())
	connClosed := make(chan struct{})
	var closeOnce sync.Once
	ts.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateClosed {
			closeOnce.Do(func() { close(connClosed) })
		}
	}
	ts.Start()
	t.Cleanup(ts.Close)
	t.Cleanup(func() {
		if err := svc.Close(); err != nil {
			t.Errorf("svc.Close: %v", err)
		}
	})
	svc.baseURL = ts.URL

	tokA, err := svc.Activate(fsA, "/videos/a.mp4", size)
	if err != nil {
		t.Fatalf("Activate A: %v", err)
	}
	fsB := &fakeFS{size: 256}
	tokB, err := svc.Activate(fsB, "/videos/b.mp4", fsB.size)
	if err != nil {
		t.Fatalf("Activate B: %v", err)
	}
	rec := &errorRecorder{}
	svc.SetErrorHandler(rec.handle)

	raw, err := net.DialTimeout("tcp4", ts.Listener.Addr().String(), 2*time.Second)
	if err != nil {
		t.Fatalf("dial real loopback server: %v", err)
	}
	defer raw.Close()
	host := ts.Listener.Addr().String()
	request := fmt.Sprintf("GET /v/%s HTTP/1.1\r\nHost: %s\r\nConnection: close\r\n\r\n", tokA.ID, host)
	if _, err := io.WriteString(raw, request); err != nil {
		t.Fatalf("write raw GET: %v", err)
	}

	// Do not read from raw. Wait until ReadAt stops making progress, which
	// means ServeContent has filled the loopback buffers and is blocked in
	// ResponseWriter.Write.
	deadline := time.Now().Add(5 * time.Second)
	var lastRead int64
	stableSince := time.Now()
	for {
		snaps := fsA.readerSnaps()
		if len(snaps) == 1 {
			if n := snaps[0].TotalRead; n != lastRead {
				lastRead = n
				stableSince = time.Now()
			}
		}
		if lastRead > 0 && time.Since(stableSince) >= 100*time.Millisecond {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("server did not reach a blocked body write (read %d of %d bytes, readers=%d)", lastRead, size, len(snaps))
		}
		time.Sleep(5 * time.Millisecond)
	}
	if lastRead >= size {
		t.Fatalf("server read the entire %d-byte file despite an unread loopback client", size)
	}
	select {
	case <-connClosed:
		t.Fatal("real loopback connection closed before Revoke; response was not blocked")
	default:
	}

	svc.Revoke(tokA.ID)
	select {
	case <-connClosed:
	case <-time.After(5 * time.Second):
		t.Fatalf("real loopback connection stayed blocked after Revoke (server had read %d bytes)", lastRead)
	}
	waitFor(t, 2*time.Second, "A reader closed after real blocked write", func() bool {
		opens, closes, active := fsA.counts()
		return opens == 1 && closes == 1 && active == 0
	})
	if rec.count() != 0 {
		t.Fatalf("error handler called for revoked blocked write: %+v", rec.snapshot())
	}

	client := &http.Client{Timeout: 10 * time.Second}
	resp, _ := doRequest(t, client, http.MethodGet, tokA.URL, nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("A after real blocked-write revocation: status = %d, want 404", resp.StatusCode)
	}
	resp, body := doRequest(t, client, http.MethodGet, tokB.URL, nil)
	if resp.StatusCode != http.StatusOK || !bytes.Equal(body, patternBytes(0, 256)) {
		t.Fatalf("B after revoking A's real blocked write: status=%d len=%d, want 200/256 matching bytes", resp.StatusCode, len(body))
	}
	waitFor(t, 2*time.Second, "B reader closed", func() bool {
		opens, closes, active := fsB.counts()
		return opens == 1 && closes == 1 && active == 0
	})
	if rec.count() != 0 {
		t.Fatalf("error handler called: %+v", rec.snapshot())
	}
}
