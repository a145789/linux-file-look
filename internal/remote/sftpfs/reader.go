package sftpfs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"time"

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

	mu       sync.Mutex
	closing  bool
	finished bool
	done     chan struct{}
	active   int
	closeErr error
}

// readerCloseGrace bounds how long releasing an idle file handle may wait for
// the server's CLOSE reply before the transport is torn down. On a responsive
// connection the reply arrives quickly and the Client stays usable; on a
// stalled connection Close/cancel still returns promptly.
const readerCloseGrace = 500 * time.Millisecond

func newFileReader(ctx context.Context, file *sftp.File, client *Client) *fileReader {
	r := &fileReader{
		ctx:    ctx,
		file:   file,
		client: client,
		done:   make(chan struct{}),
	}
	r.stop = context.AfterFunc(ctx, r.initiateClose)
	return r
}

// initiateClose releases the underlying SFTP handle exactly once. Concurrent
// callers wait for that single teardown to finish.
func (r *fileReader) initiateClose() {
	r.mu.Lock()
	if r.closing {
		r.mu.Unlock()
		<-r.done
		return
	}
	r.closing = true
	active := r.active
	r.mu.Unlock()

	if active > 0 {
		// pkg/sftp holds a read lock on the handle while a ReadAt waits for
		// the server, so File.Close would block behind that read. Tear down
		// the shared transport to release the pending read and the handle.
		// Canceling or closing a reader while a read is in flight therefore
		// closes the Client; idle cancel/Close only closes this file handle.
		_ = r.client.Close()
	}

	var timer *time.Timer
	if active == 0 && r.client != nil {
		timer = time.AfterFunc(readerCloseGrace, func() {
			r.mu.Lock()
			defer r.mu.Unlock()
			if !r.finished {
				_ = r.client.Close()
			}
		})
	}

	err := r.file.Close()
	if timer != nil {
		timer.Stop()
	}
	r.mu.Lock()
	if err != nil && (r.ctx.Err() != nil || r.client == nil || r.client.closed.Load() || isConnLost(err)) {
		// The handle was only closed to honor cancellation or transport
		// teardown (or the transport was already gone); the local handle is
		// released even if the CLOSE request could not reach the server.
		err = nil
	}
	r.finished = true
	r.closeErr = err
	r.mu.Unlock()
	close(r.done)
}

// Close releases the reader's SFTP handle. It is idempotent and safe for
// concurrent use. After Close, ReadAt returns a canceled-class error.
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

// ReadAt reads len(p) bytes at off without changing any shared file offset.
// It checks the bound context before issuing the request. A normal
// end-of-file is reported as io.EOF; cancellation, closure and transport loss
// are reported with remote error classifications.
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
	r.mu.Unlock()

	n, err := file.ReadAt(p, off)

	r.mu.Lock()
	r.active--
	closing := r.closing
	r.mu.Unlock()

	if ctxErr := r.ctx.Err(); ctxErr != nil {
		return n, ctxError(op, ctxErr, err)
	}
	if closing {
		return n, errReaderClosed(op)
	}
	if err != nil {
		if isNormalEOF(err) {
			return n, err
		}
		var classified *remote.Error
		if errors.As(err, &classified) {
			return n, err
		}
		return n, classifySessionError(op, err)
	}
	return n, nil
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
	if errors.Is(err, sftp.ErrSSHFxConnectionLost) ||
		errors.Is(err, sftp.ErrSSHFxNoConnection) ||
		errors.Is(err, net.ErrClosed) ||
		errors.Is(err, os.ErrClosed) ||
		errors.Is(err, io.ErrUnexpectedEOF) {
		return false
	}
	return !containsAny(err.Error(),
		"connection lost", "connection closed", "broken pipe", "connection reset",
		"forcibly closed", "use of closed network connection", "wsarecv", "wsasend",
		"ssh: disconnect", "channel closed", "session not started", "unexpected eof",
	)
}
