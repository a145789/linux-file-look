package stream

import (
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
)

const (
	// streamPrefetchChunk is the largest remote ReadAt issued by the content
	// read layer. pkg/sftp splits a read larger than its 32 KiB packet into
	// concurrent sub-requests (up to 64), so 2 MiB keeps the full 64-packet
	// window busy per round trip while staying bounded.
	streamPrefetchChunk = 2 << 20

	// streamPrefetchInitial is the first read-ahead size for a response (and
	// after every Seek). It is small enough that the first body bytes do not
	// wait for a whole chunk on a slow link, yet still issues a couple of
	// concurrent packets.
	streamPrefetchInitial = 64 << 10

	// streamPrefetchBudget bounds the total read-ahead buffers reserved by
	// concurrently active HTTP requests. Requests beyond the budget fall back
	// to the baseline-sized direct read instead of allocating more prefetch
	// memory.
	streamPrefetchBudget = 16 << 20

	// streamPrefetchFallback is the read size used when the shared prefetch
	// budget is exhausted (and the smallest step the budget allocator tries).
	streamPrefetchFallback = 32 << 10
)

// prefetchBudget is a byte budget shared by all HTTP requests served by one
// Service. It bounds the prefetch buffers held concurrently without blocking
// requests: when no allowance is available a request uses a small baseline
// read that is not counted against the prefetch budget.
type prefetchBudget struct {
	limit int64
	used  atomic.Int64
}

func newPrefetchBudget(limit int64) *prefetchBudget {
	return &prefetchBudget{limit: limit}
}

func (b *prefetchBudget) tryAcquire(n int64) bool {
	if b == nil || n <= 0 {
		return false
	}
	for {
		cur := b.used.Load()
		if cur+n > b.limit {
			return false
		}
		if b.used.CompareAndSwap(cur, cur+n) {
			return true
		}
	}
}

func (b *prefetchBudget) release(n int64) {
	if b == nil || n <= 0 {
		return
	}
	b.used.Add(-n)
}

// byteSpan is one byte range of the representation a response may read.
type byteSpan struct {
	start  int64
	length int64
}

var (
	errInvalidByteRange = errors.New("invalid byte range")
	errNoByteOverlap    = errors.New("no byte range overlap")
)

const maxResponseRanges = 200

// responseByteSpans mirrors net/http.ServeContent's Range handling for one
// request so the prefetch reader only reads bytes inside the response range.
// It returns nil when the whole representation may be read: no Range header,
// an invalid or ignored Range header (ServeContent answers 416 or falls back
// to 200 without a partial body), a Range header ignored because of If-Range,
// or ranges whose total exceeds the file size. The actual HTTP status and
// Content-Range still come from http.ServeContent.
func responseByteSpans(r *http.Request, size int64) []byteSpan {
	if size <= 0 {
		return nil
	}
	// ServeContent ignores Range when If-Range does not match. This service
	// never sets an ETag or Last-Modified (zero modtime), so any If-Range
	// header makes ServeContent serve the whole representation.
	if r.Header.Get("If-Range") != "" {
		return nil
	}
	header := r.Header.Get("Range")
	if header == "" {
		return nil
	}
	spans, err := parseByteSpans(header, size)
	if err != nil || len(spans) == 0 {
		return nil
	}
	var total int64
	for _, sp := range spans {
		total += sp.length
	}
	if total > size {
		// ServeContent ignores a Range header whose ranges add up to more
		// than the file and serves the whole representation instead.
		return nil
	}
	return spans
}

func isASCIISpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\r'
}

func trimASCIISpace(s string) string {
	for len(s) > 0 && isASCIISpace(s[0]) {
		s = s[1:]
	}
	for len(s) > 0 && isASCIISpace(s[len(s)-1]) {
		s = s[:len(s)-1]
	}
	return s
}

// parseByteSpans is a copy of net/http's Range parser semantics (RFC 7233)
// for a known representation size. It exists only to bound read-ahead; the
// response itself is still produced by http.ServeContent.
func parseByteSpans(s string, size int64) ([]byteSpan, error) {
	const prefix = "bytes="
	if !strings.HasPrefix(s, prefix) {
		return nil, errInvalidByteRange
	}
	value := s[len(prefix):]
	numRanges := strings.Count(value, ",") + 1
	if numRanges > maxResponseRanges {
		return nil, nil // ServeContent ignores headers with too many ranges
	}
	spans := make([]byteSpan, 0, numRanges)
	noOverlap := false
	for ra := range strings.SplitSeq(value, ",") {
		ra = trimASCIISpace(ra)
		if ra == "" {
			continue
		}
		start, end, ok := strings.Cut(ra, "-")
		if !ok {
			return nil, errInvalidByteRange
		}
		start, end = trimASCIISpace(start), trimASCIISpace(end)
		var sp byteSpan
		if start == "" {
			if end == "" || end[0] == '-' {
				return nil, errInvalidByteRange
			}
			i, err := strconv.ParseInt(end, 10, 64)
			if i < 0 || err != nil {
				return nil, errInvalidByteRange
			}
			if i > size {
				i = size
			}
			sp.start = size - i
			sp.length = size - sp.start
		} else {
			i, err := strconv.ParseInt(start, 10, 64)
			if err != nil || i < 0 {
				return nil, errInvalidByteRange
			}
			if i >= size {
				noOverlap = true
				continue
			}
			sp.start = i
			if end == "" {
				sp.length = size - sp.start
			} else {
				i, err := strconv.ParseInt(end, 10, 64)
				if err != nil || sp.start > i {
					return nil, errInvalidByteRange
				}
				if i >= size {
					i = size - 1
				}
				sp.length = i - sp.start + 1
			}
		}
		spans = append(spans, sp)
	}
	if noOverlap && len(spans) == 0 {
		return nil, errNoByteOverlap
	}
	return spans, nil
}

// prefetchReader is a bounded read-ahead io.ReadSeeker over one remote file.
//
// Reads are served from a single internal buffer of at most chunkSize bytes.
// When the buffer has no data at the current position, one ReadAt of up to
// chunkSize bytes (clamped to the file and to the response byte span starting
// there) refills it; ServeContent's 32 KiB copy loop then consumes the buffer
// locally. This turns many tiny sequential SFTP reads into one large ReadAt
// that pkg/sftp splits into concurrent packets, without reading the whole
// file or using background goroutines. Seek discards the buffer and resets
// the first-fill size so a range switch never serves stale prefetched bytes.
//
// prefetchReader is not safe for concurrent use; ServeContent reads/seeks it
// from a single goroutine (the handler goroutine, or the multipart writer
// goroutine for multi-range responses). release only returns the shared
// budget and may be called when a multipart writer goroutine is still
// unwinding after an aborted response.
type prefetchReader struct {
	src    io.ReaderAt
	size   int64
	spans  []byteSpan
	budget *prefetchBudget

	reserved  int // bytes acquired from budget; 0 for fallback/whole-file small reads
	chunkSize int // buffer capacity and largest ReadAt request
	initial   int // first-fill cap after construction or Seek

	pos      int64
	buf      []byte
	bufStart int64
	bufLen   int
	eof      bool
	pending  error

	initialDone bool // the first (smaller) fill after construction/Seek ran
}

func newPrefetchReader(src io.ReaderAt, size int64, spans []byteSpan, budget *prefetchBudget) *prefetchReader {
	p := &prefetchReader{src: src, size: size, spans: spans, budget: budget}
	maxLen := size
	if len(spans) > 0 {
		maxLen = 0
		for _, sp := range spans {
			if sp.length > maxLen {
				maxLen = sp.length
			}
		}
	}
	want := int64(streamPrefetchChunk)
	if maxLen < want {
		want = maxLen
	}
	if want <= 0 {
		return p
	}
	var chunk int64
	if budget != nil {
		for c := want; c >= streamPrefetchFallback; c /= 2 {
			if budget.tryAcquire(c) {
				p.reserved = int(c)
				chunk = c
				break
			}
		}
		if chunk == 0 && want < streamPrefetchFallback {
			if budget.tryAcquire(want) {
				p.reserved = int(want)
				chunk = want
			}
		}
	} else {
		chunk = want
	}
	if chunk == 0 {
		// Budget exhausted: fall back to a baseline-sized direct read that is
		// not counted as prefetch memory.
		chunk = want
		if chunk > streamPrefetchFallback {
			chunk = streamPrefetchFallback
		}
	}
	p.chunkSize = int(chunk)
	p.initial = streamPrefetchInitial
	if p.initial > p.chunkSize {
		p.initial = p.chunkSize
	}
	return p
}

// release returns the prefetch budget reservation. It is idempotent and does
// not touch the buffer, which an aborted multipart writer goroutine may still
// reference until it exits.
func (p *prefetchReader) release() {
	if p == nil {
		return
	}
	if p.budget != nil && p.reserved > 0 {
		p.budget.release(int64(p.reserved))
		p.reserved = 0
	}
}

func (p *prefetchReader) ensureBuf(need int) {
	if need <= 0 {
		return
	}
	if len(p.buf) < need {
		p.buf = make([]byte, need)
	}
}

// windowEnd returns the end of the response byte span containing pos
// (sp.start <= pos < sp.start+sp.length), or -1 when pos lies in no known span
// (only the file end bounds the read then). Ranges never truncate data: if
// ServeContent reads past a span boundary (for example because an If-Range was
// ignored), the next fill is bounded by the file size again.
//
// Matching the whole span, not only its start, keeps every continuation fill
// after the initial 64 KiB fill clamped to the end of the range being served,
// so a large single-range or multi-range response never reads ahead past its
// requested spans. When spans overlap, the smallest matching end wins: the
// currently served range still contains pos, so a fill bounded by the tightest
// span can never pass the current range's end, while a later range that starts
// inside it keeps all of its bytes (the next fill at that boundary matches the
// later span and continues).
func (p *prefetchReader) windowEnd(pos int64) int64 {
	end := int64(-1)
	for _, sp := range p.spans {
		if sp.length <= 0 || pos < sp.start || pos >= sp.start+sp.length {
			continue
		}
		if spanEnd := sp.start + sp.length; end < 0 || spanEnd < end {
			end = spanEnd
		}
	}
	return end
}

// fill issues one bounded ReadAt at the current position. It records a bare
// io.EOF as the normal end of data and keeps any other error (including a
// classified remote error wrapping io.EOF) in pending for Read to return.
func (p *prefetchReader) fill() {
	p.bufStart = p.pos
	p.bufLen = 0
	p.eof = false
	p.pending = nil
	if p.chunkSize <= 0 {
		p.eof = p.pos >= p.size
		return
	}
	limit := int64(p.chunkSize)
	if !p.initialDone && int64(p.initial) < limit {
		// The first fill after construction or Seek is deliberately smaller
		// so the first bytes do not wait for a whole chunk on a slow link.
		limit = int64(p.initial)
	}
	p.initialDone = true
	if rem := p.size - p.pos; limit > rem {
		limit = rem
	}
	if end := p.windowEnd(p.pos); end >= 0 {
		if rem := end - p.pos; limit > rem {
			limit = rem
		}
	}
	if limit <= 0 {
		if p.pos >= p.size {
			p.eof = true
			return
		}
		// A zero-length window boundary must never turn into a premature EOF.
		limit = int64(p.chunkSize)
		if rem := p.size - p.pos; limit > rem {
			limit = rem
		}
		if limit <= 0 {
			p.eof = true
			return
		}
	}
	p.ensureBuf(int(limit))
	n, err := p.src.ReadAt(p.buf[:limit], p.pos)
	if n < 0 {
		n = 0
	}
	if n > int(limit) {
		n = int(limit)
	}
	p.bufLen = n
	if err != nil {
		if err == io.EOF {
			if n < int(limit) {
				p.eof = true
			}
		} else {
			p.pending = err
		}
	}
}

func (p *prefetchReader) Read(out []byte) (int, error) {
	if len(out) == 0 {
		return 0, nil
	}
	if p.pos < 0 {
		return 0, errors.New("stream: negative read offset")
	}
	if p.pos >= p.size {
		return 0, io.EOF
	}
	if p.pos < p.bufStart || p.pos >= p.bufStart+int64(p.bufLen) {
		if p.eof && p.pos == p.bufStart+int64(p.bufLen) {
			return 0, io.EOF
		}
		p.fill()
		if p.bufLen == 0 {
			if p.pending != nil {
				err := p.pending
				p.pending = nil
				return 0, err
			}
			if p.eof || p.pos >= p.size {
				return 0, io.EOF
			}
			// No data and no error: trackedReadSeeker turns this into
			// io.ErrNoProgress so ServeContent cannot spin.
			return 0, nil
		}
	}
	off := int(p.pos - p.bufStart)
	n := copy(out, p.buf[off:p.bufLen])
	p.pos += int64(n)
	if off+n >= p.bufLen && p.pending != nil {
		err := p.pending
		p.pending = nil
		return n, err
	}
	return n, nil
}

func (p *prefetchReader) Seek(offset int64, whence int) (int64, error) {
	var next int64
	switch whence {
	case io.SeekStart:
		next = offset
	case io.SeekCurrent:
		next = p.pos + offset
	case io.SeekEnd:
		next = p.size + offset
	default:
		return 0, errors.New("stream: invalid seek whence")
	}
	if next < 0 {
		return 0, errors.New("stream: invalid seek offset")
	}
	p.pos = next
	// Discard any prefetched bytes: a new position must never see data read
	// for the old position.
	p.bufStart = 0
	p.bufLen = 0
	p.eof = false
	p.pending = nil
	p.initialDone = false
	return next, nil
}
