package ui

import (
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

var (
	styleGridCellColumn = s.Of(
		s.Width(s.Fill), s.Height(s.Fill), s.MinWidth(0),
		s.Align(s.Center), s.Justify(s.Center), s.Gap(6),
	)
	styleGridVisualSlot = s.Of(
		s.Width(gridSlotSize), s.Height(gridSlotSize),
		s.NoShrink(true), s.Align(s.Center), s.Justify(s.Center),
	)
	styleGridCellName = s.Of(
		s.Width(s.Fill), s.MinWidth(0),
		s.FontSize(12.5), s.FontWeight(s.Medium), s.LineHeight(1.3),
		s.TextAlign(s.Center), s.MaxLines(2), s.BreakAll(true),
	)
)

// shellFileGrid is the large-icon view for the active tab's folder. It uses
// MyGo's virtualized GridView so only the cells in the viewport are mounted
// and can request thumbnails. The filename sits under a large visual slot;
// date, type and size columns are intentionally omitted. All selection,
// activation, context-menu and drag-out commands act on the same tab model
// as the detailed list.
func shellFileGrid(a *app.App, win *app.BrowserWindow, tab *app.BrowserTab, sorted *mgo.Memo[[]remote.Entry], connUI *connectionUI, dragCtl *fileDragController) {
	var dragOpts transfer.DragOptions
	if dragCtl != nil {
		dragOpts = transfer.DragOptions{
			Operations: transfer.Copy,
			Done:       dragCtl.immediateDone,
		}
	}

	mgo.Column().Style(
		s.Width(s.Fill), s.Height(s.Fill), s.Padding(6, 8, 0, 8),
		s.Background(s.Palette.Surface),
	).Children(func() {
		grid := mgo.GridView(sorted, func(e remote.Entry) string { return e.Path },
			func(e remote.Entry, r mgo.ListRow) {
				entry := e
				dragData, nameTip := fileDragHandle(dragCtl, tab, entry)

				r.Element().ContextMenu(shellMenuBuilder(a, tab, connUI, &entry))
				dragCtl.attachGridSelectionGuard(tab, entry, r.Element())
				if dragData != nil {
					attachFileDrag(r.Element(), dragData, dragOpts)
				}
				mgo.Column().Style(styleGridCellColumn).Children(func() {
					visual := mgo.Box().Style(styleGridVisualSlot)
					if dragData != nil {
						visual = visual.Tooltip(dragHandleIconTooltip)
					}
					visual.Children(func() {
						fileVisualForSlot(a, tab, entry, gridSlotSize, gridIconSize, 9, true)
					})
					mgo.Text(entry.Name).Style(styleGridCellName).Tooltip(nameTip)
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
			ContextMenu(shellMenuBuilder(a, tab, connUI, nil)).
			OnKey(func(ev mgo.KeyEvent) bool {
				return handleFileViewKey(a, tab, ev)
			})
		if tab.GridScroll != nil {
			grid.TrackScroll(tab.GridScroll)
		}
		attachClearSelectionOnBlank(grid, tab)
	})
}
