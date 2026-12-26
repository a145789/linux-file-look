package app

import (
	"errors"
	"path"
	"sort"
	"strings"

	"linux-file-look/internal/remote"
)

// ShellSession is one explicitly opened interactive remote shell. It is
// independent of browser tabs and preview viewers: closing it ends only its
// SSH shell channel. All fields except Conn are owned by the UI thread.
type ShellSession struct {
	app       *App
	ID        string
	Dir       string
	HostLabel string
	Conn      remote.ShellConn
	order     int
	closed    bool
	exited    bool
}

// SetShellHooks installs the UI layer's callbacks for opening and closing
// terminal windows. Both hooks run on the UI thread. A nil hook disables the
// notification.
func (a *App) SetShellHooks(opened func(*ShellSession), closed func(*ShellSession)) {
	a.shellOpen = opened
	a.shellClosed = closed
}

// OpenShell starts an interactive shell in the remote directory dir. The
// network work runs in the background; on success the new session is
// registered and announced through SetShellHooks' opened callback. A failure
// is reported as a passive warning notice. This is the only app entry point
// that opens a remote shell, and it never changes the read-only browsing path.
func (a *App) OpenShell(dir string) error {
	if a.closed {
		return errors.New("应用正在退出")
	}
	if a.Phase.Peek() != PhaseConnected || a.sessionFS == nil {
		return errors.New("请先连接")
	}
	if dir == "" || !path.IsAbs(dir) || strings.ContainsRune(dir, 0) {
		return errors.New("shell 目录必须是绝对 POSIX 路径")
	}
	dir = path.Clean(dir)
	shellFS, ok := a.sessionFS.(remote.ShellFS)
	if !ok {
		return errors.New("当前连接不支持打开 Shell")
	}
	ctx := a.connCtx
	if ctx == nil {
		return errors.New("连接尚未就绪")
	}
	gen := a.gen
	hostLabel := ""
	if a.activeProfile != nil {
		hostLabel = a.activeProfile.Username + "@" + a.activeProfile.Host
	}

	a.background.Add(1)
	go func() {
		defer a.background.Done()
		conn, err := shellFS.OpenShell(ctx, dir)
		if ctx.Err() != nil {
			if conn != nil {
				_ = conn.Close()
			}
			return
		}
		a.dispatch(func() {
			if a.closed || gen != a.gen || a.Phase.Peek() != PhaseConnected || ctx.Err() != nil {
				if conn != nil {
					_ = conn.Close()
				}
				return
			}
			if err != nil {
				a.logf("shell open failed dir=%q kind=%s err=%v", dir, remote.KindOf(err), err)
				a.Notify(NoticeWarning, "无法打开 Shell", friendlyError(err))
				return
			}
			if conn == nil {
				a.Notify(NoticeWarning, "无法打开 Shell", "未返回终端会话")
				return
			}
			a.shellSeq++
			s := &ShellSession{
				app:       a,
				ID:        a.makeID("shell"),
				Dir:       dir,
				HostLabel: hostLabel,
				Conn:      conn,
				order:     a.shellSeq,
			}
			a.shells[s.ID] = s
			a.logf("shell opened id=%s dir=%q", s.ID, dir)
			if hook := a.shellOpen; hook != nil {
				hook(s)
			}
		})
	}()
	return nil
}

// Shells returns a snapshot of the open shell sessions in creation order.
func (a *App) Shells() []*ShellSession {
	out := make([]*ShellSession, 0, len(a.shells))
	for _, s := range a.shells {
		out = append(out, s)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].order < out[j].order })
	return out
}

func (a *App) closeAllShells() {
	if len(a.shells) == 0 {
		return
	}
	ids := make([]string, 0, len(a.shells))
	for id := range a.shells {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		if s := a.shells[id]; s != nil {
			s.Close()
		}
	}
}

// ActiveShellCount returns the number of shell sessions that are still open
// and have not reported a remote exit.
func (a *App) ActiveShellCount() int {
	n := 0
	for _, s := range a.shells {
		if s != nil && !s.closed && !s.exited {
			n++
		}
	}
	return n
}

// MarkExited records that the remote shell process has exited while keeping
// the terminal window open (for example, so non-zero exit output can be copied).
// It runs on the UI thread.
func (s *ShellSession) MarkExited() {
	if s == nil {
		return
	}
	s.exited = true
}

// Close ends this shell session and removes it from the app. It is idempotent
// and runs on the UI thread, for example when its terminal window closes.
func (s *ShellSession) Close() {
	if s == nil || s.closed {
		return
	}
	s.closed = true
	a := s.app
	if s.Conn != nil {
		_ = s.Conn.Close()
	}
	delete(a.shells, s.ID)
	a.logf("shell closed id=%s dir=%q", s.ID, s.Dir)
	if hook := a.shellClosed; hook != nil {
		hook(s)
	}
}
