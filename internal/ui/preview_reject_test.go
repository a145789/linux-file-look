package ui

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"slices"
	"testing"
	"time"

	mgo "github.com/egoist/mygo/ui"

	"linux-file-look/internal/app"
	"linux-file-look/internal/config"
	"linux-file-look/internal/remote"
)

func previewRejectPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.SetRGBA(0, 0, color.RGBA{R: 210, G: 90, B: 40, A: 255})
	img.SetRGBA(1, 1, color.RGBA{R: 40, G: 120, B: 200, A: 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode preview rejection PNG fixture: %v", err)
	}
	return buf.Bytes()
}

// previewRejectFS extends the shell fixture with known binaries, disguised and
// plain text, an empty file, a PNG and a video for browser preview tests.
func previewRejectFS(t *testing.T) *shellTestFS {
	t.Helper()
	fs := shellTestNewFS()
	const home = "/home/u"
	mod := time.Date(2026, 12, 20, 10, 30, 0, 0, time.UTC)
	entries := append([]remote.Entry(nil), fs.dirs[home]...)
	add := func(name string, data []byte) {
		p := home + "/" + name
		fs.files[p] = data
		entries = append(entries, remote.Entry{
			Path: p, Name: name, Size: int64(len(data)), ModTime: mod, Mode: 0o644, Type: "file",
		})
	}
	add("archive.zip", []byte("PK\x03\x04 ASCII known-binary archive"))
	add("blob.bin", []byte{0x00, 0x01, 0x02, 0x03})
	add("fake.txt", []byte("plain prefix\x00binary payload disguised as text"))
	add("note.txt", []byte("plain note body"))
	add("empty.txt", []byte{})
	add("pic.png", previewRejectPNG(t))
	add("clip.mp4", []byte("video bytes for browser preview"))
	fs.dirs[home] = entries
	return fs
}

func shellTestBlankListPoint(t *testing.T, tt *mgo.Tester) mgo.Point {
	t.Helper()
	table, ok := tt.Find("文件列表")
	if !ok {
		t.Fatalf("文件列表 not found; texts: %q", tt.Texts())
	}
	return mgo.Point{X: table.X + table.W/2, Y: table.Y + table.H - 12}
}

func TestUnsupportedPreviewInteractionsShowToastWithoutViewer(t *testing.T) {
	h := shellTestMount(t, previewRejectFS(t), config.Default(), 1000, 640)
	tt := h.tt
	tt.MoveTo(mgo.Point{X: 4, Y: 4})
	h.connect("h.example", "u", 22)
	mainID := h.a.BrowserWindows()[0].ID

	// Double-click a known binary: immediate targeted info toast, no viewer.
	row, ok := tt.Find("archive.zip")
	if !ok {
		t.Fatalf("archive.zip row missing; texts: %q", tt.Texts())
	}
	shellTestDoubleClick(tt, row.Center())
	tt.Frame()
	first := h.a.Notice.Peek()
	if first == nil || first.Kind != app.NoticeInfo || first.Title != "不支持预览此类型" ||
		first.Description != "“archive.zip”无法在应用内预览。" || first.WindowID != mainID {
		t.Fatalf("double-click archive.zip Notice = %#v, want targeted info for main window %q", first, mainID)
	}
	if len(h.a.Viewers()) != 0 || h.a.ViewerForPath("/home/u/archive.zip") != nil {
		t.Fatalf("double-click archive.zip created a viewer: %v", h.a.Viewers())
	}
	if alerts := noticeAlerts(tt); len(alerts) != 0 {
		t.Fatalf("preview rejection used a top banner: %+v", alerts)
	}
	if !tt.HasText("不支持预览此类型") || !tt.HasText(first.Description) {
		t.Fatalf("preview rejection toast text missing; texts: %q", tt.Texts())
	}
	checkNoticeAtBottomRight(t, tt, "不支持预览此类型", 1000, 640)
	tt.Advance(noticeToastTimeout + time.Second)
	if tt.HasText("不支持预览此类型") {
		t.Fatal("preview rejection toast stayed after five seconds")
	}

	// Enter on a .txt candidate waits for its binary preflight, then shows the
	// same toast instead of opening a viewer.
	if err := tt.Click("fake.txt"); err != nil {
		t.Fatalf("select fake.txt: %v", err)
	}
	tt.Key(0, mgo.KeyEnter)
	h.waitFor("sniffed binary preview rejection", func() bool {
		n := h.a.Notice.Peek()
		return n != nil && n.Title == "不支持预览此类型" && n.Description == "“fake.txt”无法在应用内预览。"
	})
	tt.Frame()
	second := h.a.Notice.Peek()
	if second.Seq <= first.Seq || second.Kind != app.NoticeInfo || second.WindowID != mainID {
		t.Fatalf("Enter fake.txt Notice = %#v, want fresh targeted info after %#v", second, first)
	}
	if len(h.a.Viewers()) != 0 || h.a.ViewerForPath("/home/u/fake.txt") != nil {
		t.Fatalf("Enter fake.txt created a viewer: %v", h.a.Viewers())
	}
	if alerts := noticeAlerts(tt); len(alerts) != 0 {
		t.Fatalf("sniffed rejection used a top banner: %+v", alerts)
	}
	if !tt.HasText(second.Description) {
		t.Fatalf("sniffed rejection description missing; texts: %q", tt.Texts())
	}
	checkNoticeAtBottomRight(t, tt, "不支持预览此类型", 1000, 640)
	tt.Advance(noticeToastTimeout + time.Second)
	if tt.HasText("不支持预览此类型") {
		t.Fatal("sniffed rejection toast stayed after five seconds")
	}

	// Right-click → 预览 uses the same path and stays in the browser window.
	if err := tt.RightClick("blob.bin"); err != nil {
		t.Fatalf("right-click blob.bin: %v", err)
	}
	tt.Frame()
	if menu := tt.Menu(); !slices.Contains(menu, "预览") {
		t.Fatalf("blob.bin context menu = %q, want 预览", menu)
	}
	if err := tt.ChooseMenuItem("预览"); err != nil {
		t.Fatalf("choose 预览 for blob.bin: %v", err)
	}
	tt.Frame()
	third := h.a.Notice.Peek()
	if third == nil || third.Seq <= second.Seq || third.Kind != app.NoticeInfo || third.Title != "不支持预览此类型" || third.Description != "“blob.bin”无法在应用内预览。" || third.WindowID != mainID {
		t.Fatalf("context-menu preview Notice = %#v", third)
	}
	if len(h.a.Viewers()) != 0 {
		t.Fatalf("context-menu preview created viewer: %v", h.a.Viewers())
	}
	if alerts := noticeAlerts(tt); len(alerts) != 0 {
		t.Fatalf("context-menu preview created banner: %+v", alerts)
	}
	checkNoticeAtBottomRight(t, tt, "不支持预览此类型", 1000, 640)
	if err := tt.Click("关闭通知"); err != nil {
		t.Fatalf("close preview rejection toast: %v", err)
	}
	tt.Frame()
	if tt.HasText("不支持预览此类型") {
		t.Fatalf("close button did not dismiss preview rejection; texts: %q", tt.Texts())
	}
	shellTestCheckDiagnostics(t, tt)
}

func TestSupportedPreviewCandidatesStillOpenInBrowser(t *testing.T) {
	h := shellTestMount(t, previewRejectFS(t), config.Default(), 1000, 640)
	tt := h.tt
	tt.MoveTo(mgo.Point{X: 4, Y: 4})
	h.connect("h.example", "u", 22)
	a := h.a

	doubleClick := func(name string) {
		t.Helper()
		row, ok := tt.Find(name)
		if !ok {
			t.Fatalf("%s row missing; texts: %q", name, tt.Texts())
		}
		shellTestDoubleClick(tt, row.Center())
		tt.Frame()
	}

	doubleClick("note.txt")
	notePath := "/home/u/note.txt"
	h.waitFor("note text viewer after preflight", func() bool { return a.ViewerForPath(notePath) != nil })
	noteViewer := a.ViewerForPath(notePath)
	nm := noteViewer.Preview.Peek()
	if nm == nil || nm.Phase != app.PreviewReady || nm.Kind != app.PreviewText || nm.Text != "plain note body" || nm.Empty || !noteViewer.CanDownload() {
		t.Fatalf("browser-opened note viewer = %+v", nm)
	}

	doubleClick("empty.txt")
	emptyPath := "/home/u/empty.txt"
	h.waitFor("empty text viewer after preflight", func() bool { return a.ViewerForPath(emptyPath) != nil })
	em := a.ViewerForPath(emptyPath).Preview.Peek()
	if em == nil || em.Phase != app.PreviewReady || em.Kind != app.PreviewText || !em.Empty || em.Message != "空文件" || em.Text != "" {
		t.Fatalf("browser-opened empty viewer = %+v", em)
	}

	doubleClick("pic.png")
	picPath := "/home/u/pic.png"
	h.waitFor("image viewer created", func() bool { return a.ViewerForPath(picPath) != nil })
	h.waitFor("image viewer ready", func() bool {
		p := a.ViewerForPath(picPath).Preview.Peek()
		return p != nil && p.Phase == app.PreviewReady
	})
	pm := a.ViewerForPath(picPath).Preview.Peek()
	if pm.Kind != app.PreviewImage || pm.Image == nil || pm.ImageWidth != 2 || pm.ImageHeight != 2 {
		t.Fatalf("browser-opened image viewer = %+v", pm)
	}

	doubleClick("clip.mp4")
	clipPath := "/home/u/clip.mp4"
	clipViewer := a.ViewerForPath(clipPath)
	if clipViewer == nil {
		t.Fatal("video viewer was not created synchronously")
	}
	vm := clipViewer.Preview.Peek()
	if vm == nil || vm.Phase != app.PreviewReady || vm.Kind != app.PreviewVideo || vm.Token == "" || vm.VideoURL == "" {
		t.Fatalf("browser-opened video viewer = %+v", vm)
	}
	if got := len(a.Viewers()); got != 4 {
		t.Fatalf("supported previews opened %d viewers, want 4: %v", got, a.Viewers())
	}
	if n := a.Notice.Peek(); n != nil {
		t.Fatalf("supported previews emitted notice: %#v", n)
	}
	if alerts := noticeAlerts(tt); len(alerts) != 0 {
		t.Fatalf("supported previews raised banners: %+v", alerts)
	}
	if got := len(noticeStatusList(tt, "不支持预览此类型")); got != 0 {
		t.Fatalf("supported previews showed %d rejection toasts", got)
	}
	shellTestCheckDiagnostics(t, tt)
}

func TestMultiSelectionPreviewReportsSkippedCountOnceInOriginWindow(t *testing.T) {
	t.Run("mixed supported and known binary", func(t *testing.T) {
		h := shellTestMount(t, previewRejectFS(t), config.Default(), 1000, 640)
		tt := h.tt
		tt.MoveTo(mgo.Point{X: 4, Y: 4})
		h.connect("h.example", "u", 22)
		a := h.a
		const label = "在新窗口预览所选（3 个）"

		paths := []string{"/home/u/note.txt", "/home/u/archive.zip", "/home/u/fake.txt"}
		a.Selected.Replace(paths...)
		a.SelectionChanged(paths)
		tt.Frame()
		tt.RightClickAt(shellTestBlankListPoint(t, tt))
		tt.Frame()
		if menu := tt.Menu(); !slices.Contains(menu, label) {
			t.Fatalf("multi-selection menu = %q, want %q (known binary must be counted)", menu, label)
		}
		if err := tt.ChooseMenuItem(label); err != nil {
			t.Fatalf("choose %q: %v", label, err)
		}
		tt.Frame()
		h.waitFor("mixed batch settled", func() bool {
			n := a.Notice.Peek()
			return n != nil && a.ViewerForPath("/home/u/note.txt") != nil
		})
		tt.Frame()

		n := a.Notice.Peek()
		wantTitle := "已跳过 2 个不支持预览的文件"
		if n == nil || n.Kind != app.NoticeInfo || n.Title != wantTitle || n.Description != "其余文件已在新窗口中打开或聚焦。" || n.WindowID != a.BrowserWindows()[0].ID {
			t.Fatalf("mixed batch Notice = %#v", n)
		}
		if got := len(a.Viewers()); got != 1 || a.ViewerForPath("/home/u/note.txt") == nil || a.ViewerForPath("/home/u/archive.zip") != nil || a.ViewerForPath("/home/u/fake.txt") != nil {
			t.Fatalf("mixed batch viewers = %v, want only note.txt", a.Viewers())
		}
		if alerts := noticeAlerts(tt); len(alerts) != 0 {
			t.Fatalf("mixed batch used top banner: %+v", alerts)
		}
		if got := len(noticeStatusList(tt, wantTitle)); got != 1 {
			t.Fatalf("mixed batch shows %d skip toasts, want exactly 1; texts=%q", got, tt.Texts())
		}
		checkNoticeAtBottomRight(t, tt, wantTitle, 1000, 640)
		tt.Advance(noticeToastTimeout + time.Second)
		if len(noticeStatusList(tt, wantTitle)) != 0 {
			t.Fatal("batch skip toast stayed after five seconds")
		}
		shellTestCheckDiagnostics(t, tt)
	})

	t.Run("all unsupported known binaries", func(t *testing.T) {
		h := shellTestMount(t, previewRejectFS(t), config.Default(), 1000, 640)
		tt := h.tt
		tt.MoveTo(mgo.Point{X: 4, Y: 4})
		h.connect("h.example", "u", 22)
		a := h.a
		const label = "在新窗口预览所选（2 个）"

		paths := []string{"/home/u/archive.zip", "/home/u/blob.bin"}
		a.Selected.Replace(paths...)
		a.SelectionChanged(paths)
		tt.Frame()
		tt.RightClickAt(shellTestBlankListPoint(t, tt))
		tt.Frame()
		if menu := tt.Menu(); !slices.Contains(menu, label) {
			t.Fatalf("all-unsupported menu = %q, want %q", menu, label)
		}
		if err := tt.ChooseMenuItem(label); err != nil {
			t.Fatalf("choose %q: %v", label, err)
		}
		tt.Frame()

		n := a.Notice.Peek()
		wantTitle := "已跳过 2 个不支持预览的文件"
		if n == nil || n.Kind != app.NoticeInfo || n.Title != wantTitle || n.Description != "所选文件均不支持预览，未打开新窗口。" || n.WindowID != a.BrowserWindows()[0].ID {
			t.Fatalf("all-unsupported Notice = %#v", n)
		}
		if got := len(a.Viewers()); got != 0 {
			t.Fatalf("all-unsupported selection opened %d viewers: %v", got, a.Viewers())
		}
		if alerts := noticeAlerts(tt); len(alerts) != 0 {
			t.Fatalf("all-unsupported selection used top banner: %+v", alerts)
		}
		if got := len(noticeStatusList(tt, wantTitle)); got != 1 {
			t.Fatalf("all-unsupported selection shows %d skip toasts, want exactly 1; texts=%q", got, tt.Texts())
		}
		checkNoticeAtBottomRight(t, tt, wantTitle, 1000, 640)
		shellTestCheckDiagnostics(t, tt)
	})
}

func TestPreviewRejectionToastIsTargetedToInitiatingDetachedWindow(t *testing.T) {
	h := shellTestMount(t, previewRejectFS(t), config.Default(), 1000, 640)
	ttMain := h.tt
	ttMain.MoveTo(mgo.Point{X: 4, Y: 4})
	h.connect("h.example", "u", 22)
	a := h.a
	mainWin := a.BrowserWindows()[0]
	tab := mainWin.ActiveTabPeek()
	if tab == nil {
		t.Fatal("main window has no active tab to detach")
	}
	// Keep a peer tab in the source window: every window is now removable
	// when its last tab goes away, while this test needs both windows alive.
	kept := mainWin.AddTab()
	h.waitFor("source window keeps a ready peer tab", func() bool {
		return kept.CurrentPath.Peek() == "/home/u" && kept.NavPhase.Peek() == app.NavReady
	})
	det := mainWin.DetachTab(tab)
	if det == nil {
		t.Fatal("DetachTab returned nil")
	}
	ttDet := mgo.NewTester(browserRoot(a, det, false), 1000, 640)
	t.Cleanup(ttDet.Close)
	ttDet.MoveTo(mgo.Point{X: 4, Y: 4})
	ttDet.Frame()
	ttMain.Frame()

	row, ok := ttDet.Find("archive.zip")
	if !ok {
		t.Fatalf("detached window cannot see archive.zip; texts: %q", ttDet.Texts())
	}
	ttMain.SetFocused(false)
	shellTestDoubleClick(ttDet, row.Center())
	ttMain.Frame()
	ttDet.Frame()

	n := a.Notice.Peek()
	if n == nil || n.Kind != app.NoticeInfo || n.Title != "不支持预览此类型" || n.Description != "“archive.zip”无法在应用内预览。" || n.WindowID != det.ID {
		t.Fatalf("detached preview rejection Notice = %#v, want target %q", n, det.ID)
	}
	if len(a.Viewers()) != 0 {
		t.Fatalf("detached rejection created viewer: %v", a.Viewers())
	}
	if got := len(noticeStatusList(ttDet, "不支持预览此类型")); got != 1 {
		t.Fatalf("detached initiator shows %d rejection toasts, want 1; texts=%q", got, ttDet.Texts())
	}
	checkNoticeAtBottomRight(t, ttDet, "不支持预览此类型", 1000, 640)
	if got := len(noticeStatusList(ttMain, "不支持预览此类型")); got != 0 || ttMain.HasText("不支持预览此类型") {
		t.Fatalf("non-initiating main window showed the rejection: count=%d texts=%q", got, ttMain.Texts())
	}
	if alerts := noticeAlerts(ttMain); len(alerts) != 0 {
		t.Fatalf("non-initiating main window showed a banner: %+v", alerts)
	}

	// App-wide notices still reach both windows; only window-targeted preview
	// rejections are filtered to their initiator.
	a.Notify(app.NoticeInfo, "全局通知", "")
	ttMain.Frame()
	ttDet.Frame()
	if got := len(noticeStatusList(ttMain, "全局通知")); got != 1 {
		t.Fatalf("main window shows %d global notices, want 1", got)
	}
	if got := len(noticeStatusList(ttDet, "全局通知")); got != 1 {
		t.Fatalf("detached window shows %d global notices, want 1", got)
	}
	shellTestCheckDiagnostics(t, ttMain)
	shellTestCheckDiagnostics(t, ttDet)
}
