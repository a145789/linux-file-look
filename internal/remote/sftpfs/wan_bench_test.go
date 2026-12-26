package sftpfs_test

// WAN-injection benchmarks for the SFTP read paths (download and video
// streaming). They are benchmarks, not part of the default test run: invoke
// them explicitly with -bench and -benchtime=1x, for example:
//
//	go test ./internal/remote/sftpfs -run '^$' -bench 'BenchmarkWANMatrix' -benchtime=1x -v
//
// The matrix dimensions can be narrowed with environment variables:
//
//	LFL_WAN_OPS    comma list: download,stream,upload (default "download,stream")
//	LFL_WAN_RTTS   comma list of RTT milliseconds    (default "50,100,200")
//	LFL_WAN_RATES  comma list of Mbps per direction  (default "20,50,100")
//	LFL_WAN_SIZE   bytes, accepts KiB/MiB suffix     (default "4MiB")
//
// The proxy adds one-way propagation delay of RTT/2 and a per-direction
// token-bucket bandwidth cap; its packet ring is preallocated before each
// measurement so heap deltas mostly reflect the client transfer path.

import (
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pkg/sftp"

	"linux-file-look/internal/app"
	"linux-file-look/internal/remote/sftpfs"
	"linux-file-look/internal/stream"
)

// ---------------------------------------------------------------------------
// WAN proxy
// ---------------------------------------------------------------------------

const (
	wanChunkSize  = 32 << 10
	wanRingChunks = 256 // 8 MiB ring per direction, preallocated
)

type wanPacket struct {
	buf     []byte
	n       int
	arrival time.Time
}

type wanPump struct {
	src, dst net.Conn
	oneWay   time.Duration
	rate     float64 // bytes per second, 0 means unlimited
	free     chan []byte
	queue    chan wanPacket
	done     chan struct{}
	once     sync.Once
}

func newWANPump(src, dst net.Conn, oneWay time.Duration, rate float64) *wanPump {
	p := &wanPump{
		src:    src,
		dst:    dst,
		oneWay: oneWay,
		rate:   rate,
		free:   make(chan []byte, wanRingChunks),
		queue:  make(chan wanPacket, wanRingChunks),
		done:   make(chan struct{}),
	}
	// Preallocate the ring once, before measurements start.
	for i := 0; i < wanRingChunks; i++ {
		p.free <- make([]byte, wanChunkSize)
	}
	go p.readLoop()
	go p.writeLoop()
	return p
}

func (p *wanPump) stop() {
	p.once.Do(func() { close(p.done) })
}

func (p *wanPump) readLoop() {
	defer p.stop()
	for {
		var buf []byte
		select {
		case buf = <-p.free:
		case <-p.done:
			return
		}
		n, err := p.src.Read(buf)
		if n > 0 {
			select {
			case p.queue <- wanPacket{buf: buf, n: n, arrival: time.Now()}:
			case <-p.done:
				select {
				case p.free <- buf:
				default:
				}
				return
			}
		} else {
			select {
			case p.free <- buf:
			default:
			}
		}
		if err != nil {
			return
		}
	}
}

func (p *wanPump) writeLoop() {
	defer p.stop()
	var nextFree time.Time
	for {
		select {
		case pkt := <-p.queue:
			due := pkt.arrival.Add(p.oneWay)
			if due.Before(nextFree) {
				due = nextFree
			}
			if wait := time.Until(due); wait > 0 {
				timer := time.NewTimer(wait)
				select {
				case <-timer.C:
				case <-p.done:
					timer.Stop()
					return
				}
			}
			data := pkt.buf[:pkt.n]
			for len(data) > 0 {
				n, err := p.dst.Write(data)
				if n > 0 {
					data = data[n:]
				}
				if err != nil {
					p.stop()
					return
				}
			}
			if p.rate > 0 {
				nextFree = due.Add(time.Duration(float64(pkt.n) / p.rate * float64(time.Second)))
			} else {
				nextFree = due
			}
			select {
			case p.free <- pkt.buf:
			case <-p.done:
				return
			}
		case <-p.done:
			return
		}
	}
}

type wanProxy struct {
	ln     net.Listener
	target string
	oneWay time.Duration
	rate   float64

	mu     sync.Mutex
	conns  map[net.Conn]struct{}
	closed bool
	wg     sync.WaitGroup
}

func newWANProxy(target string, rtt time.Duration, mbps float64) (*wanProxy, error) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	p := &wanProxy{
		ln:     ln,
		target: target,
		oneWay: rtt / 2,
		rate:   mbps * 1e6 / 8,
		conns:  make(map[net.Conn]struct{}),
	}
	p.wg.Add(1)
	go p.acceptLoop()
	return p, nil
}

func (p *wanProxy) hostPort() (string, int) {
	addr := p.ln.Addr().(*net.TCPAddr)
	return "127.0.0.1", addr.Port
}

func (p *wanProxy) acceptLoop() {
	defer p.wg.Done()
	for {
		client, err := p.ln.Accept()
		if err != nil {
			return
		}
		server, err := net.DialTimeout("tcp4", p.target, 5*time.Second)
		if err != nil {
			_ = client.Close()
			continue
		}
		p.mu.Lock()
		if p.closed {
			p.mu.Unlock()
			_ = client.Close()
			_ = server.Close()
			return
		}
		p.conns[client] = struct{}{}
		p.conns[server] = struct{}{}
		p.mu.Unlock()

		p.wg.Add(1)
		go func() {
			defer p.wg.Done()
			up := newWANPump(client, server, p.oneWay, p.rate)
			down := newWANPump(server, client, p.oneWay, p.rate)
			<-up.done
			<-down.done
			_ = client.Close()
			_ = server.Close()
			p.mu.Lock()
			delete(p.conns, client)
			delete(p.conns, server)
			p.mu.Unlock()
		}()
	}
}

func (p *wanProxy) Close() {
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	p.closed = true
	_ = p.ln.Close()
	conns := make([]net.Conn, 0, len(p.conns))
	for c := range p.conns {
		conns = append(conns, c)
	}
	p.mu.Unlock()
	for _, c := range conns {
		_ = c.Close()
	}
	p.wg.Wait()
}

// ---------------------------------------------------------------------------
// Virtual SFTP fixture (pattern bytes generated on demand)
// ---------------------------------------------------------------------------

type benchFileInfo struct {
	name string
	size int64
	dir  bool
}

func (fi benchFileInfo) Name() string { return fi.name }
func (fi benchFileInfo) Size() int64  { return fi.size }
func (fi benchFileInfo) Mode() os.FileMode {
	if fi.dir {
		return os.ModeDir | 0o755
	}
	return 0o644
}
func (fi benchFileInfo) ModTime() time.Time { return time.Unix(1700000000, 0).UTC() }
func (fi benchFileInfo) IsDir() bool        { return fi.dir }
func (fi benchFileInfo) Sys() any           { return nil }

type benchListerAt []os.FileInfo

func (l benchListerAt) ListAt(dst []os.FileInfo, offset int64) (int, error) {
	if offset >= int64(len(l)) {
		return 0, io.EOF
	}
	n := copy(dst, l[offset:])
	if n < len(dst) {
		return n, io.EOF
	}
	return n, nil
}

type benchFile struct {
	size int64
}

func (f *benchFile) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, fmt.Errorf("negative offset")
	}
	if off >= f.size {
		return 0, io.EOF
	}
	n := len(p)
	if rem := f.size - off; int64(n) > rem {
		n = int(rem)
	}
	b := byte(off*31 + 7)
	for i := 0; i < n; i++ {
		p[i] = b
		b += 31
	}
	if n < len(p) {
		return n, io.EOF
	}
	return n, nil
}

type benchVFS struct {
	home  string
	files map[string]int64
}

func newBenchVFS(files map[string]int64) *benchVFS {
	return &benchVFS{home: "/home/tester", files: files}
}

func (v *benchVFS) Fileread(r *sftp.Request) (io.ReaderAt, error) {
	size, ok := v.files[path.Clean(r.Filepath)]
	if !ok {
		return nil, os.ErrNotExist
	}
	return &benchFile{size: size}, nil
}

func (v *benchVFS) Filewrite(*sftp.Request) (io.WriterAt, error) {
	return nil, sftp.ErrSSHFxOpUnsupported
}

func (v *benchVFS) Filecmd(*sftp.Request) error {
	return sftp.ErrSSHFxOpUnsupported
}

func (v *benchVFS) Filelist(r *sftp.Request) (sftp.ListerAt, error) {
	clean := path.Clean(r.Filepath)
	if !path.IsAbs(clean) {
		clean = path.Join(v.home, clean)
	}
	switch r.Method {
	case "Stat", "Lstat":
		if clean == "/" || clean == v.home {
			return benchListerAt{benchFileInfo{name: path.Base(clean), dir: true}}, nil
		}
		if size, ok := v.files[clean]; ok {
			return benchListerAt{benchFileInfo{name: path.Base(clean), size: size}}, nil
		}
		return nil, os.ErrNotExist
	case "List":
		if clean != v.home {
			return nil, os.ErrNotExist
		}
		var infos []os.FileInfo
		for p, size := range v.files {
			if path.Dir(p) == v.home {
				infos = append(infos, benchFileInfo{name: path.Base(p), size: size})
			}
		}
		return benchListerAt(infos), nil
	default:
		return nil, sftp.ErrSSHFxOpUnsupported
	}
}

func (v *benchVFS) RealPath(p string) (string, error) {
	if p == "" || p == "." {
		return v.home, nil
	}
	if !path.IsAbs(p) {
		p = path.Join(v.home, p)
	}
	p = path.Clean(p)
	if p == "/" || p == v.home {
		return p, nil
	}
	if _, ok := v.files[p]; ok {
		return p, nil
	}
	return "", os.ErrNotExist
}

// ---------------------------------------------------------------------------
// Measurement helpers
// ---------------------------------------------------------------------------

type transferMetrics struct {
	elapsed    time.Duration
	ttfb       time.Duration
	ttfbBytes  int64
	bytes      int64
	peakHeap   int64
	allocBytes uint64
	allocs     uint64
}

// heapSampler samples HeapAlloc until stop is called and returns the peak.
func startHeapSampler() (stop func() uint64) {
	var peak atomic.Int64
	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		var ms runtime.MemStats
		ticker := time.NewTicker(5 * time.Millisecond)
		defer ticker.Stop()
		for {
			runtime.ReadMemStats(&ms)
			h := int64(ms.HeapAlloc)
			for {
				cur := peak.Load()
				if h <= cur || peak.CompareAndSwap(cur, h) {
					break
				}
			}
			select {
			case <-done:
				return
			case <-ticker.C:
			}
		}
	}()
	return func() uint64 {
		close(done)
		wg.Wait()
		return uint64(peak.Load())
	}
}

func beginMeasure() (baseHeap uint64, baseAlloc runtime.MemStats, stop func() uint64) {
	runtime.GC()
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	stop = startHeapSampler()
	return ms.HeapAlloc, ms, stop
}

// finishHeap computes the peak heap delta and allocation deltas after stop.
func finishHeap(baseHeap uint64, base runtime.MemStats, stop func() uint64) (peakDelta int64, allocBytes, allocs uint64) {
	peak := stop()
	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	if peak > baseHeap {
		peakDelta = int64(peak - baseHeap)
	}
	return peakDelta, after.TotalAlloc - base.TotalAlloc, after.Mallocs - base.Mallocs
}

func formatBytesRate(bytes int64, d time.Duration) string {
	if d <= 0 {
		return "inf"
	}
	mbps := float64(bytes) * 8 / d.Seconds() / 1e6
	return fmt.Sprintf("%.2f Mbps", mbps)
}

func envList(name, def string) []string {
	v := os.Getenv(name)
	if v == "" {
		v = def
	}
	var out []string
	for _, s := range strings.Split(v, ",") {
		s = strings.TrimSpace(s)
		if s != "" {
			out = append(out, s)
		}
	}
	return out
}

func envInts(name, def string) []int {
	var out []int
	for _, s := range envList(name, def) {
		n, err := strconv.Atoi(s)
		if err != nil || n <= 0 {
			continue
		}
		out = append(out, n)
	}
	return out
}

func envSize(name, def string) int64 {
	s := os.Getenv(name)
	if s == "" {
		s = def
	}
	mult := int64(1)
	switch {
	case strings.HasSuffix(s, "MiB"):
		mult = 1 << 20
		s = strings.TrimSuffix(s, "MiB")
	case strings.HasSuffix(s, "KiB"):
		mult = 1 << 10
		s = strings.TrimSuffix(s, "KiB")
	case strings.HasSuffix(s, "MB"):
		mult = 1000 * 1000
		s = strings.TrimSuffix(s, "MB")
	}
	n, err := strconv.ParseInt(strings.TrimSpace(s), 10, 64)
	if err != nil || n <= 0 {
		n = 4 << 20
		mult = 1
	}
	return n * mult
}

// ---------------------------------------------------------------------------
// Benchmarks
// ---------------------------------------------------------------------------

const (
	wanBenchFile = "/home/tester/big.mp4"
	wanWarmFile  = "/home/tester/warm.mp4"
)

func newWANFixture(b *testing.B, rtt time.Duration, mbps float64, size int64) (vfs *benchVFS, proxy *wanProxy) {
	b.Helper()
	vfs = newBenchVFS(map[string]int64{
		wanBenchFile: size,
		wanWarmFile:  64 << 10,
	})
	handlers := sftp.Handlers{FileGet: vfs, FilePut: vfs, FileCmd: vfs, FileList: vfs}
	srv := newTestServerWithHandlers(b, nil, handlers)
	proxy, err := newWANProxy(srv.addr(), rtt, mbps)
	if err != nil {
		b.Fatalf("newWANProxy: %v", err)
	}
	b.Cleanup(proxy.Close)
	return vfs, proxy
}

func runWANDownload(b *testing.B, host string, port int, size int64) transferMetrics {
	b.Helper()
	h := newAppHarnessAt(b, host, port, "tester", "s3cret-password", "/home/tester")
	a := h.a

	// Warm up the app session, SFTP channel and local filesystem with a small
	// file so the measured transfer starts from a steady state.
	selectPath := func(p string) {
		a.Selected.Replace(p)
	}
	downloadAndWait := func(p string, onStep func()) (time.Duration, time.Duration, int64, string) {
		selectPath(p)
		dest := filepath.Join(b.TempDir(), "out-"+strconv.FormatInt(time.Now().UnixNano(), 10)+".bin")
		start := time.Now()
		if err := a.StartDownload(dest); err != nil {
			b.Fatalf("StartDownload: %v", err)
		}
		var ttfb time.Duration
		var ttfbBytes int64
		var first bool
		deadline := time.Now().Add(120 * time.Second)
		for {
			for h.runOne() {
				if !first {
					if d := a.Download.Peek(); d != nil && d.Written > 0 {
						ttfb = time.Since(start)
						ttfbBytes = d.Written
						first = true
					}
				}
				if onStep != nil {
					onStep()
				}
			}
			if a.Download.Peek() == nil && a.Notice.Peek() != nil &&
				a.Notice.Peek().Kind == app.NoticeSuccess && a.Notice.Peek().Description == "已保存到 "+dest {
				if !first {
					ttfb = time.Since(start)
					ttfbBytes = size
				}
				return time.Since(start), ttfb, ttfbBytes, dest
			}
			if banner := a.Banner.Peek(); banner != nil && banner.Kind == app.BannerError {
				b.Fatalf("download failed: %s", banner.Message)
			}
			if time.Now().After(deadline) {
				b.Fatalf("download timed out (download=%+v banner=%+v)", a.Download.Peek(), a.Banner.Peek())
			}
			time.Sleep(500 * time.Microsecond)
		}
	}

	warmDest := filepath.Join(b.TempDir(), "warm.bin")
	selectPath(wanWarmFile)
	if err := a.StartDownload(warmDest); err != nil {
		b.Fatalf("warm StartDownload: %v", err)
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		for h.runOne() {
		}
		if a.Download.Peek() == nil && a.Notice.Peek() != nil &&
			a.Notice.Peek().Kind == app.NoticeSuccess && a.Notice.Peek().Description == "已保存到 "+warmDest {
			break
		}
		if time.Now().After(deadline) {
			b.Fatalf("warm download timed out")
		}
		time.Sleep(500 * time.Microsecond)
	}
	_ = os.Remove(warmDest)

	baseHeap, baseAlloc, stop := beginMeasure()
	elapsed, ttfb, ttfbBytes, dest := downloadAndWait(wanBenchFile, nil)
	peak, allocBytes, allocs := finishHeap(baseHeap, baseAlloc, stop)
	info, err := os.Stat(dest)
	if err != nil || info.Size() != size {
		b.Fatalf("downloaded file size = %v err=%v, want %d", info, err, size)
	}
	if _, err := os.Stat(dest + ".part"); err == nil {
		b.Fatalf(".part remains after successful download")
	}
	_ = os.Remove(dest)
	return transferMetrics{elapsed: elapsed, ttfb: ttfb, ttfbBytes: ttfbBytes, bytes: size, peakHeap: peak, allocBytes: allocBytes, allocs: allocs}
}

func runWANStream(b *testing.B, host string, port int, size int64) transferMetrics {
	b.Helper()
	khPath := filepath.Join(b.TempDir(), "known_hosts")
	cfg := startingConfigAt(host, port, "tester", "s3cret-password", khPath)
	client, err := sftpfs.Dial(context.Background(), cfg, acceptAllPrompt().prompt)
	if err != nil {
		b.Fatalf("Dial through WAN proxy: %v", err)
	}
	b.Cleanup(func() { _ = client.Close() })

	svc, err := stream.New()
	if err != nil {
		b.Fatalf("stream.New: %v", err)
	}
	b.Cleanup(func() { _ = svc.Close() })
	warmTok, err := svc.Activate(client, wanWarmFile, 64<<10)
	if err != nil {
		b.Fatalf("Activate warm: %v", err)
	}
	httpClient := &http.Client{
		Timeout:   120 * time.Second,
		Transport: &http.Transport{Proxy: nil, DisableCompression: true},
	}
	// Warm the HTTP stack and SFTP open/read/close path.
	resp, err := httpClient.Get(warmTok.URL)
	if err != nil {
		b.Fatalf("warm GET: %v", err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b.Fatalf("warm GET status = %d", resp.StatusCode)
	}

	tok, err := svc.Activate(client, wanBenchFile, size)
	if err != nil {
		b.Fatalf("Activate: %v", err)
	}

	baseHeap, baseAlloc, stop := beginMeasure()
	start := time.Now()
	resp, err = httpClient.Get(tok.URL)
	if err != nil {
		b.Fatalf("GET: %v", err)
	}
	if resp.StatusCode != http.StatusOK {
		b.Fatalf("GET status = %d, want 200", resp.StatusCode)
	}
	buf := make([]byte, 256<<10)
	var total int64
	var ttfb time.Duration
	var ttfbBytes int64
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if total == 0 {
				ttfb = time.Since(start)
				ttfbBytes = int64(n)
			}
			total += int64(n)
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			b.Fatalf("reading body after %d bytes: %v", total, rerr)
		}
	}
	_ = resp.Body.Close()
	elapsed := time.Since(start)
	peak, allocBytes, allocs := finishHeap(baseHeap, baseAlloc, stop)
	if total != size {
		b.Fatalf("streamed %d bytes, want %d", total, size)
	}
	return transferMetrics{elapsed: elapsed, ttfb: ttfb, ttfbBytes: ttfbBytes, bytes: total, peakHeap: peak, allocBytes: allocBytes, allocs: allocs}
}

func reportWANMetrics(b *testing.B, op string, rttMs, rateMbps int, size int64, m transferMetrics) {
	b.Helper()
	steady := m.elapsed
	steadyBytes := m.bytes
	if m.ttfb > 0 && m.elapsed > m.ttfb {
		steady = m.elapsed - m.ttfb
		steadyBytes = m.bytes - m.ttfbBytes
		if steadyBytes < 0 {
			steadyBytes = 0
		}
	}
	line := fmt.Sprintf("WANRESULT op=%s rtt=%dms rate=%dMbps size=%d bytes=%d total=%s ttfb=%s steady=%s peakHeap=%s allocBytes=%d allocs=%d",
		op, rttMs, rateMbps, size, m.bytes, m.elapsed.Round(time.Millisecond), m.ttfb.Round(time.Millisecond),
		formatBytesRate(steadyBytes, steady), humanBytes(m.peakHeap), m.allocBytes, m.allocs)
	fmt.Println(line)
	b.Log(line)
}

func humanBytes(n int64) string {
	const (
		KiB = 1 << 10
		MiB = 1 << 20
	)
	switch {
	case n >= MiB:
		return fmt.Sprintf("%.2f MiB", float64(n)/MiB)
	case n >= KiB:
		return fmt.Sprintf("%.1f KiB", float64(n)/KiB)
	default:
		return fmt.Sprintf("%d B", n)
	}
}

func newWANUploadFixture(b *testing.B, rtt time.Duration, mbps float64) *wanProxy {
	b.Helper()
	vfs := newMemVFS()
	vfs.writable = true
	srv := newTestServer(b, vfs)
	proxy, err := newWANProxy(srv.addr(), rtt, mbps)
	if err != nil {
		b.Fatalf("newWANProxy: %v", err)
	}
	b.Cleanup(proxy.Close)
	return proxy
}

func runWANUpload(b *testing.B, host string, port int, size int64) transferMetrics {
	b.Helper()
	khPath := filepath.Join(b.TempDir(), "known_hosts")
	cfg := startingConfigAt(host, port, "tester", "s3cret-password", khPath)
	client, err := sftpfs.Dial(context.Background(), cfg, acceptAllPrompt().prompt)
	if err != nil {
		b.Fatalf("Dial: %v", err)
	}
	b.Cleanup(func() { _ = client.Close() })
	ctx := context.Background()
	chunk := make([]byte, 512<<10)
	for i := range chunk {
		chunk[i] = byte(i)
	}
	// Warm the session with one small file.
	warmW, err := client.Create(ctx, "/home/tester/warm.part")
	if err != nil {
		b.Fatalf("Create warm: %v", err)
	}
	if _, err := warmW.Write(chunk[:64<<10]); err != nil {
		b.Fatalf("Write warm: %v", err)
	}
	if err := warmW.Close(); err != nil {
		b.Fatalf("Close warm: %v", err)
	}
	_ = client.Remove(ctx, "/home/tester/warm.part")

	baseHeap, baseAlloc, stop := beginMeasure()
	start := time.Now()
	partPath := "/home/tester/upload.part"
	finalPath := "/home/tester/upload.bin"
	w, err := client.Create(ctx, partPath)
	if err != nil {
		b.Fatalf("Create: %v", err)
	}
	var total int64
	var ttfb time.Duration
	var ttfbBytes int64
	for total < size {
		step := int64(len(chunk))
		if rem := size - total; rem < step {
			step = rem
		}
		n, werr := w.Write(chunk[:step])
		if werr != nil {
			b.Fatalf("Write after %d bytes: %v", total, werr)
		}
		if total == 0 {
			ttfb = time.Since(start)
			ttfbBytes = int64(n)
		}
		total += int64(n)
	}
	if err := w.Close(); err != nil {
		b.Fatalf("Close: %v", err)
	}
	if err := client.RenameNoReplace(ctx, partPath, finalPath); err != nil {
		b.Fatalf("RenameNoReplace: %v", err)
	}
	elapsed := time.Since(start)
	peak, allocBytes, allocs := finishHeap(baseHeap, baseAlloc, stop)
	_ = client.Remove(ctx, finalPath)
	return transferMetrics{elapsed: elapsed, ttfb: ttfb, ttfbBytes: ttfbBytes, bytes: total, peakHeap: peak, allocBytes: allocBytes, allocs: allocs}
}

func BenchmarkWANMatrix(b *testing.B) {
	size := envSize("LFL_WAN_SIZE", "4MiB")
	ops := envList("LFL_WAN_OPS", "download,stream")
	rtts := envInts("LFL_WAN_RTTS", "50,100,200")
	rates := envInts("LFL_WAN_RATES", "20,50,100")

	for _, op := range ops {
		for _, rttMs := range rtts {
			for _, rateMbps := range rates {
				name := fmt.Sprintf("%s/rtt%dms/rate%dmbps", op, rttMs, rateMbps)
				b.Run(name, func(b *testing.B) {
					var proxy *wanProxy
					if op == "upload" {
						proxy = newWANUploadFixture(b, time.Duration(rttMs)*time.Millisecond, float64(rateMbps))
					} else {
						_, proxy = newWANFixture(b, time.Duration(rttMs)*time.Millisecond, float64(rateMbps), size)
					}
					host, port := proxy.hostPort()
					var last transferMetrics
					b.ResetTimer()
					for i := 0; i < b.N; i++ {
						switch op {
						case "download":
							last = runWANDownload(b, host, port, size)
						case "stream":
							last = runWANStream(b, host, port, size)
						case "upload":
							last = runWANUpload(b, host, port, size)
						default:
							b.Fatalf("unknown op %q", op)
						}
					}
					b.StopTimer()
					reportWANMetrics(b, op, rttMs, rateMbps, size, last)
				})
			}
		}
	}
}

// BenchmarkWANSmallAndLAN checks that a small file over a slow WAN and a LAN
// transfer do not regress noticeably.
func BenchmarkWANSmallAndLAN(b *testing.B) {
	cases := []struct {
		name     string
		rtt      time.Duration
		mbps     float64
		rttMs    int
		rateMbps int
		size     int64
	}{
		{"small-wan/rtt100ms/rate20mbps", 100 * time.Millisecond, 20, 100, 20, 256 << 10},
		{"lan/rtt1ms/unlimited", 1 * time.Millisecond, 0, 1, 0, 4 << 20},
	}
	for _, op := range []string{"download", "stream"} {
		for _, tc := range cases {
			b.Run(op+"/"+tc.name, func(b *testing.B) {
				_, proxy := newWANFixture(b, tc.rtt, tc.mbps, tc.size)
				host, port := proxy.hostPort()
				var last transferMetrics
				b.ResetTimer()
				for i := 0; i < b.N; i++ {
					switch op {
					case "download":
						last = runWANDownload(b, host, port, tc.size)
					case "stream":
						last = runWANStream(b, host, port, tc.size)
					}
				}
				b.StopTimer()
				reportWANMetrics(b, op, tc.rttMs, tc.rateMbps, tc.size, last)
			})
		}
	}
}

// BenchmarkWANCancelCleanup measures how quickly an in-flight download and an
// in-flight video stream release their handles and clean up after cancellation.
func BenchmarkWANCancelCleanup(b *testing.B) {
	const size = 64 << 20
	const rttMs = 100
	const rateMbps = 50
	for _, op := range []string{"download", "stream"} {
		b.Run(op, func(b *testing.B) {
			_, proxy := newWANFixture(b, time.Duration(rttMs)*time.Millisecond, rateMbps, size)
			host, port := proxy.hostPort()
			for i := 0; i < b.N; i++ {
				if op == "download" {
					cleanup := runWANDownloadCancel(b, host, port, size)
					fmt.Printf("WANRESULT op=cancel-download rtt=%dms rate=%dMbps cleanup=%s ok=%v\n",
						rttMs, rateMbps, cleanup.Round(time.Millisecond), true)
					b.Logf("cancel-download cleanup=%s", cleanup.Round(time.Millisecond))
				} else {
					cleanup := runWANStreamCancel(b, host, port, size)
					fmt.Printf("WANRESULT op=cancel-stream rtt=%dms rate=%dMbps cleanup=%s ok=%v\n",
						rttMs, rateMbps, cleanup.Round(time.Millisecond), true)
					b.Logf("cancel-stream cleanup=%s", cleanup.Round(time.Millisecond))
				}
			}
		})
	}
}

func runWANDownloadCancel(b *testing.B, host string, port int, size int64) time.Duration {
	b.Helper()
	h := newAppHarnessAt(b, host, port, "tester", "s3cret-password", "/home/tester")
	a := h.a
	a.Selected.Replace(wanBenchFile)
	dest := filepath.Join(b.TempDir(), "cancel.bin")
	part := dest + ".part"
	const original = "ORIGINAL TARGET"
	if err := os.WriteFile(dest, []byte(original), 0o600); err != nil {
		b.Fatalf("write dest: %v", err)
	}
	if err := a.StartDownload(dest); err != nil {
		b.Fatalf("StartDownload: %v", err)
	}
	deadline := time.Now().Add(60 * time.Second)
	for {
		for h.runOne() {
		}
		if d := a.Download.Peek(); d != nil && d.Written > 0 {
			break
		}
		if time.Now().After(deadline) {
			b.Fatalf("download never made progress")
		}
		time.Sleep(500 * time.Microsecond)
	}
	start := time.Now()
	a.CancelDownload()
	for {
		for h.runOne() {
		}
		n := a.Notice.Peek()
		if a.Download.Peek() == nil && n != nil && n.Kind == app.NoticeInfo && n.Title == "下载已取消" {
			break
		}
		if time.Now().After(deadline) {
			b.Fatalf("download cancel did not settle")
		}
		time.Sleep(500 * time.Microsecond)
	}
	elapsed := time.Since(start)
	if _, err := os.Stat(part); err == nil {
		b.Fatalf(".part remains after cancel")
	}
	if data, err := os.ReadFile(dest); err != nil || string(data) != original {
		b.Fatalf("destination changed by cancel: %q err=%v", data, err)
	}
	if a.Phase.Peek() != app.PhaseConnected {
		b.Fatalf("cancel disconnected app: %v", a.Phase.Peek())
	}
	return elapsed
}

func runWANStreamCancel(b *testing.B, host string, port int, size int64) time.Duration {
	b.Helper()
	khPath := filepath.Join(b.TempDir(), "known_hosts")
	cfg := startingConfigAt(host, port, "tester", "s3cret-password", khPath)
	client, err := sftpfs.Dial(context.Background(), cfg, acceptAllPrompt().prompt)
	if err != nil {
		b.Fatalf("Dial: %v", err)
	}
	b.Cleanup(func() { _ = client.Close() })
	svc, err := stream.New()
	if err != nil {
		b.Fatalf("stream.New: %v", err)
	}
	b.Cleanup(func() { _ = svc.Close() })
	tok, err := svc.Activate(client, wanBenchFile, size)
	if err != nil {
		b.Fatalf("Activate: %v", err)
	}
	httpClient := &http.Client{
		Timeout:   60 * time.Second,
		Transport: &http.Transport{Proxy: nil, DisableCompression: true},
	}
	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, tok.URL, nil)
	if err != nil {
		b.Fatalf("NewRequest: %v", err)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		b.Fatalf("GET: %v", err)
	}
	prefix := make([]byte, 64<<10)
	if _, err := io.ReadFull(resp.Body, prefix); err != nil {
		b.Fatalf("read prefix: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		_, rerr := io.Copy(io.Discard, resp.Body)
		done <- rerr
	}()
	start := time.Now()
	cancel()
	select {
	case rerr := <-done:
		if rerr == nil {
			b.Fatalf("stream completed cleanly after cancel")
		}
	case <-time.After(10 * time.Second):
		b.Fatalf("stream did not abort after cancel")
	}
	_ = resp.Body.Close()
	elapsed := time.Since(start)
	// The shared session must remain usable after canceling one stream.
	if _, err := client.Stat(context.Background(), wanBenchFile); err != nil {
		b.Fatalf("shared client unusable after stream cancel: %v", err)
	}
	return elapsed
}
