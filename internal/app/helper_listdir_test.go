package app

import (
	"context"
	"errors"
	"io/fs"
	"testing"
	"time"

	"linux-file-look/internal/remote"
	"linux-file-look/internal/thumbhelper"
)

type stubListSession struct {
	caps uint32
	res  thumbhelper.ListDirResult
	err  error
	got  string
}

func (s *stubListSession) Thumbnail(context.Context, thumbhelper.Request) (thumbhelper.Result, error) {
	return thumbhelper.Result{}, errors.New("not used")
}
func (s *stubListSession) CacheStats(context.Context) (thumbhelper.CacheStats, error) {
	return thumbhelper.CacheStats{}, errors.New("not used")
}
func (s *stubListSession) ClearCache(context.Context) (thumbhelper.ClearResult, error) {
	return thumbhelper.ClearResult{}, errors.New("not used")
}
func (s *stubListSession) RemoteVersion() string { return "1.0.0" }
func (s *stubListSession) RemoteBuildID() string { return "stub" }
func (s *stubListSession) Close() error          { return nil }
func (s *stubListSession) Capabilities() uint32  { return s.caps }
func (s *stubListSession) ListDir(ctx context.Context, path string) (thumbhelper.ListDirResult, error) {
	s.got = path
	if s.err != nil {
		return thumbhelper.ListDirResult{}, s.err
	}
	return s.res, ctx.Err()
}

func TestListEntriesUsesHelperAndMapsEntries(t *testing.T) {
	fsys := newFakeFS("/home/u")
	fsys.setListError("/home/u/big", errors.New("SFTP must not be used"))
	sess := &stubListSession{
		caps: thumbhelper.CapListDir,
		res: thumbhelper.ListDirResult{Status: thumbhelper.StatusOK, Entries: []thumbhelper.DirEntry{
			{Name: "z.txt", Kind: thumbhelper.DirKindFile, Size: 5, MtimeSecs: 4, Mode: 0o644},
			{Name: "adir", Kind: thumbhelper.DirKindDir, Size: 4096, MtimeSecs: 3, Mode: 0o755},
			{Name: "alink", Kind: thumbhelper.DirKindSymlink, Size: 4, MtimeSecs: 2, Mode: 0o777},
			{Name: "fifo", Kind: thumbhelper.DirKindOther, Size: 0, MtimeSecs: 1, Mode: 0o600},
		}},
	}
	a := &App{}
	entries, err := a.listEntries(context.Background(), fsys, "/home/u/big", sess, 1)
	if err != nil {
		t.Fatalf("listEntries helper: %v", err)
	}
	if len(entries) != 4 || entries[0].Name != "adir" || entries[1].Name != "alink" ||
		entries[2].Name != "fifo" || entries[3].Name != "z.txt" {
		t.Fatalf("helper entries not sorted/mapped: %+v", entries)
	}
	if !entries[0].IsDir || entries[0].Type != "dir" || entries[0].Mode&fs.ModeDir == 0 ||
		!entries[1].IsSymlink || entries[1].Type != "symlink" ||
		entries[2].Type != "other" || entries[3].Type != "file" ||
		entries[3].Path != "/home/u/big/z.txt" || entries[3].ModTime.Unix() != 4 {
		t.Fatalf("mapped entry fields = %+v", entries)
	}
	if lists := fsys.listCallSnapshot(); len(lists) != 0 {
		t.Fatalf("helper ListDir success also called SFTP List: %v", lists)
	}
	if sess.got != "/home/u/big" {
		t.Fatalf("helper requested %q", sess.got)
	}
}

func TestListEntriesFallsBackAndFatalOnlyRetiresHelper(t *testing.T) {
	home := "/home/u"
	mod := time.Unix(100, 0)
	fsys := newFakeFS(home)
	fsys.setDir(home, dirEntry(home+"/d", mod))
	fsys.setDir(home+"/d", fileEntry(home+"/d/a.txt", []byte("a"), mod))
	env := newTestEnv(t, fsys)
	env.connectOK()

	sess := &stubListSession{caps: thumbhelper.CapListDir, res: thumbhelper.ListDirResult{Status: thumbhelper.StatusIOError}}
	entries, err := env.app.listEntries(context.Background(), fsys, home+"/d", sess, 1)
	if err != nil || len(entries) != 1 || entries[0].Name != "a.txt" {
		t.Fatalf("status fallback entries=%+v err=%v", entries, err)
	}

	sess = &stubListSession{caps: thumbhelper.CapListDir, err: &thumbhelper.FatalError{Err: errors.New("helper connection lost")}}
	installStubStreamSession(env, &stubStreamSession{caps: 0})
	env.app.thumbSession = sess
	entries, err = env.app.listEntries(context.Background(), fsys, home+"/d", sess, env.app.thumbEpoch)
	if err != nil || len(entries) != 1 {
		t.Fatalf("fatal fallback entries=%+v err=%v", entries, err)
	}
	env.pumpUntil("fatal helper retired after ListDir fallback", func() bool { return !env.app.thumbActive })
	if env.app.Phase.Peek() != PhaseConnected {
		t.Fatalf("main session disconnected after helper ListDir fatal: %v", env.app.Phase.Peek())
	}
}

var _ remote.FS = (*fakeFS)(nil)
