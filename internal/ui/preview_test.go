package ui

import (
	"bytes"
	"errors"
	"image"
	"image/color"
	"image/png"
	"io"
	"math"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	mgo "github.com/egoist/mygo/ui"
	mygovideo "github.com/egoist/mygo/ui/video"

	"linux-file-look/internal/app"
	"linux-file-look/internal/config"
	"linux-file-look/internal/remote"
)

// newPreviewTestApp returns an App already connected to the in-memory
// SSH/SFTP test filesystem. Before a Tester mounts and installs its own
// dispatcher, posted work is drained by hand on the test goroutine.
func newPreviewTestApp(t *testing.T) *app.App {
	t.Helper()
	a, _ := newPreviewTestAppWithFS(t)
	return a
}

func newPreviewTestAppWithFS(t *testing.T) (*app.App, *shellTestFS) {
	t.Helper()
	a, fs, _ := newPreviewTestAppWithFSDrain(t)
	return a, fs
}

// newPreviewTestAppWithFSDrain also returns the manual dispatcher's drain for
// tests that open an asynchronous text preview before mounting a Tester.
func newPreviewTestAppWithFSDrain(t *testing.T) (*app.App, *shellTestFS, func()) {
	t.Helper()
	fs := shellTestNewFS()
	dir := t.TempDir()
	a, err := app.New(app.Options{
		ConfigPath:     filepath.Join(dir, "config.json"),
		KnownHostsPath: filepath.Join(dir, "known_hosts"),
		Secrets:        newShellTestSecrets(),
		Connector:      &shellTestConnector{fs: fs},
	})
	if err != nil {
		t.Fatalf("app.New: %v", err)
	}
	var mu sync.Mutex
	var queued []func()
	a.Attach(func(fn func()) {
		mu.Lock()
		queued = append(queued, fn)
		mu.Unlock()
	}, func(d time.Duration, fn func()) func() {
		timer := time.AfterFunc(d, fn)
		return func() { timer.Stop() }
	})
	drain := func() {
		for {
			mu.Lock()
			if len(queued) == 0 {
				mu.Unlock()
				return
			}
			fn := queued[0]
			queued = queued[1:]
			mu.Unlock()
			fn()
		}
	}
	if _, err := a.SubmitConnection(app.ConnectionInput{
		Host: "h.example", Port: 22, Username: "u",
		AuthMethod: config.AuthPassword, Password: "pw",
	}); err != nil {
		t.Fatalf("SubmitConnection: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for a.Phase.Peek() != app.PhaseConnected || a.NavPhase.Peek() != app.NavReady {
		drain()
		if a.Phase.Peek() == app.PhaseConnected && a.NavPhase.Peek() == app.NavReady {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("preview test app did not connect: phase=%v nav=%v", a.Phase.Peek(), a.NavPhase.Peek())
		}
		time.Sleep(time.Millisecond)
	}
	t.Cleanup(a.Shutdown)
	return a, fs, drain
}

func previewTestEntry(name string) remote.Entry {
	return remote.Entry{
		Path: "/home/u/" + name, Name: name, Size: 2048, Mode: 0o644, Type: "file",
	}
}

// previewTestViewer opens a viewer through a synchronous video candidate and
// resets its model to idle. This gives UI tests a registered viewer without a
// background read or player, so they may publish any preview model they need.
func previewTestViewer(t *testing.T, a *app.App) *app.Viewer {
	t.Helper()
	v := a.OpenViewer(previewTestEntry("archive.mp4"))
	if v == nil {
		t.Fatalf("OpenViewer returned nil on a connected app")
	}
	v.Preview.Set(previewIdleModel("选择一个文件以预览"))
	return v
}

type previewHarness struct {
	a    *app.App
	v    *app.Viewer
	ctrl *previewController
	tt   *mgo.Tester
}

// newPreviewHarness mounts previewPane for one viewer window in a Tester with
// a real controller bound to the viewer. setup runs as the view is made, after
// the controller exists and before previewPane, and may replace the
// controller's opener/reporter/full-screen seams. Like viewerRootFor, the root
// leaves full screen on Esc and closes the controller and viewer on cleanup.
func newPreviewHarness(t *testing.T, w, h float32, setup func(c *previewController)) *previewHarness {
	t.Helper()
	a := newPreviewTestApp(t)
	v := previewTestViewer(t, a)
	return newPreviewHarnessFor(t, a, v, w, h, setup)
}

// newPreviewHarnessFor is newPreviewHarness for an App and Viewer the caller
// opened itself (for example a text or video viewer backed by the fake FS).
func newPreviewHarnessFor(t *testing.T, a *app.App, v *app.Viewer, w, h float32, setup func(c *previewController)) *previewHarness {
	t.Helper()
	ph := &previewHarness{a: a, v: v}
	ph.tt = mgo.NewTester(func() {
		ctx := mgo.Current()
		a.Attach(ctx.Post, ctx.After)
		ctrl := newPreviewController(v)
		if ctrl.openURL == nil {
			ctrl.openURL = func(string) (*mgo.VideoPlayer, error) {
				return nil, errors.New("unexpected video open")
			}
		}
		if setup != nil {
			setup(ctrl)
		}
		ph.ctrl = ctrl
		mgo.OnCleanup(v.Close)
		mgo.Shortcut(0, mgo.KeyEscape, func() {
			if ctrl.Fullscreen.Peek() {
				ctrl.ExitFullscreen()
			}
		})
		previewPane(a, v, ctrl)
	}, w, h)
	t.Cleanup(func() {
		ph.tt.Close()
	})
	return ph
}

func previewIdleModel(msg string) *app.PreviewModel {
	return &app.PreviewModel{Phase: app.PreviewIdle, Kind: app.PreviewNone, Message: msg}
}

func previewTextModel(name, text string) *app.PreviewModel {
	return &app.PreviewModel{
		Phase: app.PreviewReady, Kind: app.PreviewText, HasEntry: true,
		Name: name, TypeLabel: "TXT", Size: int64(len(text)), Text: text, CanDownload: true,
	}
}

func TestPreviewIdleAndHeader(t *testing.T) {
	h := newPreviewHarness(t, 420, 420, nil)
	// A viewer before it has loaded anything carries the neutral idle model.
	h.v.Preview.Set(previewIdleModel("选择一个文件以预览"))
	h.tt.Frame()
	if got := h.v.Preview.Peek().Phase; got != app.PreviewIdle {
		t.Fatalf("initial phase = %v", got)
	}
	if !h.tt.HasExactText("预览") {
		t.Errorf("idle header should show 预览; texts=%q", h.tt.Texts())
	}
	if !h.tt.HasExactText("选择一个文件以预览") {
		t.Errorf("idle message missing; texts=%q", h.tt.Texts())
	}
	if !h.tt.HasExactText("只读") {
		t.Errorf("read-only badge missing in the idle header; texts=%q", h.tt.Texts())
	}
	if _, ok := h.tt.Find("下载到本地…"); ok {
		t.Errorf("idle has a download button")
	}

	h.v.Preview.Set(&app.PreviewModel{
		Phase: app.PreviewLoading, Kind: app.PreviewText, HasEntry: true,
		Name: "report.txt", TypeLabel: "TXT", Size: 2048, Message: "正在加载…",
	})
	h.tt.Frame()
	if !h.tt.HasExactText("report.txt") {
		t.Errorf("header name missing; texts=%q", h.tt.Texts())
	}
	if !h.tt.HasExactText("TXT · 2.00 KB") {
		t.Errorf("header subtitle missing; texts=%q", h.tt.Texts())
	}
	if !h.tt.HasExactText("正在加载…") {
		t.Errorf("loading text missing; texts=%q", h.tt.Texts())
	}
	if _, ok := h.tt.AccessByRole(mgo.RoleProgress, "正在加载"); !ok {
		t.Errorf("loading spinner lacks progress role/label")
	}
	if u := h.tt.Untracked(); len(u) > 0 {
		t.Errorf("untracked reads: %v", u)
	}
	if w := h.tt.OwnedWrites(); len(w) > 0 {
		t.Errorf("writes in owned scopes: %v", w)
	}
}

func TestPreviewTextAreaWrapsAndScrollsVertically(t *testing.T) {
	longLine := strings.Repeat("0123456789", 40)
	text := longLine + "\n" + strings.Repeat("line of text\n", 80)
	st := previewSourceState("long.txt", text, false)
	tt := mgo.NewTester(func() {
		previewSourceEditor(st)
	}, 300, 200)
	defer tt.Close()
	tt.Frame()
	if got := st.MaxScrollX(); got != 0 {
		t.Errorf("long line overflows horizontally: MaxScrollX=%v", got)
	}
	if content := st.LineTop(st.Buffer.LineCount()); content <= st.ViewportHeight() {
		t.Errorf("many lines do not overflow vertically: content=%v viewport=%v", content, st.ViewportHeight())
	}
	if st.ScrollX() != 0 || st.ScrollY() != 0 {
		t.Errorf("starts scrolled at %v,%v", st.ScrollX(), st.ScrollY())
	}
	st.SetScrollY(math.MaxFloat64)
	tt.Frame()
	if st.ScrollX() != 0 {
		t.Errorf("scrolling moved horizontally: X=%v", st.ScrollX())
	}
	if st.ScrollY() <= 0 {
		t.Errorf("SetScrollY did not move vertically: Y=%v", st.ScrollY())
	}
}

func TestPreviewTextStates(t *testing.T) {
	h := newPreviewHarness(t, 420, 420, nil)

	// Normal text.
	h.v.Preview.Set(previewTextModel("notes.txt", "alpha beta\ngamma delta"))
	h.tt.Frame()
	field, ok := h.tt.AccessByRole(mgo.RoleTextField, "文本内容")
	if !ok {
		t.Fatalf("text preview not exposed as text field 文本内容; access=%+v", h.tt.AccessAll())
	}
	if field.Value != "alpha beta\ngamma delta" || !field.ReadOnly || !field.Multiline {
		t.Errorf("text field = %+v, want read-only multiline text with the file content", field)
	}
	if !h.tt.HasExactText("notes.txt") || !h.tt.HasExactText("TXT · 22 B") {
		t.Errorf("header wrong; texts=%q", h.tt.Texts())
	}
	if _, ok := h.tt.Find("文本内容"); !ok {
		t.Errorf("text area not found by label")
	}
	if active, _ := h.tt.TextInputActive(); active {
		t.Errorf("unfocused text preview reports active text input")
	}
	if _, ok := h.tt.AccessByRole(mgo.RoleRadio, "源码"); ok {
		t.Errorf("plain text preview shows a Markdown source switch")
	}

	// Empty file.
	h.v.Preview.Set(&app.PreviewModel{
		Phase: app.PreviewReady, Kind: app.PreviewText, HasEntry: true,
		Name: "empty.log", TypeLabel: "LOG", Size: 0, Empty: true, Message: "空文件", CanDownload: true,
	})
	h.tt.Frame()
	if !h.tt.HasExactText("空文件") {
		t.Errorf("empty message missing; texts=%q", h.tt.Texts())
	}
	if _, ok := h.tt.Find("文本内容"); ok {
		t.Errorf("empty file shows a text area")
	}

	// Truncated text.
	body := strings.Repeat("abcdefghij", 30)
	m := previewTextModel("big.log", body)
	m.Truncated = true
	h.v.Preview.Set(m)
	h.tt.Frame()
	if !h.tt.HasExactText("仅显示前 256 KiB，内容已截断") {
		t.Errorf("truncation notice missing; texts=%q", h.tt.Texts())
	}
	if field, ok := h.tt.AccessByRole(mgo.RoleTextField, "文本内容"); !ok || field.Value != body || !field.ReadOnly {
		t.Errorf("truncated body field = %+v ok=%v, want the shown prefix as read-only text", field, ok)
	}
	notice, ok1 := h.tt.Find("仅显示前 256 KiB，内容已截断")
	area, ok2 := h.tt.Find("文本内容")
	if !ok1 || !ok2 {
		t.Fatalf("notice=%v area=%v", ok1, ok2)
	}
	if notice.Y+notice.H > area.Y+1 {
		t.Errorf("notice (bottom %v) overlaps text area (top %v)", notice.Y+notice.H, area.Y)
	}
	if area.X < 0 || area.X+area.W > 421 || area.Y+area.H > 421 {
		t.Errorf("text area %+v outside pane", area)
	}
	if u := h.tt.Untracked(); len(u) > 0 {
		t.Errorf("untracked reads: %v", u)
	}
	if w := h.tt.OwnedWrites(); len(w) > 0 {
		t.Errorf("writes in owned scopes: %v", w)
	}
}

func TestPreviewTextSelectableCopy(t *testing.T) {
	h := newPreviewHarness(t, 360, 260, nil)
	body := "first line\nsecond line"
	h.v.Preview.Set(previewTextModel("copy.txt", body))
	h.tt.Frame()
	area, ok := h.tt.Find("文本内容")
	if !ok || area.W <= 0 || area.H <= 0 {
		t.Fatalf("text area not found; texts=%q", h.tt.Texts())
	}
	// Click the text right of the line-number gutter to focus the editor.
	h.tt.ClickAt(mgo.Point{X: area.X + area.W/2, Y: area.Y + area.H/2})
	h.tt.Frame()
	if active, noIME := h.tt.TextInputActive(); active && !noIME {
		t.Fatalf("preview text behaves as an editable input")
	}
	field, ok := h.tt.AccessByRole(mgo.RoleTextField, "文本内容")
	if !ok || !field.ReadOnly || !field.Multiline {
		t.Fatalf("text field = %+v ok=%v, want read-only multiline", field, ok)
	}
	h.tt.Key(mgo.Ctrl, mgo.KeyA)
	h.tt.Key(mgo.Ctrl, mgo.KeyC)
	got := h.tt.Clipboard()
	// Copying selects the buffer only: the gutter's line numbers never leak
	// into copied text.
	if got != body {
		t.Errorf("clipboard after Ctrl+A/C = %q, want exactly the previewed text %q", got, body)
	}
	h.tt.Type("MUST-NOT-EDIT")
	h.tt.Frame()
	if after, ok := h.tt.AccessByRole(mgo.RoleTextField, "文本内容"); !ok || after.Value != body {
		t.Errorf("read-only text changed after typing: %+v ok=%v", after, ok)
	}
}

func TestPreviewImageFitsPane(t *testing.T) {
	h := newPreviewHarness(t, 420, 320, nil)
	img := image.NewRGBA(image.Rect(0, 0, 80, 40))
	for i := range img.Pix {
		img.Pix[i] = 200
	}
	img.SetRGBA(1, 1, color.RGBA{R: 255, A: 255})
	h.v.Preview.Set(&app.PreviewModel{
		Phase: app.PreviewReady, Kind: app.PreviewImage, HasEntry: true,
		Name: "shot.png", TypeLabel: "PNG", Size: 1234,
		Image: mgo.NewBitmap(img), ImageWidth: 80, ImageHeight: 40, CanDownload: true,
	})
	h.tt.Frame()
	r, ok := h.tt.Find("shot.png 图片预览")
	if !ok {
		t.Fatalf("image not found by label; texts=%q", h.tt.Texts())
	}
	if r.W <= 0 || r.H <= 0 {
		t.Fatalf("image bounds %+v", r)
	}
	if r.W > 421 || r.H > 321 {
		t.Errorf("image %+v exceeds pane", r)
	}
	header, _ := h.tt.Find("shot.png")
	if r.Y < header.Y {
		t.Errorf("image %+v starts above header %+v", r, header)
	}
	h.tt.Resize(300, 260)
	h.tt.Frame()
	r2, ok := h.tt.Find("shot.png 图片预览")
	if !ok || r2.W <= 0 || r2.H <= 0 || r2.W > 301 || r2.H > 261 {
		t.Errorf("after resize image bounds %+v ok=%v", r2, ok)
	}
}

func TestPreviewUnsupportedAndErrorButtons(t *testing.T) {
	oldDownload := previewStartDownload
	t.Cleanup(func() { previewStartDownload = oldDownload })
	var dialogCalls []*app.Viewer
	previewStartDownload = func(a *app.App, v *app.Viewer) { dialogCalls = append(dialogCalls, v) }

	h := newPreviewHarness(t, 420, 360, nil)
	if h.a.Phase.Peek() != app.PhaseConnected {
		t.Fatalf("harness app should start connected, phase=%v", h.a.Phase.Peek())
	}
	// Only the phase signal is moved to disconnected: the content state is
	// kept so the disabled download guard can be observed without losing the
	// header and unsupported view.
	h.a.Phase.Set(app.PhaseDisconnected)
	h.v.Preview.Set(&app.PreviewModel{
		Phase: app.PreviewUnsupported, Kind: app.PreviewOther, HasEntry: true,
		Name: "archive.bin", TypeLabel: "BIN", Size: 2048, Message: "不支持预览此类型", CanDownload: true,
	})
	h.tt.Frame()
	if !h.tt.HasExactText("不支持预览此类型") {
		t.Fatalf("unsupported message missing; texts=%q", h.tt.Texts())
	}
	if !h.tt.HasExactText("只读") {
		t.Errorf("read-only badge missing; texts=%q", h.tt.Texts())
	}
	btn, ok := h.tt.AccessByRole(mgo.RoleButton, "下载到本地…")
	if !ok {
		t.Fatalf("download button missing")
	}
	if !btn.Disabled {
		t.Errorf("download button should be disabled while disconnected")
	}
	_ = h.tt.Click("下载到本地…")
	if len(dialogCalls) != 0 {
		t.Errorf("disabled download button opened the dialog")
	}

	// Connected: the model says this viewer's ordinary file is downloadable,
	// so the content action is enabled again.
	h.a.Phase.Set(app.PhaseConnected)
	h.tt.Frame()
	btn, ok = h.tt.AccessByRole(mgo.RoleButton, "下载到本地…")
	if !ok {
		t.Fatalf("download button missing after reconnecting")
	}
	if btn.Disabled {
		t.Errorf("download button should be enabled for one selected file when connected")
	}
	if err := h.tt.Click("下载到本地…"); err != nil {
		t.Errorf("click download: %v", err)
	}
	if len(dialogCalls) != 1 || dialogCalls[0] != h.v {
		t.Errorf("download dialog calls = %d, want 1 for this viewer", len(dialogCalls))
	}

	// Ready content carries the download action in the viewer header, wired to
	// the same hook with the same viewer.
	h.v.Preview.Set(previewTextModel("notes.txt", "hello"))
	h.tt.Frame()
	if !h.tt.HasExactText("notes.txt") || !h.tt.HasExactText("TXT · 5 B") {
		t.Errorf("ready header missing name/subtitle; texts=%q", h.tt.Texts())
	}
	headerDownload, ok := h.tt.AccessByRole(mgo.RoleButton, "下载此文件")
	if !ok {
		t.Fatalf("header download button missing for ready content; texts=%q", h.tt.Texts())
	}
	if headerDownload.Disabled {
		t.Errorf("header download button should be enabled while connected")
	}
	if err := h.tt.Click("下载此文件"); err != nil {
		t.Errorf("click header download: %v", err)
	}
	if len(dialogCalls) != 2 || dialogCalls[1] != h.v {
		t.Errorf("header download calls = %d, want a second call for this viewer", len(dialogCalls))
	}

	// A running download disables both header and state actions.
	h.a.Download.Set(&app.DownloadState{Name: "archive.bin", Total: 2048})
	h.tt.Frame()
	if head, _ := h.tt.AccessByRole(mgo.RoleButton, "下载此文件"); !head.Disabled {
		t.Errorf("header download button should be disabled while a download runs")
	}
	if err := h.tt.Click("下载此文件"); err == nil {
		if len(dialogCalls) != 2 {
			t.Errorf("disabled header download opened the dialog")
		}
	}
	h.a.Download.Set(nil)
	h.tt.Frame()
	if head, _ := h.tt.AccessByRole(mgo.RoleButton, "下载此文件"); head.Disabled {
		t.Errorf("header download button should be enabled again after download ends")
	}

	// Text read error: retry and download.
	h.v.Preview.Set(&app.PreviewModel{
		Phase: app.PreviewError, Kind: app.PreviewText, HasEntry: true,
		Name: "secret.txt", TypeLabel: "TXT", Size: 64, Message: "读取失败：没有权限读取该文件。",
		CanRetry: true, CanDownload: true,
	})
	h.tt.Frame()
	if !h.tt.HasExactText("读取失败：没有权限读取该文件。") {
		t.Errorf("error text missing; texts=%q", h.tt.Texts())
	}
	if _, ok := h.tt.AccessByRole(mgo.RoleButton, "重试"); !ok {
		t.Errorf("retry button missing for retriable error")
	}
	if _, ok := h.tt.AccessByRole(mgo.RoleButton, "下载到本地…"); !ok {
		t.Errorf("download button missing in error state")
	}
	// A running download disables the content action too.
	h.a.Download.Set(&app.DownloadState{Name: "secret.txt", Total: 64})
	h.tt.Frame()
	btn, ok = h.tt.AccessByRole(mgo.RoleButton, "下载到本地…")
	if !ok || !btn.Disabled {
		t.Errorf("content download button should be disabled while a download runs; ok=%v disabled=%v", ok, btn.Disabled)
	}
	h.a.Download.Set(nil)
	h.tt.Frame()
	btn, ok = h.tt.AccessByRole(mgo.RoleButton, "下载到本地…")
	if !ok || btn.Disabled {
		t.Errorf("content download button should be enabled again after download ends; ok=%v disabled=%v", ok, btn.Disabled)
	}

	// Error without download permission: only retry.
	h.v.Preview.Set(&app.PreviewModel{
		Phase: app.PreviewError, Kind: app.PreviewText, HasEntry: true,
		Name: "x.txt", TypeLabel: "TXT", Size: 1, Message: "失败", CanRetry: true,
	})
	h.tt.Frame()
	if _, ok := h.tt.AccessByRole(mgo.RoleButton, "下载到本地…"); ok {
		t.Errorf("download button shown although CanDownload is false")
	}
	if _, ok := h.tt.AccessByRole(mgo.RoleButton, "下载此文件"); ok {
		t.Errorf("header download button shown although CanDownload is false")
	}
	if _, ok := h.tt.AccessByRole(mgo.RoleButton, "重试"); !ok {
		t.Errorf("retry button missing for retriable error without download permission")
	}

	// Video failure: download only, never retry, even if CanRetry is set.
	h.v.Preview.Set(&app.PreviewModel{
		Phase: app.PreviewError, Kind: app.PreviewVideo, HasEntry: true,
		Name: "clip.mp4", TypeLabel: "MP4", Size: 9999,
		Message: "无法播放此视频（可能缺少系统解码器）", CanRetry: true, CanDownload: true,
	})
	h.tt.Frame()
	if !h.tt.HasExactText("无法播放此视频（可能缺少系统解码器）") {
		t.Errorf("video error missing; texts=%q", h.tt.Texts())
	}
	if _, ok := h.tt.AccessByRole(mgo.RoleButton, "重试"); ok {
		t.Errorf("video error offered retry")
	}
	if _, ok := h.tt.AccessByRole(mgo.RoleButton, "下载到本地…"); !ok {
		t.Errorf("video error lacks download button")
	}
	if _, ok := h.tt.Find("视频预览"); ok {
		t.Errorf("video element still shown in error state")
	}
	if !h.tt.HasExactText("clip.mp4") {
		t.Errorf("failed video header name missing; texts=%q", h.tt.Texts())
	}
	if u := h.tt.Untracked(); len(u) > 0 {
		t.Errorf("untracked reads: %v", u)
	}
	if w := h.tt.OwnedWrites(); len(w) > 0 {
		t.Errorf("writes in owned scopes: %v", w)
	}
}

func TestFormatDuration(t *testing.T) {
	cases := []struct {
		in   time.Duration
		want string
	}{
		{-time.Second, "--:--"},
		{0, "--:--"},
		{500 * time.Millisecond, "00:00"},
		{59 * time.Second, "00:59"},
		{60 * time.Second, "01:00"},
		{61*time.Second + 900*time.Millisecond, "01:01"},
		{time.Hour + 2*time.Minute + 3*time.Second, "1:02:03"},
	}
	for _, c := range cases {
		if got := formatDuration(c.in); got != c.want {
			t.Errorf("formatDuration(%v) = %q, want %q", c.in, got, c.want)
		}
	}
}

// previewTestDecoder is a decoder-backed player source for tests. It reports a
// duration, supports seeking and can fail after a given number of frames.
type previewTestDecoder struct {
	mu       sync.Mutex
	frames   int
	frameDur time.Duration
	next     int
	failAt   int // -1 never; otherwise Next fails once next >= failAt
	failErr  error
	seeks    []time.Duration
	produced int // Next calls that returned a frame, for pacing tests
	closed   chan struct{}
	once     sync.Once
}

func newPreviewTestDecoder(frames int, frameDur time.Duration) *previewTestDecoder {
	return &previewTestDecoder{
		frames: frames, frameDur: frameDur, failAt: -1,
		failErr: errors.New("decoder failed"), closed: make(chan struct{}),
	}
}

func (d *previewTestDecoder) Next() (mgo.VideoFrame, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.failAt >= 0 && d.next >= d.failAt {
		return mgo.VideoFrame{}, d.failErr
	}
	if d.next >= d.frames {
		return mgo.VideoFrame{}, io.EOF
	}
	img := image.NewRGBA(image.Rect(0, 0, 16, 9))
	c := color.RGBA{R: uint8(40 + 10*d.next), G: 90, B: 160, A: 255}
	for i := 0; i < len(img.Pix); i += 4 {
		img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3] = c.R, c.G, c.B, c.A
	}
	d.next++
	d.produced++
	return mgo.VideoFrame{Image: img, Duration: d.frameDur}, nil
}

func (d *previewTestDecoder) producedCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.produced
}

func (d *previewTestDecoder) Rewind() error {
	d.mu.Lock()
	d.next = 0
	d.mu.Unlock()
	return nil
}

func (d *previewTestDecoder) Seek(at time.Duration) (time.Duration, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.seeks = append(d.seeks, at)
	idx := int(at / d.frameDur)
	if idx >= d.frames {
		idx = d.frames - 1
	}
	if idx < 0 {
		idx = 0
	}
	d.next = idx
	return time.Duration(idx) * d.frameDur, nil
}

func (d *previewTestDecoder) Duration() time.Duration {
	return time.Duration(d.frames) * d.frameDur
}

func (d *previewTestDecoder) Close() error {
	d.once.Do(func() { close(d.closed) })
	return nil
}

func (d *previewTestDecoder) seekCount() int {
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.seeks)
}

// previewNoDurationDecoder hides Duration from the player.
type previewNoDurationDecoder struct {
	inner *previewTestDecoder
}

func (d previewNoDurationDecoder) Next() (mgo.VideoFrame, error) { return d.inner.Next() }
func (d previewNoDurationDecoder) Rewind() error                 { return d.inner.Rewind() }
func (d previewNoDurationDecoder) Seek(at time.Duration) (time.Duration, error) {
	return d.inner.Seek(at)
}
func (d previewNoDurationDecoder) Close() error { return d.inner.Close() }

func newPreviewTestPlayer(t *testing.T, dec mgo.VideoDecoder) *mgo.VideoPlayer {
	t.Helper()
	p, err := mgo.NewVideoPlayer(dec)
	if err != nil {
		t.Fatalf("NewVideoPlayer: %v", err)
	}
	t.Cleanup(p.Close)
	return p
}

func videoModel(token, name string) *app.PreviewModel {
	return &app.PreviewModel{
		Phase: app.PreviewReady, Kind: app.PreviewVideo, HasEntry: true,
		Name: name, TypeLabel: "MP4", Size: 1234,
		VideoURL: "http://127.0.0.1:1/v/" + token, Token: token, CanDownload: true,
	}
}

func waitClosed(t *testing.T, dec *previewTestDecoder) {
	t.Helper()
	select {
	case <-dec.closed:
	case <-time.After(3 * time.Second):
		t.Fatalf("decoder was not closed")
	}
}

// advanceVideoFrames moves the tester's clock one frame duration at a time,
// waiting each time for the decoder goroutine to be at least two frames ahead,
// as MyGo's own player tests do: the goroutine decodes only a few frames ahead
// and cannot run ahead of the virtual clock on its own.
func advanceVideoFrames(t *testing.T, tt *mgo.Tester, dec *previewTestDecoder, frames int) {
	t.Helper()
	// Before the i-th step the decoder must have produced the first frame
	// plus the two frames it buffers ahead plus the one blocked sending:
	// i+3 frames in all.
	for i := 1; i <= frames; i++ {
		want := i + 3
		waitFor(t, "decoder frames ahead", 3*time.Second, func() bool { return dec.producedCount() >= want })
		tt.Advance(dec.frameDur)
	}
}

func waitFor(t *testing.T, what string, max time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(max)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

type previewControllerHarness struct {
	a        *app.App
	v        *app.Viewer
	ctrl     *previewController
	tt       *mgo.Tester
	opened   []string
	openErrs map[string]error
	openP    map[string]*mgo.VideoPlayer
	reports  []previewReport
	fsCalls  []bool
}

type previewReport struct {
	token string
	err   error
}

// newControllerHarness mounts only the controller; opener, reporter and
// full-screen hook are replaced with spies.
func newControllerHarness(t *testing.T) *previewControllerHarness {
	t.Helper()
	a := newPreviewTestApp(t)
	ph := &previewControllerHarness{
		a:        a,
		v:        previewTestViewer(t, a),
		openErrs: map[string]error{},
		openP:    map[string]*mgo.VideoPlayer{},
	}
	ph.tt = mgo.NewTester(func() {
		ctx := mgo.Current()
		ph.a.Attach(ctx.Post, ctx.After)
		c := newPreviewController(ph.v)
		c.openURL = func(url string) (*mgo.VideoPlayer, error) {
			ph.opened = append(ph.opened, url)
			if err := ph.openErrs[url]; err != nil {
				return ph.openP[url], err
			}
			if p := ph.openP[url]; p != nil {
				return p, nil
			}
			return nil, errors.New("no player configured for " + url)
		}
		c.reportFailure = func(token string, err error) {
			ph.reports = append(ph.reports, previewReport{token: token, err: err})
		}
		c.setFullScreen = func(on bool) { ph.fsCalls = append(ph.fsCalls, on) }
		ph.ctrl = c
	}, 200, 160)
	t.Cleanup(func() { ph.tt.Close() })
	return ph
}

func TestPreviewControllerLifecycle(t *testing.T) {
	ph := newControllerHarness(t)
	if ph.ctrl.Fullscreen.Peek() || ph.ctrl.Player.Peek() != nil {
		t.Fatalf("controller starts with fullscreen=%v player=%v", ph.ctrl.Fullscreen.Peek(), ph.ctrl.Player.Peek())
	}
	decA := newPreviewTestDecoder(4, 100*time.Millisecond)
	pA := newPreviewTestPlayer(t, decA)
	decB := newPreviewTestDecoder(4, 100*time.Millisecond)
	pB := newPreviewTestPlayer(t, decB)
	decC := newPreviewTestDecoder(4, 100*time.Millisecond)
	pC := newPreviewTestPlayer(t, decC)
	decD := newPreviewTestDecoder(4, 100*time.Millisecond)
	pD := newPreviewTestPlayer(t, decD)
	for _, m := range []*app.PreviewModel{videoModel("tok-a", "a.mp4"), videoModel("tok-b", "b.mp4"), videoModel("tok-c", "c.mp4"), videoModel("tok-d", "d.mp4")} {
		ph.openP[m.VideoURL] = map[string]*mgo.VideoPlayer{"tok-a": pA, "tok-b": pB, "tok-c": pC, "tok-d": pD}[m.Token]
	}

	// A ready video opens its URL and publishes the player.
	mA := videoModel("tok-a", "a.mp4")
	ph.v.Preview.Set(mA)
	if len(ph.opened) != 1 || ph.opened[0] != mA.VideoURL {
		t.Fatalf("opened = %v, want [%s]", ph.opened, mA.VideoURL)
	}
	if ph.ctrl.Player.Peek() != pA || ph.ctrl.Player.Get() != pA {
		t.Fatalf("Player signal = %v, want pA", ph.ctrl.Player.Peek())
	}
	if pA.Volume() != previewDefaultVolume {
		t.Errorf("default volume = %v, want %v", pA.Volume(), previewDefaultVolume)
	}
	if pA.Muted() {
		t.Errorf("new player starts muted")
	}

	// Switching to another video closes the old one before opening the new.
	mB := videoModel("tok-b", "b.mp4")
	ph.v.Preview.Set(mB)
	waitClosed(t, decA)
	if len(ph.opened) != 2 || ph.opened[1] != mB.VideoURL {
		t.Fatalf("opened = %v, want second open %s", ph.opened, mB.VideoURL)
	}
	if ph.ctrl.Player.Peek() != pB {
		t.Fatalf("Player signal = %v, want pB", ph.ctrl.Player.Peek())
	}
	if pA.Playing() {
		t.Errorf("old player still playing")
	}

	// Leaving video (loading, error, idle, text…) closes and clears.
	ph.v.Preview.Set(&app.PreviewModel{Phase: app.PreviewLoading, Kind: app.PreviewText, HasEntry: true, Name: "x.txt", Message: "正在加载…"})
	waitClosed(t, decB)
	if ph.ctrl.Player.Peek() != nil {
		t.Errorf("Player signal not cleared for loading model")
	}
	if ph.ctrl.player != nil || ph.ctrl.token != "" {
		t.Errorf("controller kept player/token after stop: %v %q", ph.ctrl.player, ph.ctrl.token)
	}
	if len(ph.opened) != 2 {
		t.Errorf("non-video model opened a player: %v", ph.opened)
	}

	// Text previews never open a player.
	ph.v.Preview.Set(previewTextModel("readme.txt", "hello"))
	if len(ph.opened) != 2 || ph.ctrl.Player.Peek() != nil {
		t.Errorf("text preview opened a player")
	}

	// Back to video: opens again with a fresh player.
	mC := videoModel("tok-c", "c.mp4")
	ph.v.Preview.Set(mC)
	if ph.ctrl.Player.Peek() != pC || len(ph.opened) != 3 {
		t.Fatalf("reopening video failed: player=%v opened=%d", ph.ctrl.Player.Peek(), len(ph.opened))
	}

	// Close stops and closes the current player, clears signals, is repeatable,
	// and prevents later models from opening anything.
	ph.ctrl.Close()
	waitClosed(t, decC)
	if ph.ctrl.Player.Peek() != nil || ph.ctrl.player != nil || ph.ctrl.token != "" {
		t.Errorf("Close left state: player=%v signal=%v token=%q", ph.ctrl.player, ph.ctrl.Player.Peek(), ph.ctrl.token)
	}
	ph.ctrl.Close()
	ph.v.Preview.Set(videoModel("tok-d", "d.mp4"))
	if len(ph.opened) != 3 {
		t.Errorf("closed controller opened a player: %v", ph.opened)
	}
	if len(ph.reports) != 0 {
		t.Errorf("unexpected failure reports: %v", ph.reports)
	}
	_ = decD
	_ = pD
}

func TestPreviewControllerOpenErrors(t *testing.T) {
	ph := newControllerHarness(t)
	boom := errors.New("no media framework")
	mA := &app.PreviewModel{
		Phase: app.PreviewReady, Kind: app.PreviewVideo, HasEntry: true,
		Name: "bad.mp4", TypeLabel: "MP4", Size: 10, VideoURL: "http://127.0.0.1:1/v/tok-bad", Token: "tok-bad",
	}
	ph.openErrs[mA.VideoURL] = boom
	ph.v.Preview.Set(mA)
	if len(ph.reports) != 1 || ph.reports[0].token != "tok-bad" || !errors.Is(ph.reports[0].err, boom) {
		t.Fatalf("reports = %+v, want one tok-bad/boom", ph.reports)
	}
	if ph.ctrl.Player.Peek() != nil || ph.ctrl.player != nil || ph.ctrl.token != "" {
		t.Errorf("failed open kept a player/token: %v %q", ph.ctrl.player, ph.ctrl.token)
	}

	// A reporter that moves the app to its error model (as PreviewPlaybackFailed
	// does) must not cause another open attempt or loop.
	ph2 := newControllerHarness(t)
	ph2.openErrs["http://127.0.0.1:1/v/tok-bad"] = boom
	var inApplyReports int
	ph2.ctrl.reportFailure = func(token string, err error) {
		inApplyReports++
		ph2.v.Preview.Set(&app.PreviewModel{
			Phase: app.PreviewError, Kind: app.PreviewVideo, HasEntry: true,
			Name: "bad.mp4", TypeLabel: "MP4", Size: 10,
			Message: "无法播放此视频（可能缺少系统解码器）", CanDownload: true,
		})
	}
	ph2.v.Preview.Set(mA)
	if inApplyReports != 1 {
		t.Errorf("report called %d times, want 1", inApplyReports)
	}
	if len(ph2.opened) != 1 {
		t.Errorf("opened %d times after failure, want 1", len(ph2.opened))
	}
	if got := ph2.v.Preview.Peek(); got == nil || got.Phase != app.PreviewError {
		t.Errorf("preview did not move to error: %+v", got)
	}
	if ph2.ctrl.Player.Peek() != nil {
		t.Errorf("Player signal not nil in error state")
	}
}

func TestPreviewControllerOldPlayerErrorsIgnored(t *testing.T) {
	ph := newControllerHarness(t)
	decA := newPreviewTestDecoder(4, 100*time.Millisecond)
	pA := newPreviewTestPlayer(t, decA)
	decB := newPreviewTestDecoder(4, 100*time.Millisecond)
	pB := newPreviewTestPlayer(t, decB)
	mA := videoModel("tok-a", "a.mp4")
	mB := videoModel("tok-b", "b.mp4")
	ph.openP[mA.VideoURL], ph.openP[mB.VideoURL] = pA, pB

	ph.v.Preview.Set(mA)
	seqA := ph.ctrl.openSeq
	ph.v.Preview.Set(mB)
	seqB := ph.ctrl.openSeq
	if seqA == seqB {
		t.Fatalf("open generation did not advance")
	}
	boom := errors.New("late failure")

	// Old player and old generation: ignored.
	ph.ctrl.handlePlayerError(seqA, "tok-a", pA, boom)
	// Current player but wrong token: ignored.
	ph.ctrl.handlePlayerError(seqB, "tok-a", pB, boom)
	// Wrong player with current token: ignored.
	ph.ctrl.handlePlayerError(seqB, "tok-b", pA, boom)
	// Nil error: ignored.
	ph.ctrl.handlePlayerError(seqB, "tok-b", pB, nil)
	if len(ph.reports) != 0 {
		t.Fatalf("stale errors reported: %+v", ph.reports)
	}
	// Current player, token and generation: reported once.
	ph.ctrl.handlePlayerError(seqB, "tok-b", pB, boom)
	if len(ph.reports) != 1 || ph.reports[0].token != "tok-b" || !errors.Is(ph.reports[0].err, boom) {
		t.Fatalf("reports = %+v, want current player's error", ph.reports)
	}

	// The same player pointer reopened under a new generation: the old
	// generation must not report against it.
	decC := newPreviewTestDecoder(4, 100*time.Millisecond)
	pC := newPreviewTestPlayer(t, decC)
	mC := videoModel("tok-c", "c.mp4")
	ph.openP[mC.VideoURL] = pC
	ph.v.Preview.Set(mC)
	seqC := ph.ctrl.openSeq
	ph.ctrl.handlePlayerError(seqB, "tok-b", pA, boom)
	if len(ph.reports) != 1 {
		t.Errorf("stale generation reported: %+v", ph.reports)
	}
	ph.ctrl.handlePlayerError(seqC, "tok-c", pC, boom)
	if len(ph.reports) != 2 || ph.reports[1].token != "tok-c" {
		t.Errorf("current error not reported: %+v", ph.reports)
	}
}

func TestPreviewControllerFullscreen(t *testing.T) {
	ph := newControllerHarness(t)
	decA := newPreviewTestDecoder(4, 100*time.Millisecond)
	pA := newPreviewTestPlayer(t, decA)
	decB := newPreviewTestDecoder(4, 100*time.Millisecond)
	pB := newPreviewTestPlayer(t, decB)
	mA := videoModel("tok-a", "a.mp4")
	mB := videoModel("tok-b", "b.mp4")
	ph.openP[mA.VideoURL], ph.openP[mB.VideoURL] = pA, pB

	// No video preview: ToggleFullscreen does nothing.
	ph.ctrl.ToggleFullscreen()
	if len(ph.fsCalls) != 0 || ph.ctrl.Fullscreen.Peek() {
		t.Fatalf("fullscreen entered without a video: calls=%v state=%v", ph.fsCalls, ph.ctrl.Fullscreen.Peek())
	}

	ph.v.Preview.Set(mA)
	ph.ctrl.ToggleFullscreen()
	if len(ph.fsCalls) != 1 || ph.fsCalls[0] != true || !ph.ctrl.Fullscreen.Peek() {
		t.Fatalf("enter fullscreen: calls=%v state=%v", ph.fsCalls, ph.ctrl.Fullscreen.Peek())
	}
	ph.ctrl.ToggleFullscreen()
	if len(ph.fsCalls) != 2 || ph.fsCalls[1] != false || ph.ctrl.Fullscreen.Peek() {
		t.Fatalf("leave fullscreen: calls=%v state=%v", ph.fsCalls, ph.ctrl.Fullscreen.Peek())
	}
	// ExitFullscreen when not full screen is a no-op.
	ph.ctrl.ExitFullscreen()
	if len(ph.fsCalls) != 2 {
		t.Errorf("ExitFullscreen called the window while not fullscreen: %v", ph.fsCalls)
	}

	// Entering full screen, then switching to another video, leaves full
	// screen before the new video shows.
	ph.ctrl.ToggleFullscreen()
	ph.v.Preview.Set(mB)
	waitClosed(t, decA)
	if len(ph.fsCalls) != 4 || ph.fsCalls[2] != true || ph.fsCalls[3] != false {
		t.Errorf("switching videos in fullscreen: calls=%v", ph.fsCalls)
	}
	if ph.ctrl.Fullscreen.Peek() {
		t.Errorf("still fullscreen after switching video")
	}
	if ph.ctrl.Player.Peek() != pB {
		t.Errorf("new video not opened after leaving fullscreen")
	}

	// Close while full screen exits it and closes the player; a second Close
	// does not call the window again.
	ph.ctrl.ToggleFullscreen()
	if !ph.ctrl.Fullscreen.Peek() {
		t.Fatalf("could not enter fullscreen again")
	}
	ph.ctrl.Close()
	waitClosed(t, decB)
	if ph.ctrl.Fullscreen.Peek() {
		t.Errorf("Close left Fullscreen true")
	}
	if len(ph.fsCalls) != 6 || ph.fsCalls[4] != true || ph.fsCalls[5] != false {
		t.Errorf("fullscreen calls around Close: %v", ph.fsCalls)
	}
	ph.ctrl.Close()
	ph.ctrl.ExitFullscreen()
	if len(ph.fsCalls) != 6 {
		t.Errorf("repeated Close/ExitFullscreen called the window: %v", ph.fsCalls)
	}
}

// TestSeekGuard covers the slider/position feedback rules directly.
func TestSeekGuard(t *testing.T) {
	t0 := time.Unix(1000, 0)
	var g seekGuard
	// A fresh guard mirrors a position far enough away from the slider.
	if v, ok := g.position(t0, 1.5, 0); !ok || v != 1.5 {
		t.Fatalf("position mirror = %v,%v", v, ok)
	}
	// The mirrored slider write is consumed, not seeked.
	if g.slider(1.5) {
		t.Errorf("mirrored slider change treated as user seek")
	}
	// Small differences do not move the slider.
	if _, ok := g.position(t0, 1.52, 1.5); ok {
		t.Errorf("slider moved for 0.02s difference")
	}
	// A real user change is seeked.
	if !g.slider(2.25) {
		t.Errorf("user slider change ignored")
	}
	g.markSeek(t0)
	// Within 300 ms of a seek, position updates are ignored even when held is
	// false and protection has expired.
	g.press()
	g.release()
	g.expire(g.gen)
	if _, ok := g.position(t0.Add(200*time.Millisecond), 0.5, 2.25); ok {
		t.Errorf("position pulled slider back 200ms after seek")
	}
	// After the protect window the position followed again.
	v, ok := g.position(t0.Add(320*time.Millisecond), 2.5, 2.25)
	if !ok || v != 2.5 {
		t.Errorf("position not followed after protect: %v,%v", v, ok)
	}
	if g.slider(2.5) {
		t.Errorf("post-protect mirror was seeked")
	}

	// While held, position updates are ignored, however long.
	g.press()
	if _, ok := g.position(t0.Add(2*time.Second), 3.0, 2.5); ok {
		t.Errorf("position moved slider while held")
	}
	// Release protects for 250 ms; re-holding before the timer cancels it for
	// as long as it lasts.
	gen := g.release()
	g.press()
	g.expire(gen)
	if !g.protected {
		t.Errorf("expired timer ended protection during a new press")
	}
	gen = g.release()
	g.expire(gen)
	if _, ok := g.position(t0.Add(2*time.Second), 3.0, 2.5); !ok {
		t.Errorf("position not followed after release grace")
	}
	if g.slider(3.0) {
		t.Errorf("mirror after release grace was seeked")
	}

	// A keyboard step (hold) protects for its generation; a newer period
	// outlives the older timer.
	gen1 := g.hold()
	gen2 := g.hold()
	g.expire(gen1)
	if !g.protected {
		t.Errorf("older timer cleared newer protection")
	}
	g.press()
	g.expire(gen2)
	if !g.protected {
		t.Errorf("timer cleared protection while held")
	}
	g.release()
	// A user change that happens to equal the mirrored value is ignored only
	// when it consumes a pending mirror; otherwise user changes seek.
	if g.syncing {
		t.Fatalf("guard unexpectedly syncing")
	}
	if !g.slider(0.1) {
		t.Errorf("user change ignored with no mirror pending")
	}
}

func TestPreviewVideoPreparingPlaceholder(t *testing.T) {
	opened := 0
	reports := 0
	h := newPreviewHarness(t, 420, 360, func(c *previewController) {
		c.openURL = func(string) (*mgo.VideoPlayer, error) {
			opened++
			return nil, errors.New("boom")
		}
		c.reportFailure = func(token string, err error) {
			if token != "tok-prep" || err == nil {
				t.Errorf("reportFailure(%q, %v)", token, err)
			}
			reports++
		}
	})
	h.v.Preview.Set(videoModel("tok-prep", "prep.mp4"))
	h.tt.Frame()
	if opened != 1 || reports != 1 {
		t.Fatalf("opened=%d reports=%d, want 1 and 1", opened, reports)
	}
	if !h.tt.HasExactText("正在准备视频…") {
		t.Errorf("preparing placeholder missing; texts=%q", h.tt.Texts())
	}
	if _, ok := h.tt.AccessByRole(mgo.RoleProgress, "正在准备视频"); !ok {
		t.Errorf("preparing spinner missing")
	}
	if _, ok := h.tt.Find("视频预览"); ok {
		t.Errorf("video shown without a player")
	}
	if u := h.tt.Untracked(); len(u) > 0 {
		t.Errorf("untracked reads: %v", u)
	}
	if w := h.tt.OwnedWrites(); len(w) > 0 {
		t.Errorf("writes in owned scopes: %v", w)
	}
}

func advanceUntil(t *testing.T, tt *mgo.Tester, max time.Duration, cond func() bool) {
	t.Helper()
	step := 50 * time.Millisecond
	deadline := time.Now().Add(3 * time.Second)
	for elapsed := time.Duration(0); elapsed <= max; elapsed += step {
		if cond() {
			return
		}
		tt.Advance(step)
		time.Sleep(time.Millisecond)
		if time.Now().After(deadline) {
			break
		}
	}
	if !cond() {
		t.Fatalf("condition not reached within %v", max)
	}
}

func TestPreviewVideoControls(t *testing.T) {
	dec := newPreviewTestDecoder(40, 100*time.Millisecond) // 4s
	p := newPreviewTestPlayer(t, dec)
	var opened []string
	var reports []previewReport
	h := newPreviewHarness(t, 420, 460, func(c *previewController) {
		c.openURL = func(url string) (*mgo.VideoPlayer, error) {
			opened = append(opened, url)
			return p, nil
		}
		c.reportFailure = func(token string, err error) {
			reports = append(reports, previewReport{token, err})
		}
	})
	m := videoModel("tok-play", "clip.mp4")
	h.v.Preview.Set(m)
	h.tt.Frame()
	if len(opened) != 1 || opened[0] != m.VideoURL {
		t.Fatalf("opened = %v", opened)
	}
	if h.ctrl.Player.Peek() != p {
		t.Fatalf("player not published")
	}
	if !h.tt.HasExactText("clip.mp4") || !h.tt.HasExactText("MP4 · 1.21 KB") {
		t.Errorf("header wrong; texts=%q", h.tt.Texts())
	}

	// The video has a real, non-zero area inside the pane.
	vr, ok := h.tt.Find("视频预览")
	if !ok {
		t.Fatalf("video element not found; texts=%q", h.tt.Texts())
	}
	header, _ := h.tt.Find("clip.mp4")
	if vr.W <= 100 || vr.H <= 60 {
		t.Errorf("video area too small: %+v", vr)
	}
	if vr.Y < header.Y+header.H-1 {
		t.Errorf("video %+v overlaps header %+v", vr, header)
	}
	if vr.X < 0 || vr.X+vr.W > 421 || vr.Y+vr.H > 461 {
		t.Errorf("video %+v outside pane", vr)
	}

	// Progress slider: enabled, range 0..duration, starts at 0.
	ps, ok := h.tt.AccessByRole(mgo.RoleSlider, "播放进度")
	if !ok {
		t.Fatalf("progress slider missing; texts=%q", h.tt.Texts())
	}
	if ps.Disabled {
		t.Errorf("progress slider disabled with known duration")
	}
	if ps.Min != 0 || ps.Max < 3.99 || ps.Max > 4.01 {
		t.Errorf("progress range [%v,%v], want [0,4]", ps.Min, ps.Max)
	}
	if ps.Now < 0 || ps.Now > 0.06 {
		t.Errorf("initial progress %v", ps.Now)
	}
	// Volume slider and time display.
	vs, ok := h.tt.AccessByRole(mgo.RoleSlider, "音量")
	if !ok {
		t.Fatalf("volume slider missing")
	}
	if vs.Disabled || vs.Min != 0 || vs.Max != 1 || vs.Now < 0.79 || vs.Now > 0.81 {
		t.Errorf("volume slider = %+v, want enabled 0..1 at 0.8", vs)
	}
	if !h.tt.HasExactText("00:00 / 00:04") {
		t.Errorf("initial time missing; texts=%q", h.tt.Texts())
	}
	if _, ok := h.tt.AccessByRole(mgo.RoleButton, "暂停"); !ok {
		t.Errorf("pause button missing while playing; texts=%q", h.tt.Texts())
	}
	if _, ok := h.tt.AccessByRole(mgo.RoleButton, "静音"); !ok {
		t.Errorf("mute button missing")
	}
	if _, ok := h.tt.AccessByRole(mgo.RoleButton, "全屏"); !ok {
		t.Errorf("fullscreen button missing")
	}
	// Controls fit in the 420 DIP wide pane.
	for _, name := range []string{"播放进度", "静音", "全屏", "暂停"} {
		r, ok := h.tt.Find(name)
		if !ok {
			t.Errorf("%s not found for layout", name)
			continue
		}
		if r.X < 0 || r.X+r.W > 421 {
			t.Errorf("%s at %+v exceeds pane width 420", name, r)
		}
		if r.Y+r.H > 461 {
			t.Errorf("%s at %+v below pane", name, r)
		}
	}
	if volumeInfo, ok := h.tt.AccessByRole(mgo.RoleSlider, "音量"); !ok || volumeInfo.Bounds.X < 0 || volumeInfo.Bounds.X+volumeInfo.Bounds.W > 421 || volumeInfo.Bounds.Y+volumeInfo.Bounds.H > 461 {
		t.Errorf("volume slider bounds %+v ok=%v outside pane", volumeInfo.Bounds, ok)
	}

	// Playback moves both the slider and the time text.
	advanceVideoFrames(t, h.tt, dec, 12)
	ps, _ = h.tt.AccessByRole(mgo.RoleSlider, "播放进度")
	pos := p.Position().Seconds()
	if pos < 0.6 || pos > 1.8 {
		t.Fatalf("player position after 1.2s = %v", pos)
	}
	// Position() updates bindings by quarter seconds, so the slider may trail
	// the player by up to one signal step (0.25 s); it must not run ahead.
	if ps.Now < pos-0.35 || ps.Now > pos+0.10 {
		t.Errorf("slider Now=%v does not follow position %.3f", ps.Now, pos)
	}
	if !h.tt.HasExactText("00:01 / 00:04") {
		t.Errorf("time text did not follow playback: pos=%.3f now=%.3f texts=%q", pos, ps.Now, h.tt.Texts())
	}
	if u := h.tt.Untracked(); len(u) > 0 {
		t.Errorf("untracked reads: %v", u)
	}
	if w := h.tt.OwnedWrites(); len(w) > 0 {
		t.Errorf("writes in owned scopes: %v", w)
	}

	// Pause: button label flips and position/slider hold still.
	if err := h.tt.Click("暂停"); err != nil {
		t.Fatalf("click 暂停: %v", err)
	}
	if p.Playing() {
		t.Fatalf("still playing after clicking 暂停")
	}
	if _, ok := h.tt.AccessByRole(mgo.RoleButton, "播放"); !ok {
		t.Errorf("button did not turn into 播放; texts=%q", h.tt.Texts())
	}
	pausedAt := p.Position()
	psPaused, _ := h.tt.AccessByRole(mgo.RoleSlider, "播放进度")
	h.tt.Advance(600 * time.Millisecond)
	if p.Playing() || p.Position() != pausedAt {
		t.Errorf("paused player moved from %v to %v (playing=%v)", pausedAt, p.Position(), p.Playing())
	}
	psAfter, _ := h.tt.AccessByRole(mgo.RoleSlider, "播放进度")
	if d := psAfter.Now - psPaused.Now; d < -0.001 || d > 0.001 {
		t.Errorf("slider moved while paused: %v -> %v", psPaused.Now, psAfter.Now)
	}

	// Resume plays on from where it was.
	if err := h.tt.Click("播放"); err != nil {
		t.Fatalf("click 播放: %v", err)
	}
	if !p.Playing() {
		t.Fatalf("not playing after clicking 播放")
	}
	if _, ok := h.tt.AccessByRole(mgo.RoleButton, "暂停"); !ok {
		t.Errorf("button did not turn into 暂停; texts=%q", h.tt.Texts())
	}
	advanceVideoFrames(t, h.tt, dec, 5)
	if after := p.Position(); after <= pausedAt+200*time.Millisecond {
		t.Errorf("resume did not advance: pausedAt=%v after=%v", pausedAt, after)
	}

	// Pause again for deterministic seeks.
	if err := h.tt.Click("暂停"); err != nil {
		t.Fatalf("click 暂停: %v", err)
	}
	basePos := p.Position().Seconds()
	baseNow, _ := h.tt.AccessByRole(mgo.RoleSlider, "播放进度")
	beforeSeeks := dec.seekCount()

	// Keyboard step: Right moves the slider by 1/20 of the range (0.2s) and
	// seeks the player.
	if err := h.tt.Focus("播放进度"); err != nil {
		t.Fatalf("focus progress slider: %v", err)
	}
	h.tt.Key(0, mgo.KeyRight)
	afterStep, _ := h.tt.AccessByRole(mgo.RoleSlider, "播放进度")
	if got := afterStep.Now - baseNow.Now; got < 0.15 || got > 0.25 {
		t.Errorf("Right step moved slider by %v, want about 0.2", got)
	}
	if dec.seekCount() <= beforeSeeks {
		t.Errorf("keyboard step did not call Seek")
	}
	stepTarget := afterStep.Now
	if pos := p.Position().Seconds(); pos < stepTarget-0.25 || pos > stepTarget+0.15 {
		t.Errorf("after Right: player position %.3f, slider %.3f", pos, stepTarget)
	}
	// Within the protection window the slider stays at the user's value even
	// though the player reports its (frame-aligned) position.
	h.tt.Advance(50 * time.Millisecond)
	if now, _ := h.tt.AccessByRole(mgo.RoleSlider, "播放进度"); now.Now < stepTarget-0.001 {
		t.Errorf("slider pulled back right after keyboard seek: %v -> %v", stepTarget, now.Now)
	}
	// Left steps back.
	h.tt.Key(0, mgo.KeyLeft)
	back, _ := h.tt.AccessByRole(mgo.RoleSlider, "播放进度")
	if got := stepTarget - back.Now; got < 0.15 || got > 0.25 {
		t.Errorf("Left step moved slider by %v, want about 0.2", got)
	}

	// Pointer drag to ~75% seeks there too, and the knob stays where dropped
	// at first.
	h.tt.Advance(400 * time.Millisecond) // let protection expire
	sr, ok := h.tt.Find("播放进度")
	if !ok || sr.W < 80 {
		t.Fatalf("progress slider bounds %+v", sr)
	}
	y := sr.Y + sr.H/2
	h.tt.Drag(mgo.Point{X: sr.X + sr.W*0.5, Y: y}, mgo.Point{X: sr.X + sr.W*0.75, Y: y})
	dragged, _ := h.tt.AccessByRole(mgo.RoleSlider, "播放进度")
	if dragged.Now < 2.2 || dragged.Now > 3.8 {
		t.Errorf("after dragging to 75%%: slider Now=%v, want near 3", dragged.Now)
	}
	if pos := p.Position().Seconds(); pos < dragged.Now-0.35 || pos > dragged.Now+0.25 {
		t.Errorf("after drag: player %.3f vs slider %.3f", pos, dragged.Now)
	}
	dropAt := dragged.Now
	h.tt.Advance(50 * time.Millisecond)
	if now, _ := h.tt.AccessByRole(mgo.RoleSlider, "播放进度"); now.Now < dropAt-0.09 {
		t.Errorf("slider pulled back right after drag: %v -> %v", dropAt, now.Now)
	}
	if dec.seekCount() < beforeSeeks+3 {
		t.Errorf("drag did not seek the player (seeks=%d)", dec.seekCount()-beforeSeeks)
	}
	// After the grace window the slider follows the player's real position.
	h.tt.Advance(600 * time.Millisecond)
	if now, _ := h.tt.AccessByRole(mgo.RoleSlider, "播放进度"); now.Now < dropAt-0.35 {
		t.Errorf("slider did not settle near player position: drop=%v now=%v pos=%v", dropAt, now.Now, p.Position().Seconds())
	}
	_ = basePos

	// Mute toggles the player and its label.
	if err := h.tt.Click("静音"); err != nil {
		t.Fatalf("click 静音: %v", err)
	}
	if !p.Muted() {
		t.Errorf("player not muted")
	}
	if _, ok := h.tt.AccessByRole(mgo.RoleButton, "取消静音"); !ok {
		t.Errorf("mute button label did not follow; texts=%q", h.tt.Texts())
	}
	if err := h.tt.Click("取消静音"); err != nil {
		t.Fatalf("click 取消静音: %v", err)
	}
	if p.Muted() {
		t.Errorf("player still muted")
	}
	if _, ok := h.tt.AccessByRole(mgo.RoleButton, "静音"); !ok {
		t.Errorf("mute button label did not return; texts=%q", h.tt.Texts())
	}

	// Volume slider drives the player's volume (keyboard Home/End are exact).
	// Clicking the track focuses the slider (and sets a value there); Home and
	// End then go to the ends of the range.
	vInfo, ok := h.tt.AccessByRole(mgo.RoleSlider, "音量")
	if !ok {
		t.Fatalf("volume slider missing before interaction")
	}
	h.tt.ClickAt(vInfo.Bounds.Center())
	if v := p.Volume(); v < 0.2 || v > 0.8 {
		t.Errorf("clicking the middle of the volume slider set volume %v", v)
	}
	h.tt.Key(0, mgo.KeyHome)
	if v := p.Volume(); v != 0 {
		t.Errorf("volume after Home = %v, want 0", v)
	}
	h.tt.Key(0, mgo.KeyEnd)
	if v := p.Volume(); v != 1 {
		t.Errorf("volume after End = %v, want 1", v)
	}
	// Dragging the volume slider to about 40% sets a value there.
	volInfo, _ := h.tt.AccessByRole(mgo.RoleSlider, "音量")
	volRect := volInfo.Bounds
	h.tt.Drag(mgo.Point{X: volRect.X + volRect.W*0.3, Y: volRect.Y + volRect.H/2}, mgo.Point{X: volRect.X + volRect.W*0.4, Y: volRect.Y + volRect.H/2})
	if v := p.Volume(); v < 0.25 || v > 0.55 {
		t.Errorf("volume after dragging to 40%% = %v", v)
	}
	if vsNow, _ := h.tt.AccessByRole(mgo.RoleSlider, "音量"); vsNow.Now != p.Volume() {
		t.Errorf("volume slider Now=%v, player volume=%v", vsNow.Now, p.Volume())
	}

	// The fullscreen button calls the controller's toggle and its label follows.
	if err := h.tt.Click("全屏"); err != nil {
		t.Fatalf("click 全屏: %v", err)
	}
	if !h.ctrl.Fullscreen.Peek() {
		t.Errorf("fullscreen signal not set by button")
	}
	if _, ok := h.tt.AccessByRole(mgo.RoleButton, "退出全屏"); !ok {
		t.Errorf("fullscreen button did not flip to 退出全屏; texts=%q", h.tt.Texts())
	}
	if err := h.tt.Click("退出全屏"); err != nil {
		t.Fatalf("click 退出全屏: %v", err)
	}
	if h.ctrl.Fullscreen.Peek() {
		t.Errorf("fullscreen signal still set after leaving")
	}
	if len(reports) != 0 {
		t.Errorf("unexpected failure reports: %+v", reports)
	}
	if u := h.tt.Untracked(); len(u) > 0 {
		t.Errorf("untracked reads: %v", u)
	}
	if w := h.tt.OwnedWrites(); len(w) > 0 {
		t.Errorf("writes in owned scopes: %v", w)
	}
}

func TestPreviewVideoUnknownDurationDisabled(t *testing.T) {
	inner := newPreviewTestDecoder(20, 100*time.Millisecond)
	dec := previewNoDurationDecoder{inner: inner}
	p := newPreviewTestPlayer(t, dec)
	h := newPreviewHarness(t, 420, 400, func(c *previewController) {
		c.openURL = func(string) (*mgo.VideoPlayer, error) { return p, nil }
	})
	h.v.Preview.Set(videoModel("tok-nodur", "live.mp4"))
	h.tt.Frame()
	if p.Duration() != 0 {
		t.Fatalf("test player reports duration %v", p.Duration())
	}
	ps, ok := h.tt.AccessByRole(mgo.RoleSlider, "播放进度")
	if !ok {
		t.Fatalf("progress slider missing")
	}
	if !ps.Disabled {
		t.Errorf("progress slider enabled with Duration()==0")
	}
	if ps.Max < 0.0009 || ps.Max > 0.0011 {
		t.Errorf("disabled progress max = %v, want 0.001", ps.Max)
	}
	if !h.tt.HasExactText("00:00 / --:--") {
		t.Errorf("unknown duration time text wrong; texts=%q", h.tt.Texts())
	}
	// A disabled slider takes no keyboard focus and never seeks.
	if err := h.tt.Focus("播放进度"); err == nil {
		if h.tt.Key(0, mgo.KeyRight); inner.seekCount() != 0 {
			t.Errorf("disabled slider seeked the player %d times", inner.seekCount())
		}
	}
	// Time current position follows playback while total stays --:--.
	advanceVideoFrames(t, h.tt, inner, 14)
	texts := strings.Join(h.tt.Texts(), "|")
	if !strings.Contains(texts, "/ --:--") {
		t.Errorf("unknown duration total missing; texts=%q", h.tt.Texts())
	}
	if p.Position() < time.Second || strings.Contains(texts, "00:00 / --:--") {
		t.Errorf("current time did not advance: pos=%v texts=%q", p.Position(), h.tt.Texts())
	}
}

func TestPreviewVideoPlayerErrorReported(t *testing.T) {
	dec := newPreviewTestDecoder(20, 100*time.Millisecond)
	dec.failAt = 1
	dec.failErr = errors.New("decoder exploded")
	p := newPreviewTestPlayer(t, dec)
	var reports []previewReport
	h := newPreviewHarness(t, 420, 420, func(c *previewController) {
		c.openURL = func(string) (*mgo.VideoPlayer, error) { return p, nil }
		c.reportFailure = func(token string, err error) {
			reports = append(reports, previewReport{token, err})
			if token != "tok-fail" {
				t.Errorf("reported token %q", token)
			}
			// Behave as Viewer.PlaybackFailed: publish the error model on
			// this viewer's own Preview signal.
			c.v.Preview.Set(&app.PreviewModel{
				Phase: app.PreviewError, Kind: app.PreviewVideo, HasEntry: true,
				Name: "fail.mp4", TypeLabel: "MP4", Size: 1234,
				Message: "无法播放此视频（可能缺少系统解码器）", CanRetry: false, CanDownload: true,
			})
		}
	})
	h.v.Preview.Set(videoModel("tok-fail", "fail.mp4"))
	h.tt.Frame()
	advanceUntil(t, h.tt, 3*time.Second, func() bool { return len(reports) > 0 })
	if !errors.Is(reports[0].err, dec.failErr) {
		t.Errorf("reported error = %v, want decoder error", reports[0].err)
	}
	if h.ctrl.Player.Peek() != nil {
		t.Errorf("Player signal not cleared after playback failure")
	}
	waitClosed(t, dec)
	h.tt.Frame()
	if !h.tt.HasExactText("无法播放此视频（可能缺少系统解码器）") {
		t.Errorf("video error message missing; texts=%q", h.tt.Texts())
	}
	if _, ok := h.tt.AccessByRole(mgo.RoleButton, "重试"); ok {
		t.Errorf("video error offered retry")
	}
	if _, ok := h.tt.AccessByRole(mgo.RoleButton, "下载到本地…"); !ok {
		t.Errorf("video error lacks download")
	}
	if _, ok := h.tt.Find("视频预览"); ok {
		t.Errorf("video element still shown after failure")
	}
	// Let more time pass: no automatic retry loop.
	h.tt.Advance(time.Second)
	if len(reports) != 1 {
		t.Errorf("reported %d times, want once", len(reports))
	}
	if u := h.tt.Untracked(); len(u) > 0 {
		t.Errorf("untracked reads: %v", u)
	}
	if w := h.tt.OwnedWrites(); len(w) > 0 {
		t.Errorf("writes in owned scopes: %v", w)
	}
	// Closing the tester closes the controller without extra window calls.
	h.tt.Close()
	if w := h.tt.OwnedWrites(); len(w) > 0 {
		t.Errorf("writes in owned scopes during close: %v", w)
	}
}

func TestPreviewNilModel(t *testing.T) {
	h := newPreviewHarness(t, 420, 360, nil)
	h.v.Preview.Set(previewTextModel("old.txt", "old content"))
	h.tt.Frame()
	if !h.tt.HasExactText("old.txt") {
		t.Fatalf("header did not show the file; texts=%q", h.tt.Texts())
	}
	h.v.Preview.Set(nil)
	h.tt.Frame()
	if !h.tt.HasExactText("预览") || !h.tt.HasExactText("选择一个文件以预览") {
		t.Errorf("nil model did not return to the neutral state; texts=%q", h.tt.Texts())
	}
	if h.tt.HasText("old.txt") || h.tt.HasText("old content") {
		t.Errorf("old content left after nil model; texts=%q", h.tt.Texts())
	}
	if u := h.tt.Untracked(); len(u) > 0 {
		t.Errorf("untracked reads: %v", u)
	}
}

// The controller's default seams (real OpenURL replaced, but the default
// full-screen hook) and its own root cleanup: closing the tester must stop the
// player and leave full screen even if the shell never calls Close itself.
func TestPreviewControllerDefaultsAndTesterCleanup(t *testing.T) {
	a := newPreviewTestApp(t)
	v := previewTestViewer(t, a)
	dec := newPreviewTestDecoder(4, 100*time.Millisecond)
	p := newPreviewTestPlayer(t, dec)
	var ctrl *previewController
	tt := mgo.NewTester(func() {
		ctx := mgo.Current()
		a.Attach(ctx.Post, ctx.After)
		ctrl = newPreviewController(v)
		if ctrl.openURL == nil || ctrl.reportFailure == nil || ctrl.setFullScreen == nil {
			t.Errorf("newPreviewController left a seam nil")
		}
		ctrl.openURL = func(string) (*mgo.VideoPlayer, error) { return p, nil }
	}, 200, 160)
	t.Cleanup(tt.Close)

	v.Preview.Set(videoModel("tok-default", "d.mp4"))
	if p.Volume() != previewDefaultVolume {
		t.Errorf("volume = %v, want %v", p.Volume(), previewDefaultVolume)
	}
	// The default hook asks CurrentWindow, which is nil under a Tester: it
	// must not panic and the signal must still follow.
	ctrl.ToggleFullscreen()
	if !ctrl.Fullscreen.Peek() {
		t.Fatalf("default full-screen hook did not set Fullscreen")
	}
	tt.Frame()
	tt.Close()
	waitClosed(t, dec)
	if ctrl.Fullscreen.Peek() {
		t.Errorf("cleanup left Fullscreen true")
	}
	if ctrl.Player.Peek() != nil || ctrl.player != nil || ctrl.token != "" {
		t.Errorf("cleanup left player state: player=%v signal=%v token=%q", ctrl.player, ctrl.Player.Peek(), ctrl.token)
	}
}

// Full screen used to swap previewPane between two branches, remaking the
// controls. The independent viewer keeps one pane: toggling full screen (by
// button or Esc) only asks the native window to switch. The same player and
// its state survive - paused, volume zero, muted and position on the slider -
// and the position is never re-seeked.
func TestPreviewVideoFullscreenKeepsControls(t *testing.T) {
	dec := newPreviewTestDecoder(60, 100*time.Millisecond) // 6 s
	p := newPreviewTestPlayer(t, dec)
	var fsCalls []bool
	h := newPreviewHarness(t, 420, 460, func(c *previewController) {
		c.openURL = func(string) (*mgo.VideoPlayer, error) { return p, nil }
		c.setFullScreen = func(on bool) { fsCalls = append(fsCalls, on) }
	})
	tt, ctrl := h.tt, h.ctrl
	h.v.Preview.Set(videoModel("tok-remake", "clip.mp4"))
	tt.Frame()
	if ctrl.Player.Peek() != p {
		t.Fatalf("player not published")
	}
	advanceVideoFrames(t, tt, dec, 8)
	if err := tt.Click("暂停"); err != nil {
		t.Fatalf("click 暂停: %v", err)
	}
	if p.Playing() {
		t.Fatalf("still playing after pause")
	}
	posBefore := p.Position()
	if posBefore < 500*time.Millisecond {
		t.Fatalf("player did not advance before pause: %v", posBefore)
	}

	// Volume to zero via the slider's keyboard end, then mute.
	vInfo, ok := tt.AccessByRole(mgo.RoleSlider, "音量")
	if !ok {
		t.Fatalf("volume slider missing")
	}
	tt.ClickAt(vInfo.Bounds.Center())
	tt.Key(0, mgo.KeyHome)
	if p.Volume() != 0 {
		t.Fatalf("volume after Home = %v, want 0", p.Volume())
	}
	if err := tt.Click("静音"); err != nil {
		t.Fatalf("click 静音: %v", err)
	}
	if !p.Muted() {
		t.Fatalf("not muted")
	}
	// Record the settled slider position before toggling full screen. The
	// player's position signal steps at quarter seconds, so the paused slider
	// may trail Position() by less than one step; what matters is that full
	// screen leaves this value untouched.
	psBefore, ok := tt.AccessByRole(mgo.RoleSlider, "播放进度")
	if !ok || psBefore.Disabled {
		t.Fatalf("progress slider missing or disabled before full screen: %+v ok=%v", psBefore, ok)
	}
	sliderBefore := psBefore.Now
	if math.Abs(sliderBefore-posBefore.Seconds()) > 0.35 {
		t.Errorf("paused slider %.3f trails player position %.3f by more than one position step", sliderBefore, posBefore.Seconds())
	}

	// Enter full screen from the button: the window is asked to switch, the
	// label flips, and the player and controls stay the same.
	if err := tt.Click("全屏"); err != nil {
		t.Fatalf("click 全屏: %v", err)
	}
	if !ctrl.Fullscreen.Peek() {
		t.Fatalf("fullscreen not set")
	}
	if len(fsCalls) != 1 || fsCalls[0] != true {
		t.Errorf("setFullScreen calls = %v, want [true]", fsCalls)
	}
	if ctrl.Player.Peek() != p {
		t.Fatalf("player replaced by the full screen toggle")
	}
	if p.Volume() != 0 {
		t.Errorf("volume reset across the full screen toggle: %v, want 0", p.Volume())
	}
	if !p.Muted() {
		t.Errorf("mute lost across the full screen toggle")
	}
	if p.Playing() {
		t.Errorf("paused player started playing across the full screen toggle")
	}
	if _, ok := tt.AccessByRole(mgo.RoleButton, "退出全屏"); !ok {
		t.Errorf("fullscreen button did not flip; texts=%q", tt.Texts())
	}
	if _, ok := tt.AccessByRole(mgo.RoleButton, "取消静音"); !ok {
		t.Errorf("mute label lost; texts=%q", tt.Texts())
	}
	if _, ok := tt.AccessByRole(mgo.RoleButton, "播放"); !ok {
		t.Errorf("paused label lost; texts=%q", tt.Texts())
	}
	if vs, ok := tt.AccessByRole(mgo.RoleSlider, "音量"); !ok || vs.Now != 0 {
		t.Errorf("remade volume slider = %+v ok=%v, want 0", vs, ok)
	}
	ps, ok := tt.AccessByRole(mgo.RoleSlider, "播放进度")
	if !ok || ps.Disabled {
		t.Fatalf("progress slider missing or disabled after remake: %+v ok=%v", ps, ok)
	}
	if math.Abs(ps.Now-sliderBefore) > 0.001 {
		t.Errorf("slider moved entering full screen: %.3f -> %.3f", sliderBefore, ps.Now)
	}
	if got := dec.seekCount(); got != 0 {
		t.Errorf("entering full screen seeked the player %d times", got)
	}
	if r, ok := tt.Find("视频预览"); !ok || r.W <= 100 || r.H <= 60 {
		t.Errorf("video area after entering full screen: %+v ok=%v", r, ok)
	}

	// Esc leaves full screen and keeps the same player state.
	tt.Key(0, mgo.KeyEscape)
	if ctrl.Fullscreen.Peek() {
		t.Errorf("Esc did not leave full screen")
	}
	if len(fsCalls) != 2 || fsCalls[1] != false {
		t.Errorf("setFullScreen calls after Esc = %v, want second call false", fsCalls)
	}
	if _, ok := tt.AccessByRole(mgo.RoleButton, "全屏"); !ok {
		t.Errorf("fullscreen button did not return to 全屏 after Esc; texts=%q", tt.Texts())
	}
	if ctrl.Player.Peek() != p {
		t.Errorf("player replaced by Esc")
	}
	if p.Volume() != 0 || !p.Muted() || p.Playing() {
		t.Errorf("state changed by Esc: volume=%v muted=%v playing=%v", p.Volume(), p.Muted(), p.Playing())
	}
	if psEsc, ok := tt.AccessByRole(mgo.RoleSlider, "播放进度"); !ok || math.Abs(psEsc.Now-sliderBefore) > 0.001 {
		t.Errorf("slider after Esc = %+v ok=%v, want %.3f", psEsc, ok, sliderBefore)
	}
	if got := dec.seekCount(); got != 0 {
		t.Errorf("Esc seeked the player %d times", got)
	}
	// Esc outside full screen is harmless.
	tt.Key(0, mgo.KeyEscape)
	if len(fsCalls) != 2 || ctrl.Player.Peek() != p || p.Volume() != 0 || !p.Muted() || p.Playing() {
		t.Errorf("Esc outside full screen changed state: calls=%v player=%v volume=%v muted=%v playing=%v",
			fsCalls, ctrl.Player.Peek(), p.Volume(), p.Muted(), p.Playing())
	}

	// Enter full screen again, then leave with the button: still the same
	// player, state and slider position.
	if err := tt.Click("全屏"); err != nil {
		t.Fatalf("click 全屏 again: %v", err)
	}
	if !ctrl.Fullscreen.Peek() || len(fsCalls) != 3 || fsCalls[2] != true {
		t.Fatalf("second enter full screen: state=%v calls=%v", ctrl.Fullscreen.Peek(), fsCalls)
	}
	if err := tt.Click("退出全屏"); err != nil {
		t.Fatalf("click 退出全屏: %v", err)
	}
	if ctrl.Fullscreen.Peek() {
		t.Errorf("fullscreen still set")
	}
	if len(fsCalls) != 4 || fsCalls[3] != false {
		t.Errorf("setFullScreen calls around leaving = %v, want fourth call false", fsCalls)
	}
	if ctrl.Player.Peek() != p {
		t.Errorf("player replaced when leaving full screen")
	}
	if p.Volume() != 0 || !p.Muted() || p.Playing() {
		t.Errorf("state changed leaving fullscreen: volume=%v muted=%v playing=%v", p.Volume(), p.Muted(), p.Playing())
	}
	if ps2, ok := tt.AccessByRole(mgo.RoleSlider, "播放进度"); !ok || math.Abs(ps2.Now-sliderBefore) > 0.001 {
		t.Errorf("slider after leaving fullscreen = %+v ok=%v, want %.3f", ps2, ok, sliderBefore)
	}
	if got := dec.seekCount(); got != 0 {
		t.Errorf("leaving full screen seeked the player %d times", got)
	}
	if u := tt.Untracked(); len(u) > 0 {
		t.Errorf("untracked reads: %v", u)
	}
	if w := tt.OwnedWrites(); len(w) > 0 {
		t.Errorf("writes in owned scopes: %v", w)
	}
}

// previewPump drives a mounted Tester until cond holds, pumping the app's
// posted background work through the Tester's frames.
func previewPump(t *testing.T, tt *mgo.Tester, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		tt.Frame()
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s; texts=%q", what, tt.Texts())
		}
		time.Sleep(time.Millisecond)
	}
}

// A viewer opened through app.OpenViewer on the fake SFTP filesystem shows
// the real failure state for a missing file, its retry action reloads through
// the app, and the loaded text is read-only and copyable. Closing the viewer
// root closes the viewer and runs the manager's onClosed hook.
func TestPreviewViewerLoadsTextFromFakeFSAndRetries(t *testing.T) {
	a, fs, drain := newPreviewTestAppWithFSDrain(t)
	var hookClosed []*app.Viewer
	a.SetViewerHooks(nil, func(v *app.Viewer) { hookClosed = append(hookClosed, v) })

	body := "first line\nsecond line"
	entry := remote.Entry{
		Path: "/home/u/missing.txt", Name: "missing.txt", Size: int64(len(body)),
		Mode: 0o644, Type: "file",
	}
	onClosedCalls := 0
	// The text candidate is sniffed before any viewer exists. Drain the manual
	// dispatcher until the accepted error-state viewer is materialized.
	a.OpenViewer(entry)
	deadline := time.Now().Add(5 * time.Second)
	var v *app.Viewer
	for {
		drain()
		v = a.ViewerForPath(entry.Path)
		if v != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("text preflight did not materialize a viewer")
		}
		time.Sleep(time.Millisecond)
	}
	tt := mgo.NewTester(func() {
		ctx := mgo.Current()
		a.Attach(ctx.Post, ctx.After)
		viewerRootFor(a, v, func() { onClosedCalls++ })()
	}, 420, 360)
	t.Cleanup(tt.Close)

	previewPump(t, tt, "missing file error", func() bool {
		p := v.Preview.Peek()
		return p != nil && p.Phase == app.PreviewError
	})
	if !tt.HasExactText("无法预览此文件") || !tt.HasExactText("文件不存在或已被移除。") {
		t.Errorf("missing-file error state not shown; texts=%q", tt.Texts())
	}
	if !tt.HasExactText("missing.txt") || !tt.HasExactText("只读") {
		t.Errorf("viewer header missing name/read-only badge; texts=%q", tt.Texts())
	}
	if _, ok := tt.Find("文本内容"); ok {
		t.Errorf("error state shows a text area")
	}
	retry, ok := tt.AccessByRole(mgo.RoleButton, "重试")
	if !ok {
		t.Fatalf("retry button missing for a retriable read error; texts=%q", tt.Texts())
	}
	if retry.Disabled {
		t.Errorf("重试 button should be enabled while connected")
	}

	// The file appears: 重试 reloads through the viewer and the app.
	// Retry refreshes the file's metadata with Stat before reading, so the
	// new file also has to appear in the directory listing.
	fs.addFile(entry.Path, []byte(body))
	if err := tt.Click("重试"); err != nil {
		t.Fatalf("click 重试: %v", err)
	}
	previewPump(t, tt, "text ready after retry", func() bool {
		p := v.Preview.Peek()
		return p != nil && p.Phase == app.PreviewReady && p.Kind == app.PreviewText && p.Text == body
	})
	field, ok := tt.AccessByRole(mgo.RoleTextField, "文本内容")
	if !ok || field.Value != body || !field.ReadOnly || !field.Multiline {
		t.Errorf("loaded text field = %+v ok=%v, want the file body as read-only text; texts=%q", field, ok, tt.Texts())
	}
	if _, ok := tt.Find("文本内容"); !ok {
		t.Errorf("text area not labelled 文本内容 after retry")
	}
	if _, ok := tt.AccessByRole(mgo.RoleButton, "重试"); ok {
		t.Errorf("retry button still shown for ready text")
	}
	if _, ok := tt.AccessByRole(mgo.RoleButton, "下载此文件"); !ok {
		t.Errorf("header download button missing for ready text")
	}
	// Selectable, read-only copy still works inside the independent viewer.
	area, ok := tt.Find("文本内容")
	if !ok || area.W <= 0 || area.H <= 0 {
		t.Fatalf("text area not found; texts=%q", tt.Texts())
	}
	tt.ClickAt(mgo.Point{X: area.X + area.W/2, Y: area.Y + area.H/2})
	tt.Frame()
	field, ok = tt.AccessByRole(mgo.RoleTextField, "文本内容")
	if !ok || !field.ReadOnly || !field.Multiline {
		t.Fatalf("text field = %+v ok=%v, want read-only multiline", field, ok)
	}
	tt.Key(mgo.Ctrl, mgo.KeyA)
	tt.Key(mgo.Ctrl, mgo.KeyC)
	if got := tt.Clipboard(); got != body {
		t.Errorf("clipboard after Ctrl+A/C = %q, want the previewed text", got)
	}
	tt.Type("MUST-NOT-EDIT")
	tt.Frame()
	if after, ok := tt.AccessByRole(mgo.RoleTextField, "文本内容"); !ok || after.Value != body {
		t.Errorf("read-only preview text changed after typing: %+v ok=%v", after, ok)
	}
	if u := tt.Untracked(); len(u) > 0 {
		t.Errorf("untracked reads: %v", u)
	}
	if s := tt.StaticEffects(); len(s) > 0 {
		t.Errorf("watches that read no signal: %v", s)
	}

	// Closing the viewer window root closes the viewer once and removes it
	// from the app; the manager's onClosed hook runs before that.
	tt.Close()
	if onClosedCalls != 1 {
		t.Errorf("onClosed calls = %d, want 1", onClosedCalls)
	}
	if len(hookClosed) != 1 || hookClosed[0] != v {
		t.Errorf("viewer-closed hook calls = %v, want [%v]", hookClosed, v)
	}
	if a.ViewerForPath(entry.Path) != nil || len(a.Viewers()) != 0 {
		t.Errorf("viewer still registered after its window closed: path=%v viewers=%v", a.ViewerForPath(entry.Path), a.Viewers())
	}
	v.Close()
	if onClosedCalls != 1 || len(hookClosed) != 1 {
		t.Errorf("repeated Close repeated hooks: onClosed=%d closed=%d", onClosedCalls, len(hookClosed))
	}
}

// viewerRootFor with a nil onClosed still closes its viewer cleanly.
func TestPreviewViewerRootWithoutOnClosed(t *testing.T) {
	a := newPreviewTestApp(t)
	v := previewTestViewer(t, a)
	path := v.Entry().Path
	root := viewerRootFor(a, v, nil)
	tt := mgo.NewTester(func() {
		ctx := mgo.Current()
		a.Attach(ctx.Post, ctx.After)
		root()
	}, 420, 360)
	t.Cleanup(tt.Close)
	tt.Frame()
	if !tt.HasExactText("预览") || !tt.HasExactText("选择一个文件以预览") {
		t.Errorf("neutral viewer content missing; texts=%q", tt.Texts())
	}
	tt.Close()
	if a.ViewerForPath(path) != nil || len(a.Viewers()) != 0 {
		t.Errorf("viewer still registered after close: %v", a.Viewers())
	}
}

// A real video viewer opened from the fake SFTP session publishes a ready
// model with its own stream token. When the player reports a failure for that
// token, Viewer.PlaybackFailed (the controller's default reporter) moves this
// viewer to the non-retriable video error view, and the controller stops the
// player. A late failure for the revoked token is ignored.
func TestPreviewViewerVideoPlaybackFailure(t *testing.T) {
	a := newPreviewTestApp(t)
	entry := remote.Entry{
		Path: "/home/u/clip.mp4", Name: "clip.mp4", Size: 1234, Mode: 0o644, Type: "file",
	}
	dec := newPreviewTestDecoder(10, 100*time.Millisecond)
	p := newPreviewTestPlayer(t, dec)
	// Open the video viewer while connected: the app activates a real stream
	// token for this viewer synchronously, so no background work is lost
	// before the Tester attaches. Its ready model is saved and the viewer is
	// put back to idle while the controller (and its seams) are made; the
	// ready model is published again below, as a real reload would.
	v := a.OpenViewer(entry)
	if v == nil {
		t.Fatalf("OpenViewer returned nil for a connected app")
	}
	ready := v.Preview.Peek()
	if ready == nil || ready.Phase != app.PreviewReady || ready.Kind != app.PreviewVideo || ready.Token == "" || ready.VideoURL == "" {
		t.Fatalf("video viewer not ready with a stream token: %+v", ready)
	}
	token := ready.Token
	v.Preview.Set(previewIdleModel("选择一个文件以预览"))
	h := newPreviewHarnessFor(t, a, v, 420, 420, func(c *previewController) {
		if c.reportFailure == nil {
			t.Errorf("default reportFailure seam is nil")
		}
		// Keep the view's own reporter (Viewer.PlaybackFailed); only the
		// native opener is replaced with an in-process player.
		c.openURL = func(url string) (*mgo.VideoPlayer, error) {
			if url != ready.VideoURL {
				return nil, errors.New("unexpected video url")
			}
			return p, nil
		}
	})
	tt, ctrl := h.tt, h.ctrl
	h.v.Preview.Set(ready)
	tt.Frame()
	if ctrl.Player.Peek() != p {
		t.Fatalf("player not opened for the viewer's ready video")
	}
	if !tt.HasExactText("clip.mp4") || !tt.HasExactText("MP4 · 1.21 KB") || !tt.HasExactText("只读") {
		t.Errorf("video header missing name/type/size/read-only; texts=%q", tt.Texts())
	}
	if _, ok := tt.Find("视频预览"); !ok {
		t.Errorf("video element missing while the player is ready")
	}
	if _, ok := tt.AccessByRole(mgo.RoleButton, "下载此文件"); !ok {
		t.Errorf("header download button missing for a ready video")
	}

	v.PlaybackFailed(token, errors.New("decoder missing"))
	tt.Frame()
	waitClosed(t, dec)
	errModel := v.Preview.Peek()
	if errModel == nil || errModel.Phase != app.PreviewError || errModel.Kind != app.PreviewVideo || errModel.CanRetry {
		t.Fatalf("video failure model = %+v, want non-retriable video error", errModel)
	}
	if ctrl.Player.Peek() != nil || ctrl.player != nil || ctrl.token != "" {
		t.Errorf("controller kept player state after failure: player=%v signal=%v token=%q", ctrl.player, ctrl.Player.Peek(), ctrl.token)
	}
	if !tt.HasExactText("无法预览此文件") || !tt.HasText("无法播放此视频（可能缺少系统解码器）") {
		t.Errorf("video error view missing; texts=%q", tt.Texts())
	}
	if _, ok := tt.AccessByRole(mgo.RoleButton, "重试"); ok {
		t.Errorf("video failure offered retry")
	}
	if btn, ok := tt.AccessByRole(mgo.RoleButton, "下载到本地…"); !ok || btn.Disabled {
		t.Errorf("video failure download action = %+v ok=%v, want enabled", btn, ok)
	}
	if _, ok := tt.Find("视频预览"); ok {
		t.Errorf("video element still shown after failure")
	}
	// The revoked token: a late duplicate failure changes nothing.
	v.PlaybackFailed(token, errors.New("duplicate late failure"))
	tt.Frame()
	if got := v.Preview.Peek(); got != errModel {
		t.Errorf("late failure for revoked token changed the model: %+v -> %+v", errModel, got)
	}
	shellTestCheckDiagnostics(t, tt)
}

func TestPreviewHeaderPathCopyAndImageZoomControls(t *testing.T) {
	origWrite := writeClipboardText
	defer func() { writeClipboardText = origWrite }()
	var copied string
	writeClipboardText = func(text string) { copied = text }

	h := newPreviewHarness(t, 760, 560, nil)
	tt := h.tt
	img := image.NewRGBA(image.Rect(0, 0, 100, 50))
	bmp := mgo.NewBitmap(img)
	h.v.ImageNav.Set(app.ViewerImageNav{Index: 0, Total: 3, HasPrev: false, HasNext: true})
	h.v.Preview.Set(&app.PreviewModel{
		Phase: app.PreviewReady, Kind: app.PreviewImage, HasEntry: true,
		Path: "/var/images/pic.png", Name: "pic.png", TypeLabel: "PNG", Size: 1024,
		Image: bmp, ImageWidth: 100, ImageHeight: 50, CanDownload: true,
	})
	tt.Frame()

	if err := tt.Click("复制远程路径"); err != nil {
		t.Fatalf("click copy path: %v", err)
	}
	if copied != "/var/images/pic.png" {
		t.Fatalf("copied path = %q, want /var/images/pic.png", copied)
	}
	if !tt.HasExactText("1 / 3") || !tt.HasExactText("100%") {
		t.Fatalf("image nav/zoom readout missing; texts=%q", tt.Texts())
	}
	if err := tt.Click("放大"); err != nil {
		t.Fatalf("click zoom in: %v", err)
	}
	tt.Frame()
	if !tt.HasExactText("125%") {
		t.Fatalf("expected 125%% after zoom in; texts=%q", tt.Texts())
	}
	if err := tt.Click("适应"); err != nil {
		t.Fatalf("click fit: %v", err)
	}
	tt.Frame()
	if !tt.HasExactText("100%") {
		t.Fatalf("expected 100%% after fit; texts=%q", tt.Texts())
	}
	shellTestCheckDiagnostics(t, tt)
}

func TestPreviewTextToolbarAndTruncatedTailBanner(t *testing.T) {
	origWrite := writeClipboardText
	defer func() { writeClipboardText = origWrite }()
	var copied string
	writeClipboardText = func(text string) { copied = text }

	h := newPreviewHarness(t, 760, 560, nil)
	tt := h.tt
	h.v.Preview.Set(&app.PreviewModel{
		Phase: app.PreviewReady, Kind: app.PreviewText, HasEntry: true,
		Path: "/var/log/app.log", Name: "app.log", TypeLabel: "LOG", Size: 512000,
		Text: "line1\nline2\n", Truncated: true, TextTail: false, CanDownload: true,
	})
	tt.Frame()
	if !tt.HasExactText("查找") || !tt.HasExactText("自动换行") || !tt.HasExactText("复制全文") || !tt.HasExactText("查看末尾 256 KiB") {
		t.Fatalf("text toolbar or tail switch missing; texts=%q", tt.Texts())
	}
	if err := tt.Click("复制全文"); err != nil {
		t.Fatalf("click copy all: %v", err)
	}
	if copied != "line1\nline2\n" {
		t.Fatalf("copied text = %q", copied)
	}
	shellTestCheckDiagnostics(t, tt)
}

func TestPreviewImageNavAcrossLoadingAndError(t *testing.T) {
	a, fs, drain := newPreviewTestAppWithFSDrain(t)
	e1 := remote.Entry{Path: "/home/u/a.png", Name: "a.png", Size: 16, Mode: 0o644, Type: "file"}
	e2 := remote.Entry{Path: "/home/u/b.png", Name: "b.png", Size: 16, Mode: 0o644, Type: "file"}
	e3 := remote.Entry{Path: "/home/u/c.png", Name: "c.png", Size: 16, Mode: 0o644, Type: "file"}
	fs.addFile(e1.Path, []byte("not-a-valid-png"))
	fs.addFile(e2.Path, []byte("not-a-valid-png"))
	fs.addFile(e3.Path, []byte("not-a-valid-png"))

	v := a.OpenViewer(e1)
	if v == nil {
		t.Fatalf("OpenViewer returned nil")
	}
	v.SetImageSiblings([]remote.Entry{e1, e2, e3})
	tt := mgo.NewTester(func() {
		ctx := mgo.Current()
		a.Attach(ctx.Post, ctx.After)
		viewerRootFor(a, v, nil)()
	}, 520, 400)
	t.Cleanup(tt.Close)

	// Force a loading state and verify nav bar + arrow keys work.
	v.Preview.Set(&app.PreviewModel{
		Phase: app.PreviewLoading, Kind: app.PreviewImage, HasEntry: true,
		Path: e1.Path, Name: e1.Name, TypeLabel: "PNG", Size: e1.Size, Message: "正在加载…",
	})
	tt.Frame()
	if !tt.HasExactText("1 / 3") {
		t.Fatalf("loading image view missing nav counter; texts=%q", tt.Texts())
	}
	if err := tt.Click("下一张"); err != nil {
		t.Fatalf("click 下一张 on loading image: %v", err)
	}
	drain()
	tt.Frame()
	if v.Entry().Path != e2.Path || !tt.HasExactText("2 / 3") {
		t.Fatalf("after clicking next on loading: entry=%q texts=%q", v.Entry().Path, tt.Texts())
	}

	// Error state also shows nav bar and responds to arrow keys.
	v.Preview.Set(&app.PreviewModel{
		Phase: app.PreviewError, Kind: app.PreviewImage, HasEntry: true,
		Path: e2.Path, Name: e2.Name, TypeLabel: "PNG", Size: e2.Size, Message: "图片已损坏", CanRetry: false,
	})
	tt.Frame()
	if !tt.HasExactText("2 / 3") {
		t.Fatalf("error image view missing nav counter; texts=%q", tt.Texts())
	}
	tt.Key(0, mgo.KeyRight)
	drain()
	tt.Frame()
	if v.Entry().Path != e3.Path {
		t.Fatalf("KeyRight on error image did not advance to e3, got %q", v.Entry().Path)
	}
	tt.Key(0, mgo.KeyLeft)
	drain()
	tt.Frame()
	if v.Entry().Path != e2.Path {
		t.Fatalf("KeyLeft on error image did not step back to e2, got %q", v.Entry().Path)
	}
	// Wait for e2's background load to settle before forcing PreviewText so the
	// late error result does not overwrite the text model.
	previewPump(t, tt, "e2 settled error", func() bool {
		p := v.Preview.Peek()
		return p != nil && p.Phase == app.PreviewError && p.Path == e2.Path
	})
	// Non-image preview kind must not trigger StepImage on ←/→.
	v.Preview.Set(previewTextModel("note.txt", "hello"))
	tt.Frame()
	tt.Key(0, mgo.KeyRight)
	drain()
	if v.Entry().Path != e2.Path {
		t.Fatalf("KeyRight on text preview stole image navigation: %q", v.Entry().Path)
	}
	shellTestCheckDiagnostics(t, tt)
}

func previewTestPNG(t *testing.T, r, g, b uint8) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 12, 12))
	c := color.RGBA{R: r, G: g, B: b, A: 255}
	for y := 0; y < 12; y++ {
		for x := 0; x < 12; x++ {
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("png.Encode: %v", err)
	}
	return buf.Bytes()
}

func TestPreviewImageFloatingNavButtonsAndPageKeys(t *testing.T) {
	a, fs, drain := newPreviewTestAppWithFSDrain(t)
	dataA := previewTestPNG(t, 200, 60, 60)
	dataB := previewTestPNG(t, 60, 200, 60)
	dataC := previewTestPNG(t, 60, 60, 200)
	e1 := remote.Entry{Path: "/home/u/a.png", Name: "a.png", Size: int64(len(dataA)), Mode: 0o644, Type: "file"}
	e2 := remote.Entry{Path: "/home/u/b.png", Name: "b.png", Size: int64(len(dataB)), Mode: 0o644, Type: "file"}
	e3 := remote.Entry{Path: "/home/u/c.png", Name: "c.png", Size: int64(len(dataC)), Mode: 0o644, Type: "file"}
	fs.addFile(e1.Path, dataA)
	fs.addFile(e2.Path, dataB)
	fs.addFile(e3.Path, dataC)

	v := a.OpenViewer(e1)
	if v == nil {
		t.Fatalf("OpenViewer returned nil")
	}
	tt := mgo.NewTester(func() {
		ctx := mgo.Current()
		a.Attach(ctx.Post, ctx.After)
		viewerRootFor(a, v, nil)()
	}, 640, 440)
	t.Cleanup(tt.Close)

	waitReady := func(wantPath string) {
		t.Helper()
		previewPump(t, tt, wantPath+" ready", func() bool {
			drain()
			p := v.Preview.Peek()
			return p != nil && p.Phase == app.PreviewReady && p.Kind == app.PreviewImage && p.Path == wantPath
		})
		tt.Frame()
	}

	// Single image: both floating nav buttons are hidden.
	waitReady(e1.Path)
	if _, ok := tt.AccessByRole(mgo.RoleButton, "切换上一张"); ok {
		t.Fatalf("floating prev button should be hidden with a single image")
	}
	if _, ok := tt.AccessByRole(mgo.RoleButton, "切换下一张"); ok {
		t.Fatalf("floating next button should be hidden with a single image")
	}

	// Attach three siblings: at index 0 only next is visible.
	v.SetImageSiblings([]remote.Entry{e1, e2, e3})
	tt.Frame()
	if !tt.HasExactText("1 / 3") {
		t.Fatalf("toolbar counter missing; texts=%q", tt.Texts())
	}
	if _, ok := tt.AccessByRole(mgo.RoleButton, "切换上一张"); ok {
		t.Fatalf("floating prev button should be hidden on first image")
	}
	if _, ok := tt.AccessByRole(mgo.RoleButton, "切换下一张"); !ok {
		t.Fatalf("floating next button should be visible on first image")
	}

	// Click floating next -> middle image shows both buttons.
	if err := tt.Click("切换下一张"); err != nil {
		t.Fatalf("click floating next to b.png: %v", err)
	}
	drain()
	waitReady(e2.Path)
	if !tt.HasExactText("2 / 3") {
		t.Fatalf("expected counter 2 / 3; texts=%q", tt.Texts())
	}
	if _, ok := tt.AccessByRole(mgo.RoleButton, "切换上一张"); !ok {
		t.Fatalf("floating prev button should be visible on middle image")
	}
	if _, ok := tt.AccessByRole(mgo.RoleButton, "切换下一张"); !ok {
		t.Fatalf("floating next button should be visible on middle image")
	}

	// Click floating next -> last image hides next and keeps prev.
	if err := tt.Click("切换下一张"); err != nil {
		t.Fatalf("click floating next to c.png: %v", err)
	}
	drain()
	waitReady(e3.Path)
	if !tt.HasExactText("3 / 3") {
		t.Fatalf("expected counter 3 / 3; texts=%q", tt.Texts())
	}
	if _, ok := tt.AccessByRole(mgo.RoleButton, "切换上一张"); !ok {
		t.Fatalf("floating prev button should be visible on last image")
	}
	if _, ok := tt.AccessByRole(mgo.RoleButton, "切换下一张"); ok {
		t.Fatalf("floating next button should be hidden on last image")
	}

	// Click floating prev -> middle image.
	if err := tt.Click("切换上一张"); err != nil {
		t.Fatalf("click floating prev to b.png: %v", err)
	}
	drain()
	waitReady(e2.Path)

	// PageDown advances to c.png, PageUp rewinds to b.png.
	tt.Key(0, mgo.KeyPageDown)
	drain()
	waitReady(e3.Path)
	if v.Entry().Path != e3.Path || !tt.HasExactText("3 / 3") {
		t.Fatalf("KeyPageDown did not advance to c.png: path=%q texts=%q", v.Entry().Path, tt.Texts())
	}
	tt.Key(0, mgo.KeyPageUp)
	drain()
	waitReady(e2.Path)
	if v.Entry().Path != e2.Path || !tt.HasExactText("2 / 3") {
		t.Fatalf("KeyPageUp did not rewind to b.png: path=%q texts=%q", v.Entry().Path, tt.Texts())
	}

	// Non-image preview ignores PageUp/PageDown.
	v.Preview.Set(previewTextModel("note.txt", "hello"))
	tt.Frame()
	tt.Key(0, mgo.KeyPageDown)
	drain()
	if v.Entry().Path != e2.Path {
		t.Fatalf("KeyPageDown on text preview stole image navigation: %q", v.Entry().Path)
	}
	tt.Key(0, mgo.KeyPageUp)
	drain()
	if v.Entry().Path != e2.Path {
		t.Fatalf("KeyPageUp on text preview stole image navigation: %q", v.Entry().Path)
	}
	shellTestCheckDiagnostics(t, tt)
}

func TestPreviewVideoDoubleClickPreservesPlayState(t *testing.T) {
	dec := newPreviewTestDecoder(40, 100*time.Millisecond)
	p := newPreviewTestPlayer(t, dec)
	var fsCalls []bool
	h := newPreviewHarness(t, 420, 420, func(c *previewController) {
		c.openURL = func(string) (*mgo.VideoPlayer, error) { return p, nil }
		c.setFullScreen = func(on bool) { fsCalls = append(fsCalls, on) }
	})
	h.v.Preview.Set(videoModel("tok-dbl", "clip.mp4"))
	h.tt.Frame()
	vr, ok := h.tt.Find("视频预览")
	if !ok {
		t.Fatalf("video stage missing")
	}
	center := mgo.Point{X: vr.X + vr.W/2, Y: vr.Y + vr.H/2}

	// Initially playing: double-click toggles fullscreen and stays playing.
	if !p.Playing() {
		t.Fatalf("expected player playing initially")
	}
	h.tt.ClickCount(center, 1)
	h.tt.ClickCount(center, 2)
	h.tt.Frame()
	if !h.ctrl.Fullscreen.Peek() || len(fsCalls) != 1 || !fsCalls[0] {
		t.Fatalf("double-click did not enter fullscreen: fs=%v calls=%v", h.ctrl.Fullscreen.Peek(), fsCalls)
	}
	if !p.Playing() {
		t.Fatalf("double-click while playing paused the video")
	}

	// Pause, then double-click again: exits fullscreen and stays paused.
	p.Pause()
	h.tt.Frame()
	h.tt.ClickCount(center, 1)
	h.tt.ClickCount(center, 2)
	h.tt.Frame()
	if h.ctrl.Fullscreen.Peek() || len(fsCalls) != 2 || fsCalls[1] {
		t.Fatalf("second double-click did not exit fullscreen: fs=%v calls=%v", h.ctrl.Fullscreen.Peek(), fsCalls)
	}
	if p.Playing() {
		t.Fatalf("double-click while paused started playing the video")
	}
	// Triple-click must be ignored and leave fullscreen/play state alone.
	h.tt.ClickCount(center, 3)
	h.tt.Frame()
	if h.ctrl.Fullscreen.Peek() || len(fsCalls) != 2 || p.Playing() {
		t.Fatalf("triple-click changed state: fs=%v calls=%v playing=%v", h.ctrl.Fullscreen.Peek(), fsCalls, p.Playing())
	}
}

func TestPreviewVideoArrowRapidSteppingSingleSeek(t *testing.T) {
	dec := newPreviewTestDecoder(300, 100*time.Millisecond) // 30 s
	p := newPreviewTestPlayer(t, dec)
	h := newPreviewHarness(t, 420, 420, func(c *previewController) {
		c.openURL = func(string) (*mgo.VideoPlayer, error) { return p, nil }
	})
	h.v.Preview.Set(videoModel("tok-step", "long.mp4"))
	h.tt.Frame()
	p.Pause()
	h.tt.Frame()

	before := dec.seekCount()
	// Two rapid Right presses within previewSeekProtect should issue exactly
	// one Seek per press and accumulate to ~10 s instead of overwriting at 5 s.
	h.tt.Key(0, mgo.KeyRight)
	h.tt.Key(0, mgo.KeyRight)
	h.tt.Frame()
	dec.mu.Lock()
	seeks := append([]time.Duration(nil), dec.seeks...)
	dec.mu.Unlock()
	if len(seeks)-before != 2 {
		t.Fatalf("rapid Right presses triggered %d seeks (%v), want 2 (1 per press)", len(seeks)-before, seeks)
	}
	if first := seeks[before]; first < 4*time.Second || first > 6*time.Second {
		t.Fatalf("first seek = %v, want ~5s", first)
	}
	if second := seeks[before+1]; second < 9*time.Second || second > 11*time.Second {
		t.Fatalf("second rapid seek = %v, want ~10s (cumulative)", second)
	}
	shellTestCheckDiagnostics(t, h.tt)
}

func TestPreviewVideoMountNoSaveAndDebouncedVolume(t *testing.T) {
	fs := shellTestNewFS()
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	a, err := app.New(app.Options{
		ConfigPath:     cfgPath,
		KnownHostsPath: filepath.Join(dir, "known_hosts"),
		Secrets:        newShellTestSecrets(),
		Connector:      &shellTestConnector{fs: fs},
	})
	if err != nil {
		t.Fatalf("app.New: %v", err)
	}
	t.Cleanup(a.Shutdown)
	var mu sync.Mutex
	var queued []func()
	a.Attach(func(fn func()) {
		mu.Lock()
		queued = append(queued, fn)
		mu.Unlock()
	}, func(d time.Duration, fn func()) func() {
		timer := time.AfterFunc(d, fn)
		return func() { timer.Stop() }
	})
	if _, err := a.SubmitConnection(app.ConnectionInput{
		Host: "h.example", Port: 22, Username: "u",
		AuthMethod: config.AuthPassword, Password: "pw",
	}); err != nil {
		t.Fatalf("SubmitConnection: %v", err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for a.Phase.Peek() != app.PhaseConnected || a.NavPhase.Peek() != app.NavReady {
		mu.Lock()
		fns := queued
		queued = nil
		mu.Unlock()
		for _, fn := range fns {
			fn()
		}
		if time.Now().After(deadline) {
			t.Fatalf("app did not connect")
		}
		time.Sleep(time.Millisecond)
	}

	// Record config mtime after connecting (SubmitConnection saves profiles).
	infoBefore, err := os.Stat(cfgPath)
	if err != nil {
		t.Fatalf("stat config before mount: %v", err)
	}
	dataBefore, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("read config before mount: %v", err)
	}

	v := previewTestViewer(t, a)
	dec := newPreviewTestDecoder(40, 100*time.Millisecond)
	p := newPreviewTestPlayer(t, dec)
	h := newPreviewHarnessFor(t, a, v, 420, 420, func(c *previewController) {
		c.openURL = func(string) (*mgo.VideoPlayer, error) { return p, nil }
	})
	h.v.Preview.Set(videoModel("tok-vol", "vol.mp4"))
	h.tt.Frame()

	// Mounting must NOT persist video volume/mute to config.json.
	dataAfterMount, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("read config after mount: %v", err)
	}
	if string(dataAfterMount) != string(dataBefore) || strings.Contains(string(dataAfterMount), "video_volume") {
		t.Fatalf("mounting video wrote video_volume to config.json: %s", string(dataAfterMount))
	}
	_ = infoBefore

	// Adjusting volume applies immediately to player, but persists only after 300ms.
	vInfo, ok := h.tt.AccessByRole(mgo.RoleSlider, "音量")
	if !ok {
		t.Fatalf("volume slider missing")
	}
	h.tt.ClickAt(vInfo.Bounds.Center())
	h.tt.Key(0, mgo.KeyHome) // 0.0
	if p.Volume() != 0 {
		t.Fatalf("player volume not updated immediately: %v", p.Volume())
	}
	if vol, _ := a.VideoAudioPref(); vol != 0.8 {
		t.Fatalf("volume persisted before 300ms debounce: %v", vol)
	}
	h.tt.Advance(200 * time.Millisecond)
	if vol, _ := a.VideoAudioPref(); vol != 0.8 {
		t.Fatalf("volume persisted too early at 200ms: %v", vol)
	}
	h.tt.Advance(150 * time.Millisecond)
	if vol, _ := a.VideoAudioPref(); vol != 0 {
		t.Fatalf("volume did not persist after 350ms debounce: %v", vol)
	}
}

type fakeAudioPlayer struct {
	mu      sync.Mutex
	ready   *mgo.Signal[bool]
	playing *mgo.Signal[bool]
	buffer  *mgo.Signal[bool]
	ended   *mgo.Signal[bool]
	dur     *mgo.Signal[time.Duration]
	pos     *mgo.Signal[time.Duration]
	vol     *mgo.Signal[float64]
	muted   *mgo.Signal[bool]
	errSig  *mgo.Signal[error]

	calls  []string
	seeks  []time.Duration
	closed bool
}

func newFakeAudioPlayer(dur time.Duration) *fakeAudioPlayer {
	return &fakeAudioPlayer{
		ready:   mgo.NewSignal(false).OwnedWrite(),
		playing: mgo.NewSignal(true).OwnedWrite(),
		buffer:  mgo.NewSignal(false).OwnedWrite(),
		ended:   mgo.NewSignal(false).OwnedWrite(),
		dur:     mgo.NewSignal(dur).OwnedWrite(),
		pos:     mgo.NewSignal(time.Duration(0)).OwnedWrite(),
		vol:     mgo.NewSignal(0.8).OwnedWrite(),
		muted:   mgo.NewSignal(false).OwnedWrite(),
		errSig:  mgo.NewSignalFunc(error(nil), func(a, b error) bool { return a == b }).OwnedWrite(),
	}
}

func (f *fakeAudioPlayer) Ready() bool             { return f.ready.Get() }
func (f *fakeAudioPlayer) Playing() bool           { return f.playing.Get() }
func (f *fakeAudioPlayer) Buffering() bool         { return f.buffer.Get() }
func (f *fakeAudioPlayer) Ended() bool             { return f.ended.Get() }
func (f *fakeAudioPlayer) Duration() time.Duration { return f.dur.Get() }
func (f *fakeAudioPlayer) Position() time.Duration { return f.pos.Get() }
func (f *fakeAudioPlayer) Volume() float64         { return f.vol.Get() }
func (f *fakeAudioPlayer) Muted() bool             { return f.muted.Get() }
func (f *fakeAudioPlayer) Err() error              { return f.errSig.Get() }

func (f *fakeAudioPlayer) Play() {
	f.mu.Lock()
	f.calls = append(f.calls, "play")
	f.mu.Unlock()
	if f.ended.Peek() {
		f.ended.Set(false)
		f.pos.Set(0)
	}
	f.playing.Set(true)
}

func (f *fakeAudioPlayer) Pause() {
	f.mu.Lock()
	f.calls = append(f.calls, "pause")
	f.mu.Unlock()
	f.playing.Set(false)
}

func (f *fakeAudioPlayer) Seek(d time.Duration) {
	f.mu.Lock()
	f.seeks = append(f.seeks, d)
	f.mu.Unlock()
	f.pos.Set(d)
}

func (f *fakeAudioPlayer) SetVolume(v float64) {
	f.vol.Set(v)
}

func (f *fakeAudioPlayer) SetMuted(m bool) {
	f.muted.Set(m)
}

func (f *fakeAudioPlayer) Close() {
	f.mu.Lock()
	f.closed = true
	f.calls = append(f.calls, "close")
	f.mu.Unlock()
}

func audioModel(token, name string) *app.PreviewModel {
	return &app.PreviewModel{
		Phase: app.PreviewReady, Kind: app.PreviewAudio, HasEntry: true,
		Path: "/home/u/" + name, Name: name, TypeLabel: "MP3", Size: 4096,
		AudioURL: "http://127.0.0.1:1/v/" + token, Token: token, CanDownload: true,
	}
}

func TestPreviewAudioPreparingAndStatuses(t *testing.T) {
	fp := newFakeAudioPlayer(125 * time.Second)
	h := newPreviewHarness(t, 560, 360, func(c *previewController) {
		c.openAudioURL = func(string) (audioPlayer, error) { return fp, nil }
	})

	// When AudioPlayer signal does not match token, show preparing placeholder.
	h.ctrl.audioToken = "other"
	previewAudioModel := audioModel("tok-prep", "song.mp3")
	h.ctrl.AudioPlayer.Set(nil)
	tt := mgo.NewTester(func() {
		previewAudioView(h.ctrl, previewAudioModel)
	}, 560, 360)
	if !tt.HasText("正在准备音频…") {
		t.Fatalf("expected preparing audio placeholder")
	}
	shellTestCheckDiagnostics(t, tt)

	// Full harness opens fake player and tracks status transitions.
	h.v.Preview.Set(audioModel("tok-audio-1", "song.mp3"))
	h.tt.Frame()
	if !h.tt.HasText("song.mp3") || !h.tt.HasText("MP3 · "+app.FormatSize(4096, false)) {
		t.Fatalf("audio card missing name/meta")
	}
	if !h.tt.HasText("正在加载音频…") {
		t.Fatalf("expected loading status before ready")
	}

	fp.ready.Set(true)
	fp.buffer.Set(true)
	h.tt.Frame()
	if !h.tt.HasText("缓冲中…") {
		t.Fatalf("expected buffering status")
	}

	fp.buffer.Set(false)
	h.tt.Frame()
	if !h.tt.HasText("播放中") {
		t.Fatalf("expected playing status")
	}

	fp.Pause()
	h.tt.Frame()
	if !h.tt.HasText("已暂停") {
		t.Fatalf("expected paused status")
	}

	fp.ended.Set(true)
	h.tt.Frame()
	if !h.tt.HasText("播放完毕") {
		t.Fatalf("expected ended status")
	}

	shellTestCheckDiagnostics(t, h.tt)
	if w := h.tt.OwnedWrites(); len(w) > 0 {
		t.Fatalf("unexpected owned writes: %v", w)
	}
}

func TestPreviewAudioControlsShortcutsAndPrefPersistence(t *testing.T) {
	fp := newFakeAudioPlayer(60 * time.Second)
	fp.ready.Set(true)
	h := newPreviewHarness(t, 560, 360, func(c *previewController) {
		c.openAudioURL = func(string) (audioPlayer, error) { return fp, nil }
	})
	h.v.Preview.Set(audioModel("tok-audio-ctrl", "track.mp3"))
	h.tt.Frame()

	// Pause via button, play via Space shortcut.
	btn, ok := h.tt.AccessByRole(mgo.RoleButton, "暂停")
	if !ok {
		t.Fatalf("pause button missing")
	}
	h.tt.ClickAt(btn.Bounds.Center())
	h.tt.Frame()
	if fp.playing.Peek() {
		t.Fatalf("expected paused after clicking pause button")
	}
	h.tt.Key(0, mgo.KeySpace)
	h.tt.Frame()
	if !fp.playing.Peek() {
		t.Fatalf("expected playing after pressing Space")
	}

	// Arrow Right/Left seek +/-5s, rapid Right accumulates.
	h.tt.Key(0, mgo.KeyRight)
	h.tt.Key(0, mgo.KeyRight)
	h.tt.Frame()
	fp.mu.Lock()
	seeks := append([]time.Duration(nil), fp.seeks...)
	fp.mu.Unlock()
	if len(seeks) != 2 || seeks[0] != 5*time.Second || seeks[1] != 10*time.Second {
		t.Fatalf("rapid Right seeks = %v, want [5s 10s]", seeks)
	}
	h.tt.Key(0, mgo.KeyLeft)
	h.tt.Frame()
	fp.mu.Lock()
	lastSeek := fp.seeks[len(fp.seeks)-1]
	fp.mu.Unlock()
	if lastSeek != 5*time.Second {
		t.Fatalf("Left seek = %v, want 5s", lastSeek)
	}

	// Mute via M shortcut persists immediately.
	h.tt.Key(0, mgo.KeyM)
	h.tt.Frame()
	if !fp.muted.Peek() {
		t.Fatalf("expected muted after pressing M")
	}
	if _, muted := h.a.VideoAudioPref(); !muted {
		t.Fatalf("expected muted preference persisted immediately")
	}

	// Volume slider applies immediately and persists after 300ms debounce.
	vInfo, ok := h.tt.AccessByRole(mgo.RoleSlider, "音量")
	if !ok {
		t.Fatalf("volume slider missing")
	}
	h.tt.ClickAt(vInfo.Bounds.Center())
	h.tt.Key(0, mgo.KeyHome)
	if fp.vol.Peek() != 0 {
		t.Fatalf("audio volume not updated immediately: %v", fp.vol.Peek())
	}
	if vol, _ := h.a.VideoAudioPref(); vol != 0.8 {
		t.Fatalf("volume persisted before debounce: %v", vol)
	}
	h.tt.Advance(350 * time.Millisecond)
	if vol, muted := h.a.VideoAudioPref(); vol != 0 || !muted {
		t.Fatalf("volume/mute not persisted after debounce: (%v, %v)", vol, muted)
	}

	// Switching away pauses then closes the audio player.
	h.v.Preview.Set(previewIdleModel("选择一个文件以预览"))
	h.tt.Frame()
	fp.mu.Lock()
	closed := fp.closed
	calls := append([]string(nil), fp.calls...)
	fp.mu.Unlock()
	if !closed || len(calls) < 2 || calls[len(calls)-2] != "pause" || calls[len(calls)-1] != "close" {
		t.Fatalf("expected pause then close on switch, got closed=%v calls=%v", closed, calls)
	}
	if !h.tt.HasText("支持文本、图片、视频和音频预览。预览全程只读，不会修改远程文件。") {
		t.Fatalf("idle message should mention audio preview")
	}
	shellTestCheckDiagnostics(t, h.tt)
}

func TestPreviewAudioPlayerErrorReportedNoRetry(t *testing.T) {
	fp := newFakeAudioPlayer(30 * time.Second)
	var reportedToken string
	var reportedErr error
	h := newPreviewHarness(t, 560, 360, func(c *previewController) {
		c.openAudioURL = func(string) (audioPlayer, error) { return fp, nil }
		c.reportFailure = func(token string, err error) {
			reportedToken = token
			reportedErr = err
			c.v.Preview.Set(&app.PreviewModel{
				Phase: app.PreviewError, Kind: app.PreviewAudio, HasEntry: true,
				Path: "/home/u/bad.flac", Name: "bad.flac", TypeLabel: "FLAC", Size: 2048,
				Message: "无法播放此音频（可能不支持该格式或缺少系统解码器）",
				CanRetry: false, CanDownload: true,
			})
		}
	})
	h.v.Preview.Set(audioModel("tok-audio-err", "bad.flac"))
	h.tt.Frame()

	fp.errSig.Set(errors.New("codec unsupported"))
	h.tt.Frame()
	if reportedToken != "tok-audio-err" || reportedErr == nil {
		t.Fatalf("expected failure report, got token=%q err=%v", reportedToken, reportedErr)
	}
	if !h.tt.HasText("无法播放此音频（可能不支持该格式或缺少系统解码器）") {
		t.Fatalf("audio error message missing")
	}
	if _, ok := h.tt.AccessByRole(mgo.RoleButton, "重试"); ok {
		t.Fatalf("audio error view must not show retry button")
	}
	if _, ok := h.tt.AccessByRole(mgo.RoleButton, "下载到本地…"); !ok {
		t.Fatalf("audio error view missing download button")
	}
	fp.mu.Lock()
	closed := fp.closed
	fp.mu.Unlock()
	if !closed {
		t.Fatalf("audio player should be closed after error transition")
	}
	shellTestCheckDiagnostics(t, h.tt)
}

type fakeVideoEngine struct {
	mu    sync.Mutex
	wake  func()
	state mgo.VideoState
	err   error
	pos   time.Duration
	dur   time.Duration
	w, h  int
	pix   []byte
	sent  bool
}

func newFakeVideoEngine(dur time.Duration) *fakeVideoEngine {
	const w, h = 4, 4
	return &fakeVideoEngine{
		state: mgo.VideoReady,
		dur:   dur,
		w:     w,
		h:     h,
		pix:   make([]byte, w*h*4),
	}
}

func (e *fakeVideoEngine) SetWake(fn func()) {
	e.mu.Lock()
	e.wake = fn
	e.mu.Unlock()
}

func (e *fakeVideoEngine) triggerWake() {
	e.mu.Lock()
	fn := e.wake
	e.mu.Unlock()
	if fn != nil {
		fn()
	}
}

func (e *fakeVideoEngine) Frame(time.Time) (mgo.VideoPicture, bool, bool) {
	e.mu.Lock()
	changed := !e.sent
	e.sent = true
	pix, w, h := e.pix, e.w, e.h
	e.mu.Unlock()
	return mygovideo.PictureBGRA(pix, w*4, w, h), changed, true
}

func (e *fakeVideoEngine) Interval() time.Duration { return 0 }

func (e *fakeVideoEngine) State() (mgo.VideoState, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.state, e.err
}

func (e *fakeVideoEngine) setState(st mgo.VideoState) {
	e.mu.Lock()
	e.state = st
	e.mu.Unlock()
	e.triggerWake()
}

func (e *fakeVideoEngine) setPos(d time.Duration) {
	e.mu.Lock()
	e.pos = d
	e.mu.Unlock()
	e.triggerWake()
}

func (e *fakeVideoEngine) Size() (int, int) { return e.w, e.h }

func (e *fakeVideoEngine) Duration() time.Duration { return e.dur }

func (e *fakeVideoEngine) Position() time.Duration {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.pos
}

func (e *fakeVideoEngine) Play()              {}
func (e *fakeVideoEngine) Pause()             {}
func (e *fakeVideoEngine) Seek(time.Duration) {}
func (e *fakeVideoEngine) SetLoop(bool)       {}
func (e *fakeVideoEngine) SetRate(float64)    {}
func (e *fakeVideoEngine) SetVolume(float64)  {}
func (e *fakeVideoEngine) SetMuted(bool)      {}
func (e *fakeVideoEngine) Close() error       { return nil }

func TestPreviewVideoBufferingClearsWhenPlaybackResumes(t *testing.T) {
	eng := newFakeVideoEngine(60 * time.Second)
	p := mgo.NewEngineVideoPlayer(eng)
	defer p.Close()

	h := newPreviewHarness(t, 640, 480, func(c *previewController) {
		c.openURL = func(string) (*mgo.VideoPlayer, error) { return p, nil }
	})
	h.v.Preview.Set(&app.PreviewModel{
		Phase: app.PreviewReady, Kind: app.PreviewVideo, HasEntry: true,
		Path: "/home/u/clip.mp4", Name: "clip.mp4", TypeLabel: "MP4", Size: 4096,
		VideoURL: "http://127.0.0.1:1/v/tok-buf", Token: "tok-buf", CanDownload: true,
	})
	h.tt.Frame()
	if h.tt.HasText("缓冲中…") {
		t.Fatalf("unexpected buffering indicator while ready")
	}

	// Simulate Media Foundation entering VideoBuffering on seek and getting stuck.
	eng.setState(mgo.VideoBuffering)
	h.tt.Frame()
	if h.tt.HasText("缓冲中…") {
		t.Fatalf("buffering indicator should not appear immediately")
	}
	h.tt.Advance(200 * time.Millisecond)
	if h.tt.HasText("缓冲中…") {
		t.Fatalf("buffering indicator should not appear before delay")
	}

	// After stalling for previewVideoBufferingDelay with no position advance, it appears.
	h.tt.Advance(previewVideoBufferingDelay)
	if !h.tt.HasText("缓冲中…") {
		t.Fatalf("expected buffering indicator after stall delay")
	}

	// Playback resumes (position advances) even though engine stays VideoBuffering.
	eng.setPos(500 * time.Millisecond)
	h.tt.Frame()
	if h.tt.HasText("缓冲中…") {
		t.Fatalf("buffering indicator should clear once position advances")
	}
	for i := 2; i <= 5; i++ {
		h.tt.Advance(250 * time.Millisecond)
		eng.setPos(time.Duration(i*500) * time.Millisecond)
		h.tt.Frame()
		if h.tt.HasText("缓冲中…") {
			t.Fatalf("buffering indicator reappeared while playback progressed at step %d", i)
		}
	}

	// Stalling again shows buffering; pausing clears it immediately.
	h.tt.Advance(previewVideoBufferingDelay)
	if !h.tt.HasText("缓冲中…") {
		t.Fatalf("expected buffering indicator after second stall")
	}
	p.Pause()
	h.tt.Frame()
	if h.tt.HasText("缓冲中…") {
		t.Fatalf("buffering indicator should hide immediately when paused")
	}

	shellTestCheckDiagnostics(t, h.tt)
	if w := h.tt.OwnedWrites(); len(w) > 0 {
		t.Fatalf("unexpected owned writes: %v", w)
	}
}
