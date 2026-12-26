package sftpfs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"

	"github.com/pkg/sftp"

	"linux-file-look/internal/remote"
)

// fileReader is the remote.Reader implementation. It owns one SFTP file handle
// and is bound to the context supplied to Client.Open.
type fileReader struct {
	ctx      context.Context
	file     *sftp.File
	client   *Client
	stop     func() bool
	stopOnce sync.Once

	mu           sync.Mutex
	closing      bool
	closeStarted bool
	active       int
	closeErr     error
	closeSignal  chan struct{}
}

func newFileReader(ctx context.Context, file *sftp.File, client *Client) *fileReader {
	r := &fileReader{
		ctx:         ctx,
		file:        file,
		client:      client,
		closeSignal: make(chan struct{}),
	}
	r.stop = context.AfterFunc(ctx, r.initiateClose)
	return r
}

// initiateClose marks the reader closing and releases its SFTP handle once no
// pkg/sftp ReadAt is still running on it. It never closes the shared Client:
// cancellation and slow server replies are local to this reader. Closing the
// shared transport is reserved for Client.Close (disconnect/shutdown).
func (r *fileReader) initiateClose() {
	r.mu.Lock()
	if r.closing {
		r.mu.Unlock()
		return
	}
	r.closing = true
	close(r.closeSignal)
	r.mu.Unlock()
	r.startFileClose()
}

// startFileClose starts the single underlying sftp.File.Close once the reader
// is closing and no underlying ReadAt remains active. pkg/sftp's File.Close
// waits for its own read lock, so deferring it until active reaches zero keeps
// Close/ReadAt from overlapping and keeps a stalled read from blocking the
// caller. The CLOSE round trip runs in the background; a slow server reply no
// longer tears down the shared session. Client.Close still releases this
// goroutine by closing the transport.
func (r *fileReader) startFileClose() {
	r.mu.Lock()
	if !r.closing || r.closeStarted || r.active > 0 {
		r.mu.Unlock()
		return
	}
	r.closeStarted = true
	file := r.file
	r.mu.Unlock()
	go func() {
		var obs *opObserver
		if r.client != nil {
			obs = r.client.obs
		}
		start := obs.begin()
		err := file.Close()
		if err != nil && (r.ctx.Err() != nil || r.client == nil || r.client.closed.Load() || isConnLost(err)) {
			// The handle was only closed to honor cancellation or transport
			// teardown (or the transport was already gone); the local handle is
			// released even if the CLOSE request could not reach the server.
			err = nil
		}
		obs.record("close", start, 0, -1, err)
		r.mu.Lock()
		r.closeErr = err
		r.mu.Unlock()
	}()
}

func (r *fileReader) isClosing() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.closing
}

// Close initiates releasing the reader's SFTP handle. It is idempotent and
// safe for concurrent use, and returns promptly: a reader with an in-flight
// ReadAt or a slow server CLOSE finishes releasing its handle in the
// background while the shared session stays usable. After Close, ReadAt
// returns a canceled-class error.
func (r *fileReader) Close() error {
	if r == nil {
		return nil
	}
	r.initiateClose()
	r.stopOnce.Do(func() {
		if r.stop != nil {
			r.stop()
		}
	})
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.closeErr
}

type readResult struct {
	n    int
	err  error
	data []byte
}

// ReadAt reads len(p) bytes at off without changing any shared file offset.
// It checks the bound context before issuing the request. A normal
// end-of-file is reported as io.EOF; cancellation, closure and transport loss
// are reported with remote error classifications. If ctx is canceled or Close
// is called while pkg/sftp's blocking ReadAt is in flight, ReadAt returns
// promptly with the corresponding classification; the underlying read is
// tracked until it finishes and the handle is then released, without touching
// the shared Client.
func (r *fileReader) ReadAt(p []byte, off int64) (int, error) {
	const op = "read"
	if r == nil {
		return 0, remote.Wrap(remote.KindCanceled, op, os.ErrClosed)
	}
	if err := r.ctx.Err(); err != nil {
		return 0, ctxError(op, err, nil)
	}
	if off < 0 {
		return 0, remote.Wrap(remote.KindOther, op, fmt.Errorf("无效的读取偏移: %d", off))
	}

	r.mu.Lock()
	if r.closing {
		r.mu.Unlock()
		return 0, errReaderClosed(op)
	}
	r.active++
	file := r.file
	signal := r.closeSignal
	r.mu.Unlock()

	// The blocking pkg/sftp call writes into scratch owned by the worker, not
	// into the caller's p. If ReadAt returns early on cancellation or Close,
	// the caller may immediately reuse p while the worker is still blocked;
	// scratch is then simply discarded when the worker finishes. Only the
	// caller copies into p, after receiving a completed result.
	var obs *opObserver
	if r.client != nil {
		obs = r.client.obs
	}
	start := obs.begin()
	scratch := make([]byte, len(p))
	done := make(chan readResult)
	go func() {
		n, err := file.ReadAt(scratch, off)
		r.mu.Lock()
		r.active--
		r.mu.Unlock()
		// Release the handle if this was the last in-flight read of a reader
		// that was canceled/closed while the read was running.
		r.startFileClose()
		if r.ctx.Err() != nil || r.isClosing() {
			return
		}
		select {
		case done <- readResult{n: n, err: err, data: scratch}:
		case <-r.ctx.Done():
		case <-signal:
		}
	}()

	select {
	case res := <-done:
		n := res.n
		if n < 0 {
			n = 0
		}
		if n > len(p) {
			n = len(p)
		}
		if n > len(res.data) {
			n = len(res.data)
		}
		copy(p, res.data[:n])
		if ctxErr := r.ctx.Err(); ctxErr != nil {
			cerr := ctxError(op, ctxErr, res.err)
			obs.record(op, start, int64(n), -1, cerr)
			return n, cerr
		}
		if r.isClosing() {
			cerr := errReaderClosed(op)
			obs.record(op, start, int64(n), -1, cerr)
			return n, cerr
		}
		if res.err != nil {
			// A bare io.EOF after the shared client was closed is the write
			// path failing on a dead channel, not a normal end of file.
			if isNormalEOF(res.err) && !(r.client != nil && r.client.closed.Load()) {
				obs.record(op, start, int64(n), -1, res.err)
				return n, res.err
			}
			var classified *remote.Error
			if errors.As(res.err, &classified) {
				obs.record(op, start, int64(n), -1, res.err)
				return n, res.err
			}
			cerr := classifySessionError(op, res.err)
			obs.record(op, start, int64(n), -1, cerr)
			return n, cerr
		}
		obs.record(op, start, int64(n), -1, nil)
		return n, nil
	case <-r.ctx.Done():
		cerr := ctxError(op, r.ctx.Err(), nil)
		obs.record(op, start, 0, -1, cerr)
		return 0, cerr
	case <-signal:
		cerr := errReaderClosed(op)
		obs.record(op, start, 0, -1, cerr)
		return 0, cerr
	}
}

func errReaderClosed(op string) error {
	return remote.Wrap(remote.KindCanceled, op, fmt.Errorf("读取句柄已关闭: %w", os.ErrClosed))
}

// isNormalEOF distinguishes the SFTP end-of-file status (a normal short read
// from io.ReaderAt) from transport loss that happens to wrap io.EOF.
func isNormalEOF(err error) bool {
	if err == io.EOF {
		return true
	}
	if !errors.Is(err, io.EOF) {
		return false
	}
	return !isTransportLoss(err)
}
