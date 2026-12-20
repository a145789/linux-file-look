package preview

import "testing"

func TestIsMarkdown(t *testing.T) {
	for _, name := range []string{
		"README.md", "notes.MD", "guide.markdown", "GUIDE.MarkDown",
		"post.mdown", "post.MKD", "chapter.mkdn", "dir/readme.md",
		`dir\readme.md`, ".hidden.md", `.dir\.README.MD`,
	} {
		if !IsMarkdown(name) {
			t.Errorf("IsMarkdown(%q) = false, want true", name)
		}
		// Markdown files remain text candidates: they are still read through
		// the bounded UTF-8/binary sniffing path.
		if got := Classify(name); got != KindText {
			t.Errorf("Classify(%q) = %v, want KindText", name, got)
		}
	}
	for _, name := range []string{
		"", "README", "README.txt", ".md", ".markdown", "md",
		"file.md.txt", "archive.md.gz", "dir.md/README", "readme.markdownx",
		"notes.mdx", "file.",
	} {
		if IsMarkdown(name) {
			t.Errorf("IsMarkdown(%q) = true, want false", name)
		}
	}
	if got := Classify("archive.md.gz"); got != KindOther {
		t.Errorf("Classify(%q) = %v, want KindOther", "archive.md.gz", got)
	}
}
