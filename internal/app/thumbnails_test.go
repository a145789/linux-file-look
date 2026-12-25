package app

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/png"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"linux-file-look/internal/config"
	"linux-file-look/internal/remote"
	"linux-file-look/internal/remote/sftpfs"
	"linux-file-look/internal/thumbhelper"
)

func testThumbPNG(t *testing.T, r, g, b uint8) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, 4, 3))
	for y := 0; y < 3; y++ {
		for x := 0; x < 4; x++ {
			img.SetNRGBA(x, y, color.NRGBA{R: r, G: g, B: b, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode thumbnail fixture: %v", err)
	}
	return buf.Bytes()
}

func testThumbResult(t *testing.T) thumbhelper.Result {
	data := testThumbPNG(t, 20, 120, 220)
	return thumbhelper.Result{Status: thumbhelper.StatusOK, Format: thumbhelper.FormatPNG, Width: 4, Height: 3, Data: data}
}

type fakeThumbSession struct {
	mu         sync.Mutex
	fn         func(context.Context, thumbhelper.Request) (thumbhelper.Result, error)
	version    string
	buildID    string
	requests   []thumbhelper.Request
	active     int
	maxActive  int
	closed     bool
	closeCount int
	stats      thumbhelper.CacheStats
	clear      thumbhelper.ClearResult
	statsCalls int
	clearCalls int
	statsErr   error
	clearErr   error
}

func (s *fakeThumbSession) Thumbnail(ctx context.Context, req thumbhelper.Request) (thumbhelper.Result, error) {
	s.mu.Lock()
	s.requests = append(s.requests, req)
	s.active++
	if s.active > s.maxActive {
		s.maxActive = s.active
	}
	fn := s.fn
	s.mu.Unlock()
	var res thumbhelper.Result
	var err error
	if fn != nil {
		res, err = fn(ctx, req)
	}
	s.mu.Lock()
	s.active--
	s.mu.Unlock()
	return res, err
}

func (s *fakeThumbSession) CacheStats(ctx context.Context) (thumbhelper.CacheStats, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.statsCalls++
	return s.stats, s.statsErr
}

func (s *fakeThumbSession) ClearCache(ctx context.Context) (thumbhelper.ClearResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.clearCalls++
	return s.clear, s.clearErr
}

func (s *fakeThumbSession) RemoteVersion() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.version
}

func (s *fakeThumbSession) RemoteBuildID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buildID
}

func (s *fakeThumbSession) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	s.closeCount++
	return nil
}

func (s *fakeThumbSession) snapshot() (requests []thumbhelper.Request, active, maxActive int, closed bool, closeCount int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]thumbhelper.Request(nil), s.requests...), s.active, s.maxActive, s.closed, s.closeCount
}

type fakeThumbProvider struct {
	mu        sync.Mutex
	buildID   string
	version   string
	available bool
	startErr  error
	startGate chan struct{}
	starts    int
	configs   []thumbhelper.ConnectConfig
	sessions  []*fakeThumbSession
	sessionFn func(context.Context, thumbhelper.Request) (thumbhelper.Result, error)
	stats     thumbhelper.CacheStats
	clear     thumbhelper.ClearResult
}

func newFakeThumbProvider(build string) *fakeThumbProvider {
	return &fakeThumbProvider{
		buildID: build, version: "1.0.0", available: true,
		stats: thumbhelper.CacheStats{UsedBytes: 4096, MaxBytes: 1 << 20, Entries: 2, Hits: 7, Misses: 3, Evictions: 1, Writes: 2, Enabled: true, Safe: true},
		clear: thumbhelper.ClearResult{RemovedBytes: 4096, RemovedEntries: 2},
	}
}

func (p *fakeThumbProvider) BuildID() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.buildID
}

func (p *fakeThumbProvider) Version() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.version
}

func (p *fakeThumbProvider) Available() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.available
}

func (p *fakeThumbProvider) Start(ctx context.Context, cfg thumbhelper.ConnectConfig) (thumbhelper.Session, error) {
	p.mu.Lock()
	p.starts++
	p.configs = append(p.configs, cfg)
	gate, err, fn, stats, clear := p.startGate, p.startErr, p.sessionFn, p.stats, p.clear
	p.mu.Unlock()
	if gate != nil {
		select {
		case <-gate:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	if err != nil {
		return nil, err
	}
	s := &fakeThumbSession{fn: fn, stats: stats, clear: clear, version: p.version, buildID: p.buildID}
	p.mu.Lock()
	p.sessions = append(p.sessions, s)
	p.mu.Unlock()
	return s, nil
}

func (p *fakeThumbProvider) session(i int) *fakeThumbSession {
	p.mu.Lock()
	defer p.mu.Unlock()
	if i < 0 || i >= len(p.sessions) {
		return nil
	}
	return p.sessions[i]
}

func (p *fakeThumbProvider) startCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.starts
}

func newThumbTestEnv(t *testing.T, provider thumbhelper.Provider, rawConfig string) (*testEnv, *fakeFS) {
	t.Helper()
	return newThumbTestEnvWithSettings(t, provider, rawConfig, thumbhelper.DefaultSettings())
}

func newThumbTestEnvWithSettings(t *testing.T, provider thumbhelper.Provider, rawConfig string, thumbSettings thumbhelper.Settings) (*testEnv, *fakeFS) {
	t.Helper()
	fsys := newFakeFS("/home/tester")
	now := time.Unix(1700000000, 0)
	fsys.setDir("/home/tester",
		dirEntry("/home/tester/sub", now),
		fileEntryWithSize("/home/tester/a.png", 100, now),
		fileEntryWithSize("/home/tester/b.JPG", 200, now),
		fileEntryWithSize("/home/tester/c.webp", 300, now),
		fileEntryWithSize("/home/tester/notes.txt", 12, now),
		symlinkEntry("/home/tester/link.png", now),
	)
	fsys.setDir("/home/tester/sub", fileEntryWithSize("/home/tester/sub/d.jpg", 50, now))

	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	if rawConfig != "" {
		if err := os.WriteFile(cfgPath, []byte(rawConfig), 0o600); err != nil {
			t.Fatalf("write raw config: %v", err)
		}
	}
	sched := newTestScheduler()
	secrets := newFakeSecrets()
	closer := &fakeCloser{}
	logs := &lockedBuffer{}
	connector := &fakeConnector{}
	connector.set(func(ctx context.Context, cfg sftpfs.Config, prompt sftpfs.HostKeyPrompt) (remote.FS, io.Closer, string, error) {
		return fsys, closer, "", nil
	})
	a, err := New(Options{
		ConfigPath:        cfgPath,
		KnownHostsPath:    filepath.Join(dir, "known_hosts"),
		Secrets:           secrets,
		Connector:         connector,
		Logger:            log.New(logs, "", 0),
		Thumbnails:        provider,
		ThumbnailSettings: thumbSettings,
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	a.Attach(sched.post, sched.after)
	t.Cleanup(func() { a.Shutdown() })
	return &testEnv{
		t: t, app: a, sched: sched, secrets: secrets, connector: connector,
		fsys: fsys, closer: closer, dir: dir, cfgPath: cfgPath,
		knownHostsPath: filepath.Join(dir, "known_hosts"), logs: logs,
	}, fsys
}

func waitThumbActive(e *testEnv) {
	e.t.Helper()
	e.pumpUntil("thumbnail helper active", func() bool {
		st := e.app.ThumbnailState.Peek()
		return st.Active && !st.Starting
	})
}

func TestThumbnailsDefaultOffExplicitOptInAndDisable(t *testing.T) {
	p := newFakeThumbProvider("build-1")
	p.sessionFn = func(ctx context.Context, req thumbhelper.Request) (thumbhelper.Result, error) {
		return testThumbResult(t), nil
	}
	e, _ := newThumbTestEnv(t, p, "")
	e.connectOK()

	st := e.app.ThumbnailState.Peek()
	if !st.Supported || st.Enabled || st.Active || st.Starting {
		t.Fatalf("initial thumbnail status = %+v, want supported but disabled", st)
	}
	if p.startCount() != 0 {
		t.Fatalf("provider started %d times without opt-in", p.startCount())
	}
	// Visible rows alone must not trigger deployment before consent.
	entry := e.entryAt("/home/tester/a.png")
	token := e.app.ThumbnailRowVisible(e.app.primaryTab(), entry)
	if token == 0 || p.startCount() != 0 || p.session(0) != nil {
		t.Fatalf("row registration started helper without opt-in")
	}
	if v := e.app.ThumbnailFor(e.app.primaryTab(), entry); v.Bitmap != nil {
		t.Fatalf("thumbnail appeared before opt-in")
	}

	if err := e.app.EnableThumbnails(); err != nil {
		t.Fatalf("EnableThumbnails: %v", err)
	}
	waitThumbActive(e)
	if st := e.app.ThumbnailState.Peek(); st.RemoteVersion != "1.0.0" || st.RemoteBuildID != "build-1" {
		t.Fatalf("active helper remote identity = %q/%q, want 1.0.0/build-1", st.RemoteVersion, st.RemoteBuildID)
	}
	if p.startCount() != 1 {
		t.Fatalf("starts = %d, want 1", p.startCount())
	}
	p.mu.Lock()
	cfg := p.configs[0]
	p.mu.Unlock()
	if cfg.Username != "alice" || cfg.Password != "test-password" || cfg.Settings != thumbhelper.DefaultSettings() {
		t.Fatalf("helper ConnectConfig = %+v", cfg)
	}
	saved := e.savedConfig()
	if len(saved.Connections) != 1 || !saved.Connections[0].ThumbnailsEnabled || saved.Connections[0].ThumbnailsBuildID != "build-1" {
		t.Fatalf("saved thumbnail preference = %+v", saved.Connections)
	}
	if strings.Contains(e.configRaw(), "test-password") {
		t.Fatal("config leaked password")
	}
	e.pumpUntil("visible row thumbnail delivered", func() bool {
		v := e.app.ThumbnailFor(e.app.primaryTab(), entry)
		return v.Bitmap != nil && v.Width == 4 && v.Height == 3
	})
	e.pumpUntil("cache stats populated", func() bool {
		st := e.app.ThumbnailState.Peek()
		return st.CacheKnown && st.Cache.Hits == 7
	})

	// Disable restores icons immediately and closes the helper.
	e.app.DisableThumbnails()
	if st := e.app.ThumbnailState.Peek(); st.Enabled || st.Active || st.Starting {
		t.Fatalf("status after disable = %+v", st)
	}
	if st := e.app.ThumbnailState.Peek(); st.RemoteVersion != "" || st.RemoteBuildID != "" {
		t.Fatalf("remote identity remained after disable: %+v", st)
	}
	if v := e.app.ThumbnailFor(e.app.primaryTab(), entry); v.Bitmap != nil {
		t.Fatal("thumbnail still exposed after disable")
	}
	e.pumpUntil("helper session closed", func() bool {
		s := p.session(0)
		if s == nil {
			return false
		}
		_, _, _, closed, _ := s.snapshot()
		return closed
	})
	saved = e.savedConfig()
	if saved.Connections[0].ThumbnailsEnabled || saved.Connections[0].ThumbnailsBuildID != "" {
		t.Fatalf("disable did not clear saved preference: %+v", saved.Connections[0])
	}

	// Re-enabling works with the still-registered visible row and reuses no
	// stale session.
	if err := e.app.EnableThumbnails(); err != nil {
		t.Fatalf("second EnableThumbnails: %v", err)
	}
	waitThumbActive(e)
	if p.startCount() != 2 {
		t.Fatalf("starts after re-enable = %d, want 2", p.startCount())
	}
	e.pumpUntil("thumbnail restored", func() bool {
		return e.app.ThumbnailFor(e.app.primaryTab(), entry).Bitmap != nil
	})
	e.app.ThumbnailRowHidden(e.app.primaryTab(), token)
}

func TestThumbnailsBuildChangeRequiresReconfirmation(t *testing.T) {
	p1 := newFakeThumbProvider("build-1")
	e1, _ := newThumbTestEnv(t, p1, "")
	e1.connectOK()
	if err := e1.app.EnableThumbnails(); err != nil {
		t.Fatalf("enable: %v", err)
	}
	waitThumbActive(e1)
	raw := e1.configRaw()

	p2 := newFakeThumbProvider("build-2")
	e2, _ := newThumbTestEnv(t, p2, raw)
	savedCfg := e2.savedConfig()
	in := defaultTestInput()
	in.ID = savedCfg.Connections[0].ID
	e2.submitOK(in)
	e2.waitConnected("connected with updated helper build")
	st := e2.app.ThumbnailState.Peek()
	if st.Enabled || st.Active || p2.startCount() != 0 {
		t.Fatalf("build change auto-enabled: status=%+v starts=%d", st, p2.startCount())
	}
	if !strings.Contains(st.Message, "重新确认") {
		t.Fatalf("reconfirm message missing: %q", st.Message)
	}
	if err := e2.app.EnableThumbnails(); err != nil {
		t.Fatalf("reconfirm enable: %v", err)
	}
	waitThumbActive(e2)
	if e2.savedConfig().Connections[0].ThumbnailsBuildID != "build-2" {
		t.Fatalf("build id not updated after reconfirm")
	}
}

func TestThumbnailsSavedPreferenceAutoStartsOnConnect(t *testing.T) {
	p := newFakeThumbProvider("build-1")
	e, _ := newThumbTestEnv(t, p, "")
	e.connectOK()
	if err := e.app.EnableThumbnails(); err != nil {
		t.Fatalf("enable: %v", err)
	}
	waitThumbActive(e)
	if p.startCount() != 1 {
		t.Fatalf("starts = %d", p.startCount())
	}
	e.app.handleTransportError(e.app.gen, remote.Wrap(remote.KindDisconnected, "test", errors.New("drop")))
	e.pumpUntil("helper closed after transport loss", func() bool {
		s := p.session(0)
		if s == nil {
			return false
		}
		_, _, _, closed, _ := s.snapshot()
		return closed
	})
	if st := e.app.ThumbnailState.Peek(); st.Enabled || st.Active {
		t.Fatalf("status after transport loss = %+v", st)
	}
	if err := e.app.Reconnect(); err != nil {
		t.Fatalf("Reconnect: %v", err)
	}
	e.waitConnected("reconnected")
	waitThumbActive(e)
	if p.startCount() != 2 {
		t.Fatalf("auto-start on reconnect starts = %d, want 2", p.startCount())
	}
}

func TestThumbnailsVisibleOnlyDedupPriorityCancelAndLateDrop(t *testing.T) {
	p := newFakeThumbProvider("build-1")
	started := make(chan string, 16)
	gates := map[string]chan struct{}{}
	var gateMu sync.Mutex
	for _, n := range []string{"a.png", "b.JPG", "c.webp"} {
		gates["/home/tester/"+n] = make(chan struct{})
	}
	p.sessionFn = func(ctx context.Context, req thumbhelper.Request) (thumbhelper.Result, error) {
		started <- req.Path
		gateMu.Lock()
		gate := gates[req.Path]
		gateMu.Unlock()
		select {
		case <-gate:
			return testThumbResult(t), nil
		case <-ctx.Done():
			return thumbhelper.Result{}, ctx.Err()
		}
	}
	e, _ := newThumbTestEnv(t, p, "")
	e.connectOK()
	if err := e.app.EnableThumbnails(); err != nil {
		t.Fatalf("enable: %v", err)
	}
	waitThumbActive(e)
	tab := e.app.primaryTab()
	a := e.entryAt("/home/tester/a.png")
	b := e.entryAt("/home/tester/b.JPG")
	c := e.entryAt("/home/tester/c.webp")
	notes := e.entryAt("/home/tester/notes.txt")
	link := e.entryAt("/home/tester/link.png")
	dir := e.entryAt("/home/tester/sub")

	// Non-image, directory and symlink rows never schedule work.
	for _, non := range []remote.Entry{notes, link, dir} {
		tok := e.app.ThumbnailRowVisible(tab, non)
		if tok == 0 {
			t.Fatal("expected non-zero token")
		}
		e.app.ThumbnailRowHidden(tab, tok)
	}
	ta := e.app.ThumbnailRowVisible(tab, a)
	taDup := e.app.ThumbnailRowVisible(tab, a) // duplicate visible registration
	tb := e.app.ThumbnailRowVisible(tab, b)
	tc := e.app.ThumbnailRowVisible(tab, c)
	first := waitValue(t, started, "first thumbnail request")
	second := waitValue(t, started, "second thumbnail request")
	if (first != "/home/tester/a.png" && first != "/home/tester/b.JPG") || (second != "/home/tester/a.png" && second != "/home/tester/b.JPG") || first == second {
		t.Fatalf("first two requests = %q, %q; want the first two viewport rows a,b", first, second)
	}
	select {
	case extra := <-started:
		t.Fatalf("concurrency exceeded 2; got third request %q", extra)
	case <-time.After(40 * time.Millisecond):
	}
	s := p.session(0)
	reqs, active, maxActive, _, _ := s.snapshot()
	if len(reqs) != 2 || active != 2 || maxActive != 2 {
		t.Fatalf("session requests=%d active=%d max=%d, want 2/2/2", len(reqs), active, maxActive)
	}

	// Scrolling away A cancels its request (dedup means the duplicate token
	// still keeps it visible until both are hidden).
	e.app.ThumbnailRowHidden(tab, ta)
	select {
	case extra := <-started:
		t.Fatalf("duplicate visible token did not keep job alive; got %q", extra)
	case <-time.After(30 * time.Millisecond):
	}
	e.app.ThumbnailRowHidden(tab, taDup)
	// Canceling A only releases its concurrency slot when the backend call
	// actually returns and finishThumbJob runs on the UI thread.
	select {
	case extra := <-started:
		t.Fatalf("request %q started before canceled job returned", extra)
	case <-time.After(40 * time.Millisecond):
	}
	var third string
	e.pumpUntil("third request after canceled job finished", func() bool {
		select {
		case third = <-started:
			return true
		default:
			return false
		}
	})
	if third != "/home/tester/c.webp" {
		t.Fatalf("third request = %q, want c.webp", third)
	}
	e.pumpUntil("A request canceled and slot released", func() bool {
		_, active, _, _, _ := s.snapshot()
		return active == 2 // B still blocked, C now running
	})

	// Release B and C; A stays absent.
	gateMu.Lock()
	close(gates["/home/tester/b.JPG"])
	close(gates["/home/tester/c.webp"])
	gateMu.Unlock()
	e.pumpUntil("B and C thumbnails", func() bool {
		return e.app.ThumbnailFor(tab, b).Bitmap != nil && e.app.ThumbnailFor(tab, c).Bitmap != nil
	})
	if e.app.ThumbnailFor(tab, a).Bitmap != nil {
		t.Fatal("A got a thumbnail after being scrolled away")
	}
	// A new visibility registration for A requests it again and succeeds.
	gateMu.Lock()
	close(gates["/home/tester/a.png"])
	gateMu.Unlock()
	ta2 := e.app.ThumbnailRowVisible(tab, a)
	e.pumpUntil("A thumbnail after becoming visible again", func() bool {
		return e.app.ThumbnailFor(tab, a).Bitmap != nil
	})
	_ = ta2
	_ = tc
	_ = tb
}

func TestThumbnailsLateResultAfterHideIsDropped(t *testing.T) {
	p := newFakeThumbProvider("build-1")
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	p.sessionFn = func(ctx context.Context, req thumbhelper.Request) (thumbhelper.Result, error) {
		started <- struct{}{}
		<-release // deliberately ignores cancellation and returns late
		return testThumbResult(t), nil
	}
	e, _ := newThumbTestEnv(t, p, "")
	e.connectOK()
	if err := e.app.EnableThumbnails(); err != nil {
		t.Fatalf("enable: %v", err)
	}
	waitThumbActive(e)
	tab := e.app.primaryTab()
	a := e.entryAt("/home/tester/a.png")
	tok := e.app.ThumbnailRowVisible(tab, a)
	<-started
	e.app.ThumbnailRowHidden(tab, tok)
	close(release)
	e.pumpUntil("late result processed", func() bool {
		// No signal changes are expected; wait until session request count
		// exists and its active count returns to zero.
		s := p.session(0)
		if s == nil {
			return false
		}
		_, active, _, _, _ := s.snapshot()
		return active == 0
	})
	// Drain posted closures, then ensure the late bitmap was discarded.
	for e.sched.runOne() {
	}
	if v := e.app.ThumbnailFor(tab, a); v.Bitmap != nil {
		t.Fatal("late thumbnail for a hidden row was published")
	}
}

func TestThumbnailsFailureFallbackAndFatalIsolation(t *testing.T) {
	p := newFakeThumbProvider("build-1")
	p.sessionFn = func(ctx context.Context, req thumbhelper.Request) (thumbhelper.Result, error) {
		switch req.Path {
		case "/home/tester/a.png":
			return thumbhelper.Result{Status: thumbhelper.StatusCorrupt}, nil
		case "/home/tester/b.JPG":
			return thumbhelper.Result{}, &thumbhelper.FatalError{Err: errors.New("protocol broke")}
		default:
			return testThumbResult(t), nil
		}
	}
	e, _ := newThumbTestEnv(t, p, "")
	e.connectOK()
	if err := e.app.EnableThumbnails(); err != nil {
		t.Fatalf("enable: %v", err)
	}
	waitThumbActive(e)
	tab := e.app.primaryTab()
	a := e.entryAt("/home/tester/a.png")
	b := e.entryAt("/home/tester/b.JPG")
	c := e.entryAt("/home/tester/c.webp")
	tokA := e.app.ThumbnailRowVisible(tab, a)
	tokB := e.app.ThumbnailRowVisible(tab, b)
	tokC := e.app.ThumbnailRowVisible(tab, c)
	_ = tokA
	_ = tokB
	_ = tokC
	e.pumpUntil("helper disabled after fatal result", func() bool {
		st := e.app.ThumbnailState.Peek()
		return !st.Active && st.Enabled && strings.Contains(st.Message, "主 SFTP 连接不受影响")
	})
	if e.app.Phase.Peek() != PhaseConnected || e.app.NavPhase.Peek() != NavReady {
		t.Fatalf("helper failure disturbed main session: phase=%v nav=%v", e.app.Phase.Peek(), e.app.NavPhase.Peek())
	}
	if e.app.ThumbnailFor(tab, a).Bitmap != nil || e.app.ThumbnailFor(tab, b).Bitmap != nil || e.app.ThumbnailFor(tab, c).Bitmap != nil {
		t.Fatal("thumbnail remained after fatal helper failure")
	}
	if p.startCount() != 1 {
		t.Fatalf("helper retried automatically: starts=%d", p.startCount())
	}
	e.pumpUntil("failed helper session closed", func() bool {
		s := p.session(0)
		if s == nil {
			return false
		}
		_, _, _, closed, _ := s.snapshot()
		return closed
	})
	// Explicit retry is allowed and does not need a new consent while the
	// build is unchanged.
	if err := e.app.EnableThumbnails(); err != nil {
		t.Fatalf("retry enable: %v", err)
	}
	waitThumbActive(e)
	if p.startCount() != 2 {
		t.Fatalf("starts after explicit retry = %d, want 2", p.startCount())
	}
}

func TestThumbnailsCorruptStatusOnlyFallsBackForThatRow(t *testing.T) {
	p := newFakeThumbProvider("build-1")
	p.sessionFn = func(ctx context.Context, req thumbhelper.Request) (thumbhelper.Result, error) {
		switch req.Path {
		case "/home/tester/a.png":
			return thumbhelper.Result{Status: thumbhelper.StatusCorrupt}, nil
		case "/home/tester/c.webp":
			return thumbhelper.Result{Status: thumbhelper.StatusSourceChanged}, nil
		}
		return testThumbResult(t), nil
	}
	e, _ := newThumbTestEnv(t, p, "")
	e.connectOK()
	if err := e.app.EnableThumbnails(); err != nil {
		t.Fatalf("enable: %v", err)
	}
	waitThumbActive(e)
	tab := e.app.primaryTab()
	a := e.entryAt("/home/tester/a.png")
	b := e.entryAt("/home/tester/b.JPG")
	c := e.entryAt("/home/tester/c.webp")
	tokA := e.app.ThumbnailRowVisible(tab, a)
	tokB := e.app.ThumbnailRowVisible(tab, b)
	tokC := e.app.ThumbnailRowVisible(tab, c)
	e.pumpUntil("good thumbnail while corrupt falls back", func() bool {
		return e.app.ThumbnailFor(tab, a).Bitmap == nil && e.app.ThumbnailFor(tab, b).Bitmap != nil && e.app.ThumbnailFor(tab, c).Bitmap == nil
	})
	if st := e.app.ThumbnailState.Peek(); !st.Active {
		t.Fatalf("corrupt single image disabled helper: %+v", st)
	}
	e.app.ThumbnailRowHidden(tab, tokA)
	e.app.ThumbnailRowHidden(tab, tokB)
	e.app.ThumbnailRowHidden(tab, tokC)
}

func TestThumbnailsStartFailureDisablesOnlyHelper(t *testing.T) {
	p := newFakeThumbProvider("build-1")
	p.startErr = errors.New("exec denied")
	e, _ := newThumbTestEnv(t, p, "")
	e.connectOK()
	if err := e.app.EnableThumbnails(); err != nil {
		t.Fatalf("enable: %v", err)
	}
	e.pumpUntil("start failure recorded", func() bool {
		st := e.app.ThumbnailState.Peek()
		return st.Enabled && !st.Starting && !st.Active && strings.Contains(st.Message, "不可用")
	})
	if e.app.Phase.Peek() != PhaseConnected || e.app.NavPhase.Peek() != NavReady {
		t.Fatal("helper start failure disturbed main connection")
	}
	if p.startCount() != 1 {
		t.Fatalf("retry storm: starts=%d", p.startCount())
	}
}

func TestThumbnailsRootRejectedAndCacheStatsClear(t *testing.T) {
	p := newFakeThumbProvider("build-1")
	p.sessionFn = func(ctx context.Context, req thumbhelper.Request) (thumbhelper.Result, error) {
		return testThumbResult(t), nil
	}
	e, _ := newThumbTestEnv(t, p, "")
	in := defaultTestInput()
	in.Username = "root"
	e.submitOK(in)
	e.waitConnected("root connected")
	if err := e.app.EnableThumbnails(); err == nil || !strings.Contains(err.Error(), "root") {
		t.Fatalf("EnableThumbnails for root err = %v", err)
	}
	if p.startCount() != 0 {
		t.Fatal("root account started helper")
	}
	e.app.Disconnect()

	p2 := newFakeThumbProvider("build-1")
	p2.sessionFn = p.sessionFn
	e2, _ := newThumbTestEnv(t, p2, "")
	e2.connectOK()
	if err := e2.app.EnableThumbnails(); err != nil {
		t.Fatalf("enable: %v", err)
	}
	waitThumbActive(e2)
	tab := e2.app.primaryTab()
	a := e2.entryAt("/home/tester/a.png")
	tok := e2.app.ThumbnailRowVisible(tab, a)
	e2.pumpUntil("a thumbnail before clear", func() bool { return e2.app.ThumbnailFor(tab, a).Bitmap != nil })
	e2.pumpUntil("stats known", func() bool { return e2.app.ThumbnailState.Peek().CacheKnown })
	e2.app.ClearThumbnailCache()
	e2.pumpUntil("cache cleared", func() bool {
		s := p2.session(0)
		if s == nil {
			return false
		}
		s.mu.Lock()
		calls := s.clearCalls
		s.mu.Unlock()
		return calls == 1
	})
	e2.pumpUntil("visible row re-requested after clear", func() bool {
		return e2.app.ThumbnailFor(tab, a).Bitmap != nil
	})
	e2.app.ThumbnailRowHidden(tab, tok)
}

func TestThumbnailClientLRUBounded(t *testing.T) {
	p := newFakeThumbProvider("build-1")
	e, _ := newThumbTestEnv(t, p, "")
	res := testThumbResult(t)
	bmp, w, h, err := decodeThumbnail(res)
	if err != nil {
		t.Fatalf("decodeThumbnail: %v", err)
	}
	for i := 0; i < 260; i++ {
		key := thumbCacheKey{path: "/home/tester/img-" + string(rune('A'+i%26)) + ".png", size: int64(i), mtimeSeconds: 1}
		e.app.storeThumbnail(key, bmp, w, h)
	}
	if len(e.app.thumbCache) > thumbhelper.DefaultClientCacheItems {
		t.Fatalf("client LRU entries = %d, limit %d", len(e.app.thumbCache), thumbhelper.DefaultClientCacheItems)
	}
	if e.app.thumbCacheBytes > thumbhelper.DefaultClientCacheBytes {
		t.Fatalf("client LRU bytes = %d, limit %d", e.app.thumbCacheBytes, thumbhelper.DefaultClientCacheBytes)
	}
}

func TestThumbnailDecodeRejectsBadOutputs(t *testing.T) {
	if _, _, _, err := decodeThumbnail(thumbhelper.Result{Status: thumbhelper.StatusOK, Format: thumbhelper.FormatPNG, Data: []byte("not an image")}); err == nil {
		t.Fatal("accepted corrupt thumbnail bytes")
	}
	if _, _, _, err := decodeThumbnail(thumbhelper.Result{Status: thumbhelper.StatusOK, Format: thumbhelper.FormatJPEG, Width: 1, Height: 1, Data: testThumbPNG(t, 1, 2, 3)}); err == nil {
		t.Fatal("accepted format mismatch")
	}
}

func TestThumbnailSettingsFromConfig(t *testing.T) {
	s, err := thumbnailSettingsFromConfig(&config.ThumbnailConfig{
		MaxSide: 96, SourceMaxBytes: 8 << 20, SourceMaxPixels: 10_000_000,
		TimeoutMS: 1500, CacheMaxBytes: 64 << 20, CacheTTLHours: 12, JPEGQuality: 75,
	}, thumbhelper.Settings{})
	if err != nil {
		t.Fatalf("settings: %v", err)
	}
	if s.MaxSide != 96 || s.SourceMaxBytes != 8<<20 || s.Timeout != 1500*time.Millisecond || s.CacheTTL != 12*time.Hour || s.JPEGQuality != 75 {
		t.Fatalf("settings = %+v", s)
	}
	if _, err := thumbnailSettingsFromConfig(&config.ThumbnailConfig{MaxSide: 512}, thumbhelper.Settings{}); err == nil {
		t.Fatal("accepted invalid max_side override")
	}
	if _, err := thumbnailSettingsFromConfig(&config.ThumbnailConfig{Quality: "ultra"}, thumbhelper.Settings{}); err == nil {
		t.Fatal("accepted invalid quality preset")
	}
	low, err := thumbnailSettingsFromConfig(&config.ThumbnailConfig{Quality: config.ThumbnailQualityLow}, thumbhelper.Settings{})
	if err != nil || low.MaxSide != 128 || low.JPEGQuality != 82 {
		t.Fatalf("low preset = %+v err=%v", low, err)
	}
	med, err := thumbnailSettingsFromConfig(&config.ThumbnailConfig{Quality: config.ThumbnailQualityMedium}, thumbhelper.Settings{})
	if err != nil || med.MaxSide != 256 || med.JPEGQuality != 86 {
		t.Fatalf("medium preset = %+v err=%v", med, err)
	}
	high, err := thumbnailSettingsFromConfig(&config.ThumbnailConfig{Quality: config.ThumbnailQualityHigh}, thumbhelper.Settings{})
	if err != nil || high.MaxSide != 384 || high.JPEGQuality != 92 {
		t.Fatalf("high preset = %+v err=%v", high, err)
	}
	// Explicit non-zero fields override the named preset.
	custom, err := thumbnailSettingsFromConfig(&config.ThumbnailConfig{Quality: config.ThumbnailQualityHigh, MaxSide: 200, JPEGQuality: 70}, thumbhelper.Settings{})
	if err != nil || custom.MaxSide != 200 || custom.JPEGQuality != 70 {
		t.Fatalf("preset override = %+v err=%v", custom, err)
	}
}

func TestSetThumbnailQualityPersistsAndRestartsActiveHelper(t *testing.T) {
	p := newFakeThumbProvider("build-1")
	p.sessionFn = func(ctx context.Context, req thumbhelper.Request) (thumbhelper.Result, error) {
		return testThumbResult(t), nil
	}
	e, _ := newThumbTestEnvWithSettings(t, p, "", thumbhelper.Settings{})
	if got := e.app.ThumbnailQuality.Peek(); got != config.ThumbnailQualityMedium {
		t.Fatalf("default quality = %q, want medium", got)
	}
	if e.app.thumbSettings.MaxSide != 256 || e.app.thumbSettings.JPEGQuality != 86 {
		t.Fatalf("default settings = %+v, want 256/86", e.app.thumbSettings)
	}
	if err := e.app.SetThumbnailQuality("ultra"); err == nil {
		t.Fatal("accepted invalid quality")
	}
	// Changing quality while disabled persists and does not start the helper.
	if err := e.app.SetThumbnailQuality(config.ThumbnailQualityLow); err != nil {
		t.Fatalf("SetThumbnailQuality(low): %v", err)
	}
	if p.startCount() != 0 {
		t.Fatalf("changing quality while disabled started helper %d times", p.startCount())
	}
	if saved := e.savedConfig(); saved.Thumbnail == nil || saved.Thumbnail.Quality != config.ThumbnailQualityLow {
		t.Fatalf("saved thumbnail config = %+v, want quality=low", saved.Thumbnail)
	}

	e.connectOK()
	if err := e.app.EnableThumbnails(); err != nil {
		t.Fatalf("EnableThumbnails: %v", err)
	}
	waitThumbActive(e)
	if p.startCount() != 1 {
		t.Fatalf("starts = %d, want 1", p.startCount())
	}
	p.mu.Lock()
	firstCfg := p.configs[0].Settings
	p.mu.Unlock()
	if firstCfg.MaxSide != 128 || firstCfg.JPEGQuality != 82 {
		t.Fatalf("first helper settings = %+v, want 128/82", firstCfg)
	}

	// Pre-populate client cache and switch to high while active; helper restarts
	// with 384/92 and the client LRU is cleared.
	bmp, w, h, err := decodeThumbnail(testThumbResult(t))
	if err != nil {
		t.Fatalf("decodeThumbnail: %v", err)
	}
	e.app.storeThumbnail(thumbCacheKey{path: "/home/tester/a.png", size: 100, mtimeSeconds: 1}, bmp, w, h)
	if err := e.app.SetThumbnailQuality(config.ThumbnailQualityHigh); err != nil {
		t.Fatalf("SetThumbnailQuality(high): %v", err)
	}
	e.pumpUntil("helper restarted on quality change", func() bool {
		return p.startCount() == 2 && e.app.ThumbnailState.Peek().Active
	})
	if len(e.app.thumbCache) != 0 {
		t.Fatalf("client LRU was not cleared on quality change: %d entries", len(e.app.thumbCache))
	}
	p.mu.Lock()
	secondCfg := p.configs[1].Settings
	p.mu.Unlock()
	if secondCfg.MaxSide != 384 || secondCfg.JPEGQuality != 92 {
		t.Fatalf("restarted helper settings = %+v, want 384/92", secondCfg)
	}
	if saved := e.savedConfig(); saved.Thumbnail == nil || saved.Thumbnail.Quality != config.ThumbnailQualityHigh {
		t.Fatalf("saved thumbnail config = %+v, want quality=high", saved.Thumbnail)
	}
}

func TestThumbnailSignalIsolationAndCleanup(t *testing.T) {
	p := newFakeThumbProvider("build-1")
	e, _ := newThumbTestEnv(t, p, "")
	e.connectOK()
	tab := e.app.BrowserWindows()[0].ActiveTabPeek()
	imgA := remote.Entry{Path: "/home/tester/a.png", Name: "a.png", Size: 100, ModTime: time.Unix(10, 0), Mode: 0o644}
	imgB := remote.Entry{Path: "/home/tester/b.png", Name: "b.png", Size: 200, ModTime: time.Unix(20, 0), Mode: 0o644}

	tokA1, sigA1 := e.app.ThumbnailSignal(tab, imgA)
	tokA2, sigA2 := e.app.ThumbnailSignal(tab, imgA)
	tokB, sigB := e.app.ThumbnailSignal(tab, imgB)
	if sigA1 == nil || sigA1 != sigA2 || sigB == nil || sigA1 == sigB {
		t.Fatalf("unexpected thumbnail signals: A1=%p A2=%p B=%p", sigA1, sigA2, sigB)
	}
	keyA := thumbnailKey(imgA)
	if got := e.app.thumbVisibleByKey[keyA]; got != 2 {
		t.Fatalf("thumbVisibleByKey[a] = %d, want 2", got)
	}

	res := testThumbResult(t)
	bmp, w, h, err := decodeThumbnail(res)
	if err != nil {
		t.Fatalf("decodeThumbnail: %v", err)
	}
	e.app.storeThumbnail(keyA, bmp, w, h)
	if sigA1.Peek().Bitmap == nil {
		t.Fatal("sigA did not receive stored thumbnail")
	}
	if sigB.Peek().Bitmap != nil {
		t.Fatal("sigB was unexpectedly updated when image A arrived")
	}

	// Hiding one of two visible rows keeps the signal alive; hiding the last clears it.
	e.app.ThumbnailRowHidden(tab, tokA1)
	if e.app.thumbVisibleByKey[keyA] != 1 || e.app.thumbSignals[keyA] == nil {
		t.Fatal("keyA was dropped while a second row was still visible")
	}
	e.app.ThumbnailRowHidden(tab, tokA2)
	if _, ok := e.app.thumbVisibleByKey[keyA]; ok {
		t.Fatal("keyA remained in thumbVisibleByKey after last row hidden")
	}
	if _, ok := e.app.thumbSignals[keyA]; ok {
		t.Fatal("keyA remained in thumbSignals after last row hidden")
	}
	e.app.ThumbnailRowHidden(tab, tokB)
	if len(e.app.thumbSignals) != 0 {
		t.Fatalf("thumbSignals not empty after hiding all rows: %d", len(e.app.thumbSignals))
	}
}

func TestClearThumbnailClientCacheClearsVideoWarmups(t *testing.T) {
	p := newFakeThumbProvider("build-1")
	e, _ := newThumbTestEnv(t, p, "")
	key := videoWarmupKey{Path: "/home/tester/clip.mp4", Size: 100, ModTimeNS: 1}
	e.app.videoWarmups.put(key, 64, []byte("moov"))
	if _, ok := e.app.videoWarmups.get(key, 64, 4); !ok {
		t.Fatal("expected warmup entry before clear")
	}
	e.app.clearThumbnailClientCache()
	if _, ok := e.app.videoWarmups.get(key, 64, 4); ok {
		t.Fatal("expected warmup entry to be cleared with thumbnail cache")
	}
}
