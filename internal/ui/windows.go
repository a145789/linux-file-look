package ui

import (
	"slices"
	"sync"
	"time"

	mygo "github.com/egoist/mygo"
	mgo "github.com/egoist/mygo/ui"

	"linux-file-look/internal/app"
	"linux-file-look/internal/preview"
)

// windowManager owns the native windows created for an App: peer browser
// windows and independent preview viewer windows.
// It lives beside the root view so handlers deep in the tree can open, focus
// and close windows without threading a manager through every component.
//
// All window creation, focus and close calls happen on the native UI thread.
// In a ui.Tester (no native window) the manager still tracks viewer/browser
// registrations only at the app model level and creates no native windows.
type windowManager struct {
	a *app.App

	mu           sync.Mutex
	native       bool
	browsers     map[string]*mygo.Window
	viewers      map[string]*mygo.Window
	shells       map[string]*mygo.Window
	dispatchers  map[string]windowDispatcher
	dispatcherID string
	cascade      int
}

// windowDispatcher carries one live browser window's main-thread scheduler.
// The manager keeps the scheduler on a surviving window when its host closes,
// so background results never depend on the startup window staying open.
type windowDispatcher struct {
	post  func(func())
	after func(time.Duration, func()) func()
}

var windowManagers sync.Map // *app.App -> *windowManager

// managerFor returns the one window manager of an App, creating it (and
// installing the viewer hooks on the app) on first use.
func managerFor(a *app.App) *windowManager {
	if existing, ok := windowManagers.Load(a); ok {
		return existing.(*windowManager)
	}
	m := &windowManager{
		a:           a,
		browsers:    make(map[string]*mygo.Window),
		viewers:     make(map[string]*mygo.Window),
		shells:      make(map[string]*mygo.Window),
		dispatchers: make(map[string]windowDispatcher),
	}
	actual, loaded := windowManagers.LoadOrStore(a, m)
	if loaded {
		return actual.(*windowManager)
	}
	a.SetViewerHooks(m.onViewerOpened, m.onViewerClosed)
	a.SetShellHooks(m.onShellOpened, m.onShellClosed)
	return m
}

// attachDispatcher records a browser root's main-thread scheduler. The first
// registered window (or the next survivor after its host closes) becomes the
// app's dispatcher; already registered peers stay available as fallbacks.
func (m *windowManager) attachDispatcher(windowID string, post func(func()), after func(time.Duration, func()) func()) {
	if m == nil || windowID == "" || post == nil || after == nil {
		return
	}
	m.mu.Lock()
	m.dispatchers[windowID] = windowDispatcher{post: post, after: after}
	attach := m.dispatcherID == "" || m.dispatcherID == windowID
	if attach {
		m.dispatcherID = windowID
	}
	m.mu.Unlock()
	if attach {
		m.a.Attach(post, after)
	}
}

// postThroughWindowManager dispatches fn onto an already-registered window
// manager's live browser dispatcher. It does not create a manager, so callers
// such as startDownloadDialogForEntry avoid package init cycles.
func postThroughWindowManager(a *app.App, fn func()) bool {
	if a == nil || fn == nil {
		return false
	}
	existing, ok := windowManagers.Load(a)
	if !ok {
		return false
	}
	return existing.(*windowManager).post(fn)
}

// post dispatches fn onto a live browser window's main-thread scheduler. It
// returns false when no browser dispatcher is registered.
func (m *windowManager) post(fn func()) bool {
	if m == nil || fn == nil {
		return false
	}
	m.mu.Lock()
	var post func(func())
	if m.dispatcherID != "" {
		post = m.dispatchers[m.dispatcherID].post
	}
	if post == nil {
		for _, d := range m.dispatchers {
			if d.post != nil {
				post = d.post
				break
			}
		}
	}
	m.mu.Unlock()
	if post == nil {
		return false
	}
	post(fn)
	return true
}

// attachBrowser registers the native window that is currently building the
// browser root. In a Tester there is no native window, so native creation
// stays disabled and the model remains inspectable.
func (m *windowManager) attachBrowser(win *app.BrowserWindow, native *mygo.Window) {
	if m == nil || native == nil {
		return
	}
	if native.IsDestroyed() {
		return
	}
	m.mu.Lock()
	m.native = true
	m.browsers[win.ID] = native
	m.mu.Unlock()
}

func (m *windowManager) browserNative(win *app.BrowserWindow) *mygo.Window {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.browsers[win.ID]
}

// originPosition returns a screen position near the browser that initiated a
// new window, falling back to the first live native browser. There is no
// privileged main window. Native window methods run without holding m.mu.
func (m *windowManager) originPosition() (int, int) {
	cur := mygo.CurrentWindow()
	if cur != nil && !cur.IsDestroyed() {
		m.mu.Lock()
		isBrowser := false
		for _, browser := range m.browsers {
			if browser == cur {
				isBrowser = true
				break
			}
		}
		m.mu.Unlock()
		if isBrowser {
			x, y := cur.Position()
			return x + 48, y + 48
		}
	}
	windows := m.a.BrowserWindows()
	entries := make([]*mygo.Window, 0, len(windows))
	m.mu.Lock()
	for _, win := range windows {
		if native := m.browsers[win.ID]; native != nil {
			entries = append(entries, native)
		}
	}
	m.mu.Unlock()
	for _, native := range entries {
		if native.IsDestroyed() {
			continue
		}
		b := native.Bounds()
		return b.X + 48, b.Y + 48
	}
	return 120, 90
}

func (m *windowManager) focusOrPrepare(table map[string]*mygo.Window, id string) bool {
	m.mu.Lock()
	if !m.native {
		m.mu.Unlock()
		return false
	}
	existing := table[id]
	m.mu.Unlock()
	if existing != nil {
		if !existing.IsDestroyed() {
			focusNative(existing)
			return false
		}
		m.mu.Lock()
		if table[id] == existing {
			delete(table, id)
		}
		m.mu.Unlock()
	}
	return true
}

func (m *windowManager) nextCascadePoint() mygo.Point {
	bx, by := m.originPosition()
	m.mu.Lock()
	m.cascade++
	off := 26 * ((m.cascade-1)%6 + 1)
	m.mu.Unlock()
	return mygo.Point{X: bx + off, Y: by + off}
}

func (m *windowManager) forgetWindowEntry(table map[string]*mygo.Window, id string) {
	m.mu.Lock()
	delete(table, id)
	m.mu.Unlock()
}

func (m *windowManager) closeWindowEntry(table map[string]*mygo.Window, id string) {
	m.mu.Lock()
	w := table[id]
	delete(table, id)
	m.mu.Unlock()
	if w != nil {
		w.Close()
	}
}

func focusNative(w *mygo.Window) {
	if w == nil {
		return
	}
	if w.IsMinimized() {
		w.Restore()
	}
	w.Focus()
}

// openBrowserWindow shows a new browser window at pos (or cascaded from its
// initiator when pos is nil). It is a no-op without a native window.
func (m *windowManager) openBrowserWindow(win *app.BrowserWindow, pos *mygo.Point) {
	if m == nil || win == nil || !m.focusOrPrepare(m.browsers, win.ID) {
		return
	}
	if pos == nil {
		p := m.nextCascadePoint()
		pos = &p
	}

	opts := mygo.WindowOptions{
		Title:     "Linux File Look",
		Width:     1180,
		Height:    760,
		MinWidth:  860,
		MinHeight: 560,
		Position:  pos,
		Content:   mgo.View(browserRoot(m.a, win, false)),
	}
	nw := mygo.NewWindow(opts)
	if nw == nil || nw.IsDestroyed() {
		if nw != nil {
			m.mu.Lock()
			if m.browsers[win.ID] == nw {
				delete(m.browsers, win.ID)
			}
			m.mu.Unlock()
		}
		return
	}
	m.mu.Lock()
	if nw.IsDestroyed() {
		m.mu.Unlock()
		return
	}
	m.browsers[win.ID] = nw
	m.mu.Unlock()
}

// openDirectoryInNewWindow asks the app for an independent browser window
// with one tab at dir and shows it in a native window. The app registers the
// model first, so under a ui.Tester (no native window) the new window is
// still observable through App.BrowserWindows. It returns the new window, or
// nil when the app refused (for example while disconnected).
func (m *windowManager) openDirectoryInNewWindow(dir string) *app.BrowserWindow {
	if m == nil || m.a == nil {
		return nil
	}
	nw := m.a.OpenDirectoryInNewWindow(dir)
	if nw == nil {
		return nil
	}
	m.openBrowserWindow(nw, nil)
	return nw
}

// duplicateTabInNewWindow asks the app for a new peer window containing an
// independent copy of tab, then shows that window. The source window and tab
// stay open and unchanged.
func (m *windowManager) duplicateTabInNewWindow(tab *app.BrowserTab) *app.BrowserWindow {
	if m == nil || m.a == nil || tab == nil {
		return nil
	}
	nw := m.a.DuplicateTabInNewWindow(tab)
	if nw == nil {
		return nil
	}
	m.openBrowserWindow(nw, nil)
	return nw
}

// detachTab removes tab from win, creates its detached browser window and
// shows it at the drop position reported by ui.TabsBase.OnDragMissed. The
// pointer coordinate is in the source window's content; the new window is
// placed so its top-left sits near the pointer.
func (m *windowManager) detachTab(win *app.BrowserWindow, tab *app.BrowserTab, at mgo.Point) {
	if m == nil || win == nil || tab == nil {
		return
	}
	var pos *mygo.Point
	if native := m.browserNative(win); native != nil {
		x, y := native.Position()
		p := detachedPosition(x, y, at)
		pos = &p
	}
	m.moveTabToNewWindowAt(win, tab, pos)
}

// detachedPosition places a window torn out of the tab strip so its top-left
// sits near the pointer in the source window. Negative coordinates are kept:
// a secondary monitor may sit left of or above the primary one, and the
// detached window belongs on that monitor.
func detachedPosition(originX, originY int, at mgo.Point) mygo.Point {
	return mygo.Point{X: originX + int(at.X) - 64, Y: originY + int(at.Y) - 16}
}

// moveTabToNewWindow moves tab out of win into its own new peer window,
// cascading from the source when it came from a context-menu action. The
// source window closes only if moving the tab leaves it empty.
func (m *windowManager) moveTabToNewWindow(win *app.BrowserWindow, tab *app.BrowserTab) {
	m.moveTabToNewWindowAt(win, tab, nil)
}

func (m *windowManager) moveTabToNewWindowAt(win *app.BrowserWindow, tab *app.BrowserTab, pos *mygo.Point) {
	if m == nil || win == nil || tab == nil {
		return
	}
	newWin := win.DetachTab(tab)
	if newWin == nil {
		return
	}
	// Show the destination before closing a source left empty, so the new
	// window can still cascade from the source that initiated the move.
	m.openBrowserWindow(newWin, pos)
	if len(win.Tabs.Peek()) == 0 {
		m.closeBrowserWindow(win)
	}
}

// moveTabToEnd handles a tab dropped on the strip beside the tab list, as
// past the last tab's right edge or on the "+" button: the strip still
// stands for the end of the row, so the tab moves behind the last one and
// becomes active, as ui.TabsBase does for a drop past the last tab's middle.
func (m *windowManager) moveTabToEnd(win *app.BrowserWindow, tab *app.BrowserTab) {
	if m == nil || win == nil || tab == nil {
		return
	}
	tabs := win.Tabs.Peek()
	from := slices.Index(tabs, tab)
	if from < 0 {
		return
	}
	if from != len(tabs)-1 {
		win.MoveTab(from, len(tabs))
	}
	win.Active.Set(len(tabs) - 1)
}

// closeTab removes a tab from win. Every browser window follows the same rule:
// closing its last tab closes that window, and its cleanup removes the model.
func (m *windowManager) closeTab(win *app.BrowserWindow, i int) {
	if m == nil || win == nil {
		return
	}
	tabs := win.Tabs.Peek()
	if i < 0 || i >= len(tabs) {
		return
	}
	if len(tabs) <= 1 {
		m.mu.Lock()
		native := m.browsers[win.ID]
		m.mu.Unlock()
		if native != nil && !native.IsDestroyed() {
			// Ask the native window to close without removing its last tab
			// first: if OnClose prevents closing and the user cancels, the tab
			// and status bar stay intact. On confirmation, root cleanup calls
			// browserClosed.
			native.Close()
			return
		}
		win.CloseTab(i)
		m.browserClosed(win)
		return
	}
	win.CloseTab(i)
}

// closeBrowserWindow closes one browser window and its tabs.
func (m *windowManager) closeBrowserWindow(win *app.BrowserWindow) {
	if m == nil || win == nil {
		return
	}
	m.mu.Lock()
	native := m.browsers[win.ID]
	m.mu.Unlock()
	// Close the native window first and let its cleanup (browserClosed) remove
	// the map entries. Deleting here first would let a re-entrant close skip
	// the native window and run the model cleanup twice.
	if native != nil && !native.IsDestroyed() {
		native.Close()
		return
	}
	m.browserClosed(win)
}

// browserClosed is the cleanup of any browser window root: the user closed it,
// the manager closed it, or its last tab went away. It removes only that
// window, handing the app-level dispatcher to a surviving peer if necessary.
// Removing the last browser window shuts down the app and its previews.
func (m *windowManager) browserClosed(win *app.BrowserWindow) {
	if m == nil || win == nil {
		return
	}
	m.mu.Lock()
	delete(m.browsers, win.ID)
	delete(m.dispatchers, win.ID)
	var next windowDispatcher
	nextID := ""
	if m.dispatcherID == win.ID {
		for id, dispatcher := range m.dispatchers {
			nextID, next = id, dispatcher
			break
		}
		m.dispatcherID = nextID
	}
	m.mu.Unlock()
	if nextID != "" {
		m.a.Attach(next.post, next.after)
	}
	m.a.RemoveBrowserWindow(win)
	if len(m.a.BrowserWindows()) == 0 {
		windowManagers.Delete(m.a)
	}
}

// onViewerOpened is the app's viewer-opened hook. It opens a native window for
// a new viewer or focuses the existing one for the same remote file.
func (m *windowManager) onViewerOpened(v *app.Viewer, created bool) {
	if m == nil || v == nil || !m.focusOrPrepare(m.viewers, v.ID) || !created {
		return
	}
	kind := v.Kind()
	width, height := 860, 700
	switch kind {
	case preview.KindVideo:
		width, height = 960, 640
	case preview.KindAudio:
		width, height = 560, 360
	case preview.KindImage:
		width, height = 900, 660
	case preview.KindText:
		width, height = 860, 700
	}
	pos := m.nextCascadePoint()

	title := v.Entry().Name + " — Linux File Look"
	vw := v
	opts := mygo.WindowOptions{
		Title:     title,
		Width:     width,
		Height:    height,
		MinWidth:  460,
		MinHeight: 340,
		Position:  &pos,
		Content:   mgo.View(viewerRootFor(m.a, vw, func() { m.forgetViewer(vw.ID) })),
	}
	nw := mygo.NewWindow(opts)
	if nw == nil || nw.IsDestroyed() {
		return
	}
	m.mu.Lock()
	if nw.IsDestroyed() {
		m.mu.Unlock()
		return
	}
	m.viewers[v.ID] = nw
	m.mu.Unlock()
}

// forgetViewer removes a viewer's native window from the manager's table
// without closing it. Called from the viewer root's own cleanup first.
func (m *windowManager) forgetViewer(id string) {
	m.forgetWindowEntry(m.viewers, id)
}

// onViewerClosed is the app's viewer-closed hook: the app closed a viewer
// (disconnect, shutdown, or the user closing its window), so close the native
// window if it is still open. A user-closed window has already forgotten its
// entry in the root cleanup, making this a no-op.
func (m *windowManager) onViewerClosed(v *app.Viewer) {
	if m == nil || v == nil {
		return
	}
	m.closeWindowEntry(m.viewers, v.ID)
}
