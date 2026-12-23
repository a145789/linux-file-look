package app

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/png"
	"testing"
	"time"

	"linux-file-look/internal/preview"
	"linux-file-look/internal/remote"
	"linux-file-look/internal/thumbhelper"
)

type stubPreviewSession struct {
	caps  uint32
	once  bool
	got   thumbhelper.ImagePreviewRequest
	res   thumbhelper.ImagePreviewResult
	err   error
	calls int
}

func (s *stubPreviewSession) Thumbnail(context.Context, thumbhelper.Request) (thumbhelper.Result, error) {
	return thumbhelper.Result{}, errors.New("not used")
}
func (s *stubPreviewSession) CacheStats(context.Context) (thumbhelper.CacheStats, error) {
	return thumbhelper.CacheStats{}, errors.New("not used")
}
func (s *stubPreviewSession) ClearCache(context.Context) (thumbhelper.ClearResult, error) {
	return thumbhelper.ClearResult{}, errors.New("not used")
}
func (s *stubPreviewSession) RemoteVersion() string { return "1.0.0" }
func (s *stubPreviewSession) RemoteBuildID() string { return "stub" }
func (s *stubPreviewSession) Close() error          { return nil }
func (s *stubPreviewSession) Capabilities() uint32  { return s.caps }
func (s *stubPreviewSession) ImagePreview(ctx context.Context, req thumbhelper.ImagePreviewRequest) (thumbhelper.ImagePreviewResult, error) {
	s.calls++
	s.got = req
	if s.err != nil {
		return thumbhelper.ImagePreviewResult{}, s.err
	}
	return s.res, ctx.Err()
}

func helperPreviewFixture(t *testing.T) (thumbhelper.ImagePreviewResult, []byte) {
	t.Helper()
	orig := image.NewNRGBA(image.Rect(0, 0, 320, 160))
	for y := 0; y < 160; y++ {
		for x := 0; x < 320; x++ {
			orig.SetNRGBA(x, y, color.NRGBA{R: uint8(x), G: uint8(y), B: 80, A: 255})
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, orig); err != nil {
		t.Fatal(err)
	}
	return thumbhelper.ImagePreviewResult{
		Status: thumbhelper.StatusOK, Format: thumbhelper.FormatPNG,
		Width: 320, Height: 160, OrigWidth: 800, OrigHeight: 400, Data: buf.Bytes(),
	}, buf.Bytes()
}

func TestRunPreviewTaskUsesHelperWithoutSftpOpen(t *testing.T) {
	previewRes, _ := helperPreviewFixture(t)
	sess := &stubPreviewSession{caps: thumbhelper.CapImagePreview, res: previewRes}
	fsys := newFakeFS("/home/u")
	entry := remote.Entry{Path: "/home/u/big.png", Name: "big.png", Size: 64 << 20, ModTime: time.Unix(1700000000, 0), Type: "file"}
	a := &App{previewSlots: make(chan struct{}, previewTaskSlots)}
	res, err := a.runPreviewTaskWithHelper(context.Background(), &previewGate{}, 0, fsys, entry, preview.KindImage, sess, 7)
	if err != nil {
		t.Fatalf("runPreviewTaskWithHelper: %v", err)
	}
	if res == nil || res.bitmap == nil || res.imageWidth != 800 || res.imageHeight != 400 || res.helperEpoch != 7 {
		t.Fatalf("unexpected helper preview result: %+v", res)
	}
	if sess.calls != 1 || sess.got.Path != entry.Path || sess.got.Size != 64<<20 ||
		sess.got.ModTimeSecs != 1700000000 || sess.got.MaxSide != preview.ImageDisplayMaxSide {
		t.Fatalf("helper request = calls %d %+v", sess.calls, sess.got)
	}
	if opens := fsys.openCallSnapshot(); len(opens) != 0 {
		t.Fatalf("helper success opened SFTP file: %v", opens)
	}
}

func TestHelperPreviewDefinitiveErrorsDoNotRefetch(t *testing.T) {
	fsys := newFakeFS("/home/u")
	entry := remote.Entry{Path: "/home/u/broken.png", Name: "broken.png", Size: 123, ModTime: time.Unix(1, 0), Type: "file"}
	for _, tc := range []struct {
		status thumbhelper.Status
		want   error
	}{
		{thumbhelper.StatusCorrupt, preview.ErrInvalidImage},
		{thumbhelper.StatusTooLarge, preview.ErrImageTooLarge},
		{thumbhelper.StatusTooManyPixels, preview.ErrImageDimensions},
		{thumbhelper.StatusUnsupported, preview.ErrUnsupportedFormat},
	} {
		sess := &stubPreviewSession{caps: thumbhelper.CapImagePreview, res: thumbhelper.ImagePreviewResult{Status: tc.status}}
		a := &App{previewSlots: make(chan struct{}, previewTaskSlots)}
		_, err := a.runPreviewTaskWithHelper(context.Background(), &previewGate{}, 0, fsys, entry, preview.KindImage, sess, 1)
		if !errors.Is(err, tc.want) {
			t.Errorf("status %s err = %v, want %v", tc.status, err, tc.want)
		}
	}
	if opens := fsys.openCallSnapshot(); len(opens) != 0 {
		t.Fatalf("definitive helper errors fetched the original over SFTP: %v", opens)
	}
}

func TestHelperPreviewDegradesToSftpAndCarriesFatal(t *testing.T) {
	_, src := helperPreviewFixture(t)
	fsys := newFakeFS("/home/u")
	fsys.setFile("/home/u/pic.png", src)
	entry := remote.Entry{Path: "/home/u/pic.png", Name: "pic.png", Size: int64(len(src)), ModTime: time.Unix(1, 0), Type: "file"}
	sess := &stubPreviewSession{caps: thumbhelper.CapImagePreview, err: &thumbhelper.FatalError{Err: errors.New("companion disconnected")}}
	a := &App{previewSlots: make(chan struct{}, previewTaskSlots)}
	res, err := a.runPreviewTaskWithHelper(context.Background(), &previewGate{}, 0, fsys, entry, preview.KindImage, sess, 11)
	if err != nil {
		t.Fatalf("fallback preview: %v", err)
	}
	if res == nil || res.bitmap == nil || res.helperFatal == nil || res.helperEpoch != 11 {
		t.Fatalf("fallback result missing helper fatal info: %+v", res)
	}
	if opens := fsys.openCallSnapshot(); len(opens) != 1 {
		t.Fatalf("fallback SFTP opens = %v, want one", opens)
	}

	// A non-fatal helper error falls back cleanly without retiring the helper.
	sess = &stubPreviewSession{caps: thumbhelper.CapImagePreview, res: thumbhelper.ImagePreviewResult{Status: thumbhelper.StatusIOError}}
	fsys2 := newFakeFS("/home/u")
	fsys2.setFile("/home/u/pic.png", src)
	res, err = a.runPreviewTaskWithHelper(context.Background(), &previewGate{}, 0, fsys2, entry, preview.KindImage, sess, 12)
	if err != nil || res == nil || res.helperFatal != nil {
		t.Fatalf("non-fatal fallback = %+v, %v", res, err)
	}
	if opens := fsys2.openCallSnapshot(); len(opens) != 1 {
		t.Fatalf("fallback SFTP opens = %v, want one", opens)
	}
}
