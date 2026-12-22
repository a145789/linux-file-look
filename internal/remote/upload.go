package remote

import (
	"context"
	"errors"
	"io"
)

// ErrReplaceUnsupported reports that the remote server does not support the
// posix-rename extension. Callers that explicitly confirmed overwriting an
// existing file may then use their own safe fallback; all other replacement
// failures must be reported without touching the original target.
var ErrReplaceUnsupported = errors.New("remote: server does not support atomic replace")

// Writer is a write-only remote file handle returned by UploadFS.Create. It
// is bound to the context supplied to Create: canceling that context makes
// further writes fail with a canceled classification and releases the handle.
type Writer interface {
	io.Writer
	io.Closer
}

// UploadFS is the optional write surface used only by explicit drag-in
// uploads. The read-only browsing contract (FS) is unchanged; callers obtain
// this interface with a type assertion on the active session.
//
// All paths are absolute, cleaned POSIX paths. Implementations must never
// execute remote commands or use shell interpolation; only SFTP file
// operations are allowed. Create/Remove/Rename are intended for regular
// files and symlink entries (never their targets); directories are created
// with MkdirAll.
type UploadFS interface {
	// MkdirAll creates dir and any missing parents. An existing directory is
	// not an error, but dir itself being a symlink is rejected rather than
	// followed. An existing non-directory at dir or a parent is an error.
	MkdirAll(ctx context.Context, dir string) error
	// Create creates or truncates p and returns a writer bound to ctx.
	Create(ctx context.Context, p string) (Writer, error)
	// Remove removes a regular file or symlink entry at p (not a directory).
	Remove(ctx context.Context, p string) error
	// Lstat returns metadata for p without following a final symlink.
	Lstat(ctx context.Context, p string) (Entry, error)
	// RenameNoReplace renames oldPath to newPath without replacing an
	// existing destination. It must be used when overwrite was not confirmed.
	RenameNoReplace(ctx context.Context, oldPath, newPath string) error
	// Replace atomically replaces newPath with oldPath when the server
	// supports posix-rename. Without that extension it returns an error
	// matching ErrReplaceUnsupported and leaves both paths untouched.
	Replace(ctx context.Context, oldPath, newPath string) error
	// Rename renames oldPath to newPath. Replacing an existing newPath is
	// attempted when the server supports it. It is retained for low-level
	// compatibility; uploads use RenameNoReplace or Replace explicitly.
	Rename(ctx context.Context, oldPath, newPath string) error
}
