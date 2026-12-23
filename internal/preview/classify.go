// Package preview 提供 Linux File Look 的只读预览处理：文件类型分类、
// 文本前缀嗅探与截断，以及有资源上限的图片解码。它不依赖 UI 或远程层。
package preview

import "strings"

// Kind 是预览候选类型。KindText 仅表示“可以按文本嗅探”，读入内容后仍可能
// 被判为二进制。
type Kind int

const (
	KindOther Kind = iota
	KindText
	KindImage
	KindVideo
)

var imageExts = map[string]struct{}{
	".jpg":  {},
	".jpeg": {},
	".png":  {},
	".gif":  {},
	".webp": {},
	".bmp":  {},
}

var videoExts = map[string]struct{}{
	".mp4":  {},
	".m4v":  {},
	".mov":  {},
	".mkv":  {},
	".webm": {},
	".avi":  {},
	".ts":   {},
	".m2ts": {},
}

// ambiguousVideoExts 列出既可能是视频、也可能是同名文本源码的扩展名。
// 它们仍属于视频扩展名（IsVideoExt / Classify 返回 KindVideo），但预览前
// 必须先嗅探内容：文本走文本查看窗，二进制才按视频播放。目前只有 .ts：
// 既是 MPEG-TS 视频，也是 TypeScript 源码。
var ambiguousVideoExts = map[string]struct{}{
	".ts": {},
}

// markdownExts 列出按 Markdown 渲染预览的文本扩展名。它们仍然是文本候选，
// 读取时照常做二进制嗅探并受 TextLimit 截断限制。
var markdownExts = map[string]struct{}{
	".md":       {},
	".markdown": {},
	".mdown":    {},
	".mkd":      {},
	".mkdn":     {},
}

// knownBinaryExts 列出不交给文本嗅探的已知二进制类型。它与 imageExts、
// videoExts 互斥；未列出的未知扩展名仍走嗅探，以免把少见的文本格式误判为
// 二进制。
var knownBinaryExts = map[string]struct{}{
	".7z":          {},
	".a":           {},
	".aac":         {},
	".aar":         {},
	".accdb":       {},
	".ac3":         {},
	".aif":         {},
	".aiff":        {},
	".amr":         {},
	".apk":         {},
	".ar":          {},
	".arw":         {},
	".avif":        {},
	".avro":        {},
	".bin":         {},
	".bks":         {},
	".bz2":         {},
	".bzip2":       {},
	".cab":         {},
	".chm":         {},
	".class":       {},
	".com":         {},
	".cr2":         {},
	".cr3":         {},
	".cur":         {},
	".db":          {},
	".db3":         {},
	".dbf":         {},
	".deb":         {},
	".der":         {},
	".dex":         {},
	".dmg":         {},
	".dll":         {},
	".dmp":         {},
	".doc":         {},
	".docm":        {},
	".docx":        {},
	".dng":         {},
	".dylib":       {},
	".ear":         {},
	".elf":         {},
	".eot":         {},
	".epub":        {},
	".exe":         {},
	".exr":         {},
	".fla":         {},
	".flac":        {},
	".gz":          {},
	".gzip":        {},
	".h5":          {},
	".hdf5":        {},
	".hdr":         {},
	".heic":        {},
	".heif":        {},
	".ico":         {},
	".icns":        {},
	".img":         {},
	".ipa":         {},
	".iso":         {},
	".jar":         {},
	".jks":         {},
	".jp2":         {},
	".jpe":         {},
	".jpf":         {},
	".jpx":         {},
	".jxl":         {},
	".keystore":    {},
	".ko":          {},
	".lib":         {},
	".lz":          {},
	".lz4":         {},
	".lzma":        {},
	".m4a":         {},
	".m4b":         {},
	".m4p":         {},
	".mdb":         {},
	".mid":         {},
	".midi":        {},
	".mka":         {},
	".mobi":        {},
	".mp2":         {},
	".mp3":         {},
	".msi":         {},
	".nef":         {},
	".npy":         {},
	".npz":         {},
	".o":           {},
	".obj":         {},
	".odp":         {},
	".ods":         {},
	".odt":         {},
	".ogg":         {},
	".ogv":         {},
	".onnx":        {},
	".opus":        {},
	".orf":         {},
	".otf":         {},
	".p12":         {},
	".pack":        {},
	".parquet":     {},
	".pb":          {},
	".pcx":         {},
	".pdf":         {},
	".pfb":         {},
	".pfx":         {},
	".pgm":         {},
	".pickle":      {},
	".pkl":         {},
	".pnm":         {},
	".ppm":         {},
	".ppt":         {},
	".pptm":        {},
	".pptx":        {},
	".psb":         {},
	".psd":         {},
	".pt":          {},
	".pth":         {},
	".pyc":         {},
	".pyo":         {},
	".raf":         {},
	".rar":         {},
	".raw":         {},
	".rpm":         {},
	".rw2":         {},
	".safetensors": {},
	".so":          {},
	".sqlite":      {},
	".sqlite3":     {},
	".swf":         {},
	".sys":         {},
	".tar":         {},
	".tbz":         {},
	".tbz2":        {},
	".tga":         {},
	".tgz":         {},
	".tif":         {},
	".tiff":        {},
	".ttc":         {},
	".ttf":         {},
	".txz":         {},
	".vdex":        {},
	".war":         {},
	".wasm":        {},
	".wav":         {},
	".wma":         {},
	".woff":        {},
	".woff2":       {},
	".xcf":         {},
	".xls":         {},
	".xlsm":        {},
	".xlsx":        {},
	".xz":          {},
	".z":           {},
	".zip":         {},
	".zst":         {},
}

// extOf 返回用于分类的小写扩展名。远程路径是 POSIX 路径，因此只把 '/' 当作
// 目录分隔符；反斜杠是合法 Linux 文件名中的普通字符，不参与切分（例如
// foo\.exe 的扩展名是 .exe，而不是没有扩展名的隐藏文件）。
//
// 路径的最后一段才参与判断；仅有一个前导点的隐藏文件（如 .bashrc）视为没有
// 扩展名，而 .cover.PNG 仍取 .png。
func extOf(name string) string {
	if i := strings.LastIndexByte(name, '/'); i >= 0 {
		name = name[i+1:]
	}
	dot := strings.LastIndexByte(name, '.')
	if dot <= 0 {
		return ""
	}
	return strings.ToLower(name[dot:])
}

// maxKnownExtLen bounds all keys in the classification extension maps
// (currently ".safetensors" at 12 bytes).
const maxKnownExtLen = 12

// extLowerASCII extracts the final POSIX extension and lowercases ASCII bytes
// into buf without allocating. It mirrors extOf: only '/' separates path
// segments (backslashes stay ordinary Linux filename characters), and a single
// leading dot (such as ".bashrc") has no extension. Returns false when there is
// no extension, it exceeds maxKnownExtLen, or it contains non-ASCII bytes.
func extLowerASCII(name string, buf *[16]byte) ([]byte, bool) {
	if i := strings.LastIndexByte(name, '/'); i >= 0 {
		name = name[i+1:]
	}
	dot := strings.LastIndexByte(name, '.')
	if dot <= 0 {
		return nil, false
	}
	ext := name[dot:]
	if len(ext) > maxKnownExtLen {
		return nil, false
	}
	for i := 0; i < len(ext); i++ {
		c := ext[i]
		if c >= 0x80 {
			return nil, false
		}
		if c >= 'A' && c <= 'Z' {
			c += 'a' - 'A'
		}
		buf[i] = c
	}
	return buf[:len(ext)], true
}

func hasExt(name string, exts map[string]struct{}) bool {
	var buf [16]byte
	ext, ok := extLowerASCII(name, &buf)
	if !ok {
		return false
	}
	_, found := exts[string(ext)]
	return found
}

// IsImageExt 报告文件名是否以受支持的图片扩展名结尾（不区分大小写）。
func IsImageExt(name string) bool {
	return hasExt(name, imageExts)
}

// IsVideoExt 报告文件名是否以受支持的视频扩展名结尾（不区分大小写）。
func IsVideoExt(name string) bool {
	return hasExt(name, videoExts)
}

// IsAmbiguousVideoExt 报告文件名是否以需要内容嗅探才能区分视频与文本的
// 扩展名结尾（目前仅 .ts，不区分大小写）。
func IsAmbiguousVideoExt(name string) bool {
	return hasExt(name, ambiguousVideoExts)
}

// IsMarkdown 报告文件名是否以受支持的 Markdown 扩展名结尾（不区分大小写）。
// 仅有一个前导点的隐藏文件名（如 .md）不视为带扩展名。
func IsMarkdown(name string) bool {
	return hasExt(name, markdownExts)
}

// IsKnownBinary 报告文件名是否具有已知的、无需嗅探的二进制扩展名。
// 受支持的图片和视频扩展名不属于该集合。
func IsKnownBinary(name string) bool {
	return hasExt(name, knownBinaryExts)
}

// Classify 按最后一个扩展名（不区分大小写）给出预览候选类型。已知二进制
// 优先判为 KindOther；无扩展名和只有前导点的隐藏文件返回 KindText，交给
// ReadText 做内容嗅探。
func Classify(name string) Kind {
	var buf [16]byte
	ext, ok := extLowerASCII(name, &buf)
	if !ok {
		return KindText
	}
	key := string(ext)
	if _, found := knownBinaryExts[key]; found {
		return KindOther
	}
	if _, found := imageExts[key]; found {
		return KindImage
	}
	if _, found := videoExts[key]; found {
		return KindVideo
	}
	return KindText
}
