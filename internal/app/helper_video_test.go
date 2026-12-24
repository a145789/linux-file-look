package app

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"linux-file-look/internal/remote"
	"linux-file-look/internal/thumbhelper"
)

type stubVideoSession struct {
	*stubStreamSession
	probeRes   thumbhelper.VideoProbeResult
	probeErr   error
	probeCalls atomic.Int32
}

func (s *stubVideoSession) VideoProbe(ctx context.Context, req thumbhelper.VideoProbeRequest) (thumbhelper.VideoProbeResult, error) {
	s.probeCalls.Add(1)
	if s.probeErr != nil {
		return thumbhelper.VideoProbeResult{}, s.probeErr
	}
	return s.probeRes, ctx.Err()
}

func TestVideoProbeHintWording(t *testing.T) {
	if got := videoProbeHint(thumbhelper.VideoProbeResult{}); got != "" {
		t.Fatalf("compatible/unknown probe produced hint %q", got)
	}
	got := videoProbeHint(thumbhelper.VideoProbeResult{CompatibilityRisk: true, VideoCodec: "HEVC", AudioCodec: "Opus"})
	if got == "" || !videoContainsAll(got, "HEVC", "Opus", "该视频编码可能无法在内置播放器播放，建议下载观看") {
		t.Fatalf("risk hint = %q", got)
	}
	got = videoProbeHint(thumbhelper.VideoProbeResult{CompatibilityRisk: true})
	if got == "" || !videoContainsAll(got, "建议下载观看") {
		t.Fatalf("unknown-codec hint = %q", got)
	}
}

func videoContainsAll(s string, parts ...string) bool {
	for _, p := range parts {
		found := false
		for i := 0; i+len(p) <= len(s); i++ {
			if s[i:i+len(p)] == p {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

func TestViewerVideoProbePublishesHintAndPrefetchesMoov(t *testing.T) {
	home := "/home/u"
	mod := time.Unix(1700000000, 0)
	data := make([]byte, 4096)
	for i := range data {
		data[i] = byte(i)
	}
	moovOffset := 2048
	moov := data[moovOffset : moovOffset+1024]
	path := home + "/clip.mp4"
	fsys := newFakeFS(home)
	fsys.setFile(path, data)
	fsys.setDir(home, fileEntry(path, data, mod))
	env := newTestEnv(t, fsys)
	env.connectOK()
	streamSess := &stubStreamSession{
		caps: thumbhelper.CapStreamRead | thumbhelper.CapVideoProbe,
		handle: func(req thumbhelper.StreamReadRequest) thumbhelper.StreamHandle {
			return fullStreamHandle(data[req.Offset : req.Offset+req.Length])
		},
	}
	sess := &stubVideoSession{
		stubStreamSession: streamSess,
		probeRes: thumbhelper.VideoProbeResult{
			Status: thumbhelper.StatusOK, Container: thumbhelper.VideoContainerMP4,
			CompatibilityRisk: true, MoovSeparate: true, VideoCodec: "HEVC", AudioCodec: "Opus",
			MoovOffset: uint64(moovOffset), MoovLength: uint32(len(moov)),
		},
	}
	env.app.thumbSession = sess
	env.app.thumbActive = true
	env.app.thumbEpoch = 77
	entry := remote.Entry{Path: path, Name: "clip.mp4", Size: int64(len(data)), ModTime: mod, Type: "file"}
	viewer := env.app.OpenViewer(entry)
	if viewer == nil {
		t.Fatal("video OpenViewer returned nil")
	}
	defer viewer.Close()
	env.pumpUntil("video probe hint published and moov warmed", func() bool {
		if sess.probeCalls.Load() != 1 || viewer.VideoHint.Peek() == "" {
			return false
		}
		key := videoWarmupKeyFor(entry)
		warm, ok := env.app.videoWarmups.get(key, uint64(moovOffset), len(moov))
		return ok && string(warm) == string(moov)
	})
	if len(streamSess.snapshot()) != 1 {
		t.Fatalf("moov prefetch stream requests = %+v", streamSess.snapshot())
	}
	req := streamSess.snapshot()[0]
	if req.Offset != uint64(moovOffset) || req.Length != uint64(len(moov)) || req.AdaptiveCompression || req.ReadToEOF {
		t.Fatalf("moov prefetch request = %+v", req)
	}
	if env.app.Phase.Peek() != PhaseConnected {
		t.Fatalf("video probe interrupted main session: %v", env.app.Phase.Peek())
	}
}

func TestHelperRangeReaderServesWarmupWithoutRemoteOpen(t *testing.T) {
	home := "/home/u"
	mod := time.Unix(1700000000, 0)
	data := make([]byte, 128)
	for i := range data {
		data[i] = byte(255 - i)
	}
	entry := remote.Entry{Path: home + "/clip.mp4", Name: "clip.mp4", Size: int64(len(data)), ModTime: mod, Type: "file"}
	fsys := newFakeFS(home)
	store := newVideoWarmupStore(4, 8<<20)
	moov := data[64:112]
	store.put(videoWarmupKeyFor(entry), 64, moov)
	sess := &stubStreamSession{caps: thumbhelper.CapStreamRead, openErr: context.Canceled}
	base := &helperStreamFS{
		base: fsys, sess: sess, epoch: 5, entry: entry,
		warmups: store, key: videoWarmupKeyFor(entry),
	}
	rd, err := base.Open(context.Background(), entry.Path)
	if err != nil {
		t.Fatal(err)
	}
	defer rd.Close()
	p := make([]byte, len(moov))
	n, err := rd.ReadAt(p, 64)
	if err != nil || n != len(moov) || string(p) != string(moov) {
		t.Fatalf("warm ReadAt n=%d err=%v data=%x", n, err, p)
	}
	if len(sess.snapshot()) != 0 {
		t.Fatalf("warmup ReadAt opened remote stream: %+v", sess.snapshot())
	}
}
