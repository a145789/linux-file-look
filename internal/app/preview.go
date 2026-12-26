package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image/jpeg"
	"image/png"
	"io"
	"sort"
	"sync/atomic"
	"unicode/utf8"

	"github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/richtext"

	"linux-file-look/internal/preview"
	"linux-file-look/internal/remote"
	"linux-file-look/internal/thumbhelper"
)

type previewTaskResult struct {
	text        preview.TextResult
	bitmap      *ui.Bitmap
	imageWidth  int
	imageHeight int
	markdown    *richtext.Text
	helperEpoch uint64
	helperFatal error
}

func previewBase(entry remote.Entry, ordinary bool) PreviewModel {
	return PreviewModel{
		HasEntry:    true,
		Path:        entry.Path,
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
	case preview.KindAudio:
		return PreviewAudio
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
	case preview.KindAudio:
		return "audio"
	case preview.KindOther:
		return "other"
	default:
		return "text"
	}
}

// ViewerImageNav summarizes sibling image navigation for an image viewer.
type ViewerImageNav struct {
	Index   int // 0-based index within the sibling list
	Total   int
	HasPrev bool
	HasNext bool
}

// Viewer is one independent preview window's model. Every viewer owns its own
// preview state, cancellation, stream token and decoded content, so several
// files (including several videos) can be inspected side by side. Viewers are
// keyed by remote path so activating the same file again focuses the existing
// window instead of opening a duplicate.
type Viewer struct {
	app       *App
	ID        string
	order     int
	entry     remote.Entry
	ordinary  bool
	kind      preview.Kind
	Preview   *ui.Signal[*PreviewModel]
	VideoHint *ui.Signal[string]
	ImageNav  *ui.Signal[ViewerImageNav]

	req    uint64
	cancel context.CancelFunc
	gate   *previewGate
	token  string
	closed bool

	imageSiblings []remote.Entry
	imageIndex    int
	textTail      bool

	videoProbeCancel context.CancelFunc
	videoProbeSeq    uint64
}

// Entry returns the remote file this viewer shows. For a symlink target the
// path and displayed name are the link's.
func (v *Viewer) Entry() remote.Entry { return v.entry }

// Kind returns the viewer's resolved preview kind. For an ambiguous video
// extension such as .ts this is the content preflight verdict (text or video),
// not the extension-only guess, so window sizing and Retry stay consistent.
func (v *Viewer) Kind() preview.Kind { return v.kind }

// CanDownload reports whether this viewer may download its file.
func (v *Viewer) CanDownload() bool { return v.ordinary }

// VideoAudioPref returns the app's persisted video volume and mute state.
func (v *Viewer) VideoAudioPref() (volume float64, muted bool) {
	if v == nil || v.app == nil {
		return 0.8, false
	}
	return v.app.VideoAudioPref()
}

// SetVideoAudioPref persists the app's video volume and mute state.
func (v *Viewer) SetVideoAudioPref(volume float64, muted bool) {
	if v == nil || v.app == nil {
		return
	}
	v.app.SetVideoAudioPref(volume, muted)
}

// SetViewerHooks installs the UI layer's callbacks for opening and closing
// viewer windows. opened is called with created=false when an already open
// viewer is activated again (the UI focuses its window). Hooks must be set on
// the UI thread. A nil hook disables the notification.
func (a *App) SetViewerHooks(opened func(v *Viewer, created bool), closed func(v *Viewer)) {
	a.viewerOpened = opened
	a.viewerClosed = closed
}

// OpenViewer is the direct entry point for opening a preview. An already open
// viewer is focused and returned immediately; image and non-ambiguous video
// candidates open a viewer synchronously. Text candidates and ambiguous video
// extensions such as .ts are preflighted on a background read first, so for
// them OpenViewer returns nil until the viewer is created and announced
// through the viewer-opened hook. Known-binary or sniffed-binary files never
// create a text viewer; they publish an informational Notice instead, while a
// binary .ts candidate opens a video viewer. It returns nil while disconnected
// or after Shutdown.
func (a *App) OpenViewer(entry remote.Entry) *Viewer {
	v, _ := a.requestPreview(entry, isOrdinaryFile(entry), "", nil, nil)
	if v != nil && v.kind == preview.KindImage && v.ImageNav != nil && v.ImageNav.Peek().Total <= 1 {
		if tab := a.readyTabForPath(RemoteParent(entry.Path)); tab != nil {
			v.SetImageSiblings(tab.imageSiblingsFor(entry))
		}
	}
	return v
}

func (a *App) readyTabForPath(dir string) *BrowserTab {
	if a == nil || dir == "" {
		return nil
	}
	for _, w := range a.windows {
		if w == nil || w.Tabs == nil {
			continue
		}
		for _, t := range w.Tabs.Peek() {
			if t != nil && !t.closed && t.NavPhase.Peek() == NavReady && t.CurrentPath.Peek() == dir {
				return t
			}
		}
	}
	return nil
}

// focusViewer announces that an existing viewer should be focused and returns it.
func (a *App) focusViewer(existing *Viewer) *Viewer {
	if existing != nil && !existing.closed {
		a.logf("viewer focus existing id=%s path=%q", existing.ID, existing.entry.Path)
		if hook := a.viewerOpened; hook != nil {
			hook(existing, false)
		}
	}
	return existing
}

// createViewer registers a fresh idle viewer without starting a read or
// announcing a window. Its kind is the extension-based classification; use
// createViewerWithKind when a content preflight has resolved the kind.
func (a *App) createViewer(entry remote.Entry, ordinary bool) *Viewer {
	return a.createViewerWithKind(entry, ordinary, preview.Classify(entry.Name))
}

// createViewerWithKind registers a fresh idle viewer with an explicit kind.
// Callers fill its preview first and then call the viewer-opened hook.
func (a *App) createViewerWithKind(entry remote.Entry, ordinary bool, kind preview.Kind) *Viewer {
	a.viewerSeq++
	v := &Viewer{
		app:       a,
		ID:        a.makeID("viewer"),
		order:     a.viewerSeq,
		entry:     entry,
		ordinary:  ordinary,
		kind:      kind,
		Preview:   ui.NewSignal(idlePreview()),
		VideoHint: ui.NewSignal(""),
		ImageNav:  ui.NewSignal(ViewerImageNav{}),
	}
	a.viewers[v.ID] = v
	a.viewerByPath[entry.Path] = v
	return v
}

// openImmediateViewer creates and announces a viewer for a type that needs no
// content preflight (image or non-ambiguous video). Text viewers are
// materialized from a completed preflight instead.
func (a *App) openImmediateViewer(entry remote.Entry, ordinary bool) *Viewer {
	v := a.createViewer(entry, ordinary)
	v.reload(false)
	if hook := a.viewerOpened; hook != nil {
		hook(v, true)
	}
	return v
}

// ViewerForPath returns the open viewer for a remote path, if any.
func (a *App) ViewerForPath(path string) *Viewer {
	return a.viewerByPath[path]
}

// Viewers returns a snapshot of the currently open viewers in creation order.
func (a *App) Viewers() []*Viewer {
	out := make([]*Viewer, 0, len(a.viewers))
	for _, v := range a.viewers {
		out = append(out, v)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].order < out[j].order })
	return out
}

func (a *App) viewerByToken(token string) *Viewer {
	if token == "" {
		return nil
	}
	for _, v := range a.viewers {
		if v != nil && !v.closed && v.token == token {
			return v
		}
	}
	return nil
}

func (a *App) closeAllViewers() {
	if len(a.viewers) == 0 {
		return
	}
	ids := make([]string, 0, len(a.viewers))
	for id := range a.viewers {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		if v := a.viewers[id]; v != nil {
			v.Close()
		}
	}
}

// Close stops this viewer: cancels a running read, revokes its video stream
// token and removes it from the app. It is idempotent and called when the
// native window closes.
func (v *Viewer) Close() {
	if v == nil || v.closed {
		return
	}
	a := v.app
	v.closed = true
	v.req++
	if v.gate != nil {
		v.gate.invalidate()
		v.gate = nil
	}
	if v.cancel != nil {
		v.cancel()
		v.cancel = nil
	}
	if v.videoProbeCancel != nil {
		v.videoProbeCancel()
		v.videoProbeCancel = nil
	}
	if v.token != "" {
		a.stream.Revoke(v.token)
		v.token = ""
	}
	if !a.closed {
		if v.VideoHint != nil {
			v.VideoHint.Set("")
		}
		if v.Preview != nil {
			if cur := v.Preview.Peek(); cur != nil && (cur.Image != nil || cur.MarkdownText != nil || cur.Text != "") {
				v.Preview.Set(idlePreview())
			}
		}
	}
	delete(a.viewers, v.ID)
	if a.viewerByPath[v.entry.Path] == v {
		delete(a.viewerByPath, v.entry.Path)
	}
	a.logf("viewer closed id=%s path=%q", v.ID, v.entry.Path)
	if !a.closed {
		a.scheduleMemoryTrim()
	}
	if hook := a.viewerClosed; hook != nil {
		hook(v)
	}
}

// Retry restarts this viewer's preview, for example after a remote read error
// or permission failure was fixed.
func (v *Viewer) Retry() {
	if v == nil || v.closed {
		return
	}
	a := v.app
	if a.closed || a.Phase.Peek() != PhaseConnected {
		return
	}
	a.logf("viewer retry id=%s path=%q", v.ID, v.entry.Path)
	v.reloadInternal(true, true)
}

// RefreshText reloads a text preview from the remote file (preserving head/tail mode).
func (v *Viewer) RefreshText() {
	if v == nil || v.closed || v.kind != preview.KindText {
		return
	}
	v.Retry()
}

// SetTextTail toggles whether a truncated text preview reads the last 256 KiB
// instead of the first 256 KiB, and reloads the viewer when the mode changes.
func (v *Viewer) SetTextTail(tail bool) {
	if v == nil || v.closed || v.kind != preview.KindText || v.textTail == tail {
		return
	}
	a := v.app
	if a.closed || a.Phase.Peek() != PhaseConnected {
		return
	}
	v.textTail = tail
	v.reloadInternal(true, true)
}

// SetImageSiblings attaches the ordered ordinary image entries from the
// originating directory listing so ←/→ can step through adjacent images.
func (v *Viewer) SetImageSiblings(siblings []remote.Entry) {
	if v == nil || v.closed || v.kind != preview.KindImage || len(siblings) == 0 {
		return
	}
	idx := -1
	for i := range siblings {
		if siblings[i].Path == v.entry.Path {
			idx = i
			break
		}
	}
	if idx < 0 {
		return
	}
	v.imageSiblings = append([]remote.Entry(nil), siblings...)
	v.imageIndex = idx
	v.publishImageNav()
}

func (v *Viewer) publishImageNav() {
	if v.ImageNav == nil {
		return
	}
	total := len(v.imageSiblings)
	if total <= 1 || v.imageIndex < 0 || v.imageIndex >= total {
		v.ImageNav.Set(ViewerImageNav{})
		return
	}
	v.ImageNav.Set(ViewerImageNav{
		Index:   v.imageIndex,
		Total:   total,
		HasPrev: v.imageIndex > 0,
		HasNext: v.imageIndex < total-1,
	})
}

// StepImage navigates this image viewer to the sibling image at index+delta.
// If another live viewer already displays that path, that viewer is focused
// instead and true is returned.
func (v *Viewer) StepImage(delta int) bool {
	if v == nil || v.closed || v.kind != preview.KindImage || delta == 0 {
		return false
	}
	a := v.app
	if a.closed || a.Phase.Peek() != PhaseConnected {
		return false
	}
	nextIdx := v.imageIndex + delta
	if nextIdx < 0 || nextIdx >= len(v.imageSiblings) {
		return false
	}
	nextEntry := v.imageSiblings[nextIdx]
	if existing := a.viewerByPath[nextEntry.Path]; existing != nil && !existing.closed && existing != v {
		a.focusViewer(existing)
		return true
	}
	if a.viewerByPath[v.entry.Path] == v {
		delete(a.viewerByPath, v.entry.Path)
	}
	v.entry = nextEntry
	v.ordinary = isOrdinaryFile(nextEntry)
	v.imageIndex = nextIdx
	a.viewerByPath[nextEntry.Path] = v
	v.publishImageNav()
	v.reload(true)
	return true
}

// ReadImagePNG reads the remote image off the UI thread and encodes it as PNG
// bytes suitable for placing on the system clipboard. It respects the 64 MiB
// image preview ceiling and never caches the encoded copy on PreviewModel.
func (a *App) ReadImagePNG(ctx context.Context, entry remote.Entry) ([]byte, error) {
	if a == nil || a.closed || a.Phase.Peek() != PhaseConnected || a.sessionFS == nil {
		return nil, errors.New("当前未连接")
	}
	fs := a.sessionFS
	helper, _, haveHelper := a.imagePreviewHelper()
	data, _, err := a.readImagePNG(ctx, fs, helper, haveHelper, entry)
	return data, err
}

func (a *App) readImagePNG(ctx context.Context, fs remote.FS, helper thumbhelper.Session, haveHelper bool, entry remote.Entry) ([]byte, error, error) {
	if entry.Size < 0 || entry.Size > preview.ImageMaxBytes {
		return nil, nil, preview.ErrImageTooLarge
	}
	if fs == nil {
		return nil, nil, errors.New("当前未连接")
	}
	var fatalHelperErr error
	if haveHelper {
		if provider, ok := helper.(thumbhelper.ImagePreviewer); ok {
			out, err := provider.ImagePreview(ctx, thumbhelper.ImagePreviewRequest{
				Path:        entry.Path,
				Size:        uint64(entry.Size),
				ModTimeSecs: entry.ModTime.Unix(),
				MaxSide:     preview.ImageDisplayMaxSide,
			})
			if err != nil {
				if ctx.Err() != nil {
					return nil, nil, ctx.Err()
				}
				if thumbhelper.IsFatal(err) {
					fatalHelperErr = err
				}
			} else if out.Status == thumbhelper.StatusOK && len(out.Data) > 0 {
				switch out.Format {
				case thumbhelper.FormatPNG:
					return out.Data, nil, nil
				case thumbhelper.FormatJPEG:
					img, decErr := jpeg.Decode(bytes.NewReader(out.Data))
					out.Data = nil
					if decErr == nil && img != nil {
						var encoded bytes.Buffer
						encErr := png.Encode(&encoded, img)
						img = nil
						if encErr != nil {
							return nil, nil, encErr
						}
						a.scheduleMemoryTrim()
						return encoded.Bytes(), nil, nil
					}
				}
			}
		}
	}
	reader, err := fs.Open(ctx, entry.Path)
	if err != nil {
		return nil, fatalHelperErr, err
	}
	buf := make([]byte, entry.Size)
	err = readAtFull(ctx, reader, buf)
	_ = reader.Close()
	if err != nil {
		return nil, fatalHelperErr, err
	}
	decoded, err := preview.DecodeImageForDisplay(buf, preview.ImageDisplayMaxSide)
	buf = nil
	if err != nil {
		return nil, fatalHelperErr, err
	}
	if err := ctx.Err(); err != nil {
		return nil, fatalHelperErr, err
	}
	var out bytes.Buffer
	err = png.Encode(&out, decoded.Image)
	decoded = nil
	if err != nil {
		return nil, fatalHelperErr, err
	}
	a.scheduleMemoryTrim()
	return out.Bytes(), fatalHelperErr, nil
}

// CopyImageAsync fetches entry as PNG bytes on a background goroutine and
// delivers the result on the UI thread via done. It returns a cancel function
// that stops the read and suppresses done.
func (a *App) CopyImageAsync(entry remote.Entry, done func([]byte, error)) func() {
	if a == nil || a.closed || a.Phase.Peek() != PhaseConnected || a.sessionFS == nil {
		if done != nil {
			done(nil, errors.New("当前未连接"))
		}
		return func() {}
	}
	gen := a.gen
	fs := a.sessionFS
	helper, helperEpoch, haveHelper := a.imagePreviewHelper()
	var canceled atomic.Bool
	ctx, cancel := context.WithCancel(a.connCtx)
	stop := func() {
		canceled.Store(true)
		cancel()
	}
	a.background.Add(1)
	go func() {
		defer a.background.Done()
		defer cancel()
		data, fatalHelperErr, err := a.readImagePNG(ctx, fs, helper, haveHelper, entry)
		a.dispatch(func() {
			if a.closed || gen != a.gen {
				return
			}
			if fatalHelperErr != nil && a.Phase.Peek() == PhaseConnected {
				a.handleThumbnailFatal(helperEpoch, fatalHelperErr)
			}
			if canceled.Load() {
				return
			}
			if done != nil {
				done(data, err)
			}
		})
	}()
	return stop
}

// reload cancels any in-flight read, revokes the current video token and
// starts the preview for the viewer's entry. When announce is false and the
// viewer is still in its initial idle state, callers get the loading state
// before any window is opened.
func (v *Viewer) reload(announce bool) {
	v.reloadInternal(announce, false)
}

func (v *Viewer) reloadInternal(announce, refreshSize bool) {
	a := v.app
	if a.closed || v.closed {
		return
	}
	fs := a.sessionFS
	if a.Phase.Peek() != PhaseConnected || fs == nil {
		if announce {
			m := previewBase(v.entry, v.ordinary)
			m.Phase = PreviewError
			m.Kind = previewKindOf(v.kind)
			m.Message = "当前未连接，无法预览。"
			m.CanRetry = true
			v.Preview.Set(&m)
		}
		return
	}
	v.req++
	req := v.req
	if v.gate != nil {
		v.gate.invalidate()
		v.gate = nil
	}
	if v.cancel != nil {
		v.cancel()
		v.cancel = nil
	}
	if v.videoProbeCancel != nil {
		v.videoProbeCancel()
		v.videoProbeCancel = nil
	}
	if v.token != "" {
		a.stream.Revoke(v.token)
		v.token = ""
	}
	if v.VideoHint != nil {
		v.VideoHint.Set("")
	}
	gen := a.gen
	entry := v.entry
	ordinary := v.ordinary
	base := previewBase(entry, ordinary)
	kind := v.kind

	if kind == preview.KindOther {
		m := base
		m.Phase = PreviewUnsupported
		m.Kind = PreviewOther
		m.Message = "不支持预览此类型"
		v.Preview.Set(&m)
		a.logf("viewer unsupported id=%s path=%q", v.ID, entry.Path)
		return
	}
	if refreshSize {
		// Retry refreshes metadata off the UI thread before reading or
		// activating the video stream, so a file that changed size can
		// recover instead of failing forever against stale listing metadata.
		m := base
		m.Phase = PreviewLoading
		m.Kind = previewKindOf(kind)
		m.Message = "正在加载…"
		v.Preview.Set(&m)
		ctx, cancel := context.WithCancel(a.connCtx)
		v.cancel = cancel
		a.logf("viewer retry stat id=%s path=%q", v.ID, entry.Path)
		a.background.Add(1)
		go func() {
			defer a.background.Done()
			stat, err := fs.Stat(ctx, entry.Path)
			cancel()
			a.dispatch(func() {
				if a.closed || v.closed || gen != a.gen || req != v.req || a.Phase.Peek() != PhaseConnected {
					return
				}
				v.cancel = nil
				if err != nil {
					if errors.Is(err, context.Canceled) || remote.IsCanceled(err) {
						return
					}
					if remote.IsDisconnect(err) || errors.Is(err, context.DeadlineExceeded) {
						a.handleTransportError(gen, err)
						return
					}
					m := base
					m.Phase = PreviewError
					m.Kind = previewKindOf(kind)
					m.Message = previewReadMessage(err)
					m.CanRetry = true
					v.Preview.Set(&m)
					a.logf("viewer retry stat failed id=%s path=%q err=%v", v.ID, entry.Path, err)
					return
				}
				v.entry.Size = stat.Size
				v.entry.ModTime = stat.ModTime
				v.entry.Mode = stat.Mode
				v.reload(true)
			})
		}()
		return
	}
	if kind == preview.KindVideo {
		v.startVideo(fs)
		return
	}
	if kind == preview.KindAudio {
		v.startAudio(fs)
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
		v.Preview.Set(&m)
		a.logf("viewer image rejected (too large) id=%s path=%q size=%d", v.ID, entry.Path, entry.Size)
		return
	}
	v.Preview.Set(&m)

	ctx, cancel := context.WithCancel(a.connCtx)
	gate := &previewGate{}
	epoch := a.previewEpoch.Load()
	v.gate = gate
	v.cancel = cancel
	a.logf("viewer start id=%s path=%q kind=%s size=%d tail=%t", v.ID, entry.Path, kindName(kind), entry.Size, v.textTail)
	textTail := v.textTail
	var helper thumbhelper.Session
	var helperEpoch uint64
	if kind == preview.KindText && textTail {
		helper, helperEpoch, _ = a.streamReadHelper()
	} else {
		helper, helperEpoch = a.previewTaskHelper(kind)
	}
	a.background.Add(1)
	go func() {
		defer a.background.Done()
		result, err := a.runPreviewTaskWithOptions(ctx, gate, epoch, fs, entry, kind, helper, helperEpoch, textTail)
		cancel()
		a.dispatch(func() {
			if a.closed || v.closed || gen != a.gen || req != v.req || a.Phase.Peek() != PhaseConnected {
				return
			}
			v.cancel = nil
			v.gate = nil
			v.finish(kind, result, err)
		})
	}()
}

func (a *App) streamCacheKey(entry remote.Entry) string {
	return fmt.Sprintf("%d\x00%s\x00%d\x00%d", a.gen, entry.Path, entry.Size, entry.ModTime.UnixNano())
}

// startVideo registers a stream token for this viewer and publishes the ready
// video state. It serves both viewers resolved to video by extension and .ts
// candidates whose content preflight found binary data.
func (v *Viewer) startVideo(fs remote.FS) {
	a := v.app
	entry := v.entry
	if v.videoProbeCancel != nil {
		v.videoProbeCancel()
		v.videoProbeCancel = nil
	}
	base := previewBase(entry, v.ordinary)
	token, err := a.stream.ActivateCached(a.videoStreamFS(fs, entry), entry.Path, entry.Size, a.streamCacheKey(entry))
	if err != nil {
		m := base
		m.Phase = PreviewError
		m.Kind = PreviewVideo
		m.Message = "无法开始播放此视频。"
		m.CanRetry = true
		v.Preview.Set(&m)
		a.logf("viewer video activate failed id=%s path=%q err=%v", v.ID, entry.Path, err)
		return
	}
	v.token = token.ID
	m := base
	m.Phase = PreviewReady
	m.Kind = PreviewVideo
	m.VideoURL = token.URL
	m.Token = token.ID
	v.Preview.Set(&m)
	v.startVideoProbe(fs)
	a.logf("viewer video ready id=%s path=%q size=%d", v.ID, entry.Path, entry.Size)
}

// startAudio registers a stream token for this viewer and publishes the ready
// audio state without starting a video container probe.
func (v *Viewer) startAudio(fs remote.FS) {
	a := v.app
	entry := v.entry
	base := previewBase(entry, v.ordinary)
	token, err := a.stream.ActivateCached(a.videoStreamFS(fs, entry), entry.Path, entry.Size, a.streamCacheKey(entry))
	if err != nil {
		m := base
		m.Phase = PreviewError
		m.Kind = PreviewAudio
		m.Message = "无法开始播放此音频。"
		m.CanRetry = true
		v.Preview.Set(&m)
		a.logf("viewer audio activate failed id=%s path=%q err=%v", v.ID, entry.Path, err)
		return
	}
	v.token = token.ID
	m := base
	m.Phase = PreviewReady
	m.Kind = PreviewAudio
	m.AudioURL = token.URL
	m.Token = token.ID
	v.Preview.Set(&m)
	a.logf("viewer audio ready id=%s path=%q size=%d", v.ID, entry.Path, entry.Size)
}

// previewTaskSlots bounds how many preview reads, Markdown parses and image
// decodes run at once across the app, so a multi-selection preview cannot
// multiply the peak memory of one file by the number of selected files. The
// slot is released when runPreviewTask returns, before the result is applied
// on the UI thread, so background progress never depends on the UI dispatch
// queue. Keep at least 2: a canceled read that has not returned yet may still
// hold a slot while a retried or reopened viewer needs one.
const previewTaskSlots = 2

// previewGate is one preview task attempt's invalidation flag. Cancellation
// marks the gate invalid before it cancels contexts, because cancelling a
// shared parent cancels child contexts one at a time: a running task can wake
// and free a slot before its queued siblings are canceled. A queued task
// rechecks its gate and the app epoch after acquiring a slot, so once
// invalidation has begun it exits without starting I/O.
type previewGate struct {
	invalid atomic.Bool
}

func (g *previewGate) invalidate() {
	if g != nil {
		g.invalid.Store(true)
	}
}

func (g *previewGate) isValid() bool {
	return g == nil || !g.invalid.Load()
}

// invalidatePreviewWork advances the app preview epoch before a bulk
// cancellation cancels shared contexts. Tasks created before this point fail
// their post-slot epoch check and return without starting I/O; tasks created
// afterwards (a retry, a reopened viewer or work on a new connection) capture
// the new epoch and still run.
func (a *App) invalidatePreviewWork() {
	a.previewEpoch.Add(1)
}

// acquirePreviewSlot reserves one bounded preview work slot. It returns
// ok=false when ctx, the task's gate or the app epoch is already invalid once
// the slot is acquired, so queued work invalidated by a closed tab, a
// superseded activation, a batch cancellation, disconnect or shutdown exits
// without starting I/O. release must be called exactly once after a successful
// acquire.
func (a *App) acquirePreviewSlot(ctx context.Context, gate *previewGate, epoch uint64) (release func(), ok bool) {
	select {
	case a.previewSlots <- struct{}{}:
		if ctx.Err() != nil || !gate.isValid() || a.previewEpoch.Load() != epoch {
			<-a.previewSlots
			return nil, false
		}
		return func() { <-a.previewSlots }, true
	case <-ctx.Done():
		return nil, false
	}
}

func (a *App) runPreviewTaskWithHelper(ctx context.Context, gate *previewGate, epoch uint64, fs remote.FS, entry remote.Entry, kind preview.Kind, helper thumbhelper.Session, helperEpoch uint64) (*previewTaskResult, error) {
	return a.runPreviewTaskWithOptions(ctx, gate, epoch, fs, entry, kind, helper, helperEpoch, false)
}

func (a *App) runPreviewTaskWithOptions(ctx context.Context, gate *previewGate, epoch uint64, fs remote.FS, entry remote.Entry, kind preview.Kind, helper thumbhelper.Session, helperEpoch uint64, textTail bool) (*previewTaskResult, error) {
	release, ok := a.acquirePreviewSlot(ctx, gate, epoch)
	if !ok {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return nil, context.Canceled
	}
	defer release()

	if kind == preview.KindImage && entry.Size > preview.ImageMaxBytes {
		return nil, preview.ErrImageTooLarge
	}
	if kind == preview.KindImage && helper != nil {
		if res, fallback, fatal, err := previewImageViaHelper(ctx, helper, entry, helperEpoch); !fallback {
			if err == nil && res != nil && (entry.Size >= 4<<20 || int64(res.imageWidth)*int64(res.imageHeight) >= 4_000_000) {
				a.scheduleMemoryTrim()
			}
			return res, err
		} else {
			// Fall through to the existing pure-SFTP path. The fatal helper
			// error, if any, is attached to the result so the UI thread can
			// close only the companion helper session after this fallback read.
			helperFatal := fatal
			sfResult, sfErr := a.runImageSftp(ctx, fs, entry)
			if sfResult == nil {
				sfResult = &previewTaskResult{}
			}
			sfResult.helperFatal = helperFatal
			sfResult.helperEpoch = helperEpoch
			return sfResult, sfErr
		}
	}
	var carryFatal error
	var carryEpoch uint64
	if kind == preview.KindText && !textTail && helper != nil {
		if res, fallback, fatal, err := previewTextViaHelper(ctx, helper, entry, helperEpoch); !fallback {
			return res, err
		} else if fatal != nil {
			carryFatal = fatal
			carryEpoch = helperEpoch
		}
	}
	if kind == preview.KindText && textTail && entry.Size > preview.TextLimit && helper != nil {
		if res, fallback, fatal, err := previewTextTailViaHelper(ctx, helper, entry, helperEpoch); !fallback {
			return res, err
		} else if fatal != nil {
			carryFatal = fatal
			carryEpoch = helperEpoch
		}
	}
	carryResult := func(err error) (*previewTaskResult, error) {
		if carryFatal == nil {
			return nil, err
		}
		return &previewTaskResult{helperFatal: carryFatal, helperEpoch: carryEpoch}, err
	}
	reader, err := fs.Open(ctx, entry.Path)
	if err != nil {
		return carryResult(err)
	}
	if kind == preview.KindImage {
		return a.runImageSftpOpened(ctx, reader, entry)
	}
	defer reader.Close()

	var text preview.TextResult
	if textTail {
		text, err = preview.ReadTextTail(reader, entry.Size)
	} else {
		text, err = preview.ReadText(reader, entry.Size)
	}
	if err != nil {
		return carryResult(err)
	}
	result := &previewTaskResult{text: text, helperFatal: carryFatal, helperEpoch: carryEpoch}
	if !text.Binary && !text.Empty && preview.IsMarkdown(entry.Name) {
		if err := ctx.Err(); err != nil {
			return carryResult(err)
		}
		// ParseMarkdown is pure and returns an immutable value; doing it here
		// keeps large Markdown documents off the UI thread.
		parsed := richtext.ParseMarkdown(text.Text)
		if err := ctx.Err(); err != nil {
			return carryResult(err)
		}
		result.markdown = &parsed
	}
	return result, nil
}

func (a *App) runImageSftp(ctx context.Context, fs remote.FS, entry remote.Entry) (*previewTaskResult, error) {
	reader, err := fs.Open(ctx, entry.Path)
	if err != nil {
		return nil, err
	}
	return a.runImageSftpOpened(ctx, reader, entry)
}

func (a *App) runImageSftpOpened(ctx context.Context, reader remote.Reader, entry remote.Entry) (*previewTaskResult, error) {
	readerClosed := false
	defer func() {
		if !readerClosed {
			_ = reader.Close()
		}
	}()
	if entry.Size < 0 {
		return nil, errors.New("invalid image size")
	}
	buf := make([]byte, entry.Size)
	if err := readAtFull(ctx, reader, buf); err != nil {
		return nil, err
	}
	// Release the remote handle before CPU-bound decode/downscale work.
	readerClosed = true
	_ = reader.Close()
	decoded, err := preview.DecodeImageForDisplay(buf, preview.ImageDisplayMaxSide)
	buf = nil
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	imgW, imgH, display := decoded.Width, decoded.Height, decoded.Image
	decoded = nil
	// Bitmap conversion is CPU-bound; doing it here keeps it off the UI
	// thread. finish only publishes the prepared bitmap.
	bitmap := ui.NewBitmap(display)
	display = nil
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if entry.Size >= 4<<20 || int64(imgW)*int64(imgH) >= 4_000_000 {
		a.scheduleMemoryTrim()
	}
	return &previewTaskResult{
		bitmap:      bitmap,
		imageWidth:  imgW,
		imageHeight: imgH,
	}, nil
}

// readAtFullChunk bounds how much of buf each ReadAt asks for. Large image
// buffers are read in 4 MiB pieces so the per-call scratch owned by an
// io.ReaderAt implementation (sftpfs allocates one the size of p for every
// ReadAt) stays bounded by the chunk instead of the whole buffer.
const readAtFullChunk = 4 << 20

func readAtFull(ctx context.Context, r io.ReaderAt, buf []byte) error {
	offset := int64(0)
	for len(buf) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		chunk := buf
		if len(chunk) > readAtFullChunk {
			chunk = chunk[:readAtFullChunk]
		}
		n, err := r.ReadAt(chunk, offset)
		if n < 0 || n > len(chunk) {
			return fmt.Errorf("preview: ReadAt returned invalid byte count %d for buffer length %d", n, len(chunk))
		}
		if n > 0 {
			offset += int64(n)
			buf = buf[n:]
		}
		if err != nil {
			// Only a bare io.EOF is the normal end of the file. A classified
			// remote error can wrap io.EOF (connection lost) and must reach
			// finish so disconnects are not shown as a generic truncation.
			if err == io.EOF && len(buf) == 0 {
				return nil
			}
			if err == io.EOF {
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

func (v *Viewer) finish(kind preview.Kind, result *previewTaskResult, err error) {
	a := v.app
	entry := v.entry
	ordinary := v.ordinary
	if result != nil && result.helperFatal != nil {
		a.handleThumbnailFatal(result.helperEpoch, result.helperFatal)
		result.helperFatal = nil
	}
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
			v.Preview.Set(&m)
		} else {
			m := base
			m.Phase = PreviewError
			m.Kind = previewKindOf(kind)
			m.Message = previewReadMessage(err)
			m.CanRetry = true
			v.Preview.Set(&m)
		}
		a.logf("viewer failed id=%s path=%q kind=%s err=%v", v.ID, entry.Path, kindName(kind), err)
		return
	}
	if result == nil {
		return
	}
	base := previewBase(entry, ordinary)
	if kind == preview.KindImage {
		if result.bitmap == nil {
			m := base
			m.Phase = PreviewError
			m.Kind = PreviewImage
			m.Message = preview.ImageFriendlyError(preview.ErrInvalidImage)
			v.Preview.Set(&m)
			return
		}
		m := base
		m.Phase = PreviewReady
		m.Kind = PreviewImage
		m.Image = result.bitmap
		m.ImageWidth = result.imageWidth
		m.ImageHeight = result.imageHeight
		v.Preview.Set(&m)
		a.logf("viewer ready id=%s path=%q kind=image %dx%d", v.ID, entry.Path, result.imageWidth, result.imageHeight)
		return
	}

	text := result.text
	if text.Binary {
		if preview.IsAmbiguousVideoExt(entry.Name) {
			// A .ts candidate whose content is binary is an MPEG-TS video.
			// The first open resolves this in the probe; this promotion also
			// covers a text viewer whose Retry read found binary content.
			if fs := a.sessionFS; fs != nil && a.Phase.Peek() == PhaseConnected {
				v.kind = preview.KindVideo
				v.startVideo(fs)
				return
			}
		}
		m := base
		m.Phase = PreviewUnsupported
		m.Kind = PreviewOther
		m.Message = "不支持预览此类型"
		v.Preview.Set(&m)
		a.logf("viewer binary id=%s path=%q", v.ID, entry.Path)
		return
	}
	if text.Empty {
		m := base
		m.Phase = PreviewReady
		m.Kind = PreviewText
		m.Markdown = preview.IsMarkdown(entry.Name)
		m.Empty = true
		m.Message = "空文件"
		v.Preview.Set(&m)
		a.logf("viewer empty id=%s path=%q", v.ID, entry.Path)
		return
	}
	m := base
	m.Phase = PreviewReady
	m.Kind = PreviewText
	m.Text = text.Text
	m.Markdown = preview.IsMarkdown(entry.Name)
	if m.Markdown {
		m.MarkdownText = result.markdown
	}
	m.Truncated = text.Truncated
	m.TextTail = v.textTail && text.Truncated
	v.Preview.Set(&m)
	a.logf("viewer ready id=%s path=%q kind=text bytes=%d truncated=%t tail=%t markdown=%t", v.ID, entry.Path, len(text.Text), text.Truncated, m.TextTail, m.Markdown)
}

func previewTextTailViaHelper(ctx context.Context, sess thumbhelper.Session, entry remote.Entry, epoch uint64) (*previewTaskResult, bool, error, error) {
	if _, ok := sess.(thumbhelper.StreamReader); !ok {
		return nil, true, nil, nil
	}
	if !helperHasCapability(sess, thumbhelper.CapStreamRead) {
		return nil, true, nil, nil
	}
	if entry.Size <= preview.TextLimit {
		return nil, true, nil, nil
	}
	// Sniff prefix for binary check first.
	sniff := make([]byte, 0, preview.TextSniffBytes)
	_, _, err := copyHelperStream(ctx, sess, thumbhelper.StreamReadRequest{
		Path: entry.Path, Size: uint64(entry.Size), ModTimeSecs: entry.ModTime.Unix(),
		Offset: 0, Length: preview.TextSniffBytes, AdaptiveCompression: false,
	}, func(chunk []byte) error {
		if rem := preview.TextSniffBytes - len(sniff); rem > 0 {
			if len(chunk) > rem {
				chunk = chunk[:rem]
			}
			sniff = append(sniff, chunk...)
		}
		return nil
	})
	if err != nil {
		if ctx.Err() != nil {
			return nil, false, nil, ctx.Err()
		}
		if thumbhelper.IsFatal(err) {
			return nil, true, err, nil
		}
		return nil, true, nil, nil
	}
	if len(sniff) == 0 {
		return nil, true, nil, nil
	}
	if preview.LooksBinary(sniff) {
		return &previewTaskResult{text: preview.TextResult{Binary: true, BytesRead: int64(len(sniff))}}, false, nil, nil
	}
	start := uint64(entry.Size - preview.TextLimit)
	raw := make([]byte, 0, preview.TextLimit)
	_, _, err = copyHelperStream(ctx, sess, thumbhelper.StreamReadRequest{
		Path: entry.Path, Size: uint64(entry.Size), ModTimeSecs: entry.ModTime.Unix(),
		Offset: start, Length: preview.TextLimit, AdaptiveCompression: true,
	}, func(chunk []byte) error {
		if rem := preview.TextLimit - len(raw); rem > 0 {
			if len(chunk) > rem {
				chunk = chunk[:rem]
			}
			raw = append(raw, chunk...)
		}
		return nil
	})
	if err != nil {
		if ctx.Err() != nil {
			return nil, false, nil, ctx.Err()
		}
		if thumbhelper.IsFatal(err) {
			return nil, true, err, nil
		}
		return nil, true, nil, nil
	}
	if len(raw) < preview.TextLimit {
		return nil, true, nil, nil
	}
	bytesRead := int64(len(raw))
	trim := 0
	for trim < len(raw) && trim < 3 && !utf8.RuneStart(raw[trim]) {
		trim++
	}
	if trim > 0 {
		raw = raw[trim:]
	}
	if !utf8.Valid(raw) {
		raw = bytes.ToValidUTF8(raw, []byte("\uFFFD"))
	}
	res := &previewTaskResult{text: preview.TextResult{
		Text: string(raw), Truncated: true, BytesRead: bytesRead,
	}}
	if preview.IsMarkdown(entry.Name) {
		if err := ctx.Err(); err != nil {
			return nil, false, nil, err
		}
		parsed := richtext.ParseMarkdown(res.text.Text)
		if err := ctx.Err(); err != nil {
			return nil, false, nil, err
		}
		res.markdown = &parsed
	}
	return res, false, nil, nil
}

// PlaybackFailed is called when the system video or audio player reports an
// error for this viewer's current stream token. A stale or foreign token is
// ignored.
func (v *Viewer) PlaybackFailed(token string, err error) {
	if v == nil || v.closed {
		return
	}
	a := v.app
	if a.closed || token == "" || token != v.token || a.Phase.Peek() != PhaseConnected {
		return
	}
	current := v.Preview.Peek()
	if current == nil || (current.Kind != PreviewVideo && current.Kind != PreviewAudio) {
		return
	}
	kind := current.Kind
	v.req++
	a.stream.Revoke(token)
	v.token = ""
	m := previewBase(v.entry, v.ordinary)
	m.Phase = PreviewError
	m.Kind = kind
	if kind == PreviewAudio {
		m.Message = "无法播放此音频（可能不支持该格式或缺少系统解码器）"
		a.logf("audio playback failed viewer=%s path=%q err=%v", v.ID, v.entry.Path, err)
	} else {
		m.Message = "无法播放此视频（可能缺少系统解码器）"
		a.logf("video playback failed viewer=%s path=%q err=%v", v.ID, v.entry.Path, err)
	}
	m.CanRetry = false
	m.CanDownload = v.ordinary
	v.Preview.Set(&m)
}
