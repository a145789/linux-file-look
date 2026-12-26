package ui

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	mgo "github.com/egoist/mygo/ui"

	"linux-file-look/internal/app"
	"linux-file-look/internal/config"
	"linux-file-look/internal/remote"
	"linux-file-look/internal/thumbhelper"
)

func uiThumbPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, 8, 6))
	for y := 0; y < 6; y++ {
		for x := 0; x < 8; x++ {
			img.SetNRGBA(x, y, color.NRGBA{R: 255, G: 0, B: 255, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode ui thumbnail fixture: %v", err)
	}
	return buf.Bytes()
}

type uiThumbSession struct {
	mu         sync.Mutex
	fn         func(context.Context, thumbhelper.Request) (thumbhelper.Result, error)
	version    string
	buildID    string
	requests   []thumbhelper.Request
	closed     bool
	cacheCalls int
	clearCalls int
}

func (s *uiThumbSession) Thumbnail(ctx context.Context, req thumbhelper.Request) (thumbhelper.Result, error) {
	s.mu.Lock()
	s.requests = append(s.requests, req)
	fn := s.fn
	s.mu.Unlock()
	if fn != nil {
		return fn(ctx, req)
	}
	return thumbhelper.Result{Status: thumbhelper.StatusCorrupt}, nil
}

func (s *uiThumbSession) CacheStats(context.Context) (thumbhelper.CacheStats, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.cacheCalls++
	return thumbhelper.CacheStats{UsedBytes: 8192, MaxBytes: 256 << 20, Entries: 3, Hits: 5, Misses: 2, Enabled: true, Safe: true}, nil
}

func (s *uiThumbSession) ClearCache(context.Context) (thumbhelper.ClearResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.clearCalls++
	return thumbhelper.ClearResult{RemovedBytes: 8192, RemovedEntries: 3}, nil
}

func (s *uiThumbSession) RemoteVersion() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.version
}

func (s *uiThumbSession) RemoteBuildID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.buildID
}

func (s *uiThumbSession) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.closed = true
	return nil
}

func (s *uiThumbSession) snapshot() ([]thumbhelper.Request, bool, int, int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]thumbhelper.Request(nil), s.requests...), s.closed, s.cacheCalls, s.clearCalls
}

type uiThumbProvider struct {
	mu        sync.Mutex
	buildID   string
	version   string
	available bool
	startErr  error
	starts    int
	fn        func(context.Context, thumbhelper.Request) (thumbhelper.Result, error)
	session   *uiThumbSession
}

func newUIThumbProvider(fn func(context.Context, thumbhelper.Request) (thumbhelper.Result, error)) *uiThumbProvider {
	return &uiThumbProvider{buildID: "ui-build-1", version: "1.0.0", available: true, fn: fn}
}

func (p *uiThumbProvider) BuildID() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.buildID
}

func (p *uiThumbProvider) Version() string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.version
}

func (p *uiThumbProvider) Available() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.available
}

func (p *uiThumbProvider) Start(ctx context.Context, cfg thumbhelper.ConnectConfig) (thumbhelper.Session, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.starts++
	if p.startErr != nil {
		return nil, p.startErr
	}
	p.session = &uiThumbSession{fn: p.fn, version: p.version, buildID: p.buildID}
	return p.session, nil
}

func (p *uiThumbProvider) startCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.starts
}

func (p *uiThumbProvider) current() *uiThumbSession {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.session
}

func uiThumbMount(t *testing.T, fs *shellTestFS, provider thumbhelper.Provider, width, height float32) *shellTestHarness {
	t.Helper()
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	if err := config.Save(cfgPath, config.Default()); err != nil {
		t.Fatalf("save initial config: %v", err)
	}
	raw, _ := os.ReadFile(cfgPath)
	connector := &shellTestConnector{fs: fs}
	secrets := newShellTestSecrets()
	a, err := app.New(app.Options{
		ConfigPath:        cfgPath,
		KnownHostsPath:    filepath.Join(dir, "known_hosts"),
		Secrets:           secrets,
		Connector:         connector,
		Thumbnails:        provider,
		ThumbnailSettings: thumbhelper.DefaultSettings(),
	})
	if err != nil {
		t.Fatalf("app.New: %v", err)
	}
	h := &shellTestHarness{
		t: t, dir: dir, cfgPath: cfgPath, initialRaw: string(raw), a: a, fs: fs,
		connector: connector, secrets: secrets, width: width, height: height,
	}
	h.tt = mgo.NewTester(Root(a), width, height)
	t.Cleanup(func() {
		if !h.closed {
			h.tt.Close()
		}
		a.Shutdown()
	})
	h.tt.Frame()
	return h
}

func uiFileEntry(p string, size int64, mod time.Time) remote.Entry {
	return remote.Entry{Path: p, Name: filepath.Base(p), Size: size, ModTime: mod, Mode: 0o644, Type: "file"}
}

func uiFindMagentaPixels(img *image.RGBA, r mgo.Rect) int {
	// tt.Find returns the labeled row box; the fixed 22 DIP visual slot is
	// at the left edge of that row.
	x0 := int(r.X)
	x1 := int(r.X + 36)
	y0 := int(r.Y)
	y1 := int(r.Y + r.H)
	if x0 < 0 {
		x0 = 0
	}
	if y0 < 0 {
		y0 = 0
	}
	if x1 > img.Rect.Dx() {
		x1 = img.Rect.Dx()
	}
	if y1 > img.Rect.Dy() {
		y1 = img.Rect.Dy()
	}
	count := 0
	for y := y0; y < y1; y++ {
		for x := x0; x < x1; x++ {
			off := y*img.Stride + x*4
			if off+3 >= len(img.Pix) {
				continue
			}
			rr, gg, bb := img.Pix[off], img.Pix[off+1], img.Pix[off+2]
			if rr > 180 && bb > 180 && gg < 100 {
				count++
			}
		}
	}
	return count
}

func TestShellThumbnailOptInConsentDialogAndDisable(t *testing.T) {
	fs := shellTestNewFS()
	now := time.Date(2026, 12, 20, 10, 30, 0, 0, time.UTC)
	fs.setDir("/home/u", append(fs.dirs["/home/u"], uiFileEntry("/home/u/photo.png", 100, now))...)
	p := newUIThumbProvider(func(ctx context.Context, req thumbhelper.Request) (thumbhelper.Result, error) {
		return thumbhelper.Result{Status: thumbhelper.StatusOK, Format: thumbhelper.FormatPNG, Width: 8, Height: 6, Data: uiThumbPNG(t)}, nil
	})
	h := uiThumbMount(t, fs, p, 1000, 700)
	tt := h.tt
	h.connect("sftp.example.test", "alice", 22)
	if p.startCount() != 0 {
		t.Fatal("helper started on connect without opt-in")
	}
	if tt.HasExactText("缩略图") {
		t.Fatalf("top toolbar must not show a separate thumbnail entry; texts=%q", tt.Texts())
	}
	if err := tt.Click("设置"); err != nil {
		t.Fatalf("open settings dialog: %v", err)
	}
	if !tt.HasExactText("设置") || !tt.HasExactText("默认连接") || !tt.HasExactText("远端加速与缩略图助手") {
		t.Fatalf("settings dialog missing sections; texts=%q", tt.Texts())
	}
	if tt.Checked("启用远端加速与缩略图助手") {
		t.Fatal("helper switch should start off")
	}
	if p.startCount() != 0 {
		t.Fatal("opening settings deployed helper")
	}
	if err := tt.Click("启用远端加速与缩略图助手"); err != nil {
		t.Fatalf("toggle helper on: %v", err)
	}
	if !tt.HasText("向当前普通用户账号的私有目录上传并执行固定只读程序") || !tt.HasText("读取当前可见图片生成缩略图，并在该账号私有目录写入缩略图缓存") {
		t.Fatalf("consent text missing; texts=%q", tt.Texts())
	}
	if tt.Checked("启用远端加速与缩略图助手") {
		t.Fatal("helper switch turned on before consent was confirmed")
	}
	if p.startCount() != 0 {
		t.Fatal("consent text shown but helper started before agreeing")
	}
	if err := tt.Click("取消"); err != nil {
		t.Fatalf("cancel consent: %v", err)
	}
	if p.startCount() != 0 {
		t.Fatal("helper started after declining consent")
	}
	if err := tt.Click("启用远端加速与缩略图助手"); err != nil {
		t.Fatalf("toggle helper on again: %v", err)
	}
	if err := tt.Click("同意并启用"); err != nil {
		t.Fatalf("agree: %v", err)
	}
	h.waitFor("thumbnail helper active", func() bool {
		st := h.a.ThumbnailState.Peek()
		return st.Active && st.CacheKnown
	})
	if p.startCount() != 1 {
		t.Fatalf("helper starts = %d, want 1", p.startCount())
	}
	if !tt.Checked("启用远端加速与缩略图助手") {
		t.Fatal("helper switch should be on after enabling")
	}
	if !tt.HasExactText("运行中") || !tt.HasExactText("远端应用版本") || !tt.HasText("ui-build-1") {
		t.Fatalf("enabled settings missing remote version/running status; texts=%q", tt.Texts())
	}
	if !tt.HasText("服务端私有缓存") || !tt.HasExactText("清空缓存") {
		t.Fatalf("enabled settings missing cache controls; texts=%q", tt.Texts())
	}
	if !strings.Contains(strings.Join(tt.Texts(), "\n"), "已用 8.00 KB") {
		t.Fatalf("cache usage not displayed; texts=%q", tt.Texts())
	}
	// Turning the switch off immediately restores icons and closes the helper.
	if err := tt.Click("启用远端加速与缩略图助手"); err != nil {
		t.Fatalf("toggle helper off: %v", err)
	}
	h.waitFor("thumbnail helper disabled", func() bool {
		st := h.a.ThumbnailState.Peek()
		return !st.Enabled && !st.Active && !st.Starting
	})
	h.waitFor("helper session closed", func() bool {
		s := p.current()
		if s == nil {
			return false
		}
		_, closed, _, _ := s.snapshot()
		return closed
	})
	if tt.Checked("启用远端加速与缩略图助手") {
		t.Fatal("helper switch should be off after disabling")
	}
	if err := tt.Click("完成"); err != nil {
		t.Fatalf("close dialog: %v", err)
	}
	shellTestCheckDiagnostics(t, tt)
}

func TestShellThumbnailPlaceholderBitmapAndFailureFallback(t *testing.T) {
	fs := shellTestNewFS()
	now := time.Date(2026, 12, 20, 10, 30, 0, 0, time.UTC)
	fs.setDir("/home/u",
		fs.dirs["/home/u"][0], // docs directory stays first
		fs.dirs["/home/u"][1], // app.log
		uiFileEntry("/home/u/bad.png", 50, now.Add(-90*time.Minute)),
		fs.dirs["/home/u"][2], // link
		uiFileEntry("/home/u/photo.png", 100, now.Add(-80*time.Minute)),
		fs.dirs["/home/u"][3], // .bashrc (hidden)
	)
	release := make(chan struct{})
	p := newUIThumbProvider(func(ctx context.Context, req thumbhelper.Request) (thumbhelper.Result, error) {
		switch req.Path {
		case "/home/u/photo.png":
			select {
			case <-release:
				return thumbhelper.Result{Status: thumbhelper.StatusOK, Format: thumbhelper.FormatPNG, Width: 8, Height: 6, Data: uiThumbPNG(t)}, nil
			case <-ctx.Done():
				return thumbhelper.Result{}, ctx.Err()
			}
		case "/home/u/bad.png":
			return thumbhelper.Result{Status: thumbhelper.StatusCorrupt}, nil
		default:
			return thumbhelper.Result{Status: thumbhelper.StatusUnsupported}, nil
		}
	})
	h := uiThumbMount(t, fs, p, 1000, 700)
	tt := h.tt
	h.connect("sftp.example.test", "alice", 22)
	photoRect, ok := tt.Find("photo.png")
	if !ok {
		t.Fatalf("photo.png row missing; texts=%q", tt.Texts())
	}
	badRect, ok := tt.Find("bad.png")
	if !ok {
		t.Fatal("bad.png row missing")
	}
	before := tt.Image()
	if n := uiFindMagentaPixels(before, photoRect); n != 0 {
		t.Fatalf("placeholder unexpectedly has %d magenta pixels", n)
	}
	if err := h.a.EnableThumbnails(); err != nil {
		t.Fatalf("EnableThumbnails: %v", err)
	}
	h.waitFor("helper active", func() bool { return h.a.ThumbnailState.Peek().Active })
	tt.Frame()
	// While the helper result is still pending, the original icon remains.
	if n := uiFindMagentaPixels(tt.Image(), photoRect); n != 0 {
		t.Fatalf("pending thumbnail already painted %d magenta pixels", n)
	}
	close(release)
	h.waitFor("photo bitmap published", func() bool {
		tab := h.a.BrowserWindows()[0].ActiveTabPeek()
		entry := remote.Entry{Path: "/home/u/photo.png", Name: "photo.png", Size: 100, ModTime: now.Add(-80 * time.Minute), Mode: 0o644, Type: "file"}
		return h.a.ThumbnailFor(tab, entry).Bitmap != nil
	})
	tt.Frame()
	after := tt.Image()
	if n := uiFindMagentaPixels(after, photoRect); n == 0 {
		whole := 0
		for y := 0; y < after.Rect.Dy(); y++ {
			for x := 0; x < after.Rect.Dx(); x++ {
				off := y*after.Stride + x*4
				if after.Pix[off] > 180 && after.Pix[off+2] > 180 && after.Pix[off+1] < 100 {
					whole++
				}
			}
		}
		t.Fatalf("thumbnail bitmap was not painted in the image row: rect=%+v wholeMagenta=%d", photoRect, whole)
	}
	if n := uiFindMagentaPixels(after, badRect); n != 0 {
		t.Fatalf("corrupt image row painted %d magenta pixels instead of falling back", n)
	}
	// The row label and column text remain intact and the cell still names
	// the file for assistive technology.
	if !tt.HasExactText("photo.png") || !tt.HasExactText("PNG") {
		t.Fatalf("row text missing after thumbnail; texts=%q", tt.Texts())
	}
	if st := h.a.ThumbnailState.Peek(); !st.Active {
		t.Fatalf("single corrupt image disabled helper: %+v", st)
	}
	// Disabling immediately restores the original type icon.
	h.a.DisableThumbnails()
	tt.Frame()
	if n := uiFindMagentaPixels(tt.Image(), photoRect); n != 0 {
		t.Fatalf("thumbnail pixels remained after disable: %d", n)
	}
	shellTestCheckDiagnostics(t, tt)
}

func TestShellThumbnailsOnlyRequestVisibleRowsAndCancelOnScroll(t *testing.T) {
	fs := shellTestNewFS()
	now := time.Date(2026, 12, 20, 10, 30, 0, 0, time.UTC)
	entries := make([]remote.Entry, 0, 140)
	for i := 0; i < 140; i++ {
		name := "img-" + string([]byte{byte('0' + (i/100)%10), byte('0' + (i/10)%10), byte('0' + i%10)}) + ".png"
		entries = append(entries, uiFileEntry("/home/u/many/"+name, int64(100+i), now))
	}
	fs.setDir("/home/u/many", entries...)
	release := make(chan struct{})
	p := newUIThumbProvider(func(ctx context.Context, req thumbhelper.Request) (thumbhelper.Result, error) {
		select {
		case <-release:
			return thumbhelper.Result{Status: thumbhelper.StatusOK, Format: thumbhelper.FormatPNG, Width: 8, Height: 6, Data: uiThumbPNG(t)}, nil
		case <-ctx.Done():
			return thumbhelper.Result{}, ctx.Err()
		}
	})
	h := uiThumbMount(t, fs, p, 1000, 620)
	tt := h.tt
	h.connect("sftp.example.test", "alice", 22)
	h.a.NavigateTo("/home/u/many")
	h.waitFor("many directory ready", func() bool {
		return h.a.NavPhase.Peek() == app.NavReady && len(h.a.Entries.Peek()) == 140
	})
	if err := h.a.EnableThumbnails(); err != nil {
		t.Fatalf("EnableThumbnails: %v", err)
	}
	h.waitFor("helper active", func() bool { return h.a.ThumbnailState.Peek().Active })
	h.waitFor("visible thumbnail requests started", func() bool {
		s := p.current()
		if s == nil {
			return false
		}
		reqs, _, _, _ := s.snapshot()
		return len(reqs) >= 2
	})
	time.Sleep(20 * time.Millisecond)
	s := p.current()
	reqs, _, _, _ := s.snapshot()
	if len(reqs) == 0 || len(reqs) >= 40 {
		t.Fatalf("visible-only request count = %d, expected a viewport-sized batch", len(reqs))
	}
	for _, req := range reqs {
		if strings.HasSuffix(req.Path, "img-139.png") || strings.HasSuffix(req.Path, "img-120.png") {
			t.Fatalf("offscreen row %q was requested before scrolling", req.Path)
		}
	}
	// Scrolling down mounts later rows; they get requested while the far
	// offscreen rows are still never requested.
	center, ok := tt.Find("img-000.png")
	if !ok {
		t.Fatalf("first image row missing; texts=%q", tt.Texts())
	}
	for i := 0; i < 32; i++ {
		tt.Scroll(center.Center(), 0, 220)
		tt.Frame()
	}
	h.waitFor("later rows requested after scrolling", func() bool {
		all, _, _, _ := s.snapshot()
		for _, req := range all {
			base := pathBase(req.Path)
			if len(base) == 11 && strings.HasPrefix(base, "img-") {
				if idx, err := strconv.Atoi(base[4:7]); err == nil && idx >= 100 {
					return true
				}
			}
			if strings.HasSuffix(req.Path, "img-139.png") {
				return true
			}
		}
		return false
	})
	close(release)
	h.waitFor("scrolled thumbnails delivered", func() bool {
		return h.a.ThumbnailState.Peek().Active
	})
	shellTestCheckDiagnostics(t, tt)
}

func pathBase(p string) string {
	if i := strings.LastIndexByte(p, '/'); i >= 0 {
		return p[i+1:]
	}
	return p
}

func TestShellThumbnailKeepsSortSelectionMenuRowHeightAndPreview(t *testing.T) {
	fs := shellTestNewFS()
	now := time.Date(2026, 12, 20, 10, 30, 0, 0, time.UTC)
	photo := uiFileEntry("/home/u/photo.png", 100, now.Add(-80*time.Minute))
	fs.setDir("/home/u", append(fs.dirs["/home/u"], photo)...)
	p := newUIThumbProvider(func(ctx context.Context, req thumbhelper.Request) (thumbhelper.Result, error) {
		return thumbhelper.Result{Status: thumbhelper.StatusOK, Format: thumbhelper.FormatPNG, Width: 8, Height: 6, Data: uiThumbPNG(t)}, nil
	})
	h := uiThumbMount(t, fs, p, 1100, 720)
	tt := h.tt
	h.connect("sftp.example.test", "alice", 22)
	if err := h.a.EnableThumbnails(); err != nil {
		t.Fatalf("EnableThumbnails: %v", err)
	}
	h.waitFor("photo thumbnail active", func() bool {
		tab := h.a.BrowserWindows()[0].ActiveTabPeek()
		return h.a.ThumbnailState.Peek().Active && h.a.ThumbnailFor(tab, photo).Bitmap != nil
	})
	tt.Frame()
	// Row height remains 38 DIP: adjacent sorted file rows are 38 apart.
	linkRect, ok1 := tt.Find("link")
	photoRect, ok2 := tt.Find("photo.png")
	if !ok1 || !ok2 {
		t.Fatal("rows missing")
	}
	if d := photoRect.Y - linkRect.Y; d < 37.5 || d > 38.5 {
		t.Fatalf("row pitch = %.2f DIP, want 38", d)
	}
	// Selection click still selects the file (thumbnails do not intercept it).
	if err := tt.Click("photo.png"); err != nil {
		t.Fatalf("click photo: %v", err)
	}
	tt.Frame()
	if got := h.a.Selected.PeekKeys(); len(got) != 1 || got[0] != "/home/u/photo.png" {
		t.Fatalf("selection = %v, want photo.png", got)
	}
	// Context menu still opens for the image row.
	if err := tt.RightClick("photo.png"); err != nil {
		t.Fatalf("right click photo: %v", err)
	}
	tt.Frame()
	items := shellTestMenuItems(tt)
	if _, ok := items["下载到本地…"]; !ok {
		t.Fatalf("context menu missing download item: %v", items)
	}
	tt.Key(0, mgo.KeyEscape)
	tt.Frame()
	// Header sorting still works while thumbnails are shown.
	if err := tt.Click("大小"); err != nil {
		t.Fatalf("click 大小: %v", err)
	}
	tt.Frame()
	order := h.a.BrowserWindows()[0].ActiveTabPeek().SortOrder.Peek()
	if order.Column != "size" || order.Descending {
		t.Fatalf("sort order after header click = %+v", order)
	}
	// Double click still opens the independent preview viewer.
	photoRect, _ = tt.Find("photo.png")
	shellTestDoubleClick(tt, photoRect.Center())
	h.waitFor("photo preview viewer opened", func() bool {
		return h.a.ViewerForPath("/home/u/photo.png") != nil
	})
	shellTestCheckDiagnostics(t, tt)
}

func TestShellThumbnailNewImageAfterRefreshKeepsHelperActive(t *testing.T) {
	fs := shellTestNewFS()
	now := time.Date(2026, 12, 20, 10, 30, 0, 0, time.UTC)
	photo := uiFileEntry("/home/u/photo.png", 100, now.Add(-80*time.Minute))
	fs.setDir("/home/u", append(fs.dirs["/home/u"], photo)...)
	p := newUIThumbProvider(func(ctx context.Context, req thumbhelper.Request) (thumbhelper.Result, error) {
		return thumbhelper.Result{Status: thumbhelper.StatusOK, Format: thumbhelper.FormatPNG, Width: 8, Height: 6, Data: uiThumbPNG(t)}, nil
	})
	h := uiThumbMount(t, fs, p, 1000, 700)
	tt := h.tt
	h.connect("sftp.example.test", "alice", 22)
	if err := h.a.EnableThumbnails(); err != nil {
		t.Fatalf("EnableThumbnails: %v", err)
	}
	h.waitFor("existing photo thumbnail active", func() bool {
		tab := h.a.BrowserWindows()[0].ActiveTabPeek()
		return h.a.ThumbnailState.Peek().Active && h.a.ThumbnailFor(tab, photo).Bitmap != nil
	})

	// A new image appears and the directory refreshes, as after an upload or
	// an external change. Existing cached thumbnails are invalidated, then
	// both the old and new visible image rows request thumbnails together.
	fs.addFile("/home/u/new.png", []byte("new image bytes"))
	tab := h.a.BrowserWindows()[0].ActiveTabPeek()
	tab.Refresh()
	var newEntry remote.Entry
	h.waitFor("new image listed and thumbnailed", func() bool {
		if tab.NavPhase.Peek() != app.NavReady {
			return false
		}
		for _, entry := range tab.Entries.Peek() {
			if entry.Path == "/home/u/new.png" {
				newEntry = entry
				return h.a.ThumbnailFor(tab, entry).Bitmap != nil
			}
		}
		return false
	})
	tt.Frame()
	newRect, ok := tt.Find("new.png")
	if !ok {
		t.Fatalf("new image row missing after refresh; texts=%q", tt.Texts())
	}
	if n := uiFindMagentaPixels(tt.Image(), newRect); n == 0 {
		t.Fatal("new image row did not paint the prepared thumbnail")
	}
	if newEntry.Path == "" {
		t.Fatal("new image entry was not captured")
	}
	if st := h.a.ThumbnailState.Peek(); !st.Active || !st.Enabled {
		t.Fatalf("refresh disabled the thumbnail helper: %+v", st)
	}
	if n := h.a.Notice.Peek(); n != nil && strings.Contains(n.Title, "缩略图助手已停用") {
		t.Fatalf("adding an image raised a disabled-helper notice: %#v", n)
	}
	if p.startCount() != 1 {
		t.Fatalf("helper restarted during refresh: starts=%d", p.startCount())
	}
	shellTestCheckDiagnostics(t, tt)
}
