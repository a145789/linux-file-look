package sftpfs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"strings"
	"sync"

	"github.com/pkg/sftp"

	"linux-file-look/internal/remote"
)

// The SFTP write surface is deliberately narrow and separate from remote.FS:
// it exists only for the explicit drag-in upload feature. Every call goes
// through the same context-isolated worker path as reads, never closes the
// shared session on cancellation and never executes remote commands.
var _ remote.UploadFS = (*Client)(nil)

// MkdirAll creates dir and any missing parents. It walks from the root so a
// cancellation stops between components and never runs a long blocking call.
func (c *Client) MkdirAll(ctx context.Context, dir string) error {
	ctx = normalizeContext(ctx)
	const op = "mkdir"
	if err := c.precheck(ctx, op); err != nil {
		return err
	}
	abs, err := c.resolveInput(ctx, dir)
	if err != nil {
		return err
	}
	for _, prefix := range pathPrefixes(abs) {
		if err := c.ensureDir(ctx, prefix); err != nil {
			return err
		}
	}
	return nil
}

// pathPrefixes returns every directory from the root down to abs, skipping
// the root itself.
func pathPrefixes(abs string) []string {
	trimmed := strings.TrimPrefix(normalizeAbsPath(abs), "/")
	if trimmed == "" {
		return nil
	}
	parts := strings.Split(trimmed, "/")
	out := make([]string, 0, len(parts))
	cur := "/"
	for _, part := range parts {
		if part == "" || part == "." {
			continue
		}
		cur = path.Join(cur, part)
		out = append(out, cur)
	}
	return out
}

func (c *Client) ensureDir(ctx context.Context, dir string) error {
	const op = "mkdir"
	if err := ctx.Err(); err != nil {
		return ctxError(op, err, nil)
	}
	entry, statErr := c.Stat(ctx, dir)
	if statErr == nil {
		if entry.IsDir {
			return nil
		}
		return remote.Wrap(remote.KindOther, op, fmt.Errorf("%s 已存在且不是目录", dir))
	}
	if remote.KindOf(statErr) != remote.KindNotExist {
		return statErr
	}
	_, err := callWithContext(ctx, c, op, func() (struct{}, error) {
		return struct{}{}, c.sftp.Mkdir(dir)
	}, nil)
	if err != nil {
		// A concurrent creation or a server that reports an existing entry
		// as a generic failure: accept only if the path is a directory now.
		if e, statErr := c.Stat(ctx, dir); statErr == nil && e.IsDir {
			return nil
		}
		return err
	}
	return nil
}

// Create opens p for writing, creating or truncating it. The returned writer
// is bound to ctx and releases only its own handle on cancellation or Close.
func (c *Client) Create(ctx context.Context, p string) (remote.Writer, error) {
	ctx = normalizeContext(ctx)
	const op = "create"
	if err := c.precheck(ctx, op); err != nil {
		return nil, err
	}
	abs, err := c.resolveInput(ctx, p)
	if err != nil {
		return nil, err
	}
	file, err := callWithContext(ctx, c, op, func() (*sftp.File, error) {
		return c.sftp.OpenFile(abs, os.O_WRONLY|os.O_CREATE|os.O_TRUNC)
	}, closeSFTPFile)
	if err != nil {
		return nil, err
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		if file != nil {
			go closeSFTPFile(file)
		}
		return nil, ctxError(op, ctxErr, nil)
	}
	w := newFileWriter(ctx, file, c)
	if ctxErr := ctx.Err(); ctxErr != nil {
		_ = w.Close()
		return nil, ctxError(op, ctxErr, nil)
	}
	return w, nil
}

// Remove removes a regular file at p. It is used for the temporary upload
// file and for replacing an existing target after explicit confirmation.
func (c *Client) Remove(ctx context.Context, p string) error {
	ctx = normalizeContext(ctx)
	const op = "remove"
	if err := c.precheck(ctx, op); err != nil {
		return err
	}
	abs, err := c.resolveInput(ctx, p)
	if err != nil {
		return err
	}
	_, err = callWithContext(ctx, c, op, func() (struct{}, error) {
		return struct{}{}, c.sftp.Remove(abs)
	}, nil)
	return err
}

// Rename renames oldPath to newPath. It prefers the POSIX rename extension
// (which replaces an existing target) and falls back to the standard rename
// when the server does not support the extension.
func (c *Client) Rename(ctx context.Context, oldPath, newPath string) error {
	ctx = normalizeContext(ctx)
	const op = "rename"
	if err := c.precheck(ctx, op); err != nil {
		return err
	}
	oldAbs, err := c.resolveInput(ctx, oldPath)
	if err != nil {
		return err
	}
	newAbs, err := c.resolveInput(ctx, newPath)
	if err != nil {
		return err
	}
	_, err = callWithContext(ctx, c, op, func() (struct{}, error) {
		if rerr := c.sftp.PosixRename(oldAbs, newAbs); rerr != nil {
			if errors.Is(rerr, sftp.ErrSSHFxOpUnsupported) {
				return struct{}{}, c.sftp.Rename(oldAbs, newAbs)
			}
			return struct{}{}, rerr
		}
		return struct{}{}, nil
	}, nil)
	return err
}

type writeResult struct {
	n   int
	err error
}

// fileWriter is the remote.Writer implementation. It owns one SFTP file
// handle and is bound to the context supplied to Client.Create. Writes run
// in a worker with a private copy of the bytes so a canceled caller can
// return promptly without reusing memory the worker still sends.
type fileWriter struct {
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

func newFileWriter(ctx context.Context, file *sftp.File, client *Client) *fileWriter {
	w := &fileWriter{
		ctx:         ctx,
		file:        file,
		client:      client,
		closeSignal: make(chan struct{}),
	}
	w.stop = context.AfterFunc(ctx, w.initiateClose)
	return w
}

// initiateClose marks the writer closing and releases its handle once no
// Write is running on it. It never closes the shared Client.
func (w *fileWriter) initiateClose() {
	w.mu.Lock()
	if w.closing {
		w.mu.Unlock()
		return
	}
	w.closing = true
	close(w.closeSignal)
	w.mu.Unlock()
	_ = w.startFileClose(false)
}

// startFileClose starts the single underlying sftp.File.Close once the
// writer is closing and no Write is active. With syncClose it runs on the
// calling goroutine and returns the close error (normal completion); without
// it the close runs in the background (cancellation).
func (w *fileWriter) startFileClose(syncClose bool) error {
	w.mu.Lock()
	if !w.closing || w.closeStarted || w.active > 0 {
		w.mu.Unlock()
		return nil
	}
	w.closeStarted = true
	file := w.file
	w.mu.Unlock()
	finish := func(err error) error {
		w.mu.Lock()
		if err != nil && (w.ctx.Err() != nil || w.client == nil || w.client.closed.Load() || isConnLost(err)) {
			// The handle was closed to honor cancellation or transport loss;
			// the local handle is released even if CLOSE could not be sent.
			err = nil
		}
		w.closeErr = err
		w.mu.Unlock()
		return err
	}
	if syncClose {
		return finish(file.Close())
	}
	go func() { _ = finish(file.Close()) }()
	return nil
}

func (w *fileWriter) isClosing() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.closing
}

// Close flushes and releases the writer's SFTP handle. It is idempotent and
// safe for concurrent use. On the normal path (no Write in flight) the CLOSE
// request is awaited and its error returned; when a canceled write is still
// unwinding, Close returns promptly and the handle is released in the
// background.
func (w *fileWriter) Close() error {
	if w == nil {
		return nil
	}
	w.stopOnce.Do(func() {
		if w.stop != nil {
			w.stop()
		}
	})
	w.mu.Lock()
	if !w.closing {
		w.closing = true
		close(w.closeSignal)
	}
	w.mu.Unlock()
	if err := w.startFileClose(true); err != nil {
		return err
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.closeErr
}

// Write writes p at the current remote offset. A bare error is classified
// with classifySessionError; cancellation returns promptly with KindCanceled
// while the worker finishes and releases the handle.
func (w *fileWriter) Write(p []byte) (int, error) {
	const op = "write"
	if w == nil {
		return 0, remote.Wrap(remote.KindCanceled, op, os.ErrClosed)
	}
	if err := w.ctx.Err(); err != nil {
		return 0, ctxError(op, err, nil)
	}
	w.mu.Lock()
	if w.closing {
		w.mu.Unlock()
		return 0, errWriterClosed(op)
	}
	w.active++
	file := w.file
	signal := w.closeSignal
	w.mu.Unlock()

	scratch := make([]byte, len(p))
	copy(scratch, p)
	done := make(chan writeResult)
	go func() {
		n, err := file.Write(scratch)
		w.mu.Lock()
		w.active--
		w.mu.Unlock()
		_ = w.startFileClose(false)
		if w.ctx.Err() != nil || w.isClosing() {
			return
		}
		select {
		case done <- writeResult{n: n, err: err}:
		case <-w.ctx.Done():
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
		if ctxErr := w.ctx.Err(); ctxErr != nil {
			return n, ctxError(op, ctxErr, res.err)
		}
		if w.isClosing() {
			return n, errWriterClosed(op)
		}
		if res.err != nil {
			var classified *remote.Error
			if errors.As(res.err, &classified) {
				return n, res.err
			}
			return n, classifySessionError(op, res.err)
		}
		return n, nil
	case <-w.ctx.Done():
		return 0, ctxError(op, w.ctx.Err(), nil)
	case <-signal:
		return 0, errWriterClosed(op)
	}
}

func errWriterClosed(op string) error {
	return remote.Wrap(remote.KindCanceled, op, fmt.Errorf("写入句柄已关闭: %w", os.ErrClosed))
}

// Compile-time check that fileWriter satisfies io.Writer and io.Closer.
var (
	_ io.Writer    = (*fileWriter)(nil)
	_ io.Closer    = (*fileWriter)(nil)
	_ remote.Writer = (*fileWriter)(nil)
)
