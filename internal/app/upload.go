package app

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"linux-file-look/internal/remote"
)

// Drag-in upload copies files and directories dropped from Windows Explorer
// or the desktop into the active tab's current remote directory. It is the
// only remote write path besides the optional thumbnail helper, and it runs
// only after an explicit user drop. Each file is written to a hidden
// temporary name in the destination directory and renamed into place after
// the complete content arrived; replacing an existing remote file requires
// explicit confirmation through UploadPrompt.

const (
	uploadChunk            = 512 << 10
	uploadProgressInterval = 100 * time.Millisecond
	uploadProgressBytes    = 1 << 20
	uploadCleanupTimeout   = 5 * time.Second
)

// UploadState is the active upload batch shown in the status bar. Name is
// empty while the batch is still being prepared (scanning local files and
// checking the destination).
type UploadState struct {
	Name      string
	Dest      string
	Dir       string
	Written   int64
	Total     int64
	Index     int
	Count     int
	Canceling bool
}

// UploadPrompt asks the window that started an upload to confirm replacing
// existing remote entries. The UI answers with AnswerUploadPrompt.
type UploadPrompt struct {
	ID        uint64
	WindowID  string
	Dir       string
	Conflicts []string
	Files     int
	Dirs      int

	answer chan bool
}

type uploadBatch struct {
	id         uint64
	windowID   string
	dir        string
	localPaths []string
	gen        uint64
	fs         remote.FS
	ctx        context.Context
	cancel     context.CancelFunc
}

type uploadFile struct {
	localPath string
	rel       string // POSIX path relative to the destination directory
	size      int64
}

type uploadPlan struct {
	dirs     []string
	files    []uploadFile
	skipped  int
	failed   int
	firstErr string
	seen     map[string]struct{}
}

type uploadResult struct {
	uploaded      int
	dirs          int
	failed        int
	skipped       int
	firstErr      string
	disconnectErr error
	canceled      bool
	nothing       bool
}

// StartUploadDrop queues an upload of the local paths dropped on tab into the
// tab's currently displayed remote directory. The local files are inspected
// and uploaded on a background worker; the UI follows Upload / UploadPrompt.
func (a *App) StartUploadDrop(tab *BrowserTab, localPaths []string) error {
	if a == nil || a.closed {
		return errors.New("应用正在退出")
	}
	if a.Phase.Peek() != PhaseConnected || a.sessionFS == nil {
		a.Notify(NoticeWarning, "当前未连接，无法上传", "")
		return errors.New("当前未连接")
	}
	if _, ok := a.sessionFS.(remote.UploadFS); !ok {
		a.Notify(NoticeWarning, "当前连接不支持上传", "")
		return errors.New("当前连接不支持上传")
	}
	win, _ := a.tabWindow(tab)
	if tab == nil || tab.closed || win == nil {
		a.Notify(NoticeWarning, "当前没有可用的目录窗口", "")
		return errors.New("当前没有可用的目录窗口")
	}
	if tab.NavPhase.Peek() != NavReady || tab.CurrentPath.Peek() == "" {
		a.Notify(NoticeWarning, "当前目录尚未加载完成，无法上传", "")
		return errors.New("当前目录尚未加载完成")
	}
	dir := path.Clean(tab.CurrentPath.Peek())
	if !strings.HasPrefix(dir, "/") {
		a.Notify(NoticeWarning, "当前目录无效，无法上传", "")
		return errors.New("当前目录无效")
	}
	cleaned := make([]string, 0, len(localPaths))
	seenPaths := make(map[string]struct{}, len(localPaths))
	skippedStaged := false
	for _, p := range localPaths {
		if p == "" {
			continue
		}
		if a.IsStagedDragPath(p) {
			skippedStaged = true
			continue
		}
		key := uploadDropKey(p)
		if _, duplicate := seenPaths[key]; duplicate {
			continue
		}
		seenPaths[key] = struct{}{}
		cleaned = append(cleaned, p)
	}
	if len(cleaned) == 0 {
		if skippedStaged {
			return errors.New("已忽略应用暂存副本")
		}
		return errors.New("没有可上传的文件")
	}

	ctx, cancel := context.WithCancel(a.connCtx)
	a.uploadSeq++
	batch := &uploadBatch{
		id:         a.uploadSeq,
		windowID:   win.ID,
		dir:        dir,
		localPaths: cleaned,
		gen:        a.gen,
		fs:         a.sessionFS,
		ctx:        ctx,
		cancel:     cancel,
	}
	if a.uploadActive != nil {
		a.uploadQueue = append(a.uploadQueue, batch)
		a.logf("upload queued dir=%q inputs=%d", dir, len(cleaned))
		return nil
	}
	a.startUploadBatch(batch)
	return nil
}

func (a *App) startUploadBatch(b *uploadBatch) {
	a.uploadActive = b
	a.Upload.Set(&UploadState{Dir: b.dir, Count: len(b.localPaths)})
	a.logf("upload start dir=%q inputs=%d", b.dir, len(b.localPaths))
	a.background.Add(1)
	go func() {
		defer a.background.Done()
		res := a.runUploadBatch(b)
		a.dispatch(func() {
			if a.closed {
				return
			}
			a.finishUploadBatch(b, res)
		})
	}()
}

// AnswerUploadPrompt answers the pending overwrite confirmation. It must be
// called on the UI thread.
func (a *App) AnswerUploadPrompt(overwrite bool) {
	if a == nil || a.closed {
		return
	}
	p := a.UploadPrompt.Peek()
	if p == nil {
		return
	}
	a.UploadPrompt.Set(nil)
	if p.answer != nil {
		select {
		case p.answer <- overwrite:
		default:
		}
	}
}

// CancelUpload requests cancellation of the active upload batch (and drops
// queued batches). The worker closes its handles and removes its temporary
// remote files; the final destination is only replaced after a complete
// upload.
func (a *App) CancelUpload() {
	b := a.uploadActive
	if b == nil {
		return
	}
	if cur := a.Upload.Peek(); cur != nil && !cur.Canceling {
		next := *cur
		next.Canceling = true
		a.Upload.Set(&next)
	}
	for _, q := range a.uploadQueue {
		q.cancel()
	}
	a.uploadQueue = nil
	if p := a.UploadPrompt.Peek(); p != nil && p.ID == b.id {
		a.AnswerUploadPrompt(false)
	}
	b.cancel()
	a.logf("upload cancel requested dir=%q", b.dir)
}

// showUploadPrompt publishes the confirmation for the window that dropped
// the files. Runs on the UI thread.
func (a *App) showUploadPrompt(b *uploadBatch, prompt *UploadPrompt) {
	if a.closed || a.uploadActive != b || b.gen != a.gen || !a.browserWindowExists(prompt.WindowID) {
		select {
		case prompt.answer <- false:
		default:
		}
		return
	}
	a.UploadPrompt.Set(prompt)
}

func (a *App) browserWindowExists(id string) bool {
	for _, w := range a.windows {
		if w.ID == id {
			return true
		}
	}
	return false
}

func (a *App) updateUploadState(b *uploadBatch, st UploadState) {
	if a.closed || a.uploadActive != b || b.gen != a.gen {
		return
	}
	if cur := a.Upload.Peek(); cur != nil && cur.Canceling {
		st.Canceling = true
	}
	a.Upload.Set(&st)
}

func (a *App) finishUploadBatch(b *uploadBatch, res uploadResult) {
	if a.closed || a.uploadActive != b || b.gen != a.gen {
		return
	}
	b.cancel()
	if p := a.UploadPrompt.Peek(); p != nil && p.ID == b.id {
		a.UploadPrompt.Set(nil)
	}
	a.uploadActive = nil
	a.Upload.Set(nil)

	if res.disconnectErr != nil {
		a.handleTransportError(b.gen, res.disconnectErr)
		return
	}
	switch {
	case res.canceled:
		a.Notify(NoticeInfo, "上传已取消", "")
		a.logf("upload canceled dir=%q", b.dir)
	case res.nothing && res.failed == 0:
		if res.skipped > 0 {
			a.Notify(NoticeWarning, "没有可上传的文件", fmt.Sprintf("已跳过 %d 个不支持的本地项目", res.skipped))
		} else {
			a.Notify(NoticeWarning, "没有可上传的文件", "")
		}
	case res.uploaded == 0 && res.dirs == 0 && res.failed > 0:
		desc := res.firstErr
		if res.skipped > 0 {
			desc = strings.TrimSpace(desc + fmt.Sprintf("；已跳过 %d 个不支持的本地项目", res.skipped))
		}
		a.Notify(NoticeWarning, "上传失败", desc)
		a.logf("upload failed dir=%q err=%q", b.dir, res.firstErr)
	case res.failed > 0 || res.skipped > 0:
		desc := fmt.Sprintf("已上传 %d 个文件到 %s", res.uploaded, b.dir)
		if res.failed > 0 {
			desc += fmt.Sprintf("，失败 %d 个", res.failed)
		}
		if res.skipped > 0 {
			desc += fmt.Sprintf("，跳过 %d 个", res.skipped)
		}
		if res.firstErr != "" {
			desc += "（" + res.firstErr + "）"
		}
		a.Notify(NoticeWarning, "上传完成（部分未上传）", desc)
		a.logf("upload partial dir=%q uploaded=%d failed=%d skipped=%d firstErr=%q", b.dir, res.uploaded, res.failed, res.skipped, res.firstErr)
	default:
		desc := fmt.Sprintf("已上传 %d 个文件到 %s", res.uploaded, b.dir)
		if res.uploaded == 0 && res.dirs > 0 {
			desc = fmt.Sprintf("已在 %s 创建 %d 个文件夹", b.dir, res.dirs)
		}
		a.Notify(NoticeSuccess, "上传完成", desc)
		a.logf("upload complete dir=%q files=%d dirs=%d", b.dir, res.uploaded, res.dirs)
	}
	if res.uploaded > 0 || res.dirs > 0 {
		a.refreshTabsForDir(b.dir)
	}
	if len(a.uploadQueue) > 0 {
		next := a.uploadQueue[0]
		a.uploadQueue = a.uploadQueue[1:]
		a.startUploadBatch(next)
	}
}

// refreshTabsForDir reloads every ready tab that displays dir so uploaded
// files appear in place.
func (a *App) refreshTabsForDir(dir string) {
	if a.Phase.Peek() != PhaseConnected {
		return
	}
	for _, w := range a.windows {
		for _, t := range w.Tabs.Peek() {
			if t == nil || t.closed {
				continue
			}
			if t.CurrentPath.Peek() == dir && t.NavPhase.Peek() == NavReady {
				t.Refresh()
			}
		}
	}
}

func (a *App) runUploadBatch(b *uploadBatch) uploadResult {
	ctx := b.ctx
	fs := b.fs
	uploader, ok := fs.(remote.UploadFS)
	if !ok {
		return uploadResult{failed: 1, firstErr: "当前连接不支持上传"}
	}
	plan, err := buildUploadPlan(ctx, b.localPaths)
	if err != nil {
		res := uploadResult{canceled: true}
		if remote.IsDisconnect(err) {
			res.disconnectErr = err
		}
		return res
	}
	res := uploadResult{failed: plan.failed, skipped: plan.skipped, firstErr: plan.firstErr}
	if len(plan.files) == 0 && len(plan.dirs) == 0 {
		res.nothing = true
		return res
	}

	conflicts, err := uploadTargetConflicts(ctx, uploader, b.dir, &plan)
	if err != nil {
		if remote.IsDisconnect(err) {
			res.disconnectErr = err
			res.canceled = true
			return res
		}
		if ctx.Err() != nil || remote.IsCanceled(err) || errors.Is(err, context.Canceled) {
			res.canceled = true
			return res
		}
		res.failed++
		if res.firstErr == "" {
			res.firstErr = uploadFailureMessage(err)
		}
		return res
	}

	overwrite := false
	if len(conflicts) > 0 {
		answer := make(chan bool, 1)
		prompt := &UploadPrompt{
			ID:        b.id,
			WindowID:  b.windowID,
			Dir:       b.dir,
			Conflicts: conflicts,
			Files:     len(plan.files),
			Dirs:      len(plan.dirs),
			answer:    answer,
		}
		a.dispatch(func() { a.showUploadPrompt(b, prompt) })
		select {
		case confirmed := <-answer:
			if !confirmed {
				return uploadResult{canceled: true, skipped: plan.skipped, failed: plan.failed, firstErr: plan.firstErr}
			}
			overwrite = true
		case <-ctx.Done():
			return uploadResult{canceled: true, skipped: plan.skipped, failed: plan.failed, firstErr: plan.firstErr}
		}
	}

	total := len(plan.files)
	for _, rel := range plan.dirs {
		if ctx.Err() != nil {
			res.canceled = true
			return res
		}
		target := path.Join(b.dir, rel)
		entry, lerr := uploader.Lstat(ctx, target)
		switch {
		case lerr == nil:
			if !entry.IsDir || entry.IsSymlink {
				if !overwrite {
					res.failed++
					if res.firstErr == "" {
						res.firstErr = uploadFailureMessage(errUploadTargetNotDir)
					}
					a.logf("upload mkdir target conflict path=%q", target)
					continue
				}
				if rerr := uploader.Remove(ctx, target); rerr != nil && remote.KindOf(rerr) != remote.KindNotExist {
					if remote.IsDisconnect(rerr) {
						res.disconnectErr = rerr
						res.canceled = true
						return res
					}
					if ctx.Err() != nil || remote.IsCanceled(rerr) || errors.Is(rerr, context.Canceled) {
						res.canceled = true
						return res
					}
					res.failed++
					if res.firstErr == "" {
						res.firstErr = uploadFailureMessage(rerr)
					}
					a.logf("upload replace for mkdir failed path=%q err=%v", target, rerr)
					continue
				}
			}
		case remote.KindOf(lerr) == remote.KindNotExist:
		default:
			if remote.IsDisconnect(lerr) {
				res.disconnectErr = lerr
				res.canceled = true
				return res
			}
			if ctx.Err() != nil || remote.IsCanceled(lerr) || errors.Is(lerr, context.Canceled) {
				res.canceled = true
				return res
			}
			res.failed++
			if res.firstErr == "" {
				res.firstErr = uploadFailureMessage(lerr)
			}
			a.logf("upload lstat for mkdir failed path=%q err=%v", target, lerr)
			continue
		}
		if err := uploader.MkdirAll(ctx, target); err != nil {
			if remote.IsDisconnect(err) {
				res.disconnectErr = err
				res.canceled = true
				return res
			}
			if ctx.Err() != nil || remote.IsCanceled(err) || errors.Is(err, context.Canceled) {
				res.canceled = true
				return res
			}
			res.failed++
			if res.firstErr == "" {
				res.firstErr = uploadFailureMessage(err)
			}
			a.logf("upload mkdir failed path=%q err=%v", target, err)
			continue
		}
		res.dirs++
	}

	buf := make([]byte, uploadChunk)
	for i, f := range plan.files {
		if ctx.Err() != nil {
			res.canceled = true
			return res
		}
		target := path.Join(b.dir, f.rel)
		st := UploadState{
			Name: path.Base(f.rel), Dest: target, Dir: b.dir,
			Total: f.size, Index: i + 1, Count: total,
		}
		a.dispatch(func() { a.updateUploadState(b, st) })
		lastPost := time.Time{}
		lastBytes := int64(0)
		onProgress := func(written int64) {
			now := time.Now()
			if !lastPost.IsZero() && now.Sub(lastPost) < uploadProgressInterval && written-lastBytes < uploadProgressBytes {
				return
			}
			lastPost, lastBytes = now, written
			next := st
			next.Written = written
			a.dispatch(func() { a.updateUploadState(b, next) })
		}
		err := a.uploadOneFile(ctx, uploader, b.dir, f, overwrite, buf, onProgress)
		if err != nil {
			if remote.IsDisconnect(err) {
				res.disconnectErr = err
				res.canceled = true
				return res
			}
			if ctx.Err() != nil || remote.IsCanceled(err) || errors.Is(err, context.Canceled) {
				res.canceled = true
				return res
			}
			res.failed++
			if res.firstErr == "" {
				res.firstErr = uploadFailureMessage(err)
			}
			a.logf("upload file failed path=%q err=%v", target, err)
			continue
		}
		res.uploaded++
		a.logf("upload file complete path=%q bytes=%d", target, f.size)
	}
	return res
}

// uploadOneFile streams one local file to a hidden temporary remote name and
// installs it only after the complete content was written and closed. New
// names use a no-replace rename; confirmed overwrites use an atomic
// replacement, with a backup/rollback fallback only when the server lacks the
// posix-rename extension.
func (a *App) uploadOneFile(ctx context.Context, uploader remote.UploadFS, dir string, f uploadFile, overwrite bool, buf []byte, onProgress func(int64)) error {
	local, err := os.Open(f.localPath)
	if err != nil {
		return err
	}
	defer func() { _ = local.Close() }()
	target := path.Join(dir, f.rel)
	if overwrite {
		// Reject a type conflict before spending bandwidth on a temp file.
		if err := checkReplaceTarget(ctx, uploader, target); err != nil {
			return err
		}
	}
	temp := path.Join(path.Dir(target), uploadTempName())
	w, err := uploader.Create(ctx, temp)
	if err != nil {
		return err
	}
	removeTemp := func() {
		_ = w.Close()
		cctx, cancel := context.WithTimeout(context.Background(), uploadCleanupTimeout)
		defer cancel()
		_ = uploader.Remove(cctx, temp)
	}

	var written int64
	for {
		if err := ctx.Err(); err != nil {
			removeTemp()
			return err
		}
		n, rerr := local.Read(buf)
		if n > 0 {
			off := 0
			for off < n {
				wn, werr := w.Write(buf[off:n])
				if wn > 0 {
					off += wn
					written += int64(wn)
				}
				if werr != nil {
					removeTemp()
					return werr
				}
				if wn <= 0 {
					removeTemp()
					return io.ErrShortWrite
				}
			}
			if onProgress != nil {
				onProgress(written)
			}
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			removeTemp()
			return rerr
		}
		if n == 0 {
			removeTemp()
			return io.ErrNoProgress
		}
	}
	if err := ctx.Err(); err != nil {
		removeTemp()
		return err
	}
	if err := w.Close(); err != nil {
		removeTemp()
		return err
	}
	if err := ctx.Err(); err != nil {
		removeTemp()
		return err
	}
	if overwrite {
		err = replaceUploadTarget(ctx, uploader, temp, target)
	} else {
		err = uploader.RenameNoReplace(ctx, temp, target)
	}
	if err != nil {
		removeTemp()
		return err
	}
	return nil
}

var (
	errCannotReplaceDir   = errors.New("不能用文件覆盖远端同名目录")
	errUploadTargetNotDir = errors.New("远端目标已存在且不是目录")
)

// replaceUploadTarget installs temp over an explicitly confirmed target. A
// directory is never replaced by a file. Existing non-directory entries are
// replaced atomically; only a server lacking posix-rename takes the fallback.
func replaceUploadTarget(ctx context.Context, uploader remote.UploadFS, temp, target string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	entry, err := uploader.Lstat(ctx, target)
	switch {
	case err == nil:
		if entry.IsDir && !entry.IsSymlink {
			return errCannotReplaceDir
		}
	case remote.KindOf(err) == remote.KindNotExist:
		return uploader.RenameNoReplace(ctx, temp, target)
	default:
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	err = uploader.Replace(ctx, temp, target)
	if err == nil {
		return nil
	}
	if !errors.Is(err, remote.ErrReplaceUnsupported) {
		return err
	}
	return replaceUploadTargetFallback(ctx, uploader, temp, target)
}

func checkReplaceTarget(ctx context.Context, uploader remote.UploadFS, target string) error {
	entry, err := uploader.Lstat(ctx, target)
	if err != nil {
		if remote.KindOf(err) == remote.KindNotExist {
			return nil
		}
		return err
	}
	if entry.IsDir && !entry.IsSymlink {
		return errCannotReplaceDir
	}
	return nil
}

// replaceUploadTargetFallback is used only after the server reported that
// posix-rename is unavailable. It never deletes the original first: the old
// target is moved to a hidden backup, the complete temp is renamed into place
// without replacing anything, and any failure restores the backup with an
// independent cleanup context.
func replaceUploadTargetFallback(ctx context.Context, uploader remote.UploadFS, temp, target string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	backup := path.Join(path.Dir(target), uploadTempName())
	if err := uploader.RenameNoReplace(ctx, target, backup); err != nil {
		if remote.KindOf(err) == remote.KindNotExist {
			return uploader.RenameNoReplace(ctx, temp, target)
		}
		return err
	}
	restore := func(cause error) error {
		cctx, cancel := context.WithTimeout(context.Background(), uploadCleanupTimeout)
		defer cancel()
		if rerr := uploader.RenameNoReplace(cctx, backup, target); rerr != nil {
			return fmt.Errorf("%w（原目标未能恢复，仍保存在 %s: %v）", cause, backup, rerr)
		}
		return cause
	}
	if err := ctx.Err(); err != nil {
		return restore(err)
	}
	if err := uploader.RenameNoReplace(ctx, temp, target); err != nil {
		return restore(err)
	}
	cctx, cancel := context.WithTimeout(context.Background(), uploadCleanupTimeout)
	defer cancel()
	_ = uploader.Remove(cctx, backup)
	return nil
}

func uploadTempName() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf(".lfl-upload-%d.part", time.Now().UnixNano())
	}
	return ".lfl-upload-" + hex.EncodeToString(b[:]) + ".part"
}

func uploadFailureMessage(err error) string {
	if err == nil {
		return ""
	}
	switch remote.KindOf(err) {
	case remote.KindNotExist:
		return "远程路径不存在"
	case remote.KindPermission:
		return "没有写入权限"
	case remote.KindDisconnected:
		return "连接已断开"
	case remote.KindCanceled:
		return "操作已取消"
	case remote.KindOther:
		if !errors.As(err, new(*remote.Error)) {
			return err.Error()
		}
	}
	return remote.Friendly(err)
}

func buildUploadPlan(ctx context.Context, localPaths []string) (uploadPlan, error) {
	plan := uploadPlan{seen: make(map[string]struct{})}
	for _, raw := range localPaths {
		if err := ctx.Err(); err != nil {
			return plan, err
		}
		if raw == "" {
			continue
		}
		info, err := os.Lstat(raw)
		if err != nil {
			plan.failed++
			if plan.firstErr == "" {
				plan.firstErr = err.Error()
			}
			continue
		}
		name := filepath.Base(filepath.Clean(raw))
		if !validUploadName(name) {
			plan.skipped++
			continue
		}
		switch {
		case unsupportedUploadMode(info.Mode()):
			plan.skipped++
		case info.IsDir():
			if !plan.claimRel(name) {
				continue
			}
			plan.dirs = append(plan.dirs, name)
			if err := walkUploadDir(ctx, raw, name, &plan); err != nil {
				return plan, err
			}
		case info.Mode().IsRegular():
			if !plan.claimRel(name) {
				continue
			}
			plan.files = append(plan.files, uploadFile{localPath: raw, rel: name, size: info.Size()})
		default:
			plan.skipped++
		}
	}
	return plan, nil
}

func walkUploadDir(ctx context.Context, localDir, relDir string, plan *uploadPlan) error {
	entries, err := os.ReadDir(localDir)
	if err != nil {
		plan.failed++
		if plan.firstErr == "" {
			plan.firstErr = err.Error()
		}
		return nil
	}
	for _, de := range entries {
		if err := ctx.Err(); err != nil {
			return err
		}
		name := de.Name()
		if !validUploadName(name) {
			plan.skipped++
			continue
		}
		full := filepath.Join(localDir, name)
		rel := path.Join(relDir, name)
		info, err := os.Lstat(full)
		if err != nil {
			plan.failed++
			if plan.firstErr == "" {
				plan.firstErr = err.Error()
			}
			continue
		}
		switch {
		case unsupportedUploadMode(info.Mode()):
			plan.skipped++
		case info.IsDir():
			if !plan.claimRel(rel) {
				continue
			}
			plan.dirs = append(plan.dirs, rel)
			if err := walkUploadDir(ctx, full, rel, plan); err != nil {
				return err
			}
		case info.Mode().IsRegular():
			if !plan.claimRel(rel) {
				continue
			}
			plan.files = append(plan.files, uploadFile{localPath: full, rel: rel, size: info.Size()})
		default:
			plan.skipped++
		}
	}
	return nil
}

func validUploadName(name string) bool {
	if name == "" || name == "." || name == ".." {
		return false
	}
	return !strings.ContainsAny(name, "/\\\x00")
}

func unsupportedUploadMode(mode os.FileMode) bool {
	return mode&(os.ModeSymlink|os.ModeIrregular) != 0
}

func (p *uploadPlan) claimRel(rel string) bool {
	if p.seen == nil {
		p.seen = make(map[string]struct{})
	}
	if _, exists := p.seen[rel]; exists {
		p.failed++
		if p.firstErr == "" {
			p.firstErr = "上传项重名：" + rel
		}
		return false
	}
	p.seen[rel] = struct{}{}
	return true
}

func uploadDropKey(p string) string {
	cleaned := filepath.Clean(p)
	if runtime.GOOS == "windows" {
		return strings.ToLower(cleaned)
	}
	return cleaned
}

func uploadTargetConflicts(ctx context.Context, uploader remote.UploadFS, dir string, plan *uploadPlan) ([]string, error) {
	var conflicts []string
	check := func(rel string, wantDir bool) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		target := path.Join(dir, rel)
		entry, err := uploader.Lstat(ctx, target)
		if err != nil {
			if remote.KindOf(err) == remote.KindNotExist {
				return nil
			}
			return err
		}
		if wantDir && entry.IsDir && !entry.IsSymlink {
			return nil // merge into the existing directory
		}
		conflicts = append(conflicts, rel)
		return nil
	}
	for _, rel := range plan.dirs {
		if err := check(rel, true); err != nil {
			return nil, err
		}
	}
	for _, f := range plan.files {
		if err := check(f.rel, false); err != nil {
			return nil, err
		}
	}
	return conflicts, nil
}
