package app

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"strings"
	"sync"
	"time"

	"linux-file-look/internal/remote"
	"linux-file-look/internal/remote/sftpfs"
)

// fakeFS implements remote.UploadFS for app tests. Uploads mutate the same
// in-memory tree that List/Stat/Open read, so refreshed tabs see new files.
var _ remote.UploadFS = (*fakeFS)(nil)

func (f *fakeFS) updateEntryLocked(p string, size int64) {
	parent := path.Dir(p)
	entries, ok := f.dirs[parent]
	if !ok {
		return
	}
	for i := range entries {
		if entries[i].Path == p {
			entries[i].Size = size
			entries[i].ModTime = time.Time{}
			return
		}
	}
	f.dirs[parent] = append(entries, fileEntryWithSize(p, size, time.Time{}))
}

func (f *fakeFS) removeEntryLocked(p string) {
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

func (f *fakeFS) ensureDirLocked(dir string) error {
	dir = path.Clean(dir)
	if !strings.HasPrefix(dir, "/") {
		return errors.New("fakeFS: relative upload path")
	}
	if dir == "/" {
		return nil
	}
	if _, isFile := f.files[dir]; isFile {
		return errors.New("fakeFS: path exists as file")
	}
	if _, ok := f.dirs[dir]; ok {
		return nil
	}
	parent := path.Dir(dir)
	if parent != dir {
		if _, ok := f.dirs[parent]; !ok {
			if err := f.ensureDirLocked(parent); err != nil {
				return err
			}
		}
	}
	f.dirs[dir] = []remote.Entry{}
	if parent != dir {
		f.dirs[parent] = append(f.dirs[parent], dirEntry(dir, time.Time{}))
	}
	return nil
}

func (f *fakeFS) MkdirAll(ctx context.Context, dir string) error {
	if err := ctx.Err(); err != nil {
		return remote.Wrap(remote.KindCanceled, "mkdir", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.mkdirCalls = append(f.mkdirCalls, dir)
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

type fakeUploadWriter struct {
	fs     *fakeFS
	ctx    context.Context
	path   string
	mu     sync.Mutex
	closed bool
}

func (w *fakeUploadWriter) Write(p []byte) (int, error) {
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

func (w *fakeUploadWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.closed = true
	return nil
}

func (f *fakeFS) Create(ctx context.Context, p string) (remote.Writer, error) {
	if err := ctx.Err(); err != nil {
		return nil, remote.Wrap(remote.KindCanceled, "create", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.createCalls = append(f.createCalls, p)
	cleaned := path.Clean(p)
	if _, isDir := f.dirs[cleaned]; isDir {
		return nil, remote.Wrap(remote.KindOther, "create", errors.New("is a directory"))
	}
	parent := path.Dir(cleaned)
	if _, ok := f.dirs[parent]; !ok {
		return nil, remote.Wrap(remote.KindNotExist, "create", fs.ErrNotExist)
	}
	f.files[cleaned] = nil
	f.updateEntryLocked(cleaned, 0)
	return &fakeUploadWriter{fs: f, ctx: ctx, path: cleaned}, nil
}

func (f *fakeFS) Remove(ctx context.Context, p string) error {
	if err := ctx.Err(); err != nil {
		return remote.Wrap(remote.KindCanceled, "remove", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removeCalls = append(f.removeCalls, p)
	cleaned := path.Clean(p)
	if _, ok := f.files[cleaned]; !ok {
		if _, isDir := f.dirs[cleaned]; isDir {
			return remote.Wrap(remote.KindPermission, "remove", errors.New("is a directory"))
		}
		return remote.Wrap(remote.KindNotExist, "remove", fs.ErrNotExist)
	}
	delete(f.files, cleaned)
	f.removeEntryLocked(cleaned)
	return nil
}

func (f *fakeFS) Lstat(ctx context.Context, p string) (remote.Entry, error) {
	if err := ctx.Err(); err != nil {
		return remote.Entry{}, remote.Wrap(remote.KindCanceled, "lstat", err)
	}
	f.mu.Lock()
	if entry, ok := f.stats[p]; ok {
		f.mu.Unlock()
		return entry, nil
	}
	statErr := f.statErrs[p]
	_, hasDir := f.dirs[p]
	data, hasFile := f.files[p]
	f.mu.Unlock()
	if statErr != nil {
		return remote.Entry{}, statErr
	}
	if hasDir {
		return dirEntry(p, time.Time{}), nil
	}
	if hasFile {
		return fileEntry(p, data, time.Time{}), nil
	}
	return remote.Entry{}, remote.Wrap(remote.KindNotExist, "lstat", fs.ErrNotExist)
}

func (f *fakeFS) RenameNoReplace(ctx context.Context, oldPath, newPath string) error {
	if err := ctx.Err(); err != nil {
		return remote.Wrap(remote.KindCanceled, "rename", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.renameCalls = append(f.renameCalls, [2]string{oldPath, newPath})
	oldClean, newClean := path.Clean(oldPath), path.Clean(newPath)
	data, ok := f.files[oldClean]
	if !ok {
		return remote.Wrap(remote.KindNotExist, "rename", fs.ErrNotExist)
	}
	if _, isDir := f.dirs[newClean]; isDir {
		return remote.Wrap(remote.KindOther, "rename", errors.New("target is a directory"))
	}
	if _, exists := f.files[newClean]; exists {
		return remote.Wrap(remote.KindOther, "rename", fs.ErrExist)
	}
	if _, exists := f.stats[newClean]; exists {
		return remote.Wrap(remote.KindOther, "rename", fs.ErrExist)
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

func (f *fakeFS) Replace(ctx context.Context, oldPath, newPath string) error {
	if err := ctx.Err(); err != nil {
		return remote.Wrap(remote.KindCanceled, "replace", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.renameCalls = append(f.renameCalls, [2]string{oldPath, newPath})
	oldClean, newClean := path.Clean(oldPath), path.Clean(newPath)
	data, ok := f.files[oldClean]
	if !ok {
		return remote.Wrap(remote.KindNotExist, "replace", fs.ErrNotExist)
	}
	if _, isDir := f.dirs[newClean]; isDir {
		return remote.Wrap(remote.KindOther, "replace", errors.New("target is a directory"))
	}
	if _, ok := f.dirs[path.Dir(newClean)]; !ok {
		return remote.Wrap(remote.KindNotExist, "replace", fs.ErrNotExist)
	}
	delete(f.files, oldClean)
	f.removeEntryLocked(oldClean)
	delete(f.stats, newClean)
	f.files[newClean] = data
	f.updateEntryLocked(newClean, int64(len(data)))
	return nil
}

func (f *fakeFS) Rename(ctx context.Context, oldPath, newPath string) error {
	if err := ctx.Err(); err != nil {
		return remote.Wrap(remote.KindCanceled, "rename", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.renameCalls = append(f.renameCalls, [2]string{oldPath, newPath})
	oldClean, newClean := path.Clean(oldPath), path.Clean(newPath)
	data, ok := f.files[oldClean]
	if !ok {
		return remote.Wrap(remote.KindNotExist, "rename", fs.ErrNotExist)
	}
	if _, isDir := f.dirs[newClean]; isDir {
		return remote.Wrap(remote.KindOther, "rename", errors.New("target is a directory"))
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

func (f *fakeFS) uploadSnapshot() (mkdirs, creates, removes []string, renames [][2]string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.mkdirCalls...),
		append([]string(nil), f.createCalls...),
		append([]string(nil), f.removeCalls...),
		append([][2]string(nil), f.renameCalls...)
}

func (f *fakeFS) fileContent(p string) ([]byte, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	data, ok := f.files[p]
	return append([]byte(nil), data...), ok
}

func (f *fakeFS) dirEntryNames(dir string) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, e := range f.dirs[dir] {
		out = append(out, e.Name)
	}
	return out
}

func (f *fakeFS) setUploadWriteHook(hook func(ctx context.Context, p string, b []byte) (int, error)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.uploadWriteHook = hook
}

func (f *fakeFS) tempUploadFiles() []string {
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

// uploadScriptFS wraps fakeFS to inject atomic-replace support failures and
// record which upload primitives ran. The embedded fakeFS keeps List/Stat/Open
// and the shared in-memory tree used by the App tests.
type uploadScriptFS struct {
	*fakeFS

	scriptMu           sync.Mutex
	replaceUnsupported bool
	replaceErr         error
	lstatHook          func(ctx context.Context, p string) (remote.Entry, error)
	removeHook         func(ctx context.Context, p string) (bool, error)
	renameHook         func(ctx context.Context, oldPath, newPath string) (bool, error)
	ops                []string
}

var _ remote.UploadFS = (*uploadScriptFS)(nil)

func (f *uploadScriptFS) logOp(op string) {
	f.scriptMu.Lock()
	f.ops = append(f.ops, op)
	f.scriptMu.Unlock()
}

func (f *uploadScriptFS) operations() []string {
	f.scriptMu.Lock()
	defer f.scriptMu.Unlock()
	return append([]string(nil), f.ops...)
}

func (f *uploadScriptFS) Lstat(ctx context.Context, p string) (remote.Entry, error) {
	f.logOp("lstat " + p)
	f.scriptMu.Lock()
	hook := f.lstatHook
	f.scriptMu.Unlock()
	if hook != nil {
		return hook(ctx, p)
	}
	return f.fakeFS.Lstat(ctx, p)
}

func (f *uploadScriptFS) Remove(ctx context.Context, p string) error {
	f.logOp("remove " + p)
	f.scriptMu.Lock()
	hook := f.removeHook
	f.scriptMu.Unlock()
	if hook != nil {
		handled, err := hook(ctx, p)
		if handled {
			return err
		}
	}
	f.fakeFS.mu.Lock()
	if entry, ok := f.fakeFS.stats[p]; ok && entry.IsSymlink {
		delete(f.fakeFS.stats, p)
		f.fakeFS.removeCalls = append(f.fakeFS.removeCalls, p)
		f.fakeFS.mu.Unlock()
		return nil
	}
	f.fakeFS.mu.Unlock()
	return f.fakeFS.Remove(ctx, p)
}

func (f *uploadScriptFS) RenameNoReplace(ctx context.Context, oldPath, newPath string) error {
	f.logOp("renameNoReplace " + oldPath + " -> " + newPath)
	f.scriptMu.Lock()
	hook := f.renameHook
	f.scriptMu.Unlock()
	if hook != nil {
		handled, err := hook(ctx, oldPath, newPath)
		if handled {
			return err
		}
	}
	return f.fakeFS.RenameNoReplace(ctx, oldPath, newPath)
}

func (f *uploadScriptFS) Replace(ctx context.Context, oldPath, newPath string) error {
	f.logOp("replace " + oldPath + " -> " + newPath)
	f.scriptMu.Lock()
	unsupported := f.replaceUnsupported
	injected := f.replaceErr
	f.scriptMu.Unlock()
	if injected != nil {
		return injected
	}
	if unsupported {
		return remote.Wrap(remote.KindOther, "replace", remote.ErrReplaceUnsupported)
	}
	return f.fakeFS.Replace(ctx, oldPath, newPath)
}

func connectEnvWithFS(env *testEnv, fs remote.FS) {
	env.t.Helper()
	env.connector.set(func(_ context.Context, _ sftpfs.Config, _ sftpfs.HostKeyPrompt) (remote.FS, io.Closer, string, error) {
		return fs, env.closer, "", nil
	})
	env.connectOK()
}
