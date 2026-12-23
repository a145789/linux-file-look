package ui

import (
	s "github.com/egoist/mygo/style"
	mgo "github.com/egoist/mygo/ui"

	"linux-file-look/internal/app"
	"linux-file-look/internal/remote"
)

// fileVisualForCell replaces the type icon with a fixed 22 DIP thumbnail slot
// for ordinary image rows. Before a thumbnail arrives, on failure, or when
// the helper is disabled, the original 19 DIP icon remains in the same slot
// so row height, alignment and columns do not change.
func fileVisualForCell(a *app.App, tab *app.BrowserTab, e remote.Entry) {
	fileVisualForSlot(a, tab, e, 22, 19, 4, false)
}

var (
	styleThumbSlotBase = s.Of(
		s.NoShrink(true), s.Background(colThumbSlotBg),
		s.Align(s.Center), s.Justify(s.Center), s.Overflow(s.Clip),
	)
	styleThumbFrameBorder = s.Of(s.BorderWidth(1), s.BorderColor(colDivider))
)

// fileVisualForSlot renders either the prepared thumbnail or the original
// flat file/folder icon inside a fixed square slot. framed adds the subtle
// card edge used by the large-icon grid; the 22 DIP list slot keeps its
// original unframed look.
func fileVisualForSlot(a *app.App, tab *app.BrowserTab, e remote.Entry, slotSize, iconSize, radius float32, framed bool) {
	if !app.IsThumbnailEntry(e) {
		fileVisual(e.Name, e.IsDir, e.IsSymlink, iconSize)
		return
	}
	token := a.ThumbnailRowVisible(tab, e)
	mgo.OnCleanup(func() { a.ThumbnailRowHidden(tab, token) })
	mgo.DynamicOn(func() app.ThumbnailView {
		_ = a.ThumbnailRevision.Get()
		return a.ThumbnailFor(tab, e)
	}, func(v app.ThumbnailView) {
		if v.Bitmap != nil {
			box := mgo.Box().Style(styleThumbSlotBase, s.Width(slotSize), s.Height(slotSize), s.Radius(radius))
			if framed {
				box = box.Style(styleThumbFrameBorder)
			}
			box.AccessHidden(true).Children(func() {
				mgo.Image(v.Bitmap).Fit(mgo.Contain).Style(s.Width(slotSize), s.Height(slotSize))
			})
			return
		}
		mgo.Box().Style(
			s.Width(slotSize), s.Height(slotSize), s.NoShrink(true), s.Align(s.Center), s.Justify(s.Center),
		).AccessHidden(true).Children(func() {
			fileVisual(e.Name, e.IsDir, e.IsSymlink, iconSize)
		})
	})
}
