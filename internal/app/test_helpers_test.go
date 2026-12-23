package app

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"log"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"linux-file-look/internal/config"
	"linux-file-look/internal/remote"
	"linux-file-look/internal/remote/sftpfs"
)

// defaultWait bounds every asynchronous wait in these tests. It is a failure
// deadline, not a sleep: successful tests proceed as soon as the condition is
// met.
const defaultWait = 5 * time.Second

// ---------------------------------------------------------------------------
// Main-thread dispatcher and virtual debounce timers
// ---------------------------------------------------------------------------

type fakeTimer struct {
	due      time.Duration
	fn       func()
	canceled bool
	fired    bool
}

// testScheduler stands in for ui.Context.Post/After. Posted closures are run
// only by the test goroutine; debounce timers fire only when advance is called.
type testScheduler struct {
	mu        sync.Mutex
	queue     []func()
	timers    []*fakeTimer
	now       time.Duration
	posted    int
	processed int
	wake      chan struct{}
}

func newTestScheduler() *testScheduler {
	return &testScheduler{wake: make(chan struct{}, 1)}
}

func (s *testScheduler) signal() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *testScheduler) post(fn func()) {
	if fn == nil {
		return
	}
	s.mu.Lock()
	s.queue = append(s.queue, fn)
	s.posted++
	s.mu.Unlock()
	s.signal()
}

func (s *testScheduler) after(d time.Duration, fn func()) func() {
	t := &fakeTimer{due: s.now + d, fn: fn}
	s.mu.Lock()
	s.timers = append(s.timers, t)
	s.mu.Unlock()
	return func() {
		s.mu.Lock()
		t.canceled = true
		s.mu.Unlock()
	}
}

// advance moves virtual time forward and runs every timer that became due.
// Like a UI-thread timer callback it runs on the test goroutine, so callbacks
// may start background work but must not be called concurrently with App
// methods.
func (s *testScheduler) advance(d time.Duration) {
	if d < 0 {
		panic("testScheduler: negative advance")
	}
	s.mu.Lock()
	s.now += d
	now := s.now
	var due []*fakeTimer
	for _, t := range s.timers {
		if !t.canceled && !t.fired && t.due <= now {
			t.fired = true
			due = append(due, t)
		}
	}
	s.mu.Unlock()
	for _, t := range due {
		t.fn()
	}
}

// runOne executes one already-posted closure, if any. It never sleeps.
func (s *testScheduler) runOne() bool {
	s.mu.Lock()
	if len(s.queue) == 0 {
		s.mu.Unlock()
		return false
	}
	fn := s.queue[0]
	s.queue[0] = nil
	s.queue = s.queue[1:]
	s.mu.Unlock()
	fn()
	s.mu.Lock()
	s.processed++
	s.mu.Unlock()
	return true
}

func (s *testScheduler) pendingCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.queue)
}

func (s *testScheduler) postedCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.posted
}

// takeQueued removes and returns the currently queued closures. Tests use it
// only to model an old callback delivered after the UI has moved on.
func (s *testScheduler) takeQueued() []func() {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := append([]func(){}, s.queue...)
	for i := range s.queue {
		s.queue[i] = nil
	}
	s.queue = nil
	return out
}

func (s *testScheduler) activeTimers() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, t := range s.timers {
		if !t.canceled && !t.fired {
			n++
		}
	}
	return n
}

// ---------------------------------------------------------------------------
// In-memory secrets and fake connector
// ---------------------------------------------------------------------------

type fakeSecretOp struct {
	Op    string
	Key   string
	Value string
}

type fakeSecrets struct {
	mu     sync.Mutex
	data   map[string]string
	ops    []fakeSecretOp
	getErr map[string]error
	setErr map[string]error
	delErr map[string]error
}

func newFakeSecrets() *fakeSecrets {
	return &fakeSecrets{
		data:   make(map[string]string),
		getErr: make(map[string]error),
		setErr: make(map[string]error),
		delErr: make(map[string]error),
	}
}

func (s *fakeSecrets) Get(key string) (string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.getErr[key]; err != nil {
		s.ops = append(s.ops, fakeSecretOp{Op: "get-error", Key: key})
		return "", false, err
	}
	value, found := s.data[key]
	s.ops = append(s.ops, fakeSecretOp{Op: "get", Key: key, Value: value})
	return value, found, nil
}

func (s *fakeSecrets) Set(key, value string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ops = append(s.ops, fakeSecretOp{Op: "set", Key: key, Value: value})
	if err := s.setErr[key]; err != nil {
		return err
	}
	s.data[key] = value
	return nil
}

func (s *fakeSecrets) Delete(key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ops = append(s.ops, fakeSecretOp{Op: "delete", Key: key})
	if err := s.delErr[key]; err != nil {
		return err
	}
	delete(s.data, key)
	return nil
}

func (s *fakeSecrets) failGet(key string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err == nil {
		delete(s.getErr, key)
	} else {
		s.getErr[key] = err
	}
}

func (s *fakeSecrets) failSet(key string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err == nil {
		delete(s.setErr, key)
	} else {
		s.setErr[key] = err
	}
}

func (s *fakeSecrets) failDelete(key string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err == nil {
		delete(s.delErr, key)
	} else {
		s.delErr[key] = err
	}
}

func (s *fakeSecrets) put(key, value string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.data[key] = value
}

func (s *fakeSecrets) value(key string) (string, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.data[key]
	return v, ok
}

func (s *fakeSecrets) operations() []fakeSecretOp {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]fakeSecretOp(nil), s.ops...)
}

func (s *fakeSecrets) opCount(op, key string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, o := range s.ops {
		if o.Op == op && o.Key == key {
			n++
		}
	}
	return n
}

type connectCall struct {
	ctx    context.Context
	cfg    sftpfs.Config
	prompt sftpfs.HostKeyPrompt
}

type fakeConnector struct {
	mu    sync.Mutex
	calls []connectCall
	fn    func(ctx context.Context, cfg sftpfs.Config, prompt sftpfs.HostKeyPrompt) (remote.FS, io.Closer, string, error)
}

func (c *fakeConnector) set(fn func(ctx context.Context, cfg sftpfs.Config, prompt sftpfs.HostKeyPrompt) (remote.FS, io.Closer, string, error)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.fn = fn
}

func (c *fakeConnector) Connect(ctx context.Context, cfg sftpfs.Config, prompt sftpfs.HostKeyPrompt) (remote.FS, io.Closer, string, error) {
	c.mu.Lock()
	c.calls = append(c.calls, connectCall{ctx: ctx, cfg: cfg, prompt: prompt})
	fn := c.fn
	c.mu.Unlock()
	if fn == nil {
		return nil, nil, "", errors.New("fake connector: no behavior configured")
	}
	return fn(ctx, cfg, prompt)
}

func (c *fakeConnector) callCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.calls)
}

func (c *fakeConnector) call(i int) connectCall {
	c.mu.Lock()
	defer c.mu.Unlock()
	if i < 0 || i >= len(c.calls) {
		return connectCall{}
	}
	return c.calls[i]
}

type fakeCloser struct {
	mu       sync.Mutex
	closes   int
	closeErr error
	onClose  func()
}

func (c *fakeCloser) Close() error {
	c.mu.Lock()
	c.closes++
	err := c.closeErr
	fn := c.onClose
	c.mu.Unlock()
	if fn != nil {
		fn()
	}
	return err
}

func (c *fakeCloser) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.closes
}

// ---------------------------------------------------------------------------
// In-memory remote.FS
// ---------------------------------------------------------------------------

type readerHook func(ctx context.Context, r *fakeReader, p []byte, off int64) (int, error)

type fakeReader struct {
	data     []byte
	ctx      context.Context
	mu       sync.Mutex
	readHook readerHook
	reads    int
	closes   int
	closeErr error
}

func newFakeReader(ctx context.Context, data []byte) *fakeReader {
	return &fakeReader{ctx: ctx, data: append([]byte(nil), data...)}
}

func readAtBytes(data []byte, p []byte, off int64) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if off < 0 {
		return 0, errors.New("fake reader: negative offset")
	}
	if off >= int64(len(data)) {
		return 0, io.EOF
	}
	n := copy(p, data[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (r *fakeReader) ReadAt(p []byte, off int64) (int, error) {
	r.mu.Lock()
	r.reads++
	hook := r.readHook
	ctx := r.ctx
	r.mu.Unlock()
	if hook != nil {
		return hook(ctx, r, p, off)
	}
	if ctx != nil {
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		default:
		}
	}
	return readAtBytes(r.data, p, off)
}

func (r *fakeReader) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.closes++
	return r.closeErr
}

func (r *fakeReader) readCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.reads
}

func (r *fakeReader) closeCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.closes
}

func (r *fakeReader) isClosed() bool {
	return r.closeCount() > 0
}

type fakeFS struct {
	mu          sync.Mutex
	home        string
	realPaths   map[string]string
	dirs        map[string][]remote.Entry
	files       map[string][]byte
	stats       map[string]remote.Entry
	realErrs    map[string]error
	listErrs    map[string]error
	statErrs    map[string]error
	openErrs    map[string]error
	realHook    func(ctx context.Context, p string) (string, error)
	listHook    func(ctx context.Context, dir string) ([]remote.Entry, error)
	statHook    func(ctx context.Context, p string) (remote.Entry, error)
	openHooks   map[string]func(ctx context.Context, p string) (remote.Reader, error)
	readerHooks map[string]readerHook
	realCalls   []string
	listCalls   []string
	statCalls   []string
	openCalls   []string
	readers     []*fakeReader

	// Upload bookkeeping (fakeFS also implements remote.UploadFS).
	mkdirCalls      []string
	createCalls     []string
	removeCalls     []string
	renameCalls     [][2]string
	uploadWriteHook func(ctx context.Context, p string, b []byte) (int, error)

	// Optional interactive shell hook (fakeFS also implements remote.ShellFS).
	shellOpenHook func(ctx context.Context, dir string) (remote.ShellConn, error)
}

func newFakeFS(home string) *fakeFS {
	return &fakeFS{
		home:        home,
		realPaths:   make(map[string]string),
		dirs:        make(map[string][]remote.Entry),
		files:       make(map[string][]byte),
		stats:       make(map[string]remote.Entry),
		realErrs:    make(map[string]error),
		listErrs:    make(map[string]error),
		statErrs:    make(map[string]error),
		openErrs:    make(map[string]error),
		openHooks:   make(map[string]func(ctx context.Context, p string) (remote.Reader, error)),
		readerHooks: make(map[string]readerHook),
	}
}

func (f *fakeFS) setDir(dir string, entries ...remote.Entry) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.dirs[dir] = append([]remote.Entry(nil), entries...)
}

func (f *fakeFS) setFile(p string, data []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.files[p] = append([]byte(nil), data...)
}

func (f *fakeFS) setStat(p string, entry remote.Entry) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stats[p] = entry
}

func (f *fakeFS) setReal(p, resolved string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.realPaths[p] = resolved
}

func (f *fakeFS) setListError(p string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err == nil {
		delete(f.listErrs, p)
	} else {
		f.listErrs[p] = err
	}
}

func (f *fakeFS) setStatError(p string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err == nil {
		delete(f.statErrs, p)
	} else {
		f.statErrs[p] = err
	}
}

func (f *fakeFS) setOpenError(p string, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if err == nil {
		delete(f.openErrs, p)
	} else {
		f.openErrs[p] = err
	}
}

func (f *fakeFS) setListHook(fn func(ctx context.Context, dir string) ([]remote.Entry, error)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listHook = fn
}

func (f *fakeFS) setOpenHook(p string, fn func(ctx context.Context, p string) (remote.Reader, error)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if fn == nil {
		delete(f.openHooks, p)
	} else {
		f.openHooks[p] = fn
	}
}

// setReaderHook configures the default file-backed reader returned for p.
// The hook runs on the background goroutine performing the read.
func (f *fakeFS) setReaderHook(p string, hook readerHook) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if hook == nil {
		delete(f.readerHooks, p)
	} else {
		f.readerHooks[p] = hook
	}
}

func (f *fakeFS) RealPath(ctx context.Context, p string) (string, error) {
	f.mu.Lock()
	f.realCalls = append(f.realCalls, p)
	hook := f.realHook
	err := f.realErrs[p]
	resolved, mapped := f.realPaths[p]
	home := f.home
	f.mu.Unlock()
	if hook != nil {
		return hook(ctx, p)
	}
	if err != nil {
		return "", err
	}
	if mapped {
		return resolved, nil
	}
	if p == "." || p == "" {
		if home == "" {
			return "/", nil
		}
		return home, nil
	}
	return path.Clean(p), nil
}

func (f *fakeFS) List(ctx context.Context, dir string) ([]remote.Entry, error) {
	f.mu.Lock()
	f.listCalls = append(f.listCalls, dir)
	hook := f.listHook
	err := f.listErrs[dir]
	entries, ok := f.dirs[dir]
	f.mu.Unlock()
	if hook != nil {
		return hook(ctx, dir)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, remote.Wrap(remote.KindNotExist, "list", fs.ErrNotExist)
	}
	return append([]remote.Entry(nil), entries...), nil
}

func (f *fakeFS) Stat(ctx context.Context, p string) (remote.Entry, error) {
	f.mu.Lock()
	f.statCalls = append(f.statCalls, p)
	hook := f.statHook
	err := f.statErrs[p]
	stat, hasStat := f.stats[p]
	_, hasDir := f.dirs[p]
	data, hasFile := f.files[p]
	f.mu.Unlock()
	if hook != nil {
		return hook(ctx, p)
	}
	if err := ctx.Err(); err != nil {
		return remote.Entry{}, err
	}
	if err != nil {
		return remote.Entry{}, err
	}
	if hasStat {
		return stat, nil
	}
	if hasDir {
		return dirEntry(p, time.Time{}), nil
	}
	if hasFile {
		return fileEntry(p, data, time.Time{}), nil
	}
	return remote.Entry{}, remote.Wrap(remote.KindNotExist, "stat", fs.ErrNotExist)
}

func (f *fakeFS) Open(ctx context.Context, p string) (remote.Reader, error) {
	f.mu.Lock()
	f.openCalls = append(f.openCalls, p)
	openHook := f.openHooks[p]
	err := f.openErrs[p]
	data, hasFile := f.files[p]
	readHook := f.readerHooks[p]
	f.mu.Unlock()
	if openHook != nil {
		return openHook(ctx, p)
	}
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if !hasFile {
		return nil, remote.Wrap(remote.KindNotExist, "open", fs.ErrNotExist)
	}
	reader := newFakeReader(ctx, data)
	reader.readHook = readHook
	f.mu.Lock()
	f.readers = append(f.readers, reader)
	f.mu.Unlock()
	return reader, nil
}

func (f *fakeFS) snapshot(calls []string) []string {
	return append([]string(nil), calls...)
}

func (f *fakeFS) listCallSnapshot() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.snapshot(f.listCalls)
}

func (f *fakeFS) openCallSnapshot() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.snapshot(f.openCalls)
}

func (f *fakeFS) statCallSnapshot() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.snapshot(f.statCalls)
}

func (f *fakeFS) realCallSnapshot() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.snapshot(f.realCalls)
}

func (f *fakeFS) callCount(calls []string, p string) int {
	n := 0
	for _, got := range calls {
		if got == p {
			n++
		}
	}
	return n
}

func (f *fakeFS) listCount(p string) int {
	return f.callCount(f.listCallSnapshot(), p)
}

func (f *fakeFS) openCount(p string) int {
	return f.callCount(f.openCallSnapshot(), p)
}

func (f *fakeFS) statCount(p string) int {
	return f.callCount(f.statCallSnapshot(), p)
}

func (f *fakeFS) realCount(p string) int {
	return f.callCount(f.realCallSnapshot(), p)
}

func (f *fakeFS) readerSnapshot() []*fakeReader {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]*fakeReader(nil), f.readers...)
}

func (f *fakeFS) allReadersClosed() bool {
	for _, r := range f.readerSnapshot() {
		if !r.isClosed() {
			return false
		}
	}
	return true
}

func dirEntry(p string, mod time.Time) remote.Entry {
	return remote.Entry{Path: p, Name: path.Base(p), IsDir: true, ModTime: mod, Mode: fs.ModeDir | 0o755, Type: "dir"}
}

func fileEntry(p string, data []byte, mod time.Time) remote.Entry {
	return remote.Entry{Path: p, Name: path.Base(p), Size: int64(len(data)), ModTime: mod, Mode: 0o644, Type: "file"}
}

func fileEntryWithSize(p string, size int64, mod time.Time) remote.Entry {
	return remote.Entry{Path: p, Name: path.Base(p), Size: size, ModTime: mod, Mode: 0o644, Type: "file"}
}

func symlinkEntry(p string, mod time.Time) remote.Entry {
	return remote.Entry{Path: p, Name: path.Base(p), IsSymlink: true, ModTime: mod, Mode: fs.ModeSymlink | 0o777, Type: "symlink"}
}

// ---------------------------------------------------------------------------
// Application test fixture
// ---------------------------------------------------------------------------

type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

type testEnv struct {
	t              *testing.T
	app            *App
	sched          *testScheduler
	secrets        *fakeSecrets
	connector      *fakeConnector
	fsys           *fakeFS
	closer         *fakeCloser
	dir            string
	cfgPath        string
	knownHostsPath string
	logs           *lockedBuffer
}

func newTestEnv(t *testing.T, fsys *fakeFS) *testEnv {
	t.Helper()
	return newTestEnvWithRawConfig(t, fsys, "")
}

func newTestEnvWithRawConfig(t *testing.T, fsys *fakeFS, rawConfig string) *testEnv {
	t.Helper()
	if fsys == nil {
		fsys = newFakeFS("/home/tester")
		fsys.setDir("/home/tester")
	}
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	if rawConfig != "" {
		if err := os.WriteFile(cfgPath, []byte(rawConfig), 0o600); err != nil {
			t.Fatalf("write initial config: %v", err)
		}
	}
	knownHosts := filepath.Join(dir, "known_hosts")
	sched := newTestScheduler()
	secrets := newFakeSecrets()
	closer := &fakeCloser{}
	logs := &lockedBuffer{}
	connector := &fakeConnector{}
	connector.set(func(ctx context.Context, cfg sftpfs.Config, prompt sftpfs.HostKeyPrompt) (remote.FS, io.Closer, string, error) {
		return fsys, closer, "", nil
	})
	a, err := New(Options{
		ConfigPath:     cfgPath,
		KnownHostsPath: knownHosts,
		Secrets:        secrets,
		Connector:      connector,
		Logger:         log.New(logs, "", 0),
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	a.Attach(sched.post, sched.after)
	t.Cleanup(func() { a.Shutdown() })
	return &testEnv{
		t:              t,
		app:            a,
		sched:          sched,
		secrets:        secrets,
		connector:      connector,
		fsys:           fsys,
		closer:         closer,
		dir:            dir,
		cfgPath:        cfgPath,
		knownHostsPath: knownHosts,
		logs:           logs,
	}
}

// pumpUntil drains posted UI closures while waiting for cond. It uses real
// timers only as wake-ups and as a bounded failure deadline; it never relies
// on a fixed sleep to make progress visible.
func (e *testEnv) pumpUntil(desc string, cond func() bool) {
	e.t.Helper()
	deadline := time.NewTimer(defaultWait)
	defer deadline.Stop()
	ticker := time.NewTicker(2 * time.Millisecond)
	defer ticker.Stop()
	for {
		if cond() {
			return
		}
		for e.sched.runOne() {
			if cond() {
				return
			}
		}
		select {
		case <-e.sched.wake:
		case <-ticker.C:
		case <-deadline.C:
			if cond() {
				return
			}
			e.t.Fatalf("timed out waiting for %s", desc)
		}
	}
}

// waitQuiet waits for an external goroutine condition without running any
// queued UI closures. It is used when a test deliberately holds a posted
// callback back to model delayed delivery.
func (e *testEnv) waitQuiet(desc string, cond func() bool) {
	e.t.Helper()
	deadline := time.NewTimer(defaultWait)
	defer deadline.Stop()
	ticker := time.NewTicker(2 * time.Millisecond)
	defer ticker.Stop()
	for {
		if cond() {
			return
		}
		select {
		case <-ticker.C:
		case <-deadline.C:
			if cond() {
				return
			}
			e.t.Fatalf("timed out quietly waiting for %s", desc)
		}
	}
}

// waitCloserCount waits for an asynchronous non-shutdown session close to
// finish without pumping UI callbacks.
func (e *testEnv) waitCloserCount(want int) {
	e.t.Helper()
	e.waitQuiet("session closer close", func() bool { return e.closer.count() >= want })
}

// waitDrain waits until at least target callbacks have been posted and every
// currently posted callback has run.
func (e *testEnv) waitDrain(desc string, target int) {
	e.t.Helper()
	e.pumpUntil(desc, func() bool {
		return e.sched.postedCount() >= target && e.sched.pendingCount() == 0
	})
}

func defaultTestInput() ConnectionInput {
	return ConnectionInput{
		Name:           "Test server",
		Host:           "sftp.example.test",
		Port:           22,
		Username:       "alice",
		AuthMethod:     config.AuthPassword,
		Password:       "test-password",
		RememberSecret: false,
	}
}

func (e *testEnv) submitOK(in ConnectionInput) {
	e.t.Helper()
	warning, err := e.app.SubmitConnection(in)
	if err != nil || warning != "" {
		e.t.Fatalf("SubmitConnection: warning=%q err=%v", warning, err)
	}
}

func (e *testEnv) waitConnected(desc string) {
	e.t.Helper()
	e.pumpUntil(desc, func() bool {
		return e.app.Phase.Peek() == PhaseConnected && e.app.NavPhase.Peek() == NavReady
	})
}

func (e *testEnv) connectOK() {
	e.t.Helper()
	e.submitOK(defaultTestInput())
	e.waitConnected("initial connection and directory listing")
}

// entryAt returns the listed entry for p in the legacy primary tab.
func (e *testEnv) entryAt(p string) remote.Entry {
	e.t.Helper()
	entry, ok := findEntry(e.app.Entries.Peek(), p)
	if !ok {
		e.t.Fatalf("entry %q missing from listing %v", p, entryNames(e.app.Entries.Peek()))
	}
	return entry
}

// selectedPaths returns the legacy tab's selected remote paths in
// deterministic order (the old App.SelectedPaths helper).
func selectedPaths(a *App) []string {
	return sortedKeys(a.Selected.PeekKeys())
}

// activateViewer activates the listed file p in the legacy primary tab and
// waits for its viewer. Image/video viewers appear synchronously; text
// candidates appear after the background binary preflight accepts them.
func (e *testEnv) activateViewer(p string) *Viewer {
	e.t.Helper()
	entry := e.entryAt(p)
	e.app.ActivateEntry(entry)
	e.pumpUntil("viewer for "+p, func() bool { return e.app.ViewerForPath(p) != nil })
	v := e.app.ViewerForPath(p)
	if v == nil {
		e.t.Fatalf("ActivateEntry(%q) did not open a viewer", p)
	}
	return v
}

// waitViewer drains posted UI closures until v's own preview reaches phase.
func (e *testEnv) waitViewer(desc string, v *Viewer, phase PreviewPhase) *PreviewModel {
	e.t.Helper()
	if v == nil {
		e.t.Fatalf("waitViewer(%s): nil viewer", desc)
	}
	e.pumpUntil(desc, func() bool {
		m := v.Preview.Peek()
		return m != nil && m.Phase == phase
	})
	return v.Preview.Peek()
}

// waitTabReady drains posted UI closures until t has loaded wantPath.
func (e *testEnv) waitTabReady(desc string, t *BrowserTab, wantPath string) {
	e.t.Helper()
	if t == nil {
		e.t.Fatalf("waitTabReady(%s): nil tab", desc)
	}
	e.pumpUntil(desc, func() bool {
		return t.CurrentPath.Peek() == wantPath && t.NavPhase.Peek() == NavReady
	})
}

// readyVideoURL returns the video URL of a viewer whose preview is ready.
func readyVideoURL(t *testing.T, v *Viewer) string {
	t.Helper()
	m := v.Preview.Peek()
	if m == nil || m.Phase != PreviewReady || m.Kind != PreviewVideo || m.Token == "" || m.VideoURL == "" {
		t.Fatalf("viewer %s is not a ready video: %+v", v.ID, m)
	}
	return m.VideoURL
}

func (e *testEnv) savedConfig() config.Config {
	e.t.Helper()
	cfg, warning, err := config.Load(e.cfgPath)
	if warning != "" || err != nil {
		e.t.Fatalf("load saved config: warning=%q err=%v", warning, err)
	}
	return cfg
}

func (e *testEnv) configRaw() string {
	e.t.Helper()
	data, err := os.ReadFile(e.cfgPath)
	if err != nil {
		e.t.Fatalf("read config file: %v", err)
	}
	return string(data)
}

func waitClosed(t *testing.T, ch <-chan struct{}, desc string) {
	t.Helper()
	timer := time.NewTimer(defaultWait)
	defer timer.Stop()
	select {
	case <-ch:
	case <-timer.C:
		t.Fatalf("timed out waiting for %s", desc)
	}
}

func waitValue[T any](t *testing.T, ch <-chan T, desc string) T {
	t.Helper()
	timer := time.NewTimer(defaultWait)
	defer timer.Stop()
	select {
	case v := <-ch:
		return v
	case <-timer.C:
		var zero T
		t.Fatalf("timed out waiting for %s", desc)
		return zero
	}
}

func closeChannelOnce(ch chan struct{}, once *sync.Once) {
	once.Do(func() { close(ch) })
}

func pathExists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}

func fileText(t *testing.T, p string) string {
	t.Helper()
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatalf("read %q: %v", p, err)
	}
	return string(data)
}

func containsAll(s string, parts ...string) bool {
	for _, p := range parts {
		if !strings.Contains(s, p) {
			return false
		}
	}
	return true
}

func loopbackClient() *http.Client {
	return &http.Client{
		Timeout: defaultWait,
		Transport: &http.Transport{
			Proxy: nil, // always talk directly to the app's loopback listener
		},
	}
}

func httpGetResult(url string) (int, []byte, error) {
	client := loopbackClient()
	defer client.CloseIdleConnections()
	resp, err := client.Get(url)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return resp.StatusCode, body, err
	}
	return resp.StatusCode, body, nil
}

func httpGetOK(t *testing.T, url string) (int, []byte) {
	t.Helper()
	status, body, err := httpGetResult(url)
	if err != nil {
		t.Fatalf("GET %s: %v", url, err)
	}
	return status, body
}
