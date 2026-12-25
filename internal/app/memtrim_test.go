package app

import (
	"sync/atomic"
	"testing"
	"time"

	"linux-file-look/internal/remote"
)

func TestMemoryTrimDebouncesAndCancelsOnShutdown(t *testing.T) {
	env := newTestEnv(t, nil)
	a := env.app
	var calls atomic.Int32
	done := make(chan struct{}, 4)
	a.memTrimEnabled = true
	a.memTrimDelay = 40 * time.Millisecond
	a.memTrimFn = func() {
		calls.Add(1)
		done <- struct{}{}
	}

	// Burst of schedules coalesces into a single trim call.
	a.scheduleMemoryTrim()
	a.scheduleMemoryTrim()
	a.scheduleMemoryTrim()

	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("scheduled memory trim did not fire")
	}
	time.Sleep(80 * time.Millisecond)
	if got := calls.Load(); got != 1 {
		t.Fatalf("coalesced trim calls = %d, want 1", got)
	}

	// Pending timer is canceled cleanly when Shutdown runs.
	a.memTrimDelay = 200 * time.Millisecond
	a.scheduleMemoryTrim()
	a.Shutdown()
	time.Sleep(250 * time.Millisecond)
	if got := calls.Load(); got != 1 {
		t.Fatalf("trim ran after Shutdown: calls = %d, want 1", got)
	}
}

func TestViewerCloseReleasesPreviewModel(t *testing.T) {
	fsys := newFakeFS("/home/u")
	fsys.setDir("/home/u", remote.Entry{Path: "/home/u/note.txt", Name: "note.txt", Size: 5, Mode: 0o644})
	fsys.setFile("/home/u/note.txt", []byte("hello"))
	env := newTestEnv(t, fsys)
	env.connectOK()

	entry := remote.Entry{Path: "/home/u/note.txt", Name: "note.txt", Size: 5, Mode: 0o644}
	v := env.app.OpenViewer(entry)
	if v == nil {
		env.pumpUntil("viewer opened", func() bool { return env.app.ViewerForPath(entry.Path) != nil })
		v = env.app.ViewerForPath(entry.Path)
	}
	env.waitViewer("viewer ready", v, PreviewReady)
	if v.Preview.Peek().Text != "hello" {
		t.Fatalf("viewer text = %q, want hello", v.Preview.Peek().Text)
	}
	v.Close()
	if got := v.Preview.Peek(); got == nil || got.Phase != PreviewIdle || got.Text != "" || got.Image != nil {
		t.Fatalf("closed viewer Preview = %+v, want idle empty model", got)
	}
}

func TestBrowserTabCloseClearsEntriesAndSelection(t *testing.T) {
	fsys := newFakeFS("/home/u")
	fsys.setDir("/home/u")
	env := newTestEnv(t, fsys)
	env.connectOK()
	var trims atomic.Int32
	env.app.memTrimEnabled = true
	env.app.memTrimDelay = 20 * time.Millisecond
	env.app.memTrimFn = func() { trims.Add(1) }

	w := env.app.BrowserWindows()[0]
	tab := w.AddTab()
	big := make([]remote.Entry, 1000)
	for i := range big {
		big[i] = remote.Entry{Path: "/home/u/f" + string(rune('a'+i%26)), Name: "f", Size: 1, Mode: 0o644}
	}
	tab.allEntries = big
	tab.Entries.Set(big)
	tab.Selected.Replace("/home/u/fa", "/home/u/fb")
	tab.close()

	if len(tab.allEntries) != 0 || len(tab.Entries.Peek()) != 0 || tab.Selected.PeekLen() != 0 {
		t.Fatalf("closed tab still retained state: all=%d entries=%d selected=%d",
			len(tab.allEntries), len(tab.Entries.Peek()), tab.Selected.PeekLen())
	}
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) && trims.Load() == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	if trims.Load() == 0 {
		t.Fatal("closing large tab did not schedule memory trim")
	}
}
