package app

import (
	"context"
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
