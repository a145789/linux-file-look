package ui

import (
	"fmt"
	"testing"

	mgo "github.com/egoist/mygo/ui"

	"linux-file-look/internal/app"
	"linux-file-look/internal/config"
)

// tabsLayoutVisible returns the accessible tabs that show a non-empty box in
// the window, in strip order. Tabs scrolled out of the list's viewport have a
// zero-size box in AccessInfo.Bounds.
func tabsLayoutVisible(tt *mgo.Tester) []mgo.AccessInfo {
	var out []mgo.AccessInfo
	for _, info := range tabsInfo(tt) {
		if info.Bounds.W > 0 && info.Bounds.H > 0 {
			out = append(out, info)
		}
	}
	return out
}

// tabsLayoutAddViaPlus clicks the "+" button and waits until the new last tab
// has loaded the remote home directory.
func tabsLayoutAddViaPlus(t *testing.T, h *shellTestHarness, want int) {
	t.Helper()
	tt, win := h.tt, h.a.BrowserWindows()[0]
	if err := tt.Click("新建标签页"); err != nil {
		t.Fatalf("click 新建标签页 with %d tabs: %v", want-1, err)
	}
	h.waitFor(fmt.Sprintf("%d tabs with the last one ready at home", want), func() bool {
		tabs := win.Tabs.Peek()
		if len(tabs) != want || win.Active.Peek() != want-1 {
			return false
		}
		last := tabs[want-1]
		return last.CurrentPath.Peek() == "/home/u" && last.NavPhase.Peek() == app.NavReady
	})
	tt.Frame()
}

// TestTabsNewButtonBesideLastTab checks the tab strip's real geometry through
// AccessInfo.Bounds: with one tab, three tabs and a crowd of tabs, at the
// typical 900 and 1280 DIP window widths, the "+" button sits right beside
// the last visible tab (at most 12 DIP away), never overlapping it, and is
// itself fully visible and enabled. When the tabs still leave room, "+" stays
// beside them instead of hugging the window's right edge; when they overflow,
// the tab list gives up width and scrolls, keeping "+" inside the strip next
// to the visible end of the tabs.
func TestTabsNewButtonBesideLastTab(t *testing.T) {
	for _, width := range []float32{900, 1280} {
		for _, count := range []int{1, 3, 15} {
			t.Run(fmt.Sprintf("w%.0f_tabs%d", width, count), func(t *testing.T) {
				fs := shellTestNewFS()
				h := shellTestMount(t, fs, config.Default(), width, 720)
				tt := h.tt
				h.connect("h.example", "u", 22)
				for have := 1; have < count; have++ {
					tabsLayoutAddViaPlus(t, h, have+1)
				}

				list, ok := tt.AccessByRole(mgo.RoleTabList, "标签页")
				if !ok {
					t.Fatalf("tab list 标签页 missing; access: %s", shellTestAccessSummary(tt))
				}
				plus := shellTestButton(t, tt, "新建标签页")
				shellTestCheckInside(t, plus.Bounds, width, 720, "新建标签页")
				if plus.Disabled {
					t.Errorf("新建标签页 is disabled")
				}
				all := tabsInfo(tt)
				if len(all) != count {
					t.Fatalf("accessible tabs = %d, want %d", len(all), count)
				}
				visible := tabsLayoutVisible(tt)
				if len(visible) == 0 {
					t.Fatalf("no tab has a visible box; all=%+v list=%+v plus=%+v", all, list.Bounds, plus.Bounds)
				}
				last := visible[len(visible)-1]
				lastRight := last.Bounds.X + last.Bounds.W
				gap := plus.Bounds.X - lastRight
				t.Logf("width=%.0f tabs=%d visible=%d list=%.1f..%.1f (w=%.1f) lastTab=%.1f..%.1f active=%d plus=%.1f..%.1f gap=%.1f rightSpace=%.1f",
					width, count, len(visible),
					list.Bounds.X, list.Bounds.X+list.Bounds.W, list.Bounds.W,
					last.Bounds.X, lastRight, h.a.BrowserWindows()[0].Active.Peek(),
					plus.Bounds.X, plus.Bounds.X+plus.Bounds.W, gap,
					width-(plus.Bounds.X+plus.Bounds.W))

				if gap < -0.01 {
					t.Errorf("新建标签页 %+v overlaps the last visible tab %+v (gap %.1f)", plus.Bounds, last.Bounds, gap)
				}
				if gap > 12 {
					t.Errorf("gap from last visible tab %+v to 新建标签页 %+v = %.1f DIP, want <= 12", last.Bounds, plus.Bounds, gap)
				}
				// The button is beside the list's right edge, not somewhere
				// across the strip.
				listRight := list.Bounds.X + list.Bounds.W
				if listRight > plus.Bounds.X+0.01 {
					t.Errorf("tab list %+v extends under 新建标签页 %+v", list.Bounds, plus.Bounds)
				}
				if listRight-lastRight > 0.01 {
					t.Errorf("last visible tab right %.1f is short of the list right edge %.1f", lastRight, listRight)
				}
				// The strip background is not the button's parent's right
				// edge: the tab row's box ends at the strip's right padding,
				// well inside the window.
				shellTestCheckInside(t, list.Bounds, width, 720, "tab list")

				overflowing := len(visible) < len(all)
				if overflowing {
					// The list shrank to the room left beside "+"; the
					// button is at the strip's right end and still inside it.
					if plus.Bounds.X+plus.Bounds.W > width-6+0.01 {
						t.Errorf("overflowing strip: 新建标签页 %+v is outside the strip's right padding at %.0f", plus.Bounds, width)
					}
					if width-(plus.Bounds.X+plus.Bounds.W) > 6.5 {
						t.Errorf("overflowing strip: 新建标签页 %+v should sit at the strip's right end, %.1f DIP left of it", plus.Bounds, width-(plus.Bounds.X+plus.Bounds.W))
					}
				} else {
					// There is room left over to the right of "+": it must
					// not be pushed to the window's right edge.
					rightSpace := width - (plus.Bounds.X + plus.Bounds.W)
					if rightSpace < 80 {
						t.Errorf("tabs fit (%d visible of %d) but 新建标签页 %+v hugs the window's right edge (%.1f DIP left)", len(visible), len(all), plus.Bounds, rightSpace)
					}
				}

				// Every visible tab is non-overlapping, on one row, and lies
				// within the tab list and window.
				for i, info := range visible {
					shellTestCheckInside(t, info.Bounds, width, 720, fmt.Sprintf("visible tab %d", i))
					if info.Bounds.X < list.Bounds.X-0.5 || info.Bounds.X+info.Bounds.W > list.Bounds.X+list.Bounds.W+0.5 {
						t.Errorf("visible tab %d %+v lies outside the tab list %+v", i, info.Bounds, list.Bounds)
					}
					if info.Bounds.Y != visible[0].Bounds.Y || info.Bounds.H != visible[0].Bounds.H {
						t.Errorf("visible tab %d %+v is not on the same row as %+v", i, info.Bounds, visible[0].Bounds)
					}
					if i > 0 {
						prev := visible[i-1].Bounds
						if prev.X+prev.W > info.Bounds.X+0.01 {
							t.Errorf("visible tabs %d and %d overlap: %+v %+v", i-1, i, prev, info.Bounds)
						}
					}
					if shellTestOverlaps(info.Bounds, plus.Bounds) {
						t.Errorf("visible tab %d %+v overlaps 新建标签页 %+v", i, info.Bounds, plus.Bounds)
					}
				}
				// The tab that was just added is chosen and scrolled into view.
				active := h.a.BrowserWindows()[0].Active.Peek()
				if active != count-1 {
					t.Fatalf("active tab = %d, want %d", active, count-1)
				}
				if !all[active].Selected {
					t.Errorf("active tab %d is not reported selected: %+v", active, all[active])
				}
				if all[active].Bounds.W <= 0 || all[active].Bounds.H <= 0 {
					t.Errorf("active tab %d is scrolled out of view: bounds=%+v visible=%d/%d", active, all[active].Bounds, len(visible), len(all))
				}
				shellTestCheckDiagnostics(t, tt)
			})
		}
	}
}

// TestTabsOverflowInteractions drives the strip with more tabs than fit at
// 900 DIP: "+" stays visible beside the last visible tab and adds a tab that
// is immediately scrolled into view and ready; a visible tab can be clicked
// to choose it; a visible tab can be closed with its close button; and the
// wheel scrolls the list to bring other tabs into view.
func TestTabsOverflowInteractions(t *testing.T) {
	fs := shellTestNewFS()
	const width, height = float32(900), float32(720)
	h := shellTestMount(t, fs, config.Default(), width, height)
	tt := h.tt
	win := h.a.BrowserWindows()[0]
	h.connect("h.example", "u", 22)
	for have := 1; have < 15; have++ {
		tabsLayoutAddViaPlus(t, h, have+1)
	}
	if got := len(win.Tabs.Peek()); got != 15 {
		t.Fatalf("tabs = %d, want 15", got)
	}
	visible := tabsLayoutVisible(tt)
	if len(visible) == 0 || len(visible) >= 15 {
		t.Fatalf("expected a partially visible strip at %.0f DIP, got %d visible of 15: %+v", width, len(visible), tabsInfo(tt))
	}

	// "+" adds a 16th tab; it is chosen, ready and visible at once.
	tabsLayoutAddViaPlus(t, h, 16)
	all := tabsInfo(tt)
	visible = tabsLayoutVisible(tt)
	if len(all) != 16 || len(visible) == 0 || len(visible) >= 16 {
		t.Fatalf("after +: accessible=%d visible=%d, want 16 with a clipped list", len(all), len(visible))
	}
	nativeActive := win.ActiveTabPeek()
	if nativeActive == nil || nativeActive != win.Tabs.Peek()[15] {
		t.Fatalf("new tab is not the active one")
	}
	if b := all[15].Bounds; b.W <= 0 || b.H <= 0 {
		t.Errorf("new active tab 15 is not visible after +: %+v", b)
	}
	if !all[15].Selected {
		t.Errorf("tab 15 is not selected after +")
	}
	if !tt.HasExactText("app.log") || !tt.HasText("3 项") {
		t.Errorf("new tab did not load /home/u; texts: %q", tt.Texts())
	}

	// Clicking a fully visible tab that is not active chooses it. A tab cut
	// by the list's left edge only shows its right end (where the close
	// button is), so pick one as wide as the widest visible tab.
	fullW := float32(0)
	for _, info := range all {
		if info.Bounds.W > fullW {
			fullW = info.Bounds.W
		}
	}
	target := -1
	for i, info := range all {
		if info.Bounds.W >= fullW-0.01 && info.Bounds.H > 0 && i != win.Active.Peek() {
			target = i
			break
		}
	}
	if target < 0 {
		t.Fatalf("no fully visible inactive tab to click; fullW=%.1f active=%d all=%+v", fullW, win.Active.Peek(), all)
	}
	tt.ClickAt(mgo.Point{X: all[target].Bounds.X + all[target].Bounds.W/2, Y: all[target].Bounds.Center().Y})
	tt.Frame()
	if win.Active.Peek() != target {
		t.Errorf("clicking visible tab %d chose %d, want %d", target, win.Active.Peek(), target)
	}
	selectedVisible := false
	for _, info := range tabsInfo(tt) {
		if info.Selected && info.Bounds.W > 0 && info.Bounds.H > 0 {
			selectedVisible = true
		}
	}
	if !selectedVisible {
		t.Errorf("clicked tab %d is not reported selected and visible", target)
	}

	// The wheel scrolls the overflowing list horizontally: the visible tabs
	// change, and "+" stays beside the (new) last visible tab.
	before := tabsLayoutVisible(tt)
	list, _ := tt.AccessByRole(mgo.RoleTabList, "标签页")
	tt.Wheel(list.Bounds.Center(), -240, 0, true, 0)
	tt.Frame()
	after := tabsLayoutVisible(tt)
	if len(after) == 0 {
		t.Fatalf("after wheel: no visible tabs")
	}
	same := len(before) == len(after)
	if same {
		for i := range before {
			if before[i].Name != after[i].Name || before[i].Bounds != after[i].Bounds || before[i].Selected != after[i].Selected {
				same = false
				break
			}
		}
	}
	if same {
		t.Errorf("horizontal wheel at list center did not scroll the strip; before=%+v after=%+v", boundsOf(before), boundsOf(after))
	} else {
		t.Logf("wheel scrolled strip: visible tabs %d -> %d, bounds %v -> %v", len(before), len(after), boundsOf(before), boundsOf(after))
	}
	plus := shellTestButton(t, tt, "新建标签页")
	last := tabsLayoutVisible(tt)
	lastRight := last[len(last)-1].Bounds.X + last[len(last)-1].Bounds.W
	if gap := plus.Bounds.X - lastRight; gap < -0.01 || gap > 12 {
		t.Errorf("after wheel: gap from last visible tab to + = %.1f, want within [0, 12]", gap)
	}

	// Close the active tab through its visible close button: the tab goes
	// away, a neighbour comes back into view and stays beside "+".
	activeIdx := win.Active.Peek()
	activeInfo := tabsInfo(tt)[activeIdx]
	if activeInfo.Bounds.W <= 0 || activeInfo.Bounds.H <= 0 {
		t.Fatalf("active tab %d is not visible before close: %+v", activeIdx, activeInfo.Bounds)
	}
	tabsClickClose(tt, activeInfo.Bounds)
	if got := len(win.Tabs.Peek()); got != 15 {
		t.Fatalf("tabs after closing the active visible tab = %d, want 15", got)
	}
	all = tabsInfo(tt)
	if len(all) != 15 {
		t.Fatalf("accessible tabs after close = %d, want 15", len(all))
	}
	activeIdx = win.Active.Peek()
	if activeIdx < 0 || activeIdx >= len(all) || !all[activeIdx].Selected {
		t.Fatalf("active after close = %d is not a selected accessible tab", activeIdx)
	}
	if b := all[activeIdx].Bounds; b.W <= 0 || b.H <= 0 {
		t.Errorf("active tab after close is scrolled out of view: %+v", b)
	}
	visible = tabsLayoutVisible(tt)
	lastRight = visible[len(visible)-1].Bounds.X + visible[len(visible)-1].Bounds.W
	if gap := plus.Bounds.X - lastRight; gap < -0.01 || gap > 12 {
		t.Errorf("after close: gap from last visible tab to + = %.1f, want within [0, 12]", gap)
	}
	shellTestCheckDiagnostics(t, tt)
}

func boundsOf(infos []mgo.AccessInfo) []mgo.Rect {
	out := make([]mgo.Rect, 0, len(infos))
	for _, info := range infos {
		out = append(out, info.Bounds)
	}
	return out
}
