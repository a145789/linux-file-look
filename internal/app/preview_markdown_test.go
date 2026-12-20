package app

import (
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui/richtext"

	"linux-file-look/internal/preview"
)

func TestViewerMarkdownPreviews(t *testing.T) {
	home := "/home/alice"
	mod := time.Date(2026, 10, 3, 8, 0, 0, 0, time.UTC)
	mdPath := home + "/guide.md"
	markdownPath := home + "/notes.markdown"
	upperPath := home + "/README.MD"
	plainPath := home + "/plain.txt"
	bigPath := home + "/big.md"
	emptyPath := home + "/empty.md"
	binaryPath := home + "/broken.markdown"

	mdData := []byte("# Release Notes\n\nA **bold** and *italic* line with `inline` and [docs](https://example.com/docs).\n\n" +
		"- first item\n- [x] done task\n\n> quoted wisdom\n\n" +
		"```go\nfmt.Println(\"hello\")\n```\n\n" +
		"| Name | Value |\n| --- | --- |\n| alpha | beta |\n\n" +
		"Unsafe [script](javascript:alert(1)) stays text.\n")
	markdownData := []byte("## Guide\n\nMarkdown extension body.\n")
	upperData := []byte("# Upper\n\nUppercase extension.\n")
	plainData := []byte("# Not Markdown\n\nPlain text stays literal.\n")
	var big strings.Builder
	big.WriteString("# Big\n\n")
	for big.Len() <= preview.TextLimit {
		big.WriteString("A **bold** paragraph with [link](https://example.com) and `code`.\n\n")
	}
	big.WriteString("TAIL-MARKER")
	bigData := []byte(big.String())
	emptyData := []byte{}
	binaryData := []byte("# Looks like Markdown\x00but has a NUL byte")

	fsys := newFakeFS(home)
	for _, f := range []struct {
		path string
		data []byte
	}{
		{mdPath, mdData},
		{markdownPath, markdownData},
		{upperPath, upperData},
		{plainPath, plainData},
		{bigPath, bigData},
		{emptyPath, emptyData},
		{binaryPath, binaryData},
	} {
		fsys.setFile(f.path, f.data)
	}
	fsys.setDir(home,
		fileEntry(mdPath, mdData, mod),
		fileEntry(markdownPath, markdownData, mod),
		fileEntry(upperPath, upperData, mod),
		fileEntry(plainPath, plainData, mod),
		fileEntry(bigPath, bigData, mod),
		fileEntry(emptyPath, emptyData, mod),
		fileEntry(binaryPath, binaryData, mod),
	)
	env := newTestEnv(t, fsys)
	env.connectOK()

	t.Run("md is parsed in the background result", func(t *testing.T) {
		v := env.activateViewer(mdPath)
		m := env.waitViewer("markdown viewer", v, PreviewReady)
		if m.Kind != PreviewText || !m.Markdown || m.MarkdownText == nil {
			t.Fatalf("markdown viewer = %+v, want ready Markdown with parsed text", m)
		}
		if m.Text != string(mdData) || m.Name != "guide.md" || m.TypeLabel != "MD" ||
			m.Size != int64(len(mdData)) || m.Truncated || m.Empty || !m.CanDownload || m.CanRetry {
			t.Fatalf("markdown viewer metadata/flags = %+v", m)
		}
		plain := m.MarkdownText.String()
		if !strings.Contains(plain, "Release Notes") || !strings.Contains(plain, "bold") ||
			!strings.Contains(plain, "italic") || !strings.Contains(plain, "inline") ||
			!strings.Contains(plain, "first item") || !strings.Contains(plain, "done task") ||
			!strings.Contains(plain, "quoted wisdom") || !strings.Contains(plain, `fmt.Println("hello")`) ||
			!strings.Contains(plain, "Name\tValue") || !strings.Contains(plain, "alpha\tbeta") {
			t.Fatalf("parsed Markdown text is missing content: %q", plain)
		}
		for _, raw := range []string{"# Release Notes", "**bold**", "*italic*", "`inline`", "](", "- [x]", "> quoted", "| Name |"} {
			if strings.Contains(plain, raw) {
				t.Errorf("parsed Markdown still contains raw syntax %q: %q", raw, plain)
			}
		}
		// The parser rejects javascript: links; unsafe link text remains.
		if !strings.Contains(plain, "Unsafe script stays text.") {
			t.Errorf("unsafe link text was lost or rendered as a link: %q", plain)
		}
		var heading, bold, italic, inline, bullet, task, checked, quote, codeBlock, table, link, unsafeLink bool
		for _, p := range m.MarkdownText.Paragraphs() {
			if p.Style.Heading == 1 {
				heading = true
			}
			if p.Style.List == richtext.Bullets {
				bullet = true
			}
			if p.Style.List == richtext.Tasks {
				task = true
				if p.Style.Checked {
					checked = true
				}
			}
			if p.Style.Quote {
				quote = true
			}
			if p.Style.CodeBlock {
				codeBlock = true
			}
			if p.Style.Row != richtext.NoRow {
				table = true
			}
			for _, r := range p.Runs {
				if r.Attributes.Bold() {
					bold = true
				}
				if r.Attributes.Italic {
					italic = true
				}
				if r.Attributes.Code {
					inline = true
				}
				if r.Attributes.Link == "https://example.com/docs" {
					link = true
				}
				if strings.Contains(strings.ToLower(r.Attributes.Link), "javascript:") {
					unsafeLink = true
				}
			}
		}
		if !heading || !bold || !italic || !inline || !bullet || !task || !checked ||
			!quote || !codeBlock || !table || !link {
			t.Errorf("parsed Markdown missing styles: heading=%v bold=%v italic=%v inline=%v bullet=%v task=%v checked=%v quote=%v codeBlock=%v table=%v link=%v",
				heading, bold, italic, inline, bullet, task, checked, quote, codeBlock, table, link)
		}
		if unsafeLink {
			t.Error("parsed Markdown kept a javascript: link")
		}
	})

	t.Run("markdown extensions and uppercase", func(t *testing.T) {
		for _, tc := range []struct {
			path string
			name string
			raw  []byte
		}{
			{markdownPath, "notes.markdown", markdownData},
			{upperPath, "README.MD", upperData},
		} {
			v := env.activateViewer(tc.path)
			m := env.waitViewer("markdown extension viewer", v, PreviewReady)
			if m.Kind != PreviewText || !m.Markdown || m.MarkdownText == nil || m.Text != string(tc.raw) || m.Name != tc.name || m.Empty || m.Truncated {
				t.Errorf("viewer for %q = %+v, want parsed Markdown", tc.name, m)
			}
		}
	})

	t.Run("plain text is not marked or parsed as Markdown", func(t *testing.T) {
		v := env.activateViewer(plainPath)
		m := env.waitViewer("plain text viewer", v, PreviewReady)
		if m.Kind != PreviewText || m.Markdown || m.MarkdownText != nil || m.Text != string(plainData) || m.Truncated || m.Empty {
			t.Fatalf("plain text viewer = %+v, want literal text without Markdown", m)
		}
	})

	t.Run("truncated Markdown keeps 256 KiB cap and parsed prefix", func(t *testing.T) {
		v := env.activateViewer(bigPath)
		m := env.waitViewer("big markdown viewer", v, PreviewReady)
		if m.Kind != PreviewText || !m.Markdown || m.MarkdownText == nil || !m.Truncated || m.Empty || m.Size != int64(len(bigData)) {
			t.Fatalf("truncated markdown viewer flags = %+v", m)
		}
		if len(m.Text) != preview.TextLimit || strings.Contains(m.Text, "TAIL-MARKER") {
			t.Fatalf("truncated Markdown text len=%d tailPresent=%v, want capped at %d without tail",
				len(m.Text), strings.Contains(m.Text, "TAIL-MARKER"), preview.TextLimit)
		}
		if parsed := m.MarkdownText.String(); !strings.Contains(parsed, "Big") || !strings.Contains(parsed, "paragraph with link") {
			t.Errorf("truncated Markdown parsed text lost content: %q", parsed[:min(len(parsed), 200)])
		}
	})

	t.Run("empty Markdown keeps empty state", func(t *testing.T) {
		v := env.activateViewer(emptyPath)
		m := env.waitViewer("empty markdown viewer", v, PreviewReady)
		if m.Kind != PreviewText || !m.Empty || m.Message != "空文件" || m.Text != "" || m.MarkdownText != nil || m.Truncated {
			t.Fatalf("empty markdown viewer = %+v", m)
		}
		if !m.Markdown {
			t.Errorf("empty .md file should still be marked as Markdown")
		}
	})

	t.Run("binary content with Markdown extension is sniffed as unsupported", func(t *testing.T) {
		viewersBefore := len(env.app.Viewers())
		env.app.ActivateEntry(env.entryAt(binaryPath))
		env.pumpUntil("binary markdown notice", func() bool {
			n := env.app.Notice.Peek()
			return n != nil && n.Kind == NoticeInfo && n.Title == "不支持预览此类型"
		})
		n := env.app.Notice.Peek()
		if n.Description != "“broken.markdown”无法在应用内预览。" {
			t.Fatalf("binary markdown notice = %#v", n)
		}
		if env.app.ViewerForPath(binaryPath) != nil || len(env.app.Viewers()) != viewersBefore {
			t.Fatalf("binary markdown created a viewer: %v", env.app.Viewers())
		}
		if got := fsys.openCount(binaryPath); got != 1 {
			t.Fatalf("binary markdown Open count=%d, want one preflight read", got)
		}
		if env.app.Banner.Peek() != nil {
			t.Fatalf("binary markdown raised a top banner: %#v", env.app.Banner.Peek())
		}
	})
}
