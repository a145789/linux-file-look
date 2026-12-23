package ui

import (
	mygo "github.com/egoist/mygo"
	"github.com/egoist/mygo/plugins/terminal"
	s "github.com/egoist/mygo/style"
	mgo "github.com/egoist/mygo/ui"

	"linux-file-look/internal/app"
)

// shellWindowRoot is the root view of one remote shell window. Terminal
// emulation comes from MyGo's terminal plugin (libghostty-vt); this view only
// mounts it and owns the cleanup that ends the shell channel when the window
// closes.
func shellWindowRoot(sess *app.ShellSession, term *terminal.Terminal, onClosed func()) func() {
	return func() {
		applyExplorerTheme()
		mgo.OnCleanup(func() {
			if onClosed != nil {
				onClosed()
			}
			_ = term.Close()
			sess.Close()
		})
		terminal.View(term).Style(s.Width(s.Fill), s.Height(s.Fill)).Focus()
	}
}

// onShellOpened is the app's shell-opened hook. It creates one native terminal
// window for the new remote shell and keeps it until the shell ends or the app
// tears the session down. In a ui.Tester there is no native window, so only
// the app model is updated.
func (m *windowManager) onShellOpened(sess *app.ShellSession) {
	if m == nil || sess == nil {
		return
	}
	m.mu.Lock()
	if !m.native {
		m.mu.Unlock()
		return
	}
	existing := m.shells[sess.ID]
	m.mu.Unlock()
	if existing != nil {
		if !existing.IsDestroyed() {
			focusNative(existing)
			return
		}
		m.mu.Lock()
		if m.shells[sess.ID] == existing {
			delete(m.shells, sess.ID)
		}
		m.mu.Unlock()
	}

	bx, by := m.originPosition()
	m.mu.Lock()
	m.cascade++
	off := 26 * ((m.cascade-1)%6 + 1)
	m.mu.Unlock()

	// OnExit runs on the terminal's goroutine. Wait until the native window
	// exists before closing it, and let the root cleanup close the session on
	// the UI thread.
	var win *mygo.Window
	ready := make(chan struct{})
	term, err := terminal.New(terminal.Options{
		Conn: sess.Conn,
		OnExit: func(int) {
			<-ready
			if win != nil && !win.IsDestroyed() {
				win.Close()
			}
		},
	})
	if err != nil {
		m.a.Notify(app.NoticeWarning, "无法打开 Shell", err.Error())
		sess.Close()
		return
	}

	opts := mygo.WindowOptions{
		Title:     "Shell — " + sess.Dir,
		Width:     920,
		Height:    560,
		MinWidth:  480,
		MinHeight: 300,
		Position:  &mygo.Point{X: bx + off, Y: by + off},
		Content:   mgo.View(shellWindowRoot(sess, term, func() { m.forgetShell(sess.ID) })),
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
	m.mu.Lock()
	delete(m.shells, id)
	m.mu.Unlock()
}

// onShellClosed is the app's shell-closed hook: the app closed a shell
// (disconnect, shutdown, or the terminal exiting), so close its native window
// if it is still open. A user-closed window has already forgotten its entry.
func (m *windowManager) onShellClosed(sess *app.ShellSession) {
	if m == nil || sess == nil {
		return
	}
	m.mu.Lock()
	win := m.shells[sess.ID]
	delete(m.shells, sess.ID)
	m.mu.Unlock()
	if win != nil {
		win.Close()
	}
}
