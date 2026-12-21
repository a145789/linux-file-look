package thumbhelper

import (
	"bytes"
	"context"
	"crypto/sha256"
	"sync"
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
