package ui

import (
	"slices"
	"testing"

	mygo "github.com/egoist/mygo"
	mgo "github.com/egoist/mygo/ui"

	"linux-file-look/internal/app"
	"linux-file-look/internal/config"
)

func deselectTestConnected(t *testing.T, w, h float32) (*shellTestHarness, *mgo.Tester, *app.BrowserTab) {
	t.Helper()
	harness := shellTestMount(t, shellTestNewFS(), config.Default(), w, h)
	harness.connect("h.example", "u", 22)
	tab := harness.a.BrowserWindows()[0].ActiveTabPeek()
	if tab == nil {
		t.Fatal("no active tab after connecting")
	}
	if tab.CurrentPath.Peek() != "/home/u" || tab.NavPhase.Peek() != app.NavReady {
		t.Fatalf("fixture path=%q nav=%v, want /home/u ready", tab.CurrentPath.Peek(), tab.NavPhase.Peek())
	}
	return harness, harness.tt, tab
}

func deselectWantCleared(t *testing.T, tt *mgo.Tester, tab *app.BrowserTab, role mgo.AccessRole, name string) {
	t.Helper()
	if n := tab.Selected.PeekLen(); n != 0 {
		t.Errorf("expected empty selection, got %d (%v)", n, tab.Selected.PeekKeys())
	}
	if tt.HasText("已选") {
		t.Errorf("status bar should not show 已选 after deselection; texts=%q", tt.Texts())
	}
	shellTestWantDisabled(t, tt, "下载", true)
	if info, ok := tt.AccessByRole(role, name); ok && info.Selected {
		t.Errorf("%q (role=%v) still reports Selected=true after deselection", name, role)
	}
}

func TestTableBlankAreaClearsSelection(t *testing.T) {
	_, tt, tab := deselectTestConnected(t, 1100, 720)
	table, ok := tt.Find("文件列表")
	if !ok {
		t.Fatal("file table not found")
	}
	if table.H < 260 {
		t.Fatalf("file table too short for blank click: %+v", table)
	}
	blank := mgo.Point{X: table.X + table.W/2, Y: table.Y + table.H - 24}

	// File selection.
	if err := tt.Click("app.log"); err != nil {
		t.Fatalf("click app.log: %v", err)
	}
	tt.Frame()
	if row, ok := tt.AccessByRole(mgo.RoleRow, "app.log"); !ok || !row.Selected {
		t.Fatalf("app.log row should be selected: ok=%v row=%+v", ok, row)
	}
	if !tt.HasText("已选 1 项") {
		t.Fatalf("status bar missing 已选 1 项; texts=%q", tt.Texts())
	}
	shellTestWantDisabled(t, tt, "下载", false)

	tt.ClickAt(blank)
	tt.Frame()
	deselectWantCleared(t, tt, tab, mgo.RoleRow, "app.log")

	// Folder selection.
	if err := tt.Click("docs"); err != nil {
		t.Fatalf("click docs: %v", err)
	}
	tt.Frame()
	if row, ok := tt.AccessByRole(mgo.RoleRow, "docs"); !ok || !row.Selected {
		t.Fatalf("docs row should be selected: ok=%v row=%+v", ok, row)
	}
	if !tt.HasText("已选 1 项") {
		t.Fatalf("status bar missing 已选 1 项 for folder; texts=%q", tt.Texts())
	}

	tt.ClickAt(blank)
	tt.Frame()
	deselectWantCleared(t, tt, tab, mgo.RoleRow, "docs")

	shellTestCheckDiagnostics(t, tt)
}

func TestGridBlankAreaClearsSelection(t *testing.T) {
	_, tt, tab := deselectTestConnected(t, 1100, 720)
	if err := tt.Click("大图标视图"); err != nil {
		t.Fatalf("switch to grid: %v", err)
	}
	tt.Frame()

	grid, ok := tt.AccessByRole(mgo.RoleList, "文件网格")
	if !ok {
		t.Fatalf("文件网格 not found; access: %s", shellTestAccessSummary(tt))
	}
	appCell := shellGridItem(t, tt, "app.log")
	docsCell := shellGridItem(t, tt, "docs")
	linkCell := shellGridItem(t, tt, "link")

	below := mgo.Point{X: grid.Bounds.X + grid.Bounds.W/2, Y: grid.Bounds.Y + grid.Bounds.H - 24}
	beside := mgo.Point{X: grid.Bounds.X + grid.Bounds.W - 24, Y: linkCell.Bounds.Y + linkCell.Bounds.H/2}
	if beside.X <= linkCell.Bounds.X+linkCell.Bounds.W {
		t.Fatalf("expected blank space to the right of last card: grid=%+v link=%+v", grid.Bounds, linkCell.Bounds)
	}

	// File selection -> click below cards.
	tt.ClickAt(appCell.Bounds.Center())
	tt.Frame()
	if item := shellGridItem(t, tt, "app.log"); !item.Selected {
		t.Fatalf("app.log grid card should be selected")
	}
	shellTestWantDisabled(t, tt, "下载", false)
	tt.ClickAt(below)
	tt.Frame()
	deselectWantCleared(t, tt, tab, mgo.RoleListItem, "app.log")

	// Folder selection -> click beside cards.
	tt.ClickAt(docsCell.Bounds.Center())
	tt.Frame()
	if item := shellGridItem(t, tt, "docs"); !item.Selected {
		t.Fatalf("docs grid card should be selected")
	}
	tt.ClickAt(beside)
	tt.Frame()
	deselectWantCleared(t, tt, tab, mgo.RoleListItem, "docs")

	shellTestCheckDiagnostics(t, tt)
}

func TestClickOutsideAreasClearSelection(t *testing.T) {
	_, tt, tab := deselectTestConnected(t, 1100, 720)

	newTab := shellTestButton(t, tt, "新建标签页")
	addr, ok := tt.Find("地址栏")
	if !ok {
		t.Fatal("地址栏 not found")
	}
	hidden := shellTestButton(t, tt, "隐藏文件")
	disconnect := shellTestButton(t, tt, "断开")
	home := shellTestButton(t, tt, "家目录")

	sidebarBlank := mgo.Point{X: home.Bounds.X + home.Bounds.W/2, Y: disconnect.Bounds.Y - 40}
	if sidebarBlank.Y <= home.Bounds.Y+home.Bounds.H {
		t.Fatalf("sidebar blank point %+v not below places section", sidebarBlank)
	}
	cases := []struct {
		name string
		pt   mgo.Point
	}{
		{
			name: "status bar blank",
			pt:   mgo.Point{X: 700, Y: 720 - 15},
		},
		{
			name: "sidebar blank",
			pt:   sidebarBlank,
		},
		{
			name: "toolbar blank",
			pt:   mgo.Point{X: hidden.Bounds.X - 3, Y: addr.Y + addr.H/2},
		},
		{
			name: "tab bar blank",
			pt:   mgo.Point{X: newTab.Bounds.X + newTab.Bounds.W + 120, Y: newTab.Bounds.Y + newTab.Bounds.H/2},
		},
		{
			name: "address bar blank",
			pt:   mgo.Point{X: addr.X + addr.W - 8, Y: addr.Y + addr.H/2},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if err := tt.Click("app.log"); err != nil {
				t.Fatalf("select app.log: %v", err)
			}
			tt.Frame()
			if got := tab.Selected.PeekKeys(); !slices.Equal(got, []string{"/home/u/app.log"}) {
				t.Fatalf("selection before %s click = %v, want [/home/u/app.log]", tc.name, got)
			}
			tt.ClickAt(tc.pt)
			tt.Frame()
			deselectWantCleared(t, tt, tab, mgo.RoleRow, "app.log")
			if tc.name == "address bar blank" {
				if !tt.Focused("远程路径") {
					t.Errorf("clicking blank address bar did not open path editor")
				}
				tt.Key(0, mgo.KeyEscape)
				tt.Frame()
			}
		})
	}

	shellTestCheckDiagnostics(t, tt)
}

func TestEscapeClearsSelectionAfterFilter(t *testing.T) {
	t.Run("list view", func(t *testing.T) {
		_, tt, tab := deselectTestConnected(t, 1100, 720)
		if err := tt.Click("app.log"); err != nil {
			t.Fatalf("select app.log: %v", err)
		}
		tt.Frame()

		// Open filter while app.log is selected; move focus back to table rows.
		tab.FilterOpen.Set(true)
		tt.Frame()
		table, ok := tt.Find("文件列表")
		if !ok {
			t.Fatal("file table not found")
		}
		// Re-focus table by clicking row (without losing filter bar).
		if err := tt.Click("app.log"); err != nil {
			t.Fatalf("refocus app.log: %v", err)
		}
		tt.Frame()

		// First Escape closes the filter bar and preserves selection.
		tt.Key(0, mgo.KeyEscape)
		tt.Frame()
		if tab.FilterOpen.Peek() {
			t.Errorf("first Escape should close filter bar")
		}
		if got := tab.Selected.PeekKeys(); !slices.Equal(got, []string{"/home/u/app.log"}) {
			t.Errorf("first Escape should preserve selection, got %v", got)
		}

		// Second Escape clears selection.
		tt.Key(0, mgo.KeyEscape)
		tt.Frame()
		deselectWantCleared(t, tt, tab, mgo.RoleRow, "app.log")
		_ = table
		shellTestCheckDiagnostics(t, tt)
	})

	t.Run("grid view", func(t *testing.T) {
		_, tt, tab := deselectTestConnected(t, 1100, 720)
		if err := tt.Click("大图标视图"); err != nil {
			t.Fatalf("switch to grid: %v", err)
		}
		tt.Frame()
		appCell := shellGridItem(t, tt, "app.log")
		tt.ClickAt(appCell.Bounds.Center())
		tt.Frame()

		tab.FilterOpen.Set(true)
		tt.Frame()
		tt.ClickAt(appCell.Bounds.Center())
		tt.Frame()

		tt.Key(0, mgo.KeyEscape)
		tt.Frame()
		if tab.FilterOpen.Peek() {
			t.Errorf("first Escape in grid should close filter bar")
		}
		if got := tab.Selected.PeekKeys(); !slices.Equal(got, []string{"/home/u/app.log"}) {
			t.Errorf("first Escape in grid should preserve selection, got %v", got)
		}

		tt.Key(0, mgo.KeyEscape)
		tt.Frame()
		deselectWantCleared(t, tt, tab, mgo.RoleListItem, "app.log")
		shellTestCheckDiagnostics(t, tt)
	})
}

func TestSelectionPreservedForToolbarRightClickAndModifiedClicks(t *testing.T) {
	oldSave := saveDownloadDialog
	t.Cleanup(func() { saveDownloadDialog = oldSave })
	downloadCalled := make(chan string, 1)
	saveDownloadDialog = func(opts mygo.SaveDialogOptions) (string, error) {
		select {
		case downloadCalled <- opts.DefaultPath:
		default:
		}
		return "", nil // cancel save dialog
	}

	h, tt, tab := deselectTestConnected(t, 1100, 720)
	selectAppLog := func() {
		t.Helper()
		if err := tt.Click("app.log"); err != nil {
			t.Fatalf("click app.log: %v", err)
		}
		tt.Frame()
		if got := tab.Selected.PeekKeys(); !slices.Equal(got, []string{"/home/u/app.log"}) {
			t.Fatalf("selection = %v, want [/home/u/app.log]", got)
		}
	}

	// Toolbar actions keep selection intact.
	selectAppLog()
	if err := tt.Click("下载"); err != nil {
		t.Fatalf("click 下载: %v", err)
	}
	h.waitFor("download dialog opened", func() bool { return len(downloadCalled) == 1 })
	tt.Frame()
	if got := tab.Selected.PeekKeys(); !slices.Equal(got, []string{"/home/u/app.log"}) {
		t.Errorf("下载 cleared selection prematurely: %v", got)
	}

	if err := tt.Click("隐藏文件"); err != nil {
		t.Fatalf("click 隐藏文件: %v", err)
	}
	tt.Frame()
	if got := tab.Selected.PeekKeys(); !slices.Equal(got, []string{"/home/u/app.log"}) {
		t.Errorf("隐藏文件 cleared selection: %v", got)
	}

	if err := tt.Click("大图标视图"); err != nil {
		t.Fatalf("click 大图标视图: %v", err)
	}
	tt.Frame()
	if got := tab.Selected.PeekKeys(); !slices.Equal(got, []string{"/home/u/app.log"}) {
		t.Errorf("大图标视图 cleared selection: %v", got)
	}

	if err := tt.Click("列表视图"); err != nil {
		t.Fatalf("click 列表视图: %v", err)
	}
	tt.Frame()
	if got := tab.Selected.PeekKeys(); !slices.Equal(got, []string{"/home/u/app.log"}) {
		t.Errorf("列表视图 cleared selection: %v", got)
	}

	if err := tt.Click("排序"); err != nil {
		t.Fatalf("click 排序: %v", err)
	}
	tt.Frame()
	if got := tab.Selected.PeekKeys(); !slices.Equal(got, []string{"/home/u/app.log"}) {
		t.Errorf("排序 cleared selection: %v", got)
	}
	tt.CloseMenu()
	tt.Frame()

	// Right-click on selected row and on blank area must not clear selection.
	if row, ok := tt.AccessByRole(mgo.RoleRow, "app.log"); !ok {
		t.Fatal("app.log row missing")
	} else {
		tt.RightClickAt(row.Bounds.Center())
		tt.Frame()
		if got := tab.Selected.PeekKeys(); !slices.Equal(got, []string{"/home/u/app.log"}) {
			t.Errorf("right-click on selected row cleared selection: %v", got)
		}
		tt.CloseMenu()
		tt.Frame()
	}

	table, ok := tt.Find("文件列表")
	if !ok {
		t.Fatal("file table not found")
	}
	blank := mgo.Point{X: table.X + table.W/2, Y: table.Y + table.H - 24}
	tt.RightClickAt(blank)
	tt.Frame()
	if got := tab.Selected.PeekKeys(); !slices.Equal(got, []string{"/home/u/app.log"}) {
		t.Errorf("right-click on blank area cleared selection: %v", got)
	}
	tt.CloseMenu()
	tt.Frame()

	// Ctrl-click and Shift-click on blank area must not clear selection.
	for _, mod := range []struct {
		name string
		m    mgo.Modifiers
	}{
		{"ctrl", mgo.Ctrl},
		{"shift", mgo.Shift},
	} {
		tt.HoldModifiers(mod.m)
		tt.ClickAt(blank)
		tt.HoldModifiers(0)
		tt.Frame()
		if got := tab.Selected.PeekKeys(); !slices.Equal(got, []string{"/home/u/app.log"}) {
			t.Errorf("%s-click on blank area cleared selection: %v", mod.name, got)
		}
	}

	// Same checks for GridView blank area.
	if err := tt.Click("大图标视图"); err != nil {
		t.Fatalf("switch to grid: %v", err)
	}
	tt.Frame()
	grid, ok := tt.AccessByRole(mgo.RoleList, "文件网格")
	if !ok {
		t.Fatal("文件网格 not found")
	}
	gridBlank := mgo.Point{X: grid.Bounds.X + grid.Bounds.W/2, Y: grid.Bounds.Y + grid.Bounds.H - 24}
	tt.RightClickAt(gridBlank)
	tt.Frame()
	if got := tab.Selected.PeekKeys(); !slices.Equal(got, []string{"/home/u/app.log"}) {
		t.Errorf("right-click on grid blank cleared selection: %v", got)
	}
	tt.CloseMenu()
	tt.Frame()
	for _, mod := range []struct {
		name string
		m    mgo.Modifiers
	}{
		{"ctrl", mgo.Ctrl},
		{"shift", mgo.Shift},
	} {
		tt.HoldModifiers(mod.m)
		tt.ClickAt(gridBlank)
		tt.HoldModifiers(0)
		tt.Frame()
		if got := tab.Selected.PeekKeys(); !slices.Equal(got, []string{"/home/u/app.log"}) {
			t.Errorf("%s-click on grid blank cleared selection: %v", mod.name, got)
		}
	}

	shellTestCheckDiagnostics(t, tt)
}
