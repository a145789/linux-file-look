package ui

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"

	mygo "github.com/egoist/mygo"
	"github.com/egoist/mygo/transfer"

	"linux-file-look/internal/app"
	"linux-file-look/internal/remote"
)

// fileDragController coordinates dragging remote files out of one browser
// window to Windows Explorer or the desktop. The file icon and file name
// of an ordinary file row are the drag handles; the rest of the row (the
// blank space after a short name and the other columns) keeps the table's
// drag-select behavior so pressing and sliding over rows selects a range.
//
// The system drag source only understands local paths (CF_HDROP), so the
// chosen remote files are first staged into a private local temp directory
// by the app. When they are already staged the drag starts immediately;
// otherwise the empty immediate drag fails fast, staging runs in the
// background and the native drag starts under the still-held button once the
// copies are ready.
type fileDragController struct {
	a      *app.App
	win    *app.BrowserWindow
	native *mygo.Window

	seq     uint64
	pending *pendingFileDrag
	// immediate holds one record per drag started by MyGo's DragDataFrom for
	// this controller, in start order. MyGo's Done callback is fixed on the
	// element, so it pops the oldest record; each record decides on its own
	// whether that immediate drag carried data or was an empty placeholder.
	immediate []*dragAttempt
	// staged holds the real native drags started after background staging,
	// each with its own Done closure bound to its seq.
	staged map[uint64]*dragAttempt
	closed bool
}

type pendingFileDrag struct {
	seq     uint64
	started bool
}

// dragAttempt is one native drag started for a drag gesture. It counts as an
// app-local file drag until its Done callback (or close) finishes it, so
// drag-over handlers can tell this app's own drag-out from an external drop.
type dragAttempt struct {
	a        *app.App
	seq      uint64
	empty    bool // an immediate placeholder drag with no data while staging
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
// when staged files become ready. Tests replace it.
var leftMouseButtonDown = leftMouseButtonHeld

// startFallbackDataDrag starts a native data drag when the controller has no
// native window (ui.Tester). Production always has a native window and uses
// Window.StartDataDrag; tests replace this hook to observe the async start.
var startFallbackDataDrag func(win *app.BrowserWindow, data transfer.Data, options transfer.DragOptions) error

func newFileDragController(a *app.App, win *app.BrowserWindow, native *mygo.Window) *fileDragController {
	return &fileDragController{a: a, win: win, native: native}
}

func (d *fileDragController) close() {
	if d == nil {
		return
	}
	d.closed = true
	d.pending = nil
	d.seq++
	for _, rec := range d.immediate {
		rec.finish()
	}
	d.immediate = nil
	for seq, rec := range d.staged {
		rec.finish()
		delete(d.staged, seq)
	}
}

// dragDataFor returns the DragDataFrom callback for the icon and name of
// entry's row. It runs on the main thread when the pointer drags past the
// threshold.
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
	entries := dragOutEntries(tab, entry)
	if len(entries) == 0 {
		rec.empty = true
		return transfer.Data{}
	}
	d.pending = nil
	files, err, pending := d.a.EnsureDragOut(entries, func(files []app.DragOutFile, err error) {
		d.stagingReady(seq, files, err)
	})
	if err != nil {
		rec.empty = true
		if !remote.IsCanceled(err) && !errors.Is(err, context.Canceled) {
			d.a.Notify(app.NoticeWarning, "无法拖出文件", remote.Friendly(err))
		}
		return transfer.Data{}
	}
	if pending {
		d.pending = &pendingFileDrag{seq: seq}
		rec.empty = true
		// No representations: the immediate system drag fails fast and Done
		// ignores that error; stagingReady starts the real drag later.
		return transfer.Data{}
	}
	data, derr := transfer.FileData(dragOutPaths(files)...)
	if derr != nil {
		rec.empty = true
		d.a.Notify(app.NoticeWarning, "无法拖出文件", derr.Error())
		return transfer.Data{}
	}
	return data
}

// stagingReady runs on the UI thread after the background staging request
// finishes.
func (d *fileDragController) stagingReady(seq uint64, files []app.DragOutFile, err error) {
	if d.closed || d.pending == nil || d.pending.seq != seq {
		return
	}
	if err != nil {
		d.pending = nil
		if !remote.IsCanceled(err) && !errors.Is(err, context.Canceled) {
			d.a.Notify(app.NoticeWarning, "无法拖出文件", remote.Friendly(err))
		}
		return
	}
	if !leftMouseButtonDown() {
		d.pending = nil
		d.a.Notify(app.NoticeInfo, "文件已准备好", "再次按住文件名或图标拖到资源管理器或桌面即可复制")
		return
	}
	data, derr := transfer.FileData(dragOutPaths(files)...)
	if derr != nil {
		d.pending = nil
		d.a.Notify(app.NoticeWarning, "无法拖出文件", derr.Error())
		return
	}
	d.pending.started = true
	rec := startDragAttempt(d.a, seq)
	if d.staged == nil {
		d.staged = map[uint64]*dragAttempt{}
	}
	d.staged[seq] = rec
	if serr := d.startNativeDrag(seq, data); serr != nil {
		// MyGo does not run Done for an immediate validation error. Only undo
		// our own record; a Done that already ran removed it.
		if _, ok := d.staged[seq]; ok {
			delete(d.staged, seq)
			rec.finish()
			d.pending = nil
			d.a.Notify(app.NoticeWarning, "无法拖出文件", serr.Error())
		}
	}
}

// startNativeDrag starts the real native drag once staging is ready. The Done
// closure belongs to this drag attempt only (bound to seq), so a late Done
// from an empty placeholder drag can never be mistaken for this drag's end.
func (d *fileDragController) startNativeDrag(seq uint64, data transfer.Data) error {
	opts := transfer.DragOptions{
		Operations: transfer.Copy,
		Done: func(result transfer.Result) {
			d.stagedDone(seq, result)
		},
	}
	if d.native != nil {
		return d.native.StartDataDrag(data, opts)
	}
	if startFallbackDataDrag != nil {
		return startFallbackDataDrag(d.win, data, opts)
	}
	return errors.New("没有可用的原生窗口")
}

// immediateDone is the DragOptions.Done callback of the element drag sources.
// It only ever completes an immediate drag started by MyGo's DragDataFrom;
// the asynchronous native drag has its own seq-bound Done in startNativeDrag.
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
		// The placeholder drag carried no data on purpose; staging continues.
		return
	}
	// The cached files went out at once, so this result is the real drag's.
	if result.Err != nil {
		d.a.Notify(app.NoticeWarning, "无法拖出文件", result.Err.Error())
	}
}

// stagedDone is the per-seq Done of a real native drag started after staging.
func (d *fileDragController) stagedDone(seq uint64, result transfer.Result) {
	if d == nil {
		return
	}
	if rec := d.staged[seq]; rec != nil {
		delete(d.staged, seq)
		rec.finish()
	}
	if d.pending != nil && d.pending.seq == seq {
		d.pending = nil
	}
	if d.closed {
		return
	}
	if result.Err != nil {
		d.a.Notify(app.NoticeWarning, "无法拖出文件", result.Err.Error())
	}
}

// dragOutEntries returns the entries a drag from entry carries: the selected
// ordinary files when entry is one of them, otherwise entry alone.
func dragOutEntries(tab *app.BrowserTab, entry remote.Entry) []remote.Entry {
	if !app.IsOrdinaryFile(entry) {
		return nil
	}
	keys := tab.Selected.PeekKeys()
	if len(keys) <= 1 {
		return []remote.Entry{entry}
	}
	selected := make(map[string]struct{}, len(keys))
	for _, k := range keys {
		selected[k] = struct{}{}
	}
	if _, ok := selected[entry.Path]; !ok {
		return []remote.Entry{entry}
	}
	var out []remote.Entry
	for _, e := range tab.Entries.Peek() {
		if _, ok := selected[e.Path]; ok && app.IsOrdinaryFile(e) {
			out = append(out, e)
		}
	}
	if len(out) == 0 {
		return []remote.Entry{entry}
	}
	return out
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
