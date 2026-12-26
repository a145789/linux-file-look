package preview

import (
	"bytes"
	"errors"
	"io"
	"unicode/utf8"
)

const (
	// TextSniffBytes 是判断内容是否为二进制时检查的最大前缀字节数。
	TextSniffBytes = 8 << 10
	// TextLimit 是一次文本预览最多读取并保留的内容字节数（256 KiB）。
	TextLimit = 256 << 10
)

var errNilReaderAt = errors.New("preview: nil io.ReaderAt")

// LooksBinary 判断样本是否明显是二进制：出现 NUL 字节，或按 UTF-8 解码时
// 非法字节数占总字节数的比例超过 10%。合法的 UTF-8（包括中文和合法的 U+FFFD）
// 不会仅因非 ASCII 字符被判为二进制。
func LooksBinary(sample []byte) bool {
	if len(sample) == 0 {
		return false
	}
	if bytes.IndexByte(sample, 0) >= 0 {
		return true
	}
	if utf8.Valid(sample) {
		return false
	}

	limit := len(sample)
	invalid := 0
	for rest := sample; len(rest) > 0; {
		r, size := utf8.DecodeRune(rest)
		if r == utf8.RuneError && size == 1 {
			invalid++
			// 严格大于 10% 才判为二进制，避免恰好 10% 的边界样本被误伤。
			if invalid*10 > limit {
				return true
			}
			rest = rest[1:]
			continue
		}
		rest = rest[size:]
	}
	return false
}

// TextResult 是文本前缀读取的结果。
//
// BytesRead 是通过 ReaderAt 实际取得的预览内容字节数（最多 TextLimit）；
// 为 size 未知的输入探测是否还有下一字节时，额外 1 字节不计入 BytesRead。
type TextResult struct {
	Text      string
	Truncated bool
	Empty     bool
	Binary    bool
	BytesRead int64
}

// ReadText 通过 ReaderAt 只读取文件开头最多 TextLimit 字节，不调用 Seek。
//
// size == 0 时不读取并返回 Empty；size > 0 时按声明大小限量读取，短读遇到
// io.EOF 时保留已取得的字节。size < 0 表示大小未知：读满 TextLimit 后再探测
// 偏移 TextLimit 处是否还有字节，以决定 Truncated。其它读取错误原样返回。
//
// 二进制嗅探只看开头最多 TextSniffBytes 字节；判定为二进制时立即返回
// Binary=true 且 Text 为空，不再继续读取。先按嗅探上限读取，确认是文本后
// 才分配并读取完整的内容缓冲。文本中的非法 UTF-8 字节序列会被替换为 U+FFFD，
// 合法内容原样返回。
func ReadText(r io.ReaderAt, size int64) (TextResult, error) {
	if size == 0 {
		return TextResult{Empty: true}, nil
	}
	if r == nil {
		return TextResult{}, errNilReaderAt
	}

	knownSize := size > 0
	contentLimit := int64(TextLimit)
	if knownSize && size < contentLimit {
		contentLimit = size
	}
	sniffWant := contentLimit
	if sniffWant > TextSniffBytes {
		sniffWant = TextSniffBytes
	}

	buf := make([]byte, int(sniffWant))
	n, err := readAtInto(r, 0, buf)
	if err != nil {
		return TextResult{}, err
	}
	buf = buf[:n]
	if n == 0 {
		return TextResult{Empty: true}, nil
	}
	if LooksBinary(buf) {
		return TextResult{Binary: true, BytesRead: int64(n)}, nil
	}

	// 首段未读满说明已经碰到 EOF，不可能还有后续内容。只有确认是文本后
	// 才分配最终大小的内容缓冲，并把已读前缀与后续内容放在同一个切片里，
	// 以便跨段边界的 UTF-8 序列和替换规则与整段读取完全一致。
	if int64(n) == sniffWant && contentLimit > sniffWant {
		content := make([]byte, int(contentLimit))
		copy(content, buf)
		rest, err := readAtInto(r, int64(n), content[n:])
		if err != nil {
			return TextResult{}, err
		}
		buf = content[:n+rest]
	}

	// 只有实际读满 TextLimit 字节、且声明大小超过上限时才标记截断：声明
	// 大小超过上限但文件在预览前缩小并遇到正常 EOF 时，按实际内容返回，
	// 不误报截断。大小未知时，只有读满上限后才额外探测第 TextLimit+1 个
	// 字节是否存在。
	truncated := knownSize && size > TextLimit && int64(len(buf)) == TextLimit
	if !knownSize && int64(len(buf)) == TextLimit {
		var one [1]byte
		n, err := r.ReadAt(one[:], TextLimit)
		if err != nil && err != io.EOF {
			return TextResult{}, err
		}
		truncated = n > 0
	}

	bytesRead := int64(len(buf))
	if !utf8.Valid(buf) {
		buf = bytes.ToValidUTF8(buf, []byte("\uFFFD"))
	}
	return TextResult{
		Text:      string(buf),
		Truncated: truncated,
		Binary:    false,
		BytesRead: bytesRead,
	}, nil
}

// ReadTextTail 读取文件末尾最多 TextLimit 字节（适合大日志文件）。
//
// 当 size <= TextLimit 时直接委托 ReadText；size > TextLimit 时先读开头最多
// TextSniffBytes 字节进行二进制嗅探，确认是文本后只读取 [size-TextLimit, size)
// 区间，并跳过开头最多 3 个 UTF-8 续字节以避免截断出乱码首字符。
func ReadTextTail(r io.ReaderAt, size int64) (TextResult, error) {
	if size <= TextLimit {
		return ReadText(r, size)
	}
	if r == nil {
		return TextResult{}, errNilReaderAt
	}

	sniff := make([]byte, TextSniffBytes)
	sn, err := readAtInto(r, 0, sniff)
	if err != nil {
		return TextResult{}, err
	}
	sniff = sniff[:sn]
	if sn == 0 {
		return TextResult{Empty: true}, nil
	}
	if LooksBinary(sniff) {
		return TextResult{Binary: true, BytesRead: int64(sn)}, nil
	}

	start := size - TextLimit
	buf := make([]byte, TextLimit)
	n, err := readAtInto(r, start, buf)
	if err != nil {
		return TextResult{}, err
	}
	if n < TextLimit {
		// The file shrank between Stat and Open; fall back to a bounded read
		// from the beginning instead of returning empty or falsely truncated.
		return ReadText(r, -1)
	}
	buf = buf[:n]
	bytesRead := int64(len(buf))

	// Skip up to 3 leading UTF-8 continuation bytes so the first rune is clean.
	trim := 0
	for trim < len(buf) && trim < 3 && !utf8.RuneStart(buf[trim]) {
		trim++
	}
	if trim > 0 {
		buf = buf[trim:]
	}
	if !utf8.Valid(buf) {
		buf = bytes.ToValidUTF8(buf, []byte("\uFFFD"))
	}
	return TextResult{
		Text:      string(buf),
		Truncated: true,
		Binary:    false,
		BytesRead: bytesRead,
	}, nil
}

// readAtInto 从 offset 起最多读取 len(dst) 字节到 dst，返回实际读到的字节数。
// 只有正常 EOF 导致的短读会被当作内容结束；其它错误不经包装地返回给调用方。
// 分块读取只用于兼容合法但偏短的 ReaderAt 实现，正常情况下一次调用即可填满。
func readAtInto(r io.ReaderAt, offset int64, dst []byte) (int, error) {
	filled := 0
	for filled < len(dst) {
		n, err := r.ReadAt(dst[filled:], offset+int64(filled))
		if n < 0 || n > len(dst)-filled {
			return 0, errors.New("preview: invalid byte count from io.ReaderAt")
		}
		filled += n
		if err != nil {
			// Only the bare io.EOF returned by a normal end of file is a clean
			// stop. A classified remote error may wrap io.EOF internally; it
			// must be propagated rather than mistaken for EOF and truncated.
			if err == io.EOF {
				return filled, nil
			}
			return 0, err
		}
		if n == 0 {
			return 0, io.ErrNoProgress
		}
	}
	return filled, nil
}
