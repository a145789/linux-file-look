package app

import (
	"fmt"
	"testing"
	"time"

	"github.com/egoist/mygo/ui"

	"linux-file-look/internal/remote"
)

var benchmarkEntriesSink []remote.Entry

func benchmarkDirectoryEntries(n int, hidden bool) []remote.Entry {
	base := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	entries := make([]remote.Entry, n)
	for i := range entries {
		dir := i%9 == 0
		name := fmt.Sprintf("File_%06d.txt", i)
		if dir {
			name = fmt.Sprintf("Dir_%06d", i)
		}
		switch i % 11 {
		case 0:
			name = "UPPER_" + name
		case 1:
			name = "lower_" + name
		case 2:
			name = "Ä_" + name
		}
		if hidden && i%100 == 0 {
			name = "." + name
		}
		entries[i] = remote.Entry{
			Path:    "/very/long/but/realistic/remote/directory/path/" + name,
			Name:    name,
			IsDir:   dir,
			Size:    int64((i * 7919) % 100000),
			ModTime: base.Add(time.Duration((i*37)%10000) * time.Second),
			Mode:    0o644,
		}
	}
	return entries
}

func BenchmarkFilterHidden100k(b *testing.B) {
	entries := benchmarkDirectoryEntries(100_000, true)
	for _, tc := range []struct {
		name string
		show bool
	}{
		{"showHidden", true},
		{"hideSome", false},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				benchmarkEntriesSink = FilterHidden(entries, tc.show)
			}
		})
	}
	plain := benchmarkDirectoryEntries(100_000, false)
	b.Run("hideNone", func(b *testing.B) {
		b.ReportAllocs()
		for i := 0; i < b.N; i++ {
			benchmarkEntriesSink = FilterHidden(plain, false)
		}
	})
}

func BenchmarkSortEntries100k(b *testing.B) {
	entries := benchmarkDirectoryEntries(100_000, false)
	for _, tc := range []struct {
		name  string
		order ui.SortOrder
	}{
		{"name", ui.SortOrder{Column: "name"}},
		{"type", ui.SortOrder{Column: "type"}},
		{"modified", ui.SortOrder{Column: "modified"}},
		{"size", ui.SortOrder{Column: "size", Descending: true}},
	} {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				benchmarkEntriesSink = SortEntries(entries, tc.order)
			}
		})
	}
}

func BenchmarkSelectionSnapshot100k(b *testing.B) {
	const n = 100_000
	keys := make([]string, n)
	for i := range keys {
		keys[i] = fmt.Sprintf("/home/alice/projects/%06d/file.txt", (i*7919)%1_000_003)
	}
	tab := newBrowserTab(&App{})
	tab.Selected.Replace(keys...)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		tab.SyncSelection(tab.Selected.Keys())
	}
}
