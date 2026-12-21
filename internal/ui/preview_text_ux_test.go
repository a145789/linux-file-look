package ui

import (
	"bytes"
	"image"
	"image/color"
	"math"
	"strings"
	"testing"
	"time"

	s "github.com/egoist/mygo/style"
	mgo "github.com/egoist/mygo/ui"
	"github.com/egoist/mygo/ui/editor"
	"github.com/egoist/mygo/ui/richtext"

	"linux-file-look/internal/app"
)

func markdownPreviewModel(name, raw string) *app.PreviewModel {
	parsed := richtext.ParseMarkdown(raw)
	return &app.PreviewModel{
		Phase: app.PreviewReady, Kind: app.PreviewText, HasEntry: true,
		Name: name, TypeLabel: "MD", Size: int64(len(raw)),
		Text: raw, Markdown: true, MarkdownText: &parsed, CanDownload: true,
	}
}

// previewField returns the preview's text field as assistive technology sees
// it. Plain text, code and Markdown source use the code editor; the rendered
// Markdown document uses the rich text editor. Both are read-only text fields
// named 文本内容 whose value is the full text they show.
func previewField(t *testing.T, tt *mgo.Tester) mgo.AccessInfo {
	t.Helper()
	info, ok := tt.AccessByRole(mgo.RoleTextField, "文本内容")
	if !ok {
		t.Fatalf("preview not exposed as text field 文本内容; access=%+v", tt.AccessAll())
	}
	return info
}

// markdownSegment reports whether the Markdown view switch's segment with
// the given label is checked.
func markdownSegment(t *testing.T, tt *mgo.Tester, label string) bool {
	t.Helper()
	info, ok := tt.AccessByRole(mgo.RoleRadio, label)
	if !ok {
		t.Fatalf("Markdown view switch has no %q segment; access=%+v", label, tt.AccessAll())
	}
	if !info.Segment {
		t.Errorf("%q is not marked as a segment: %+v", label, info)
	}
	return info.Checked
}

// TestPreviewPlainTextWrapsWithPaneWidth verifies that a plain-text source
// view soft-wraps a long line and a long unbroken token at the width left by
// the line-number gutter, reflows to more rows when narrowed, never scrolls
// sideways, and can bring the tail of the text into view inside the pane.
func TestPreviewPlainTextWrapsWithPaneWidth(t *testing.T) {
	longToken := strings.Repeat("abcdefghij0123456789", 12)
	tail := "END-OF-TEXT"
	body := longToken + "\n" + strings.Repeat("wrapped words stay readable ", 90) + tail
	st := previewSourceState("long.txt", body, false)
	tt := mgo.NewTester(func() {
		mgo.Column().Style(s.Width(s.Fill), s.Height(s.Fill)).Children(func() {
			previewSourceEditor(st)
		})
	}, 820, 420)
	defer tt.Close()
	tt.Frame()

	if got := st.Buffer.String(); got != body {
		t.Fatalf("editor buffer changed the text: %q", got)
	}
	if st.Buffer.Language() != nil {
		t.Errorf("plain .txt text is highlighted as %q", st.Buffer.Language().Name)
	}
	info, ok := tt.AccessByRole(mgo.RoleTextField, "文本内容")
	if !ok || !info.ReadOnly || !info.Multiline || info.Value != body {
		t.Fatalf("plain text field = %+v ok=%v, want the whole body as read-only multiline text", info, ok)
	}
	wide, ok := tt.Find("文本内容")
	if !ok || wide.W <= 0 || wide.H <= 0 || wide.X < 0 || wide.X+wide.W > 821 || wide.Y < 0 || wide.Y+wide.H > 421 {
		t.Fatalf("wide editor %+v outside the 820 DIP pane", wide)
	}
	if got := st.MaxScrollX(); got != 0 {
		t.Fatalf("wide long line overflows horizontally: MaxScrollX=%v", got)
	}
	row, ok := st.Rect(0)
	if !ok || row.H <= 0 {
		t.Fatalf("row height not available: %+v ok=%v", row, ok)
	}
	wideTokenHeight := st.LineTop(1)
	if wideTokenHeight <= float64(row.H)*1.5 {
		t.Errorf("first line height %v is not more than one row %v: the long token did not wrap", wideTokenHeight, row.H)
	}
	wideHeight := st.LineTop(st.Buffer.LineCount())
	if wideHeight <= st.ViewportHeight() {
		t.Fatalf("wide fixture expected to overflow vertically: content=%v viewport=%v", wideHeight, st.ViewportHeight())
	}
	st.SetScrollY(math.MaxFloat64)
	tt.Frame()
	if st.ScrollX() != 0 {
		t.Errorf("scrolling moved horizontally: ScrollX=%v", st.ScrollX())
	}
	if st.ScrollY() <= 0 {
		t.Fatalf("scrolling did not move vertically: ScrollY=%v", st.ScrollY())
	}
	wideScroll := st.ScrollY()

	// The tail of the last wrapped line is drawn inside the pane's width.
	tailRect, shown := st.Rect(len(body) - len(tail))
	if !shown {
		t.Fatalf("tail is not shown after scrolling to the end (scroll=%v content=%v viewport=%v)", st.ScrollY(), wideHeight, st.ViewportHeight())
	}
	if tailRect.X < 0 || float64(tailRect.X+tailRect.W) > float64(wide.W)+1 || tailRect.Y < 0 || tailRect.Y+tailRect.H > wide.H+1 {
		t.Errorf("tail rect %+v falls outside editor %+v", tailRect, wide)
	}

	tt.Resize(280, 420)
	st.SetScrollY(0)
	tt.Frame()
	if got := st.MaxScrollX(); got != 0 {
		t.Errorf("narrow long line overflows horizontally: MaxScrollX=%v", got)
	}
	if narrowTokenHeight := st.LineTop(1); narrowTokenHeight <= wideTokenHeight {
		t.Errorf("narrow first line height %v not greater than wide height %v", narrowTokenHeight, wideTokenHeight)
	}
	if narrowHeight := st.LineTop(st.Buffer.LineCount()); narrowHeight <= wideHeight {
		t.Errorf("narrow wrapped height %v not greater than wide height %v", narrowHeight, wideHeight)
	}
	narrow, ok := tt.Find("文本内容")
	if !ok || narrow.W <= 0 || narrow.H <= 0 || narrow.X < 0 || narrow.X+narrow.W > 281 || narrow.Y+narrow.H > 421 {
		t.Fatalf("narrow editor %+v outside the 280 DIP pane", narrow)
	}
	if info, ok := tt.AccessByRole(mgo.RoleTextField, "文本内容"); !ok || info.Value != body || !info.ReadOnly || !info.Multiline {
		t.Errorf("text field after resize = %+v ok=%v, want the whole body read-only", info, ok)
	}
	st.SetScrollY(math.MaxFloat64)
	tt.Frame()
	if narrowScroll := st.ScrollY(); narrowScroll <= wideScroll {
		t.Errorf("narrow vertical range %v not greater than wide range %v", narrowScroll, wideScroll)
	}
	tailRect, shown = st.Rect(len(body) - len(tail))
	if !shown {
		t.Fatalf("tail is not shown after narrowing and scrolling to the end")
	}
	if tailRect.X < 0 || float64(tailRect.X+tailRect.W) > float64(narrow.W)+1 || tailRect.Y < 0 || tailRect.Y+tailRect.H > narrow.H+1 {
		t.Errorf("tail rect %+v falls outside narrow editor %+v: the unbroken text should wrap by character", tailRect, narrow)
	}
	if u := tt.Untracked(); len(u) > 0 {
		t.Errorf("untracked reads: %v", u)
	}
	if effects := tt.StaticEffects(); len(effects) > 0 {
		t.Errorf("static effects: %v", effects)
	}
}

// TestPreviewPlainTextAreaScrollsVerticallyOnly checks the source editor's
// scroll state directly: a no-space token wraps inside the width beside the
// gutter, and narrowing the area makes the wrapped document taller and its
// scroll range longer.
func TestPreviewPlainTextAreaScrollsVerticallyOnly(t *testing.T) {
	body := strings.Repeat("abcdefghij0123456789", 20) + "\n" +
		strings.Repeat("wrapped words stay readable ", 40) + "END-OF-TEXT"
	st := previewSourceState("long.txt", body, false)
	tt := mgo.NewTester(func() {
		mgo.Column().Style(s.Width(s.Fill), s.Height(s.Fill)).Children(func() {
			previewSourceEditor(st)
		})
	}, 760, 240)
	defer tt.Close()
	tt.Frame()
	if got := st.MaxScrollX(); got != 0 {
		t.Fatalf("wide long line overflows horizontally: MaxScrollX=%v", got)
	}
	wideHeight := st.LineTop(st.Buffer.LineCount())
	area, ok := tt.Find("文本内容")
	if !ok || area.W <= 0 || area.H <= 0 {
		t.Fatalf("editor not found; texts=%q", tt.Texts())
	}
	if wideHeight <= st.ViewportHeight() {
		t.Fatalf("wide fixture expected to overflow vertically: content=%v viewport=%v", wideHeight, st.ViewportHeight())
	}
	st.SetScrollY(math.MaxFloat64)
	tt.Frame()
	if st.ScrollY() <= 0 {
		t.Fatalf("scrolling did not move vertically: ScrollY=%v", st.ScrollY())
	}
	wideScroll := st.ScrollY()
	st.SetScrollY(0)
	tt.Frame()

	tt.Resize(240, 240)
	tt.Frame()
	if got := st.MaxScrollX(); got != 0 {
		t.Errorf("narrow long line overflows horizontally: MaxScrollX=%v", got)
	}
	if narrowHeight := st.LineTop(st.Buffer.LineCount()); narrowHeight <= wideHeight {
		t.Errorf("narrow wrapped height %v not greater than wide height %v", narrowHeight, wideHeight)
	}
	st.SetScrollY(math.MaxFloat64)
	tt.Frame()
	if narrowScroll := st.ScrollY(); narrowScroll <= wideScroll {
		t.Errorf("narrow scroll range %v not greater than wide range %v", narrowScroll, wideScroll)
	}
	narrowArea, ok := tt.Find("文本内容")
	if !ok || narrowArea.X < 0 || narrowArea.X+narrowArea.W > 241 {
		t.Errorf("narrow editor %+v outside pane width 240", narrowArea)
	}
	if info, ok := tt.AccessByRole(mgo.RoleTextField, "文本内容"); !ok || info.Value != body || !info.ReadOnly || !info.Multiline {
		t.Errorf("field after narrow resize = %+v ok=%v, want the whole body read-only", info, ok)
	}
	if u := tt.Untracked(); len(u) > 0 {
		t.Errorf("untracked reads: %v", u)
	}
	if effects := tt.StaticEffects(); len(effects) > 0 {
		t.Errorf("static effects: %v", effects)
	}
}

// TestPreviewPlainTextWrappedSelectableCopy verifies that a wrapped plain
// text preview in the real viewer stays selectable, copies exactly the file
// text (never the gutter numbers), and cannot be edited.
func TestPreviewPlainTextWrappedSelectableCopy(t *testing.T) {
	h := newPreviewHarness(t, 620, 380, nil)
	body := "wrapped paragraph " + strings.Repeat("0123456789 ", 12) +
		"tail-token-" + strings.Repeat("XYZ", 10)
	h.v.Preview.Set(previewTextModel("copy.txt", body))
	h.tt.Resize(280, 380)
	h.tt.Frame()
	if field := previewField(t, h.tt); field.Value != body || !field.ReadOnly || !field.Multiline {
		t.Fatalf("text field = %+v, want the whole wrapped body as read-only multiline text", field)
	}
	area, ok := h.tt.Find("文本内容")
	if !ok || area.W <= 0 || area.H <= 0 || area.X < 0 || area.X+area.W > 281 {
		t.Fatalf("narrow text area %+v outside pane; texts=%q", area, h.tt.Texts())
	}
	// Click the text right of the gutter to focus the editor, as a user does
	// before selecting with the keyboard.
	h.tt.ClickAt(mgo.Point{X: area.X + area.W - 24, Y: area.Y + 14})
	h.tt.Frame()
	h.tt.Key(mgo.Ctrl, mgo.KeyA)
	h.tt.Key(mgo.Ctrl, mgo.KeyC)
	if got := h.tt.Clipboard(); got != body {
		t.Errorf("clipboard after wrapped Ctrl+A/C = %q, want exactly the file text", got)
	}
	h.tt.Type("MUST-NOT-EDIT")
	h.tt.Frame()
	if after := previewField(t, h.tt); after.Value != body || !after.ReadOnly {
		t.Errorf("read-only wrapped text changed after typing: %+v", after)
	}
	if u := h.tt.Untracked(); len(u) > 0 {
		t.Errorf("untracked reads: %v", u)
	}
	if effects := h.tt.StaticEffects(); len(effects) > 0 {
		t.Errorf("static effects: %v", effects)
	}
	if w := h.tt.OwnedWrites(); len(w) > 0 {
		t.Errorf("owned writes: %v", w)
	}
}

// TestPreviewSourceLineNumbersPainted renders a six-line plain-text source
// view and inspects the gutter pixels: every line has ink in its row band
// with the line numbers' colour, the ink stops at the last line, and the
// code itself starts to the right of the gutter.
func TestPreviewSourceLineNumbersPainted(t *testing.T) {
	body := "alpha\nbeta\ngamma\ndelta\nepsilon\nzeta"
	st := previewSourceState("numbers.txt", body, false)
	if st.LineNumbers != editor.LineNumbersOn {
		t.Fatalf("LineNumbers = %v, want LineNumbersOn", st.LineNumbers)
	}
	tt := mgo.NewTester(func() {
		mgo.Column().Style(s.Width(s.Fill), s.Height(s.Fill)).Children(func() {
			previewSourceEditor(st)
		})
	}, 460, 320)
	defer tt.Close()
	tt.Frame()
	area, ok := tt.Find("文本内容")
	if !ok || area.W <= 0 || area.H <= 0 {
		t.Fatalf("source editor not found; texts=%q", tt.Texts())
	}
	img := tt.Image()
	gutter := int(math.Floor(float64(st.GutterWidth())))
	textX := float64(st.TextX())
	if gutter <= 4 || textX <= float64(gutter) || float32(gutter) > area.W {
		t.Fatalf("gutter not laid out: width=%d textX=%v area=%+v", gutter, textX, area)
	}

	x0, x1 := int(area.X)+1, int(area.X)+gutter-2
	y0, y1 := int(area.Y), int(area.Y+area.H)-2
	bg := img.RGBAAt(x0+1, y1-1)
	distance := func(c color.RGBA) int {
		d := func(a, b uint8) int {
			if a > b {
				return int(a - b)
			}
			return int(b - a)
		}
		return max(d(c.R, bg.R), d(c.G, bg.G), d(c.B, bg.B))
	}
	inkAt := func(y int) bool {
		for x := x0; x <= x1; x++ {
			if distance(img.RGBAAt(x, y)) > 60 {
				return true
			}
		}
		return false
	}

	lines := st.Buffer.LineCount()
	if lines != 6 {
		t.Fatalf("fixture has %d lines, want 6", lines)
	}
	bands, lastInk, lastBandBottom := 0, -1000, -1
	for y := y0; y < y1; y++ {
		if !inkAt(y) {
			continue
		}
		if y-lastInk > 2 {
			bands++
		}
		lastInk = y
		lastBandBottom = y
	}
	if bands != lines {
		t.Errorf("gutter shows %d line-number bands, want %d for %d lines", bands, lines, lines)
	}
	if contentBottom := y0 + int(math.Ceil(st.LineTop(lines))); lastBandBottom < 0 || lastBandBottom > contentBottom+1 {
		t.Errorf("gutter ink bottom %d is not just above the content bottom %d", lastBandBottom, contentBottom)
	}
	for i := 0; i < lines; i++ {
		top := y0 + int(math.Floor(st.LineTop(i)))
		bottom := y0 + int(math.Ceil(st.LineTop(i+1)))
		found := false
		for y := top; y < bottom && y < y1; y++ {
			if inkAt(y) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("line %d has no number in its gutter band [%d,%d)", i+1, top, bottom)
		}
	}
	// The text begins right of the gutter: its row band carries ink there.
	textInk := 0
	textEnd := min(int(area.X+area.W)-1, int(math.Ceil(float64(area.X)+textX))+10)
	for y := y0; y < y0+int(math.Ceil(st.LineTop(1))); y++ {
		for x := int(area.X) + gutter + 1; x <= textEnd; x++ {
			if distance(img.RGBAAt(x, y)) > 60 {
				textInk++
			}
		}
	}
	if textInk == 0 {
		t.Errorf("no text ink to the right of the gutter (gutter=%d textX=%v)", gutter, textX)
	}
	if u := tt.Untracked(); len(u) > 0 {
		t.Errorf("untracked reads: %v", u)
	}
	if effects := tt.StaticEffects(); len(effects) > 0 {
		t.Errorf("static effects: %v", effects)
	}
}

// TestPreviewSourceLanguageDetection checks which files get highlighted and
// as what: by extension or file name first, then by shebang for files without
// a known one, while plain text stays unhighlighted. Markdown's source side
// is always Markdown, including extensions ui/syntax does not map itself.
func TestPreviewSourceLanguageDetection(t *testing.T) {
	cases := []struct {
		name, text string
		want       string
	}{
		{"main.go", "package main\n", "Go"},
		{"app.ts", "const x: number = 1\n", "TypeScript"},
		{"index.jsx", "export default function App() { return null }\n", "JavaScript"},
		{"tool.py", "def run():\n    pass\n", "Python"},
		{"lib.rs", "fn main() {}\n", "Rust"},
		{"main.cpp", "int main() { return 0; }\n", "C++"},
		{"deploy.sh", "#!/bin/bash\necho hi\n", "Shell"},
		{"config.yaml", "name: value\n", "YAML"},
		{"Cargo.toml", "[package]\nname = \"demo\"\n", "TOML"},
		{"data.json", "{\"a\": 1}\n", "JSON"},
		{"page.html", "<h1>Hi</h1>\n", "HTML"},
		{"styles.css", "a { color: red; }\n", "CSS"},
		{"query.sql", "SELECT 1;\n", "SQL"},
		{"Makefile", "all:\n\techo hi\n", "Makefile"},
		{"Dockerfile", "FROM scratch\n", "Dockerfile"},
		{".bashrc", "alias ll='ls -l'\n", "Shell"},
		{"deploy", "#!/usr/bin/env bash\necho hi\n", "Shell"},
		{"run", "#!/usr/bin/python3\nprint(1)\n", "Python"},
		{"notes.txt", "just text\n", ""},
		{"data.unknownext", "just text\n", ""},
		{"plain", "just text\n", ""},
	}
	for _, tc := range cases {
		st := previewSourceState(tc.name, tc.text, false)
		got := ""
		if lang := st.Buffer.Language(); lang != nil {
			got = lang.Name
		}
		if got != tc.want {
			t.Errorf("previewSourceState(%q).Buffer.Language() = %q, want %q", tc.name, got, tc.want)
		}
		if st.Buffer.String() != tc.text {
			t.Errorf("previewSourceState(%q) changed the buffer text", tc.name)
		}
	}
	for _, name := range []string{"guide.md", "notes.markdown", "post.mdown", "chapter.mkdn"} {
		st := previewSourceState(name, "# Title\n\nbody\n", true)
		if st.Buffer.Language() == nil || st.Buffer.Language().Name != "Markdown" {
			t.Errorf("Markdown source for %q is not highlighted as Markdown: %v", name, st.Buffer.Language())
		}
	}
}

// TestPreviewSourceStateIsReadOnlyCodeView locks the read-only viewer's
// options: line numbers on, soft wrapping, no editing decorations, and no
// command that could change the buffer.
func TestPreviewSourceStateIsReadOnlyCodeView(t *testing.T) {
	st := previewSourceState("app.go", "package main\n\nfunc main() {}\n", false)
	if !st.ReadOnly {
		t.Error("source state is editable")
	}
	if !st.SoftWrap || st.WrapColumn != 0 {
		t.Errorf("SoftWrap=%v WrapColumn=%d, want wrapping at the editor width", st.SoftWrap, st.WrapColumn)
	}
	if st.LineNumbers != editor.LineNumbersOn {
		t.Errorf("LineNumbers=%v, want LineNumbersOn", st.LineNumbers)
	}
	if st.Label != "文本内容" {
		t.Errorf("Label=%q, want 文本内容", st.Label)
	}
	if !st.NoFolding || !st.NoAutoClose || !st.NoActiveLine || !st.NoStickyScroll || !st.NoScrollPastEnd {
		t.Errorf("editing decorations left on: folding=%v autoClose=%v activeLine=%v sticky=%v pastEnd=%v",
			!st.NoFolding, !st.NoAutoClose, !st.NoActiveLine, !st.NoStickyScroll, !st.NoScrollPastEnd)
	}
	if st.Whitespace != editor.WhitespaceNone || st.CursorShape != editor.CursorNone {
		t.Errorf("Whitespace=%v CursorShape=%v, want none", st.Whitespace, st.CursorShape)
	}
	if st.Theme == nil || st.Theme.Background != colCodeBg || st.Theme.GutterBorder != colDivider {
		t.Errorf("theme = %+v, want the code surface and a gutter divider", st.Theme)
	}
	if st.Buffer.Language() == nil || st.Buffer.Language().Name != "Go" {
		t.Errorf("Go source has no Go highlighter: %v", st.Buffer.Language())
	}
}

// countDifferentPixels counts the pixels of img in the given area whose RGBA
// differs from the saved frame in pix. Both frames have the same bounds.
func countDifferentPixels(pix []byte, img *image.RGBA, area mgo.Rect) int {
	b := img.Bounds()
	x0 := max(int(math.Round(float64(area.X))), b.Min.X)
	x1 := min(int(math.Round(float64(area.X+area.W))), b.Max.X)
	y0 := max(int(math.Round(float64(area.Y))), b.Min.Y)
	y1 := min(int(math.Round(float64(area.Y+area.H))), b.Max.Y)
	n := 0
	for y := y0; y < y1; y++ {
		for x := x0; x < x1; x++ {
			off := img.PixOffset(x, y)
			if !bytes.Equal(pix[off:off+4], img.Pix[off:off+4]) {
				n++
			}
		}
	}
	return n
}

// TestPreviewSourceHighlightTokens checks that the read-only source state of
// a recognized code file hands its lines to a tokenizer that tells keywords,
// strings and comments apart, while plain text has no tokenizer at all. The
// Markdown source side tokenizes Markdown even for .mkdn, which ui/syntax
// itself does not map: headings, emphasis, strong text, code, links and the
// embedded Go inside a fence all come out as their own kinds.
func TestPreviewSourceHighlightTokens(t *testing.T) {
	src := "package main\n\nimport \"fmt\"\n\n// greet says hello.\nfunc main() {\n\tname := \"world\"\n\tfmt.Printf(\"hello, %s\\n\", name)\n}\n"
	tokensOf := func(st *editor.State, text string) map[editor.TokenKind]bool {
		t.Helper()
		lang := st.Buffer.Language()
		if lang == nil || lang.Tokenizer == nil {
			t.Fatalf("no tokenizer for %v", st.Buffer.Language())
		}
		kinds := map[editor.TokenKind]bool{}
		var state uint64
		for _, line := range strings.Split(text, "\n") {
			var toks []editor.Token
			toks, state = lang.Tokenizer.Tokenize(line, state, toks[:0])
			for _, tok := range toks {
				kinds[tok.Kind] = true
			}
		}
		return kinds
	}
	goKinds := tokensOf(previewSourceState("main.go", src, false), src)
	for _, want := range []editor.TokenKind{editor.TokenKeyword, editor.TokenString, editor.TokenComment} {
		if !goKinds[want] {
			t.Errorf("Go tokenizer produced no %v token: %v", want, goKinds)
		}
	}
	if plain := previewSourceState("main.txt", src, false); plain.Buffer.Language() != nil {
		t.Errorf("plain text has a highlighter: %v", plain.Buffer.Language())
	}

	md := "# Heading\n\nSome **strong** and *emphasis* text with `code` and [link](https://example.com).\n\n> quote\n\n```go\nfunc main() {}\n```\n"
	mdKinds := tokensOf(previewSourceState("guide.mkdn", md, true), md)
	for _, want := range []editor.TokenKind{
		editor.TokenHeading, editor.TokenStrong, editor.TokenEmphasis, editor.TokenCode, editor.TokenLink, editor.TokenKeyword,
	} {
		if !mdKinds[want] {
			t.Errorf("Markdown tokenizer produced no %v token: %v", want, mdKinds)
		}
	}
}

// TestPreviewCodeHighlightingPaintsTokens verifies in rendered pixels that a
// Go preview in the real viewer draws its code differently from a .txt
// preview of the same text: the gutter and layout are identical, the editor
// area is not, because Go tokens take colours from the syntax theme. The
// same holds under the dark theme, which repaints the editor with the dark
// palette.
func TestPreviewCodeHighlightingPaintsTokens(t *testing.T) {
	src := "package main\n\nimport \"fmt\"\n\n// greet says hello.\nfunc main() {\n\tname := \"world\"\n\tfmt.Printf(\"hello, %s\\n\", name)\n}\n"
	h := newPreviewHarness(t, 760, 460, nil)
	render := func(name string) (*image.RGBA, mgo.Rect) {
		t.Helper()
		h.v.Preview.Set(previewTextModel(name, src))
		h.tt.Frame()
		field := previewField(t, h.tt)
		if field.Value != src || !field.ReadOnly || !field.Multiline {
			t.Fatalf("%s field = %+v, want the source as read-only multiline text", name, field)
		}
		area, ok := h.tt.Find("文本内容")
		if !ok || area.W <= 0 || area.H <= 0 {
			t.Fatalf("%s editor not found; texts=%q", name, h.tt.Texts())
		}
		frame := h.tt.Image()
		shot := image.NewRGBA(frame.Bounds())
		copy(shot.Pix, frame.Pix)
		return shot, area
	}

	goShot, goArea := render("main.go")
	plainShot, plainArea := render("main.txt")
	if goArea != plainArea {
		t.Fatalf("Go and .txt layouts differ: %+v vs %+v", goArea, plainArea)
	}
	if diff := countDifferentPixels(goShot.Pix, plainShot, goArea); diff == 0 {
		t.Errorf("Go preview renders pixel-identical to a plain .txt preview of the same text: no syntax highlighting was painted")
	}

	h.tt.SetDark(true)
	defer h.tt.SetDark(false)
	darkGoShot, darkGoArea := render("main.go")
	darkPlainShot, darkPlainArea := render("main.txt")
	if darkGoArea != darkPlainArea {
		t.Fatalf("dark Go and .txt layouts differ: %+v vs %+v", darkGoArea, darkPlainArea)
	}
	if diff := countDifferentPixels(darkGoShot.Pix, darkPlainShot, darkGoArea); diff == 0 {
		t.Errorf("dark Go preview renders pixel-identical to a plain .txt preview: no syntax highlighting was painted")
	}
	if bytes.Equal(goShot.Pix, darkGoShot.Pix) {
		t.Errorf("Go preview pixels did not change with the dark theme")
	}

	// A Markdown source state also paints highlighted tokens: mounted at the
	// same size, its picture differs from the same text as plain text.
	mountSource := func(st *editor.State) (*image.RGBA, mgo.Rect) {
		t.Helper()
		tt := mgo.NewTester(func() {
			mgo.Column().Style(s.Width(s.Fill), s.Height(s.Fill)).Children(func() {
				previewSourceEditor(st)
			})
		}, 640, 360)
		defer tt.Close()
		tt.Frame()
		area, ok := tt.Find("文本内容")
		if !ok || area.W <= 0 || area.H <= 0 {
			t.Fatalf("source editor not found; texts=%q", tt.Texts())
		}
		frame := tt.Image()
		shot := image.NewRGBA(frame.Bounds())
		copy(shot.Pix, frame.Pix)
		return shot, area
	}
	md := "# Heading\n\nSome **strong** text with `code` and [link](https://example.com).\n\n> quote\n"
	mdShot, mdArea := mountSource(previewSourceState("guide.md", md, true))
	txtShot, txtArea := mountSource(previewSourceState("guide.txt", md, false))
	if mdArea != txtArea {
		t.Fatalf("Markdown and plain layouts differ: %+v vs %+v", mdArea, txtArea)
	}
	if diff := countDifferentPixels(mdShot.Pix, txtShot, mdArea); diff == 0 {
		t.Errorf("Markdown source renders pixel-identical to the same text as plain text: no Markdown highlighting was painted")
	}
	if u := h.tt.Untracked(); len(u) > 0 {
		t.Errorf("untracked reads: %v", u)
	}
	if effects := h.tt.StaticEffects(); len(effects) > 0 {
		t.Errorf("static effects: %v", effects)
	}
}

// TestPreviewMarkdownRenderedReadOnly verifies that a ready Markdown model
// opens as a read-only rich text view with rendered content (no raw Markdown
// markers), remains selectable/copyable, keeps the header actions, and offers
// the view switch with 预览 checked by default.
func TestPreviewMarkdownRenderedReadOnly(t *testing.T) {
	raw := "# Release Notes\n\n" +
		"A **bold** and *italic* paragraph with `inline` code.\n\n" +
		"- first item\n- [x] done task\n\n" +
		"> quoted wisdom\n\n" +
		"```go\nfmt.Println(\"hello\")\n```\n\n" +
		"| Name | Value |\n| --- | --- |\n| alpha | beta |\n\n" +
		"Visit [Example](https://example.com/docs) or [Mail](mailto:hi@example.com).\n"
	h := newPreviewHarness(t, 560, 560, nil)
	h.v.Preview.Set(markdownPreviewModel("guide.md", raw))
	h.tt.Frame()

	if !markdownSegment(t, h.tt, "预览") || markdownSegment(t, h.tt, "源码") {
		t.Errorf("Markdown view switch does not start on 预览")
	}
	if _, ok := h.tt.AccessByRole(mgo.RoleRadioGroup, "Markdown 查看方式"); !ok {
		t.Errorf("Markdown view switch is not exposed as a named radio group; access=%+v", h.tt.AccessAll())
	}
	info, ok := h.tt.AccessByRole(mgo.RoleTextField, "文本内容")
	if !ok {
		t.Fatalf("Markdown editor not exposed as text field 文本内容; access=%+v", h.tt.AccessAll())
	}
	if !info.ReadOnly || !info.Multiline {
		t.Errorf("Markdown editor access = %+v, want read-only multiline", info)
	}
	wantPlain := richtext.ParseMarkdown(raw).String()
	if info.Value != wantPlain {
		t.Errorf("rendered Markdown value = %q, want %q", info.Value, wantPlain)
	}
	for _, want := range []string{
		"Release Notes", "bold", "italic", "inline code", "first item", "done task",
		"quoted wisdom", `fmt.Println("hello")`, "Name", "Value", "alpha", "beta",
		"Example", "Mail",
	} {
		if !strings.Contains(info.Value, want) {
			t.Errorf("rendered Markdown missing %q: %q", want, info.Value)
		}
	}
	for _, rawMark := range []string{
		"# Release Notes", "**bold**", "*italic*", "`inline`", "](", "- [x]", "> quoted", "| --- |",
	} {
		if strings.Contains(info.Value, rawMark) {
			t.Errorf("rendered Markdown contains raw syntax %q: %q", rawMark, info.Value)
		}
	}
	if !h.tt.HasExactText("guide.md") || !h.tt.HasExactText("只读") {
		t.Errorf("Markdown header name/read-only badge missing; texts=%q", h.tt.Texts())
	}
	if _, ok := h.tt.AccessByRole(mgo.RoleButton, "下载此文件"); !ok {
		t.Errorf("Markdown header download button missing")
	}
	editorRect, ok := h.tt.Find("文本内容")
	if !ok {
		t.Fatalf("Markdown editor bounds not found")
	}
	nameRect, _ := h.tt.Find("guide.md")
	if editorRect.W <= 0 || editorRect.H <= 0 || editorRect.Y < nameRect.Y+nameRect.H-1 ||
		editorRect.X < 0 || editorRect.X+editorRect.W > 561 || editorRect.Y+editorRect.H > 561 {
		t.Errorf("Markdown editor rect %+v overlaps header or exceeds pane; name=%+v", editorRect, nameRect)
	}
	switchRect, ok := h.tt.Find("源码")
	if !ok || switchRect.W <= 0 || switchRect.Y < nameRect.Y+nameRect.H-1 || switchRect.Y+switchRect.H > editorRect.Y+1 {
		t.Errorf("view switch rect %+v is not between the header and the document %+v", switchRect, editorRect)
	}

	if err := h.tt.Focus("文本内容"); err != nil {
		t.Fatalf("focus Markdown editor: %v", err)
	}
	h.tt.Key(mgo.Ctrl, mgo.KeyA)
	h.tt.Key(mgo.Ctrl, mgo.KeyC)
	copied := h.tt.Clipboard()
	for _, want := range []string{
		"Release Notes", "bold", "italic", "inline code", "first item", "done task",
		"quoted wisdom", "fmt.Println", "Name", "alpha", "beta", "Example", "Mail",
	} {
		if !strings.Contains(copied, want) {
			t.Errorf("Markdown clipboard missing %q: %q", want, copied)
		}
	}
	h.tt.Type("MUST-NOT-EDIT")
	after, ok := h.tt.AccessByRole(mgo.RoleTextField, "文本内容")
	if !ok || after.Value != wantPlain || !after.ReadOnly {
		t.Errorf("read-only Markdown editor changed after typing: %q", after.Value)
	}
	if u := h.tt.Untracked(); len(u) > 0 {
		t.Errorf("untracked reads: %v", u)
	}
	if effects := h.tt.StaticEffects(); len(effects) > 0 {
		t.Errorf("static effects: %v", effects)
	}
}

// TestPreviewMarkdownSourceToggle switches a Markdown preview between the
// rendered document and its source. In source mode the text field holds the
// file's exact raw Markdown, selectable and copyable but not editable; the
// switch reports the chosen view; the source repaints for the dark theme;
// switching back restores the rendered document, repeatedly.
func TestPreviewMarkdownSourceToggle(t *testing.T) {
	raw := "# Release Notes\n\nA **bold** and *italic* paragraph with `inline` code.\n\n" +
		"- first item\n- [x] done task\n\n```go\nfmt.Println(\"hello\")\n```\n\n> quoted wisdom\n"
	rendered := richtext.ParseMarkdown(raw).String()
	h := newPreviewHarness(t, 640, 560, nil)
	h.v.Preview.Set(markdownPreviewModel("guide.md", raw))
	h.tt.Frame()
	if got := previewField(t, h.tt); got.Value != rendered || !got.ReadOnly || !got.Multiline {
		t.Fatalf("rendered field = %+v, want the parsed document as read-only multiline text", got)
	}

	if err := h.tt.Click("源码"); err != nil {
		t.Fatalf("click 源码: %v", err)
	}
	h.tt.Frame()
	source := previewField(t, h.tt)
	if source.Value != raw {
		t.Fatalf("source view value = %q, want the exact raw Markdown %q", source.Value, raw)
	}
	if !source.ReadOnly || !source.Multiline {
		t.Errorf("source field = %+v, want read-only multiline", source)
	}
	if !markdownSegment(t, h.tt, "源码") || markdownSegment(t, h.tt, "预览") {
		t.Errorf("view switch did not move to 源码")
	}
	for _, want := range []string{"# Release Notes", "**bold**", "```go", "- [x] done task", "> quoted wisdom"} {
		if !strings.Contains(source.Value, want) {
			t.Errorf("source view lost raw Markdown %q: %q", want, source.Value)
		}
	}
	// The switch sits above the source, inside the pane.
	bar, okBar := h.tt.Find("源码")
	area, okArea := h.tt.Find("文本内容")
	if !okBar || !okArea || bar.Y+bar.H > area.Y+1 || area.X < 0 || area.X+area.W > 641 || area.Y+area.H > 561 {
		t.Errorf("switch %+v / source area %+v mislaid in the 640x560 pane", bar, area)
	}

	// Read-only source: it takes keyboard focus for selection and copy, but
	// typing cannot change it, and copied text carries no line numbers.
	if err := h.tt.Focus("文本内容"); err != nil {
		t.Fatalf("focus Markdown source: %v", err)
	}
	h.tt.Key(mgo.Ctrl, mgo.KeyA)
	h.tt.Key(mgo.Ctrl, mgo.KeyC)
	if got := h.tt.Clipboard(); got != raw {
		t.Errorf("source clipboard after Ctrl+A/C = %q, want exactly the raw Markdown", got)
	}
	h.tt.Type("MUST-NOT-EDIT")
	h.tt.Frame()
	if after := previewField(t, h.tt); after.Value != raw || !after.ReadOnly {
		t.Errorf("read-only Markdown source changed after typing: %+v", after)
	}

	// The source view follows the window's appearance and keeps its text.
	lightPixels := bytes.Clone(h.tt.Image().Pix)
	h.tt.SetDark(true)
	h.tt.Frame()
	darkPixels := h.tt.Image()
	if bytes.Equal(lightPixels, darkPixels.Pix) {
		t.Errorf("Markdown source view did not repaint when the theme became dark")
	}
	if after := previewField(t, h.tt); after.Value != raw || !after.ReadOnly {
		t.Errorf("Markdown source changed with the theme: %+v", after)
	}
	h.tt.SetDark(false)
	h.tt.Frame()

	if err := h.tt.Click("预览"); err != nil {
		t.Fatalf("click 预览: %v", err)
	}
	h.tt.Frame()
	back := previewField(t, h.tt)
	if back.Value != rendered || !back.ReadOnly || !back.Multiline {
		t.Fatalf("rendered view after switching back = %+v, want the parsed document", back)
	}
	if !markdownSegment(t, h.tt, "预览") || markdownSegment(t, h.tt, "源码") {
		t.Errorf("view switch did not move back to 预览")
	}
	for _, rawMark := range []string{"# Release Notes", "**bold**", "```go", "- [x] done task", "> quoted wisdom"} {
		if strings.Contains(back.Value, rawMark) {
			t.Errorf("rendered view after switching back contains raw syntax %q", rawMark)
		}
	}

	// Repeated switching rebuilds both sides cleanly: no stale document,
	// editor or switch, and the checked view always matches the text field.
	for i, step := range []string{"源码", "预览", "源码", "预览"} {
		if err := h.tt.Click(step); err != nil {
			t.Fatalf("step %d: click %s: %v", i, step, err)
		}
		h.tt.Frame()
		got := previewField(t, h.tt).Value
		if step == "源码" {
			if got != raw || !markdownSegment(t, h.tt, "源码") || markdownSegment(t, h.tt, "预览") {
				t.Fatalf("step %d: source view value %q or switch state wrong", i, got)
			}
			continue
		}
		if got != rendered || !markdownSegment(t, h.tt, "预览") || markdownSegment(t, h.tt, "源码") {
			t.Fatalf("step %d: rendered view value %q or switch state wrong", i, got)
		}
	}
	if u := h.tt.Untracked(); len(u) > 0 {
		t.Errorf("untracked reads: %v", u)
	}
	if effects := h.tt.StaticEffects(); len(effects) > 0 {
		t.Errorf("static effects: %v", effects)
	}
	if w := h.tt.OwnedWrites(); len(w) > 0 {
		t.Errorf("owned writes: %v", w)
	}
}

// TestPreviewMarkdownSwitchIsPerModel verifies that the rendered/source
// choice belongs to the preview model on screen: a new Markdown model starts
// rendered again, and plain text or empty Markdown show no switch at all.
func TestPreviewMarkdownSwitchIsPerModel(t *testing.T) {
	h := newPreviewHarness(t, 560, 460, nil)
	first := "# First\n\nfirst body\n"
	h.v.Preview.Set(markdownPreviewModel("first.md", first))
	h.tt.Frame()
	if err := h.tt.Click("源码"); err != nil {
		t.Fatalf("click 源码: %v", err)
	}
	h.tt.Frame()
	if got := previewField(t, h.tt); got.Value != first {
		t.Fatalf("first source value = %q, want %q", got.Value, first)
	}

	second := "## Second\n\nsecond **body**\n"
	h.v.Preview.Set(markdownPreviewModel("second.md", second))
	h.tt.Frame()
	if !markdownSegment(t, h.tt, "预览") || markdownSegment(t, h.tt, "源码") {
		t.Errorf("new Markdown model did not start on 预览")
	}
	if got := previewField(t, h.tt); got.Value != richtext.ParseMarkdown(second).String() {
		t.Errorf("new Markdown model value = %q, want its rendered document", got.Value)
	}
	// Switching the second model to source must show the second file only.
	if err := h.tt.Click("源码"); err != nil {
		t.Fatalf("click 源码 on second model: %v", err)
	}
	h.tt.Frame()
	if got := previewField(t, h.tt); got.Value != second {
		t.Errorf("second source value = %q, want %q without the first file's text", got.Value, second)
	}

	// Plain text (even a code file with highlighting) has no Markdown switch.
	h.v.Preview.Set(previewTextModel("main.go", "package main\n"))
	h.tt.Frame()
	for _, label := range []string{"预览", "源码"} {
		if _, ok := h.tt.AccessByRole(mgo.RoleRadio, label); ok {
			t.Errorf("plain text preview shows the Markdown segment %q", label)
		}
	}
	if got := previewField(t, h.tt); got.Value != "package main\n" || !got.ReadOnly {
		t.Errorf("plain model after Markdown = %+v, want its own read-only text", got)
	}

	// Empty Markdown is the empty state, with no view to switch.
	h.v.Preview.Set(&app.PreviewModel{
		Phase: app.PreviewReady, Kind: app.PreviewText, HasEntry: true,
		Name: "empty.md", TypeLabel: "MD", Markdown: true, Empty: true, Message: "空文件", CanDownload: true,
	})
	h.tt.Frame()
	if !h.tt.HasExactText("空文件") {
		t.Errorf("empty Markdown state missing; texts=%q", h.tt.Texts())
	}
	if _, ok := h.tt.AccessByRole(mgo.RoleRadio, "源码"); ok {
		t.Errorf("empty Markdown shows a source switch")
	}
	if u := h.tt.Untracked(); len(u) > 0 {
		t.Errorf("untracked reads: %v", u)
	}
	if effects := h.tt.StaticEffects(); len(effects) > 0 {
		t.Errorf("static effects: %v", effects)
	}
	if w := h.tt.OwnedWrites(); len(w) > 0 {
		t.Errorf("owned writes: %v", w)
	}
}

// TestPreviewMarkdownSourceKeepsTruncationNotice verifies that the 256 KiB
// truncation banner stays above both views of a truncated Markdown file, and
// the source side shows exactly the prefix that was kept.
func TestPreviewMarkdownSourceKeepsTruncationNotice(t *testing.T) {
	raw := "# Big\n\n" + strings.Repeat("paragraph with **bold** words and a [link](https://example.com).\n\n", 8)
	m := markdownPreviewModel("big.md", raw)
	m.Truncated = true
	h := newPreviewHarness(t, 560, 420, nil)
	h.v.Preview.Set(m)
	h.tt.Frame()
	const noticeText = "仅显示前 256 KiB，内容已截断"
	notice, okNotice := h.tt.Find(noticeText)
	area, okArea := h.tt.Find("文本内容")
	if !okNotice || !okArea {
		t.Fatalf("rendered truncated view missing notice=%v area=%v", okNotice, okArea)
	}
	if bar, ok := h.tt.Find("源码"); !ok || notice.Y+notice.H > bar.Y+1 || bar.Y+bar.H > area.Y+1 {
		t.Errorf("notice %+v, switch %+v and document %+v are not stacked in order", notice, bar, area)
	}
	if got := previewField(t, h.tt); got.Value != richtext.ParseMarkdown(raw).String() || !got.ReadOnly {
		t.Errorf("truncated rendered value = %q, want only the parsed prefix", got.Value)
	}

	if err := h.tt.Click("源码"); err != nil {
		t.Fatalf("click 源码: %v", err)
	}
	h.tt.Frame()
	notice, okNotice = h.tt.Find(noticeText)
	area, okArea = h.tt.Find("文本内容")
	if !okNotice || !okArea {
		t.Fatalf("truncated source view missing notice=%v area=%v", okNotice, okArea)
	}
	if notice.Y+notice.H > area.Y+1 {
		t.Errorf("notice bottom %v overlaps source area top %v", notice.Y+notice.H, area.Y)
	}
	if got := previewField(t, h.tt); got.Value != raw || !got.ReadOnly {
		t.Errorf("truncated source value = %q, want the kept prefix %q", got.Value, raw)
	}
}

// PreviewMarkdownLinksAreSafe clicks link runs in a Markdown preview and
// verifies only safe external schemes are opened through the window context.
func TestPreviewMarkdownLinksAreSafe(t *testing.T) {
	links := []struct {
		text, url string
		open      bool
	}{
		{"web", "https://example.com/path", true},
		{"secure", "http://example.org/a", true},
		{"mail", "mailto:dev@example.com", true},
		{"script", "javascript:alert(1)", false},
		{"data", "data:text/html,<b>hi</b>", false},
		{"vbs", "vbscript:msgbox(1)", false},
		{"file", "file:///etc/passwd", false},
		{"relative", "other.md", false},
	}
	paras := make([]richtext.Paragraph, 0, len(links))
	for _, l := range links {
		paras = append(paras, richtext.Paragraph{Runs: []richtext.Run{{
			Text:       l.text,
			Attributes: richtext.Attributes{Link: l.url},
		}}})
	}
	doc := richtext.NewDocument(richtext.TextOf(paras...))
	tt := mgo.NewTester(func() {
		previewMarkdownEditor(doc)
	}, 560, 440)
	defer tt.Close()
	tt.Frame()

	caretAt := func(i int) mgo.Rect {
		t.Helper()
		doc.SetSelection(i, i)
		tt.Frame()
		r, ok := doc.CaretRect()
		if !ok {
			t.Fatalf("caret at %d is not in view", i)
		}
		return r
	}

	offset := 0
	for _, l := range links {
		n := len([]rune(l.text))
		a := caretAt(offset)
		z := caretAt(offset + n)
		x := (a.X + z.X) / 2
		y := a.Y + a.H/2
		tt.Advance(time.Second)
		before := len(tt.OpenedURLs())
		tt.ClickAt(mgo.Point{X: x, Y: y})
		tt.Frame()
		opened := tt.OpenedURLs()
		if l.open {
			if len(opened) != before+1 || opened[before] != l.url {
				t.Errorf("clicking %q opened %v, want %q appended", l.url, opened[before:], l.url)
			}
		} else if len(opened) != before {
			t.Errorf("clicking unsafe link %q opened %v", l.url, opened[before:])
		}
		offset += n + 1
	}
	if u := tt.Untracked(); len(u) > 0 {
		t.Errorf("untracked reads: %v", u)
	}
	if effects := tt.StaticEffects(); len(effects) > 0 {
		t.Errorf("static effects: %v", effects)
	}
}

// PreviewMarkdownReflowsAndFollowsTheme verifies that the rich text view
// reflows when the window narrows and repaints when the theme changes.
func TestPreviewMarkdownReflowsAndFollowsTheme(t *testing.T) {
	raw := "# Theme Heading\n\n" +
		strings.Repeat("A long paragraph with **bold** words to wrap. ", 4) + "\n"
	doc := richtext.NewDocument(richtext.ParseMarkdown(raw))
	var ctx *mgo.Context
	tt := mgo.NewTester(func() {
		ctx = mgo.Current()
		previewMarkdownEditor(doc)
	}, 640, 380)
	defer tt.Close()
	tt.Frame()

	bodyHeight := func() float32 {
		t.Helper()
		for _, b := range doc.VisibleParagraphs() {
			if b.Index == 1 {
				return b.Height
			}
		}
		t.Fatalf("body paragraph not visible: %+v", doc.VisibleParagraphs())
		return 0
	}
	wideBody := bodyHeight()
	if wideBody <= 0 {
		t.Fatalf("wide body paragraph has no height")
	}
	tt.Resize(260, 380)
	tt.Frame()
	if narrowBody := bodyHeight(); narrowBody <= wideBody {
		t.Errorf("narrow Markdown paragraph height %v not greater than wide height %v", narrowBody, wideBody)
	}
	area, ok := tt.Find("文本内容")
	if !ok || area.W <= 0 || area.W > 261 || area.X < 0 || area.X+area.W > 261 {
		t.Errorf("narrow Markdown editor bounds %+v outside 260 pane", area)
	}

	light := bytes.Clone(tt.Image().Pix)
	ctx.SetTheme(mgo.DarkTheme())
	tt.Frame()
	dark := tt.Image().Pix
	if bytes.Equal(light, dark) {
		t.Errorf("Markdown preview pixels did not change when the theme became dark")
	}
	info, ok := tt.AccessByRole(mgo.RoleTextField, "文本内容")
	if !ok || !info.ReadOnly || info.Value != richtext.ParseMarkdown(raw).String() {
		t.Errorf("Markdown editor access changed after theme/resize: %+v ok=%v", info, ok)
	}
	if u := tt.Untracked(); len(u) > 0 {
		t.Errorf("untracked reads: %v", u)
	}
	if effects := tt.StaticEffects(); len(effects) > 0 {
		t.Errorf("static effects: %v", effects)
	}
}
