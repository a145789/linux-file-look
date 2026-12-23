package thumbhelper

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"testing"
	"time"
)

func TestOpenStreamReadsCompressedAndRawFramesWithDigest(t *testing.T) {
	raw := bytes.Repeat([]byte("stream payload 文本\n"), 4000) // ~72 KB
	first := lz4Compress(raw[:60_000])
	sum := sha256.Sum256(raw)
	s, _, cleanup := newFakeHelper(t, func(h *fakeHelper) {
		h.expect(t, FrameHello)
		h.sendAck(t)
		h.expect(t, FrameCredit)
		req := h.expect(t, FrameStreamReq)
		sr, err := DecodeStreamReadRequest(req.Payload)
		if err != nil {
			t.Errorf("DecodeStreamReadRequest: %v", err)
			return
		}
		if sr.Path != "/home/viewer/file.bin" || sr.Offset != 10 || sr.Length != uint64(len(raw)) ||
			sr.Flags != StreamRequestFlagAdaptive || sr.SourceSize != 9999 || sr.SourceMtimeSecs != 1700000000 {
			t.Errorf("stream request = %+v", sr)
		}
		credit := h.expect(t, FrameStreamCredit)
		if n, err := DecodeStreamCredit(credit.Payload); err != nil || n != StreamWindow {
			t.Errorf("initial stream credit = %d, %v", n, err)
		}
		f1 := StreamDataPayload{
			Status: StatusOK, Codec: ProbeCodecLZ4, RawOffset: 10, RawLen: 60_000,
			DataLen: uint32(len(first)), Data: first,
		}
		_ = WriteFrame(h.out, Frame{Type: FrameStreamData, RequestID: req.RequestID, Seq: 0, Payload: EncodeStreamData(f1)})
		c := h.expect(t, FrameStreamCredit)
		if n, _ := DecodeStreamCredit(c.Payload); n != uint32(56+len(first)) {
			t.Errorf("first replenishment = %d", n)
		}
		second := raw[60_000:]
		f2 := StreamDataPayload{
			Status: StatusOK, Codec: ProbeCodecRaw, RawOffset: 10 + 60_000, RawLen: uint32(len(second)),
			DataLen: uint32(len(second)), Data: second,
		}
		_ = WriteFrame(h.out, Frame{Type: FrameStreamData, RequestID: req.RequestID, Seq: 1, Payload: EncodeStreamData(f2)})
		c = h.expect(t, FrameStreamCredit)
		if n, _ := DecodeStreamCredit(c.Payload); n != uint32(56+len(second)) {
			t.Errorf("second replenishment = %d", n)
		}
		eof := StreamDataPayload{
			Status: StatusOK, Flags: StreamFlagEOF | StreamFlagDigest,
			RawOffset: 10 + uint64(len(raw)), SHA256: sum,
		}
		_ = WriteFrame(h.out, Frame{Type: FrameStreamData, RequestID: req.RequestID, Seq: 2, Payload: EncodeStreamData(eof)})
		c = h.expect(t, FrameStreamCredit)
		if n, _ := DecodeStreamCredit(c.Payload); n != 56 {
			t.Errorf("EOF replenishment = %d", n)
		}
	})
	defer cleanup()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	st, err := s.OpenStream(ctx, StreamReadRequest{
		Path: "/home/viewer/file.bin", Size: 9999, ModTimeSecs: 1700000000,
		Offset: 10, Length: uint64(len(raw)), AdaptiveCompression: true,
	})
	if err != nil {
		t.Fatalf("OpenStream: %v", err)
	}
	defer st.Close()
	// The fake helper deliberately pauses after each frame waiting for credit,
	// so a consumer moving through small Read calls must replenish promptly.
	var got bytes.Buffer
	buf := make([]byte, 4096)
	for {
		n, err := st.Read(buf)
		if n > 0 {
			got.Write(buf[:n])
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatalf("Stream.Read: %v", err)
		}
	}
	if !bytes.Equal(got.Bytes(), raw) {
		t.Fatalf("stream bytes mismatch: got %d want %d", got.Len(), len(raw))
	}
	digest, ok := st.Sum()
	if !ok || digest != sum {
		t.Fatalf("stream digest = %x ok=%v, want %x", digest, ok, sum)
	}
}

func TestOpenStreamStatusAndDigestFailures(t *testing.T) {
	t.Run("status error", func(t *testing.T) {
		s, _, cleanup := newFakeHelper(t, func(h *fakeHelper) {
			h.expect(t, FrameHello)
			h.sendAck(t)
			h.expect(t, FrameCredit)
			req := h.expect(t, FrameStreamReq)
			h.expect(t, FrameStreamCredit)
			sp := StreamDataPayload{Status: StatusSourceChanged}
			_ = WriteFrame(h.out, Frame{Type: FrameStreamData, RequestID: req.RequestID, Seq: 0, Payload: EncodeStreamData(sp)})
			h.expect(t, FrameStreamCredit)
		})
		defer cleanup()
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		st, err := s.OpenStream(ctx, StreamReadRequest{Path: "/a", Length: 1})
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		if _, err := st.Read(make([]byte, 1)); err == nil {
			t.Fatal("Read succeeded on error status")
		} else {
			var se *StreamStatusError
			if !errors.As(err, &se) || se.Status != StatusSourceChanged || IsFatal(err) {
				t.Fatalf("Read error = %T %v, want non-fatal SourceChanged", err, err)
			}
		}
	})
	t.Run("digest mismatch", func(t *testing.T) {
		data := []byte("hello")
		sum := sha256.Sum256(data)
		sum[0] ^= 0xff
		s, _, cleanup := newFakeHelper(t, func(h *fakeHelper) {
			h.expect(t, FrameHello)
			h.sendAck(t)
			h.expect(t, FrameCredit)
			req := h.expect(t, FrameStreamReq)
			h.expect(t, FrameStreamCredit)
			f := StreamDataPayload{Status: StatusOK, Codec: ProbeCodecRaw, RawOffset: 0, RawLen: 5, DataLen: 5, Data: data}
			_ = WriteFrame(h.out, Frame{Type: FrameStreamData, RequestID: req.RequestID, Seq: 0, Payload: EncodeStreamData(f)})
			h.expect(t, FrameStreamCredit)
			eof := StreamDataPayload{Status: StatusOK, Flags: StreamFlagEOF | StreamFlagDigest, RawOffset: 5, SHA256: sum}
			_ = WriteFrame(h.out, Frame{Type: FrameStreamData, RequestID: req.RequestID, Seq: 1, Payload: EncodeStreamData(eof)})
		})
		defer cleanup()
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		st, err := s.OpenStream(ctx, StreamReadRequest{Path: "/a", Length: 5})
		if err != nil {
			t.Fatal(err)
		}
		defer st.Close()
		buf := make([]byte, 8)
		n, err := st.Read(buf)
		if err != nil || n != 5 {
			t.Fatalf("first Read = %d, %v", n, err)
		}
		if _, err := st.Read(buf); !IsFatal(err) {
			t.Fatalf("digest mismatch err = %v, want fatal", err)
		}
	})
}

func TestOpenStreamCancelAndSingleSlotRelease(t *testing.T) {
	s, _, cleanup := newFakeHelper(t, func(h *fakeHelper) {
		h.expect(t, FrameHello)
		h.sendAck(t)
		h.expect(t, FrameCredit)
		req := h.expect(t, FrameStreamReq)
		h.expect(t, FrameStreamCredit)
		h.expect(t, FrameCancel)
		if req.RequestID == 0 {
			t.Errorf("stream request id is zero")
		}
	})
	defer cleanup()
	ctx, cancel := context.WithCancel(context.Background())
	st, err := s.OpenStream(ctx, StreamReadRequest{Path: "/a", Length: 100})
	if err != nil {
		t.Fatalf("OpenStream: %v", err)
	}
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()
	if _, err := st.Read(make([]byte, 10)); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled Read err = %v, want context.Canceled", err)
	}
	_ = st.Close()
	if len(s.streamSlots) != 0 {
		t.Fatalf("stream slots leaked: %d", len(s.streamSlots))
	}
}
