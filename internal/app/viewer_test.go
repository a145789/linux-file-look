package app

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"linux-file-look/internal/preview"
	"linux-file-look/internal/remote"
	"linux-file-look/internal/thumbhelper"
)

type viewerOpenCall struct {
	v       *Viewer
	created bool
}

type viewerFixture struct {
	env      *testEnv
	a        *App
	fsys     *fakeFS
	home     string
	videoA   string
	videoB   string
	note     string
	videoAD  []byte
	videoBD  []byte
	noteData []byte
}

// newViewerFixture builds and connects an app with two videos and a text file
// in the remote home directory.
func newViewerFixture(t *testing.T) *viewerFixture {
	t.Helper()
	home := "/home/alice"
	mod := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	videoA := home + "/first.mp4"
	videoB := home + "/second.mkv"
	note := home + "/note.txt"
	videoAD := []byte("AAAAAAAAAAAAAAAA-video-one")
	videoBD := []byte("BBBBBBBBBBBBBBBB-video-two")
	noteData := []byte("plain note body")
	fsys := newFakeFS(home)
	fsys.setFile(videoA, videoAD)
	fsys.setFile(videoB, videoBD)
	fsys.setFile(note, noteData)
	fsys.setDir(home,
		fileEntry(videoA, videoAD, mod),
		fileEntry(videoB, videoBD, mod),
		fileEntry(note, noteData, mod),
	)
	env := newTestEnv(t, fsys)
	env.connectOK()
	return &viewerFixture{
		env: env, a: env.app, fsys: fsys, home: home,
		videoA: videoA, videoB: videoB, note: note,
		videoAD: videoAD, videoBD: videoBD, noteData: noteData,
	}
}

func TestSelectionChangesNeverOpenOrRefreshViewers(t *testing.T) {
	f := newViewerFixture(t)
	a := f.a
	linkPath := f.home + "/link.txt"
	fifoPath := f.home + "/fifo"
	f.fsys.setDir(f.home,
		fileEntry(f.videoA, f.videoAD, time.Time{}),
		fileEntry(f.videoB, f.videoBD, time.Time{}),
		fileEntry(f.note, f.noteData, time.Time{}),
		symlinkEntry(linkPath, time.Time{}),
		remote.Entry{Path: fifoPath, Name: "fifo", Mode: fs.ModeNamedPipe | 0o600, Type: "other"},
	)
	a.Refresh()
	f.env.pumpUntil("selection fixture listing ready", func() bool {
		return a.NavPhase.Peek() == NavReady && len(a.Entries.Peek()) == 5
	})

	// Selecting anything (one file, several, directory, symlink, fifo or
	// nothing) never opens a viewer, reads a file or schedules a timer.
	selections := []struct {
		name string
		keys []string
	}{
		{"single ordinary file", []string{f.note}},
		{"two files", []string{f.videoA, f.note}},
		{"directory", []string{f.home}},
		{"symlink", []string{linkPath}},
		{"special fifo", []string{fifoPath}},
		{"empty selection", nil},
	}
	for _, tc := range selections {
		a.Selected.Replace(tc.keys...)
		a.SelectionChanged(tc.keys)
		f.env.sched.advance(500 * time.Millisecond)
		if got := len(a.Viewers()); got != 0 {
			t.Fatalf("%s: selection opened %d viewer(s): %v", tc.name, got, a.Viewers())
		}
		if got := f.fsys.openCallSnapshot(); len(got) != 0 {
			t.Fatalf("%s: selection triggered Open: %v", tc.name, got)
		}
		if got := f.env.sched.activeTimers(); got != 0 {
			t.Fatalf("%s: selection scheduled %d timer(s)", tc.name, got)
		}
		if tc.keys != nil && a.ViewerForPath(tc.keys[0]) != nil {
			t.Fatalf("%s: ViewerForPath found a viewer for selected %q", tc.name, tc.keys[0])
		}
	}

	// Selection changes also leave an already-open viewer alone. In
	// particular, moving or clearing the selection never revokes its token.
	a.Selected.Replace(f.note)
	a.SelectionChanged([]string{f.note})
	v := f.env.activateViewer(f.videoA)
	ready := f.env.waitViewer("video viewer", v, PreviewReady)
	videoURL, token := ready.VideoURL, ready.Token
	if videoURL == "" || token == "" {
		t.Fatalf("video viewer not ready: %+v", ready)
	}
	for _, tc := range selections {
		a.Selected.Replace(tc.keys...)
		a.SelectionChanged(tc.keys)
		f.env.sched.advance(500 * time.Millisecond)
		if got := a.Viewers(); len(got) != 1 || got[0] != v || a.ViewerForPath(f.videoA) != v {
			t.Fatalf("%s: selection changed open viewers: %v", tc.name, got)
		}
		if v.closed || v.token != token {
			t.Fatalf("%s: selection closed viewer or changed token: closed=%v token=%q", tc.name, v.closed, v.token)
		}
		if p := v.Preview.Peek(); p == nil || p.Phase != PreviewReady || p.Kind != PreviewVideo || p.Token != token || p.VideoURL != videoURL {
			t.Fatalf("%s: selection changed viewer preview: %+v", tc.name, p)
		}
	}
	if status, body := httpGetOK(t, videoURL); status != 200 || string(body) != string(f.videoAD) {
		t.Fatalf("video GET after selection churn = (%d,%q), want 200 with video bytes", status, body)
	}
	f.env.pumpUntil("video reader closed", func() bool { return f.fsys.allReadersClosed() })
	if f.fsys.openCount(f.note) != 0 || f.fsys.openCount(f.videoB) != 0 {
		t.Fatalf("selection churn read files: note=%d videoB=%d opens", f.fsys.openCount(f.note), f.fsys.openCount(f.videoB))
	}
}

func TestOpenViewerDeduplicatesByPathAndHooks(t *testing.T) {
	home := "/home/alice"
	mod := time.Date(2026, 12, 3, 9, 0, 0, 0, time.UTC)
	notePath := home + "/note.txt"
	otherPath := home + "/other.txt"
	noteData := []byte("note body")
	otherData := []byte("other body")
	fsys := newFakeFS(home)
	fsys.setFile(notePath, noteData)
	fsys.setFile(otherPath, otherData)
	fsys.setDir(home,
		fileEntry(notePath, noteData, mod),
		fileEntry(otherPath, otherData, mod),
	)
	env := newTestEnv(t, fsys)
	a := env.app
	env.connectOK()

	var opened []viewerOpenCall
	var closed []*Viewer
	a.SetViewerHooks(
		func(v *Viewer, created bool) { opened = append(opened, viewerOpenCall{v, created}) },
		func(v *Viewer) { closed = append(closed, v) },
	)
	openAndWait := func(entry remote.Entry, path string) *Viewer {
		t.Helper()
		if v := a.OpenViewer(entry); v != nil {
			return v
		}
		env.pumpUntil("viewer for "+path+" after text preflight", func() bool { return a.ViewerForPath(path) != nil })
		return a.ViewerForPath(path)
	}

	noteEntry := env.entryAt(notePath)
	otherEntry := env.entryAt(otherPath)

	v1 := openAndWait(noteEntry, notePath)
	if v1 == nil {
		t.Fatal("OpenViewer(note.txt) did not create a viewer while connected")
	}
	if len(opened) != 1 || opened[0].v != v1 || !opened[0].created {
		t.Fatalf("hook after first open = %+v, want (v1, created=true)", opened)
	}
	if a.ViewerForPath(notePath) != v1 || len(a.Viewers()) != 1 || a.Viewers()[0] != v1 {
		t.Fatalf("registry after first open: path=%v viewers=%v", a.ViewerForPath(notePath), a.Viewers())
	}
	if got := v1.Entry(); got.Path != notePath || got.Name != "note.txt" || !v1.CanDownload() || v1.closed || v1.ID == "" {
		t.Fatalf("viewer v1 state: entry=%+v CanDownload=%v closed=%v id=%q", got, v1.CanDownload(), v1.closed, v1.ID)
	}
	m := env.waitViewer("first note viewer", v1, PreviewReady)
	if m.Kind != PreviewText || m.Name != "note.txt" || m.Text != string(noteData) || v1.token != "" {
		t.Fatalf("first note viewer preview = %+v token=%q", m, v1.token)
	}
	if got := fsys.openCount(notePath); got != 1 {
		t.Fatalf("Open(note) count after first viewer = %d, want 1", got)
	}

	// Same path again returns the same instance, reports created=false and
	// does not start another read.
	again := a.OpenViewer(noteEntry)
	if again != v1 {
		t.Fatalf("second OpenViewer(same path) = %p, want existing %p", again, v1)
	}
	if len(opened) != 2 || opened[1].v != v1 || opened[1].created {
		t.Fatalf("hook after second open = %+v, want (v1, created=false)", opened[1])
	}
	if len(a.Viewers()) != 1 || fsys.openCount(notePath) != 1 {
		t.Fatalf("deduplicated open changed state: viewers=%d opens=%d", len(a.Viewers()), fsys.openCount(notePath))
	}
	if p := v1.Preview.Peek(); p == nil || p.Phase != PreviewReady || p.Text != string(noteData) {
		t.Fatalf("deduplicated open disturbed preview: %+v", p)
	}

	// Activating the same file in a tab focuses the same viewer as well.
	a.ActivateEntry(noteEntry)
	if a.ViewerForPath(notePath) != v1 {
		t.Fatal("ActivateEntry on an already open path did not keep the viewer")
	}
	if len(opened) != 3 || opened[2].v != v1 || opened[2].created {
		t.Fatalf("hook after activation of open path = %+v, want (v1, created=false)", opened[2])
	}
	if got := selectedPaths(a); !reflect.DeepEqual(got, []string{notePath}) {
		t.Fatalf("activation selection = %v, want [%s]", got, notePath)
	}
	if fsys.openCount(notePath) != 1 {
		t.Fatalf("activating an open file re-read it: opens=%d", fsys.openCount(notePath))
	}

	// A different path gets a new viewer and created=true.
	v2 := openAndWait(otherEntry, otherPath)
	if v2 == nil || v2 == v1 || v2.ID == "" || v2.ID == v1.ID {
		t.Fatalf("OpenViewer(other.txt) = %p (v1=%p), want a new instance", v2, v1)
	}
	if len(opened) != 4 || opened[3].v != v2 || !opened[3].created {
		t.Fatalf("hook after opening other path = %+v, want (v2, created=true)", opened[3])
	}
	if got := a.Viewers(); len(got) != 2 || got[0] != v1 || got[1] != v2 {
		t.Fatalf("Viewers() = %v, want [v1 v2]", got)
	}
	if a.ViewerForPath(otherPath) != v2 || !v2.CanDownload() {
		t.Fatalf("v2 registry/CanDownload: path=%v CanDownload=%v", a.ViewerForPath(otherPath), v2.CanDownload())
	}
	m2 := env.waitViewer("other text viewer", v2, PreviewReady)
	if m2.Kind != PreviewText || m2.Name != "other.txt" || m2.Text != string(otherData) {
		t.Fatalf("other viewer preview = %+v", m2)
	}
	if got := a.OpenViewer(otherEntry); got != v2 {
		t.Fatalf("second OpenViewer(other.txt) = %p, want %p", got, v2)
	}
	if len(opened) != 5 || opened[4].v != v2 || opened[4].created {
		t.Fatalf("hook after reopening other path = %+v, want (v2, created=false)", opened[4])
	}

	// Close notifies the hook once and is idempotent.
	v1.Close()
	if !v1.closed || len(closed) != 1 || closed[0] != v1 {
		t.Fatalf("close hook calls = %v, want exactly [v1]; v1.closed=%v", closed, v1.closed)
	}
	if a.ViewerForPath(notePath) != nil || a.ViewerForPath(otherPath) != v2 || len(a.Viewers()) != 1 {
		t.Fatalf("registry after closing v1: note=%v other=%v viewers=%v", a.ViewerForPath(notePath), a.ViewerForPath(otherPath), a.Viewers())
	}
	v1.Close()
	if len(closed) != 1 {
		t.Fatalf("idempotent Close notified again: %v", closed)
	}

	// Reopening the closed path creates a new instance and calls the hook with
	// created=true; the old instance stays closed.
	v3 := openAndWait(noteEntry, notePath)
	if v3 == nil || v3 == v1 || v3 == v2 || v3.ID == v1.ID || v3.ID == v2.ID {
		t.Fatalf("reopened note viewer = %p (v1=%p v2=%p), want new instance", v3, v1, v2)
	}
	if len(opened) != 6 || opened[5].v != v3 || !opened[5].created {
		t.Fatalf("hook after reopening note.txt = %+v, want (v3, created=true)", opened[5])
	}
	if a.ViewerForPath(notePath) != v3 || len(a.Viewers()) != 2 || a.Viewers()[0] != v2 || a.Viewers()[1] != v3 {
		t.Fatalf("registry after reopening note: path=%v viewers=%v", a.ViewerForPath(notePath), a.Viewers())
	}
	if !v1.closed || v3.closed || v2.closed {
		t.Fatalf("closed flags: v1=%v v2=%v v3=%v, want true/false/false", v1.closed, v2.closed, v3.closed)
	}
	m3 := env.waitViewer("reopened note viewer", v3, PreviewReady)
	if m3.Kind != PreviewText || m3.Text != string(noteData) || fsys.openCount(notePath) != 2 {
		t.Fatalf("reopened viewer preview=%+v opens=%d (want text, 2)", m3, fsys.openCount(notePath))
	}

	// Empty paths are ignored and never reach the hook or registry.
	beforeOpened := len(opened)
	if got := a.OpenViewer(remote.Entry{}); got != nil {
		t.Fatalf("OpenViewer(empty entry) = %v, want nil", got)
	}
	if got := a.OpenViewer(remote.Entry{Name: "nameless.txt"}); got != nil {
		t.Fatalf("OpenViewer(empty path) = %v, want nil", got)
	}
	if len(opened) != beforeOpened || len(a.Viewers()) != 2 {
		t.Fatalf("empty-path OpenViewer changed state: opened=%d viewers=%d", len(opened), len(a.Viewers()))
	}

	// Disconnected apps refuse to open viewers.
	disc := newTestEnv(t, nil)
	if got := disc.app.OpenViewer(remote.Entry{Path: "/home/tester/x.txt", Name: "x.txt"}); got != nil {
		t.Fatalf("OpenViewer while disconnected = %v, want nil", got)
	}
	if len(disc.app.Viewers()) != 0 {
		t.Fatalf("disconnected OpenViewer registered viewers: %v", disc.app.Viewers())
	}

	// Shutdown closes all remaining viewers through the hook and refuses new
	// ones; closing afterwards is a harmless no-op.
	a.Shutdown()
	if got := len(a.Viewers()); got != 0 {
		t.Fatalf("viewers after Shutdown = %d, want 0", got)
	}
	closedCount := map[*Viewer]int{}
	for _, v := range closed {
		closedCount[v]++
	}
	if !v2.closed || !v3.closed || closedCount[v2] != 1 || closedCount[v3] != 1 || closedCount[v1] != 1 {
		t.Fatalf("closed calls after Shutdown = %v (v1=%d v2=%d v3=%d)", closed, closedCount[v1], closedCount[v2], closedCount[v3])
	}
	if got := a.OpenViewer(noteEntry); got != nil {
		t.Fatalf("OpenViewer after Shutdown = %v, want nil", got)
	}
	v2.Close()
	v3.Close()
	if len(closed) != 3 {
		t.Fatalf("Close after Shutdown notified again: %v", closed)
	}

	// nil hooks are safe for opening and closing.
	quiet := newTestEnv(t, nil)
	qHome := "/home/tester"
	quiet.fsys.setFile(qHome+"/quiet.txt", []byte("quiet"))
	quiet.fsys.setDir(qHome, fileEntry(qHome+"/quiet.txt", []byte("quiet"), time.Now()))
	quiet.connectOK()
	quiet.app.SetViewerHooks(nil, nil)
	qv := quiet.app.OpenViewer(quiet.entryAt(qHome + "/quiet.txt"))
	if qv == nil {
		quiet.pumpUntil("quiet text viewer after preflight", func() bool {
			return quiet.app.ViewerForPath(qHome+"/quiet.txt") != nil
		})
		qv = quiet.app.ViewerForPath(qHome + "/quiet.txt")
	}
	if qv == nil {
		t.Fatal("OpenViewer with nil hooks did not create a viewer")
	}
	quiet.waitViewer("quiet viewer with nil hooks", qv, PreviewReady)
	qv.Close()
	if len(quiet.app.Viewers()) != 0 || !qv.closed {
		t.Fatalf("quiet viewer after Close: viewers=%v closed=%v", quiet.app.Viewers(), qv.closed)
	}
}

func TestMultipleVideoViewersKeepIndependentTokensAndRouting(t *testing.T) {
	f := newViewerFixture(t)
	home := f.home
	mod := time.Date(2026, 12, 4, 9, 0, 0, 0, time.UTC)
	brokenPath := home + "/broken.mp4"
	brokenData := []byte("CCCCCCCCCCCCCCCC-broken-video")
	f.fsys.setFile(brokenPath, brokenData)
	f.fsys.setDir(home,
		fileEntry(f.videoA, f.videoAD, mod),
		fileEntry(f.videoB, f.videoBD, mod),
		fileEntry(f.note, f.noteData, mod),
		fileEntry(brokenPath, brokenData, mod),
	)
	f.fsys.setOpenError(brokenPath, remote.Wrap(remote.KindPermission, "open", fs.ErrPermission))
	f.a.Refresh()
	f.env.pumpUntil("multi-video fixture listing ready", func() bool {
		return f.a.NavPhase.Peek() == NavReady && len(f.a.Entries.Peek()) == 4
	})

	vA := f.env.activateViewer(f.videoA)
	if vA == nil || !vA.CanDownload() {
		t.Fatalf("first video viewer = %v", vA)
	}
	mA := f.env.waitViewer("first video viewer", vA, PreviewReady)
	vB := f.env.activateViewer(f.videoB)
	if vB == nil || vB == vA || !vB.CanDownload() {
		t.Fatalf("second video viewer = %v (first %v)", vB, vA)
	}
	mB := f.env.waitViewer("second video viewer", vB, PreviewReady)
	if mA.Kind != PreviewVideo || mA.Name != "first.mp4" || mA.TypeLabel != "MP4" || mA.Size != int64(len(f.videoAD)) || mA.Token == "" || mA.VideoURL == "" || mA.CanRetry {
		t.Fatalf("first video preview = %+v", mA)
	}
	if mB.Kind != PreviewVideo || mB.Name != "second.mkv" || mB.TypeLabel != "MKV" || mB.Size != int64(len(f.videoBD)) || mB.Token == "" || mB.VideoURL == "" || mB.CanRetry {
		t.Fatalf("second video preview = %+v", mB)
	}
	tokenA, urlA := mA.Token, mA.VideoURL
	tokenB, urlB := mB.Token, mB.VideoURL
	if tokenA == tokenB || urlA == urlB {
		t.Fatalf("two video viewers share token/url: %q/%q vs %q/%q", tokenA, urlA, tokenB, urlB)
	}
	if len(tokenA) < 32 || len(tokenB) < 32 {
		t.Fatalf("tokens too short: %q (%d) %q (%d)", tokenA, len(tokenA), tokenB, len(tokenB))
	}
	for name, tc := range map[string]struct{ token, rawurl, leak string }{
		"first":  {tokenA, urlA, "first.mp4"},
		"second": {tokenB, urlB, "second.mkv"},
	} {
		parsed, err := url.Parse(tc.rawurl)
		if err != nil {
			t.Fatalf("%s video URL parse: %v", name, err)
		}
		if parsed.Scheme != "http" || parsed.Hostname() != "127.0.0.1" || parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" || parsed.Path != "/v/"+tc.token {
			t.Fatalf("%s video URL = %q parsed=%+v, want http://127.0.0.1:<port>/v/<token>", name, tc.rawurl, parsed)
		}
		if strings.Contains(tc.rawurl, tc.leak) || strings.Contains(tc.rawurl, "alice") || strings.Contains(tc.rawurl, "/home") {
			t.Fatalf("%s video URL leaks remote path/name: %q", name, tc.rawurl)
		}
	}
	if f.a.ViewerForPath(f.videoA) != vA || f.a.ViewerForPath(f.videoB) != vB {
		t.Fatalf("viewer path registry: first=%v second=%v", f.a.ViewerForPath(f.videoA), f.a.ViewerForPath(f.videoB))
	}
	if got := f.a.Viewers(); len(got) != 2 || got[0] != vA || got[1] != vB {
		t.Fatalf("Viewers() = %v, want [vA vB]", got)
	}

	// Both tokens are live at the same time and each URL serves its own bytes.
	if status, body := httpGetOK(t, urlA); status != 200 || string(body) != string(f.videoAD) {
		t.Fatalf("GET first video = (%d,%q), want 200 with first bytes", status, body)
	}
	if status, body := httpGetOK(t, urlB); status != 200 || string(body) != string(f.videoBD) {
		t.Fatalf("GET second video = (%d,%q), want 200 with second bytes", status, body)
	}
	if status, body := httpGetOK(t, urlA); status != 200 || string(body) != string(f.videoAD) {
		t.Fatalf("second GET first video after sibling GET = (%d,%q), want 200 with first bytes", status, body)
	}
	f.env.pumpUntil("both video readers closed", func() bool { return f.fsys.allReadersClosed() })

	// A video token presented to the wrong viewer is ignored.
	vA.PlaybackFailed(tokenB, errors.New("foreign token"))
	vA.PlaybackFailed("stale-"+tokenA, errors.New("stale token"))
	if p := vA.Preview.Peek(); p == nil || p.Phase != PreviewReady || p.Token != tokenA || p.VideoURL != urlA {
		t.Fatalf("foreign/stale token changed vA: %+v", p)
	}
	if p := vB.Preview.Peek(); p == nil || p.Phase != PreviewReady || p.Token != tokenB || p.VideoURL != urlB {
		t.Fatalf("foreign/stale token changed vB: %+v", p)
	}
	if vA.token != tokenA || vB.token != tokenB {
		t.Fatalf("foreign/stale token changed private tokens: vA=%q vB=%q", vA.token, vB.token)
	}
	if status, body := httpGetOK(t, urlB); status != 200 || string(body) != string(f.videoBD) {
		t.Fatalf("GET second video after foreign token on vA = (%d,%q), want 200", status, body)
	}
	f.env.pumpUntil("second video reader closed", func() bool { return f.fsys.allReadersClosed() })

	// A real failure on vA revokes only tokenA; vB keeps serving its bytes.
	vA.PlaybackFailed(tokenA, errors.New("no decoder"))
	pA := vA.Preview.Peek()
	if pA == nil || pA.Phase != PreviewError || pA.Kind != PreviewVideo || pA.Message != "无法播放此视频（可能缺少系统解码器）" || pA.Token != "" || pA.VideoURL != "" || pA.CanRetry || !pA.CanDownload || pA.Name != "first.mp4" {
		t.Fatalf("vA after playback failure = %+v", pA)
	}
	if vA.token != "" {
		t.Fatalf("vA token=%q after playback failure, want revoked", vA.token)
	}
	if status, _ := httpGetOK(t, urlA); status != 404 {
		t.Fatalf("failed vA token status=%d, want 404", status)
	}
	if p := vB.Preview.Peek(); p == nil || p.Phase != PreviewReady || p.Token != tokenB || p.VideoURL != urlB || p.CanRetry || !p.CanDownload {
		t.Fatalf("vB changed by vA playback failure: %+v", p)
	}
	if vB.token != tokenB || vB.closed {
		t.Fatalf("vB private state after vA failure: token=%q closed=%v", vB.token, vB.closed)
	}
	if status, body := httpGetOK(t, urlB); status != 200 || string(body) != string(f.videoBD) {
		t.Fatalf("GET second video after vA playback failure = (%d,%q), want 200 with second bytes", status, body)
	}
	f.env.pumpUntil("second video reader closed after vA failure", func() bool { return f.fsys.allReadersClosed() })
	if got := len(f.a.Viewers()); got != 2 {
		t.Fatalf("viewers after vA playback failure = %d, want 2 (failure does not close windows)", got)
	}

	// A stream-level open error is routed by token to the owning viewer (vC)
	// only; the already failed vA and the live vB are untouched.
	beforeC := len(f.fsys.openCallSnapshot())
	vC := f.env.activateViewer(brokenPath)
	if vC == nil || vC == vA || vC == vB || !vC.CanDownload() {
		t.Fatalf("broken video viewer = %v", vC)
	}
	mC := f.env.waitViewer("broken video viewer before GET", vC, PreviewReady)
	if mC.Kind != PreviewVideo || mC.Token == "" || mC.VideoURL == "" || mC.Token == tokenA || mC.Token == tokenB {
		t.Fatalf("broken video preview = %+v, want distinct fresh video token", mC)
	}
	urlC := mC.VideoURL
	if got := len(f.fsys.openCallSnapshot()) - beforeC; got != 0 {
		t.Fatalf("opening video viewer vC performed %d remote Open(s) before HTTP, want 0", got)
	}
	status, _, err := httpGetResult(urlC)
	if err != nil {
		t.Fatalf("GET vC URL with denied remote open: %v", err)
	}
	if status != 502 {
		t.Fatalf("GET vC URL with denied remote open status=%d, want 502", status)
	}
	pC := f.env.waitViewer("vC playback error from stream callback", vC, PreviewError)
	if pC.Kind != PreviewVideo || pC.Name != "broken.mp4" || pC.Message != "无法播放此视频（可能缺少系统解码器）" || pC.Token != "" || pC.VideoURL != "" || pC.CanRetry || !pC.CanDownload {
		t.Fatalf("vC after stream open error = %+v", pC)
	}
	if vC.token != "" {
		t.Fatalf("vC token=%q after stream error, want revoked", vC.token)
	}
	if status, _ := httpGetOK(t, urlC); status != 404 {
		t.Fatalf("errored vC token status=%d, want 404", status)
	}
	if got := f.fsys.openCount(brokenPath); got != 1 {
		t.Fatalf("remote Open(broken.mp4) count = %d, want 1", got)
	}
	if p := vA.Preview.Peek(); p == nil || p.Phase != PreviewError || p.Message != pA.Message || p.Name != "first.mp4" {
		t.Fatalf("vA changed by vC stream error: %+v", p)
	}
	if p := vB.Preview.Peek(); p == nil || p.Phase != PreviewReady || p.Token != tokenB || p.VideoURL != urlB {
		t.Fatalf("vB changed by vC stream error: %+v", p)
	}
	if vB.token != tokenB || vB.closed || vA.closed || vC.closed {
		t.Fatalf("viewer state after vC stream error: vA.closed=%v vB.closed=%v vC.closed=%v vB.token=%q", vA.closed, vB.closed, vC.closed, vB.token)
	}
	if status, body := httpGetOK(t, urlB); status != 200 || string(body) != string(f.videoBD) {
		t.Fatalf("GET second video after vC stream error = (%d,%q), want 200 with second bytes", status, body)
	}
	f.env.pumpUntil("second video reader closed after vC error", func() bool { return f.fsys.allReadersClosed() })
	if got := len(f.a.Viewers()); got != 3 {
		t.Fatalf("viewers after vC stream error = %d, want 3", got)
	}
	if f.env.app.Phase.Peek() != PhaseConnected || f.a.Banner.Peek() != nil {
		t.Fatalf("non-disconnect stream error changed connection: phase=%v banner=%#v", f.a.Phase.Peek(), f.a.Banner.Peek())
	}

	// Closing vB revokes only tokenB; vA/vC (error state) stay registered.
	vB.Close()
	if !vB.closed || vB.token != "" {
		t.Fatalf("vB after Close: closed=%v token=%q", vB.closed, vB.token)
	}
	if status, _ := httpGetOK(t, urlB); status != 404 {
		t.Fatalf("closed vB token status=%d, want 404", status)
	}
	if status, _ := httpGetOK(t, urlA); status != 404 {
		t.Fatalf("vA token changed by closing vB: status=%d", status)
	}
	if status, _ := httpGetOK(t, urlC); status != 404 {
		t.Fatalf("vC token changed by closing vB: status=%d", status)
	}
	if got := f.a.Viewers(); len(got) != 2 || got[0] != vA || got[1] != vC {
		t.Fatalf("Viewers() after closing vB = %v, want [vA vC]", got)
	}
	if f.a.ViewerForPath(f.videoA) != vA || f.a.ViewerForPath(f.videoB) != nil || f.a.ViewerForPath(brokenPath) != vC {
		t.Fatalf("ViewerForPath after closing vB: first=%v second=%v broken=%v", f.a.ViewerForPath(f.videoA), f.a.ViewerForPath(f.videoB), f.a.ViewerForPath(brokenPath))
	}
	vA.Close()
	vC.Close()
	if len(f.a.Viewers()) != 0 {
		t.Fatalf("viewers remain after closing all: %v", f.a.Viewers())
	}
}

func TestOpenPreviewEntriesSkipsNonPreviewableEntries(t *testing.T) {
	home := "/home/alice"
	mod := time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)
	notePath := home + "/note.txt"
	picPath := home + "/pic.png"
	clipPath := home + "/clip.mp4"
	zipPath := home + "/archive.zip"
	docsPath := home + "/docs"
	linkPath := home + "/link.txt"
	fifoPath := home + "/fifo"

	noteData := []byte("hello preview")
	picData := testPNG(t, 2, 2)
	clipData := []byte("clip-bytes-for-open-preview-entries")
	zipData := []byte("PK\x03\x04 deliberately ASCII known binary extension")
	linkData := []byte("symlink target content must not be opened")
	fsys := newFakeFS(home)
	fsys.setFile(notePath, noteData)
	fsys.setFile(picPath, picData)
	fsys.setFile(clipPath, clipData)
	fsys.setFile(zipPath, zipData)
	fsys.setFile(linkPath, linkData)
	fsys.setDir(home,
		fileEntry(notePath, noteData, mod),
		fileEntry(picPath, picData, mod),
		fileEntry(clipPath, clipData, mod),
		dirEntry(docsPath, mod),
		symlinkEntry(linkPath, mod),
		fileEntry(zipPath, zipData, mod),
		remote.Entry{Path: fifoPath, Name: "fifo", Mode: fs.ModeNamedPipe | 0o600, ModTime: mod, Type: "other"},
	)
	env := newTestEnv(t, fsys)
	a := env.app
	env.connectOK()

	entries := a.Entries.Peek()
	if len(entries) != 7 {
		t.Fatalf("fixture listing = %v, want 7 entries", entryNames(entries))
	}
	previewable := map[string]bool{
		notePath: true,
		picPath:  true,
		clipPath: true,
		docsPath: false,
		linkPath: false,
		zipPath:  false,
		fifoPath: false,
	}
	for _, entry := range entries {
		want, ok := previewable[entry.Path]
		if !ok {
			t.Fatalf("unexpected fixture entry %+v", entry)
		}
		if got := IsPreviewCandidate(entry) && preview.Classify(entry.Name) != preview.KindOther; got != want {
			t.Fatalf("preview candidate (%s, dir=%v symlink=%v mode=%v) = %v, want %v", entry.Name, entry.IsDir, entry.IsSymlink, entry.Mode, got, want)
		}
	}

	var opened []viewerOpenCall
	a.SetViewerHooks(func(v *Viewer, created bool) { opened = append(opened, viewerOpenCall{v, created}) }, nil)

	// Image and video candidates need no content preflight and are returned
	// synchronously. The text candidate is still being sniffed.
	out := a.OpenPreviewEntries(entries)
	if len(out) != 2 {
		t.Fatalf("synchronous OpenPreviewEntries viewers = %d (%v), want 2 (image, video)", len(out), out)
	}
	wantPaths := []string{picPath, clipPath}
	for i, wantPath := range wantPaths {
		v := out[i]
		if v == nil || a.ViewerForPath(wantPath) != v {
			t.Fatalf("viewer %d = %v, want registered for %s", i, v, wantPath)
		}
		if v.Entry().Path != wantPath || !v.CanDownload() || v.closed || v.ID == "" {
			t.Fatalf("viewer %d for %s: entry=%+v CanDownload=%v closed=%v id=%q", i, wantPath, v.Entry(), v.CanDownload(), v.closed, v.ID)
		}
	}
	if got := a.ViewerForPath(notePath); got != nil {
		t.Fatalf("text candidate created a viewer before preflight: %v", got)
	}
	for _, tc := range []struct {
		path string
		ok   bool
	}{
		{docsPath, false}, {linkPath, false}, {zipPath, false}, {fifoPath, false},
	} {
		if got := a.ViewerForPath(tc.path); (got != nil) != tc.ok {
			t.Fatalf("skipped entry %s: ViewerForPath=%v, want nil", tc.path, got)
		}
	}
	if len(opened) != 2 || opened[0].v != out[0] || opened[1].v != out[1] || !opened[0].created || !opened[1].created {
		t.Fatalf("synchronous opened hook calls = %+v, want the image and video as created", opened)
	}

	// The text preflight finishes: its viewer appears once through the hook,
	// and the batch emits a single notice with the skipped-binary count.
	env.pumpUntil("note viewer and batch skip notice", func() bool {
		n := a.Notice.Peek()
		return a.ViewerForPath(notePath) != nil && n != nil
	})
	vNote := a.ViewerForPath(notePath)
	n := a.Notice.Peek()
	if n.Kind != NoticeInfo || n.Title != "已跳过 1 个不支持预览的文件" || n.Description != "其余文件已在新窗口中打开或聚焦。" {
		t.Fatalf("batch skip notice = %#v", n)
	}
	if len(opened) != 3 || opened[2].v != vNote || !opened[2].created {
		t.Fatalf("opened hook after text preflight = %+v, want newly created note viewer last", opened)
	}
	if got := len(a.Viewers()); got != 3 {
		t.Fatalf("open viewers = %d, want 3", got)
	}
	vPic, vClip := out[0], out[1]
	for _, skipped := range []string{docsPath, linkPath, zipPath, fifoPath} {
		if got := fsys.openCount(skipped); got != 0 {
			t.Fatalf("skipped entry %s was opened %d time(s)", skipped, got)
		}
	}

	// Every returned viewer is readable and exposes its content.
	mNote := vNote.Preview.Peek()
	if mNote.Kind != PreviewText || mNote.Name != "note.txt" || mNote.Text != string(noteData) || mNote.Truncated || mNote.Empty || !mNote.CanDownload {
		t.Fatalf("note viewer from OpenPreviewEntries = %+v", mNote)
	}
	mPic := env.waitViewer("image viewer from OpenPreviewEntries", vPic, PreviewReady)
	if mPic.Kind != PreviewImage || mPic.Name != "pic.png" || mPic.Image == nil || mPic.ImageWidth != 2 || mPic.ImageHeight != 2 || !mPic.CanDownload {
		t.Fatalf("image viewer from OpenPreviewEntries = %+v", mPic)
	}
	if w, h := mPic.Image.Size(); w != 2 || h != 2 {
		t.Fatalf("image bitmap size = %dx%d, want 2x2", w, h)
	}
	mClip := env.waitViewer("video viewer from OpenPreviewEntries", vClip, PreviewReady)
	if mClip.Kind != PreviewVideo || mClip.Name != "clip.mp4" || mClip.Token == "" || mClip.VideoURL == "" || !mClip.CanDownload {
		t.Fatalf("video viewer from OpenPreviewEntries = %+v", mClip)
	}
	if got := fsys.openCount(clipPath); got != 0 {
		t.Fatalf("video was opened before HTTP GET: count=%d", got)
	}
	if status, body := httpGetOK(t, mClip.VideoURL); status != 200 || string(body) != string(clipData) {
		t.Fatalf("GET clip from OpenPreviewEntries = (%d,%q), want 200 with clip bytes", status, body)
	}
	env.pumpUntil("readers closed after OpenPreviewEntries GET", func() bool { return fsys.allReadersClosed() })
	if fsys.openCount(notePath) != 1 || fsys.openCount(picPath) != 1 || fsys.openCount(clipPath) != 1 {
		t.Fatalf("unexpected open counts note=%d pic=%d clip=%d, want 1/1/1", fsys.openCount(notePath), fsys.openCount(picPath), fsys.openCount(clipPath))
	}

	// Asking again for the same entries focuses the existing viewers and
	// returns them in listing order without reading anything again. The known
	// binary is skipped again, producing one new notice and no new viewer.
	prevNotice := a.Notice.Peek()
	out2 := a.OpenPreviewEntries(entries)
	if len(out2) != 3 || out2[0] != vNote || out2[1] != vPic || out2[2] != vClip {
		t.Fatalf("second OpenPreviewEntries = %v, want [vNote vPic vClip] (%v)", out2, out)
	}
	if len(opened) != 6 {
		t.Fatalf("opened hook calls after second OpenPreviewEntries = %d, want 6", len(opened))
	}
	for i := 3; i < 6; i++ {
		if opened[i].created || opened[i].v != out2[i-3] {
			t.Fatalf("opened hook call %d = (%v, created=%v), want (%v, created=false)", i, opened[i].v, opened[i].created, out2[i-3])
		}
	}
	if got := a.Notice.Peek(); got == nil || got == prevNotice || got.Seq <= prevNotice.Seq || got.Title != "已跳过 1 个不支持预览的文件" {
		t.Fatalf("second batch notice = %#v, want a fresh skip notice", got)
	}
	if len(a.Viewers()) != 3 || fsys.openCount(notePath) != 1 || fsys.openCount(picPath) != 1 || fsys.openCount(clipPath) != 1 {
		t.Fatalf("second OpenPreviewEntries changed state: viewers=%d opens note/pic/clip=%d/%d/%d", len(a.Viewers()), fsys.openCount(notePath), fsys.openCount(picPath), fsys.openCount(clipPath))
	}
	// A slice containing only a known binary (plus non-file entries) opens
	// nothing and says so in a single notice with the skipped count.
	beforeHooks := len(opened)
	if got := a.OpenPreviewEntries([]remote.Entry{env.entryAt(zipPath), env.entryAt(docsPath), env.entryAt(linkPath), env.entryAt(fifoPath)}); len(got) != 0 {
		t.Fatalf("OpenPreviewEntries(unsupported only) = %v, want none", got)
	}
	allSkipped := a.Notice.Peek()
	if allSkipped == nil || allSkipped.Kind != NoticeInfo || allSkipped.Title != "已跳过 1 个不支持预览的文件" || allSkipped.Description != "所选文件均不支持预览，未打开新窗口。" {
		t.Fatalf("all-unsupported batch notice = %#v", allSkipped)
	}
	if len(a.Viewers()) != 3 || len(opened) != beforeHooks {
		t.Fatalf("non-previewable call changed state: viewers=%d opened=%d", len(a.Viewers()), len(opened))
	}

	// While disconnected nothing opens and no notice is emitted.
	disc := newTestEnv(t, nil)
	disc.app.SetViewerHooks(func(v *Viewer, created bool) {
		t.Fatalf("disconnected OpenPreviewEntries called hook with (%v,%v)", v, created)
	}, nil)
	if got := disc.app.OpenPreviewEntries([]remote.Entry{
		{Path: "/home/tester/note.txt", Name: "note.txt", Mode: 0o644},
		{Path: "/home/tester/clip.mp4", Name: "clip.mp4", Mode: 0o644},
	}); len(got) != 0 || len(disc.app.Viewers()) != 0 {
		t.Fatalf("disconnected OpenPreviewEntries = (%v, viewers=%v), want none", got, disc.app.Viewers())
	}
	if disc.app.Notice.Peek() != nil {
		t.Fatalf("disconnected OpenPreviewEntries emitted notice: %#v", disc.app.Notice.Peek())
	}
}

func TestDisconnectAndShutdownCloseAllViewersAndRevokeTokens(t *testing.T) {
	openThree := func(t *testing.T, f *viewerFixture) (*Viewer, *Viewer, *Viewer, *PreviewModel, *PreviewModel, *PreviewModel) {
		t.Helper()
		vA := f.env.activateViewer(f.videoA)
		vB := f.env.activateViewer(f.videoB)
		vT := f.env.activateViewer(f.note)
		if vA == nil || vB == nil || vT == nil {
			t.Fatalf("activateViewer returned nil: vA=%v vB=%v vT=%v", vA, vB, vT)
		}
		mA := f.env.waitViewer("video A viewer", vA, PreviewReady)
		mB := f.env.waitViewer("video B viewer", vB, PreviewReady)
		mT := f.env.waitViewer("text viewer", vT, PreviewReady)
		if mA.Kind != PreviewVideo || mB.Kind != PreviewVideo || mT.Kind != PreviewText || mT.Text != string(f.noteData) {
			t.Fatalf("viewer previews before disconnect: A=%+v B=%+v T=%+v", mA, mB, mT)
		}
		if len(f.a.Viewers()) != 3 {
			t.Fatalf("open viewers = %d, want 3", len(f.a.Viewers()))
		}
		return vA, vB, vT, mA, mB, mT
	}

	t.Run("Disconnect closes all viewers and revokes all tokens", func(t *testing.T) {
		f := newViewerFixture(t)
		a := f.a
		var closed []*Viewer
		a.SetViewerHooks(nil, func(v *Viewer) { closed = append(closed, v) })
		vA, vB, vT, mA, mB, _ := openThree(t, f)
		tokenA, urlA := mA.Token, mA.VideoURL
		tokenB, urlB := mB.Token, mB.VideoURL
		if status, body := httpGetOK(t, urlA); status != 200 || string(body) != string(f.videoAD) {
			t.Fatalf("GET videoA before Disconnect = (%d,%q), want 200", status, body)
		}
		if status, body := httpGetOK(t, urlB); status != 200 || string(body) != string(f.videoBD) {
			t.Fatalf("GET videoB before Disconnect = (%d,%q), want 200", status, body)
		}
		f.env.pumpUntil("viewer readers closed before Disconnect", func() bool { return f.fsys.allReadersClosed() })

		a.Disconnect()
		if a.Phase.Peek() != PhaseDisconnected || a.ActiveProfile.Peek() != nil {
			t.Fatalf("after Disconnect phase=%v active=%#v", a.Phase.Peek(), a.ActiveProfile.Peek())
		}
		if got := len(a.Viewers()); got != 0 {
			t.Fatalf("viewers after Disconnect = %d (%v), want 0", got, a.Viewers())
		}
		for _, tc := range []struct {
			name string
			path string
			v    *Viewer
		}{
			{"video A", f.videoA, vA},
			{"video B", f.videoB, vB},
			{"text", f.note, vT},
		} {
			if a.ViewerForPath(tc.path) != nil {
				t.Fatalf("%s still in viewerByPath after Disconnect", tc.name)
			}
			if !tc.v.closed || tc.v.token != "" {
				t.Fatalf("%s after Disconnect: closed=%v token=%q", tc.name, tc.v.closed, tc.v.token)
			}
		}
		if len(closed) != 3 {
			t.Fatalf("closed hook calls after Disconnect = %d (%v), want 3", len(closed), closed)
		}
		closedCount := map[*Viewer]int{}
		for _, v := range closed {
			closedCount[v]++
		}
		if closedCount[vA] != 1 || closedCount[vB] != 1 || closedCount[vT] != 1 {
			t.Fatalf("closed hook counts after Disconnect: vA=%d vB=%d vT=%d, want 1 each", closedCount[vA], closedCount[vB], closedCount[vT])
		}
		if status, _ := httpGetOK(t, urlA); status != 404 {
			t.Fatalf("videoA token after Disconnect status=%d, want 404", status)
		}
		if status, _ := httpGetOK(t, urlB); status != 404 {
			t.Fatalf("videoB token after Disconnect status=%d, want 404", status)
		}

		// After a fresh connection, reopening the same path creates a new
		// viewer with a fresh token; old tokens stay revoked and no viewer is
		// restored automatically.
		f.env.submitOK(defaultTestInput())
		f.env.waitConnected("fresh connection after manual Disconnect")
		if got := len(a.Viewers()); got != 0 || a.ViewerForPath(f.videoB) != nil || a.ViewerForPath(f.note) != nil {
			t.Fatalf("fresh connection restored viewers: %v", a.Viewers())
		}
		reopened := f.env.activateViewer(f.videoA)
		if reopened == nil || reopened == vA {
			t.Fatalf("reopened videoA viewer = %v (old %v), want new instance", reopened, vA)
		}
		mNew := f.env.waitViewer("reopened videoA viewer", reopened, PreviewReady)
		if mNew.Kind != PreviewVideo || mNew.Token == "" || mNew.Token == tokenA || mNew.Token == tokenB || mNew.VideoURL == urlA || mNew.VideoURL == urlB {
			t.Fatalf("reopened videoA preview = %+v, want fresh token", mNew)
		}
		if status, _ := httpGetOK(t, urlA); status != 404 {
			t.Fatalf("old videoA token became valid after reconnect: status=%d", status)
		}
		if status, body := httpGetOK(t, mNew.VideoURL); status != 200 || string(body) != string(f.videoAD) {
			t.Fatalf("new videoA GET = (%d,%q), want 200 with video bytes", status, body)
		}
		f.env.pumpUntil("reopened viewer reader closed", func() bool { return f.fsys.allReadersClosed() })
		if got := a.Viewers(); len(got) != 1 || got[0] != reopened || a.ViewerForPath(f.videoA) != reopened {
			t.Fatalf("viewers after reopening one file: %v", got)
		}
		if len(closed) != 3 || !vA.closed || !vB.closed || !vT.closed {
			t.Fatalf("closed hook calls/state changed by reconnect: closed=%d vA=%v vB=%v vT=%v", len(closed), vA.closed, vB.closed, vT.closed)
		}
	})

	t.Run("Shutdown closes all viewers and revokes all tokens", func(t *testing.T) {
		f := newViewerFixture(t)
		a := f.a
		var closed []*Viewer
		a.SetViewerHooks(nil, func(v *Viewer) { closed = append(closed, v) })
		vA, vB, vT, mA, mB, _ := openThree(t, f)
		urlA, tokenA := mA.VideoURL, mA.Token
		urlB, tokenB := mB.VideoURL, mB.Token
		if status, body := httpGetOK(t, urlA); status != 200 || string(body) != string(f.videoAD) {
			t.Fatalf("GET videoA before Shutdown = (%d,%q), want 200", status, body)
		}
		f.env.pumpUntil("viewer readers closed before Shutdown", func() bool { return f.fsys.allReadersClosed() })
		if len(a.Viewers()) != 3 || a.ViewerForPath(f.videoA) != vA || a.ViewerForPath(f.videoB) != vB || a.ViewerForPath(f.note) != vT {
			t.Fatalf("pre-Shutdown registry: viewers=%v", a.Viewers())
		}

		a.Shutdown()
		if !a.closed {
			t.Fatal("Shutdown did not mark the app closed")
		}
		if got := len(a.Viewers()); got != 0 {
			t.Fatalf("viewers after Shutdown = %d (%v), want 0", got, a.Viewers())
		}
		for _, tc := range []struct {
			name string
			path string
			v    *Viewer
		}{
			{"video A", f.videoA, vA},
			{"video B", f.videoB, vB},
			{"text", f.note, vT},
		} {
			if a.ViewerForPath(tc.path) != nil {
				t.Fatalf("%s still in viewerByPath after Shutdown", tc.name)
			}
			if !tc.v.closed || tc.v.token != "" {
				t.Fatalf("%s after Shutdown: closed=%v token=%q", tc.name, tc.v.closed, tc.v.token)
			}
		}
		if len(closed) != 3 {
			t.Fatalf("closed hook calls after Shutdown = %d (%v), want 3", len(closed), closed)
		}
		closedCount := map[*Viewer]int{}
		for _, v := range closed {
			closedCount[v]++
		}
		if closedCount[vA] != 1 || closedCount[vB] != 1 || closedCount[vT] != 1 {
			t.Fatalf("closed hook counts after Shutdown: vA=%d vB=%d vT=%d, want 1 each", closedCount[vA], closedCount[vB], closedCount[vT])
		}
		if _, _, err := httpGetResult(urlA); err == nil {
			t.Fatalf("stream URL for videoA still served after Shutdown: %s", urlA)
		}
		if _, _, err := httpGetResult(urlB); err == nil {
			t.Fatalf("stream URL for videoB still served after Shutdown: %s", urlB)
		}

		// Closed-state guards: no reopening, retrying or playback callbacks.
		if got := a.OpenViewer(remote.Entry{Path: f.videoA, Name: "first.mp4", Size: int64(len(f.videoAD)), Mode: 0o644}); got != nil {
			t.Fatalf("OpenViewer after Shutdown = %v, want nil", got)
		}
		if got := a.OpenPreviewEntries([]remote.Entry{{Path: f.note, Name: "note.txt", Size: int64(len(f.noteData)), Mode: 0o644}}); len(got) != 0 {
			t.Fatalf("OpenPreviewEntries after Shutdown = %v, want none", got)
		}
		vA.Retry()
		vA.PlaybackFailed(tokenA, errors.New("late error"))
		vB.PlaybackFailed(tokenB, errors.New("late error"))
		vB.Retry()
		vA.Close()
		vB.Close()
		vT.Close()
		if p := vA.Preview.Peek(); p == nil || p.Phase != PreviewReady || p.Kind != PreviewVideo || p.Token != tokenA {
			t.Fatalf("closed viewer state changed after Retry/PlaybackFailed/Close: %+v", p)
		}
		if len(closed) != 3 || len(a.Viewers()) != 0 {
			t.Fatalf("post-Shutdown calls changed hook/viewers: closed=%d viewers=%v", len(closed), a.Viewers())
		}
	})
}

// TestViewerCloseDuringInFlightReadIsolatesReopen closes a viewer whose read
// is blocked, reopens the same path as a new viewer and proves the closed
// instance neither receives the late result nor disturbs the reopened one.
func TestViewerCloseDuringInFlightReadIsolatesReopen(t *testing.T) {
	f := newViewerFixture(t)
	a := f.a
	path := f.note

	// Materialize the text viewer through its preflight read first. The
	// blocked read below is an explicit Retry on that existing viewer.
	v1 := f.env.activateViewer(path)
	first := f.env.waitViewer("initial text viewer before blocked retry", v1, PreviewReady)
	if first.Text != string(f.noteData) {
		t.Fatalf("initial text viewer = %+v", first)
	}
	if got := f.fsys.openCount(path); got != 1 {
		t.Fatalf("initial Open(note.txt) count = %d, want 1 (preflight)", got)
	}

	entered := make(chan struct{})
	release := make(chan struct{})
	var enterOnce, releaseOnce sync.Once
	var reads atomic.Int32
	defer closeChannelOnce(release, &releaseOnce)
	f.fsys.setReaderHook(path, func(ctx context.Context, r *fakeReader, p []byte, off int64) (int, error) {
		if reads.Add(1) == 1 {
			closeChannelOnce(entered, &enterOnce)
			<-release // ignore cancellation so only the closed guard can reject it
			return readAtBytes(r.data, p, off)
		}
		return readAtBytes(r.data, p, off)
	})

	v1.Retry()
	f.env.pumpUntil("first viewer read entered", func() bool {
		select {
		case <-entered:
			return true
		default:
			return false
		}
	})
	if p := v1.Preview.Peek(); p == nil || p.Phase != PreviewLoading || p.Name != "note.txt" || p.Kind != PreviewText {
		t.Fatalf("blocked viewer state = %+v", p)
	}
	if len(a.Viewers()) != 1 || a.ViewerForPath(path) != v1 {
		t.Fatalf("blocked viewer registry: viewers=%v path=%v", a.Viewers(), a.ViewerForPath(path))
	}

	v1.Close()
	if !v1.closed || v1.token != "" || v1.cancel != nil {
		t.Fatalf("closed viewer state: closed=%v token=%q cancelNil=%v", v1.closed, v1.token, v1.cancel == nil)
	}
	if got := len(a.Viewers()); got != 0 || a.ViewerForPath(path) != nil {
		t.Fatalf("registry after closing blocked viewer: viewers=%v path=%v", a.Viewers(), a.ViewerForPath(path))
	}

	// Reopen the same path while the closed viewer's read is still blocked.
	v2 := f.env.activateViewer(path)
	if v2 == nil || v2 == v1 || v2.ID == v1.ID {
		t.Fatalf("reopened viewer = %p (closed %p), want new instance", v2, v1)
	}
	m := f.env.waitViewer("reopened viewer ready while old read blocked", v2, PreviewReady)
	if m.Kind != PreviewText || m.Name != "note.txt" || m.Text != string(f.noteData) || m.Truncated || m.Empty {
		t.Fatalf("reopened viewer preview = %+v", m)
	}
	if got := f.fsys.openCount(path); got != 3 {
		t.Fatalf("Open(note.txt) count = %d, want 3 (initial preflight + closed retry + reopened preflight)", got)
	}
	if got := a.Viewers(); len(got) != 1 || got[0] != v2 || a.ViewerForPath(path) != v2 {
		t.Fatalf("registry with reopened viewer: %v", got)
	}

	// Let the closed viewer's old read complete successfully. Its callback is
	// rejected and must leave both viewers and the registry alone.
	postedBefore := f.env.sched.postedCount()
	closeChannelOnce(release, &releaseOnce)
	f.env.waitDrain("late callback from closed viewer", postedBefore+1)
	if p := v1.Preview.Peek(); p != nil && p.Phase == PreviewReady {
		t.Fatalf("closed viewer accepted the late result: %+v", p)
	}
	if p := v1.Preview.Peek(); p == nil || p.Phase != PreviewLoading {
		t.Fatalf("closed viewer preview changed unexpectedly: %+v", p)
	}
	if p := v2.Preview.Peek(); p == nil || p.Phase != PreviewReady || p.Kind != PreviewText || p.Text != string(f.noteData) || p.Name != "note.txt" {
		t.Fatalf("reopened viewer changed by closed viewer's late result: %+v", p)
	}
	if got := a.Viewers(); len(got) != 1 || got[0] != v2 || a.ViewerForPath(path) != v2 {
		t.Fatalf("registry after closed viewer's late callback: %v", got)
	}
	if v1.closed != true || v2.closed {
		t.Fatalf("closed flags after late callback: v1=%v v2=%v", v1.closed, v2.closed)
	}
	if a.Banner.Peek() != nil || a.Phase.Peek() != PhaseConnected {
		t.Fatalf("late callback changed app state: phase=%v banner=%#v", a.Phase.Peek(), a.Banner.Peek())
	}
	if a.Notice.Peek() != nil {
		t.Fatalf("late callback raised a notice: %#v", a.Notice.Peek())
	}
	if !f.fsys.allReadersClosed() {
		t.Fatalf("readers left open after late callback: %v", f.fsys.readerSnapshot())
	}
}

func TestViewerImageSiblingsAndStep(t *testing.T) {
	f := newViewerFixture(t)
	a := f.a
	mod := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	imgA := f.home + "/a.png"
	imgB := f.home + "/b.png"
	pngA := testPNG(t, 8, 8)
	pngB := testPNG(t, 8, 8)
	f.fsys.setFile(imgA, pngA)
	f.fsys.setFile(imgB, pngB)
	eA := fileEntry(imgA, pngA, mod)
	eB := fileEntry(imgB, pngB, mod)
	f.fsys.setDir(f.home, eA, eB, fileEntry(f.note, f.noteData, mod))
	a.Refresh()
	f.env.pumpUntil("dir ready", func() bool { return a.NavPhase.Peek() == NavReady && len(a.Entries.Peek()) == 3 })

	a.ActivateEntry(eA)
	v := a.ViewerForPath(imgA)
	if v == nil {
		t.Fatal("image viewer not created")
	}
	f.env.waitViewer("imgA ready", v, PreviewReady)
	nav := v.ImageNav.Peek()
	if nav.Total != 2 || nav.Index != 0 || nav.HasPrev || !nav.HasNext {
		t.Fatalf("initial ImageNav = %+v", nav)
	}
	if !v.StepImage(1) {
		t.Fatal("StepImage(1) returned false")
	}
	if a.ViewerForPath(imgA) != nil || a.ViewerForPath(imgB) != v {
		t.Fatal("viewerByPath not updated after StepImage")
	}
	f.env.waitViewer("imgB ready", v, PreviewReady)
	nav = v.ImageNav.Peek()
	if nav.Total != 2 || nav.Index != 1 || !nav.HasPrev || nav.HasNext {
		t.Fatalf("second ImageNav = %+v", nav)
	}
	if v.StepImage(1) {
		t.Fatal("StepImage past end should return false")
	}
}

func TestOpenPreviewEntriesForTabAttachesImageSiblings(t *testing.T) {
	f := newViewerFixture(t)
	a := f.a
	mod := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	imgA := f.home + "/a.png"
	imgB := f.home + "/b.png"
	imgC := f.home + "/c.png"
	pngData := testPNG(t, 4, 4)
	f.fsys.setFile(imgA, pngData)
	f.fsys.setFile(imgB, pngData)
	f.fsys.setFile(imgC, pngData)
	eA := fileEntry(imgA, pngData, mod)
	eB := fileEntry(imgB, pngData, mod)
	eC := fileEntry(imgC, pngData, mod)
	eNote := fileEntry(f.note, f.noteData, mod)
	f.fsys.setDir(f.home, eA, eB, eC, eNote)
	a.Refresh()
	f.env.pumpUntil("dir ready", func() bool { return a.NavPhase.Peek() == NavReady && len(a.Entries.Peek()) == 4 })

	tab := a.primaryTab()
	out := a.OpenPreviewEntriesForTab(tab, []remote.Entry{eB, eNote})
	if len(out) != 1 || out[0].Entry().Path != imgB {
		t.Fatalf("OpenPreviewEntriesForTab sync viewers = %v, want [b.png]", out)
	}
	vB := out[0]
	f.env.waitViewer("b.png ready", vB, PreviewReady)
	nav := vB.ImageNav.Peek()
	if nav.Total != 3 || nav.Index != 1 || !nav.HasPrev || !nav.HasNext {
		t.Fatalf("b.png ImageNav = %+v, want {Index:1 Total:3 HasPrev:true HasNext:true}", nav)
	}
	if !vB.StepImage(1) || vB.Entry().Path != imgC {
		t.Fatalf("StepImage(1) did not advance to c.png, got %q", vB.Entry().Path)
	}
	f.env.waitViewer("c.png ready", vB, PreviewReady)
	if nav := vB.ImageNav.Peek(); nav.Total != 3 || nav.Index != 2 || !nav.HasPrev || nav.HasNext {
		t.Fatalf("c.png ImageNav = %+v, want {Index:2 Total:3 HasPrev:true HasNext:false}", nav)
	}
	if !vB.StepImage(-1) || vB.Entry().Path != imgB {
		t.Fatalf("StepImage(-1) did not rewind to b.png, got %q", vB.Entry().Path)
	}

	// Opening multiple images in one batch attaches siblings to each.
	vB.Close()
	outMulti := a.OpenPreviewEntriesForTab(tab, []remote.Entry{eA, eC})
	if len(outMulti) != 2 {
		t.Fatalf("OpenPreviewEntriesForTab multi sync viewers = %d, want 2", len(outMulti))
	}
	if got := outMulti[0].ImageNav.Peek(); got.Total != 3 || got.Index != 0 || got.HasPrev || !got.HasNext {
		t.Fatalf("multi a.png ImageNav = %+v", got)
	}
	if got := outMulti[1].ImageNav.Peek(); got.Total != 3 || got.Index != 2 || !got.HasPrev || got.HasNext {
		t.Fatalf("multi c.png ImageNav = %+v", got)
	}
}

func TestActivateSymlinkImageAttachesSiblingsAndSteps(t *testing.T) {
	f := newViewerFixture(t)
	a := f.a
	mod := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	imgA := f.home + "/a.png"
	linkB := f.home + "/b-link.png"
	imgC := f.home + "/c.png"
	pngData := testPNG(t, 4, 4)
	f.fsys.setFile(imgA, pngData)
	f.fsys.setFile(linkB, pngData)
	f.fsys.setFile(imgC, pngData)
	eA := fileEntry(imgA, pngData, mod)
	eLinkB := symlinkEntry(linkB, mod)
	eC := fileEntry(imgC, pngData, mod)
	f.fsys.setStat(linkB, fileEntry(linkB, pngData, mod))
	f.fsys.setDir(f.home, eA, eLinkB, eC)
	a.Refresh()
	f.env.pumpUntil("dir ready", func() bool { return a.NavPhase.Peek() == NavReady && len(a.Entries.Peek()) == 3 })

	tab := a.primaryTab()
	tab.ActivateEntry(eLinkB)
	f.env.pumpUntil("symlink image viewer opened", func() bool { return a.ViewerForPath(linkB) != nil })
	v := a.ViewerForPath(linkB)
	f.env.waitViewer("b-link.png ready", v, PreviewReady)
	if v.CanDownload() {
		t.Fatal("symlink viewer should not be downloadable")
	}
	nav := v.ImageNav.Peek()
	if nav.Total != 3 || nav.Index != 1 || !nav.HasPrev || !nav.HasNext {
		t.Fatalf("symlink ImageNav = %+v, want {Index:1 Total:3 HasPrev:true HasNext:true}", nav)
	}
	if !v.StepImage(1) || v.Entry().Path != imgC || !v.CanDownload() {
		t.Fatalf("StepImage(1) from symlink failed: path=%q canDownload=%t", v.Entry().Path, v.CanDownload())
	}
	f.env.waitViewer("c.png ready", v, PreviewReady)
	if !v.StepImage(-1) || v.Entry().Path != linkB || v.CanDownload() {
		t.Fatalf("StepImage(-1) back to symlink failed: path=%q canDownload=%t", v.Entry().Path, v.CanDownload())
	}
	v.Close()

	// Descending sort order is respected when inserting the symlink target.
	desc := DefaultSortOrder()
	desc.Descending = true
	tab.SortOrder.Set(desc)
	tab.ActivateEntry(eLinkB)
	f.env.pumpUntil("symlink viewer reopened", func() bool { return a.ViewerForPath(linkB) != nil })
	v = a.ViewerForPath(linkB)
	f.env.waitViewer("b-link.png ready desc", v, PreviewReady)
	if !v.StepImage(1) || v.Entry().Path != imgA {
		t.Fatalf("descending StepImage(1) from b-link.png went to %q, want a.png", v.Entry().Path)
	}
}

func TestOpenViewerAutoDiscoversImageSiblings(t *testing.T) {
	f := newViewerFixture(t)
	a := f.a
	mod := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	imgA := f.home + "/a.png"
	imgB := f.home + "/b.png"
	imgC := f.home + "/c.png"
	otherImg := "/other/solo.png"
	pngData := testPNG(t, 4, 4)
	f.fsys.setFile(imgA, pngData)
	f.fsys.setFile(imgB, pngData)
	f.fsys.setFile(imgC, pngData)
	f.fsys.setFile(otherImg, pngData)
	eA := fileEntry(imgA, pngData, mod)
	eB := fileEntry(imgB, pngData, mod)
	eC := fileEntry(imgC, pngData, mod)
	eOther := fileEntry(otherImg, pngData, mod)
	f.fsys.setDir(f.home, eA, eB, eC)
	a.Refresh()
	f.env.pumpUntil("dir ready", func() bool { return a.NavPhase.Peek() == NavReady && len(a.Entries.Peek()) == 3 })

	vB := a.OpenViewer(eB)
	if vB == nil {
		t.Fatal("OpenViewer(b.png) returned nil")
	}
	f.env.waitViewer("b.png ready", vB, PreviewReady)
	if nav := vB.ImageNav.Peek(); nav.Total != 3 || nav.Index != 1 || !nav.HasPrev || !nav.HasNext {
		t.Fatalf("OpenViewer auto-discovered ImageNav = %+v, want {Index:1 Total:3 HasPrev:true HasNext:true}", nav)
	}
	if !vB.StepImage(1) || vB.Entry().Path != imgC {
		t.Fatalf("StepImage(1) after OpenViewer discovery got %q, want c.png", vB.Entry().Path)
	}

	// An image whose parent directory is not open in any ready tab gets no siblings.
	vOther := a.OpenViewer(eOther)
	if vOther == nil {
		t.Fatal("OpenViewer(solo.png) returned nil")
	}
	f.env.waitViewer("solo.png ready", vOther, PreviewReady)
	if nav := vOther.ImageNav.Peek(); nav.Total != 0 || nav.HasPrev || nav.HasNext {
		t.Fatalf("unmatched dir OpenViewer ImageNav = %+v, want empty", nav)
	}
}

func TestViewerTextTailAndVideoAudioPref(t *testing.T) {
	f := newViewerFixture(t)
	a := f.a
	mod := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	logPath := f.home + "/big.log"
	data := append([]byte(strings.Repeat("H", preview.TextLimit)), []byte("UNIQUE-TAIL-LINE")...)
	f.fsys.setFile(logPath, data)
	e := fileEntry(logPath, data, mod)
	f.fsys.setDir(f.home, e)
	a.Refresh()
	f.env.pumpUntil("log dir ready", func() bool { return a.NavPhase.Peek() == NavReady && len(a.Entries.Peek()) == 1 })

	v := f.env.activateViewer(logPath)
	m := f.env.waitViewer("head ready", v, PreviewReady)
	if !m.Truncated || m.TextTail || strings.Contains(m.Text, "UNIQUE-TAIL-LINE") {
		t.Fatalf("head preview unexpected: truncated=%t tail=%t", m.Truncated, m.TextTail)
	}
	v.SetTextTail(true)
	f.env.pumpUntil("tail ready", func() bool {
		cur := v.Preview.Peek()
		return cur != nil && cur.Phase == PreviewReady && cur.TextTail
	})
	m = v.Preview.Peek()
	if !m.Truncated || !m.TextTail || !strings.HasSuffix(m.Text, "UNIQUE-TAIL-LINE") {
		t.Fatalf("tail preview unexpected: truncated=%t tail=%t", m.Truncated, m.TextTail)
	}

	// Video audio preference persists across calls.
	vol, muted := a.VideoAudioPref()
	if vol != 0.8 || muted {
		t.Fatalf("default video audio pref = (%v, %v), want (0.8, false)", vol, muted)
	}
	a.SetVideoAudioPref(0.35, true)
	vol, muted = a.VideoAudioPref()
	if vol != 0.35 || !muted {
		t.Fatalf("updated video audio pref = (%v, %v), want (0.35, true)", vol, muted)
	}
}

type blockingPreviewSession struct {
	stubPreviewSession
	entered chan struct{}
	release chan struct{}
	ctxErr  atomic.Value
}

func (s *blockingPreviewSession) ImagePreview(ctx context.Context, req thumbhelper.ImagePreviewRequest) (thumbhelper.ImagePreviewResult, error) {
	s.calls++
	s.got = req
	select {
	case <-s.entered:
	default:
		close(s.entered)
	}
	select {
	case <-s.release:
	case <-ctx.Done():
		s.ctxErr.Store(ctx.Err())
		return thumbhelper.ImagePreviewResult{}, ctx.Err()
	}
	return s.res, ctx.Err()
}

func TestCopyImageAsyncHelperJPEGReuseAndCancel(t *testing.T) {
	t.Run("reuses JPEG helper response without SFTP open", func(t *testing.T) {
		f := newViewerFixture(t)
		a := f.a
		img := image.NewRGBA(image.Rect(0, 0, 16, 12))
		for y := 0; y < 12; y++ {
			for x := 0; x < 16; x++ {
				img.SetRGBA(x, y, color.RGBA{R: 120, G: 180, B: 220, A: 255})
			}
		}
		var jpgBuf bytes.Buffer
		if err := jpeg.Encode(&jpgBuf, img, &jpeg.Options{Quality: 90}); err != nil {
			t.Fatalf("jpeg.Encode: %v", err)
		}
		entry := remote.Entry{
			Path: f.home + "/photo.jpg", Name: "photo.jpg",
			Size: int64(jpgBuf.Len()), ModTime: time.Unix(1700000000, 0), Type: "file",
		}
		sess := &stubPreviewSession{
			caps: thumbhelper.CapImagePreview,
			res: thumbhelper.ImagePreviewResult{
				Status: thumbhelper.StatusOK, Format: thumbhelper.FormatJPEG,
				Width: 16, Height: 12, OrigWidth: 16, OrigHeight: 12, Data: jpgBuf.Bytes(),
			},
		}
		a.thumbSession = sess
		a.thumbActive = true
		a.thumbEpoch = 3

		var gotData []byte
		var gotErr error
		done := false
		a.CopyImageAsync(entry, func(data []byte, err error) {
			gotData = data
			gotErr = err
			done = true
		})
		f.env.pumpUntil("CopyImageAsync finished", func() bool { return done })
		if gotErr != nil {
			t.Fatalf("CopyImageAsync err = %v", gotErr)
		}
		if sess.calls != 1 {
			t.Fatalf("helper calls = %d, want 1", sess.calls)
		}
		if opens := f.fsys.openCallSnapshot(); len(opens) != 0 {
			t.Fatalf("JPEG helper reuse opened SFTP: %v", opens)
		}
		decoded, err := png.Decode(bytes.NewReader(gotData))
		if err != nil {
			t.Fatalf("returned bytes are not valid PNG: %v", err)
		}
		if b := decoded.Bounds(); b.Dx() != 16 || b.Dy() != 12 {
			t.Fatalf("PNG bounds = %v, want 16x12", b)
		}
	})

	t.Run("cancel suppresses callback and cancels context", func(t *testing.T) {
		f := newViewerFixture(t)
		a := f.a
		entry := remote.Entry{
			Path: f.home + "/slow.png", Name: "slow.png", Size: 100, ModTime: time.Unix(1, 0), Type: "file",
		}
		sess := &blockingPreviewSession{
			stubPreviewSession: stubPreviewSession{caps: thumbhelper.CapImagePreview},
			entered:            make(chan struct{}),
			release:            make(chan struct{}),
		}
		a.thumbSession = sess
		a.thumbActive = true
		a.thumbEpoch = 5

		called := false
		cancel := a.CopyImageAsync(entry, func([]byte, error) {
			called = true
		})
		f.env.pumpUntil("helper entered", func() bool {
			select {
			case <-sess.entered:
				return true
			default:
				return false
			}
		})
		postedBefore := f.env.sched.postedCount()
		cancel()
		f.env.pumpUntil("helper saw context cancel", func() bool {
			return sess.ctxErr.Load() != nil
		})
		f.env.waitDrain("canceled copy callback", postedBefore+1)
		if called {
			t.Fatalf("CopyImageAsync done callback fired after cancel")
		}
	})
}

func TestRefreshTextUpdatesModTimeAndMode(t *testing.T) {
	f := newViewerFixture(t)
	a := f.a
	oldMod := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	newMod := time.Date(2026, 12, 5, 12, 30, 0, 0, time.UTC)
	notePath := f.home + "/refresh.txt"
	oldData := []byte("old text")
	newData := []byte("new updated text")
	f.fsys.setFile(notePath, oldData)
	e := fileEntry(notePath, oldData, oldMod)
	e.Mode = 0o644
	f.fsys.setDir(f.home, e)
	a.Refresh()
	f.env.pumpUntil("dir ready", func() bool { return a.NavPhase.Peek() == NavReady && len(a.Entries.Peek()) == 1 })

	v := f.env.activateViewer(notePath)
	f.env.waitViewer("initial text ready", v, PreviewReady)

	updated := fileEntry(notePath, newData, newMod)
	updated.Mode = 0o600
	f.fsys.setFile(notePath, newData)
	f.fsys.setStat(notePath, updated)
	f.fsys.setDir(f.home, updated)

	v.RefreshText()
	f.env.pumpUntil("refreshed text ready", func() bool {
		cur := v.Preview.Peek()
		return cur != nil && cur.Phase == PreviewReady && cur.Text == string(newData)
	})
	got := v.Entry()
	if got.Size != int64(len(newData)) || !got.ModTime.Equal(newMod) || got.Mode != 0o600 {
		t.Fatalf("entry after RefreshText = %+v, want size=%d mod=%v mode=0600", got, len(newData), newMod)
	}
}

func TestViewerAudioOpenStreamAndPlaybackFailed(t *testing.T) {
	f := newViewerFixture(t)
	a := f.a
	mod := time.Date(2026, 12, 2, 9, 0, 0, 0, time.UTC)
	audioPath := f.home + "/track.mp3"
	audioData := []byte("ID3\x04\x00\x00\x00\x00\x00\x00FAKE-MP3-AUDIO-DATA")
	f.fsys.setFile(audioPath, audioData)
	e := fileEntry(audioPath, audioData, mod)
	f.fsys.setDir(f.home, e)
	a.Refresh()
	f.env.pumpUntil("audio dir ready", func() bool { return a.NavPhase.Peek() == NavReady && len(a.Entries.Peek()) == 1 })

	var opened []*Viewer
	var closed []*Viewer
	a.SetViewerHooks(func(v *Viewer, created bool) {
		if created {
			opened = append(opened, v)
		}
	}, func(v *Viewer) {
		closed = append(closed, v)
	})

	// Audio opens immediately without text preflight or video probe.
	v := a.OpenViewer(e)
	if v == nil {
		t.Fatal("OpenViewer returned nil for audio entry")
	}
	if len(opened) != 1 || opened[0] != v {
		t.Fatalf("opened hooks = %v, want [%v]", opened, v)
	}
	if v.Kind() != preview.KindAudio {
		t.Fatalf("v.Kind() = %v, want KindAudio", v.Kind())
	}
	m := v.Preview.Peek()
	if m == nil || m.Phase != PreviewReady || m.Kind != PreviewAudio || m.AudioURL == "" || m.Token == "" || m.VideoURL != "" || !m.CanDownload {
		t.Fatalf("audio preview model = %+v", m)
	}
	if v.videoProbeCancel != nil {
		t.Fatalf("audio viewer must not start video probe")
	}
	token, audioURL := m.Token, m.AudioURL

	// Stream URL serves bytes with audio/mpeg Content-Type.
	resp, err := http.Get(audioURL)
	if err != nil {
		t.Fatalf("GET audio URL: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != 200 || string(body) != string(audioData) {
		t.Fatalf("GET audio URL = (%d, %q), want (200, %q)", resp.StatusCode, body, audioData)
	}
	if ct := resp.Header.Get("Content-Type"); ct != "audio/mpeg" {
		t.Fatalf("audio Content-Type = %q, want audio/mpeg", ct)
	}
	f.env.pumpUntil("audio reader closed", func() bool { return f.fsys.allReadersClosed() })

	// Foreign/stale token is ignored.
	v.PlaybackFailed("wrong-token", errors.New("stale"))
	if p := v.Preview.Peek(); p == nil || p.Phase != PreviewReady || p.Token != token {
		t.Fatalf("stale PlaybackFailed changed audio viewer: %+v", p)
	}

	// Matching PlaybackFailed revokes token and publishes audio error state.
	v.PlaybackFailed(token, errors.New("unsupported codec"))
	em := v.Preview.Peek()
	if em == nil || em.Phase != PreviewError || em.Kind != PreviewAudio {
		t.Fatalf("audio error model = %+v", em)
	}
	if em.Message != "无法播放此音频（可能不支持该格式或缺少系统解码器）" {
		t.Fatalf("audio error message = %q", em.Message)
	}
	if em.CanRetry || !em.CanDownload || em.Token != "" || em.AudioURL != "" {
		t.Fatalf("unexpected audio error flags/fields: %+v", em)
	}
	if status, _ := httpGetOK(t, audioURL); status != 404 {
		t.Fatalf("GET revoked audio URL status = %d, want 404", status)
	}

	// Close revokes token and cleans up viewer registration.
	v2 := a.OpenViewer(e)
	if v2 != v {
		t.Fatalf("re-activating open audio viewer returned new instance")
	}
	v.Close()
	if len(closed) != 1 || closed[0] != v || a.ViewerForPath(audioPath) != nil {
		t.Fatalf("viewer close did not clean up: closed=%v path=%v", closed, a.ViewerForPath(audioPath))
	}

	// Reopen and verify Close revokes an active audio token directly.
	v3 := a.OpenViewer(e)
	if v3 == nil || v3 == v {
		t.Fatalf("reopen after close failed: %v", v3)
	}
	m3 := v3.Preview.Peek()
	if m3 == nil || m3.Phase != PreviewReady || m3.AudioURL == "" {
		t.Fatalf("reopened audio preview = %+v", m3)
	}
	url3 := m3.AudioURL
	v3.Close()
	if status, _ := httpGetOK(t, url3); status != 404 {
		t.Fatalf("GET audio URL after Close status = %d, want 404", status)
	}
}
