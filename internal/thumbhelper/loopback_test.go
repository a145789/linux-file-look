package thumbhelper

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"image"
	"image/color"
	"image/png"
	"io"
	"net"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

const loopHome = "/home/tester"

// loopbackSSH is an independent in-process SSH/SFTP/exec fixture. It is not
// the product SFTP client and intentionally permits writes and exec so the
// companion deployment path can be exercised end to end on loopback.
type loopbackSSH struct {
	t      *testing.T
	root   string
	ln     net.Listener
	port   int
	signer ssh.Signer
	user   string
	pass   string

	manifest Manifest
	binData  []byte
	binSHA   [32]byte
	pngData  []byte
	pngSHA   [32]byte
	arch     string

	mu              sync.Mutex
	closed          bool
	conns           map[net.Conn]struct{}
	commands        []string
	writes          []string
	modes           map[string]os.FileMode
	rejectExec      bool
	corruptReadback bool
	helperDie       bool
	// helperStallClose makes the fake helper ignore Shutdown and block until
	// the loopback fixture is torn down, so Close must terminate it and clean
	// up through SFTP before closing SSH.
	helperStallClose bool
	// helperStallHandshake makes the fake helper answer Hello with a
	// malformed frame and then stay alive ignoring EOF/channel close, so a
	// failed handshake must not wait on process.Wait forever.
	helperStallHandshake bool
	release              chan struct{}
	releaseOnce          sync.Once
	wg                   sync.WaitGroup
}

var helperCommandRE = regexp.MustCompile(`^exec (/[A-Za-z0-9._/-]+/lfl-thumb-helper) --stdio$`)

func newLoopbackSSH(t *testing.T) *loopbackSSH {
	t.Helper()
	root := t.TempDir()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("loopback listen: %v", err)
	}
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("host key: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("signer: %v", err)
	}
	img := image.NewNRGBA(image.Rect(0, 0, 1, 1))
	img.SetNRGBA(0, 0, color.NRGBA{R: 30, G: 140, B: 220, A: 255})
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, img); err != nil {
		t.Fatalf("encode fixture png: %v", err)
	}
	bin := []byte("fake-loopback-helper-binary-v1")
	manifest := Manifest{
		Schema: 1, Version: "1.0.0", BuildID: "loopback-build", Protocol: 1,
		Capabilities: []string{"jpeg", "png", "cache", "cancel", "image_preview", "probe_read", "stream_read", "list_dir", "video_probe"},
		Targets: map[string]ManifestTarget{
			"amd64": {File: "amd64", SHA256: SHA256Hex(bin), Size: int64(len(bin))},
			"arm64": {File: "arm64", SHA256: SHA256Hex(bin), Size: int64(len(bin))},
		},
	}
	s := &loopbackSSH{
		t: t, root: root, ln: ln, port: ln.Addr().(*net.TCPAddr).Port, signer: signer,
		user: "tester", pass: "pw", manifest: manifest, binData: bin, binSHA: sha256.Sum256(bin),
		pngData: pngBuf.Bytes(), pngSHA: sha256.Sum256(pngBuf.Bytes()), arch: "x86_64",
		conns: make(map[net.Conn]struct{}), modes: make(map[string]os.FileMode), release: make(chan struct{}),
	}
	t.Cleanup(s.close)
	s.wg.Add(1)
	go s.acceptLoop()
	return s
}

func (s *loopbackSSH) provider() *EmbeddedProvider {
	return &EmbeddedProvider{
		manifest: s.manifest,
		testBinaries: map[string][]byte{
			"amd64": append([]byte(nil), s.binData...),
			"arm64": append([]byte(nil), s.binData...),
		},
	}
}

func (s *loopbackSSH) cfg() ConnectConfig {
	return ConnectConfig{
		Host: "127.0.0.1", Port: s.port, Username: s.user, AuthMethod: "password", Password: s.pass,
		Timeout: 5 * time.Second, PinnedHostKey: s.signer.PublicKey().Marshal(),
		PinnedKeyType: s.signer.PublicKey().Type(), Settings: DefaultSettings(),
	}
}

func (s *loopbackSSH) acceptLoop() {
	defer s.wg.Done()
	for {
		nc, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			_ = nc.Close()
			return
		}
		s.conns[nc] = struct{}{}
		s.mu.Unlock()
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			defer func() {
				s.mu.Lock()
				delete(s.conns, nc)
				s.mu.Unlock()
				_ = nc.Close()
			}()
			s.serveConn(nc)
		}()
	}
}

func (s *loopbackSSH) serveConn(nc net.Conn) {
	cfg := &ssh.ServerConfig{
		PasswordCallback: func(c ssh.ConnMetadata, pass []byte) (*ssh.Permissions, error) {
			if c.User() == s.user && string(pass) == s.pass {
				return nil, nil
			}
			return nil, errors.New("bad credentials")
		},
	}
	cfg.AddHostKey(s.signer)
	conn, chans, reqs, err := ssh.NewServerConn(nc, cfg)
	if err != nil {
		return
	}
	defer conn.Close()
	go ssh.DiscardRequests(reqs)
	for newCh := range chans {
		if newCh.ChannelType() != "session" {
			_ = newCh.Reject(ssh.UnknownChannelType, "session only")
			continue
		}
		ch, chReqs, err := newCh.Accept()
		if err != nil {
			continue
		}
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.serveSession(ch, chReqs)
		}()
	}
}

func (s *loopbackSSH) serveSession(ch ssh.Channel, reqs <-chan *ssh.Request) {
	defer ch.Close()
	for req := range reqs {
		if req.Type == "subsystem" {
			var sub struct{ Name string }
			if err := ssh.Unmarshal(req.Payload, &sub); err != nil || sub.Name != "sftp" {
				_ = req.Reply(false, nil)
				continue
			}
			if err := req.Reply(true, nil); err != nil {
				return
			}
			handlers := sftp.Handlers{FileGet: loopFS{s}, FilePut: loopFS{s}, FileCmd: loopFS{s}, FileList: loopFS{s}}
			srv := sftp.NewRequestServer(ch, handlers)
			_ = srv.Serve()
			_ = srv.Close()
			s.exitStatus(ch, 0)
			return
		}
		if req.Type != "exec" {
			_ = req.Reply(false, nil)
			continue
		}
		var payload struct{ Command string }
		if err := ssh.Unmarshal(req.Payload, &payload); err != nil {
			_ = req.Reply(false, nil)
			continue
		}
		s.mu.Lock()
		s.commands = append(s.commands, payload.Command)
		reject := s.rejectExec
		s.mu.Unlock()
		if reject {
			_ = req.Reply(false, nil)
			continue
		}
		_ = req.Reply(true, nil)
		switch payload.Command {
		case "/bin/uname -m", "/usr/bin/uname -m":
			s.mu.Lock()
			arch := s.arch
			s.mu.Unlock()
			_, _ = io.WriteString(ch, arch+"\n")
			s.exitStatus(ch, 0)
		default:
			m := helperCommandRE.FindStringSubmatch(payload.Command)
			if m == nil {
				s.exitStatus(ch, 126)
				return
			}
			s.serveHelper(ch, m[1])
		}
		return
	}
}

func (s *loopbackSSH) exitStatus(ch ssh.Channel, status uint32) {
	_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{status}))
}

func (s *loopbackSSH) serveHelper(ch ssh.Channel, binPath string) {
	s.mu.Lock()
	die := s.helperDie
	stallClose := s.helperStallClose
	stallHandshake := s.helperStallHandshake
	s.mu.Unlock()
	if die {
		s.exitStatus(ch, 1)
		return
	}
	hello, err := ReadFrame(ch)
	if err != nil || hello.Type != FrameHello {
		s.exitStatus(ch, 2)
		return
	}
	if stallHandshake {
		// A bad-magic header is rejected immediately; afterwards the helper
		// wedges like a hung process that never answers EOF or channel close.
		_, _ = ch.Write(make([]byte, HeaderSize))
		<-s.release
		return
	}
	ack := HelloAckPayload{
		Protocol: 1, Capabilities: RequiredCapabilities, UID: 1000, CacheEnabled: true, CacheSafe: true,
		BinarySHA256: s.binSHA, Version: s.manifest.Version, BuildID: s.manifest.BuildID,
	}
	if err := WriteFrame(ch, Frame{Type: FrameHelloAck, Payload: EncodeHelloAck(ack)}); err != nil {
		return
	}
	credit := uint32(0)
	for {
		f, err := ReadFrame(ch)
		if err != nil {
			s.exitStatus(ch, 0)
			return
		}
		switch f.Type {
		case FrameCredit:
			n, err := DecodeCredit(f.Payload)
			if err != nil {
				s.exitStatus(ch, 2)
				return
			}
			credit += n
		case FrameThumbReq:
			if _, err := DecodeThumbRequest(f.Payload); err != nil {
				s.exitStatus(ch, 2)
				return
			}
			// One small PNG frame fits the initial credit window.
			td := ThumbDataPayload{
				Status: StatusOK, Format: FormatPNG, Width: 1, Height: 1, CacheHit: false,
				TotalLen: uint32(len(s.pngData)), SHA256: s.pngSHA, Data: s.pngData,
			}
			if err := WriteFrame(ch, Frame{Type: FrameThumbData, RequestID: f.RequestID, Seq: 0, Payload: EncodeThumbData(td)}); err != nil {
				return
			}
		case FrameCancel:
			// Results are instantaneous in the loopback fixture.
		case FrameCacheQuery:
			st := CacheStats{UsedBytes: 123, MaxBytes: 456, Entries: 1, Hits: 2, Misses: 3, Enabled: true, Safe: true}
			_ = WriteFrame(ch, Frame{Type: FrameCacheStats, RequestID: f.RequestID, Payload: EncodeCacheStats(st)})
		case FrameCacheClear:
			_ = WriteFrame(ch, Frame{Type: FrameCacheCleared, RequestID: f.RequestID, Payload: EncodeCacheCleared(ClearResult{RemovedBytes: 123, RemovedEntries: 1})})
		case FrameShutdown:
			if stallClose {
				// Ignore Shutdown and EOF until the fixture is torn down.
				<-s.release
				return
			}
			s.exitStatus(ch, 0)
			return
		default:
			s.exitStatus(ch, 2)
			return
		}
	}
}

func (s *loopbackSSH) commandsSnapshot() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.commands...)
}

func (s *loopbackSSH) writesSnapshot() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.writes...)
}

func (s *loopbackSSH) setMode(p string, mode os.FileMode) {
	s.mu.Lock()
	s.modes[path.Clean(p)] = mode
	s.mu.Unlock()
}

func (s *loopbackSSH) modeFor(p string, fallback os.FileMode) os.FileMode {
	s.mu.Lock()
	mode, ok := s.modes[path.Clean(p)]
	s.mu.Unlock()
	if ok {
		if fallback.IsDir() {
			return os.ModeDir | mode.Perm()
		}
		return mode.Perm()
	}
	return fallback
}

func (s *loopbackSSH) close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	_ = s.ln.Close()
	for c := range s.conns {
		_ = c.Close()
	}
	s.mu.Unlock()
	s.releaseOnce.Do(func() { close(s.release) })
	s.wg.Wait()
}

// --- SFTP handlers ---------------------------------------------------------

type loopFS struct{ s *loopbackSSH }

func (f loopFS) physical(virtual string) (string, string, error) {
	if virtual == "" || virtual == "." {
		virtual = loopHome
	}
	if !strings.HasPrefix(virtual, "/") {
		virtual = path.Join(loopHome, virtual)
	}
	cleaned := path.Clean(virtual)
	if cleaned != loopHome && !strings.HasPrefix(cleaned, loopHome+"/") {
		return "", "", sftp.ErrSSHFxPermissionDenied
	}
	rel := strings.TrimPrefix(cleaned, loopHome)
	rel = strings.TrimPrefix(rel, "/")
	phys := filepath.Join(f.s.root, filepath.FromSlash(rel))
	return cleaned, phys, nil
}

type virtualInfo struct {
	os.FileInfo
	mode os.FileMode
	name string
}

func (v virtualInfo) Mode() os.FileMode { return v.mode }
func (v virtualInfo) Name() string {
	if v.name != "" {
		return v.name
	}
	return v.FileInfo.Name()
}

func (f loopFS) wrap(virtual, phys string, fi os.FileInfo) os.FileInfo {
	mode := f.s.modeFor(virtual, fi.Mode())
	return virtualInfo{FileInfo: fi, mode: mode}
}

func (f loopFS) RealPath(p string) (string, error) {
	if p == "" || p == "." {
		return loopHome, nil
	}
	if !strings.HasPrefix(p, "/") {
		p = path.Join(loopHome, p)
	}
	return path.Clean(p), nil
}

func (f loopFS) Fileread(r *sftp.Request) (io.ReaderAt, error) {
	_, phys, err := f.physical(r.Filepath)
	if err != nil {
		return nil, err
	}
	file, err := os.Open(phys)
	if err != nil {
		return nil, err
	}
	if r.Filepath == loopHome+"/.cache/linux-file-look/runtime" || strings.HasSuffix(r.Filepath, "/lfl-thumb-helper") {
		f.s.mu.Lock()
		corrupt := f.s.corruptReadback
		f.s.mu.Unlock()
		if corrupt && strings.HasSuffix(r.Filepath, "/lfl-thumb-helper") {
			return &corruptReaderAt{file: file}, nil
		}
	}
	return file, nil
}

type corruptReaderAt struct{ file *os.File }

func (c *corruptReaderAt) ReadAt(p []byte, off int64) (int, error) {
	n, err := c.file.ReadAt(p, off)
	if n > 0 {
		p[0] ^= 0xff
	}
	return n, err
}

func (c *corruptReaderAt) Close() error { return c.file.Close() }

func (f loopFS) Filewrite(r *sftp.Request) (io.WriterAt, error) {
	virtual, phys, err := f.physical(r.Filepath)
	if err != nil {
		return nil, err
	}
	flags := r.Pflags()
	openFlags := os.O_WRONLY
	if flags.Creat {
		openFlags |= os.O_CREATE
	}
	if flags.Excl {
		openFlags |= os.O_EXCL
	}
	if flags.Trunc {
		openFlags |= os.O_TRUNC
	}
	file, err := os.OpenFile(phys, openFlags, 0o600)
	if err != nil {
		return nil, err
	}
	f.s.mu.Lock()
	f.s.writes = append(f.s.writes, virtual)
	if _, ok := f.s.modes[virtual]; !ok {
		f.s.modes[virtual] = 0o600
	}
	f.s.mu.Unlock()
	return file, nil
}

func parsePermissions(flags uint32, attrs []byte) (os.FileMode, bool) {
	if len(attrs) < 4 {
		return 0, false
	}
	if flags&0x00000004 == 0 {
		return 0, false
	}
	perm := binary.BigEndian.Uint32(attrs[0:4])
	return os.FileMode(perm & 0o7777), true
}

func (f loopFS) Filecmd(r *sftp.Request) error {
	virtual, phys, err := f.physical(r.Filepath)
	if err != nil {
		return err
	}
	switch r.Method {
	case "Mkdir":
		if err := os.Mkdir(phys, 0o755); err != nil {
			return err
		}
		f.s.setMode(virtual, 0o755)
		return nil
	case "Rmdir":
		if err := os.Remove(phys); err != nil {
			return err
		}
		f.s.mu.Lock()
		delete(f.s.modes, virtual)
		f.s.mu.Unlock()
		return nil
	case "Remove":
		if err := os.Remove(phys); err != nil {
			return err
		}
		f.s.mu.Lock()
		delete(f.s.modes, virtual)
		f.s.mu.Unlock()
		return nil
	case "Setstat":
		if mode, ok := parsePermissions(r.Flags, r.Attrs); ok {
			f.s.setMode(virtual, mode)
		}
		return nil
	case "Rename", "PosixRename":
		_, targetPhys, err := f.physical(r.Target)
		if err != nil {
			return err
		}
		return os.Rename(phys, targetPhys)
	default:
		return sftp.ErrSSHFxOpUnsupported
	}
}

type loopLister []os.FileInfo

func (l loopLister) ListAt(dst []os.FileInfo, off int64) (int, error) {
	if off >= int64(len(l)) {
		return 0, io.EOF
	}
	n := copy(dst, l[off:])
	if n < len(dst) {
		return n, io.EOF
	}
	return n, nil
}

func (f loopFS) Filelist(r *sftp.Request) (sftp.ListerAt, error) {
	virtual, phys, err := f.physical(r.Filepath)
	if err != nil {
		return nil, err
	}
	switch r.Method {
	case "List":
		entries, err := os.ReadDir(phys)
		if err != nil {
			return nil, err
		}
		infos := make([]os.FileInfo, 0, len(entries))
		for _, e := range entries {
			info, err := os.Lstat(filepath.Join(phys, e.Name()))
			if err != nil {
				return nil, err
			}
			infos = append(infos, f.wrap(path.Join(virtual, e.Name()), filepath.Join(phys, e.Name()), info))
		}
		return loopLister(infos), nil
	case "Stat", "Lstat":
		info, err := os.Lstat(phys)
		if err != nil {
			return nil, err
		}
		return loopLister{f.wrap(virtual, phys, info)}, nil
	default:
		return nil, sftp.ErrSSHFxOpUnsupported
	}
}

// --- Tests -----------------------------------------------------------------

var safeSessionDir = regexp.MustCompile(`^s-[0-9a-f]{32}$`)

func TestLoopbackStartThumbnailCacheAndCleanup(t *testing.T) {
	srv := newLoopbackSSH(t)
	p := srv.provider()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	sess, err := p.Start(ctx, srv.cfg())
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	// Exactly one private session directory was created under runtime.
	runtimeDir := filepath.Join(srv.root, ".cache", "linux-file-look", "runtime")
	entries, err := os.ReadDir(runtimeDir)
	if err != nil || len(entries) != 1 || !safeSessionDir.MatchString(entries[0].Name()) {
		t.Fatalf("runtime entries = %v, err=%v", entries, err)
	}
	ownDir := entries[0].Name()
	if mode := srv.modeFor(loopHome+"/.cache/linux-file-look/runtime/"+ownDir, 0); mode.Perm() != 0o700 {
		t.Fatalf("session dir mode = %o, want 700", mode.Perm())
	}
	binPath := loopHome + "/.cache/linux-file-look/runtime/" + ownDir + "/lfl-thumb-helper"
	if mode := srv.modeFor(binPath, 0); mode.Perm() != 0o700 {
		t.Fatalf("helper mode = %o, want 700", mode.Perm())
	}
	writes := srv.writesSnapshot()
	if len(writes) != 1 || writes[0] != binPath {
		t.Fatalf("writes = %v, want only %s", writes, binPath)
	}
	cmds := srv.commandsSnapshot()
	if len(cmds) != 2 || cmds[0] != "/bin/uname -m" || cmds[1] != "exec "+binPath+" --stdio" {
		t.Fatalf("commands = %v", cmds)
	}

	// Exact cleanup: a sibling session directory must survive.
	sibling := "s-" + strings.Repeat("a", 32)
	siblingPhys := filepath.Join(runtimeDir, sibling)
	if err := os.Mkdir(siblingPhys, 0o700); err != nil {
		t.Fatalf("create sibling: %v", err)
	}
	srv.setMode(loopHome+"/.cache/linux-file-look/runtime/"+sibling, 0o700)

	res, err := sess.Thumbnail(ctx, Request{Path: "/home/tester/pic.png", Size: 123, ModTimeSecs: 456})
	if err != nil {
		t.Fatalf("Thumbnail: %v", err)
	}
	if res.Status != StatusOK || res.Format != FormatPNG || res.Width != 1 || res.Height != 1 || !bytes.Equal(res.Data, srv.pngData) {
		t.Fatalf("thumbnail result = %+v", res)
	}
	stats, err := sess.CacheStats(ctx)
	if err != nil || stats.UsedBytes != 123 || !stats.Safe {
		t.Fatalf("CacheStats = %+v, %v", stats, err)
	}
	cleared, err := sess.ClearCache(ctx)
	if err != nil || cleared.RemovedEntries != 1 {
		t.Fatalf("ClearCache = %+v, %v", cleared, err)
	}
	if err := sess.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if _, err := os.Stat(filepath.Join(runtimeDir, ownDir)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("own session dir still exists after Close: %v", err)
	}
	if _, err := os.Stat(siblingPhys); err != nil {
		t.Fatalf("sibling session dir was removed: %v", err)
	}
	if _, err := os.Stat(runtimeDir); err != nil {
		t.Fatalf("shared runtime root should remain: %v", err)
	}
}

func TestLoopbackRejectsRootWrongKeyAndUnknownArch(t *testing.T) {
	srv := newLoopbackSSH(t)
	p := srv.provider()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	rootCfg := srv.cfg()
	rootCfg.Username = "root"
	if _, err := p.Start(ctx, rootCfg); err == nil || !strings.Contains(err.Error(), "root") {
		t.Fatalf("root Start err = %v", err)
	}

	wrongCfg := srv.cfg()
	wrongCfg.PinnedHostKey = append([]byte(nil), wrongCfg.PinnedHostKey...)
	wrongCfg.PinnedHostKey[len(wrongCfg.PinnedHostKey)-1] ^= 0xff
	if _, err := p.Start(ctx, wrongCfg); err == nil {
		t.Fatal("Start accepted mismatched pinned host key")
	}

	srv.mu.Lock()
	srv.arch = "mips64"
	srv.mu.Unlock()
	if _, err := p.Start(ctx, srv.cfg()); err == nil || !strings.Contains(err.Error(), "unsupported remote architecture") {
		t.Fatalf("unknown arch Start err = %v", err)
	}
}

func TestLoopbackSFTPOnlyAndReadbackMismatchCleanup(t *testing.T) {
	t.Run("sftp only", func(t *testing.T) {
		srv := newLoopbackSSH(t)
		srv.rejectExec = true
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := srv.provider().Start(ctx, srv.cfg()); err == nil {
			t.Fatal("Start succeeded when exec was rejected")
		}
		runtimeDir := filepath.Join(srv.root, ".cache", "linux-file-look", "runtime")
		entries, _ := os.ReadDir(runtimeDir)
		if len(entries) != 0 {
			t.Fatalf("failed SFTP-only start left session directories: %v", entries)
		}
	})
	t.Run("readback mismatch", func(t *testing.T) {
		srv := newLoopbackSSH(t)
		srv.corruptReadback = true
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if _, err := srv.provider().Start(ctx, srv.cfg()); err == nil || !strings.Contains(err.Error(), "readback") {
			t.Fatalf("Start err = %v, want readback mismatch", err)
		}
		runtimeDir := filepath.Join(srv.root, ".cache", "linux-file-look", "runtime")
		entries, _ := os.ReadDir(runtimeDir)
		if len(entries) != 0 {
			t.Fatalf("failed readback left session directories: %v", entries)
		}
	})
}

func TestLoopbackHelperCrashIsFatalAndCleansInstall(t *testing.T) {
	srv := newLoopbackSSH(t)
	srv.helperDie = true
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := srv.provider().Start(ctx, srv.cfg()); err == nil {
		t.Fatal("Start succeeded when helper exited immediately")
	}
	runtimeDir := filepath.Join(srv.root, ".cache", "linux-file-look", "runtime")
	entries, _ := os.ReadDir(runtimeDir)
	if len(entries) != 0 {
		t.Fatalf("crashed helper left session directories: %v", entries)
	}
}

func TestLoopbackSessionTransportErrorIsFatal(t *testing.T) {
	srv := newLoopbackSSH(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	sess, err := srv.provider().Start(ctx, srv.cfg())
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	srv.close()
	shortCtx, shortCancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer shortCancel()
	_, err = sess.Thumbnail(shortCtx, Request{Path: "/home/tester/pic.png", Size: 1})
	if !IsFatal(err) {
		t.Fatalf("Thumbnail after server close err = %v, want fatal", err)
	}
	_ = sess.Close()
}

func TestLoopbackCloseCleansRemoteInstallWhenHelperIgnoresShutdown(t *testing.T) {
	srv := newLoopbackSSH(t)
	srv.mu.Lock()
	srv.helperStallClose = true
	srv.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	sess, err := srv.provider().Start(ctx, srv.cfg())
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	runtimeDir := filepath.Join(srv.root, ".cache", "linux-file-look", "runtime")
	entries, err := os.ReadDir(runtimeDir)
	if err != nil || len(entries) != 1 {
		t.Fatalf("runtime entries = %v, err=%v", entries, err)
	}
	ownDir := entries[0].Name()
	sibling := "s-" + strings.Repeat("b", 32)
	siblingPhys := filepath.Join(runtimeDir, sibling)
	if err := os.Mkdir(siblingPhys, 0o700); err != nil {
		t.Fatalf("create sibling: %v", err)
	}
	srv.setMode(loopHome+"/.cache/linux-file-look/runtime/"+sibling, 0o700)

	start := time.Now()
	if err := sess.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Fatalf("Close took %s, want bounded", elapsed)
	}
	if _, err := os.Stat(filepath.Join(runtimeDir, ownDir)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stalled helper's session dir still exists after Close: %v", err)
	}
	if _, err := os.Stat(siblingPhys); err != nil {
		t.Fatalf("sibling session dir was removed: %v", err)
	}
	if _, err := os.Stat(runtimeDir); err != nil {
		t.Fatalf("shared runtime root should remain: %v", err)
	}
}

func TestLoopbackHandshakeFailureDoesNotWaitForever(t *testing.T) {
	srv := newLoopbackSSH(t)
	srv.mu.Lock()
	srv.helperStallHandshake = true
	srv.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	start := time.Now()
	_, err := srv.provider().Start(ctx, srv.cfg())
	if err == nil {
		t.Fatal("Start succeeded with a malformed hello_ack")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("failed handshake took %s, want bounded process.Wait", elapsed)
	}
	runtimeDir := filepath.Join(srv.root, ".cache", "linux-file-look", "runtime")
	entries, readErr := os.ReadDir(runtimeDir)
	if readErr != nil && !errors.Is(readErr, os.ErrNotExist) {
		t.Fatalf("read runtime dir: %v", readErr)
	}
	if len(entries) != 0 {
		t.Fatalf("failed handshake left session directories: %v", entries)
	}
}

func TestWaitProcessExitIsBounded(t *testing.T) {
	never := make(chan struct{})
	start := time.Now()
	if waitProcessExit(never, 20*time.Millisecond) {
		t.Fatal("waitProcessExit reported an open channel as done")
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("waitProcessExit waited %s, want bounded", elapsed)
	}
	closed := make(chan struct{})
	close(closed)
	if !waitProcessExit(closed, time.Second) {
		t.Fatal("waitProcessExit missed a closed channel")
	}
}

func TestBuildCompanionAuthPrivateKeySizeLimit(t *testing.T) {
	dir := t.TempDir()
	oversized := filepath.Join(dir, "oversized.key")
	if err := os.WriteFile(oversized, bytes.Repeat([]byte("A"), (1<<20)+1), 0o600); err != nil {
		t.Fatalf("write oversized key: %v", err)
	}
	if _, err := buildCompanionAuth(ConnectConfig{AuthMethod: "key", KeyPath: oversized}); err == nil || !strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("oversized key err = %v, want size limit error", err)
	}
	exact := filepath.Join(dir, "exact.key")
	if err := os.WriteFile(exact, bytes.Repeat([]byte("B"), 1<<20), 0o600); err != nil {
		t.Fatalf("write exact-limit key: %v", err)
	}
	if _, err := buildCompanionAuth(ConnectConfig{AuthMethod: "key", KeyPath: exact}); err == nil || strings.Contains(err.Error(), "exceeds") {
		t.Fatalf("exact-limit key err = %v, want parse error without size rejection", err)
	}
	small := filepath.Join(dir, "small.key")
	if err := os.WriteFile(small, []byte("not a private key"), 0o600); err != nil {
		t.Fatalf("write small key: %v", err)
	}
	if _, err := buildCompanionAuth(ConnectConfig{AuthMethod: "key", KeyPath: small}); err == nil || !strings.Contains(err.Error(), "cannot parse private key") {
		t.Fatalf("small invalid key err = %v, want parse error", err)
	}
}

func TestTargetArchMapping(t *testing.T) {
	for in, want := range map[string]string{"x86_64": "amd64", "amd64": "amd64", "aarch64": "arm64", "arm64": "arm64"} {
		got, ok := TargetArch(in)
		if !ok || got != want {
			t.Errorf("TargetArch(%q) = %q,%v want %q", in, got, ok, want)
		}
	}
	for _, in := range []string{"", "i386", "riscv64", "armv7l"} {
		if _, ok := TargetArch(in); ok {
			t.Errorf("TargetArch(%q) unexpectedly supported", in)
		}
	}
}

type mockSSHStdin struct {
	writeStarted chan struct{}
	unblock      chan struct{}
	unblockOnce  sync.Once
	inWrite      atomic.Int32
	inClose      atomic.Int32
	overlap      atomic.Bool
	writeCalls   atomic.Int32
	closeCalls   atomic.Int32
}

func (m *mockSSHStdin) Write(p []byte) (int, error) {
	m.writeCalls.Add(1)
	if m.inClose.Load() > 0 {
		m.overlap.Store(true)
	}
	m.inWrite.Add(1)
	defer m.inWrite.Add(-1)
	select {
	case m.writeStarted <- struct{}{}:
	default:
	}
	<-m.unblock
	return len(p), nil
}

func (m *mockSSHStdin) Close() error {
	m.closeCalls.Add(1)
	if m.inWrite.Load() > 0 {
		m.overlap.Store(true)
	}
	m.inClose.Add(1)
	defer m.inClose.Add(-1)
	return nil
}

func (m *mockSSHStdin) release() {
	m.unblockOnce.Do(func() { close(m.unblock) })
}

func TestSSHStdinWriteCloserSerializesWriteAndClose(t *testing.T) {
	raw := &mockSSHStdin{
		writeStarted: make(chan struct{}, 1),
		unblock:      make(chan struct{}),
	}
	var abortCalls atomic.Int32
	w := newSSHStdinWriteCloser(raw, func() {
		abortCalls.Add(1)
		raw.release()
	})

	writeDone := make(chan error, 1)
	go func() {
		_, err := w.Write([]byte("hello"))
		writeDone <- err
	}()

	select {
	case <-raw.writeStarted:
	case <-time.After(time.Second):
		t.Fatal("Write did not enter underlying stdin")
	}

	// Close while Write is blocked: must invoke abort instead of calling
	// underlying Close concurrently, then the returning Write closes once.
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := <-writeDone; err != nil {
		t.Fatalf("Write returned err = %v, want nil", err)
	}
	if abortCalls.Load() != 1 {
		t.Fatalf("abortCalls = %d, want 1", abortCalls.Load())
	}
	if raw.overlap.Load() {
		t.Fatal("underlying Write and Close overlapped")
	}
	if raw.closeCalls.Load() != 1 {
		t.Fatalf("closeCalls = %d, want 1", raw.closeCalls.Load())
	}

	// Second Close is a no-op.
	if err := w.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if raw.closeCalls.Load() != 1 {
		t.Fatalf("closeCalls after second Close = %d, want 1", raw.closeCalls.Load())
	}

	// Write after Close returns io.EOF without touching underlying stdin.
	writesBefore := raw.writeCalls.Load()
	n, err := w.Write([]byte("after"))
	if n != 0 || !errors.Is(err, io.EOF) {
		t.Fatalf("Write after Close = (%d, %v), want (0, io.EOF)", n, err)
	}
	if raw.writeCalls.Load() != writesBefore {
		t.Fatal("Write after Close reached underlying stdin")
	}
}

func TestSSHStdinWriteCloserNonBlockingAbortDoesNotDeadlock(t *testing.T) {
	raw := &mockSSHStdin{
		writeStarted: make(chan struct{}, 1),
		unblock:      make(chan struct{}),
	}
	abortEntered := make(chan struct{}, 1)
	abortRelease := make(chan struct{})
	w := newSSHStdinWriteCloser(raw, func() {
		go func() {
			select {
			case abortEntered <- struct{}{}:
			default:
			}
			<-abortRelease
			raw.release()
		}()
	})

	writeDone := make(chan error, 1)
	go func() {
		_, err := w.Write([]byte("blocked"))
		writeDone <- err
	}()

	select {
	case <-raw.writeStarted:
	case <-time.After(time.Second):
		t.Fatal("Write did not enter underlying stdin")
	}

	// Simulate ch.writeMu contention: abort blocks until abortRelease closes.
	closeDone := make(chan error, 1)
	go func() { closeDone <- w.Close() }()
	select {
	case err := <-closeDone:
		if err != nil {
			t.Fatalf("Close returned err = %v, want nil", err)
		}
	case <-time.After(500 * time.Millisecond):
		close(abortRelease)
		t.Fatal("Close deadlocked while Write and abort were both blocked")
	}

	select {
	case <-abortEntered:
	case <-time.After(time.Second):
		close(abortRelease)
		t.Fatal("non-blocking abort did not start")
	}

	close(abortRelease)
	select {
	case err := <-writeDone:
		if err != nil {
			t.Fatalf("Write returned err = %v, want nil", err)
		}
	case <-time.After(time.Second):
		t.Fatal("Write did not unblock after abort completed")
	}
	if raw.overlap.Load() {
		t.Fatal("underlying Write and Close overlapped")
	}
	if raw.closeCalls.Load() != 1 {
		t.Fatalf("closeCalls = %d, want 1", raw.closeCalls.Load())
	}
}
