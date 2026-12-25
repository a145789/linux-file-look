package ui

import (
	"fmt"
	"testing"
	"time"

	"github.com/egoist/mygo/transfer"
	mgo "github.com/egoist/mygo/ui"

	"linux-file-look/internal/config"
	"linux-file-look/internal/remote"
)

func TestShellListSelectionSyncDebounce(t *testing.T) {
	entries := make([]remote.Entry, 100)
	for i := range entries {
		entries[i] = remote.Entry{
			Path: fmt.Sprintf("/home/u/file-%03d.txt", i),
			Name: fmt.Sprintf("file-%03d.txt", i),
			Size: int64(i + 1),
			Mode: 0o644,
			Type: "file",
		}
	}
	fs := &shellTestFS{
		home: "/home/u",
		dirs: map[string][]remote.Entry{"/home/u": entries},
	}
	h := shellTestMount(t, fs, config.Default(), 1000, 640)
	h.connect("h.example", "u", 22)
	tab := h.a.BrowserWindows()[0].ActiveTabPeek()

	// Small selection (<= 64) syncs synchronously.
	small := []string{entries[0].Path, entries[1].Path}
	tab.Selected.Replace(small...)
	h.tt.Advance(0)
	if len(tab.Selected.PeekKeys()) != 2 {
		t.Fatalf("expected 2 selected items")
	}

	// Large selection (> 64) waits for debounce window before syncing snapshot.
	large := make([]string, 80)
	for i := range large {
		large[i] = entries[i].Path
	}
	tab.Selected.Replace(large...)
	h.tt.Advance(0)
	h.tt.Advance(200 * time.Millisecond)

	if u := h.tt.Untracked(); len(u) != 0 {
		t.Fatalf("untracked signal reads: %v", u)
	}
	if se := h.tt.StaticEffects(); len(se) != 0 {
		t.Fatalf("static effects: %v", se)
	}
}

func TestShellDataDragOverCachesHoverResult(t *testing.T) {
	fs := &shellTestFS{
		home: "/home/u",
		dirs: map[string][]remote.Entry{
			"/home/u": {{Path: "/home/u/a.txt", Name: "a.txt", Size: 1, Mode: 0o644, Type: "file"}},
		},
	}
	h := shellTestMount(t, fs, config.Default(), 1000, 640)
	h.connect("h.example", "u", 22)
	// Repeated hover calls with the same offer keep the overlay state consistent
	// and clear immediately on exit.
	data, err := transfer.FileData(`C:\temp\upload.txt`)
	if err != nil {
		t.Fatalf("transfer.FileData: %v", err)
	}
	pt := mgo.Point{X: 500, Y: 320}
	h.tt.DragData(pt, data, transfer.Copy)
	h.tt.Advance(0)
	h.tt.DragData(pt, data, transfer.Copy)
	h.tt.Advance(0)
	if !h.tt.HasExactText("松开以上传到当前目录") {
		t.Fatal("expected upload overlay while dragging external file over connected tab")
	}
	h.tt.DragDataOut()
	h.tt.Advance(0)
	if h.tt.HasExactText("松开以上传到当前目录") {
		t.Fatal("expected upload overlay to clear when drag leaves window")
	}
	if u := h.tt.Untracked(); len(u) != 0 {
		t.Fatalf("untracked signal reads: %v", u)
	}
	if se := h.tt.StaticEffects(); len(se) != 0 {
		t.Fatalf("static effects: %v", se)
	}
}
