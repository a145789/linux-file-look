package ui

import (
	"slices"

	s "github.com/egoist/mygo/style"
	"github.com/egoist/mygo/transfer"
	mgo "github.com/egoist/mygo/ui"

	"linux-file-look/internal/app"
	"linux-file-look/internal/remote"
)

const (
	gridCellMinWidth float32 = 140
	gridCellHeight   float32 = 180
	gridSlotSize     float32 = 124
	gridIconSize     float32 = 96
	gridCellGap      float32 = 10
)

// shellFileGrid is the large-icon view for the active tab's folder. It uses
// MyGo's virtualized GridView so only the cells in the viewport are mounted
// and can request thumbnails. The filename sits under a large visual slot;
// date, type and size columns are intentionally omitted. All selection,
// activation, context-menu and drag-out commands act on the same tab model
// as the detailed list.
func shellFileGrid(a *app.App, tab *app.BrowserTab, connUI *connectionUI, dragCtl *fileDragController) {
	sorted := mgo.NewMemoFunc(func() []remote.Entry {
		return app.SortEntries(tab.Entries.Get(), tab.SortOrder.Get())
	}, slices.Equal)

	mgo.Column().Style(
		s.Width(s.Fill), s.Height(s.Fill), s.Padding(6, 8, 0, 8),
		s.Background(s.Palette.Surface),
	).Children(func() {
		mgo.GridView(sorted, func(e remote.Entry) string { return e.Path },
			func(e remote.Entry, r mgo.ListRow) {
				entry := e
				draggable := dragCtl != nil && app.IsOrdinaryFile(entry)
				asHandle := func(el mgo.Element) mgo.Element {
					if !draggable {
						return el
					}
					return el.Style(s.Cursor(s.CursorGrab)).
						DragDataFrom(dragCtl.dragDataFor(tab, entry), transfer.DragOptions{
							Operations: transfer.Copy,
							Done:       dragCtl.immediateDone,
						})
				}

				r.Element().ContextMenu(shellMenuBuilder(a, tab, connUI, &entry))
				mgo.Column().Style(
					s.Width(s.Fill), s.Height(s.Fill), s.MinWidth(0),
					s.Align(s.Center), s.Justify(s.Center), s.Gap(6),
				).Children(func() {
					// The visual and filename are the drag-out handles,
					// matching the ordinary-file rows of the details table.
					visual := mgo.Box().Style(
						s.Width(gridSlotSize), s.Height(gridSlotSize),
						s.NoShrink(true), s.Align(s.Center), s.Justify(s.Center),
					)
					if draggable {
						visual = visual.Tooltip("按住拖动到资源管理器或桌面可复制")
					}
					visual = asHandle(visual)
					visual.Children(func() {
						fileVisualForSlot(a, tab, entry, gridSlotSize, gridIconSize, 9, true)
					})

					name := mgo.Text(entry.Name).Style(
						s.Width(s.Fill), s.MinWidth(0),
						s.FontSize(12.5), s.FontWeight(s.Medium), s.LineHeight(1.3),
						s.TextAlign(s.Center), s.MaxLines(2), s.BreakAll(true),
					)
					if draggable {
						name = name.Tooltip(entry.Name + "（按住拖动可复制到本地）")
					} else {
						name = name.Tooltip(entry.Name)
					}
					asHandle(name)
				})
			}).
			SelectMany(tab.Selected).
			OnActivate(tab.ActivateEntry).
			ItemLabel(func(e remote.Entry) string { return e.Name }).
			CellSize(gridCellMinWidth, gridCellHeight).
			Style(
				s.Width(s.Fill), s.Height(s.Fill),
				s.Padding(10), s.Gap(gridCellGap),
				s.Background(s.Palette.Surface),
			).
			Label("文件网格").
			ContextMenu(shellMenuBuilder(a, tab, connUI, nil))
	})
}
