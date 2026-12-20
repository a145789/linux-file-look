package stream

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"linux-file-look/internal/remote"
)

// patternByte is the deterministic content of every byte in a fake remote
// file: content is a pure function of the file offset, so any byte of any
// virtual (even huge) file can be verified without holding it in memory.
func patternByte(off int64) byte {
	return byte((off*31 + 7) & 0xff)
}

func patternBytes(off int64, n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = patternByte(off + int64(i))
	}
	return b
}

func fillPattern(size, off int64, p []byte) (int, error) {
	if off < 0 {
		return 0, errors.New("fake: negative offset")
	}
	if off >= size {
		return 0, io.EOF
	}
	n := len(p)
	if rem := size - off; int64(n) > rem {
		n = int(rem)
	}
	for i := 0; i < n; i++ {
		p[i] = patternByte(off + int64(i))
	}
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

// fakeFS is an in-memory remote.FS whose files are virtual (offset-pattern)
// and whose readers record every Open/ReadAt/Close for lifecycle assertions.
type fakeFS struct {
	size int64

	// Hooks and options. Set them before issuing requests.
	openHook                 func(ctx context.Context, call int, p string) error
	readHook                 func(r *fakeReader, p []byte, off int64) (int, error)
	closeHook                func(r *fakeReader)
	openReturnsDespiteCancel bool

	mu          sync.Mutex
	openCalls   int
	closeCalls  int
	active      int
	maxActive   int
	nextID      int
	readers     []*fakeReader
	openedPaths []string
}

type fakeReader struct {
	fs        *fakeFS
	id        int
	ctx       context.Context
	path      string
	closed    chan struct{}
	closeOnce sync.Once
	readHook  func(r *fakeReader, p []byte, off int64) (int, error)
	closeHook func(r *fakeReader)

	// Guarded by fs.mu.
	readCalls int
	offsets   []int64
	lens      []int
	totalRead int64
	maxChunk  int
}

func (f *fakeFS) RealPath(ctx context.Context, p string) (string, error) {
	return p, ctx.Err()
}

func (f *fakeFS) List(ctx context.Context, dir string) ([]remote.Entry, error) {
	return nil, ctx.Err()
}

func (f *fakeFS) Stat(ctx context.Context, p string) (remote.Entry, error) {
	return remote.Entry{Path: p, Size: f.size}, ctx.Err()
}

func (f *fakeFS) Open(ctx context.Context, p string) (remote.Reader, error) {
	f.mu.Lock()
	f.openCalls++
	call := f.openCalls
	f.openedPaths = append(f.openedPaths, p)
	openHook := f.openHook
	despiteCancel := f.openReturnsDespiteCancel
	f.mu.Unlock()

	if openHook != nil {
		if err := openHook(ctx, call, p); err != nil {
			return nil, err
		}
	}
	if !despiteCancel {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}

	f.mu.Lock()
	f.nextID++
	r := &fakeReader{
		fs:        f,
		id:        f.nextID,
		ctx:       ctx,
		path:      p,
		closed:    make(chan struct{}),
		readHook:  f.readHook,
		closeHook: f.closeHook,
	}
	f.active++
	if f.active > f.maxActive {
		f.maxActive = f.active
	}
	f.readers = append(f.readers, r)
	f.mu.Unlock()
	return r, nil
}

func (r *fakeReader) callCount() int {
	r.fs.mu.Lock()
	defer r.fs.mu.Unlock()
	return r.readCalls
}

func (r *fakeReader) ReadAt(p []byte, off int64) (int, error) {
	f := r.fs
	f.mu.Lock()
	r.readCalls++
	r.offsets = append(r.offsets, off)
	r.lens = append(r.lens, len(p))
	if len(p) > r.maxChunk {
		r.maxChunk = len(p)
	}
	hook := r.readHook
	f.mu.Unlock()

	var n int
	var err error
	if hook != nil {
		n, err = hook(r, p, off)
	} else {
		n, err = fillPattern(f.size, off, p)
	}

	f.mu.Lock()
	r.totalRead += int64(n)
	f.mu.Unlock()
	return n, err
}

func (r *fakeReader) Close() error {
	r.closeOnce.Do(func() {
		close(r.closed)
		f := r.fs
		f.mu.Lock()
		f.closeCalls++
		f.active--
		f.mu.Unlock()
		if r.closeHook != nil {
			r.closeHook(r)
		}
	})
	return nil
}

type readerSnapshot struct {
	ID        int
	ReadCalls int
	Offsets   []int64
	Lens      []int
	TotalRead int64
	MaxChunk  int
}

func (f *fakeFS) counts() (opens, closes, active int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.openCalls, f.closeCalls, f.active
}

func (f *fakeFS) countsAll() (opens, closes, active, maxActive int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.openCalls, f.closeCalls, f.active, f.maxActive
}

func (f *fakeFS) readerSnaps() []readerSnapshot {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]readerSnapshot, 0, len(f.readers))
	for _, r := range f.readers {
		out = append(out, readerSnapshot{
			ID:        r.id,
			ReadCalls: r.readCalls,
			Offsets:   append([]int64(nil), r.offsets...),
			Lens:      append([]int(nil), r.lens...),
			TotalRead: r.totalRead,
			MaxChunk:  r.maxChunk,
		})
	}
	return out
}

func openedPaths(f *fakeFS) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.openedPaths...)
}

func waitFor(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

type errorCall struct {
	tokenID string
	err     error
}

type errorRecorder struct {
	mu    sync.Mutex
	calls []errorCall
}

func (r *errorRecorder) handle(tokenID string, err error) {
	r.mu.Lock()
	r.calls = append(r.calls, errorCall{tokenID: tokenID, err: err})
	r.mu.Unlock()
}

func (r *errorRecorder) snapshot() []errorCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]errorCall(nil), r.calls...)
}

func (r *errorRecorder) count() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.calls)
}

type testEnv struct {
	svc    *Service
	ts     *httptest.Server
	fs     *fakeFS
	tok    Token
	client *http.Client
}

// newTestEnv starts a service and mounts its handler on an httptest server.
// The token URL is rewritten to the httptest base URL, as the contract allows
// same-package tests to set svc.baseURL.
func newTestEnv(t *testing.T, fs *fakeFS, remotePath string) *testEnv {
	t.Helper()
	svc, err := New()
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	ts := httptest.NewServer(svc.Handler())
	// Cleanups run LIFO: close the service first (aborts in-flight handlers),
	// then the httptest server, so a failing test cannot hang in ts.Close.
	t.Cleanup(ts.Close)
	t.Cleanup(func() {
		if err := svc.Close(); err != nil {
			t.Errorf("svc.Close: %v", err)
		}
	})
	svc.baseURL = ts.URL
	tok, err := svc.Activate(fs, remotePath, fs.size)
	if err != nil {
		t.Fatalf("Activate: %v", err)
	}
	return &testEnv{
		svc:    svc,
		ts:     ts,
		fs:     fs,
		tok:    tok,
		client: &http.Client{Timeout: 10 * time.Second},
	}
}

func doRequest(t *testing.T, client *http.Client, method, rawURL string, header map[string]string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, rawURL, nil)
	if err != nil {
		t.Fatalf("NewRequest(%s %s): %v", method, rawURL, err)
	}
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, rawURL, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("reading %s %s response: %v", method, rawURL, err)
	}
	return resp, body
}

// activate registers fs through env's service and checks that the returned URL
// points at the httptest server rather than the service's unused listener.
func (e *testEnv) activate(t *testing.T, fs *fakeFS, remotePath string) Token {
	t.Helper()
	tok, err := e.svc.Activate(fs, remotePath, fs.size)
	if err != nil {
		t.Fatalf("Activate(%q): %v", remotePath, err)
	}
	if tok.URL != e.ts.URL+"/v/"+tok.ID {
		t.Fatalf("Activate(%q) URL = %q, want %q", remotePath, tok.URL, e.ts.URL+"/v/"+tok.ID)
	}
	return tok
}

func waitForSignal(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
	}
}

func receiveWithin[T any](t *testing.T, ch <-chan T, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s", what)
		var zero T
		return zero
	}
}

type streamResult struct {
	status int
	body   []byte
	err    error
}

// startStreamGET begins a GET without failing the test from its goroutine.
func startStreamGET(client *http.Client, tok Token) <-chan streamResult {
	done := make(chan streamResult, 1)
	go func() {
		req, err := http.NewRequest(http.MethodGet, tok.URL, nil)
		if err != nil {
			done <- streamResult{err: err}
			return
		}
		resp, err := client.Do(req)
		if err != nil {
			done <- streamResult{err: err}
			return
		}
		body, readErr := io.ReadAll(resp.Body)
		resp.Body.Close()
		done <- streamResult{status: resp.StatusCode, body: body, err: readErr}
	}()
	return done
}

// blockingResponseWriter is a minimal ResponseWriter whose body writes block
// until either a write deadline is set in the past or the test releases them.
// It lets cancellation tests deterministically stall an HTTP body write.
type blockingResponseWriter struct {
	header      http.Header
	started     chan struct{}
	expired     chan struct{}
	released    chan struct{}
	startOnce   sync.Once
	expireOnce  sync.Once
	releaseOnce sync.Once

	mu      sync.Mutex
	status  int
	written int64
}

func newBlockingResponseWriter() *blockingResponseWriter {
	return &blockingResponseWriter{
		header:   make(http.Header),
		started:  make(chan struct{}),
		expired:  make(chan struct{}),
		released: make(chan struct{}),
	}
}

func (w *blockingResponseWriter) Header() http.Header { return w.header }

func (w *blockingResponseWriter) WriteHeader(status int) {
	w.mu.Lock()
	if w.status == 0 {
		w.status = status
	}
	w.mu.Unlock()
}

func (w *blockingResponseWriter) Write(p []byte) (int, error) {
	w.startOnce.Do(func() { close(w.started) })
	select {
	case <-w.expired:
		return 0, context.DeadlineExceeded
	case <-w.released:
		w.mu.Lock()
		w.written += int64(len(p))
		w.mu.Unlock()
		return len(p), nil
	}
}

func (w *blockingResponseWriter) SetWriteDeadline(deadline time.Time) error {
	if !deadline.IsZero() && !deadline.After(time.Now()) {
		w.expire()
	}
	return nil
}

func (w *blockingResponseWriter) expire() {
	w.expireOnce.Do(func() { close(w.expired) })
}

func (w *blockingResponseWriter) release() {
	w.releaseOnce.Do(func() { close(w.released) })
}

func (w *blockingResponseWriter) state() (status int, written int64) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.status, w.written
}
