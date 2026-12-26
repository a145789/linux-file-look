package remote

import (
	"context"
	"io"
)

// ShellConn is one interactive remote shell stream. It carries terminal input
// and output and can be resized by a terminal emulator. Closing it ends only
// this shell channel, never the shared SFTP connection.
type ShellConn interface {
	io.ReadWriteCloser
	Resize(cols, rows int) error
}

// ShellExitWaiter is optionally implemented by a ShellConn to report the
// remote process's exit status once the SSH channel finishes.
type ShellExitWaiter interface {
	WaitExit(ctx context.Context) (code int, ok bool)
}

// ShellFS is the optional interactive-shell surface. It is deliberately
// separate from FS: browsing, previewing, downloading and dragging out never
// execute remote commands. OpenShell is called only after an explicit user
// action and starts a login shell in dir.
type ShellFS interface {
	OpenShell(ctx context.Context, dir string) (ShellConn, error)
}
