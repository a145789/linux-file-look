package thumbhelper

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"
)

type callEvent struct {
	frame Frame
	thumb ThumbDataPayload
	stats CacheStats
	clear ClearResult
}

type pendingCall struct {
	kind FrameType
	ch   chan callEvent
}

// stdioSession is the multiplexing protocol client for one helper process.
type stdioSession struct {
	manifest      Manifest
	settings      Settings
	remoteVersion string
	remoteBuildID string
	stdin         io.WriteCloser
	stdout        io.Reader

	writeMu sync.Mutex

	mu      sync.Mutex
	nextID  uint32
	pending map[uint32]*pendingCall

	stateOnce sync.Once
	done      chan struct{}
	errMu     sync.Mutex
	stateErr  error
}

func newStdioSession(ctx context.Context, stdin io.WriteCloser, stdout io.Reader, manifest Manifest, settings Settings, expectedSHA string) (*stdioSession, error) {
	if stdin == nil || stdout == nil {
		return nil, errors.New("helper stdio pipes are unavailable")
	}
	hello, err := settings.Hello()
	if err != nil {
		return nil, err
	}
	s := &stdioSession{
		manifest: manifest,
		settings: settings,
		stdin:    stdin,
		stdout:   stdout,
		pending:  make(map[uint32]*pendingCall),
		done:     make(chan struct{}),
	}
	s.nextID = 100
	if err := s.writeFrame(Frame{Type: FrameHello, Payload: EncodeHello(hello)}); err != nil {
		return nil, fmt.Errorf("send helper hello: %w", err)
	}
	f, err := readFrameWithContext(ctx, stdout)
	if err != nil {
		return nil, fmt.Errorf("read helper hello_ack: %w", err)
	}
	if f.Type == FrameError {
		if ep, derr := DecodeError(f.Payload); derr == nil {
			return nil, fmt.Errorf("helper rejected handshake (%d): %s", ep.Code, ep.Message)
		}
		return nil, errors.New("helper rejected handshake")
	}
	if f.Type != FrameHelloAck || f.RequestID != 0 || f.Seq != 0 {
		return nil, protoErr("expected hello_ack with id=0 seq=0, got %s id=%d seq=%d", f.Type, f.RequestID, f.Seq)
	}
	ack, err := DecodeHelloAck(f.Payload)
	if err != nil {
		return nil, err
	}
	if ack.Protocol != uint16(ProtocolVersion) {
		return nil, fmt.Errorf("helper protocol %d does not match %d", ack.Protocol, ProtocolVersion)
	}
	if ack.UID == 0 {
		return nil, errors.New("helper refused: running as root")
	}
	if ack.Version != manifest.Version || ack.BuildID != manifest.BuildID {
		return nil, fmt.Errorf("helper identity %q/%q does not match manifest %q/%q", ack.Version, ack.BuildID, manifest.Version, manifest.BuildID)
	}
	if ack.Capabilities&RequiredCapabilities != RequiredCapabilities {
		return nil, fmt.Errorf("helper capabilities %#x lack required %#x", ack.Capabilities, RequiredCapabilities)
	}
	gotSum := fmt.Sprintf("%x", ack.BinarySHA256[:])
	if gotSum != expectedSHA {
		return nil, fmt.Errorf("helper executable digest %s does not match manifest %s", gotSum, expectedSHA)
	}
	if err := s.sendCredit(InitialCredit); err != nil {
		return nil, fmt.Errorf("grant helper credit: %w", err)
	}
	s.remoteVersion = ack.Version
	s.remoteBuildID = ack.BuildID
	go s.readLoop()
	return s, nil
}

// RemoteVersion returns the helper version reported in hello_ack.
func (s *stdioSession) RemoteVersion() string { return s.remoteVersion }

// RemoteBuildID returns the helper build id reported in hello_ack.
func (s *stdioSession) RemoteBuildID() string { return s.remoteBuildID }

func readFrameWithContext(ctx context.Context, r io.Reader) (Frame, error) {
	type result struct {
		f   Frame
		err error
	}
	ch := make(chan result, 1)
	go func() {
		f, err := ReadFrame(r)
		ch <- result{f: f, err: err}
	}()
	select {
	case res := <-ch:
		return res.f, res.err
	case <-ctx.Done():
		return Frame{}, ctx.Err()
	}
}

func (s *stdioSession) writeFrame(f Frame) error {
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if s.isDone() {
		return s.failureCause()
	}
	return WriteFrame(s.stdin, f)
}

func (s *stdioSession) sendCredit(n uint32) error {
	if n == 0 || n > MaxCredit {
		return protoErr("invalid credit replenishment %d", n)
	}
	return s.writeFrame(Frame{Type: FrameCredit, Payload: EncodeCredit(n)})
}

func (s *stdioSession) allocID() uint32 {
	for {
		id := s.nextID
		s.nextID++
		if s.nextID == 0 {
			s.nextID = 1
		}
		if id == 0 {
			continue
		}
		s.mu.Lock()
		_, used := s.pending[id]
		if !used && !s.isDone() {
			s.mu.Unlock()
			return id
		}
		s.mu.Unlock()
		if s.isDone() {
			return 0
		}
	}
}

func (s *stdioSession) isDone() bool {
	select {
	case <-s.done:
		return true
	default:
		return false
	}
}

func (s *stdioSession) failureCause() error {
	s.errMu.Lock()
	defer s.errMu.Unlock()
	if s.stateErr != nil {
		return s.stateErr
	}
	return errors.New("thumbnail helper session closed")
}

func (s *stdioSession) fatal() error {
	return &FatalError{Err: s.failureCause()}
}

func (s *stdioSession) fail(err error) {
	if err == nil {
		err = errors.New("thumbnail helper session failed")
	}
	s.stateOnce.Do(func() {
		s.errMu.Lock()
		s.stateErr = err
		s.errMu.Unlock()
		s.mu.Lock()
		s.pending = make(map[uint32]*pendingCall)
		s.mu.Unlock()
		close(s.done)
	})
}

func (s *stdioSession) register(id uint32, kind FrameType, buffer int) (*pendingCall, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.isDone() {
		return nil, false
	}
	pc := &pendingCall{kind: kind, ch: make(chan callEvent, buffer)}
	s.pending[id] = pc
	return pc, true
}

func (s *stdioSession) unregister(id uint32, pc *pendingCall) {
	s.mu.Lock()
	if s.pending[id] == pc {
		delete(s.pending, id)
	}
	s.mu.Unlock()
}

func (s *stdioSession) readLoop() {
	for {
		f, err := ReadFrame(s.stdout)
		if err != nil {
			if s.isDone() {
				return
			}
			if errors.Is(err, io.EOF) {
				s.fail(errors.New("helper closed stdout"))
			} else {
				s.fail(err)
			}
			return
		}
		if f.Type == FrameError {
			ep, derr := DecodeError(f.Payload)
			if derr != nil {
				s.fail(derr)
			} else {
				s.fail(fmt.Errorf("helper error %d: %s", ep.Code, ep.Message))
			}
			return
		}
		switch f.Type {
		case FrameThumbData:
			tp, derr := DecodeThumbData(f.Payload)
			if derr != nil {
				s.fail(derr)
				return
			}
			// The full result payload consumes credit; immediately replenish
			// what was consumed so outstanding helper credit stays bounded.
			if werr := s.sendCredit(uint32(len(f.Payload))); werr != nil {
				s.fail(werr)
				return
			}
			if tp.Status == StatusOK {
				if f.Flags != 0 {
					s.fail(protoErr("thumb_data flags non-zero"))
					return
				}
			}
			s.mu.Lock()
			pc := s.pending[f.RequestID]
			s.mu.Unlock()
			if pc == nil || pc.kind != FrameThumbData {
				// Late chunks of a request canceled by scrolling are expected
				// and silently dropped. Cache/other responses cannot arrive
				// under a ThumbData frame type.
				continue
			}
			select {
			case pc.ch <- callEvent{frame: f, thumb: tp}:
			case <-s.done:
				return
			}
		case FrameCacheStats:
			stats, derr := DecodeCacheStats(f.Payload)
			if derr != nil || f.Seq != 0 {
				if derr == nil {
					derr = protoErr("cache_stats seq must be zero")
				}
				s.fail(derr)
				return
			}
			if !s.dispatch(f.RequestID, FrameCacheStats, callEvent{frame: f, stats: stats}) {
				return
			}
		case FrameCacheCleared:
			clear, derr := DecodeCacheCleared(f.Payload)
			if derr != nil || f.Seq != 0 {
				if derr == nil {
					derr = protoErr("cache_cleared seq must be zero")
				}
				s.fail(derr)
				return
			}
			if !s.dispatch(f.RequestID, FrameCacheCleared, callEvent{frame: f, clear: clear}) {
				return
			}
		case FramePong:
			// No public ping in v1; a stray pong is a protocol violation.
			s.fail(protoErr("unexpected pong"))
			return
		default:
			s.fail(protoErr("unexpected helper frame %s", f.Type))
			return
		}
	}
}

func (s *stdioSession) dispatch(id uint32, kind FrameType, ev callEvent) bool {
	s.mu.Lock()
	pc := s.pending[id]
	s.mu.Unlock()
	if pc == nil {
		// Responses for canceled cache queries may race with cancellation.
		return true
	}
	if pc.kind != kind {
		s.fail(protoErr("response %s for request expecting %s", kind, pc.kind))
		return false
	}
	select {
	case pc.ch <- ev:
		return true
	case <-s.done:
		return false
	}
}

// Thumbnail requests one small image and validates chunk ordering, size and
// the encoded digest before returning it.
func (s *stdioSession) Thumbnail(ctx context.Context, req Request) (Result, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if !ValidCanonicalPath(req.Path) {
		return Result{Status: StatusInvalidRequest}, nil
	}
	id := s.allocID()
	if id == 0 {
		return Result{}, s.fatal()
	}
	pc, ok := s.register(id, FrameThumbData, 16)
	if !ok {
		return Result{}, s.fatal()
	}
	defer s.unregister(id, pc)
	payload := EncodeThumbRequest(ThumbRequestPayload{
		MaxSide:         uint16(s.settings.MaxSide),
		SourceSize:      req.Size,
		SourceMtimeSecs: req.ModTimeSecs,
		Path:            req.Path,
	})
	if err := s.writeFrame(Frame{Type: FrameThumbReq, RequestID: id, Payload: payload}); err != nil {
		s.fail(err)
		return Result{}, s.fatal()
	}

	var data []byte
	var meta Result
	var wantSHA [32]byte
	var totalLen uint32
	var nextSeq uint32
	var received uint32
	for {
		select {
		case <-ctx.Done():
			s.sendCancel(id)
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				s.fail(ctx.Err())
				return Result{}, &FatalError{Err: ctx.Err()}
			}
			return Result{}, context.Canceled
		case <-s.done:
			return Result{}, s.fatal()
		case ev := <-pc.ch:
			if ev.frame.RequestID != id || ev.frame.Seq != nextSeq {
				err := protoErr("thumb_data out of order for id=%d: seq=%d want=%d", id, ev.frame.Seq, nextSeq)
				s.fail(err)
				return Result{}, s.fatal()
			}
			tp := ev.thumb
			if tp.Status != StatusOK {
				if nextSeq != 0 {
					err := protoErr("error status after thumbnail chunks")
					s.fail(err)
					return Result{}, s.fatal()
				}
				return Result{Status: tp.Status}, nil
			}
			if nextSeq == 0 {
				if tp.Offset != 0 || len(tp.Data) == 0 {
					err := protoErr("first thumb_data chunk must start at offset 0 with data")
					s.fail(err)
					return Result{}, s.fatal()
				}
				data = make([]byte, int(tp.TotalLen))
				totalLen = tp.TotalLen
				meta = Result{
					Status:   StatusOK,
					Format:   tp.Format,
					Width:    int(tp.Width),
					Height:   int(tp.Height),
					CacheHit: tp.CacheHit,
				}
				wantSHA = tp.SHA256
			} else {
				if tp.Offset != received ||
					tp.Format != meta.Format ||
					int(tp.Width) != meta.Width || int(tp.Height) != meta.Height ||
					tp.SHA256 != wantSHA ||
					tp.TotalLen != totalLen {
					err := protoErr("thumb_data chunk metadata changed mid-result")
					s.fail(err)
					return Result{}, s.fatal()
				}
			}
			if uint64(tp.Offset)+uint64(len(tp.Data)) > uint64(len(data)) {
				err := protoErr("thumb_data chunk overruns allocated result")
				s.fail(err)
				return Result{}, s.fatal()
			}
			copy(data[tp.Offset:], tp.Data)
			received += uint32(len(tp.Data))
			nextSeq++
			if received == totalLen {
				sum := sha256.Sum256(data)
				if !bytes.Equal(sum[:], wantSHA[:]) {
					err := protoErr("thumbnail digest mismatch")
					s.fail(err)
					return Result{}, s.fatal()
				}
				meta.Data = data
				return meta, nil
			}
		}
	}
}

// CacheStats asks the helper for cache usage and counters.
func (s *stdioSession) CacheStats(ctx context.Context) (CacheStats, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	id := s.allocID()
	if id == 0 {
		return CacheStats{}, s.fatal()
	}
	pc, ok := s.register(id, FrameCacheStats, 1)
	if !ok {
		return CacheStats{}, s.fatal()
	}
	defer s.unregister(id, pc)
	if err := s.writeFrame(Frame{Type: FrameCacheQuery, RequestID: id}); err != nil {
		s.fail(err)
		return CacheStats{}, s.fatal()
	}
	select {
	case <-ctx.Done():
		s.sendCancel(id)
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			s.fail(ctx.Err())
			return CacheStats{}, &FatalError{Err: ctx.Err()}
		}
		return CacheStats{}, context.Canceled
	case <-s.done:
		return CacheStats{}, s.fatal()
	case ev := <-pc.ch:
		return ev.stats, nil
	}
}

// ClearCache asks the helper to remove only its own cache entries.
func (s *stdioSession) ClearCache(ctx context.Context) (ClearResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	id := s.allocID()
	if id == 0 {
		return ClearResult{}, s.fatal()
	}
	pc, ok := s.register(id, FrameCacheCleared, 1)
	if !ok {
		return ClearResult{}, s.fatal()
	}
	defer s.unregister(id, pc)
	if err := s.writeFrame(Frame{Type: FrameCacheClear, RequestID: id}); err != nil {
		s.fail(err)
		return ClearResult{}, s.fatal()
	}
	select {
	case <-ctx.Done():
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			s.fail(ctx.Err())
			return ClearResult{}, &FatalError{Err: ctx.Err()}
		}
		return ClearResult{}, context.Canceled
	case <-s.done:
		return ClearResult{}, s.fatal()
	case ev := <-pc.ch:
		return ev.clear, nil
	}
}

// shutdown sends the fixed Shutdown frame best-effort and wakes all pending
// calls. Process wait/transport cleanup belongs to embeddedSession.Close.
func (s *stdioSession) shutdown() error {
	if s == nil {
		return nil
	}
	if !s.isDone() {
		sent := make(chan struct{})
		go func() {
			_ = s.writeFrame(Frame{Type: FrameShutdown})
			close(sent)
		}()
		select {
		case <-sent:
		case <-time.After(150 * time.Millisecond):
		}
	}
	s.fail(context.Canceled)
	return nil
}

// sendCancel is best-effort and never blocks the caller: a stalled helper
// must not hold up scrolling or UI cancellation. A fatal timeout closes the
// whole session and unblocks any pending write instead.
func (s *stdioSession) sendCancel(id uint32) {
	done := make(chan struct{})
	go func() {
		_ = s.writeFrame(Frame{Type: FrameCancel, RequestID: id})
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(100 * time.Millisecond):
	}
}

// WaitForClose is a tiny test helper: it waits until the reader loop stops.
func (s *stdioSession) WaitForClose(timeout time.Duration) bool {
	if s == nil {
		return true
	}
	select {
	case <-s.done:
		return true
	case <-time.After(timeout):
		return false
	}
}
