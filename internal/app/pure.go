package app

import (
	"errors"
	"fmt"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/egoist/mygo/ui"

	"linux-file-look/internal/remote"
)

// Remote paths are POSIX paths. None of these helpers use filepath.

// NormalizeRemotePath validates an absolute remote path typed by the user,
// trims surrounding whitespace, and collapses duplicate slashes.
func NormalizeRemotePath(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", errors.New("路径不能为空")
	}
	if !strings.HasPrefix(trimmed, "/") {
		return "", errors.New("只支持以 / 开头的绝对路径")
	}
	cleaned := path.Clean(trimmed)
	if cleaned == "." || cleaned == "" {
		return "/", nil
	}
	if !strings.HasPrefix(cleaned, "/") {
		cleaned = "/" + cleaned
	}
	return cleaned, nil
}

// RemoteParent returns the parent of an absolute POSIX path. The root is its
// own parent.
func RemoteParent(p string) string {
	if p == "" {
		return "/"
	}
	cleaned := path.Clean(p)
	if cleaned == "/" || cleaned == "." {
		return "/"
	}
	parent := path.Dir(cleaned)
	if parent == "." {
		return "/"
	}
	return parent
}

// ResolveStartPath joins a configured start path with the resolved remote home
// directory. Absolute start paths are cleaned; relative ones are joined to
// home. Tilde expansion is deliberately not performed.
func ResolveStartPath(home, start string) string {
	home = path.Clean(home)
	if home == "." || home == "" || !strings.HasPrefix(home, "/") {
		home = "/"
	}
	start = strings.TrimSpace(start)
	if start == "" {
		return home
	}
	if strings.HasPrefix(start, "/") {
		return path.Clean(start)
	}
	return path.Join(home, start)
}

// Breadcrumb is one clickable segment of the address bar.
type Breadcrumb struct {
	Label string
	Path  string
}

// Breadcrumbs splits an absolute remote path into the root and each segment.
func Breadcrumbs(p string) []Breadcrumb {
	cleaned := path.Clean("/" + strings.TrimSpace(p))
	out := []Breadcrumb{{Label: "/", Path: "/"}}
	if cleaned == "/" {
		return out
	}
	current := ""
	for _, part := range strings.Split(strings.TrimPrefix(cleaned, "/"), "/") {
		if part == "" {
			continue
		}
		current += "/" + part
		out = append(out, Breadcrumb{Label: part, Path: current})
	}
	return out
}

// FormatSize renders a base-1024 size. Directories and unknown sizes use a
// dash and are never computed recursively.
func FormatSize(size int64, isDir bool) string {
	if isDir || size < 0 {
		return "—"
	}
	const unit = 1024
	if size < unit {
		return fmt.Sprintf("%d B", size)
	}
	value := float64(size) / unit
	units := []string{"KB", "MB", "GB"}
	idx := 0
	for value >= unit && idx < len(units)-1 {
		value /= unit
		idx++
	}
	switch {
	case value >= 100:
		return fmt.Sprintf("%.0f %s", value, units[idx])
	case value >= 10:
		return fmt.Sprintf("%.1f %s", value, units[idx])
	default:
		return fmt.Sprintf("%.2f %s", value, units[idx])
	}
}

// FormatModified renders a modification time in local time.
func FormatModified(t time.Time) string {
	if t.IsZero() {
		return "—"
	}
	return t.Local().Format("2006-01-02 15:04")
}

// EntryTypeLabel is the display label for the type column.
func EntryTypeLabel(entry remote.Entry) string {
	if entry.IsDir {
		return "文件夹"
	}
	if entry.IsSymlink {
		return "符号链接"
	}
	name := entry.Name
	if strings.HasPrefix(name, ".") {
		name = strings.TrimPrefix(name, ".")
		if !strings.Contains(name, ".") {
			return "文件"
		}
	}
	ext := path.Ext(name)
	if ext == "" || ext == "." {
		return "文件"
	}
	return strings.ToUpper(strings.TrimPrefix(ext, "."))
}

// FilterHidden removes dotfiles unless showHidden is true. The input slice is
// never modified.
func FilterHidden(entries []remote.Entry, showHidden bool) []remote.Entry {
	out := make([]remote.Entry, 0, len(entries))
	for _, entry := range entries {
		if !showHidden && strings.HasPrefix(entry.Name, ".") {
			continue
		}
		out = append(out, entry)
	}
	return out
}

// DefaultSortOrder is the initial table ordering.
func DefaultSortOrder() ui.SortOrder {
	return ui.SortOrder{Column: "name"}
}

// foldASCII lowercases only ASCII A-Z, as the sorting contract requires.
func foldASCII(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c >= 'A' && c <= 'Z' {
			b[i] = c + ('a' - 'A')
		}
	}
	return string(b)
}

func compareNames(a, b string) int {
	if c := strings.Compare(foldASCII(a), foldASCII(b)); c != 0 {
		return c
	}
	return strings.Compare(a, b)
}

func compareEntries(a, b remote.Entry, column string) int {
	switch column {
	case "modified":
		if c := a.ModTime.Compare(b.ModTime); c != 0 {
			return c
		}
		return compareNames(a.Name, b.Name)
	case "type":
		if c := compareNames(EntryTypeLabel(a), EntryTypeLabel(b)); c != 0 {
			return c
		}
		return compareNames(a.Name, b.Name)
	case "size":
		if a.Size < b.Size {
			return -1
		}
		if a.Size > b.Size {
			return 1
		}
		return compareNames(a.Name, b.Name)
	default: // "name" and any unknown column ID
		return compareNames(a.Name, b.Name)
	}
}

// SortEntries returns a sorted copy. Directories always precede non-directories
// regardless of the requested direction.
func SortEntries(entries []remote.Entry, order ui.SortOrder) []remote.Entry {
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
		c := compareEntries(a, b, column)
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

func sortedKeys(keys []string) []string {
	out := make([]string, len(keys))
	copy(out, keys)
	sort.Strings(out)
	return out
}

func findEntry(entries []remote.Entry, p string) (remote.Entry, bool) {
	for _, entry := range entries {
		if entry.Path == p {
			return entry, true
		}
	}
	return remote.Entry{}, false
}
