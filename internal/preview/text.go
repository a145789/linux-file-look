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

	invalid := 0
	for rest := sample; len(rest) > 0; {
		r, size := utf8.DecodeRune(rest)
		if r == utf8.RuneError && size == 1 {
			invalid++
			rest = rest[1:]
			continue
		}
		rest = rest[size:]
	}
	// 严格大于 10% 才判为二进制，避免恰好 10% 的边界样本被误伤。
	return invalid*10 > len(sample)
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
// Binary=true 且 Text 为空，不再继续读取。文本中的非法 UTF-8 字节序列会被
// 替换为 U+FFFD，合法内容原样返回。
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

	content := make([]byte, 0, int(contentLimit))
	first, err := readAtPrefix(r, 0, int(sniffWant))
	if err != nil {
		return TextResult{}, err
	}
	content = append(content, first...)
	if len(content) == 0 {
		return TextResult{Empty: true}, nil
	}
	if LooksBinary(first) {
		return TextResult{Binary: true, BytesRead: int64(len(first))}, nil
	}

	// 首段未读满说明已经碰到 EOF，不可能还有后续内容。
	if int64(len(first)) == sniffWant && contentLimit > sniffWant {
		rest, err := readAtPrefix(r, int64(len(content)), int(contentLimit)-len(content))
		if err != nil {
			return TextResult{}, err
		}
		content = append(content, rest...)
	}

	// 已知大小超过上限时直接标记截断；大小未知时，只有读满上限后才额外
	// 探测第 TextLimit+1 个字节是否存在。
	truncated := knownSize && size > TextLimit
	if !knownSize && int64(len(content)) == TextLimit {
		var one [1]byte
		n, err := r.ReadAt(one[:], TextLimit)
		if err != nil && err != io.EOF {
			return TextResult{}, err
		}
		truncated = n > 0
	}

	text := string(bytes.ToValidUTF8(content, []byte("\uFFFD")))
	return TextResult{
		Text:      text,
		Truncated: truncated,
		Binary:    false,
		BytesRead: int64(len(content)),
	}, nil
}

// readAtPrefix 从 offset 起最多读取 length 字节。只有正常 EOF 导致的短读会被
// 当作内容结束；其它错误不经包装地返回给调用方。分块读取只用于兼容合法但
// 偏短的 ReaderAt 实现，正常情况下一次调用即可填满。
func readAtPrefix(r io.ReaderAt, offset int64, length int) ([]byte, error) {
	if length <= 0 {
		return nil, nil
	}
	buf := make([]byte, length)
	filled := 0
	for filled < length {
		n, err := r.ReadAt(buf[filled:], offset+int64(filled))
		if n < 0 || n > length-filled {
			return nil, errors.New("preview: invalid byte count from io.ReaderAt")
		}
		filled += n
		if err != nil {
			// Only the bare io.EOF returned by a normal end of file is a clean
			// stop. A classified remote error may wrap io.EOF internally; it
			// must be propagated rather than mistaken for EOF and truncated.
			if err == io.EOF {
				return buf[:filled], nil
			}
			return nil, err
		}
		if n == 0 {
			return nil, io.ErrNoProgress
		}
	}
	return buf, nil
}
