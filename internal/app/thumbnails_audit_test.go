package app

import (
	"context"
	"errors"
	"image"
	"image/color"
	"io"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"linux-file-look/internal/remote"
	"linux-file-look/internal/thumbhelper"
)

// auditThumbSession is a controllable helper session used by the thumbnail
// concurrency, lifecycle, cache and decode regression tests.
type auditThumbSession struct {
	mu         sync.Mutex
	fn         func(context.Context, thumbhelper.Request) (thumbhelper.Result, error)
	statsFn    func(context.Context) (thumbhelper.CacheStats, error)
	clearFn    func(context.Context) (thumbhelper.ClearResult, error)
	version    string
	buildID    string
	requests   []thumbhelper.Request
	active     int
	maxActive  int
	statsCalls int
	clearCalls int
	closeCount int
}

func (s *auditThumbSession) Thumbnail(ctx context.Context, req thumbhelper.Request) (thumbhelper.Result, error) {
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

func (s *auditThumbSession) CacheStats(ctx context.Context) (thumbhelper.CacheStats, error) {
	s.mu.Lock()
	s.statsCalls++
	fn := s.statsFn
	s.mu.Unlock()
	if fn != nil {
		return fn(ctx)
	}
	return thumbhelper.CacheStats{}, nil
}

func (s *auditThumbSession) ClearCache(ctx context.Context) (thumbhelper.ClearResult, error) {
	s.mu.Lock()
	s.clearCalls++
	fn := s.clearFn
	s.mu.Unlock()
	if fn != nil {
		return fn(ctx)
	}
	return thumbhelper.ClearResult{}, nil
}

func (s *auditThumbSession) RemoteVersion() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.version
}

func (s *auditThumbSession) RemoteBuildID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buildID
}

func (s *auditThumbSession) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closeCount++
	return nil
}

func (s *auditThumbSession) snapshot() (requests int, active, maxActive, closes int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.requests), s.active, s.maxActive, s.closeCount
}

type auditThumbProvider struct {
	mu        sync.Mutex
	buildID   string
	version   string
	available bool
	startFn   func(context.Context, thumbhelper.ConnectConfig) (thumbhelper.Session, error)
	starts    int
	configs   []thumbhelper.ConnectConfig
}

func newAuditThumbProvider(build string) *auditThumbProvider {
	return &auditThumbProvider{buildID: build, version: "9.9.9", available: true}
}

func (p *auditThumbProvider) BuildID() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.buildID
}

func (p *auditThumbProvider) Version() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.version
}

func (p *auditThumbProvider) Available() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.available
}

func (p *auditThumbProvider) Start(ctx context.Context, cfg thumbhelper.ConnectConfig) (thumbhelper.Session, error) {
	p.mu.Lock()
	p.starts++
	p.configs = append(p.configs, cfg)
	fn := p.startFn
	p.mu.Unlock()
	if fn == nil {
		return nil, errors.New("auditThumbProvider: startFn not configured")
	}
	return fn(ctx, cfg)
}

func (p *auditThumbProvider) startCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.starts
}

func (p *auditThumbProvider) configsSnapshot() []thumbhelper.ConnectConfig {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]thumbhelper.ConnectConfig(nil), p.configs...)
}

func auditOKSession(t *testing.T, build string) *auditThumbSession {
	t.Helper()
	return &auditThumbSession{
		version: "9.9.9",
		buildID: build,
		fn: func(context.Context, thumbhelper.Request) (thumbhelper.Result, error) {
			return testThumbResult(t), nil
		},
	}
}

func TestInitThumbnailsPreservesConfigAndOptionsSettings(t *testing.T) {
	const raw = `{
		"schema_version": 1,
		"connections": [],
		"thumbnail": {
			"max_side": 96,
			"source_max_bytes": 8388608,
			"source_max_pixels": 10000000,
			"timeout_ms": 1500,
			"cache_max_bytes": 67108864,
			"cache_ttl_hours": 12,
			"jpeg_quality": 75
		}
	}`
	fromConfig := thumbhelper.Settings{
		MaxSide:         96,
		SourceMaxBytes:  8 << 20,
		SourceMaxPixels: 10_000_000,
		Timeout:         1500 * time.Millisecond,
		CacheMaxBytes:   64 << 20,
		CacheTTL:        12 * time.Hour,
		JPEGQuality:     75,
	}

	t.Run("config-json", func(t *testing.T) {
		p := newAuditThumbProvider("build-1")
		p.startFn = func(context.Context, thumbhelper.ConnectConfig) (thumbhelper.Session, error) {
			return auditOKSession(t, "build-1"), nil
		}
		e, _ := newThumbTestEnvWithSettings(t, p, raw, thumbhelper.Settings{})
		if e.app.thumbSettings != fromConfig {
			t.Fatalf("initial thumbSettings = %+v, want config values %+v", e.app.thumbSettings, fromConfig)
		}
		e.connectOK()
		if err := e.app.EnableThumbnails(); err != nil {
			t.Fatalf("EnableThumbnails: %v", err)
		}
		waitThumbActive(e)
		cfgs := p.configsSnapshot()
		if len(cfgs) != 1 || cfgs[0].Settings != fromConfig {
			t.Fatalf("helper ConnectConfig.Settings = %+v, want %+v", cfgs, fromConfig)
		}
	})

	t.Run("options-override", func(t *testing.T) {
		override := thumbhelper.Settings{
			MaxSide:         112,
			SourceMaxBytes:  4 << 20,
			SourceMaxPixels: 5_000_000,
			Timeout:         2 * time.Second,
			CacheMaxBytes:   32 << 20,
			CacheTTL:        24 * time.Hour,
			JPEGQuality:     60,
		}
		p := newAuditThumbProvider("build-1")
		p.startFn = func(context.Context, thumbhelper.ConnectConfig) (thumbhelper.Session, error) {
			return auditOKSession(t, "build-1"), nil
		}
		e, _ := newThumbTestEnvWithSettings(t, p, raw, override)
		if e.app.thumbSettings != override {
			t.Fatalf("initial thumbSettings = %+v, want Options override %+v", e.app.thumbSettings, override)
		}
		e.connectOK()
		if err := e.app.EnableThumbnails(); err != nil {
			t.Fatalf("EnableThumbnails: %v", err)
		}
		waitThumbActive(e)
		cfgs := p.configsSnapshot()
		if len(cfgs) != 1 || cfgs[0].Settings != override {
			t.Fatalf("helper ConnectConfig.Settings = %+v, want override %+v", cfgs, override)
		}
	})

	t.Run("defaults-when-unset", func(t *testing.T) {
		p := newAuditThumbProvider("build-1")
		e, _ := newThumbTestEnvWithSettings(t, p, "", thumbhelper.Settings{})
		if e.app.thumbSettings != thumbhelper.DefaultSettings() {
			t.Fatalf("thumbSettings = %+v, want defaults %+v", e.app.thumbSettings, thumbhelper.DefaultSettings())
		}
	})
}

func TestThumbnailCacheCommandsCaptureConnCtxBeforeGoroutine(t *testing.T) {
	// With a single P, the test goroutine performs the field swap below before
	// the spawned command goroutine can be scheduled. The fixed code captures
	// the parent context before launching it; a regression back to reading
	// a.connCtx inside the goroutine observes the replacement live context.
	previous := runtime.GOMAXPROCS(1)
	defer runtime.GOMAXPROCS(previous)

	for _, tc := range []struct {
		name string
		call func(*App)
	}{
		{name: "refresh", call: func(a *App) { a.RefreshThumbnailCache() }},
		{name: "clear", call: func(a *App) { a.ClearThumbnailCache() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var armed atomic.Bool
			gate := make(chan struct{})
			done := make(chan error, 1)
			p := newAuditThumbProvider("build-1")
			p.startFn = func(context.Context, thumbhelper.ConnectConfig) (thumbhelper.Session, error) {
				s := auditOKSession(t, "build-1")
				observe := func(ctx context.Context) error {
					if !armed.Load() {
						return nil
					}
					select {
					case <-ctx.Done():
						done <- ctx.Err()
						return ctx.Err()
					case <-gate:
						done <- nil
						return nil
					}
				}
				s.statsFn = func(ctx context.Context) (thumbhelper.CacheStats, error) {
					err := observe(ctx)
					return thumbhelper.CacheStats{UsedBytes: 1, MaxBytes: 2, Entries: 3, Enabled: true, Safe: true}, err
				}
				s.clearFn = func(ctx context.Context) (thumbhelper.ClearResult, error) {
					err := observe(ctx)
					return thumbhelper.ClearResult{RemovedEntries: 1, RemovedBytes: 1}, err
				}
				return s, nil
			}

			e, _ := newThumbTestEnvWithSettings(t, p, "", thumbhelper.DefaultSettings())
			e.connectOK()
			if err := e.app.EnableThumbnails(); err != nil {
				t.Fatalf("EnableThumbnails: %v", err)
			}
			waitThumbActive(e)
			e.pumpUntil("initial cache stats refreshed", func() bool {
				return e.app.ThumbnailState.Peek().CacheKnown
			})

			armed.Store(true)
			saved := e.app.connCtx
			replacement, cancelReplacement := context.WithCancel(context.Background())
			e.app.connCtx = replacement
			tc.call(e.app)
			e.app.connCtx = saved
			cancelReplacement()

			deadline := time.NewTimer(time.Second)
			defer deadline.Stop()
			select {
			case err := <-done:
				if !errors.Is(err, context.Canceled) {
					close(gate)
					t.Fatalf("%s used a parent context not captured at launch: err=%v", tc.name, err)
				}
			case <-deadline.C:
				close(gate)
				t.Fatalf("%s read a.connCtx inside the goroutine instead of capturing it on the UI thread", tc.name)
			}
			close(gate)
			for e.sched.runOne() {
			}
		})
	}
}

func TestStartThumbnailHelperShutdownLifecycle(t *testing.T) {
	t.Run("returns-session-after-cancel", func(t *testing.T) {
		p := newAuditThumbProvider("build-1")
		started := make(chan struct{})
		sessionCh := make(chan *auditThumbSession, 1)
		p.startFn = func(ctx context.Context, _ thumbhelper.ConnectConfig) (thumbhelper.Session, error) {
			sess := auditOKSession(t, "build-1")
			sessionCh <- sess
			close(started)
			// Ignore cancellation and return a live session once the
			// connection context has already been canceled by Shutdown.
			<-ctx.Done()
			return sess, nil
		}
		e, _ := newThumbTestEnvWithSettings(t, p, "", thumbhelper.DefaultSettings())
		e.connectOK()
		if err := e.app.EnableThumbnails(); err != nil {
			t.Fatalf("EnableThumbnails: %v", err)
		}
		waitClosed(t, started, "provider Start entered")
		sess := waitValue(t, sessionCh, "provider session")

		e.app.Shutdown()
		if _, _, _, closes := sess.snapshot(); closes != 1 {
			t.Fatalf("late session closed %d times during Shutdown, want 1", closes)
		}
		if pending := e.sched.pendingCount(); pending != 0 {
			t.Fatalf("start posted %d callbacks after cancellation, want 0", pending)
		}
	})

	t.Run("queued-callback-dropped-by-shutdown", func(t *testing.T) {
		p := newAuditThumbProvider("build-1")
		started := make(chan struct{})
		sessionCh := make(chan *auditThumbSession, 1)
		p.startFn = func(context.Context, thumbhelper.ConnectConfig) (thumbhelper.Session, error) {
			sess := auditOKSession(t, "build-1")
			sessionCh <- sess
			close(started)
			return sess, nil
		}
		e, _ := newThumbTestEnvWithSettings(t, p, "", thumbhelper.DefaultSettings())
		e.connectOK()
		if err := e.app.EnableThumbnails(); err != nil {
			t.Fatalf("EnableThumbnails: %v", err)
		}
		waitClosed(t, started, "provider Start returned")
		sess := waitValue(t, sessionCh, "provider session")
		e.waitQuiet("start callback queued without running", func() bool {
			return e.sched.pendingCount() >= 1
		})

		// The UI event loop never runs the queued callback while Shutdown is
		// waiting; the session must still be closed before Shutdown returns.
		e.app.Shutdown()
		if _, _, _, closes := sess.snapshot(); closes != 1 {
			t.Fatalf("queued session closed %d times after Shutdown, want 1", closes)
		}
		// A late callback executed after Shutdown must not Add to the
		// WaitGroup or close the session a second time.
		for e.sched.runOne() {
		}
		if _, _, _, closes := sess.snapshot(); closes != 1 {
			t.Fatalf("queued callback closed session again: closes=%d, want 1", closes)
		}
	})

	t.Run("stale-callback-cleanup", func(t *testing.T) {
		p := newAuditThumbProvider("build-1")
		started := make(chan struct{})
		sessionCh := make(chan *auditThumbSession, 1)
		p.startFn = func(context.Context, thumbhelper.ConnectConfig) (thumbhelper.Session, error) {
			sess := auditOKSession(t, "build-1")
			sessionCh <- sess
			close(started)
			return sess, nil
		}
		e, _ := newThumbTestEnvWithSettings(t, p, "", thumbhelper.DefaultSettings())
		e.connectOK()
		if err := e.app.EnableThumbnails(); err != nil {
			t.Fatalf("EnableThumbnails: %v", err)
		}
		waitClosed(t, started, "provider Start returned")
		sess := waitValue(t, sessionCh, "provider session")
		e.waitQuiet("start callback queued without running", func() bool {
			return e.sched.pendingCount() >= 1
		})
		e.app.DisableThumbnails()
		for e.sched.runOne() {
		}
		e.waitQuiet("stale start session closed", func() bool {
			_, _, _, closes := sess.snapshot()
			return closes == 1
		})
		if st := e.app.ThumbnailState.Peek(); st.Active || st.Starting || st.Enabled {
			t.Fatalf("stale start callback changed disabled status: %+v", st)
		}
	})

	t.Run("error-with-session-closed", func(t *testing.T) {
		p := newAuditThumbProvider("build-1")
		sess := auditOKSession(t, "build-1")
		p.startFn = func(context.Context, thumbhelper.ConnectConfig) (thumbhelper.Session, error) {
			return sess, errors.New("handshake failed")
		}
		e, _ := newThumbTestEnvWithSettings(t, p, "", thumbhelper.DefaultSettings())
		e.connectOK()
		if err := e.app.EnableThumbnails(); err != nil {
			t.Fatalf("EnableThumbnails: %v", err)
		}
		e.pumpUntil("start failure surfaced", func() bool {
			st := e.app.ThumbnailState.Peek()
			return !st.Starting && !st.Active && strings.Contains(st.Message, "不可用")
		})
		e.waitQuiet("session returned with error closed", func() bool {
			_, _, _, closes := sess.snapshot()
			return closes == 1
		})
	})
}

func TestThumbnailSlotHeldUntilHelperReturns(t *testing.T) {
	p := newAuditThumbProvider("build-1")
	started := make(chan string, 8)
	gates := map[string]chan struct{}{
		"/home/tester/a.png":  make(chan struct{}),
		"/home/tester/b.JPG":  make(chan struct{}),
		"/home/tester/c.webp": make(chan struct{}),
	}
	sessionCh := make(chan *auditThumbSession, 1)
	p.startFn = func(context.Context, thumbhelper.ConnectConfig) (thumbhelper.Session, error) {
		s := &auditThumbSession{version: "9.9.9", buildID: "build-1"}
		s.fn = func(_ context.Context, req thumbhelper.Request) (thumbhelper.Result, error) {
			started <- req.Path
			// Deliberately ignore context cancellation: the helper call is
			// still running on the companion session until its gate opens.
			<-gates[req.Path]
			return testThumbResult(t), nil
		}
		sessionCh <- s
		return s, nil
	}
	e, _ := newThumbTestEnvWithSettings(t, p, "", thumbhelper.DefaultSettings())
	e.connectOK()
	if err := e.app.EnableThumbnails(); err != nil {
		t.Fatalf("EnableThumbnails: %v", err)
	}
	waitThumbActive(e)
	sess := waitValue(t, sessionCh, "helper session")

	tab := e.app.primaryTab()
	a := e.entryAt("/home/tester/a.png")
	b := e.entryAt("/home/tester/b.JPG")
	c := e.entryAt("/home/tester/c.webp")
	tokA := e.app.ThumbnailRowVisible(tab, a)
	tokB := e.app.ThumbnailRowVisible(tab, b)
	tokC := e.app.ThumbnailRowVisible(tab, c)
	_ = tokB
	_ = tokC

	first := waitValue(t, started, "first helper request")
	second := waitValue(t, started, "second helper request")
	if (first != "/home/tester/a.png" && first != "/home/tester/b.JPG") ||
		(second != "/home/tester/a.png" && second != "/home/tester/b.JPG") ||
		first == second {
		t.Fatalf("first two helper requests = %q, %q, want a.png and b.JPG", first, second)
	}
	select {
	case third := <-started:
		t.Fatalf("third request %q exceeded concurrency 2", third)
	case <-time.After(30 * time.Millisecond):
	}

	// Scroll A away while its helper call keeps running. Canceling the job
	// must not release its slot or schedule C yet.
	e.app.ThumbnailRowHidden(tab, tokA)
	for e.sched.runOne() {
	}
	select {
	case extra := <-started:
		t.Fatalf("request %q started after retire before helper returned", extra)
	case <-time.After(40 * time.Millisecond):
	}
	if e.app.thumbRunning != 2 {
		t.Fatalf("thumbRunning = %d while two helper calls still running, want 2", e.app.thumbRunning)
	}
	if _, active, maxActive, _ := sess.snapshot(); active != 2 || maxActive != 2 {
		t.Fatalf("helper active=%d max=%d, want 2/2", active, maxActive)
	}

	// The retired call finally returns. Its result is dropped, its slot is
	// released, and only then does C start.
	close(gates["/home/tester/a.png"])
	var third string
	e.pumpUntil("third request after retired helper call returned", func() bool {
		select {
		case third = <-started:
			return true
		default:
			return false
		}
	})
	if third != "/home/tester/c.webp" {
		t.Fatalf("third helper request = %q, want c.webp", third)
	}
	close(gates["/home/tester/b.JPG"])
	close(gates["/home/tester/c.webp"])
	e.pumpUntil("B and C thumbnails cached", func() bool {
		return e.app.ThumbnailFor(tab, b).Bitmap != nil && e.app.ThumbnailFor(tab, c).Bitmap != nil
	})
	if v := e.app.ThumbnailFor(tab, a); v.Bitmap != nil {
		t.Fatal("late result for retired A row was published")
	}
	if _, active, maxActive, _ := sess.snapshot(); active != 0 || maxActive > thumbnailConcurrency {
		t.Fatalf("helper active=%d max=%d, want idle with max <= %d", active, maxActive, thumbnailConcurrency)
	}
}

func TestThumbnailBusyAndCanceledStatusRecover(t *testing.T) {
	p := newAuditThumbProvider("build-1")
	var attemptsMu sync.Mutex
	attempts := map[string]int{}
	p.startFn = func(context.Context, thumbhelper.ConnectConfig) (thumbhelper.Session, error) {
		s := &auditThumbSession{version: "9.9.9", buildID: "build-1"}
		s.fn = func(_ context.Context, req thumbhelper.Request) (thumbhelper.Result, error) {
			attemptsMu.Lock()
			attempts[req.Path]++
			n := attempts[req.Path]
			attemptsMu.Unlock()
			switch req.Path {
			case "/home/tester/a.png":
				if n == 1 {
					return thumbhelper.Result{Status: thumbhelper.StatusBusy}, nil
				}
			case "/home/tester/b.JPG":
				if n == 1 {
					return thumbhelper.Result{Status: thumbhelper.StatusCanceled}, nil
				}
			case "/home/tester/c.webp":
				if n <= 3 {
					return thumbhelper.Result{Status: thumbhelper.StatusBusy}, nil
				}
			}
			return testThumbResult(t), nil
		}
		return s, nil
	}
	e, _ := newThumbTestEnvWithSettings(t, p, "", thumbhelper.DefaultSettings())
	e.connectOK()
	if err := e.app.EnableThumbnails(); err != nil {
		t.Fatalf("EnableThumbnails: %v", err)
	}
	waitThumbActive(e)

	tab := e.app.primaryTab()
	a := e.entryAt("/home/tester/a.png")
	b := e.entryAt("/home/tester/b.JPG")
	c := e.entryAt("/home/tester/c.webp")
	tokA := e.app.ThumbnailRowVisible(tab, a)
	tokB := e.app.ThumbnailRowVisible(tab, b)
	tokC := e.app.ThumbnailRowVisible(tab, c)
	e.pumpUntil("busy and canceled rows eventually succeed", func() bool {
		return e.app.ThumbnailFor(tab, a).Bitmap != nil &&
			e.app.ThumbnailFor(tab, b).Bitmap != nil &&
			e.app.ThumbnailFor(tab, c).Bitmap != nil
	})
	if len(e.app.thumbFailed) != 0 {
		t.Fatalf("transient statuses were permanently cached as failed: %v", e.app.thumbFailed)
	}
	attemptsMu.Lock()
	got := map[string]int{}
	for k, v := range attempts {
		got[k] = v
	}
	attemptsMu.Unlock()
	if got["/home/tester/a.png"] != 2 || got["/home/tester/b.JPG"] != 2 || got["/home/tester/c.webp"] != 4 {
		t.Fatalf("attempt counts = %v, want a=2 b=2 c=4", got)
	}
	if st := e.app.ThumbnailState.Peek(); !st.Active {
		t.Fatalf("transient statuses disabled helper: %+v", st)
	}
	e.app.ThumbnailRowHidden(tab, tokA)
	e.app.ThumbnailRowHidden(tab, tokB)
	e.app.ThumbnailRowHidden(tab, tokC)
}

func TestThumbnailRowVisibleNilReceiver(t *testing.T) {
	var a *App
	if token := a.ThumbnailRowVisible(nil, remote.Entry{}); token != 0 {
		t.Fatalf("nil App token = %d, want 0", token)
	}
}

type fixedBoundsImage struct {
	rect image.Rectangle
}

func (img fixedBoundsImage) ColorModel() color.Model { return color.RGBAModel }

func (img fixedBoundsImage) Bounds() image.Rectangle { return img.rect }

func (img fixedBoundsImage) At(int, int) color.Color { return color.RGBA{} }

func TestDecodeThumbnailValidationAndPanicRecovery(t *testing.T) {
	valid := testThumbResult(t)
	bmp, width, height, err := decodeThumbnailWith(
		valid,
		image.DecodeConfig,
		image.Decode,
	)
	if err != nil || bmp == nil || width != 4 || height != 3 {
		t.Fatalf("valid decode = bmp=%v w=%d h=%d err=%v", bmp, width, height, err)
	}

	// Unknown / missing format tags must not fall through to sniffing.
	if _, _, _, err := decodeThumbnail(thumbhelper.Result{Status: thumbhelper.StatusOK, Format: 0, Data: valid.Data}); err == nil {
		t.Fatal("accepted unknown thumbnail format tag 0")
	}
	if _, _, _, err := decodeThumbnail(thumbhelper.Result{Status: thumbhelper.StatusOK, Format: 99, Data: valid.Data}); err == nil {
		t.Fatal("accepted unknown thumbnail format tag 99")
	}

	// A panic inside a decoder is isolated and returned as an error.
	_, w, h, err := decodeThumbnailWith(
		valid,
		image.DecodeConfig,
		func(io.Reader) (image.Image, string, error) { panic("decoder exploded") },
	)
	if err == nil || !strings.Contains(err.Error(), "panic") || w != 0 || h != 0 {
		t.Fatalf("panic decode = w=%d h=%d err=%v, want recovered error", w, h, err)
	}

	// Config format must be one of the allowed two and match the reported one.
	if _, _, _, err := decodeThumbnailWith(
		valid,
		func(io.Reader) (image.Config, string, error) {
			return image.Config{Width: 4, Height: 3}, "gif", nil
		},
		func(io.Reader) (image.Image, string, error) {
			t.Fatal("decoder ran after rejecting config format")
			return nil, "", nil
		},
	); err == nil {
		t.Fatal("accepted unsupported decoded format")
	}
	if _, _, _, err := decodeThumbnailWith(
		valid,
		func(io.Reader) (image.Config, string, error) {
			return image.Config{Width: 4, Height: 3}, "jpeg", nil
		},
		func(io.Reader) (image.Image, string, error) {
			t.Fatal("decoder ran after rejecting format mismatch")
			return nil, "", nil
		},
	); err == nil {
		t.Fatal("accepted config format mismatch")
	}

	// Decoded format must match too, even if config claimed the right one.
	if _, _, _, err := decodeThumbnailWith(
		valid,
		func(io.Reader) (image.Config, string, error) {
			return image.Config{Width: 4, Height: 3}, "png", nil
		},
		func(io.Reader) (image.Image, string, error) {
			return fixedBoundsImage{image.Rect(0, 0, 4, 3)}, "jpeg", nil
		},
	); err == nil {
		t.Fatal("accepted decoded format mismatch")
	}

	// Decoded bounds must match the checked config and stay tiny.
	for _, rect := range []image.Rectangle{
		image.Rect(0, 0, 300, 3),
		image.Rect(0, 0, 5, 3),
		image.Rect(0, 0, 4, 2),
	} {
		if _, _, _, err := decodeThumbnailWith(
			valid,
			func(io.Reader) (image.Config, string, error) {
				return image.Config{Width: 4, Height: 3}, "png", nil
			},
			func(io.Reader) (image.Image, string, error) {
				return fixedBoundsImage{rect}, "png", nil
			},
		); err == nil {
			t.Fatalf("accepted decoded bounds %v for checked 4x3 config", rect)
		}
	}
}

func TestStoreThumbnailOverwriteDeductsOldBytes(t *testing.T) {
	p := newAuditThumbProvider("build-1")
	e, _ := newThumbTestEnvWithSettings(t, p, "", thumbhelper.DefaultSettings())
	bmp, _, _, err := decodeThumbnail(testThumbResult(t))
	if err != nil {
		t.Fatalf("decodeThumbnail: %v", err)
	}
	key := thumbCacheKey{path: "/home/tester/a.png", size: 100, mtimeSeconds: 1}
	e.app.storeThumbnail(key, bmp, 4, 3)
	if want := int64(4 * 3 * 4); e.app.thumbCacheBytes != want {
		t.Fatalf("thumbCacheBytes after first store = %d, want %d", e.app.thumbCacheBytes, want)
	}
	e.app.storeThumbnail(key, bmp, 12, 7)
	if want := int64(12 * 7 * 4); e.app.thumbCacheBytes != want {
		t.Fatalf("thumbCacheBytes after overwrite = %d, want %d", e.app.thumbCacheBytes, want)
	}
	if len(e.app.thumbCache) != 1 {
		t.Fatalf("thumbCache entries after overwrite = %d, want 1", len(e.app.thumbCache))
	}
	e.app.storeThumbnail(key, bmp, 12, 7)
	if want := int64(12 * 7 * 4); e.app.thumbCacheBytes != want {
		t.Fatalf("thumbCacheBytes after identical overwrite = %d, want %d", e.app.thumbCacheBytes, want)
	}
}
