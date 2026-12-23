package thumbhelper

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestListDirProtocolAndStreamingBatches(t *testing.T) {
	first := []DirEntry{
		{Name: "alpha.txt", Kind: DirKindFile, Size: 12, MtimeSecs: 1700000000, MtimeNS: 123, Mode: 0o644},
		{Name: "目录", Kind: DirKindDir, Size: 4096, MtimeSecs: 1700000001, Mode: 0o755},
	}
	second := []DirEntry{
		{Name: "link", Kind: DirKindSymlink, Size: 9, MtimeSecs: 1700000002, Mode: 0o777},
		{Name: "fifo", Kind: DirKindOther, Size: 0, MtimeSecs: 1700000003, Mode: 0o600},
	}
	s, _, cleanup := newFakeHelper(t, func(h *fakeHelper) {
		h.expect(t, FrameHello)
		h.sendAck(t)
		h.expect(t, FrameCredit)
		req := h.expect(t, FrameListDirReq)
		dir, err := DecodeListDirRequest(req.Payload)
		if err != nil || dir != "/home/viewer/big" {
			t.Errorf("ListDir request dir=%q err=%v", dir, err)
			return
		}
		for seq, batch := range [][]DirEntry{first, second} {
			payload := EncodeListDirData(StatusOK, false, batch)
			if err := WriteFrame(h.out, Frame{Type: FrameListDirData, RequestID: req.RequestID, Seq: uint32(seq), Payload: payload}); err != nil {
				t.Errorf("write list batch: %v", err)
				return
			}
			c := h.expect(t, FrameCredit)
			if n, _ := DecodeCredit(c.Payload); n != uint32(len(payload)) {
				t.Errorf("list credit = %d, want %d", n, len(payload))
			}
		}
		final := EncodeListDirData(StatusOK, true, nil)
		_ = WriteFrame(h.out, Frame{Type: FrameListDirData, RequestID: req.RequestID, Seq: 2, Payload: final})
		c := h.expect(t, FrameCredit)
		if n, _ := DecodeCredit(c.Payload); n != 12 {
			t.Errorf("final credit = %d, want 12", n)
		}
	})
	defer cleanup()
	if s.Capabilities()&CapListDir == 0 {
		t.Fatalf("capabilities %#x lack list_dir", s.Capabilities())
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	res, err := s.ListDir(ctx, "/home/viewer/big")
	if err != nil {
		t.Fatalf("ListDir: %v", err)
	}
	if res.Status != StatusOK || len(res.Entries) != 4 {
		t.Fatalf("ListDir result = %+v", res)
	}
	if res.Entries[0].Name != "alpha.txt" || res.Entries[1].Kind != DirKindDir ||
		res.Entries[2].Kind != DirKindSymlink || res.Entries[3].Kind != DirKindOther ||
		res.Entries[1].MtimeSecs != 1700000001 {
		t.Fatalf("decoded entries = %+v", res.Entries)
	}
}

func TestListDirCancelAndDecodeValidation(t *testing.T) {
	s, _, cleanup := newFakeHelper(t, func(h *fakeHelper) {
		h.expect(t, FrameHello)
		h.sendAck(t)
		h.expect(t, FrameCredit)
		req := h.expect(t, FrameListDirReq)
		_ = req
		h.expect(t, FrameCancel)
	})
	defer cleanup()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := s.ListDir(ctx, "/home/viewer/slow")
		done <- err
	}()
	time.Sleep(20 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("ListDir cancel err = %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("ListDir did not return promptly on cancel")
	}

	valid := EncodeListDirData(StatusOK, false, []DirEntry{{Name: "a", Kind: DirKindFile, Size: 1, Mode: 0o644}})
	if got, err := DecodeListDirData(valid); err != nil || len(got.Entries) != 1 {
		t.Fatalf("DecodeListDirData valid = %+v, %v", got, err)
	}
	for _, bad := range [][]byte{
		EncodeListDirData(StatusOK, false, []DirEntry{{Name: "../evil", Kind: DirKindFile}}),
		EncodeListDirData(StatusOK, false, []DirEntry{{Name: "a/b", Kind: DirKindFile}}),
		EncodeListDirData(StatusOK, false, []DirEntry{{Name: "x", Kind: 9}}),
		append(EncodeListDirData(StatusOK, true, nil), 1),
	} {
		if _, err := DecodeListDirData(bad); err == nil {
			t.Fatalf("DecodeListDirData accepted malformed batch %x", bad)
		}
	}
}

func BenchmarkListDirCodec10k(b *testing.B) {
	entries := make([]DirEntry, 10_000)
	for i := range entries {
		entries[i] = DirEntry{
			Name: "entry-" + string(rune('a'+i%26)) + "-" + time.Unix(int64(i), 0).Format("150405"),
			Kind: DirKindFile, Size: uint64(i), MtimeSecs: 1700000000 + int64(i), Mode: 0o644,
		}
	}
	batches := make([][]byte, 0, 80)
	for start := 0; start < len(entries); start += 128 {
		end := min(start+128, len(entries))
		batches = append(batches, EncodeListDirData(StatusOK, false, entries[start:end]))
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		total := 0
		for _, batch := range batches {
			payload, err := DecodeListDirData(batch)
			if err != nil {
				b.Fatal(err)
			}
			total += len(payload.Entries)
		}
		if total != len(entries) {
			b.Fatalf("decoded %d", total)
		}
	}
}
