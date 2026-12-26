package app

import (
	"fmt"
	"math"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"linux-file-look/internal/remote"
)

func TestNormalizeRemotePath(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want string
	}{
		{"root", "/", "/"},
		{"duplicate and trailing slashes", "///var//log///", "/var/log"},
		{"surrounding whitespace", " \t /srv/app/ \r\n", "/srv/app"},
		{"cleans dot segments", "/srv/./app/../log", "/srv/log"},
		{"climbs but stays at root", "/../../..", "/"},
		{"multiple parent segments", "/a/b/../../c/", "/c"},
		{"dot only under root", "/.", "/"},
		{"unicode spaces allowed in names", "/数据/日志 2026/", "/数据/日志 2026"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := NormalizeRemotePath(tt.raw)
			if err != nil {
				t.Fatalf("NormalizeRemotePath(%q) error: %v", tt.raw, err)
			}
			if got != tt.want {
				t.Fatalf("NormalizeRemotePath(%q) = %q, want %q", tt.raw, got, tt.want)
			}
		})
	}

	bad := []string{"", "   \t\n", "var/log", ".", "./logs", "~", "~/logs", "C:/Users/me", `\\server\share`, "/srv/a\x00b", "/\x00"}
	for _, raw := range bad {
		t.Run("reject "+raw, func(t *testing.T) {
			got, err := NormalizeRemotePath(raw)
			if err == nil {
				t.Fatalf("NormalizeRemotePath(%q) = %q, want error", raw, got)
			}
			if got != "" {
				t.Fatalf("NormalizeRemotePath(%q) returned %q together with error", raw, got)
			}
		})
	}
}

func TestRemoteParent(t *testing.T) {
	tests := map[string]string{
		"":               "/",
		"/":              "/",
		"////":           "/",
		"/var":           "/",
		"/var/":          "/",
		"/var/log":       "/var",
		"/var/log/":      "/var",
		"/var/./log/..":  "/",
		"/home/u/a.txt":  "/home/u",
		"/a/b/c/d/e/f/g": "/a/b/c/d/e/f",
	}
	for in, want := range tests {
		if got := RemoteParent(in); got != want {
			t.Errorf("RemoteParent(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestResolveStartPath(t *testing.T) {
	tests := []struct {
		name  string
		home  string
		start string
		want  string
	}{
		{"empty uses home", "/home/alice", "", "/home/alice"},
		{"whitespace uses home", "/home/alice", "  \t ", "/home/alice"},
		{"absolute path is cleaned", "/home/alice", " /var//log/ ", "/var/log"},
		{"absolute parent stays absolute", "/home/alice", "/../../etc", "/etc"},
		{"relative path joins home", "/home/alice", "projects/app", "/home/alice/projects/app"},
		{"relative dot cleans", "/home/alice", "./logs/../logs", "/home/alice/logs"},
		{"tilde is not expanded", "/home/alice", "~", "/home/alice/~"},
		{"tilde slash is not expanded", "/home/alice", "~/logs", "/home/alice/~/logs"},
		{"root home with relative", "/", "opt/app", "/opt/app"},
		{"dirty home is cleaned", "/home//alice/./", "", "/home/alice"},
		{"empty home falls back to root", "", "", "/"},
		{"relative home falls back to root", "home/alice", "", "/"},
		{"dot home falls back to root", ".", "logs", "/logs"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := ResolveStartPath(tt.home, tt.start); got != tt.want {
				t.Fatalf("ResolveStartPath(%q, %q) = %q, want %q", tt.home, tt.start, got, tt.want)
			}
		})
	}
}

func TestBreadcrumbs(t *testing.T) {
	tests := []struct {
		in   string
		want []Breadcrumb
	}{
		{"/", []Breadcrumb{{Label: "/", Path: "/"}}},
		{"", []Breadcrumb{{Label: "/", Path: "/"}}},
		{"  //// ", []Breadcrumb{{Label: "/", Path: "/"}}},
		{"/var/log/", []Breadcrumb{{Label: "/", Path: "/"}, {Label: "var", Path: "/var"}, {Label: "log", Path: "/var/log"}}},
		{"/home//alice/../bob/docs", []Breadcrumb{{Label: "/", Path: "/"}, {Label: "home", Path: "/home"}, {Label: "bob", Path: "/home/bob"}, {Label: "docs", Path: "/home/bob/docs"}}},
		{"/home/中文 目录/", []Breadcrumb{{Label: "/", Path: "/"}, {Label: "home", Path: "/home"}, {Label: "中文 目录", Path: "/home/中文 目录"}}},
	}
	for _, tt := range tests {
		if got := Breadcrumbs(tt.in); !reflect.DeepEqual(got, tt.want) {
			t.Errorf("Breadcrumbs(%q) = %#v, want %#v", tt.in, got, tt.want)
		}
	}
}

func TestFormatSize(t *testing.T) {
	tests := []struct {
		size  int64
		isDir bool
		want  string
	}{
		{0, true, "—"},
		{42, true, "—"},
		{-1, false, "—"},
		{-1024, true, "—"},
		{0, false, "0 B"},
		{1, false, "1 B"},
		{1023, false, "1023 B"},
		{1024, false, "1.00 KB"},
		{1536, false, "1.50 KB"},
		{10 * 1024, false, "10.0 KB"},
		{100 * 1024, false, "100 KB"},
		{1024 * 1024, false, "1.00 MB"},
		{1024*1024 + 512*1024, false, "1.50 MB"},
		{10*1024*1024 + 512*1024, false, "10.5 MB"},
		{100 * 1024 * 1024, false, "100 MB"},
		{1024 * 1024 * 1024, false, "1.00 GB"},
		{3*1024*1024*1024 + 512*1024*1024, false, "3.50 GB"},
	}
	for _, tt := range tests {
		if got := FormatSize(tt.size, tt.isDir); got != tt.want {
			t.Errorf("FormatSize(%d, %v) = %q, want %q", tt.size, tt.isDir, got, tt.want)
		}
	}
}

func TestFormatModified(t *testing.T) {
	if got := FormatModified(time.Time{}); got != "—" {
		t.Fatalf("zero time = %q, want em dash", got)
	}
	local := time.Date(2026, 12, 20, 9, 7, 59, 987654321, time.Local)
	if got, want := FormatModified(local), "2026-12-20 09:07"; got != want {
		t.Fatalf("local time = %q, want %q", got, want)
	}
	fixed := time.Date(2026, 1, 2, 3, 4, 5, 0, time.FixedZone("fixed", 8*3600))
	want := fixed.Local().Format("2006-01-02 15:04")
	if got := FormatModified(fixed); got != want {
		t.Fatalf("fixed-zone time = %q, want local rendering %q", got, want)
	}
}

func TestEntryTypeLabel(t *testing.T) {
	tests := []struct {
		name string
		in   remote.Entry
		want string
	}{
		{"directory wins", remote.Entry{Name: "folder.txt", IsDir: true}, "文件夹"},
		{"directory even if flagged symlink", remote.Entry{Name: "link", IsDir: true, IsSymlink: true}, "文件夹"},
		{"symlink", remote.Entry{Name: "alias.txt", IsSymlink: true}, "符号链接"},
		{"plain file", remote.Entry{Name: "README"}, "文件"},
		{"no extension", remote.Entry{Name: "Makefile"}, "文件"},
		{"trailing dot", remote.Entry{Name: "file."}, "文件"},
		{"dotfile no extension", remote.Entry{Name: ".bashrc"}, "文件"},
		{"dotfile only dot", remote.Entry{Name: ".env"}, "文件"},
		{"dotfile with extension", remote.Entry{Name: ".cover.PNG"}, "PNG"},
		{"log extension", remote.Entry{Name: "app.log"}, "LOG"},
		{"uppercase extension", remote.Entry{Name: "NOTES.TXT"}, "TXT"},
		{"last extension wins", remote.Entry{Name: "archive.tar.gz"}, "GZ"},
		{"jpeg", remote.Entry{Name: "photo.jpeg"}, "JPEG"},
		{"directory-looking name on file", remote.Entry{Name: "docs.tar", IsDir: false}, "TAR"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := EntryTypeLabel(tt.in); got != tt.want {
				t.Fatalf("EntryTypeLabel(%+v) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestFilterHidden(t *testing.T) {
	input := []remote.Entry{
		{Path: "/.bashrc", Name: ".bashrc"},
		{Path: "/a.txt", Name: "a.txt"},
		{Path: "/.config", Name: ".config", IsDir: true},
		{Path: "/visible.DOT", Name: "visible.DOT"},
		{Path: "/.hidden.txt", Name: ".hidden.txt"},
	}
	before := append([]remote.Entry(nil), input...)

	visible := FilterHidden(input, false)
	if got, want := entryNames(visible), []string{"a.txt", "visible.DOT"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("FilterHidden(false) names = %v, want %v", got, want)
	}
	// Filtering allocated a new slice; changing it must not touch the input.
	visible[0].Name = "changed visible"
	if !reflect.DeepEqual(input, before) {
		t.Fatalf("FilterHidden(false) result aliases input when hidden entries are removed: %#v", input)
	}

	all := FilterHidden(input, true)
	if !reflect.DeepEqual(all, input) {
		t.Fatalf("FilterHidden(true) = %#v, want input contents", all)
	}
	if len(all) == 0 || &all[0] != &input[0] {
		t.Fatal("FilterHidden(true) copied a list it did not filter")
	}

	noHidden := []remote.Entry{{Path: "/a.txt", Name: "a.txt"}, {Path: "/b.txt", Name: "b.txt"}}
	if got := FilterHidden(noHidden, false); len(got) != len(noHidden) || &got[0] != &noHidden[0] {
		t.Fatal("FilterHidden(false) copied a list with no hidden entries")
	}
	if empty := FilterHidden(nil, false); len(empty) != 0 {
		t.Fatalf("FilterHidden(nil) len=%d, want 0", len(empty))
	}
	if empty := FilterHidden(nil, true); len(empty) != 0 {
		t.Fatalf("FilterHidden(nil, true) len=%d, want 0", len(empty))
	}
}

func entryNames(entries []remote.Entry) []string {
	out := make([]string, len(entries))
	for i, e := range entries {
		out[i] = e.Name
	}
	return out
}

func TestSortEntriesNameAndDirectoriesFirst(t *testing.T) {
	if got := DefaultSortOrder(); got != (ui.SortOrder{Column: "name"}) {
		t.Fatalf("DefaultSortOrder() = %+v", got)
	}
	dirs := []remote.Entry{
		{Path: "/d/beta", Name: "beta", IsDir: true},
		{Path: "/d/Alpha", Name: "Alpha", IsDir: true},
		{Path: "/d/alpha", Name: "alpha", IsDir: true},
	}
	files := []remote.Entry{
		{Path: "/f/b.txt", Name: "b.txt", Size: 2},
		{Path: "/f/A.txt", Name: "A.txt", Size: 3},
		{Path: "/f/a.txt", Name: "a.txt", Size: 4},
		{Path: "/f/B.txt", Name: "B.txt", Size: 5},
		{Path: "/f/aardvark", Name: "aardvark", Size: 6},
		{Path: "/f/Zeta", Name: "Zeta", Size: 7},
	}
	input := []remote.Entry{
		files[0], dirs[2], files[1], dirs[0], files[2], dirs[1], files[3], files[4], files[5],
	}
	before := append([]remote.Entry(nil), input...)

	wantAsc := []string{"Alpha", "alpha", "beta", "A.txt", "a.txt", "aardvark", "B.txt", "b.txt", "Zeta"}
	asc := SortEntries(input, ui.SortOrder{Column: "name"})
	if got := entryNames(asc); !reflect.DeepEqual(got, wantAsc) {
		t.Fatalf("name ascending = %v, want %v", got, wantAsc)
	}
	for i, e := range asc[:3] {
		if !e.IsDir {
			t.Fatalf("ascending result index %d (%q) is not a directory", i, e.Name)
		}
	}

	wantDesc := []string{"beta", "alpha", "Alpha", "Zeta", "b.txt", "B.txt", "aardvark", "a.txt", "A.txt"}
	desc := SortEntries(input, ui.SortOrder{Column: "name", Descending: true})
	if got := entryNames(desc); !reflect.DeepEqual(got, wantDesc) {
		t.Fatalf("name descending = %v, want %v", got, wantDesc)
	}
	for i, e := range desc[:3] {
		if !e.IsDir {
			t.Fatalf("descending result index %d (%q) is not a directory", i, e.Name)
		}
	}

	// Zero column is treated like the default name column.
	zeroOrder := SortEntries(input, ui.SortOrder{})
	if !reflect.DeepEqual(zeroOrder, asc) {
		t.Fatalf("zero SortOrder differs from default ascending name order")
	}
	unknown := SortEntries(input, ui.SortOrder{Column: "not-a-column", Descending: true})
	if !reflect.DeepEqual(unknown, desc) {
		t.Fatalf("unknown column does not fall back to name ordering")
	}

	// Original input and its backing array must not be modified.
	if !reflect.DeepEqual(input, before) {
		t.Fatalf("SortEntries modified its input: %#v", input)
	}
	if len(asc) > 0 {
		asc[0].Name = "changed output"
	}
	if !reflect.DeepEqual(input, before) {
		t.Fatalf("SortEntries result aliases input storage")
	}
	if again := SortEntries(input, ui.SortOrder{Column: "name"}); !reflect.DeepEqual(again, SortEntries(input, ui.SortOrder{Column: "name"})) {
		t.Fatalf("name sort is not deterministic")
	}
}

func TestSortEntriesModifiedAndTypeColumns(t *testing.T) {
	base := time.Date(2026, 3, 4, 5, 6, 7, 0, time.UTC)

	t.Run("modified", func(t *testing.T) {
		dZero := remote.Entry{Path: "/z-dir", Name: "z-dir", IsDir: true}
		dLate := remote.Entry{Path: "/a-dir", Name: "a-dir", IsDir: true, ModTime: base.Add(2 * time.Hour)}
		zero := remote.Entry{Path: "/z-zero.txt", Name: "z-zero.txt", ModTime: time.Time{}}
		oneB := remote.Entry{Path: "/b-one.txt", Name: "b-one.txt", ModTime: base}
		oneA := remote.Entry{Path: "/A-one.txt", Name: "A-one.txt", ModTime: base}
		two := remote.Entry{Path: "/m-two.txt", Name: "m-two.txt", ModTime: base.Add(time.Hour)}
		in := []remote.Entry{oneB, dLate, two, dZero, oneA, zero}

		asc := SortEntries(in, ui.SortOrder{Column: "modified"})
		wantAsc := []string{"z-dir", "a-dir", "z-zero.txt", "A-one.txt", "b-one.txt", "m-two.txt"}
		if got := entryNames(asc); !reflect.DeepEqual(got, wantAsc) {
			t.Fatalf("modified ascending = %v, want %v", got, wantAsc)
		}
		desc := SortEntries(in, ui.SortOrder{Column: "modified", Descending: true})
		wantDesc := []string{"a-dir", "z-dir", "m-two.txt", "b-one.txt", "A-one.txt", "z-zero.txt"}
		if got := entryNames(desc); !reflect.DeepEqual(got, wantDesc) {
			t.Fatalf("modified descending = %v, want %v", got, wantDesc)
		}
		for _, list := range [][]remote.Entry{asc, desc} {
			if !list[0].IsDir || !list[1].IsDir || list[2].IsDir {
				t.Fatalf("modified sort did not keep directories first: %v", entryNames(list))
			}
		}
	})

	t.Run("type", func(t *testing.T) {
		dA := remote.Entry{Name: "adir", IsDir: true}
		dZ := remote.Entry{Name: "zdir", IsDir: true}
		txt := remote.Entry{Name: "a.txt"}
		logB := remote.Entry{Name: "b.log"}
		png := remote.Entry{Name: "c.png"}
		logD := remote.Entry{Name: "d.log"}
		in := []remote.Entry{txt, dZ, logD, logB, png, dA}

		asc := SortEntries(in, ui.SortOrder{Column: "type"})
		wantAsc := []string{"adir", "zdir", "b.log", "d.log", "c.png", "a.txt"}
		if got := entryNames(asc); !reflect.DeepEqual(got, wantAsc) {
			t.Fatalf("type ascending = %v, want %v", got, wantAsc)
		}
		desc := SortEntries(in, ui.SortOrder{Column: "type", Descending: true})
		wantDesc := []string{"zdir", "adir", "a.txt", "c.png", "d.log", "b.log"}
		if got := entryNames(desc); !reflect.DeepEqual(got, wantDesc) {
			t.Fatalf("type descending = %v, want %v", got, wantDesc)
		}
	})

	t.Run("size", func(t *testing.T) {
		dSmall := remote.Entry{Name: "z-adir", IsDir: true, Size: 1}
		dBig := remote.Entry{Name: "a-zdir", IsDir: true, Size: 100}
		neg := remote.Entry{Name: "neg.dat", Size: -1}
		zero := remote.Entry{Name: "z-zero.dat", Size: 0}
		fiveB := remote.Entry{Name: "b-five.dat", Size: 5}
		fiveA := remote.Entry{Name: "A-five.dat", Size: 5}
		ten := remote.Entry{Name: "m-ten.dat", Size: 10}
		in := []remote.Entry{fiveB, dBig, ten, zero, dSmall, neg, fiveA}

		asc := SortEntries(in, ui.SortOrder{Column: "size"})
		wantAsc := []string{"z-adir", "a-zdir", "neg.dat", "z-zero.dat", "A-five.dat", "b-five.dat", "m-ten.dat"}
		if got := entryNames(asc); !reflect.DeepEqual(got, wantAsc) {
			t.Fatalf("size ascending = %v, want %v", got, wantAsc)
		}
		desc := SortEntries(in, ui.SortOrder{Column: "size", Descending: true})
		wantDesc := []string{"a-zdir", "z-adir", "m-ten.dat", "b-five.dat", "A-five.dat", "z-zero.dat", "neg.dat"}
		if got := entryNames(desc); !reflect.DeepEqual(got, wantDesc) {
			t.Fatalf("size descending = %v, want %v", got, wantDesc)
		}
	})
}

func TestSortEntriesStableForCompleteTies(t *testing.T) {
	now := time.Date(2026, 5, 6, 7, 8, 9, 0, time.UTC)
	in := []remote.Entry{
		{Path: "/first", Name: "same.txt", Size: 1, ModTime: now},
		{Path: "/second", Name: "same.txt", Size: 2, ModTime: now},
		{Path: "/third", Name: "same.txt", Size: 1, ModTime: now},
	}
	asc := SortEntries(in, ui.SortOrder{Column: "size"})
	if got, want := entryPaths(asc), []string{"/first", "/third", "/second"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("stable ascending ties = %v, want %v", got, want)
	}
	desc := SortEntries(in, ui.SortOrder{Column: "size", Descending: true})
	if got, want := entryPaths(desc), []string{"/second", "/first", "/third"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("stable descending ties = %v, want %v", got, want)
	}
	nameAsc := SortEntries(in, ui.SortOrder{Column: "name"})
	if got, want := entryPaths(nameAsc), []string{"/first", "/second", "/third"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("stable name ties = %v, want %v", got, want)
	}
	// Repeated sorting returns identical order and empty inputs stay empty.
	for i := 0; i < 3; i++ {
		if got := SortEntries(in, ui.SortOrder{Column: "size"}); !reflect.DeepEqual(got, asc) {
			t.Fatalf("iteration %d produced nondeterministic order", i)
		}
	}
	if got := SortEntries(nil, DefaultSortOrder()); len(got) != 0 {
		t.Fatalf("SortEntries(nil) returned %d entries", len(got))
	}
}

func entryPaths(entries []remote.Entry) []string {
	out := make([]string, len(entries))
	for i, e := range entries {
		out[i] = e.Path
	}
	return out
}

func TestCompareNamesFoldsOnlyASCII(t *testing.T) {
	if got := compareFoldedASCII("Az-09_Ä", "az-09_Ä"); got != 0 {
		t.Fatalf("compareFoldedASCII folded non-ASCII bytes: got %d, want 0", got)
	}
	// Non-ASCII case variants are compared by their original bytes, while the
	// ASCII letters in their names are still folded.
	a := remote.Entry{Path: "/a", Name: "ÄZ.txt"}
	b := remote.Entry{Path: "/b", Name: "äz.txt"}
	out := SortEntries([]remote.Entry{b, a}, ui.SortOrder{Column: "name"})
	if got, want := entryPaths(out), []string{"/a", "/b"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("non-ASCII tie-break order = %v, want %v (bytewise raw name)", got, want)
	}
}

func foldASCIIReference(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + ('a' - 'A')
		}
	}
	return string(b)
}

func compareNamesReference(a, b string) int {
	if c := strings.Compare(foldASCIIReference(a), foldASCIIReference(b)); c != 0 {
		return c
	}
	return strings.Compare(a, b)
}

func TestCompareNamesMatchesFoldReference(t *testing.T) {
	// Every possible byte pair as one-byte strings: only A-Z may fold, and
	// every other byte must keep its bytewise ordering.
	for x := 0; x < 256; x++ {
		a := string([]byte{byte(x)})
		for y := 0; y < 256; y++ {
			b := string([]byte{byte(y)})
			if got, want := compareNames(a, b), compareNamesReference(a, b); got != want {
				t.Fatalf("compareNames(%q, %q) = %d, want %d", a, b, got, want)
			}
		}
	}

	corpus := []string{
		"", "A", "a", "Z", "z", "@", "[", "`", "{", "AZ", "Az", "aZ", "az",
		"Alpha", "alpha", "aLPHA", "alpha-", "alpha_", "alpha.txt", "ALPHA.TXT",
		"Ä", "ä", "ÄZ", "äz", "Äz", "äZ", "ß", "ẞ", "İ", "ı", "éclair", "ÉCLAIR",
		"数据", "数据.TXT", "数据.txt", "\x00", "\x00a", "\x7f", "\x80", "\xff", "a\xff", "A\xff",
	}
	for _, a := range corpus {
		for _, b := range corpus {
			if got, want := compareNames(a, b), compareNamesReference(a, b); got != want {
				t.Fatalf("compareNames(%q, %q) = %d, want %d", a, b, got, want)
			}
		}
	}
}

var compareNamesSink int

func TestCompareNamesDoesNotAllocate(t *testing.T) {
	if allocs := testing.AllocsPerRun(1000, func() {
		compareNamesSink = compareNames("Alpha.TXT", "alpha.txt")
	}); allocs != 0 {
		t.Fatalf("compareNames allocated %.1f times per comparison, want 0", allocs)
	}
}

// sortEntriesReference is the straightforward implementation SortEntries
// replaced: labels and folded names are recomputed for every comparison.
func sortEntriesReference(entries []remote.Entry, order ui.SortOrder) []remote.Entry {
	out := make([]remote.Entry, len(entries))
	copy(out, entries)
	column := order.Column
	if column == "" {
		column = "name"
	}
	sort.SliceStable(out, func(i, j int) bool {
		a, b := out[i], out[j]
		if a.IsDir != b.IsDir {
			return a.IsDir
		}
		var c int
		switch column {
		case "modified":
			c = a.ModTime.Compare(b.ModTime)
			if c == 0 {
				c = compareNamesReference(a.Name, b.Name)
			}
		case "type":
			c = compareNamesReference(EntryTypeLabel(a), EntryTypeLabel(b))
			if c == 0 {
				c = compareNamesReference(a.Name, b.Name)
			}
		case "size":
			if a.Size < b.Size {
				c = -1
			} else if a.Size > b.Size {
				c = 1
			} else {
				c = compareNamesReference(a.Name, b.Name)
			}
		default:
			c = compareNamesReference(a.Name, b.Name)
		}
		if c == 0 {
			return false
		}
		if order.Descending {
			c = -c
		}
		return c < 0
	})
	return out
}

func TestSortEntriesMatchesReferenceAcrossColumns(t *testing.T) {
	names := []string{
		"Alpha", "alpha", "aLPHA", "Beta", "beta", "ÄZ.txt", "äz.txt", "Zeta", "zeta",
		"éclair", "ÉCLAIR", "a", "A", "a-", "a_", "a.txt", "A.TXT", "a.Txt",
		"file.tar.gz", "file.tar.GZ", "README", "readme", ".env", "数据.txt", "数据.TXT",
		"case.ä", "case.Ä", "Case.ä", "x", "X", "x\x00", "x\x00a", "same", "same", "same",
	}
	base := time.Date(2026, 4, 5, 6, 7, 8, 0, time.UTC)
	input := make([]remote.Entry, 0, len(names)*2)
	for pass := 0; pass < 2; pass++ {
		for i, name := range names {
			entry := remote.Entry{
				Path:      fmt.Sprintf("/dir/%d-%d", pass, i),
				Name:      name,
				IsDir:     (i+pass)%5 == 0,
				IsSymlink: (i+pass)%7 == 0,
				Size:      int64((i*7+pass*3)%6 - 1),
				Mode:      0o644,
				Type:      "file",
			}
			switch (i + pass) % 4 {
			case 0:
				entry.ModTime = base
			case 1:
				entry.ModTime = base.Add(time.Hour)
			case 2:
				entry.ModTime = base.Add(-time.Hour)
			}
			input = append(input, entry)
		}
	}
	before := append([]remote.Entry(nil), input...)
	columns := []string{"", "name", "modified", "type", "size", "unknown"}
	for _, column := range columns {
		for _, descending := range []bool{false, true} {
			order := ui.SortOrder{Column: column, Descending: descending}
			got := SortEntries(input, order)
			want := sortEntriesReference(input, order)
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("SortEntries(column=%q, desc=%v) differs from reference:\n got %v\nwant %v",
					column, descending, entryPaths(got), entryPaths(want))
			}
			if !reflect.DeepEqual(input, before) {
				t.Fatalf("SortEntries(column=%q, desc=%v) modified its input", column, descending)
			}
		}
	}
}

func TestPureHelpersRejectOrPreserveOddInputs(t *testing.T) {
	// Breadcrumbs always starts at root even for a path without a leading /.
	got := Breadcrumbs("home/alice")
	want := []Breadcrumb{{Label: "/", Path: "/"}, {Label: "home", Path: "/home"}, {Label: "alice", Path: "/home/alice"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Breadcrumbs without leading slash = %#v, want %#v", got, want)
	}
}

func TestResolveAddressPath(t *testing.T) {
	cases := []struct {
		home, raw, want string
		wantErr         bool
	}{
		{"/home/alice", "~", "/home/alice", false},
		{"/home/alice", "~/logs/app", "/home/alice/logs/app", false},
		{"/home/alice", "~/", "/home/alice", false},
		{"", "~/etc", "/etc", false},
		{"/home/alice", "/var/log/", "/var/log", false},
		{"/home/alice", "relative/path", "", true},
		{"/home/alice", ".", "", true},
	}
	for _, tc := range cases {
		got, err := ResolveAddressPath(tc.home, tc.raw)
		if (err != nil) != tc.wantErr {
			t.Errorf("ResolveAddressPath(%q, %q) err=%v wantErr=%v", tc.home, tc.raw, err, tc.wantErr)
			continue
		}
		if got != tc.want {
			t.Errorf("ResolveAddressPath(%q, %q) = %q, want %q", tc.home, tc.raw, got, tc.want)
		}
	}
}

func TestFilterEntriesAndFormatPermissions(t *testing.T) {
	entries := []remote.Entry{
		{Name: ".env", Path: "/.env", Mode: 0o600},
		{Name: "App.Log", Path: "/App.Log", Mode: 0o644},
		{Name: "docs", Path: "/docs", IsDir: true, Mode: 0o755},
	}
	got := FilterEntries(entries, false, "log")
	if len(got) != 1 || got[0].Name != "App.Log" {
		t.Fatalf("FilterEntries(false, log) = %+v", got)
	}
	got = FilterEntries(entries, true, "env")
	if len(got) != 1 || got[0].Name != ".env" {
		t.Fatalf("FilterEntries(true, env) = %+v", got)
	}
	if p := FormatPermissions(0o755); p != "rwxr-xr-x" {
		t.Fatalf("FormatPermissions(0755) = %q", p)
	}
	if p := FormatPermissions(0o644); p != "rw-r--r--" {
		t.Fatalf("FormatPermissions(0644) = %q", p)
	}
	if p := FormatPermissions(0); p != "—" {
		t.Fatalf("FormatPermissions(0) = %q", p)
	}
}

func TestFormatSpeedAndETA(t *testing.T) {
	for _, bps := range []float64{0, -1, 0.5, math.NaN(), math.Inf(1), math.Inf(-1), 0x1p63} {
		if got := FormatSpeed(bps); got != "" {
			t.Fatalf("FormatSpeed(%v) = %q, want empty", bps, got)
		}
	}
	if got := FormatSpeed(2 << 20); got != "2.00 MB/s" {
		t.Fatalf("FormatSpeed(2MiB) = %q, want 2.00 MB/s", got)
	}
	for _, tc := range []struct {
		rem int64
		bps float64
	}{
		{0, 1024},
		{-5, 1024},
		{1024, 0},
		{1024, -10},
		{1024, math.NaN()},
		{1024, math.Inf(1)},
		{1024, math.Inf(-1)},
		{1 << 40, 1}, // overflows 100h cap
		{100 * 3600, 1},
	} {
		if got := FormatETA(tc.rem, tc.bps); got != "" {
			t.Fatalf("FormatETA(%d, %v) = %q, want empty", tc.rem, tc.bps, got)
		}
	}
	if got := FormatETA(10<<20, 2<<20); got != "约 5s" {
		t.Fatalf("FormatETA(10MiB, 2MiB/s) = %q, want 约 5s", got)
	}
	if got := FormatETA(125<<20, 1<<20); got != "约 2m 5s" {
		t.Fatalf("FormatETA(125MiB, 1MiB/s) = %q, want 约 2m 5s", got)
	}
}

func sortedKeys(keys []string) []string {
	out := make([]string, len(keys))
	copy(out, keys)
	sort.Strings(out)
	return out
}

func TestFormatModifiedMatchesTimeFormat(t *testing.T) {
	if got := FormatModified(time.Time{}); got != "—" {
		t.Fatalf("FormatModified(zero) = %q, want —", got)
	}
	samples := []time.Time{
		time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC),
		time.Date(2026, 12, 31, 23, 59, 59, 0, time.UTC),
		time.Date(1999, 7, 10, 0, 0, 0, 0, time.Local),
		time.Date(500, 3, 9, 8, 7, 0, 0, time.UTC),
		time.Date(10000, 1, 1, 12, 30, 0, 0, time.UTC),
	}
	for _, ts := range samples {
		want := ts.Local().Format("2006-01-02 15:04")
		if got := FormatModified(ts); got != want {
			t.Fatalf("FormatModified(%v) = %q, want %q", ts, got, want)
		}
	}
}

func TestEntryTypeLabelMatchesToUpper(t *testing.T) {
	names := []string{
		"a.txt", "a.TXT", "a.log", "a.md", "a.json", "a.yaml", "a.yml", "a.toml",
		"a.go", "a.py", "a.rs", "a.png", "a.jpg", "a.jpeg", "a.mp4", "a.tar.gz",
		"a.service", "a.customext", "a.éxt", "a.verylongextensionname12345",
	}
	for _, name := range names {
		e := remote.Entry{Name: name}
		ext := entryTypeExt(name)
		want := strings.ToUpper(ext)
		if got := EntryTypeLabel(e); got != want {
			t.Fatalf("EntryTypeLabel(%q) = %q, want %q", name, got, want)
		}
	}
}
