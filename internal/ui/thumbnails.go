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
	if !app.IsThumbnailEntry(e) {
		fileVisual(e.Name, e.IsDir, e.IsSymlink, 19)
		return
	}
	token := a.ThumbnailRowVisible(tab, e)
	mgo.OnCleanup(func() { a.ThumbnailRowHidden(tab, token) })
	mgo.DynamicOn(func() app.ThumbnailView {
		_ = a.ThumbnailRevision.Get()
		return a.ThumbnailFor(tab, e)
	}, func(v app.ThumbnailView) {
		if v.Bitmap != nil {
			mgo.Box().Style(
				s.Width(22), s.Height(22), s.NoShrink(true), s.Radius(4),
				s.Background(colThumbSlotBg), s.Align(s.Center), s.Justify(s.Center),
				s.Overflow(s.Clip),
			).AccessHidden(true).Children(func() {
				mgo.Image(v.Bitmap).Fit(mgo.Contain).Style(s.Width(22), s.Height(22))
			})
			return
		}
		mgo.Box().Style(
			s.Width(22), s.Height(22), s.NoShrink(true), s.Align(s.Center), s.Justify(s.Center),
		).AccessHidden(true).Children(func() {
			fileVisual(e.Name, e.IsDir, e.IsSymlink, 19)
		})
	})
}
