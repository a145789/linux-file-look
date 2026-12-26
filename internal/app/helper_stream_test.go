package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"linux-file-look/internal/remote"
	"linux-file-look/internal/thumbhelper"
)

type stubStreamHandle struct {
	data      []byte
	pos       int
	failAfter int
	err       error
	sum       [32]byte
	hasSum    bool
	closed    bool
}

func (h *stubStreamHandle) Read(p []byte) (int, error) {
	if h.err != nil && h.pos >= h.failAfter {
		return 0, h.err
	}
	if h.pos >= len(h.data) {
		return 0, io.EOF
	}
	limit := len(h.data)
	if h.err != nil && h.failAfter < limit {
		limit = h.failAfter
	}
	if limit <= h.pos {
		return 0, h.err
	}
	n := copy(p, h.data[h.pos:limit])
	h.pos += n
	return n, nil
}
func (h *stubStreamHandle) Close() error          { h.closed = true; return nil }
func (h *stubStreamHandle) Sum() ([32]byte, bool) { return h.sum, h.hasSum }

type stubStreamSession struct {
	caps uint32

	mu      sync.Mutex
	reqs    []thumbhelper.StreamReadRequest
	openErr error
	handle  func(req thumbhelper.StreamReadRequest) thumbhelper.StreamHandle
	closed  bool
}

func (s *stubStreamSession) Thumbnail(context.Context, thumbhelper.Request) (thumbhelper.Result, error) {
	return thumbhelper.Result{}, errors.New("not used")
}
func (s *stubStreamSession) CacheStats(context.Context) (thumbhelper.CacheStats, error) {
	return thumbhelper.CacheStats{}, errors.New("not used")
}
func (s *stubStreamSession) ClearCache(context.Context) (thumbhelper.ClearResult, error) {
	return thumbhelper.ClearResult{}, errors.New("not used")
}
func (s *stubStreamSession) RemoteVersion() string { return "1.0.0" }
func (s *stubStreamSession) RemoteBuildID() string { return "stub" }
func (s *stubStreamSession) Close() error {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	return nil
}
func (s *stubStreamSession) Capabilities() uint32 { return s.caps }
func (s *stubStreamSession) OpenStream(ctx context.Context, req thumbhelper.StreamReadRequest) (thumbhelper.StreamHandle, error) {
	s.mu.Lock()
	s.reqs = append(s.reqs, req)
	openErr := s.openErr
	fn := s.handle
	s.mu.Unlock()
	if openErr != nil {
		return nil, openErr
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return fn(req), nil
}
func (s *stubStreamSession) snapshot() []thumbhelper.StreamReadRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]thumbhelper.StreamReadRequest(nil), s.reqs...)
}
func (s *stubStreamSession) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

func fullStreamHandle(data []byte) *stubStreamHandle {
	return &stubStreamHandle{data: data, sum: sha256.Sum256(data), hasSum: true}
}

func installStubStreamSession(env *testEnv, sess *stubStreamSession) {
	a := env.app
	a.thumbSession = sess
	a.thumbActive = true
	a.thumbEpoch = 42
}

func TestDownloadUsesVerifiedHelperStream(t *testing.T) {
	home := "/home/u"
	mod := time.Unix(1700000000, 0)
	data := bytes.Repeat([]byte("stream download content\n"), 9000)
	path := home + "/big.txt"
	fsys := newFakeFS(home)
	fsys.setFile(path, data)
	fsys.setDir(home, fileEntry(path, data, mod))
	env := newTestEnv(t, fsys)
	env.connectOK()
	sess := &stubStreamSession{caps: thumbhelper.CapStreamRead, handle: func(req thumbhelper.StreamReadRequest) thumbhelper.StreamHandle {
		return fullStreamHandle(data)
	}}
	installStubStreamSession(env, sess)
	entry := remote.Entry{Path: path, Name: "big.txt", Size: int64(len(data)), ModTime: mod, Type: "file"}
	dest := filepath.Join(t.TempDir(), "out.txt")
	if err := env.app.StartDownloadEntryForGen(env.app.gen, entry, dest); err != nil {
		t.Fatalf("StartDownloadEntryForGen: %v", err)
	}
	downloadWaitNotice(env, NoticeSuccess, "helper stream download completion")
	got, err := os.ReadFile(dest)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("downloaded bytes mismatch: len=%d err=%v", len(got), err)
	}
	if _, err := os.Stat(dest + ".part"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf(".part remains after success: %v", err)
	}
	reqs := sess.snapshot()
	if len(reqs) != 1 || reqs[0].Path != path || reqs[0].Offset != 0 || reqs[0].Length != uint64(len(data)) ||
		!reqs[0].AdaptiveCompression || reqs[0].ReadToEOF || reqs[0].Size != uint64(len(data)) || reqs[0].ModTimeSecs != mod.Unix() {
		t.Fatalf("download stream request = %+v", reqs)
	}
	if opens := fsys.openCallSnapshot(); len(opens) != 0 {
		t.Fatalf("helper download also opened SFTP: %v", opens)
	}
}

func TestDownloadHelperFailureCleansPartAndKeepsMainSession(t *testing.T) {
	home := "/home/u"
	mod := time.Unix(1700000000, 0)
	data := bytes.Repeat([]byte("0123456789abcdef"), 20000)
	path := home + "/big.bin"
	fsys := newFakeFS(home)
	fsys.setFile(path, data)
	fsys.setDir(home, fileEntry(path, data, mod))
	env := newTestEnv(t, fsys)
	env.connectOK()
	sess := &stubStreamSession{caps: thumbhelper.CapStreamRead, handle: func(req thumbhelper.StreamReadRequest) thumbhelper.StreamHandle {
		return &stubStreamHandle{
			data: data, failAfter: 100_000, err: &thumbhelper.FatalError{Err: errors.New("companion dropped")},
		}
	}}
	installStubStreamSession(env, sess)
	entry := remote.Entry{Path: path, Name: "big.bin", Size: int64(len(data)), ModTime: mod, Type: "file"}
	dest := filepath.Join(t.TempDir(), "existing.bin")
	if err := os.WriteFile(dest, []byte("keep old file"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := env.app.StartDownloadEntryForGen(env.app.gen, entry, dest); err != nil {
		t.Fatalf("StartDownloadEntryForGen: %v", err)
	}
	downloadWaitFinished(env, BannerError, "helper stream failure banner")
	got, _ := os.ReadFile(dest)
	if string(got) != "keep old file" {
		t.Fatalf("failed download changed existing destination: %q", got)
	}
	if _, err := os.Stat(dest + ".part"); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf(".part remains after failure: %v", err)
	}
	if env.app.Phase.Peek() != PhaseConnected {
		t.Fatalf("helper failure disconnected main session: %v", env.app.Phase.Peek())
	}
	if env.app.thumbActive {
		t.Fatalf("fatal helper failure did not retire helper: active=%v", env.app.thumbActive)
	}
	env.pumpUntil("fatal helper session closed", sess.isClosed)
	if opens := fsys.openCallSnapshot(); len(opens) != 0 {
		t.Fatalf("aborted helper download unexpectedly opened SFTP: %v", opens)
	}
}

func TestDragOutUsesHelperStreamAndVerifiesSize(t *testing.T) {
	data := bytes.Repeat([]byte("drag stream bytes\n"), 4000)
	mod := time.Unix(1700000000, 0)
	entry := remote.Entry{Path: "/home/u/drag.txt", Name: "drag.txt", Size: int64(len(data)), ModTime: mod, Type: "file"}
	sess := &stubStreamSession{caps: thumbhelper.CapStreamRead, handle: func(req thumbhelper.StreamReadRequest) thumbhelper.StreamHandle {
		return fullStreamHandle(data)
	}}
	a := &App{dragStage: newDragStager(), background: sync.WaitGroup{}}
	item := &dragStageItem{
		entry: entry, localPath: filepath.Join(t.TempDir(), "drag.txt"),
		streamSess: sess, streamEpoch: 5,
	}
	if err := a.stageDragFile(context.Background(), newFakeFS("/home/u"), item); err != nil {
		t.Fatalf("stageDragFile helper: %v", err)
	}
	got, err := os.ReadFile(item.localPath)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("staged bytes mismatch len=%d err=%v", len(got), err)
	}
	reqs := sess.snapshot()
	if len(reqs) != 1 || !reqs[0].AdaptiveCompression || !reqs[0].ReadToEOF || reqs[0].Offset != 0 {
		t.Fatalf("drag stream request = %+v", reqs)
	}
}

func TestHelperRangeReaderStreamsRawAndFallsBackToSftp(t *testing.T) {
	home := "/home/u"
	mod := time.Unix(1700000000, 0)
	data := bytes.Repeat([]byte("video-range-bytes"), 5000)
	path := home + "/clip.mp4"
	fsys := newFakeFS(home)
	fsys.setFile(path, data)
	entry := remote.Entry{Path: path, Name: "clip.mp4", Size: int64(len(data)), ModTime: mod, Type: "file"}
	base := &helperStreamFS{base: fsys, sess: nil, epoch: 5, entry: entry}
	sess := &stubStreamSession{caps: thumbhelper.CapStreamRead, handle: func(req thumbhelper.StreamReadRequest) thumbhelper.StreamHandle {
		return fullStreamHandle(data[req.Offset : req.Offset+req.Length])
	}}
	base.sess = sess
	rd, err := base.Open(context.Background(), path)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	p := make([]byte, 4096)
	n, err := rd.ReadAt(p, 1000)
	if err != nil || n != len(p) || !bytes.Equal(p, data[1000:1000+len(p)]) {
		t.Fatalf("helper range ReadAt n=%d err=%v", n, err)
	}
	reqs := sess.snapshot()
	if len(reqs) != 1 || reqs[0].Offset != 1000 || reqs[0].Length != uint64(len(p)) ||
		reqs[0].AdaptiveCompression || reqs[0].ReadToEOF {
		t.Fatalf("video stream request = %+v", reqs)
	}
	_ = rd.Close()

	// Non-fatal helper status: fallback reads the same range over main SFTP.
	fatalCalls := 0
	sess = &stubStreamSession{caps: thumbhelper.CapStreamRead, handle: func(req thumbhelper.StreamReadRequest) thumbhelper.StreamHandle {
		return &stubStreamHandle{
			data: data[req.Offset : req.Offset+req.Length], failAfter: 0,
			err: &thumbhelper.StreamStatusError{Status: thumbhelper.StatusIOError},
		}
	}}
	base = &helperStreamFS{base: fsys, sess: sess, epoch: 5, entry: entry, onFatal: func(uint64, error) { fatalCalls++ }}
	rd, _ = base.Open(context.Background(), path)
	p = make([]byte, 2048)
	n, err = rd.ReadAt(p, 2000)
	if err != nil || n != len(p) || !bytes.Equal(p, data[2000:2000+len(p)]) {
		t.Fatalf("fallback ReadAt n=%d err=%v", n, err)
	}
	if fatalCalls != 0 {
		t.Fatalf("non-fatal helper status called onFatal %d times", fatalCalls)
	}
	_ = rd.Close()

	// Fatal helper error reports once, then SFTP fallback still succeeds.
	sess = &stubStreamSession{caps: thumbhelper.CapStreamRead, handle: func(req thumbhelper.StreamReadRequest) thumbhelper.StreamHandle {
		h := &stubStreamHandle{data: data[req.Offset : req.Offset+req.Length], failAfter: 0}
		h.err = &thumbhelper.FatalError{Err: errors.New("helper lost")}
		return h
	}}
	base = &helperStreamFS{base: fsys, sess: sess, epoch: 5, entry: entry, onFatal: func(uint64, error) { fatalCalls++ }}
	rd, _ = base.Open(context.Background(), path)
	p = make([]byte, 1024)
	n, err = rd.ReadAt(p, 300)
	if err != nil || n != len(p) || !bytes.Equal(p, data[300:300+len(p)]) {
		t.Fatalf("fatal fallback ReadAt n=%d err=%v", n, err)
	}
	if fatalCalls != 1 {
		t.Fatalf("fatal helper fallback onFatal calls = %d, want 1", fatalCalls)
	}
	_ = rd.Close()
}
