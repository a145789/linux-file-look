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
	if abs == "/" {
		return nil
	}
	// Fast path: most targets already exist or only lack their final segment.
	// Use Lstat so a symlink at the upload target is never merged as a dir.
	if entry, statErr := c.Lstat(ctx, abs); statErr == nil {
		if entry.IsDir && !entry.IsSymlink {
			return nil
		}
		return remote.Wrap(remote.KindOther, op, fmt.Errorf("%s 已存在且不是目录", abs))
	} else {
		switch remote.KindOf(statErr) {
		case remote.KindNotExist:
			start := c.obs.begin()
			_, mkErr := callWithContext(ctx, c, op, func() (struct{}, error) {
				return struct{}{}, c.sftp.Mkdir(abs)
			}, nil)
			c.obs.record(op, start, 0, -1, mkErr)
			if mkErr == nil {
				return nil
			} else if isFatalDirErr(mkErr) {
				return mkErr
			}
		case remote.KindCanceled, remote.KindTimeout, remote.KindDisconnected, remote.KindPermission:
			return statErr
		}
	}
	prefixes := pathPrefixes(abs)
	for i, prefix := range prefixes {
		if err := c.ensureDir(ctx, prefix, i == len(prefixes)-1); err != nil {
			return err
		}
	}
	return nil
}

func isFatalDirErr(err error) bool {
	switch remote.KindOf(err) {
	case remote.KindCanceled, remote.KindTimeout, remote.KindDisconnected, remote.KindPermission:
		return true
	default:
		return false
	}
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

func (c *Client) ensureDir(ctx context.Context, dir string, final bool) error {
	const op = "mkdir"
	if err := ctx.Err(); err != nil {
		return ctxError(op, err, nil)
	}
	// Existing parent directories may legitimately be reached through server
	// symlinks, but the upload target itself must never merge with a symlink.
	var entry remote.Entry
	var statErr error
	if final {
		entry, statErr = c.Lstat(ctx, dir)
	} else {
		entry, statErr = c.Stat(ctx, dir)
	}
	if statErr == nil {
		if entry.IsDir && !(final && entry.IsSymlink) {
			return nil
		}
		return remote.Wrap(remote.KindOther, op, fmt.Errorf("%s 已存在且不是目录", dir))
	}
	if remote.KindOf(statErr) != remote.KindNotExist {
		return statErr
	}
	start := c.obs.begin()
	_, err := callWithContext(ctx, c, op, func() (struct{}, error) {
		return struct{}{}, c.sftp.Mkdir(dir)
	}, nil)
	c.obs.record(op, start, 0, -1, err)
	if err != nil {
		// A concurrent creation or a server that reports an existing entry
		// as a generic failure: accept only if the path is a directory now.
		var e remote.Entry
		if final {
			e, statErr = c.Lstat(ctx, dir)
		} else {
			e, statErr = c.Stat(ctx, dir)
		}
		if statErr == nil && e.IsDir && !(final && e.IsSymlink) {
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
	start := c.obs.begin()
	file, err := callWithContext(ctx, c, op, func() (*sftp.File, error) {
		return c.sftp.OpenFile(abs, os.O_WRONLY|os.O_CREATE|os.O_TRUNC)
	}, closeSFTPFile)
	if err != nil {
		c.obs.record(op, start, 0, -1, err)
		return nil, err
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		if file != nil {
			go closeSFTPFile(file)
		}
		cerr := ctxError(op, ctxErr, nil)
		c.obs.record(op, start, 0, -1, cerr)
		return nil, cerr
	}
	c.obs.record(op, start, 0, -1, nil)
	w := newFileWriter(ctx, file, c.obs)
	if ctxErr := ctx.Err(); ctxErr != nil {
		_ = w.Close()
		return nil, ctxError(op, ctxErr, nil)
	}
	return w, nil
}

// Remove removes a regular file or symlink entry at p (never a directory).
// Uploads use it to clean temporary/backup names and, after explicit
// confirmation, to clear a non-directory conflict blocking a directory.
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
	start := c.obs.begin()
	_, err = callWithContext(ctx, c, op, func() (struct{}, error) {
		return struct{}{}, c.sftp.Remove(abs)
	}, nil)
	c.obs.record(op, start, 0, -1, err)
	return err
}

// Lstat returns metadata for p without following a final symlink. Upload
// preflight uses it so dangling links and links to directories are surfaced
// as conflicts instead of being mistaken for absent paths or mergeable dirs.
func (c *Client) Lstat(ctx context.Context, p string) (remote.Entry, error) {
	ctx = normalizeContext(ctx)
	const op = "lstat"
	if err := c.precheck(ctx, op); err != nil {
		return remote.Entry{}, err
	}
	abs, err := c.resolveInput(ctx, p)
	if err != nil {
		return remote.Entry{}, err
	}
	start := c.obs.begin()
	fi, err := callWithContext(ctx, c, op, func() (os.FileInfo, error) {
		return c.sftp.Lstat(abs)
	}, nil)
	if err != nil {
		c.obs.record(op, start, 0, -1, err)
		return remote.Entry{}, err
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		cerr := ctxError(op, ctxErr, nil)
		c.obs.record(op, start, 0, -1, cerr)
		return remote.Entry{}, cerr
	}
	c.obs.record(op, start, 0, -1, nil)
	return entryFromInfo(abs, path.Base(abs), fi), nil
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
	start := c.obs.begin()
	_, err = callWithContext(ctx, c, op, func() (struct{}, error) {
		if rerr := c.sftp.PosixRename(oldAbs, newAbs); rerr != nil {
			if isOpUnsupported(rerr) {
				return struct{}{}, c.sftp.Rename(oldAbs, newAbs)
			}
			return struct{}{}, rerr
		}
		return struct{}{}, nil
	}, nil)
	c.obs.record(op, start, 0, -1, err)
	return err
}

// RenameNoReplace uses the standard SFTP rename, which must refuse an
// existing destination. Uploads that were not explicitly confirmed for
// overwrite use this operation so a file appearing after preflight cannot be
// silently replaced.
func (c *Client) RenameNoReplace(ctx context.Context, oldPath, newPath string) error {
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
	start := c.obs.begin()
	_, err = callWithContext(ctx, c, op, func() (struct{}, error) {
		return struct{}{}, c.sftp.Rename(oldAbs, newAbs)
	}, nil)
	c.obs.record(op, start, 0, -1, err)
	return err
}

// Replace atomically replaces newPath with oldPath using posix-rename. It
// never deletes or moves the original target as a fallback. When the server
// does not advertise or rejects the extension, the returned error matches
// remote.ErrReplaceUnsupported and both paths remain untouched.
func (c *Client) Replace(ctx context.Context, oldPath, newPath string) error {
	ctx = normalizeContext(ctx)
	const op = "replace"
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
	if _, ok := c.sftp.HasExtension("posix-rename@openssh.com"); !ok {
		if err := ctx.Err(); err != nil {
			return ctxError(op, err, nil)
		}
		return remote.Wrap(remote.KindOther, op, remote.ErrReplaceUnsupported)
	}
	start := c.obs.begin()
	_, err = callWithContext(ctx, c, op, func() (struct{}, error) {
		rerr := c.sftp.PosixRename(oldAbs, newAbs)
		if isOpUnsupported(rerr) {
			return struct{}{}, remote.ErrReplaceUnsupported
		}
		return struct{}{}, rerr
	}, nil)
	c.obs.record(op, start, 0, -1, err)
	return err
}

func isOpUnsupported(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, sftp.ErrSSHFxOpUnsupported) {
		return true
	}
	var status *sftp.StatusError
	return errors.As(err, &status) && status.FxCode() == sftp.ErrSSHFxOpUnsupported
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
	obs      *opObserver
	stop     func() bool
	stopOnce sync.Once

	mu           sync.Mutex
	closing      bool
	closeStarted bool
	active       int
	closeErr     error
	closeSignal  chan struct{}
	closeDone    chan struct{}
}

func newFileWriter(ctx context.Context, file *sftp.File, obs *opObserver) *fileWriter {
	w := &fileWriter{
		ctx:         ctx,
		file:        file,
		obs:         obs,
		closeSignal: make(chan struct{}),
		closeDone:   make(chan struct{}),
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
	w.startFileClose()
}

// startFileClose starts the single underlying sftp.File.Close once the
// writer is closing and no Write is active. The result is classified and
// published through closeDone for every caller of Close.
func (w *fileWriter) startFileClose() {
	w.mu.Lock()
	if !w.closing || w.closeStarted || w.active > 0 {
		w.mu.Unlock()
		return
	}
	w.closeStarted = true
	file := w.file
	w.mu.Unlock()
	go func() {
		start := w.obs.begin()
		err := file.Close()
		if err != nil {
			err = classifySessionError("close", err)
		}
		w.obs.record("close", start, 0, -1, err)
		w.mu.Lock()
		w.closeErr = err
		close(w.closeDone)
		w.mu.Unlock()
	}()
}

func (w *fileWriter) isClosing() bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.closing
}

// Close flushes and releases the writer's SFTP handle. It is idempotent and
// safe for concurrent use. When ctx is live it waits for the actual CLOSE
// result (including a classified transport failure), even if another caller
// or cancellation initiated the same close. Once ctx is canceled it returns
// promptly with a canceled classification while the single in-flight close
// finishes in the background; the shared Client is never closed here.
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
	done := w.closeDone
	w.mu.Unlock()
	w.startFileClose()
	select {
	case <-done:
		return w.closedError()
	default:
	}
	if err := w.ctx.Err(); err != nil {
		return ctxError("close", err, nil)
	}
	select {
	case <-done:
		return w.closedError()
	case <-w.ctx.Done():
		select {
		case <-done:
			return w.closedError()
		default:
			return ctxError("close", w.ctx.Err(), nil)
		}
	}
}

func (w *fileWriter) closedError() error {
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

	start := w.obs.begin()
	scratch := make([]byte, len(p))
	copy(scratch, p)
	done := make(chan writeResult)
	go func() {
		n, err := file.Write(scratch)
		w.mu.Lock()
		w.active--
		w.mu.Unlock()
		w.startFileClose()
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
			cerr := ctxError(op, ctxErr, res.err)
			w.obs.record(op, start, int64(n), -1, cerr)
			return n, cerr
		}
		if w.isClosing() {
			cerr := errWriterClosed(op)
			w.obs.record(op, start, int64(n), -1, cerr)
			return n, cerr
		}
		if res.err != nil {
			var classified *remote.Error
			if errors.As(res.err, &classified) {
				w.obs.record(op, start, int64(n), -1, res.err)
				return n, res.err
			}
			cerr := classifySessionError(op, res.err)
			w.obs.record(op, start, int64(n), -1, cerr)
			return n, cerr
		}
		w.obs.record(op, start, int64(n), -1, nil)
		return n, nil
	case <-w.ctx.Done():
		cerr := ctxError(op, w.ctx.Err(), nil)
		w.obs.record(op, start, 0, -1, cerr)
		return 0, cerr
	case <-signal:
		cerr := errWriterClosed(op)
		w.obs.record(op, start, 0, -1, cerr)
		return 0, cerr
	}
}

func errWriterClosed(op string) error {
	return remote.Wrap(remote.KindCanceled, op, fmt.Errorf("写入句柄已关闭: %w", os.ErrClosed))
}

// Compile-time check that fileWriter satisfies io.Writer and io.Closer.
var (
	_ io.Writer     = (*fileWriter)(nil)
	_ io.Closer     = (*fileWriter)(nil)
	_ remote.Writer = (*fileWriter)(nil)
)
