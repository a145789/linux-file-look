package ui

import (
	"slices"
	"testing"

	mgo "github.com/egoist/mygo/ui"

	"linux-file-look/internal/app"
	"linux-file-look/internal/config"
)

// ---------------------------------------------------------------------------
// Address bar blur regression helpers
// ---------------------------------------------------------------------------

// addressBlurConnected mounts the shell connected to the fixture's home
// directory (/home/u), where the address bar starts editing. The trailing UI
// diagnostics are checked by each test once it is done.
func addressBlurConnected(t *testing.T) (*shellTestHarness, *mgo.Tester, *app.BrowserTab) {
	t.Helper()
	h := shellTestMount(t, shellTestNewFS(), config.Default(), 1000, 640)
	h.connect("h.example", "u", 22)
	tt := h.tt
	tab := h.a.BrowserWindows()[0].ActiveTabPeek()
	if tab == nil {
		t.Fatal("no active tab after connecting")
	}
	if tab.CurrentPath.Peek() != "/home/u" || tab.NavPhase.Peek() != app.NavReady {
		t.Fatalf("fixture path=%q nav=%v, want /home/u ready", tab.CurrentPath.Peek(), tab.NavPhase.Peek())
	}
	return h, tt, tab
}

// addressBlurStartWithShortcut presses Ctrl+L and checks the editor opened on
// the committed path with its text focused and fully selected.
func addressBlurStartWithShortcut(t *testing.T, tt *mgo.Tester, wantValue string) mgo.AccessInfo {
	t.Helper()
	tt.Key(mgo.Ctrl, mgo.KeyL)
	tt.Frame()
	field, ok := tt.AccessByRole(mgo.RoleTextField, "远程路径")
	if !ok {
		t.Fatalf("Ctrl+L did not show the address field; texts: %q", tt.Texts())
	}
	if field.Value != wantValue {
		t.Fatalf("address field value = %q, want %q", field.Value, wantValue)
	}
	if !tt.Focused("远程路径") {
		t.Fatalf("address field is not focused after Ctrl+L")
	}
	if active, _ := tt.TextInputActive(); !active {
		t.Fatalf("address field does not take text input after Ctrl+L")
	}
	return field
}

// addressBlurWantHome asserts that the address bar left editing, shows the
// breadcrumbs of /home/u again, and that losing focus did not navigate,
// reload or touch history.
func addressBlurWantHome(t *testing.T, tt *mgo.Tester, tab *app.BrowserTab) {
	t.Helper()
	if tt.HasExactText("远程路径") {
		t.Errorf("address editor still shown after losing focus; texts: %q", tt.Texts())
	}
	if _, ok := tt.Find("远程路径"); ok {
		t.Errorf("address field still mounted after losing focus")
	}
	if active, _ := tt.TextInputActive(); active {
		t.Errorf("text input still active after the address field lost focus")
	}
	if tt.Focused("远程路径") {
		t.Errorf("removed address field still reports focus")
	}
	for _, crumb := range []string{"/", "home", "u"} {
		if _, ok := tt.AccessByRole(mgo.RoleButton, crumb); !ok {
			t.Errorf("breadcrumb button %q missing after blur; access: %s", crumb, shellTestAccessSummary(tt))
		}
	}
	if got := tab.CurrentPath.Peek(); got != "/home/u" {
		t.Errorf("current path = %q after blur, want /home/u", got)
	}
	if got := tab.NavPhase.Peek(); got != app.NavReady {
		t.Errorf("nav phase = %v after blur, want ready", got)
	}
	if got := tab.NavError.Peek(); got != "" {
		t.Errorf("nav error = %q after blur, want none", got)
	}
	if tab.CanBack.Peek() || tab.CanForward.Peek() {
		t.Errorf("blur changed history: back=%v forward=%v, want false/false", tab.CanBack.Peek(), tab.CanForward.Peek())
	}
	if tt.HasExactText("无法加载此文件夹") || tt.HasExactText("正在加载…") {
		t.Errorf("blur started a navigation; texts: %q", tt.Texts())
	}
}

// ---------------------------------------------------------------------------
// Tests
// ---------------------------------------------------------------------------

// TestAddressBlurToolbarToggle covers the reported bug: clicking another
// toolbar button while editing must leave editing, restore the breadcrumbs
// and still run the button's own command, without the click being pulled back
// into the address editor by the parent row.
func TestAddressBlurToolbarToggle(t *testing.T) {
	h, tt, tab := addressBlurConnected(t)

	// Clicking the blank end of the address bar enters editing and selects the
	// committed path, so typing replaces all of it.
	r, ok := tt.Find("地址栏")
	if !ok {
		t.Fatal("address bar not found")
	}
	tt.ClickAt(mgo.Point{X: r.X + r.W - 8, Y: r.Y + r.H/2})
	tt.Frame()
	if !tt.Focused("远程路径") {
		t.Fatalf("clicking the address bar did not focus the field; texts: %q", tt.Texts())
	}
	if active, _ := tt.TextInputActive(); !active {
		t.Fatalf("address field should take text input after clicking the address bar")
	}
	tt.Type("draft-not-submitted")
	field, ok := tt.AccessByRole(mgo.RoleTextField, "远程路径")
	if !ok || field.Value != "draft-not-submitted" {
		t.Fatalf("typing did not replace the selected path: ok=%v value=%q", ok, field.Value)
	}

	// Clicking 隐藏文件 must leave editing and still toggle hidden files.
	if err := tt.Click("隐藏文件"); err != nil {
		t.Fatalf("click 隐藏文件 while editing: %v", err)
	}
	tt.Frame()
	addressBlurWantHome(t, tt, tab)
	if tt.HasExactText("draft-not-submitted") {
		t.Errorf("uncommitted draft still visible after blur; texts: %q", tt.Texts())
	}
	if !tt.Checked("隐藏文件") || !h.a.ShowHidden.Peek() {
		t.Errorf("隐藏文件 toggle did not take effect: checked=%v signal=%v", tt.Checked("隐藏文件"), h.a.ShowHidden.Peek())
	}
	if !tt.HasExactText(".bashrc") {
		t.Errorf("hidden entry .bashrc should show after toggling 隐藏文件; texts: %q", tt.Texts())
	}
	if !tt.HasText("4 项") {
		t.Errorf("status should count 4 visible entries after toggling 隐藏文件; texts: %q", tt.Texts())
	}
	if len(tab.Selected.PeekKeys()) != 0 {
		t.Errorf("toggling 隐藏文件 while editing changed the selection: %v", tab.Selected.PeekKeys())
	}

	// Ctrl+L still works from the now focused toolbar button, reloads the
	// committed path and Enter still navigates.
	addressBlurStartWithShortcut(t, tt, "/home/u")
	tt.Type("/var")
	tt.Key(0, mgo.KeyEnter)
	h.waitFor("/var ready", func() bool {
		return tab.CurrentPath.Peek() == "/var" && tab.NavPhase.Peek() == app.NavReady
	})
	if tt.HasExactText("远程路径") {
		t.Errorf("address editor still shown after a successful Enter; texts: %q", tt.Texts())
	}
	if _, ok := tt.AccessByRole(mgo.RoleButton, "var"); !ok {
		t.Errorf("breadcrumb var missing after navigating; access: %s", shellTestAccessSummary(tt))
	}
	if !tab.CanBack.Peek() || tab.CanForward.Peek() {
		t.Errorf("history after Ctrl+L navigation: back=%v forward=%v, want true/false", tab.CanBack.Peek(), tab.CanForward.Peek())
	}
	if !tt.HasExactText("log") || tt.HasText(".bashrc") {
		t.Errorf("table after navigating to /var is wrong; texts: %q", tt.Texts())
	}
	shellTestCheckDiagnostics(t, tt)
}

// TestAddressBlurTableClicks covers losing focus by clicking the file table:
// a row, its blank area below the rows, and a sortable column header. Each
// click must do its own job and never submit the untouched draft.
func TestAddressBlurTableClicks(t *testing.T) {
	t.Run("row", func(t *testing.T) {
		_, tt, tab := addressBlurConnected(t)
		addressBlurStartWithShortcut(t, tt, "/home/u")
		tt.Type("/home/u/docs") // a real directory that blur must not open
		tt.Frame()
		if err := tt.Click("app.log"); err != nil {
			t.Fatalf("click app.log while editing: %v", err)
		}
		tt.Frame()
		addressBlurWantHome(t, tt, tab)
		if got := sortedStringKeys(tab.Selected.PeekKeys()); !slices.Equal(got, []string{"/home/u/app.log"}) {
			t.Errorf("clicking the row after blur selected %v, want [/home/u/app.log]", got)
		}
		if !tt.HasText("已选 1 项") {
			t.Errorf("status missing selection after row click; texts: %q", tt.Texts())
		}
		shellTestWantDisabled(t, tt, "下载", false)
		if tt.HasText("readme.txt") {
			t.Errorf("the uncommitted draft opened docs instead of selecting the row; texts: %q", tt.Texts())
		}
		shellTestCheckDiagnostics(t, tt)
	})

	t.Run("blank area", func(t *testing.T) {
		_, tt, tab := addressBlurConnected(t)
		addressBlurStartWithShortcut(t, tt, "/home/u")
		tt.Type("/var")
		tt.Frame()
		r, ok := tt.Find("文件列表")
		if !ok {
			t.Fatal("file table not found")
		}
		if r.H < 220 {
			t.Fatalf("file table too short to click its blank area below the rows: %+v", r)
		}
		tt.ClickAt(mgo.Point{X: r.X + r.W/2, Y: r.Y + r.H - 24})
		tt.Frame()
		addressBlurWantHome(t, tt, tab)
		if got := tab.Selected.PeekKeys(); len(got) != 0 {
			t.Errorf("clicking the table's blank area selected %v, want nothing", got)
		}
		if tt.HasText("已选") {
			t.Errorf("status shows a selection after clicking the table's blank area; texts: %q", tt.Texts())
		}
		shellTestCheckDiagnostics(t, tt)
	})

	t.Run("column header", func(t *testing.T) {
		_, tt, tab := addressBlurConnected(t)
		before := tab.SortOrder.Peek()
		addressBlurStartWithShortcut(t, tt, "/home/u")
		tt.Type("/var")
		tt.Frame()
		if err := tt.Click("名称"); err != nil {
			t.Fatalf("click 名称 header while editing: %v", err)
		}
		tt.Frame()
		addressBlurWantHome(t, tt, tab)
		after := tab.SortOrder.Peek()
		if after == before || after.Column != "name" || !after.Descending {
			t.Errorf("clicking the 名称 header after blur did not reverse the sort: before=%+v after=%+v", before, after)
		}
		shellTestCheckDiagnostics(t, tt)
	})
}

// TestAddressBlurSidebarShortcut checks that clicking a sidebar destination
// while editing closes the editor, drops the draft and performs only the
// sidebar navigation.
func TestAddressBlurSidebarShortcut(t *testing.T) {
	h, tt, tab := addressBlurConnected(t)

	// Move to /var first so the sidebar's root command is a real move and
	// the draft differs from both the committed path and the destination.
	addressBlurStartWithShortcut(t, tt, "/home/u")
	tt.Type("/var")
	tt.Key(0, mgo.KeyEnter)
	h.waitFor("/var ready", func() bool {
		return tab.CurrentPath.Peek() == "/var" && tab.NavPhase.Peek() == app.NavReady
	})
	if !tab.CanBack.Peek() || tab.CanForward.Peek() {
		t.Fatalf("history at /var: back=%v forward=%v, want true/false", tab.CanBack.Peek(), tab.CanForward.Peek())
	}

	addressBlurStartWithShortcut(t, tt, "/var")
	tt.Type("/home/u/docs") // an existing directory the draft must not open
	tt.Frame()
	if err := tt.Click("根目录 /"); err != nil {
		t.Fatalf("click sidebar 根目录 / while editing: %v", err)
	}
	h.waitFor("root after sidebar click", func() bool {
		return tab.CurrentPath.Peek() == "/" && tab.NavPhase.Peek() == app.NavReady
	})
	if tt.HasExactText("远程路径") {
		t.Errorf("address editor still shown after sidebar navigation; texts: %q", tt.Texts())
	}
	if active, _ := tt.TextInputActive(); active {
		t.Errorf("text input still active after sidebar navigation")
	}
	if _, ok := tt.AccessByRole(mgo.RoleButton, "/"); !ok {
		t.Errorf("breadcrumb / missing after sidebar navigation; access: %s", shellTestAccessSummary(tt))
	}
	if _, ok := tt.AccessByRole(mgo.RoleButton, "home"); ok {
		t.Errorf("stale home breadcrumb still shown at /; access: %s", shellTestAccessSummary(tt))
	}
	for _, want := range []string{"home", "var"} {
		if !tt.HasExactText(want) {
			t.Errorf("table under / should list %q; texts: %q", want, tt.Texts())
		}
	}
	if tt.HasText("readme.txt") {
		t.Errorf("the uncommitted draft opened docs; texts: %q", tt.Texts())
	}
	if tab.CurrentPath.Peek() != "/" || tab.NavPhase.Peek() != app.NavReady || tab.NavError.Peek() != "" {
		t.Errorf("after sidebar navigation path=%q nav=%v err=%q, want / ready", tab.CurrentPath.Peek(), tab.NavPhase.Peek(), tab.NavError.Peek())
	}
	if !tab.CanBack.Peek() || tab.CanForward.Peek() {
		t.Errorf("history after sidebar navigation: back=%v forward=%v, want true/false", tab.CanBack.Peek(), tab.CanForward.Peek())
	}
	shellTestCheckDiagnostics(t, tt)
}

// TestAddressBlurTab clears an invalid-submit error by moving the focus with
// Tab: the editor closes, the crumbs return, and the next control takes the
// keyboard focus and works.
func TestAddressBlurTab(t *testing.T) {
	h, tt, tab := addressBlurConnected(t)
	addressBlurStartWithShortcut(t, tt, "/home/u")
	tt.Type("relative/path")
	tt.Key(0, mgo.KeyEnter)
	tt.Frame()
	if !tt.HasText("只支持以 / 开头的绝对路径") {
		t.Fatalf("relative path error not shown before Tab; texts: %q", tt.Texts())
	}
	if !tt.Focused("远程路径") {
		t.Fatalf("invalid submit should keep the field focused until the focus moves")
	}

	tt.Key(0, mgo.KeyTab)
	tt.Frame()
	addressBlurWantHome(t, tt, tab)
	if tt.HasText("只支持以 / 开头的绝对路径") {
		t.Errorf("invalid-address error survived Tab blur; texts: %q", tt.Texts())
	}
	if !tt.Focused("隐藏文件") {
		t.Errorf("Tab from the address field should focus 隐藏文件; access: %s", shellTestAccessSummary(tt))
	}

	// The control Tab reached works from the keyboard and toggling it does not
	// pull the address bar back into editing.
	tt.Key(0, mgo.KeySpace)
	tt.Frame()
	if !tt.Checked("隐藏文件") || !h.a.ShowHidden.Peek() {
		t.Errorf("Space on the focused 隐藏文件 toggle did not take effect: checked=%v signal=%v", tt.Checked("隐藏文件"), h.a.ShowHidden.Peek())
	}
	if !tt.HasExactText(".bashrc") {
		t.Errorf("hidden entry .bashrc should show after toggling 隐藏文件; texts: %q", tt.Texts())
	}
	if tt.HasExactText("远程路径") {
		t.Errorf("toggling 隐藏文件 re-entered address editing; texts: %q", tt.Texts())
	}
	addressBlurStartWithShortcut(t, tt, "/home/u")
	shellTestCheckDiagnostics(t, tt)
}

// TestAddressBlurWindowFocusLost covers the window losing the keyboard: the
// editor closes, an uncommitted draft is neither submitted nor restored on
// refocus, and an invalid-submit error goes with it.
func TestAddressBlurWindowFocusLost(t *testing.T) {
	h, tt, tab := addressBlurConnected(t)

	// A valid-looking draft must not navigate when the window loses focus.
	addressBlurStartWithShortcut(t, tt, "/home/u")
	tt.Type("/home/u/docs")
	tt.Frame()
	tt.SetFocused(false)
	addressBlurWantHome(t, tt, tab)
	if tt.HasText("readme.txt") {
		t.Errorf("window blur submitted the draft and opened docs; texts: %q", tt.Texts())
	}

	// Regaining the window focus does not reopen editing or bring the draft
	// back; Ctrl+L starts again from the committed path.
	tt.SetFocused(true)
	tt.Frame()
	addressBlurWantHome(t, tt, tab)
	addressBlurStartWithShortcut(t, tt, "/home/u")

	// An invalid submit keeps its text and error while focused, then blur
	// discards both.
	tt.Type("relative/path")
	tt.Key(0, mgo.KeyEnter)
	tt.Frame()
	if !tt.HasText("只支持以 / 开头的绝对路径") {
		t.Fatalf("relative path error not shown before window blur; texts: %q", tt.Texts())
	}
	field, ok := tt.AccessByRole(mgo.RoleTextField, "远程路径")
	if !ok || field.Value != "relative/path" || !tt.Focused("远程路径") {
		t.Fatalf("invalid submit should keep the draft and focus: ok=%v value=%q focused=%v", ok, field.Value, tt.Focused("远程路径"))
	}
	tt.SetFocused(false)
	addressBlurWantHome(t, tt, tab)
	if tt.HasText("只支持以 / 开头的绝对路径") {
		t.Errorf("invalid-address error survived window blur; texts: %q", tt.Texts())
	}
	tt.SetFocused(true)
	tt.Frame()
	addressBlurWantHome(t, tt, tab)
	if tt.HasText("只支持以 / 开头的绝对路径") {
		t.Errorf("invalid-address error came back with window focus; texts: %q", tt.Texts())
	}
	addressBlurStartWithShortcut(t, tt, "/home/u")

	// Enter still navigates after the window focus returned.
	tt.Type("/var")
	tt.Key(0, mgo.KeyEnter)
	h.waitFor("/var ready", func() bool {
		return tab.CurrentPath.Peek() == "/var" && tab.NavPhase.Peek() == app.NavReady
	})
	if tt.HasExactText("远程路径") {
		t.Errorf("address editor still shown after Enter; texts: %q", tt.Texts())
	}
	if _, ok := tt.AccessByRole(mgo.RoleButton, "var"); !ok {
		t.Errorf("breadcrumb var missing after navigating; access: %s", shellTestAccessSummary(tt))
	}
	shellTestCheckDiagnostics(t, tt)
}

// TestAddressEditingEscapeAndEnter keeps the existing editing contract
// intact: Esc cancels, clicking the address bar reloads the committed path,
// Enter navigates on a valid path and keeps the field and error on an invalid
// one.
func TestAddressEditingEscapeAndEnter(t *testing.T) {
	h, tt, tab := addressBlurConnected(t)

	// Esc cancels the draft without navigating.
	addressBlurStartWithShortcut(t, tt, "/home/u")
	tt.Type("/tmp")
	tt.Frame()
	tt.Key(0, mgo.KeyEscape)
	tt.Frame()
	addressBlurWantHome(t, tt, tab)
	if tt.HasText("/tmp") {
		t.Errorf("cancelled draft still visible; texts: %q", tt.Texts())
	}

	// Clicking the address bar's outer padding while editing is a click
	// outside the text field: it leaves editing without navigating and
	// without silently resetting the editor back to the committed path.
	// (The outer row no longer carries the click-to-edit handler.)
	addressBlurStartWithShortcut(t, tt, "/home/u")
	tt.Type("/tmp")
	tt.Frame()
	r, ok := tt.Find("地址栏")
	if !ok {
		t.Fatal("address bar not found")
	}
	tt.ClickAt(mgo.Point{X: r.X + 2, Y: r.Y + r.H/2})
	tt.Frame()
	if tt.HasExactText("远程路径") {
		t.Errorf("clicking the address bar padding while editing should leave editing, not restart it; texts: %q", tt.Texts())
	}
	addressBlurWantHome(t, tt, tab)
	// Ctrl+L starts again from the committed path, fully selected, so typing
	// replaces it.
	addressBlurStartWithShortcut(t, tt, "/home/u")
	tt.Type("x")
	tt.Frame()
	field, ok := tt.AccessByRole(mgo.RoleTextField, "远程路径")
	if !ok || field.Value != "x" {
		t.Errorf("reloaded path should be fully selected so typing replaces it: ok=%v value=%q", ok, field.Value)
	}

	// Ctrl+L while already editing reloads the committed path again.
	addressBlurStartWithShortcut(t, tt, "/home/u")

	// Enter on a valid path navigates and leaves editing.
	tt.Type("/var")
	tt.Key(0, mgo.KeyEnter)
	h.waitFor("/var ready", func() bool {
		return tab.CurrentPath.Peek() == "/var" && tab.NavPhase.Peek() == app.NavReady
	})
	if tt.HasExactText("远程路径") {
		t.Errorf("address editor still shown after a successful Enter; texts: %q", tt.Texts())
	}
	if _, ok := tt.AccessByRole(mgo.RoleButton, "var"); !ok {
		t.Errorf("breadcrumb var missing after navigating; access: %s", shellTestAccessSummary(tt))
	}
	if !tt.HasExactText("log") || !tab.CanBack.Peek() || tab.CanForward.Peek() {
		t.Errorf("navigation after Enter wrong: log=%v back=%v forward=%v texts=%q", tt.HasExactText("log"), tab.CanBack.Peek(), tab.CanForward.Peek(), tt.Texts())
	}

	// Enter on an invalid path keeps the typed text, focus and error; Esc
	// then cancels cleanly.
	addressBlurStartWithShortcut(t, tt, "/var")
	tt.Type("relative/path")
	tt.Key(0, mgo.KeyEnter)
	tt.Frame()
	if !tt.HasText("只支持以 / 开头的绝对路径") {
		t.Fatalf("relative path error not shown; texts: %q", tt.Texts())
	}
	field, ok = tt.AccessByRole(mgo.RoleTextField, "远程路径")
	if !ok || field.Value != "relative/path" || !tt.Focused("远程路径") {
		t.Errorf("invalid Enter must keep draft and focus: ok=%v value=%q focused=%v", ok, field.Value, tt.Focused("远程路径"))
	}
	if tab.CurrentPath.Peek() != "/var" || tab.NavPhase.Peek() != app.NavReady || tab.NavError.Peek() != "" {
		t.Errorf("invalid Enter changed navigation: path=%q nav=%v err=%q", tab.CurrentPath.Peek(), tab.NavPhase.Peek(), tab.NavError.Peek())
	}
	tt.Key(0, mgo.KeyEscape)
	tt.Frame()
	if tt.HasExactText("远程路径") || tt.HasText("只支持以 / 开头的绝对路径") {
		t.Errorf("Esc should close the editor and clear its error; texts: %q", tt.Texts())
	}
	if tab.CurrentPath.Peek() != "/var" || tab.NavPhase.Peek() != app.NavReady {
		t.Errorf("Esc changed navigation: path=%q nav=%v", tab.CurrentPath.Peek(), tab.NavPhase.Peek())
	}
	if _, ok := tt.AccessByRole(mgo.RoleButton, "var"); !ok {
		t.Errorf("breadcrumb var missing after Esc; access: %s", shellTestAccessSummary(tt))
	}
	if !tab.CanBack.Peek() || tab.CanForward.Peek() {
		t.Errorf("Esc changed history: back=%v forward=%v", tab.CanBack.Peek(), tab.CanForward.Peek())
	}
	addressBlurStartWithShortcut(t, tt, "/var")
	shellTestCheckDiagnostics(t, tt)
}

// TestAddressEditingEndsOnPhaseChange checks that a connection phase change
// (without any pointer or focus movement) still ends editing and clears the
// error, and that reconnecting restores the breadcrumbs without reopening the
// editor or submitting the stale draft.
func TestAddressEditingEndsOnPhaseChange(t *testing.T) {
	h, tt, tab := addressBlurConnected(t)
	addressBlurStartWithShortcut(t, tt, "/home/u")
	tt.Type("relative/path")
	tt.Key(0, mgo.KeyEnter)
	tt.Frame()
	if !tt.HasText("只支持以 / 开头的绝对路径") {
		t.Fatalf("relative path error not shown before disconnect; texts: %q", tt.Texts())
	}

	// Disconnect directly while the field still has the focus: the phase
	// watch alone must end editing.
	h.a.Disconnect()
	h.waitFor("disconnected", func() bool { return h.a.Phase.Peek() == app.PhaseDisconnected })
	if tt.HasExactText("远程路径") || tt.HasText("只支持以 / 开头的绝对路径") {
		t.Errorf("phase change should close address editing and clear its error; texts: %q", tt.Texts())
	}
	if active, _ := tt.TextInputActive(); active {
		t.Errorf("text input still active after disconnect")
	}
	if !tt.HasExactText("未连接") {
		t.Errorf("未连接 placeholder missing after disconnect; texts: %q", tt.Texts())
	}
	tt.Key(mgo.Ctrl, mgo.KeyL)
	tt.Frame()
	if tt.HasExactText("远程路径") {
		t.Errorf("Ctrl+L opened the address editor while disconnected")
	}

	// Reconnecting restores the breadcrumbs; the old draft is gone.
	h.connect("h.example", "u", 22)
	if tt.HasExactText("远程路径") {
		t.Errorf("reconnect reopened address editing; texts: %q", tt.Texts())
	}
	for _, crumb := range []string{"/", "home", "u"} {
		if _, ok := tt.AccessByRole(mgo.RoleButton, crumb); !ok {
			t.Errorf("breadcrumb button %q missing after reconnect; access: %s", crumb, shellTestAccessSummary(tt))
		}
	}
	if tab.CurrentPath.Peek() != "/home/u" || tab.NavPhase.Peek() != app.NavReady {
		t.Errorf("after reconnect path=%q nav=%v, want /home/u ready", tab.CurrentPath.Peek(), tab.NavPhase.Peek())
	}
	addressBlurStartWithShortcut(t, tt, "/home/u")
	shellTestCheckDiagnostics(t, tt)
}
