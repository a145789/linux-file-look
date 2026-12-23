package ui

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/egoist/mygo/transfer"
	mgo "github.com/egoist/mygo/ui"

	"linux-file-look/internal/app"
	"linux-file-look/internal/config"
)

func withDragTestHooks(t *testing.T) {
	t.Helper()
	oldLeft := leftMouseButtonDown
	oldStart := startFallbackDataDrag
	t.Cleanup(func() {
		leftMouseButtonDown = oldLeft
		startFallbackDataDrag = oldStart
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
	// Press on the blank part of the name cell (not the file name, which is the
	// drag-out handle) and slide down over the rows.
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

func TestShellDragOutStagesAndStartsNativeDrag(t *testing.T) {
	withDragTestHooks(t)
	leftMouseButtonDown = func() bool { return true }
	fs := shellTestNewFS()
	h := shellTestMount(t, fs, config.Default(), 1280, 800)
	tt := h.tt
	h.connect("h.example", "u", 22)

	var mu sync.Mutex
	var started []transfer.Data
	var doneResults []transfer.Result
	startFallbackDataDrag = func(_ *app.BrowserWindow, data transfer.Data, options transfer.DragOptions) error {
		mu.Lock()
		started = append(started, data)
		mu.Unlock()
		if options.Done != nil {
			options.Done(transfer.Result{Operation: transfer.Copy})
		}
		mu.Lock()
		doneResults = append(doneResults, transfer.Result{Operation: transfer.Copy})
		mu.Unlock()
		return nil
	}

	// First drag: the immediate drag carries no data while staging runs.
	dragFromIcon(t, tt, "app.log")
	dd := tt.DataDrag()
	if dd == nil {
		t.Fatalf("drag gesture did not start from the file icon; texts=%q", tt.Texts())
	}
	if formats := dd.Data.Formats(); len(formats) != 0 {
		t.Fatalf("immediate drag should be empty while staging, got formats %v", formats)
	}
	tt.FinishDataDrag(transfer.Result{Err: errors.New("no representations")})
	h.waitFor("native drag started after staging", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(started) == 1
	})
	mu.Lock()
	data := started[0]
	mu.Unlock()
	paths, err := data.Files()
	if err != nil || len(paths) != 1 {
		t.Fatalf("staged drag files = %v, %v", paths, err)
	}
	if filepath.Base(paths[0]) != "app.log" {
		t.Errorf("staged base name = %q, want app.log", filepath.Base(paths[0]))
	}
	content, err := os.ReadFile(paths[0])
	if err != nil || string(content) != "hello log\nsecond line\n" {
		t.Fatalf("staged content = %q, %v", content, err)
	}
	if got := sortedStringKeys(h.a.Selected.PeekKeys()); !slices.Equal(got, []string{"/home/u/app.log"}) {
		t.Errorf("selection after drag = %v", got)
	}
	if n := h.a.Notice.Peek(); n != nil && n.Kind == app.NoticeWarning {
		t.Errorf("unexpected warning notice after successful drag: %#v", n)
	}
	tt.Release(mgo.Point{X: 400, Y: 400})

	// Second drag of the same file is served from the staged cache at once.
	dragFromIcon(t, tt, "app.log")
	dd2 := tt.DataDrag()
	if dd2 == nil {
		t.Fatal("second drag did not start")
	}
	paths2, err := dd2.Data.Files()
	if err != nil || len(paths2) != 1 || paths2[0] != paths[0] {
		t.Fatalf("cached drag files = %v, %v; want %q", paths2, err, paths[0])
	}
	tt.FinishDataDrag(transfer.Result{Operation: transfer.Copy})
	tt.Release(mgo.Point{X: 400, Y: 400})
	shellTestCheckDiagnostics(t, tt)
}

func TestShellDragOutMultipleSelectedFiles(t *testing.T) {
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
	var started []transfer.Data
	startFallbackDataDrag = func(_ *app.BrowserWindow, data transfer.Data, options transfer.DragOptions) error {
		mu.Lock()
		started = append(started, data)
		mu.Unlock()
		if options.Done != nil {
			options.Done(transfer.Result{Operation: transfer.Copy})
		}
		return nil
	}
	dragFromIcon(t, tt, "app.log")
	if tt.DataDrag() == nil {
		t.Fatalf("drag did not start from selected row icon; texts=%q", tt.Texts())
	}
	tt.FinishDataDrag(transfer.Result{Err: errors.New("no representations")})
	h.waitFor("multi-file native drag started", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(started) == 1
	})
	mu.Lock()
	data := started[0]
	mu.Unlock()
	paths, err := data.Files()
	if err != nil || len(paths) != 2 {
		t.Fatalf("staged multi drag files = %v, %v", paths, err)
	}
	names := []string{filepath.Base(paths[0]), filepath.Base(paths[1])}
	slices.Sort(names)
	if !slices.Equal(names, []string{"app.log", "notes.txt"}) {
		t.Errorf("staged names = %v", names)
	}
	for _, p := range paths {
		if _, err := os.Stat(p); err != nil {
			t.Errorf("staged file missing: %v", err)
		}
	}
	if got := sortedStringKeys(h.a.Selected.PeekKeys()); !slices.Equal(got, wantSel) {
		t.Errorf("multi-selection changed by drag: %v", got)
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
	var started []transfer.Data
	startFallbackDataDrag = func(_ *app.BrowserWindow, data transfer.Data, options transfer.DragOptions) error {
		mu.Lock()
		started = append(started, data)
		mu.Unlock()
		if options.Done != nil {
			options.Done(transfer.Result{Operation: transfer.Copy})
		}
		return nil
	}

	row, ok := tt.Find("app.log")
	if !ok {
		t.Fatalf("app.log row not found; texts=%q", tt.Texts())
	}
	// Press in the file name cell of the row, not on the other columns, and
	// move past the drag threshold.
	namePoint := mgo.Point{X: row.X + 60, Y: row.Center().Y}
	tt.Press(namePoint, 0)
	tt.MoveTo(mgo.Point{X: namePoint.X + 14, Y: namePoint.Y})
	dd := tt.DataDrag()
	if dd == nil {
		t.Fatalf("drag gesture did not start from the file name; texts=%q", tt.Texts())
	}
	tt.FinishDataDrag(transfer.Result{Err: errors.New("no representations")})
	h.waitFor("native drag started after dragging the file name", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(started) == 1
	})
	mu.Lock()
	data := started[0]
	mu.Unlock()
	paths, err := data.Files()
	if err != nil || len(paths) != 1 || filepath.Base(paths[0]) != "app.log" {
		t.Fatalf("staged drag files = %v, %v", paths, err)
	}
	if got := sortedStringKeys(h.a.Selected.PeekKeys()); !slices.Equal(got, []string{"/home/u/app.log"}) {
		t.Errorf("selection after drag from name = %v", got)
	}
	tt.Release(mgo.Point{X: 400, Y: 400})
	shellTestCheckDiagnostics(t, tt)
}

func TestShellDragOutWhenButtonReleasedBeforeReady(t *testing.T) {
	withDragTestHooks(t)
	leftMouseButtonDown = func() bool { return false }
	fs := shellTestNewFS()
	h := shellTestMount(t, fs, config.Default(), 1280, 800)
	tt := h.tt
	h.connect("h.example", "u", 22)

	started := false
	startFallbackDataDrag = func(_ *app.BrowserWindow, _ transfer.Data, _ transfer.DragOptions) error {
		started = true
		return nil
	}
	dragFromIcon(t, tt, "app.log")
	if tt.DataDrag() == nil {
		t.Fatal("drag gesture did not start")
	}
	tt.FinishDataDrag(transfer.Result{Err: errors.New("no representations")})
	tt.Release(mgo.Point{X: 400, Y: 400})
	h.waitFor("ready notice shown", func() bool {
		n := h.a.Notice.Peek()
		return n != nil && n.Title == "文件已准备好"
	})
	if started {
		t.Error("native drag started after the mouse button was released")
	}
	if n := h.a.Notice.Peek(); n.Kind != app.NoticeInfo {
		t.Errorf("ready notice kind = %v", n.Kind)
	}
	shellTestCheckDiagnostics(t, tt)
}

func TestShellDragOutStagingFailureShowsNotice(t *testing.T) {
	withDragTestHooks(t)
	leftMouseButtonDown = func() bool { return true }
	fs := shellTestNewFS()
	h := shellTestMount(t, fs, config.Default(), 1280, 800)
	tt := h.tt
	h.connect("h.example", "u", 22)

	// Remove the remote content after listing: staging open fails.
	fs.mu.Lock()
	delete(fs.files, "/home/u/app.log")
	fs.mu.Unlock()

	started := false
	startFallbackDataDrag = func(_ *app.BrowserWindow, _ transfer.Data, _ transfer.DragOptions) error {
		started = true
		return nil
	}
	dragFromIcon(t, tt, "app.log")
	if tt.DataDrag() == nil {
		t.Fatal("drag gesture did not start")
	}
	tt.FinishDataDrag(transfer.Result{Err: errors.New("no representations")})
	tt.Release(mgo.Point{X: 400, Y: 400})
	h.waitFor("drag staging failure notice", func() bool {
		n := h.a.Notice.Peek()
		return n != nil && n.Title == "无法拖出文件"
	})
	if started {
		t.Error("native drag must not start when staging failed")
	}
	if n := h.a.Notice.Peek(); n.Kind != app.NoticeWarning {
		t.Errorf("failure notice kind = %v", n.Kind)
	}
	shellTestCheckDiagnostics(t, tt)
}
