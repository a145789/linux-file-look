package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"testing"
	"time"

	"linux-file-look/internal/remote"
)

type eofScriptReaderAt struct {
	data []byte
	err  error
	// failOffset >= 0 makes ReadAt fail at/after that offset; a request
	// crossing it returns the available bytes together with err.
	failOffset int64
}

func (r *eofScriptReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if r.failOffset >= 0 && off >= r.failOffset {
		return 0, r.err
	}
	limit := int64(len(r.data))
	if r.failOffset >= 0 && r.failOffset < limit {
		limit = r.failOffset
	}
	if off >= limit {
		return 0, io.EOF
	}
	n := copy(p, r.data[off:limit])
	if r.failOffset >= 0 && off+int64(n) >= r.failOffset {
		return n, r.err
	}
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func TestReadAtFullDoesNotSwallowWrappedEOF(t *testing.T) {
	wrappedEOF := fmt.Errorf("remote disconnected: %w", io.EOF)
	disconnect := remote.Wrap(remote.KindDisconnected, "read", wrappedEOF)

	t.Run("first read wrapped EOF", func(t *testing.T) {
		r := &eofScriptReaderAt{err: wrappedEOF, failOffset: 0}
		buf := make([]byte, 8)
		err := readAtFull(context.Background(), r, buf)
		if err == nil || !errors.Is(err, wrappedEOF) {
			t.Fatalf("readAtFull error = %v, want wrapping %v", err, wrappedEOF)
		}
		if errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("readAtFull converted wrapped EOF into io.ErrUnexpectedEOF: %v", err)
		}
	})

	t.Run("mid-file classified disconnect with wrapped EOF", func(t *testing.T) {
		r := &eofScriptReaderAt{data: []byte("abcdefgh"), err: disconnect, failOffset: 4}
		buf := make([]byte, 8)
		err := readAtFull(context.Background(), r, buf)
		if err != disconnect {
			t.Fatalf("readAtFull error = %v, want the classified remote error unchanged: %v", err, disconnect)
		}
		if !remote.IsDisconnect(err) {
			t.Fatalf("readAtFull error lost disconnected classification: %v", err)
		}
		if errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("readAtFull converted classified disconnect into io.ErrUnexpectedEOF: %v", err)
		}
	})

	t.Run("true EOF inside buffer is still unexpected EOF", func(t *testing.T) {
		r := &eofScriptReaderAt{data: []byte("abc"), failOffset: -1}
		buf := make([]byte, 8)
		err := readAtFull(context.Background(), r, buf)
		if !errors.Is(err, io.ErrUnexpectedEOF) {
			t.Fatalf("readAtFull short true EOF error = %v, want io.ErrUnexpectedEOF", err)
		}
	})

	t.Run("true EOF exactly filling buffer succeeds", func(t *testing.T) {
		r := &eofScriptReaderAt{data: []byte("abcd"), failOffset: -1}
		buf := make([]byte, 4)
		if err := readAtFull(context.Background(), r, buf); err != nil {
			t.Fatalf("readAtFull exact EOF = %v, want nil", err)
		}
		if string(buf) != "abcd" {
			t.Fatalf("readAtFull buffer = %q, want abcd", buf)
		}
	})

	t.Run("context canceled before read", func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		r := &eofScriptReaderAt{data: []byte("abcd"), failOffset: -1}
		start := time.Now()
		err := readAtFull(ctx, r, make([]byte, 4))
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("cancelled readAtFull error = %v, want context.Canceled", err)
		}
		if time.Since(start) > time.Second {
			t.Fatalf("cancelled readAtFull took %v", time.Since(start))
		}
	})
}
