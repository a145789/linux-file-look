package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/egoist/mygo/ui"

	"linux-file-look/internal/preview"
	"linux-file-look/internal/remote"
)

func isOrdinaryFile(entry remote.Entry) bool {
	return !entry.IsDir && !entry.IsSymlink && (entry.Mode == 0 || entry.Mode.IsRegular())
}

// IsOrdinaryFile reports whether entry is a regular remote file (not a
// directory, symlink or special file). It is the only entry kind that can be
// dragged out to Windows Explorer or uploaded as a file.
func IsOrdinaryFile(entry remote.Entry) bool { return isOrdinaryFile(entry) }

// IsPreviewCandidate reports whether entry is an ordinary file that belongs
// in a multi-selection preview request. Known-binary extensions are included
// so the opener can skip them and report the skipped count in one notice.
func IsPreviewCandidate(entry remote.Entry) bool {
	return isOrdinaryFile(entry)
}

// --- Legacy single-tab App methods -----------------------------------------
//
// These operate on the primary tab so existing callers and tests that think
// in terms of "the" directory keep working. The multi-tab UI calls the
// BrowserTab methods directly.

func (a *App) NavigateTo(target string) {
	if t := a.primaryTab(); t != nil {
		t.NavigateTo(target)
	}
}

func (a *App) OpenAddress(raw string) error {
	t := a.primaryTab()
	if t == nil {
		return errors.New("当前未连接")
	}
	return t.OpenAddress(raw)
}

func (a *App) Back() {
	if t := a.primaryTab(); t != nil {
		t.Back()
	}
}

func (a *App) Forward() {
	if t := a.primaryTab(); t != nil {
		t.Forward()
	}
}

func (a *App) Up() {
	if t := a.primaryTab(); t != nil {
		t.Up()
	}
}

func (a *App) Refresh() {
	if t := a.primaryTab(); t != nil {
		t.Refresh()
	}
}

func (a *App) GoHome() {
	if t := a.primaryTab(); t != nil {
		t.GoHome()
	}
}

func (a *App) GoRoot() {
	if t := a.primaryTab(); t != nil {
		t.GoRoot()
	}
}

func (a *App) SelectionChanged(keys []string) {
	if t := a.primaryTab(); t != nil {
		// SyncSelection takes ownership of its slice; keep the caller's copy.
		t.SyncSelection(append([]string(nil), keys...))
	}
}

func (a *App) ActivateEntry(entry remote.Entry) {
	if t := a.primaryTab(); t != nil {
		t.ActivateEntry(entry)
	}
}

// --- BrowserTab navigation -------------------------------------------------

// NavigateTo enters a new directory (or retries a failed target). A new
// navigation clears the forward stack; the previous target stays in the back
// stack even when the new directory fails to load.
func (t *BrowserTab) NavigateTo(target string) {
	t.navigateTo(target, false)
}

func (t *BrowserTab) navigateTo(target string, fromAddress bool) {
	if t == nil || t.closed {
		return
	}
	a := t.app
	if a == nil || a.closed || a.Phase.Peek() != PhaseConnected {
		return
	}
	if strings.IndexByte(target, 0) >= 0 {
		return
	}
	cleaned := path.Clean(target)
	if !strings.HasPrefix(cleaned, "/") {
		return
	}
	current := t.CurrentPath.Peek()
	if cleaned == current && current != "" {
		t.Refresh()
		return
	}
	if current != "" {
		t.saveCurrentScroll()
		t.back = append(t.back, current)
	}
	t.forward = nil
	t.CurrentPath.Set(cleaned)
	t.updateHistorySignals()
	t.startLoadWithOptions(a.gen, cleaned, false, fromAddress, "")
}

// OpenAddress validates and submits text from the editable address bar.
// "~" and "~/..." expand using the resolved remote home directory.
func (t *BrowserTab) OpenAddress(raw string) error {
	if t == nil || t.closed {
		return errors.New("标签页已关闭")
	}
	a := t.app
	if a == nil || a.closed || a.Phase.Peek() != PhaseConnected {
		return errors.New("当前未连接")
	}
	target, err := ResolveAddressPath(a.HomePath.Peek(), raw)
	if err != nil {
		return err
	}
	t.navigateTo(target, true)
	return nil
}

// Back returns to the previous entry in this tab's history.
func (t *BrowserTab) Back() {
	if t == nil || t.closed {
		return
	}
	a := t.app
	if a == nil || a.closed || a.Phase.Peek() != PhaseConnected || len(t.back) == 0 {
		return
	}
	prev := t.back[len(t.back)-1]
	t.saveCurrentScroll()
	t.back = t.back[:len(t.back)-1]
	t.forward = append(t.forward, t.CurrentPath.Peek())
	t.CurrentPath.Set(prev)
	t.updateHistorySignals()
	t.startLoad(a.gen, prev, false)
}

// Forward moves to the next entry in this tab's forward history.
func (t *BrowserTab) Forward() {
	if t == nil || t.closed {
		return
	}
	a := t.app
	if a == nil || a.closed || a.Phase.Peek() != PhaseConnected || len(t.forward) == 0 {
		return
	}
	next := t.forward[len(t.forward)-1]
	t.saveCurrentScroll()
	t.forward = t.forward[:len(t.forward)-1]
	t.back = append(t.back, t.CurrentPath.Peek())
	t.CurrentPath.Set(next)
	t.updateHistorySignals()
	t.startLoad(a.gen, next, false)
}

// Up navigates to the parent directory. At "/" it does nothing.
func (t *BrowserTab) Up() {
	if t == nil || t.closed {
		return
	}
	a := t.app
	if a == nil || a.closed || a.Phase.Peek() != PhaseConnected {
		return
	}
	current := t.CurrentPath.Peek()
	if current == "" || current == "/" {
		return
	}
	t.NavigateTo(RemoteParent(current))
}

// Refresh reloads this tab's current directory in place, keeping history.
func (t *BrowserTab) Refresh() {
	if t == nil || t.closed {
		return
	}
	a := t.app
	if a == nil || a.closed || a.Phase.Peek() != PhaseConnected {
		return
	}
	current := t.CurrentPath.Peek()
	if current == "" {
		return
	}
	t.saveCurrentScroll()
	t.startLoad(a.gen, current, true)
}

// GoHome navigates this tab to the remote home directory.
func (t *BrowserTab) GoHome() {
	if t == nil || t.closed {
		return
	}
	a := t.app
	if a == nil || a.closed || a.Phase.Peek() != PhaseConnected {
		return
	}
	home := a.HomePath.Peek()
	if home == "" {
		home = "/"
	}
	t.NavigateTo(home)
}

// GoRoot navigates this tab to the remote root.
func (t *BrowserTab) GoRoot() {
	if t == nil || t.closed {
		return
	}
	a := t.app
	if a == nil || a.closed || a.Phase.Peek() != PhaseConnected {
		return
	}
	t.NavigateTo("/")
}

func friendlyPathError(err error) string {
	switch remote.KindOf(err) {
	case remote.KindNotExist:
		return "目录不存在或已被移除。"
	case remote.KindPermission:
		return "没有权限读取此目录。"
	default:
		return friendlyError(err)
	}
}

func (t *BrowserTab) startLoad(gen uint64, target string, refresh bool) {
	t.startLoadWithOptions(gen, target, refresh, false, "")
}

func (t *BrowserTab) startLoadWithOptions(gen uint64, target string, refresh, fromAddress bool, selectAfterLoad string) {
	a := t.app
	if a.closed || t.closed || gen != a.gen || a.Phase.Peek() != PhaseConnected {
		return
	}
	fs := a.sessionFS
	listSess, listEpoch, _ := a.listDirHelper()
	if fs == nil {
		a.handleTransportError(gen, remote.Wrap(remote.KindDisconnected, "list", errors.New("no session")))
		return
	}
	if t.navCancel != nil {
		t.navCancel()
		t.navCancel = nil
	}
	t.navReq++
	req := t.navReq
	t.cancelActivation()
	a.clearThumbnailViewsForTab(t)
	if refresh {
		a.invalidateThumbnailDirectory(target)
		if t.window != nil && t.window.dirCache != nil {
			if evicted := t.window.dirCache.Delete(target); evicted >= 1000 {
				a.scheduleMemoryTrim()
			}
		}
	}
	var cached []remote.Entry
	cacheHit := false
	if !refresh && t.window != nil && t.window.dirCache != nil {
		cached, cacheHit = t.window.dirCache.Get(target)
	}
	t.lastPath = target
	if !refresh {
		clearSelectionRelease(t.Selected)
		t.setLastSelection(nil)
		t.allEntries = nil
		if t.FilterQuery != nil && t.FilterQuery.Peek() != "" {
			t.FilterQuery.Set("")
		}
		if t.FilterOpen != nil && t.FilterOpen.Peek() {
			t.FilterOpen.Set(false)
		}
	}
	t.restoreScrollFor(target)
	if cacheHit {
		t.allEntries = cached
		visible := FilterEntries(cached, a.ShowHidden.Peek(), "")
		t.Entries.Set(visible)
		t.NavPhase.Set(NavReady)
		t.NavError.Set("")
		if selectAfterLoad != "" {
			if _, ok := findEntry(visible, selectAfterLoad); ok {
				t.Selected.Replace(selectAfterLoad)
				t.setLastSelection([]string{selectAfterLoad})
			}
		}
		a.logf("tab list cache hit tab=%s path=%q entries=%d visible=%d", t.ID, target, len(cached), len(visible))
	} else {
		t.Entries.Set([]remote.Entry{})
		t.NavPhase.Set(NavLoading)
		t.NavError.Set("")
		a.logf("tab list start tab=%s path=%q refresh=%t", t.ID, target, refresh)
	}

	ctx, cancel := context.WithCancel(a.connCtx)
	t.navCancel = cancel
	a.background.Add(1)
	go func() {
		defer a.background.Done()
		entries, err := a.listEntries(ctx, fs, target, listSess, listEpoch)
		var redirectParent string
		if err != nil && fromAddress && !errors.Is(err, context.Canceled) && !remote.IsCanceled(err) && !remote.IsDisconnect(err) && !errors.Is(err, context.DeadlineExceeded) {
			if st, statErr := fs.Stat(ctx, target); statErr == nil && !st.IsDir {
				redirectParent = RemoteParent(target)
			}
		}
		cancel()
		if err == nil {
			for i := range entries {
				if entries[i].Name == "" {
					entries[i].Name = path.Base(entries[i].Path)
				}
				if entries[i].Path == "" {
					entries[i].Path = path.Join(target, entries[i].Name)
				}
			}
		}
		a.dispatch(func() {
			if a.closed || t.closed || gen != a.gen || req != t.navReq || a.Phase.Peek() != PhaseConnected {
				return
			}
			t.navCancel = nil
			if redirectParent != "" {
				if len(t.back) > 0 && t.back[len(t.back)-1] == redirectParent {
					t.back = t.back[:len(t.back)-1]
				}
				t.CurrentPath.Set(redirectParent)
				t.updateHistorySignals()
				t.startLoadWithOptions(gen, redirectParent, false, false, target)
				return
			}
			if err != nil {
				if errors.Is(err, context.Canceled) || remote.IsCanceled(err) {
					return
				}
				if remote.IsDisconnect(err) || errors.Is(err, context.DeadlineExceeded) {
					a.handleTransportError(gen, err)
					return
				}
				if t.window != nil && t.window.dirCache != nil {
					if evicted := t.window.dirCache.Delete(target); evicted >= 1000 {
						a.scheduleMemoryTrim()
					}
				}
				t.allEntries = nil
				t.Entries.Set([]remote.Entry{})
				t.Selected.Clear()
				t.setLastSelection(nil)
				t.NavPhase.Set(NavError)
				t.NavError.Set(friendlyPathError(err))
				a.logf("tab list failed tab=%s path=%q err=%v", t.ID, target, err)
				return
			}
			if t.window != nil && t.window.dirCache != nil {
				if evicted := t.window.dirCache.Put(target, entries); evicted >= 1000 {
					a.scheduleMemoryTrim()
				}
			}
			if cacheHit && entriesEqual(t.allEntries, entries) {
				a.logf("tab list revalidate unchanged tab=%s path=%q entries=%d", t.ID, target, len(entries))
				return
			}
			t.allEntries = entries
			query := ""
			if t.FilterQuery != nil {
				query = t.FilterQuery.Peek()
			}
			visible := FilterEntries(entries, a.ShowHidden.Peek(), query)
			t.Entries.Set(visible)
			t.NavPhase.Set(NavReady)
			t.NavError.Set("")

			if cacheHit {
				if selectAfterLoad != "" && t.Selected.PeekLen() == 0 {
					if _, ok := findEntry(visible, selectAfterLoad); ok {
						t.Selected.Replace(selectAfterLoad)
						t.setLastSelection([]string{selectAfterLoad})
					}
				} else {
					t.retainVisibleSelection(visible, false)
				}
				a.logf("tab list revalidate updated tab=%s path=%q entries=%d visible=%d", t.ID, target, len(entries), len(visible))
				return
			}
			if selectAfterLoad != "" {
				if _, ok := findEntry(visible, selectAfterLoad); ok {
					t.Selected.Replace(selectAfterLoad)
					t.setLastSelection([]string{selectAfterLoad})
				} else {
					t.Selected.Clear()
					t.setLastSelection(nil)
				}
			} else if refresh {
				t.retainVisibleSelection(visible, true)
			} else {
				t.Selected.Clear()
				t.setLastSelection(nil)
			}
			a.logf("tab list done tab=%s path=%q entries=%d visible=%d", t.ID, target, len(entries), len(visible))
		})
	}()
}

// SyncSelection records a normalized snapshot of the selected paths in this
// tab. The tab's Selected set stays the source of truth. keys is sorted in
// place and its storage becomes the snapshot, transferring ownership to the
// tab; callers must not reuse or modify it afterward.
func (t *BrowserTab) SyncSelection(keys []string) {
	a := t.app
	if a.closed || t.closed {
		return
	}
	slices.Sort(keys)
	changed := !slices.Equal(keys, t.lastSelection)
	// Keep the fresh slice even when the paths are unchanged, so an equal
	// re-sync does not retain both the old snapshot and this one.
	t.setLastSelection(keys)
	if changed {
		a.logf("tab selection changed tab=%s count=%d", t.ID, len(keys))
	}
}

// ClearSelection removes all selected entries from this tab without
// disturbing navigation state or issuing any remote request.
func (t *BrowserTab) ClearSelection() {
	if t == nil || t.closed {
		return
	}
	if t.Selected.PeekLen() == 0 && len(t.lastSelection) == 0 {
		return
	}
	clearSelectionRelease(t.Selected)
	t.setLastSelection(nil)
}

// SetShowHidden toggles dotfile visibility, persists the preference and
// refilters every tab's loaded entries. When turning it off, selected hidden
// entries are removed from each tab's selection.
func (a *App) SetShowHidden(show bool) {
	if a.closed || a.ShowHidden.Peek() == show {
		return
	}
	a.ShowHidden.Set(show)
	a.cfg.ShowHidden = show
	a.savePreference("show_hidden")
	if a.Phase.Peek() != PhaseConnected {
		return
	}
	for _, w := range a.windows {
		for _, t := range w.Tabs.Peek() {
			t.applyHiddenFilter(show)
		}
	}
}

func (t *BrowserTab) retainVisibleSelection(visible []remote.Entry, alwaysReplace bool) (before, after int) {
	if t.Selected.PeekLen() == 0 {
		if alwaysReplace {
			t.Selected.Clear()
			t.setLastSelection(nil)
		}
		return 0, 0
	}
	oldKeys := t.Selected.PeekKeys()
	before = len(oldKeys)
	if len(visible) == 0 {
		t.Selected.Clear()
		t.setLastSelection(nil)
		return before, 0
	}
	var kept []string
	if before == 1 {
		if _, ok := findEntry(visible, oldKeys[0]); ok {
			kept = oldKeys
		}
	} else if before < len(visible) {
		want := make(map[string]struct{}, before)
		for _, k := range oldKeys {
			want[k] = struct{}{}
		}
		kept = make([]string, 0, before)
		for i := range visible {
			if _, ok := want[visible[i].Path]; ok {
				kept = append(kept, visible[i].Path)
			}
		}
		slices.Sort(kept)
	} else {
		visibleSet := make(map[string]struct{}, len(visible))
		for i := range visible {
			visibleSet[visible[i].Path] = struct{}{}
		}
		slices.Sort(oldKeys)
		kept = make([]string, 0, before)
		for _, key := range oldKeys {
			if _, ok := visibleSet[key]; ok {
				kept = append(kept, key)
			}
		}
	}
	after = len(kept)
	if alwaysReplace || after != before {
		if after == 0 {
			t.Selected.Clear()
			t.setLastSelection(nil)
		} else {
			t.Selected.Replace(kept...)
			t.setLastSelection(kept)
		}
	}
	return before, after
}

// SetFilterQuery updates the current-directory instant filter without
// issuing any remote SFTP request.
func (t *BrowserTab) SetFilterQuery(query string) {
	if t == nil || t.closed || t.FilterQuery == nil {
		return
	}
	if t.FilterQuery.Peek() == query {
		return
	}
	t.FilterQuery.Set(query)
	t.applyFilters()
}

// ClearFilter empties the current-directory filter query and closes the bar.
func (t *BrowserTab) ClearFilter() {
	if t == nil || t.closed {
		return
	}
	if t.FilterOpen != nil {
		t.FilterOpen.Set(false)
	}
	if t.FilterQuery != nil && t.FilterQuery.Peek() != "" {
		t.FilterQuery.Set("")
		t.applyFilters()
	}
}

func (t *BrowserTab) applyFilters() {
	if t == nil || t.closed || t.app == nil {
		return
	}
	query := ""
	if t.FilterQuery != nil {
		query = t.FilterQuery.Peek()
	}
	visible := FilterEntries(t.allEntries, t.app.ShowHidden.Peek(), query)
	t.Entries.Set(visible)
	before, after := t.retainVisibleSelection(visible, false)
	if after != before {
		t.app.logf("tab filter removed selection tab=%s: before=%d after=%d", t.ID, before, after)
	}
}

// AllEntriesCount returns the count of entries after hidden-file filtering
// (before the current-directory search query).
func (t *BrowserTab) AllEntriesCount() int {
	if t == nil || t.closed || t.app == nil {
		return 0
	}
	return len(FilterHidden(t.allEntries, t.app.ShowHidden.Peek()))
}

func (t *BrowserTab) applyHiddenFilter(show bool) {
	query := ""
	if t.FilterQuery != nil {
		query = t.FilterQuery.Peek()
	}
	visible := FilterEntries(t.allEntries, show, query)
	t.Entries.Set(visible)
	if show && strings.TrimSpace(query) == "" {
		return
	}
	if len(visible) == len(t.allEntries) {
		return
	}
	before, after := t.retainVisibleSelection(visible, false)
	if after != before {
		t.app.logf("tab hidden filter removed selection tab=%s: before=%d after=%d", t.ID, before, after)
	}
}

// ActivateEntry handles Enter/double-click in the file table. Directories are
// entered; ordinary files open in an independent viewer window; symlinks are
// resolved with Stat first.
func (t *BrowserTab) ActivateEntry(entry remote.Entry) {
	a := t.app
	if a.closed || t.closed || a.Phase.Peek() != PhaseConnected || t.NavPhase.Peek() != NavReady {
		return
	}
	if entry.IsDir {
		t.NavigateTo(entry.Path)
		return
	}
	if entry.IsSymlink {
		t.activateSymlink(entry)
		return
	}
	if !isOrdinaryFile(entry) {
		a.setBanner(BannerError, fmt.Sprintf("无法打开“%s”：不是普通文件。", entry.Name), ActionNone)
		return
	}
	t.activateRegularFile(entry)
}

func (t *BrowserTab) hasActiveTabProbe(entryPath string) bool {
	probe := t.app.previewPending[entryPath]
	if probe == nil {
		return false
	}
	for _, listener := range probe.listeners {
		if listener.active && listener.batch == nil && listener.tab == t {
			return true
		}
	}
	return false
}

func (t *BrowserTab) imageSiblings() []remote.Entry {
	sorted := SortEntries(t.Entries.Peek(), t.SortOrder.Peek())
	var out []remote.Entry
	for i := range sorted {
		if isOrdinaryFile(sorted[i]) && preview.Classify(sorted[i].Name) == preview.KindImage {
			out = append(out, sorted[i])
		}
	}
	return out
}

func (t *BrowserTab) imageSiblingsFor(target remote.Entry) []remote.Entry {
	out := t.imageSiblings()
	if target.Path == "" || target.IsDir || preview.Classify(target.Name) != preview.KindImage {
		return out
	}
	for i := range out {
		if out[i].Path == target.Path {
			return out
		}
	}
	return SortEntries(append(out, target), t.SortOrder.Peek())
}

func (t *BrowserTab) activateRegularFile(entry remote.Entry) {
	a := t.app
	// Activating the same pending text candidate again is a duplicate request:
	// keep the single preflight and its eventual viewer instead of canceling
	// and reading the file a second time.
	if t.hasActiveTabProbe(entry.Path) {
		t.Selected.Replace(entry.Path)
		t.setLastSelection([]string{entry.Path})
		return
	}
	t.cancelActivation()
	t.Selected.Replace(entry.Path)
	t.setLastSelection([]string{entry.Path})
	if v, listener := a.requestPreview(entry, true, "", t, nil); v != nil && v.kind == preview.KindImage {
		v.SetImageSiblings(t.imageSiblings())
	} else if listener != nil {
		t.activateCancel = func() { a.removePreviewListener(listener) }
	}
}

func (t *BrowserTab) activateSymlink(link remote.Entry) {
	a := t.app
	if t.hasActiveTabProbe(link.Path) {
		return
	}
	t.cancelActivation()
	gen := a.gen
	seq := t.activateSeq
	fs := a.sessionFS
	if fs == nil {
		return
	}
	ctx, cancel := context.WithCancel(a.connCtx)
	t.activateCancel = cancel
	a.logf("follow symlink tab=%s path=%q", t.ID, link.Path)
	a.background.Add(1)
	go func() {
		defer a.background.Done()
		resolved, err := fs.Stat(ctx, link.Path)
		cancel()
		a.dispatch(func() {
			if a.closed || t.closed || gen != a.gen || seq != t.activateSeq || a.Phase.Peek() != PhaseConnected {
				return
			}
			t.activateCancel = nil
			if err != nil {
				if errors.Is(err, context.Canceled) || remote.IsCanceled(err) {
					return
				}
				if remote.IsDisconnect(err) || errors.Is(err, context.DeadlineExceeded) {
					a.handleTransportError(gen, err)
					return
				}
				a.logf("symlink stat failed tab=%s path=%q err=%v", t.ID, link.Path, err)
				a.setBanner(BannerError, "无法打开“"+link.Name+"”："+friendlyError(err), ActionNone)
				return
			}
			if resolved.IsDir {
				t.NavigateTo(link.Path)
				return
			}
			if resolved.Mode != 0 && !resolved.Mode.IsRegular() {
				a.setBanner(BannerError, "无法打开“"+link.Name+"”：目标不是普通文件。", ActionNone)
				return
			}
			target := resolved
			target.Name = link.Name
			target.Path = link.Path
			target.IsDir = false
			target.IsSymlink = true
			t.Selected.Replace(link.Path)
			t.setLastSelection([]string{link.Path})
			if v, listener := a.requestPreview(target, false, "", t, nil); v != nil && v.kind == preview.KindImage {
				v.SetImageSiblings(t.imageSiblingsFor(target))
			} else if listener != nil {
				t.activateCancel = func() { a.removePreviewListener(listener) }
			}
		})
	}()
}

func (t *BrowserTab) updateHistorySignals() {
	t.CanBack.Set(len(t.back) > 0)
	t.CanForward.Set(len(t.forward) > 0)
}

// resetForDisconnect clears the tab's directory state while remembering its
// path for a later reconnect.
func (t *BrowserTab) resetForDisconnect() {
	if p := t.CurrentPath.Peek(); p != "" {
		t.lastPath = p
	}
	t.cancelWork()
	clearSelectionRelease(t.Selected)
	t.setLastSelection(nil)
	t.allEntries = nil
	t.Entries.Set([]remote.Entry{})
	t.CurrentPath.Set("")
	t.NavPhase.Set(NavIdle)
	t.NavError.Set("")
	if t.FilterQuery != nil {
		t.FilterQuery.Set("")
	}
	if t.FilterOpen != nil {
		t.FilterOpen.Set(false)
	}
	if t.window != nil {
		t.window.closedTabs = nil
	}
	if t.scrollMem != nil {
		t.scrollMem.Clear()
	}
	if t.ListScroll != nil {
		t.ListScroll.ScrollTo(0, 0)
	}
	if t.GridScroll != nil {
		t.GridScroll.ScrollTo(0, 0)
	}
	t.back = nil
	t.forward = nil
	t.updateHistorySignals()
}

// beginConnected resets a tab for a fresh connection generation and loads its
// starting directory. The legacy primary tab always resumes target; other tabs
// resume their last path, or the home directory when they never navigated.
func (t *BrowserTab) beginConnected(gen uint64, target string) {
	a := t.app
	t.cancelWork()
	clearSelectionRelease(t.Selected)
	t.setLastSelection(nil)
	t.allEntries = nil
	t.Entries.Set([]remote.Entry{})
	t.back = nil
	t.forward = nil
	t.updateHistorySignals()

	p := t.lastPath
	if t == a.legacyTab {
		p = target
	} else if p == "" {
		p = a.HomePath.Peek()
	}
	if !strings.HasPrefix(p, "/") {
		p = target
	}
	t.CurrentPath.Set(p)
	t.startLoad(gen, p, false)
}

// SaveTableLayout persists the table's column order and widths.
func (a *App) SaveTableLayout(layout ui.TableLayout) {
	if a.closed {
		return
	}
	raw, err := json.Marshal(layout)
	if err != nil {
		a.logf("marshal table layout: %v", err)
		return
	}
	if bytes.Equal(a.cfg.TableColumns, raw) {
		return
	}
	a.cfg.TableColumns = raw
	a.TableLayout.Set(layout)
	if err := a.persistConfig(); err != nil {
		a.logf("save table layout: %v", err)
		a.Notify(NoticeWarning, "无法保存表格列设置。", "")
	}
}

// clearSelectionRelease resets a ui.Set with Replace() so Go drops any
// oversized map backing array left behind by a large selection (e.g. Ctrl+A).
func clearSelectionRelease(sel *ui.Set[string]) {
	if sel != nil && sel.PeekLen() > 0 {
		sel.Replace()
	}
}
