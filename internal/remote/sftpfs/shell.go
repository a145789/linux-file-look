package sftpfs

import (
	"context"
	"errors"
	"io"
	"net"
	"path"
	"strings"
	"sync"
	"sync/atomic"

	"golang.org/x/crypto/ssh"

	"linux-file-look/internal/remote"
)

const (
	shellTerm          = "xterm-256color"
	shellInitialCols   = 80
	shellInitialRows   = 24
	shellTerminalSpeed = 14400
)

// OpenShell starts an interactive login shell in dir on a new SSH session
// channel of this client. The SFTP browsing session is untouched. The command
// is fixed: a POSIX shell changes into the single-quoted absolute directory and
// replaces itself with the user's login shell; no caller-supplied command text
// is interpreted. Canceling ctx closes only this shell channel.
func (c *Client) OpenShell(ctx context.Context, dir string) (remote.ShellConn, error) {
	ctx = normalizeContext(ctx)
	const op = "shell"
	if err := c.precheck(ctx, op); err != nil {
		return nil, err
	}
	if !path.IsAbs(dir) || strings.ContainsRune(dir, 0) {
		return nil, remote.Wrap(remote.KindOther, op, errors.New("shell 目录必须是绝对 POSIX 路径"))
	}
	dir = path.Clean(dir)
	if c.ssh == nil {
		return nil, remote.Wrap(remote.KindDisconnected, op, errClientClosed)
	}

	raw, err := callWithContext(ctx, c, op, func() (*rawShell, error) {
		return c.startShellSession(dir)
	}, func(r *rawShell) {
		if r != nil {
			r.close()
		}
	})
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		raw.close()
		return nil, ctxError(op, err, nil)
	}
	return newShellConn(ctx, raw), nil
}

func (c *Client) startShellSession(dir string) (*rawShell, error) {
	sess, err := c.ssh.NewSession()
	if err != nil {
		return nil, err
	}
	started := false
	defer func() {
		if !started {
			_ = sess.Close()
		}
	}()

	modes := ssh.TerminalModes{
		ssh.ECHO:          1,
		ssh.TTY_OP_ISPEED: shellTerminalSpeed,
		ssh.TTY_OP_OSPEED: shellTerminalSpeed,
	}
	if err := sess.RequestPty(shellTerm, shellInitialRows, shellInitialCols, modes); err != nil {
		return nil, err
	}
	stdin, err := sess.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := sess.StdoutPipe()
	if err != nil {
		return nil, err
	}
	if err := sess.Start(shellStartCommand(dir)); err != nil {
		return nil, err
	}
	started = true
	return &rawShell{session: sess, stdin: stdin, stdout: stdout}, nil
}

// shellStartCommand asks the remote login shell to invoke POSIX sh with a
// fixed script. The directory is quoted as one shell word, so spaces, quotes,
// $, backticks and other metacharacters are data rather than syntax. The
// script changes into that absolute directory, then replaces itself with the
// user's login shell.
func shellStartCommand(dir string) string {
	script := `cd -- ` + posixShellQuote(dir) + ` && exec "${SHELL:-/bin/sh}" -l`
	return `exec /bin/sh -c ` + posixShellQuote(script)
}

func posixShellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

type rawShell struct {
	session *ssh.Session
	stdin   io.WriteCloser
	stdout  io.Reader
	once    sync.Once
}

func (r *rawShell) close() {
	if r == nil {
		return
	}
	r.once.Do(func() {
		if r.stdin != nil {
			_ = r.stdin.Close()
		}
		if r.session != nil {
			_ = r.session.Close()
		}
	})
}

// shellConn adapts one SSH session channel to terminal.ShellConn. Closing it
// is isolated to that channel and waits for no network round trip.
type shellConn struct {
	mu        sync.RWMutex
	session   *ssh.Session
	stdin     io.WriteCloser
	stdout    io.Reader
	stopWatch func() bool
	closeOnce sync.Once
	closed    atomic.Bool
	waitDone  chan struct{}
	exitCode  int
	hasExit   bool
}

func newShellConn(ctx context.Context, raw *rawShell) *shellConn {
	s := &shellConn{
		session:  raw.session,
		stdin:    raw.stdin,
		stdout:   raw.stdout,
		waitDone: make(chan struct{}),
	}
	// Reap the channel when the remote shell exits or this connection closes.
	go func() {
		err := raw.session.Wait()
		if err == nil {
			s.exitCode = 0
			s.hasExit = true
		} else if exitErr := (*ssh.ExitError)(nil); errors.As(err, &exitErr) {
			s.exitCode = exitErr.ExitStatus()
			s.hasExit = true
		}
		close(s.waitDone)
	}()

	s.mu.Lock()
	s.stopWatch = context.AfterFunc(ctx, func() { _ = s.Close() })
	stop := s.stopWatch
	s.mu.Unlock()
	if s.closed.Load() {
		stop()
	}
	return s
}

// Read reads terminal output from the remote shell. A closed connection or an
// ended remote shell yields an error so the terminal view can stop.
func (s *shellConn) Read(p []byte) (int, error) {
	if s == nil {
		return 0, io.EOF
	}
	if s.closed.Load() {
		return 0, net.ErrClosed
	}
	n, err := s.stdout.Read(p)
	if err != nil && s.closed.Load() {
		return n, net.ErrClosed
	}
	return n, err
}

// Write sends terminal input to the remote shell.
func (s *shellConn) Write(p []byte) (int, error) {
	if s == nil {
		return 0, net.ErrClosed
	}
	if s.closed.Load() {
		return 0, net.ErrClosed
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed.Load() {
		return 0, net.ErrClosed
	}
	return s.stdin.Write(p)
}

// Resize tells the remote PTY about a new column/row size.
func (s *shellConn) Resize(cols, rows int) error {
	if s == nil {
		return net.ErrClosed
	}
	if cols <= 0 || rows <= 0 {
		return errors.New("invalid terminal size")
	}
	if s.closed.Load() {
		return net.ErrClosed
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.closed.Load() {
		return net.ErrClosed
	}
	return s.session.WindowChange(rows, cols)
}

// Close ends only this interactive shell channel. It is idempotent.
func (s *shellConn) Close() error {
	if s == nil {
		return nil
	}
	s.closeOnce.Do(func() {
		s.closed.Store(true)
		s.mu.Lock()
		stop, stdin, session := s.stopWatch, s.stdin, s.session
		s.mu.Unlock()
		if stop != nil {
			stop()
		}
		if stdin != nil {
			_ = stdin.Close()
		}
		if session != nil {
			_ = session.Close()
		}
	})
	return nil
}

// WaitExit waits for the remote SSH session to report its exit status or for
// ctx to finish. It returns ok=false if ctx finishes first or the channel
// closed without an exit status.
func (s *shellConn) WaitExit(ctx context.Context) (int, bool) {
	if s == nil || s.waitDone == nil {
		return 0, false
	}
	if ctx == nil {
		<-s.waitDone
		return s.exitCode, s.hasExit
	}
	select {
	case <-s.waitDone:
		return s.exitCode, s.hasExit
	case <-ctx.Done():
		return 0, false
	}
}

var _ remote.ShellFS = (*Client)(nil)
var _ remote.ShellConn = (*shellConn)(nil)
var _ remote.ShellExitWaiter = (*shellConn)(nil)
