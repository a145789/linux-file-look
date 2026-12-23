package sftpfs_test

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"log"
	"net/http"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"linux-file-look/internal/app"
	"linux-file-look/internal/remote"
	"linux-file-look/internal/remote/sftpfs"
	"linux-file-look/internal/stream"
)

type testConnector func(ctx context.Context, cfg sftpfs.Config, prompt sftpfs.HostKeyPrompt) (remote.FS, io.Closer, string, error)

func (f testConnector) Connect(ctx context.Context, cfg sftpfs.Config, prompt sftpfs.HostKeyPrompt) (remote.FS, io.Closer, string, error) {
	return f(ctx, cfg, prompt)
}

func dialVFSFixture(t *testing.T, vfs *memVFS) (*testServer, *sftpfs.Client) {
	t.Helper()
	srv := newTestServer(t, vfs)
	khPath := filepath.Join(t.TempDir(), "known_hosts")
	client, err := sftpfs.Dial(context.Background(), startingConfig(srv, khPath), acceptAllPrompt().prompt)
	if err != nil {
		t.Fatalf("Dial fixture: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return srv, client
}

func makeTestPNG(t *testing.T, w, h int) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, color.RGBA{R: 40, G: 120, B: 200, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

// TestStreamRevokeIsolatedFromHealthyTokenOnSharedClient is a real loopback
// end-to-end regression: revoking video token A while its HTTP request has a
// remote ReadAt in flight must not close the shared SFTP session. Token B on
// the same client keeps serving GET, HEAD and Range requests and the stream
// error handler never reports B as disconnected.
func TestStreamRevokeIsolatedFromHealthyTokenOnSharedClient(t *testing.T) {
	vfs := newMemVFS()
	addBrowseFixture(vfs)
	vfs.addDir("/videos", 0o755)
	dataA := bytes.Repeat([]byte("A-movie-"), 1<<17) // ~1 MiB
	dataB := bytes.Repeat([]byte("B"), 4096)
	vfs.addFile("/videos/slow-a.mp4", dataA, 0o644, fixtureMod)
	vfs.addFile("/videos/b.mp4", dataB, 0o644, fixtureMod)
	_, client := dialVFSFixture(t, vfs)
	hook := vfs.hook("ReadAt", "/videos/slow-a.mp4")
	t.Cleanup(hook.unblock)

	svc, err := stream.New()
	if err != nil {
		t.Fatalf("stream.New: %v", err)
	}
	defer svc.Close()
	tokA, err := svc.Activate(client, "/videos/slow-a.mp4", int64(len(dataA)))
	if err != nil {
		t.Fatalf("Activate A: %v", err)
	}
	tokB, err := svc.Activate(client, "/videos/b.mp4", int64(len(dataB)))
	if err != nil {
		t.Fatalf("Activate B: %v", err)
	}

	var mu sync.Mutex
	type notification struct {
		token string
		err   error
	}
	var notifications []notification
	svc.SetErrorHandler(func(token string, err error) {
		mu.Lock()
		notifications = append(notifications, notification{token: token, err: err})
		mu.Unlock()
	})

	httpClient := &http.Client{Timeout: 8 * time.Second}
	type httpOutcome struct {
		status int
		body   []byte
		err    error
	}
	do := func(method, url string, hdr map[string]string) httpOutcome {
		req, err := http.NewRequest(method, url, nil)
		if err != nil {
			return httpOutcome{err: err}
		}
		for k, v := range hdr {
			req.Header.Set(k, v)
		}
		resp, err := httpClient.Do(req)
		if err != nil {
			return httpOutcome{err: err}
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		return httpOutcome{status: resp.StatusCode, body: body, err: err}
	}

	// Token B is healthy before A is revoked.
	if out := do(http.MethodGet, tokB.URL, nil); out.err != nil || out.status != 200 || !bytes.Equal(out.body, dataB) {
		t.Fatalf("B before revoke: status=%d len=%d err=%v", out.status, len(out.body), out.err)
	}
	headB := do(http.MethodHead, tokB.URL, nil)
	if headB.err != nil || headB.status != 200 || len(headB.body) != 0 {
		t.Fatalf("B HEAD before revoke: status=%d body=%d err=%v", headB.status, len(headB.body), headB.err)
	}

	// Token A streams until its first remote ReadAt is blocked in the server.
	doneA := make(chan httpOutcome, 1)
	go func() { doneA <- do(http.MethodGet, tokA.URL, nil) }()
	await(t, hook.entered, 3*time.Second, "stream A ReadAt to block in SFTP server")

	// Closing the A viewer revokes token A while its ReadAt is in flight.
	svc.Revoke(tokA.ID)
	outA := await(t, doneA, 5*time.Second, "stream A request to abort after Revoke")
	if outA.err == nil && outA.status == http.StatusOK {
		t.Fatalf("stream A request unexpectedly succeeded after Revoke")
	}

	// Token B is still registered. Its request stays pending behind A's older
	// response rather than failing as disconnected; release A's hook and it
	// completes with the correct bytes.
	doneB := make(chan httpOutcome, 1)
	go func() { doneB <- do(http.MethodGet, tokB.URL, nil) }()
	select {
	case out := <-doneB:
		t.Fatalf("B request returned while A's older server ReadAt was blocked: status=%d err=%v (shared client torn down?)", out.status, out.err)
	case <-time.After(80 * time.Millisecond):
	}
	hook.unblock()
	outB := await(t, doneB, 5*time.Second, "token B GET after revoking A")
	if outB.err != nil || outB.status != 200 || !bytes.Equal(outB.body, dataB) {
		t.Fatalf("B GET after revoking A: status=%d len=%d err=%v", outB.status, len(outB.body), outB.err)
	}
	headB = do(http.MethodHead, tokB.URL, nil)
	if headB.err != nil || headB.status != 200 || len(headB.body) != 0 {
		t.Fatalf("B HEAD after revoking A: status=%d body=%d err=%v", headB.status, len(headB.body), headB.err)
	}
	rangeB := do(http.MethodGet, tokB.URL, map[string]string{"Range": "bytes=10-29"})
	if rangeB.err != nil || rangeB.status != http.StatusPartialContent || !bytes.Equal(rangeB.body, dataB[10:30]) {
		t.Fatalf("B Range after revoking A: status=%d len=%d err=%v", rangeB.status, len(rangeB.body), rangeB.err)
	}

	mu.Lock()
	got := append([]notification(nil), notifications...)
	mu.Unlock()
	for _, n := range got {
		if n.token == tokB.ID {
			t.Fatalf("stream error handler reported disconnect for healthy token B: %v", n.err)
		}
	}
	if entries, err := client.List(context.Background(), "/docs"); err != nil || len(entries) == 0 {
		t.Fatalf("shared client unusable after revoking token A: entries=%d err=%v", len(entries), err)
	}
}

// appMemSecrets is an in-memory app.SecretStore for integration tests.
type appMemSecrets struct {
	mu sync.Mutex
	m  map[string]string
}

func (s *appMemSecrets) Get(key string) (string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.m[key]
	return v, ok, nil
}
func (s *appMemSecrets) Set(key, value string) error {
	s.mu.Lock()
	s.m[key] = value
	s.mu.Unlock()
	return nil
}
func (s *appMemSecrets) Delete(key string) error {
	s.mu.Lock()
	delete(s.m, key)
	s.mu.Unlock()
	return nil
}

// appHarness runs the App's posted closures on the test goroutine, standing in
// for the native UI thread.
type appHarness struct {
	t  testing.TB
	a  *app.App
	mu sync.Mutex
	q  []func()
}

func (h *appHarness) post(fn func()) {
	h.mu.Lock()
	h.q = append(h.q, fn)
	h.mu.Unlock()
}

func (h *appHarness) runOne() bool {
	h.mu.Lock()
	if len(h.q) == 0 {
		h.mu.Unlock()
		return false
	}
	fn := h.q[0]
	h.q = h.q[1:]
	h.mu.Unlock()
	fn()
	return true
}

func (h *appHarness) pumpUntil(what string, cond func() bool) {
	h.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		for h.runOne() {
		}
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			h.t.Fatalf("timed out waiting for %s (phase=%v banner=%+v)", what, h.a.Phase.Peek(), h.a.Banner.Peek())
		}
		time.Sleep(2 * time.Millisecond)
	}
}

func (h *appHarness) settle() {
	for h.runOne() {
	}
}

func newAppHarness(t *testing.T, srv *testServer) *appHarness {
	t.Helper()
	return newAppHarnessAt(t, srv.host, srv.port, srv.user, srv.password, "/docs")
}

// newAppHarnessAt builds the app harness against an explicit SFTP endpoint
// (the WAN benchmarks point it at the proxy in front of the test server).
func newAppHarnessAt(t testing.TB, host string, port int, user, password, startPath string) *appHarness {
	t.Helper()
	khPath := filepath.Join(t.TempDir(), "known_hosts")
	boot, err := sftpfs.Dial(context.Background(), startingConfigAt(host, port, user, password, khPath), acceptAllPrompt().prompt)
	if err != nil {
		t.Fatalf("bootstrap known_hosts: %v", err)
	}
	_ = boot.Close()
	connector := testConnector(func(ctx context.Context, cfg sftpfs.Config, prompt sftpfs.HostKeyPrompt) (remote.FS, io.Closer, string, error) {
		c, err := sftpfs.Dial(ctx, cfg, prompt)
		if err != nil {
			return nil, nil, "", err
		}
		return c, c, "", nil
	})
	a, err := app.New(app.Options{
		ConfigPath:     filepath.Join(t.TempDir(), "config.json"),
		KnownHostsPath: khPath,
		Secrets:        &appMemSecrets{m: map[string]string{}},
		Connector:      connector,
		DialTimeout:    5 * time.Second,
		Logger:         log.New(io.Discard, "", 0),
	})
	if err != nil {
		t.Fatalf("app.New: %v", err)
	}
	h := &appHarness{t: t, a: a}
	a.Attach(h.post, func(d time.Duration, fn func()) func() {
		timer := time.AfterFunc(d, func() { h.post(fn) })
		return func() { timer.Stop() }
	})
	t.Cleanup(func() { a.Shutdown() })
	if warning, err := a.SubmitConnection(app.ConnectionInput{
		Name: "integration", Host: host, Port: port, Username: user,
		AuthMethod: sftpfs.AuthPassword, Password: password, StartPath: startPath,
	}); err != nil {
		t.Fatalf("SubmitConnection: %v (warning=%q)", err, warning)
	}
	h.pumpUntil("connected directory listing", func() bool {
		return a.Phase.Peek() == app.PhaseConnected && a.NavPhase.Peek() == app.NavReady && len(a.Entries.Peek()) > 0
	})
	return h
}

func (h *appHarness) tab() *app.BrowserTab {
	tabs := h.a.BrowserWindows()[0].Tabs.Peek()
	if len(tabs) == 0 {
		h.t.Fatal("main window has no tab")
	}
	return tabs[0]
}

func (h *appHarness) entry(path string) remote.Entry {
	h.t.Helper()
	for _, e := range h.tab().Entries.Peek() {
		if e.Path == path {
			return e
		}
	}
	h.t.Fatalf("entry %s not listed", path)
	return remote.Entry{}
}

// TestAppCanceledTextProbeThenNextPreviewSucceeds: clicking large text A starts
// an async preflight read; clicking text B cancels A's probe (task-8 async
// precheck path). The cancellation must not close the shared session; B's
// viewer materializes with its content and the app stays connected.
func TestAppCanceledTextProbeThenNextPreviewSucceeds(t *testing.T) {
	vfs := newMemVFS()
	addBrowseFixture(vfs)
	dataA := bytes.Repeat([]byte("A-first-file\n"), 20000)
	dataB := []byte("second file preview body\n")
	vfs.addFile("/docs/aa-big.txt", dataA, 0o644, fixtureMod)
	vfs.addFile("/docs/bb-small.txt", dataB, 0o644, fixtureMod)
	srv := newTestServer(t, vfs)
	hook := vfs.hook("ReadAt", "/docs/aa-big.txt")
	t.Cleanup(hook.unblock)

	h := newAppHarness(t, srv)
	a := h.a
	entryA := h.entry("/docs/aa-big.txt")
	entryB := h.entry("/docs/bb-small.txt")

	// Activating text A via the tab starts an async preflight: no viewer yet
	// while the probe reads. The tab owns the listener so activating B cancels it.
	h.tab().ActivateEntry(entryA)
	if v := a.ViewerForPath("/docs/aa-big.txt"); v != nil {
		t.Fatalf("text viewer A appeared before preflight completed: %v", v)
	}
	await(t, hook.entered, 5*time.Second, "text probe A ReadAt to block")

	// User clicks B; tab.activateRegularFile cancels A's waiting listener,
	// which cancels the in-flight probe context.
	h.tab().ActivateEntry(entryB)
	time.Sleep(80 * time.Millisecond)
	h.settle()
	if a.Phase.Peek() != app.PhaseConnected {
		t.Fatalf("phase after canceling text probe A = %v, want connected", a.Phase.Peek())
	}

	// Release A's blocked server read; B's queued Open/Read now completes.
	hook.unblock()
	h.pumpUntil("viewer B materialized from probe", func() bool {
		v := a.ViewerForPath("/docs/bb-small.txt")
		p := (*app.PreviewModel)(nil)
		if v != nil {
			p = v.Preview.Peek()
		}
		return p != nil && p.Phase == app.PreviewReady && p.Text == string(dataB)
	})
	if a.Phase.Peek() != app.PhaseConnected {
		t.Fatalf("phase after viewer B ready = %v, want connected", a.Phase.Peek())
	}
	if b := a.Banner.Peek(); b != nil && b.Kind == app.BannerDisconnected {
		t.Fatalf("unexpected disconnect banner: %+v", b)
	}
	if a.ViewerForPath("/docs/aa-big.txt") != nil {
		t.Fatal("canceled probe A still materialized a viewer")
	}
}

// TestAppClosingLoadingImageViewerDoesNotDisconnect: an image viewer opens
// immediately and reads its file on a background goroutine. Closing that
// still-loading viewer must not kill another open viewer's read or the shared
// SFTP session.
func TestAppClosingLoadingImageViewerDoesNotDisconnect(t *testing.T) {
	vfs := newMemVFS()
	addBrowseFixture(vfs)
	png1 := makeTestPNG(t, 4, 4)
	png2 := makeTestPNG(t, 6, 5)
	vfs.addFile("/docs/slow1.png", png1, 0o644, fixtureMod)
	vfs.addFile("/docs/ok2.png", png2, 0o644, fixtureMod)
	srv := newTestServer(t, vfs)
	hook := vfs.hook("ReadAt", "/docs/slow1.png")
	t.Cleanup(hook.unblock)

	h := newAppHarness(t, srv)
	a := h.a
	v1 := a.OpenViewer(h.entry("/docs/slow1.png"))
	if v1 == nil {
		t.Fatal("image OpenViewer(slow1.png) = nil")
	}
	await(t, hook.entered, 5*time.Second, "image viewer 1 ReadAt to block")
	v2 := a.OpenViewer(h.entry("/docs/ok2.png"))
	if v2 == nil {
		t.Fatal("image OpenViewer(ok2.png) = nil")
	}

	// Close only the loading first viewer. Its in-flight ReadAt is canceled.
	v1.Close()
	time.Sleep(80 * time.Millisecond)
	h.settle()
	if a.Phase.Peek() != app.PhaseConnected {
		t.Fatalf("phase after closing loading image viewer = %v, want connected", a.Phase.Peek())
	}

	hook.unblock()
	h.pumpUntil("second image viewer ready", func() bool {
		p := v2.Preview.Peek()
		return p != nil && p.Phase == app.PreviewReady && p.ImageWidth == 6 && p.ImageHeight == 5
	})
	if a.Phase.Peek() != app.PhaseConnected {
		t.Fatalf("phase after second image ready = %v, want connected", a.Phase.Peek())
	}
	if b := a.Banner.Peek(); b != nil && b.Kind == app.BannerDisconnected {
		t.Fatalf("unexpected disconnect banner: %+v", b)
	}
	if a.ViewerForPath("/docs/slow1.png") != nil {
		t.Fatal("closed image viewer still registered")
	}
}

// TestAppClosingStreamingVideoViewerDoesNotDisconnect: closing viewer A while
// its loopback video request has a remote ReadAt in flight revokes only token
// A. The shared SFTP session stays alive; a second video token streams fine.
func TestAppClosingStreamingVideoViewerDoesNotDisconnect(t *testing.T) {
	vfs := newMemVFS()
	addBrowseFixture(vfs)
	vfs.addDir("/videos", 0o755)
	dataA := bytes.Repeat([]byte("video-A-"), 1<<16)
	dataB := bytes.Repeat([]byte("video-B-"), 4096)
	vfs.addFile("/videos/a.mp4", dataA, 0o644, fixtureMod)
	vfs.addFile("/videos/b.mp4", dataB, 0o644, fixtureMod)
	srv := newTestServer(t, vfs)
	hook := vfs.hook("ReadAt", "/videos/a.mp4")
	t.Cleanup(hook.unblock)

	h := newAppHarness(t, srv)
	a := h.a
	v1 := a.OpenViewer(remote.Entry{Path: "/videos/a.mp4", Name: "a.mp4", Size: int64(len(dataA)), Mode: 0o644, Type: "file"})
	if v1 == nil {
		t.Fatal("video OpenViewer(a.mp4) = nil")
	}
	h.pumpUntil("video A preview ready", func() bool {
		p := v1.Preview.Peek()
		return p != nil && p.Phase == app.PreviewReady && p.VideoURL != ""
	})
	urlA := v1.Preview.Peek().VideoURL

	httpClient := &http.Client{Timeout: 8 * time.Second}
	playerDone := make(chan error, 1)
	go func() {
		resp, err := httpClient.Get(urlA)
		if err != nil {
			playerDone <- err
			return
		}
		_, rerr := io.ReadAll(resp.Body)
		resp.Body.Close()
		if rerr == nil {
			rerr = fmt.Errorf("video A stream unexpectedly completed cleanly")
		}
		playerDone <- rerr
	}()
	await(t, hook.entered, 5*time.Second, "video A stream ReadAt to block")

	// Closing the video viewer revokes token A while its ReadAt is in flight.
	v1.Close()
	select {
	case err := <-playerDone:
		if err == nil {
			t.Fatal("video A request unexpectedly succeeded after closing viewer")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("video A stream request did not abort promptly after closing viewer")
	}
	time.Sleep(80 * time.Millisecond)
	h.settle()
	if a.Phase.Peek() != app.PhaseConnected {
		t.Fatalf("phase after closing streaming video viewer = %v, want connected", a.Phase.Peek())
	}

	// Open a second video viewer; it can use its own token on the same client.
	v2 := a.OpenViewer(remote.Entry{Path: "/videos/b.mp4", Name: "b.mp4", Size: int64(len(dataB)), Mode: 0o644, Type: "file"})
	if v2 == nil {
		t.Fatal("video OpenViewer(b.mp4) = nil after closing A")
	}
	h.pumpUntil("video B preview ready", func() bool {
		p := v2.Preview.Peek()
		return p != nil && p.Phase == app.PreviewReady && p.VideoURL != ""
	})
	urlB := v2.Preview.Peek().VideoURL

	hook.unblock()
	resp, err := httpClient.Get(urlB)
	if err != nil {
		t.Fatalf("video B GET after closing A: %v", err)
	}
	body, readErr := io.ReadAll(resp.Body)
	resp.Body.Close()
	if readErr != nil || resp.StatusCode != http.StatusOK || !bytes.Equal(body, dataB) {
		t.Fatalf("video B stream after closing A: status=%d len=%d err=%v", resp.StatusCode, len(body), readErr)
	}
	if a.Phase.Peek() != app.PhaseConnected {
		t.Fatalf("phase after video B streamed = %v, want connected", a.Phase.Peek())
	}
	if b := a.Banner.Peek(); b != nil && b.Kind == app.BannerDisconnected {
		t.Fatalf("unexpected disconnect banner: %+v", b)
	}
}

// TestAppSymlinkStatCancelDoesNotDisconnect: clicking a symlink starts a Stat;
// clicking another file cancels it. The canceled Stat must not close the
// shared client, and the regular file's preview loads normally.
func TestAppSymlinkStatCancelDoesNotDisconnect(t *testing.T) {
	vfs := newMemVFS()
	addBrowseFixture(vfs)
	pngData := makeTestPNG(t, 5, 4)
	vfs.addFile("/docs/pic.png", pngData, 0o644, fixtureMod)
	srv := newTestServer(t, vfs)
	hook := vfs.hook("Stat", "/docs/link-file")
	t.Cleanup(hook.unblock)

	h := newAppHarness(t, srv)
	a := h.a
	linkEntry := h.entry("/docs/link-file")
	picEntry := h.entry("/docs/pic.png")

	h.tab().ActivateEntry(linkEntry)
	await(t, hook.entered, 5*time.Second, "symlink Stat to block")
	// Immediately double-click a regular image file; cancelActivation cancels
	// the pending Stat.
	h.tab().ActivateEntry(picEntry)
	time.Sleep(80 * time.Millisecond)
	h.settle()
	if a.Phase.Peek() != app.PhaseConnected {
		t.Fatalf("phase after canceling symlink Stat = %v, want connected", a.Phase.Peek())
	}

	hook.unblock()
	h.pumpUntil("image preview ready after canceled symlink Stat", func() bool {
		v := a.ViewerForPath("/docs/pic.png")
		if v == nil {
			return false
		}
		p := v.Preview.Peek()
		return p != nil && p.Phase == app.PreviewReady && p.ImageWidth == 5 && p.ImageHeight == 4
	})
	if a.Phase.Peek() != app.PhaseConnected {
		t.Fatalf("phase after image ready = %v, want connected", a.Phase.Peek())
	}
	if b := a.Banner.Peek(); b != nil && b.Kind == app.BannerDisconnected {
		t.Fatalf("unexpected disconnect banner: %+v", b)
	}
}

// TestAppRealTransportDropStillDisconnectsAndReconnects: a genuine transport
// drop must still classify as disconnected, enter the reconnect banner state
// and allow Reconnect to restore the directory listing.
func TestAppRealTransportDropStillDisconnectsAndReconnects(t *testing.T) {
	vfs := newMemVFS()
	addBrowseFixture(vfs)
	srv := newTestServer(t, vfs)
	h := newAppHarness(t, srv)
	a := h.a

	// Drop every SSH connection at the server. The next remote operation sees
	// a real transport failure (not a canceled per-operation context).
	srv.dropAll()
	h.pumpUntil("real transport drop surfaces", func() bool {
		if a.Phase.Peek() == app.PhaseConnected && a.NavPhase.Peek() != app.NavLoading {
			a.Refresh()
			time.Sleep(10 * time.Millisecond)
		}
		return a.Phase.Peek() == app.PhaseDisconnected && a.Dropped.Peek()
	})
	if b := a.Banner.Peek(); b == nil || b.Kind != app.BannerDisconnected || b.Message != "连接已断开" {
		t.Fatalf("banner after real drop = %+v, want disconnected banner", b)
	}
	if !a.RetryAvailable.Peek() {
		t.Fatal("RetryAvailable = false after real drop, want true")
	}

	if err := a.Reconnect(); err != nil {
		t.Fatalf("Reconnect after real drop: %v", err)
	}
	h.pumpUntil("reconnected and listing restored", func() bool {
		return a.Phase.Peek() == app.PhaseConnected && a.NavPhase.Peek() == app.NavReady && len(a.Entries.Peek()) > 0
	})
	if a.Dropped.Peek() {
		t.Fatal("Dropped still true after successful reconnect")
	}
	if b := a.Banner.Peek(); b != nil && b.Kind == app.BannerDisconnected {
		t.Fatalf("disconnect banner remained after reconnect: %+v", b)
	}
}
