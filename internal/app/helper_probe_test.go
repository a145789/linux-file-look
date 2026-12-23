package app

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"linux-file-look/internal/preview"
	"linux-file-look/internal/remote"
	"linux-file-look/internal/thumbhelper"
)

type stubProbeSession struct {
	caps  uint32
	got   thumbhelper.ProbeReadRequest
	res   thumbhelper.ProbeReadResult
	err   error
	calls int
}

func (s *stubProbeSession) Thumbnail(context.Context, thumbhelper.Request) (thumbhelper.Result, error) {
	return thumbhelper.Result{}, errors.New("not used")
}
func (s *stubProbeSession) CacheStats(context.Context) (thumbhelper.CacheStats, error) {
	return thumbhelper.CacheStats{}, errors.New("not used")
}
func (s *stubProbeSession) ClearCache(context.Context) (thumbhelper.ClearResult, error) {
	return thumbhelper.ClearResult{}, errors.New("not used")
}
func (s *stubProbeSession) RemoteVersion() string { return "1.0.0" }
func (s *stubProbeSession) RemoteBuildID() string { return "stub" }
func (s *stubProbeSession) Close() error          { return nil }
func (s *stubProbeSession) Capabilities() uint32  { return s.caps }
func (s *stubProbeSession) ProbeRead(ctx context.Context, req thumbhelper.ProbeReadRequest) (thumbhelper.ProbeReadResult, error) {
	s.calls++
	s.got = req
	if s.err != nil {
		return thumbhelper.ProbeReadResult{}, s.err
	}
	return s.res, ctx.Err()
}

func TestPreviewTaskUsesHelperProbeWithoutSftpOpen(t *testing.T) {
	raw := []byte("# 标题\n\n正文正文\n")
	sess := &stubProbeSession{
		caps: thumbhelper.CapProbeRead,
		res: thumbhelper.ProbeReadResult{
			Status: thumbhelper.StatusOK, FileSize: 300 << 10, BytesRead: int64(len(raw)),
			Raw: raw, Truncated: false,
		},
	}
	fsys := newFakeFS("/home/u")
	entry := remote.Entry{Path: "/home/u/doc.md", Name: "doc.md", Size: 300 << 10, ModTime: time.Unix(1700000000, 0), Type: "file"}
	a := &App{previewSlots: make(chan struct{}, previewTaskSlots)}
	res, err := a.runPreviewTaskWithHelper(context.Background(), &previewGate{}, 0, fsys, entry, preview.KindText, sess, 4)
	if err != nil {
		t.Fatalf("runPreviewTaskWithHelper: %v", err)
	}
	if res == nil || res.text.Text != string(raw) || res.text.Truncated || res.text.BytesRead != int64(len(raw)) || res.markdown == nil {
		t.Fatalf("unexpected helper probe result: %+v", res)
	}
	if sess.calls != 1 || sess.got.Path != entry.Path || sess.got.Size != uint64(entry.Size) ||
		sess.got.ModTimeSecs != 1700000000 || !sess.got.AllowCompression {
		t.Fatalf("helper probe request = calls %d %+v", sess.calls, sess.got)
	}
	if opens := fsys.openCallSnapshot(); len(opens) != 0 {
		t.Fatalf("helper probe success opened SFTP file: %v", opens)
	}
}

func TestHelperProbeBinaryEmptyAndUTFCleanup(t *testing.T) {
	fsys := newFakeFS("/home/u")
	a := &App{previewSlots: make(chan struct{}, previewTaskSlots)}
	binaryEntry := remote.Entry{Path: "/home/u/video.ts", Name: "video.ts", Size: 2000, ModTime: time.Unix(2, 0), Type: "file"}
	sess := &stubProbeSession{
		caps: thumbhelper.CapProbeRead,
		res:  thumbhelper.ProbeReadResult{Status: thumbhelper.StatusOK, Binary: true, FileSize: 2000, BytesRead: 64},
	}
	res, err := a.runPreviewTaskWithHelper(context.Background(), &previewGate{}, 0, fsys, binaryEntry, preview.KindText, sess, 1)
	if err != nil || res == nil || !res.text.Binary || len(res.text.Text) != 0 {
		t.Fatalf("binary .ts helper result = %+v, %v", res, err)
	}
	if len(fsys.openCallSnapshot()) != 0 {
		t.Fatal("binary helper probe fell back to SFTP")
	}

	emptyEntry := remote.Entry{Path: "/home/u/empty.txt", Name: "empty.txt", Size: 0, ModTime: time.Unix(3, 0), Type: "file"}
	sess = &stubProbeSession{caps: thumbhelper.CapProbeRead, res: thumbhelper.ProbeReadResult{Status: thumbhelper.StatusOK}}
	res, err = a.runPreviewTaskWithHelper(context.Background(), &previewGate{}, 0, fsys, emptyEntry, preview.KindText, sess, 1)
	if err != nil || res == nil || !res.text.Empty || res.text.Text != "" {
		t.Fatalf("empty helper result = %+v, %v", res, err)
	}

	raw := []byte{'a', 0xff, 'b'}
	badEntry := remote.Entry{Path: "/home/u/bad.txt", Name: "bad.txt", Size: 3, ModTime: time.Unix(4, 0), Type: "file"}
	sess = &stubProbeSession{caps: thumbhelper.CapProbeRead, res: thumbhelper.ProbeReadResult{Status: thumbhelper.StatusOK, FileSize: 3, BytesRead: 3, Raw: raw}}
	res, err = a.runPreviewTaskWithHelper(context.Background(), &previewGate{}, 0, fsys, badEntry, preview.KindText, sess, 1)
	if err != nil || res == nil || !strings.Contains(res.text.Text, "\uFFFD") || res.text.BytesRead != 3 {
		t.Fatalf("UTF-8 repair result = %+v, %v", res, err)
	}
}

func TestHelperProbeFallbackAndFatalPropagation(t *testing.T) {
	raw := []byte("fallback text\n")
	fsys := newFakeFS("/home/u")
	fsys.setFile("/home/u/note.txt", raw)
	entry := remote.Entry{Path: "/home/u/note.txt", Name: "note.txt", Size: int64(len(raw)), ModTime: time.Unix(1, 0), Type: "file"}
	a := &App{previewSlots: make(chan struct{}, previewTaskSlots)}

	sess := &stubProbeSession{caps: thumbhelper.CapProbeRead, err: &thumbhelper.FatalError{Err: errors.New("helper died")}}
	res, err := a.runPreviewTaskWithHelper(context.Background(), &previewGate{}, 0, fsys, entry, preview.KindText, sess, 9)
	if err != nil || res == nil || res.text.Text != string(raw) || res.helperFatal == nil || res.helperEpoch != 9 {
		t.Fatalf("fatal fallback result = %+v, %v", res, err)
	}
	if len(fsys.openCallSnapshot()) != 1 {
		t.Fatalf("fatal fallback SFTP opens = %v", fsys.openCallSnapshot())
	}

	fsys2 := newFakeFS("/home/u")
	fsys2.setFile("/home/u/note.txt", raw)
	sess = &stubProbeSession{caps: thumbhelper.CapProbeRead, res: thumbhelper.ProbeReadResult{Status: thumbhelper.StatusTimeout}}
	res, err = a.runPreviewTaskWithHelper(context.Background(), &previewGate{}, 0, fsys2, entry, preview.KindText, sess, 10)
	if err != nil || res == nil || res.text.Text != string(raw) || res.helperFatal != nil {
		t.Fatalf("timeout fallback result = %+v, %v", res, err)
	}
	if len(fsys2.openCallSnapshot()) != 1 {
		t.Fatalf("timeout fallback SFTP opens = %v", fsys2.openCallSnapshot())
	}
}
