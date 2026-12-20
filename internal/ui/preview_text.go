package ui

import (
	s "github.com/egoist/mygo/style"
	mgo "github.com/egoist/mygo/ui"

	"linux-file-look/internal/app"
)

func previewTextView(p *app.PreviewModel) {
	if p.Empty {
		previewStateView(icoFileOutline, s.Palette.Accent, colAccentSoft,
			"空文件", "这个文件没有可显示的内容。", s.Color{}, nil)
		return
	}
	mgo.Column().Style(s.Width(s.Fill), s.Grow(1), s.MinHeight(0), s.Gap(0)).Children(func() {
		if p.Truncated {
			mgo.Row().Style(
				s.Width(s.Fill), s.NoShrink(true), s.Padding(8, 14), s.Gap(8), s.Align(s.Center),
				s.Background(colBannerWarnBg), s.BorderWidth(0, 0, 1, 0), s.BorderColor(colDivider),
			).Children(func() {
				mgo.Icon(icoAlertTriangle).Style(s.FontSize(14), s.TextColor(s.Palette.Warning), s.NoShrink(true))
				mgo.Text("仅显示前 256 KiB，内容已截断").Style(s.FontSize(12), s.TextColor(s.Palette.Warning))
			})
		}
		previewTextArea(p.Text)
	})
}

// previewTextArea is the read-only text view: monospaced, unwrapped, selectable
// text in a container that scrolls both ways for long lines and long files.
func previewTextArea(text string) mgo.Element {
	return mgo.Box().Style(
		s.Width(s.Fill), s.Grow(1), s.MinHeight(0),
		s.Overflow(s.ScrollBoth), s.Padding(14, 16), s.Background(colCodeBg),
	).Label("文本内容").Children(func() {
		mgo.Text(text).Style(
			s.Font("monospace"), s.NoWrap(true), s.FontSize(13),
			s.LineHeight(1.55), s.NoShrink(true),
		).Selectable()
	})
}
