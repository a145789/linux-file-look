package ui

import (
	"path"

	s "github.com/egoist/mygo/style"
	mgo "github.com/egoist/mygo/ui"

	"linux-file-look/internal/app"
	"linux-file-look/internal/remote"
)

// quickAccessLabel is the sidebar row label of a pinned directory: its
// basename, with "/" for the remote root.
func quickAccessLabel(dir string) string {
	if dir == "/" {
		return "/"
	}
	return path.Base(dir)
}

// quickAccessDisplayLabels disambiguates duplicate basenames among pinned
// directories by prefixing the parent directory name (or falling back to the
// full path if parent/base still collides).
func quickAccessDisplayLabels(paths []string) map[string]string {
	labels := make(map[string]string, len(paths))
	baseCount := make(map[string]int, len(paths))
	for _, dir := range paths {
		baseCount[quickAccessLabel(dir)]++
	}
	withParent := make(map[string]string, len(paths))
	parentCount := make(map[string]int, len(paths))
	for _, dir := range paths {
		base := quickAccessLabel(dir)
		if baseCount[base] <= 1 {
			labels[dir] = base
			continue
		}
		parent := path.Base(path.Dir(dir))
		candidate := base
		if parent != "" && parent != "." && parent != "/" {
			candidate = parent + "/" + base
		} else {
			candidate = dir
		}
		withParent[dir] = candidate
		parentCount[candidate]++
	}
	for dir, candidate := range withParent {
		if parentCount[candidate] > 1 {
			labels[dir] = dir
		} else {
			labels[dir] = candidate
		}
	}
	return labels
}

// quickAccessRowMenu builds the context menu of a Quick Access sidebar row.
// State is read with Peek because the menu is built once as it opens.
func quickAccessRowMenu(a *app.App, win *app.BrowserWindow, dir string) func(m *mgo.Menu) {
	return func(m *mgo.Menu) {
		connected := a.Phase.Peek() == app.PhaseConnected
		m.Item("在新标签页打开").
			Disabled(!connected).
			OnClick(func() {
				if win != nil {
					win.OpenTabAt(dir)
				}
			})
		m.Item("在新窗口打开").
			Disabled(!connected).
			OnClick(func() {
				managerFor(a).openDirectoryInNewWindow(dir)
			})
		m.Item("打开 Shell").
			Disabled(!connected).
			OnClick(func() {
				if err := a.OpenShell(dir); err != nil {
					a.Notify(app.NoticeWarning, "无法打开 Shell", err.Error())
				}
			})
		m.Separator()
		m.Item("取消固定").
			Disabled(!connected).
			OnClick(func() { a.UnpinQuickAccess(dir) })
	}
}

// shellQuickAccessSection adds the Quick Access label, pinned directory rows
// and trailing divider to the sidebar's scrolling pane. It renders nothing
// while the displayed profile has no pins, so another profile's paths are
// never listed. Each row navigates the window's active tab; rows are disabled
// whenever the app is not connected. It follows the active tab through
// bindings, so it is not rebuilt when another tab becomes active.
func shellQuickAccessSection(a *app.App, win *app.BrowserWindow, activeTab *mgo.Memo[*app.BrowserTab]) {
	mgo.Show(func() bool { return len(a.QuickAccessPaths.Get()) > 0 }, func() {
		mgo.Text("快速访问").Style(
			s.FontSize(12), s.FontWeight(s.Semibold), s.TextColor(s.Palette.TextMuted),
			s.Padding(6, 8, 4, 8), s.NoWrap(true),
		)
		disabled := func() bool { return a.Phase.Get() != app.PhaseConnected }
		labels := mgo.NewMemoFunc(func() map[string]string {
			return quickAccessDisplayLabels(a.QuickAccessPaths.Get())
		}, nil)
		mgo.For(a.QuickAccessPaths, func(p string) string { return p }, func(p string) {
			dir := p
			name := func() string {
				if l, ok := labels.Get()[dir]; ok {
					return l
				}
				return quickAccessLabel(dir)
			}
			current := func() bool {
				tab := activeTab.Get()
				return tab != nil && tab.CurrentPath.Get() == dir
			}
			mgo.Button("").Label(name).Tooltip(dir).Checked(current).Disabled(disabled).
				OnClick(func() {
					if tab := win.ActiveTabPeek(); tab != nil {
						tab.NavigateTo(dir)
					}
				}).
				OnPointer(func(ev mgo.PointerEvent) {
					if ev.Kind == mgo.PointerRelease && ev.Button == 2 && a.Phase.Peek() == app.PhaseConnected {
						win.OpenTabAt(dir)
					}
				}).
				ContextMenu(quickAccessRowMenu(a, win, dir)).
				Style(styleNavRow, s.Dynamic(func() s.Attr {
					if current() {
						return styleAccentActive
					}
					return s.Attr{}
				})).Children(func() {
				fileVisual(dir, true, false, 18)
				mgo.Text(name).Style(
					s.Grow(1), s.MinWidth(0), s.NoWrap(true), s.SingleLine(true),
				)
			})
		})
		mgo.Box().Style(s.Width(s.Fill), s.Height(1), s.NoShrink(true), s.Background(colDivider), s.Margin(6, 8))
	})
}

// quickAccessMenuTargetWith resolves the directory a context-menu Quick Access
// command acts on. target is the entry under the pointer for a cell menu, or
// nil for blank areas and headers. Non-directory entries never offer the
// command. On a blank area a single selected directory is used; with nothing
// selected the tab's current directory is used while its listing is ready. A
// blank area with no target (for example while disconnected) still returns
// ok so the menu can show a disabled hint.
func quickAccessMenuTargetWith(a *app.App, tab *app.BrowserTab, target *remote.Entry, keys []string, single remote.Entry, hasSingle bool) (dir string, show bool) {
	if target != nil {
		if target.IsDir && target.Path != "" {
			return target.Path, true
		}
		return "", false
	}
	if a.Phase.Peek() != app.PhaseConnected {
		return "", true
	}
	if tab.NavPhase.Peek() != app.NavReady {
		return "", false
	}
	switch len(keys) {
	case 0:
		if current := tab.CurrentPath.Peek(); current != "" {
			return current, true
		}
		return "", false
	case 1:
		if hasSingle && single.IsDir {
			return single.Path, true
		}
		return "", false
	default:
		return "", false
	}
}

// shellQuickAccessMenuItem appends the pinned/unpinned command for the menu's
// directory target, if it has one. The builder reads state with Peek: menus
// are built once as they open and do not follow signals. It is called from
// one short paragraph in shellMenuBuilder so other menu items can be added or
// reordered independently.
func shellQuickAccessMenuItem(a *app.App, tab *app.BrowserTab, m *mgo.Menu, target *remote.Entry, keys []string, single remote.Entry, hasSingle bool) {
	dir, show := quickAccessMenuTargetWith(a, tab, target, keys, single, hasSingle)
	if !show {
		return
	}
	if a.Phase.Peek() != app.PhaseConnected {
		m.Item("固定到快速访问").Disabled(true)
		return
	}
	if a.IsQuickAccessPinned(dir) {
		m.Item("从快速访问取消固定").OnClick(func() {
			a.UnpinQuickAccess(dir)
		})
		return
	}
	m.Item("固定到快速访问").OnClick(func() {
		a.PinQuickAccess(dir)
	})
}
