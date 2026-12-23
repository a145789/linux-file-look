package thumbhelper

import (
	"bytes"
	"context"
	"encoding/hex"
	"testing"
	"time"
)

func TestLZ4RoundTripAndBombCeiling(t *testing.T) {
	// Reference block emitted by the Rust helper's pure-Rust compressor.
	// Decoding it here proves the Go decompressor accepts real helper output.
	vector, err := hex.DecodeString("6f68656c6c6f2006000c50656c6c6f21")
	if err != nil {
		t.Fatal(err)
	}
	want := []byte("hello hello hello hello hello hello hello!")
	got, err := lz4Decompress(vector, len(want), ProbeMaxBytes)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("Rust LZ4 vector decode = %q, %v", got, err)
	}
	if encoded := lz4Compress(want); !bytes.Equal(encoded, vector) {
		t.Fatalf("Go LZ4 output = %x, want Rust reference %x", encoded, vector)
	}

	samples := [][]byte{
		nil,
		[]byte("a"),
		bytes.Repeat([]byte("hello text "), 20_000),
		func() []byte {
			b := make([]byte, 256*1024)
			var state uint64 = 0x12345678
			for i := range b {
				state = state*6364136223846793005 + 1
				b[i] = byte(state >> 33)
			}
			return b
		}(),
	}
	for _, sample := range samples {
		encoded := lz4Compress(sample)
		decoded, err := lz4Decompress(encoded, len(sample), 256*1024)
		if err != nil || !bytes.Equal(decoded, sample) {
			t.Fatalf("roundtrip len=%d err=%v", len(sample), err)
		}
	}
	bomb := lz4Compress(make([]byte, 200*1024))
	if len(bomb) >= 4096 {
		t.Fatalf("compressible bomb fixture unexpectedly large: %d", len(bomb))
	}
	if _, err := lz4Decompress(bomb, 200*1024, 100*1024); err == nil {
		t.Fatal("lz4Decompress accepted output beyond hard ceiling")
	}
	if _, err := lz4Decompress(bomb, 256*1024, 256*1024); err == nil {
		t.Fatal("lz4Decompress accepted a mismatched declared length")
	}
	for _, bad := range [][]byte{{0xf0}, {0x00, 0, 0}, {0x00, 1, 0}, {0x10, 'a', 0}} {
		if _, err := lz4Decompress(bad, 16, 256*1024); err == nil {
			t.Fatalf("lz4Decompress accepted malformed block %x", bad)
		}
	}
}

func TestProbeReadCompressedChunkingAndValidation(t *testing.T) {
	raw := bytes.Repeat([]byte("line of 文本 text\n"), 10_000)
	if len(raw) > ProbeMaxBytes {
		raw = raw[:ProbeMaxBytes]
	}
	wire := lz4Compress(raw)
	s, _, cleanup := newFakeHelper(t, func(h *fakeHelper) {
		h.expect(t, FrameHello)
		h.sendAck(t)
		h.expect(t, FrameCredit)
		req := h.expect(t, FrameProbeReq)
		pr, err := DecodeProbeReadRequest(req.Payload)
		if err != nil {
			t.Errorf("DecodeProbeReadRequest: %v", err)
			return
		}
		if pr.Path != "/home/viewer/big.ts" || pr.Flags != ProbeRequestFlagCompress || pr.SourceSize != uint64(len(raw)) {
			t.Errorf("probe request = %+v", pr)
		}
		meta := ProbeReadDataPayload{
			Status: StatusOK, Flags: ProbeResultCompressed | ProbeResultTruncated,
			Codec: ProbeCodecLZ4, FileSize: 300 * 1024, BytesRead: uint32(len(raw)),
			RawLen: uint32(len(raw)), TotalLen: uint32(len(wire)),
		}
		for off, seq := 0, uint32(0); off < len(wire); seq++ {
			end := min(off+20_000, len(wire))
			chunk := meta
			chunk.Offset = uint32(off)
			chunk.Data = wire[off:end]
			if err := WriteFrame(h.out, Frame{Type: FrameProbeData, RequestID: req.RequestID, Seq: seq, Payload: EncodeProbeReadData(chunk)}); err != nil {
				t.Errorf("write probe chunk: %v", err)
				return
			}
			c := h.expect(t, FrameCredit)
			if got, _ := DecodeCredit(c.Payload); got != uint32(28+end-off) {
				t.Errorf("credit replenishment = %d, want %d", got, 28+end-off)
			}
			off = end
		}
	})
	defer cleanup()
	if s.Capabilities()&CapProbeRead == 0 {
		t.Fatalf("capabilities = %#x, missing probe read", s.Capabilities())
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	res, err := s.ProbeRead(ctx, ProbeReadRequest{Path: "/home/viewer/big.ts", Size: uint64(len(raw)), AllowCompression: true})
	if err != nil {
		t.Fatalf("ProbeRead: %v", err)
	}
	if res.Status != StatusOK || res.Binary || !res.Truncated || res.FileSize != 300*1024 ||
		res.BytesRead != int64(len(raw)) || !bytes.Equal(res.Raw, raw) {
		t.Fatalf("unexpected probe result: status=%s binary=%v truncated=%v size=%d bytes=%d raw=%d",
			res.Status, res.Binary, res.Truncated, res.FileSize, res.BytesRead, len(res.Raw))
	}
}

func TestProbeReadBinaryAndEmptyCarryNoBody(t *testing.T) {
	for _, tc := range []struct {
		name     string
		flags    uint8
		fileSize uint64
		read     uint32
		wantBin  bool
	}{
		{"binary", ProbeResultBinary, 4096, 64, true},
		{"empty", 0, 0, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, cleanup := newFakeHelper(t, func(h *fakeHelper) {
				h.expect(t, FrameHello)
				h.sendAck(t)
				h.expect(t, FrameCredit)
				req := h.expect(t, FrameProbeReq)
				meta := ProbeReadDataPayload{Status: StatusOK, Flags: tc.flags, Codec: ProbeCodecRaw, FileSize: tc.fileSize, BytesRead: tc.read}
				_ = WriteFrame(h.out, Frame{Type: FrameProbeData, RequestID: req.RequestID, Payload: EncodeProbeReadData(meta)})
				h.expect(t, FrameCredit)
			})
			defer cleanup()
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			res, err := s.ProbeRead(ctx, ProbeReadRequest{Path: "/home/viewer/x", Size: tc.fileSize})
			if err != nil {
				t.Fatalf("ProbeRead: %v", err)
			}
			if res.Binary != tc.wantBin || res.FileSize != tc.fileSize || len(res.Raw) != 0 {
				t.Fatalf("probe result = %+v", res)
			}
		})
	}
}

func TestProbeReadLZ4BombIsFatalProtocolError(t *testing.T) {
	raw := make([]byte, 256*1024)
	wire := lz4Compress(raw)
	s, _, cleanup := newFakeHelper(t, func(h *fakeHelper) {
		h.expect(t, FrameHello)
		h.sendAck(t)
		h.expect(t, FrameCredit)
		req := h.expect(t, FrameProbeReq)
		meta := ProbeReadDataPayload{
			Status: StatusOK, Flags: ProbeResultCompressed, Codec: ProbeCodecLZ4,
			FileSize: 256 * 1024, BytesRead: 128 * 1024, RawLen: 128 * 1024,
			TotalLen: uint32(len(wire)), Data: wire,
		}
		_ = WriteFrame(h.out, Frame{Type: FrameProbeData, RequestID: req.RequestID, Payload: EncodeProbeReadData(meta)})
	})
	defer cleanup()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	// A compressed body that expands beyond the declared raw length must be
	// rejected as a fatal protocol violation, never returned as text.
	if _, err := s.ProbeRead(ctx, ProbeReadRequest{Path: "/home/viewer/x"}); err == nil {
		t.Fatal("ProbeRead accepted corrupted compressed body")
	}
}

func BenchmarkProbeLZ4Codec256K(b *testing.B) {
	raw := bytes.Repeat([]byte("export const 提示 = '你好'; // repeated line\n"), 6000)
	raw = raw[:ProbeMaxBytes]
	b.SetBytes(int64(len(raw)))
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		wire := lz4Compress(raw)
		if _, err := lz4Decompress(wire, len(raw), ProbeMaxBytes); err != nil {
			b.Fatal(err)
		}
	}
}
