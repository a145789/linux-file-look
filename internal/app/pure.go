package app

import (
	"errors"
	"io/fs"
	"math"
	"path"
	"slices"
	"strconv"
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
	if strings.IndexByte(trimmed, 0) >= 0 {
		return "", errors.New("路径不能包含 NUL 字符")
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

// ResolveAddressPath resolves user-entered address-bar text against the
// current remote home directory. "~" and "~/..." expand to home (falling back
// to "/"); all other relative paths are rejected by NormalizeRemotePath.
func ResolveAddressPath(home, raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "~" || strings.HasPrefix(trimmed, "~/") {
		base := path.Clean(strings.TrimSpace(home))
		if base == "" || base == "." || !strings.HasPrefix(base, "/") {
			base = "/"
		}
		if trimmed == "~" {
			return base, nil
		}
		rest := strings.TrimPrefix(trimmed, "~/")
		return NormalizeRemotePath(path.Join(base, rest))
	}
	return NormalizeRemotePath(raw)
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
	if cleaned == "/" {
		return []Breadcrumb{{Label: "/", Path: "/"}}
	}
	out := make([]Breadcrumb, 1, 1+strings.Count(cleaned, "/"))
	out[0] = Breadcrumb{Label: "/", Path: "/"}
	start := 1
	for i := 1; i <= len(cleaned); i++ {
		if i == len(cleaned) || cleaned[i] == '/' {
			if i > start {
				out = append(out, Breadcrumb{Label: cleaned[start:i], Path: cleaned[:i]})
			}
			start = i + 1
		}
	}
	return out
}

var sizeUnits = [3]string{"KB", "MB", "GB"}

// FormatSize renders a base-1024 size. Directories and unknown sizes use a
// dash and are never computed recursively.
func FormatSize(size int64, isDir bool) string {
	if isDir || size < 0 {
		return "—"
	}
	const unit = 1024
	var buf [32]byte
	if size < unit {
		b := strconv.AppendInt(buf[:0], size, 10)
		b = append(b, ' ', 'B')
		return string(b)
	}
	value := float64(size) / unit
	idx := 0
	for value >= unit && idx < len(sizeUnits)-1 {
		value /= unit
		idx++
	}
	prec := 2
	switch {
	case value >= 100:
		prec = 0
	case value >= 10:
		prec = 1
	}
	b := strconv.AppendFloat(buf[:0], value, 'f', prec, 64)
	b = append(b, ' ')
	b = append(b, sizeUnits[idx]...)
	return string(b)
}

// FormatSpeed renders a transfer rate such as "8.4 MB/s". Returns "" for
// non-positive, invalid, or sub-1 B/s values.
func FormatSpeed(bytesPerSec float64) string {
	if math.IsNaN(bytesPerSec) || math.IsInf(bytesPerSec, 0) || bytesPerSec < 1 || bytesPerSec >= 0x1p63 {
		return ""
	}
	return FormatSize(int64(bytesPerSec), false) + "/s"
}

// FormatETA renders an estimated remaining time such as "约 12s" or "约 2m 15s".
// Returns "" when remaining bytes or speed are unknown/non-positive/invalid or
// when the estimate would reach 100 hours or more.
func FormatETA(remaining int64, bytesPerSec float64) string {
	if remaining <= 0 || math.IsNaN(bytesPerSec) || math.IsInf(bytesPerSec, 0) || bytesPerSec <= 0 {
		return ""
	}
	secFloat := float64(remaining)/bytesPerSec + 0.5
	if math.IsNaN(secFloat) || math.IsInf(secFloat, 0) || secFloat >= 100*3600 {
		return ""
	}
	secs := int64(secFloat)
	if secs < 1 {
		secs = 1
	}
	if secs < 60 {
		return "约 " + strconv.FormatInt(secs, 10) + "s"
	}
	mins := secs / 60
	remSec := secs % 60
	if mins < 60 {
		if remSec == 0 {
			return "约 " + strconv.FormatInt(mins, 10) + "m"
		}
		return "约 " + strconv.FormatInt(mins, 10) + "m " + strconv.FormatInt(remSec, 10) + "s"
	}
	hours := mins / 60
	remMin := mins % 60
	return "约 " + strconv.FormatInt(hours, 10) + "h " + strconv.FormatInt(remMin, 10) + "m"
}

// FormatModified renders a modification time in local time as YYYY-MM-DD HH:MM.
func FormatModified(t time.Time) string {
	if t.IsZero() {
		return "—"
	}
	lt := t.Local()
	y, mo, d := lt.Date()
	if y < 0 || y > 9999 {
		return lt.Format("2006-01-02 15:04")
	}
	h, mi, _ := lt.Clock()
	var buf [16]byte
	buf[0] = byte('0' + y/1000)
	buf[1] = byte('0' + (y/100)%10)
	buf[2] = byte('0' + (y/10)%10)
	buf[3] = byte('0' + y%10)
	buf[4] = '-'
	buf[5] = byte('0' + int(mo)/10)
	buf[6] = byte('0' + int(mo)%10)
	buf[7] = '-'
	buf[8] = byte('0' + d/10)
	buf[9] = byte('0' + d%10)
	buf[10] = ' '
	buf[11] = byte('0' + h/10)
	buf[12] = byte('0' + h%10)
	buf[13] = ':'
	buf[14] = byte('0' + mi/10)
	buf[15] = byte('0' + mi%10)
	return string(buf[:])
}

// EntryTypeLabel is the display label for the type column.
func EntryTypeLabel(entry remote.Entry) string {
	if entry.IsDir {
		return "文件夹"
	}
	if entry.IsSymlink {
		return "符号链接"
	}
	ext := entryTypeExt(entry.Name)
	if ext == "" {
		return "文件"
	}
	if label, ok := commonTypeLabel(ext); ok {
		return label
	}
	return strings.ToUpper(ext)
}

func commonTypeLabel(ext string) (string, bool) {
	if len(ext) == 0 || len(ext) > 16 {
		return "", false
	}
	var buf [16]byte
	for i := 0; i < len(ext); i++ {
		c := ext[i]
		if c >= 0x80 {
			return "", false
		}
		if c >= 'a' && c <= 'z' {
			c -= 'a' - 'A'
		}
		buf[i] = c
	}
	switch string(buf[:len(ext)]) {
	case "TXT":
		return "TXT", true
	case "LOG":
		return "LOG", true
	case "MD":
		return "MD", true
	case "JSON":
		return "JSON", true
	case "YAML":
		return "YAML", true
	case "YML":
		return "YML", true
	case "TOML":
		return "TOML", true
	case "INI":
		return "INI", true
	case "CONF":
		return "CONF", true
	case "CFG":
		return "CFG", true
	case "XML":
		return "XML", true
	case "CSV":
		return "CSV", true
	case "HTML":
		return "HTML", true
	case "CSS":
		return "CSS", true
	case "JS":
		return "JS", true
	case "TS":
		return "TS", true
	case "GO":
		return "GO", true
	case "PY":
		return "PY", true
	case "RS":
		return "RS", true
	case "SH":
		return "SH", true
	case "C":
		return "C", true
	case "H":
		return "H", true
	case "CPP":
		return "CPP", true
	case "JAVA":
		return "JAVA", true
	case "PNG":
		return "PNG", true
	case "JPG":
		return "JPG", true
	case "JPEG":
		return "JPEG", true
	case "GIF":
		return "GIF", true
	case "WEBP":
		return "WEBP", true
	case "BMP":
		return "BMP", true
	case "SVG":
		return "SVG", true
	case "MP4":
		return "MP4", true
	case "MKV":
		return "MKV", true
	case "WEBM":
		return "WEBM", true
	case "MOV":
		return "MOV", true
	case "AVI":
		return "AVI", true
	case "MP3":
		return "MP3", true
	case "WAV":
		return "WAV", true
	case "FLAC":
		return "FLAC", true
	case "PDF":
		return "PDF", true
	case "ZIP":
		return "ZIP", true
	case "TAR":
		return "TAR", true
	case "GZ":
		return "GZ", true
	case "BZ2":
		return "BZ2", true
	case "XZ":
		return "XZ", true
	case "7Z":
		return "7Z", true
	case "SO":
		return "SO", true
	case "BIN":
		return "BIN", true
	case "EXE":
		return "EXE", true
	case "DLL":
		return "DLL", true
	case "DEB":
		return "DEB", true
	case "RPM":
		return "RPM", true
	case "SQL":
		return "SQL", true
	case "DB":
		return "DB", true
	case "OUT":
		return "OUT", true
	case "ERR":
		return "ERR", true
	case "LOCK":
		return "LOCK", true
	case "BAK":
		return "BAK", true
	case "TMP":
		return "TMP", true
	case "PID":
		return "PID", true
	case "SERVICE":
		return "SERVICE", true
	}
	return "", false
}

// entryTypeExt returns the extension (without the dot) that names a regular
// entry's type, or "" when the type is the generic "文件". The result is a
// substring of name and does not allocate.
func entryTypeExt(name string) string {
	if strings.HasPrefix(name, ".") {
		name = name[1:]
		if !strings.Contains(name, ".") {
			return ""
		}
	}
	ext := path.Ext(name)
	if len(ext) <= 1 {
		return ""
	}
	return ext[1:]
}

// typeLabelCache memoizes EntryTypeLabel per raw extension for one sort, so
// a large directory upper-cases each distinct extension once instead of once
// per entry.
type typeLabelCache map[string]string

func (c typeLabelCache) label(entry remote.Entry) string {
	if entry.IsDir || entry.IsSymlink {
		return EntryTypeLabel(entry)
	}
	ext := entryTypeExt(entry.Name)
	if ext == "" {
		return "文件"
	}
	if l, ok := c[ext]; ok {
		return l
	}
	l := strings.ToUpper(ext)
	c[ext] = l
	return l
}

// FilterHidden removes dotfiles unless showHidden is true. It never modifies
// entries. When nothing is filtered out it returns entries itself, so callers
// must treat both slices as read-only.
func FilterHidden(entries []remote.Entry, showHidden bool) []remote.Entry {
	if showHidden {
		return entries
	}
	firstHidden := -1
	for i := range entries {
		if strings.HasPrefix(entries[i].Name, ".") {
			firstHidden = i
			break
		}
	}
	if firstHidden < 0 {
		return entries
	}
	out := make([]remote.Entry, 0, len(entries)-1)
	out = append(out, entries[:firstHidden]...)
	for _, entry := range entries[firstHidden+1:] {
		if !strings.HasPrefix(entry.Name, ".") {
			out = append(out, entry)
		}
	}
	return out
}

// FilterEntries applies dotfile filtering and optional case-insensitive
// substring matching on entry names. When query is blank it delegates directly
// to FilterHidden so no extra allocation happens.
func FilterEntries(entries []remote.Entry, showHidden bool, query string) []remote.Entry {
	base := FilterHidden(entries, showHidden)
	q := strings.ToLower(strings.TrimSpace(query))
	if q == "" || len(base) == 0 {
		return base
	}
	out := make([]remote.Entry, 0, len(base))
	for i := range base {
		if strings.Contains(strings.ToLower(base[i].Name), q) {
			out = append(out, base[i])
		}
	}
	return out
}

// FormatPermissions renders the 9 POSIX permission bits (e.g. "rwxr-xr-x").
// When mode is zero/unknown it returns "—".
func FormatPermissions(mode fs.FileMode) string {
	perm := mode.Perm()
	if mode == 0 {
		return "—"
	}
	var buf [9]byte
	for i := 0; i < 9; i++ {
		if perm&(1<<uint(8-i)) != 0 {
			switch i % 3 {
			case 0:
				buf[i] = 'r'
			case 1:
				buf[i] = 'w'
			default:
				buf[i] = 'x'
			}
		} else {
			buf[i] = '-'
		}
	}
	return string(buf[:])
}

// DefaultSortOrder is the initial table ordering.
func DefaultSortOrder() ui.SortOrder {
	return ui.SortOrder{Column: "name"}
}

func compareNames(a, b string) int {
	if c := compareFoldedASCII(a, b); c != 0 {
		return c
	}
	return strings.Compare(a, b)
}

// compareFoldedASCII compares bytewise after folding only ASCII A-Z, as the
// sorting contract requires, without allocating folded copies.
func compareFoldedASCII(a, b string) int {
	n := min(len(a), len(b))
	for i := 0; i < n; i++ {
		ca, cb := a[i], b[i]
		if ca >= 'A' && ca <= 'Z' {
			ca += 'a' - 'A'
		}
		if cb >= 'A' && cb <= 'Z' {
			cb += 'a' - 'A'
		}
		if ca < cb {
			return -1
		}
		if ca > cb {
			return 1
		}
	}
	switch {
	case len(a) < len(b):
		return -1
	case len(a) > len(b):
		return 1
	default:
		return 0
	}
}

// SortEntries returns a sorted copy. Directories always precede non-directories
// regardless of the requested direction.
//
// It stably partitions directories and files into a compact index permutation
// and gathers the result once, so comparisons read entries in place without
// checking IsDir or column strings repeatedly, and sorting moves 4-byte indices
// instead of whole entries.
func SortEntries(entries []remote.Entry, order ui.SortOrder) []remote.Entry {
	n := len(entries)
	if n == 0 {
		return []remote.Entry{}
	}
	if n == 1 {
		return []remote.Entry{entries[0]}
	}
	dirCount := 0
	for i := range entries {
		if entries[i].IsDir {
			dirCount++
		}
	}
	indices := make([]int32, n)
	di, fi := 0, dirCount
	for i := range entries {
		if entries[i].IsDir {
			indices[di] = int32(i)
			di++
		} else {
			indices[fi] = int32(i)
			fi++
		}
	}
	dirs := indices[:dirCount]
	files := indices[dirCount:]
	descending := order.Descending
	orient := func(c int) int {
		if descending {
			return -c
		}
		return c
	}

	switch order.Column {
	case "modified":
		cmpModified := func(i, j int32) int {
			a, b := &entries[i], &entries[j]
			if c := a.ModTime.Compare(b.ModTime); c != 0 {
				return orient(c)
			}
			return orient(compareNames(a.Name, b.Name))
		}
		if len(dirs) > 1 {
			slices.SortStableFunc(dirs, cmpModified)
		}
		if len(files) > 1 {
			slices.SortStableFunc(files, cmpModified)
		}
	case "size":
		cmpSize := func(i, j int32) int {
			a, b := &entries[i], &entries[j]
			if a.Size < b.Size {
				return orient(-1)
			}
			if a.Size > b.Size {
				return orient(1)
			}
			return orient(compareNames(a.Name, b.Name))
		}
		if len(dirs) > 1 {
			slices.SortStableFunc(dirs, cmpSize)
		}
		if len(files) > 1 {
			slices.SortStableFunc(files, cmpSize)
		}
	case "type":
		cmpName := func(i, j int32) int {
			return orient(compareNames(entries[i].Name, entries[j].Name))
		}
		if len(dirs) > 1 {
			slices.SortStableFunc(dirs, cmpName)
		}
		if len(files) > 1 {
			// Directories all share the "文件夹" type label, so only files
			// need cached type labels computed.
			labels := make([]string, len(files))
			filePos := make([]int32, len(files))
			cache := typeLabelCache{}
			for k, src := range files {
				labels[k] = cache.label(entries[src])
				filePos[k] = int32(k)
			}
			slices.SortStableFunc(filePos, func(a, b int32) int {
				if c := compareNames(labels[a], labels[b]); c != 0 {
					return orient(c)
				}
				return orient(compareNames(entries[files[a]].Name, entries[files[b]].Name))
			})
			reordered := make([]int32, len(files))
			for k, pos := range filePos {
				reordered[k] = files[pos]
			}
			copy(files, reordered)
		}
	default: // "name" and any unknown column ID
		cmpName := func(i, j int32) int {
			return orient(compareNames(entries[i].Name, entries[j].Name))
		}
		if len(dirs) > 1 {
			slices.SortStableFunc(dirs, cmpName)
		}
		if len(files) > 1 {
			slices.SortStableFunc(files, cmpName)
		}
	}

	out := make([]remote.Entry, n)
	for i, src := range indices {
		out[i] = entries[src]
	}
	return out
}

func findEntry(entries []remote.Entry, p string) (remote.Entry, bool) {
	for i := range entries {
		if entries[i].Path == p {
			return entries[i], true
		}
	}
	return remote.Entry{}, false
}
