package ui

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/egoist/mygo/transfer"
	mgo "github.com/egoist/mygo/ui"

	"linux-file-look/internal/app"
	"linux-file-look/internal/config"
)

func transferResultNoReps() transfer.Result {
	return transfer.Result{Err: errors.New("no representations")}
}

func transferResultOK() transfer.Result {
	return transfer.Result{Operation: transfer.Copy}
}

func withDragTestHooks(t *testing.T) {
	t.Helper()
	oldLeft := leftMouseButtonDown
	oldStart := startFallbackVirtualDrag
	oldClip := writeClipboardFiles
	t.Cleanup(func() {
		leftMouseButtonDown = oldLeft
		startFallbackVirtualDrag = oldStart
		writeClipboardFiles = oldClip
	})
}

// dragFromIcon presses the icon of the row labeled name and moves past the
// drag threshold, leaving the pointer down. The caller ends the drag.
func dragFromIcon(t *testing.T, tt *mgo.Tester, name string) {
	t.Helper()
	row, ok := tt.Find(name)
	if !ok {
		t.Fatalf("row %q not found; texts=%q", name, tt.Texts())
	}
	icon := mgo.Point{X: row.X + 20, Y: row.Center().Y}
	tt.Press(icon, 0)
	tt.MoveTo(mgo.Point{X: icon.X + 14, Y: icon.Y})
}

// dragSmoothly presses at start and moves in 1px increments by (dx, dy),
// reproducing real smooth mouse hardware that crosses DragSelect's 3-DIP slop
// before the old 4-DIP DragDataFrom threshold.
func dragSmoothly(tt *mgo.Tester, start mgo.Point, dx, dy int) {
	tt.Press(start, 0)
	steps := max(absInt(dx), absInt(dy))
	for i := 1; i <= steps; i++ {
		px := start.X + float32(dx*i)/float32(steps)
		py := start.Y + float32(dy*i)/float32(steps)
		tt.MoveTo(mgo.Point{X: px, Y: py})
	}
}

func absInt(v int) int {
	if v < 0 {
		return -v
	}
	return v
}

func TestShellDragSelectRange(t *testing.T) {
	fs := shellTestNewFS()
	h := shellTestMount(t, fs, config.Default(), 1280, 800)
	tt := h.tt
	h.connect("h.example", "u", 22)

	fromRow, ok := tt.Find("app.log")
	if !ok {
		t.Fatalf("app.log row not found; texts=%q", tt.Texts())
	}
	toRow, ok := tt.Find("link")
	if !ok {
		t.Fatalf("link row not found; texts=%q", tt.Texts())
	}
	// Press on the blank part of the name cell (outside the [icon+name] drag
	// handle) and slide down over the rows.
	from := mgo.Point{X: fromRow.X + 150, Y: fromRow.Center().Y}
	to := mgo.Point{X: from.X, Y: toRow.Center().Y}
	tt.Press(from, 0)
	tt.MoveTo(mgo.Point{X: from.X, Y: from.Y + 6})
	tt.MoveTo(to)
	tt.Release(to)
	tt.Frame()

	got := sortedStringKeys(h.a.Selected.PeekKeys())
	want := []string{"/home/u/app.log", "/home/u/link"}
	if !slices.Equal(got, want) {
		t.Fatalf("drag-select selection = %v, want %v", got, want)
	}
	if !tt.HasText("已选 2 项") {
		t.Errorf("status bar should show two selected items; texts: %q", tt.Texts())
	}
	shellTestCheckDiagnostics(t, tt)
}

func TestShellDragOutVirtualThenCachedCFHDROP(t *testing.T) {
	withDragTestHooks(t)
	leftMouseButtonDown = func() bool { return true }
	fs := shellTestNewFS()
	h := shellTestMount(t, fs, config.Default(), 1280, 800)
	tt := h.tt
	h.connect("h.example", "u", 22)

	var mu sync.Mutex
	var batches []*app.DragStreamBatch
	startFallbackVirtualDrag = func(_ *app.BrowserWindow, batch *app.DragStreamBatch, done func(error)) {
		mu.Lock()
		batches = append(batches, batch)
		mu.Unlock()
		done(nil)
	}

	// First drag on an uncached file immediately launches a virtual-file drag
	// in a single gesture (zero local temp files, no "please drag again" toast).
	dragFromIcon(t, tt, "app.log")
	dd := tt.DataDrag()
	if dd == nil {
		t.Fatalf("drag gesture did not start from the file icon; texts=%q", tt.Texts())
	}
	if formats := dd.Data.Formats(); len(formats) != 0 {
		t.Fatalf("placeholder drag should carry no CF_HDROP for uncached file, got %v", formats)
	}
	tt.FinishDataDrag(transferResultNoReps())
	h.waitFor("virtual drag started", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(batches) == 1
	})
	mu.Lock()
	b := batches[0]
	mu.Unlock()
	if names := b.LocalNames(); !slices.Equal(names, []string{"app.log"}) {
		t.Fatalf("virtual drag LocalNames = %v, want [app.log]", names)
	}
	if got := sortedStringKeys(h.a.Selected.PeekKeys()); !slices.Equal(got, []string{"/home/u/app.log"}) {
		t.Errorf("selection after drag = %v", got)
	}
	if n := h.a.Notice.Peek(); n != nil && n.Kind == app.NoticeWarning {
		t.Errorf("unexpected warning notice: %#v", n)
	}
	tt.Release(mgo.Point{X: 400, Y: 400})

	// Stage the file via StartCopyFiles (simulating Ctrl+C), then confirm a
	// second drag serves real CF_HDROP immediately from cache.
	win := h.a.BrowserWindows()[0]
	tab := win.ActiveTabPeek()
	var copied []app.DragOutFile
	copiedDone := 0
	if err := h.a.StartCopyFiles(b.Entries(), func(files []app.DragOutFile, err error) {
		if err != nil {
			t.Errorf("StartCopyFiles: %v", err)
		}
		copied = files
		copiedDone++
	}); err != nil {
		t.Fatalf("StartCopyFiles: %v", err)
	}
	h.waitFor("copy staged", func() bool { return copiedDone == 1 })
	if len(copied) != 1 {
		t.Fatalf("copied = %v", copied)
	}
	if tab.CurrentPath.Peek() != "/home/u" {
		t.Fatalf("tab moved unexpectedly")
	}

	dragFromIcon(t, tt, "app.log")
	dd2 := tt.DataDrag()
	if dd2 == nil {
		t.Fatal("second cached drag did not start")
	}
	paths2, err := dd2.Data.Files()
	if err != nil || len(paths2) != 1 || paths2[0] != copied[0].LocalPath {
		t.Fatalf("cached drag files = %v, %v; want %q", paths2, err, copied[0].LocalPath)
	}
	content, err := os.ReadFile(paths2[0])
	if err != nil || string(content) != "hello log\nsecond line\n" {
		t.Fatalf("cached content = %q, %v", content, err)
	}
	tt.FinishDataDrag(transferResultOK())
	tt.Release(mgo.Point{X: 400, Y: 400})
	shellTestCheckDiagnostics(t, tt)
}

func TestShellDragOutMultipleSelectedFilesSmooth1px(t *testing.T) {
	withDragTestHooks(t)
	leftMouseButtonDown = func() bool { return true }
	fs := shellTestNewFS()
	fs.addFile("/home/u/notes.txt", []byte("notes content"))
	h := shellTestMount(t, fs, config.Default(), 1280, 800)
	tt := h.tt
	h.connect("h.example", "u", 22)

	if err := tt.Click("app.log"); err != nil {
		t.Fatalf("click app.log: %v", err)
	}
	tt.HoldModifiers(mgo.Ctrl)
	if err := tt.Click("notes.txt"); err != nil {
		t.Fatalf("ctrl-click notes.txt: %v", err)
	}
	tt.HoldModifiers(0)
	tt.Frame()
	wantSel := []string{"/home/u/app.log", "/home/u/notes.txt"}
	if got := sortedStringKeys(h.a.Selected.PeekKeys()); !slices.Equal(got, wantSel) {
		t.Fatalf("selection before drag = %v, want %v", got, wantSel)
	}

	var mu sync.Mutex
	var batches []*app.DragStreamBatch
	startFallbackVirtualDrag = func(_ *app.BrowserWindow, batch *app.DragStreamBatch, done func(error)) {
		mu.Lock()
		batches = append(batches, batch)
		mu.Unlock()
		done(nil)
	}

	row, ok := tt.Find("app.log")
	if !ok {
		t.Fatalf("app.log row not found")
	}
	// 1px incremental downward movement used to trigger Table.DragSelect at
	// 3 DIPs before DragDataFrom at 4 DIPs, wiping the multi-selection.
	dragSmoothly(tt, mgo.Point{X: row.X + 48, Y: row.Center().Y}, 0, 12)
	if tt.DataDrag() == nil {
		t.Fatalf("drag did not start from selected row with 1px steps")
	}
	tt.FinishDataDrag(transferResultNoReps())
	h.waitFor("multi-file virtual drag started", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(batches) == 1
	})
	mu.Lock()
	names := batches[0].LocalNames()
	mu.Unlock()
	slices.Sort(names)
	if !slices.Equal(names, []string{"app.log", "notes.txt"}) {
		t.Fatalf("dragged names = %v, want [app.log notes.txt]", names)
	}
	if got := sortedStringKeys(h.a.Selected.PeekKeys()); !slices.Equal(got, wantSel) {
		t.Fatalf("multi-selection wiped by smooth drag: %v, want %v", got, wantSel)
	}
	tt.Release(mgo.Point{X: 400, Y: 400})
	shellTestCheckDiagnostics(t, tt)
}

func TestShellDragOutSingleFileDownward1pxDoesNotSelectNeighbor(t *testing.T) {
	withDragTestHooks(t)
	leftMouseButtonDown = func() bool { return true }
	fs := shellTestNewFS()
	h := shellTestMount(t, fs, config.Default(), 1280, 800)
	tt := h.tt
	h.connect("h.example", "u", 22)

	var mu sync.Mutex
	var batches []*app.DragStreamBatch
	startFallbackVirtualDrag = func(_ *app.BrowserWindow, batch *app.DragStreamBatch, done func(error)) {
		mu.Lock()
		batches = append(batches, batch)
		mu.Unlock()
		done(nil)
	}
	row, ok := tt.Find("app.log")
	if !ok {
		t.Fatalf("app.log row not found")
	}
	dragSmoothly(tt, mgo.Point{X: row.X + 48, Y: row.Center().Y}, 0, 12)
	if tt.DataDrag() == nil {
		t.Fatal("single-file smooth downward drag did not start")
	}
	tt.FinishDataDrag(transferResultNoReps())
	h.waitFor("single virtual drag started", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(batches) == 1
	})
	if got := sortedStringKeys(h.a.Selected.PeekKeys()); !slices.Equal(got, []string{"/home/u/app.log"}) {
		t.Fatalf("single downward drag polluted selection: %v", got)
	}
	mu.Lock()
	names := batches[0].LocalNames()
	mu.Unlock()
	if !slices.Equal(names, []string{"app.log"}) {
		t.Fatalf("dragged names = %v, want [app.log]", names)
	}
	tt.Release(mgo.Point{X: 400, Y: 400})
	shellTestCheckDiagnostics(t, tt)
}

func TestShellDragOutFromNameText(t *testing.T) {
	withDragTestHooks(t)
	leftMouseButtonDown = func() bool { return true }
	fs := shellTestNewFS()
	h := shellTestMount(t, fs, config.Default(), 1280, 800)
	tt := h.tt
	h.connect("h.example", "u", 22)

	var mu sync.Mutex
	var batches []*app.DragStreamBatch
	startFallbackVirtualDrag = func(_ *app.BrowserWindow, batch *app.DragStreamBatch, done func(error)) {
		mu.Lock()
		batches = append(batches, batch)
		mu.Unlock()
		done(nil)
	}
	row, ok := tt.Find("app.log")
	if !ok {
		t.Fatalf("app.log row not found; texts=%q", tt.Texts())
	}
	namePoint := mgo.Point{X: row.X + 60, Y: row.Center().Y}
	tt.Press(namePoint, 0)
	tt.MoveTo(mgo.Point{X: namePoint.X + 14, Y: namePoint.Y})
	if tt.DataDrag() == nil {
		t.Fatalf("drag gesture did not start from the file name; texts=%q", tt.Texts())
	}
	tt.FinishDataDrag(transferResultNoReps())
	h.waitFor("native drag started after dragging the file name", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(batches) == 1
	})
	mu.Lock()
	names := batches[0].LocalNames()
	mu.Unlock()
	if !slices.Equal(names, []string{"app.log"}) {
		t.Fatalf("drag names = %v, want [app.log]", names)
	}
	tt.Release(mgo.Point{X: 400, Y: 400})
	shellTestCheckDiagnostics(t, tt)
}

func TestShellDragOutMixedSelectionSkipsFolder(t *testing.T) {
	withDragTestHooks(t)
	leftMouseButtonDown = func() bool { return true }
	fs := shellTestNewFS()
	fs.addFile("/home/u/notes.txt", []byte("notes content"))
	h := shellTestMount(t, fs, config.Default(), 1280, 800)
	tt := h.tt
	h.connect("h.example", "u", 22)

	h.a.Selected.Replace("/home/u/docs", "/home/u/app.log", "/home/u/notes.txt")
	tt.Frame()

	var mu sync.Mutex
	var batches []*app.DragStreamBatch
	startFallbackVirtualDrag = func(_ *app.BrowserWindow, batch *app.DragStreamBatch, done func(error)) {
		mu.Lock()
		batches = append(batches, batch)
		mu.Unlock()
		done(nil)
	}
	dragFromIcon(t, tt, "app.log")
	if tt.DataDrag() == nil {
		t.Fatal("drag did not start from ordinary file in mixed selection")
	}
	tt.FinishDataDrag(transferResultNoReps())
	h.waitFor("mixed selection drag started", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(batches) == 1
	})
	mu.Lock()
	names := batches[0].LocalNames()
	mu.Unlock()
	slices.Sort(names)
	if !slices.Equal(names, []string{"app.log", "notes.txt"}) {
		t.Fatalf("mixed selection dragged = %v, want [app.log notes.txt]", names)
	}
	if n := h.a.Notice.Peek(); n == nil || n.Kind != app.NoticeInfo || n.Title != "已忽略 1 个文件夹或非常规项" {
		t.Fatalf("expected skipped-folder notice, got %#v", n)
	}
	tt.Release(mgo.Point{X: 400, Y: 400})
	shellTestCheckDiagnostics(t, tt)
}

func TestShellDragOutLargeGridMultiSelectPreservedAndClickCollapses(t *testing.T) {
	withDragTestHooks(t)
	leftMouseButtonDown = func() bool { return true }
	fs := shellTestNewFS()
	fs.addFile("/home/u/notes.txt", []byte("notes content"))
	h := shellTestMount(t, fs, config.Default(), 1100, 720)
	tt := h.tt
	h.connect("h.example", "u", 22)

	if err := tt.Click("大图标视图"); err != nil {
		t.Fatalf("switch to grid: %v", err)
	}
	tt.Frame()
	appCell := shellGridItem(t, tt, "app.log")
	notesCell := shellGridItem(t, tt, "notes.txt")
	tt.ClickAt(appCell.Bounds.Center())
	tt.HoldModifiers(mgo.Ctrl)
	tt.ClickAt(notesCell.Bounds.Center())
	tt.HoldModifiers(0)
	tt.Frame()
	wantSel := []string{"/home/u/app.log", "/home/u/notes.txt"}
	if got := sortedStringKeys(h.a.Selected.PeekKeys()); !slices.Equal(got, wantSel) {
		t.Fatalf("grid multi-select before drag = %v, want %v", got, wantSel)
	}

	var mu sync.Mutex
	var batches []*app.DragStreamBatch
	startFallbackVirtualDrag = func(_ *app.BrowserWindow, batch *app.DragStreamBatch, done func(error)) {
		mu.Lock()
		batches = append(batches, batch)
		mu.Unlock()
		done(nil)
	}
	// Drag from card corner (whole card is draggable now!).
	corner := mgo.Point{X: appCell.Bounds.X + 10, Y: appCell.Bounds.Y + 10}
	dragSmoothly(tt, corner, 12, 6)
	if tt.DataDrag() == nil {
		t.Fatal("grid card drag did not start from card corner")
	}
	tt.FinishDataDrag(transferResultNoReps())
	h.waitFor("grid multi-file drag started", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(batches) == 1
	})
	mu.Lock()
	names := batches[0].LocalNames()
	mu.Unlock()
	slices.Sort(names)
	if !slices.Equal(names, []string{"app.log", "notes.txt"}) {
		t.Fatalf("grid dragged names = %v, want [app.log notes.txt]", names)
	}
	if got := sortedStringKeys(h.a.Selected.PeekKeys()); !slices.Equal(got, wantSel) {
		t.Fatalf("grid multi-selection wiped by drag: %v, want %v", got, wantSel)
	}
	tt.Release(mgo.Point{X: 500, Y: 500})
	tt.Frame()

	// Plain click (no drag) on one of the selected cards collapses to it.
	tt.ClickAt(appCell.Bounds.Center())
	tt.Frame()
	if got := sortedStringKeys(h.a.Selected.PeekKeys()); !slices.Equal(got, []string{"/home/u/app.log"}) {
		t.Fatalf("plain click on selected grid card did not collapse selection: %v", got)
	}
	shellTestCheckDiagnostics(t, tt)
}

func TestShellCopyFilesCtrlCMenuStatusChipAndAddressGuard(t *testing.T) {
	withDragTestHooks(t)
	fs := shellTestNewFS()
	h := shellTestMount(t, fs, config.Default(), 1280, 800)
	tt := h.tt
	h.connect("h.example", "u", 22)

	var mu sync.Mutex
	var clipPaths []string
	writeClipboardFiles = func(paths ...string) error {
		mu.Lock()
		clipPaths = slices.Clone(paths)
		mu.Unlock()
		return nil
	}

	// Select app.log and press Ctrl+C while table has focus.
	if err := tt.Click("app.log"); err != nil {
		t.Fatalf("click app.log: %v", err)
	}
	tt.Frame()
	tt.Key(mgo.Ctrl, mgo.KeyC)
	h.waitFor("Ctrl+C staged and wrote clipboard", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(clipPaths) == 1 && h.a.DragCopy.Peek() != nil && h.a.DragCopy.Peek().Ready
	})
	mu.Lock()
	staged := clipPaths[0]
	mu.Unlock()
	if filepath.Base(staged) != "app.log" || !h.a.IsStagedDragPath(staged) {
		t.Fatalf("clipboard path = %q", staged)
	}
	tt.Frame()
	if !tt.HasText("已复制 app.log（可拖出）") {
		t.Fatalf("status bar ready chip missing; texts=%q", tt.Texts())
	}

	// Dragging the ready chip emits CF_HDROP and marks appFileDragActive.
	chip, ok := tt.Find("已复制 app.log（可拖出）")
	if !ok {
		t.Fatal("ready chip bounds not found")
	}
	tt.Press(chip.Center(), 0)
	tt.MoveTo(mgo.Point{X: chip.Center().X + 12, Y: chip.Center().Y})
	dd := tt.DataDrag()
	if dd == nil {
		t.Fatal("ready chip drag did not start")
	}
	if !appFileDragActive(h.a) {
		t.Error("ready chip drag did not set appFileDragActive")
	}
	paths, err := dd.Data.Files()
	if err != nil || len(paths) != 1 || paths[0] != staged {
		t.Fatalf("ready chip drag files = %v, %v", paths, err)
	}
	tt.FinishDataDrag(transferResultOK())
	tt.Release(chip.Center())
	if appFileDragActive(h.a) {
		t.Error("appFileDragActive leaked after ready chip drag finished")
	}

	// Dismiss chip.
	if err := tt.Click("关闭复制卡片"); err != nil {
		t.Fatalf("close copy chip: %v", err)
	}
	tt.Frame()
	if h.a.DragCopy.Peek() != nil {
		t.Fatal("ready chip not dismissed")
	}

	// Context menu offers "复制文件".
	row, ok := tt.Find("app.log")
	if !ok {
		t.Fatal("app.log row not found")
	}
	tt.RightClickAt(row.Center())
	tt.Frame()
	if !slices.Contains(tt.Menu(), "复制文件") {
		t.Fatalf("context menu missing 复制文件: %v", tt.Menu())
	}
	tt.CloseMenu()
	tt.Frame()

	// Ctrl+C while editing the address bar must NOT trigger file copy.
	mu.Lock()
	clipPaths = nil
	mu.Unlock()
	tt.Key(mgo.Ctrl, mgo.KeyL)
	tt.Frame()
	tt.Key(mgo.Ctrl, mgo.KeyC)
	tt.Frame()
	time.Sleep(20 * time.Millisecond)
	tt.Frame()
	mu.Lock()
	gotAfterAddr := len(clipPaths)
	mu.Unlock()
	if gotAfterAddr != 0 || h.a.DragCopy.Peek() != nil {
		t.Fatalf("Ctrl+C in address bar triggered file copy: clip=%d dragCopy=%#v", gotAfterAddr, h.a.DragCopy.Peek())
	}
	shellTestCheckDiagnostics(t, tt)
}

func TestShellDragOutVirtualFailureShowsNotice(t *testing.T) {
	withDragTestHooks(t)
	leftMouseButtonDown = func() bool { return true }
	fs := shellTestNewFS()
	h := shellTestMount(t, fs, config.Default(), 1280, 800)
	tt := h.tt
	h.connect("h.example", "u", 22)

	startFallbackVirtualDrag = func(_ *app.BrowserWindow, _ *app.DragStreamBatch, done func(error)) {
		done(errors.New("ole boom"))
	}
	dragFromIcon(t, tt, "app.log")
	if tt.DataDrag() == nil {
		t.Fatal("drag gesture did not start")
	}
	tt.FinishDataDrag(transferResultNoReps())
	tt.Release(mgo.Point{X: 400, Y: 400})
	h.waitFor("virtual drag failure notice", func() bool {
		n := h.a.Notice.Peek()
		return n != nil && n.Title == "无法拖出文件" && n.Kind == app.NoticeWarning
	})
	shellTestCheckDiagnostics(t, tt)
}
