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

	dirCache   *windowDirCache
	closedTabs []string
}

// equalTabLists replaced with slices.Equal.

// BrowserViewMode selects how a tab lays out its current directory listing.
// List is the detailed table; LargeIcons is the thumbnail-first grid.
type BrowserViewMode uint8

const (
	ViewList BrowserViewMode = iota
	ViewLargeIcons
)

// DefaultViewMode is the initial layout for a new tab.
func DefaultViewMode() BrowserViewMode {
	return ViewList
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
	ViewMode    *ui.Signal[BrowserViewMode]
	FilterQuery    *ui.Signal[string]
	FilterOpen     *ui.Signal[bool]
	FilterFocusSeq *ui.Signal[uint64]

	ListScroll *ui.ScrollState
	GridScroll *ui.ScrollState

	// allEntries is the full read-only listing. Entries may share its backing
	// array when FilterHidden keeps every entry, so neither slice may be
	// modified in place; SortEntries works on its own copy.
	allEntries     []remote.Entry
	scrollMem      *scrollMemory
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
		app:            a,
		ID:             a.makeID("tab"),
		CurrentPath:    ui.NewSignal(""),
		Entries:        ui.NewSignalFunc([]remote.Entry{}, slices.Equal),
		NavPhase:       ui.NewSignal(NavIdle),
		NavError:       ui.NewSignal(""),
		Selected:       ui.NewSet[string](),
		CanBack:        ui.NewSignal(false),
		CanForward:     ui.NewSignal(false),
		SortOrder:      ui.NewSignal(DefaultSortOrder()),
		ViewMode:       ui.NewSignal(DefaultViewMode()),
		FilterQuery:    ui.NewSignal(""),
		FilterOpen:     ui.NewSignal(false),
		FilterFocusSeq: ui.NewSignal(uint64(0)),
		ListScroll:     ui.NewScrollState(),
		GridScroll:     ui.NewScrollState(),
		scrollMem:      newScrollMemory(),
	}
}

func newBrowserWindow(a *App) *BrowserWindow {
	w := &BrowserWindow{
		app:      a,
		ID:       a.makeID("win"),
		Active:   ui.NewSignal(0),
		dirCache: newWindowDirCache(),
	}
	w.Tabs = ui.NewSignalFunc([]*BrowserTab{}, slices.Equal)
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
// while disconnected), inheriting the active tab's view mode and sort order.
func (w *BrowserWindow) AddTab() *BrowserTab {
	a := w.app
	t := newBrowserTab(a)
	t.window = w
	if cur := w.ActiveTabPeek(); cur != nil && !cur.closed {
		t.ViewMode.Set(cur.ViewMode.Peek())
		t.SortOrder.Set(cur.SortOrder.Peek())
	}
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

// OpenTabAt opens a new tab inside w at the given absolute POSIX directory.
func (w *BrowserWindow) OpenTabAt(dir string) *BrowserTab {
	if w == nil {
		return nil
	}
	a := w.app
	if a == nil || a.closed || a.Phase.Peek() != PhaseConnected || a.sessionFS == nil {
		return nil
	}
	if dir == "" || strings.IndexByte(dir, 0) >= 0 || !strings.HasPrefix(dir, "/") {
		return nil
	}
	cleaned := path.Clean(dir)
	if !strings.HasPrefix(cleaned, "/") {
		return nil
	}
	t := newBrowserTab(a)
	t.window = w
	if cur := w.ActiveTabPeek(); cur != nil && !cur.closed {
		t.ViewMode.Set(cur.ViewMode.Peek())
		t.SortOrder.Set(cur.SortOrder.Peek())
	}
	tabs := append(append([]*BrowserTab(nil), w.Tabs.Peek()...), t)
	w.Tabs.Set(tabs)
	w.Active.Set(len(tabs) - 1)
	t.lastPath = cleaned
	t.CurrentPath.Set(cleaned)
	t.startLoad(a.gen, cleaned, false)
	return t
}

// ReopenClosedTab reopens the most recently closed directory tab in w.
func (w *BrowserWindow) ReopenClosedTab() *BrowserTab {
	if w == nil || len(w.closedTabs) == 0 {
		return nil
	}
	dir := w.closedTabs[len(w.closedTabs)-1]
	w.closedTabs = w.closedTabs[:len(w.closedTabs)-1]
	return w.OpenTabAt(dir)
}

func (w *BrowserWindow) recordClosedTab(t *BrowserTab) {
	if w == nil || t == nil {
		return
	}
	p := t.CurrentPath.Peek()
	if !strings.HasPrefix(p, "/") {
		return
	}
	const maxClosedTabs = 10
	w.closedTabs = append(w.closedTabs, p)
	if len(w.closedTabs) > maxClosedTabs {
		w.closedTabs = append([]string(nil), w.closedTabs[len(w.closedTabs)-maxClosedTabs:]...)
	}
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
	if dir == "" || strings.IndexByte(dir, 0) >= 0 || !strings.HasPrefix(dir, "/") {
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

// tabWindow returns the open window that currently holds tab and its index.
// It returns nil when tab is nil, closed, or no longer belongs to a window.
func (a *App) tabWindow(tab *BrowserTab) (*BrowserWindow, int) {
	if a == nil || a.closed || tab == nil || tab.closed {
		return nil, -1
	}
	for _, w := range a.windows {
		if i := slices.Index(w.Tabs.Peek(), tab); i >= 0 {
			return w, i
		}
	}
	return nil, -1
}

// cloneBrowserTab makes an independent tab in dest with a snapshot of source's
// browsing state. Loaded listings are immutable snapshots and may be shared;
// history, selection snapshots and signals are copied so either tab can
// navigate, refresh or close without disturbing the other. A loading source
// has no completed snapshot to copy, so its copy loads the same path
// independently and returns that target for the caller to start after the tab
// is registered in its window.
func cloneBrowserTab(a *App, source *BrowserTab, dest *BrowserWindow) (*BrowserTab, string) {
	clone := newBrowserTab(a)
	clone.window = dest
	clone.SortOrder.Set(source.SortOrder.Peek())
	clone.ViewMode.Set(source.ViewMode.Peek())
	clone.CurrentPath.Set(source.CurrentPath.Peek())
	clone.lastPath = source.lastPath
	clone.back = slices.Clone(source.back)
	clone.forward = slices.Clone(source.forward)
	clone.scrollMem = source.scrollMem.Clone()
	clone.ListScroll.ScrollTo(0, readScrollY(source.ListScroll))
	clone.GridScroll.ScrollTo(0, readScrollY(source.GridScroll))
	clone.updateHistorySignals()

	if source.NavPhase.Peek() == NavLoading {
		target := source.CurrentPath.Peek()
		if strings.HasPrefix(target, "/") && a.Phase.Peek() == PhaseConnected && a.sessionFS != nil {
			return clone, target
		}
		clone.NavPhase.Set(NavIdle)
		return clone, ""
	}

	clone.allEntries = source.allEntries
	visible := FilterHidden(source.allEntries, a.ShowHidden.Peek())
	clone.Entries.Set(visible)
	clone.NavPhase.Set(source.NavPhase.Peek())
	clone.NavError.Set(source.NavError.Peek())
	clone.Selected.Replace(source.Selected.PeekKeys()...)
	clone.setLastSelection(slices.Clone(source.lastSelection))
	return clone, ""
}

// DuplicateTab creates an independent copy of source immediately to its right
// in the same window and selects the copy. The source stays in place and keeps
// its own state. A copy of a loading tab starts its own load of that path.
func (a *App) DuplicateTab(source *BrowserTab) *BrowserTab {
	w, idx := a.tabWindow(source)
	if w == nil {
		return nil
	}
	clone, loadTarget := cloneBrowserTab(a, source, w)
	w.Tabs.Set(slices.Insert(slices.Clone(w.Tabs.Peek()), idx+1, clone))
	w.Active.Set(idx + 1)
	if loadTarget != "" {
		clone.startLoad(a.gen, loadTarget, false)
	}
	a.logf("tab duplicated tab=%s copy=%s window=%s", source.ID, clone.ID, w.ID)
	return clone
}

// DuplicateTabInNewWindow creates a new peer browser window containing an
// independent copy of source and leaves the source window and tab untouched.
// A copy of a loading tab starts its own load after the new window is
// registered.
func (a *App) DuplicateTabInNewWindow(source *BrowserTab) *BrowserWindow {
	sourceWindow, _ := a.tabWindow(source)
	if sourceWindow == nil {
		return nil
	}
	nw := newBrowserWindow(a)
	clone, loadTarget := cloneBrowserTab(a, source, nw)
	if clone.NavPhase.Peek() == NavReady {
		if p := clone.CurrentPath.Peek(); strings.HasPrefix(p, "/") && nw.dirCache != nil {
			nw.dirCache.Put(p, clone.allEntries)
		}
	}
	nw.Tabs.Set([]*BrowserTab{clone})
	nw.Active.Set(0)
	a.windows = append(a.windows, nw)
	if loadTarget != "" {
		clone.startLoad(a.gen, loadTarget, false)
	}
	a.logf("tab duplicated in new window tab=%s copy=%s from=%s to=%s", source.ID, clone.ID, sourceWindow.ID, nw.ID)
	return nw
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

func adjustActiveAfterRemove(active, removedIdx, newLen int) int {
	if removedIdx < active {
		active--
	} else if removedIdx == active && active >= newLen {
		active = newLen - 1
	}
	if active < 0 {
		return 0
	}
	return active
}

// CloseTab removes the tab at index and cancels its work. Closing a window's
// last tab leaves it transiently empty; the UI layer applies the same rule to
// every browser window and closes an empty window. The compatibility tab is
// rebound to another live tab, if one remains.
func (w *BrowserWindow) CloseTab(i int) {
	cur := w.Tabs.Peek()
	if i < 0 || i >= len(cur) {
		return
	}
	tabs := slices.Clone(cur)
	t := tabs[i]
	w.recordClosedTab(t)
	t.close()
	tabs = slices.Delete(tabs, i, i+1)
	if len(tabs) == 0 {
		w.Tabs.Set(tabs)
		w.Active.Set(0)
		w.app.rebindLegacyTabIfClosed(t, nil)
		return
	}
	active := adjustActiveAfterRemove(w.Active.Peek(), i, len(tabs))
	w.Tabs.Set(tabs)
	w.Active.Set(active)
	w.app.rebindLegacyTabIfClosed(t, tabs[0])
}

// CloseOtherTabs closes every tab of w except keep. The window itself stays
// open with keep; if the active tab was closed, keep becomes active.
func (w *BrowserWindow) CloseOtherTabs(keep *BrowserTab) {
	w.closeTabsExcept(keep, func(int, int) bool { return true })
}

// CloseTabsToLeft closes every tab left of target while keeping target and
// all tabs to its right. If the active tab was closed, target becomes active.
func (w *BrowserWindow) CloseTabsToLeft(target *BrowserTab) {
	w.closeTabsExcept(target, func(i, keepIdx int) bool { return i < keepIdx })
}

// CloseTabsToRight closes every tab right of target while keeping target and
// all tabs to its left. If the active tab was closed, target becomes active.
func (w *BrowserWindow) CloseTabsToRight(target *BrowserTab) {
	w.closeTabsExcept(target, func(i, keepIdx int) bool { return i > keepIdx })
}

func (w *BrowserWindow) closeTabsExcept(keep *BrowserTab, match func(i, keepIdx int) bool) {
	if w == nil || keep == nil || keep.closed {
		return
	}
	tabs := w.Tabs.Peek()
	keepIdx := slices.Index(tabs, keep)
	if keepIdx < 0 {
		return
	}
	active := w.ActiveTabPeek()
	remaining := make([]*BrowserTab, 0, len(tabs))
	closedAny, closedLegacy := false, false
	for i, t := range tabs {
		if i != keepIdx && match(i, keepIdx) {
			if t == w.app.legacyTab {
				closedLegacy = true
			}
			w.recordClosedTab(t)
			t.close()
			closedAny = true
			continue
		}
		remaining = append(remaining, t)
	}
	if !closedAny {
		return
	}
	nextActive := slices.Index(remaining, active)
	if nextActive < 0 {
		nextActive = slices.Index(remaining, keep)
	}
	if nextActive < 0 {
		nextActive = 0
	}
	w.Tabs.Set(remaining)
	w.Active.Set(nextActive)
	if closedLegacy {
		w.app.bindLegacyTab(keep)
	}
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
	cur := w.Tabs.Peek()
	idx := slices.Index(cur, t)
	if idx < 0 {
		return nil
	}
	tabs := slices.Delete(slices.Clone(cur), idx, idx+1)
	a := w.app
	active := adjustActiveAfterRemove(w.Active.Peek(), idx, len(tabs))
	w.Tabs.Set(tabs)
	w.Active.Set(active)

	nw := newBrowserWindow(a)
	nw.Tabs.Set([]*BrowserTab{t})
	nw.Active.Set(0)
	t.window = nw
	if t.NavPhase.Peek() == NavReady {
		if p := t.CurrentPath.Peek(); strings.HasPrefix(p, "/") && nw.dirCache != nil {
			nw.dirCache.Put(p, t.allEntries)
		}
	}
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
	// A pending overwrite confirmation belongs to the window that started the
	// upload. Closing that window rejects the confirmation immediately instead
	// of relying on the UI dialog cleanup to answer it.
	if a.UploadPrompt != nil {
		if p := a.UploadPrompt.Peek(); p != nil && p.WindowID == w.ID {
			a.AnswerUploadPrompt(false)
		}
	}
	if a.PendingHostKey != nil {
		if req := a.PendingHostKey.Peek(); req != nil && req.WindowID == w.ID {
			a.AnswerHostKey(false)
		}
	}
	removed := false
	if i := slices.Index(a.windows, w); i >= 0 {
		a.windows = slices.Delete(a.windows, i, i+1)
		removed = true
	}
	closedLegacy := false
	tabs := append([]*BrowserTab(nil), w.Tabs.Peek()...)
	for _, t := range tabs {
		if t == a.legacyTab {
			closedLegacy = true
		}
		t.close()
	}
	if w.dirCache != nil {
		if evicted := w.dirCache.Clear(); evicted >= 1000 && !a.closed {
			a.scheduleMemoryTrim()
		}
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
	large := len(t.allEntries) >= 1000
	t.cancelWork()
	t.allEntries = nil
	if t.scrollMem != nil {
		t.scrollMem.Clear()
	}
	t.back = nil
	t.forward = nil
	t.lastSelection = nil
	if t.app != nil && !t.app.closed {
		if t.Entries != nil {
			t.Entries.Set(nil)
		}
		clearSelectionRelease(t.Selected)
		if large {
			t.app.scheduleMemoryTrim()
		}
	}
}

// SetViewMode switches this tab between List and Large Icons while recording
// the scroll position of the view being left.
func (t *BrowserTab) SetViewMode(mode BrowserViewMode) {
	if t == nil || t.closed || t.ViewMode == nil || t.ViewMode.Peek() == mode {
		return
	}
	t.saveCurrentScroll()
	t.ViewMode.Set(mode)
}

func (t *BrowserTab) scrollStateFor(view BrowserViewMode) *ui.ScrollState {
	if t == nil {
		return nil
	}
	if view == ViewLargeIcons {
		return t.GridScroll
	}
	return t.ListScroll
}

func (t *BrowserTab) saveCurrentScroll() {
	if t == nil || t.closed || t.scrollMem == nil || t.CurrentPath == nil || t.NavPhase == nil || t.ViewMode == nil {
		return
	}
	cur := t.CurrentPath.Peek()
	if !strings.HasPrefix(cur, "/") || t.NavPhase.Peek() != NavReady {
		return
	}
	if t.FilterQuery != nil && strings.TrimSpace(t.FilterQuery.Peek()) != "" {
		return
	}
	view := t.ViewMode.Peek()
	t.scrollMem.Set(cur, view, readScrollY(t.scrollStateFor(view)))
}

func (t *BrowserTab) restoreScrollFor(target string) {
	if t == nil || t.closed {
		return
	}
	var listY, gridY float32
	if t.scrollMem != nil {
		listY, _ = t.scrollMem.Get(target, ViewList)
		gridY, _ = t.scrollMem.Get(target, ViewLargeIcons)
	}
	if t.ListScroll != nil {
		t.ListScroll.ScrollTo(0, listY)
	}
	if t.GridScroll != nil {
		t.GridScroll.ScrollTo(0, gridY)
	}
}

// FocusFilter opens the current-directory filter bar and requests keyboard
// focus on its input, including when the bar is already open.
func (t *BrowserTab) FocusFilter() {
	if t == nil || t.closed || t.FilterOpen == nil {
		return
	}
	t.FilterOpen.Set(true)
	if t.FilterFocusSeq != nil {
		t.FilterFocusSeq.Set(t.FilterFocusSeq.Peek() + 1)
	}
}

// Closed reports whether the tab has been closed (or is nil).
func (t *BrowserTab) Closed() bool { return t == nil || t.closed }

// cancelWork stops navigation and symlink resolution for this tab and
// invalidates any result still in flight.
func (t *BrowserTab) cancelWork() {
	if t.navCancel != nil {
		t.navCancel()
		t.navCancel = nil
	}
	t.app.cancelPreviewBatchesForTab(t)
	t.app.clearThumbnailViewsForTab(t)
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
