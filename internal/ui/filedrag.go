package ui

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"sync/atomic"

	mygo "github.com/egoist/mygo"
	"github.com/egoist/mygo/transfer"
	mgo "github.com/egoist/mygo/ui"

	"linux-file-look/internal/app"
	"linux-file-look/internal/remote"
)

// dragHandleStartDistance is strictly smaller than MyGo's Table.DragSelect
// activation slop (dragSlop = 3 DIPs) so dragging from the file icon+name
// handle always wins over row range-selection even on smooth 1px movements.
const dragHandleStartDistance float32 = 2.5

// fileDragController coordinates dragging remote files out of one browser
// window to Windows Explorer, the desktop, or other apps.
//
// Hybrid model:
//   - If every dragged ordinary file already has a completed local staged copy
//     in App's session cache, DragDataFrom returns transfer.FileData(paths...)
//     (CF_HDROP) immediately — compatible with Explorer and third-party apps.
//   - Otherwise on Windows, DragDataFrom returns empty data so MyGo's
//     immediate drag exits fast, and a native OLE virtual-file drag
//     (CFSTR_FILEDESCRIPTORW + async MTA IStream CFSTR_FILECONTENTS) launches
//     on the next main-thread turn with zero staging delay and one gesture.
//   - Ctrl+C / "复制文件" stages ordinary files with cancelable progress in
//     the status bar, writes CF_HDROP to the system clipboard, and exposes a
//     draggable status-bar chip for third-party apps that require local paths.
type fileDragController struct {
	a      *app.App
	win    *app.BrowserWindow
	native *mygo.Window

	seq uint64
	// immediate holds one record per drag started by MyGo's DragDataFrom for
	// this controller, in start order. MyGo's Done callback is fixed on the
	// element, so it pops the oldest record; each record decides on its own
	// whether that immediate drag carried data or was an empty placeholder.
	immediate []*dragAttempt
	// virtual tracks active virtual-file drags keyed by seq.
	virtual map[uint64]*dragAttempt
	// gridHold preserves a GridView multi-selection across PointerPress when
	// dragging an already-selected item (MyGo's GridView only holds selection
	// automatically when Reorder is enabled).
	gridHold *gridSelectionHold
	closed   bool
}

type gridSelectionHold struct {
	tab  *app.BrowserTab
	path string
	keys []string
}

// dragAttempt is one native drag started for a drag gesture. It counts as an
// app-local file drag until its Done callback (or close) finishes it, so
// drag-over handlers can tell this app's own drag-out from an external drop.
type dragAttempt struct {
	a        *app.App
	seq      uint64
	empty    bool // an immediate placeholder drag while virtual drag starts
	counted  bool
	finished bool
}

// appFileDrags tracks live drag-out attempts per App. A drag started in one
// browser window is still this app's own drag while the pointer passes over
// another of its windows.
var appFileDrags sync.Map // *app.App -> *atomic.Int32

func startDragAttempt(a *app.App, seq uint64) *dragAttempt {
	rec := &dragAttempt{a: a, seq: seq}
	if a != nil {
		counter, _ := appFileDrags.LoadOrStore(a, new(atomic.Int32))
		counter.(*atomic.Int32).Add(1)
		rec.counted = true
	}
	return rec
}

func (r *dragAttempt) finish() {
	if r == nil || r.finished {
		return
	}
	r.finished = true
	if r.counted && r.a != nil {
		if counter, ok := appFileDrags.Load(r.a); ok {
			if n := counter.(*atomic.Int32).Add(-1); n <= 0 {
				appFileDrags.CompareAndDelete(r.a, counter)
			}
		}
	}
}

// appFileDragActive reports whether this app currently has a drag-out in
// flight. MyGo does not list paths for an in-process drag before the drop, so
// this is how a window recognizes its own staged drag hovering over it.
func appFileDragActive(a *app.App) bool {
	if a == nil {
		return false
	}
	if counter, ok := appFileDrags.Load(a); ok {
		return counter.(*atomic.Int32).Load() > 0
	}
	return false
}

// leftMouseButtonDown reports whether the primary mouse button is still held
// right when a virtual drag launches. Tests replace it.
var leftMouseButtonDown = leftMouseButtonHeld

// writeClipboardFiles writes local staged file paths to the system clipboard
// as a file list (CF_HDROP). Tests replace it.
var writeClipboardFiles = mygo.Clipboard.WriteFiles

// startFallbackVirtualDrag starts a virtual-file drag when the controller has
// no native window (ui.Tester) or on non-Windows builds. Tests replace it.
var startFallbackVirtualDrag func(win *app.BrowserWindow, batch *app.DragStreamBatch, done func(error))

func newFileDragController(a *app.App, win *app.BrowserWindow, native *mygo.Window) *fileDragController {
	return &fileDragController{a: a, win: win, native: native}
}

func (d *fileDragController) close() {
	if d == nil {
		return
	}
	d.closed = true
	d.gridHold = nil
	d.seq++
	for _, rec := range d.immediate {
		rec.finish()
	}
	d.immediate = nil
	for seq, rec := range d.virtual {
		rec.finish()
		delete(d.virtual, seq)
	}
}

// attachGridSelectionGuard wraps a GridView cell's pointer handler so
// pressing one item inside a multi-selection keeps the entire selection alive
// for dragging. A plain click (release without drag) collapses the selection
// to that single item, matching Explorer and Finder.
func (d *fileDragController) attachGridSelectionGuard(tab *app.BrowserTab, entry remote.Entry, el mgo.Element) {
	if d == nil || tab == nil {
		return
	}
	el.OnPointer(func(ev mgo.PointerEvent) {
		switch ev.Kind {
		case mgo.PointerPress:
			if ev.Button != 0 {
				return
			}
			d.gridHold = nil
			if ev.Mods != 0 || ev.Clicks != 1 || tab.Closed() {
				return
			}
			if tab.Selected.PeekLen() <= 1 || !tab.Selected.PeekHas(entry.Path) {
				return
			}
			keys := slices.Clone(tab.Selected.PeekKeys())
			hold := &gridSelectionHold{tab: tab, path: entry.Path, keys: keys}
			d.gridHold = hold
			c := mgo.Current()
			c.Post(func() {
				if d.closed || d.gridHold != hold || tab.Closed() {
					return
				}
				tab.Selected.Replace(keys...)
			})
		case mgo.PointerCancel:
			// dragger.move cancels the press right before calling DragDataFrom;
			// restore immediately so dragOutEntries sees the full selection.
			if hold := d.gridHold; hold != nil && hold.tab == tab && hold.path == entry.Path {
				d.gridHold = nil
				if !tab.Closed() {
					tab.Selected.Replace(hold.keys...)
				}
			}
		case mgo.PointerRelease:
			if ev.Button == 2 && entry.IsDir && d.win != nil && d.a.Phase.Peek() == app.PhaseConnected {
				d.win.OpenTabAt(entry.Path)
				return
			}
			if ev.Button != 0 {
				return
			}
			if hold := d.gridHold; hold != nil && hold.tab == tab && hold.path == entry.Path {
				d.gridHold = nil
				if !tab.Closed() {
					tab.Selected.Replace(entry.Path)
				}
			}
		}
	})
}

// dragDataFor returns the DragDataFrom callback for entry's drag handle. It
// runs on the main thread when the pointer drags past dragHandleStartDistance.
func (d *fileDragController) dragDataFor(tab *app.BrowserTab, entry remote.Entry) func() transfer.Data {
	return func() transfer.Data {
		return d.begin(tab, entry)
	}
}

func (d *fileDragController) begin(tab *app.BrowserTab, entry remote.Entry) transfer.Data {
	if d == nil || d.closed {
		return transfer.Data{}
	}
	d.seq++
	seq := d.seq
	rec := startDragAttempt(d.a, seq)
	d.immediate = append(d.immediate, rec)
	if tab == nil || tab.Closed() {
		rec.empty = true
		return transfer.Data{}
	}
	entries, skipped := dragOutEntries(tab, entry)
	if len(entries) == 0 {
		rec.empty = true
		return transfer.Data{}
	}
	if skipped > 0 {
		d.a.Notify(app.NoticeInfo,
			fmt.Sprintf("已忽略 %d 个文件夹或非常规项", skipped),
			fmt.Sprintf("仅拖出 %d 个普通文件", len(entries)))
	}

	// Fast path: if every selected file is already staged locally, hand out
	// real CF_HDROP paths immediately so Explorer and third-party apps work.
	if cached, ok := d.a.CachedDragOut(entries); ok {
		data, derr := transfer.FileData(dragOutPaths(cached)...)
		if derr == nil {
			return data
		}
		rec.empty = true
		d.a.Notify(app.NoticeWarning, "无法拖出文件", derr.Error())
		return transfer.Data{}
	}

	// Primary path: launch a zero-latency Windows OLE virtual file drag on the
	// next main-thread turn so the user drags once with native progress UI.
	batch, err := d.a.PrepareDragStream(entries)
	if err != nil {
		rec.empty = true
		if !remote.IsCanceled(err) && !errors.Is(err, context.Canceled) {
			d.a.Notify(app.NoticeWarning, "无法拖出文件", remote.Friendly(err))
		}
		return transfer.Data{}
	}
	rec.empty = true
	vrec := startDragAttempt(d.a, seq)
	if d.virtual == nil {
		d.virtual = map[uint64]*dragAttempt{}
	}
	d.virtual[seq] = vrec

	finishVirtual := func(dragErr error) {
		if existing := d.virtual[seq]; existing != nil {
			delete(d.virtual, seq)
			existing.finish()
		} else {
			vrec.finish()
		}
		if dragErr != nil && !d.closed && !remote.IsCanceled(dragErr) && !errors.Is(dragErr, context.Canceled) {
			d.a.Notify(app.NoticeWarning, "无法拖出文件", remote.Friendly(dragErr))
		}
	}

	post := mgo.Current().Post
	post(func() {
		if d.closed {
			finishVirtual(nil)
			return
		}
		switch {
		case d.native != nil && virtualDragSupported():
			startNativeVirtualFileDrag(batch, finishVirtual)
		case startFallbackVirtualDrag != nil:
			startFallbackVirtualDrag(d.win, batch, finishVirtual)
		default:
			finishVirtual(errors.New("当前平台不支持原生虚拟文件拖出，请使用 Ctrl+C 复制文件"))
		}
	})
	return transfer.Data{}
}

// immediateDone is the DragOptions.Done callback of the element drag sources.
// It only ever completes an immediate drag started by MyGo's DragDataFrom;
// virtual file drags track completion through their own seq-bound callback.
func (d *fileDragController) immediateDone(result transfer.Result) {
	if d == nil || len(d.immediate) == 0 {
		return
	}
	rec := d.immediate[0]
	d.immediate[0] = nil
	if len(d.immediate) == 1 {
		d.immediate = d.immediate[:0]
	} else {
		d.immediate = d.immediate[1:]
	}
	rec.finish()
	if d.closed || rec.empty {
		return
	}
	if result.Err != nil {
		d.a.Notify(app.NoticeWarning, "无法拖出文件", result.Err.Error())
	}
}

// dragOutEntries returns the ordinary files a drag from entry carries and the
// number of non-ordinary items skipped from a multi-selection.
func dragOutEntries(tab *app.BrowserTab, entry remote.Entry) ([]remote.Entry, int) {
	if !app.IsOrdinaryFile(entry) {
		return nil, 0
	}
	keys := tab.Selected.PeekKeys()
	if len(keys) <= 1 {
		return []remote.Entry{entry}, 0
	}
	selected := make(map[string]struct{}, len(keys))
	for _, k := range keys {
		selected[k] = struct{}{}
	}
	if _, ok := selected[entry.Path]; !ok {
		return []remote.Entry{entry}, 0
	}
	var out []remote.Entry
	skipped := 0
	entries := tab.Entries.Peek()
	for i := range entries {
		if _, ok := selected[entries[i].Path]; !ok {
			continue
		}
		if app.IsOrdinaryFile(entries[i]) {
			out = append(out, entries[i])
		} else {
			skipped++
		}
	}
	if len(out) == 0 {
		return []remote.Entry{entry}, skipped
	}
	return out, skipped
}

// copyCandidates resolves ordinary files for Ctrl+C / "复制文件".
func copyCandidates(tab *app.BrowserTab, target *remote.Entry) ([]remote.Entry, int) {
	if tab == nil {
		return nil, 0
	}
	keys := tab.Selected.PeekKeys()
	if target != nil && (len(keys) <= 1 || !tab.Selected.PeekHas(target.Path)) {
		if app.IsOrdinaryFile(*target) {
			return []remote.Entry{*target}, 0
		}
		return nil, 1
	}
	if len(keys) == 0 {
		return nil, 0
	}
	selected := make(map[string]struct{}, len(keys))
	for _, k := range keys {
		selected[k] = struct{}{}
	}
	var out []remote.Entry
	skipped := 0
	entries := tab.Entries.Peek()
	for i := range entries {
		if _, ok := selected[entries[i].Path]; !ok {
			continue
		}
		if app.IsOrdinaryFile(entries[i]) {
			out = append(out, entries[i])
		} else {
			skipped++
		}
	}
	return out, skipped
}

// copySelectedFiles stages the selected ordinary files locally with progress
// and a cancel button in the status bar, then writes CF_HDROP to the system
// clipboard so they can be pasted or dragged into third-party apps.
func copySelectedFiles(a *app.App, tab *app.BrowserTab, target *remote.Entry) {
	if a == nil || tab == nil || a.Phase.Peek() != app.PhaseConnected || tab.NavPhase.Peek() != app.NavReady {
		return
	}
	entries, skipped := copyCandidates(tab, target)
	if len(entries) == 0 {
		if skipped > 0 {
			a.Notify(app.NoticeInfo, "仅支持复制普通文件", "文件夹或符号链接无法复制到剪贴板")
		}
		return
	}
	if skipped > 0 {
		a.Notify(app.NoticeInfo,
			fmt.Sprintf("已忽略 %d 个文件夹或非常规项", skipped),
			fmt.Sprintf("正在复制 %d 个普通文件", len(entries)))
	}
	err := a.StartCopyFiles(entries, func(files []app.DragOutFile, err error) {
		if err != nil {
			if !remote.IsCanceled(err) && !errors.Is(err, context.Canceled) {
				a.Notify(app.NoticeWarning, "复制文件失败", remote.Friendly(err))
			}
			return
		}
		paths := dragOutPaths(files)
		if len(paths) == 0 {
			return
		}
		if werr := writeClipboardFiles(paths...); werr != nil {
			a.Notify(app.NoticeWarning, "无法写入剪贴板", werr.Error())
			return
		}
		title := fmt.Sprintf("已复制 %d 个文件", len(paths))
		if len(paths) == 1 {
			title = "已复制 " + files[0].Entry.Name
		}
		a.Notify(app.NoticeSuccess, title, "可粘贴到资源管理器或其他应用，也可从底部卡片拖出")
	})
	if err != nil && !remote.IsCanceled(err) && !errors.Is(err, context.Canceled) {
		a.Notify(app.NoticeWarning, "复制文件失败", remote.Friendly(err))
	}
}

// dragCopyChipOptions builds DragDataFrom callbacks for the status-bar ready
// chip while tracking appFileDrags so dragging it over our own window never
// triggers the upload overlay.
func dragCopyChipOptions(a *app.App) (func() transfer.Data, transfer.DragOptions) {
	var attempts []*dragAttempt
	var seq uint64
	dataFn := func() transfer.Data {
		dc := a.DragCopy.Peek()
		if dc == nil || !dc.Ready || len(dc.Files) == 0 {
			return transfer.Data{}
		}
		seq++
		rec := startDragAttempt(a, seq)
		attempts = append(attempts, rec)
		data, err := transfer.FileData(dragOutPaths(dc.Files)...)
		if err != nil {
			rec.empty = true
			a.Notify(app.NoticeWarning, "无法拖出文件", err.Error())
			return transfer.Data{}
		}
		return data
	}
	opts := transfer.DragOptions{
		Operations: transfer.Copy,
		Done: func(result transfer.Result) {
			if len(attempts) == 0 {
				return
			}
			rec := attempts[0]
			attempts = attempts[1:]
			rec.finish()
			if !rec.empty && result.Err != nil {
				a.Notify(app.NoticeWarning, "无法拖出文件", result.Err.Error())
			}
		},
	}
	return dataFn, opts
}

func dragOutPaths(files []app.DragOutFile) []string {
	out := make([]string, 0, len(files))
	for _, f := range files {
		if f.LocalPath != "" {
			out = append(out, f.LocalPath)
		}
	}
	return out
}
