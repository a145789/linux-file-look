package thumbhelper

import (
	"bytes"
	"context"
	"crypto/sha256"
	"testing"
	"time"
)

func TestImagePreviewProtocolRoundTripAndNegotiation(t *testing.T) {
	payload := bytes.Repeat([]byte{0x5a, 0xa5, 0x31, 0x7c}, 20_000) // 80 KB -> two chunks
	sum := sha256.Sum256(payload)
	s, _, cleanup := newFakeHelper(t, func(h *fakeHelper) {
		h.expect(t, FrameHello)
		h.sendAck(t)
		h.expect(t, FrameCredit)
		req := h.expect(t, FrameImagePreviewReq)
		pr, err := DecodeImagePreviewRequest(req.Payload)
		if err != nil {
			t.Errorf("DecodeImagePreviewRequest: %v", err)
			return
		}
		if pr.Path != "/home/viewer/large.jpg" || pr.MaxSide != 4096 || pr.SourceSize != 987654 || pr.SourceMtimeSecs != 1700000000 {
			t.Errorf("preview request = %+v", pr)
		}
		first := 60_000
		meta := ImagePreviewDataPayload{
			Status: StatusOK, Format: FormatJPEG, Width: 4096, Height: 2048,
			OrigWidth: 12000, OrigHeight: 6000, TotalLen: uint32(len(payload)), SHA256: sum,
		}
		for seq, part := range [][]byte{payload[:first], payload[first:]} {
			chunk := meta
			chunk.Offset = uint32(seq * first)
			chunk.Data = part
			if err := WriteFrame(h.out, Frame{Type: FrameImagePreviewData, RequestID: req.RequestID, Seq: uint32(seq), Payload: EncodeImagePreviewData(chunk)}); err != nil {
				t.Errorf("write preview chunk: %v", err)
				return
			}
			c := h.expect(t, FrameCredit)
			if got, _ := DecodeCredit(c.Payload); got != uint32(56+len(part)) {
				t.Errorf("credit replenishment = %d, want %d", got, 56+len(part))
			}
		}
	})
	defer cleanup()
	if s.Capabilities()&CapImagePreview == 0 {
		t.Fatalf("negotiated capabilities = %#x, missing image preview", s.Capabilities())
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	res, err := s.ImagePreview(ctx, ImagePreviewRequest{
		Path: "/home/viewer/large.jpg", Size: 987654, ModTimeSecs: 1700000000, MaxSide: 4096,
	})
	if err != nil {
		t.Fatalf("ImagePreview: %v", err)
	}
	if res.Status != StatusOK || res.Format != FormatJPEG || res.Width != 4096 || res.Height != 2048 ||
		res.OrigWidth != 12000 || res.OrigHeight != 6000 || !bytes.Equal(res.Data, payload) {
		t.Fatalf("unexpected preview result: %+v len=%d", res, len(res.Data))
	}
}

func TestImagePreviewValidationAndDigestMismatch(t *testing.T) {
	payload := bytes.Repeat([]byte{7}, 512)
	sum := sha256.Sum256(payload)
	sum[0] ^= 0xff
	s, _, cleanup := newFakeHelper(t, func(h *fakeHelper) {
		h.expect(t, FrameHello)
		h.sendAck(t)
		h.expect(t, FrameCredit)
		req := h.expect(t, FrameImagePreviewReq)
		meta := ImagePreviewDataPayload{
			Status: StatusOK, Format: FormatPNG, Width: 64, Height: 32, OrigWidth: 128, OrigHeight: 64,
			TotalLen: uint32(len(payload)), SHA256: sum, Data: payload,
		}
		_ = WriteFrame(h.out, Frame{Type: FrameImagePreviewData, RequestID: req.RequestID, Payload: EncodeImagePreviewData(meta)})
	})
	defer cleanup()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	if res, err := s.ImagePreview(ctx, ImagePreviewRequest{Path: "relative", MaxSide: 128}); err != nil || res.Status != StatusInvalidRequest {
		t.Fatalf("invalid path result = %+v, %v", res, err)
	}
	if res, err := s.ImagePreview(ctx, ImagePreviewRequest{Path: "/a.png", MaxSide: MaxImagePreviewSide + 1}); err != nil || res.Status != StatusInvalidRequest {
		t.Fatalf("oversized max side result = %+v, %v", res, err)
	}
	if s.isDone() {
		t.Fatal("local validation errors closed the session")
	}
	if _, err := s.ImagePreview(ctx, ImagePreviewRequest{Path: "/a.png", MaxSide: 128}); !IsFatal(err) {
		t.Fatalf("digest mismatch err = %v, want fatal", err)
	}
}
