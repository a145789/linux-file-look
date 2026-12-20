package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"path"
	"slices"
	"strings"

	"github.com/egoist/mygo/ui"

	"linux-file-look/internal/remote"
)

func isOrdinaryFile(entry remote.Entry) bool {
	return !entry.IsDir && !entry.IsSymlink && (entry.Mode == 0 || entry.Mode.IsRegular())
}

// NavigateTo enters a new directory (or retries a failed target). A new
// navigation clears the forward stack; the previous target stays in the back
// stack even when the new directory fails to load.
func (a *App) NavigateTo(target string) {
	if a.Phase.Peek() != PhaseConnected {
		return
	}
	cleaned := path.Clean(target)
	if !strings.HasPrefix(cleaned, "/") {
		return
	}
	current := a.CurrentPath.Peek()
	if cleaned == current && current != "" {
		a.Refresh()
		return
	}
	if current != "" {
		a.back = append(a.back, current)
	}
	a.forward = nil
	a.CurrentPath.Set(cleaned)
	a.updateHistorySignals()
	a.startLoad(a.gen, cleaned, false)
}

// OpenAddress validates and submits text from the editable address bar.
func (a *App) OpenAddress(raw string) error {
	if a.Phase.Peek() != PhaseConnected {
		return errors.New("当前未连接")
	}
	target, err := NormalizeRemotePath(raw)
	if err != nil {
		return err
	}
	a.NavigateTo(target)
	return nil
}

// Back returns to the previous entry in this connection session.
func (a *App) Back() {
	if a.Phase.Peek() != PhaseConnected || len(a.back) == 0 {
		return
	}
	prev := a.back[len(a.back)-1]
	a.back = a.back[:len(a.back)-1]
	a.forward = append(a.forward, a.CurrentPath.Peek())
	a.CurrentPath.Set(prev)
	a.updateHistorySignals()
	a.startLoad(a.gen, prev, false)
}

// Forward moves to the next entry in this connection session.
func (a *App) Forward() {
	if a.Phase.Peek() != PhaseConnected || len(a.forward) == 0 {
		return
	}
	next := a.forward[len(a.forward)-1]
	a.forward = a.forward[:len(a.forward)-1]
	a.back = append(a.back, a.CurrentPath.Peek())
	a.CurrentPath.Set(next)
	a.updateHistorySignals()
	a.startLoad(a.gen, next, false)
}

// Up navigates to the parent directory. At "/" it does nothing.
func (a *App) Up() {
	if a.Phase.Peek() != PhaseConnected {
		return
	}
	current := a.CurrentPath.Peek()
	if current == "" || current == "/" {
		return
	}
	a.NavigateTo(RemoteParent(current))
}

// Refresh reloads the current directory in place, keeping history intact.
func (a *App) Refresh() {
	if a.Phase.Peek() != PhaseConnected {
		return
	}
	current := a.CurrentPath.Peek()
	if current == "" {
		return
	}
	a.startLoad(a.gen, current, true)
}

// GoHome navigates to the remote home directory.
func (a *App) GoHome() {
	if a.Phase.Peek() != PhaseConnected {
		return
	}
	home := a.HomePath.Peek()
	if home == "" {
		home = "/"
	}
	a.NavigateTo(home)
}

// GoRoot navigates to the remote root.
func (a *App) GoRoot() {
	if a.Phase.Peek() != PhaseConnected {
		return
	}
	a.NavigateTo("/")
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

func (a *App) startLoad(gen uint64, target string, refresh bool) {
	if a.closed || gen != a.gen || a.Phase.Peek() != PhaseConnected {
		return
	}
	fs := a.sessionFS
	if fs == nil {
		a.handleTransportError(gen, remote.Wrap(remote.KindDisconnected, "list", errors.New("no session")))
		return
	}
	if a.navCancel != nil {
		a.navCancel()
		a.navCancel = nil
	}
	a.navReq++
	req := a.navReq
	a.cancelActivation()
	a.clearPreview()
	if !refresh {
		a.Selected.Clear()
		a.lastSelection = nil
		a.allEntries = nil
	}
	a.Entries.Set([]remote.Entry{})
	a.NavPhase.Set(NavLoading)
	a.NavError.Set("")

	ctx, cancel := context.WithCancel(a.connCtx)
	a.navCancel = cancel
	a.logf("list start path=%q refresh=%t", target, refresh)

	a.background.Add(1)
	go func() {
		defer a.background.Done()
		entries, err := fs.List(ctx, target)
		cancel()
		a.dispatch(func() {
			if a.closed || gen != a.gen || req != a.navReq || a.Phase.Peek() != PhaseConnected {
				return
			}
			a.navCancel = nil
			if err != nil {
				if errors.Is(err, context.Canceled) || remote.IsCanceled(err) {
					return
				}
				if remote.IsDisconnect(err) || errors.Is(err, context.DeadlineExceeded) {
					a.handleTransportError(gen, err)
					return
				}
				a.allEntries = nil
				a.Entries.Set([]remote.Entry{})
				a.Selected.Clear()
				a.lastSelection = nil
				a.NavPhase.Set(NavError)
				a.NavError.Set(friendlyPathError(err))
				a.logf("list failed path=%q err=%v", target, err)
				return
			}
			for i := range entries {
				if entries[i].Name == "" {
					entries[i].Name = path.Base(entries[i].Path)
				}
				if entries[i].Path == "" {
					entries[i].Path = path.Join(target, entries[i].Name)
				}
			}
			a.allEntries = entries
			visible := FilterHidden(entries, a.ShowHidden.Peek())
			a.Entries.Set(visible)
			a.NavPhase.Set(NavReady)
			a.NavError.Set("")

			if refresh {
				oldKeys := sortedKeys(a.Selected.PeekKeys())
				visibleSet := make(map[string]struct{}, len(visible))
				for _, entry := range visible {
					visibleSet[entry.Path] = struct{}{}
				}
				kept := make([]string, 0, len(oldKeys))
				for _, key := range oldKeys {
					if _, ok := visibleSet[key]; ok {
						kept = append(kept, key)
					}
				}
				a.Selected.Replace(kept...)
				a.lastSelection = kept
				if len(kept) == 1 {
					if entry, ok := findEntry(visible, kept[0]); ok && isOrdinaryFile(entry) {
						a.schedulePreview(entry)
					}
				}
			} else {
				a.Selected.Clear()
				a.lastSelection = nil
			}
			a.logf("list done path=%q entries=%d visible=%d", target, len(entries), len(visible))
		})
	}()
}

// SelectionChanged mirrors the table's selected paths into the app. The UI
// watches its table selection set and calls this on the main thread.
func (a *App) SelectionChanged(keys []string) {
	if a.closed {
		return
	}
	normalized := sortedKeys(keys)
	if slices.Equal(normalized, a.lastSelection) {
		return
	}
	a.lastSelection = normalized
	a.logf("selection changed count=%d", len(normalized))
	a.reconcilePreviewForSelection()
}

// SelectedPaths returns the selected remote absolute paths in deterministic
// order, for the Copy Remote Path command.
func (a *App) SelectedPaths() []string {
	return sortedKeys(a.Selected.PeekKeys())
}

// reconcilePreviewForSelection cancels any current preview, stops the video and
// then schedules a debounced preview only for exactly one ordinary file.
func (a *App) reconcilePreviewForSelection() {
	a.cancelActivation()
	a.clearPreview()
	if a.closed || !a.PreviewVisible.Peek() || a.Phase.Peek() != PhaseConnected || a.NavPhase.Peek() != NavReady {
		return
	}
	if len(a.lastSelection) != 1 {
		return
	}
	entry, ok := findEntry(a.Entries.Peek(), a.lastSelection[0])
	if !ok || !isOrdinaryFile(entry) {
		return
	}
	a.schedulePreview(entry)
}

// SetShowHidden toggles dotfile visibility and persists the preference. When
// turning it off, selected hidden entries are removed and their preview stops.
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
	a.Entries.Set(FilterHidden(a.allEntries, show))
	if show {
		return
	}
	oldKeys := sortedKeys(a.Selected.PeekKeys())
	visibleSet := make(map[string]struct{})
	for _, entry := range FilterHidden(a.allEntries, false) {
		visibleSet[entry.Path] = struct{}{}
	}
	kept := make([]string, 0, len(oldKeys))
	for _, key := range oldKeys {
		if _, ok := visibleSet[key]; ok {
			kept = append(kept, key)
		}
	}
	if len(kept) != len(oldKeys) {
		a.Selected.Replace(kept...)
		a.lastSelection = kept
		a.logf("hidden filter removed selection: before=%d after=%d", len(oldKeys), len(kept))
		a.reconcilePreviewForSelection()
	}
}

// SetPreviewVisible toggles the preview pane and persists the preference.
// Hiding it always cancels the preview, revokes the stream and stops sound.
func (a *App) SetPreviewVisible(visible bool) {
	if a.closed || a.PreviewVisible.Peek() == visible {
		return
	}
	a.PreviewVisible.Set(visible)
	a.cfg.PreviewVisible = visible
	a.savePreference("preview_visible")
	if !visible {
		a.cancelActivation()
		a.clearPreview()
		return
	}
	if a.Phase.Peek() == PhaseConnected && a.NavPhase.Peek() == NavReady {
		a.reconcilePreviewForSelection()
	}
}

// TogglePreviewVisible flips preview pane visibility.
func (a *App) TogglePreviewVisible() {
	a.SetPreviewVisible(!a.PreviewVisible.Peek())
}

// ActivateEntry handles Enter/double-click in the file table. Directories are
// entered; ordinary files are selected and previewed immediately; symlinks are
// resolved with Stat first.
func (a *App) ActivateEntry(entry remote.Entry) {
	if a.closed || a.Phase.Peek() != PhaseConnected || a.NavPhase.Peek() != NavReady {
		return
	}
	if entry.IsDir {
		a.NavigateTo(entry.Path)
		return
	}
	if entry.IsSymlink {
		a.activateSymlink(entry)
		return
	}
	if !isOrdinaryFile(entry) {
		a.setBanner(BannerError, fmt.Sprintf("无法打开“%s”：不是普通文件。", entry.Name), ActionNone)
		return
	}
	a.activateRegularFile(entry)
}

func (a *App) cancelActivation() {
	if a.activateCancel != nil {
		a.activateCancel()
		a.activateCancel = nil
	}
	a.activateSeq++
}

func (a *App) activateRegularFile(entry remote.Entry) {
	a.cancelActivation()
	a.Selected.Replace(entry.Path)
	a.lastSelection = []string{entry.Path}
	a.clearPreview()
	a.beginPreview(a.gen, a.previewReq, entry)
}

func (a *App) activateSymlink(link remote.Entry) {
	a.cancelActivation()
	gen := a.gen
	seq := a.activateSeq
	fs := a.sessionFS
	if fs == nil {
		return
	}
	ctx, cancel := context.WithCancel(a.connCtx)
	a.activateCancel = cancel
	a.logf("follow symlink path=%q", link.Path)
	a.background.Add(1)
	go func() {
		defer a.background.Done()
		resolved, err := fs.Stat(ctx, link.Path)
		cancel()
		a.dispatch(func() {
			if a.closed || gen != a.gen || seq != a.activateSeq || a.Phase.Peek() != PhaseConnected {
				return
			}
			a.activateCancel = nil
			if err != nil {
				if errors.Is(err, context.Canceled) || remote.IsCanceled(err) {
					return
				}
				if remote.IsDisconnect(err) || errors.Is(err, context.DeadlineExceeded) {
					a.handleTransportError(gen, err)
					return
				}
				a.logf("symlink stat failed path=%q err=%v", link.Path, err)
				a.setBanner(BannerError, "无法打开“"+link.Name+"”："+friendlyError(err), ActionNone)
				return
			}
			if resolved.IsDir {
				a.NavigateTo(link.Path)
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
			a.Selected.Replace(link.Path)
			a.lastSelection = []string{link.Path}
			a.clearPreview()
			a.beginPreview(gen, a.previewReq, target)
		})
	}()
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
	if string(a.cfg.TableColumns) == string(raw) {
		return
	}
	a.cfg.TableColumns = raw
	a.TableLayout.Set(layout)
	if err := a.persistConfig(); err != nil {
		a.logf("save table layout: %v", err)
		if a.Banner.Peek() == nil {
			a.setBanner(BannerWarning, "无法保存表格列设置。", ActionNone)
		}
	}
}
