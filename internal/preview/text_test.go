package preview

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"strings"
	"testing"
)

type readCall struct {
	offset int64
	length int
	n      int
	err    error
}

type trackingReaderAt struct {
	data            []byte
	calls           []readCall
	totalRead       int64
	maxRequestedEnd int64
	maxReadEnd      int64
}

func (r *trackingReaderAt) ReadAt(p []byte, off int64) (int, error) {
	call := readCall{offset: off, length: len(p)}
	if off < 0 {
		err := errors.New("negative offset")
		call.err = err
		r.calls = append(r.calls, call)
		return 0, err
	}
	if len(p) > 0 {
		if end := off + int64(len(p)); end > r.maxRequestedEnd {
			r.maxRequestedEnd = end
		}
	}
	if off >= int64(len(r.data)) {
		call.err = io.EOF
		r.calls = append(r.calls, call)
		return 0, io.EOF
	}
	n := copy(p, r.data[off:])
	call.n = n
	r.totalRead += int64(n)
	if end := off + int64(n); end > r.maxReadEnd {
		r.maxReadEnd = end
	}
	if n < len(p) {
		call.err = io.EOF
		r.calls = append(r.calls, call)
		return n, io.EOF
	}
	r.calls = append(r.calls, call)
	return n, nil
}

type errReaderAt struct {
	err error
}

func (r errReaderAt) ReadAt([]byte, int64) (int, error) {
	return 0, r.err
}

// failAtReaderAt 在 failOffset 之前正常供数，从 failOffset 起返回指定错误。
// 若一次请求跨越 failOffset，则返回部分字节和该错误，以验证错误原样传播。
type failAtReaderAt struct {
	data       []byte
	failOffset int64
	err        error
}

func (r *failAtReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errors.New("negative offset")
	}
	if off >= r.failOffset {
		return 0, r.err
	}
	available := r.failOffset - off
	if int64(len(p)) > available {
		part := p[:available]
		n := copy(part, r.data[off:minInt64(int64(len(r.data)), r.failOffset)])
		return n, r.err
	}
	if off >= int64(len(r.data)) {
		return 0, io.EOF
	}
	n := copy(p, r.data[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func minInt64(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}

func TestLooksBinary(t *testing.T) {
	tenPercentInvalid := append(bytes.Repeat([]byte{'a'}, 9), 0xff)
	justOverTenPercent := append(bytes.Repeat([]byte{'a'}, 8), 0xff, 0xfe)
	hundredAtTenPercent := append(bytes.Repeat([]byte{'a'}, 90), bytes.Repeat([]byte{0xff}, 10)...)
	hundredOverTenPercent := append(bytes.Repeat([]byte{'a'}, 89), bytes.Repeat([]byte{0xff}, 11)...)

	tests := []struct {
		name   string
		sample []byte
		want   bool
	}{
		{name: "nil", sample: nil, want: false},
		{name: "empty", sample: []byte{}, want: false},
		{name: "ascii", sample: []byte("plain text\n"), want: false},
		{name: "chinese utf8", sample: []byte("你好，世界！第一行\n第二行"), want: false},
		{name: "utf8 emoji", sample: []byte("hello 🙂 世界"), want: false},
		{name: "valid replacement rune", sample: []byte("合法字符 \uFFFD 结束"), want: false},
		{name: "nul first", sample: []byte{0, 'a', 'b'}, want: true},
		{name: "nul inside text", sample: []byte("abc\x00def"), want: true},
		{name: "nul last", sample: []byte("abc\x00"), want: true},
		{name: "exactly ten percent invalid", sample: tenPercentInvalid, want: false},
		{name: "over ten percent invalid", sample: justOverTenPercent, want: true},
		{name: "hundred bytes at ten percent", sample: hundredAtTenPercent, want: false},
		{name: "hundred bytes over ten percent", sample: hundredOverTenPercent, want: true},
		{name: "truncated multibyte tail", sample: []byte{'a', 0xe4, 0xb8}, want: true},
		{name: "all invalid", sample: bytes.Repeat([]byte{0xff}, 32), want: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := LooksBinary(tt.sample); got != tt.want {
				t.Fatalf("LooksBinary(%q) = %v, want %v", tt.sample, got, tt.want)
			}
		})
	}
}

func TestReadTextEmpty(t *testing.T) {
	t.Run("zero size does not touch reader", func(t *testing.T) {
		r := &trackingReaderAt{data: []byte("must not be read")}
		got, err := ReadText(r, 0)
		if err != nil {
			t.Fatalf("ReadText returned error: %v", err)
		}
		want := TextResult{Empty: true}
		if got != want {
			t.Fatalf("ReadText = %+v, want %+v", got, want)
		}
		if len(r.calls) != 0 || r.totalRead != 0 {
			t.Fatalf("ReadText read data for size 0: calls=%+v total=%d", r.calls, r.totalRead)
		}
	})

	t.Run("zero size accepts nil reader", func(t *testing.T) {
		got, err := ReadText(nil, 0)
		if err != nil || got != (TextResult{Empty: true}) {
			t.Fatalf("ReadText(nil, 0) = %+v, %v", got, err)
		}
	})

	for _, tc := range []struct {
		name string
		data []byte
		size int64
	}{
		{name: "positive size but immediate eof", data: nil, size: 10},
		{name: "unknown size and empty source", data: nil, size: -1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &trackingReaderAt{data: tc.data}
			got, err := ReadText(r, tc.size)
			if err != nil {
				t.Fatalf("ReadText returned error: %v", err)
			}
			if got != (TextResult{Empty: true}) {
				t.Fatalf("ReadText = %+v, want Empty only", got)
			}
		})
	}
}

func TestReadTextPreservesValidUTF8(t *testing.T) {
	text := "第一行：你好，世界！\r\nsecond line: café, 🙂\n"
	raw := []byte(text)

	t.Run("known size", func(t *testing.T) {
		r := &trackingReaderAt{data: raw}
		got, err := ReadText(r, int64(len(raw)))
		if err != nil {
			t.Fatalf("ReadText returned error: %v", err)
		}
		if got.Text != text {
			t.Fatalf("Text = %q, want %q", got.Text, text)
		}
		if got.Truncated || got.Empty || got.Binary {
			t.Fatalf("unexpected flags: %+v", got)
		}
		if got.BytesRead != int64(len(raw)) || r.totalRead != int64(len(raw)) {
			t.Fatalf("BytesRead=%d totalRead=%d, want %d", got.BytesRead, r.totalRead, len(raw))
		}
	})

	t.Run("declared size larger than source handles eof", func(t *testing.T) {
		r := &trackingReaderAt{data: raw}
		got, err := ReadText(r, int64(len(raw))+500)
		if err != nil {
			t.Fatalf("ReadText returned error: %v", err)
		}
		if got.Text != text || got.Truncated || got.Empty || got.Binary {
			t.Fatalf("unexpected result for short EOF: %+v", got)
		}
		if got.BytesRead != int64(len(raw)) || r.totalRead != int64(len(raw)) {
			t.Fatalf("BytesRead=%d totalRead=%d, want %d", got.BytesRead, r.totalRead, len(raw))
		}
	})

	t.Run("unknown size", func(t *testing.T) {
		r := &trackingReaderAt{data: raw}
		got, err := ReadText(r, -1)
		if err != nil {
			t.Fatalf("ReadText returned error: %v", err)
		}
		if got.Text != text || got.Truncated || got.Empty || got.Binary {
			t.Fatalf("unexpected result for unknown size: %+v", got)
		}
		if got.BytesRead != int64(len(raw)) || r.totalRead != int64(len(raw)) {
			t.Fatalf("BytesRead=%d totalRead=%d, want %d", got.BytesRead, r.totalRead, len(raw))
		}
	})
}

func TestReadTextSniffsOnlyFirstWindow(t *testing.T) {
	t.Run("nul at last sniff byte is binary", func(t *testing.T) {
		raw := bytes.Repeat([]byte{'a'}, TextSniffBytes)
		raw[len(raw)-1] = 0
		r := &trackingReaderAt{data: raw}
		got, err := ReadText(r, int64(len(raw)))
		if err != nil {
			t.Fatalf("ReadText returned error: %v", err)
		}
		if !got.Binary || got.Text != "" || got.Truncated || got.Empty {
			t.Fatalf("unexpected result: %+v", got)
		}
		if got.BytesRead != TextSniffBytes || r.totalRead != TextSniffBytes {
			t.Fatalf("binary sniff read too much: BytesRead=%d totalRead=%d", got.BytesRead, r.totalRead)
		}
		if r.maxRequestedEnd > TextSniffBytes {
			t.Fatalf("binary sniff requested up to %d, want <= %d", r.maxRequestedEnd, TextSniffBytes)
		}
	})

	t.Run("nul just after sniff window is returned as text", func(t *testing.T) {
		raw := append(bytes.Repeat([]byte{'a'}, TextSniffBytes), 0, 'b')
		r := &trackingReaderAt{data: raw}
		got, err := ReadText(r, int64(len(raw)))
		if err != nil {
			t.Fatalf("ReadText returned error: %v", err)
		}
		if got.Binary || got.Text != string(raw) || got.Truncated {
			t.Fatalf("unexpected result: Binary=%v len=%d Truncated=%v", got.Binary, len(got.Text), got.Truncated)
		}
		if got.BytesRead != int64(len(raw)) {
			t.Fatalf("BytesRead=%d, want %d", got.BytesRead, len(raw))
		}
	})

	t.Run("invalid run after sniff window does not trigger binary", func(t *testing.T) {
		// 非法字节占全文 11.1%，但都在前 8 KiB 之外，因此不应参与嗅探。
		raw := append(bytes.Repeat([]byte{'a'}, TextSniffBytes), bytes.Repeat([]byte{0xff}, 1024)...)
		r := &trackingReaderAt{data: raw}
		got, err := ReadText(r, int64(len(raw)))
		if err != nil {
			t.Fatalf("ReadText returned error: %v", err)
		}
		wantText := strings.Repeat("a", TextSniffBytes) + "\uFFFD"
		if got.Binary || got.Truncated || got.Text != wantText {
			t.Fatalf("unexpected result: Binary=%v Truncated=%v textMatches=%v", got.Binary, got.Truncated, got.Text == wantText)
		}
	})

	t.Run("large binary stops after sniff", func(t *testing.T) {
		raw := bytes.Repeat([]byte{'x'}, TextLimit*3)
		raw[100] = 0
		r := &trackingReaderAt{data: raw}
		got, err := ReadText(r, int64(len(raw)))
		if err != nil {
			t.Fatalf("ReadText returned error: %v", err)
		}
		if !got.Binary || got.Text != "" || got.Truncated || got.Empty {
			t.Fatalf("unexpected result: %+v", got)
		}
		if got.BytesRead > TextSniffBytes || r.totalRead > TextSniffBytes || r.maxRequestedEnd > TextSniffBytes {
			t.Fatalf("binary read past sniff window: result=%d total=%d requestedEnd=%d", got.BytesRead, r.totalRead, r.maxRequestedEnd)
		}
	})
}

func TestReadTextReplacesInvalidUTF8(t *testing.T) {
	raw := []byte(strings.Repeat("a", 90) + "你好" + "\xff\xfe" + "ok" + "\xc3(" + "终")
	if LooksBinary(raw[:min(len(raw), TextSniffBytes)]) {
		t.Fatal("test fixture unexpectedly classified as binary")
	}
	want := strings.Repeat("a", 90) + "你好" + "\uFFFD" + "ok" + "\uFFFD" + "(终"
	got, err := ReadText(bytes.NewReader(raw), int64(len(raw)))
	if err != nil {
		t.Fatalf("ReadText returned error: %v", err)
	}
	if got.Text != want {
		t.Fatalf("Text = %q, want %q", got.Text, want)
	}
	if got.Binary || got.Truncated || got.Empty || got.BytesRead != int64(len(raw)) {
		t.Fatalf("unexpected flags: %+v", got)
	}

	validReplacement := "已有\uFFFD替换符，保持不变"
	got, err = ReadText(bytes.NewReader([]byte(validReplacement)), -1)
	if err != nil {
		t.Fatalf("ReadText returned error: %v", err)
	}
	if got.Text != validReplacement || got.Binary {
		t.Fatalf("valid U+FFFD should be preserved, got %+v", got)
	}
}

func TestReadTextKnownSizeBoundariesAndNoOverread(t *testing.T) {
	t.Run("just below limit is not truncated", func(t *testing.T) {
		raw := bytes.Repeat([]byte{'b'}, TextLimit-1)
		r := &trackingReaderAt{data: raw}
		got, err := ReadText(r, int64(len(raw)))
		if err != nil {
			t.Fatalf("ReadText returned error: %v", err)
		}
		if got.Truncated || got.Empty || got.Binary || len(got.Text) != TextLimit-1 {
			t.Fatalf("unexpected result: len=%d flags=%+v", len(got.Text), got)
		}
		if got.BytesRead != TextLimit-1 || r.totalRead != TextLimit-1 {
			t.Fatalf("BytesRead=%d totalRead=%d, want %d", got.BytesRead, r.totalRead, TextLimit-1)
		}
	})

	t.Run("exactly limit is not truncated", func(t *testing.T) {
		raw := bytes.Repeat([]byte{'c'}, TextLimit)
		raw[TextLimit-1] = 'Z'
		r := &trackingReaderAt{data: raw}
		got, err := ReadText(r, int64(len(raw)))
		if err != nil {
			t.Fatalf("ReadText returned error: %v", err)
		}
		if got.Truncated || got.Empty || got.Binary || len(got.Text) != TextLimit {
			t.Fatalf("unexpected result: len=%d flags=%+v", len(got.Text), got)
		}
		if got.Text != string(raw) || got.BytesRead != TextLimit {
			t.Fatalf("text or BytesRead mismatch: BytesRead=%d", got.BytesRead)
		}
		if r.totalRead != TextLimit || r.maxRequestedEnd != TextLimit || r.maxReadEnd != TextLimit {
			t.Fatalf("unexpected reads: total=%d requestedEnd=%d readEnd=%d", r.totalRead, r.maxRequestedEnd, r.maxReadEnd)
		}
	})

	t.Run("known size exactly limit ignores trailing source bytes", func(t *testing.T) {
		raw := append(bytes.Repeat([]byte{'d'}, TextLimit), []byte("TRAILING")...)
		r := &trackingReaderAt{data: raw}
		got, err := ReadText(r, TextLimit)
		if err != nil {
			t.Fatalf("ReadText returned error: %v", err)
		}
		if got.Truncated || len(got.Text) != TextLimit || strings.Contains(got.Text, "TRAILING") {
			t.Fatalf("unexpected result: truncated=%v len=%d", got.Truncated, len(got.Text))
		}
		if r.maxRequestedEnd != TextLimit || r.totalRead != TextLimit {
			t.Fatalf("ReadText read past declared size: requestedEnd=%d total=%d", r.maxRequestedEnd, r.totalRead)
		}
	})

	t.Run("over limit is truncated without reading extra", func(t *testing.T) {
		raw := bytes.Repeat([]byte{'e'}, TextLimit*2+123)
		raw[TextLimit-1] = 'Z'
		raw[TextLimit] = 'X'
		r := &trackingReaderAt{data: raw}
		got, err := ReadText(r, int64(len(raw)))
		if err != nil {
			t.Fatalf("ReadText returned error: %v", err)
		}
		if !got.Truncated || got.Empty || got.Binary {
			t.Fatalf("unexpected flags: %+v", got)
		}
		if got.Text != string(raw[:TextLimit]) || len(got.Text) != TextLimit {
			t.Fatalf("text is not exactly first %d bytes: len=%d", TextLimit, len(got.Text))
		}
		if got.BytesRead != TextLimit || r.totalRead != TextLimit || r.maxReadEnd != TextLimit || r.maxRequestedEnd != TextLimit {
			t.Fatalf("unexpected reads: BytesRead=%d total=%d readEnd=%d requestedEnd=%d", got.BytesRead, r.totalRead, r.maxReadEnd, r.maxRequestedEnd)
		}
		for i, call := range r.calls {
			if call.offset < 0 || call.length < 0 || call.offset+int64(call.length) > TextLimit {
				t.Fatalf("call %d crosses text limit: %+v", i, call)
			}
		}
	})
}

func TestReadTextKnownSizeShrunkFileIsNotTruncated(t *testing.T) {
	t.Run("shrunk below limit ends with normal EOF", func(t *testing.T) {
		raw := append(bytes.Repeat([]byte{'s'}, TextSniffBytes), bytes.Repeat([]byte{'t'}, 64<<10)...)
		if len(raw) >= TextLimit {
			t.Fatalf("fixture length %d must stay below TextLimit", len(raw))
		}
		r := &trackingReaderAt{data: raw}
		got, err := ReadText(r, int64(TextLimit*2))
		if err != nil {
			t.Fatalf("ReadText returned error: %v", err)
		}
		if got.Truncated {
			t.Fatalf("Truncated = true for a file that shrank to %d bytes below TextLimit", len(raw))
		}
		if got.Binary || got.Empty || got.Text != string(raw) {
			t.Fatalf("unexpected result: Binary=%v Empty=%v len=%d", got.Binary, got.Empty, len(got.Text))
		}
		if got.BytesRead != int64(len(raw)) || r.totalRead != int64(len(raw)) {
			t.Fatalf("BytesRead=%d totalRead=%d, want %d", got.BytesRead, r.totalRead, len(raw))
		}
		if r.maxRequestedEnd != TextLimit {
			t.Fatalf("maxRequestedEnd=%d, want %d (bounded by TextLimit)", r.maxRequestedEnd, TextLimit)
		}
	})

	t.Run("shrunk to empty after size was reported", func(t *testing.T) {
		r := &trackingReaderAt{data: nil}
		got, err := ReadText(r, int64(TextLimit*2))
		if err != nil {
			t.Fatalf("ReadText returned error: %v", err)
		}
		if got != (TextResult{Empty: true}) {
			t.Fatalf("ReadText = %+v, want Empty with Truncated=false", got)
		}
	})

	t.Run("shrunk to exactly limit reads full limit and reports truncated", func(t *testing.T) {
		// The source now has exactly TextLimit bytes; the full limit is read
		// and the stale larger size says there is (or may be) more content.
		raw := bytes.Repeat([]byte{'u'}, TextLimit)
		r := &trackingReaderAt{data: raw}
		got, err := ReadText(r, int64(TextLimit+1))
		if err != nil {
			t.Fatalf("ReadText returned error: %v", err)
		}
		if !got.Truncated || len(got.Text) != TextLimit || got.BytesRead != TextLimit {
			t.Fatalf("Truncated=%v len=%d BytesRead=%d, want truncated full limit", got.Truncated, len(got.Text), got.BytesRead)
		}
	})

	t.Run("text at limit with larger declared size stays truncated", func(t *testing.T) {
		raw := bytes.Repeat([]byte{'v'}, TextLimit)
		r := &trackingReaderAt{data: raw}
		got, err := ReadText(r, int64(len(raw)+100))
		if err != nil {
			t.Fatalf("ReadText returned error: %v", err)
		}
		if !got.Truncated || got.Text != string(raw) || got.BytesRead != TextLimit {
			t.Fatalf("Truncated=%v len=%d BytesRead=%d, want full limit marked truncated", got.Truncated, len(got.Text), got.BytesRead)
		}
		if r.maxRequestedEnd != TextLimit || r.totalRead != TextLimit {
			t.Fatalf("read past limit: requestedEnd=%d total=%d", r.maxRequestedEnd, r.totalRead)
		}
	})
}

func TestReadTextUnknownSizeProbe(t *testing.T) {
	t.Run("exactly limit has no next byte", func(t *testing.T) {
		raw := bytes.Repeat([]byte{'f'}, TextLimit)
		r := &trackingReaderAt{data: raw}
		got, err := ReadText(r, -1)
		if err != nil {
			t.Fatalf("ReadText returned error: %v", err)
		}
		if got.Truncated || got.Empty || got.Binary || got.Text != string(raw) {
			t.Fatalf("unexpected result: len=%d flags=%+v", len(got.Text), got)
		}
		if got.BytesRead != TextLimit || r.totalRead != TextLimit {
			t.Fatalf("BytesRead=%d totalRead=%d, want %d", got.BytesRead, r.totalRead, TextLimit)
		}
		if len(r.calls) == 0 {
			t.Fatal("expected reads")
		}
		last := r.calls[len(r.calls)-1]
		if last.offset != TextLimit || last.length != 1 || last.n != 0 || !errors.Is(last.err, io.EOF) {
			t.Fatalf("unexpected probe call: %+v", last)
		}
	})

	t.Run("limit plus one is truncated and probe excluded from BytesRead", func(t *testing.T) {
		raw := append(bytes.Repeat([]byte{'g'}, TextLimit), 'Z')
		r := &trackingReaderAt{data: raw}
		got, err := ReadText(r, -1)
		if err != nil {
			t.Fatalf("ReadText returned error: %v", err)
		}
		if !got.Truncated || got.Empty || got.Binary {
			t.Fatalf("unexpected flags: %+v", got)
		}
		if got.Text != string(raw[:TextLimit]) || len(got.Text) != TextLimit {
			t.Fatalf("text should exclude probe byte: len=%d", len(got.Text))
		}
		if got.BytesRead != TextLimit {
			t.Fatalf("BytesRead=%d, want %d (probe excluded)", got.BytesRead, TextLimit)
		}
		if r.totalRead != TextLimit+1 {
			t.Fatalf("totalRead=%d, want %d including one probe byte", r.totalRead, TextLimit+1)
		}
		last := r.calls[len(r.calls)-1]
		if last.offset != TextLimit || last.length != 1 || last.n != 1 || last.err != nil {
			t.Fatalf("unexpected probe call: %+v", last)
		}
	})

	t.Run("short unknown source has no probe", func(t *testing.T) {
		raw := bytes.Repeat([]byte{'h'}, 100)
		r := &trackingReaderAt{data: raw}
		got, err := ReadText(r, -1)
		if err != nil {
			t.Fatalf("ReadText returned error: %v", err)
		}
		if got.Truncated || got.Text != string(raw) || got.BytesRead != int64(len(raw)) || r.totalRead != int64(len(raw)) {
			t.Fatalf("unexpected result: %+v totalRead=%d", got, r.totalRead)
		}
	})
}

func TestReadTextPropagatesErrorsUnchanged(t *testing.T) {
	errBoom := errors.New("injected read failure")
	longText := bytes.Repeat([]byte{'a'}, TextLimit)

	tests := []struct {
		name string
		r    io.ReaderAt
		size int64
		want error
	}{
		{name: "first read", r: errReaderAt{err: errBoom}, size: 100, want: errBoom},
		{name: "second read", r: &failAtReaderAt{data: longText, failOffset: TextSniffBytes, err: errBoom}, size: TextLimit, want: errBoom},
		{name: "unknown size probe", r: &failAtReaderAt{data: longText, failOffset: TextLimit, err: errBoom}, size: -1, want: errBoom},
		{name: "unexpected eof is not clean eof", r: errReaderAt{err: io.ErrUnexpectedEOF}, size: 100, want: io.ErrUnexpectedEOF},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := ReadText(tt.r, tt.size)
			if err == nil {
				t.Fatalf("ReadText succeeded with %+v, want error %v", got, tt.want)
			}
			if !errors.Is(err, tt.want) {
				t.Fatalf("ReadText error = %v, want injected cause", err)
			}
			if err != tt.want {
				t.Fatalf("ReadText error was wrapped or replaced: %v", err)
			}
			if got != (TextResult{}) {
				t.Fatalf("ReadText result on error = %+v, want zero value", got)
			}
		})
	}

	t.Run("nil reader with positive size", func(t *testing.T) {
		if _, err := ReadText(nil, 1); err == nil {
			t.Fatal("ReadText(nil, 1) returned nil error")
		}
	})
}

func TestReadTextShortReadsAreAccumulated(t *testing.T) {
	// 兼容偏离 ReaderAt 习惯、返回短读但无错误的实现；不应丢字节或无限循环。
	raw := []byte("short-read-compatible")
	r := &chunkReaderAt{data: raw, chunk: 3}
	got, err := ReadText(r, int64(len(raw)))
	if err != nil {
		t.Fatalf("ReadText returned error: %v", err)
	}
	if got.Text != string(raw) || got.BytesRead != int64(len(raw)) || got.Truncated || got.Binary || got.Empty {
		t.Fatalf("unexpected result: %+v", got)
	}
}

type chunkReaderAt struct {
	data  []byte
	chunk int
}

func (r *chunkReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, fmt.Errorf("negative offset")
	}
	if off >= int64(len(r.data)) {
		return 0, io.EOF
	}
	if len(p) > r.chunk {
		p = p[:r.chunk]
	}
	n := copy(p, r.data[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

// A classified remote error may wrap io.EOF internally (for example
// "connection lost: EOF"). ReadText must propagate it rather than treating it
// as a clean end of file and returning truncated content.
func TestReadTextDoesNotSwallowWrappedEOF(t *testing.T) {
	wrappedEOF := fmt.Errorf("remote disconnected: %w", io.EOF)
	raw := bytes.Repeat([]byte{'a'}, TextSniffBytes+100)
	longText := bytes.Repeat([]byte{'b'}, TextLimit)

	cases := []struct {
		name string
		r    io.ReaderAt
		size int64
	}{
		{name: "first read error", r: errReaderAt{err: wrappedEOF}, size: 100},
		{name: "second read error", r: &failAtReaderAt{data: raw, failOffset: TextSniffBytes, err: wrappedEOF}, size: int64(len(raw))},
		{name: "unknown size probe error", r: &failAtReaderAt{data: longText, failOffset: TextLimit, err: wrappedEOF}, size: -1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ReadText(tc.r, tc.size)
			if err == nil {
				t.Fatalf("ReadText succeeded with %+v, want wrapped EOF error", got)
			}
			if !errors.Is(err, io.EOF) || !errors.Is(err, wrappedEOF) {
				t.Fatalf("ReadText error = %v, want wrapping %v", err, wrappedEOF)
			}
			if errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("ReadText wrapped EOF as unexpected EOF: %v", err)
			}
			if got != (TextResult{}) {
				t.Fatalf("ReadText returned partial result alongside error: %+v", got)
			}
		})
	}

	// True bare io.EOF remains a normal end of file.
	got, err := ReadText(errReaderAt{err: io.EOF}, 100)
	if err != nil || !got.Empty {
		t.Fatalf("bare io.EOF ReadText = (%+v, %v), want empty result and nil error", got, err)
	}
}

func TestReadTextTail(t *testing.T) {
	// Small file delegates to ReadText.
	small := []byte("hello world")
	got, err := ReadTextTail(&trackingReaderAt{data: small}, int64(len(small)))
	if err != nil || got.Text != "hello world" || got.Truncated || got.Binary {
		t.Fatalf("small tail = (%+v, %v)", got, err)
	}

	// Large file reads only sniff prefix and final TextLimit bytes.
	head := bytes.Repeat([]byte{'H'}, TextLimit)
	// Place a 3-byte UTF-8 rune right across the tail boundary so its trailing
	// continuation bytes must be trimmed without corrupting the first rune.
	rune3 := []byte("中")
	mid := append(bytes.Repeat([]byte{'A'}, 100), rune3[:1]...)
	tailBody := append(append([]byte(nil), rune3[1:]...), bytes.Repeat([]byte{'Z'}, TextLimit-len(rune3[1:])-4)...)
	tailBody = append(tailBody, []byte("TAIL")...)
	large := append(append(head, mid...), tailBody...)
	tr := &trackingReaderAt{data: large}
	got, err = ReadTextTail(tr, int64(len(large)))
	if err != nil {
		t.Fatalf("large ReadTextTail error: %v", err)
	}
	if !got.Truncated || got.Binary {
		t.Fatalf("large tail flags = %+v", got)
	}
	if !strings.HasSuffix(got.Text, "TAIL") {
		t.Fatalf("tail missing suffix TAIL")
	}
	if !strings.HasPrefix(got.Text, "ZZZ") {
		t.Fatalf("leading UTF-8 continuation bytes not trimmed: prefix=%q", got.Text[:min(8, len(got.Text))])
	}
	if got.BytesRead != TextLimit {
		t.Fatalf("BytesRead = %d, want %d", got.BytesRead, TextLimit)
	}

	// Binary prefix is rejected even when the tail looks like ASCII text.
	binPrefix := append([]byte{0x00, 'b', 'i', 'n'}, bytes.Repeat([]byte{'a'}, TextLimit+1000)...)
	got, err = ReadTextTail(&trackingReaderAt{data: binPrefix}, int64(len(binPrefix)))
	if err != nil || !got.Binary || got.Text != "" {
		t.Fatalf("binary tail = (%+v, %v), want binary with empty text", got, err)
	}
}

type shrinkingReaderAt struct {
	initial []byte
	shrunk  []byte
	reads   int
}

func (r *shrinkingReaderAt) ReadAt(p []byte, off int64) (int, error) {
	r.reads++
	src := r.initial
	if r.reads > 1 {
		src = r.shrunk
	}
	if off >= int64(len(src)) {
		return 0, io.EOF
	}
	n := copy(p, src[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func TestReadTextTailShrunkFile(t *testing.T) {
	t.Run("shrunk past tail start falls back to ReadText", func(t *testing.T) {
		initial := bytes.Repeat([]byte{'I'}, TextLimit+1024)
		shrunk := []byte("short-after-shrink")
		r := &shrinkingReaderAt{initial: initial, shrunk: shrunk}
		got, err := ReadTextTail(r, int64(len(initial)))
		if err != nil {
			t.Fatalf("ReadTextTail error: %v", err)
		}
		if got.Empty || got.Truncated || got.Binary || got.Text != string(shrunk) {
			t.Fatalf("shrunk tail = %+v, want full shrunk text with Empty=false Truncated=false", got)
		}
		if got.BytesRead != int64(len(shrunk)) {
			t.Fatalf("BytesRead = %d, want %d", got.BytesRead, len(shrunk))
		}
	})

	t.Run("shrunk to partial tail falls back to ReadText", func(t *testing.T) {
		initial := bytes.Repeat([]byte{'J'}, TextLimit+1024)
		shrunk := bytes.Repeat([]byte{'S'}, TextLimit/2)
		r := &shrinkingReaderAt{initial: initial, shrunk: shrunk}
		got, err := ReadTextTail(r, int64(len(initial)))
		if err != nil {
			t.Fatalf("ReadTextTail error: %v", err)
		}
		if got.Empty || got.Truncated || got.Binary || len(got.Text) != len(shrunk) {
			t.Fatalf("partial shrunk tail flags/len = (empty=%v trunc=%v bin=%v len=%d), want full %d bytes not truncated",
				got.Empty, got.Truncated, got.Binary, len(got.Text), len(shrunk))
		}
		if got.BytesRead != int64(len(shrunk)) {
			t.Fatalf("BytesRead = %d, want %d", got.BytesRead, len(shrunk))
		}
	})
}
