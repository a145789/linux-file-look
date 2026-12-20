package ui

import (
	s "github.com/egoist/mygo/style"
	mgo "github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/richtext"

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
		if p.Markdown && p.MarkdownText != nil {
			previewMarkdownArea(*p.MarkdownText)
		} else {
			previewTextArea(p.Text)
		}
	})
}

// previewTextArea is the read-only plain text view: monospaced, selectable
// text wrapped to the container's width. BreakAll also breaks long words and
// strings without spaces, so the container only scrolls vertically.
func previewTextArea(text string, trackers ...*mgo.ScrollState) mgo.Element {
	area := mgo.Box().Style(
		s.Width(s.Fill), s.Grow(1), s.MinHeight(0),
		s.Overflow(s.Scroll), s.Padding(14, 16), s.Background(colCodeBg),
	).Label("文本内容").Children(func() {
		mgo.Text(text).Style(
			s.Width(s.Fill), s.Font("monospace"), s.FontSize(13),
			s.LineHeight(1.55), s.BreakAll(true),
		).Selectable()
	})
	for _, st := range trackers {
		if st != nil {
			area.TrackScroll(st)
		}
	}
	return area
}

// previewMarkdownArea renders parsed Markdown in MyGo's read-only rich text
// editor. The document is made once here, when the DynamicOn branch for a
// preview model is built on the main thread; resizing only relayouts it.
func previewMarkdownArea(text richtext.Text) mgo.Element {
	return mgo.Column().Style(
		s.Width(s.Fill), s.Grow(1), s.MinHeight(0),
		s.Background(colPreviewBg), s.Padding(6, 10),
	).Children(func() {
		previewMarkdownEditor(richtext.NewDocument(text))
	})
}

// previewMarkdownEditor mounts an already parsed document as a read-only
// editor: text remains selectable and copyable, Markdown shortcuts are off,
// and only http, https and mailto links are handed to the system browser.
func previewMarkdownEditor(doc *richtext.Document) mgo.Element {
	c := mgo.Current()
	return mgo.Column().Style(
		s.Width(s.Fill), s.Grow(1), s.MinHeight(0),
	).Children(func() {
		richtext.EditorBase(doc, richtext.EditorOptions{
			Label:      "文本内容",
			ReadOnly:   true,
			NoMarkdown: true,
			// Space body paragraphs a little for a reading view while
			// keeping the rest of MyGo's theme-aware defaults.
			Theme: &richtext.Theme{ParagraphSpacing: 0.6},
			OnLink: func(url string) {
				if mgo.SafeToOpen(url) {
					c.OpenURL(url)
				}
			},
		}).Style(s.Width(s.Fill), s.Grow(1), s.MinHeight(0))
	})
}
