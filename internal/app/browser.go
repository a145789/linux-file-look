package app

import (
	"context"
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/egoist/mygo/ui"

	"linux-file-look/internal/remote"
)

// BrowserWindow is one top-level file browsing window. A window holds an
// ordered list of tabs and the index of the chosen one. New creates the first
// window so the application starts with somewhere to browse; windows created
// later by OpenDirectoryInNewWindow and DetachTab are peers with no owning or
// primary window. All browser windows of an App share its single SSH/SFTP
// session.
type BrowserWindow struct {
	app *App
	ID  string

	// Tabs and Active are the reactive model the tab strip and the list pane
	// bind to. Active is owned by the tab strip (ui.TabsBase) while the user
	// clicks, closes or reorders tabs; the model keeps the list in step.
	Tabs   *ui.Signal[[]*BrowserTab]
	Active *ui.Signal[int]
}

func equalTabLists(a, b []*BrowserTab) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// BrowserTab owns the browsing state of one tab: its remote path, directory
// listing, loading state, history, selection and sort order. Tabs can move
// between windows without losing that state.
type BrowserTab struct {
	app    *App
	window *BrowserWindow
	ID     string

	CurrentPath *ui.Signal[string]
	Entries     *ui.Signal[[]remote.Entry]
	NavPhase    *ui.Signal[NavPhase]
	NavError    *ui.Signal[string]
	Selected    *ui.Set[string]
	CanBack     *ui.Signal[bool]
	CanForward  *ui.Signal[bool]
	SortOrder   *ui.Signal[ui.SortOrder]

	// allEntries is the full read-only listing. Entries may share its backing
	// array when FilterHidden keeps every entry, so neither slice may be
	// modified in place; SortEntries works on its own copy.
	allEntries     []remote.Entry
	back           []string
	forward        []string
	lastSelection  []string
	lastPath       string
	navReq         uint64
	navCancel      context.CancelFunc
	activateSeq    uint64
	activateCancel context.CancelFunc
	closed         bool
}

func newBrowserTab(a *App) *BrowserTab {
	return &BrowserTab{
		app:         a,
		ID:          a.makeID("tab"),
		CurrentPath: ui.NewSignal(""),
		Entries:     ui.NewSignalFunc([]remote.Entry{}, slices.Equal),
		NavPhase:    ui.NewSignal(NavIdle),
		NavError:    ui.NewSignal(""),
		Selected:    ui.NewSet[string](),
		CanBack:     ui.NewSignal(false),
		CanForward:  ui.NewSignal(false),
		SortOrder:   ui.NewSignal(DefaultSortOrder()),
	}
}

func newBrowserWindow(a *App) *BrowserWindow {
	w := &BrowserWindow{
		app:    a,
		ID:     a.makeID("win"),
		Active: ui.NewSignal(0),
	}
	w.Tabs = ui.NewSignalFunc([]*BrowserTab{}, equalTabLists)
	return w
}

func (a *App) makeID(prefix string) string {
	a.nextID++
	return fmt.Sprintf("%s-%d", prefix, a.nextID)
}

// BrowserWindows returns the open browser windows in creation order. The
// returned slice is a copy. No position carries special ownership or closing
// privileges: the first window is simply the one New created at startup.
func (a *App) BrowserWindows() []*BrowserWindow {
	return append([]*BrowserWindow(nil), a.windows...)
}

// ActiveTab returns the chosen tab of the window, reading the window's signals
// reactively. It returns nil for an empty window, which can only happen
// transiently before the UI closes a window whose last tab was closed or
// moved away.
func (w *BrowserWindow) ActiveTab() *BrowserTab {
	tabs := w.Tabs.Get()
	i := w.Active.Get()
	if i < 0 || i >= len(tabs) {
		return nil
	}
	return tabs[i]
}

// ActiveTabPeek is ActiveTab without following signals, for handlers and
// methods called on the UI thread.
func (w *BrowserWindow) ActiveTabPeek() *BrowserTab {
	if w == nil {
		return nil
	}
	tabs := w.Tabs.Peek()
	i := w.Active.Peek()
	if i < 0 || i >= len(tabs) {
		return nil
	}
	return tabs[i]
}

// AddTab creates a new tab at the remote home directory (or leaves it empty
// while disconnected), appends it and chooses it. It returns the new tab.
func (w *BrowserWindow) AddTab() *BrowserTab {
	a := w.app
	t := newBrowserTab(a)
	t.window = w
	tabs := append(append([]*BrowserTab(nil), w.Tabs.Peek()...), t)
	w.Tabs.Set(tabs)
	w.Active.Set(len(tabs) - 1)
	if a.Phase.Peek() == PhaseConnected && a.sessionFS != nil && !a.closed {
		start := a.HomePath.Peek()
		if start == "" {
			start = "/"
		}
		t.lastPath = start
		t.CurrentPath.Set(start)
		t.startLoad(a.gen, start, false)
	}
	return t
}

// OpenDirectoryInNewWindow creates an independent peer browser window holding a
// single new tab at dir and starts loading it. The window shares the App's
// connection (the same SSH/SFTP session and generation) with the existing
// windows, but has its own tabs, history, selection and browsing state; the
// source window and its tabs are left untouched. It returns nil when the app
// is not connected or dir is not an absolute remote path. The UI layer shows
// the returned window in a native window of its own.
func (a *App) OpenDirectoryInNewWindow(dir string) *BrowserWindow {
	if a == nil || a.closed || a.Phase.Peek() != PhaseConnected || a.sessionFS == nil {
		return nil
	}
	if dir == "" || !strings.HasPrefix(dir, "/") {
		return nil
	}
	cleaned := path.Clean(dir)
	if !strings.HasPrefix(cleaned, "/") {
		return nil
	}
	w := newBrowserWindow(a)
	t := newBrowserTab(a)
	t.window = w
	w.Tabs.Set([]*BrowserTab{t})
	w.Active.Set(0)
	t.lastPath = cleaned
	t.CurrentPath.Set(cleaned)
	a.windows = append(a.windows, w)
	a.logf("directory window opened window=%s tab=%s path=%q", w.ID, t.ID, cleaned)
	t.startLoad(a.gen, cleaned, false)
	return w
}

// MoveTab reorders the tab list: the tab at from moves before the tab at to
// (to == len(tabs) means the end), matching ui.TabsBase.Reorder. The tab
// strip sets Active to follow the chosen tab after this returns.
func (w *BrowserWindow) MoveTab(from, to int) {
	tabs := w.Tabs.Peek()
	if from < 0 || from >= len(tabs) {
		return
	}
	w.Tabs.Set(ui.MoveItems(tabs, []int{from}, to))
}

// CloseTab removes the tab at index and cancels its work. Closing a window's
// last tab leaves it transiently empty; the UI layer applies the same rule to
// every browser window and closes an empty window. The compatibility tab is
// rebound to another live tab, if one remains.
func (w *BrowserWindow) CloseTab(i int) {
	tabs := append([]*BrowserTab(nil), w.Tabs.Peek()...)
	if i < 0 || i >= len(tabs) {
		return
	}
	t := tabs[i]
	t.close()
	tabs = append(tabs[:i], tabs[i+1:]...)
	active := w.Active.Peek()
	if len(tabs) == 0 {
		w.Tabs.Set(tabs)
		w.Active.Set(0)
		w.app.rebindLegacyTabIfClosed(t, nil)
		return
	}
	if i < active {
		active--
	} else if i == active && active >= len(tabs) {
		active = len(tabs) - 1
	}
	if active < 0 {
		active = 0
	}
	w.Tabs.Set(tabs)
	w.Active.Set(active)
	w.app.rebindLegacyTabIfClosed(t, tabs[0])
}

// DetachTab removes t from the window and returns a new detached window that
// holds only t, preserving its path, listing, history, selection and sort
// order. The source window may become transiently empty; the UI layer closes
// any empty browser window, including the startup window. The UI layer shows
// the returned window at the drop position.
func (w *BrowserWindow) DetachTab(t *BrowserTab) *BrowserWindow {
	if t == nil {
		return nil
	}
	tabs := append([]*BrowserTab(nil), w.Tabs.Peek()...)
	idx := -1
	for i, cand := range tabs {
		if cand == t {
			idx = i
			break
		}
	}
	if idx < 0 {
		return nil
	}
	a := w.app
	tabs = append(tabs[:idx], tabs[idx+1:]...)
	active := w.Active.Peek()
	if idx < active {
		active--
	} else if idx == active && active >= len(tabs) {
		active = len(tabs) - 1
	}
	if active < 0 {
		active = 0
	}
	w.Tabs.Set(tabs)
	w.Active.Set(active)

	nw := newBrowserWindow(a)
	nw.Tabs.Set([]*BrowserTab{t})
	nw.Active.Set(0)
	t.window = nw
	a.windows = append(a.windows, nw)
	if len(tabs) > 0 {
		a.rebindLegacyTabIfClosed(t, tabs[0])
	} else {
		a.rebindLegacyTabIfClosed(t, nil)
	}
	a.logf("tab detached tab=%s from=%s to=%s", t.ID, w.ID, nw.ID)
	return nw
}

// RemoveBrowserWindow forgets a browser window that was closed, cancelling
// any work its tabs still have in flight. Every browser window is removable.
// Closing the last one shuts the app's shared session and pending work down;
// closing one while peers remain leaves their work and the session untouched.
func (a *App) RemoveBrowserWindow(w *BrowserWindow) {
	if w == nil {
		return
	}
	removed := false
	for i, cand := range a.windows {
		if cand == w {
			a.windows = append(a.windows[:i], a.windows[i+1:]...)
			removed = true
			break
		}
	}
	closedLegacy := false
	tabs := append([]*BrowserTab(nil), w.Tabs.Peek()...)
	for _, t := range tabs {
		if t == a.legacyTab {
			closedLegacy = true
		}
		t.close()
	}
	if closedLegacy {
		a.bindLegacyTab(a.firstOpenTab())
	}
	if removed && len(a.windows) == 0 {
		a.Shutdown()
	}
}

func (t *BrowserTab) close() {
	if t == nil || t.closed {
		return
	}
	t.closed = true
	t.cancelWork()
}

// cancelWork stops navigation and symlink resolution for this tab and
// invalidates any result still in flight.
func (t *BrowserTab) cancelWork() {
	if t.navCancel != nil {
		t.navCancel()
		t.navCancel = nil
	}
	t.app.cancelPreviewBatchesForTab(t)
	t.navReq++
	if t.activateCancel != nil {
		t.activateCancel()
		t.activateCancel = nil
	}
	t.activateSeq++
}

// cancelActivation cancels only a pending symlink resolution.
func (t *BrowserTab) cancelActivation() {
	if t.activateCancel != nil {
		t.activateCancel()
		t.activateCancel = nil
	}
	t.activateSeq++
}

// setLastSelection records the normalized selection and mirrors it to the
// legacy App field while this is the legacy tab.
func (t *BrowserTab) setLastSelection(keys []string) {
	t.lastSelection = keys
	if t == t.app.legacyTab {
		t.app.lastSelection = keys
	}
}

// bindLegacyTab points the App's single-tab compatibility signals at t.
func (a *App) bindLegacyTab(t *BrowserTab) {
	a.legacyTab = t
	if t == nil {
		return
	}
	a.CurrentPath = t.CurrentPath
	a.Entries = t.Entries
	a.NavPhase = t.NavPhase
	a.NavError = t.NavError
	a.Selected = t.Selected
	a.CanBack = t.CanBack
	a.CanForward = t.CanForward
	a.lastSelection = t.lastSelection
}

// rebindLegacyTabIfClosed rebinds the single-tab compatibility layer when its
// tab was closed or moved away. It prefers the candidate in the source window
// and otherwise falls back to the first live tab of any remaining window.
func (a *App) rebindLegacyTabIfClosed(closed *BrowserTab, candidate *BrowserTab) {
	if a.legacyTab != closed {
		return
	}
	if candidate != nil && !candidate.closed {
		a.bindLegacyTab(candidate)
		return
	}
	a.bindLegacyTab(a.firstOpenTab())
}

// firstOpenTab returns the first live tab in creation order. It is only a
// fallback for the compatibility layer, not a privileged window.
func (a *App) firstOpenTab() *BrowserTab {
	for _, w := range a.windows {
		if t := w.ActiveTabPeek(); t != nil && !t.closed {
			return t
		}
		for _, t := range w.Tabs.Peek() {
			if !t.closed {
				return t
			}
		}
	}
	return nil
}

// primaryTab is the tab the legacy App methods operate on. It is the
// compatibility tab while it is live, or the first live tab of any remaining
// browser window.
func (a *App) primaryTab() *BrowserTab {
	if a.legacyTab != nil && !a.legacyTab.closed {
		return a.legacyTab
	}
	if t := a.firstOpenTab(); t != nil {
		a.bindLegacyTab(t)
		return t
	}
	return nil
}
