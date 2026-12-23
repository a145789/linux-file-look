package stream

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"linux-file-look/internal/remote"
)

func TestResponseByteSpans(t *testing.T) {
	cases := []struct {
		name    string
		header  string
		ifRange string
		size    int64
		want    []byteSpan
	}{
		{"no header", "", "", 100, nil},
		{"closed", "bytes=0-9", "", 100, []byteSpan{{0, 10}}},
		{"open ended", "bytes=10-", "", 100, []byteSpan{{10, 90}}},
		{"suffix", "bytes=-10", "", 100, []byteSpan{{90, 10}}},
		{"suffix larger", "bytes=-500", "", 100, []byteSpan{{0, 100}}},
		{"clamped end", "bytes=90-200", "", 100, []byteSpan{{90, 10}}},
		{"whitespace around values", "bytes= 1-3  ", "", 100, []byteSpan{{1, 3}}},
		{"multi", "bytes=0-1, 4-5", "", 100, []byteSpan{{0, 2}, {4, 2}}},
		{"multi with non-overlap entry", "bytes=0-1, 100-200", "", 100, []byteSpan{{0, 2}}},
		{"non-overlap only", "bytes=100-", "", 100, nil},
		{"reversed", "bytes=50-40", "", 100, nil},
		{"invalid syntax", "bytes=abc-def", "", 100, nil},
		{"sum exceeds size ignored", "bytes=0-99, 0-99", "", 100, nil},
		{"zero suffix", "bytes=-0", "", 100, []byteSpan{{100, 0}}},
		{"if-range present", "bytes=0-9", `"etag"`, 100, nil},
		{"empty file", "bytes=0-", "", 0, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodGet, "http://127.0.0.1/v/x", nil)
			if err != nil {
				t.Fatal(err)
			}
			if tc.header != "" {
				req.Header.Set("Range", tc.header)
			}
			if tc.ifRange != "" {
				req.Header.Set("If-Range", tc.ifRange)
			}
			got := responseByteSpans(req, tc.size)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("responseByteSpans(%q) = %+v, want %+v", tc.header, got, tc.want)
			}
		})
	}

	// More than the ServeContent range limit: ServeContent ignores the header
	// and serves the whole representation, so prefetch must not clamp to it.
	many := "bytes=" + strings.Repeat("0-0,", 205) + "0-0"
	req, _ := http.NewRequest(http.MethodGet, "http://127.0.0.1/v/x", nil)
	req.Header.Set("Range", many)
	if got := responseByteSpans(req, 100); got != nil {
		t.Fatalf("too-many-ranges spans = %+v, want nil (whole file)", got)
	}
}

type scriptedReadCall struct {
	off int64
	n   int
}

type scriptedReaderAt struct {
	data  []byte
	mu    sync.Mutex
	calls []scriptedReadCall
	// hook, when non-nil, fully controls the result of ReadAt.
	hook func(p []byte, off int64) (int, error)
}

func (r *scriptedReaderAt) ReadAt(p []byte, off int64) (int, error) {
	r.mu.Lock()
	r.calls = append(r.calls, scriptedReadCall{off: off, n: len(p)})
	hook := r.hook
	r.mu.Unlock()
	if hook != nil {
		return hook(p, off)
	}
	return readScriptedData(r.data, p, off)
}

func readScriptedData(data []byte, p []byte, off int64) (int, error) {
	if off >= int64(len(data)) {
		return 0, io.EOF
	}
	n := copy(p, data[off:])
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

func (r *scriptedReaderAt) snapshot() []scriptedReadCall {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]scriptedReadCall(nil), r.calls...)
}

func makePatternData(size int) []byte {
	data := make([]byte, size)
	for i := range data {
		data[i] = byte(i*31 + 7)
	}
	return data
}

func TestPrefetchReaderBoundedReadsAndSeekDiscardsBuffer(t *testing.T) {
	const size = 5 << 20
	data := makePatternData(size)
	src := &scriptedReaderAt{data: data}
	p := newPrefetchReader(src, size, nil, nil)
	defer p.release()

	if p.chunkSize != streamPrefetchChunk {
		t.Fatalf("chunkSize = %d, want %d", p.chunkSize, streamPrefetchChunk)
	}
	if p.initial != streamPrefetchInitial {
		t.Fatalf("initial = %d, want %d", p.initial, streamPrefetchInitial)
	}

	head := make([]byte, 10)
	if n, err := p.Read(head); n != 10 || err != nil || !bytes.Equal(head, data[:10]) {
		t.Fatalf("first Read = (%d,%v) %v, want 10 bytes matching prefix", n, err, head)
	}
	calls := src.snapshot()
	if len(calls) != 1 || calls[0].off != 0 || calls[0].n != streamPrefetchInitial {
		t.Fatalf("first ReadAt = %+v, want one bounded first fill at 0 len %d", calls, streamPrefetchInitial)
	}

	// Consume the rest of the first buffer without another remote read.
	rest := make([]byte, streamPrefetchInitial-10)
	if n, err := p.Read(rest); n != len(rest) || err != nil || !bytes.Equal(rest, data[10:streamPrefetchInitial]) {
		t.Fatalf("buffered Read = (%d,%v), want %d bytes", n, err, len(rest))
	}
	if got := len(src.snapshot()); got != 1 {
		t.Fatalf("ReadAt calls after draining first buffer = %d, want 1", got)
	}

	// Next read triggers the full-size bounded chunk.
	next := make([]byte, 1)
	if n, err := p.Read(next); n != 1 || err != nil || next[0] != data[streamPrefetchInitial] {
		t.Fatalf("second fill Read = (%d,%v) %v", n, err, next)
	}
	calls = src.snapshot()
	if len(calls) != 2 || calls[1].off != streamPrefetchInitial || calls[1].n != streamPrefetchChunk {
		t.Fatalf("second ReadAt = %+v, want offset %d len %d", calls, streamPrefetchInitial, streamPrefetchChunk)
	}

	// Seeking back discards the buffer: the next Read must issue a fresh
	// ReadAt instead of serving stale bytes from the previous buffer.
	if pos, err := p.Seek(0, io.SeekStart); pos != 0 || err != nil {
		t.Fatalf("Seek(0, Start) = (%d,%v)", pos, err)
	}
	again := make([]byte, 10)
	if n, err := p.Read(again); n != 10 || err != nil || !bytes.Equal(again, data[:10]) {
		t.Fatalf("Read after seek to 0 = (%d,%v) %v", n, err, again)
	}
	calls = src.snapshot()
	if len(calls) != 3 || calls[2].off != 0 || calls[2].n != streamPrefetchInitial {
		t.Fatalf("ReadAt after Seek(0) = %+v, want fresh first fill at 0", calls[2])
	}

	// Seeking to an offset inside the previously buffered range also discards.
	if pos, err := p.Seek(64<<10, io.SeekStart); pos != 64<<10 || err != nil {
		t.Fatalf("Seek(64KiB, Start) = (%d,%v)", pos, err)
	}
	mid := make([]byte, 7)
	if n, err := p.Read(mid); n != 7 || err != nil || !bytes.Equal(mid, data[64<<10:64<<10+7]) {
		t.Fatalf("Read after seek to 64KiB = (%d,%v) %v", n, err, mid)
	}
	calls = src.snapshot()
	if len(calls) != 4 || calls[3].off != 64<<10 || calls[3].n != streamPrefetchInitial {
		t.Fatalf("ReadAt after Seek(64KiB) = %+v, want fresh read at 64KiB", calls[3])
	}

	// SeekEnd and negative offsets follow io.SectionReader semantics.
	if pos, err := p.Seek(0, io.SeekEnd); pos != size || err != nil {
		t.Fatalf("Seek(0, End) = (%d,%v), want %d", pos, err, size)
	}
	if n, err := p.Read(next); n != 0 || err != io.EOF {
		t.Fatalf("Read at EOF = (%d,%v), want 0/io.EOF", n, err)
	}
	if _, err := p.Seek(-1, io.SeekStart); err == nil {
		t.Fatal("Seek(-1, Start) succeeded, want error")
	}
	if _, err := p.Seek(0, 99); err == nil {
		t.Fatal("Seek with invalid whence succeeded, want error")
	}
	if pos, err := p.Seek(-10, io.SeekEnd); pos != size-10 || err != nil {
		t.Fatalf("Seek(-10, End) = (%d,%v), want %d", pos, err, size-10)
	}
	tail := make([]byte, 20)
	n, err := p.Read(tail)
	if n != 10 || err != nil || !bytes.Equal(tail[:10], data[size-10:]) {
		t.Fatalf("tail Read = (%d,%v), want 10 bytes", n, err)
	}
	if n, err := p.Read(tail); n != 0 || err != io.EOF {
		t.Fatalf("Read past end = (%d,%v), want 0/io.EOF", n, err)
	}
	for _, c := range src.snapshot() {
		if c.n > streamPrefetchChunk {
			t.Fatalf("ReadAt requested %d bytes > chunk %d", c.n, streamPrefetchChunk)
		}
	}
}

func TestPrefetchReaderClampsToResponseSpans(t *testing.T) {
	const size = 1000
	data := makePatternData(size)
	spans := []byteSpan{{200, 100}, {0, 50}, {100, 50}, {250, 100}}
	src := &scriptedReaderAt{data: data}
	p := newPrefetchReader(src, size, spans, nil)
	defer p.release()

	if p.chunkSize != 100 {
		t.Fatalf("chunkSize = %d, want 100 (largest span)", p.chunkSize)
	}
	for _, sp := range spans {
		if _, err := p.Seek(sp.start, io.SeekStart); err != nil {
			t.Fatalf("Seek(%d): %v", sp.start, err)
		}
		got := make([]byte, sp.length)
		if n, err := io.ReadFull(p, got); int64(n) != sp.length || err != nil {
			t.Fatalf("ReadFull span %+v = (%d,%v)", sp, n, err)
		}
		if !bytes.Equal(got, data[sp.start:sp.start+sp.length]) {
			t.Fatalf("span %+v content mismatch", sp)
		}
	}
	calls := src.snapshot()
	var total int64
	for i, c := range calls {
		if !callWithinSpans(c.off, c.n, spans) {
			t.Fatalf("ReadAt #%d = %+v, want strictly within one response span", i, c)
		}
		total += int64(c.n)
	}
	var wantTotal int64
	for _, sp := range spans {
		wantTotal += sp.length
	}
	if total != wantTotal {
		t.Fatalf("total ReadAt bytes = %d, want exactly the sum of spans %d (calls=%+v)", total, wantTotal, calls)
	}

	// An unmatched position is bounded by the file end, not truncated.
	if _, err := p.Seek(500, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 10)
	if n, err := p.Read(buf); n != 10 || err != nil || !bytes.Equal(buf, data[500:510]) {
		t.Fatalf("unmatched Seek read = (%d,%v) %v", n, err, buf)
	}
	if c := src.snapshot(); len(c) != len(calls)+1 || c[len(c)-1].off != 500 || c[len(c)-1].n != 100 {
		t.Fatalf("unmatched ReadAt = %+v, want offset 500 len 100", c[len(c)-1])
	}

	// Overlapping spans: each fill stays within the tightest span containing
	// pos, and the second overlapping range still receives all its bytes.
	overlapSrc := &scriptedReaderAt{data: data}
	op := newPrefetchReader(overlapSrc, size, []byteSpan{{0, 10}, {0, 20}}, nil)
	defer op.release()
	if op.chunkSize != 20 {
		t.Fatalf("overlap chunkSize = %d, want 20", op.chunkSize)
	}
	all := make([]byte, 20)
	if n, err := io.ReadFull(op, all); n != 20 || err != nil || !bytes.Equal(all, data[:20]) {
		t.Fatalf("overlap Read = (%d,%v), want 20 correct bytes", n, err)
	}
	overlapCalls := overlapSrc.snapshot()
	if len(overlapCalls) != 2 ||
		overlapCalls[0].off != 0 || overlapCalls[0].n != 10 ||
		overlapCalls[1].off != 10 || overlapCalls[1].n != 10 {
		t.Fatalf("overlap ReadAt calls = %+v, want 10 bytes at 0 then 10 bytes at 10", overlapCalls)
	}
	for i, c := range overlapCalls {
		if !callWithinSpans(c.off, c.n, []byteSpan{{0, 10}, {0, 20}}) {
			t.Fatalf("overlap ReadAt #%d = %+v is outside the overlapping spans", i, c)
		}
	}
}

func callWithinSpans(off int64, n int, spans []byteSpan) bool {
	if n <= 0 {
		return false
	}
	for _, sp := range spans {
		if off >= sp.start && off+int64(n) <= sp.start+sp.length {
			return true
		}
	}
	return false
}

func TestWindowEndMatchesContainingSpan(t *testing.T) {
	spans := []byteSpan{
		{200, 100}, // [200,300)
		{0, 50},    // [0,50)
		{100, 50},  // [100,150)
		{250, 100}, // [250,350) overlaps [200,300)
	}
	p := &prefetchReader{spans: spans}
	cases := []struct {
		name string
		pos  int64
		want int64
	}{
		{"span start", 0, 50},
		{"inside span", 49, 50},
		{"span end is exclusive", 50, -1},
		{"gap before next span", 75, -1},
		{"third span start", 100, 150},
		{"third span inside", 149, 150},
		{"third span end", 150, -1},
		{"first long span start", 200, 300},
		{"inside first long span", 249, 300},
		{"overlap takes the tightest end", 250, 300},
		{"inside overlap only past first end", 300, 350},
		{"last overlap byte", 349, 350},
		{"past every span", 350, -1},
		{"negative offset", -1, -1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := p.windowEnd(tc.pos); got != tc.want {
				t.Fatalf("windowEnd(%d) = %d, want %d", tc.pos, got, tc.want)
			}
		})
	}

	t.Run("whole file has no span window", func(t *testing.T) {
		if got := (&prefetchReader{}).windowEnd(0); got != -1 {
			t.Fatalf("windowEnd without spans = %d, want -1", got)
		}
	})
	t.Run("zero-length span is ignored", func(t *testing.T) {
		z := &prefetchReader{spans: []byteSpan{{10, 0}, {10, 20}}}
		if got := z.windowEnd(10); got != 30 {
			t.Fatalf("windowEnd(10) with zero-length sibling = %d, want 30", got)
		}
	})
	t.Run("same start keeps the tightest span", func(t *testing.T) {
		same := &prefetchReader{spans: []byteSpan{{0, 20}, {0, 10}}}
		if got := same.windowEnd(0); got != 10 {
			t.Fatalf("windowEnd(0) with nested spans = %d, want 10", got)
		}
		if got := same.windowEnd(10); got != 20 {
			t.Fatalf("windowEnd(10) with nested spans = %d, want 20", got)
		}
	})
}

func TestPrefetchReaderLargeSpanTailStaysWithinSpan(t *testing.T) {
	const (
		size   = 8 << 20
		start  = int64(1000)
		length = int64(2_621_440) // 2.5 MiB: 64 KiB initial + 2 MiB chunk + 448 KiB remainder
	)
	data := makePatternData(size)
	src := &scriptedReaderAt{data: data}
	p := newPrefetchReader(src, size, []byteSpan{{start, length}}, nil)
	defer p.release()
	if p.chunkSize != streamPrefetchChunk {
		t.Fatalf("chunkSize = %d, want %d", p.chunkSize, streamPrefetchChunk)
	}
	if _, err := p.Seek(start, io.SeekStart); err != nil {
		t.Fatalf("Seek(%d): %v", start, err)
	}

	// Consume the range through many small reads, like ServeContent's copy loop.
	got := make([]byte, length)
	if n, err := io.ReadFull(p, got); int64(n) != length || err != nil {
		t.Fatalf("ReadFull = (%d,%v), want %d bytes", n, err, length)
	}
	if !bytes.Equal(got, data[start:start+length]) {
		t.Fatal("range content mismatch")
	}

	calls := src.snapshot()
	if len(calls) != 3 {
		t.Fatalf("ReadAt calls = %+v, want initial, chunk and remainder fills", calls)
	}
	wantLens := []int{streamPrefetchInitial, streamPrefetchChunk, int(length - streamPrefetchInitial - streamPrefetchChunk)}
	var total int64
	for i, c := range calls {
		if c.n != wantLens[i] {
			t.Fatalf("ReadAt #%d length = %d, want %d (calls=%+v)", i, c.n, wantLens[i], calls)
		}
		if c.off < start || c.off+int64(c.n) > start+length {
			t.Fatalf("ReadAt #%d = [%d,+%d] reads outside span [%d,%d)", i, c.off, c.n, start, start+length)
		}
		total += int64(c.n)
	}
	if total != length {
		t.Fatalf("total remote read = %d, want exactly span length %d (no read-ahead past the range)", total, length)
	}

	// Continuing from a seek inside the span is still bounded by its end.
	const tailStart = start + length - int64(streamPrefetchInitial) - 123
	if _, err := p.Seek(tailStart, io.SeekStart); err != nil {
		t.Fatalf("Seek(%d): %v", tailStart, err)
	}
	tail := make([]byte, start+length-tailStart)
	if n, err := io.ReadFull(p, tail); n != len(tail) || err != nil {
		t.Fatalf("tail ReadFull = (%d,%v), want %d bytes", n, err, len(tail))
	}
	if !bytes.Equal(tail, data[tailStart:start+length]) {
		t.Fatal("tail content mismatch")
	}
	after := src.snapshot()[len(calls):]
	var tailRead int64
	for i, c := range after {
		if c.off < tailStart || c.off+int64(c.n) > start+length {
			t.Fatalf("tail ReadAt #%d = [%d,+%d] reads outside [%d,%d)", i, c.off, c.n, tailStart, start+length)
		}
		tailRead += int64(c.n)
	}
	if tailRead != int64(len(tail)) {
		t.Fatalf("tail remote read = %d, want %d", tailRead, len(tail))
	}
	if len(after) != 2 || after[0].off != tailStart || after[0].n != streamPrefetchInitial || after[1].off != start+length-123 || after[1].n != 123 {
		t.Fatalf("tail ReadAt calls = %+v, want 64 KiB then the final 123-byte fill at the span end", after)
	}
}

func TestRangeTailReadAheadStaysWithinRequestedSpans(t *testing.T) {
	const size = 8 << 20

	t.Run("single range larger than initial fill", func(t *testing.T) {
		const (
			start  = int64(1000)
			length = int64(2_621_440)
		)
		fs := &fakeFS{size: size}
		env := newTestEnv(t, fs, "/videos/clip.mp4")
		resp, body := doRequest(t, env.client, http.MethodGet, env.tok.URL, map[string]string{
			"Range": fmt.Sprintf("bytes=%d-%d", start, start+length-1),
		})
		if resp.StatusCode != http.StatusPartialContent {
			t.Fatalf("status = %d, want 206", resp.StatusCode)
		}
		wantContentRange := fmt.Sprintf("bytes %d-%d/%d", start, start+length-1, size)
		wantHeader(t, resp.Header, "Content-Range", wantContentRange)
		if int64(len(body)) != length || !bytes.Equal(body, patternBytes(start, int(length))) {
			t.Fatalf("body = %d bytes, want %d bytes matching the requested range", len(body), length)
		}
		waitFor(t, 2*time.Second, "reader close", func() bool { _, closes, _ := fs.counts(); return closes == 1 })
		s := fs.readerSnaps()[0]
		if s.TotalRead != length {
			t.Fatalf("total remote read = %d, want %d (no read-ahead past range end)", s.TotalRead, length)
		}
		wantLens := []int{streamPrefetchInitial, streamPrefetchChunk, int(length - streamPrefetchInitial - streamPrefetchChunk)}
		if len(s.Lens) != len(wantLens) {
			t.Fatalf("ReadAt calls = offsets %v lens %v, want %v", s.Offsets, s.Lens, wantLens)
		}
		for i, n := range s.Lens {
			if n != wantLens[i] || s.Offsets[i] < start || s.Offsets[i]+int64(n) > start+length {
				t.Fatalf("ReadAt #%d = [%d,+%d], want %d bytes strictly inside [%d,%d)", i, s.Offsets[i], n, wantLens[i], start, start+length)
			}
		}
	})

	t.Run("multiple ranges larger than initial fill stay within spans", func(t *testing.T) {
		spans := []byteSpan{
			{3<<20 + 123, 1<<20 + 5000},
			{500, 1<<20 + 777},
		}
		header := fmt.Sprintf("bytes=%d-%d, %d-%d",
			spans[0].start, spans[0].start+spans[0].length-1,
			spans[1].start, spans[1].start+spans[1].length-1)
		fs := &fakeFS{size: size}
		env := newTestEnv(t, fs, "/videos/clip.mp4")
		resp, body := doRequest(t, env.client, http.MethodGet, env.tok.URL, map[string]string{"Range": header})
		if resp.StatusCode != http.StatusPartialContent {
			t.Fatalf("status = %d, want 206", resp.StatusCode)
		}
		mediaType, params, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
		if err != nil || mediaType != "multipart/byteranges" || params["boundary"] == "" {
			t.Fatalf("Content-Type = %q, want multipart/byteranges", resp.Header.Get("Content-Type"))
		}
		mr := multipart.NewReader(bytes.NewReader(body), params["boundary"])
		for i, sp := range spans {
			part, err := mr.NextPart()
			if err != nil {
				t.Fatalf("part %d: %v", i, err)
			}
			wantRange := fmt.Sprintf("bytes %d-%d/%d", sp.start, sp.start+sp.length-1, size)
			if got := part.Header.Get("Content-Range"); got != wantRange {
				t.Fatalf("part %d Content-Range = %q, want %q", i, got, wantRange)
			}
			got, err := io.ReadAll(part)
			if err != nil {
				t.Fatalf("read part %d: %v", i, err)
			}
			if want := patternBytes(sp.start, int(sp.length)); !bytes.Equal(got, want) {
				t.Fatalf("part %d body mismatch (%d bytes, want %d)", i, len(got), sp.length)
			}
		}
		if _, err := mr.NextPart(); !errors.Is(err, io.EOF) {
			t.Fatalf("extra multipart part or read error: %v", err)
		}
		waitFor(t, 2*time.Second, "reader close", func() bool { _, closes, _ := fs.counts(); return closes == 1 })
		s := fs.readerSnaps()[0]
		var wantTotal int64
		for _, sp := range spans {
			wantTotal += sp.length
		}
		if s.TotalRead != wantTotal {
			t.Fatalf("total remote read = %d, want exact sum of spans %d (offsets=%v lens=%v)", s.TotalRead, wantTotal, s.Offsets, s.Lens)
		}
		if len(s.Lens) <= len(spans) {
			t.Fatalf("ReadAt calls = %d, want continuation fills for spans larger than the initial fill", len(s.Lens))
		}
		for i, n := range s.Lens {
			if !callWithinSpans(s.Offsets[i], n, spans) {
				t.Fatalf("ReadAt #%d = [%d,+%d] is not contained in a single requested span", i, s.Offsets[i], n)
			}
		}
	})

	t.Run("overlapping ranges never read past the current window", func(t *testing.T) {
		const size = 16 << 20
		spans := []byteSpan{
			{0, 3<<20 + 100},
			{50 << 10, 3 << 20},
		}
		header := fmt.Sprintf("bytes=%d-%d, %d-%d",
			spans[0].start, spans[0].start+spans[0].length-1,
			spans[1].start, spans[1].start+spans[1].length-1)
		fs := &fakeFS{size: size}
		env := newTestEnv(t, fs, "/videos/clip.mp4")
		resp, body := doRequest(t, env.client, http.MethodGet, env.tok.URL, map[string]string{"Range": header})
		if resp.StatusCode != http.StatusPartialContent {
			t.Fatalf("status = %d, want 206", resp.StatusCode)
		}
		mediaType, params, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
		if err != nil || mediaType != "multipart/byteranges" || params["boundary"] == "" {
			t.Fatalf("Content-Type = %q, want multipart/byteranges", resp.Header.Get("Content-Type"))
		}
		mr := multipart.NewReader(bytes.NewReader(body), params["boundary"])
		for i, sp := range spans {
			part, err := mr.NextPart()
			if err != nil {
				t.Fatalf("part %d: %v", i, err)
			}
			got, err := io.ReadAll(part)
			if err != nil {
				t.Fatalf("read part %d: %v", i, err)
			}
			if want := patternBytes(sp.start, int(sp.length)); !bytes.Equal(got, want) {
				t.Fatalf("part %d body mismatch (%d bytes, want %d)", i, len(got), sp.length)
			}
		}
		if _, err := mr.NextPart(); !errors.Is(err, io.EOF) {
			t.Fatalf("extra multipart part or read error: %v", err)
		}
		waitFor(t, 2*time.Second, "reader close", func() bool { _, closes, _ := fs.counts(); return closes == 1 })
		s := fs.readerSnaps()[0]
		var wantTotal int64
		for _, sp := range spans {
			wantTotal += sp.length
		}
		if s.TotalRead != wantTotal {
			t.Fatalf("total remote read = %d, want exact sum of overlapping spans %d (offsets=%v lens=%v)", s.TotalRead, wantTotal, s.Offsets, s.Lens)
		}
		for i, n := range s.Lens {
			if !callWithinSpans(s.Offsets[i], n, spans) {
				t.Fatalf("ReadAt #%d = [%d,+%d] is not contained in a single requested span", i, s.Offsets[i], n)
			}
		}
	})
}

func TestPrefetchReaderErrorSemantics(t *testing.T) {
	t.Run("short read with bare EOF", func(t *testing.T) {
		data := makePatternData(100)
		src := &scriptedReaderAt{hook: func(p []byte, off int64) (int, error) {
			return readScriptedData(data, p, off)
		}}
		p := newPrefetchReader(src, 1000, nil, nil)
		defer p.release()
		buf := make([]byte, 200)
		n, err := p.Read(buf)
		if n != 100 || err != nil || !bytes.Equal(buf[:n], data) {
			t.Fatalf("Read = (%d,%v), want 100 bytes and nil (EOF on next read)", n, err)
		}
		if n, err := p.Read(buf); n != 0 || err != io.EOF {
			t.Fatalf("next Read = (%d,%v), want 0/io.EOF", n, err)
		}
	})

	t.Run("data with non-EOF error", func(t *testing.T) {
		boom := errors.New("sftp read boom")
		src := &scriptedReaderAt{hook: func(p []byte, off int64) (int, error) {
			copy(p, makePatternData(50))
			return 50, boom
		}}
		p := newPrefetchReader(src, 1000, nil, nil)
		defer p.release()
		buf := make([]byte, 100)
		n, err := p.Read(buf)
		if n != 50 || !errors.Is(err, boom) {
			t.Fatalf("Read = (%d,%v), want 50 bytes and boom", n, err)
		}
	})

	t.Run("data with wrapped EOF", func(t *testing.T) {
		wrapped := fmt.Errorf("connection lost: %w", io.EOF)
		src := &scriptedReaderAt{hook: func(p []byte, off int64) (int, error) {
			copy(p, makePatternData(50))
			return 50, wrapped
		}}
		p := newPrefetchReader(src, 1000, nil, nil)
		defer p.release()
		buf := make([]byte, 100)
		n, err := p.Read(buf)
		if n != 50 || !errors.Is(err, wrapped) || err == io.EOF {
			t.Fatalf("Read = (%d,%v), want 50 bytes and wrapped EOF (not bare EOF)", n, err)
		}
	})

	t.Run("zero progress", func(t *testing.T) {
		src := &scriptedReaderAt{hook: func(p []byte, off int64) (int, error) {
			return 0, nil
		}}
		p := newPrefetchReader(src, 1000, nil, nil)
		defer p.release()
		n, err := p.Read(make([]byte, 10))
		if n != 0 || err != nil {
			t.Fatalf("Read = (%d,%v), want 0/nil (trackedReadSeeker converts to ErrNoProgress)", n, err)
		}
	})
}

func TestPrefetchBudgetLimitsConcurrentReaders(t *testing.T) {
	const size = 5 << 20
	budget := newPrefetchBudget(3 << 20)

	r1 := newPrefetchReader(&scriptedReaderAt{data: makePatternData(size)}, size, nil, budget)
	defer r1.release()
	if r1.chunkSize != 2<<20 || r1.reserved != 2<<20 {
		t.Fatalf("r1 chunk=%d reserved=%d, want 2 MiB/2 MiB", r1.chunkSize, r1.reserved)
	}
	r2 := newPrefetchReader(&scriptedReaderAt{data: makePatternData(1)}, size, nil, budget)
	defer r2.release()
	if r2.chunkSize != 1<<20 || r2.reserved != 1<<20 {
		t.Fatalf("r2 chunk=%d reserved=%d, want 1 MiB/1 MiB (remaining budget)", r2.chunkSize, r2.reserved)
	}
	r3 := newPrefetchReader(&scriptedReaderAt{data: makePatternData(1)}, size, nil, budget)
	defer r3.release()
	if r3.chunkSize != streamPrefetchFallback || r3.reserved != 0 {
		t.Fatalf("r3 chunk=%d reserved=%d, want fallback %d with no reservation", r3.chunkSize, r3.reserved, streamPrefetchFallback)
	}
	if got := budget.used.Load(); got != 3<<20 || got > budget.limit {
		t.Fatalf("budget used = %d, want 3 MiB (limit %d)", got, budget.limit)
	}

	// Tiny ranges are clamped to the range length and accounted for when
	// budget is available; with the budget full they use the fallback path.
	rTiny := newPrefetchReader(&scriptedReaderAt{data: makePatternData(1)}, 1000, []byteSpan{{10, 100}}, budget)
	defer rTiny.release()
	if rTiny.chunkSize != 100 || rTiny.reserved != 0 {
		t.Fatalf("tiny full-budget chunk=%d reserved=%d, want 100/0", rTiny.chunkSize, rTiny.reserved)
	}
	if budget.used.Load() != 3<<20 {
		t.Fatalf("tiny fallback changed budget: %d", budget.used.Load())
	}

	// Buffers are allocated lazily and sized to the initial fill first, then
	// grown to the chosen chunk only when continuation reads cross it.
	if r1.buf != nil || r3.buf != nil {
		t.Fatal("prefetch buffer allocated before first Read")
	}
	if _, err := r1.Read(make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
	if _, err := r3.Read(make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
	if len(r1.buf) != streamPrefetchInitial || len(r3.buf) != streamPrefetchFallback {
		t.Fatalf("initial buffer sizes r1=%d r3=%d, want %d/%d", len(r1.buf), len(r3.buf), streamPrefetchInitial, streamPrefetchFallback)
	}
	if _, err := io.ReadFull(r1, make([]byte, streamPrefetchInitial)); err != nil {
		t.Fatal(err)
	}
	if len(r1.buf) != 2<<20 {
		t.Fatalf("continuation buffer size r1=%d, want %d", len(r1.buf), 2<<20)
	}

	// Releasing returns the reservation once; a later reader can use it.
	r1.release()
	r1.release()
	if got := budget.used.Load(); got != 1<<20 {
		t.Fatalf("budget after releasing r1 = %d, want 1 MiB", got)
	}
	r4 := newPrefetchReader(&scriptedReaderAt{data: makePatternData(1)}, size, nil, budget)
	defer r4.release()
	if r4.chunkSize != 2<<20 || r4.reserved != 2<<20 {
		t.Fatalf("r4 chunk=%d reserved=%d, want 2 MiB after release", r4.chunkSize, r4.reserved)
	}
	if got := budget.used.Load(); got != 3<<20 {
		t.Fatalf("budget after r4 = %d, want 3 MiB", got)
	}
	r2.release()
	r3.release()
	r4.release()
	rTiny.release()
	if got := budget.used.Load(); got != 0 {
		t.Fatalf("budget after all releases = %d, want 0", got)
	}

	// A small range with available budget is reserved at its own small size.
	rSmall := newPrefetchReader(&scriptedReaderAt{data: makePatternData(1)}, 1000, []byteSpan{{10, 100}}, budget)
	defer rSmall.release()
	if rSmall.chunkSize != 100 || rSmall.reserved != 100 {
		t.Fatalf("small range chunk=%d reserved=%d, want 100/100", rSmall.chunkSize, rSmall.reserved)
	}
	if got := budget.used.Load(); got != 100 {
		t.Fatalf("budget after small range = %d, want 100", got)
	}

	// No budget pointer (HEAD) never reserves or allocates.
	head := newPrefetchReader(&scriptedReaderAt{data: makePatternData(1)}, size, nil, nil)
	if head.chunkSize != streamPrefetchChunk || head.reserved != 0 || head.buf != nil {
		t.Fatalf("no-budget reader chunk=%d reserved=%d buf=%v", head.chunkSize, head.reserved, head.buf)
	}
}

func TestStreamPrefetchBudgetAcrossConcurrentRequests(t *testing.T) {
	const (
		size    = 64 << 20
		n       = 12
		spanLen = 4 << 20
	)
	fs := &fakeFS{size: size}
	env := newTestEnv(t, fs, "/videos/big.mp4")
	rec := &errorRecorder{}
	env.svc.SetErrorHandler(rec.handle)

	arrived := make(chan int, n)
	release := make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	defer unblock()
	fs.readHook = func(r *fakeReader, p []byte, off int64) (int, error) {
		if r.callCount() == 1 {
			arrived <- r.id
			select {
			case <-release:
			case <-r.closed:
				return 0, net.ErrClosed
			case <-r.ctx.Done():
				return 0, r.ctx.Err()
			}
		}
		return fillPattern(fs.size, off, p)
	}

	type result struct {
		idx    int
		status int
		body   []byte
		err    error
	}
	results := make(chan result, n)
	var wg sync.WaitGroup
	starts := make([]int64, n)
	for i := 0; i < n; i++ {
		starts[i] = int64(i) * spanLen
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			req, err := http.NewRequest(http.MethodGet, env.tok.URL, nil)
			if err != nil {
				results <- result{idx: i, err: err}
				return
			}
			start := starts[i]
			req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", start, start+spanLen-1))
			resp, err := env.client.Do(req)
			if err != nil {
				results <- result{idx: i, err: err}
				return
			}
			body, rerr := io.ReadAll(resp.Body)
			resp.Body.Close()
			results <- result{idx: i, status: resp.StatusCode, body: body, err: rerr}
		}(i)
	}

	for k := 0; k < n; k++ {
		select {
		case <-arrived:
		case <-time.After(5 * time.Second):
			unblock()
			wg.Wait()
			t.Fatalf("only %d/%d requests reached their first ReadAt", k, n)
		}
	}

	// 8 requests fit 2 MiB prefetch buffers in the 16 MiB budget; the other
	// 4 fall back to the baseline 32 KiB read without consuming budget.
	used := env.svc.prefetch.used.Load()
	if used <= 0 || used > streamPrefetchBudget {
		t.Fatalf("prefetch budget used while blocked = %d, want 1..%d", used, streamPrefetchBudget)
	}
	if want := int64(streamPrefetchBudget); used != want {
		t.Fatalf("prefetch budget used while blocked = %d, want %d (8 x 2 MiB)", used, want)
	}
	snaps := fs.readerSnaps()
	if len(snaps) != n {
		t.Fatalf("readers = %d, want %d", len(snaps), n)
	}
	fullChunk, fallback := 0, 0
	for _, s := range snaps {
		if len(s.Lens) == 0 {
			t.Fatalf("reader %d has no ReadAt call", s.ID)
		}
		switch s.Lens[0] {
		case streamPrefetchInitial:
			fullChunk++
		case streamPrefetchFallback:
			fallback++
		default:
			t.Fatalf("reader %d first ReadAt len = %d, want %d (budgeted) or %d (fallback)",
				s.ID, s.Lens[0], streamPrefetchInitial, streamPrefetchFallback)
		}
	}
	if fullChunk != 8 || fallback != 4 {
		t.Fatalf("first ReadAt split = %d budgeted / %d fallback, want 8/4", fullChunk, fallback)
	}

	unblock()
	wg.Wait()
	close(results)
	for res := range results {
		if res.err != nil || res.status != http.StatusPartialContent {
			t.Errorf("request %d: status=%d err=%v", res.idx, res.status, res.err)
			continue
		}
		if want := patternBytes(starts[res.idx], spanLen); !bytes.Equal(res.body, want) {
			t.Errorf("request %d body mismatch: got %d bytes want %d", res.idx, len(res.body), spanLen)
		}
	}
	waitFor(t, 2*time.Second, "all readers closed", func() bool {
		opens, closes, _ := fs.counts()
		return opens == n && closes == n
	})
	waitFor(t, 2*time.Second, "prefetch budget released", func() bool {
		return env.svc.prefetch.used.Load() == 0
	})
	if rec.count() != 0 {
		t.Fatalf("error handler called: %+v", rec.snapshot())
	}

	// Cancellation/revocation also releases the reservation promptly.
	fs2 := &fakeFS{size: 64 << 20}
	env2 := newTestEnv(t, fs2, "/videos/cancel.mp4")
	entered := make(chan struct{}, 1)
	fs2.readHook = func(r *fakeReader, p []byte, off int64) (int, error) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-r.closed
		return 0, net.ErrClosed
	}
	done := make(chan error, 1)
	go func() {
		resp, err := env2.client.Get(env2.tok.URL)
		if err != nil {
			done <- err
			return
		}
		_, rerr := io.ReadAll(resp.Body)
		resp.Body.Close()
		if rerr == nil {
			rerr = errors.New("request unexpectedly completed")
		}
		done <- rerr
	}()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("revoke test request never reached ReadAt")
	}
	if used := env2.svc.prefetch.used.Load(); used != streamPrefetchChunk {
		t.Fatalf("budget while one full-file request blocked = %d, want %d", used, streamPrefetchChunk)
	}
	env2.svc.Revoke(env2.tok.ID)
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("revoked request succeeded")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("revoked request did not abort")
	}
	waitFor(t, 2*time.Second, "budget released after revoke", func() bool {
		return env2.svc.prefetch.used.Load() == 0
	})
}

func TestMultiRangeUnsortedStaysWithinRequestedRanges(t *testing.T) {
	const size = 1000
	fs := &fakeFS{size: size}
	env := newTestEnv(t, fs, "/videos/clip.mp4")
	spans := []byteSpan{{200, 100}, {0, 50}, {100, 50}, {250, 100}}
	header := "bytes=200-299, 0-49, 100-149, 250-349"
	resp, body := doRequest(t, env.client, http.MethodGet, env.tok.URL, map[string]string{"Range": header})
	if resp.StatusCode != http.StatusPartialContent {
		t.Fatalf("status = %d, want 206", resp.StatusCode)
	}
	mediaType, params, err := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	if err != nil || mediaType != "multipart/byteranges" || params["boundary"] == "" {
		t.Fatalf("Content-Type = %q, want multipart/byteranges", resp.Header.Get("Content-Type"))
	}
	mr := multipart.NewReader(bytes.NewReader(body), params["boundary"])
	for i, sp := range spans {
		part, err := mr.NextPart()
		if err != nil {
			t.Fatalf("part %d: %v", i, err)
		}
		wantRange := fmt.Sprintf("bytes %d-%d/%d", sp.start, sp.start+sp.length-1, size)
		if got := part.Header.Get("Content-Range"); got != wantRange {
			t.Fatalf("part %d Content-Range = %q, want %q", i, got, wantRange)
		}
		got, err := io.ReadAll(part)
		if err != nil {
			t.Fatalf("read part %d: %v", i, err)
		}
		if want := patternBytes(sp.start, int(sp.length)); !bytes.Equal(got, want) {
			t.Fatalf("part %d body mismatch", i)
		}
	}
	if _, err := mr.NextPart(); !errors.Is(err, io.EOF) {
		t.Fatalf("extra multipart part or read error: %v", err)
	}
	waitFor(t, 2*time.Second, "reader close", func() bool { _, closes, _ := fs.counts(); return closes == 1 })
	s := fs.readerSnaps()[0]
	var wantTotal int64
	for _, sp := range spans {
		wantTotal += sp.length
	}
	if s.TotalRead != wantTotal {
		t.Fatalf("total remote read = %d, want sum of requested spans %d (no read-ahead outside ranges)", s.TotalRead, wantTotal)
	}
	if len(s.Lens) <= len(spans) {
		t.Fatalf("ReadAt calls = offsets %v lens %v, want continuation fills inside the overlapping spans", s.Offsets, s.Lens)
	}
	for i, n := range s.Lens {
		if !callWithinSpans(s.Offsets[i], n, spans) {
			t.Fatalf("ReadAt #%d = [%d,+%d] is outside the requested ranges (offsets=%v lens=%v)", i, s.Offsets[i], n, s.Offsets, s.Lens)
		}
	}
}

func TestIfRangeIgnoredServesWholeFile(t *testing.T) {
	const size = 1000
	fs := &fakeFS{size: size}
	env := newTestEnv(t, fs, "/videos/clip.mp4")
	resp, body := doRequest(t, env.client, http.MethodGet, env.tok.URL, map[string]string{
		"Range":    "bytes=0-9",
		"If-Range": `"some-etag"`,
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200 (If-Range ignored Range)", resp.StatusCode)
	}
	if len(body) != size || !bytes.Equal(body, patternBytes(0, size)) {
		t.Fatalf("body mismatch: got %d bytes, want full %d", len(body), size)
	}
	wantHeader(t, resp.Header, "Content-Length", "1000")
	wantNoHeader(t, resp.Header, "Content-Range")
	waitFor(t, 2*time.Second, "reader close", func() bool { _, closes, _ := fs.counts(); return closes == 1 })
	s := fs.readerSnaps()[0]
	if s.TotalRead != size || s.MaxChunk != size {
		t.Fatalf("reader = %+v, want one bounded read of full file %d", s, size)
	}
}

func TestPrefetchWrappedEOFZeroProgressAndShortReadNotify(t *testing.T) {
	t.Run("wrapped EOF is reported as remote error", func(t *testing.T) {
		const size = 300000
		fs := &fakeFS{size: size}
		wrapped := remote.Wrap(remote.KindDisconnected, "ReadAt", fmt.Errorf("ssh: connection lost: %w", io.EOF))
		fs.readHook = func(r *fakeReader, p []byte, off int64) (int, error) {
			if r.callCount() == 1 {
				return fillPattern(fs.size, off, p)
			}
			return 0, wrapped
		}
		env := newTestEnv(t, fs, "/videos/clip.mp4")
		rec := &errorRecorder{}
		env.svc.SetErrorHandler(rec.handle)
		req, _ := http.NewRequest(http.MethodGet, env.tok.URL, nil)
		resp, err := env.client.Do(req)
		if err != nil {
			t.Fatalf("Do: %v", err)
		}
		got, readErr := io.ReadAll(resp.Body)
		resp.Body.Close()
		if readErr == nil || len(got) >= size {
			t.Fatalf("wrapped EOF response read=%d err=%v, want truncated error", len(got), readErr)
		}
		if !bytes.Equal(got, patternBytes(0, len(got))) {
			t.Fatal("received prefix mismatch")
		}
		waitFor(t, 2*time.Second, "notification", func() bool { return rec.count() == 1 })
		call := rec.snapshot()[0]
		if !remote.IsDisconnect(call.err) {
			t.Errorf("notified error %v lost disconnect classification", call.err)
		}
		if !errors.Is(call.err, io.EOF) {
			t.Errorf("notified error %v does not wrap the original EOF cause", call.err)
		}
		if errors.Is(call.err, io.ErrUnexpectedEOF) {
			t.Errorf("wrapped EOF was converted to io.ErrUnexpectedEOF: %v", call.err)
		}
		waitFor(t, 2*time.Second, "reader close", func() bool { _, closes, _ := fs.counts(); return closes == 1 })
	})

	t.Run("zero progress aborts with ErrNoProgress", func(t *testing.T) {
		const size = 300000
		fs := &fakeFS{size: size}
		fs.readHook = func(r *fakeReader, p []byte, off int64) (int, error) {
			if r.callCount() == 1 {
				return fillPattern(fs.size, off, p)
			}
			return 0, nil
		}
		env := newTestEnv(t, fs, "/videos/clip.mp4")
		rec := &errorRecorder{}
		env.svc.SetErrorHandler(rec.handle)
		req, _ := http.NewRequest(http.MethodGet, env.tok.URL, nil)
		resp, err := env.client.Do(req)
		if err != nil {
			t.Fatalf("Do: %v", err)
		}
		_, readErr := io.ReadAll(resp.Body)
		resp.Body.Close()
		if readErr == nil {
			t.Fatal("zero-progress response completed cleanly")
		}
		waitFor(t, 2*time.Second, "notification", func() bool { return rec.count() == 1 })
		if call := rec.snapshot()[0]; !errors.Is(call.err, io.ErrNoProgress) {
			t.Errorf("notified error = %v, want wrapping io.ErrNoProgress", call.err)
		}
		waitFor(t, 2*time.Second, "reader close", func() bool { _, closes, _ := fs.counts(); return closes == 1 })
	})

	t.Run("short read with bare EOF is unexpected EOF", func(t *testing.T) {
		const size = 300000
		fs := &fakeFS{size: size}
		fs.readHook = func(r *fakeReader, p []byte, off int64) (int, error) {
			if r.callCount() == 1 {
				return fillPattern(fs.size, off, p)
			}
			n := copy(p, patternBytes(off, 5000))
			return n, io.EOF
		}
		env := newTestEnv(t, fs, "/videos/clip.mp4")
		rec := &errorRecorder{}
		env.svc.SetErrorHandler(rec.handle)
		req, _ := http.NewRequest(http.MethodGet, env.tok.URL, nil)
		resp, err := env.client.Do(req)
		if err != nil {
			t.Fatalf("Do: %v", err)
		}
		got, readErr := io.ReadAll(resp.Body)
		resp.Body.Close()
		if readErr == nil || len(got) != streamPrefetchInitial+5000 {
			t.Fatalf("short read response = %d bytes err=%v, want %d bytes and error", len(got), readErr, streamPrefetchInitial+5000)
		}
		if !bytes.Equal(got, patternBytes(0, len(got))) {
			t.Fatal("short-read prefix mismatch")
		}
		waitFor(t, 2*time.Second, "notification", func() bool { return rec.count() == 1 })
		if call := rec.snapshot()[0]; !errors.Is(call.err, io.ErrUnexpectedEOF) {
			t.Errorf("notified error = %v, want wrapping io.ErrUnexpectedEOF", call.err)
		}
		waitFor(t, 2*time.Second, "reader close", func() bool { _, closes, _ := fs.counts(); return closes == 1 })
	})

	t.Run("data with wrapped EOF is reported as remote error", func(t *testing.T) {
		const size = 300000
		fs := &fakeFS{size: size}
		wrapped := remote.Wrap(remote.KindDisconnected, "ReadAt", fmt.Errorf("lost: %w", io.EOF))
		fs.readHook = func(r *fakeReader, p []byte, off int64) (int, error) {
			if r.callCount() == 1 {
				return fillPattern(fs.size, off, p)
			}
			n := copy(p, patternBytes(off, 5000))
			return n, wrapped
		}
		env := newTestEnv(t, fs, "/videos/clip.mp4")
		rec := &errorRecorder{}
		env.svc.SetErrorHandler(rec.handle)
		req, _ := http.NewRequest(http.MethodGet, env.tok.URL, nil)
		resp, err := env.client.Do(req)
		if err != nil {
			t.Fatalf("Do: %v", err)
		}
		got, readErr := io.ReadAll(resp.Body)
		resp.Body.Close()
		if readErr == nil || len(got) != streamPrefetchInitial+5000 {
			t.Fatalf("wrapped EOF data response = %d bytes err=%v, want %d bytes and error", len(got), readErr, streamPrefetchInitial+5000)
		}
		waitFor(t, 2*time.Second, "notification", func() bool { return rec.count() == 1 })
		call := rec.snapshot()[0]
		if !remote.IsDisconnect(call.err) {
			t.Errorf("notified error %v lost disconnect classification", call.err)
		}
		if errors.Is(call.err, io.ErrUnexpectedEOF) {
			t.Errorf("wrapped EOF with data was converted to io.ErrUnexpectedEOF: %v", call.err)
		}
		waitFor(t, 2*time.Second, "reader close", func() bool { _, closes, _ := fs.counts(); return closes == 1 })
	})
}

func TestHEADDoesNotReservePrefetchBudget(t *testing.T) {
	fs := &fakeFS{size: 64 << 20}
	env := newTestEnv(t, fs, "/videos/big.mp4")
	resp, body := doRequest(t, env.client, http.MethodHead, env.tok.URL, nil)
	if resp.StatusCode != http.StatusOK || len(body) != 0 {
		t.Fatalf("HEAD = %d/%d bytes", resp.StatusCode, len(body))
	}
	waitFor(t, 2*time.Second, "HEAD reader close", func() bool { _, closes, _ := fs.counts(); return closes == 1 })
	if used := env.svc.prefetch.used.Load(); used != 0 {
		t.Fatalf("HEAD left prefetch budget used = %d, want 0", used)
	}
	if s := fs.readerSnaps()[0]; s.ReadCalls != 0 {
		t.Fatalf("HEAD performed %d reads", s.ReadCalls)
	}
}
