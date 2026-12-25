package thumbhelper

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"
)

type callEvent struct {
	frame   Frame
	thumb   ThumbDataPayload
	preview ImagePreviewDataPayload
	probe   ProbeReadDataPayload
	stream  StreamDataPayload
	list    ListDirDataPayload
	video   VideoProbeDataPayload
	stats   CacheStats
	clear   ClearResult
}

type pendingCall struct {
	kind  FrameType
	ch    chan callEvent
	inbox *streamInbox
	// done is closed by unregister when the caller stops waiting (return or
	// cancellation). The read loop selects on it while delivering events so a
	// full ch can never wedge the single reader forever.
	done chan struct{}
}

type queuedFrame struct {
	frame Frame
	sent  chan error // optional, buffered; signaled after the write attempt
}

// stdioSession is the multiplexing protocol client for one helper process.
type stdioSession struct {
	manifest      Manifest
	settings      Settings
	remoteVersion string
	remoteBuildID string
	capabilities  uint32
	stdin         io.WriteCloser
	stdout        io.Reader

	// writeMu guards writeQueue/writeHead only; it is never held while writing to
	// stdin, so a stalled helper cannot block callers or the read loop.
	writeMu    sync.Mutex
	writeQueue []queuedFrame
	writeHead  int
	writeWake  chan struct{}
	writerDone chan struct{}

	mu          sync.Mutex
	nextID      uint32
	pending     map[uint32]*pendingCall
	streamSlots chan struct{}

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
		manifest:    manifest,
		settings:    settings,
		stdin:       stdin,
		stdout:      stdout,
		pending:     make(map[uint32]*pendingCall),
		streamSlots: make(chan struct{}, streamSlotsLimit),
		writeWake:   make(chan struct{}, 1),
		writerDone:  make(chan struct{}),
		done:        make(chan struct{}),
	}
	s.nextID = 100
	// Handshake frames are written synchronously before the writer goroutine
	// and read loop start, so setup failures surface immediately.
	if err := WriteFrame(s.stdin, Frame{Type: FrameHello, Payload: EncodeHello(hello)}); err != nil {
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
	gotSum := hex.EncodeToString(ack.BinarySHA256[:])
	if gotSum != expectedSHA {
		return nil, fmt.Errorf("helper executable digest %s does not match manifest %s", gotSum, expectedSHA)
	}
	if err := WriteFrame(s.stdin, Frame{Type: FrameCredit, Payload: EncodeCredit(InitialCredit)}); err != nil {
		return nil, fmt.Errorf("grant helper credit: %w", err)
	}
	s.remoteVersion = ack.Version
	s.remoteBuildID = ack.BuildID
	s.capabilities = ack.Capabilities
	go s.writerLoop()
	go s.readLoop()
	return s, nil
}

// RemoteVersion returns the helper version reported in hello_ack.
func (s *stdioSession) RemoteVersion() string { return s.remoteVersion }

// RemoteBuildID returns the helper build id reported in hello_ack.
func (s *stdioSession) RemoteBuildID() string { return s.remoteBuildID }

// Capabilities returns the HelloAck capability bitmap negotiated at startup.
func (s *stdioSession) Capabilities() uint32 { return s.capabilities }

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

// writeFrame queues a frame for the session's single writer goroutine. It
// never blocks on stdin, so neither the read loop (credit replenishment) nor a
// canceling caller can be stalled by a helper that stopped reading its input.
func (s *stdioSession) writeFrame(f Frame) error {
	return s.enqueueFrame(f, nil)
}

func (s *stdioSession) enqueueFrame(f Frame, sent chan error) error {
	s.writeMu.Lock()
	if s.isDone() {
		s.writeMu.Unlock()
		return s.failureCause()
	}
	s.writeQueue = append(s.writeQueue, queuedFrame{frame: f, sent: sent})
	s.writeMu.Unlock()
	select {
	case s.writeWake <- struct{}{}:
	default:
	}
	return nil
}

// writerLoop is the only goroutine that writes to stdin after the handshake.
// A blocked pipe stalls only this goroutine; fail() closes stdin to unblock
// it, and it exits once the session is done so no goroutine is leaked.
func (s *stdioSession) writerLoop() {
	defer close(s.writerDone)
	defer func() {
		s.writeMu.Lock()
		s.writeQueue = nil
		s.writeHead = 0
		s.writeMu.Unlock()
	}()
	var writeBuf []byte
	for {
		s.writeMu.Lock()
		if s.writeHead >= len(s.writeQueue) {
			s.writeQueue = nil
			s.writeHead = 0
			s.writeMu.Unlock()
			select {
			case <-s.writeWake:
				continue
			case <-s.done:
				return
			}
		}
		q := s.writeQueue[s.writeHead]
		s.writeQueue[s.writeHead] = queuedFrame{}
		s.writeHead++
		if s.writeHead >= len(s.writeQueue) {
			s.writeQueue = nil
			s.writeHead = 0
		} else if s.writeHead >= 32 {
			n := copy(s.writeQueue, s.writeQueue[s.writeHead:])
			clear(s.writeQueue[n:])
			s.writeQueue = s.writeQueue[:n]
			s.writeHead = 0
		}
		s.writeMu.Unlock()
		if s.isDone() {
			if q.sent != nil {
				q.sent <- s.failureCause()
			}
			return
		}
		err := writeFrameWithBuf(s.stdin, &writeBuf, q.frame)
		if cap(writeBuf) > 4096 {
			writeBuf = nil
		}
		if q.sent != nil {
			q.sent <- err
		}
		if err != nil {
			s.fail(err)
			return
		}
	}
}

func (s *stdioSession) sendCredit(n uint32) error {
	if n == 0 || n > MaxCredit {
		return protoErr("invalid credit replenishment %d", n)
	}
	return s.writeFrame(Frame{Type: FrameCredit, Payload: EncodeCredit(n)})
}

// registerNew atomically allocates a fresh request id and installs its pending
// call. Concurrent Thumbnail/CacheStats/ClearCache calls share one session, so
// allocating and reserving must happen under the same lock or two callers can
// choose the same id and collide at the helper.
func (s *stdioSession) registerNew(kind FrameType, buffer int) (uint32, *pendingCall, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.isDone() {
		return 0, nil, false
	}
	for {
		id := s.nextID
		s.nextID++
		if s.nextID == 0 {
			s.nextID = 1
		}
		if id == 0 {
			continue
		}
		if _, used := s.pending[id]; used {
			continue
		}
		pc := &pendingCall{kind: kind, ch: make(chan callEvent, buffer), done: make(chan struct{})}
		s.pending[id] = pc
		return id, pc, true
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
		// Close stdin once so a writer goroutine blocked on a full pipe (or a
		// helper that stopped reading) unwinds instead of leaking.
		if s.stdin != nil {
			_ = s.stdin.Close()
		}
	})
}

func (s *stdioSession) unregister(id uint32, pc *pendingCall) {
	s.mu.Lock()
	if s.pending[id] == pc {
		delete(s.pending, id)
	}
	s.mu.Unlock()
	close(pc.done)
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
			if pc == nil {
				// Late chunks of a request canceled by scrolling are expected
				// and silently dropped.
				continue
			}
			if pc.kind != FrameThumbData {
				s.fail(protoErr("unexpected THUMB_DATA for request expecting %s", pc.kind))
				return
			}
			if !s.deliver(pc, callEvent{frame: f, thumb: tp}) {
				return
			}
		case FrameImagePreviewData:
			tp, derr := DecodeImagePreviewData(f.Payload)
			if derr != nil {
				s.fail(derr)
				return
			}
			if werr := s.sendCredit(uint32(len(f.Payload))); werr != nil {
				s.fail(werr)
				return
			}
			if f.Flags != 0 {
				s.fail(protoErr("image_preview_data flags non-zero"))
				return
			}
			s.mu.Lock()
			pc := s.pending[f.RequestID]
			s.mu.Unlock()
			if pc == nil || pc.kind != FrameImagePreviewData {
				continue
			}
			if !s.deliver(pc, callEvent{frame: f, preview: tp}) {
				return
			}
		case FrameProbeData:
			pp, derr := DecodeProbeReadData(f.Payload)
			if derr != nil {
				s.fail(derr)
				return
			}
			if werr := s.sendCredit(uint32(len(f.Payload))); werr != nil {
				s.fail(werr)
				return
			}
			if f.Flags != 0 {
				s.fail(protoErr("probe_read_data frame flags non-zero"))
				return
			}
			s.mu.Lock()
			pc := s.pending[f.RequestID]
			s.mu.Unlock()
			if pc == nil || pc.kind != FrameProbeData {
				continue
			}
			if !s.deliver(pc, callEvent{frame: f, probe: pp}) {
				return
			}
		case FrameStreamData:
			sp, derr := DecodeStreamData(f.Payload)
			if derr != nil {
				s.fail(derr)
				return
			}
			if f.Flags != 0 {
				s.fail(protoErr("stream_data frame flags non-zero"))
				return
			}
			s.mu.Lock()
			pc := s.pending[f.RequestID]
			s.mu.Unlock()
			if pc == nil {
				continue
			}
			if pc.kind != FrameStreamData || pc.inbox == nil {
				s.fail(protoErr("stream_data for non-stream request"))
				return
			}
			if err := pc.inbox.push(callEvent{frame: f, stream: sp}, MaxStreamCredit); err != nil {
				s.fail(err)
				return
			}
		case FrameListDirData:
			ld, derr := DecodeListDirData(f.Payload)
			if derr != nil {
				s.fail(derr)
				return
			}
			if werr := s.sendCredit(uint32(len(f.Payload))); werr != nil {
				s.fail(werr)
				return
			}
			if f.Flags != 0 {
				s.fail(protoErr("list_dir_data frame flags non-zero"))
				return
			}
			s.mu.Lock()
			pc := s.pending[f.RequestID]
			s.mu.Unlock()
			if pc == nil || pc.kind != FrameListDirData {
				continue
			}
			if !s.deliver(pc, callEvent{frame: f, list: ld}) {
				return
			}
		case FrameVideoProbeData:
			vp, derr := DecodeVideoProbeData(f.Payload)
			if derr != nil {
				s.fail(derr)
				return
			}
			if werr := s.sendCredit(uint32(len(f.Payload))); werr != nil {
				s.fail(werr)
				return
			}
			if f.Flags != 0 {
				s.fail(protoErr("video_probe_data frame flags non-zero"))
				return
			}
			s.mu.Lock()
			pc := s.pending[f.RequestID]
			s.mu.Unlock()
			if pc == nil || pc.kind != FrameVideoProbeData {
				continue
			}
			if !s.deliver(pc, callEvent{frame: f, video: vp}) {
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
	return s.deliver(pc, ev)
}

// deliver hands one event to its caller. A canceled call closes pc.done, so a
// full pc.ch lets the read loop drop the late event and keep reading instead
// of deadlocking the session.
func (s *stdioSession) deliver(pc *pendingCall, ev callEvent) bool {
	select {
	case pc.ch <- ev:
		return true
	case <-pc.done:
		return !s.isDone()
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
	// One oversized path is a per-request error, not a protocol failure: reject
	// it before registering or writing so the session stays usable.
	if 24+len(req.Path) > MaxPayloadSize {
		return Result{Status: StatusInvalidRequest}, nil
	}
	id, pc, ok := s.registerNew(FrameThumbData, 16)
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
				if uint64(len(tp.Data)) > uint64(tp.TotalLen) {
					err := protoErr("thumb_data chunk overruns allocated result")
					s.fail(err)
					return Result{}, s.fatal()
				}
				if uint32(len(tp.Data)) == tp.TotalLen {
					// Common single-chunk thumbnail: reuse the frame payload
					// slice directly instead of copying into a fresh buffer.
					data = tp.Data
				} else {
					data = make([]byte, int(tp.TotalLen))
					copy(data, tp.Data)
				}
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
				if uint64(tp.Offset)+uint64(len(tp.Data)) > uint64(len(data)) {
					err := protoErr("thumb_data chunk overruns allocated result")
					s.fail(err)
					return Result{}, s.fatal()
				}
				copy(data[tp.Offset:], tp.Data)
			}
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

// ImagePreview asks the helper for a bounded downscale of a large image. The
// result carries the original orientation-corrected dimensions and is checked
// for chunk ordering, size limits and digest before being returned.
func (s *stdioSession) ImagePreview(ctx context.Context, req ImagePreviewRequest) (ImagePreviewResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if s.capabilities&CapImagePreview == 0 {
		return ImagePreviewResult{}, errors.New("helper does not support image preview")
	}
	if !ValidCanonicalPath(req.Path) || req.MaxSide <= 0 || req.MaxSide > MaxImagePreviewSide {
		return ImagePreviewResult{Status: StatusInvalidRequest}, nil
	}
	if 24+len(req.Path) > MaxPayloadSize {
		return ImagePreviewResult{Status: StatusInvalidRequest}, nil
	}
	id, pc, ok := s.registerNew(FrameImagePreviewData, 16)
	if !ok {
		return ImagePreviewResult{}, s.fatal()
	}
	defer s.unregister(id, pc)
	payload := EncodeImagePreviewRequest(ImagePreviewRequestPayload{
		MaxSide:         uint16(req.MaxSide),
		SourceSize:      req.Size,
		SourceMtimeSecs: req.ModTimeSecs,
		Path:            req.Path,
	})
	if err := s.writeFrame(Frame{Type: FrameImagePreviewReq, RequestID: id, Payload: payload}); err != nil {
		s.fail(err)
		return ImagePreviewResult{}, s.fatal()
	}

	var data []byte
	var meta ImagePreviewResult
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
				return ImagePreviewResult{}, &FatalError{Err: ctx.Err()}
			}
			return ImagePreviewResult{}, context.Canceled
		case <-s.done:
			return ImagePreviewResult{}, s.fatal()
		case ev := <-pc.ch:
			if ev.frame.RequestID != id || ev.frame.Seq != nextSeq {
				err := protoErr("image_preview_data out of order for id=%d: seq=%d want=%d", id, ev.frame.Seq, nextSeq)
				s.fail(err)
				return ImagePreviewResult{}, s.fatal()
			}
			tp := ev.preview
			if tp.Status != StatusOK {
				if nextSeq != 0 {
					err := protoErr("error status after image_preview_data chunks")
					s.fail(err)
					return ImagePreviewResult{}, s.fatal()
				}
				return ImagePreviewResult{Status: tp.Status}, nil
			}
			if nextSeq == 0 {
				if tp.Offset != 0 || len(tp.Data) == 0 {
					err := protoErr("first image_preview_data chunk must start at offset 0 with data")
					s.fail(err)
					return ImagePreviewResult{}, s.fatal()
				}
				if uint64(len(tp.Data)) > uint64(tp.TotalLen) {
					err := protoErr("image_preview_data chunk overruns allocated result")
					s.fail(err)
					return ImagePreviewResult{}, s.fatal()
				}
				if uint32(len(tp.Data)) == tp.TotalLen {
					// Common single-chunk preview: reuse the frame payload
					// slice directly instead of copying into a fresh buffer.
					data = tp.Data
				} else {
					data = make([]byte, int(tp.TotalLen))
					copy(data, tp.Data)
				}
				totalLen = tp.TotalLen
				meta = ImagePreviewResult{
					Status:     StatusOK,
					Format:     tp.Format,
					Width:      int(tp.Width),
					Height:     int(tp.Height),
					OrigWidth:  int(tp.OrigWidth),
					OrigHeight: int(tp.OrigHeight),
				}
				wantSHA = tp.SHA256
			} else {
				if tp.Offset != received ||
					tp.Format != meta.Format ||
					int(tp.Width) != meta.Width || int(tp.Height) != meta.Height ||
					int(tp.OrigWidth) != meta.OrigWidth || int(tp.OrigHeight) != meta.OrigHeight ||
					tp.SHA256 != wantSHA ||
					tp.TotalLen != totalLen {
					err := protoErr("image_preview_data chunk metadata changed mid-result")
					s.fail(err)
					return ImagePreviewResult{}, s.fatal()
				}
				if uint64(tp.Offset)+uint64(len(tp.Data)) > uint64(len(data)) {
					err := protoErr("image_preview_data chunk overruns allocated result")
					s.fail(err)
					return ImagePreviewResult{}, s.fatal()
				}
				copy(data[tp.Offset:], tp.Data)
			}
			received += uint32(len(tp.Data))
			nextSeq++
			if received == totalLen {
				sum := sha256.Sum256(data)
				if !bytes.Equal(sum[:], wantSHA[:]) {
					err := protoErr("image preview digest mismatch")
					s.fail(err)
					return ImagePreviewResult{}, s.fatal()
				}
				meta.Data = data
				return meta, nil
			}
		}
	}
}

// ProbeRead performs one remote text/binary preflight, validates every chunk
// and decompresses any LZ4 body with the protocol's hard 256 KiB ceiling.
func (s *stdioSession) ProbeRead(ctx context.Context, req ProbeReadRequest) (ProbeReadResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if s.capabilities&CapProbeRead == 0 {
		return ProbeReadResult{}, errors.New("helper does not support probe read")
	}
	if !ValidCanonicalPath(req.Path) {
		return ProbeReadResult{Status: StatusInvalidRequest}, nil
	}
	if 24+len(req.Path) > MaxPayloadSize {
		return ProbeReadResult{Status: StatusInvalidRequest}, nil
	}
	id, pc, ok := s.registerNew(FrameProbeData, 16)
	if !ok {
		return ProbeReadResult{}, s.fatal()
	}
	defer s.unregister(id, pc)
	var flags uint16
	if req.AllowCompression {
		flags = ProbeRequestFlagCompress
	}
	payload := EncodeProbeReadRequest(ProbeReadRequestPayload{
		Flags:           flags,
		SourceSize:      req.Size,
		SourceMtimeSecs: req.ModTimeSecs,
		Path:            req.Path,
	})
	if err := s.writeFrame(Frame{Type: FrameProbeReq, RequestID: id, Payload: payload}); err != nil {
		s.fail(err)
		return ProbeReadResult{}, s.fatal()
	}

	var wire []byte
	var meta ProbeReadDataPayload
	first := true
	var nextSeq uint32
	finish := func() (ProbeReadResult, error) {
		if meta.Flags&ProbeResultBinary != 0 {
			return ProbeReadResult{
				Status: StatusOK, Binary: true, FileSize: meta.FileSize, BytesRead: int64(meta.BytesRead),
			}, nil
		}
		if int(meta.RawLen) != int(meta.BytesRead) || len(wire) != int(meta.TotalLen) {
			return ProbeReadResult{}, protoErr("probe_read_data body length mismatch")
		}
		var raw []byte
		if meta.Flags&ProbeResultCompressed != 0 {
			decoded, derr := lz4Decompress(wire, int(meta.RawLen), ProbeMaxBytes)
			if derr != nil {
				return ProbeReadResult{}, protoErr("probe_read_data lz4: %v", derr)
			}
			raw = decoded
		} else {
			if len(wire) != int(meta.RawLen) {
				return ProbeReadResult{}, protoErr("probe_read_data raw length mismatch")
			}
			raw = wire
		}
		if len(raw) != int(meta.BytesRead) {
			return ProbeReadResult{}, protoErr("probe_read_data decoded length mismatch")
		}
		return ProbeReadResult{
			Status: StatusOK, Truncated: meta.Flags&ProbeResultTruncated != 0,
			FileSize: meta.FileSize, BytesRead: int64(meta.BytesRead), Raw: raw,
		}, nil
	}
	for {
		select {
		case <-ctx.Done():
			s.sendCancel(id)
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				s.fail(ctx.Err())
				return ProbeReadResult{}, &FatalError{Err: ctx.Err()}
			}
			return ProbeReadResult{}, context.Canceled
		case <-s.done:
			return ProbeReadResult{}, s.fatal()
		case ev := <-pc.ch:
			if ev.frame.RequestID != id || ev.frame.Seq != nextSeq {
				err := protoErr("probe_read_data out of order for id=%d: seq=%d want=%d", id, ev.frame.Seq, nextSeq)
				s.fail(err)
				return ProbeReadResult{}, s.fatal()
			}
			pp := ev.probe
			if pp.Status != StatusOK {
				if !first {
					err := protoErr("error status after probe_read_data chunks")
					s.fail(err)
					return ProbeReadResult{}, s.fatal()
				}
				return ProbeReadResult{Status: pp.Status}, nil
			}
			if first {
				if pp.Offset != 0 {
					err := protoErr("first probe_read_data chunk must start at offset 0")
					s.fail(err)
					return ProbeReadResult{}, s.fatal()
				}
				if pp.Flags&ProbeResultBinary != 0 && len(pp.Data) != 0 {
					err := protoErr("binary probe_read_data frame carries data")
					s.fail(err)
					return ProbeReadResult{}, s.fatal()
				}
				meta = pp
				wire = make([]byte, 0, int(pp.TotalLen))
				if pp.TotalLen == 0 {
					if len(pp.Data) != 0 {
						err := protoErr("empty probe_read_data frame carries data")
						s.fail(err)
						return ProbeReadResult{}, s.fatal()
					}
					result, ferr := finish()
					if ferr != nil {
						s.fail(ferr)
						return ProbeReadResult{}, s.fatal()
					}
					return result, nil
				}
				first = false
			} else if pp.Flags != meta.Flags || pp.Codec != meta.Codec || pp.FileSize != meta.FileSize ||
				pp.BytesRead != meta.BytesRead || pp.RawLen != meta.RawLen || pp.TotalLen != meta.TotalLen {
				err := protoErr("probe_read_data metadata changed mid-result")
				s.fail(err)
				return ProbeReadResult{}, s.fatal()
			}
			if int(pp.Offset) != len(wire) {
				err := protoErr("probe_read_data offset %d, received %d", pp.Offset, len(wire))
				s.fail(err)
				return ProbeReadResult{}, s.fatal()
			}
			wire = append(wire, pp.Data...)
			nextSeq++
			if len(wire) == int(meta.TotalLen) {
				result, ferr := finish()
				if ferr != nil {
					s.fail(ferr)
					return ProbeReadResult{}, s.fatal()
				}
				return result, nil
			}
			if len(wire) > int(meta.TotalLen) {
				err := protoErr("probe_read_data chunk overruns declared result")
				s.fail(err)
				return ProbeReadResult{}, s.fatal()
			}
		}
	}
}

// ListDir streams one batched directory listing. Cancellation sends a Cancel
// frame immediately; the helper stops its readdir loop and closes the
// directory descriptor without waiting for any worker backlog.
func (s *stdioSession) ListDir(ctx context.Context, dir string) (ListDirResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if s.capabilities&CapListDir == 0 {
		return ListDirResult{}, errors.New("helper does not support list dir")
	}
	if !ValidCanonicalPath(dir) || 8+len(dir) > MaxPayloadSize {
		return ListDirResult{Status: StatusInvalidRequest}, nil
	}
	id, pc, ok := s.registerNew(FrameListDirData, 16)
	if !ok {
		return ListDirResult{}, s.fatal()
	}
	defer s.unregister(id, pc)
	if err := s.writeFrame(Frame{Type: FrameListDirReq, RequestID: id, Payload: EncodeListDirRequest(dir)}); err != nil {
		s.fail(err)
		return ListDirResult{}, s.fatal()
	}
	var entries []DirEntry
	nextSeq := uint32(0)
	for {
		select {
		case <-ctx.Done():
			s.sendCancel(id)
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				s.fail(ctx.Err())
				return ListDirResult{}, &FatalError{Err: ctx.Err()}
			}
			return ListDirResult{}, context.Canceled
		case <-s.done:
			return ListDirResult{}, s.fatal()
		case ev := <-pc.ch:
			if ev.frame.RequestID != id || ev.frame.Seq != nextSeq {
				err := protoErr("list_dir_data out of order id=%d seq=%d want=%d", id, ev.frame.Seq, nextSeq)
				s.fail(err)
				return ListDirResult{}, s.fatal()
			}
			nextSeq++
			if ev.list.Status != StatusOK {
				if nextSeq != 1 {
					s.fail(protoErr("list_dir_data error after batches"))
					return ListDirResult{}, s.fatal()
				}
				return ListDirResult{Status: ev.list.Status}, nil
			}
			if len(entries)+len(ev.list.Entries) > 500_000 {
				s.fail(protoErr("list_dir_data exceeds 500000 entry safety limit"))
				return ListDirResult{}, s.fatal()
			}
			entries = append(entries, ev.list.Entries...)
			if ev.list.Final {
				return ListDirResult{Status: StatusOK, Entries: entries}, nil
			}
		}
	}
}

// VideoProbe runs the bounded remote container probe and returns metadata.
func (s *stdioSession) VideoProbe(ctx context.Context, req VideoProbeRequest) (VideoProbeResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if s.capabilities&CapVideoProbe == 0 {
		return VideoProbeResult{}, errors.New("helper does not support video probe")
	}
	if !ValidCanonicalPath(req.Path) || 24+len(req.Path) > MaxPayloadSize {
		return VideoProbeResult{Status: StatusInvalidRequest}, nil
	}
	id, pc, ok := s.registerNew(FrameVideoProbeData, 1)
	if !ok {
		return VideoProbeResult{}, s.fatal()
	}
	defer s.unregister(id, pc)
	if err := s.writeFrame(Frame{
		Type: FrameVideoProbeReq, RequestID: id,
		Payload: EncodeVideoProbeRequest(req.Path, req.Size, req.ModTimeSecs),
	}); err != nil {
		s.fail(err)
		return VideoProbeResult{}, s.fatal()
	}
	for {
		select {
		case <-ctx.Done():
			s.sendCancel(id)
			if errors.Is(ctx.Err(), context.DeadlineExceeded) {
				s.fail(ctx.Err())
				return VideoProbeResult{}, &FatalError{Err: ctx.Err()}
			}
			return VideoProbeResult{}, context.Canceled
		case <-s.done:
			return VideoProbeResult{}, s.fatal()
		case ev := <-pc.ch:
			if ev.frame.RequestID != id || ev.frame.Seq != 0 {
				err := protoErr("video_probe_data unexpected id/seq")
				s.fail(err)
				return VideoProbeResult{}, s.fatal()
			}
			v := ev.video
			if v.Status != StatusOK {
				return VideoProbeResult{Status: v.Status}, nil
			}
			return VideoProbeResult{
				Status: StatusOK, Container: v.Container,
				CompatibilityRisk: v.Flags&VideoFlagRisk != 0,
				MoovSeparate:      v.Flags&VideoFlagMoovSeparate != 0,
				VideoCodec:        v.VideoCodec, AudioCodec: v.AudioCodec,
				MoovOffset: v.MoovOffset, MoovLength: v.MoovLength,
			}, nil
		}
	}
}

func (s *stdioSession) roundTrip(ctx context.Context, reqType, respType FrameType) (callEvent, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	id, pc, ok := s.registerNew(respType, 1)
	if !ok {
		return callEvent{}, s.fatal()
	}
	defer s.unregister(id, pc)
	if err := s.writeFrame(Frame{Type: reqType, RequestID: id}); err != nil {
		s.fail(err)
		return callEvent{}, s.fatal()
	}
	select {
	case <-ctx.Done():
		s.sendCancel(id)
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			s.fail(ctx.Err())
			return callEvent{}, &FatalError{Err: ctx.Err()}
		}
		return callEvent{}, context.Canceled
	case <-s.done:
		return callEvent{}, s.fatal()
	case ev := <-pc.ch:
		return ev, nil
	}
}

// CacheStats asks the helper for cache usage and counters.
func (s *stdioSession) CacheStats(ctx context.Context) (CacheStats, error) {
	ev, err := s.roundTrip(ctx, FrameCacheQuery, FrameCacheStats)
	if err != nil {
		return CacheStats{}, err
	}
	return ev.stats, nil
}

// ClearCache asks the helper to remove only its own cache entries.
func (s *stdioSession) ClearCache(ctx context.Context) (ClearResult, error) {
	ev, err := s.roundTrip(ctx, FrameCacheClear, FrameCacheCleared)
	if err != nil {
		return ClearResult{}, err
	}
	return ev.clear, nil
}

// shutdown sends the fixed Shutdown frame best-effort and wakes all pending
// calls. Process wait/transport cleanup belongs to embeddedSession.Close.
func (s *stdioSession) shutdown() error {
	if s == nil {
		return nil
	}
	if !s.isDone() {
		sent := make(chan error, 1)
		if err := s.enqueueFrame(Frame{Type: FrameShutdown}, sent); err == nil {
			select {
			case <-sent:
			case <-s.done:
			case <-time.After(150 * time.Millisecond):
			}
		}
	}
	s.fail(context.Canceled)
	return nil
}

// sendCancel is best-effort and never blocks the caller: the frame joins the
// non-blocking writer queue, so a stalled helper cannot hold up scrolling or
// UI cancellation. A fatal timeout closes the whole session instead.
func (s *stdioSession) sendCancel(id uint32) {
	_ = s.writeFrame(Frame{Type: FrameCancel, RequestID: id})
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
