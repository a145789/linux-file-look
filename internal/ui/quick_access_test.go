package ui

import (
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"testing"

	mgo "github.com/egoist/mygo/ui"

	"linux-file-look/internal/app"
	"linux-file-look/internal/config"
	"linux-file-look/internal/remote"
)

// quickAccessTestConfig returns two saved profiles (p1 alpha, p2 beta) with
// no pins; tests set LastConnectionID and QuickAccess as needed.
func quickAccessTestConfig() config.Config {
	cfg := config.Default()
	cfg.Connections = []config.Connection{
		{ID: "p1", Name: "alpha", Host: "alpha.example", Port: 22, Username: "alice", AuthMethod: config.AuthPassword},
		{ID: "p2", Name: "beta", Host: "beta.example", Port: 22, Username: "bob", AuthMethod: config.AuthPassword},
	}
	return cfg
}

// quickAccessConnect submits the saved profile with id (supplying the
// in-memory password) and waits until it is connected with a ready listing.
func quickAccessConnect(t *testing.T, h *shellTestHarness, id string) {
	t.Helper()
	p, ok := h.a.ConnectionByID(id)
	if !ok {
		t.Fatalf("saved profile %q not found", id)
	}
	_, err := h.a.SubmitConnection(app.ConnectionInput{
		ID: p.ID, Name: p.Name, Host: p.Host, Port: p.Port, Username: p.Username,
		AuthMethod: config.AuthPassword, Password: "pw",
	})
	if err != nil {
		t.Fatalf("SubmitConnection(%q): %v", id, err)
	}
	h.waitFor("connected as "+id, func() bool {
		ap := h.a.ActiveProfile.Peek()
		return h.a.Phase.Peek() == app.PhaseConnected && ap != nil && ap.ID == id &&
			h.a.BrowserWindows()[0].ActiveTabPeek().NavPhase.Peek() == app.NavReady
	})
}

// quickAccessSidebarButton finds a visible button inside the 200 DIP sidebar.
// Quick Access rows share their basename with file-table rows and breadcrumb
// buttons, so tests must filter by the sidebar's x range instead of using
// AccessByRole alone.
func quickAccessSidebarButton(tt *mgo.Tester, name string) (mgo.AccessInfo, bool) {
	for _, info := range tt.AccessAll() {
		if info.Role == mgo.RoleButton && info.Name == name &&
			info.Bounds.W > 0 && info.Bounds.H > 0 &&
			info.Bounds.X >= 0 && info.Bounds.X < 200 && info.Bounds.X+info.Bounds.W <= 205 {
			return info, true
		}
	}
	return mgo.AccessInfo{}, false
}

func TestQuickAccessLabel(t *testing.T) {
	cases := map[string]string{
		"/":            "/",
		"/home/u":      "u",
		"/home/u/docs": "docs",
		"/var/log":     "log",
		"/路径/文档":       "文档",
	}
	for dir, want := range cases {
		if got := quickAccessLabel(dir); got != want {
			t.Errorf("quickAccessLabel(%q) = %q, want %q", dir, got, want)
		}
	}
}

func TestQuickAccessDisplayLabelsDisambiguate(t *testing.T) {
	labels := quickAccessDisplayLabels([]string{"/var/log/nginx", "/etc/nginx", "/home/alice"})
	if labels["/var/log/nginx"] != "log/nginx" || labels["/etc/nginx"] != "etc/nginx" || labels["/home/alice"] != "alice" {
		t.Fatalf("quickAccessDisplayLabels = %#v", labels)
	}
}

func TestQuickAccessSidebarLoadsFromConfigNavigatesAndIsolatesProfiles(t *testing.T) {
	fs := shellTestNewFS()
	cfg := quickAccessTestConfig()
	cfg.LastConnectionID = "p1"
	cfg.QuickAccess = map[string][]string{
		"p1": {"/var/log/"},
		"p2": {"/home/u/docs"},
	}
	h := shellTestMount(t, fs, cfg, 1280, 800)
	tt := h.tt

	// Disconnected: the last profile's pin is listed (in canonical form) but
	// disabled, and p2's pin is not shown.
	if !tt.HasExactText("快速访问") {
		t.Fatalf("快速访问 section missing before connecting; texts: %q", tt.Texts())
	}
	logBtn, ok := quickAccessSidebarButton(tt, "log")
	if !ok {
		t.Fatalf("pinned 'log' row missing while disconnected; access: %s", shellTestAccessSummary(tt))
	}
	if !logBtn.Disabled {
		t.Errorf("quick access row should be disabled while disconnected: %+v", logBtn)
	}
	if logBtn.Description != "/var/log" {
		t.Errorf("quick access row tooltip = %q, want /var/log", logBtn.Description)
	}
	if _, ok := quickAccessSidebarButton(tt, "docs"); ok {
		t.Error("p2's pin must not appear while p1 is the displayed profile")
	}
	if raw, err := os.ReadFile(h.cfgPath); err != nil || string(raw) != h.initialRaw {
		t.Errorf("mounting the view changed config.json: err=%v", err)
	}

	// Connecting p1 enables its pin.
	quickAccessConnect(t, h, "p1")
	logBtn, ok = quickAccessSidebarButton(tt, "log")
	if !ok || logBtn.Disabled {
		t.Fatalf("pinned 'log' row should be enabled after connecting: ok=%v info=%+v", ok, logBtn)
	}
	if logBtn.Checked {
		t.Errorf("pinned 'log' row must not be highlighted before navigating there: %+v", logBtn)
	}
	if _, ok := quickAccessSidebarButton(tt, "docs"); ok {
		t.Error("p2's pin appeared in p1's sidebar")
	}

	// Clicking the row navigates the active tab and highlights the current
	// directory's row.
	tt.ClickAt(logBtn.Bounds.Center())
	h.waitFor("/var/log ready", func() bool {
		tab := h.a.BrowserWindows()[0].ActiveTabPeek()
		return tab.CurrentPath.Peek() == "/var/log" && tab.NavPhase.Peek() == app.NavReady
	})
	logBtn, ok = quickAccessSidebarButton(tt, "log")
	if !ok || !logBtn.Checked {
		t.Errorf("the current directory's quick access row should be highlighted: ok=%v info=%+v", ok, logBtn)
	}
	if got := h.a.CurrentPath.Peek(); got != "/var/log" {
		t.Errorf("active tab path after clicking quick access = %q, want /var/log", got)
	}

	// The same sidebar keeps working for the other navigation rows and the
	// active tab follows them too.
	if err := tt.Click("家目录"); err != nil {
		t.Fatalf("click 家目录: %v", err)
	}
	h.waitFor("home ready", func() bool {
		tab := h.a.BrowserWindows()[0].ActiveTabPeek()
		return tab.CurrentPath.Peek() == "/home/u" && tab.NavPhase.Peek() == app.NavReady
	})
	if logBtn, _ := quickAccessSidebarButton(tt, "log"); logBtn.Checked {
		t.Error("quick access row stayed highlighted after leaving its directory")
	}

	// p2's config entry was never touched by p1's session.
	if got := h.savedConfig().QuickAccess; !reflect.DeepEqual(got, map[string][]string{
		"p1": {"/var/log"},
		"p2": {"/home/u/docs"},
	}) {
		t.Errorf("saved QuickAccess after p1 navigation = %#v", got)
	}

	// Disconnecting keeps p1's pin visible but disabled.
	h.a.Disconnect()
	tt.Frame()
	logBtn, ok = quickAccessSidebarButton(tt, "log")
	if !ok || !logBtn.Disabled {
		t.Errorf("after disconnect 'log' should stay listed and disabled: ok=%v info=%+v", ok, logBtn)
	}
	if _, ok := quickAccessSidebarButton(tt, "docs"); ok {
		t.Error("p2's pin leaked into the disconnected sidebar")
	}

	// Switching to p2 shows only p2's pin; clicking it navigates the active
	// tab of the same window.
	quickAccessConnect(t, h, "p2")
	if _, ok := quickAccessSidebarButton(tt, "log"); ok {
		t.Error("p1's pin is still shown after switching to p2")
	}
	docsBtn, ok := quickAccessSidebarButton(tt, "docs")
	if !ok || docsBtn.Disabled {
		t.Fatalf("p2's pinned 'docs' row should be enabled: ok=%v info=%+v", ok, docsBtn)
	}
	if docsBtn.Description != "/home/u/docs" {
		t.Errorf("docs quick access tooltip = %q, want /home/u/docs", docsBtn.Description)
	}
	tt.ClickAt(docsBtn.Bounds.Center())
	h.waitFor("/home/u/docs ready", func() bool {
		tab := h.a.BrowserWindows()[0].ActiveTabPeek()
		return tab.CurrentPath.Peek() == "/home/u/docs" && tab.NavPhase.Peek() == app.NavReady
	})
	if docsBtn, _ := quickAccessSidebarButton(tt, "docs"); !docsBtn.Checked {
		t.Error("docs quick access row should be highlighted after navigating to it")
	}
	shellTestCheckDiagnostics(t, tt)
}

func TestQuickAccessContextMenusPinUnpinAndSidebarUpdates(t *testing.T) {
	fs := shellTestNewFS()
	cfg := quickAccessTestConfig()
	cfg.LastConnectionID = "p1"
	h := shellTestMount(t, fs, cfg, 1280, 800)
	tt := h.tt
	quickAccessConnect(t, h, "p1")

	// A directory row's context menu offers pinning.
	docsRow, ok := tt.AccessByRole(mgo.RoleRow, "docs")
	if !ok {
		t.Fatalf("docs table row missing; access: %s", shellTestAccessSummary(tt))
	}
	tt.RightClickAt(docsRow.Bounds.Center())
	tt.Frame()
	items := shellTestMenuItems(tt)
	if enabled, ok := items["固定到快速访问"]; !ok || !enabled {
		t.Fatalf("directory row menu should offer enabled 固定到快速访问; menu=%q items=%v", tt.Menu(), items)
	}
	if _, ok := items["从快速访问取消固定"]; ok {
		t.Errorf("an unpinned directory shows 从快速访问取消固定: %v", items)
	}
	if err := tt.ChooseMenuItem("固定到快速访问"); err != nil {
		t.Fatalf("choose 固定到快速访问: %v", err)
	}
	tt.Frame()

	// The sidebar updates at once and the pin is persisted for p1 only.
	if got, want := h.a.QuickAccessPaths.Peek(), []string{"/home/u/docs"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("QuickAccessPaths after pin = %#v, want %#v", got, want)
	}
	if got, want := h.savedConfig().QuickAccess["p1"], []string{"/home/u/docs"}; !reflect.DeepEqual(got, want) {
		t.Errorf("saved QuickAccess[p1] after pin = %#v, want %#v", got, want)
	}
	docsBtn, ok := quickAccessSidebarButton(tt, "docs")
	if !ok || docsBtn.Disabled {
		t.Fatalf("pinned 'docs' row missing or disabled in the sidebar: ok=%v info=%+v", ok, docsBtn)
	}
	if docsBtn.Description != "/home/u/docs" {
		t.Errorf("docs quick access tooltip = %q", docsBtn.Description)
	}

	// The same directory row now offers unpinning, which removes the pin and
	// its sidebar row immediately.
	docsRow, _ = tt.AccessByRole(mgo.RoleRow, "docs")
	tt.RightClickAt(docsRow.Bounds.Center())
	tt.Frame()
	items = shellTestMenuItems(tt)
	if enabled, ok := items["从快速访问取消固定"]; !ok || !enabled {
		t.Fatalf("pinned directory row menu should offer enabled 从快速访问取消固定; menu=%q items=%v", tt.Menu(), items)
	}
	if _, ok := items["固定到快速访问"]; ok {
		t.Errorf("a pinned directory still shows 固定到快速访问: %v", items)
	}
	if err := tt.ChooseMenuItem("从快速访问取消固定"); err != nil {
		t.Fatalf("choose 从快速访问取消固定: %v", err)
	}
	tt.Frame()
	if _, ok := quickAccessSidebarButton(tt, "docs"); ok {
		t.Error("sidebar row did not disappear after 从快速访问取消固定")
	}
	if tt.HasExactText("快速访问") {
		t.Error("empty Quick Access section should be hidden")
	}
	if got := h.a.QuickAccessPaths.Peek(); len(got) != 0 {
		t.Errorf("QuickAccessPaths after unpin = %#v, want empty", got)
	}
	if got := h.savedConfig().QuickAccess["p1"]; len(got) != 0 {
		t.Errorf("saved QuickAccess[p1] after unpin = %#v, want empty", got)
	}

	// A file row never offers the Quick Access commands.
	if err := tt.RightClick("app.log"); err != nil {
		t.Fatalf("right-click app.log: %v", err)
	}
	tt.Frame()
	items = shellTestMenuItems(tt)
	for _, label := range []string{"固定到快速访问", "从快速访问取消固定"} {
		if _, ok := items[label]; ok {
			t.Errorf("file row menu exposes %q: %v", label, items)
		}
	}
	tt.CloseMenu()

	table, ok := tt.Find("文件列表")
	if !ok {
		t.Fatalf("file table not found")
	}
	blank := mgo.Point{X: table.X + table.W/2, Y: table.Y + table.H - 12}

	// A single selected file is not a directory target for blank-area menus.
	if err := tt.Click("app.log"); err != nil {
		t.Fatalf("select app.log: %v", err)
	}
	tt.Frame()
	tt.RightClickAt(blank)
	tt.Frame()
	items = shellTestMenuItems(tt)
	for _, label := range []string{"固定到快速访问", "从快速访问取消固定"} {
		if _, ok := items[label]; ok {
			t.Errorf("blank-area menu with a selected file exposes %q: %v", label, items)
		}
	}
	tt.CloseMenu()

	// With nothing selected, the blank-area menu pins the current directory.
	h.a.Selected.Clear()
	tt.Frame()
	tt.RightClickAt(blank)
	tt.Frame()
	items = shellTestMenuItems(tt)
	if enabled, ok := items["固定到快速访问"]; !ok || !enabled {
		t.Fatalf("blank area should offer enabled 固定到快速访问 for the current directory; menu=%q items=%v", tt.Menu(), items)
	}
	if err := tt.ChooseMenuItem("固定到快速访问"); err != nil {
		t.Fatalf("choose 固定到快速访问 for current directory: %v", err)
	}
	tt.Frame()
	if got, want := h.a.QuickAccessPaths.Peek(), []string{"/home/u"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("QuickAccessPaths after pinning current directory = %#v, want %#v", got, want)
	}
	homePin, ok := quickAccessSidebarButton(tt, "u")
	if !ok || homePin.Disabled {
		t.Fatalf("current-directory pin 'u' missing or disabled in sidebar: ok=%v info=%+v", ok, homePin)
	}
	if homePin.Description != "/home/u" {
		t.Errorf("current-directory pin tooltip = %q, want /home/u", homePin.Description)
	}

	// The same blank area now shows the unpin command for /home/u.
	tt.RightClickAt(blank)
	tt.Frame()
	items = shellTestMenuItems(tt)
	if enabled, ok := items["从快速访问取消固定"]; !ok || !enabled {
		t.Fatalf("blank area should offer enabled 从快速访问取消固定 for the pinned current directory; menu=%q items=%v", tt.Menu(), items)
	}
	if err := tt.ChooseMenuItem("从快速访问取消固定"); err != nil {
		t.Fatalf("choose 从快速访问取消固定 for current directory: %v", err)
	}
	tt.Frame()
	if got := h.a.QuickAccessPaths.Peek(); len(got) != 0 {
		t.Errorf("QuickAccessPaths after unpinning current directory = %#v, want empty", got)
	}

	// A single selected directory is the pin target of the blank-area menu.
	docsRow, _ = tt.AccessByRole(mgo.RoleRow, "docs")
	tt.ClickAt(docsRow.Bounds.Center())
	tt.Frame()
	if got := sortedStringKeys(h.a.Selected.PeekKeys()); !slices.Equal(got, []string{"/home/u/docs"}) {
		t.Fatalf("selection after clicking docs row = %v, want [/home/u/docs]", got)
	}
	tt.RightClickAt(blank)
	tt.Frame()
	items = shellTestMenuItems(tt)
	if enabled, ok := items["固定到快速访问"]; !ok || !enabled {
		t.Fatalf("blank area with a selected directory should offer enabled 固定到快速访问; menu=%q items=%v", tt.Menu(), items)
	}
	if err := tt.ChooseMenuItem("固定到快速访问"); err != nil {
		t.Fatalf("choose 固定到快速访问 for selected directory: %v", err)
	}
	tt.Frame()
	if got, want := h.a.QuickAccessPaths.Peek(), []string{"/home/u/docs"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("QuickAccessPaths after pinning selected directory = %#v, want %#v", got, want)
	}
	tt.RightClickAt(blank)
	tt.Frame()
	items = shellTestMenuItems(tt)
	if enabled, ok := items["从快速访问取消固定"]; !ok || !enabled {
		t.Fatalf("blank area with the pinned selected directory should offer enabled 从快速访问取消固定; menu=%q items=%v", tt.Menu(), items)
	}
	if err := tt.ChooseMenuItem("从快速访问取消固定"); err != nil {
		t.Fatalf("choose 从快速访问取消固定 for selected directory: %v", err)
	}
	tt.Frame()
	if got := h.a.QuickAccessPaths.Peek(); len(got) != 0 {
		t.Errorf("QuickAccessPaths after unpinning selected directory = %#v, want empty", got)
	}

	// A Quick Access sidebar row's own context menu offers 取消固定; choosing
	// it removes the row and persisted pin immediately.
	docsRow, _ = tt.AccessByRole(mgo.RoleRow, "docs")
	tt.RightClickAt(docsRow.Bounds.Center())
	tt.Frame()
	if err := tt.ChooseMenuItem("固定到快速访问"); err != nil {
		t.Fatalf("pin docs before sidebar-row menu check: %v", err)
	}
	tt.Frame()
	docsBtn, ok = quickAccessSidebarButton(tt, "docs")
	if !ok {
		t.Fatalf("pin did not add a sidebar row; access: %s", shellTestAccessSummary(tt))
	}
	tt.RightClickAt(docsBtn.Bounds.Center())
	tt.Frame()
	if got := tt.Menu(); !slices.Equal(got, []string{"在新标签页打开", "在新窗口打开", "打开 Shell", "-", "取消固定"}) {
		t.Fatalf("quick access row context menu = %q, want [在新标签页打开 在新窗口打开 打开 Shell - 取消固定]", got)
	}
	items = shellTestMenuItems(tt)
	if enabled, ok := items["取消固定"]; !ok || !enabled {
		t.Fatalf("sidebar 取消固定 should be enabled while connected: %v", items)
	}
	if err := tt.ChooseMenuItem("取消固定"); err != nil {
		t.Fatalf("choose sidebar 取消固定: %v", err)
	}
	tt.Frame()
	if _, ok := quickAccessSidebarButton(tt, "docs"); ok {
		t.Error("sidebar row still present after 取消固定")
	}
	if got := h.a.QuickAccessPaths.Peek(); len(got) != 0 {
		t.Errorf("QuickAccessPaths after sidebar 取消固定 = %#v, want empty", got)
	}
	if got := h.savedConfig().QuickAccess["p1"]; len(got) != 0 {
		t.Errorf("saved QuickAccess[p1] after sidebar 取消固定 = %#v, want empty", got)
	}

	// Disconnected blank-area menu shows the pin command disabled.
	h.a.Disconnect()
	tt.Frame()
	if err := tt.RightClick("连接到 Linux 主机后，可在这里只读浏览远程文件。"); err != nil {
		t.Fatalf("right-click disconnected pane: %v", err)
	}
	tt.Frame()
	items = shellTestMenuItems(tt)
	if enabled, ok := items["固定到快速访问"]; !ok || enabled {
		t.Fatalf("disconnected menu should show 固定到快速访问 disabled; menu=%q items=%v", tt.Menu(), items)
	}
	tt.CloseMenu()
	tt.Frame()
	shellTestCheckDiagnostics(t, tt)
}

func TestQuickAccessSidebarAfterDropAndReconnect(t *testing.T) {
	fs := shellTestNewFS()
	cfg := quickAccessTestConfig()
	cfg.LastConnectionID = "p1"
	cfg.QuickAccess = map[string][]string{"p1": {"/var/log"}}
	h := shellTestMount(t, fs, cfg, 1000, 640)
	tt := h.tt
	quickAccessConnect(t, h, "p1")

	// Transport loss: the pin stays listed but disabled.
	fs.setListError("/home/u", remote.Wrap(remote.KindDisconnected, "list", errors.New("link lost")))
	if err := tt.Click("刷新"); err != nil {
		t.Fatalf("click 刷新: %v", err)
	}
	h.waitFor("transport drop", func() bool {
		return h.a.Phase.Peek() == app.PhaseDisconnected && h.a.RetryAvailable.Peek()
	})
	logBtn, ok := quickAccessSidebarButton(tt, "log")
	if !ok || !logBtn.Disabled {
		t.Fatalf("after drop 'log' should stay listed and disabled: ok=%v info=%+v", ok, logBtn)
	}
	if got, want := h.a.QuickAccessPaths.Peek(), []string{"/var/log"}; !reflect.DeepEqual(got, want) {
		t.Errorf("QuickAccessPaths after drop = %#v, want %#v", got, want)
	}

	// Reconnecting the same profile enables the pin again and it navigates.
	fs.setListError("/home/u", nil)
	if err := h.a.Reconnect(); err != nil {
		t.Fatalf("Reconnect: %v", err)
	}
	h.waitFor("reconnected", func() bool {
		return h.a.Phase.Peek() == app.PhaseConnected &&
			h.a.BrowserWindows()[0].ActiveTabPeek().NavPhase.Peek() == app.NavReady
	})
	logBtn, ok = quickAccessSidebarButton(tt, "log")
	if !ok || logBtn.Disabled {
		t.Fatalf("after reconnect 'log' should be enabled: ok=%v info=%+v", ok, logBtn)
	}
	tt.ClickAt(logBtn.Bounds.Center())
	h.waitFor("/var/log after reconnect", func() bool {
		tab := h.a.BrowserWindows()[0].ActiveTabPeek()
		return tab.CurrentPath.Peek() == "/var/log" && tab.NavPhase.Peek() == app.NavReady
	})
	shellTestCheckDiagnostics(t, tt)
}

func TestQuickAccessLayoutKeepsSidebarAndListUsable(t *testing.T) {
	for _, size := range []struct{ w, h float32 }{{900, 560}, {1280, 800}} {
		t.Run(fmt.Sprintf("%.0fx%.0f", size.w, size.h), func(t *testing.T) {
			fs := shellTestNewFS()
			cfg := quickAccessTestConfig()
			cfg.LastConnectionID = "p1"
			pins := []string{"/home/u/docs", "/var/log"}
			names := []string{"docs", "log"}
			for i := 1; i <= 8; i++ {
				p := fmt.Sprintf("/srv/projects/app-%02d", i)
				pins = append(pins, p)
				names = append(names, fmt.Sprintf("app-%02d", i))
			}
			cfg.QuickAccess = map[string][]string{"p1": pins}
			h := shellTestMount(t, fs, cfg, size.w, size.h)
			tt := h.tt
			quickAccessConnect(t, h, "p1")

			// The sidebar's fixed controls stay inside the sidebar and window.
			home := shellTestButton(t, tt, "家目录")
			root := shellTestButton(t, tt, "根目录 /")
			manage := shellTestButton(t, tt, "管理连接…")
			for _, info := range []mgo.AccessInfo{home, root, manage} {
				shellTestCheckInside(t, info.Bounds, size.w, size.h, "sidebar "+info.Name)
				if info.Bounds.X+info.Bounds.W > 205 {
					t.Errorf("sidebar button %q leaves the 200 DIP sidebar: %+v", info.Name, info.Bounds)
				}
			}
			if shellTestOverlaps(manage.Bounds, home.Bounds) || shellTestOverlaps(manage.Bounds, root.Bounds) {
				t.Errorf("管理连接… overlaps the place rows: manage=%+v home=%+v root=%+v", manage.Bounds, home.Bounds, root.Bounds)
			}

			// The file list keeps the space beside the sidebar.
			table, ok := tt.Find("文件列表")
			if !ok {
				t.Fatalf("file table missing; texts: %q", tt.Texts())
			}
			shellTestCheckInside(t, table, size.w, size.h, "file table")
			if table.X < 199.5 {
				t.Errorf("file table %+v overlaps the 200 DIP sidebar", table)
			}
			if shellTestOverlaps(table, manage.Bounds) {
				t.Errorf("file table %+v overlaps 管理连接… %+v", table, manage.Bounds)
			}
			if _, ok := tt.AccessByRole(mgo.RoleRow, "app.log"); !ok {
				t.Errorf("file rows are not visible beside the pinned sidebar; texts: %q", tt.Texts())
			}

			// Visible pinned rows stay within the sidebar, inside the window
			// and above the anchored manage button; they never overlap it.
			visible := 0
			for _, name := range names {
				info, ok := quickAccessSidebarButton(tt, name)
				if !ok {
					continue
				}
				visible++
				shellTestCheckInside(t, info.Bounds, size.w, size.h, "quick access row "+name)
				if info.Bounds.X+info.Bounds.W > 205 {
					t.Errorf("quick access row %q leaves the 200 DIP sidebar: %+v", name, info.Bounds)
				}
				if shellTestOverlaps(info.Bounds, manage.Bounds) || info.Bounds.Y+info.Bounds.H > manage.Bounds.Y+0.5 {
					t.Errorf("quick access row %q %+v runs into 管理连接… %+v", name, info.Bounds, manage.Bounds)
				}
			}
			if visible == 0 {
				t.Fatalf("no quick access rows visible; access: %s", shellTestAccessSummary(tt))
			}

			// Pins and saved connections share one scrolling pane: scrolling
			// down reveals the saved profile, scrolling back up reveals the
			// first pinned row again.
			scrollAt := mgo.Point{X: 100, Y: (home.Bounds.Y + manage.Bounds.Y) / 2}
			alphaVisible := func() bool {
				info, ok := quickAccessSidebarButton(tt, "alpha")
				return ok && info.Bounds.H >= 20
			}
			for i := 0; i < 40 && !alphaVisible(); i++ {
				tt.Scroll(scrollAt, 0, 40)
			}
			alpha, ok := quickAccessSidebarButton(tt, "alpha")
			if !ok || alpha.Bounds.H < 20 {
				t.Fatalf("saved profile alpha not reachable by scrolling the sidebar; access: %s", shellTestAccessSummary(tt))
			}
			shellTestCheckInside(t, alpha.Bounds, size.w, size.h, "saved profile alpha")
			if shellTestOverlaps(alpha.Bounds, manage.Bounds) {
				t.Errorf("saved profile alpha %+v overlaps 管理连接… %+v", alpha.Bounds, manage.Bounds)
			}
			manageAfter := shellTestButton(t, tt, "管理连接…")
			shellTestCheckInside(t, manageAfter.Bounds, size.w, size.h, "管理连接… after scrolling")
			if !reflect.DeepEqual(manageAfter.Bounds, manage.Bounds) {
				t.Errorf("管理连接… moved while scrolling the sidebar: %+v -> %+v", manage.Bounds, manageAfter.Bounds)
			}

			docsVisible := func() bool {
				info, ok := quickAccessSidebarButton(tt, "docs")
				return ok && info.Bounds.H >= 20
			}
			for i := 0; i < 40 && !docsVisible(); i++ {
				tt.Scroll(scrollAt, 0, -40)
			}
			docs, ok := quickAccessSidebarButton(tt, "docs")
			if !ok || docs.Bounds.H < 20 {
				t.Fatalf("first pinned row did not return after scrolling back up; access: %s", shellTestAccessSummary(tt))
			}
			shellTestCheckInside(t, docs.Bounds, size.w, size.h, "quick access row docs after scrolling")
			shellTestCheckDiagnostics(t, tt)
		})
	}
}
