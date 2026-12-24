package sftpfs_test

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/pkg/sftp"
)

// This file implements an in-memory POSIX filesystem for pkg/sftp's
// RequestServer. It lets the integration tests exercise the real SFTP wire
// protocol (through x/crypto/ssh on 127.0.0.1) with stable POSIX paths,
// symlinks, permission errors, blocking hooks and read-only enforcement on
// every platform, including Windows.

type vnode struct {
	mode    fs.FileMode
	data    []byte
	modTime time.Time
	target  string // symlink target
}

type openRecord struct {
	path  string
	flags sftp.FileOpenFlags
	raw   uint32
}

type vfsHook struct {
	once      sync.Once
	entered   chan struct{}
	release   chan struct{}
	releaseFn sync.Once
}

func newVFSHook() *vfsHook {
	return &vfsHook{entered: make(chan struct{}), release: make(chan struct{})}
}

func (h *vfsHook) wait() {
	h.once.Do(func() { close(h.entered) })
	<-h.release
}

func (h *vfsHook) unblock() {
	h.releaseFn.Do(func() { close(h.release) })
}

type memVFS struct {
	mu             sync.Mutex
	home           string
	nodes          map[string]*vnode
	hooks          map[string]*vfsHook
	readers        []*trackedReader
	violations     []string
	opens          []openRecord
	commands       []string
	commandErrs    map[string]error
	extraEntries   map[string][]os.FileInfo
	writerCloseErr error
	// writable turns on the in-memory write handlers used by the upload
	// tests. The default zero value stays strictly read-only and records any
	// write-like request as a violation.
	writable bool
}

func newMemVFS() *memVFS {
	v := &memVFS{
		home:         "/home/tester",
		nodes:        make(map[string]*vnode),
		hooks:        make(map[string]*vfsHook),
		commandErrs:  make(map[string]error),
		extraEntries: make(map[string][]os.FileInfo),
	}
	for _, d := range []string{"/", "/home", "/home/tester", "/docs", "/docs/sub", "/other"} {
		v.addDir(d, 0o755)
	}
	return v
}

func (v *memVFS) addDir(p string, perm fs.FileMode) {
	v.addNode(p, &vnode{mode: fs.ModeDir | perm, modTime: time.Unix(1700000000, 0).UTC()})
}

func (v *memVFS) addFile(p string, data []byte, perm fs.FileMode, mod time.Time) {
	v.addNode(p, &vnode{mode: perm, data: append([]byte(nil), data...), modTime: mod})
}

func (v *memVFS) addSymlink(p, target string, mod time.Time) {
	v.addNode(p, &vnode{mode: fs.ModeSymlink | 0o777, target: target, modTime: mod})
}

func (v *memVFS) addSpecial(p string, mode fs.FileMode, mod time.Time) {
	v.addNode(p, &vnode{mode: mode, modTime: mod})
}

func (v *memVFS) addNode(p string, node *vnode) {
	v.mu.Lock()
	v.nodes[path.Clean(p)] = node
	v.mu.Unlock()
}

func (v *memVFS) addRawEntry(dir, name string, mode fs.FileMode) {
	v.mu.Lock()
	dir = cleanVPath(dir)
	v.extraEntries[dir] = append(v.extraEntries[dir], vfsFileInfo{
		name:    name,
		mode:    mode,
		modTime: time.Unix(1700000000, 0).UTC(),
	})
	v.mu.Unlock()
}

func (v *memVFS) setCommandError(method, p string, err error) {
	v.mu.Lock()
	v.commandErrs[method+" "+cleanVPath(p)] = err
	v.mu.Unlock()
}

func (v *memVFS) setWriterCloseErr(err error) {
	v.mu.Lock()
	v.writerCloseErr = err
	v.mu.Unlock()
}

func (v *memVFS) commandSnapshot() []string {
	v.mu.Lock()
	defer v.mu.Unlock()
	return append([]string(nil), v.commands...)
}

// hook registers (or returns) a blocking hook for method+path. The server
// handler closes entered once and then blocks until unblock is called.
func (v *memVFS) hook(method, p string) *vfsHook {
	key := method + " " + path.Clean(p)
	v.mu.Lock()
	defer v.mu.Unlock()
	h, ok := v.hooks[key]
	if !ok {
		h = newVFSHook()
		v.hooks[key] = h
	}
	return h
}

func (v *memVFS) waitHook(method, p string) {
	key := method + " " + path.Clean(p)
	v.mu.Lock()
	h := v.hooks[key]
	v.mu.Unlock()
	if h != nil {
		h.wait()
	}
}

func (v *memVFS) lookupHook(method, p string) *vfsHook {
	key := method + " " + path.Clean(p)
	v.mu.Lock()
	defer v.mu.Unlock()
	return v.hooks[key]
}

func isDeniedPath(p string) bool {
	c := path.Clean(p)
	return c == "/forbidden" || strings.HasPrefix(c, "/forbidden/")
}

func splitPath(p string) []string {
	cleaned := path.Clean(p)
	if cleaned == "/" || cleaned == "." {
		return nil
	}
	return strings.Split(strings.TrimPrefix(cleaned, "/"), "/")
}

func hasMeaningful(parts []string) bool {
	for _, part := range parts {
		if part != "" && part != "." {
			return true
		}
	}
	return false
}

// eval resolves p against the in-memory tree. Intermediate symlinks are
// always followed; the final symlink is followed only when followFinal is
// true. It returns the canonical path of the node reached.
func (v *memVFS) eval(p string, followFinal bool) (string, *vnode, error) {
	if p == "" {
		return "", nil, os.ErrNotExist
	}
	p = path.Clean(p)
	if p == "." {
		p = "/"
	}
	if !path.IsAbs(p) {
		p = "/" + p
	}
	queue := splitPath(p)
	cur := "/"
	links := 0

	v.mu.Lock()
	defer v.mu.Unlock()

	for len(queue) > 0 {
		comp := queue[0]
		queue = queue[1:]
		switch comp {
		case "", ".":
			continue
		case "..":
			cur = path.Dir(cur)
			continue
		}
		next := path.Join(cur, comp)
		node, ok := v.nodes[next]
		if !ok {
			return "", nil, os.ErrNotExist
		}
		isLast := !hasMeaningful(queue)
		if node.mode&fs.ModeSymlink != 0 && (followFinal || !isLast) {
			links++
			if links > 40 {
				return "", nil, errors.New("too many levels of symbolic links")
			}
			if node.target == "" {
				return "", nil, os.ErrNotExist
			}
			if path.IsAbs(node.target) {
				cur = "/"
			}
			queue = append(splitPath(node.target), queue...)
			continue
		}
		cur = next
		if isLast {
			return cur, node, nil
		}
	}
	node, ok := v.nodes[cur]
	if !ok {
		return "", nil, os.ErrNotExist
	}
	return cur, node, nil
}

type vfsFileInfo struct {
	name    string
	size    int64
	mode    fs.FileMode
	modTime time.Time
}

func snapshotVFSFileInfo(name string, node *vnode) vfsFileInfo {
	var size int64
	switch {
	case node.mode&fs.ModeDir != 0:
		size = 0
	case node.mode&fs.ModeSymlink != 0:
		size = int64(len(node.target))
	default:
		size = int64(len(node.data))
	}
	return vfsFileInfo{
		name:    name,
		size:    size,
		mode:    node.mode,
		modTime: node.modTime,
	}
}

func (fi vfsFileInfo) Name() string       { return fi.name }
func (fi vfsFileInfo) Size() int64        { return fi.size }
func (fi vfsFileInfo) Mode() fs.FileMode  { return fi.mode }
func (fi vfsFileInfo) ModTime() time.Time { return fi.modTime }
func (fi vfsFileInfo) IsDir() bool        { return fi.mode.IsDir() }
func (fi vfsFileInfo) Sys() any           { return nil }

type vfsListerAt []os.FileInfo

func (l vfsListerAt) ListAt(dst []os.FileInfo, offset int64) (int, error) {
	if offset >= int64(len(l)) {
		return 0, io.EOF
	}
	n := copy(dst, l[offset:])
	if n < len(dst) {
		return n, io.EOF
	}
	return n, nil
}

// hookedListerAt blocks on its first READDIR ListAt call. It simulates a peer
// that has already answered OPENDIR with a handle and then stops responding
// while the client reads the directory.
type hookedListerAt struct {
	inner sftp.ListerAt
	hook  *vfsHook
	once  sync.Once
}

func (l *hookedListerAt) ListAt(dst []os.FileInfo, offset int64) (int, error) {
	l.once.Do(func() { l.hook.wait() })
	return l.inner.ListAt(dst, offset)
}

// trackedReader is returned by Fileread; it records server-side close events
// so tests can verify handle release on Reader.Close and context cancel.
type trackedReader struct {
	vfs        *memVFS
	path       string
	data       []byte
	closeOnce  sync.Once
	closeCount atomic.Int32
	closeCh    chan struct{}
}

func (tr *trackedReader) ReadAt(p []byte, off int64) (int, error) {
	tr.vfs.waitHook("ReadAt", tr.path)
	if off < 0 {
		return 0, errors.New("negative offset")
	}
	if off >= int64(len(tr.data)) {
		return 0, io.EOF
	}
	n := copy(p, tr.data[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (tr *trackedReader) Close() error {
	tr.vfs.waitHook("ReaderClose", tr.path)
	tr.closeOnce.Do(func() {
		tr.closeCount.Add(1)
		close(tr.closeCh)
	})
	return nil
}

func (v *memVFS) lastReaderFor(p string) *trackedReader {
	v.mu.Lock()
	defer v.mu.Unlock()
	var found *trackedReader
	for _, tr := range v.readers {
		if tr.path == path.Clean(p) {
			found = tr
		}
	}
	return found
}

func (v *memVFS) readerCount() int {
	v.mu.Lock()
	defer v.mu.Unlock()
	return len(v.readers)
}

func (v *memVFS) recordViolation(msg string) {
	v.mu.Lock()
	v.violations = append(v.violations, msg)
	v.mu.Unlock()
}

// Fileread implements sftp.FileReader. Only READ-only opens are allowed.
func (v *memVFS) Fileread(r *sftp.Request) (io.ReaderAt, error) {
	flags := r.Pflags()
	bad := !flags.Read || flags.Write || flags.Append || flags.Creat || flags.Trunc || flags.Excl
	v.mu.Lock()
	v.opens = append(v.opens, openRecord{path: r.Filepath, flags: flags, raw: r.Flags})
	if bad {
		v.violations = append(v.violations, "FileGet with non-read flags on "+r.Filepath)
	}
	v.mu.Unlock()
	if bad {
		return nil, os.ErrInvalid
	}
	if isDeniedPath(r.Filepath) {
		return nil, sftp.ErrSSHFxPermissionDenied
	}
	v.waitHook("FileGet", r.Filepath)

	resolved, node, err := v.eval(r.Filepath, true)
	if err != nil {
		return nil, err
	}
	if node.mode&fs.ModeDir != 0 {
		return nil, syscall.EISDIR
	}
	if !node.mode.IsRegular() {
		return nil, sftp.ErrSSHFxFailure
	}
	tr := &trackedReader{
		vfs:     v,
		path:    resolved,
		data:    append([]byte(nil), node.data...),
		closeCh: make(chan struct{}),
	}
	v.mu.Lock()
	v.readers = append(v.readers, tr)
	v.mu.Unlock()
	return tr, nil
}

// Filewrite implements sftp.FileWriter. In read-only mode it records any
// forbidden write path; in writable mode it serves Put/Open-with-write.
func (v *memVFS) Filewrite(r *sftp.Request) (io.WriterAt, error) {
	if !v.writable {
		v.recordViolation("Filewrite " + r.Method + " " + r.Filepath)
		return nil, sftp.ErrSSHFxOpUnsupported
	}
	flags := r.Pflags()
	if !flags.Write {
		return nil, sftp.ErrSSHFxOpUnsupported
	}
	if isDeniedPath(r.Filepath) {
		return nil, sftp.ErrSSHFxPermissionDenied
	}
	v.waitHook("Filewrite", r.Filepath)
	cleaned := path.Clean(r.Filepath)
	if !path.IsAbs(cleaned) {
		cleaned = "/" + cleaned
	}
	v.mu.Lock()
	defer v.mu.Unlock()
	parent := v.nodes[path.Dir(cleaned)]
	if parent == nil {
		return nil, os.ErrNotExist
	}
	if parent.mode&fs.ModeDir == 0 {
		return nil, syscall.ENOTDIR
	}
	node := v.nodes[cleaned]
	if node != nil {
		if node.mode&fs.ModeDir != 0 {
			return nil, syscall.EISDIR
		}
		if flags.Excl {
			return nil, os.ErrExist
		}
		if flags.Trunc {
			node.data = nil
		}
	} else {
		if !flags.Creat {
			return nil, os.ErrNotExist
		}
		node = &vnode{mode: 0o644, modTime: time.Unix(1700000000, 0).UTC()}
		v.nodes[cleaned] = node
	}
	return &vfsWriter{vfs: v, path: cleaned}, nil
}

// vfsWriter stores bytes written by SFTP WRITE requests in the node's data.
type vfsWriter struct {
	vfs  *memVFS
	path string
}

func (w *vfsWriter) WriteAt(p []byte, off int64) (int, error) {
	w.vfs.waitHook("WriteAt", w.path)
	if off < 0 {
		return 0, errors.New("negative offset")
	}
	w.vfs.mu.Lock()
	defer w.vfs.mu.Unlock()
	node := w.vfs.nodes[w.path]
	if node == nil {
		return 0, os.ErrNotExist
	}
	end := off + int64(len(p))
	if end > int64(len(node.data)) {
		grown := make([]byte, end)
		copy(grown, node.data)
		node.data = grown
	}
	copy(node.data[off:], p)
	return len(p), nil
}

func (w *vfsWriter) Close() error {
	w.vfs.waitHook("WriterClose", w.path)
	w.vfs.mu.Lock()
	err := w.vfs.writerCloseErr
	w.vfs.mu.Unlock()
	return err
}

// Filecmd implements sftp.FileCmder. In read-only mode it records any
// forbidden mutation path; in writable mode it serves Mkdir, Remove, Rmdir
// and Rename.
func (v *memVFS) Filecmd(r *sftp.Request) error {
	if !v.writable {
		v.recordViolation("Filecmd " + r.Method + " " + r.Filepath)
		return sftp.ErrSSHFxOpUnsupported
	}
	if isDeniedPath(r.Filepath) {
		return sftp.ErrSSHFxPermissionDenied
	}
	methodPath := r.Method + " " + cleanVPath(r.Filepath)
	v.mu.Lock()
	v.commands = append(v.commands, methodPath)
	injected := v.commandErrs[methodPath]
	v.mu.Unlock()
	if injected != nil {
		return injected
	}
	v.waitHook("Filecmd "+r.Method, r.Filepath)
	switch r.Method {
	case "Mkdir":
		return v.mkdir(r.Filepath)
	case "Remove":
		return v.remove(r.Filepath)
	case "Rmdir":
		return v.rmdir(r.Filepath)
	case "Rename":
		return v.rename(r.Filepath, r.Target, false)
	case "Setstat":
		return nil
	default:
		return sftp.ErrSSHFxOpUnsupported
	}
}

// PosixRename implements sftp.PosixRenameFileCmder: rename that replaces an
// existing target file.
func (v *memVFS) PosixRename(r *sftp.Request) error {
	if !v.writable {
		v.recordViolation("Filecmd PosixRename " + r.Filepath)
		return sftp.ErrSSHFxOpUnsupported
	}
	if isDeniedPath(r.Filepath) || isDeniedPath(r.Target) {
		return sftp.ErrSSHFxPermissionDenied
	}
	methodPath := "PosixRename " + cleanVPath(r.Filepath)
	v.mu.Lock()
	v.commands = append(v.commands, methodPath)
	injected := v.commandErrs[methodPath]
	v.mu.Unlock()
	if injected != nil {
		return injected
	}
	v.waitHook("Filecmd PosixRename", r.Filepath)
	return v.rename(r.Filepath, r.Target, true)
}

func cleanVPath(p string) string {
	cleaned := path.Clean(p)
	if !path.IsAbs(cleaned) {
		cleaned = "/" + cleaned
	}
	return cleaned
}

func (v *memVFS) mkdir(p string) error {
	p = cleanVPath(p)
	v.mu.Lock()
	defer v.mu.Unlock()
	if v.nodes[p] != nil {
		return os.ErrExist
	}
	parent := v.nodes[path.Dir(p)]
	if parent == nil {
		return os.ErrNotExist
	}
	if parent.mode&fs.ModeDir == 0 {
		return syscall.ENOTDIR
	}
	v.nodes[p] = &vnode{mode: fs.ModeDir | 0o755, modTime: time.Unix(1700000000, 0).UTC()}
	return nil
}

func (v *memVFS) remove(p string) error {
	p = cleanVPath(p)
	v.mu.Lock()
	defer v.mu.Unlock()
	node := v.nodes[p]
	if node == nil {
		return os.ErrNotExist
	}
	if node.mode&fs.ModeDir != 0 {
		return syscall.EISDIR
	}
	delete(v.nodes, p)
	return nil
}

func (v *memVFS) rmdir(p string) error {
	p = cleanVPath(p)
	v.mu.Lock()
	defer v.mu.Unlock()
	node := v.nodes[p]
	if node == nil {
		return os.ErrNotExist
	}
	if node.mode&fs.ModeDir == 0 {
		return syscall.ENOTDIR
	}
	for other := range v.nodes {
		if other != p && path.Dir(other) == p {
			return syscall.ENOTEMPTY
		}
	}
	delete(v.nodes, p)
	return nil
}

func (v *memVFS) rename(oldPath, newPath string, replace bool) error {
	oldPath, newPath = cleanVPath(oldPath), cleanVPath(newPath)
	v.mu.Lock()
	defer v.mu.Unlock()
	node := v.nodes[oldPath]
	if node == nil {
		return os.ErrNotExist
	}
	parent := v.nodes[path.Dir(newPath)]
	if parent == nil {
		return os.ErrNotExist
	}
	if parent.mode&fs.ModeDir == 0 {
		return syscall.ENOTDIR
	}
	if existing := v.nodes[newPath]; existing != nil {
		if !replace {
			return os.ErrExist
		}
		if existing.mode&fs.ModeDir != 0 {
			return syscall.EISDIR
		}
		delete(v.nodes, newPath)
	}
	// Move the node and, for a directory, its descendants.
	moved := make(map[string]*vnode)
	for p, n := range v.nodes {
		if p == oldPath {
			moved[newPath] = n
			continue
		}
		if node.mode&fs.ModeDir != 0 && strings.HasPrefix(p, oldPath+"/") {
			moved[newPath+strings.TrimPrefix(p, oldPath)] = n
			continue
		}
		moved[p] = n
	}
	v.nodes = moved
	return nil
}

// Filelist implements sftp.FileLister.
func (v *memVFS) Filelist(r *sftp.Request) (sftp.ListerAt, error) {
	switch r.Method {
	case "List":
		return v.list(r)
	case "Stat":
		return v.stat(r, true)
	case "Lstat":
		return v.stat(r, false)
	default:
		return nil, sftp.ErrSSHFxOpUnsupported
	}
}

func (v *memVFS) list(r *sftp.Request) (sftp.ListerAt, error) {
	if isDeniedPath(r.Filepath) {
		return nil, sftp.ErrSSHFxPermissionDenied
	}
	v.waitHook("List", r.Filepath)

	resolved, node, err := v.eval(r.Filepath, true)
	if err != nil {
		return nil, err
	}
	if node.mode&fs.ModeDir == 0 {
		return nil, syscall.ENOTDIR
	}
	// Deliberately include "." and "..": the client must filter them.
	v.mu.Lock()
	infos := []os.FileInfo{
		vfsFileInfo{name: ".", mode: fs.ModeDir | 0o555, modTime: node.modTime},
		vfsFileInfo{name: "..", mode: fs.ModeDir | 0o555, modTime: node.modTime},
	}
	for p, child := range v.nodes {
		if p == resolved {
			continue
		}
		if path.Dir(p) == resolved {
			infos = append(infos, snapshotVFSFileInfo(path.Base(p), child))
		}
	}
	infos = append(infos, v.extraEntries[resolved]...)
	v.mu.Unlock()
	sort.Slice(infos, func(i, j int) bool { return infos[i].Name() < infos[j].Name() })
	var lister sftp.ListerAt = vfsListerAt(infos)
	if h := v.lookupHook("Readdir", r.Filepath); h != nil {
		lister = &hookedListerAt{inner: lister, hook: h}
	}
	return lister, nil
}

func (v *memVFS) stat(r *sftp.Request, follow bool) (sftp.ListerAt, error) {
	if isDeniedPath(r.Filepath) {
		return nil, sftp.ErrSSHFxPermissionDenied
	}
	method := "Stat"
	if !follow {
		method = "Lstat"
	}
	v.waitHook(method, r.Filepath)

	resolved, node, err := v.eval(r.Filepath, follow)
	if err != nil {
		return nil, err
	}
	name := path.Base(path.Clean(r.Filepath))
	if resolved == "/" {
		name = "/"
	}
	v.mu.Lock()
	info := snapshotVFSFileInfo(name, node)
	v.mu.Unlock()
	return vfsListerAt{info}, nil
}

// Lstat implements sftp.LstatFileLister (lstat semantics for final symlink).
func (v *memVFS) Lstat(r *sftp.Request) (sftp.ListerAt, error) {
	return v.stat(r, false)
}

// Readlink implements sftp.ReadlinkFileLister.
func (v *memVFS) Readlink(p string) (string, error) {
	_, node, err := v.eval(p, false)
	if err != nil {
		return "", err
	}
	if node.mode&fs.ModeSymlink == 0 {
		return "", os.ErrInvalid
	}
	return node.target, nil
}

// RealPath implements sftp.RealPathFileLister. Relative paths resolve
// against the simulated home directory.
func (v *memVFS) RealPath(p string) (string, error) {
	if isDeniedPath(p) {
		return "", sftp.ErrSSHFxPermissionDenied
	}
	v.waitHook("RealPath", p)
	target := p
	if target == "" {
		target = "."
	}
	if !path.IsAbs(target) {
		target = path.Join(v.home, target)
	}
	resolved, _, err := v.eval(target, true)
	if err != nil {
		return "", err
	}
	return resolved, nil
}

func (v *memVFS) assertReadOnly(t *testing.T) {
	t.Helper()
	v.mu.Lock()
	defer v.mu.Unlock()
	if len(v.violations) > 0 {
		t.Fatalf("write-like SFTP requests observed: %v", v.violations)
	}
	for _, o := range v.opens {
		if !o.flags.Read || o.flags.Write || o.flags.Append || o.flags.Creat || o.flags.Trunc || o.flags.Excl {
			t.Errorf("open %q used non-read flags: %+v (raw=%#x)", o.path, o.flags, o.raw)
		}
	}
}
