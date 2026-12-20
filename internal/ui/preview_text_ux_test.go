package ui

import (
	"bytes"
	"strings"
	"testing"
	"time"

	s "github.com/egoist/mygo/style"
	mgo "github.com/egoist/mygo/ui"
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

// PreviewPlainTextWrapsWithPaneWidth verifies that a long line and a long
// unbroken token wrap to the available width, reflow when the window narrows,
// and stay inside the text area without horizontal overflow.
func TestPreviewPlainTextWrapsWithPaneWidth(t *testing.T) {
	h := newPreviewHarness(t, 820, 420, nil)
	longToken := strings.Repeat("abcdefghij0123456789", 12)
	body := longToken + "\n" + strings.Repeat("wrapped words stay readable ", 18) + "END-OF-TEXT"
	h.v.Preview.Set(previewTextModel("long.txt", body))
	h.tt.Frame()
	if !h.tt.HasText("END-OF-TEXT") {
		t.Fatalf("wrapped text lost its tail; texts=%q", h.tt.Texts())
	}
	wideText, ok := h.tt.Find(body)
	if !ok {
		t.Fatalf("plain text node not found by content; texts=%q", h.tt.Texts())
	}
	wideArea, ok := h.tt.Find("文本内容")
	if !ok {
		t.Fatalf("text area not found")
	}
	if wideText.H <= 0 || wideText.W > wideArea.W+1 {
		t.Fatalf("wide text bounds %+v exceed text area %+v", wideText, wideArea)
	}

	h.tt.Resize(280, 420)
	h.tt.Frame()
	narrowText, ok := h.tt.Find(body)
	if !ok {
		t.Fatalf("plain text node disappeared after resize; texts=%q", h.tt.Texts())
	}
	narrowArea, ok := h.tt.Find("文本内容")
	if !ok {
		t.Fatalf("text area disappeared after resize")
	}
	if narrowText.H <= wideText.H {
		t.Errorf("narrow wrapped height %v not greater than wide height %v", narrowText.H, wideText.H)
	}
	if narrowText.W > narrowArea.W+1 {
		t.Errorf("narrow text width %v exceeds area width %v", narrowText.W, narrowArea.W)
	}
	if narrowArea.X < 0 || narrowArea.X+narrowArea.W > 281 {
		t.Errorf("narrow text area %+v outside pane width 280", narrowArea)
	}
	if !h.tt.HasText("END-OF-TEXT") {
		t.Errorf("text tail disappeared after reflow")
	}
	if !h.tt.HasExactText("long.txt") || !h.tt.HasExactText("只读") {
		t.Errorf("header name/read-only badge missing; texts=%q", h.tt.Texts())
	}
	if _, ok := h.tt.AccessByRole(mgo.RoleButton, "下载此文件"); !ok {
		t.Errorf("header download button missing for ready wrapped text")
	}
	if active, _ := h.tt.TextInputActive(); active {
		t.Errorf("wrapped text preview takes text input")
	}
	if u := h.tt.Untracked(); len(u) > 0 {
		t.Errorf("untracked reads: %v", u)
	}
	if effects := h.tt.StaticEffects(); len(effects) > 0 {
		t.Errorf("static effects: %v", effects)
	}
}

// PreviewPlainTextAreaScrollsVerticallyOnly checks the scroll state directly:
// even a no-space token produces no horizontal overflow at narrow widths, and
// narrowing the area increases the vertical scroll range.
func TestPreviewPlainTextAreaScrollsVerticallyOnly(t *testing.T) {
	st := mgo.NewScrollState()
	body := strings.Repeat("abcdefghij0123456789", 20) + "\n" +
		strings.Repeat("wrapped words stay readable ", 40) + "END-OF-TEXT"
	tt := mgo.NewTester(func() {
		mgo.Column().Style(s.Width(s.Fill), s.Height(s.Fill)).Children(func() {
			previewTextArea(body, st)
		})
	}, 760, 240)
	defer tt.Close()
	tt.Frame()
	if st.MaxX() != 0 {
		t.Fatalf("wide long line overflows horizontally: MaxX=%v", st.MaxX())
	}
	wideMaxY := st.MaxY()
	wideText, ok := tt.Find(body)
	if !ok {
		t.Fatalf("plain text node not found; texts=%q", tt.Texts())
	}
	if wideMaxY <= 0 {
		t.Fatalf("wide fixture expected to overflow vertically: MaxY=%v", wideMaxY)
	}

	tt.Resize(240, 240)
	tt.Frame()
	if st.MaxX() != 0 {
		t.Errorf("narrow long line overflows horizontally: MaxX=%v", st.MaxX())
	}
	if narrowMaxY := st.MaxY(); narrowMaxY <= wideMaxY {
		t.Errorf("narrow vertical range %v not greater than wide range %v", narrowMaxY, wideMaxY)
	}
	narrowText, ok := tt.Find(body)
	if !ok {
		t.Fatalf("plain text node not found after resize")
	}
	if narrowText.H <= wideText.H {
		t.Errorf("narrow wrapped height %v not greater than wide height %v", narrowText.H, wideText.H)
	}
	area, _ := tt.Find("文本内容")
	if narrowText.W > area.W+1 || area.W > 241 {
		t.Errorf("narrow text width %v / area %v exceeds pane width 240", narrowText.W, area.W)
	}
	if u := tt.Untracked(); len(u) > 0 {
		t.Errorf("untracked reads: %v", u)
	}
	if effects := tt.StaticEffects(); len(effects) > 0 {
		t.Errorf("static effects: %v", effects)
	}
}

// PreviewPlainTextWrappedSelectableCopy verifies the wrapped plain text stays
// selectable and copyable after narrowing, and cannot be edited.
func TestPreviewPlainTextWrappedSelectableCopy(t *testing.T) {
	h := newPreviewHarness(t, 620, 380, nil)
	body := "wrapped paragraph " + strings.Repeat("0123456789 ", 12) +
		"tail-token-" + strings.Repeat("XYZ", 10)
	h.v.Preview.Set(previewTextModel("copy.txt", body))
	h.tt.Resize(280, 380)
	h.tt.Frame()
	if err := h.tt.Click(body); err != nil {
		t.Fatalf("click wrapped text: %v", err)
	}
	if active, _ := h.tt.TextInputActive(); active {
		t.Fatalf("wrapped text turned into an editable input")
	}
	h.tt.Key(mgo.Ctrl, mgo.KeyA)
	h.tt.Key(mgo.Ctrl, mgo.KeyC)
	got := h.tt.Clipboard()
	if !strings.Contains(got, "wrapped paragraph") || !strings.Contains(got, "tail-token") {
		t.Errorf("clipboard after wrapped Ctrl+A/C = %q, want the wrapped text", got)
	}
	h.tt.Type("MUST-NOT-EDIT")
	if !h.tt.HasExactText(body) {
		t.Errorf("read-only wrapped text changed after typing; texts=%q", h.tt.Texts())
	}
	if u := h.tt.Untracked(); len(u) > 0 {
		t.Errorf("untracked reads: %v", u)
	}
	if effects := h.tt.StaticEffects(); len(effects) > 0 {
		t.Errorf("static effects: %v", effects)
	}
}

// PreviewMarkdownRenderedReadOnly verifies that a ready Markdown model is
// exposed as a read-only rich text view with rendered content (no raw
// Markdown markers), remains selectable/copyable, and keeps the header
// actions.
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
	if !ok || after.Value != wantPlain {
		t.Errorf("read-only Markdown editor changed after typing: %q", after.Value)
	}
	if u := h.tt.Untracked(); len(u) > 0 {
		t.Errorf("untracked reads: %v", u)
	}
	if effects := h.tt.StaticEffects(); len(effects) > 0 {
		t.Errorf("static effects: %v", effects)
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
