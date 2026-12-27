package ui

import (
	"fmt"
	"slices"
	"strings"
	"time"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/transfer"
	mgo "github.com/egoist/mygo/ui"

	"linux-file-look/internal/app"
	"linux-file-look/internal/preview"
	"linux-file-look/internal/remote"
)

// shellListState is what the middle pane redraws for. It carries only the
// coarse state; entry contents, sort order and selection are bindings.
type shellListState struct {
	phase    app.Phase
	nav      app.NavPhase
	view     app.BrowserViewMode
	empty    bool
	filtered bool
	retry    bool
}

// shellListPane is the middle pane for one tab: one state driven by the
// connection phase, the tab's navigation phase and whether the folder is
// empty. The context menu on the pane covers its blank areas; the table's
// cells have the same menu. While files are dragged over the window a
// translucent overlay marks the pane as the upload target.
const (
	selectionSyncImmediateLimit = 64
	selectionSyncDebounce       = 120 * time.Millisecond
)

func shellListPane(a *app.App, win *app.BrowserWindow, tab *app.BrowserTab, connUI *connectionUI, settingsUI *settingsUI, dropOver *mgo.Signal[bool], dragCtl *fileDragController) {
	// Mirror the table's selection into the tab. Watching Len with nil equal
	// wakes on every set revision without allocating a key slice on every
	// change; small selections sync immediately while large DragSelect sweeps
	// coalesce behind a short debounce.
	c := mgo.Current()
	var syncTimer func()
	cancelSyncTimer := func() {
		if syncTimer != nil {
			syncTimer()
			syncTimer = nil
		}
	}
	mgo.OnCleanup(cancelSyncTimer)
	mgo.WatchFunc(func() int {
		return tab.Selected.Len()
	}, func(n, _ int) {
		cancelSyncTimer()
		if n <= selectionSyncImmediateLimit {
			tab.SyncSelection(tab.Selected.PeekKeys())
			return
		}
		syncTimer = c.After(selectionSyncDebounce, func() {
			syncTimer = nil
			if !tab.Closed() {
				tab.SyncSelection(tab.Selected.PeekKeys())
			}
		})
	}, nil)

	// Hoist the sorted listing memo outside the view-mode switch so toggling
	// between Details and Large Icons shares one immutable sorted snapshot
	// without re-sorting or re-allocating.
	sorted := mgo.NewMemoFunc(func() []remote.Entry {
		return app.SortEntries(tab.Entries.Get(), tab.SortOrder.Get())
	}, slices.Equal)

	pane := mgo.Column().Style(
		s.Width(s.Fill), s.Height(s.Fill),
		s.Background(s.Palette.Surface),
	)
	pane.ContextMenu(shellMenuBuilder(a, tab, connUI, nil))
	attachClearSelectionOnBlank(pane, tab)
	pane.Children(func() {
		if tab.FilterOpen != nil && tab.FilterQuery != nil {
			mgo.Show(func() bool {
				return tab.FilterOpen.Get() && a.Phase.Get() == app.PhaseConnected
			}, func() {
				shellFilterBar(a, tab)
			})
		}
		if settingsUI != nil {
			mgo.Show(func() bool {
				if a.Phase.Get() != app.PhaseConnected || tab.ViewMode.Get() != app.ViewLargeIcons {
					return false
				}
				if a.HelperPromptDismissed != nil && a.HelperPromptDismissed.Get() {
					return false
				}
				st := a.ThumbnailState.Get()
				if !st.Supported || st.Enabled {
					return false
				}
				if ap := a.ActiveProfile.Get(); ap != nil && strings.EqualFold(strings.TrimSpace(ap.Username), "root") {
					return false
				}
				return hasOrdinaryImageEntry(tab.Entries.Get())
			}, func() {
				shellHelperDiscoveryBanner(a, settingsUI)
			})
		}
		mgo.DynamicOn(func() shellListState {
			st := shellListState{phase: a.Phase.Get()}
			st.view = tab.ViewMode.Get()
			switch st.phase {
			case app.PhaseConnected:
				st.nav = tab.NavPhase.Get()
				if st.nav == app.NavReady {
					st.empty = len(tab.Entries.Get()) == 0
					if st.empty && tab.FilterQuery != nil {
						st.filtered = strings.TrimSpace(tab.FilterQuery.Get()) != ""
					}
				}
			case app.PhaseDisconnected:
				st.retry = a.RetryAvailable.Get() || a.Dropped.Get()
			}
			return st
		}, func(st shellListState) {
			switch st.phase {
			case app.PhaseConnecting:
				shellBusyPane("正在连接…", "正在连接")
			case app.PhaseDisconnecting:
				shellBusyPane("正在断开…", "正在断开")
			case app.PhaseConnected:
				switch st.nav {
				case app.NavError:
					shellNavErrorPane(a, tab)
				case app.NavReady:
					if st.empty {
						if st.filtered {
							shellNoMatchPane(tab)
						} else {
							shellEmptyFolderPane()
						}
					} else if st.view == app.ViewLargeIcons {
						shellFileGrid(a, win, tab, sorted, connUI, dragCtl)
					} else {
						shellFileTable(a, win, tab, sorted, connUI, dragCtl)
					}
				default:
					// Idle and Loading: never keep the old folder's rows.
					shellBusyPane("正在加载…", "正在加载")
				}
			default:
				shellDisconnectedPane(a, connUI, st.retry)
			}
		})
		if dropOver != nil {
			mgo.Show(func() bool {
				return dropOver.Get() && a.Phase.Get() == app.PhaseConnected && tab.NavPhase.Get() == app.NavReady
			}, func() { shellDropOverlay(tab) })
		}
	})
}

// shellDropOverlay covers the list pane while local files are dragged over
// the window, showing where they will be uploaded.
func shellDropOverlay(tab *app.BrowserTab) {
	mgo.Box().Style(
		s.Position(s.Absolute), s.Left(0), s.Top(0), s.Right(0), s.Bottom(0),
		s.Align(s.Center), s.Justify(s.Center), s.Background(colAccentTint),
	).Children(func() {
		mgo.Column().Style(
			s.Padding(14, 22), s.Gap(6), s.Align(s.Center),
			s.Background(s.Palette.Surface), s.BorderWidth(1), s.BorderColor(s.Palette.Accent), s.Radius(10),
		).Children(func() {
			mgo.Icon(icoUpload).Style(s.FontSize(22), s.TextColor(s.Palette.Accent), s.NoShrink(true))
			mgo.Text("松开以上传到当前目录").Style(s.FontSize(14), s.FontWeight(s.Semibold))
			mgo.Text(func() string { return tab.CurrentPath.Get() }).Style(
				s.FontSize(12), s.TextColor(s.Palette.TextMuted), s.SingleLine(true), s.MaxWidth(420),
			)
		})
	})
}

// shellStatePanel is the shared layout for Explorer-style empty and error
// states: a soft icon tile, a clear title, supporting copy, and optional
// actions, centered in the content pane.
func shellStatePanel(icon *mgo.SVG, iconFg, iconBg s.Color, title string, description func() string, actions func()) {
	mgo.Column().Style(
		s.Width(s.Fill), s.Height(s.Fill), s.Align(s.Center), s.Justify(s.Center), s.Padding(24),
		s.Background(s.Palette.Surface),
	).Children(func() {
		mgo.Column().Style(
			s.Width(s.Fill), s.MaxWidth(380), s.Align(s.Center), s.Gap(8),
		).Children(func() {
			mgo.Box().Style(
				s.Width(64), s.Height(64), s.Radius(16), s.Background(iconBg),
				s.Align(s.Center), s.Justify(s.Center), s.MarginBottom(4), s.NoShrink(true),
			).Children(func() {
				mgo.Icon(icon).Style(s.FontSize(30), s.TextColor(iconFg), s.NoShrink(true))
			})
			mgo.Text(title).Style(
				s.FontSize(16), s.FontWeight(s.Semibold), s.TextAlign(s.Center), s.LineHeight(1.35),
			)
			if description != nil {
				mgo.Text(description).Style(
					s.FontSize(13), s.TextColor(s.Palette.TextMuted),
					s.TextAlign(s.Center), s.LineHeight(1.5),
				)
			}
			if actions != nil {
				mgo.Box().Style(s.MarginTop(6)).Children(actions)
			}
		})
	})
}

func shellBusyPane(text, spinnerLabel string) {
	mgo.Column().Style(
		s.Width(s.Fill), s.Height(s.Fill), s.Align(s.Center), s.Justify(s.Center),
		s.Gap(12), s.Padding(24), s.Background(s.Palette.Surface),
	).Children(func() {
		mgo.Box().Style(
			s.Width(56), s.Height(56), s.Radius(16), s.Background(colAccentTint),
			s.Align(s.Center), s.Justify(s.Center),
		).Children(func() {
			mgo.Spinner().Label(spinnerLabel)
		})
		mgo.Text(text).Style(s.FontSize(13), s.TextColor(s.Palette.TextMuted), s.TextAlign(s.Center))
	})
}

func hasOrdinaryImageEntry(entries []remote.Entry) bool {
	for i := range entries {
		if app.IsOrdinaryFile(entries[i]) && preview.Classify(entries[i].Name) == preview.KindImage {
			return true
		}
	}
	return false
}

func shellHelperDiscoveryBanner(a *app.App, settingsUI *settingsUI) {
	mgo.Row().Style(
		s.Width(s.Fill), s.NoShrink(true), s.Padding(7, 12), s.Gap(8), s.Align(s.Center),
		s.Background(colAccentTint), s.BorderWidth(0, 0, 1, 0), s.BorderColor(colDivider),
	).Children(func() {
		mgo.Icon(icoPhoto).Style(s.FontSize(15), s.TextColor(s.Palette.Accent), s.NoShrink(true))
		mgo.Text("开启可选远端助手可显示图片缩略图并加速浏览").Style(s.FontSize(12.5), s.Grow(1), s.MinWidth(0))
		compactPrimaryButton("前往设置", func() { settingsUI.Open.Set(true) }).
			Style(s.Height(24), s.Padding(0, 10), s.FontSize(11.5))
		compactSecondaryButton("不再提示", func() { a.DismissHelperPrompt() }).
			Style(s.Height(24), s.Padding(0, 10), s.FontSize(11.5))
	})
}

func shellFilterBar(a *app.App, tab *app.BrowserTab) {
	draft := mgo.NewSignal(tab.FilterQuery.Peek())
	mgo.Watch(draft.Get, func(q, prev string) {
		if q != prev {
			tab.SetFilterQuery(q)
		}
	})
	var inputEl mgo.Element
	mgo.Row().Style(
		s.Width(s.Fill), s.NoShrink(true), s.Padding(6, 10), s.Gap(8), s.Align(s.Center),
		s.Background(colNavPane), s.BorderWidth(0, 0, 1, 0), s.BorderColor(colDivider),
	).Children(func() {
		mgo.TextInput(draft).Label("筛选当前目录").
			Placeholder("筛选当前目录中的文件或文件夹（Esc 关闭）…").
			AutoFocus().
			OnKey(func(ev mgo.KeyEvent) bool {
				if ev.Key == mgo.KeyEscape {
					tab.ClearFilter()
					return true
				}
				return false
			}).
			Style(
				s.Grow(1), s.MinWidth(0), s.Height(28), s.MinHeight(28),
				s.Padding(0, 8), s.Background(colInputBg),
				s.BorderWidth(1), s.BorderColor(colDivider), s.Radius(6),
			).
			Ref(&inputEl)
		if tab.FilterFocusSeq != nil {
			mgo.Watch(tab.FilterFocusSeq.Get, func(seq, prev uint64) {
				if seq != prev {
					inputEl.Focus()
				}
			})
		}
		mgo.Text(func() string {
			shown := len(tab.Entries.Get())
			if a != nil && a.ShowHidden != nil {
				_ = a.ShowHidden.Get()
			}
			total := tab.AllEntriesCount()
			return fmt.Sprintf("%d / %d", shown, total)
		}).Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted), s.NoWrap(true))
		mgo.Button("").Label("清除筛选").Tooltip("清除筛选并关闭（Esc）").
			OnClick(func() { tab.ClearFilter() }).
			Style(styleGhostIconButton, s.Width(26), s.Height(26)).Children(func() {
			mgo.Icon(icoClose).Style(s.FontSize(13), s.NoShrink(true))
		})
	})
}

func shellNoMatchPane(tab *app.BrowserTab) {
	shellStatePanel(icoFolderOutline, s.Palette.Accent, colAccentSoft,
		"没有匹配的结果", func() string { return "当前筛选条件下没有找到文件或文件夹。" }, func() {
			compactSecondaryButton("清除筛选", func() { tab.ClearFilter() })
		})
}

func shellEmptyFolderPane() {
	shellStatePanel(icoFolderOutline, s.Palette.Accent, colAccentSoft,
		"此文件夹为空", func() string { return "这个目录中没有可显示的条目。可将本地文件或文件夹拖入此处上传。" }, nil)
}

func shellDisconnectedPane(a *app.App, connUI *connectionUI, retry bool) {
	shellStatePanel(icoPlug, s.Palette.Accent, colAccentSoft,
		"连接到 Linux 主机", func() string { return "连接到 Linux 主机后，可在这里只读浏览远程文件。" }, func() {
			mgo.Row().Style(s.Gap(8), s.Justify(s.Center), s.Wrap(true)).Children(func() {
				if retry {
					compactPrimaryButton("重连", func() { _ = connUI.reconnect() }).
						Tooltip("使用同一连接资料重新连接")
					compactSecondaryButton("管理连接…", func() { connUI.Open.Set(true) }).
						Tooltip("新建、编辑或删除已保存的连接")
				} else {
					compactPrimaryButton("新建连接", func() { connUI.Open.Set(true) }).
						Tooltip("添加一个 SSH/SFTP 连接")
				}
			})
		})
}

func shellNavErrorPane(a *app.App, tab *app.BrowserTab) {
	shellStatePanel(icoAlertTriangle, s.Palette.Danger, colDangerSoft,
		"无法加载此文件夹", tab.NavError.Get, func() {
			compactPrimaryButton("重试", func() { tab.Refresh() }).Tooltip("重新加载当前目录")
		})
}

var (
	shellFileTableColumns = []mgo.TableColumn{
		{ID: "name", Title: "名称", Width: 0, MinWidth: 150, Sortable: true},
		{ID: "modified", Title: "修改时间", Width: 148, MinWidth: 112, Sortable: true},
		{ID: "type", Title: "类型", Width: 92, MinWidth: 68, Sortable: true},
		{ID: "size", Title: "大小", Width: 88, MinWidth: 64, Align: s.End, Sortable: true},
		{ID: "mode", Title: "权限", Width: 88, MinWidth: 68, Sortable: false},
	}
	styleListCellRow = s.Of(
		s.Width(s.Fill), s.Height(s.Fill), s.MinWidth(0), s.Align(s.Center),
	)
	styleListCellDragHandle = s.Of(
		s.MinWidth(0), s.Shrink(1), s.Align(s.Center), s.Gap(4),
	)
	styleListCellIconBox = s.Of(
		s.Padding(2), s.NoShrink(true), s.Align(s.Center), s.Justify(s.Center),
	)
	styleListCellName = s.Of(
		s.MinWidth(0), s.Shrink(1), s.NoWrap(true), s.SingleLine(true),
	)
	styleListCellMuted = s.Of(
		s.NoWrap(true), s.SingleLine(true), s.Opacity(0.82),
	)
)

const (
	dragHandleIconTooltip = "按住拖动到资源管理器或桌面可复制；Ctrl+C 可复制文件"
	dragHandleNameSuffix  = "（按住拖动可复制到本机，Ctrl+C 可复制文件）"
)

func attachFileDrag(el mgo.Element, dragData func() transfer.Data, opts transfer.DragOptions) mgo.Element {
	if dragData == nil {
		return el
	}
	return el.DragDataFrom(dragData, opts).DragStartDistance(dragHandleStartDistance)
}

func fileDragHandle(dragCtl *fileDragController, tab *app.BrowserTab, entry remote.Entry) (dragData func() transfer.Data, nameTip string) {
	if dragCtl == nil || !app.IsOrdinaryFile(entry) {
		return nil, entry.Name
	}
	return dragCtl.dragDataFor(tab, entry), entry.Name + dragHandleNameSuffix
}

// shellFileTable is the virtualized details table for the active tab's folder.
// Pressing and sliding over blank row space or non-name columns selects a
// range (DragSelect). The icon and filename form one contiguous drag-out
// handle whose start distance (< DragSelect slop) guarantees drag-out never
// wipes a multi-selection or selects neighboring rows.
// attachClearSelectionOnBlank clears tab's selection on a plain primary-button
// press hitting el directly (blank space not claimed by an interactive child).
func attachClearSelectionOnBlank(el mgo.Element, tab *app.BrowserTab) {
	if tab == nil {
		return
	}
	el.OnPointer(func(ev mgo.PointerEvent) {
		if ev.Kind == mgo.PointerPress && ev.Button == 0 && ev.Mods == 0 {
			tab.ClearSelection()
		}
	})
}

func handleFileViewKey(a *app.App, tab *app.BrowserTab, ev mgo.KeyEvent) bool {
	if ev.Mods == 0 && ev.Key == mgo.KeyEscape {
		if tab.FilterOpen != nil && tab.FilterOpen.Peek() {
			tab.ClearFilter()
			return true
		}
		if tab.Selected.PeekLen() > 0 {
			tab.ClearSelection()
			return true
		}
	}
	if ev.Mods == mgo.Ctrl && ev.Key == mgo.KeyC {
		copySelectedFiles(a, tab, nil)
		return true
	}
	if ev.Mods == 0 && ev.Key == mgo.KeyBackspace {
		tab.Up()
		return true
	}
	if ev.Mods == 0 && ev.Key == mgo.KeySpace && a.Phase.Peek() == app.PhaseConnected && tab.NavPhase.Peek() == app.NavReady {
		keys := tab.Selected.PeekKeys()
		if len(keys) == 1 {
			entries := tab.Entries.Peek()
			for i := range entries {
				if entries[i].Path == keys[0] && app.IsOrdinaryFile(entries[i]) {
					tab.ActivateEntry(entries[i])
					return true
				}
			}
		}
	}
	return false
}

func shellFileTable(a *app.App, win *app.BrowserWindow, tab *app.BrowserTab, sorted *mgo.Memo[[]remote.Entry], connUI *connectionUI, dragCtl *fileDragController) {
	var dragOpts transfer.DragOptions
	if dragCtl != nil {
		dragOpts = transfer.DragOptions{
			Operations: transfer.Copy,
			Done:       dragCtl.immediateDone,
		}
	}

	cell := func(e remote.Entry, col int) {
		switch col {
		case 0:
			dragData, nameTip := fileDragHandle(dragCtl, tab, e)
			mgo.Row().Style(styleListCellRow).Children(func() {
				handle := mgo.Row().Style(styleListCellDragHandle)
				if dragData != nil {
					handle = attachFileDrag(handle.Tooltip(dragHandleIconTooltip), dragData, dragOpts)
				}
				handle.Children(func() {
					mgo.Box().Style(styleListCellIconBox).Children(func() {
						fileVisualForCell(a, tab, e)
					})
					mgo.Text(e.Name).Style(styleListCellName).Tooltip(nameTip)
				})
			})
		case 1:
			mgo.Text(app.FormatModified(e.ModTime)).Style(styleListCellMuted)
		case 2:
			mgo.Text(app.EntryTypeLabel(e)).Style(styleListCellMuted)
		case 3:
			mgo.Text(app.FormatSize(e.Size, e.IsDir)).Style(styleListCellMuted)
		case 4:
			mgo.Text(app.FormatPermissions(e.Mode)).Style(styleListCellMuted, s.Font("monospace"), s.FontSize(12))
		}
	}

	mgo.Column().Style(
		s.Width(s.Fill), s.Height(s.Fill), s.Padding(6, 8, 0, 8),
		s.Background(s.Palette.Surface),
	).Children(func() {
		tb := mgo.Table(sorted, func(e remote.Entry) string { return e.Path }, shellFileTableColumns, cell).
			Sort(tab.SortOrder).
			SelectMany(tab.Selected).
			DragSelect().
			Columns(a.TableLayout).
			RoundRows().
			RowHeight(38).
			RowLabel(func(e remote.Entry) string { return e.Name }).
			Label("文件列表").
			OnActivate(tab.ActivateEntry).
			CellMenu(func(m *mgo.Menu, e remote.Entry, col int) {
				entry := e
				shellMenuBuilder(a, tab, connUI, &entry)(m)
			}).
			HeaderMenu(func(m *mgo.Menu, col int) {
				shellMenuBuilder(a, tab, connUI, nil)(m)
			}).
			Style(s.Width(s.Fill), s.Height(s.Fill))
		tb.Rows.SelectionColor(colRowSelected).SelectionTextColor(colRowSelectedText)
		if tab.ListScroll != nil {
			tb.Rows.TrackScroll(tab.ListScroll)
		}
		attachClearSelectionOnBlank(tb.Rows.Element, tab)
		tb.Rows.OnKey(func(ev mgo.KeyEvent) bool {
			return handleFileViewKey(a, tab, ev)
		})
	})
}
