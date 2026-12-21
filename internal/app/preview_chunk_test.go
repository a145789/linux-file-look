package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"testing"
	"time"

	"linux-file-look/internal/remote"
)

// readAtFunc adapts a function to io.ReaderAt for the readAtFull chunk tests.
type readAtFunc func(p []byte, off int64) (int, error)

func (f readAtFunc) ReadAt(p []byte, off int64) (int, error) { return f(p, off) }

func TestReadAtFullBoundsEachReadAtChunk(t *testing.T) {
	if readAtFullChunk != 4<<20 {
		t.Fatalf("readAtFullChunk = %d, want 4 MiB", readAtFullChunk)
	}
	for _, tc := range []struct {
		name      string
		size      int
		wantCalls []int
	}{
		{name: "exactly one chunk", size: readAtFullChunk, wantCalls: []int{readAtFullChunk}},
		{name: "8 MiB in two calls", size: 8 << 20, wantCalls: []int{readAtFullChunk, readAtFullChunk}},
		{name: "two full chunks and a tail", size: 2*readAtFullChunk + 12345, wantCalls: []int{readAtFullChunk, readAtFullChunk, 12345}},
		{name: "16 MiB in four calls", size: 4 * readAtFullChunk, wantCalls: []int{readAtFullChunk, readAtFullChunk, readAtFullChunk, readAtFullChunk}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := make([]byte, tc.size)
			for i := range data {
				data[i] = byte(i*7 + i/251)
			}
			var calls []int
			var offsets []int64
			r := readAtFunc(func(p []byte, off int64) (int, error) {
				calls = append(calls, len(p))
				offsets = append(offsets, off)
				n := copy(p, data[off:])
				if n < len(p) {
					return n, io.EOF
				}
				return n, nil
			})
			buf := make([]byte, tc.size)
			if err := readAtFull(context.Background(), r, buf); err != nil {
				t.Fatalf("readAtFull: %v", err)
			}
			if !bytes.Equal(buf, data) {
				t.Fatal("readAtFull buffer does not match source data")
			}
			if len(calls) != len(tc.wantCalls) {
				t.Fatalf("ReadAt calls = %v, want %v", calls, tc.wantCalls)
			}
			var wantOffset int64
			for i, want := range tc.wantCalls {
				if calls[i] != want {
					t.Fatalf("ReadAt call %d len(p) = %d, want %d (all calls: %v)", i, calls[i], want, calls)
				}
				if calls[i] > readAtFullChunk {
					t.Fatalf("ReadAt call %d len(p) = %d exceeds chunk %d", i, calls[i], readAtFullChunk)
				}
				if offsets[i] != wantOffset {
					t.Fatalf("ReadAt call %d offset = %d, want %d", i, offsets[i], wantOffset)
				}
				wantOffset += int64(want)
			}
		})
	}
}

func TestReadAtFullChunkBoundaryWrappedEOFPreserved(t *testing.T) {
	wrappedEOF := fmt.Errorf("remote disconnected: %w", io.EOF)
	data := bytes.Repeat([]byte("abcdefgh"), (2*readAtFullChunk)/8)
	r := &eofScriptReaderAt{data: data, err: wrappedEOF, failOffset: readAtFullChunk}
	buf := make([]byte, len(data))
	err := readAtFull(context.Background(), r, buf)
	if err == nil || !errors.Is(err, wrappedEOF) {
		t.Fatalf("readAtFull error = %v, want wrapping %v", err, wrappedEOF)
	}
	if errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("readAtFull converted chunk-boundary wrapped EOF into io.ErrUnexpectedEOF: %v", err)
	}
}

func TestReadAtFullMidChunkClassifiedDisconnect(t *testing.T) {
	wrappedEOF := fmt.Errorf("remote disconnected: %w", io.EOF)
	disconnect := remote.Wrap(remote.KindDisconnected, "read", wrappedEOF)
	data := bytes.Repeat([]byte("0123456789abcdef"), (2*readAtFullChunk)/16)
	failAt := int64(readAtFullChunk + 12345)
	r := &eofScriptReaderAt{data: data, err: disconnect, failOffset: failAt}
	buf := make([]byte, len(data))
	err := readAtFull(context.Background(), r, buf)
	if err != disconnect {
		t.Fatalf("readAtFull error = %v, want the classified disconnect unchanged: %v", err, disconnect)
	}
	if !remote.IsDisconnect(err) {
		t.Fatalf("readAtFull error lost disconnected classification: %v", err)
	}
	if errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("readAtFull converted classified disconnect into io.ErrUnexpectedEOF: %v", err)
	}
	if !bytes.Equal(buf[:failAt], data[:failAt]) {
		t.Fatal("bytes read before the mid-chunk disconnect were not preserved")
	}
	if !bytes.Equal(buf[failAt:], make([]byte, len(buf)-int(failAt))) {
		t.Fatal("bytes after the mid-chunk disconnect were modified")
	}
}

func TestReadAtFullTrueEOFSemantics(t *testing.T) {
	t.Run("exact multiple of chunk succeeds", func(t *testing.T) {
		data := bytes.Repeat([]byte("abcdefgh"), (2*readAtFullChunk)/8)
		r := &eofScriptReaderAt{data: data, failOffset: -1}
		buf := make([]byte, len(data))
		if err := readAtFull(context.Background(), r, buf); err != nil {
			t.Fatalf("readAtFull at exact chunk boundary = %v, want nil", err)
		}
		if !bytes.Equal(buf, data) {
			t.Fatal("readAtFull buffer does not match source data")
		}
	})

	t.Run("true EOF at chunk boundary before buffer end is unexpected", func(t *testing.T) {
		data := bytes.Repeat([]byte("abcdefgh"), readAtFullChunk/8)
		r := &eofScriptReaderAt{data: data, failOffset: -1}
		buf := make([]byte, 2*readAtFullChunk)
		err := readAtFull(context.Background(), r, buf)
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("readAtFull error = %v, want io.ErrUnexpectedEOF", err)
		}
		if !bytes.Equal(buf[:len(data)], data) {
			t.Fatal("bytes before the true EOF were not preserved")
		}
	})

	t.Run("true EOF inside a later chunk is unexpected", func(t *testing.T) {
		data := bytes.Repeat([]byte("abcdefgh"), (readAtFullChunk+10)/8)
		r := &eofScriptReaderAt{data: data, failOffset: -1}
		buf := make([]byte, 2*readAtFullChunk)
		err := readAtFull(context.Background(), r, buf)
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("readAtFull error = %v, want io.ErrUnexpectedEOF", err)
		}
		if !bytes.Equal(buf[:len(data)], data) {
			t.Fatal("bytes before the true EOF were not preserved")
		}
	})
}

func TestReadAtFullZeroProgressIsUnexpectedEOF(t *testing.T) {
	var calls int
	r := readAtFunc(func(p []byte, off int64) (int, error) {
		calls++
		return 0, nil
	})
	err := readAtFull(context.Background(), r, make([]byte, 8))
	if !errors.Is(err, io.ErrUnexpectedEOF) {
		t.Fatalf("readAtFull error = %v, want io.ErrUnexpectedEOF", err)
	}
	if calls != 1 {
		t.Fatalf("ReadAt calls = %d, want 1 (must stop after zero-progress read)", calls)
	}
}

func TestReadAtFullRetriesLegitimateShortReads(t *testing.T) {
	const step = 1 << 20
	total := readAtFullChunk + 3*4096
	data := make([]byte, total)
	for i := range data {
		data[i] = byte(i*13 + i/257)
	}
	var calls int
	var maxP int
	var nextOffset int64
	r := readAtFunc(func(p []byte, off int64) (int, error) {
		calls++
		if len(p) > maxP {
			maxP = len(p)
		}
		if off != nextOffset {
			t.Fatalf("ReadAt offset = %d, want %d", off, nextOffset)
		}
		if off >= int64(len(data)) {
			return 0, io.EOF
		}
		n := len(p)
		if n > step {
			n = step
		}
		if remaining := int(int64(len(data)) - off); n > remaining {
			n = remaining
		}
		copy(p[:n], data[off:off+int64(n)])
		nextOffset = off + int64(n)
		// Short reads shorter than p are legitimate here; readAtFull must
		// keep issuing reads until the whole buffer is filled.
		return n, nil
	})
	buf := make([]byte, total)
	if err := readAtFull(context.Background(), r, buf); err != nil {
		t.Fatalf("readAtFull: %v", err)
	}
	if !bytes.Equal(buf, data) {
		t.Fatal("readAtFull buffer does not match source data")
	}
	if maxP > readAtFullChunk {
		t.Fatalf("max len(p) = %d, want <= %d", maxP, readAtFullChunk)
	}
	if nextOffset != int64(total) {
		t.Fatalf("bytes covered = %d, want %d", nextOffset, total)
	}
	if wantCalls := 5; calls != wantCalls {
		t.Fatalf("ReadAt calls = %d, want %d", calls, wantCalls)
	}
}

func TestReadAtFullCancellationBetweenChunksStopsReading(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var calls int
	r := readAtFunc(func(p []byte, off int64) (int, error) {
		calls++
		for i := range p {
			p[i] = byte('a' + calls)
		}
		if calls == 1 {
			cancel()
		}
		return len(p), nil
	})
	buf := make([]byte, 2*readAtFullChunk)
	start := time.Now()
	err := readAtFull(ctx, r, buf)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("readAtFull error = %v, want context.Canceled", err)
	}
	if calls != 1 {
		t.Fatalf("ReadAt calls = %d, want 1 (no chunk read after cancellation)", calls)
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("cancelled readAtFull took %v; want prompt return", elapsed)
	}
}
