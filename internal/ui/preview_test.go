package ui

import (
	"context"
	"errors"
	"image"
	"image/color"
	"io"
	"math"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	mgo "github.com/egoist/mygo/ui"

	"linux-file-look/internal/app"
	"linux-file-look/internal/remote"
	"linux-file-look/internal/remote/sftpfs"
)

type previewTestSecrets struct{}

func (previewTestSecrets) Get(string) (string, bool, error) { return "", false, nil }
func (previewTestSecrets) Set(string, string) error         { return nil }
func (previewTestSecrets) Delete(string) error              { return nil }

type previewTestConnector struct{}

func (previewTestConnector) Connect(context.Context, sftpfs.Config, sftpfs.HostKeyPrompt) (remote.FS, io.Closer, string, error) {
	return nil, nil, "", errors.New("preview tests never connect")
}

func newPreviewTestApp(t *testing.T) *app.App {
	t.Helper()
	dir := t.TempDir()
	a, err := app.New(app.Options{
		ConfigPath:     filepath.Join(dir, "config.json"),
		KnownHostsPath: filepath.Join(dir, "known_hosts"),
		Secrets:        previewTestSecrets{},
		Connector:      previewTestConnector{},
	})
	if err != nil {
		t.Fatalf("app.New: %v", err)
	}
	t.Cleanup(a.Shutdown)
	return a
}

type previewHarness struct {
	a    *app.App
	ctrl *previewController
	tt   *mgo.Tester
}

// newPreviewHarness mounts previewPane with a real controller. setup runs as
// the view is made, before previewPane, and may replace the controller's
// opener/reporter seams.
func newPreviewHarness(t *testing.T, w, h float32, setup func(c *previewController)) *previewHarness {
	t.Helper()
	a := newPreviewTestApp(t)
	ph := &previewHarness{a: a}
	ph.tt = mgo.NewTester(func() {
		c := newPreviewController(a)
		if c.openURL == nil {
			c.openURL = func(string) (*mgo.VideoPlayer, error) {
				return nil, errors.New("unexpected video open")
			}
		}
		if setup != nil {
			setup(c)
		}
		ph.ctrl = c
		previewPane(a, c)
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
	if got := h.a.Preview.Peek().Phase; got != app.PreviewIdle {
		t.Fatalf("initial phase = %v", got)
	}
	if !h.tt.HasExactText("预览") {
		t.Errorf("idle header should show 预览; texts=%q", h.tt.Texts())
	}
	if !h.tt.HasExactText("选择一个文件以预览") {
		t.Errorf("idle message missing; texts=%q", h.tt.Texts())
	}
	if _, ok := h.tt.Find("下载到本地…"); ok {
		t.Errorf("idle has a download button")
	}

	h.a.Preview.Set(&app.PreviewModel{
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

func TestPreviewTextAreaScrollsBothWays(t *testing.T) {
	st := mgo.NewScrollState()
	longLine := strings.Repeat("0123456789", 40)
	text := longLine + "\n" + strings.Repeat("line of text\n", 80)
	tt := mgo.NewTester(func() {
		previewTextArea(text).TrackScroll(st)
	}, 300, 200)
	defer tt.Close()
	tt.Frame()
	if st.MaxX() <= 0 {
		t.Errorf("long line does not overflow horizontally: MaxX=%v MaxY=%v", st.MaxX(), st.MaxY())
	}
	if st.MaxY() <= 0 {
		t.Errorf("many lines do not overflow vertically: MaxX=%v MaxY=%v", st.MaxX(), st.MaxY())
	}
	if st.X() != 0 || st.Y() != 0 {
		t.Errorf("starts scrolled at %v,%v", st.X(), st.Y())
	}
	st.ScrollTo(math.MaxFloat32, math.MaxFloat32)
	tt.Frame()
	if st.X() <= 0 || st.Y() <= 0 {
		t.Errorf("ScrollTo did not move both axes: X=%v Y=%v", st.X(), st.Y())
	}
}

func TestPreviewTextStates(t *testing.T) {
	h := newPreviewHarness(t, 420, 420, nil)

	// Normal text.
	h.a.Preview.Set(previewTextModel("notes.txt", "alpha beta\ngamma delta"))
	h.tt.Frame()
	if !h.tt.HasText("alpha beta") {
		t.Errorf("text missing; texts=%q", h.tt.Texts())
	}
	if !h.tt.HasExactText("notes.txt") || !h.tt.HasExactText("TXT · 22 B") {
		t.Errorf("header wrong; texts=%q", h.tt.Texts())
	}
	if _, ok := h.tt.Find("文本内容"); !ok {
		t.Errorf("text area not found by label")
	}
	if active, _ := h.tt.TextInputActive(); active {
		t.Errorf("preview text takes text input; it must be read-only")
	}

	// Empty file.
	h.a.Preview.Set(&app.PreviewModel{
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
	h.a.Preview.Set(m)
	h.tt.Frame()
	if !h.tt.HasExactText("仅显示前 256 KiB，内容已截断") {
		t.Errorf("truncation notice missing; texts=%q", h.tt.Texts())
	}
	if !h.tt.HasText("abcdefghij") {
		t.Errorf("truncated body missing; texts=%q", h.tt.Texts())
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
	h.a.Preview.Set(previewTextModel("copy.txt", body))
	h.tt.Frame()
	if err := h.tt.Click(body); err != nil {
		t.Fatalf("click text: %v", err)
	}
	if active, _ := h.tt.TextInputActive(); active {
		t.Fatalf("text area turned into an editable input")
	}
	h.tt.Key(mgo.Ctrl, mgo.KeyA)
	h.tt.Key(mgo.Ctrl, mgo.KeyC)
	got := h.tt.Clipboard()
	if !strings.Contains(got, "first line") || !strings.Contains(got, "second line") {
		t.Errorf("clipboard after Ctrl+A/C = %q, want the previewed text", got)
	}
}

func TestPreviewImageFitsPane(t *testing.T) {
	h := newPreviewHarness(t, 420, 320, nil)
	img := image.NewRGBA(image.Rect(0, 0, 80, 40))
	for i := range img.Pix {
		img.Pix[i] = 200
	}
	img.SetRGBA(1, 1, color.RGBA{R: 255, A: 255})
	h.a.Preview.Set(&app.PreviewModel{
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
	var dialogCalls []*app.App
	previewStartDownload = func(a *app.App) { dialogCalls = append(dialogCalls, a) }

	h := newPreviewHarness(t, 420, 360, nil)
	h.a.Preview.Set(&app.PreviewModel{
		Phase: app.PreviewUnsupported, Kind: app.PreviewOther, HasEntry: true,
		Name: "archive.bin", TypeLabel: "BIN", Size: 2048, Message: "不支持预览此类型", CanDownload: true,
	})
	h.tt.Frame()
	if !h.tt.HasExactText("不支持预览此类型") {
		t.Fatalf("unsupported message missing; texts=%q", h.tt.Texts())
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

	// Connected with one ordinary file selected: CanDownload() becomes true.
	entry := remote.Entry{Path: "/home/u/archive.bin", Name: "archive.bin", Size: 2048}
	h.a.Entries.Set([]remote.Entry{entry})
	h.a.Selected.Replace(entry.Path)
	h.a.Phase.Set(app.PhaseConnected)
	h.tt.Frame()
	btn, _ = h.tt.AccessByRole(mgo.RoleButton, "下载到本地…")
	if btn.Disabled {
		t.Errorf("download button should be enabled for one selected file when connected")
	}
	if err := h.tt.Click("下载到本地…"); err != nil {
		t.Errorf("click download: %v", err)
	}
	if len(dialogCalls) != 1 || dialogCalls[0] != h.a {
		t.Errorf("download dialog calls = %d, want 1 for this app", len(dialogCalls))
	}
	// A running download disables it again.
	h.a.Download.Set(&app.DownloadState{Name: "archive.bin", Total: 2048})
	h.tt.Frame()
	btn, _ = h.tt.AccessByRole(mgo.RoleButton, "下载到本地…")
	if !btn.Disabled {
		t.Errorf("download button should be disabled while a download runs")
	}
	h.a.Download.Set(nil)
	h.tt.Frame()
	btn, _ = h.tt.AccessByRole(mgo.RoleButton, "下载到本地…")
	if btn.Disabled {
		t.Errorf("download button should be enabled again after download ends")
	}

	// Text read error: retry and download.
	h.a.Preview.Set(&app.PreviewModel{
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

	// Error without download permission: only retry.
	h.a.Preview.Set(&app.PreviewModel{
		Phase: app.PreviewError, Kind: app.PreviewText, HasEntry: true,
		Name: "x.txt", TypeLabel: "TXT", Size: 1, Message: "失败", CanRetry: true,
	})
	h.tt.Frame()
	if _, ok := h.tt.AccessByRole(mgo.RoleButton, "下载到本地…"); ok {
		t.Errorf("download button shown although CanDownload is false")
	}

	// Video failure: download only, never retry, even if CanRetry is set.
	h.a.Preview.Set(&app.PreviewModel{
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
	ph := &previewControllerHarness{
		a:        newPreviewTestApp(t),
		openErrs: map[string]error{},
		openP:    map[string]*mgo.VideoPlayer{},
	}
	ph.tt = mgo.NewTester(func() {
		c := newPreviewController(ph.a)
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
	ph.a.Preview.Set(mA)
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
	ph.a.Preview.Set(mB)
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
	ph.a.Preview.Set(&app.PreviewModel{Phase: app.PreviewLoading, Kind: app.PreviewText, HasEntry: true, Name: "x.txt", Message: "正在加载…"})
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
	ph.a.Preview.Set(previewTextModel("readme.txt", "hello"))
	if len(ph.opened) != 2 || ph.ctrl.Player.Peek() != nil {
		t.Errorf("text preview opened a player")
	}

	// Back to video: opens again with a fresh player.
	mC := videoModel("tok-c", "c.mp4")
	ph.a.Preview.Set(mC)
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
	ph.a.Preview.Set(videoModel("tok-d", "d.mp4"))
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
	ph.a.Preview.Set(mA)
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
		ph2.a.Preview.Set(&app.PreviewModel{
			Phase: app.PreviewError, Kind: app.PreviewVideo, HasEntry: true,
			Name: "bad.mp4", TypeLabel: "MP4", Size: 10,
			Message: "无法播放此视频（可能缺少系统解码器）", CanDownload: true,
		})
	}
	ph2.a.Preview.Set(mA)
	if inApplyReports != 1 {
		t.Errorf("report called %d times, want 1", inApplyReports)
	}
	if len(ph2.opened) != 1 {
		t.Errorf("opened %d times after failure, want 1", len(ph2.opened))
	}
	if got := ph2.a.Preview.Peek(); got == nil || got.Phase != app.PreviewError {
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

	ph.a.Preview.Set(mA)
	seqA := ph.ctrl.openSeq
	ph.a.Preview.Set(mB)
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
	ph.a.Preview.Set(mC)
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

	ph.a.Preview.Set(mA)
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
	ph.a.Preview.Set(mB)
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
	h.a.Preview.Set(videoModel("tok-prep", "prep.mp4"))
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
	h.a.Preview.Set(m)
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
	h.a.Preview.Set(videoModel("tok-nodur", "live.mp4"))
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
			// Behave as app.PreviewPlaybackFailed: publish the error model.
			c.a.Preview.Set(&app.PreviewModel{
				Phase: app.PreviewError, Kind: app.PreviewVideo, HasEntry: true,
				Name: "fail.mp4", TypeLabel: "MP4", Size: 1234,
				Message: "无法播放此视频（可能缺少系统解码器）", CanRetry: false, CanDownload: true,
			})
		}
	})
	h.a.Preview.Set(videoModel("tok-fail", "fail.mp4"))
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
	h.a.Preview.Set(previewTextModel("old.txt", "old content"))
	h.tt.Frame()
	if !h.tt.HasExactText("old.txt") {
		t.Fatalf("header did not show the file; texts=%q", h.tt.Texts())
	}
	h.a.Preview.Set(nil)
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
	dec := newPreviewTestDecoder(4, 100*time.Millisecond)
	p := newPreviewTestPlayer(t, dec)
	var ctrl *previewController
	tt := mgo.NewTester(func() {
		ctrl = newPreviewController(a)
		if ctrl.openURL == nil || ctrl.reportFailure == nil || ctrl.setFullScreen == nil {
			t.Errorf("newPreviewController left a seam nil")
		}
		ctrl.openURL = func(string) (*mgo.VideoPlayer, error) { return p, nil }
	}, 200, 160)
	t.Cleanup(tt.Close)

	a.Preview.Set(videoModel("tok-default", "d.mp4"))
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

// The shell swaps previewPane between its normal and full-screen branches
// when Fullscreen changes. That remakes the controls; playback state, volume
// (including zero), mute and the position on the slider must survive, without
// seeking the player.
func TestPreviewVideoControlsSurvivePaneRemake(t *testing.T) {
	a := newPreviewTestApp(t)
	dec := newPreviewTestDecoder(60, 100*time.Millisecond) // 6 s
	p := newPreviewTestPlayer(t, dec)
	var ctrl *previewController
	tt := mgo.NewTester(func() {
		ctrl = newPreviewController(a)
		ctrl.openURL = func(string) (*mgo.VideoPlayer, error) { return p, nil }
		ctrl.setFullScreen = func(bool) {}
		mgo.Show(ctrl.Fullscreen, func() {
			previewPane(a, ctrl)
		}, func() {
			previewPane(a, ctrl)
		})
	}, 420, 460)
	t.Cleanup(tt.Close)

	a.Preview.Set(videoModel("tok-remake", "clip.mp4"))
	tt.Frame()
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

	// Enter full screen: Show remakes previewPane and the controls.
	if err := tt.Click("全屏"); err != nil {
		t.Fatalf("click 全屏: %v", err)
	}
	if !ctrl.Fullscreen.Peek() {
		t.Fatalf("fullscreen not set")
	}
	if ctrl.Player.Peek() != p {
		t.Fatalf("player replaced by the pane remake")
	}
	if p.Volume() != 0 {
		t.Errorf("volume reset across pane remake: %v, want 0", p.Volume())
	}
	if !p.Muted() {
		t.Errorf("mute lost across pane remake")
	}
	if p.Playing() {
		t.Errorf("paused player started playing across pane remake")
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
	if math.Abs(ps.Now-posBefore.Seconds()) > 0.06 {
		t.Errorf("remade slider at %.3f, want paused position %.3f", ps.Now, posBefore.Seconds())
	}
	if got := dec.seekCount(); got != 0 {
		t.Errorf("mirroring the position into the remade slider seeked the player %d times", got)
	}
	if r, ok := tt.Find("视频预览"); !ok || r.W <= 100 || r.H <= 60 {
		t.Errorf("video area after full-screen remake: %+v ok=%v", r, ok)
	}

	// Leave full screen: made anew again, still the same state.
	if err := tt.Click("退出全屏"); err != nil {
		t.Fatalf("click 退出全屏: %v", err)
	}
	if ctrl.Fullscreen.Peek() {
		t.Errorf("fullscreen still set")
	}
	if p.Volume() != 0 || !p.Muted() || p.Playing() {
		t.Errorf("state changed leaving fullscreen: volume=%v muted=%v playing=%v", p.Volume(), p.Muted(), p.Playing())
	}
	if ps2, ok := tt.AccessByRole(mgo.RoleSlider, "播放进度"); !ok || math.Abs(ps2.Now-posBefore.Seconds()) > 0.06 {
		t.Errorf("slider after leaving fullscreen = %+v ok=%v, want %.3f", ps2, ok, posBefore.Seconds())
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
