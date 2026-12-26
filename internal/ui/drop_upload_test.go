package ui

import (
	"bytes"
	"context"
	"errors"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/egoist/mygo/transfer"
	mgo "github.com/egoist/mygo/ui"

	"linux-file-look/internal/app"
	"linux-file-look/internal/config"
	"linux-file-look/internal/remote"
)

// shellTestFS implements remote.UploadFS so drag-in uploads can be exercised
// through the real App state machine and UI.
var _ remote.UploadFS = (*shellTestFS)(nil)

func (f *shellTestFS) updateEntryLocked(p string, size int64) {
	parent := path.Dir(p)
	entries, ok := f.dirs[parent]
	if !ok {
		return
	}
	for i := range entries {
		if entries[i].Path == p {
			entries[i].Size = size
			return
		}
	}
	f.dirs[parent] = append(entries, remote.Entry{
		Path: p, Name: path.Base(p), Size: size, ModTime: time.Time{},
		Mode: 0o644, Type: "file",
	})
}

func (f *shellTestFS) removeEntryLocked(p string) {
	parent := path.Dir(p)
	entries, ok := f.dirs[parent]
	if !ok {
		return
	}
	out := entries[:0]
	for _, e := range entries {
		if e.Path != p {
			out = append(out, e)
		}
	}
	f.dirs[parent] = out
}

func (f *shellTestFS) ensureDirLocked(dir string) error {
	dir = path.Clean(dir)
	if dir == "/" {
		return nil
	}
	if _, isFile := f.files[dir]; isFile {
		return errors.New("path exists as file")
	}
	if _, ok := f.dirs[dir]; ok {
		return nil
	}
	parent := path.Dir(dir)
	if _, ok := f.dirs[parent]; !ok {
		if err := f.ensureDirLocked(parent); err != nil {
			return err
		}
	}
	f.dirs[dir] = []remote.Entry{}
	if parent != dir {
		f.dirs[parent] = append(f.dirs[parent], remote.Entry{
			Path: dir, Name: path.Base(dir), IsDir: true, Mode: fs.ModeDir | 0o755, Type: "dir",
		})
	}
	return nil
}

func (f *shellTestFS) MkdirAll(ctx context.Context, dir string) error {
	if err := ctx.Err(); err != nil {
		return remote.Wrap(remote.KindCanceled, "mkdir", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	cleaned := path.Clean(dir)
	cur := "/"
	for _, part := range strings.Split(strings.TrimPrefix(cleaned, "/"), "/") {
		if part == "" {
			continue
		}
		cur = path.Join(cur, part)
		if err := f.ensureDirLocked(cur); err != nil {
			return err
		}
	}
	return nil
}

type shellUploadWriter struct {
	fs     *shellTestFS
	ctx    context.Context
	path   string
	mu     sync.Mutex
	closed bool
}

func (w *shellUploadWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return 0, remote.Wrap(remote.KindCanceled, "write", os.ErrClosed)
	}
	if err := w.ctx.Err(); err != nil {
		return 0, remote.Wrap(remote.KindCanceled, "write", err)
	}
	w.fs.mu.Lock()
	hook := w.fs.uploadWriteHook
	w.fs.mu.Unlock()
	if hook != nil {
		n, err := hook(w.ctx, w.path, p)
		if err != nil {
			return n, err
		}
		if n > len(p) {
			n = len(p)
		}
		w.fs.mu.Lock()
		w.fs.files[w.path] = append(w.fs.files[w.path], p[:n]...)
		w.fs.updateEntryLocked(w.path, int64(len(w.fs.files[w.path])))
		w.fs.mu.Unlock()
		return n, nil
	}
	w.fs.mu.Lock()
	w.fs.files[w.path] = append(w.fs.files[w.path], p...)
	w.fs.updateEntryLocked(w.path, int64(len(w.fs.files[w.path])))
	w.fs.mu.Unlock()
	return len(p), nil
}

func (w *shellUploadWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.closed = true
	return nil
}

func (f *shellTestFS) Create(ctx context.Context, p string) (remote.Writer, error) {
	if err := ctx.Err(); err != nil {
		return nil, remote.Wrap(remote.KindCanceled, "create", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	cleaned := path.Clean(p)
	if _, isDir := f.dirs[cleaned]; isDir {
		return nil, remote.Wrap(remote.KindOther, "create", errors.New("is a directory"))
	}
	if _, ok := f.dirs[path.Dir(cleaned)]; !ok {
		return nil, remote.Wrap(remote.KindNotExist, "create", fs.ErrNotExist)
	}
	f.files[cleaned] = nil
	f.updateEntryLocked(cleaned, 0)
	return &shellUploadWriter{fs: f, ctx: ctx, path: cleaned}, nil
}

func (f *shellTestFS) Remove(ctx context.Context, p string) error {
	if err := ctx.Err(); err != nil {
		return remote.Wrap(remote.KindCanceled, "remove", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	cleaned := path.Clean(p)
	if _, ok := f.files[cleaned]; !ok {
		return remote.Wrap(remote.KindNotExist, "remove", fs.ErrNotExist)
	}
	delete(f.files, cleaned)
	f.removeEntryLocked(cleaned)
	return nil
}

func (f *shellTestFS) Rename(ctx context.Context, oldPath, newPath string) error {
	if err := ctx.Err(); err != nil {
		return remote.Wrap(remote.KindCanceled, "rename", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	oldClean, newClean := path.Clean(oldPath), path.Clean(newPath)
	data, ok := f.files[oldClean]
	if !ok {
		return remote.Wrap(remote.KindNotExist, "rename", fs.ErrNotExist)
	}
	if _, ok := f.dirs[path.Dir(newClean)]; !ok {
		return remote.Wrap(remote.KindNotExist, "rename", fs.ErrNotExist)
	}
	delete(f.files, oldClean)
	f.removeEntryLocked(oldClean)
	f.files[newClean] = data
	f.updateEntryLocked(newClean, int64(len(data)))
	return nil
}

func (f *shellTestFS) findEntryLocked(p string) (remote.Entry, bool) {
	for _, e := range f.dirs[path.Dir(p)] {
		if e.Path == p {
			return e, true
		}
	}
	return remote.Entry{}, false
}

// Lstat reports the uploaded target's entry without following a final
// symlink: a stored directory, a stored file (with its current size), or an
// entry such as the fixture's symlink stays visible to the upload pre-check.
func (f *shellTestFS) Lstat(ctx context.Context, p string) (remote.Entry, error) {
	if err := ctx.Err(); err != nil {
		return remote.Entry{}, remote.Wrap(remote.KindCanceled, "lstat", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	cleaned := path.Clean(p)
	if cleaned == "/" {
		return remote.Entry{Path: "/", Name: "/", IsDir: true, Mode: fs.ModeDir | 0o755, Type: "dir"}, nil
	}
	_, isDir := f.dirs[cleaned]
	if isDir {
		if e, ok := f.findEntryLocked(cleaned); ok {
			return e, nil
		}
		return remote.Entry{Path: cleaned, Name: path.Base(cleaned), IsDir: true, Mode: fs.ModeDir | 0o755, Type: "dir"}, nil
	}
	if e, ok := f.findEntryLocked(cleaned); ok {
		if data, isFile := f.files[cleaned]; isFile {
			e.Size = int64(len(data))
		}
		return e, nil
	}
	if data, ok := f.files[cleaned]; ok {
		return remote.Entry{Path: cleaned, Name: path.Base(cleaned), Size: int64(len(data)), Mode: 0o644, Type: "file"}, nil
	}
	return remote.Entry{}, remote.Wrap(remote.KindNotExist, "lstat", fs.ErrNotExist)
}

// RenameNoReplace renames a regular file only when newPath does not exist.
func (f *shellTestFS) RenameNoReplace(ctx context.Context, oldPath, newPath string) error {
	if err := ctx.Err(); err != nil {
		return remote.Wrap(remote.KindCanceled, "rename", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	oldClean, newClean := path.Clean(oldPath), path.Clean(newPath)
	if _, ok := f.files[oldClean]; !ok {
		return remote.Wrap(remote.KindNotExist, "rename", fs.ErrNotExist)
	}
	if _, ok := f.dirs[path.Dir(newClean)]; !ok {
		return remote.Wrap(remote.KindNotExist, "rename", fs.ErrNotExist)
	}
	if _, ok := f.files[newClean]; ok {
		return remote.Wrap(remote.KindOther, "rename", fs.ErrExist)
	}
	if _, ok := f.dirs[newClean]; ok {
		return remote.Wrap(remote.KindOther, "rename", fs.ErrExist)
	}
	if _, ok := f.findEntryLocked(newClean); ok {
		return remote.Wrap(remote.KindOther, "rename", fs.ErrExist)
	}
	data := f.files[oldClean]
	delete(f.files, oldClean)
	f.removeEntryLocked(oldClean)
	f.files[newClean] = data
	f.updateEntryLocked(newClean, int64(len(data)))
	return nil
}

// Replace atomically replaces an existing regular file (or creates newPath
// when absent); a directory or symlink target is refused and both paths are
// left untouched.
func (f *shellTestFS) Replace(ctx context.Context, oldPath, newPath string) error {
	if err := ctx.Err(); err != nil {
		return remote.Wrap(remote.KindCanceled, "rename", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	oldClean, newClean := path.Clean(oldPath), path.Clean(newPath)
	if _, ok := f.files[oldClean]; !ok {
		return remote.Wrap(remote.KindNotExist, "rename", fs.ErrNotExist)
	}
	if _, ok := f.dirs[path.Dir(newClean)]; !ok {
		return remote.Wrap(remote.KindNotExist, "rename", fs.ErrNotExist)
	}
	if _, ok := f.dirs[newClean]; ok {
		return remote.Wrap(remote.KindOther, "rename", errors.New("is a directory"))
	}
	if e, ok := f.findEntryLocked(newClean); ok {
		if _, isFile := f.files[newClean]; !isFile || e.IsSymlink || e.IsDir {
			return remote.Wrap(remote.KindOther, "rename", errors.New("target is not a regular file"))
		}
	}
	data := f.files[oldClean]
	delete(f.files, oldClean)
	f.removeEntryLocked(oldClean)
	f.files[newClean] = data
	f.updateEntryLocked(newClean, int64(len(data)))
	return nil
}

func (f *shellTestFS) uploadFile(p string) ([]byte, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	data, ok := f.files[path.Clean(p)]
	return append([]byte(nil), data...), ok
}

func (f *shellTestFS) tempUploadPaths() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for p := range f.files {
		if strings.Contains(path.Base(p), ".lfl-upload-") {
			out = append(out, p)
		}
	}
	return out
}

func (f *shellTestFS) addFile(p string, data []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cleaned := path.Clean(p)
	f.files[cleaned] = append([]byte(nil), data...)
	f.dirs[path.Dir(cleaned)] = append(f.dirs[path.Dir(cleaned)], remote.Entry{
		Path: cleaned, Name: path.Base(cleaned), Size: int64(len(data)),
		ModTime: time.Date(2026, 12, 20, 10, 30, 0, 0, time.UTC), Mode: 0o644, Type: "file",
	})
}

func writeDropFile(t *testing.T, p string, data []byte) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatalf("write %q: %v", p, err)
	}
	return p
}

func TestShellDropFilesUploadsToCurrentDirectory(t *testing.T) {
	fs := shellTestNewFS()
	h := shellTestMount(t, fs, config.Default(), 1280, 800)
	tt := h.tt
	h.connect("h.example", "u", 22)

	local := t.TempDir()
	fileA := writeDropFile(t, filepath.Join(local, "notes.txt"), []byte("dropped notes"))
	writeDropFile(t, filepath.Join(local, "docs", "inner.txt"), []byte("inner"))
	fileData, err := transfer.FileData(fileA)
	if err != nil {
		t.Fatalf("FileData: %v", err)
	}
	center := mgo.Point{X: 640, Y: 360}

	// Dragging files over the window highlights the upload target.
	if !tt.DragData(center, fileData, transfer.Copy) {
		t.Fatal("window did not accept file data drag")
	}
	tt.Frame()
	if !tt.HasText("松开以上传到当前目录") {
		t.Errorf("drop overlay missing while dragging files; texts: %q", tt.Texts())
	}
	if !tt.HasText("/home/u") {
		t.Errorf("drop overlay should name the destination directory; texts: %q", tt.Texts())
	}
	if r, ok := tt.Find("松开以上传到当前目录"); !ok || r.W <= 0 || r.H <= 0 {
		t.Errorf("drop overlay hint has no visible box: %+v ok=%v", r, ok)
	} else {
		shellTestCheckInside(t, r, 1280, 800, "drop overlay hint")
	}
	tt.DragDataOut()
	tt.Frame()
	if tt.HasText("松开以上传到当前目录") {
		t.Errorf("drop overlay should disappear after leaving; texts: %q", tt.Texts())
	}

	// Drop a file and a folder: both land in /home/u and the tab refreshes.
	if op := tt.DropData(center, fileData, transfer.Copy); op != transfer.Copy {
		t.Fatalf("DropData operation = %v, want Copy", op)
	}
	if tt.HasText("松开以上传到当前目录") {
		t.Errorf("drop overlay should disappear after drop")
	}
	h.waitFor("dropped file uploaded and tab refreshed", func() bool {
		if h.a.Upload.Peek() != nil {
			return false
		}
		if got, ok := fs.uploadFile("/home/u/notes.txt"); !ok || string(got) != "dropped notes" {
			return false
		}
		return h.a.NavPhase.Peek() == app.NavReady && tt.HasExactText("notes.txt")
	})
	if temps := fs.tempUploadPaths(); len(temps) != 0 {
		t.Errorf("temporary upload files left behind: %v", temps)
	}
	if n := h.a.Notice.Peek(); n == nil || n.Kind != app.NoticeSuccess || n.Title != "上传完成" {
		t.Errorf("upload notice = %#v", n)
	}

	// The legacy file-drop path (OnFileDrop) works too, including folders.
	if !tt.DropFiles(center, filepath.Join(local, "docs")) {
		t.Fatal("window did not accept dropped files")
	}
	h.waitFor("dropped folder uploaded", func() bool {
		if h.a.Upload.Peek() != nil {
			return false
		}
		got, ok := fs.uploadFile("/home/u/docs/inner.txt")
		return ok && string(got) == "inner" && h.a.NavPhase.Peek() == app.NavReady
	})
	if tt.HasText("松开以上传到当前目录") {
		t.Errorf("drop overlay should be gone after legacy drop")
	}
	shellTestCheckDiagnostics(t, tt)
}

func TestShellDropIgnoresOwnStagedDragCopies(t *testing.T) {
	withDragTestHooks(t)
	leftMouseButtonDown = func() bool { return true }
	fs := shellTestNewFS()
	h := shellTestMount(t, fs, config.Default(), 1280, 800)
	tt := h.tt
	h.connect("h.example", "u", 22)

	var staged []string
	var copyDone int
	var entry remote.Entry
	for _, e := range h.a.Entries.Peek() {
		if e.Name == "app.log" {
			entry = e
			break
		}
	}
	if entry.Path == "" {
		t.Fatal("app.log entry missing")
	}
	if err := h.a.StartCopyFiles([]remote.Entry{entry}, func(files []app.DragOutFile, err error) {
		if err != nil {
			t.Errorf("StartCopyFiles: %v", err)
		}
		staged = dragOutPaths(files)
		copyDone++
	}); err != nil {
		t.Fatalf("StartCopyFiles: %v", err)
	}
	h.waitFor("staged copy ready", func() bool { return copyDone == 1 })
	if len(staged) != 1 {
		t.Fatalf("expected 1 staged path, got %v", staged)
	}

	// Dropping the app's own staged copy back onto its window is ignored.
	data, err := transfer.FileData(staged...)
	if err != nil {
		t.Fatalf("FileData: %v", err)
	}
	center := mgo.Point{X: 640, Y: 360}
	if op := tt.DropData(center, data, transfer.Copy); op != transfer.Copy {
		t.Fatalf("drop of staged copy operation = %v", op)
	}
	tt.Frame()
	if h.a.Upload.Peek() != nil {
		t.Fatalf("own staged drag copy started an upload: %#v", h.a.Upload.Peek())
	}
	if len(fs.tempUploadPaths()) != 0 {
		t.Errorf("own staged drop wrote remote temp files: %v", fs.tempUploadPaths())
	}
}

func TestShellUploadConflictDialogOverwriteAndCancel(t *testing.T) {
	fs := shellTestNewFS()
	h := shellTestMount(t, fs, config.Default(), 1280, 800)
	tt := h.tt
	h.connect("h.example", "u", 22)
	center := mgo.Point{X: 640, Y: 360}

	local := t.TempDir()
	localFile := writeDropFile(t, filepath.Join(local, "app.log"), []byte("replaced log\n"))
	data, err := transfer.FileData(localFile)
	if err != nil {
		t.Fatalf("FileData: %v", err)
	}
	if op := tt.DropData(center, data, transfer.Copy); op != transfer.Copy {
		t.Fatalf("DropData operation = %v", op)
	}
	h.waitFor("conflict dialog shown", func() bool {
		tt.Frame()
		return tt.HasText("覆盖远端文件？")
	})
	if !tt.HasText("app.log") {
		t.Errorf("dialog should list the conflicting name; texts: %q", tt.Texts())
	}
	if got, _ := fs.uploadFile("/home/u/app.log"); string(got) != "hello log\nsecond line\n" {
		t.Fatalf("remote file changed before confirmation: %q", got)
	}
	if err := tt.Click("覆盖并上传"); err != nil {
		t.Fatalf("click 覆盖并上传: %v", err)
	}
	h.waitFor("overwrite upload finished and refreshed", func() bool {
		if h.a.Upload.Peek() != nil {
			return false
		}
		got, ok := fs.uploadFile("/home/u/app.log")
		return ok && string(got) == "replaced log\n" && h.a.NavPhase.Peek() == app.NavReady
	})
	if n := h.a.Notice.Peek(); n == nil || n.Kind != app.NoticeSuccess || n.Title != "上传完成" {
		t.Errorf("notice after overwrite = %#v", n)
	}

	// Dropping again and choosing 取消 leaves the remote file alone.
	writeDropFile(t, localFile, []byte("should not land\n"))
	if op := tt.DropData(center, data, transfer.Copy); op != transfer.Copy {
		t.Fatalf("second DropData operation = %v", op)
	}
	h.waitFor("second conflict dialog shown", func() bool {
		tt.Frame()
		return tt.HasText("覆盖远端文件？")
	})
	if err := tt.Click("取消"); err != nil {
		t.Fatalf("click 取消: %v", err)
	}
	h.waitFor("declined upload finished", func() bool {
		tt.Frame()
		return h.a.Upload.Peek() == nil && h.a.UploadPrompt.Peek() == nil && !tt.HasText("覆盖远端文件？")
	})
	if got, _ := fs.uploadFile("/home/u/app.log"); string(got) != "replaced log\n" {
		t.Fatalf("declined upload changed remote file: %q", got)
	}
	if n := h.a.Notice.Peek(); n == nil || n.Kind != app.NoticeInfo || n.Title != "上传已取消" {
		t.Errorf("notice after decline = %#v", n)
	}
	if temps := fs.tempUploadPaths(); len(temps) != 0 {
		t.Errorf("declined upload left temp files: %v", temps)
	}
	shellTestCheckDiagnostics(t, tt)
}

func TestShellStatusBarUploadAndCancel(t *testing.T) {
	fs := shellTestNewFS()
	h := shellTestMount(t, fs, config.Default(), 900, 560)
	tt := h.tt
	h.connect("h.example", "u", 22)
	if tt.HasText("上传进度") || tt.HasExactText("取消上传") {
		t.Errorf("upload controls must be hidden while idle; texts: %q", tt.Texts())
	}

	local := t.TempDir()
	payload := bytes.Repeat([]byte("U"), 256<<10)
	localFile := writeDropFile(t, filepath.Join(local, "big.bin"), payload)
	data, err := transfer.FileData(localFile)
	if err != nil {
		t.Fatalf("FileData: %v", err)
	}
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	defer func() {
		select {
		case <-release:
		default:
			close(release)
		}
	}()
	fs.mu.Lock()
	fs.uploadWriteHook = func(ctx context.Context, p string, b []byte) (int, error) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-ctx.Done()
		<-release
		return 0, remote.Wrap(remote.KindCanceled, "write", ctx.Err())
	}
	fs.mu.Unlock()
	if op := tt.DropData(mgo.Point{X: 450, Y: 280}, data, transfer.Copy); op != transfer.Copy {
		t.Fatalf("DropData operation = %v", op)
	}
	h.waitFor("upload progress visible", func() bool {
		tt.Frame()
		return tt.HasExactText("big.bin") && tt.HasExactText("取消上传")
	})
	if _, ok := tt.AccessByRole(mgo.RoleProgress, "上传进度"); !ok {
		t.Fatalf("upload progress bar not accessible; access: %s", shellTestAccessSummary(tt))
	}
	if info := shellTestButton(t, tt, "取消上传"); info.Disabled {
		t.Errorf("取消上传 should be enabled during an upload")
	}
	if err := tt.Click("取消上传"); err != nil {
		t.Fatalf("click 取消上传: %v", err)
	}
	tt.Frame()
	if u := h.a.Upload.Peek(); u == nil || !u.Canceling {
		t.Fatalf("Upload state after cancel = %#v", u)
	}
	if !tt.HasExactText("取消中…") {
		t.Errorf("upload cancel button should read 取消中…; texts: %q", tt.Texts())
	}
	if info := shellTestButton(t, tt, "取消中…"); !info.Disabled {
		t.Errorf("取消中… must be disabled")
	}
	close(release)
	h.waitFor("canceled upload finished", func() bool {
		tt.Frame()
		return h.a.Upload.Peek() == nil
	})
	if n := h.a.Notice.Peek(); n == nil || n.Kind != app.NoticeInfo || n.Title != "上传已取消" {
		t.Errorf("notice after cancel = %#v", n)
	}
	if temps := fs.tempUploadPaths(); len(temps) != 0 {
		t.Errorf("canceled upload left temp files: %v", temps)
	}
	if _, ok := fs.uploadFile("/home/u/big.bin"); ok {
		t.Errorf("canceled upload created the target file")
	}
	if !slices.Equal(h.a.Selected.PeekKeys(), []string(nil)) && len(h.a.Selected.PeekKeys()) != 0 {
		t.Errorf("unexpected selection: %v", h.a.Selected.PeekKeys())
	}
	shellTestCheckDiagnostics(t, tt)
}

func TestShellUploadConflictDialogDisplaysSymlinkLabel(t *testing.T) {
	fs := shellTestNewFS()
	h := shellTestMount(t, fs, config.Default(), 1280, 800)
	tt := h.tt
	h.connect("h.example", "u", 22)

	local := t.TempDir()
	folder := filepath.Join(local, "link")
	writeDropFile(t, filepath.Join(folder, "child.txt"), []byte("child"))
	if !tt.DropFiles(mgo.Point{X: 640, Y: 360}, folder) {
		t.Fatal("window did not accept dropped folder")
	}
	h.waitFor("symlink conflict dialog shown", func() bool {
		tt.Frame()
		return tt.HasText("覆盖远端文件？")
	})
	if !tt.HasText("符号链接") {
		t.Errorf("symlink conflict dialog missing 符号链接 label; texts: %q", tt.Texts())
	}
	if err := tt.Click("取消"); err != nil {
		t.Fatalf("click 取消: %v", err)
	}
	h.waitFor("declined symlink upload finished", func() bool {
		tt.Frame()
		return h.a.Upload.Peek() == nil && h.a.UploadPrompt.Peek() == nil
	})
	shellTestCheckDiagnostics(t, tt)
}
