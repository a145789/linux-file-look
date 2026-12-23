package thumbhelper

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"io"
	"strings"
	"testing"
	"time"
)

func TestProtocolPayloadRoundTrips(t *testing.T) {
	hello := HelloPayload{Protocol: 1, MaxCredit: MaxCredit, CacheMaxBytes: 256 << 20, CacheTTLSecs: 3600, SourceMaxBytes: 32 << 20, SourceMaxPixels: 32_000_000, RequestTimeout: 2000, MaxSide: 128, JPEGQuality: 82}
	raw := EncodeHello(hello)
	if len(raw) != 47 {
		t.Fatalf("hello len = %d, want 47", len(raw))
	}
	gotHello, err := DecodeHello(raw)
	if err != nil || gotHello != hello {
		t.Fatalf("DecodeHello = %+v, %v; want %+v", gotHello, err, hello)
	}
	raw[46] = 1
	if _, err := DecodeHello(raw); err == nil {
		t.Fatal("DecodeHello accepted non-zero reserved byte")
	}

	var digest [32]byte
	copy(digest[:], []byte("0123456789abcdef0123456789abcdef"))
	ack := HelloAckPayload{Protocol: 1, Capabilities: RequiredCapabilities, UID: 1000, CacheEnabled: true, CacheSafe: true, BinarySHA256: digest, Version: "1.0.0", BuildID: "build-1"}
	raw = EncodeHelloAck(ack)
	if len(raw) != 50+len(ack.Version)+len(ack.BuildID) {
		t.Fatalf("hello_ack len = %d", len(raw))
	}
	gotAck, err := DecodeHelloAck(raw)
	if err != nil || gotAck != ack {
		t.Fatalf("DecodeHelloAck = %+v, %v; want %+v", gotAck, err, ack)
	}

	req := ThumbRequestPayload{MaxSide: 128, SourceSize: 12345, SourceMtimeSecs: 1700000000, Path: "/home/viewer/a b/图片.png"}
	raw = EncodeThumbRequest(req)
	if len(raw) != 24+len(req.Path) {
		t.Fatalf("thumb_request len = %d", len(raw))
	}
	gotReq, err := DecodeThumbRequest(raw)
	if err != nil || gotReq != req {
		t.Fatalf("DecodeThumbRequest = %+v, %v; want %+v", gotReq, err, req)
	}
	for _, bad := range []string{"", "relative", "/a/../b", "/a//b", "/a/./b", "/a/", "/a\x00b"} {
		badRaw := EncodeThumbRequest(ThumbRequestPayload{MaxSide: 128, Path: bad})
		if _, err := DecodeThumbRequest(badRaw); err == nil {
			t.Errorf("DecodeThumbRequest accepted non-canonical path %q", bad)
		}
	}

	td := ThumbDataPayload{Status: StatusOK, Format: FormatPNG, Width: 128, Height: 64, CacheHit: true, TotalLen: 100, Offset: 20, SHA256: digest, Data: bytes.Repeat([]byte{7}, 30)}
	raw = EncodeThumbData(td)
	if len(raw) != 48+30 {
		t.Fatalf("thumb_data len = %d", len(raw))
	}
	gotTD, err := DecodeThumbData(raw)
	if err != nil || gotTD.Status != td.Status || gotTD.Format != td.Format || gotTD.Width != td.Width || gotTD.Height != td.Height || gotTD.CacheHit != td.CacheHit || gotTD.TotalLen != td.TotalLen || gotTD.Offset != td.Offset || gotTD.SHA256 != td.SHA256 || !bytes.Equal(gotTD.Data, td.Data) {
		t.Fatalf("DecodeThumbData = %+v, %v", gotTD, err)
	}

	stats := CacheStats{UsedBytes: 1, MaxBytes: 2, Entries: 3, Hits: 4, Misses: 5, Evictions: 6, Writes: 7, Errors: 8, Enabled: true, Safe: true}
	raw = EncodeCacheStats(stats)
	if len(raw) != 72 {
		t.Fatalf("cache_stats len = %d, want 72", len(raw))
	}
	gotStats, err := DecodeCacheStats(raw)
	if err != nil || gotStats != stats {
		t.Fatalf("DecodeCacheStats = %+v, %v; want %+v", gotStats, err, stats)
	}

	clr := ClearResult{RemovedBytes: 42, RemovedEntries: 2}
	gotClear, err := DecodeCacheCleared(EncodeCacheCleared(clr))
	if err != nil || gotClear != clr {
		t.Fatalf("DecodeCacheCleared = %+v, %v", gotClear, err)
	}
}

func TestFrameLimitsAndMalformed(t *testing.T) {
	var buf bytes.Buffer
	f := Frame{Type: FramePing, Payload: []byte{1, 2, 3, 4, 5, 6, 7, 8}}
	if err := WriteFrame(&buf, f); err != nil {
		t.Fatalf("WriteFrame: %v", err)
	}
	got, err := ReadFrame(&buf)
	if err != nil || got.Type != FramePing || !bytes.Equal(got.Payload, f.Payload) {
		t.Fatalf("ReadFrame = %+v, %v", got, err)
	}
	if err := WriteFrame(io.Discard, Frame{Type: FrameThumbData, Payload: make([]byte, MaxPayloadSize+1)}); err == nil {
		t.Fatal("WriteFrame accepted oversized payload")
	}
	hdr := make([]byte, HeaderSize)
	copy(hdr[:4], frameMagic[:])
	hdr[4] = ProtocolVersion
	hdr[5] = byte(FramePing)
	binary.LittleEndian.PutUint32(hdr[16:], MaxPayloadSize+1)
	if _, err := ReadFrame(bytes.NewReader(hdr)); err == nil {
		t.Fatal("ReadFrame accepted oversized payload length")
	}
	if _, err := ReadFrame(bytes.NewReader([]byte("nope"))); err == nil {
		t.Fatal("ReadFrame accepted bad magic/truncated header")
	}
}

type fakeHelper struct {
	t        *testing.T
	manifest Manifest
	ackSHA   [32]byte
	in       <-chan Frame
	out      io.Writer
	serve    func(h *fakeHelper)
	done     chan struct{}
}

func newFakeHelper(t *testing.T, serve func(h *fakeHelper)) (*stdioSession, *fakeHelper, func()) {
	t.Helper()
	return newFakeHelperWithStdin(t, serve, nil)
}

// newFakeHelperWithStdin is newFakeHelper with an optional wrapper around the
// client's stdin writer, used by regression tests that stall stdin.
func newFakeHelperWithStdin(t *testing.T, serve func(h *fakeHelper), wrapStdin func(io.WriteCloser) io.WriteCloser) (*stdioSession, *fakeHelper, func()) {
	t.Helper()
	c2sR, c2sW := io.Pipe()
	s2cR, s2cW := io.Pipe()
	manifest := Manifest{Schema: 1, Version: "1.0.0", BuildID: "test-build", Protocol: 1}
	sum := sha256.Sum256([]byte("fake-helper-binary"))
	h := &fakeHelper{t: t, manifest: manifest, ackSHA: sum, out: s2cW, done: make(chan struct{})}
	in := make(chan Frame, 32)
	h.in = in
	go func() {
		for {
			f, err := ReadFrame(c2sR)
			if err != nil {
				close(in)
				return
			}
			in <- f
		}
	}()
	go func() {
		defer close(h.done)
		serve(h)
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	var stdin io.WriteCloser = c2sW
	if wrapStdin != nil {
		stdin = wrapStdin(c2sW)
	}
	s, err := newStdioSession(ctx, stdin, s2cR, manifest, DefaultSettings(), hex.EncodeToString(sum[:]))
	if err != nil {
		_ = stdin.Close()
		_ = s2cW.Close()
		t.Fatalf("newStdioSession: %v", err)
	}
	cleanup := func() {
		if s != nil {
			_ = s.shutdown()
		}
		_ = c2sW.Close()
		_ = s2cW.Close()
		select {
		case <-h.done:
		case <-time.After(time.Second):
			t.Errorf("fake helper did not stop")
		}
	}
	return s, h, cleanup
}

func TestThumbnailOversizedPathReturnsInvalidRequestWithoutClosingSession(t *testing.T) {
	payload := bytes.Repeat([]byte{0x5a}, 32)
	sum := sha256.Sum256(payload)
	s, _, cleanup := newFakeHelper(t, func(h *fakeHelper) {
		h.expect(t, FrameHello)
		h.sendAck(t)
		h.expect(t, FrameCredit)
		req := h.expect(t, FrameThumbReq)
		tr, err := DecodeThumbRequest(req.Payload)
		if err != nil {
			t.Errorf("DecodeThumbRequest: %v", err)
			return
		}
		if len(tr.Path) != MaxPayloadSize-24 {
			t.Errorf("path len = %d, want %d", len(tr.Path), MaxPayloadSize-24)
		}
		td := ThumbDataPayload{Status: StatusOK, Format: FormatPNG, Width: 1, Height: 1, TotalLen: uint32(len(payload)), SHA256: sum, Data: payload}
		if err := WriteFrame(h.out, Frame{Type: FrameThumbData, RequestID: req.RequestID, Seq: 0, Payload: EncodeThumbData(td)}); err != nil {
			t.Errorf("write thumb: %v", err)
		}
	})
	defer cleanup()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()

	tooLong := "/" + strings.Repeat("a", MaxPayloadSize-24) // 24+len == MaxPayloadSize+1
	res, err := s.Thumbnail(ctx, Request{Path: tooLong, Size: 1})
	if err != nil || res.Status != StatusInvalidRequest {
		t.Fatalf("oversized path Thumbnail = %+v, %v; want invalid_request with nil error", res, err)
	}
	if s.isDone() {
		t.Fatal("oversized path marked the session dead")
	}

	boundary := "/" + strings.Repeat("a", MaxPayloadSize-24-1) // 24+len == MaxPayloadSize
	res, err = s.Thumbnail(ctx, Request{Path: boundary, Size: 1, ModTimeSecs: 1700000000})
	if err != nil || res.Status != StatusOK || !bytes.Equal(res.Data, payload) {
		t.Fatalf("boundary path Thumbnail = %+v, %v; want ok", res, err)
	}
}

func (h *fakeHelper) sendAck(t *testing.T) {
	t.Helper()
	ack := HelloAckPayload{Protocol: 1, Capabilities: RequiredCapabilities | CapImagePreview | CapProbeRead | CapStreamRead | CapListDir | CapVideoProbe, UID: 1000, CacheEnabled: true, CacheSafe: true, BinarySHA256: h.ackSHA, Version: h.manifest.Version, BuildID: h.manifest.BuildID}
	if err := WriteFrame(h.out, Frame{Type: FrameHelloAck, Payload: EncodeHelloAck(ack)}); err != nil {
		t.Errorf("write hello_ack: %v", err)
	}
}

func (h *fakeHelper) expect(t *testing.T, typ FrameType) Frame {
	t.Helper()
	select {
	case f, ok := <-h.in:
		if !ok {
			t.Errorf("helper input closed waiting for %s", typ)
			return Frame{}
		}
		if f.Type != typ {
			t.Errorf("helper got frame %s, want %s", f.Type, typ)
			return f
		}
		return f
	case <-time.After(2 * time.Second):
		t.Errorf("timeout waiting for %s", typ)
	}
	return Frame{}
}

func TestClientHandshakeChunkingCreditAndCache(t *testing.T) {
	payload := bytes.Repeat([]byte("thumb-data-"), 9000) // 99 KB -> two chunks
	sum := sha256.Sum256(payload)
	done := make(chan struct{})
	s, _, cleanup := newFakeHelper(t, func(h *fakeHelper) {
		defer close(done)
		hello := h.expect(t, FrameHello)
		if hello.RequestID != 0 || hello.Seq != 0 {
			t.Errorf("hello ids = %d/%d", hello.RequestID, hello.Seq)
		}
		if _, err := DecodeHello(hello.Payload); err != nil {
			t.Errorf("hello payload: %v", err)
		}
		h.sendAck(t)
		credit := h.expect(t, FrameCredit)
		if n, _ := DecodeCredit(credit.Payload); n != InitialCredit {
			t.Errorf("initial credit = %d, want %d", n, InitialCredit)
		}
		req := h.expect(t, FrameThumbReq)
		tr, err := DecodeThumbRequest(req.Payload)
		if err != nil {
			t.Errorf("thumb request: %v", err)
			return
		}
		if tr.Path != "/home/viewer/photo.jpg" || tr.SourceSize != 1234 || tr.SourceMtimeSecs != 1700000000 {
			t.Errorf("thumb request = %+v", tr)
		}
		chunk1 := 50000
		for seq, part := range [][]byte{payload[:chunk1], payload[chunk1:]} {
			offset := 0
			if seq == 1 {
				offset = chunk1
			}
			td := ThumbDataPayload{Status: StatusOK, Format: FormatJPEG, Width: 128, Height: 96, CacheHit: seq == 0, TotalLen: uint32(len(payload)), Offset: uint32(offset), SHA256: sum, Data: part}
			if err := WriteFrame(h.out, Frame{Type: FrameThumbData, RequestID: req.RequestID, Seq: uint32(seq), Payload: EncodeThumbData(td)}); err != nil {
				t.Errorf("write thumb chunk: %v", err)
				return
			}
			// The client replenishes the credit consumed by this payload.
			c := h.expect(t, FrameCredit)
			if n, _ := DecodeCredit(c.Payload); n == 0 {
				t.Errorf("zero credit replenishment")
			}
		}
		q := h.expect(t, FrameCacheQuery)
		if err := WriteFrame(h.out, Frame{Type: FrameCacheStats, RequestID: q.RequestID, Payload: EncodeCacheStats(CacheStats{UsedBytes: 10, MaxBytes: 100, Entries: 1, Enabled: true, Safe: true})}); err != nil {
			t.Errorf("write stats: %v", err)
			return
		}
		c := h.expect(t, FrameCacheClear)
		if err := WriteFrame(h.out, Frame{Type: FrameCacheCleared, RequestID: c.RequestID, Payload: EncodeCacheCleared(ClearResult{RemovedBytes: 10, RemovedEntries: 1})}); err != nil {
			t.Errorf("write clear: %v", err)
		}
	})
	defer cleanup()
	if got := s.RemoteVersion(); got != "1.0.0" {
		t.Errorf("RemoteVersion = %q, want hello_ack version 1.0.0", got)
	}
	if got := s.RemoteBuildID(); got != "test-build" {
		t.Errorf("RemoteBuildID = %q, want hello_ack build test-build", got)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	res, err := s.Thumbnail(ctx, Request{Path: "/home/viewer/photo.jpg", Size: 1234, ModTimeSecs: 1700000000})
	if err != nil {
		t.Fatalf("Thumbnail: %v", err)
	}
	if res.Status != StatusOK || res.Format != FormatJPEG || res.Width != 128 || res.Height != 96 || !res.CacheHit || !bytes.Equal(res.Data, payload) {
		t.Fatalf("unexpected thumbnail result: %+v len=%d", res, len(res.Data))
	}
	stats, err := s.CacheStats(ctx)
	if err != nil || stats.UsedBytes != 10 || !stats.Enabled {
		t.Fatalf("CacheStats = %+v, %v", stats, err)
	}
	cleared, err := s.ClearCache(ctx)
	if err != nil || cleared.RemovedBytes != 10 || cleared.RemovedEntries != 1 {
		t.Fatalf("ClearCache = %+v, %v", cleared, err)
	}
	<-done
}

func TestClientCancelThenNextRequest(t *testing.T) {
	payload := bytes.Repeat([]byte{9}, 100)
	sum := sha256.Sum256(payload)
	s, _, cleanup := newFakeHelper(t, func(h *fakeHelper) {
		h.expect(t, FrameHello)
		h.sendAck(t)
		h.expect(t, FrameCredit)
		req := h.expect(t, FrameThumbReq)
		select {
		case cancel := <-h.in:
			if cancel.Type != FrameCancel || cancel.RequestID != req.RequestID {
				t.Errorf("got %s id=%d, want cancel id=%d", cancel.Type, cancel.RequestID, req.RequestID)
				return
			}
		case <-time.After(2 * time.Second):
			t.Errorf("no cancel frame")
			return
		}
		td := ThumbDataPayload{Status: StatusOK, Format: FormatPNG, Width: 10, Height: 10, TotalLen: uint32(len(payload)), SHA256: sum, Data: payload}
		_ = WriteFrame(h.out, Frame{Type: FrameThumbData, RequestID: req.RequestID, Seq: 0, Payload: EncodeThumbData(td)})
		// The late chunk's credit replenishment and the next request may be
		// written in either order by two goroutines; both must arrive.
		var req2 Frame
		gotCredit, gotReq := false, false
		for !gotCredit || !gotReq {
			f := h.expectAny(t)
			switch f.Type {
			case FrameCredit:
				gotCredit = true
			case FrameThumbReq:
				req2 = f
				gotReq = true
			default:
				t.Errorf("unexpected frame %s while waiting for credit/request", f.Type)
				return
			}
		}
		td2 := ThumbDataPayload{Status: StatusCorrupt, Format: FormatNone}
		_ = WriteFrame(h.out, Frame{Type: FrameThumbData, RequestID: req2.RequestID, Seq: 0, Payload: EncodeThumbData(td2)})
	})
	defer cleanup()
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(30 * time.Millisecond)
		cancel()
	}()
	_, err := s.Thumbnail(ctx, Request{Path: "/a.png", Size: 1})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Thumbnail canceled error = %v, want context.Canceled", err)
	}
	ctx2, cancel2 := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel2()
	res, err := s.Thumbnail(ctx2, Request{Path: "/b.png", Size: 1})
	if err != nil || res.Status != StatusCorrupt {
		t.Fatalf("second Thumbnail = %+v, %v; want corrupt status", res, err)
	}
}

func (h *fakeHelper) expectAny(t *testing.T) Frame {
	t.Helper()
	select {
	case f, ok := <-h.in:
		if !ok {
			t.Errorf("helper input closed")
			return Frame{}
		}
		return f
	case <-time.After(2 * time.Second):
		t.Errorf("timeout waiting for any frame")
		return Frame{}
	}
}

func TestClientDigestMismatchAndDeadlineAreFatal(t *testing.T) {
	t.Run("digest", func(t *testing.T) {
		s, _, cleanup := newFakeHelper(t, func(h *fakeHelper) {
			h.expect(t, FrameHello)
			h.sendAck(t)
			h.expect(t, FrameCredit)
			req := h.expect(t, FrameThumbReq)
			bad := bytes.Repeat([]byte{1}, 10)
			var wrong [32]byte
			td := ThumbDataPayload{Status: StatusOK, Format: FormatPNG, Width: 1, Height: 1, TotalLen: 10, SHA256: wrong, Data: bad}
			_ = WriteFrame(h.out, Frame{Type: FrameThumbData, RequestID: req.RequestID, Seq: 0, Payload: EncodeThumbData(td)})
		})
		defer cleanup()
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		_, err := s.Thumbnail(ctx, Request{Path: "/a.png", Size: 1})
		if !IsFatal(err) {
			t.Fatalf("digest mismatch err = %v, want fatal", err)
		}
	})
	t.Run("deadline", func(t *testing.T) {
		s, _, cleanup := newFakeHelper(t, func(h *fakeHelper) {
			h.expect(t, FrameHello)
			h.sendAck(t)
			h.expect(t, FrameCredit)
			h.expect(t, FrameThumbReq)
			time.Sleep(time.Second)
		})
		defer cleanup()
		ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
		defer cancel()
		_, err := s.Thumbnail(ctx, Request{Path: "/a.png", Size: 1})
		if !IsFatal(err) || !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("deadline err = %v, want fatal deadline", err)
		}
		if !s.WaitForClose(time.Second) {
			t.Fatal("session did not close after deadline")
		}
	})
}
