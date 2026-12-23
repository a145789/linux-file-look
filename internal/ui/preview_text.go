package ui

import (
	s "github.com/egoist/mygo/style"
	mgo "github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"
	"github.com/egoist/mygo/ui/richtext"

	"linux-file-look/internal/app"
)

// markdownModes are the segments of a Markdown preview's view switch.
const (
	markdownRendered = iota
	markdownSource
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
			previewMarkdownView(*p.MarkdownText, p.Name, p.Text)
		} else {
			previewSourceArea(p.Name, p.Text, false)
		}
	})
}

// previewSourceArea renders a text file as a read-only code view with line
// numbers and soft wrapping. When the file's name, its shebang, or one of
// the preview's extra script and config languages names a highlighter (see
// previewSourceLanguage), the code is syntax-highlighted; everything else
// stays plain text between the numbers.
func previewSourceArea(name, text string, markdown bool) mgo.Element {
	return previewSourceEditor(previewSourceState(name, text, markdown))
}

// previewSourceState builds the editor state behind a read-only source view.
// markdown forces Markdown highlighting for the source side of a Markdown
// document whose extension (for example .mkdn) ui/syntax does not know.
//
// The state is built once per preview model and reused when the Markdown
// source is shown again. Nothing in it can edit the buffer: ReadOnly disables
// every command that would change the text, and the decorations of an editing
// surface (folding marks, the active line, whitespace dots, carets) are off.
func previewSourceState(name, text string, markdown bool) *editor.State {
	buf := editor.NewBuffer(text)
	var lang *editor.Language
	if markdown {
		lang = editor.LanguageNamed("Markdown")
	} else {
		lang = previewSourceLanguage(name, text)
	}
	buf.SetLanguage(lang)
	return &editor.State{
		Buffer:          buf,
		Label:           "文本内容",
		ReadOnly:        true,
		SoftWrap:        true,
		LineNumbers:     editor.LineNumbersOn,
		Whitespace:      editor.WhitespaceNone,
		NoFolding:       true,
		NoAutoClose:     true,
		NoActiveLine:    true,
		NoStickyScroll:  true,
		NoScrollPastEnd: true,
		CursorShape:     editor.CursorNone,
		KeepScrollbars:  true,
		Theme:           previewSourceTheme(),
	}
}

// previewSourceTheme is MyGo's default editor palette with the preview's
// surface colours and one addition: variables ($name in shells, PowerShell
// and Perl, %name% in batch, declared variables in other languages) take an
// accent colour instead of blending into the text.
func previewSourceTheme() *editor.Theme {
	th := &editor.Theme{
		Background:       colCodeBg,
		LineNumber:       s.Palette.TextMuted,
		ActiveLineNumber: s.Palette.TextMuted,
		GutterBorder:     colDivider,
	}
	th.Tokens[editor.TokenVariable] = editor.TokenStyle{
		Color: s.LightDark(s.Hex("#0550ae"), s.Hex("#79c0ff")),
	}
	return th
}

// previewSourceEditor mounts a prepared source state. The editor scrolls
// itself and keeps its text selectable and copyable, but not editable.
func previewSourceEditor(st *editor.State) mgo.Element {
	return editor.View(st).Style(s.Width(s.Fill), s.Grow(1), s.MinHeight(0))
}

// previewMarkdownView shows a Markdown document as rendered rich text, with
// a switch above it to read its highlighted source instead. The choice is
// local to this preview: a new model, another file or a retry resets it to
// the rendered view.
func previewMarkdownView(text richtext.Text, name, raw string) {
	mode := mgo.NewSignal(markdownRendered)
	// The rendered document is prepared once here, on the main thread, and
	// reused when the switch returns to it. The source editor is built on
	// the first switch to 源码 and then reused, so a preview that stays on
	// 预览 does not hold a second copy of the raw text.
	doc := richtext.NewDocument(text)
	var source *editor.State
	mgo.Column().Style(
		s.Width(s.Fill), s.Grow(1), s.MinHeight(0), s.Background(colPreviewBg),
	).Children(func() {
		previewMarkdownToolbar(mode)
		mgo.TabPanels(mode,
			func() { previewMarkdownArea(doc) },
			func() {
				if source == nil {
					source = previewSourceState(name, raw, true)
				}
				previewSourceEditor(source)
			},
		)
	})
}

// previewMarkdownToolbar sits above a Markdown document and carries the
// rendered/source switch. Assistive technology sees a radio group whose
// checked segment is the view on screen.
func previewMarkdownToolbar(mode *mgo.Signal[int]) mgo.Element {
	return mgo.Row().Style(
		s.Width(s.Fill), s.NoShrink(true), s.Align(s.Center), s.Gap(8), s.Padding(6, 12),
		s.Background(colPreviewBg), s.BorderWidth(0, 0, 1, 0), s.BorderColor(colDivider),
	).Children(func() {
		mgo.Text("Markdown").Style(
			s.FontSize(12), s.FontWeight(s.Medium), s.TextColor(s.Palette.TextMuted),
			s.SingleLine(true), s.Grow(1),
		)
		mgo.Segmented(mode, "预览", "源码").Label("Markdown 查看方式")
	})
}

// previewMarkdownArea renders a parsed Markdown document in MyGo's read-only
// rich text editor. The document is made once with the preview model;
// resizing only relayouts it and switching back from the source reuses it.
func previewMarkdownArea(doc *richtext.Document) mgo.Element {
	return mgo.Column().Style(
		s.Width(s.Fill), s.Grow(1), s.MinHeight(0),
		s.Background(colPreviewBg), s.Padding(6, 10),
	).Children(func() {
		previewMarkdownEditor(doc)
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
