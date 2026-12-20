package ui

import (
	s "github.com/egoist/mygo/style"
	mgo "github.com/egoist/mygo/ui"

	"linux-file-look/internal/app"
)

func previewImageView(p *app.PreviewModel) {
	if p.Image == nil {
		previewMessageView("图片无法显示")
		return
	}
	label := "图片预览"
	if p.Name != "" {
		label = p.Name + " 图片预览"
	}
	mgo.Box().Style(
		s.Width(s.Fill), s.Grow(1), s.MinHeight(0), s.Padding(12), s.Background(colPreviewBg),
	).Children(func() {
		mgo.Box().Style(
			s.Width(s.Fill), s.Height(s.Fill), s.Radius(8), s.Overflow(s.Clip),
			s.Background(colPreviewCanvasBg), s.BorderWidth(1), s.BorderColor(colDivider),
		).Children(func() {
			mgo.Image(p.Image).Fit(mgo.Contain).
				Style(s.Width(s.Fill), s.Height(s.Fill)).Label(label)
		})
	})
}
