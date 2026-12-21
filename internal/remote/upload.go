package remote

import (
	"context"
	"io"
)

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
// files; directories are created with MkdirAll.
type UploadFS interface {
	// MkdirAll creates dir and any missing parents. An existing directory is
	// not an error; an existing non-directory at dir or a parent is.
	MkdirAll(ctx context.Context, dir string) error
	// Create creates or truncates p and returns a writer bound to ctx.
	Create(ctx context.Context, p string) (Writer, error)
	// Remove removes a regular file at p (not a directory).
	Remove(ctx context.Context, p string) error
	// Rename renames oldPath to newPath. Replacing an existing newPath is
	// attempted when the server supports it; callers may remove newPath first.
	Rename(ctx context.Context, oldPath, newPath string) error
}
