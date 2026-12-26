package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"linux-file-look/internal/remote"
	"linux-file-look/internal/thumbhelper"
)

const (
	// downloadReadChunk is the size of one remote ReadAt. pkg/sftp splits a
	// read larger than its 32 KiB packet into concurrent sub-requests (up to
	// 64), so 512 KiB keeps 16 packets in flight per read. Two chunks are
	// kept in flight at once (downloadReadSlots), which keeps the link busy
	// across the round-trip gap while the total buffer memory stays bounded
	// at 1 MiB (2 x 512 KiB).
	downloadReadChunk = 512 << 10
	downloadReadSlots = 2

	// downloadInitialChunk is the first read of a download. It is issued
	// alone (no speculative second read) so the first progress update and the
	// first bytes written to disk arrive promptly on a slow link, matching
	// the old 64 KiB first-read latency; subsequent reads use the full chunk
	// with two reads in flight.
	downloadInitialChunk = 64 << 10

	// downloadTailProbe bounds the small probe read issued after a known-size
	// file has been fully written. It detects a remote file that grew after
	// it was listed without asking for another full chunk (which would also
	// allocate a full-size sftpfs scratch buffer for a tiny file).
	downloadTailProbe = 32 << 10

	// Progress posts stay decoupled from the read chunk size: at most one
	// post per 100 ms or 1 MiB of written bytes, whichever comes first.
	downloadProgressInterval = 100 * time.Millisecond
	downloadProgressBytes    = 1 << 20
)

// downloadReadLen returns the ReadAt length for the next planned read at off.
// For a known size the final chunk is clamped to the remaining bytes and a
// bounded probe follows once all known bytes were requested; after growth is
// observed (off > total) full chunks are read until EOF. Unknown sizes always
// use a full chunk.
func downloadReadLen(off, total int64, unknown bool, chunk int) int {
	n := chunk
	if !unknown {
		switch rem := total - off; {
		case rem > 0:
			if int64(n) > rem {
				n = int(rem)
			}
		case rem == 0:
			if n > downloadTailProbe {
				n = downloadTailProbe
			}
		}
	}
	if n <= 0 {
		return 1
	}
	return n
}

// CanDownload reports whether this tab has at least one ordinary file
// selected, a connection is active and no download is already running. It is
// intended to be used inside bindings (it reads signals reactively).
func (t *BrowserTab) CanDownload() bool {
	a := t.app
	if a.Phase.Get() != PhaseConnected || a.Download.Get() != nil {
		return false
	}
	if t.Selected.Len() == 0 {
		return false
	}
	entries := t.Entries.Get()
	keys := t.Selected.PeekKeys()
	if len(keys) == 1 {
		entry, ok := findEntry(entries, keys[0])
		return ok && isOrdinaryFile(entry)
	}
	selected := make(map[string]struct{}, len(keys))
	for _, k := range keys {
		selected[k] = struct{}{}
	}
	for i := range entries {
		if _, ok := selected[entries[i].Path]; ok && isOrdinaryFile(entries[i]) {
			return true
		}
	}
	return false
}

// DownloadCandidates returns all selected ordinary files in listing order and
// counts selected non-ordinary items (directories, symlinks, special files).
// It is non-reactive and intended for handlers and dialogs.
func (t *BrowserTab) DownloadCandidates() (entries []remote.Entry, skipped int) {
	a := t.app
	if a.Phase.Peek() != PhaseConnected || a.Download.Peek() != nil {
		return nil, 0
	}
	keys := t.Selected.PeekKeys()
	if len(keys) == 0 {
		return nil, 0
	}
	selected := make(map[string]struct{}, len(keys))
	for _, k := range keys {
		selected[k] = struct{}{}
	}
	all := t.Entries.Peek()
	for i := range all {
		if _, ok := selected[all[i].Path]; !ok {
			continue
		}
		if isOrdinaryFile(all[i]) {
			entries = append(entries, all[i])
		} else {
			skipped++
		}
	}
	return entries, skipped
}

// DownloadCandidate returns the single selected ordinary file in this tab,
// if any. It is non-reactive and intended for handlers and dialogs.
func (t *BrowserTab) DownloadCandidate() (remote.Entry, bool) {
	a := t.app
	if a.Phase.Peek() != PhaseConnected || a.Download.Peek() != nil {
		return remote.Entry{}, false
	}
	if t.Selected.PeekLen() != 1 {
		return remote.Entry{}, false
	}
	key := t.Selected.PeekKeys()[0]
	entry, ok := findEntry(t.Entries.Peek(), key)
	if !ok || !isOrdinaryFile(entry) {
		return remote.Entry{}, false
	}
	return entry, true
}

// CanDownload reports whether the legacy primary tab can download its
// single selected ordinary file.
func (a *App) CanDownload() bool {
	if t := a.primaryTab(); t != nil {
		return t.CanDownload()
	}
	return false
}

// DownloadCandidate returns the primary tab's single selected ordinary file.
func (a *App) DownloadCandidate() (remote.Entry, bool) {
	if t := a.primaryTab(); t != nil {
		return t.DownloadCandidate()
	}
	return remote.Entry{}, false
}

func downloadFailureMessage(err error) string {
	if errors.Is(err, context.Canceled) || remote.IsCanceled(err) {
		return "下载已取消"
	}
	switch remote.KindOf(err) {
	case remote.KindNotExist:
		return "远程文件不存在或已被移除。"
	case remote.KindPermission:
		return "没有权限读取远程文件。"
	case remote.KindOther:
		// Local filesystem errors are not wrapped in remote.Error.
		if !errors.As(err, new(*remote.Error)) {
			return err.Error()
		}
	}
	return friendlyError(err)
}

// StartDownload downloads the single selected ordinary file to dest in the
// background. dest normally comes from the Save dialog. The remote file is
// opened read-only; bytes go to dest+".part" and are renamed only after the
// byte count matches the remote size.
func (a *App) StartDownload(dest string) error {
	if a.closed {
		return errors.New("应用正在退出")
	}
	if a.Phase.Peek() != PhaseConnected {
		a.setBanner(BannerError, "当前未连接，无法下载。", ActionNone)
		return errors.New("当前未连接")
	}
	if a.Download.Peek() != nil {
		a.setBanner(BannerError, "已有下载任务正在进行。", ActionNone)
		return errors.New("已有下载任务正在进行")
	}
	if dest == "" {
		a.setBanner(BannerError, "保存路径无效。", ActionNone)
		return errors.New("保存路径无效")
	}
	t := a.primaryTab()
	if t == nil {
		a.setBanner(BannerError, "当前未连接，无法下载。", ActionNone)
		return errors.New("当前未连接")
	}
	if t.Selected.PeekLen() != 1 {
		a.setBanner(BannerError, "请只选择一个普通文件再下载。", ActionNone)
		return errors.New("请只选择一个普通文件")
	}
	key := t.Selected.PeekKeys()[0]
	entry, ok := findEntry(t.Entries.Peek(), key)
	if !ok || !isOrdinaryFile(entry) {
		a.setBanner(BannerError, "只能下载单个普通文件。", ActionNone)
		return errors.New("只能下载单个普通文件")
	}
	return a.beginDownloadEntry(entry, dest)
}

// StartDownloadEntry downloads an explicitly given remote ordinary file to
// dest. It is used by independent viewer windows, whose file is not
// necessarily selected in a browser tab.
func (a *App) StartDownloadEntry(entry remote.Entry, dest string) error {
	return a.StartDownloadEntryForGen(a.gen, entry, dest)
}

// StartDownloadEntryForGen downloads entry only when gen still names the
// current connection generation and that connection is active. It lets a
// caller that awaited a native Save dialog discard its result after a
// disconnect or reconnection instead of silently reading the same path from a
// different host.
func (a *App) StartDownloadEntryForGen(gen uint64, entry remote.Entry, dest string) error {
	// A dialog result from an earlier connection generation is dropped
	// silently: no banner, no file, and no read from a replacement session.
	if gen != a.gen {
		a.logf("stale download request ignored gen=%d current=%d", gen, a.gen)
		return errors.New("连接已变更，请重新操作")
	}
	if a.closed {
		return errors.New("应用正在退出")
	}
	if a.Phase.Peek() != PhaseConnected {
		return errors.New("当前未连接")
	}
	if a.Download.Peek() != nil {
		a.setBanner(BannerError, "已有下载任务正在进行。", ActionNone)
		return errors.New("已有下载任务正在进行")
	}
	if dest == "" {
		a.setBanner(BannerError, "保存路径无效。", ActionNone)
		return errors.New("保存路径无效")
	}
	if !isOrdinaryFile(entry) {
		a.setBanner(BannerError, "只能下载单个普通文件。", ActionNone)
		return errors.New("只能下载单个普通文件")
	}
	return a.beginDownloadEntry(entry, dest)
}

// speedTracker computes a smoothed transfer rate (bytes/sec) from cumulative
// byte counts without allocating.
type speedTracker struct {
	startTime  time.Time
	startBytes int64
	lastTime   time.Time
	lastBytes  int64
	rate       float64
}

func (st *speedTracker) sample(now time.Time, totalBytes int64) float64 {
	if st.startTime.IsZero() {
		st.startTime = now
		st.startBytes = totalBytes
		st.lastTime = now
		st.lastBytes = totalBytes
		return 0
	}
	dt := now.Sub(st.lastTime).Seconds()
	if dt >= 0.2 {
		inst := float64(totalBytes-st.lastBytes) / dt
		if inst >= 0 {
			if st.rate <= 0 {
				st.rate = inst
			} else {
				st.rate = st.rate*0.6 + inst*0.4
			}
		}
		st.lastTime = now
		st.lastBytes = totalBytes
	} else if st.rate <= 0 {
		elapsed := now.Sub(st.startTime).Seconds()
		delta := totalBytes - st.startBytes
		if elapsed > 0.05 && delta > 0 {
			st.rate = float64(delta) / elapsed
		}
	}
	return st.rate
}

// uniqueLocalDestPath returns a collision-free path under destDir for name.
// Existing entries and matching ".part" files checked with os.Lstat are never
// silently overwritten; " (2)", " (3)", ... are appended before the extension.
func uniqueLocalDestPath(destDir, name string) string {
	return uniqueLocalDestPathExcluding(destDir, name, nil)
}

func uniqueLocalDestPathExcluding(destDir, name string, reserved map[string]struct{}) string {
	base := stagedLocalName(name)
	candName := base
	stem, ext := base, ""
	if dot := strings.LastIndexByte(base, '.'); dot > 0 {
		stem, ext = base[:dot], base[dot:]
	}
	for n := 2; ; n++ {
		lower := strings.ToLower(candName)
		cand := filepath.Join(destDir, candName)
		_, taken := reserved[lower]
		if !taken && !localPathExists(cand) && !localPathExists(cand+".part") {
			if reserved != nil {
				reserved[lower] = struct{}{}
			}
			return cand
		}
		candName = fmt.Sprintf("%s (%d)%s", stem, n, ext)
	}
}

func localPathExists(p string) bool {
	_, err := os.Lstat(p)
	return err == nil
}

// StartDownloadEntries downloads entries sequentially into destDir for the
// current connection generation.
func (a *App) StartDownloadEntries(entries []remote.Entry, destDir string) error {
	return a.StartDownloadEntriesForGen(a.gen, entries, destDir)
}

// StartDownloadEntriesForGen downloads entries sequentially into destDir only
// when gen still names the active connection generation. Existing local files
// (or ".part" files) and case-insensitive collisions within the batch receive
// " (2)", " (3)", ... suffixes before the extension.
func (a *App) StartDownloadEntriesForGen(gen uint64, entries []remote.Entry, destDir string) error {
	if gen != a.gen {
		a.logf("stale download request ignored gen=%d current=%d", gen, a.gen)
		return errors.New("连接已变更，请重新操作")
	}
	if a.closed {
		return errors.New("应用正在退出")
	}
	if a.Phase.Peek() != PhaseConnected {
		return errors.New("当前未连接")
	}
	if a.Download.Peek() != nil {
		a.setBanner(BannerError, "已有下载任务正在进行。", ActionNone)
		return errors.New("已有下载任务正在进行")
	}
	if destDir == "" {
		a.setBanner(BannerError, "保存路径无效。", ActionNone)
		return errors.New("保存路径无效")
	}
	if len(entries) == 0 {
		a.setBanner(BannerError, "请选择至少一个普通文件再下载。", ActionNone)
		return errors.New("请选择至少一个普通文件")
	}
	cloned := slices.Clone(entries)
	for _, entry := range cloned {
		if !isOrdinaryFile(entry) {
			a.setBanner(BannerError, "只能下载普通文件。", ActionNone)
			return errors.New("只能下载普通文件")
		}
	}
	if info, err := os.Stat(destDir); err != nil {
		a.setBanner(BannerError, "无法创建本地文件："+err.Error(), ActionNone)
		return err
	} else if !info.IsDir() {
		err := errors.New("保存目标不是文件夹")
		a.setBanner(BannerError, "无法创建本地文件："+err.Error(), ActionNone)
		return err
	}
	names := uniqueStagedLocalNames(cloned)
	reserved := make(map[string]struct{}, len(names))
	dests := make([]string, len(names))
	for i, name := range names {
		dests[i] = uniqueLocalDestPathExcluding(destDir, name, reserved)
	}
	return a.beginDownloadBatch(cloned, dests, destDir, false)
}

func (a *App) beginDownloadEntry(entry remote.Entry, dest string) error {
	return a.beginDownloadBatch([]remote.Entry{entry}, []string{dest}, "", true)
}

func (a *App) beginDownloadBatch(entries []remote.Entry, dests []string, batchDir string, single bool) error {
	fs := a.sessionFS
	if fs == nil {
		a.handleTransportError(a.gen, remote.Wrap(remote.KindDisconnected, "download", errors.New("no session")))
		return errors.New("连接已断开")
	}
	streamSess, streamEpoch, haveStream := a.streamReadHelper()

	firstPartPath := dests[0] + ".part"
	firstLocalFile, err := os.OpenFile(firstPartPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		a.setBanner(BannerError, "无法创建本地文件："+err.Error(), ActionNone)
		return err
	}

	var batchTotal int64
	batchUnknown := false
	for _, entry := range entries {
		if entry.Size < 0 {
			batchUnknown = true
			break
		}
		batchTotal += entry.Size
	}
	initialTotal := batchTotal
	if batchUnknown {
		if single {
			initialTotal = -1
		} else {
			initialTotal = 0
		}
	}

	gen := a.gen
	a.downloadID++
	id := a.downloadID
	ctx, cancel := context.WithCancel(a.connCtx)
	a.downloadCancel = cancel

	initialState := &DownloadState{
		Name:         entries[0].Name,
		Dest:         dests[0],
		Written:      0,
		Total:        initialTotal,
		UnknownTotal: batchUnknown,
	}
	if !single {
		initialState.BatchDir = batchDir
		initialState.Index = 1
		initialState.Count = len(entries)
	}
	a.Download.Set(initialState)
	if single {
		a.logf("download start path=%q size=%d", entries[0].Path, entries[0].Size)
	} else {
		a.logf("batch download start count=%d dir=%q total=%d unknown=%v", len(entries), batchDir, batchTotal, batchUnknown)
	}

	a.background.Add(1)
	go func() {
		defer a.background.Done()
		defer cancel()

		var tracker speedTracker
		var lastPostTime time.Time
		lastPosted := int64(0)
		baseWritten := int64(0)
		completed := 0
		var finalErr error
		var failedEntry remote.Entry

		postProgress := func(fileWritten int64) {
			totalWritten := baseWritten + fileWritten
			now := time.Now()
			if !lastPostTime.IsZero() && now.Sub(lastPostTime) < downloadProgressInterval && totalWritten-lastPosted < downloadProgressBytes {
				return
			}
			lastPostTime = now
			lastPosted = totalWritten
			rate := tracker.sample(now, totalWritten)
			a.dispatch(func() {
				if a.closed || gen != a.gen || id != a.downloadID {
					return
				}
				cur := a.Download.Peek()
				if cur == nil || cur.Canceling {
					return
				}
				next := *cur
				next.Written = totalWritten
				next.BytesPerSec = rate
				if batchUnknown {
					next.Total = 0
					next.UnknownTotal = true
				}
				a.Download.Set(&next)
			})
		}

		downloadOne := func(entry remote.Entry, dest string, preopened *os.File) (int64, error) {
			partPath := dest + ".part"
			localFile := preopened
			localClosed := false
			var remoteReader remote.Reader
			var readWG sync.WaitGroup
			var written int64
			var transferErr error
			defer func() {
				if remoteReader != nil {
					_ = remoteReader.Close()
					// Closing the reader unblocks in-flight ReadAt calls. Wait for
					// every child before releasing the app's background count so a
					// later Shutdown cannot return while reads still touch the app or
					// session.
					readWG.Wait()
				}
				if localFile != nil && !localClosed {
					_ = localFile.Close()
				}
				if transferErr != nil {
					_ = os.Remove(partPath)
				}
			}()

			if err := ctx.Err(); err != nil {
				transferErr = err
				return 0, transferErr
			}
			if localFile == nil {
				lf, err := os.OpenFile(partPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
				if err != nil {
					transferErr = err
					return 0, transferErr
				}
				localFile = lf
			}

			fileTotal := entry.Size
			fileUnknown := fileTotal < 0
			useStream := haveStream && !fileUnknown
			if useStream {
				req := thumbhelper.StreamReadRequest{
					Path: entry.Path, Size: uint64(max(entry.Size, 0)), ModTimeSecs: entry.ModTime.Unix(),
					Offset: 0, Length: uint64(max(entry.Size, 0)), AdaptiveCompression: true, ReadToEOF: fileUnknown,
				}
				_, _, streamErr := copyHelperStream(ctx, streamSess, req, func(chunk []byte) error {
					wn, writeErr := localFile.Write(chunk)
					if wn > 0 {
						written += int64(wn)
					}
					if writeErr != nil {
						return writeErr
					}
					if wn != len(chunk) {
						return io.ErrShortWrite
					}
					postProgress(written)
					return nil
				})
				if streamErr != nil && thumbhelper.IsFatal(streamErr) {
					fatalErr := streamErr
					fatalEpoch := streamEpoch
					a.dispatch(func() {
						if a.closed || gen != a.gen {
							return
						}
						a.handleThumbnailFatal(fatalEpoch, fatalErr)
					})
				}
				transferErr = streamErr
			} else {
				rr, err := fs.Open(ctx, entry.Path)
				if err != nil {
					transferErr = err
					return 0, transferErr
				}
				remoteReader = rr
				written, transferErr = a.downloadPipelined(ctx, rr, localFile, fileTotal, fileUnknown, &readWG, postProgress)
			}

			if transferErr == nil && !fileUnknown && written != fileTotal {
				transferErr = fmt.Errorf("远程文件大小已变化（期望 %d 字节，实际读取 %d 字节）", fileTotal, written)
			}
			if transferErr == nil {
				transferErr = ctx.Err()
			}
			if transferErr == nil {
				transferErr = localFile.Sync()
			}
			if transferErr == nil {
				err := localFile.Close()
				localClosed = true
				transferErr = err
			}
			if transferErr == nil {
				transferErr = ctx.Err()
			}
			if transferErr == nil {
				transferErr = os.Rename(partPath, dest)
			}
			return written, transferErr
		}

		for i, entry := range entries {
			dest := dests[i]
			var preopened *os.File
			if i == 0 {
				preopened = firstLocalFile
			} else {
				idx := i + 1
				name := entry.Name
				curWritten := baseWritten
				rate := tracker.sample(time.Now(), curWritten)
				a.dispatch(func() {
					if a.closed || gen != a.gen || id != a.downloadID {
						return
					}
					cur := a.Download.Peek()
					if cur == nil || cur.Canceling {
						return
					}
					next := *cur
					next.Name = name
					next.Dest = dest
					next.Index = idx
					next.Written = curWritten
					next.BytesPerSec = rate
					if batchUnknown {
						next.Total = 0
						next.UnknownTotal = true
					}
					a.Download.Set(&next)
				})
			}
			w, err := downloadOne(entry, dest, preopened)
			baseWritten += w
			if err != nil {
				finalErr = err
				failedEntry = entry
				break
			}
			completed++
		}

		a.dispatch(func() {
			if a.closed || gen != a.gen || id != a.downloadID {
				return
			}
			a.downloadCancel = nil
			a.Download.Set(nil)
			if finalErr != nil {
				if errors.Is(finalErr, context.Canceled) || remote.IsCanceled(finalErr) {
					desc := ""
					if !single && completed > 0 {
						desc = fmt.Sprintf("已完成 %d/%d 个文件", completed, len(entries))
					}
					a.Notify(NoticeInfo, "下载已取消", desc)
					a.logf("download canceled path=%q completed=%d/%d bytes=%d", failedEntry.Path, completed, len(entries), baseWritten)
				} else if remote.IsDisconnect(finalErr) || errors.Is(finalErr, context.DeadlineExceeded) {
					a.logf("download lost path=%q err=%v", failedEntry.Path, finalErr)
					a.handleTransportError(gen, finalErr)
				} else if single {
					a.setBanner(BannerError, "下载失败："+downloadFailureMessage(finalErr), ActionNone)
					a.logf("download failed path=%q err=%v", failedEntry.Path, finalErr)
				} else {
					var msg string
					if completed > 0 {
						msg = fmt.Sprintf("下载失败（%s，已完成 %d/%d）：%s", failedEntry.Name, completed, len(entries), downloadFailureMessage(finalErr))
					} else {
						msg = fmt.Sprintf("下载失败（%s）：%s", failedEntry.Name, downloadFailureMessage(finalErr))
					}
					a.setBanner(BannerError, msg, ActionNone)
					a.logf("batch download failed path=%q completed=%d/%d err=%v", failedEntry.Path, completed, len(entries), finalErr)
				}
				return
			}
			if single {
				a.notifyWindowAction("", NoticeSuccess, "下载完成", "已保存到 "+dests[0], "在文件夹中显示", dests[0])
				a.logf("download complete path=%q bytes=%d", entries[0].Path, baseWritten)
			} else {
				a.notifyWindowAction("", NoticeSuccess, fmt.Sprintf("已下载 %d 个文件", len(entries)), "已保存到 "+batchDir, "在文件夹中显示", batchDir)
				a.logf("batch download complete count=%d dir=%q bytes=%d", len(entries), batchDir, baseWritten)
			}
		})
	}()
	return nil
}

func (a *App) downloadPipelined(
	ctx context.Context,
	rr remote.Reader,
	localFile *os.File,
	total int64,
	unknown bool,
	readWG *sync.WaitGroup,
	onProgress func(fileWritten int64),
) (int64, error) {
	slotCap := downloadReadChunk
	if !unknown {
		needed := total
		if needed < downloadTailProbe {
			needed = downloadTailProbe
		}
		if int64(slotCap) > needed {
			slotCap = int(needed)
		}
	}
	if slotCap <= 0 {
		slotCap = 1
	}
	slots := make(chan []byte, downloadReadSlots)
	for i := 0; i < downloadReadSlots; i++ {
		slots <- make([]byte, slotCap)
	}

	type readResult struct {
		seq       int
		off       int64
		requested int
		buf       []byte
		n         int
		err       error
	}
	results := make(chan readResult, downloadReadSlots)
	completed := make(map[int]readResult)
	stale := make(map[int]bool)
	nextSeq := 0
	headSeq := 0
	inflight := 0
	nextIssueOff := int64(0)
	probePending := false
	probeSeq := -1
	pipelined := true
	maxInflight := downloadReadSlots

	issue := func() bool {
		if probePending {
			return false
		}
		var buf []byte
		select {
		case buf = <-slots:
		default:
			return false
		}
		off := nextIssueOff
		readLen := downloadReadLen(off, total, unknown, slotCap)
		if off == 0 && readLen > downloadInitialChunk {
			readLen = downloadInitialChunk
		}
		seq := nextSeq
		nextSeq++
		nextIssueOff = off + int64(readLen)
		if !unknown && off == total {
			// Wait for the tail probe before speculating past the listed
			// size: a file that did not grow answers EOF here and there is
			// no point issuing another large read beyond EOF.
			probePending = true
			probeSeq = seq
		}
		inflight++
		readWG.Add(1)
		go func() {
			defer readWG.Done()
			n, rerr := rr.ReadAt(buf[:readLen], off)
			results <- readResult{seq: seq, off: off, requested: readLen, buf: buf, n: n, err: rerr}
		}()
		return true
	}

	var written int64
	eof := false
	firstDone := false
	for !eof {
		if err := ctx.Err(); err != nil {
			return written, err
		}
		if pipelined {
			limit := maxInflight
			if !firstDone {
				// Let the small initial read finish before speculating so
				// the first progress update is not delayed by a competing
				// large read on a slow link.
				limit = 1
			}
			for inflight < limit && issue() {
			}
		} else if inflight == 0 {
			if !issue() {
				return written, io.ErrNoProgress
			}
		}

		var res readResult
		if r, ok := completed[headSeq]; ok {
			delete(completed, headSeq)
			res = r
		} else {
			select {
			case <-ctx.Done():
				return written, ctx.Err()
			case r := <-results:
				if r.seq != headSeq {
					// Reads may finish out of order; results are always
					// written in issue order so offsets and progress stay
					// monotonic.
					completed[r.seq] = r
					continue
				}
				res = r
			}
		}
		headSeq++
		inflight--
		firstDone = true
		if res.seq == probeSeq {
			probePending = false
		}
		if stale[res.seq] {
			delete(stale, res.seq)
			slots <- res.buf
			continue
		}
		if res.n < 0 {
			res.n = 0
		}
		if res.n > res.requested {
			res.n = res.requested
		}
		if res.n > 0 {
			wn, writeErr := localFile.Write(res.buf[:res.n])
			if wn > 0 {
				written += int64(wn)
			}
			if writeErr != nil {
				return written, writeErr
			}
			if wn != res.n {
				return written, io.ErrShortWrite
			}
			if onProgress != nil {
				onProgress(written)
			}
		}
		slots <- res.buf
		if res.err != nil {
			// Only a bare io.EOF is the normal end of the file. A
			// classified remote error may wrap io.EOF (for example a lost
			// connection); it must be reported as that error instead of
			// being mistaken for a clean EOF or a size change.
			if res.err == io.EOF {
				eof = true
				break
			}
			return written, res.err
		}
		if res.n == 0 {
			return written, io.ErrNoProgress
		}
		if res.n < res.requested {
			// Short read with no error: resynchronize at the bytes
			// actually returned and drop any speculative read issued at
			// the old planned offset. Subsequent reads are sequential.
			if pipelined {
				pipelined = false
				maxInflight = 1
				for s := headSeq; s < nextSeq; s++ {
					stale[s] = true
				}
			}
			nextIssueOff = res.off + int64(res.n)
		}
	}
	return written, nil
}

// CancelDownload requests cancellation of the active download. The background
// task closes handles and removes the .part file; the original destination is
// never touched until the final rename.
func (a *App) CancelDownload() {
	cur := a.Download.Peek()
	if cur == nil {
		return
	}
	if !cur.Canceling {
		next := *cur
		next.Canceling = true
		a.Download.Set(&next)
	}
	if a.downloadCancel != nil {
		a.downloadCancel()
	}
	a.logf("download cancel requested name=%q", cur.Name)
}
