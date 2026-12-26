package thumbhelper

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

func isSafeRemotePathByte(c byte) bool {
	return (c >= 'A' && c <= 'Z') ||
		(c >= 'a' && c <= 'z') ||
		(c >= '0' && c <= '9') ||
		c == '.' || c == '_' || c == '/' || c == '-'
}

func isSafeArch(s string) bool {
	if s == "" {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !((c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_') {
			return false
		}
	}
	return true
}

const (
	// maxPrivateKeyFileBytes bounds how much of a configured private key file
	// is read into memory; anything larger is rejected before parsing.
	maxPrivateKeyFileBytes = 1 << 20
	// handshakeExitWait bounds how long Start waits for a helper to exit after
	// a failed handshake before returning (SSH cleanup still runs via defers).
	handshakeExitWait = 250 * time.Millisecond
	// helperExitWait is how long Close lets the helper exit cleanly before
	// terminating it; terminateExitWait bounds the wait after termination.
	helperExitWait    = 700 * time.Millisecond
	terminateExitWait = 250 * time.Millisecond
)

// Start deploys the embedded helper for the remote machine's architecture,
// verifies the readback, executes it with fixed arguments and completes the
// protocol handshake on a companion SSH connection pinned to cfg.PinnedHostKey.
func (p *EmbeddedProvider) Start(ctx context.Context, cfg ConnectConfig) (Session, error) {
	if p == nil || p.manifestErr != nil {
		if p != nil && p.manifestErr != nil {
			return nil, p.manifestErr
		}
		return nil, errors.New("thumbnail helper is unavailable")
	}
	settings, err := cfg.Settings.Normalize()
	if err != nil {
		return nil, err
	}
	if cfg.Username == "" || strings.EqualFold(strings.TrimSpace(cfg.Username), "root") {
		return nil, errors.New("thumbnail helper refuses the root account")
	}
	if len(cfg.PinnedHostKey) == 0 || cfg.PinnedKeyType == "" {
		return nil, errors.New("main connection did not provide a pinned server host key")
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 15 * time.Second
	}
	if ctx == nil {
		ctx = context.Background()
	}
	startCtx, cancel := context.WithTimeout(ctx, cfg.Timeout)
	defer cancel()

	sshClient, err := dialPinnedSSH(startCtx, cfg)
	if err != nil {
		return nil, err
	}
	// Until the session takes ownership, canceling the start context closes
	// the companion transport so a blocked setup call cannot hang forever.
	stopSetupWatch := context.AfterFunc(startCtx, func() { _ = sshClient.Close() })
	setupOK := false
	defer func() {
		if !setupOK {
			stopSetupWatch()
			_ = sshClient.Close()
		}
	}()

	arch, err := probeArchitecture(startCtx, sshClient)
	if err != nil {
		return nil, err
	}
	binary, target, err := p.binaryForArch(arch)
	if err != nil {
		return nil, err
	}
	sf, err := sftp.NewClient(sshClient, sftp.UseConcurrentWrites(true))
	if err != nil {
		return nil, fmt.Errorf("start companion SFTP: %w", err)
	}
	sftpOwned := true
	defer func() {
		if sftpOwned {
			_ = sf.Close()
		}
	}()

	install, err := deployHelper(sf, binary, target)
	if err != nil {
		if install.sessionDir != "" {
			install.cleanup()
		}
		return nil, err
	}
	defer func() {
		if !setupOK {
			install.cleanup()
		}
	}()

	process, err := sshClient.NewSession()
	if err != nil {
		return nil, fmt.Errorf("open helper exec channel: %w", err)
	}
	rawStdin, err := process.StdinPipe()
	if err != nil {
		_ = process.Close()
		return nil, fmt.Errorf("helper stdin: %w", err)
	}
	stdin := newSSHStdinWriteCloser(rawStdin, func() { go func() { _ = process.Close() }() })
	stdout, err := process.StdoutPipe()
	if err != nil {
		_ = process.Close()
		return nil, fmt.Errorf("helper stdout: %w", err)
	}
	stderr, err := process.StderrPipe()
	if err != nil {
		_ = process.Close()
		return nil, fmt.Errorf("helper stderr: %w", err)
	}
	stderrTail := &tailBuffer{max: 2048}
	go func() { _, _ = io.Copy(stderrTail, stderr) }()

	// binaryPath is limited to [A-Za-z0-9._/-] and the arguments are fixed;
	// no remote path from the user's listing or any user input is included.
	command := "exec " + install.binaryPath + " --stdio"
	if err := process.Start(command); err != nil {
		_ = process.Close()
		return nil, fmt.Errorf("start helper: %w", err)
	}
	proto, err := newStdioSession(startCtx, stdin, stdout, p.manifest, settings, target.SHA256)
	if err != nil {
		_ = stdin.Close()
		_ = process.Close()
		// A helper that ignores EOF/channel close must not block Start in
		// Wait; the deferred unwinding still cleans the install through SFTP
		// before closing SFTP and finally SSH, which unblocks this Wait.
		waitDone := startProcessWait(process)
		waitProcessExit(waitDone, handshakeExitWait)
		msg := strings.TrimSpace(stderrTail.String())
		if msg != "" {
			return nil, fmt.Errorf("%w (helper stderr: %s)", err, msg)
		}
		return nil, err
	}

	if !stopSetupWatch() {
		ctxErr := startCtx.Err()
		if ctxErr == nil {
			ctxErr = context.Canceled
		}
		proto.fail(ctxErr)
		_ = stdin.Close()
		_ = process.Close()
		waitDone := startProcessWait(process)
		waitProcessExit(waitDone, handshakeExitWait)
		return nil, ctxErr
	}
	setupOK = true
	sftpOwned = false
	return &embeddedSession{
		stdio:      proto,
		ssh:        sshClient,
		sftp:       sf,
		process:    process,
		stdin:      stdin,
		stderrTail: stderrTail,
		install:    install,
	}, nil
}

func deployHelper(sf *sftp.Client, binary []byte, target ManifestTarget) (installRecord, error) {
	home, err := sf.RealPath(".")
	if err != nil {
		return installRecord{}, fmt.Errorf("resolve remote home: %w", err)
	}
	home = path.Clean(home)
	if !validSafeRemotePath(home) {
		return installRecord{}, fmt.Errorf("remote home path contains unsupported characters")
	}
	if err := ensureManagedDirs(sf, home); err != nil {
		return installRecord{}, err
	}
	sessionName, err := randomSessionName()
	if err != nil {
		return installRecord{}, err
	}
	sessionDir := path.Join(home, ".cache/linux-file-look/runtime", sessionName)
	binaryPath := path.Join(sessionDir, "lfl-thumb-helper")
	if err := sf.Mkdir(sessionDir); err != nil {
		return installRecord{}, fmt.Errorf("create private helper session directory: %w", err)
	}
	install := installRecord{sf: sf, binaryPath: binaryPath, sessionDir: sessionDir}
	if err := sf.Chmod(sessionDir, 0o700); err != nil {
		return install, fmt.Errorf("secure helper session directory: %w", err)
	}
	if err := verifyPrivateDir(sf, sessionDir); err != nil {
		return install, err
	}
	if err := uploadExclusive(sf, binaryPath, binary, 0o700); err != nil {
		return install, err
	}
	if err := verifyReadback(sf, binaryPath, binary, target); err != nil {
		return install, err
	}
	return install, nil
}

type installRecord struct {
	sf         *sftp.Client
	binaryPath string
	sessionDir string
}

func (r installRecord) cleanup() {
	if r.sf == nil {
		return
	}
	_ = r.sf.Remove(r.binaryPath)
	_ = r.sf.RemoveDirectory(r.sessionDir)
}

type embeddedSession struct {
	stdio      *stdioSession
	ssh        *ssh.Client
	sftp       *sftp.Client
	process    *ssh.Session
	stdin      io.WriteCloser
	stderrTail *tailBuffer
	install    installRecord
	closeOnce  sync.Once
	closeErr   error
}

func startProcessWait(process *ssh.Session) <-chan struct{} {
	done := make(chan struct{})
	go func() {
		_ = process.Wait()
		close(done)
	}()
	return done
}

func waitProcessExit(done <-chan struct{}, timeout time.Duration) bool {
	select {
	case <-done:
		return true
	case <-time.After(timeout):
		return false
	}
}

// RemoteVersion implements Session using the identity confirmed in hello_ack.
func (s *embeddedSession) RemoteVersion() string { return s.stdio.RemoteVersion() }

// RemoteBuildID implements Session using the identity confirmed in hello_ack.
func (s *embeddedSession) RemoteBuildID() string { return s.stdio.RemoteBuildID() }

// Capabilities implements CapabilitySession.
func (s *embeddedSession) Capabilities() uint32 { return s.stdio.Capabilities() }

func (s *embeddedSession) Thumbnail(ctx context.Context, req Request) (Result, error) {
	return s.stdio.Thumbnail(ctx, req)
}

// ImagePreview implements ImagePreviewer.
func (s *embeddedSession) ImagePreview(ctx context.Context, req ImagePreviewRequest) (ImagePreviewResult, error) {
	return s.stdio.ImagePreview(ctx, req)
}

// ProbeRead implements ProbeReader.
func (s *embeddedSession) ProbeRead(ctx context.Context, req ProbeReadRequest) (ProbeReadResult, error) {
	return s.stdio.ProbeRead(ctx, req)
}

// OpenStream implements StreamReader.
func (s *embeddedSession) OpenStream(ctx context.Context, req StreamReadRequest) (StreamHandle, error) {
	return s.stdio.OpenStream(ctx, req)
}

// ListDir implements DirLister.
func (s *embeddedSession) ListDir(ctx context.Context, path string) (ListDirResult, error) {
	return s.stdio.ListDir(ctx, path)
}

// VideoProbe implements VideoProber.
func (s *embeddedSession) VideoProbe(ctx context.Context, req VideoProbeRequest) (VideoProbeResult, error) {
	return s.stdio.VideoProbe(ctx, req)
}

func (s *embeddedSession) CacheStats(ctx context.Context) (CacheStats, error) {
	return s.stdio.CacheStats(ctx)
}

func (s *embeddedSession) ClearCache(ctx context.Context) (ClearResult, error) {
	return s.stdio.ClearCache(ctx)
}

// Close asks the helper to exit, terminates it if it wedges, then removes this
// session's uploaded executable and private directory through SFTP while the
// companion SSH connection is still alive, and only then closes SFTP and SSH.
func (s *embeddedSession) Close() error {
	if s == nil {
		return nil
	}
	s.closeOnce.Do(func() {
		_ = s.stdio.shutdown()
		_ = s.stdin.Close()
		waitDone := startProcessWait(s.process)
		if !waitProcessExit(waitDone, helperExitWait) {
			// Kill the helper first, but keep SFTP/SSH open: remote cleanup
			// below needs the companion connection.
			_ = s.process.Signal(ssh.SIGKILL)
			_ = s.process.Close()
			waitProcessExit(waitDone, terminateExitWait)
		}
		// Cleanup happens before closing SFTP and SSH; the helper normally
		// unlinks itself too, so missing entries are expected and harmless.
		s.install.cleanup()
		_ = s.sftp.Close()
		s.closeErr = s.ssh.Close()
		// Closing SSH unblocks process.Wait even if the helper never answered.
		waitProcessExit(waitDone, terminateExitWait)
	})
	return s.closeErr
}

// sshStdinWriteCloser prevents concurrent Write and Close calls on an
// x/crypto/ssh session stdin pipe. It assumes a single writer goroutine
// (stdioSession.writerLoop). ssh.(*channel) reads sentEOF in WriteExtended
// and mutates it in CloseWrite without synchronization, so closing the pipe
// from readLoop while writerLoop is inside Write is a data race. When Close
// arrives during an active Write, it invokes abort (which callers must keep
// non-blocking, e.g. closing the SSH channel in a goroutine so it cannot
// deadlock on ch.writeMu contention) to unblock the Write, and lets the
// returning Write call Close exactly once.
type sshStdinWriteCloser struct {
	mu       sync.Mutex
	stdin    io.WriteCloser
	abort    func()
	writing  bool
	closed   bool
	didClose bool
}

func newSSHStdinWriteCloser(stdin io.WriteCloser, abort func()) io.WriteCloser {
	return &sshStdinWriteCloser{stdin: stdin, abort: abort}
}

func (w *sshStdinWriteCloser) Write(p []byte) (int, error) {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return 0, io.EOF
	}
	w.writing = true
	w.mu.Unlock()

	n, err := w.stdin.Write(p)

	w.mu.Lock()
	w.writing = false
	closeNow := w.closed && !w.didClose
	if closeNow {
		w.didClose = true
	}
	w.mu.Unlock()

	if closeNow {
		_ = w.stdin.Close()
	}
	return n, err
}

func (w *sshStdinWriteCloser) Close() error {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return nil
	}
	w.closed = true
	if w.writing {
		abort := w.abort
		w.mu.Unlock()
		if abort != nil {
			abort()
		}
		return nil
	}
	w.didClose = true
	w.mu.Unlock()
	return w.stdin.Close()
}

func dialPinnedSSH(ctx context.Context, cfg ConnectConfig) (*ssh.Client, error) {
	auth, err := buildCompanionAuth(cfg)
	if err != nil {
		return nil, err
	}
	host := strings.TrimSpace(cfg.Host)
	host = strings.TrimSuffix(strings.TrimPrefix(host, "["), "]")
	if host == "" {
		return nil, errors.New("thumbnail helper: empty host")
	}
	port := cfg.Port
	if port == 0 {
		port = 22
	}
	addr := net.JoinHostPort(host, strconv.Itoa(port))
	pinned := append([]byte(nil), cfg.PinnedHostKey...)
	keyType := cfg.PinnedKeyType
	check := func(hostname string, remote net.Addr, key ssh.PublicKey) error {
		if key.Type() != keyType || !bytes.Equal(key.Marshal(), pinned) {
			return errors.New("companion host key does not match the main connection's pinned key")
		}
		return nil
	}
	sshCfg := &ssh.ClientConfig{
		User:            cfg.Username,
		Auth:            auth,
		HostKeyCallback: check,
		Timeout:         cfg.Timeout,
	}
	dialer := &net.Dialer{Timeout: cfg.Timeout, KeepAlive: 30 * time.Second}
	nc, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("companion dial: %w", err)
	}
	deadline := time.Now().Add(cfg.Timeout)
	if d, ok := ctx.Deadline(); ok && d.Before(deadline) {
		deadline = d
	}
	_ = nc.SetDeadline(deadline)
	stopWatch := context.AfterFunc(ctx, func() { _ = nc.Close() })
	conn, chans, reqs, err := ssh.NewClientConn(nc, addr, sshCfg)
	if err != nil {
		stopWatch()
		_ = nc.Close()
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, fmt.Errorf("companion SSH handshake: %w", err)
	}
	if !stopWatch() {
		_ = conn.Close()
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, context.Canceled
	}
	_ = nc.SetDeadline(time.Time{})
	return ssh.NewClient(conn, chans, reqs), nil
}

func buildCompanionAuth(cfg ConnectConfig) ([]ssh.AuthMethod, error) {
	switch cfg.AuthMethod {
	case "password":
		if cfg.Password == "" {
			return nil, errors.New("thumbnail helper: missing password")
		}
		return []ssh.AuthMethod{ssh.Password(cfg.Password)}, nil
	case "key":
		if cfg.KeyPath == "" {
			return nil, errors.New("thumbnail helper: missing key path")
		}
		keyBytes, err := readPrivateKeyFile(cfg.KeyPath)
		if err != nil {
			return nil, fmt.Errorf("thumbnail helper: read private key: %w", err)
		}
		defer clear(keyBytes)
		var signer ssh.Signer
		if cfg.KeyPassphrase == "" {
			signer, err = ssh.ParsePrivateKey(keyBytes)
		} else {
			pass := []byte(cfg.KeyPassphrase)
			defer clear(pass)
			signer, err = ssh.ParsePrivateKeyWithPassphrase(keyBytes, pass)
		}
		if err != nil {
			return nil, errors.New("thumbnail helper: cannot parse private key")
		}
		return []ssh.AuthMethod{ssh.PublicKeys(signer)}, nil
	default:
		return nil, errors.New("thumbnail helper: unsupported auth method")
	}
}

// readPrivateKeyFile reads at most maxPrivateKeyFileBytes from name using a
// single bounded buffer for regular files so private key material is not left
// in discarded growth slices. Oversized files are rejected without loading them
// into memory.
func readPrivateKeyFile(name string) ([]byte, error) {
	f, err := os.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if info, statErr := f.Stat(); statErr == nil && info.Mode().IsRegular() {
		if info.Size() > maxPrivateKeyFileBytes {
			return nil, fmt.Errorf("private key file exceeds %d bytes", maxPrivateKeyFileBytes)
		}
		if info.Size() >= 0 {
			capSize := int(info.Size()) + 1
			buf := make([]byte, capSize)
			n, readErr := io.ReadFull(f, buf)
			if readErr == nil {
				clear(buf)
				return nil, fmt.Errorf("private key file exceeds %d bytes", maxPrivateKeyFileBytes)
			}
			if readErr != io.EOF && readErr != io.ErrUnexpectedEOF {
				clear(buf)
				return nil, readErr
			}
			return buf[:n], nil
		}
	}
	data, err := io.ReadAll(io.LimitReader(f, maxPrivateKeyFileBytes+1))
	if err != nil {
		clear(data[:cap(data)])
		return nil, err
	}
	if len(data) > maxPrivateKeyFileBytes {
		clear(data[:cap(data)])
		return nil, fmt.Errorf("private key file exceeds %d bytes", maxPrivateKeyFileBytes)
	}
	return data, nil
}

// probeArchitecture runs only fixed, input-free commands. No remote path or
// user-provided text is ever part of these command strings.
func probeArchitecture(ctx context.Context, client *ssh.Client) (string, error) {
	var lastErr error
	for _, command := range []string{"/bin/uname -m", "/usr/bin/uname -m"} {
		out, err := runFixedCommand(ctx, client, command, 64)
		if err != nil {
			lastErr = err
			if ctx.Err() != nil {
				return "", ctx.Err()
			}
			continue
		}
		machine := strings.TrimSpace(string(out))
		if !isSafeArch(machine) {
			return "", fmt.Errorf("unrecognized remote architecture %q", machine)
		}
		arch, ok := TargetArch(machine)
		if !ok {
			return "", fmt.Errorf("unsupported remote architecture %q", machine)
		}
		return arch, nil
	}
	return "", fmt.Errorf("cannot probe remote architecture: %w", lastErr)
}

func runFixedCommand(ctx context.Context, client *ssh.Client, command string, maxOut int) ([]byte, error) {
	sess, err := client.NewSession()
	if err != nil {
		return nil, err
	}
	defer sess.Close()
	buf := &limitedBuffer{max: maxOut}
	sess.Stdout = buf
	sess.Stderr = io.Discard
	if err := sess.Start(command); err != nil {
		return nil, err
	}
	done := make(chan error, 1)
	go func() { done <- sess.Wait() }()
	select {
	case err := <-done:
		if err != nil {
			return nil, err
		}
		return buf.Bytes(), nil
	case <-ctx.Done():
		_ = sess.Close()
		return nil, ctx.Err()
	}
}

type limitedBuffer struct {
	buf bytes.Buffer
	max int
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.buf.Len()+len(p) > b.max {
		return 0, errors.New("command output exceeds limit")
	}
	return b.buf.Write(p)
}

func (b *limitedBuffer) Bytes() []byte { return append([]byte(nil), b.buf.Bytes()...) }

type tailBuffer struct {
	mu  sync.Mutex
	max int
	b   []byte
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.max <= 0 {
		return len(p), nil
	}
	if len(p) >= t.max {
		if cap(t.b) < t.max {
			t.b = make([]byte, t.max)
		} else {
			t.b = t.b[:t.max]
		}
		copy(t.b, p[len(p)-t.max:])
		return len(p), nil
	}
	if total := len(t.b) + len(p); total > t.max {
		keep := t.max - len(p)
		copy(t.b, t.b[len(t.b)-keep:])
		t.b = append(t.b[:keep], p...)
		return len(p), nil
	}
	t.b = append(t.b, p...)
	return len(p), nil
}

func (t *tailBuffer) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return string(t.b)
}

func validSafeRemotePath(p string) bool {
	if p == "/" || !ValidCanonicalPath(p) {
		return false
	}
	for i := 0; i < len(p); i++ {
		if !isSafeRemotePathByte(p[i]) {
			return false
		}
	}
	return true
}

func randomSessionName() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("generate helper session id: %w", err)
	}
	return "s-" + hex.EncodeToString(b[:]), nil
}

func ensureManagedDirs(sf *sftp.Client, home string) error {
	// The user's .cache directory may pre-exist with conventional 0755
	// permissions; we require it to be a real directory (never a symlink)
	// and create every directory we own as 0700.
	base := path.Join(home, ".cache")
	if err := ensureRealDir(sf, base, false); err != nil {
		return fmt.Errorf("unsafe or unavailable remote .cache directory: %w", err)
	}
	for _, p := range []string{
		path.Join(base, "linux-file-look"),
		path.Join(base, "linux-file-look", "runtime"),
	} {
		if err := ensureRealDir(sf, p, true); err != nil {
			return fmt.Errorf("unsafe helper runtime directory: %w", err)
		}
	}
	return nil
}

func ensureRealDir(sf *sftp.Client, p string, requirePrivate bool) error {
	fi, err := sf.Lstat(p)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) && !errors.Is(err, sftp.ErrSSHFxNoSuchFile) {
			return err
		}
		if mkErr := sf.Mkdir(p); mkErr != nil {
			fi, err = sf.Lstat(p)
			if err != nil {
				return mkErr
			}
		} else {
			if chErr := sf.Chmod(p, 0o700); chErr != nil {
				return chErr
			}
			fi, err = sf.Lstat(p)
			if err != nil {
				return err
			}
		}
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
		return fmt.Errorf("not a real directory")
	}
	if requirePrivate && fi.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("directory permissions %04o are not private", fi.Mode().Perm())
	}
	return nil
}

func verifyPrivateDir(sf *sftp.Client, p string) error {
	fi, err := sf.Lstat(p)
	if err != nil {
		return err
	}
	if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() || fi.Mode().Perm() != 0o700 {
		return fmt.Errorf("helper session directory is not a private 0700 directory")
	}
	return nil
}

func uploadExclusive(sf *sftp.Client, p string, data []byte, mode os.FileMode) error {
	f, err := sf.OpenFile(p, os.O_WRONLY|os.O_CREATE|os.O_EXCL)
	if err != nil {
		return fmt.Errorf("create helper executable exclusively: %w", err)
	}
	closed := false
	ok := false
	defer func() {
		if !closed {
			_ = f.Close()
		}
		if !ok {
			_ = sf.Remove(p)
		}
	}()
	if err := f.Chmod(mode); err != nil {
		return fmt.Errorf("chmod helper executable: %w", err)
	}
	if _, err := f.Write(data); err != nil {
		return fmt.Errorf("upload helper executable: %w", err)
	}
	closed = true
	if err := f.Close(); err != nil {
		return fmt.Errorf("close uploaded helper: %w", err)
	}
	ok = true
	return nil
}

func verifyReadback(sf *sftp.Client, p string, want []byte, target ManifestTarget) error {
	f, err := sf.Open(p)
	if err != nil {
		return fmt.Errorf("read back helper: %w", err)
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, io.LimitReader(f, int64(len(want))+1))
	if err != nil {
		return fmt.Errorf("hash helper readback: %w", err)
	}
	got := hex.EncodeToString(h.Sum(nil))
	if n != int64(len(want)) || n != target.Size || got != target.SHA256 {
		return fmt.Errorf("helper readback mismatch: size=%d sha256=%s", n, got)
	}
	// The manifest digest and the embedded bytes were already checked when
	// the provider loaded; comparing the readback digest to both is enough.
	sum := sha256.Sum256(want)
	if hex.EncodeToString(sum[:]) != target.SHA256 {
		return errors.New("embedded helper digest changed after manifest validation")
	}
	return nil
}
