package ui

import (
	"path"
	"strings"

	s "github.com/egoist/mygo/style"
	mgo "github.com/egoist/mygo/ui"
)

const svgOpen = `<svg xmlns="http://www.w3.org/2000/svg" width="24" height="24" viewBox="0 0 24 24" `

func lineIcon(body string) *mgo.SVG {
	return mgo.MustParseSVG([]byte(svgOpen +
		`fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round">` +
		body + `</svg>`))
}

func colorIcon(body string) *mgo.SVG {
	return mgo.MustParseSVG([]byte(svgOpen + `fill="none">` + body + `</svg>`))
}

// Interface icons: restrained, rounded strokes in the current text color.
var (
	icoBack           = lineIcon(`<path d="M19 12H5"/><path d="M11 6l-6 6 6 6"/>`)
	icoForward        = lineIcon(`<path d="M5 12h14"/><path d="M13 6l6 6-6 6"/>`)
	icoUp             = lineIcon(`<path d="M12 19V5"/><path d="M6 11l6-6 6 6"/>`)
	icoRefresh        = lineIcon(`<path d="M20 12a8 8 0 1 1-2.35-5.65"/><path d="M20 4.5V9h-4.5"/>`)
	icoChevronRight   = lineIcon(`<path d="M9 6l6 6-6 6"/>`)
	icoHome           = lineIcon(`<path d="M3.5 11L12 4l8.5 7"/><path d="M5.7 9.8V20h12.6V9.8"/><path d="M9.5 20v-6h5v6"/>`)
	icoDrive          = lineIcon(`<rect x="3" y="5" width="18" height="14" rx="2.5"/><path d="M3 13.5h18"/><circle cx="7" cy="16.7" r="0.9" fill="currentColor" stroke="none"/><path d="M15 16.7h3"/>`)
	icoServer         = lineIcon(`<rect x="4" y="4" width="16" height="6.5" rx="2"/><rect x="4" y="13.5" width="16" height="6.5" rx="2"/><circle cx="8" cy="7.25" r="0.8" fill="currentColor" stroke="none"/><circle cx="8" cy="16.75" r="0.8" fill="currentColor" stroke="none"/><path d="M12 7.25h4"/><path d="M12 16.75h4"/>`)
	icoSliders        = lineIcon(`<path d="M4 7h8"/><path d="M17 7h3"/><circle cx="14.5" cy="7" r="2.2"/><path d="M4 17h3"/><path d="M12 17h8"/><circle cx="9.5" cy="17" r="2.2"/>`)
	icoGear           = lineIcon(`<circle cx="12" cy="12" r="3.2"/><path d="M12 3.2v2.3"/><path d="M12 18.5v2.3"/><path d="M3.2 12h2.3"/><path d="M18.5 12h2.3"/><path d="M5.8 5.8l1.6 1.6"/><path d="M16.6 16.6l1.6 1.6"/><path d="M18.2 5.8l-1.6 1.6"/><path d="M7.4 16.6l-1.6 1.6"/>`)
	icoEye            = lineIcon(`<path d="M2.5 12s3.4-6 9.5-6 9.5 6 9.5 6-3.4 6-9.5 6-9.5-6-9.5-6z"/><circle cx="12" cy="12" r="2.6"/>`)
	icoPhoto          = lineIcon(`<rect x="3.5" y="4.5" width="17" height="15" rx="2.5"/><circle cx="8.5" cy="9.5" r="1.5"/><path d="M4.5 17l4.6-4.6 3.2 3.2 2.6-2.8 4.6 4.2"/>`)
	icoPanelRight     = lineIcon(`<rect x="3" y="4" width="18" height="16" rx="2.5"/><path d="M14.5 4v16"/><path d="M17.6 8h1"/><path d="M17.6 11h1"/>`)
	icoDownload       = lineIcon(`<path d="M12 4v11"/><path d="M7.5 10.5L12 15l4.5-4.5"/><path d="M4.5 19.5h15"/>`)
	icoUpload         = lineIcon(`<path d="M12 15V4"/><path d="M7.5 8.5L12 4l4.5 4.5"/><path d="M4.5 19.5h15"/>`)
	icoCopy           = lineIcon(`<rect x="9" y="9" width="11" height="11" rx="2"/><path d="M5 15H4a1 1 0 0 1-1-1V4a1 1 0 0 1 1-1h10a1 1 0 0 1 1 1v1"/>`)
	icoListView       = lineIcon(`<path d="M8.5 6h12"/><path d="M8.5 12h12"/><path d="M8.5 18h12"/><circle cx="4.5" cy="6" r="1" fill="currentColor" stroke="none"/><circle cx="4.5" cy="12" r="1" fill="currentColor" stroke="none"/><circle cx="4.5" cy="18" r="1" fill="currentColor" stroke="none"/>`)
	icoGridView       = lineIcon(`<rect x="3.5" y="3.5" width="7" height="7" rx="1.5"/><rect x="13.5" y="3.5" width="7" height="7" rx="1.5"/><rect x="3.5" y="13.5" width="7" height="7" rx="1.5"/><rect x="13.5" y="13.5" width="7" height="7" rx="1.5"/>`)
	icoPlug           = lineIcon(`<path d="M9 3v4"/><path d="M15 3v4"/><path d="M7 7h10v3.5a5 5 0 0 1-10 0z"/><path d="M12 15.5V21"/>`)
	icoPower          = lineIcon(`<path d="M12 3v9"/><path d="M6.2 6.8a8 8 0 1 0 11.6 0"/>`)
	icoPlus           = lineIcon(`<path d="M12 5v14"/><path d="M5 12h14"/>`)
	icoTrash          = lineIcon(`<path d="M4 7h16"/><path d="M9 7V4h6v3"/><path d="M6.5 7l1 13h9l1-13"/><path d="M10 11v6"/><path d="M14 11v6"/>`)
	icoClose          = lineIcon(`<path d="M6 6l12 12"/><path d="M18 6L6 18"/>`)
	icoLock           = lineIcon(`<rect x="5" y="10.5" width="14" height="10" rx="2.5"/><path d="M8.5 10.5V8a3.5 3.5 0 0 1 7 0v2.5"/><circle cx="12" cy="15.5" r="1" fill="currentColor" stroke="none"/>`)
	icoShield         = lineIcon(`<path d="M12 3l7.2 2.7v5.5c0 4.5-3 8.3-7.2 9.8-4.2-1.5-7.2-5.3-7.2-9.8V5.7z"/><path d="M8.7 12.1l2.2 2.2 4.4-4.6"/>`)
	icoInfo           = lineIcon(`<circle cx="12" cy="12" r="9"/><path d="M12 11v5"/><circle cx="12" cy="7.8" r="0.9" fill="currentColor" stroke="none"/>`)
	icoAlertTriangle  = lineIcon(`<path d="M12 3.8l9 15.4H3z"/><path d="M12 9.5v4.3"/><circle cx="12" cy="16.6" r="0.9" fill="currentColor" stroke="none"/>`)
	icoAlertCircle    = lineIcon(`<circle cx="12" cy="12" r="9"/><path d="M12 7.5v5.3"/><circle cx="12" cy="16.3" r="0.9" fill="currentColor" stroke="none"/>`)
	icoCheckCircle    = lineIcon(`<circle cx="12" cy="12" r="9"/><path d="M8 12.3l2.7 2.7 5.3-5.6"/>`)
	icoFileOutline    = lineIcon(`<path d="M6.5 3.5h7.2l4.8 4.8v11.2a1.5 1.5 0 0 1-1.5 1.5H6.5A1.5 1.5 0 0 1 5 19.5V5a1.5 1.5 0 0 1 1.5-1.5z"/><path d="M13.5 3.7v5h4.8"/><path d="M8.5 13h7"/><path d="M8.5 16.5h4.5"/>`)
	icoFileQuestion   = lineIcon(`<path d="M6.5 3.5h7.2l4.8 4.8v11.2a1.5 1.5 0 0 1-1.5 1.5H6.5A1.5 1.5 0 0 1 5 19.5V5a1.5 1.5 0 0 1 1.5-1.5z"/><path d="M13.5 3.7v5h4.8"/><path d="M9.8 12a2.3 2.3 0 1 1 3.5 2c-.8.5-1.3 1.1-1.3 2"/><circle cx="12" cy="18" r="0.8" fill="currentColor" stroke="none"/>`)
	icoFolderOutline  = lineIcon(`<path d="M3 7.5A2.5 2.5 0 0 1 5.5 5h4l2 2.5h7A2.5 2.5 0 0 1 21 10v7.5a2.5 2.5 0 0 1-2.5 2.5h-13A2.5 2.5 0 0 1 3 17.5z"/>`)
	icoLink           = lineIcon(`<path d="M10 14a4 4 0 0 0 5.7 0l2.6-2.6a4 4 0 0 0-5.7-5.7L11.3 7"/><path d="M14 10a4 4 0 0 0-5.7 0l-2.6 2.6a4 4 0 0 0 5.7 5.7l1.3-1.3"/>`)
	icoPlay           = lineIcon(`<path d="M8 5.5v13l10.5-6.5z" fill="currentColor"/>`)
	icoPause          = lineIcon(`<rect x="7" y="5.5" width="3.5" height="13" rx="1" fill="currentColor" stroke="none"/><rect x="13.5" y="5.5" width="3.5" height="13" rx="1" fill="currentColor" stroke="none"/>`)
	icoVolume         = lineIcon(`<path d="M4 9.5h3.5L12 5.5v13l-4.5-4H4z" fill="currentColor"/><path d="M15.2 9.2a4.2 4.2 0 0 1 0 5.6"/><path d="M17.8 6.8a8 8 0 0 1 0 10.4"/>`)
	icoMute           = lineIcon(`<path d="M4 9.5h3.5L12 5.5v13l-4.5-4H4z" fill="currentColor"/><path d="M15.5 9.5l5 5"/><path d="M20.5 9.5l-5 5"/>`)
	icoFullscreen     = lineIcon(`<path d="M4 9V4h5"/><path d="M20 9V4h-5"/><path d="M4 15v5h5"/><path d="M20 15v5h-5"/>`)
	icoExitFullscreen = lineIcon(`<path d="M9 4v5H4"/><path d="M15 4v5h5"/><path d="M9 20v-5H4"/><path d="M15 20v-5h5"/>`)
)

// File Explorer-style colored icons for the details view and preview header.
var (
	icoFolderColor = colorIcon(
		`<path d="M3 7.4A2.4 2.4 0 0 1 5.4 5h3.7c.7 0 1.36.34 1.77.9L12.3 8h6.3A2.4 2.4 0 0 1 21 10.4v7.2a2.4 2.4 0 0 1-2.4 2.4H5.4A2.4 2.4 0 0 1 3 17.6z" fill="#D9922E"/>` +
			`<path d="M3 10.1A2.6 2.6 0 0 1 5.6 7.5h12.8A2.6 2.6 0 0 1 21 10.1v7.3a2.4 2.4 0 0 1-2.4 2.4H5.4A2.4 2.4 0 0 1 3 17.4z" fill="#FFC857"/>` +
			`<path d="M6.3 10.9h11.4" stroke="#FFE3A3" stroke-width="1.2" stroke-linecap="round"/>`)
)

func documentColor(color, fold, glyph string) *mgo.SVG {
	return colorIcon(
		`<path d="M5 4.1A2.1 2.1 0 0 1 7.1 2h7.1L19 6.8v13.1A2.1 2.1 0 0 1 16.9 22H7.1A2.1 2.1 0 0 1 5 19.9z" fill="` + color + `"/>` +
			`<path d="M14.2 2L19 6.8h-3.4A1.4 1.4 0 0 1 14.2 5.4z" fill="` + fold + `"/>` +
			glyph)
}

func glyphLines(color string) string {
	return `<path d="M8.5 12h7M8.5 15h7M8.5 18h4.5" stroke="` + color + `" stroke-width="1.6" stroke-linecap="round"/>`
}

var (
	icoFileText    = documentColor("#3B82F6", "#93C5FD", glyphLines("#FFFFFF"))
	icoFileLog     = documentColor("#4F7CC7", "#9AB9E8", glyphLines("#FFFFFF"))
	icoFileCode    = documentColor("#0E7490", "#67E8F9", `<path d="M10.3 12.1l-2.2 2.4 2.2 2.4M13.7 12.1l2.2 2.4-2.2 2.4M12.8 11.5l-1.6 6" stroke="#FFFFFF" stroke-width="1.55" stroke-linecap="round" stroke-linejoin="round"/>`)
	icoFileConfig  = documentColor("#7C5CFC", "#C4B5FD", `<path d="M10 11.6c-1.7 0-1.7 2.4-2.7 2.4 1 0 1 2.4 2.7 2.4M14 11.6c1.7 0 1.7 2.4 2.7 2.4-1 0-1 2.4-2.7 2.4" stroke="#FFFFFF" stroke-width="1.55" stroke-linecap="round" stroke-linejoin="round"/>`)
	icoFileImage   = documentColor("#0D9488", "#5EEAD4", `<circle cx="10" cy="12" r="1.7" fill="#FFFFFF"/><path d="M7.4 18.4l3.2-3.2 2.2 2.1 2.3-2.8 2.4 3.1v1.6H7.4z" fill="#FFFFFF"/>`)
	icoFileVideo   = documentColor("#8B5CF6", "#C4B5FD", `<path d="M10 11.2v6.4l5.7-3.2z" fill="#FFFFFF"/>`)
	icoFileAudio   = documentColor("#DB2777", "#F9A8D4", `<path d="M14.4 11v5.3" stroke="#FFFFFF" stroke-width="1.5" stroke-linecap="round"/><ellipse cx="11.7" cy="16.6" rx="2.2" ry="1.6" fill="#FFFFFF"/><path d="M14.4 11l2-.5v1.5l-2 .5z" fill="#FFFFFF"/>`)
	icoFileZip     = documentColor("#D97706", "#FCD34D", `<path d="M12 10.4v7.3M10.4 12h3.2M10.4 14.5h3.2M10.4 17h3.2" stroke="#FFFFFF" stroke-width="1.45" stroke-linecap="round"/>`)
	icoFileBinary  = documentColor("#64748B", "#94A3B8", `<circle cx="10" cy="12.3" r="1.25" fill="#FFFFFF"/><circle cx="14" cy="12.3" r="1.25" fill="#FFFFFF"/><circle cx="10" cy="16.4" r="1.25" fill="#FFFFFF"/><circle cx="14" cy="16.4" r="1.25" fill="#FFFFFF"/>`)
	icoFileGeneric = documentColor("#6B7280", "#CBD5E1", glyphLines("#FFFFFF"))
)

type fileVisualKind uint8

const (
	fileVisualGeneric fileVisualKind = iota
	fileVisualText
	fileVisualLog
	fileVisualCode
	fileVisualConfig
	fileVisualImage
	fileVisualVideo
	fileVisualAudio
	fileVisualArchive
	fileVisualBinary
)

func fileVisualForName(name string) fileVisualKind {
	base := path.Base(name)
	if strings.HasPrefix(base, ".") && strings.IndexByte(base[1:], '.') < 0 {
		// Dotfiles such as .bashrc have no real extension; present them as
		// configuration rather than as "basename.bashrc".
		return fileVisualConfig
	}
	ext := path.Ext(base)
	if len(ext) <= 1 || len(ext) > 16 {
		return fileVisualGeneric
	}
	var buf [16]byte
	for i := 0; i < len(ext); i++ {
		c := ext[i]
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		buf[i] = c
	}
	switch string(buf[:len(ext)]) {
	case ".txt", ".md", ".markdown", ".mdown", ".mkd", ".mkdn", ".rst", ".nfo", ".text":
		return fileVisualText
	case ".log", ".out", ".err":
		return fileVisualLog
	case ".go", ".js", ".mjs", ".cjs", ".ts", ".tsx", ".jsx", ".py", ".rb", ".rs", ".java", ".kt", ".kts", ".c", ".h", ".cc", ".cpp", ".hpp", ".cs", ".php", ".sh", ".bash", ".zsh", ".fish", ".ps1", ".psm1", ".psd1", ".sql", ".css", ".scss", ".sass", ".less", ".html", ".htm", ".vue", ".svelte", ".swift", ".pl", ".pm", ".awk", ".bat", ".cmd":
		return fileVisualCode
	case ".json", ".jsonc", ".yaml", ".yml", ".toml", ".ini", ".conf", ".cfg", ".env", ".xml", ".properties", ".lock", ".gitignore", ".dockerignore", ".editorconfig":
		return fileVisualConfig
	case ".png", ".jpg", ".jpeg", ".gif", ".webp", ".bmp", ".svg", ".ico", ".avif", ".tif", ".tiff", ".heic":
		return fileVisualImage
	case ".mp4", ".mkv", ".webm", ".mov", ".avi", ".m4v", ".flv", ".wmv", ".mpeg", ".mpg", ".m2ts":
		return fileVisualVideo
	case ".mp3", ".wav", ".flac", ".ogg", ".m4a", ".aac", ".opus":
		return fileVisualAudio
	case ".zip", ".tar", ".gz", ".tgz", ".bz2", ".xz", ".7z", ".rar", ".zst", ".lz4", ".jar", ".war":
		return fileVisualArchive
	case ".bin", ".dat", ".exe", ".dll", ".so", ".o", ".a", ".class", ".deb", ".rpm", ".iso", ".img", ".db", ".sqlite":
		return fileVisualBinary
	default:
		return fileVisualGeneric
	}
}

func fileVisualIcon(kind fileVisualKind) *mgo.SVG {
	switch kind {
	case fileVisualText:
		return icoFileText
	case fileVisualLog:
		return icoFileLog
	case fileVisualCode:
		return icoFileCode
	case fileVisualConfig:
		return icoFileConfig
	case fileVisualImage:
		return icoFileImage
	case fileVisualVideo:
		return icoFileVideo
	case fileVisualAudio:
		return icoFileAudio
	case fileVisualArchive:
		return icoFileZip
	case fileVisualBinary:
		return icoFileBinary
	default:
		return icoFileGeneric
	}
}

// fileVisual returns the decorative icon element for one directory entry.
// Symlinks get an accented link glyph; directories get the colored folder.
func fileVisual(name string, isDir, isSymlink bool, size float32) mgo.Element {
	if isSymlink {
		return mgo.Icon(icoLink).Style(
			s.Width(size), s.Height(size), s.NoShrink(true), s.TextColor(s.Palette.Accent),
		)
	}
	if isDir {
		return mgo.Image(icoFolderColor).Style(s.Width(size), s.Height(size), s.NoShrink(true))
	}
	return mgo.Image(fileVisualIcon(fileVisualForName(name))).Style(
		s.Width(size), s.Height(size), s.NoShrink(true),
	)
}

func fileVisualByName(name string, size float32) mgo.Element {
	return fileVisual(name, false, false, size)
}
