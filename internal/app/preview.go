package app

import (
	"context"
	"errors"
	"io"
	"time"

	"github.com/egoist/mygo/ui"

	"linux-file-look/internal/preview"
	"linux-file-look/internal/remote"
)

type previewTaskResult struct {
	text  preview.TextResult
	image *preview.ImageResult
}

func previewBase(entry remote.Entry, ordinary bool) PreviewModel {
	return PreviewModel{
		HasEntry:    true,
		Name:        entry.Name,
		TypeLabel:   EntryTypeLabel(entry),
		Size:        entry.Size,
		CanDownload: ordinary,
	}
}

func previewKindOf(kind preview.Kind) PreviewKind {
	switch kind {
	case preview.KindImage:
		return PreviewImage
	case preview.KindVideo:
		return PreviewVideo
	case preview.KindOther:
		return PreviewOther
	default:
		return PreviewText
	}
}

func kindName(kind preview.Kind) string {
	switch kind {
	case preview.KindImage:
		return "image"
	case preview.KindVideo:
		return "video"
	case preview.KindOther:
		return "other"
	default:
		return "text"
	}
}

// clearPreview cancels any pending or running preview, revokes the stream token
// and resets the pane to its neutral state. Safe to call repeatedly.
func (a *App) clearPreview() {
	a.previewReq++
	if a.debounceCancel != nil {
		a.debounceCancel()
		a.debounceCancel = nil
	}
	if a.previewCancel != nil {
		a.previewCancel()
		a.previewCancel = nil
	}
	if a.previewToken != "" {
		a.stream.Revoke(a.previewToken)
		a.previewToken = ""
	}
	a.previewEntry = nil
	a.previewOrdinary = false
	a.Preview.Set(idlePreview())
}

// schedulePreview starts the 150 ms debounce for an ordinary file. The caller
// has already cleared the previous preview, and Preview is currently idle.
func (a *App) schedulePreview(entry remote.Entry) {
	if a.debounceCancel != nil {
		a.debounceCancel()
		a.debounceCancel = nil
	}
	gen := a.gen
	req := a.previewReq
	target := entry
	a.debounceCancel = a.scheduleAfter(150*time.Millisecond, func() {
		if a.closed || gen != a.gen || req != a.previewReq || a.Phase.Peek() != PhaseConnected || a.NavPhase.Peek() != NavReady {
			return
		}
		if !a.PreviewVisible.Peek() {
			return
		}
		a.debounceCancel = nil
		a.beginPreview(gen, req, target)
	})
}

func (a *App) beginPreview(gen uint64, req uint64, entry remote.Entry) {
	if a.closed || gen != a.gen || req != a.previewReq || a.Phase.Peek() != PhaseConnected || !a.PreviewVisible.Peek() {
		return
	}
	fs := a.sessionFS
	if fs == nil {
		a.handleTransportError(gen, remote.Wrap(remote.KindDisconnected, "preview", errors.New("no session")))
		return
	}
	ordinary := isOrdinaryFile(entry)
	a.previewEntry = &entry
	a.previewOrdinary = ordinary
	base := previewBase(entry, ordinary)
	kind := preview.Classify(entry.Name)

	switch kind {
	case preview.KindVideo:
		token, err := a.stream.Activate(fs, entry.Path, entry.Size)
		if err != nil {
			m := base
			m.Phase = PreviewError
			m.Kind = PreviewVideo
			m.Message = "无法开始播放此视频。"
			m.CanRetry = true
			a.Preview.Set(&m)
			a.logf("preview video activate failed path=%q err=%v", entry.Path, err)
			return
		}
		a.previewToken = token.ID
		m := base
		m.Phase = PreviewReady
		m.Kind = PreviewVideo
		m.VideoURL = token.URL
		m.Token = token.ID
		a.Preview.Set(&m)
		a.logf("preview video path=%q size=%d", entry.Path, entry.Size)
		return

	case preview.KindOther:
		m := base
		m.Phase = PreviewUnsupported
		m.Kind = PreviewOther
		m.Message = "不支持预览此类型"
		a.Preview.Set(&m)
		a.logf("preview unsupported path=%q", entry.Path)
		return
	}

	m := base
	m.Phase = PreviewLoading
	m.Kind = previewKindOf(kind)
	m.Message = "正在加载…"
	if kind == preview.KindImage && entry.Size > preview.ImageMaxBytes {
		m.Phase = PreviewError
		m.Message = "图片文件过大（上限 64 MiB），无法预览。"
		m.CanRetry = false
		a.Preview.Set(&m)
		a.logf("preview image rejected (too large) path=%q size=%d", entry.Path, entry.Size)
		return
	}
	a.Preview.Set(&m)

	ctx, cancel := context.WithCancel(a.connCtx)
	a.previewCancel = cancel
	a.logf("preview start path=%q kind=%s size=%d", entry.Path, kindName(kind), entry.Size)
	a.background.Add(1)
	go func() {
		defer a.background.Done()
		result, err := runPreviewTask(ctx, fs, entry, kind)
		cancel()
		a.dispatch(func() {
			if a.closed || gen != a.gen || req != a.previewReq || a.Phase.Peek() != PhaseConnected {
				return
			}
			a.previewCancel = nil
			a.finishPreview(entry, ordinary, kind, result, err)
		})
	}()
}

func runPreviewTask(ctx context.Context, fs remote.FS, entry remote.Entry, kind preview.Kind) (*previewTaskResult, error) {
	reader, err := fs.Open(ctx, entry.Path)
	if err != nil {
		return nil, err
	}
	defer reader.Close()

	if kind == preview.KindImage {
		if entry.Size < 0 {
			return nil, errors.New("invalid image size")
		}
		buf := make([]byte, entry.Size)
		if err := readAtFull(ctx, reader, buf); err != nil {
			return nil, err
		}
		decoded, err := preview.DecodeImage(buf)
		if err != nil {
			return nil, err
		}
		return &previewTaskResult{image: decoded}, nil
	}

	text, err := preview.ReadText(reader, entry.Size)
	if err != nil {
		return nil, err
	}
	return &previewTaskResult{text: text}, nil
}

func readAtFull(ctx context.Context, r io.ReaderAt, buf []byte) error {
	offset := int64(0)
	for len(buf) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		n, err := r.ReadAt(buf, offset)
		if n > 0 {
			offset += int64(n)
			buf = buf[n:]
		}
		if err != nil {
			if errors.Is(err, io.EOF) && len(buf) == 0 {
				return nil
			}
			if errors.Is(err, io.EOF) {
				return io.ErrUnexpectedEOF
			}
			return err
		}
		if n == 0 {
			return io.ErrUnexpectedEOF
		}
	}
	return nil
}

func isImageSentinel(err error) bool {
	return errors.Is(err, preview.ErrImageTooLarge) ||
		errors.Is(err, preview.ErrImageDimensions) ||
		errors.Is(err, preview.ErrUnsupportedFormat) ||
		errors.Is(err, preview.ErrInvalidImage)
}

func previewReadMessage(err error) string {
	switch remote.KindOf(err) {
	case remote.KindNotExist:
		return "文件不存在或已被移除。"
	case remote.KindPermission:
		return "没有权限读取该文件。"
	default:
		return "读取失败：" + friendlyError(err)
	}
}

func (a *App) finishPreview(entry remote.Entry, ordinary bool, kind preview.Kind, result *previewTaskResult, err error) {
	if err != nil {
		if errors.Is(err, context.Canceled) || remote.IsCanceled(err) {
			return
		}
		if remote.IsDisconnect(err) || errors.Is(err, context.DeadlineExceeded) {
			a.handleTransportError(a.gen, err)
			return
		}
		base := previewBase(entry, ordinary)
		if kind == preview.KindImage && isImageSentinel(err) {
			m := base
			m.Phase = PreviewError
			m.Kind = PreviewImage
			m.Message = preview.ImageFriendlyError(err)
			m.CanRetry = false
			a.Preview.Set(&m)
		} else {
			m := base
			m.Phase = PreviewError
			m.Kind = previewKindOf(kind)
			m.Message = previewReadMessage(err)
			m.CanRetry = true
			a.Preview.Set(&m)
		}
		a.logf("preview failed path=%q kind=%s err=%v", entry.Path, kindName(kind), err)
		return
	}
	if result == nil {
		return
	}
	base := previewBase(entry, ordinary)
	if kind == preview.KindImage {
		if result.image == nil {
			m := base
			m.Phase = PreviewError
			m.Kind = PreviewImage
			m.Message = preview.ImageFriendlyError(preview.ErrInvalidImage)
			a.Preview.Set(&m)
			return
		}
		bitmap := ui.NewBitmap(result.image.Image)
		m := base
		m.Phase = PreviewReady
		m.Kind = PreviewImage
		m.Image = bitmap
		m.ImageWidth = result.image.Width
		m.ImageHeight = result.image.Height
		a.Preview.Set(&m)
		a.logf("preview ready path=%q kind=image %dx%d", entry.Path, result.image.Width, result.image.Height)
		return
	}

	text := result.text
	if text.Binary {
		m := base
		m.Phase = PreviewUnsupported
		m.Kind = PreviewOther
		m.Message = "不支持预览此类型"
		a.Preview.Set(&m)
		a.logf("preview binary path=%q", entry.Path)
		return
	}
	if text.Empty {
		m := base
		m.Phase = PreviewReady
		m.Kind = PreviewText
		m.Empty = true
		m.Message = "空文件"
		a.Preview.Set(&m)
		a.logf("preview empty path=%q", entry.Path)
		return
	}
	m := base
	m.Phase = PreviewReady
	m.Kind = PreviewText
	m.Text = text.Text
	m.Truncated = text.Truncated
	a.Preview.Set(&m)
	a.logf("preview ready path=%q kind=text bytes=%d truncated=%t", entry.Path, len(text.Text), text.Truncated)
}

// RetryPreview restarts the failed preview for the current target.
func (a *App) RetryPreview() {
	if a.closed || a.Phase.Peek() != PhaseConnected || !a.PreviewVisible.Peek() {
		return
	}
	var entry remote.Entry
	found := false
	if len(a.lastSelection) == 1 {
		if e, ok := findEntry(a.Entries.Peek(), a.lastSelection[0]); ok && isOrdinaryFile(e) {
			entry, found = e, true
		}
	}
	if !found && a.previewEntry != nil {
		entry, found = *a.previewEntry, true
	}
	if !found {
		return
	}
	a.cancelActivation()
	a.clearPreview()
	a.beginPreview(a.gen, a.previewReq, entry)
}

// PreviewPlaybackFailed is called by the UI when the system video player
// reports an error for the current stream token. It moves the preview to its
// recoverable error state and revokes the token.
func (a *App) PreviewPlaybackFailed(token string, err error) {
	if a.closed || token == "" || token != a.previewToken || a.Phase.Peek() != PhaseConnected {
		return
	}
	current := a.Preview.Peek()
	if current == nil || current.Kind != PreviewVideo {
		return
	}
	a.previewReq++
	a.stream.Revoke(token)
	a.previewToken = ""
	entry := remote.Entry{}
	if a.previewEntry != nil {
		entry = *a.previewEntry
	}
	ordinary := a.previewOrdinary
	m := previewBase(entry, ordinary)
	m.Phase = PreviewError
	m.Kind = PreviewVideo
	m.Message = "无法播放此视频（可能缺少系统解码器）"
	m.CanRetry = false
	m.CanDownload = ordinary
	a.Preview.Set(&m)
	a.logf("video playback failed path=%q err=%v", entry.Path, err)
}
