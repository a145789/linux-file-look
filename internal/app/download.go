package app

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"linux-file-look/internal/remote"
)

// CanDownload reports whether this tab has exactly one ordinary file
// selected, a connection is active and no download is already running. It is
// intended to be used inside bindings (it reads signals reactively).
func (t *BrowserTab) CanDownload() bool {
	a := t.app
	if a.Phase.Get() != PhaseConnected || a.Download.Get() != nil {
		return false
	}
	keys := t.Selected.Keys()
	if len(keys) != 1 {
		return false
	}
	entries := t.Entries.Get()
	entry, ok := findEntry(entries, keys[0])
	return ok && isOrdinaryFile(entry)
}

// DownloadCandidate returns the single selected ordinary file in this tab,
// if any. It is non-reactive and intended for handlers and dialogs.
func (t *BrowserTab) DownloadCandidate() (remote.Entry, bool) {
	a := t.app
	if a.Phase.Peek() != PhaseConnected || a.Download.Peek() != nil {
		return remote.Entry{}, false
	}
	keys := sortedKeys(t.Selected.PeekKeys())
	if len(keys) != 1 {
		return remote.Entry{}, false
	}
	entry, ok := findEntry(t.Entries.Peek(), keys[0])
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
	keys := sortedKeys(t.Selected.PeekKeys())
	if len(keys) != 1 {
		a.setBanner(BannerError, "请只选择一个普通文件再下载。", ActionNone)
		return errors.New("请只选择一个普通文件")
	}
	entry, ok := findEntry(t.Entries.Peek(), keys[0])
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
	if !isOrdinaryFile(entry) {
		a.setBanner(BannerError, "只能下载单个普通文件。", ActionNone)
		return errors.New("只能下载单个普通文件")
	}
	return a.beginDownloadEntry(entry, dest)
}

func (a *App) beginDownloadEntry(entry remote.Entry, dest string) error {
	fs := a.sessionFS
	if fs == nil {
		a.handleTransportError(a.gen, remote.Wrap(remote.KindDisconnected, "download", errors.New("no session")))
		return errors.New("连接已断开")
	}

	partPath := dest + ".part"
	localFile, err := os.OpenFile(partPath, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o644)
	if err != nil {
		a.setBanner(BannerError, "无法创建本地文件："+err.Error(), ActionNone)
		return err
	}

	gen := a.gen
	a.downloadID++
	id := a.downloadID
	ctx, cancel := context.WithCancel(a.connCtx)
	a.downloadCancel = cancel
	total := entry.Size
	unknown := total < 0
	a.Download.Set(&DownloadState{
		Name:         entry.Name,
		Dest:         dest,
		Written:      0,
		Total:        total,
		UnknownTotal: unknown,
	})
	a.logf("download start path=%q size=%d", entry.Path, entry.Size)

	a.background.Add(1)
	go func() {
		defer a.background.Done()
		var remoteReader remote.Reader
		localClosed := false

		finish := func(finalErr error, written int64) {
			if remoteReader != nil {
				_ = remoteReader.Close()
			}
			if !localClosed {
				_ = localFile.Close()
			}
			if finalErr != nil {
				_ = os.Remove(partPath)
			}
			a.dispatch(func() {
				if a.closed || gen != a.gen || id != a.downloadID {
					return
				}
				a.downloadCancel = nil
				a.Download.Set(nil)
				if finalErr != nil {
					if errors.Is(finalErr, context.Canceled) || remote.IsCanceled(finalErr) {
						a.setBanner(BannerInfo, "下载已取消", ActionNone)
						a.logf("download canceled path=%q bytes=%d", entry.Path, written)
					} else if remote.IsDisconnect(finalErr) || errors.Is(finalErr, context.DeadlineExceeded) {
						a.logf("download lost path=%q err=%v", entry.Path, finalErr)
						a.handleTransportError(gen, finalErr)
					} else {
						a.setBanner(BannerError, "下载失败："+downloadFailureMessage(finalErr), ActionNone)
						a.logf("download failed path=%q err=%v", entry.Path, finalErr)
					}
					return
				}
				a.setBanner(BannerSuccess, "已保存到 "+dest, ActionNone)
				a.logf("download complete path=%q bytes=%d", entry.Path, written)
			})
		}

		if err := ctx.Err(); err != nil {
			finish(err, 0)
			return
		}
		rr, err := fs.Open(ctx, entry.Path)
		if err != nil {
			finish(err, 0)
			return
		}
		remoteReader = rr

		buf := make([]byte, 64*1024)
		var written int64
		lastPosted := int64(0)
		var lastPostTime time.Time
		for {
			if err := ctx.Err(); err != nil {
				finish(err, written)
				return
			}
			n, readErr := rr.ReadAt(buf, written)
			if n > 0 {
				wn, writeErr := localFile.Write(buf[:n])
				if wn > 0 {
					written += int64(wn)
				}
				if writeErr != nil {
					finish(writeErr, written)
					return
				}
				if wn != n {
					finish(io.ErrShortWrite, written)
					return
				}
				now := time.Now()
				if lastPostTime.IsZero() || now.Sub(lastPostTime) >= 100*time.Millisecond || written-lastPosted >= 1<<20 {
					lastPostTime = now
					lastPosted = written
					progressBytes := written
					a.dispatch(func() {
						if a.closed || gen != a.gen || id != a.downloadID {
							return
						}
						cur := a.Download.Peek()
						if cur == nil || cur.Canceling {
							return
						}
						next := *cur
						next.Written = progressBytes
						if unknown {
							next.Total = 0
							next.UnknownTotal = true
						}
						a.Download.Set(&next)
					})
				}
			}
			if readErr != nil {
				if errors.Is(readErr, io.EOF) {
					break
				}
				finish(readErr, written)
				return
			}
			if n == 0 {
				finish(io.ErrNoProgress, written)
				return
			}
		}

		if !unknown && written != total {
			finish(fmt.Errorf("远程文件大小已变化（期望 %d 字节，实际读取 %d 字节）", total, written), written)
			return
		}
		if err := ctx.Err(); err != nil {
			finish(err, written)
			return
		}
		if err := localFile.Sync(); err != nil {
			finish(err, written)
			return
		}
		if err := localFile.Close(); err != nil {
			localClosed = true
			finish(err, written)
			return
		}
		localClosed = true
		if err := ctx.Err(); err != nil {
			finish(err, written)
			return
		}
		if err := os.Rename(partPath, dest); err != nil {
			finish(err, written)
			return
		}
		finish(nil, written)
	}()
	return nil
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
