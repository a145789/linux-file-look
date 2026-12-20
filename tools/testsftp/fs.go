package main

import (
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/pkg/sftp"
)

const maxSymlinkFollows = 40

// osFS exposes a local directory tree through POSIX remote paths. Every
// operation is read-only: mutating SFTP requests are rejected without touching
// the OS filesystem.
type osFS struct {
	root   string // cleaned absolute physical root
	home   string // virtual absolute home directory
	logger *log.Logger
}

func newOSFS(root string, logger *log.Logger) (*osFS, error) {
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, fmt.Errorf("resolve root: %w", err)
	}
	info, err := os.Stat(abs)
	if err != nil {
		return nil, fmt.Errorf("root %s: %w (run with -init-fixtures to create fixtures)", abs, err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("root %s is not a directory", abs)
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		abs = resolved
	}
	return &osFS{root: filepath.Clean(abs), home: "/home/viewer", logger: logger}, nil
}

func deniedPath(p string) error {
	return fmt.Errorf("invalid remote path %q: %w", p, sftp.ErrSSHFxPermissionDenied)
}

// cleanAbs normalizes a remote POSIX path. Backslashes, NUL and ':' are
// rejected instead of being interpreted as Windows separators, drive letters
// or alternate data streams.
func (fs *osFS) cleanAbs(p string) (string, error) {
	if p == "" || strings.ContainsRune(p, 0) || strings.ContainsAny(p, "\\:") {
		return "", deniedPath(p)
	}
	if !strings.HasPrefix(p, "/") {
		p = path.Join(fs.home, p)
	}
	cleaned := path.Clean(p)
	if cleaned == "." {
		cleaned = "/"
	}
	if !strings.HasPrefix(cleaned, "/") {
		cleaned = "/" + cleaned
	}
	return cleaned, nil
}

// physical maps a cleaned virtual absolute path to a path below root and
// verifies that no lexical traversal can escape the root directory.
func (fs *osFS) physical(virtual string) (string, error) {
	if virtual == "/" || virtual == "" {
		return fs.root, nil
	}
	if !strings.HasPrefix(virtual, "/") || strings.ContainsRune(virtual, 0) || strings.ContainsAny(virtual, "\\:") {
		return "", deniedPath(virtual)
	}
	rel := strings.TrimPrefix(virtual, "/")
	for _, comp := range strings.Split(rel, "/") {
		if comp == "" || comp == "." || comp == ".." {
			return "", deniedPath(virtual)
		}
		// Windows silently strips trailing dots/spaces from path components;
		// reject those aliases rather than serving an ambiguous path.
		if strings.HasSuffix(comp, ".") || strings.HasSuffix(comp, " ") {
			return "", deniedPath(virtual)
		}
	}
	phys := filepath.Join(fs.root, filepath.FromSlash(rel))
	check, err := filepath.Rel(fs.root, phys)
	if err != nil || check == ".." || strings.HasPrefix(check, ".."+string(filepath.Separator)) || filepath.IsAbs(check) {
		return "", deniedPath(virtual)
	}
	return phys, nil
}

// virtualTarget converts an OS symlink target into a clean virtual POSIX
// path. Targets that are absolute physical paths outside root are refused, so
// following a symlink can never expose files outside the fixture tree.
func (fs *osFS) virtualTarget(linkVirtual, raw string) (string, error) {
	norm := strings.ReplaceAll(raw, "\\", "/")
	if strings.HasPrefix(norm, "//?/UNC/") || strings.HasPrefix(norm, "//./UNC/") {
		return "", deniedPath(linkVirtual)
	}
	norm = strings.TrimPrefix(norm, "//?/")
	norm = strings.TrimPrefix(norm, "//./")

	// Drive-letter absolute path (for example C:/Temp/.../docs).
	if len(norm) >= 3 && norm[1] == ':' && norm[2] == '/' {
		rawOS := filepath.Clean(filepath.FromSlash(norm))
		rel, err := filepath.Rel(fs.root, rawOS)
		if err != nil {
			return "", deniedPath(linkVirtual)
		}
		rel = filepath.ToSlash(rel)
		if rel == "." {
			return "/", nil
		}
		if rel == ".." || strings.HasPrefix(rel, "../") || strings.HasPrefix(rel, "/") {
			return "", deniedPath(linkVirtual)
		}
		v, err := fs.cleanAbs("/" + rel)
		if err != nil {
			return "", err
		}
		return v, nil
	}
	if strings.HasPrefix(norm, "//") {
		return "", deniedPath(linkVirtual)
	}
	if strings.HasPrefix(norm, "/") {
		// A root-relative target is interpreted as an absolute path in the
		// virtual SFTP namespace, never as the Windows drive root.
		return fs.cleanAbs(norm)
	}
	joined := path.Join(path.Dir(linkVirtual), norm)
	return fs.cleanAbs(joined)
}

type resolvedNode struct {
	virtual  string
	physical string
	info     os.FileInfo
}

// resolve walks the virtual POSIX path component by component. Intermediate
// symlinks are always followed; the final symlink is followed only when
// followFinal is true. Symlink targets are evaluated in the virtual namespace.
func (fs *osFS) resolve(p string, followFinal bool) (resolvedNode, error) {
	virtual, err := fs.cleanAbs(p)
	if err != nil {
		return resolvedNode{}, err
	}
	queue := splitVirtual(virtual)
	cur := "/"
	links := 0

	for len(queue) > 0 {
		comp := queue[0]
		queue = queue[1:]
		if comp == "" || comp == "." {
			continue
		}
		if comp == ".." {
			cur = path.Dir(cur)
			continue
		}
		nextVirtual := path.Join(cur, comp)
		nextPhysical, err := fs.physical(nextVirtual)
		if err != nil {
			return resolvedNode{}, err
		}
		info, err := os.Lstat(nextPhysical)
		if err != nil {
			return resolvedNode{}, err
		}
		isLast := true
		for _, rest := range queue {
			if rest != "" && rest != "." {
				isLast = false
				break
			}
		}
		if info.Mode()&os.ModeSymlink != 0 && (followFinal || !isLast) {
			links++
			if links > maxSymlinkFollows {
				return resolvedNode{}, fmt.Errorf("too many levels of symbolic links: %s", virtual)
			}
			rawTarget, err := os.Readlink(nextPhysical)
			if err != nil {
				return resolvedNode{}, err
			}
			targetVirtual, err := fs.virtualTarget(nextVirtual, rawTarget)
			if err != nil {
				return resolvedNode{}, err
			}
			cur = "/"
			queue = append(splitVirtual(targetVirtual), queue...)
			continue
		}
		if !isLast {
			if !info.IsDir() {
				return resolvedNode{}, fmt.Errorf("not a directory: %s", nextVirtual)
			}
			cur = nextVirtual
			continue
		}
		return resolvedNode{virtual: nextVirtual, physical: nextPhysical, info: info}, nil
	}

	rootPhysical, err := fs.physical(cur)
	if err != nil {
		return resolvedNode{}, err
	}
	info, err := os.Lstat(rootPhysical)
	if err != nil {
		return resolvedNode{}, err
	}
	return resolvedNode{virtual: cur, physical: rootPhysical, info: info}, nil
}

func splitVirtual(virtual string) []string {
	virtual = strings.TrimPrefix(virtual, "/")
	if virtual == "" {
		return nil
	}
	return strings.Split(virtual, "/")
}

// listerAt is the pkg/sftp ListerAt implementation used for directory lists
// and single-entry stat replies.
type listerAt []os.FileInfo

func (l listerAt) ListAt(dst []os.FileInfo, offset int64) (int, error) {
	if offset < 0 {
		return 0, errors.New("negative list offset")
	}
	if offset >= int64(len(l)) {
		return 0, io.EOF
	}
	n := copy(dst, l[offset:])
	if n < len(dst) {
		return n, io.EOF
	}
	return n, nil
}

type namedFileInfo struct {
	os.FileInfo
	name string
}

func (n namedFileInfo) Name() string { return n.name }

func mapOSError(err error) error {
	if err == nil {
		return nil
	}
	if os.IsPermission(err) {
		return sftp.ErrSSHFxPermissionDenied
	}
	return err
}

// Fileread implements sftp.FileReader. Only a pure READ open is accepted.
func (fs *osFS) Fileread(r *sftp.Request) (io.ReaderAt, error) {
	flags := r.Pflags()
	if !flags.Read || flags.Write || flags.Append || flags.Creat || flags.Trunc || flags.Excl {
		fs.logger.Printf("denied non-read open flags path=%q raw-flags=%#x", r.Filepath, r.Flags)
		return nil, sftp.ErrSSHFxPermissionDenied
	}
	node, err := fs.resolve(r.Filepath, true)
	if err != nil {
		return nil, mapOSError(err)
	}
	if node.info.IsDir() || !node.info.Mode().IsRegular() {
		return nil, sftp.ErrSSHFxFailure
	}
	f, err := os.Open(node.physical)
	if err != nil {
		return nil, mapOSError(err)
	}
	return f, nil
}

// Filewrite rejects every write transfer.
func (fs *osFS) Filewrite(r *sftp.Request) (io.WriterAt, error) {
	fs.logger.Printf("denied write transfer method=%q path=%q", r.Method, r.Filepath)
	return nil, sftp.ErrSSHFxPermissionDenied
}

// Filecmd rejects every mutating command (create/remove/rename/chmod/...).
func (fs *osFS) Filecmd(r *sftp.Request) error {
	fs.logger.Printf("denied write command method=%q path=%q target=%q", r.Method, r.Filepath, r.Target)
	return sftp.ErrSSHFxPermissionDenied
}

// Filelist handles directory listing and stat-style requests.
func (fs *osFS) Filelist(r *sftp.Request) (sftp.ListerAt, error) {
	switch r.Method {
	case "List":
		return fs.list(r.Filepath)
	case "Stat":
		return fs.stat(r.Filepath, true)
	default:
		return nil, sftp.ErrSSHFxOpUnsupported
	}
}

func (fs *osFS) list(p string) (sftp.ListerAt, error) {
	node, err := fs.resolve(p, true)
	if err != nil {
		return nil, mapOSError(err)
	}
	if !node.info.IsDir() {
		return nil, fmt.Errorf("not a directory: %s", node.virtual)
	}
	entries, err := os.ReadDir(node.physical)
	if err != nil {
		return nil, mapOSError(err)
	}
	infos := make([]os.FileInfo, 0, len(entries))
	for _, entry := range entries {
		info, err := os.Lstat(filepath.Join(node.physical, entry.Name()))
		if err != nil {
			return nil, mapOSError(err)
		}
		infos = append(infos, info)
	}
	sort.Slice(infos, func(i, j int) bool { return infos[i].Name() < infos[j].Name() })
	return listerAt(infos), nil
}

func (fs *osFS) stat(p string, follow bool) (sftp.ListerAt, error) {
	node, err := fs.resolve(p, follow)
	if err != nil {
		return nil, mapOSError(err)
	}
	name := path.Base(node.virtual)
	if node.virtual == "/" {
		name = "/"
	}
	return listerAt{namedFileInfo{FileInfo: node.info, name: name}}, nil
}

// Lstat implements sftp.LstatFileLister: the final symlink itself is reported.
func (fs *osFS) Lstat(r *sftp.Request) (sftp.ListerAt, error) {
	return fs.stat(r.Filepath, false)
}

// RealPath resolves a possibly relative path to a canonical virtual POSIX
// path, following symlinks. It never returns a Windows path or drive letter.
func (fs *osFS) RealPath(p string) (string, error) {
	if p == "" {
		p = "."
	}
	if strings.ContainsRune(p, 0) || strings.ContainsAny(p, "\\:") {
		return "", deniedPath(p)
	}
	target := p
	if !strings.HasPrefix(target, "/") {
		target = path.Join(fs.home, target)
	}
	node, err := fs.resolve(target, true)
	if err != nil {
		return "", mapOSError(err)
	}
	return node.virtual, nil
}

// Readlink returns the virtual POSIX target of a symlink.
func (fs *osFS) Readlink(p string) (string, error) {
	node, err := fs.resolve(p, false)
	if err != nil {
		return "", mapOSError(err)
	}
	if node.info.Mode()&os.ModeSymlink == 0 {
		return "", sftp.ErrSSHFxFailure
	}
	rawTarget, err := os.Readlink(node.physical)
	if err != nil {
		return "", mapOSError(err)
	}
	target, err := fs.virtualTarget(node.virtual, rawTarget)
	if err != nil {
		return "", err
	}
	return target, nil
}
