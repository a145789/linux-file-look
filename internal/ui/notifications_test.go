package ui

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	mgo "github.com/egoist/mygo/ui"

	"linux-file-look/internal/app"
	"linux-file-look/internal/config"
	"linux-file-look/internal/remote"
	"linux-file-look/internal/remote/sftpfs"
)

// noticeStatusList returns the accessible status entries for one notice title.
func noticeStatusList(tt *mgo.Tester, title string) []mgo.AccessInfo {
	var out []mgo.AccessInfo
	for _, info := range tt.AccessAll() {
		if info.Role == mgo.RoleStatus && info.Name == title {
			out = append(out, info)
		}
	}
	return out
}

// noticeAlerts returns the top-banner nodes currently shown.
func noticeAlerts(tt *mgo.Tester) []mgo.AccessInfo {
	var out []mgo.AccessInfo
	for _, info := range tt.AccessAll() {
		if info.Role == mgo.RoleAlert {
			out = append(out, info)
		}
	}
	return out
}

// checkNoticeAtBottomRight asserts that exactly one notice with title is shown
// as a card in the window's lower-right corner with the shared inset and width.
func checkNoticeAtBottomRight(t *testing.T, tt *mgo.Tester, title string, w, h float32) mgo.AccessInfo {
	t.Helper()
	all := noticeStatusList(tt, title)
	if len(all) != 1 {
		t.Fatalf("notice %q shown %d times, want 1; access: %s", title, len(all), shellTestAccessSummary(tt))
	}
	info := all[0]
	r := info.Bounds
	if r.W <= 0 || r.H <= 0 {
		t.Fatalf("notice %q has no visible box: %+v", title, r)
	}
	const tol float32 = 1.5
	if d := r.W - noticeToastWidth; d < -tol || d > tol {
		t.Errorf("notice %q width = %.2f, want %.2f", title, r.W, float32(noticeToastWidth))
	}
	rightGap := w - (r.X + r.W)
	if rightGap < noticeToastInset-tol || rightGap > noticeToastInset+tol {
		t.Errorf("notice %q right gap = %.2f, want inset %d; bounds=%+v window=%.0fx%.0f", title, rightGap, noticeToastInset, r, w, h)
	}
	bottomGap := h - (r.Y + r.H)
	if bottomGap < noticeToastInset-tol || bottomGap > noticeToastInset+tol {
		t.Errorf("notice %q bottom gap = %.2f, want inset %d; bounds=%+v window=%.0fx%.0f", title, bottomGap, noticeToastInset, r, w, h)
	}
	if r.X+r.W/2 <= w/2 || r.Y+r.H/2 <= h/2 {
		t.Errorf("notice %q is not in the lower-right quadrant: %+v in %.0fx%.0f", title, r, w, h)
	}
	if r.X < -tol || r.Y < -tol || r.X+r.W > w+tol || r.Y+r.H > h+tol {
		t.Errorf("notice %q leaves the %.0fx%.0f window: %+v", title, w, h, r)
	}
	return info
}

func TestNoticeToastAppearanceDismissAndTimeout(t *testing.T) {
	h := shellTestMount(t, shellTestNewFS(), config.Default(), 1000, 640)
	tt := h.tt
	// Start with the pointer away from the notice corner so hover does not
	// pause the timer.
	tt.MoveTo(mgo.Point{X: 4, Y: 4})

	const desc = `已保存到 C:\Users\测试\Downloads\季度报告-最终版.pdf`
	h.a.Notify(app.NoticeSuccess, "下载完成", desc)
	tt.Frame()

	if alerts := noticeAlerts(tt); len(alerts) != 0 {
		t.Errorf("passive success notice used a top banner: %+v", alerts)
	}
	if !tt.HasText("下载完成") || !tt.HasText(desc) {
		t.Fatalf("success notice text missing; texts: %q", tt.Texts())
	}
	card := checkNoticeAtBottomRight(t, tt, "下载完成", 1000, 640)
	closeInfo, ok := tt.AccessByRole(mgo.RoleButton, "关闭通知")
	if !ok || closeInfo.Disabled {
		t.Fatalf("notice close button missing or disabled: ok=%v info=%+v; access: %s", ok, closeInfo, shellTestAccessSummary(tt))
	}
	r := card.Bounds
	b := closeInfo.Bounds
	if b.W <= 0 || b.H <= 0 || b.X < r.X || b.Y < r.Y || b.X+b.W > r.X+r.W+0.5 || b.Y+b.H > r.Y+r.H+0.5 {
		t.Errorf("close button %+v is not inside notice card %+v", b, r)
	}

	if err := tt.Click("关闭通知"); err != nil {
		t.Fatalf("click notice close button: %v", err)
	}
	tt.Frame()
	if tt.HasText("下载完成") || tt.HasText(desc) {
		t.Errorf("notice remained after clicking its close button; texts: %q", tt.Texts())
	}
	if got := noticeStatusList(tt, "下载完成"); len(got) != 0 {
		t.Errorf("closed notice still exposes %d status nodes", len(got))
	}
	if _, ok := tt.AccessByRole(mgo.RoleButton, "关闭通知"); ok {
		t.Error("closed notice kept its close button")
	}

	// A second notice proves the five-second timeout is explicit (MyGo's
	// default is four seconds) and is driven by the Tester's clock.
	tt.MoveTo(mgo.Point{X: 4, Y: 4})
	h.a.Notify(app.NoticeInfo, "已复制远程路径", "")
	tt.Frame()
	checkNoticeAtBottomRight(t, tt, "已复制远程路径", 1000, 640)
	tt.Advance(4 * time.Second)
	if !tt.HasText("已复制远程路径") {
		t.Fatal("notice closed after four seconds: the timeout is not explicitly five seconds")
	}
	tt.Advance(900 * time.Millisecond)
	if !tt.HasText("已复制远程路径") {
		t.Fatal("notice closed before its five-second timeout")
	}
	tt.Advance(80 * time.Millisecond)
	if tt.HasText("已复制远程路径") {
		t.Fatal("notice stayed after its five-second timeout")
	}
	if got := noticeStatusList(tt, "已复制远程路径"); len(got) != 0 {
		t.Errorf("timed-out notice still exposes %d status nodes", len(got))
	}
	shellTestCheckDiagnostics(t, tt)
}

func TestNoticeToastPausesOnHoverAndFocus(t *testing.T) {
	t.Run("hover", func(t *testing.T) {
		h := shellTestMount(t, shellTestNewFS(), config.Default(), 1000, 640)
		tt := h.tt
		tt.MoveTo(mgo.Point{X: 4, Y: 4})
		h.a.Notify(app.NoticeInfo, "悬停暂停", "")
		tt.Frame()
		info := checkNoticeAtBottomRight(t, tt, "悬停暂停", 1000, 640)

		tt.MoveTo(info.Bounds.Center())
		tt.Frame()
		tt.Advance(6 * time.Second)
		if !tt.HasText("悬停暂停") {
			t.Fatal("notice timer kept running while the pointer rested on it")
		}
		tt.MoveTo(mgo.Point{X: 4, Y: 4})
		tt.Frame()
		tt.Advance(noticeToastTimeout + time.Second)
		if tt.HasText("悬停暂停") {
			t.Fatal("notice did not resume and finish its timeout after the pointer left")
		}
		shellTestCheckDiagnostics(t, tt)
	})

	t.Run("focus", func(t *testing.T) {
		h := shellTestMount(t, shellTestNewFS(), config.Default(), 1000, 640)
		tt := h.tt
		tt.MoveTo(mgo.Point{X: 4, Y: 4})
		h.a.Notify(app.NoticeInfo, "聚焦暂停", "")
		tt.Frame()
		checkNoticeAtBottomRight(t, tt, "聚焦暂停", 1000, 640)

		if err := tt.Focus("关闭通知"); err != nil {
			t.Fatalf("focus notice close button: %v", err)
		}
		if !tt.Focused("关闭通知") {
			t.Fatal("close button did not take focus")
		}
		tt.Advance(6 * time.Second)
		if !tt.HasText("聚焦暂停") {
			t.Fatal("notice timer kept running while its close button held focus")
		}
		if err := tt.Focus("连接"); err != nil {
			t.Fatalf("move focus out of notice: %v", err)
		}
		tt.Advance(noticeToastTimeout + time.Second)
		if tt.HasText("聚焦暂停") {
			t.Fatal("notice did not finish its timeout after focus left")
		}
		shellTestCheckDiagnostics(t, tt)
	})
}

func TestStartupConfigWarningIsBottomRightNotice(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	if err := os.WriteFile(cfgPath, []byte(`{"connections": [this is not valid json`), 0o600); err != nil {
		t.Fatalf("write corrupt config: %v", err)
	}
	a, err := app.New(app.Options{
		ConfigPath:     cfgPath,
		KnownHostsPath: filepath.Join(dir, "known_hosts"),
		Secrets:        newShellTestSecrets(),
		Connector:      &shellTestConnector{fs: shellTestNewFS()},
	})
	if err != nil {
		t.Fatalf("app.New: %v", err)
	}
	tt := mgo.NewTester(Root(a), 900, 560)
	t.Cleanup(func() {
		tt.Close()
		a.Shutdown()
	})
	tt.MoveTo(mgo.Point{X: 4, Y: 4})
	tt.Frame()

	n := a.Notice.Peek()
	if n == nil || n.Kind != app.NoticeWarning || n.Title != config.MsgConfigUnreadable {
		t.Fatalf("startup Notice = %#v, want warning %q", n, config.MsgConfigUnreadable)
	}
	if a.Banner.Peek() != nil {
		t.Fatalf("corrupt config warning became a top banner: %#v", a.Banner.Peek())
	}
	if alerts := noticeAlerts(tt); len(alerts) != 0 {
		t.Errorf("corrupt config warning used a top banner: %+v", alerts)
	}
	if !tt.HasText(config.MsgConfigUnreadable) {
		t.Fatalf("startup warning text missing; texts: %q", tt.Texts())
	}
	checkNoticeAtBottomRight(t, tt, config.MsgConfigUnreadable, 900, 560)

	tt.Advance(noticeToastTimeout + time.Second)
	if tt.HasText(config.MsgConfigUnreadable) {
		t.Error("startup config warning stayed after five seconds")
	}
	shellTestCheckDiagnostics(t, tt)
}

func TestHostKeySaveWarningShowsAsNotice(t *testing.T) {
	h := shellTestMount(t, shellTestNewFS(), config.Default(), 900, 560)
	tt := h.tt
	tt.MoveTo(mgo.Point{X: 4, Y: 4})
	h.connector.setWarning(sftpfs.HostKeyNotSavedWarning)
	h.connect("h.example", "u", 22)
	tt.Frame()

	n := h.a.Notice.Peek()
	if n == nil || n.Kind != app.NoticeWarning || n.Title != sftpfs.HostKeyNotSavedWarning {
		t.Fatalf("host-key save warning Notice = %#v", n)
	}
	if h.a.Banner.Peek() != nil {
		t.Fatalf("host-key save warning became a top banner: %#v", h.a.Banner.Peek())
	}
	if alerts := noticeAlerts(tt); len(alerts) != 0 {
		t.Errorf("host-key save warning used a top banner: %+v", alerts)
	}
	if !tt.HasText(sftpfs.HostKeyNotSavedWarning) {
		t.Fatalf("host-key save warning text missing; texts: %q", tt.Texts())
	}
	checkNoticeAtBottomRight(t, tt, sftpfs.HostKeyNotSavedWarning, 900, 560)

	tt.Advance(noticeToastTimeout + time.Second)
	if tt.HasText(sftpfs.HostKeyNotSavedWarning) {
		t.Error("host-key save warning stayed after five seconds")
	}
	shellTestCheckDiagnostics(t, tt)
}

func TestDownloadCompletionShowsNoticeInBottomRight(t *testing.T) {
	fs := shellTestNewFS()
	h := shellTestMount(t, fs, config.Default(), 900, 560)
	tt := h.tt
	tt.MoveTo(mgo.Point{X: 4, Y: 4})
	h.connect("h.example", "u", 22)
	if err := tt.Click("app.log"); err != nil {
		t.Fatalf("select app.log: %v", err)
	}
	tt.Frame()

	dest := filepath.Join(t.TempDir(), "报告 最终版.txt")
	if err := h.a.StartDownload(dest); err != nil {
		t.Fatalf("StartDownload: %v", err)
	}
	h.waitFor("download completion notice", func() bool {
		n := h.a.Notice.Peek()
		return h.a.Download.Peek() == nil && n != nil && n.Kind == app.NoticeSuccess && n.Title == "下载完成"
	})
	tt.Frame()

	n := h.a.Notice.Peek()
	if n.Description != "已保存到 "+dest {
		t.Fatalf("download completion description = %q, want %q", n.Description, "已保存到 "+dest)
	}
	if h.a.Banner.Peek() != nil {
		t.Fatalf("download completion raised a top banner: %#v", h.a.Banner.Peek())
	}
	if alerts := noticeAlerts(tt); len(alerts) != 0 {
		t.Errorf("download completion used a top banner: %+v", alerts)
	}
	if !tt.HasText("下载完成") || !tt.HasText(n.Description) {
		t.Fatalf("download completion notice missing; texts: %q", tt.Texts())
	}
	checkNoticeAtBottomRight(t, tt, "下载完成", 900, 560)
	if got, err := os.ReadFile(dest); err != nil || string(got) != "hello log\nsecond line\n" {
		t.Fatalf("downloaded file = %q, %v", got, err)
	}

	tt.Advance(noticeToastTimeout + time.Second)
	if tt.HasText("下载完成") {
		t.Error("download completion notice stayed after five seconds")
	}
	shellTestCheckDiagnostics(t, tt)
}

func TestCopyRemotePathsPublishesNotice(t *testing.T) {
	oldWrite := writeClipboardText
	t.Cleanup(func() { writeClipboardText = oldWrite })
	var copied string
	writeClipboardText = func(text string) { copied = text }

	h := shellTestMount(t, shellTestNewFS(), config.Default(), 1000, 640)
	tt := h.tt
	tt.MoveTo(mgo.Point{X: 4, Y: 4})
	h.connect("h.example", "u", 22)
	h.a.Selected.Replace("/home/u/app.log", "/home/u/docs")
	tt.Frame()

	copySelectedPaths(h.a, h.a.BrowserWindows()[0].ActiveTabPeek())
	tt.Frame()

	if copied != "/home/u/app.log\n/home/u/docs" {
		t.Errorf("clipboard text = %q, want sorted remote paths", copied)
	}
	n := h.a.Notice.Peek()
	if n == nil || n.Kind != app.NoticeInfo || n.Title != "已复制远程路径" || n.Description != "" {
		t.Fatalf("copy Notice = %#v", n)
	}
	if h.a.Banner.Peek() != nil {
		t.Fatalf("copy feedback raised a top banner: %#v", h.a.Banner.Peek())
	}
	if alerts := noticeAlerts(tt); len(alerts) != 0 {
		t.Errorf("copy feedback used a top banner: %+v", alerts)
	}
	if !tt.HasText("已复制远程路径") {
		t.Fatalf("copy notice text missing; texts: %q", tt.Texts())
	}
	checkNoticeAtBottomRight(t, tt, "已复制远程路径", 1000, 640)

	// Copying again is a new event: it replaces the same visible toast ID
	// rather than stacking duplicate cards in this window.
	copySelectedPaths(h.a, h.a.BrowserWindows()[0].ActiveTabPeek())
	tt.Frame()
	if got := len(noticeStatusList(tt, "已复制远程路径")); got != 1 {
		t.Errorf("repeat copy shows %d notice cards, want 1", got)
	}
	shellTestCheckDiagnostics(t, tt)
}

func TestActionlessErrorBannersStayAtTop(t *testing.T) {
	h := shellTestMount(t, shellTestNewFS(), config.Default(), 1000, 640)
	tt := h.tt
	tt.MoveTo(mgo.Point{X: 4, Y: 4})

	h.a.ShowError("出错了")
	tt.Frame()
	if h.a.Notice.Peek() != nil {
		t.Fatalf("ShowError was routed to a passive notice: %#v", h.a.Notice.Peek())
	}
	if alerts := noticeAlerts(tt); len(alerts) != 1 {
		t.Fatalf("ShowError shows %d top banners, want 1", len(alerts))
	}
	if !tt.HasText("出错了") || !tt.HasExactText("错误") {
		t.Fatalf("error banner text missing; texts: %q", tt.Texts())
	}
	if got := noticeStatusList(tt, "出错了"); len(got) != 0 {
		t.Errorf("action-less error was also shown as a toast: %+v", got)
	}
	// Unlike a toast, an error banner remains until dismissed.
	tt.Advance(noticeToastTimeout + time.Second)
	if !tt.HasText("出错了") {
		t.Fatal("error banner auto-dismissed like a toast")
	}
	if err := tt.Click("关闭"); err != nil {
		t.Fatalf("dismiss error banner: %v", err)
	}
	tt.Frame()
	if tt.HasText("出错了") {
		t.Fatal("error banner did not close via its button")
	}

	// StartDownload's disconnected guard is an error Banner with ActionNone.
	// "No action button" alone must not make it a toast.
	if err := h.a.StartDownload(filepath.Join(t.TempDir(), "blocked.bin")); err == nil {
		t.Fatal("StartDownload unexpectedly succeeded while disconnected")
	}
	tt.Frame()
	if h.a.Notice.Peek() != nil {
		t.Fatalf("download guard error was routed to a passive notice: %#v", h.a.Notice.Peek())
	}
	if alerts := noticeAlerts(tt); len(alerts) != 1 || !tt.HasText("当前未连接，无法下载。") {
		t.Fatalf("download guard error not shown as top banner; alerts=%d texts=%q", len(alerts), tt.Texts())
	}
	shellTestCheckDiagnostics(t, tt)
}

func TestNoticesReachEachWindowOnceWithoutReplay(t *testing.T) {
	h := shellTestMount(t, shellTestNewFS(), config.Default(), 1000, 640)
	ttMain := h.tt
	ttMain.MoveTo(mgo.Point{X: 4, Y: 4})

	h.a.Notify(app.NoticeInfo, "第一条通知", "")
	ttMain.Frame()
	checkNoticeAtBottomRight(t, ttMain, "第一条通知", 1000, 640)

	// A window opened after the first notice must not replay it.
	mainWin := h.a.BrowserWindows()[0]
	tab := mainWin.AddTab()
	if mainWin.ActiveTabPeek() != tab {
		t.Fatal("new tab is not active")
	}
	det := mainWin.DetachTab(tab)
	if det == nil {
		t.Fatal("DetachTab returned nil")
	}
	ttDet := mgo.NewTester(browserRoot(h.a, det, false), 900, 560)
	t.Cleanup(ttDet.Close)
	ttDet.MoveTo(mgo.Point{X: 4, Y: 4})
	ttDet.Frame()
	if ttDet.HasText("第一条通知") {
		t.Fatalf("new detached window replayed an old notice; texts: %q", ttDet.Texts())
	}
	if got := noticeStatusList(ttDet, "第一条通知"); len(got) != 0 {
		t.Errorf("new detached window replayed %d old notice nodes", len(got))
	}

	// Let the first notice expire in the main window, then put the main
	// window in the background. A new notice must still reach the detached
	// browser window and its own copy must appear there only once.
	ttMain.Advance(noticeToastTimeout + time.Second)
	if ttMain.HasText("第一条通知") {
		t.Fatal("first notice stayed in the main window after its timeout")
	}
	ttMain.SetFocused(false)
	const desc = `已保存到 D:\Downloads\报告.pdf`
	h.a.Notify(app.NoticeSuccess, "下载完成", desc)
	ttDet.Frame()
	if !ttDet.HasText("下载完成") || !ttDet.HasText(desc) {
		t.Fatalf("detached window missed the new notice while the main window was in the background; texts: %q", ttDet.Texts())
	}
	checkNoticeAtBottomRight(t, ttDet, "下载完成", 900, 560)

	ttMain.Frame()
	if !ttMain.HasText("下载完成") || !ttMain.HasText(desc) {
		t.Fatalf("main window missed its copy of the notice; texts: %q", ttMain.Texts())
	}
	checkNoticeAtBottomRight(t, ttMain, "下载完成", 1000, 640)

	for range 3 {
		ttDet.Frame()
		ttMain.Frame()
	}
	if got := len(noticeStatusList(ttDet, "下载完成")); got != 1 {
		t.Errorf("detached window shows the notice %d times, want at most once", got)
	}
	if got := len(noticeStatusList(ttMain, "下载完成")); got != 1 {
		t.Errorf("main window shows the notice %d times, want at most once", got)
	}
	shellTestCheckDiagnostics(t, ttMain)
	shellTestCheckDiagnostics(t, ttDet)
}

func TestViewerTriggeredDownloadShowsNoticeInViewer(t *testing.T) {
	a, _, drain := newPreviewTestAppWithFSDrain(t)
	const body = "hello log\nsecond line\n"
	entry := remote.Entry{
		Path: "/home/u/app.log", Name: "app.log", Size: int64(len(body)),
		Mode: 0o644, Type: "file",
	}
	// Opening a cold text candidate preflights it asynchronously. Drain the
	// manual dispatcher until its viewer is materialized, then mount the
	// viewer window on the Tester.
	if got := a.OpenViewer(entry); got != nil {
		t.Fatalf("cold OpenViewer(app.log) returned %v synchronously", got)
	}
	var v *app.Viewer
	deadline := time.Now().Add(5 * time.Second)
	for {
		drain()
		v = a.ViewerForPath(entry.Path)
		if v != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("app.log preflight did not materialize a viewer")
		}
		time.Sleep(time.Millisecond)
	}
	const width, height float32 = 520, 400
	tt := mgo.NewTester(func() {
		ctx := mgo.Current()
		a.Attach(ctx.Post, ctx.After)
		viewerRootFor(a, v, nil)()
	}, width, height)
	t.Cleanup(tt.Close)
	tt.MoveTo(mgo.Point{X: 4, Y: 4})
	previewPump(t, tt, "viewer text ready for download", func() bool {
		p := v.Preview.Peek()
		return p != nil && p.Phase == app.PreviewReady && p.Kind == app.PreviewText && p.CanDownload
	})

	dest := filepath.Join(t.TempDir(), "viewer-download.txt")
	oldStart := previewStartDownload
	t.Cleanup(func() { previewStartDownload = oldStart })
	previewStartDownload = func(a *app.App, v *app.Viewer) {
		if err := a.StartDownloadEntry(v.Entry(), dest); err != nil {
			t.Errorf("viewer StartDownloadEntry: %v", err)
		}
	}
	if err := tt.Click("下载此文件"); err != nil {
		t.Fatalf("click viewer download: %v", err)
	}
	previewPump(t, tt, "viewer download completion notice", func() bool {
		n := a.Notice.Peek()
		return a.Download.Peek() == nil && n != nil && n.Kind == app.NoticeSuccess &&
			n.Title == "下载完成" && n.Description == "已保存到 "+dest
	})
	tt.Frame()
	if a.Banner.Peek() != nil {
		t.Fatalf("viewer download completion raised a top banner: %#v", a.Banner.Peek())
	}
	if alerts := noticeAlerts(tt); len(alerts) != 0 {
		t.Fatalf("viewer download completion used a top banner: %+v", alerts)
	}
	if !tt.HasText("下载完成") || !tt.HasText("已保存到 "+dest) {
		t.Fatalf("viewer did not show the completion notice; texts: %q", tt.Texts())
	}
	checkNoticeAtBottomRight(t, tt, "下载完成", width, height)
	closeInfo, ok := tt.AccessByRole(mgo.RoleButton, "关闭通知")
	if !ok || closeInfo.Disabled {
		t.Fatalf("viewer notice close button missing or disabled: ok=%v info=%+v", ok, closeInfo)
	}
	if got, err := os.ReadFile(dest); err != nil || string(got) != body {
		t.Fatalf("viewer-triggered download wrote %q, %v; want %q", got, err, body)
	}

	tt.Advance(noticeToastTimeout + time.Second)
	if tt.HasText("下载完成") {
		t.Error("viewer completion notice stayed after five seconds")
	}
	if u := tt.Untracked(); len(u) > 0 {
		t.Errorf("untracked signal reads: %v", u)
	}
	if s := tt.StaticEffects(); len(s) > 0 {
		t.Errorf("watches that read no signal: %v", s)
	}
}

func TestNoticeRevealActionRunsAsyncAndReportsError(t *testing.T) {
	oldReveal := revealFile
	t.Cleanup(func() { revealFile = oldReveal })

	called := make(chan string, 1)
	release := make(chan struct{})
	revealFile = func(p string) error {
		called <- p
		<-release
		return errors.New("explorer unavailable")
	}

	fs := shellTestNewFS()
	h := shellTestMount(t, fs, config.Default(), 1000, 640)
	tt := h.tt
	tt.MoveTo(mgo.Point{X: 4, Y: 4})
	h.connect("h.example", "u", 22)
	if err := tt.Click("app.log"); err != nil {
		t.Fatalf("select app.log: %v", err)
	}
	tt.Frame()

	dest := filepath.Join(t.TempDir(), "reveal.txt")
	if err := h.a.StartDownload(dest); err != nil {
		t.Fatalf("StartDownload: %v", err)
	}
	h.waitFor("download completion notice", func() bool {
		n := h.a.Notice.Peek()
		return h.a.Download.Peek() == nil && n != nil && n.Kind == app.NoticeSuccess && n.Title == "下载完成"
	})
	tt.Frame()

	// Clicking the action must return promptly even though revealFile blocks.
	if err := tt.Click("在文件夹中显示"); err != nil {
		t.Fatalf("click 在文件夹中显示: %v", err)
	}
	select {
	case gotPath := <-called:
		if gotPath != dest {
			close(release)
			t.Fatalf("revealFile path = %q, want %q", gotPath, dest)
		}
	case <-time.After(2 * time.Second):
		close(release)
		t.Fatal("revealFile goroutine did not start")
	}

	close(release)
	deadline := time.Now().Add(2 * time.Second)
	for {
		tt.Advance(0)
		if n := h.a.Notice.Peek(); n != nil && n.Kind == app.NoticeWarning && n.Title == "无法打开所在文件夹" && n.Description == "explorer unavailable" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for revealFile error notice; last=%#v", h.a.Notice.Peek())
		}
		runtime.Gosched()
	}
	shellTestCheckDiagnostics(t, tt)
}
