package ui

import (
	"context"
	"errors"
	"image"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/egoist/mygo/transfer"
	mgo "github.com/egoist/mygo/ui"

	"linux-file-look/internal/app"
	"linux-file-look/internal/config"
	"linux-file-look/internal/remote"
	"linux-file-look/internal/thumbhelper"
)

func shellGridItem(t *testing.T, tt *mgo.Tester, name string) mgo.AccessInfo {
	t.Helper()
	info, ok := tt.AccessByRole(mgo.RoleListItem, name)
	if !ok {
		t.Fatalf("grid item %q not found; access: %s", name, shellTestAccessSummary(tt))
	}
	return info
}

func shellViewCountMagenta(img *image.RGBA, r mgo.Rect) int {
	x0, x1 := int(r.X+8), int(r.X+r.W-8)
	y0, y1 := int(r.Y+8), int(r.Y+150)
	if x0 < 0 {
		x0 = 0
	}
	if y0 < 0 {
		y0 = 0
	}
	if x1 > img.Rect.Dx() {
		x1 = img.Rect.Dx()
	}
	if y1 > img.Rect.Dy() {
		y1 = img.Rect.Dy()
	}
	count := 0
	for y := y0; y < y1; y++ {
		for x := x0; x < x1; x++ {
			off := y*img.Stride + x*4
			if off+3 >= len(img.Pix) {
				continue
			}
			if img.Pix[off] > 180 && img.Pix[off+2] > 180 && img.Pix[off+1] < 100 {
				count++
			}
		}
	}
	return count
}

func TestShellViewModeToggleSwitchesBetweenListAndLargeGrid(t *testing.T) {
	fs := shellTestNewFS()
	h := shellTestMount(t, fs, config.Default(), 1100, 700)
	tt := h.tt
	h.connect("h.example", "u", 22)

	listBtn := shellTestButton(t, tt, "列表视图")
	gridBtn := shellTestButton(t, tt, "大图标视图")
	if !listBtn.Checked || gridBtn.Checked {
		t.Fatalf("initial view checks: list=%v grid=%v, want list active", listBtn.Checked, gridBtn.Checked)
	}
	if !(listBtn.Bounds.X+listBtn.Bounds.W <= gridBtn.Bounds.X && gridBtn.Bounds.Y < listBtn.Bounds.Y+listBtn.Bounds.H && listBtn.Bounds.Y < gridBtn.Bounds.Y+gridBtn.Bounds.H) {
		t.Errorf("view icons are not side by side left-to-right: list=%+v grid=%+v", listBtn.Bounds, gridBtn.Bounds)
	}
	shellTestCheckInside(t, listBtn.Bounds, 1100, 700, "列表视图 button")
	shellTestCheckInside(t, gridBtn.Bounds, 1100, 700, "大图标视图 button")
	if table, ok := tt.Find("文件列表"); !ok {
		t.Fatalf("list view should start with 文件列表; texts=%q", tt.Texts())
	} else if table.W < 800 {
		t.Errorf("file table %+v should fill the pane beside the sidebar", table)
	}
	for _, title := range []string{"名称", "修改时间", "类型", "大小"} {
		if !tt.HasExactText(title) {
			t.Fatalf("list view missing column header %q; texts=%q", title, tt.Texts())
		}
	}

	if err := tt.Click("大图标视图"); err != nil {
		t.Fatalf("click 大图标视图: %v", err)
	}
	tt.Frame()
	listBtn = shellTestButton(t, tt, "列表视图")
	gridBtn = shellTestButton(t, tt, "大图标视图")
	if listBtn.Checked || !gridBtn.Checked {
		t.Fatalf("after switching to grid: list=%v grid=%v, want grid active", listBtn.Checked, gridBtn.Checked)
	}
	if tt.HasExactText("文件列表") {
		t.Errorf("details table should unmount in large-icon view; texts=%q", tt.Texts())
	}
	for _, title := range []string{"修改时间", "类型", "大小"} {
		if tt.HasExactText(title) {
			t.Errorf("large-icon view should not show detail column %q; texts=%q", title, tt.Texts())
		}
	}
	grid, ok := tt.AccessByRole(mgo.RoleList, "文件网格")
	if !ok {
		t.Fatalf("文件网格 list not exposed; access: %s", shellTestAccessSummary(tt))
	}
	shellTestCheckInside(t, grid.Bounds, 1100, 700, "文件网格")
	if grid.Bounds.X < 199.5 || grid.Bounds.W < 800 {
		t.Errorf("file grid %+v does not use the pane beside the sidebar", grid.Bounds)
	}
	docs := shellGridItem(t, tt, "docs")
	appLog := shellGridItem(t, tt, "app.log")
	link := shellGridItem(t, tt, "link")
	for _, cell := range []mgo.AccessInfo{docs, appLog, link} {
		shellTestCheckInside(t, cell.Bounds, 1100, 700, "grid item "+cell.Name)
		if cell.Bounds.H < 178 || cell.Bounds.W < 135 {
			t.Errorf("large-icon cell %q is too small: %+v", cell.Name, cell.Bounds)
		}
	}
	if docs.Bounds.Y != appLog.Bounds.Y || appLog.Bounds.Y != link.Bounds.Y {
		t.Errorf("first row cells do not share a row: docs=%+v app=%+v link=%+v", docs.Bounds, appLog.Bounds, link.Bounds)
	}
	if !(docs.Bounds.X < appLog.Bounds.X && appLog.Bounds.X < link.Bounds.X) {
		t.Errorf("grid items are not ordered left-to-right: docs=%+v app=%+v link=%+v", docs.Bounds, appLog.Bounds, link.Bounds)
	}
	for _, name := range []string{"docs", "app.log", "link"} {
		if !tt.HasExactText(name) {
			t.Errorf("grid item label %q missing; texts=%q", name, tt.Texts())
		}
	}

	if err := tt.Click("列表视图"); err != nil {
		t.Fatalf("click 列表视图: %v", err)
	}
	tt.Frame()
	if tt.HasExactText("文件网格") {
		t.Errorf("grid should unmount after returning to list view")
	}
	if _, ok := tt.Find("文件列表"); !ok || !tt.HasExactText("修改时间") {
		t.Fatalf("returning to list did not restore the details table; texts=%q", tt.Texts())
	}
	if !shellTestButton(t, tt, "列表视图").Checked || shellTestButton(t, tt, "大图标视图").Checked {
		t.Errorf("list view button not checked after switching back")
	}
	shellTestCheckDiagnostics(t, tt)
}

func TestShellLargeGridFitsMinimumWindow(t *testing.T) {
	fs := shellTestNewFS()
	h := shellTestMount(t, fs, config.Default(), 900, 560)
	tt := h.tt
	h.connect("h.example", "u", 22)
	if err := tt.Click("大图标视图"); err != nil {
		t.Fatalf("switch to grid: %v", err)
	}
	tt.Frame()

	controls := []string{"后退", "前进", "上一级", "刷新", "隐藏文件", "下载", "列表视图", "大图标视图"}
	for i, name := range controls {
		info := shellTestButton(t, tt, name)
		shellTestCheckInside(t, info.Bounds, 900, 560, "toolbar "+name)
		for _, other := range controls[i+1:] {
			if shellTestOverlaps(info.Bounds, shellTestButton(t, tt, other).Bounds) {
				t.Errorf("toolbar controls %q %+v and %q %+v overlap", name, info.Bounds, other, shellTestButton(t, tt, other).Bounds)
			}
		}
	}
	grid, ok := tt.AccessByRole(mgo.RoleList, "文件网格")
	if !ok {
		t.Fatalf("文件网格 missing at 900x560; texts=%q", tt.Texts())
	}
	shellTestCheckInside(t, grid.Bounds, 900, 560, "文件网格 at 900x560")
	if grid.Bounds.X < 199.5 || grid.Bounds.W < 675 || grid.Bounds.H < 300 {
		t.Errorf("grid %+v does not have usable room beside the sidebar at 900x560", grid.Bounds)
	}
	for _, name := range []string{"docs", "app.log", "link"} {
		cell := shellGridItem(t, tt, name)
		shellTestCheckInside(t, cell.Bounds, 900, 560, "grid cell "+name)
		if cell.Bounds.W < gridCellMinWidth || cell.Bounds.H != gridCellHeight {
			t.Errorf("grid cell %q = %+v, want min width %.0f and height %.0f", name, cell.Bounds, gridCellMinWidth, gridCellHeight)
		}
		if cell.Bounds.W-12 < gridSlotSize {
			t.Errorf("grid cell %q inner width %.1f cannot fit the %.0f DIP visual slot", name, cell.Bounds.W-12, gridSlotSize)
		}
		if cell.Bounds.X < grid.Bounds.X-0.5 || cell.Bounds.X+cell.Bounds.W > grid.Bounds.X+grid.Bounds.W+0.5 {
			t.Errorf("grid cell %q %+v overflows the grid %+v", name, cell.Bounds, grid.Bounds)
		}
	}
	shellTestCheckDiagnostics(t, tt)
}

func TestShellViewModeIsRememberedPerTab(t *testing.T) {
	fs := shellTestNewFS()
	h := shellTestMount(t, fs, config.Default(), 1100, 700)
	tt := h.tt
	h.connect("h.example", "u", 22)
	win := h.a.BrowserWindows()[0]
	first := win.ActiveTabPeek()
	if err := tt.Click("大图标视图"); err != nil {
		t.Fatalf("put first tab in grid: %v", err)
	}
	tt.Frame()

	if err := tt.Click("新建标签页"); err != nil {
		t.Fatalf("new tab: %v", err)
	}
	h.waitFor("new tab ready", func() bool {
		tabs := win.Tabs.Peek()
		return len(tabs) == 2 && win.ActiveTabPeek() == tabs[1] && tabs[1].NavPhase.Peek() == app.NavReady
	})
	second := win.ActiveTabPeek()
	if got := second.ViewMode.Peek(); got != app.ViewList {
		t.Fatalf("new tab view = %v, want default list", got)
	}
	tt.Frame()
	if _, ok := tt.Find("文件列表"); !ok || !shellTestButton(t, tt, "列表视图").Checked {
		t.Fatalf("new tab should start in list view; texts=%q", tt.Texts())
	}
	second.NavigateTo("/var")
	h.waitFor("second tab at /var", func() bool {
		return second.CurrentPath.Peek() == "/var" && second.NavPhase.Peek() == app.NavReady
	})
	tt.Frame()

	// Switch back to the first tab: the toolbar and file pane both restore
	// that tab's own large-icon mode. The second tab stays in list mode.
	tabInfo, ok := tt.AccessByRole(mgo.RoleTab, "u")
	if !ok {
		t.Fatalf("first tab named u not found; access: %s", shellTestAccessSummary(tt))
	}
	tt.ClickAt(tabInfo.Bounds.Center())
	tt.Frame()
	if win.ActiveTabPeek() != first {
		t.Fatalf("clicking tab u did not activate the first tab")
	}
	if got := first.ViewMode.Peek(); got != app.ViewLargeIcons || second.ViewMode.Peek() != app.ViewList {
		t.Errorf("per-tab views changed: first=%v second=%v", got, second.ViewMode.Peek())
	}
	if !tt.HasExactText("文件网格") || tt.HasExactText("文件列表") || !shellTestButton(t, tt, "大图标视图").Checked {
		t.Errorf("first tab did not restore large-icon view; texts=%q", tt.Texts())
	}
	tabInfo, ok = tt.AccessByRole(mgo.RoleTab, "var")
	if !ok {
		t.Fatalf("second tab named var not found; access: %s", shellTestAccessSummary(tt))
	}
	tt.ClickAt(tabInfo.Bounds.Center())
	tt.Frame()
	if win.ActiveTabPeek() != second {
		t.Fatalf("clicking tab var did not activate the second tab")
	}
	if _, ok := tt.Find("文件列表"); !ok || tt.HasExactText("文件网格") || !shellTestButton(t, tt, "列表视图").Checked {
		t.Errorf("second tab did not restore list view; texts=%q", tt.Texts())
	}
	shellTestCheckDiagnostics(t, tt)
}

func TestShellLargeGridViewInteractions(t *testing.T) {
	fs := shellTestNewFS()
	h := shellTestMount(t, fs, config.Default(), 1100, 720)
	tt := h.tt
	h.connect("h.example", "u", 22)
	tab := h.a.BrowserWindows()[0].ActiveTabPeek()
	if err := tt.Click("大图标视图"); err != nil {
		t.Fatalf("switch to grid: %v", err)
	}
	tt.Frame()

	// Plain and Ctrl-click selection work in the grid, and the same selection
	// is shown when returning to the details list.
	appCell := shellGridItem(t, tt, "app.log")
	docsCell := shellGridItem(t, tt, "docs")
	tt.ClickAt(appCell.Bounds.Center())
	tt.Frame()
	if got := tab.Selected.PeekKeys(); !slices.Equal(got, []string{"/home/u/app.log"}) {
		t.Fatalf("grid click selection = %v, want app.log", got)
	}
	if !tt.HasText("已选 1 项") || shellTestButton(t, tt, "下载").Disabled {
		t.Errorf("grid selection did not reach status/download state; texts=%q", tt.Texts())
	}
	// After a click the grid takes focus; arrow keys move the choice by cell
	// position in both directions.
	tt.Key(0, mgo.KeyRight)
	tt.Frame()
	if got := tab.Selected.PeekKeys(); !slices.Equal(got, []string{"/home/u/link"}) {
		t.Errorf("grid Right arrow selection = %v, want link", got)
	}
	tt.Key(0, mgo.KeyLeft)
	tt.Frame()
	if got := tab.Selected.PeekKeys(); !slices.Equal(got, []string{"/home/u/app.log"}) {
		t.Errorf("grid Left arrow selection = %v, want app.log", got)
	}
	tt.HoldModifiers(mgo.Ctrl)
	tt.ClickAt(docsCell.Bounds.Center())
	tt.HoldModifiers(0)
	tt.Frame()
	if got := sortedStringKeys(tab.Selected.PeekKeys()); !slices.Equal(got, []string{"/home/u/app.log", "/home/u/docs"}) {
		t.Fatalf("grid Ctrl-click selection = %v, want app.log+docs", got)
	}
	if !tt.HasText("已选 2 项") {
		t.Errorf("grid multi-selection count missing; texts=%q", tt.Texts())
	}
	if err := tt.Click("列表视图"); err != nil {
		t.Fatalf("switch to list: %v", err)
	}
	tt.Frame()
	if got := sortedStringKeys(tab.Selected.PeekKeys()); !slices.Equal(got, []string{"/home/u/app.log", "/home/u/docs"}) {
		t.Fatalf("selection lost switching to list: %v", got)
	}
	if row, ok := tt.AccessByRole(mgo.RoleRow, "app.log"); !ok || !row.Selected {
		t.Errorf("table row app.log should remain selected after switching views: ok=%v row=%+v", ok, row)
	}
	if err := tt.Click("大图标视图"); err != nil {
		t.Fatalf("switch back to grid: %v", err)
	}
	tt.Frame()

	// Right-clicking an unselected cell selects it and opens its file menu.
	linkCell := shellGridItem(t, tt, "link")
	tt.RightClickAt(linkCell.Bounds.Center())
	tt.Frame()
	if got := tab.Selected.PeekKeys(); !slices.Equal(got, []string{"/home/u/link"}) {
		t.Errorf("grid right-click selected %v, want link", got)
	}
	menu := tt.Menu()
	for _, want := range []string{"预览", "下载到本地…", "复制远程路径", "刷新", "隐藏文件", "断开"} {
		if !slices.Contains(menu, want) {
			t.Errorf("grid cell menu missing %q: %q", want, menu)
		}
	}
	tt.CloseMenu()
	tt.Frame()

	// Double-clicking a folder navigates while keeping the large-icon mode.
	docsCell = shellGridItem(t, tt, "docs")
	shellTestDoubleClick(tt, docsCell.Bounds.Center())
	h.waitFor("grid enter docs", func() bool {
		return tab.CurrentPath.Peek() == "/home/u/docs" && tab.NavPhase.Peek() == app.NavReady
	})
	tt.Frame()
	if !tt.HasExactText("readme.txt") || tt.HasExactText("app.log") {
		t.Errorf("grid did not show docs contents after double click; texts=%q", tt.Texts())
	}
	if !shellTestButton(t, tt, "大图标视图").Checked {
		t.Errorf("navigation should keep large-icon view active")
	}

	// Right-click on the blank grid area uses the pane menu.
	grid, _ := tt.AccessByRole(mgo.RoleList, "文件网格")
	blank := mgo.Point{X: grid.Bounds.X + grid.Bounds.W - 24, Y: grid.Bounds.Y + grid.Bounds.H - 16}
	tt.RightClickAt(blank)
	tt.Frame()
	menu = tt.Menu()
	if !slices.Contains(menu, "刷新") || !slices.Contains(menu, "隐藏文件") {
		t.Errorf("grid blank-area menu incomplete: %q", menu)
	}
	tt.CloseMenu()
	tt.Frame()

	// Enter activates the selected file through the same preview command.
	readme := shellGridItem(t, tt, "readme.txt")
	tt.ClickAt(readme.Bounds.Center())
	tt.Frame()
	tt.Key(0, mgo.KeyEnter)
	h.waitFor("grid Enter opens preview", func() bool {
		return h.a.ViewerForPath("/home/u/docs/readme.txt") != nil
	})
	shellTestCheckDiagnostics(t, tt)
}

func TestShellLargeGridViewDragsOrdinaryFile(t *testing.T) {
	withDragTestHooks(t)
	leftMouseButtonDown = func() bool { return true }
	fs := shellTestNewFS()
	h := shellTestMount(t, fs, config.Default(), 1100, 720)
	tt := h.tt
	h.connect("h.example", "u", 22)
	if err := tt.Click("大图标视图"); err != nil {
		t.Fatalf("switch to grid: %v", err)
	}
	tt.Frame()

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

	cell := shellGridItem(t, tt, "app.log")
	handle := mgo.Point{X: cell.Bounds.X + cell.Bounds.W/2 - 18, Y: cell.Bounds.Y + 64}
	tt.Press(handle, 0)
	tt.MoveTo(mgo.Point{X: handle.X + 14, Y: handle.Y})
	dd := tt.DataDrag()
	if dd == nil {
		t.Fatalf("drag did not start from the large file icon; texts=%q", tt.Texts())
	}
	tt.FinishDataDrag(transfer.Result{Err: errors.New("no representations")})
	h.waitFor("native drag started from grid", func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(started) == 1
	})
	mu.Lock()
	data := started[0]
	mu.Unlock()
	paths, err := data.Files()
	if err != nil || len(paths) != 1 || filepath.Base(paths[0]) != "app.log" {
		t.Fatalf("grid staged drag files = %v, %v; want app.log", paths, err)
	}
	if content, err := os.ReadFile(paths[0]); err != nil || string(content) != "hello log\nsecond line\n" {
		t.Fatalf("grid staged content = %q, %v", content, err)
	}
	tt.Release(mgo.Point{X: 500, Y: 500})
	shellTestCheckDiagnostics(t, tt)
}

func TestShellLargeGridViewShowsLargeThumbnailsAndFallsBack(t *testing.T) {
	fs := shellTestNewFS()
	now := time.Date(2026, 12, 20, 10, 30, 0, 0, time.UTC)
	fs.setDir("/home/u", append(fs.dirs["/home/u"],
		uiFileEntry("/home/u/bad.png", 50, now.Add(-90*time.Minute)),
		uiFileEntry("/home/u/photo.png", 100, now.Add(-80*time.Minute)),
	)...)
	release := make(chan struct{})
	p := newUIThumbProvider(func(ctx context.Context, req thumbhelper.Request) (thumbhelper.Result, error) {
		switch req.Path {
		case "/home/u/photo.png":
			select {
			case <-release:
				return thumbhelper.Result{Status: thumbhelper.StatusOK, Format: thumbhelper.FormatPNG, Width: 8, Height: 6, Data: uiThumbPNG(t)}, nil
			case <-ctx.Done():
				return thumbhelper.Result{}, ctx.Err()
			}
		case "/home/u/bad.png":
			return thumbhelper.Result{Status: thumbhelper.StatusCorrupt}, nil
		default:
			return thumbhelper.Result{Status: thumbhelper.StatusUnsupported}, nil
		}
	})
	h := uiThumbMount(t, fs, p, 1100, 720)
	tt := h.tt
	h.connect("sftp.example.test", "alice", 22)
	if err := tt.Click("大图标视图"); err != nil {
		t.Fatalf("switch to grid: %v", err)
	}
	tt.Frame()
	if err := h.a.EnableThumbnails(); err != nil {
		t.Fatalf("EnableThumbnails: %v", err)
	}
	h.waitFor("helper active for grid", func() bool { return h.a.ThumbnailState.Peek().Active })
	tt.Frame()
	photoCell := shellGridItem(t, tt, "photo.png")
	badCell := shellGridItem(t, tt, "bad.png")
	if n := shellViewCountMagenta(tt.Image(), photoCell.Bounds); n != 0 {
		t.Fatalf("pending grid thumbnail already painted %d magenta pixels", n)
	}
	close(release)
	tab := h.a.BrowserWindows()[0].ActiveTabPeek()
	photo := remote.Entry{Path: "/home/u/photo.png", Name: "photo.png", Size: 100, ModTime: now.Add(-80 * time.Minute), Mode: 0o644, Type: "file"}
	h.waitFor("grid thumbnail delivered", func() bool {
		return h.a.ThumbnailFor(tab, photo).Bitmap != nil
	})
	tt.Frame()
	if n := shellViewCountMagenta(tt.Image(), photoCell.Bounds); n < 5000 {
		t.Fatalf("large grid cell painted only %d magenta thumbnail pixels; want a large thumbnail", n)
	}
	if n := shellViewCountMagenta(tt.Image(), badCell.Bounds); n != 0 {
		t.Fatalf("corrupt image grid cell painted %d magenta pixels", n)
	}
	if !tt.HasExactText("photo.png") || tt.HasExactText("PNG") {
		t.Errorf("grid thumbnail cell should keep only its filename, not detail text; texts=%q", tt.Texts())
	}

	h.a.DisableThumbnails()
	h.waitFor("helper disabled", func() bool { return !h.a.ThumbnailState.Peek().Enabled })
	tt.Frame()
	if n := shellViewCountMagenta(tt.Image(), photoCell.Bounds); n != 0 {
		t.Fatalf("grid thumbnail pixels remained after disabling helper: %d", n)
	}
	if !tt.HasExactText("photo.png") {
		t.Errorf("grid filename disappeared after thumbnail fallback")
	}
	shellTestCheckDiagnostics(t, tt)
}

func TestShellLargeGridRequestsOnlyVisibleThumbnails(t *testing.T) {
	fs := shellTestNewFS()
	now := time.Date(2026, 12, 20, 10, 30, 0, 0, time.UTC)
	entries := make([]remote.Entry, 0, 140)
	for i := 0; i < 140; i++ {
		name := "img-" + string([]byte{byte('0' + (i/100)%10), byte('0' + (i/10)%10), byte('0' + i%10)}) + ".png"
		entries = append(entries, uiFileEntry("/home/u/many/"+name, int64(100+i), now))
	}
	fs.setDir("/home/u/many", entries...)
	release := make(chan struct{})
	p := newUIThumbProvider(func(ctx context.Context, req thumbhelper.Request) (thumbhelper.Result, error) {
		select {
		case <-release:
			return thumbhelper.Result{Status: thumbhelper.StatusOK, Format: thumbhelper.FormatPNG, Width: 8, Height: 6, Data: uiThumbPNG(t)}, nil
		case <-ctx.Done():
			return thumbhelper.Result{}, ctx.Err()
		}
	})
	h := uiThumbMount(t, fs, p, 1000, 620)
	tt := h.tt
	h.connect("sftp.example.test", "alice", 22)
	h.a.NavigateTo("/home/u/many")
	h.waitFor("many directory ready", func() bool {
		return h.a.NavPhase.Peek() == app.NavReady && len(h.a.Entries.Peek()) == 140
	})
	if err := tt.Click("大图标视图"); err != nil {
		t.Fatalf("switch to grid: %v", err)
	}
	tt.Frame()
	if err := h.a.EnableThumbnails(); err != nil {
		t.Fatalf("EnableThumbnails: %v", err)
	}
	h.waitFor("helper active", func() bool { return h.a.ThumbnailState.Peek().Active })
	h.waitFor("visible grid thumbnail requests", func() bool {
		s := p.current()
		if s == nil {
			return false
		}
		reqs, _, _, _ := s.snapshot()
		return len(reqs) >= 2
	})
	time.Sleep(20 * time.Millisecond)
	s := p.current()
	reqs, _, _, _ := s.snapshot()
	if len(reqs) == 0 || len(reqs) >= 45 {
		t.Fatalf("visible-only grid request count = %d, expected a viewport-sized batch", len(reqs))
	}
	for _, req := range reqs {
		if strings.HasSuffix(req.Path, "img-139.png") || strings.HasSuffix(req.Path, "img-120.png") {
			t.Fatalf("offscreen grid item %q was requested before scrolling", req.Path)
		}
	}
	first := shellGridItem(t, tt, "img-000.png")
	for i := 0; i < 40; i++ {
		tt.Scroll(first.Bounds.Center(), 0, 240)
		tt.Frame()
	}
	h.waitFor("later grid rows requested after scrolling", func() bool {
		all, _, _, _ := s.snapshot()
		for _, req := range all {
			base := pathBase(req.Path)
			if len(base) == 11 && strings.HasPrefix(base, "img-") {
				if idx, err := strconv.Atoi(base[4:7]); err == nil && idx >= 100 {
					return true
				}
			}
		}
		return false
	})
	close(release)
	shellTestCheckDiagnostics(t, tt)
}
