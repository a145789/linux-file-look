package thumbhelper

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// TestClientConcurrentRequestsUseUniqueIDs runs thumbnail and cache calls on
// one session at the same time. Before allocation reserved ids atomically,
// overlapping callers could pick the same id; the helper then rejected the
// duplicate and the whole session was treated as fatally broken.
func TestClientConcurrentRequestsUseUniqueIDs(t *testing.T) {
	payload := bytes.Repeat([]byte{1}, 64)
	sum := sha256.Sum256(payload)
	for round := 0; round < 200; round++ {
		var mu sync.Mutex
		seen := make(map[uint32]bool)
		duplicate := false

		s, _, cleanup := newFakeHelper(t, func(h *fakeHelper) {
			h.expect(t, FrameHello)
			h.sendAck(t)
			h.expect(t, FrameCredit)
			for {
				f, ok := <-h.in
				if !ok {
					return
				}
				if f.Type == FrameCredit {
					continue
				}
				if f.Type == FrameShutdown {
					return
				}
				mu.Lock()
				if f.RequestID == 0 || seen[f.RequestID] {
					duplicate = true
				}
				seen[f.RequestID] = true
				mu.Unlock()
				if duplicate {
					_ = WriteFrame(h.out, Frame{Type: FrameError, Payload: EncodeError(ErrorPayload{Code: 1, Message: "duplicate request id"})})
					return
				}
				switch f.Type {
				case FrameThumbReq:
					td := ThumbDataPayload{
						Status: StatusOK, Format: FormatPNG, Width: 4, Height: 3,
						TotalLen: uint32(len(payload)), SHA256: sum, Data: payload,
					}
					if err := WriteFrame(h.out, Frame{Type: FrameThumbData, RequestID: f.RequestID, Seq: 0, Payload: EncodeThumbData(td)}); err != nil {
						return
					}
				case FrameCacheQuery:
					stats := CacheStats{UsedBytes: 10, MaxBytes: 100, Entries: 1, Enabled: true, Safe: true}
					if err := WriteFrame(h.out, Frame{Type: FrameCacheStats, RequestID: f.RequestID, Payload: EncodeCacheStats(stats)}); err != nil {
						return
					}
				case FrameCacheClear:
					if err := WriteFrame(h.out, Frame{Type: FrameCacheCleared, RequestID: f.RequestID, Payload: EncodeCacheCleared(ClearResult{RemovedBytes: 10, RemovedEntries: 1})}); err != nil {
						return
					}
				default:
					_ = WriteFrame(h.out, Frame{Type: FrameError, Payload: EncodeError(ErrorPayload{Code: 1, Message: "unexpected client frame"})})
					return
				}
			}
		})

		start := make(chan struct{})
		var wg sync.WaitGroup
		errs := make(chan error, 10)
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func(i int) {
				defer wg.Done()
				<-start
				ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
				defer cancel()
				res, err := s.Thumbnail(ctx, Request{Path: "/home/tester/" + string(rune('a'+i)) + ".png", Size: 1})
				if err == nil && (res.Status != StatusOK || !bytes.Equal(res.Data, payload)) {
					err = context.DeadlineExceeded
				}
				if err != nil {
					errs <- err
				}
			}(i)
		}
		wg.Add(2)
		go func() {
			defer wg.Done()
			<-start
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			stats, err := s.CacheStats(ctx)
			if err == nil && stats.UsedBytes != 10 {
				err = context.DeadlineExceeded
			}
			if err != nil {
				errs <- err
			}
		}()
		go func() {
			defer wg.Done()
			<-start
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel()
			cleared, err := s.ClearCache(ctx)
			if err == nil && cleared.RemovedEntries != 1 {
				err = context.DeadlineExceeded
			}
			if err != nil {
				errs <- err
			}
		}()
		close(start)
		wg.Wait()
		cleanup()

		mu.Lock()
		dup := duplicate
		mu.Unlock()
		if dup {
			t.Fatalf("round %d: duplicate or zero request id observed", round)
		}
		select {
		case err := <-errs:
			t.Fatalf("round %d: concurrent request failed: %v", round, err)
		default:
		}
	}
}

// gateWriter wraps the client's stdin writer so a test can make subsequent
// writes block until released, simulating a helper/SSH channel that stopped
// draining stdin. Closing the gate (or the wrapper) unblocks writers.
type gateWriter struct {
	target      io.WriteCloser
	block       atomic.Bool
	blocked     chan struct{}
	release     chan struct{}
	closed      chan struct{}
	closeOnce   sync.Once
	releaseOnce sync.Once
}

func newGateWriter(target io.WriteCloser) *gateWriter {
	return &gateWriter{
		target:  target,
		blocked: make(chan struct{}, 1),
		release: make(chan struct{}),
		closed:  make(chan struct{}),
	}
}

func (g *gateWriter) Write(p []byte) (int, error) {
	if g.block.Load() {
		select {
		case g.blocked <- struct{}{}:
		default:
		}
		select {
		case <-g.release:
		case <-g.closed:
			return 0, io.ErrClosedPipe
		}
	}
	return g.target.Write(p)
}

func (g *gateWriter) Close() error {
	g.closeOnce.Do(func() { close(g.closed) })
	return g.target.Close()
}

func (g *gateWriter) unblock() {
	g.releaseOnce.Do(func() { close(g.release) })
}

// TestReadLoopDeliversWhileStdinWriteIsBlocked proves the reader keeps
// consuming helper frames while the single writer goroutine is stuck writing
// a request to stdin.
func TestReadLoopDeliversWhileStdinWriteIsBlocked(t *testing.T) {
	gateCh := make(chan *gateWriter, 1)
	trigger := make(chan uint32, 1)
	frames := make(chan Frame, 8)
	s, _, cleanup := newFakeHelperWithStdin(t, func(h *fakeHelper) {
		h.expect(t, FrameHello)
		h.sendAck(t)
		h.expect(t, FrameCredit)
		for {
			select {
			case id := <-trigger:
				stats := CacheStats{UsedBytes: 7, MaxBytes: 70, Entries: 2, Enabled: true, Safe: true}
				if err := WriteFrame(h.out, Frame{Type: FrameCacheStats, RequestID: id, Payload: EncodeCacheStats(stats)}); err != nil {
					return
				}
			case f, ok := <-h.in:
				if !ok {
					return
				}
				select {
				case frames <- f:
				default:
				}
			}
		}
	}, func(w io.WriteCloser) io.WriteCloser {
		g := newGateWriter(w)
		gateCh <- g
		return g
	})
	defer cleanup()
	gate := <-gateCh
	gate.block.Store(true)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	type result struct {
		stats CacheStats
		err   error
	}
	resCh := make(chan result, 1)
	go func() {
		st, err := s.CacheStats(ctx)
		resCh <- result{stats: st, err: err}
	}()
	select {
	case <-gate.blocked:
	case <-time.After(2 * time.Second):
		t.Fatal("writer goroutine did not block on stdin")
	}
	// A fresh session allocates ids starting at 100. The request is parked in
	// the blocked writer, yet its response must still reach the caller.
	trigger <- 100
	var got result
	select {
	case got = <-resCh:
	case <-time.After(time.Second):
		t.Fatal("read loop stalled behind a blocked stdin write")
	}
	if got.err != nil || got.stats.UsedBytes != 7 || got.stats.Entries != 2 || !got.stats.Enabled {
		t.Fatalf("CacheStats = %+v, %v", got.stats, got.err)
	}
	// Releasing stdin flushes the queued query, proving it was not dropped.
	gate.unblock()
	deadline := time.After(2 * time.Second)
	for {
		select {
		case f := <-frames:
			if f.Type == FrameCredit {
				continue
			}
			if f.Type != FrameCacheQuery || f.RequestID != 100 {
				t.Fatalf("queued frame = %s id=%d, want cache_query id=100", f.Type, f.RequestID)
			}
			return
		case <-deadline:
			t.Fatal("queued cache query never reached the helper after stdin was released")
		}
	}
}

// TestReadLoopQueuesCreditWithoutBlockingOnStdin fills the helper's response
// path while stdin is blocked. Before credit replenishment was queued, the
// read loop sat in sendCredit and never delivered the thumbnail chunk.
func TestReadLoopQueuesCreditWithoutBlockingOnStdin(t *testing.T) {
	payload := bytes.Repeat([]byte{7}, 64)
	sum := sha256.Sum256(payload)
	gateCh := make(chan *gateWriter, 1)
	reqSeen := make(chan Frame, 1)
	releaseHelper := make(chan struct{})
	creditSeen := make(chan uint32, 1)
	s, _, cleanup := newFakeHelperWithStdin(t, func(h *fakeHelper) {
		h.expect(t, FrameHello)
		h.sendAck(t)
		h.expect(t, FrameCredit)
		req := h.expect(t, FrameThumbReq)
		reqSeen <- req
		<-releaseHelper
		td := ThumbDataPayload{Status: StatusOK, Format: FormatPNG, Width: 1, Height: 1, TotalLen: uint32(len(payload)), SHA256: sum, Data: payload}
		if err := WriteFrame(h.out, Frame{Type: FrameThumbData, RequestID: req.RequestID, Seq: 0, Payload: EncodeThumbData(td)}); err != nil {
			return
		}
		f := h.expect(t, FrameCredit)
		if n, err := DecodeCredit(f.Payload); err == nil {
			creditSeen <- n
		}
	}, func(w io.WriteCloser) io.WriteCloser {
		g := newGateWriter(w)
		gateCh <- g
		return g
	})
	defer cleanup()
	gate := <-gateCh
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	type thumbResult struct {
		res Result
		err error
	}
	resCh := make(chan thumbResult, 1)
	go func() {
		res, err := s.Thumbnail(ctx, Request{Path: "/blocked.png", Size: 1})
		resCh <- thumbResult{res: res, err: err}
	}()
	select {
	case <-reqSeen:
	case <-time.After(2 * time.Second):
		t.Fatal("helper did not receive the thumbnail request")
	}
	gate.block.Store(true)
	close(releaseHelper)
	var got thumbResult
	select {
	case got = <-resCh:
	case <-time.After(time.Second):
		t.Fatal("Thumbnail stalled: read loop must queue credit instead of writing stdin synchronously")
	}
	if got.err != nil || got.res.Status != StatusOK || !bytes.Equal(got.res.Data, payload) {
		t.Fatalf("Thumbnail = %+v, %v", got.res, got.err)
	}
	gate.unblock()
	select {
	case n := <-creditSeen:
		if want := uint32(48 + len(payload)); n != want {
			t.Fatalf("queued credit = %d, want %d", n, want)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("queued credit replenishment never reached the helper")
	}
}

// TestReadLoopDropsEventsForCanceledFullPendingCall fills pc.ch completely,
// lets the read loop block on the next event, then unregisters (as a canceled
// or returned call does). The reader must abandon the late event and dispatch
// the following frame; previously it deadlocked the whole session.
func TestReadLoopDropsEventsForCanceledFullPendingCall(t *testing.T) {
	type job struct{ id, statsID uint32 }
	jobs := make(chan job, 1)
	firstWritten := make(chan struct{})
	secondWritten := make(chan struct{})
	s, _, cleanup := newFakeHelper(t, func(h *fakeHelper) {
		h.expect(t, FrameHello)
		h.sendAck(t)
		h.expect(t, FrameCredit)
		j := <-jobs
		td := ThumbDataPayload{Status: StatusBusy}
		if err := WriteFrame(h.out, Frame{Type: FrameThumbData, RequestID: j.id, Seq: 0, Payload: EncodeThumbData(td)}); err != nil {
			return
		}
		close(firstWritten)
		if err := WriteFrame(h.out, Frame{Type: FrameCacheStats, RequestID: j.statsID, Payload: EncodeCacheStats(CacheStats{UsedBytes: 42})}); err != nil {
			return
		}
		close(secondWritten)
		for range h.in {
		}
	})
	defer cleanup()
	id, pc, ok := s.registerNew(FrameThumbData, 16)
	if !ok {
		t.Fatal("registerNew thumb failed")
	}
	for i := 0; i < cap(pc.ch); i++ {
		pc.ch <- callEvent{}
	}
	statsID, statsPC, ok := s.registerNew(FrameCacheStats, 1)
	if !ok {
		t.Fatal("registerNew stats failed")
	}
	jobs <- job{id: id, statsID: statsID}
	select {
	case <-firstWritten:
	case <-time.After(2 * time.Second):
		t.Fatal("helper could not write the first frame")
	}
	// The first frame targets a pending call with a full channel and open
	// done, so the reader cannot pass it until unregister closes pc.done.
	time.Sleep(20 * time.Millisecond)
	select {
	case <-secondWritten:
		t.Fatal("read loop passed a full pending channel before cancellation")
	default:
	}
	s.unregister(id, pc)
	select {
	case <-secondWritten:
	case <-time.After(2 * time.Second):
		t.Fatal("read loop deadlocked on a full pending channel after cancellation")
	}
	select {
	case ev := <-statsPC.ch:
		if ev.stats.UsedBytes != 42 {
			t.Fatalf("stats event = %+v, want UsedBytes 42", ev.stats)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("read loop did not dispatch the following frame after cancellation")
	}
	s.unregister(statsID, statsPC)
}

// TestCacheCommandsSendCancelOnContextCancellation checks that both cache
// commands send a Cancel frame for their request id when the caller cancels
// without killing the session.
func TestCacheCommandsSendCancelOnContextCancellation(t *testing.T) {
	cases := []struct {
		name    string
		reqType FrameType
		call    func(s *stdioSession, ctx context.Context) error
	}{
		{"CacheStats", FrameCacheQuery, func(s *stdioSession, ctx context.Context) error {
			_, err := s.CacheStats(ctx)
			return err
		}},
		{"ClearCache", FrameCacheClear, func(s *stdioSession, ctx context.Context) error {
			_, err := s.ClearCache(ctx)
			return err
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reqSeen := make(chan uint32, 1)
			cancelSeen := make(chan uint32, 1)
			s, _, cleanup := newFakeHelper(t, func(h *fakeHelper) {
				h.expect(t, FrameHello)
				h.sendAck(t)
				h.expect(t, FrameCredit)
				req := h.expect(t, tc.reqType)
				reqSeen <- req.RequestID
				cancel := h.expect(t, FrameCancel)
				cancelSeen <- cancel.RequestID
				q := h.expect(t, FrameCacheQuery)
				stats := CacheStats{UsedBytes: 5, Enabled: true}
				if err := WriteFrame(h.out, Frame{Type: FrameCacheStats, RequestID: q.RequestID, Payload: EncodeCacheStats(stats)}); err != nil {
					t.Errorf("write stats: %v", err)
				}
			})
			defer cleanup()
			ctx, cancel := context.WithCancel(context.Background())
			errCh := make(chan error, 1)
			go func() { errCh <- tc.call(s, ctx) }()
			var reqID uint32
			select {
			case reqID = <-reqSeen:
			case <-time.After(2 * time.Second):
				t.Fatal("request not received")
			}
			cancel()
			select {
			case err := <-errCh:
				if !errors.Is(err, context.Canceled) {
					t.Fatalf("err = %v, want context.Canceled", err)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("call did not return after cancel")
			}
			select {
			case id := <-cancelSeen:
				if id != reqID {
					t.Fatalf("cancel id = %d, want %d", id, reqID)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("cancel frame not received")
			}
			ctx2, cancel2 := context.WithTimeout(context.Background(), 2*time.Second)
			defer cancel2()
			stats, err := s.CacheStats(ctx2)
			if err != nil || stats.UsedBytes != 5 || !stats.Enabled {
				t.Fatalf("follow-up CacheStats = %+v, %v", stats, err)
			}
		})
	}
}

// TestSessionShutdownUnblocksWriterAndStopsIt verifies that failing a session
// unblocks a writer goroutine parked on stdin and lets it exit.
func TestSessionShutdownUnblocksWriterAndStopsIt(t *testing.T) {
	gateCh := make(chan *gateWriter, 1)
	s, _, cleanup := newFakeHelperWithStdin(t, func(h *fakeHelper) {
		h.expect(t, FrameHello)
		h.sendAck(t)
		h.expect(t, FrameCredit)
		for range h.in {
		}
	}, func(w io.WriteCloser) io.WriteCloser {
		g := newGateWriter(w)
		gateCh <- g
		return g
	})
	defer cleanup()
	gate := <-gateCh
	gate.block.Store(true)
	if err := s.writeFrame(Frame{Type: FrameCacheQuery, RequestID: 7}); err != nil {
		t.Fatalf("writeFrame: %v", err)
	}
	select {
	case <-gate.blocked:
	case <-time.After(2 * time.Second):
		t.Fatal("writer did not block on stdin")
	}
	start := time.Now()
	_ = s.shutdown()
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("shutdown took %s, want bounded", elapsed)
	}
	select {
	case <-s.writerDone:
	case <-time.After(time.Second):
		t.Fatal("writer goroutine leaked after session shutdown")
	}
	if err := s.writeFrame(Frame{Type: FrameCacheQuery, RequestID: 8}); err == nil {
		t.Fatal("writeFrame succeeded after shutdown")
	}
}
