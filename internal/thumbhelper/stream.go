package thumbhelper

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"hash"
	"io"
	"sync"
)

const streamSlotsLimit = 2

// streamInbox decouples the single protocol read loop from a consumer that is
// slower than the helper. The helper cannot legitimately exceed the credit it
// was granted, so the queued byte ceiling is a protocol safety net rather than
// normal backpressure.
type streamInbox struct {
	mu       sync.Mutex
	queue    []callEvent
	bytes    int
	closed   bool
	closedCh chan struct{}
	wake     chan struct{}
}

func newStreamInbox() *streamInbox {
	return &streamInbox{wake: make(chan struct{}, 1), closedCh: make(chan struct{})}
}

func (b *streamInbox) signal() {
	select {
	case b.wake <- struct{}{}:
	default:
	}
}

func (b *streamInbox) push(ev callEvent, maxBytes int) error {
	b.mu.Lock()
	if b.closed {
		b.mu.Unlock()
		return nil
	}
	if b.bytes+len(ev.frame.Payload) > maxBytes {
		b.mu.Unlock()
		return protoErr("stream data exceeds negotiated credit ceiling")
	}
	b.queue = append(b.queue, ev)
	b.bytes += len(ev.frame.Payload)
	b.mu.Unlock()
	b.signal()
	return nil
}

func (b *streamInbox) pop() (callEvent, bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if len(b.queue) == 0 {
		return callEvent{}, false
	}
	ev := b.queue[0]
	b.queue[0] = callEvent{}
	b.queue = b.queue[1:]
	if len(b.queue) == 0 {
		b.queue = nil
	}
	b.bytes -= len(ev.frame.Payload)
	return ev, true
}

func (b *streamInbox) close() {
	b.mu.Lock()
	if !b.closed {
		b.closed = true
		close(b.closedCh)
	}
	b.queue = nil
	b.bytes = 0
	b.mu.Unlock()
	b.signal()
}

// Stream is one sequential helper-backed read. Read returns raw file bytes in
// order; the final raw digest from the helper is checked against the bytes the
// consumer actually received before io.EOF is exposed.
type Stream struct {
	session *stdioSession
	id      uint32
	pc      *pendingCall
	inbox   *streamInbox
	ctx     context.Context
	req     StreamReadRequest

	nextSeq uint32
	hasher  hash.Hash
	total   uint64
	rawBuf  []byte
	rawPos  int
	// payloadCredit is the wire-frame payload length whose bytes are currently
	// buffered in rawBuf. Credit is replenished only after the consumer reads
	// all raw bytes from that frame.
	payloadCredit uint32

	remoteDigest [32]byte
	hasDigest    bool
	done         bool
	readErr      error
	closeOnce    sync.Once
	releaseOnce  sync.Once
}

// OpenStream starts one helper-backed stream. At most two streams may be open
// at once, bounding aggregate helper/client stream buffering to the 8 MiB
// negotiated window budget.
func (s *stdioSession) OpenStream(ctx context.Context, req StreamReadRequest) (StreamHandle, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if s.capabilities&CapStreamRead == 0 {
		return nil, errors.New("helper does not support stream read")
	}
	if !ValidCanonicalPath(req.Path) {
		return nil, errors.New("stream path is not canonical absolute POSIX")
	}
	if 40+len(req.Path) > MaxPayloadSize {
		return nil, errors.New("stream path exceeds frame limit")
	}
	if !req.ReadToEOF && req.Offset > ^uint64(0)-req.Length {
		return nil, errors.New("stream range overflows uint64")
	}
	select {
	case s.streamSlots <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-s.done:
		return nil, s.fatal()
	}
	releaseSlot := func() {
		<-s.streamSlots
	}
	id, pc, ok := s.registerNew(FrameStreamData, 0)
	if !ok {
		releaseSlot()
		return nil, s.fatal()
	}
	inbox := newStreamInbox()
	s.mu.Lock()
	if current := s.pending[id]; current == pc {
		pc.inbox = inbox
	}
	s.mu.Unlock()
	st := &Stream{
		session: s,
		id:      id,
		pc:      pc,
		inbox:   inbox,
		ctx:     ctx,
		req:     req,
		hasher:  sha256.New(),
	}
	failOpen := func(err error) (StreamHandle, error) {
		inbox.close()
		s.unregister(id, pc)
		releaseSlot()
		st.releaseOnce.Do(func() {})
		return nil, err
	}
	var flags uint16
	if req.AdaptiveCompression {
		flags |= StreamRequestFlagAdaptive
	}
	if req.ReadToEOF {
		flags |= StreamRequestFlagReadEOF
	}
	payload := EncodeStreamReadRequest(StreamReadRequestPayload{
		Offset: req.Offset, Length: req.Length, SourceSize: req.Size, SourceMtimeSecs: req.ModTimeSecs,
		Flags: flags, Path: req.Path,
	})
	if err := s.writeFrame(Frame{Type: FrameStreamReq, RequestID: id, Payload: payload}); err != nil {
		s.fail(err)
		return failOpen(s.fatal())
	}
	if err := s.writeFrame(Frame{Type: FrameStreamCredit, RequestID: id, Payload: EncodeStreamCredit(StreamWindow)}); err != nil {
		s.fail(err)
		return failOpen(s.fatal())
	}
	return st, nil
}

func (s *Stream) releaseCurrentCredit() {
	if s.payloadCredit == 0 {
		return
	}
	n := s.payloadCredit
	s.payloadCredit = 0
	if s.session.isDone() {
		return
	}
	if err := s.session.writeFrame(Frame{
		Type: FrameStreamCredit, RequestID: s.id, Payload: EncodeStreamCredit(n),
	}); err != nil {
		// A dead session is noticed on the next event wait.
		return
	}
}

func (s *Stream) nextEvent() (callEvent, error) {
	for {
		if ev, ok := s.inbox.pop(); ok {
			return ev, nil
		}
		select {
		case <-s.inbox.closedCh:
			return callEvent{}, io.ErrClosedPipe
		case <-s.ctx.Done():
			s.session.sendCancel(s.id)
			return callEvent{}, s.ctx.Err()
		case <-s.session.done:
			return callEvent{}, s.session.fatal()
		case <-s.inbox.wake:
		}
	}
}

// Read implements io.Reader over the raw file bytes. Only a bare io.EOF marks
// a verified complete stream; transport, protocol, digest and helper status
// failures remain distinct non-EOF errors.
func (s *Stream) Read(p []byte) (int, error) {
	if s == nil {
		return 0, io.ErrClosedPipe
	}
	if len(p) == 0 {
		if s.done {
			if s.readErr != nil {
				return 0, s.readErr
			}
			return 0, io.EOF
		}
		return 0, nil
	}
	for {
		if s.rawPos < len(s.rawBuf) {
			n := copy(p, s.rawBuf[s.rawPos:])
			s.rawPos += n
			if s.rawPos == len(s.rawBuf) {
				s.rawBuf = nil
				s.rawPos = 0
				s.releaseCurrentCredit()
			}
			return n, nil
		}
		if s.done {
			if s.readErr != nil {
				return 0, s.readErr
			}
			return 0, io.EOF
		}
		ev, err := s.nextEvent()
		if err != nil {
			s.done = true
			s.readErr = err
			return 0, err
		}
		if ev.frame.RequestID != s.id || ev.frame.Seq != s.nextSeq {
			err := protoErr("stream_data out of order id=%d seq=%d want=%d", s.id, ev.frame.Seq, s.nextSeq)
			s.session.fail(err)
			s.done = true
			s.readErr = s.session.fatal()
			return 0, s.readErr
		}
		s.nextSeq++
		sp := ev.stream
		if sp.Status != StatusOK {
			s.releaseFrameCredit(len(ev.frame.Payload))
			s.done = true
			s.readErr = &StreamStatusError{Status: sp.Status}
			return 0, s.readErr
		}
		if sp.Flags&StreamFlagEOF != 0 {
			if sp.RawOffset != s.req.Offset+s.total {
				s.session.fail(protoErr("stream EOF offset mismatch"))
				s.done = true
				s.readErr = s.session.fatal()
				return 0, s.readErr
			}
			var local [32]byte
			copy(local[:], s.hasher.Sum(nil))
			if !bytes.Equal(local[:], sp.SHA256[:]) {
				s.session.fail(protoErr("stream digest mismatch"))
				s.done = true
				s.readErr = s.session.fatal()
				return 0, s.readErr
			}
			s.remoteDigest = sp.SHA256
			s.hasDigest = true
			s.releaseFrameCredit(len(ev.frame.Payload))
			s.done = true
			return 0, io.EOF
		}
		if sp.RawOffset != s.req.Offset+s.total {
			s.session.fail(protoErr("stream chunk offset mismatch: got %d want %d", sp.RawOffset, s.req.Offset+s.total))
			s.done = true
			s.readErr = s.session.fatal()
			return 0, s.readErr
		}
		var raw []byte
		switch sp.Codec {
		case ProbeCodecRaw:
			if len(sp.Data) != int(sp.RawLen) {
				s.session.fail(protoErr("stream raw chunk length mismatch"))
				s.done = true
				s.readErr = s.session.fatal()
				return 0, s.readErr
			}
			raw = sp.Data
		case ProbeCodecLZ4:
			decoded, derr := lz4Decompress(sp.Data, int(sp.RawLen), StreamMaxRawChunk)
			if derr != nil {
				s.session.fail(protoErr("stream lz4: %v", derr))
				s.done = true
				s.readErr = s.session.fatal()
				return 0, s.readErr
			}
			raw = decoded
		default:
			s.session.fail(protoErr("stream codec %d invalid", sp.Codec))
			s.done = true
			s.readErr = s.session.fatal()
			return 0, s.readErr
		}
		if len(raw) != int(sp.RawLen) || raw == nil && sp.RawLen != 0 {
			s.session.fail(protoErr("stream decoded chunk length mismatch"))
			s.done = true
			s.readErr = s.session.fatal()
			return 0, s.readErr
		}
		if _, err := s.hasher.Write(raw); err != nil {
			return 0, err
		}
		s.total += uint64(len(raw))
		s.rawBuf = raw
		s.rawPos = 0
		s.payloadCredit = uint32(len(ev.frame.Payload))
	}
}

func (s *Stream) releaseFrameCredit(n int) {
	if n <= 0 || s.session.isDone() {
		return
	}
	_ = s.session.writeFrame(Frame{Type: FrameStreamCredit, RequestID: s.id, Payload: EncodeStreamCredit(uint32(n))})
}

// Sum returns the helper's stream digest after a verified io.EOF. It is the
// SHA-256 of the raw bytes in the requested range.
func (s *Stream) Sum() ([32]byte, bool) {
	if s == nil {
		return [32]byte{}, false
	}
	return s.remoteDigest, s.hasDigest
}

// Close cancels an unfinished stream, unregisters it and releases its window
// slot. It is idempotent and safe to call after EOF.
func (s *Stream) Close() error {
	if s == nil {
		return nil
	}
	var err error
	s.closeOnce.Do(func() {
		if !s.done {
			s.session.sendCancel(s.id)
			s.done = true
			s.readErr = io.ErrClosedPipe
		}
		s.inbox.close()
		s.session.unregister(s.id, s.pc)
		s.releaseOnce.Do(func() { <-s.session.streamSlots })
	})
	return err
}
