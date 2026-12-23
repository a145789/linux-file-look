package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"sync"

	"linux-file-look/internal/remote"
	"linux-file-look/internal/thumbhelper"
)

func (a *App) streamReadHelper() (thumbhelper.Session, uint64, bool) {
	if a == nil || a.closed || !a.thumbActive || a.thumbSession == nil || a.Phase.Peek() != PhaseConnected {
		return nil, 0, false
	}
	sess := a.thumbSession
	if !helperHasCapability(sess, thumbhelper.CapStreamRead) {
		return nil, 0, false
	}
	if _, ok := sess.(thumbhelper.StreamReader); !ok {
		return nil, 0, false
	}
	return sess, a.thumbEpoch, true
}

// copyHelperStream copies one helper stream into write, hashes the exact bytes
// handed to write, and compares that digest with the helper's EOF digest. It
// returns a FatalError on digest mismatch so the companion helper is retired,
// never the main SFTP session.
func copyHelperStream(ctx context.Context, sess thumbhelper.Session, req thumbhelper.StreamReadRequest, write func([]byte) error) (int64, [32]byte, error) {
	provider, ok := sess.(thumbhelper.StreamReader)
	if !ok {
		return 0, [32]byte{}, errors.New("helper session does not support stream read")
	}
	st, err := provider.OpenStream(ctx, req)
	if err != nil {
		return 0, [32]byte{}, err
	}
	defer st.Close()
	h := sha256.New()
	buf := make([]byte, 128<<10)
	var total int64
	for {
		n, rerr := st.Read(buf)
		if n > 0 {
			if werr := write(buf[:n]); werr != nil {
				return total, [32]byte{}, werr
			}
			_, _ = h.Write(buf[:n])
			total += int64(n)
		}
		if rerr == io.EOF {
			remoteDigest, ok := st.Sum()
			if !ok {
				return total, [32]byte{}, &thumbhelper.FatalError{Err: errors.New("helper stream ended without a digest")}
			}
			if !bytes.Equal(h.Sum(nil), remoteDigest[:]) {
				return total, [32]byte{}, &thumbhelper.FatalError{Err: errors.New("stream digest mismatch after local write")}
			}
			return total, remoteDigest, nil
		}
		if rerr != nil {
			return total, [32]byte{}, rerr
		}
		if n == 0 {
			return total, [32]byte{}, io.ErrNoProgress
		}
	}
}

// helperStreamFS serves one video activation. Non-read methods delegate to the
// main read-only SFTP filesystem; Open returns a reader that tries StreamRead
// per ReadAt and falls back to an independent SFTP handle on helper failure.
type helperStreamFS struct {
	base    remote.FS
	sess    thumbhelper.Session
	epoch   uint64
	entry   remote.Entry
	onFatal func(epoch uint64, err error)
	fatal   sync.Once
	warmups *videoWarmupStore
	key     videoWarmupKey
}

func (h *helperStreamFS) reportFatal(err error) {
	if err == nil || !thumbhelper.IsFatal(err) {
		return
	}
	h.fatal.Do(func() {
		if h.onFatal != nil {
			h.onFatal(h.epoch, err)
		}
	})
}

func (h *helperStreamFS) RealPath(ctx context.Context, p string) (string, error) {
	return h.base.RealPath(ctx, p)
}
func (h *helperStreamFS) List(ctx context.Context, dir string) ([]remote.Entry, error) {
	return h.base.List(ctx, dir)
}
func (h *helperStreamFS) Stat(ctx context.Context, p string) (remote.Entry, error) {
	return h.base.Stat(ctx, p)
}
func (h *helperStreamFS) Open(ctx context.Context, p string) (remote.Reader, error) {
	if p != h.entry.Path {
		return h.base.Open(ctx, p)
	}
	return &helperRangeReader{owner: h, ctx: ctx}, nil
}

func (a *App) videoStreamFS(fs remote.FS, entry remote.Entry) remote.FS {
	sess, epoch, ok := a.streamReadHelper()
	if !ok {
		return fs
	}
	return &helperStreamFS{
		base: fs, sess: sess, epoch: epoch, entry: entry,
		warmups: a.videoWarmups, key: videoWarmupKeyFor(entry),
		onFatal: func(epoch uint64, err error) {
			a.dispatch(func() {
				if a.closed || epoch != a.thumbEpoch {
					return
				}
				a.handleThumbnailFatal(epoch, err)
			})
		},
	}
}

type helperRangeReader struct {
	owner *helperStreamFS
	ctx   context.Context

	mu       sync.Mutex
	fallback remote.Reader
	closed   bool
}

func (r *helperRangeReader) readFallback(p []byte, off int64) (int, error) {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return 0, io.ErrClosedPipe
	}
	fb := r.fallback
	r.mu.Unlock()
	if fb == nil {
		opened, err := r.owner.base.Open(r.ctx, r.owner.entry.Path)
		if err != nil {
			return 0, err
		}
		r.mu.Lock()
		if r.closed {
			r.mu.Unlock()
			_ = opened.Close()
			return 0, io.ErrClosedPipe
		}
		if r.fallback == nil {
			r.fallback = opened
			fb = opened
		} else {
			fb = r.fallback
			r.mu.Unlock()
			_ = opened.Close()
			return fb.ReadAt(p, off)
		}
		r.mu.Unlock()
	}
	return fb.ReadAt(p, off)
}

func (r *helperRangeReader) ReadAt(p []byte, off int64) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if off < 0 {
		return 0, errors.New("stream: negative ReadAt offset")
	}
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	if data, ok := r.owner.warmups.get(r.owner.key, uint64(off), len(p)); ok {
		copy(p, data)
		return len(p), nil
	}
	provider, ok := r.owner.sess.(thumbhelper.StreamReader)
	if !ok {
		return r.readFallback(p, off)
	}
	st, err := provider.OpenStream(r.ctx, thumbhelper.StreamReadRequest{
		Path:        r.owner.entry.Path,
		Size:        uint64(max64(r.owner.entry.Size, 0)),
		ModTimeSecs: r.owner.entry.ModTime.Unix(),
		Offset:      uint64(off),
		Length:      uint64(len(p)),
	})
	if err == nil {
		total := 0
		for total < len(p) {
			n, rerr := st.Read(p[total:])
			total += n
			if rerr == io.EOF {
				_ = st.Close()
				if total == len(p) {
					return total, nil
				}
				return total, io.EOF
			}
			if rerr != nil {
				err = rerr
				break
			}
			if n == 0 {
				err = io.ErrNoProgress
				break
			}
		}
		_ = st.Close()
		if err == nil && total == len(p) {
			return total, nil
		}
	}
	if r.ctx.Err() != nil {
		return 0, r.ctx.Err()
	}
	if err != nil {
		r.owner.reportFatal(err)
	}
	return r.readFallback(p, off)
}

func (r *helperRangeReader) Close() error {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return nil
	}
	r.closed = true
	fb := r.fallback
	r.fallback = nil
	r.mu.Unlock()
	if fb != nil {
		return fb.Close()
	}
	return nil
}
