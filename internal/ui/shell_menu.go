package ui

import (
	"fmt"
	"strings"

	mgo "github.com/egoist/mygo/ui"

	"linux-file-look/internal/app"
	"linux-file-look/internal/remote"
)

// selectedPreviewEntries returns the selected ordinary files of tab in listing
// order. Known-binary names stay in the list so the opener can skip them and
// report one notice with their count.
func selectedPreviewEntries(tab *app.BrowserTab, keys []string) []remote.Entry {
	if len(keys) == 0 {
		return nil
	}
	set := make(map[string]struct{}, len(keys))
	for _, k := range keys {
		set[k] = struct{}{}
	}
	var out []remote.Entry
	entries := tab.Entries.Peek()
	for i := range entries {
		if _, ok := set[entries[i].Path]; !ok {
			continue
		}
		if app.IsPreviewCandidate(entries[i]) {
			out = append(out, entries[i])
		}
	}
	return out
}

func buildSortMenu(tab *app.BrowserTab, m *mgo.Menu) {
	if tab == nil {
		return
	}
	order := tab.SortOrder.Peek()
	setCol := func(col string) {
		cur := tab.SortOrder.Peek()
		tab.SortOrder.Set(mgo.SortOrder{Column: col, Descending: cur.Descending})
	}
	setDesc := func(desc bool) {
		cur := tab.SortOrder.Peek()
		col := cur.Column
		if col == "" {
			col = "name"
		}
		tab.SortOrder.Set(mgo.SortOrder{Column: col, Descending: desc})
	}
	for _, opt := range []struct {
		id    string
		label string
	}{
		{"name", "名称"},
		{"modified", "修改时间"},
		{"type", "类型"},
		{"size", "大小"},
	} {
		id := opt.id
		checked := order.Column == id || (order.Column == "" && id == "name")
		m.Item(opt.label).Checked(checked).OnClick(func() { setCol(id) })
	}
	m.Separator()
	m.Item("升序").Checked(!order.Descending).OnClick(func() { setDesc(false) })
	m.Item("降序").Checked(order.Descending).OnClick(func() { setDesc(true) })
}

// shellMenuBuilder returns the context-menu builder shared by table cells and
// blank areas of a tab's list pane. target is the entry under the pointer for
// a cell menu, or nil for the pane itself. State is read with Peek when the
// menu opens, as menus do not follow signals while they show.
func shellMenuBuilder(a *app.App, tab *app.BrowserTab, connUI *connectionUI, target *remote.Entry) func(m *mgo.Menu) {
	return func(m *mgo.Menu) {
		phase := a.Phase.Peek()
		nav := tab.NavPhase.Peek()
		connected := phase == app.PhaseConnected
		keys := tab.Selected.PeekKeys()

		entry := remote.Entry{}
		hasTarget := false
		if target != nil {
			entry, hasTarget = *target, true
		} else if connected && nav == app.NavReady && len(keys) == 1 {
			entries := tab.Entries.Peek()
			for i := range entries {
				if entries[i].Path == keys[0] {
					entry, hasTarget = entries[i], true
					break
				}
			}
		}

		openLabel := "打开/预览"
		if hasTarget {
			if entry.IsDir {
				openLabel = "打开"
			} else {
				openLabel = "预览"
			}
		}
		m.Item(openLabel).
			Disabled(!hasTarget || !connected || nav != app.NavReady).
			OnClick(func() {
				if hasTarget {
					tab.ActivateEntry(entry)
				}
			})

		// "在新窗口打开" is a directory action. A cell menu offers it only
		// for a directory cell; the blank-area menu always carries it, acting
		// on the one selected directory, or else on the tab's current
		// directory. It stays visible but disabled while disconnected.
		newWindowDir, canOpenNewWindow := "", false
		if connected && nav == app.NavReady {
			switch {
			case target != nil:
				if target.IsDir {
					newWindowDir, canOpenNewWindow = target.Path, true
				}
			case hasTarget && entry.IsDir:
				newWindowDir, canOpenNewWindow = entry.Path, true
			default:
				if cur := tab.CurrentPath.Peek(); strings.HasPrefix(cur, "/") {
					newWindowDir, canOpenNewWindow = cur, true
				}
			}
		}
		if target == nil || target.IsDir {
			m.Item("在新窗口打开").
				Disabled(!canOpenNewWindow).
				OnClick(func() {
					if canOpenNewWindow {
						managerFor(a).openDirectoryInNewWindow(newWindowDir)
					}
				})
			m.Item("打开 Shell").
				Disabled(!canOpenNewWindow).
				OnClick(func() {
					if !canOpenNewWindow {
						return
					}
					if err := a.OpenShell(newWindowDir); err != nil {
						a.Notify(app.NoticeWarning, "无法打开 Shell", err.Error())
					}
				})
		}
		// Quick Access pin/unpin for directory targets (shell_quickaccess.go).
		shellQuickAccessMenuItem(a, tab, m, target, keys, entry, hasTarget)

		if connected && nav == app.NavReady && len(keys) > 1 {
			if entries := selectedPreviewEntries(tab, keys); len(entries) > 1 {
				m.Item(fmt.Sprintf("在新窗口预览所选（%d 个）", len(entries))).
					OnClick(func() { a.OpenPreviewEntriesForTab(tab, entries) })
			}
		}

		canDownload := false
		if connected && a.Download.Peek() == nil && len(keys) == 1 {
			switch {
			case target != nil && target.Path == keys[0]:
				canDownload = app.IsOrdinaryFile(*target)
			case target == nil && nav == app.NavReady && hasTarget:
				canDownload = app.IsOrdinaryFile(entry)
			default:
				_, canDownload = tab.DownloadCandidate()
			}
		}
		m.Item("下载到本地…").
			Disabled(!canDownload).
			OnClick(func() { startDownloadDialogForTab(a, tab) })

		copyEntries, _ := copyCandidates(tab, target)
		m.Item("复制文件").
			Disabled(!connected || nav != app.NavReady || len(copyEntries) == 0).
			OnClick(func() { copySelectedFiles(a, tab, target) })

		copyPathLabel := "复制远程路径"
		copyPathEnabled := connected && len(keys) > 0
		if connected && nav == app.NavReady && len(keys) == 0 && tab.CurrentPath.Peek() != "" {
			copyPathLabel = "复制当前目录路径"
			copyPathEnabled = true
		}
		m.Item(copyPathLabel).
			Disabled(!copyPathEnabled).
			OnClick(func() { copySelectedPaths(a, tab) })

		m.Submenu("排序方式", func(sub *mgo.Menu) {
			buildSortMenu(tab, sub)
		}).Disabled(!connected)

		m.Item("刷新").
			Disabled(!connected).
			OnClick(func() { tab.Refresh() })

		m.Item("隐藏文件").
			Checked(a.ShowHidden.Peek()).
			OnClick(func() { a.SetShowHidden(!a.ShowHidden.Peek()) })

		switch phase {
		case app.PhaseDisconnected:
			m.Item("连接…").OnClick(func() { connUI.Open.Set(true) })
		case app.PhaseConnected:
			m.Item("断开").OnClick(func() { connUI.requestDisconnect() })
		case app.PhaseConnecting:
			m.Item("断开").OnClick(a.Disconnect)
		default:
			// Disconnecting: no action until the session is closed.
			m.Item("断开中…").Disabled(true)
		}
	}
}
