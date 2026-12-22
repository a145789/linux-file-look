package ui

import (
	"slices"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/transfer"
	mgo "github.com/egoist/mygo/ui"

	"linux-file-look/internal/app"
	"linux-file-look/internal/remote"
)

// shellListState is what the middle pane redraws for. It carries only the
// coarse state; entry contents, sort order and selection are bindings.
type shellListState struct {
	phase app.Phase
	nav   app.NavPhase
	view  app.BrowserViewMode
	empty bool
	retry bool
}

// shellListPane is the middle pane for one tab: one state driven by the
// connection phase, the tab's navigation phase and whether the folder is
// empty. The context menu on the pane covers its blank areas; the table's
// cells have the same menu. While files are dragged over the window a
// translucent overlay marks the pane as the upload target.
func shellListPane(a *app.App, tab *app.BrowserTab, connUI *connectionUI, dropOver *mgo.Signal[bool], dragCtl *fileDragController) {
	// Mirror the table's selection into the tab. Selected is the source of
	// truth, and Keys returns a fresh slice owned by this watch. SyncSelection
	// sorts that slice once and adopts it as the normalized snapshot; the
	// watch reruns only when the set's revision actually changes.
	mgo.WatchFunc(func() []string {
		return tab.Selected.Keys()
	}, func(keys, _ []string) {
		tab.SyncSelection(keys)
	}, nil)

	pane := mgo.Column().Style(
		s.Width(s.Fill), s.Height(s.Fill),
		s.Background(s.Palette.Surface),
	)
	pane.ContextMenu(shellMenuBuilder(a, tab, connUI, nil))
	pane.Children(func() {
		mgo.DynamicOn(func() shellListState {
			st := shellListState{phase: a.Phase.Get()}
			st.view = tab.ViewMode.Get()
			switch st.phase {
			case app.PhaseConnected:
				st.nav = tab.NavPhase.Get()
				if st.nav == app.NavReady {
					st.empty = len(tab.Entries.Get()) == 0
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
						shellEmptyFolderPane()
					} else if st.view == app.ViewLargeIcons {
						shellFileGrid(a, tab, connUI, dragCtl)
					} else {
						shellFileTable(a, tab, connUI, dragCtl)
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

func shellEmptyFolderPane() {
	shellStatePanel(icoFolderOutline, s.Palette.Accent, colAccentSoft,
		"此文件夹为空", func() string { return "这个目录中没有可显示的条目。" }, nil)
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

// shellFileTable is the virtualized details table for the active tab's folder.
// Pressing and sliding over rows selects a range (DragSelect). The file icon
// and file name of an ordinary file row are the drag handles for dragging
// files out to Windows Explorer or the desktop; the name text hugs short
// names and shrinks only when it is too long for the column, so the blank
// space after a short name still drag-selects.
func shellFileTable(a *app.App, tab *app.BrowserTab, connUI *connectionUI, dragCtl *fileDragController) {
	sorted := mgo.NewMemoFunc(func() []remote.Entry {
		return app.SortEntries(tab.Entries.Get(), tab.SortOrder.Get())
	}, slices.Equal)

	cols := []mgo.TableColumn{
		{ID: "name", Title: "名称", Width: 0, MinWidth: 150, Sortable: true},
		{ID: "modified", Title: "修改时间", Width: 148, MinWidth: 112, Sortable: true},
		{ID: "type", Title: "类型", Width: 92, MinWidth: 68, Sortable: true},
		{ID: "size", Title: "大小", Width: 88, MinWidth: 64, Align: s.End, Sortable: true},
	}

	cell := func(e remote.Entry, col int) {
		switch col {
		case 0:
			// The file icon and the file name are drag handles for dragging
			// ordinary files out to Explorer or the desktop. The rest of the
			// row keeps the table's drag-select gesture for choosing a range;
			// the name text hugs short names and shrinks only when the name
			// is too long for the column.
			draggable := dragCtl != nil && app.IsOrdinaryFile(e)
			asHandle := func(el mgo.Element) mgo.Element {
				if !draggable {
					return el
				}
				return el.Style(s.Cursor(s.CursorGrab)).
					DragDataFrom(dragCtl.dragDataFor(tab, e), transfer.DragOptions{
						Operations: transfer.Copy,
						Done:       dragCtl.immediateDone,
					})
			}
			mgo.Row().Style(
				s.Width(s.Fill), s.Height(s.Fill), s.MinWidth(0), s.Align(s.Center), s.Gap(4),
			).Children(func() {
				icon := mgo.Box().Style(
					s.Padding(2), s.NoShrink(true), s.Align(s.Center), s.Justify(s.Center),
				)
				if draggable {
					icon = icon.Tooltip("按住拖动到资源管理器或桌面可复制")
				}
				icon = asHandle(icon)
				icon.Children(func() { fileVisualForCell(a, tab, e) })
				name := mgo.Text(e.Name).
					Style(s.MinWidth(0), s.Shrink(1), s.NoWrap(true), s.SingleLine(true))
				if draggable {
					name = name.Tooltip(e.Name + "（按住拖动可复制到本地）")
				} else {
					name = name.Tooltip(e.Name)
				}
				asHandle(name)
			})
		case 1:
			mgo.Text(app.FormatModified(e.ModTime)).Style(s.NoWrap(true), s.SingleLine(true), s.Opacity(0.82))
		case 2:
			mgo.Text(app.EntryTypeLabel(e)).Style(s.NoWrap(true), s.SingleLine(true), s.Opacity(0.82))
		case 3:
			mgo.Text(app.FormatSize(e.Size, e.IsDir)).Style(s.NoWrap(true), s.SingleLine(true), s.Opacity(0.82))
		}
	}

	mgo.Column().Style(
		s.Width(s.Fill), s.Height(s.Fill), s.Padding(6, 8, 0, 8),
		s.Background(s.Palette.Surface),
	).Children(func() {
		tb := mgo.Table(sorted, func(e remote.Entry) string { return e.Path }, cols, cell).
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
	})
}
