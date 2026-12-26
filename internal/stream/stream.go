// Package stream implements the local loopback HTTP server that exposes
// previewed video files to native media players.
//
// The service listens on 127.0.0.1 with an OS-assigned port only. Each
// activation registers one unguessable URL-safe token that maps to a remote
// file (never the remote path in the URL). Multiple tokens may be active at
// the same time and are revoked independently by token ID; RevokeAll and Close
// revoke every registered token. Every HTTP request opens its own independent
// read-only remote handle and serves bytes from it with HTTP Range semantics,
// without buffering the whole file or writing temporary copies to disk.
//
// Token secrecy rests on 192 bits of crypto/rand entropy per ID plus the
// 127.0.0.1-only listener; token lookup through a Go map is not constant-time
// (see sameToken).
package stream

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"mime"
	"net"
	"net/http"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"linux-file-look/internal/remote"
)

const (
	// tokenRandomBytes is the amount of crypto/rand entropy per token.
	// 24 bytes (192 bits) encode to 32 URL-safe characters without padding.
	tokenRandomBytes = 24

	// routePrefix is the only URL path shape served by the stream service.
	routePrefix = "/v/"

	// readHeaderTimeout protects the loopback listener from slow/stalled
	// clients without limiting how long a video response may stream.
	readHeaderTimeout = 10 * time.Second
)

// ErrClosed is returned by Activate after the service has been closed.
var ErrClosed = errors.New("stream: service closed")

// Token is the credential for one active video stream. The URL is loopback
// only and contains the random ID; it never contains the remote path.
type Token struct {
	ID  string
	URL string
}

// ErrorHandler is notified when opening or reading the remote file fails for
// a reason other than client cancellation or token revocation. tokenID is the
// token whose request failed so callers can ignore stale tokens.
type ErrorHandler func(tokenID string, err error)

// Service is a loopback-only HTTP Range server for concurrently active,
// independently revocable stream tokens. It is safe for concurrent use.
type Service struct {
	ln  net.Listener
	srv *http.Server

	addr    string
	baseURL string // written in New and by same-package tests before use; guarded by mu
	handler http.Handler

	ctx    context.Context
	cancel context.CancelFunc
	done   chan struct{}
	// serveErr is written by the Serve goroutine before done is closed.
	serveErr error

	mu         sync.RWMutex
	active     map[string]*activeToken // guarded by mu
	errHandler ErrorHandler
	closed     bool

	// prefetch bounds read-ahead buffers held by concurrent requests.
	prefetch *prefetchBudget
	// cache holds short-term, session-scoped media blocks for fast seeking.
	cache *streamCache

	closeOnce sync.Once
	closeErr  error
}

type activeToken struct {
	id       string
	fs       remote.FS
	path     string
	size     int64
	cacheKey string
	ctx      context.Context
	cancel   context.CancelFunc
}

// New starts a loopback-only HTTP server on 127.0.0.1 with an OS-assigned
// port. The returned Service must be closed with Close when no longer needed.
func New() (*Service, error) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, fmt.Errorf("stream: listen on loopback: %w", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	s := &Service{
		ln:       ln,
		addr:     ln.Addr().String(),
		active:   make(map[string]*activeToken),
		ctx:      ctx,
		cancel:   cancel,
		done:     make(chan struct{}),
		prefetch: newPrefetchBudget(streamPrefetchBudget),
		cache:    newStreamCache(),
	}
	s.baseURL = "http://" + s.addr
	s.handler = http.HandlerFunc(s.serveHTTP)
	s.srv = &http.Server{
		Handler:           s.handler,
		ReadHeaderTimeout: readHeaderTimeout,
	}
	go func() {
		s.serveErr = s.srv.Serve(s.ln)
		close(s.done)
	}()
	return s, nil
}

// Handler returns the HTTP handler used by the service. It is exposed so
// tests (and embedders) can mount it on an httptest.Server or another server.
func (s *Service) Handler() http.Handler { return s.handler }

// Addr returns the loopback listen address (127.0.0.1:<port>).
func (s *Service) Addr() string { return s.addr }

// BaseURL returns the loopback base URL (http://127.0.0.1:<port>).
func (s *Service) BaseURL() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.baseURL
}

// SetErrorHandler installs (or clears, with nil) the callback invoked when a
// request fails to open or read the remote file for a reason other than client
// cancellation or token revocation. It is safe to call concurrently.
func (s *Service) SetErrorHandler(fn ErrorHandler) {
	s.mu.Lock()
	s.errHandler = fn
	s.mu.Unlock()
}

// Activate validates fs/path/size and registers fs/path/size as a new,
// independently revocable stream without caching. It does not affect any
// token that is already active. The returned Token carries a fresh random
// URL-safe ID and its loopback URL of the form http://127.0.0.1:<port>/v/<token>.
//
// Invalid arguments (a nil FS or a negative size) are rejected without
// revoking or changing existing tokens. A zero size is valid. After Close,
// Activate returns ErrClosed and registers nothing.
func (s *Service) Activate(fs remote.FS, remotePath string, size int64) (Token, error) {
	return s.ActivateCached(fs, remotePath, size, "")
}

// ActivateCached behaves like Activate, and when cacheKey is non-empty enables
// the bounded short-term block cache for GET requests on this token so repeated
// seeks serve cached ranges without remote reads. An empty cacheKey disables
// caching (identical to Activate).
func (s *Service) ActivateCached(fs remote.FS, remotePath string, size int64, cacheKey string) (Token, error) {
	s.mu.RLock()
	closed := s.closed
	s.mu.RUnlock()
	if closed {
		return Token{}, ErrClosed
	}
	if size < 0 {
		return Token{}, fmt.Errorf("stream: invalid file size %d", size)
	}
	if fs == nil {
		return Token{}, errors.New("stream: nil remote fs")
	}

	for {
		var raw [tokenRandomBytes]byte
		if _, err := rand.Read(raw[:]); err != nil {
			return Token{}, fmt.Errorf("stream: generate token: %w", err)
		}
		id := base64.RawURLEncoding.EncodeToString(raw[:])

		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			return Token{}, ErrClosed
		}
		if s.active == nil {
			s.active = make(map[string]*activeToken)
		}
		if _, exists := s.active[id]; exists {
			// Never overwrite a live stream if the random source repeats an ID.
			s.mu.Unlock()
			continue
		}
		tokCtx, cancel := context.WithCancel(s.ctx)
		tok := &activeToken{
			id:       id,
			fs:       fs,
			path:     remotePath,
			size:     size,
			cacheKey: cacheKey,
			ctx:      tokCtx,
			cancel:   cancel,
		}
		s.active[id] = tok
		base := strings.TrimRight(s.baseURL, "/")
		s.mu.Unlock()

		return Token{ID: id, URL: base + routePrefix + id}, nil
	}
}

// ClearCache deletes all short-term cached media blocks and temp files without
// closing the service or revoking active tokens.
func (s *Service) ClearCache() {
	if s == nil || s.cache == nil {
		return
	}
	s.cache.clear()
}

// Revoke cancels and forgets the active token whose ID matches tokenID. Other
// active tokens are unaffected, and a non-matching or already-revoked ID is a
// no-op.
//
// The s.active map probe is not constant-time; the sameToken comparison only
// double-checks the entry the map returned and is not a timing defense. What
// keeps tokens safe is their 192-bit crypto/rand entropy together with the
// 127.0.0.1 loopback-only listener, not a constant-time lookup.
func (s *Service) Revoke(tokenID string) {
	s.mu.Lock()
	tok := s.active[tokenID]
	if tok != nil && sameToken(tok.id, tokenID) {
		delete(s.active, tok.id)
	} else {
		tok = nil
	}
	s.mu.Unlock()
	if tok != nil {
		tok.cancel()
	}
}

// drainActiveLocked removes and returns every active token. The caller holds
// s.mu and cancels the returned tokens after releasing it.
func (s *Service) drainActiveLocked() []*activeToken {
	if len(s.active) == 0 {
		return nil
	}
	old := make([]*activeToken, 0, len(s.active))
	for _, tok := range s.active {
		old = append(old, tok)
	}
	clear(s.active)
	return old
}

// RevokeAll cancels and forgets every active token. It is safe to call
// repeatedly and concurrently with Activate.
func (s *Service) RevokeAll() {
	s.mu.Lock()
	old := s.drainActiveLocked()
	s.mu.Unlock()
	for _, tok := range old {
		tok.cancel()
	}
}

// Close revokes all active tokens, cancels the token and service contexts,
// closes the HTTP server and listener, and waits for Serve to exit. It is
// idempotent and returns the same result on repeated calls.
func (s *Service) Close() error {
	s.closeOnce.Do(func() {
		s.mu.Lock()
		s.closed = true
		old := s.drainActiveLocked()
		s.mu.Unlock()
		for _, tok := range old {
			tok.cancel()
		}
		s.cancel()

		srvErr := s.srv.Close()
		// Close the listener directly as well: if Close races ahead of
		// Serve registering the listener, Server.Close would not see it yet.
		lnErr := s.ln.Close()
		<-s.done
		if s.cache != nil {
			s.cache.close()
		}

		switch {
		case srvErr != nil && !errors.Is(srvErr, net.ErrClosed):
			s.closeErr = fmt.Errorf("stream: close http server: %w", srvErr)
		case lnErr != nil && !errors.Is(lnErr, net.ErrClosed):
			s.closeErr = fmt.Errorf("stream: close listener: %w", lnErr)
		case s.serveErr != nil && !errors.Is(s.serveErr, http.ErrServerClosed) && !errors.Is(s.serveErr, net.ErrClosed):
			s.closeErr = fmt.Errorf("stream: serve: %w", s.serveErr)
		}
	})
	return s.closeErr
}

// sameToken compares two already-located token IDs in constant time. It does
// not make the surrounding map lookup constant-time: Revoke and lookup find
// the candidate through s.active first. Token security therefore depends on
// ≥192-bit random IDs and the 127.0.0.1-only listener, not on this compare.
func sameToken(a, b string) bool {
	if len(a) != len(b) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func (s *Service) notifyError(tokenID string, err error) {
	s.mu.RLock()
	fn := s.errHandler
	s.mu.RUnlock()
	if fn != nil {
		fn(tokenID, err)
	}
}

// lookup resolves a strict "/v/<token>" request path to its registered token.
// The map probe is not constant-time (see sameToken): the unguessable 192-bit
// random IDs on a loopback-only listener are the actual boundary here.
func (s *Service) lookup(requestPath string) (*activeToken, bool) {
	if !strings.HasPrefix(requestPath, routePrefix) {
		return nil, false
	}
	id := requestPath[len(routePrefix):]
	if id == "" || strings.Contains(id, "/") {
		return nil, false
	}
	s.mu.RLock()
	tok := s.active[id]
	s.mu.RUnlock()
	if tok == nil || !sameToken(tok.id, id) {
		return nil, false
	}
	return tok, true
}

func (s *Service) serveHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		writeTextError(w, r, http.StatusMethodNotAllowed, "method not allowed", "Allow", "GET, HEAD")
		return
	}

	tok, ok := s.lookup(r.URL.Path)
	if !ok {
		writeTextError(w, r, http.StatusNotFound, "not found")
		return
	}
	if tok.ctx.Err() != nil {
		writeTextError(w, r, http.StatusNotFound, "not found")
		return
	}

	// net/http.ServeContent ignores Range on an empty representation and, for
	// some suffix forms, would emit a zero-byte 206 with an invalid
	// Content-Range. Keep the v0.1 contract: no byte of an empty file can
	// satisfy a Range request.
	if len(r.Header.Values("Range")) != 0 && tok.size == 0 {
		writeTextError(w, r, http.StatusRequestedRangeNotSatisfiable,
			"requested range not satisfiable",
			"Content-Range", "bytes */"+strconv.FormatInt(tok.size, 10))
		return
	}

	// Merge request cancellation (client gone) with this token's cancellation
	// (revoked or service closed). Open and every ReadAt only see this token's
	// lifetime; other tokens have independent contexts.
	ctx, cancel := mergeContext(r.Context(), tok.ctx)
	defer cancel()

	spans := responseByteSpans(r, tok.size)
	var src io.ReaderAt
	var closeReader func()
	var cleanupReader func()
	var cacheEntry *cachedMedia
	if tok.cacheKey != "" && tok.size > 0 && r.Method == http.MethodGet && s.cache != nil {
		cacheEntry = s.cache.acquire(tok.cacheKey, tok.size)
	}
	if cacheEntry != nil {
		var firstBlock uint32
		if len(spans) > 0 && spans[0].start > 0 {
			firstBlock = uint32(spans[0].start / cacheBlockSize)
		}
		var initialRemote remote.Reader
		if !cacheEntry.hasBlock(firstBlock) {
			var err error
			initialRemote, err = tok.fs.Open(ctx, tok.path)
			if err != nil {
				s.cache.release(cacheEntry)
				if r.Context().Err() != nil {
					return
				}
				if tok.ctx.Err() != nil {
					writeTextError(w, r, http.StatusNotFound, "not found")
					return
				}
				s.notifyError(tok.id, fmt.Errorf("stream: open %q: %w", tok.path, err))
				writeTextError(w, r, http.StatusBadGateway, "bad gateway")
				return
			}
		}
		cr := &cachedReaderAt{
			entry:    cacheEntry,
			fileSize: tok.size,
			ctx:      ctx,
			remote:   initialRemote,
			openRemote: func() (remote.Reader, error) {
				return tok.fs.Open(ctx, tok.path)
			},
		}
		var closeOnce sync.Once
		closeReader = func() {
			closeOnce.Do(func() { cr.closeRemote() })
		}
		cleanupReader = func() {
			_ = cr.Close()
		}
		src = cr
	} else {
		reader, err := tok.fs.Open(ctx, tok.path)
		if err != nil {
			if r.Context().Err() != nil {
				return
			}
			if tok.ctx.Err() != nil {
				writeTextError(w, r, http.StatusNotFound, "not found")
				return
			}
			s.notifyError(tok.id, fmt.Errorf("stream: open %q: %w", tok.path, err))
			writeTextError(w, r, http.StatusBadGateway, "bad gateway")
			return
		}
		var closeOnce sync.Once
		closeReader = func() {
			closeOnce.Do(func() { _ = reader.Close() })
		}
		cleanupReader = closeReader
		src = reader
	}
	defer cleanupReader()
	// Closing the handle on cancellation unblocks remote ReadAt calls even if
	// the remote implementation does not observe ctx promptly.
	stopClose := context.AfterFunc(ctx, closeReader)
	defer stopClose()

	// Open may have raced with this token's revocation or a client disconnect.
	if r.Context().Err() != nil {
		return
	}
	if tok.ctx.Err() != nil {
		writeTextError(w, r, http.StatusNotFound, "not found")
		return
	}

	// Now that bytes are about to be streamed, make a blocked response write
	// abortable too. The deadline is armed only after Open succeeds so a token
	// revoked during Open can still write its 404 response. Response writers
	// that cannot set deadlines simply ignore this best-effort hook; the remote
	// handle is still closed by stopClose above.
	stopWriteWatch := watchWriteCancellation(w, ctx)
	defer stopWriteWatch()

	h := w.Header()
	h.Set("Content-Type", ContentTypeFor(tok.path))
	h.Set("Cache-Control", "no-store")

	// ServeContent owns HTTP Range parsing, 200/206/416 responses, HEAD and
	// conditional requests. The prefetch reader bounds remote read-ahead to
	// the current response/file range and the request's prefetch budget; the
	// wrapper records remote read failures and the number of response-body
	// bytes because ServeContent does not return a body-copy error, and it
	// deliberately hides the underlying ReaderFrom.
	var budget *prefetchBudget
	if r.Method == http.MethodGet {
		budget = s.prefetch
	}
	contentReader := newPrefetchReader(src, tok.size, spans, budget)
	defer contentReader.release()
	content := &trackedReadSeeker{ReadSeeker: contentReader}
	out := &streamResponseWriter{ResponseWriter: w, head: r.Method == http.MethodHead}
	http.ServeContent(out, r, tok.path, time.Time{}, content)

	// A failed client write (for example a canceled request) is not a remote
	// failure. Tests call Handler directly, where the client may not have
	// consumed any body at all, while a real client cancel usually surfaces as
	// a write error here and/or request-context cancellation below.
	if out.writeErr != nil {
		cancel()
		closeReader()
		panic(http.ErrAbortHandler)
	}

	readErr := content.firstError()
	if readErr == nil && r.Method == http.MethodGet &&
		(out.status == http.StatusOK || out.status == http.StatusPartialContent) {
		if want, ok := responseContentLength(out.Header()); ok && out.written < want {
			// The remote handle reported EOF before the advertised body ended.
			readErr = io.ErrUnexpectedEOF
		}
	}
	if readErr == nil {
		return
	}

	// Headers are already on the wire. Cancel request work, close the remote
	// handle, report a genuine remote failure, then abort the response so the
	// client cannot mistake a truncated body for a complete one.
	cancel()
	closeReader()
	if r.Context().Err() == nil && tok.ctx.Err() == nil {
		s.notifyError(tok.id, fmt.Errorf("stream: read %q: %w", tok.path, readErr))
	}
	panic(http.ErrAbortHandler)
}

// watchWriteCancellation expires the response's write deadline when ctx is
// canceled, unblocking a Write that is stalled on a slow client. stop waits for
// an already-started callback so ResponseController is never used after the
// handler returns.
func watchWriteCancellation(w http.ResponseWriter, ctx context.Context) (stop func()) {
	rc := http.NewResponseController(w)
	done := make(chan struct{})
	stopAsync := context.AfterFunc(ctx, func() {
		defer close(done)
		_ = rc.SetWriteDeadline(time.Now())
	})
	return func() {
		if !stopAsync() {
			<-done
		}
	}
}

// trackedReadSeeker records the first non-EOF error from the remote reader and
// turns a non-progressing Read into an error so ServeContent's copy cannot spin.
type trackedReadSeeker struct {
	io.ReadSeeker

	mu  sync.Mutex
	err error
}

func (r *trackedReadSeeker) Read(p []byte) (int, error) {
	n, err := r.ReadSeeker.Read(p)
	if err == nil && n == 0 && len(p) > 0 {
		err = io.ErrNoProgress
	}
	// Only a bare io.EOF is the normal end of the representation. A
	// classified remote error can wrap io.EOF (for example a lost
	// connection); record it so the handler reports the real failure instead
	// of turning it into a generic unexpected-EOF truncation.
	if err != nil && err != io.EOF {
		r.mu.Lock()
		if r.err == nil {
			r.err = err
		}
		r.mu.Unlock()
	}
	return n, err
}

func (r *trackedReadSeeker) firstError() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.err
}

// streamResponseWriter hides ReaderFrom from ServeContent's io.CopyN, counts
// body bytes, records client-side write errors and exposes ResponseController
// unwrapping for the underlying HTTP server.
type streamResponseWriter struct {
	http.ResponseWriter
	head     bool
	status   int
	written  int64
	writeErr error
}

func (w *streamResponseWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }

func (w *streamResponseWriter) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
	w.ResponseWriter.WriteHeader(status)
}

func (w *streamResponseWriter) Write(p []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	if w.head {
		return len(p), nil
	}
	n, err := w.ResponseWriter.Write(p)
	w.written += int64(n)
	if err == nil && n != len(p) {
		err = io.ErrShortWrite
	}
	if err != nil && w.writeErr == nil {
		w.writeErr = err
	}
	return n, err
}

func responseContentLength(h http.Header) (int64, bool) {
	text := h.Get("Content-Length")
	if text == "" {
		return 0, false
	}
	n, err := strconv.ParseInt(text, 10, 64)
	return n, err == nil && n >= 0
}

// mergeContext returns a context canceled when either parent is canceled. The
// returned stop function releases the AfterFunc registration and cancels the
// merged context.
func mergeContext(reqCtx, tokenCtx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(reqCtx)
	stop := context.AfterFunc(tokenCtx, cancel)
	return ctx, func() {
		stop()
		cancel()
	}
}

// writeTextError writes a small plain-text error response. GET and HEAD get
// identical status and headers; only GET carries the message body.
func writeTextError(w http.ResponseWriter, r *http.Request, status int, msg string, headerPairs ...string) {
	body := msg + "\n"
	h := w.Header()
	h.Set("Content-Type", "text/plain; charset=utf-8")
	h.Set("Cache-Control", "no-store")
	h.Set("Content-Length", strconv.Itoa(len(body)))
	for i := 0; i+1 < len(headerPairs); i += 2 {
		h.Set(headerPairs[i], headerPairs[i+1])
	}
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		_, _ = io.WriteString(w, body)
	}
}

// ContentTypeFor maps a remote file name to the Content-Type used when
// streaming it. Common video extensions are mapped explicitly; everything
// else falls back to mime.TypeByExtension or application/octet-stream.
func ContentTypeFor(name string) string {
	ext := strings.ToLower(path.Ext(name))
	switch ext {
	case ".mp4", ".m4v":
		return "video/mp4"
	case ".mov":
		return "video/quicktime"
	case ".webm":
		return "video/webm"
	case ".mkv":
		return "video/x-matroska"
	case ".avi":
		return "video/x-msvideo"
	case ".ts", ".m2ts":
		return "video/mp2t"
	case ".mp3":
		return "audio/mpeg"
	case ".wav":
		return "audio/wav"
	case ".m4a", ".m4b":
		return "audio/mp4"
	case ".aac":
		return "audio/aac"
	case ".flac":
		return "audio/flac"
	case ".ogg":
		return "audio/ogg"
	case ".opus":
		return "audio/opus"
	case ".wma":
		return "audio/x-ms-wma"
	case ".aif", ".aiff":
		return "audio/aiff"
	case ".mka":
		return "audio/x-matroska"
	}
	if ext != "" {
		if ct := mime.TypeByExtension(ext); ct != "" {
			return ct
		}
	}
	return "application/octet-stream"
}
