package ui

import (
	"context"
	"fmt"
	"time"

	mygo "github.com/egoist/mygo"
	"github.com/egoist/mygo/plugins/terminal"
	s "github.com/egoist/mygo/style"
	mgo "github.com/egoist/mygo/ui"

	"linux-file-look/internal/app"
	"linux-file-look/internal/remote"
)

func shellWindowTitle(sess *app.ShellSession) string {
	if sess == nil {
		return "Shell"
	}
	if sess.HostLabel != "" {
		return "Shell — " + sess.HostLabel + " — " + sess.Dir
	}
	return "Shell — " + sess.Dir
}

// shellWindowRoot is the root view of one remote shell window. Terminal
// emulation comes from MyGo's terminal plugin (libghostty-vt); this view only
// mounts it and owns the cleanup that ends the shell channel when the window
// closes.
func shellWindowRoot(sess *app.ShellSession, term *terminal.Terminal, exitedCode *mgo.Signal[*int], onClosed func()) func() {
	return func() {
		applyExplorerTheme()
		native := mygo.CurrentWindow()
		mgo.OnCleanup(func() {
			if onClosed != nil {
				onClosed()
			}
			_ = term.Close()
			sess.Close()
		})
		mgo.Column().Style(s.Width(s.Fill), s.Height(s.Fill), s.Gap(0)).Children(func() {
			if exitedCode != nil {
				mgo.Show(func() bool { return exitedCode.Get() != nil }, func() {
					mgo.Row().Style(
						s.Width(s.Fill), s.NoShrink(true), s.Padding(7, 12), s.Gap(8), s.Align(s.Center),
						s.Background(colBannerWarnBg), s.BorderWidth(0, 0, 1, 0), s.BorderColor(colDivider),
					).Children(func() {
						mgo.Icon(icoAlertTriangle).Style(s.FontSize(14), s.TextColor(s.Palette.Warning), s.NoShrink(true))
						mgo.Text(func() string {
							if code := exitedCode.Get(); code != nil {
								return fmt.Sprintf("远程 Shell 已退出（退出码 %d），内容仍可复制。", *code)
							}
							return ""
						}).Style(s.FontSize(12.5), s.TextColor(s.Palette.Warning), s.Grow(1), s.MinWidth(0))
						compactSecondaryButton("关闭窗口", func() {
							if native != nil && !native.IsDestroyed() {
								native.Close()
							}
						}).Style(s.Height(24), s.Padding(0, 10), s.FontSize(11.5))
					})
				})
			}
			terminal.View(term).Style(s.Width(s.Fill), s.Grow(1), s.MinHeight(0)).Focus()
		})
	}
}

// onShellOpened is the app's shell-opened hook. It creates one native terminal
// window for the new remote shell and keeps it until the shell ends or the app
// tears the session down. In a ui.Tester there is no native window, so only
// the app model is updated.
func (m *windowManager) onShellOpened(sess *app.ShellSession) {
	if m == nil || sess == nil || !m.focusOrPrepare(m.shells, sess.ID) {
		return
	}
	pos := m.nextCascadePoint()
	exitedCode := mgo.NewSignal[*int](nil)

	// OnExit runs on the terminal's goroutine. Clean exits (0) close the
	// window automatically; non-zero exits keep the terminal readable so the
	// user can copy error output before closing it.
	var win *mygo.Window
	ready := make(chan struct{})
	term, err := terminal.New(terminal.Options{
		Conn: sess.Conn,
		OnExit: func(code int) {
			<-ready
			if waiter, ok := sess.Conn.(remote.ShellExitWaiter); ok {
				waitCtx, cancel := context.WithTimeout(context.Background(), time.Second)
				rc, got := waiter.WaitExit(waitCtx)
				cancel()
				if got {
					code = rc
				}
			}
			if code == 0 {
				m.post(func() {
					if win != nil && !win.IsDestroyed() {
						win.Close()
					}
				})
				return
			}
			exitCopy := code
			m.post(func() {
				sess.MarkExited()
				exitedCode.Set(&exitCopy)
			})
		},
	})
	if err != nil {
		m.a.Notify(app.NoticeWarning, "无法打开 Shell", err.Error())
		sess.Close()
		return
	}

	opts := mygo.WindowOptions{
		Title:     shellWindowTitle(sess),
		Width:     920,
		Height:    560,
		MinWidth:  480,
		MinHeight: 300,
		Position:  &pos,
		Content:   mgo.View(shellWindowRoot(sess, term, exitedCode, func() { m.forgetShell(sess.ID) })),
	}
	win = mygo.NewWindow(opts)
	if win != nil && !win.IsDestroyed() {
		m.mu.Lock()
		m.shells[sess.ID] = win
		m.mu.Unlock()
	}
	close(ready)
	if win == nil || win.IsDestroyed() {
		_ = term.Close()
		sess.Close()
	}
}

// forgetShell removes a shell window from the manager table without closing
// it. Called from the terminal root's cleanup first.
func (m *windowManager) forgetShell(id string) {
	m.forgetWindowEntry(m.shells, id)
}

// onShellClosed is the app's shell-closed hook: the app closed a shell
// (disconnect, shutdown, or the terminal exiting), so close its native window
// if it is still open. A user-closed window has already forgotten its entry.
func (m *windowManager) onShellClosed(sess *app.ShellSession) {
	if m == nil || sess == nil {
		return
	}
	m.closeWindowEntry(m.shells, sess.ID)
}
