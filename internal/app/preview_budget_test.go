package app

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"linux-file-look/internal/remote"
)

const previewBudgetHome = "/home/budget"

func budgetTextEntries(fsys *fakeFS, n int) []remote.Entry {
	entries := make([]remote.Entry, 0, n)
	for i := 0; i < n; i++ {
		p := fmt.Sprintf("%s/note-%02d.txt", previewBudgetHome, i)
		data := []byte(fmt.Sprintf("note %02d body", i))
		fsys.setFile(p, data)
		entries = append(entries, fileEntry(p, data, time.Time{}))
	}
	return entries
}

// TestPreviewBudgetCapsMixedBatchAndOpensEveryFile selects more text and image
// candidates than the preview budget allows. It proves that at most
// previewTaskSlots reads start at once, that every selected file still opens,
// and that each probe reads its file once.
func TestPreviewBudgetCapsMixedBatchAndOpensEveryFile(t *testing.T) {
	home := previewBudgetHome
	fsys := newFakeFS(home)
	var entries []remote.Entry
	wantText := map[string]string{}
	for i := 0; i < 6; i++ {
		p := fmt.Sprintf("%s/doc-%02d.txt", home, i)
		data := []byte(fmt.Sprintf("text body %02d", i))
		if i%3 == 0 {
			p = fmt.Sprintf("%s/doc-%02d.md", home, i)
			data = []byte(fmt.Sprintf("# Heading %02d\n\n**bold** body", i))
		}
		fsys.setFile(p, data)
		entries = append(entries, fileEntry(p, data, time.Time{}))
		wantText[p] = string(data)
	}
	pngData := testPNG(t, 2, 2)
	for i := 0; i < 3; i++ {
		p := fmt.Sprintf("%s/pic-%02d.png", home, i)
		fsys.setFile(p, pngData)
		entries = append(entries, fileEntry(p, pngData, time.Time{}))
	}
	fsys.setDir(home, entries...)
	env := newTestEnv(t, fsys)
	env.connectOK()
	a := env.app
	tab := a.primaryTab()

	entered := make(chan string, len(entries))
	release := make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(release) })
	var active, peak atomic.Int32
	for _, e := range entries {
		e := e
		fsys.setReaderHook(e.Path, func(ctx context.Context, r *fakeReader, p []byte, off int64) (int, error) {
			cur := active.Add(1)
			for {
				old := peak.Load()
				if cur <= old || peak.CompareAndSwap(old, cur) {
					break
				}
			}
			entered <- e.Path
			<-release
			active.Add(-1)
			return readAtBytes(r.data, p, off)
		})
	}
	created := 0
	a.SetViewerHooks(func(v *Viewer, createdNow bool) {
		if createdNow {
			created++
		}
	}, nil)

	out := a.OpenPreviewEntriesForTab(tab, entries)
	if len(out) != 3 {
		t.Fatalf("synchronous image viewers = %d, want 3", len(out))
	}
	first := waitValue(t, entered, "first preview read")
	second := waitValue(t, entered, "second preview read")
	if first == second {
		t.Fatalf("first two preview reads were both %q", first)
	}
	if got := active.Load(); got != previewTaskSlots {
		t.Fatalf("active preview reads while gated = %d, want %d", got, previewTaskSlots)
	}
	releaseOnce.Do(func() { close(release) })

	env.pumpUntil("all mixed batch viewers ready", func() bool {
		if len(a.Viewers()) != len(entries) {
			return false
		}
		for _, e := range entries {
			v := a.ViewerForPath(e.Path)
			if v == nil {
				return false
			}
			m := v.Preview.Peek()
			if m == nil || m.Phase != PreviewReady {
				return false
			}
		}
		return len(a.previewPending) == 0 && len(a.previewBatches) == 0 && env.sched.pendingCount() == 0
	})
	if got := peak.Load(); got != previewTaskSlots {
		t.Fatalf("peak concurrent preview reads = %d, want %d", got, previewTaskSlots)
	}
	if created != len(entries) {
		t.Fatalf("created viewer hooks = %d, want %d", created, len(entries))
	}
	for p, want := range wantText {
		m := a.ViewerForPath(p).Preview.Peek()
		if m.Kind != PreviewText || m.Phase != PreviewReady || m.Text != want {
			t.Fatalf("text viewer %s = %+v, want ready text %q", p, m, want)
		}
	}
	for i := 0; i < 3; i++ {
		p := fmt.Sprintf("%s/pic-%02d.png", home, i)
		m := a.ViewerForPath(p).Preview.Peek()
		if m.Kind != PreviewImage || m.Phase != PreviewReady || m.Image == nil || m.ImageWidth != 2 || m.ImageHeight != 2 {
			t.Fatalf("image viewer %s = %+v", p, m)
		}
	}
	for _, e := range entries {
		if got := fsys.openCount(e.Path); got != 1 {
			t.Fatalf("Open(%s) count = %d, want 1", e.Path, got)
		}
	}
	env.pumpUntil("mixed batch readers closed", func() bool { return fsys.allReadersClosed() })
	if a.Notice.Peek() != nil || a.Banner.Peek() != nil {
		t.Fatalf("supported mixed batch emitted notice/banner: %#v / %#v", a.Notice.Peek(), a.Banner.Peek())
	}
}

// TestPreviewBudgetBatchReportsSkippedCountOnce keeps the multi-selection skip
// summary intact while more probes than slots are queued: every supported file
// opens, unsupported ones are counted, and exactly one notice is emitted after
// all probes settle.
func TestPreviewBudgetBatchReportsSkippedCountOnce(t *testing.T) {
	home := previewBudgetHome
	fsys := newFakeFS(home)
	var entries []remote.Entry
	textData := []byte("good batch body")
	for i := 0; i < 4; i++ {
		p := fmt.Sprintf("%s/good-%02d.txt", home, i)
		fsys.setFile(p, textData)
		entries = append(entries, fileEntry(p, textData, time.Time{}))
	}
	sniffedPath := home + "/disguised.dat"
	sniffedData := []byte("plain prefix\x00binary payload")
	fsys.setFile(sniffedPath, sniffedData)
	entries = append(entries, fileEntry(sniffedPath, sniffedData, time.Time{}))
	zipPath := home + "/archive.zip"
	zipData := []byte("ASCII zip is still known binary")
	fsys.setFile(zipPath, zipData)
	entries = append(entries, fileEntry(zipPath, zipData, time.Time{}))
	picPath := home + "/pic.png"
	picData := testPNG(t, 2, 2)
	fsys.setFile(picPath, picData)
	entries = append(entries, fileEntry(picPath, picData, time.Time{}))
	fsys.setDir(home, entries...)

	env := newTestEnv(t, fsys)
	env.connectOK()
	a := env.app
	tab := a.primaryTab()
	created := 0
	a.SetViewerHooks(func(v *Viewer, createdNow bool) {
		if createdNow {
			created++
		}
	}, nil)

	out := a.OpenPreviewEntriesForTab(tab, entries)
	if len(out) != 1 || out[0] != a.ViewerForPath(picPath) {
		t.Fatalf("synchronous batch viewers = %v, want only the image", out)
	}
	env.pumpUntil("budget batch skip summary settled", func() bool {
		n := a.Notice.Peek()
		if n == nil || len(a.Viewers()) != 5 ||
			a.ViewerForPath(sniffedPath) != nil || a.ViewerForPath(zipPath) != nil {
			return false
		}
		v := a.ViewerForPath(picPath)
		m := v.Preview.Peek()
		return m != nil && m.Phase == PreviewReady
	})
	env.pumpUntil("budget batch queue drained", func() bool {
		return env.sched.pendingCount() == 0 && len(a.previewPending) == 0 && len(a.previewBatches) == 0
	})
	n := a.Notice.Peek()
	if n == nil || n.Kind != NoticeInfo || n.Seq != 1 ||
		n.Title != "已跳过 2 个不支持预览的文件" ||
		n.Description != "其余文件已在新窗口中打开或聚焦。" || n.WindowID != tab.window.ID {
		t.Fatalf("budget batch notice = %#v", n)
	}
	if created != 5 {
		t.Fatalf("created viewer hooks = %d, want 5", created)
	}
	for i := 0; i < 4; i++ {
		p := fmt.Sprintf("%s/good-%02d.txt", home, i)
		m := a.ViewerForPath(p).Preview.Peek()
		if m == nil || m.Kind != PreviewText || m.Phase != PreviewReady || m.Text != string(textData) {
			t.Fatalf("good viewer %s = %+v", p, m)
		}
	}
	if m := a.ViewerForPath(picPath).Preview.Peek(); m == nil || m.Kind != PreviewImage || m.Phase != PreviewReady || m.Image == nil {
		t.Fatalf("image viewer = %+v", m)
	}
	if fsys.openCount(zipPath) != 0 || fsys.openCount(sniffedPath) != 1 || fsys.openCount(picPath) != 1 {
		t.Fatalf("open counts zip=%d sniffed=%d pic=%d, want 0/1/1",
			fsys.openCount(zipPath), fsys.openCount(sniffedPath), fsys.openCount(picPath))
	}
	for i := 0; i < 4; i++ {
		p := fmt.Sprintf("%s/good-%02d.txt", home, i)
		if got := fsys.openCount(p); got != 1 {
			t.Fatalf("Open(%s) count = %d, want 1", p, got)
		}
	}
	if a.Banner.Peek() != nil {
		t.Fatalf("budget batch raised banner: %#v", a.Banner.Peek())
	}
}

// TestPreviewBudgetReleasesSlotsBeforeUIDispatch pins the release point: all
// background reads of a queued batch complete while none of the posted UI
// callbacks have run. Holding a slot until the UI applies the result would
// stall here after previewTaskSlots files.
func TestPreviewBudgetReleasesSlotsBeforeUIDispatch(t *testing.T) {
	home := previewBudgetHome
	fsys := newFakeFS(home)
	entries := budgetTextEntries(fsys, 8)
	fsys.setDir(home, entries...)
	env := newTestEnv(t, fsys)
	env.connectOK()
	a := env.app
	tab := a.primaryTab()

	var completed atomic.Int32
	for _, e := range entries {
		e := e
		fsys.setReaderHook(e.Path, func(ctx context.Context, r *fakeReader, p []byte, off int64) (int, error) {
			n, err := readAtBytes(r.data, p, off)
			completed.Add(1)
			return n, err
		})
	}
	if out := a.OpenPreviewEntriesForTab(tab, entries); len(out) != 0 {
		t.Fatalf("text-only batch returned synchronous viewers: %v", out)
	}
	env.waitQuiet("all queued background reads finish without UI pump", func() bool {
		return completed.Load() == int32(len(entries))
	})
	if got := len(a.Viewers()); got != 0 {
		t.Fatalf("viewers appeared before any posted UI callback ran: %d", got)
	}
	env.pumpUntil("delayed viewers materialized", func() bool {
		return len(a.Viewers()) == len(entries) && len(a.previewPending) == 0 &&
			len(a.previewBatches) == 0 && env.sched.pendingCount() == 0
	})
	for _, e := range entries {
		m := a.ViewerForPath(e.Path).Preview.Peek()
		if m == nil || m.Phase != PreviewReady || m.Kind != PreviewText {
			t.Fatalf("viewer for %s = %+v, want ready text", e.Path, m)
		}
	}
}

// TestPreviewBudgetTabCloseCancelsQueuedBatch closes the initiating tab while
// two reads are still blocked and the rest wait for a slot. Queued probes must
// exit without opening their files, and no viewer or notice may arrive late.
func TestPreviewBudgetTabCloseCancelsQueuedBatch(t *testing.T) {
	home := previewBudgetHome
	fsys := newFakeFS(home)
	entries := budgetTextEntries(fsys, 10)
	fsys.setDir(home, entries...)
	env := newTestEnv(t, fsys)
	env.connectOK()
	a := env.app
	main := a.BrowserWindows()[0]
	tab := main.AddTab()
	env.waitTabReady("budget cancel tab ready", tab, home)

	entered := make(chan string, len(entries))
	release := make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(release) })
	var active atomic.Int32
	for _, e := range entries {
		e := e
		fsys.setReaderHook(e.Path, func(ctx context.Context, r *fakeReader, p []byte, off int64) (int, error) {
			active.Add(1)
			entered <- e.Path
			<-release // ignore cancellation: the two running reads keep their slots
			return readAtBytes(r.data, p, off)
		})
	}
	created := 0
	a.SetViewerHooks(func(v *Viewer, createdNow bool) {
		if createdNow {
			created++
		}
	}, nil)

	a.OpenPreviewEntriesForTab(tab, entries)
	waitValue(t, entered, "first running preview read")
	waitValue(t, entered, "second running preview read")
	if got := active.Load(); got != previewTaskSlots {
		t.Fatalf("active preview reads before close = %d, want %d", got, previewTaskSlots)
	}
	closedTab := false
	for i, cand := range main.Tabs.Peek() {
		if cand == tab {
			main.CloseTab(i)
			closedTab = true
			break
		}
	}
	if !closedTab || !tab.closed {
		t.Fatal("initiating tab was not closed")
	}
	releaseOnce.Do(func() { close(release) })
	env.pumpUntil("canceled queued batch drained", func() bool {
		return len(a.Viewers()) == 0 && len(a.previewPending) == 0 && len(a.previewBatches) == 0 &&
			env.sched.pendingCount() == 0 && fsys.allReadersClosed()
	})
	opens := 0
	for _, e := range entries {
		opens += fsys.openCount(e.Path)
	}
	if opens != previewTaskSlots {
		t.Fatalf("opens after tab-close cancel = %d, want %d (queued tasks must not start I/O)", opens, previewTaskSlots)
	}
	if created != 0 || a.Notice.Peek() != nil || a.Banner.Peek() != nil {
		t.Fatalf("canceled batch produced late output: created=%d notice=%#v banner=%#v", created, a.Notice.Peek(), a.Banner.Peek())
	}
	done := make(chan struct{})
	go func() {
		a.background.Wait()
		close(done)
	}()
	waitClosed(t, done, "background preview work after tab-close cancel")
}

// TestPreviewBudgetShutdownWithQueuedPreviewWork shuts down while two reads
// are running and the rest wait for a slot. Queued work exits without opening
// files and Shutdown's background wait stays bounded.
func TestPreviewBudgetShutdownWithQueuedPreviewWork(t *testing.T) {
	home := previewBudgetHome
	fsys := newFakeFS(home)
	entries := budgetTextEntries(fsys, 8)
	fsys.setDir(home, entries...)
	env := newTestEnv(t, fsys)
	env.connectOK()
	a := env.app
	tab := a.primaryTab()

	entered := make(chan string, len(entries))
	for _, e := range entries {
		e := e
		fsys.setReaderHook(e.Path, func(ctx context.Context, r *fakeReader, p []byte, off int64) (int, error) {
			entered <- e.Path
			<-ctx.Done()
			return 0, ctx.Err()
		})
	}
	created := 0
	a.SetViewerHooks(func(v *Viewer, createdNow bool) {
		if createdNow {
			created++
		}
	}, nil)

	a.OpenPreviewEntriesForTab(tab, entries)
	waitValue(t, entered, "first running preview read before shutdown")
	waitValue(t, entered, "second running preview read before shutdown")
	start := time.Now()
	a.Shutdown()
	elapsed := time.Since(start)
	if elapsed >= time.Second {
		t.Fatalf("Shutdown took %v with queued preview work, want prompt return", elapsed)
	}
	if strings.Contains(env.logs.String(), "background cleanup timed out") {
		t.Fatalf("Shutdown background cleanup timed out; logs=%s", env.logs.String())
	}
	for env.sched.runOne() {
	}
	opens := 0
	for _, e := range entries {
		opens += fsys.openCount(e.Path)
	}
	if opens != previewTaskSlots {
		t.Fatalf("opens after Shutdown = %d, want %d (queued tasks must not start I/O)", opens, previewTaskSlots)
	}
	if len(a.Viewers()) != 0 || created != 0 || a.Notice.Peek() != nil || a.Banner.Peek() != nil {
		t.Fatalf("Shutdown queued batch produced late output: viewers=%d created=%d notice=%#v banner=%#v",
			len(a.Viewers()), created, a.Notice.Peek(), a.Banner.Peek())
	}
	done := make(chan struct{})
	go func() {
		a.background.Wait()
		close(done)
	}()
	waitClosed(t, done, "background preview work after Shutdown")
	env.pumpUntil("shutdown readers closed", func() bool { return fsys.allReadersClosed() })
}

// TestPreviewBudgetAllowsReopenWhileCanceledReadHoldsSlot proves capacity 2 is
// kept: a canceled read that ignores cancellation still holds one slot while a
// reopened viewer needs the other. Capacity 1 would stall the reopen.
func TestPreviewBudgetAllowsReopenWhileCanceledReadHoldsSlot(t *testing.T) {
	home := previewBudgetHome
	path := home + "/note.txt"
	initial := []byte("initial note body v1")
	reopenedData := []byte("reopened note body 2")
	fsys := newFakeFS(home)
	fsys.setFile(path, initial)
	fsys.setDir(home, fileEntry(path, initial, time.Time{}))
	env := newTestEnv(t, fsys)
	env.connectOK()
	a := env.app

	v1 := env.activateViewer(path)
	first := env.waitViewer("initial viewer before blocked retry", v1, PreviewReady)
	if first.Text != string(initial) {
		t.Fatalf("initial viewer = %+v", first)
	}

	entered := make(chan struct{})
	release := make(chan struct{})
	var enterOnce, releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(release) })
	var reads atomic.Int32
	fsys.setReaderHook(path, func(ctx context.Context, r *fakeReader, p []byte, off int64) (int, error) {
		if reads.Add(1) == 1 {
			closeChannelOnce(entered, &enterOnce)
			<-release // ignore cancellation; the canceled read stays blocked and holds its slot
			return readAtBytes(r.data, p, off)
		}
		return readAtBytes(r.data, p, off)
	})
	fsys.setFile(path, reopenedData)
	v1.Retry()
	env.pumpUntil("blocked viewer retry read entered", func() bool {
		select {
		case <-entered:
			return true
		default:
			return false
		}
	})
	v1.Close()
	if !v1.closed {
		t.Fatal("v1 was not closed")
	}

	v2 := env.activateViewer(path)
	if v2 == nil || v2 == v1 {
		t.Fatalf("reopened viewer = %v (old %v), want a fresh instance", v2, v1)
	}
	m := env.waitViewer("reopened viewer ready while canceled read holds a slot", v2, PreviewReady)
	if m.Kind != PreviewText || m.Phase != PreviewReady || m.Text != string(reopenedData) {
		t.Fatalf("reopened viewer = %+v, want ready text %q", m, string(reopenedData))
	}

	postedBefore := env.sched.postedCount()
	releaseOnce.Do(func() { close(release) })
	env.waitDrain("late canceled retry callback", postedBefore+1)
	if p := v1.Preview.Peek(); p == nil || p.Phase == PreviewReady {
		t.Fatalf("closed viewer accepted the late result: %+v", p)
	}
	if got := a.Viewers(); len(got) != 1 || got[0] != v2 {
		t.Fatalf("Viewers() after late canceled read = %v, want only the reopened viewer", got)
	}
	if got := fsys.openCount(path); got != 3 {
		t.Fatalf("Open(note.txt) count = %d, want 3 (preflight + retry + reopened preflight)", got)
	}
	env.pumpUntil("budget reopen readers closed", func() bool { return fsys.allReadersClosed() })
	if a.Notice.Peek() != nil || a.Banner.Peek() != nil {
		t.Fatalf("late canceled read emitted notice/banner: %#v / %#v", a.Notice.Peek(), a.Banner.Peek())
	}
}
