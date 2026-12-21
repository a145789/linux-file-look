package ui

import (
	"context"
	"errors"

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

	seq       uint64
	pending   *pendingFileDrag
	emptyDrag bool
	closed    bool
}

type pendingFileDrag struct {
	seq     uint64
	started bool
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
	if d.closed || tab == nil || tab.Closed() {
		return transfer.Data{}
	}
	entries := dragOutEntries(tab, entry)
	if len(entries) == 0 {
		d.emptyDrag = true
		return transfer.Data{}
	}
	d.seq++
	seq := d.seq
	d.pending = nil
	files, err, pending := d.a.EnsureDragOut(entries, func(files []app.DragOutFile, err error) {
		d.stagingReady(seq, files, err)
	})
	if err != nil {
		d.emptyDrag = true
		if !remote.IsCanceled(err) && !errors.Is(err, context.Canceled) {
			d.a.Notify(app.NoticeWarning, "无法拖出文件", remote.Friendly(err))
		}
		return transfer.Data{}
	}
	if pending {
		d.pending = &pendingFileDrag{seq: seq}
		d.emptyDrag = true
		// No representations: the immediate system drag fails fast and Done
		// ignores that error; stagingReady starts the real drag later.
		return transfer.Data{}
	}
	d.emptyDrag = false
	data, derr := transfer.FileData(dragOutPaths(files)...)
	if derr != nil {
		d.emptyDrag = true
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
	d.emptyDrag = false
	if serr := d.startNativeDrag(data); serr != nil {
		d.pending = nil
		d.a.Notify(app.NoticeWarning, "无法拖出文件", serr.Error())
	}
}

func (d *fileDragController) startNativeDrag(data transfer.Data) error {
	opts := transfer.DragOptions{Operations: transfer.Copy, Done: d.done}
	if d.native != nil {
		return d.native.StartDataDrag(data, opts)
	}
	if startFallbackDataDrag != nil {
		return startFallbackDataDrag(d.win, data, opts)
	}
	return errors.New("没有可用的原生窗口")
}

// done is the DragOptions.Done callback for every drag this controller starts.
func (d *fileDragController) done(result transfer.Result) {
	if d.emptyDrag {
		// The immediate drag carried no data on purpose; staging continues.
		d.emptyDrag = false
		return
	}
	d.pending = nil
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
	if len(keys) == 0 {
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
