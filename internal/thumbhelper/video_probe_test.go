package thumbhelper

import (
	"context"
	"testing"
	"time"
)

func TestVideoProbeProtocolAndClient(t *testing.T) {
	s, _, cleanup := newFakeHelper(t, func(h *fakeHelper) {
		h.expect(t, FrameHello)
		h.sendAck(t)
		h.expect(t, FrameCredit)
		req := h.expect(t, FrameVideoProbeReq)
		path, size, mtime, err := DecodeVideoProbeRequest(req.Payload)
		if err != nil || path != "/home/viewer/tail.mov" || size != 4096 || mtime != 1700000000 {
			t.Errorf("VideoProbe request path=%q size=%d mtime=%d err=%v", path, size, mtime, err)
			return
		}
		payload := EncodeVideoProbeData(VideoProbeDataPayload{
			Status: StatusOK, Container: VideoContainerMOV,
			Flags:      VideoFlagRisk | VideoFlagMoovSeparate,
			VideoCodec: "HEVC", AudioCodec: "Opus",
			MoovOffset: 2048, MoovLength: 1024,
		})
		_ = WriteFrame(h.out, Frame{Type: FrameVideoProbeData, RequestID: req.RequestID, Payload: payload})
		c := h.expect(t, FrameCredit)
		if n, _ := DecodeCredit(c.Payload); n != uint32(len(payload)) {
			t.Errorf("video probe credit = %d, want %d", n, len(payload))
		}
	})
	defer cleanup()
	if s.Capabilities()&CapVideoProbe == 0 {
		t.Fatalf("capabilities %#x lack video probe", s.Capabilities())
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	res, err := s.VideoProbe(ctx, VideoProbeRequest{Path: "/home/viewer/tail.mov", Size: 4096, ModTimeSecs: 1700000000})
	if err != nil {
		t.Fatalf("VideoProbe: %v", err)
	}
	if res.Status != StatusOK || res.Container != VideoContainerMOV || !res.CompatibilityRisk || !res.MoovSeparate ||
		res.VideoCodec != "HEVC" || res.AudioCodec != "Opus" || res.MoovOffset != 2048 || res.MoovLength != 1024 {
		t.Fatalf("unexpected video probe result: %+v", res)
	}

	for _, bad := range [][]byte{
		EncodeVideoProbeData(VideoProbeDataPayload{Status: StatusOK, Container: 9}),
		EncodeVideoProbeData(VideoProbeDataPayload{Status: StatusOK, Container: VideoContainerMP4, Flags: 0x80}),
		EncodeVideoProbeData(VideoProbeDataPayload{Status: StatusOK, Container: VideoContainerMP4, MoovLength: VideoMoovMaxPrefetch + 1}),
		append(EncodeVideoProbeData(VideoProbeDataPayload{Status: StatusSourceChanged}), 1),
	} {
		if _, err := DecodeVideoProbeData(bad); err == nil {
			t.Fatalf("DecodeVideoProbeData accepted malformed payload %x", bad)
		}
	}
}
