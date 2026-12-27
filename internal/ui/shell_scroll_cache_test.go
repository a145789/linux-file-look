package ui

import (
	"fmt"
	iofs "io/fs"
	"testing"
	"time"

	"linux-file-look/internal/app"
	"linux-file-look/internal/config"
	"linux-file-look/internal/remote"
)

func shellTestLongDirFS() *shellTestFS {
	fs := shellTestNewFS()
	now := time.Date(2026, 12, 20, 10, 30, 0, 0, time.UTC)
	entries := make([]remote.Entry, 0, 121)
	entries = append(entries, remote.Entry{
		Path: "/home/u/sub", Name: "sub", IsDir: true, ModTime: now,
		Mode: iofs.ModeDir | 0o755, Type: "dir",
	})
	for i := 0; i < 120; i++ {
		name := fmt.Sprintf("item-%03d.txt", i)
		entries = append(entries, remote.Entry{
			Path: "/home/u/" + name, Name: name, Size: int64(100 + i), ModTime: now,
			Mode: 0o644, Type: "file",
		})
	}
	fs.setDir("/home/u", entries...)
	fs.setDir("/home/u/sub", remote.Entry{
		Path: "/home/u/sub/only.txt", Name: "only.txt", Size: 5, ModTime: now,
		Mode: 0o644, Type: "file",
	})
	return fs
}

func TestShellScrollMemoryListAndGridWithDirCache(t *testing.T) {
	fs := shellTestLongDirFS()
	h := shellTestMount(t, fs, config.Default(), 1100, 620)
	tt := h.tt
	h.connect("h.example", "u", 22)
	tab := h.a.BrowserWindows()[0].ActiveTabPeek()

	// Scroll down in List view.
	tt.Frame()
	listBox, ok := tt.Find("文件列表")
	if !ok {
		t.Fatalf("文件列表 not found")
	}
	tt.Scroll(listBox.Center(), 0, 900)
	tt.Frame()
	listY := tab.ListScroll.Y()
	if listY <= 0 {
		t.Fatalf("expected List view scrolled down, got y=%v (maxY=%v)", listY, tab.ListScroll.MaxY())
	}

	// Filter narrowing list must not clobber the saved full-dir scroll offset.
	tab.NavigateTo("/home/u/sub")
	if tab.NavPhase.Peek() != app.NavLoading {
		// Unvisited dir starts loading immediately.
		t.Fatalf("expected /home/u/sub NavLoading, got %v", tab.NavPhase.Peek())
	}
	h.waitFor("sub ready", func() bool {
		return tab.CurrentPath.Peek() == "/home/u/sub" && tab.NavPhase.Peek() == app.NavReady
	})
	tt.Frame()
	if got := tab.ListScroll.Y(); got != 0 {
		t.Fatalf("unvisited subfolder should start at top, got y=%v", got)
	}

	// Return via Back: instant NavReady from cache + restored scroll position.
	tab.Back()
	if tab.NavPhase.Peek() != app.NavReady || tab.CurrentPath.Peek() != "/home/u" {
		t.Fatalf("Back to cached /home/u not instant: path=%q nav=%v", tab.CurrentPath.Peek(), tab.NavPhase.Peek())
	}
	tt.Frame()
	tt.Frame()
	if got := tab.ListScroll.Y(); got < listY-2 || got > listY+2 {
		t.Fatalf("List scroll after Back = %v, want ~%v", got, listY)
	}

	// Apply a filter (shrinks list), then navigate away and back: original scroll stays.
	tab.SetFilterQuery("item-001")
	tt.Frame()
	tab.NavigateTo("/home/u/sub")
	if tab.NavPhase.Peek() != app.NavReady {
		t.Fatalf("sub second visit should hit cache, got %v", tab.NavPhase.Peek())
	}
	h.waitFor("sub revalidated", func() bool {
		return tab.CurrentPath.Peek() == "/home/u/sub" && tab.NavPhase.Peek() == app.NavReady
	})
	tab.Up()
	if tab.NavPhase.Peek() != app.NavReady || tab.CurrentPath.Peek() != "/home/u" {
		t.Fatalf("Up to cached /home/u not instant: path=%q nav=%v", tab.CurrentPath.Peek(), tab.NavPhase.Peek())
	}
	tt.Frame()
	tt.Frame()
	if got := tab.ListScroll.Y(); got < listY-2 || got > listY+2 {
		t.Fatalf("List scroll after filtered navigation + Up = %v, want ~%v", got, listY)
	}

	// Refresh preserves scroll offset even on a cache-bypassing reload.
	tab.Refresh()
	h.waitFor("home refreshed", func() bool {
		return tab.CurrentPath.Peek() == "/home/u" && tab.NavPhase.Peek() == app.NavReady
	})
	tt.Frame()
	tt.Frame()
	if got := tab.ListScroll.Y(); got < listY-2 || got > listY+2 {
		t.Fatalf("List scroll after Refresh = %v, want ~%v", got, listY)
	}

	// Switch to Large Icons view, scroll down, enter sub, return -> restored.
	if err := tt.Click("大图标视图"); err != nil {
		t.Fatalf("click 大图标视图: %v", err)
	}
	tt.Frame()
	grid, ok := tt.Find("文件网格")
	if !ok {
		t.Fatalf("文件网格 not found")
	}
	tt.Scroll(grid.Center(), 0, 720)
	tt.Frame()
	gridY := tab.GridScroll.Y()
	if gridY <= 0 {
		t.Fatalf("expected Grid view scrolled down, got y=%v (maxY=%v)", gridY, tab.GridScroll.MaxY())
	}
	tab.NavigateTo("/home/u/sub")
	tt.Frame()
	if got := tab.GridScroll.Y(); got != 0 {
		t.Fatalf("sub in Grid view should start at top, got y=%v", got)
	}
	tab.Back()
	tt.Frame()
	tt.Frame()
	if got := tab.GridScroll.Y(); got < gridY-2 || got > gridY+2 {
		t.Fatalf("Grid scroll after Back = %v, want ~%v", got, gridY)
	}

	shellTestCheckDiagnostics(t, tt)
}
