package app

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"linux-file-look/internal/remote"
	"linux-file-look/internal/thumbhelper"
)

// Drag-out staging downloads selected remote files to a private local
// temporary directory so the system drag source can offer real local paths
// (CF_HDROP) to Windows Explorer or the desktop. Remote access stays
// read-only. Staged copies live until the app shuts down; the same remote
// path and identity (size + modification time) is copied only once.

const (
	// dragStageChunk bounds one local staging read and the temporary buffer.
	dragStageChunk = 512 << 10
	// dragStageSlots bounds how many remote files are staged at once.
	dragStageSlots = 2
)

// DragOutFile is one staged local copy of a remote ordinary file.
type DragOutFile struct {
	Entry     remote.Entry
	LocalPath string
}

type dragStageItem struct {
	key       string
	entry     remote.Entry
	localPath string
	done      chan struct{}
	canceled  atomic.Bool

	// finished and err are written under dragStager.mu before done closes.
	finished bool
	err      error

	streamSess  thumbhelper.Session
	streamEpoch uint64
}

type dragStager struct {
	mu             sync.Mutex
	root           string
	rootComparable string
	items          map[string]*dragStageItem
	sem            chan struct{}
	next           uint64
	closed         bool
}

func newDragStager() *dragStager {
	return &dragStager{
		items: make(map[string]*dragStageItem),
		sem:   make(chan struct{}, dragStageSlots),
	}
}

func dragStageKeyForGen(gen uint64, e remote.Entry) string {
	return fmt.Sprintf("%d\x00%s\x00%d\x00%d", gen, e.Path, e.Size, e.ModTime.UnixNano())
}

// EnsureDragOut returns local staged copies of entries for a native drag to
// other applications. When every entry is already staged it returns the files
// immediately. Otherwise it starts bounded background copies and returns
// pending=true, calling onReady on the UI thread once all copies finish
// (files nil and err non-nil on failure). Entries must be ordinary files.
func (a *App) EnsureDragOut(entries []remote.Entry, onReady func(files []DragOutFile, err error)) (files []DragOutFile, err error, pending bool) {
	if len(entries) == 0 {
		return nil, nil, false
	}
	// The background workers and completion callback outlive this call;
	// snapshot the caller's slice so later caller mutations cannot change the
	// staged entries or their order.
	entries = slices.Clone(entries)
	for _, e := range entries {
		if !isOrdinaryFile(e) {
			return nil, errors.New("只能拖出普通文件"), false
		}
	}
	if a.closed || a.Phase.Peek() != PhaseConnected || a.sessionFS == nil {
		return nil, errors.New("当前未连接"), false
	}
	fs := a.sessionFS
	streamSess, streamEpoch, _ := a.streamReadHelper()
	ctx := a.connCtx
	gen := a.gen
	s := a.dragStage
	if s == nil {
		return nil, errors.New("无法准备拖出文件"), false
	}

	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, errors.New("无法准备拖出文件"), false
	}
	if s.root == "" {
		root, rootErr := os.MkdirTemp("", "linux-file-look-drag-")
		if rootErr != nil {
			s.mu.Unlock()
			return nil, rootErr, false
		}
		s.root = root
		s.rootComparable = stagedComparablePath(root)
	}
	items := make([]*dragStageItem, len(entries))
	var start []*dragStageItem
	allDone := true
	for i, e := range entries {
		key := dragStageKeyForGen(gen, e)
		it := s.items[key]
		if it != nil && !it.finished && it.canceled.Load() {
			delete(s.items, key)
			it = nil
		}
		if it == nil {
			s.next++
			dir := filepath.Join(s.root, fmt.Sprintf("f%d", s.next))
			it = &dragStageItem{
				key:        key,
				entry:      e,
				localPath:  filepath.Join(dir, stagedLocalName(e.Name)),
				done:       make(chan struct{}),
				streamSess: streamSess, streamEpoch: streamEpoch,
			}
			s.items[key] = it
			start = append(start, it)
		}
		if !it.finished {
			allDone = false
		}
		items[i] = it
	}
	if allDone {
		out := make([]DragOutFile, len(items))
		for i, it := range items {
			if it.err != nil {
				err := it.err
				s.mu.Unlock()
				return nil, err, false
			}
			out[i] = DragOutFile{Entry: entries[i], LocalPath: it.localPath}
		}
		s.mu.Unlock()
		return out, nil, false
	}
	s.mu.Unlock()

	for _, it := range start {
		a.background.Add(1)
		go func(item *dragStageItem) {
			defer a.background.Done()
			copyErr := a.stageDragFile(ctx, fs, item)
			if copyErr != nil {
				_ = os.RemoveAll(filepath.Dir(item.localPath))
				if remote.IsDisconnect(copyErr) {
					a.dispatch(func() {
						if !a.closed && gen == a.gen {
							a.handleTransportError(gen, copyErr)
						}
					})
				}
			}
			s.mu.Lock()
			item.err = copyErr
			item.finished = true
			if copyErr != nil && s.items[item.key] == item {
				delete(s.items, item.key)
			}
			s.mu.Unlock()
			close(item.done)
		}(it)
	}

	a.background.Add(1)
	go func() {
		defer a.background.Done()
		for _, it := range items {
			select {
			case <-it.done:
			case <-ctx.Done():
				if onReady != nil {
					canceled := ctx.Err()
					a.dispatch(func() {
						if !a.closed && gen == a.gen && a.Phase.Peek() == PhaseConnected {
							onReady(nil, canceled)
						}
					})
				}
				return
			}
		}
		out := make([]DragOutFile, len(items))
		var firstErr error
		for i, it := range items {
			s.mu.Lock()
			finished, itemErr := it.finished, it.err
			s.mu.Unlock()
			switch {
			case finished && itemErr == nil:
				out[i] = DragOutFile{Entry: entries[i], LocalPath: it.localPath}
			case itemErr != nil:
				if firstErr == nil {
					firstErr = itemErr
				}
			default:
				if firstErr == nil {
					firstErr = context.Canceled
				}
			}
		}
		if onReady == nil {
			return
		}
		a.dispatch(func() {
			if a.closed || gen != a.gen || a.Phase.Peek() != PhaseConnected {
				return
			}
			if firstErr != nil {
				onReady(nil, firstErr)
				return
			}
			onReady(out, nil)
		})
	}()
	return nil, nil, true
}

// stageDragFile copies one remote file into its staging path. Bytes go to a
// private .part file that is renamed into place only after a complete read;
// any failure or cancellation removes the partial file.
func (a *App) stageDragFile(ctx context.Context, fs remote.FS, item *dragStageItem) error {
	return a.stageDragFileWithProgress(ctx, fs, item, nil)
}

func (a *App) stageDragFileWithProgress(ctx context.Context, fs remote.FS, item *dragStageItem, onBytes func(delta int64)) error {
	s := a.dragStage
	if s == nil {
		return errors.New("无法准备拖出文件")
	}
	select {
	case s.sem <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-s.sem }()
	if err := ctx.Err(); err != nil {
		return err
	}
	dir := filepath.Dir(item.localPath)
	// Serialize directory creation with cleanupDragStaging's closed flag so a
	// staged copy can never recreate the staging root after Shutdown removed it.
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return errors.New("应用正在退出")
	}
	mkdirErr := os.MkdirAll(dir, 0o700)
	s.mu.Unlock()
	if mkdirErr != nil {
		return mkdirErr
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	part := item.localPath + ".part"
	local, err := os.OpenFile(part, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	closed := false
	removePart := func() {
		if !closed {
			_ = local.Close()
			closed = true
		}
		_ = os.Remove(part)
	}
	var written int64
	writeChunk := func(chunk []byte) error {
		wn, werr := local.Write(chunk)
		if wn > 0 {
			written += int64(wn)
			if onBytes != nil {
				onBytes(int64(wn))
			}
		}
		if werr != nil {
			return werr
		}
		if wn != len(chunk) {
			return io.ErrShortWrite
		}
		return nil
	}
	if item.streamSess != nil && item.entry.Size >= 0 {
		req := thumbhelper.StreamReadRequest{
			Path: item.entry.Path, Size: uint64(max(item.entry.Size, 0)),
			ModTimeSecs: item.entry.ModTime.Unix(), ReadToEOF: true, AdaptiveCompression: true,
		}
		if _, _, streamErr := copyHelperStream(ctx, item.streamSess, req, writeChunk); streamErr != nil {
			removePart()
			if thumbhelper.IsFatal(streamErr) {
				fatalErr := streamErr
				epoch := item.streamEpoch
				a.dispatch(func() { a.handleThumbnailFatal(epoch, fatalErr) })
			}
			return streamErr
		}
	} else {
		rr, err := fs.Open(ctx, item.entry.Path)
		if err != nil {
			removePart()
			return err
		}
		defer func() { _ = rr.Close() }()

		bufSize := dragStageChunk
		if item.entry.Size >= 0 {
			// +1 lets the loop still observe a file that grew past its listed size
			// while avoiding a 512 KiB buffer (and matching sftpfs scratch) for tiny files.
			if want := item.entry.Size + 1; want < int64(bufSize) {
				if want < 4<<10 {
					bufSize = 4 << 10
				} else {
					bufSize = int(want)
				}
			}
		}
		buf := make([]byte, bufSize)
		for {
			if err := ctx.Err(); err != nil {
				removePart()
				return err
			}
			n, rerr := rr.ReadAt(buf, written)
			if n < 0 {
				n = 0
			}
			if n > len(buf) {
				n = len(buf)
			}
			if n > 0 {
				if werr := writeChunk(buf[:n]); werr != nil {
					removePart()
					return werr
				}
			}
			if rerr != nil {
				if rerr == io.EOF {
					break
				}
				removePart()
				return rerr
			}
			if n == 0 {
				removePart()
				return io.ErrNoProgress
			}
		}
	}
	if item.entry.Size >= 0 && written != item.entry.Size {
		removePart()
		return fmt.Errorf("远程文件大小已变化（期望 %d 字节，实际读取 %d 字节）", item.entry.Size, written)
	}
	if err := ctx.Err(); err != nil {
		removePart()
		return err
	}
	if err := local.Sync(); err != nil {
		removePart()
		return err
	}
	if err := local.Close(); err != nil {
		closed = true
		_ = os.Remove(part)
		return err
	}
	closed = true
	if err := ctx.Err(); err != nil {
		_ = os.Remove(part)
		return err
	}
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		_ = os.Remove(part)
		return errors.New("应用正在退出")
	}
	renameErr := os.Rename(part, item.localPath)
	s.mu.Unlock()
	if renameErr != nil {
		_ = os.Remove(part)
		return renameErr
	}
	a.logf("drag stage ready path=%q bytes=%d", item.entry.Path, written)
	return nil
}

// IsStagedDragPath reports whether p is inside the app's drag-out staging
// directory. Drops of the app's own staged copies back onto its windows are
// ignored so a remote file is never re-uploaded from the temporary copy.
func (a *App) IsStagedDragPath(p string) bool {
	if a == nil || a.dragStage == nil || p == "" {
		return false
	}
	s := a.dragStage
	s.mu.Lock()
	root := s.root
	rootComparable := s.rootComparable
	s.mu.Unlock()
	if root == "" {
		return false
	}
	if rootComparable == "" {
		rootComparable = stagedComparablePath(root)
	}
	p = stagedComparablePath(p)
	if rootComparable == "" || p == "" {
		return false
	}
	rel, err := filepath.Rel(rootComparable, p)
	if err != nil || filepath.IsAbs(rel) {
		return false
	}
	if rel == "." {
		return true
	}
	return rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// stagedComparablePath converts a local path to an absolute, symlink-resolved
// form for containment checks. On Windows it also folds case; resolving the
// longest existing ancestor expands 8.3 short components even when p itself is
// not created yet.
func stagedComparablePath(p string) string {
	if strings.IndexByte(p, 0) >= 0 {
		return ""
	}
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	p = filepath.Clean(p)
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		p = resolved
	} else {
		p = resolveExistingPathPrefix(p)
	}
	if runtime.GOOS == "windows" {
		p = strings.ToLower(p)
	}
	return filepath.Clean(p)
}

func resolveExistingPathPrefix(p string) string {
	dir := p
	var tail []string
	for {
		if resolved, err := filepath.EvalSymlinks(dir); err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, tail[i])
			}
			return resolved
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return p
		}
		tail = append(tail, filepath.Base(dir))
		dir = parent
	}
}

// clearDragStageItems drops the in-memory cache index without touching copies
// already delivered to Explorer. Those local files stay until Shutdown.
func (a *App) clearDragStageItems() {
	if a == nil || a.dragStage == nil {
		return
	}
	s := a.dragStage
	s.mu.Lock()
	s.items = make(map[string]*dragStageItem)
	s.mu.Unlock()
}

// cleanupDragStaging removes the session staging directory. Called on
// shutdown after background work has stopped.
func (a *App) cleanupDragStaging() {
	s := a.dragStage
	if s == nil {
		return
	}
	s.mu.Lock()
	s.closed = true
	root := s.root
	s.root = ""
	s.rootComparable = ""
	s.items = make(map[string]*dragStageItem)
	s.mu.Unlock()
	if root != "" {
		_ = os.RemoveAll(root)
	}
}

var reservedWindowsNames = map[string]bool{
	"CON": true, "PRN": true, "AUX": true, "NUL": true,
	"COM1": true, "COM2": true, "COM3": true, "COM4": true, "COM5": true,
	"COM6": true, "COM7": true, "COM8": true, "COM9": true,
	"LPT1": true, "LPT2": true, "LPT3": true, "LPT4": true, "LPT5": true,
	"LPT6": true, "LPT7": true, "LPT8": true, "LPT9": true,
}

// stagedLocalName turns a remote base name into a valid Windows file name
// for the local staged copy. Explorer copies the staged file under this
// name, so characters Windows forbids are replaced with '_'.
func stagedLocalName(name string) string {
	base := path.Base(name)
	var b strings.Builder
	for _, r := range base {
		if r < 0x20 || strings.ContainsRune(`<>:"/\|?*`, r) {
			b.WriteRune('_')
		} else {
			b.WriteRune(r)
		}
	}
	out := strings.TrimRight(b.String(), ". ")
	if out == "" || out == "." || out == ".." {
		out = "file"
	}
	stem := strings.ToUpper(out)
	if i := strings.IndexByte(stem, '.'); i >= 0 {
		stem = stem[:i]
	}
	stem = strings.TrimRight(stem, " ")
	if reservedWindowsNames[stem] {
		out = "_" + out
	}
	return out
}

// uniqueStagedLocalNames sanitizes each entry's base name for Windows and
// resolves case-insensitive collisions (for example README.txt and readme.txt
// in the same Linux directory) by appending " (2)", " (3)", ... before the
// extension.
func uniqueStagedLocalNames(entries []remote.Entry) []string {
	out := make([]string, len(entries))
	used := make(map[string]struct{}, len(entries))
	for i, e := range entries {
		base := stagedLocalName(e.Name)
		cand := base
		if _, exists := used[strings.ToLower(cand)]; exists {
			stem, ext := base, ""
			if dot := strings.LastIndexByte(base, '.'); dot > 0 {
				stem, ext = base[:dot], base[dot:]
			}
			for n := 2; ; n++ {
				cand = fmt.Sprintf("%s (%d)%s", stem, n, ext)
				if _, taken := used[strings.ToLower(cand)]; !taken {
					break
				}
			}
		}
		used[strings.ToLower(cand)] = struct{}{}
		out[i] = cand
	}
	return out
}

// CachedDragOut checks without blocking whether every entry already has a
// completed local staged copy for the current connection generation.
func (a *App) CachedDragOut(entries []remote.Entry) ([]DragOutFile, bool) {
	if a == nil || a.closed || len(entries) == 0 || a.Phase.Peek() != PhaseConnected || a.dragStage == nil {
		return nil, false
	}
	for _, e := range entries {
		if !isOrdinaryFile(e) {
			return nil, false
		}
	}
	gen := a.gen
	s := a.dragStage
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, false
	}
	out := make([]DragOutFile, len(entries))
	for i, e := range entries {
		it := s.items[dragStageKeyForGen(gen, e)]
		if it == nil || !it.finished || it.err != nil {
			s.mu.Unlock()
			return nil, false
		}
		out[i] = DragOutFile{Entry: e, LocalPath: it.localPath}
	}
	s.mu.Unlock()
	for _, f := range out {
		info, err := os.Stat(f.LocalPath)
		if err != nil || info.IsDir() {
			return nil, false
		}
	}
	return out, true
}

// DragStreamBatch captures an immutable snapshot of remote ordinary files to
// stream directly to a native virtual-file drag target (such as Windows
// Explorer or the Desktop) without writing local staging files. Its methods
// are safe to call from background/COM MTA threads.
type DragStreamBatch struct {
	app         *App
	gen         uint64
	connCtx     context.Context
	fs          remote.FS
	streamSess  thumbhelper.Session
	streamEpoch uint64
	entries     []remote.Entry
	names       []string
	reportOnce  sync.Once
}

// PrepareDragStream validates entries and creates a DragStreamBatch bound to
// the current session generation.
func (a *App) PrepareDragStream(entries []remote.Entry) (*DragStreamBatch, error) {
	if len(entries) == 0 {
		return nil, errors.New("没有可拖出的文件")
	}
	if a == nil || a.closed || a.Phase.Peek() != PhaseConnected || a.sessionFS == nil {
		return nil, errors.New("当前未连接")
	}
	cloned := slices.Clone(entries)
	for _, e := range cloned {
		if !isOrdinaryFile(e) {
			return nil, errors.New("只能拖出普通文件")
		}
	}
	streamSess, streamEpoch, _ := a.streamReadHelper()
	return &DragStreamBatch{
		app:         a,
		gen:         a.gen,
		connCtx:     a.connCtx,
		fs:          a.sessionFS,
		streamSess:  streamSess,
		streamEpoch: streamEpoch,
		entries:     cloned,
		names:       uniqueStagedLocalNames(cloned),
	}, nil
}

// Entries returns a copy of the ordinary file entries in this batch.
func (b *DragStreamBatch) Entries() []remote.Entry {
	if b == nil {
		return nil
	}
	return slices.Clone(b.entries)
}

// LocalNames returns a copy of the sanitized, collision-free Windows names.
func (b *DragStreamBatch) LocalNames() []string {
	if b == nil {
		return nil
	}
	return slices.Clone(b.names)
}

// ReportError surfaces the first non-cancellation drag streaming failure as a
// passive warning notice for the active session.
func (b *DragStreamBatch) ReportError(index int, err error) {
	if b == nil || err == nil || remote.IsCanceled(err) || errors.Is(err, context.Canceled) {
		return
	}
	if remote.IsDisconnect(err) {
		b.app.dispatch(func() {
			if !b.app.closed && b.gen == b.app.gen {
				b.app.handleTransportError(b.gen, err)
			}
		})
	}
	name := ""
	if index >= 0 && index < len(b.entries) {
		name = b.entries[index].Name
	}
	desc := remote.Friendly(err)
	if name != "" {
		desc = name + "：" + desc
	}
	b.reportOnce.Do(func() {
		b.app.dispatch(func() {
			if b.app.closed || b.gen != b.app.gen || b.app.Phase.Peek() != PhaseConnected {
				return
			}
			b.app.Notify(NoticeWarning, "拖出文件失败", desc)
		})
	})
}

// OpenFile opens entry index for sequential streaming read. Cancellation of
// either ctx or the session's connCtx aborts the underlying read.
func (b *DragStreamBatch) OpenFile(ctx context.Context, index int) (io.ReadCloser, error) {
	if b == nil || index < 0 || index >= len(b.entries) {
		return nil, errors.New("无效的文件索引")
	}
	entry := b.entries[index]
	baseCtx := b.connCtx
	if baseCtx == nil {
		baseCtx = context.Background()
	}
	streamCtx, cancel := context.WithCancel(baseCtx)
	stopLink := func() bool { return false }
	if ctx != nil && ctx.Done() != nil {
		stopLink = context.AfterFunc(ctx, cancel)
	}
	if err := streamCtx.Err(); err != nil {
		stopLink()
		cancel()
		return nil, err
	}
	if b.streamSess != nil && entry.Size >= 0 {
		if provider, ok := b.streamSess.(thumbhelper.StreamReader); ok {
			req := thumbhelper.StreamReadRequest{
				Path:                entry.Path,
				Size:                uint64(max(entry.Size, 0)),
				ModTimeSecs:         entry.ModTime.Unix(),
				ReadToEOF:           true,
				AdaptiveCompression: true,
			}
			st, err := provider.OpenStream(streamCtx, req)
			if err == nil {
				return &dragHelperStreamReader{
					batch:    b,
					entry:    entry,
					st:       st,
					hasher:   sha256.New(),
					cancel:   cancel,
					stopLink: stopLink,
				}, nil
			}
			if thumbhelper.IsFatal(err) {
				fatalErr := err
				epoch := b.streamEpoch
				b.app.dispatch(func() { b.app.handleThumbnailFatal(epoch, fatalErr) })
			}
			if streamCtx.Err() != nil {
				stopLink()
				cancel()
				return nil, streamCtx.Err()
			}
			// Non-fatal helper failure before any bytes were delivered: fall
			// back transparently to the main read-only SFTP session.
		}
	}
	rr, err := b.fs.Open(streamCtx, entry.Path)
	if err != nil {
		stopLink()
		cancel()
		if remote.IsDisconnect(err) {
			b.app.dispatch(func() {
				if !b.app.closed && b.gen == b.app.gen {
					b.app.handleTransportError(b.gen, err)
				}
			})
		}
		return nil, err
	}
	bufSize := dragStageChunk
	if entry.Size >= 0 {
		if want := entry.Size + 1; want < int64(bufSize) {
			if want < 4<<10 {
				bufSize = 4 << 10
			} else {
				bufSize = int(want)
			}
		}
	}
	return &dragRangeStreamReader{
		batch:    b,
		entry:    entry,
		rr:       rr,
		buf:      make([]byte, bufSize),
		cancel:   cancel,
		stopLink: stopLink,
	}, nil
}

type dragHelperStreamReader struct {
	batch    *DragStreamBatch
	entry    remote.Entry
	st       thumbhelper.StreamHandle
	hasher   hashWriter
	read     int64
	done     bool
	cancel   context.CancelFunc
	stopLink func() bool
}

type hashWriter interface {
	io.Writer
	Sum(b []byte) []byte
}

func (r *dragHelperStreamReader) Read(p []byte) (int, error) {
	if r.done {
		return 0, io.EOF
	}
	n, err := r.st.Read(p)
	if n > 0 {
		_, _ = r.hasher.Write(p[:n])
		r.read += int64(n)
	}
	if err == io.EOF {
		r.done = true
		remoteDigest, ok := r.st.Sum()
		if !ok {
			fatalErr := &thumbhelper.FatalError{Err: errors.New("helper stream ended without a digest")}
			epoch := r.batch.streamEpoch
			r.batch.app.dispatch(func() { r.batch.app.handleThumbnailFatal(epoch, fatalErr) })
			return n, fatalErr
		}
		if !bytes.Equal(r.hasher.Sum(nil), remoteDigest[:]) {
			fatalErr := &thumbhelper.FatalError{Err: errors.New("stream digest mismatch during drag read")}
			epoch := r.batch.streamEpoch
			r.batch.app.dispatch(func() { r.batch.app.handleThumbnailFatal(epoch, fatalErr) })
			return n, fatalErr
		}
		if r.entry.Size >= 0 && r.read != r.entry.Size {
			return n, fmt.Errorf("远程文件大小已变化（期望 %d 字节，实际读取 %d 字节）", r.entry.Size, r.read)
		}
		return n, io.EOF
	}
	if err != nil {
		if thumbhelper.IsFatal(err) {
			fatalErr := err
			epoch := r.batch.streamEpoch
			r.batch.app.dispatch(func() { r.batch.app.handleThumbnailFatal(epoch, fatalErr) })
		}
		return n, err
	}
	return n, nil
}

func (r *dragHelperStreamReader) Close() error {
	r.stopLink()
	r.cancel()
	if r.st != nil {
		err := r.st.Close()
		r.st = nil
		return err
	}
	return nil
}

type dragRangeStreamReader struct {
	batch    *DragStreamBatch
	entry    remote.Entry
	rr       remote.Reader
	buf      []byte
	pos      int
	end      int
	off      int64
	eof      bool
	cancel   context.CancelFunc
	stopLink func() bool
}

func (r *dragRangeStreamReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if r.pos < r.end {
		n := copy(p, r.buf[r.pos:r.end])
		r.pos += n
		return n, nil
	}
	if r.eof {
		return 0, io.EOF
	}
	n, err := r.rr.ReadAt(r.buf, r.off)
	if n < 0 {
		n = 0
	}
	if n > len(r.buf) {
		n = len(r.buf)
	}
	r.off += int64(n)
	r.pos = 0
	r.end = n
	if err != nil {
		if err == io.EOF {
			r.eof = true
			if r.entry.Size >= 0 && r.off != r.entry.Size {
				return 0, fmt.Errorf("远程文件大小已变化（期望 %d 字节，实际读取 %d 字节）", r.entry.Size, r.off)
			}
			if r.pos < r.end {
				cn := copy(p, r.buf[r.pos:r.end])
				r.pos += cn
				return cn, nil
			}
			return 0, io.EOF
		}
		if remote.IsDisconnect(err) {
			b := r.batch
			b.app.dispatch(func() {
				if !b.app.closed && b.gen == b.app.gen {
					b.app.handleTransportError(b.gen, err)
				}
			})
		}
		return 0, err
	}
	if n == 0 {
		return 0, io.ErrNoProgress
	}
	cn := copy(p, r.buf[r.pos:r.end])
	r.pos += cn
	return cn, nil
}

func (r *dragRangeStreamReader) Close() error {
	r.stopLink()
	r.cancel()
	if r.rr != nil {
		err := r.rr.Close()
		r.rr = nil
		return err
	}
	return nil
}

func copyBatchLabel(files []DragOutFile) string {
	if len(files) == 0 {
		return ""
	}
	if len(files) == 1 {
		return files[0].Entry.Name
	}
	return fmt.Sprintf("%d 个文件", len(files))
}

func copyBatchEntriesLabel(entries []remote.Entry) string {
	if len(entries) == 0 {
		return ""
	}
	if len(entries) == 1 {
		return entries[0].Name
	}
	return fmt.Sprintf("%d 个文件", len(entries))
}

// StartCopyFiles stages ordinary remote files into the session temp directory
// with cancelable progress reported via App.DragCopy. On success the caller
// (typically Ctrl+C / "复制文件") can place the staged local paths on the
// Windows clipboard (CF_HDROP) and offer a draggable status-bar chip so files
// work with third-party apps that do not accept virtual file streams.
func (a *App) StartCopyFiles(entries []remote.Entry, onReady func(files []DragOutFile, err error)) error {
	if len(entries) == 0 {
		return nil
	}
	entries = slices.Clone(entries)
	for _, e := range entries {
		if !isOrdinaryFile(e) {
			return errors.New("只能复制普通文件")
		}
	}
	if a.closed || a.Phase.Peek() != PhaseConnected || a.sessionFS == nil {
		return errors.New("当前未连接")
	}
	if a.dragStage == nil {
		return errors.New("无法准备文件")
	}
	if a.copyCancel != nil {
		a.copyCancel()
		a.copyCancel = nil
	}
	a.copySeq++
	seq := a.copySeq
	gen := a.gen
	fs := a.sessionFS
	streamSess, streamEpoch, _ := a.streamReadHelper()
	var total int64
	for _, e := range entries {
		if e.Size > 0 {
			total += e.Size
		}
	}
	if cached, ok := a.CachedDragOut(entries); ok {
		a.DragCopy.Set(&DragCopyState{
			Count:     len(cached),
			DoneCount: len(cached),
			Name:      copyBatchLabel(cached),
			Written:   total,
			Total:     total,
			Ready:     true,
			Files:     cached,
		})
		if onReady != nil {
			onReady(cached, nil)
		}
		return nil
	}

	s := a.dragStage
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return errors.New("无法准备文件")
	}
	if s.root == "" {
		root, rootErr := os.MkdirTemp("", "linux-file-look-drag-")
		if rootErr != nil {
			s.mu.Unlock()
			return rootErr
		}
		s.root = root
		s.rootComparable = stagedComparablePath(root)
	}
	items := make([]*dragStageItem, len(entries))
	var start []*dragStageItem
	var preWritten int64
	var preDone int
	for i, e := range entries {
		key := dragStageKeyForGen(gen, e)
		it := s.items[key]
		if it != nil && !it.finished && it.canceled.Load() {
			delete(s.items, key)
			it = nil
		}
		if it == nil {
			s.next++
			dir := filepath.Join(s.root, fmt.Sprintf("f%d", s.next))
			it = &dragStageItem{
				key:         key,
				entry:       e,
				localPath:   filepath.Join(dir, stagedLocalName(e.Name)),
				done:        make(chan struct{}),
				streamSess:  streamSess,
				streamEpoch: streamEpoch,
			}
			s.items[key] = it
			start = append(start, it)
		} else if it.finished && it.err == nil {
			preDone++
			if e.Size > 0 {
				preWritten += e.Size
			}
		}
		items[i] = it
	}
	s.mu.Unlock()

	copyCtx, cancel := context.WithCancel(a.connCtx)
	a.copyCancel = func() {
		s.mu.Lock()
		for _, it := range start {
			it.canceled.Store(true)
			if s.items[it.key] == it {
				delete(s.items, it.key)
			}
		}
		s.mu.Unlock()
		cancel()
	}
	label := copyBatchEntriesLabel(entries)
	a.DragCopy.Set(&DragCopyState{
		Count:     len(entries),
		DoneCount: preDone,
		Name:      label,
		Written:   preWritten,
		Total:     total,
	})

	var written atomic.Int64
	written.Store(preWritten)
	var doneCount atomic.Int32
	doneCount.Store(int32(preDone))
	var lastReport atomic.Int64
	lastReport.Store(time.Now().UnixNano())

	publishProgress := func(force bool) {
		now := time.Now().UnixNano()
		prev := lastReport.Load()
		if !force && now-prev < int64(50*time.Millisecond) {
			return
		}
		if !force && !lastReport.CompareAndSwap(prev, now) {
			return
		}
		w := written.Load()
		d := int(doneCount.Load())
		a.dispatch(func() {
			if a.closed || seq != a.copySeq || gen != a.gen || a.Phase.Peek() != PhaseConnected {
				return
			}
			cur := a.DragCopy.Peek()
			if cur == nil || cur.Ready {
				return
			}
			a.DragCopy.Set(&DragCopyState{
				Count:     len(entries),
				DoneCount: d,
				Name:      label,
				Written:   w,
				Total:     total,
				Canceling: cur.Canceling,
			})
		})
	}

	onBytes := func(delta int64) {
		written.Add(delta)
		publishProgress(false)
	}

	for _, it := range start {
		a.background.Add(1)
		go func(item *dragStageItem) {
			defer a.background.Done()
			copyErr := a.stageDragFileWithProgress(copyCtx, fs, item, onBytes)
			if copyErr != nil {
				_ = os.RemoveAll(filepath.Dir(item.localPath))
				if remote.IsDisconnect(copyErr) {
					a.dispatch(func() {
						if !a.closed && gen == a.gen {
							a.handleTransportError(gen, copyErr)
						}
					})
				}
			} else {
				doneCount.Add(1)
				publishProgress(true)
			}
			s.mu.Lock()
			item.err = copyErr
			item.finished = true
			if copyErr != nil && s.items[item.key] == item {
				delete(s.items, item.key)
			}
			s.mu.Unlock()
			close(item.done)
		}(it)
	}

	a.background.Add(1)
	go func() {
		defer a.background.Done()
		var firstErr error
		for _, it := range items {
			select {
			case <-it.done:
			case <-copyCtx.Done():
				firstErr = copyCtx.Err()
			}
			if firstErr != nil {
				break
			}
		}
		out := make([]DragOutFile, len(items))
		if firstErr == nil {
			for i, it := range items {
				s.mu.Lock()
				finished, itemErr := it.finished, it.err
				s.mu.Unlock()
				switch {
				case finished && itemErr == nil:
					out[i] = DragOutFile{Entry: entries[i], LocalPath: it.localPath}
				case itemErr != nil:
					if firstErr == nil {
						firstErr = itemErr
					}
				default:
					if firstErr == nil {
						firstErr = context.Canceled
					}
				}
			}
		}
		a.dispatch(func() {
			if a.closed || seq != a.copySeq || gen != a.gen || a.Phase.Peek() != PhaseConnected {
				return
			}
			a.copyCancel = nil
			if firstErr != nil {
				a.DragCopy.Set(nil)
				if onReady != nil {
					onReady(nil, firstErr)
				}
				return
			}
			a.DragCopy.Set(&DragCopyState{
				Count:     len(out),
				DoneCount: len(out),
				Name:      copyBatchLabel(out),
				Written:   total,
				Total:     total,
				Ready:     true,
				Files:     out,
			})
			if onReady != nil {
				onReady(out, nil)
			}
		})
	}()
	return nil
}

// CancelCopyFiles aborts the active Ctrl+C / "复制文件" staging job.
func (a *App) CancelCopyFiles() {
	if a == nil || a.closed {
		return
	}
	cur := a.DragCopy.Peek()
	if cur == nil || cur.Ready || cur.Canceling {
		return
	}
	next := *cur
	next.Canceling = true
	a.DragCopy.Set(&next)
	if a.copyCancel != nil {
		a.copyCancel()
	}
}

// ClearCopyFiles dismisses the ready copy-files chip from the status bar.
// Staged local copies remain cached until Shutdown so clipboard paste and
// subsequent drags continue to work.
func (a *App) ClearCopyFiles() {
	if a == nil || a.closed {
		return
	}
	if cur := a.DragCopy.Peek(); cur != nil && cur.Ready {
		a.DragCopy.Set(nil)
	}
}
