// Package sftpfs implements the read-only remote filesystem contract on top
// of an SSH + SFTP session.
//
// The FS implementation deliberately exposes no SFTP write operation and never
// executes remote commands. Host keys are always verified against a known_hosts
// file; first-use confirmation is delegated to a HostKeyPrompt. A user can
// explicitly open an interactive shell on the same authenticated SSH transport
// through OpenShell (shell.go); browsing and file operations never call it.
package sftpfs

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"linux-file-look/internal/remote"
)

// Authentication method identifiers accepted by Config.AuthMethod.
const (
	AuthPassword = "password"
	AuthKey      = "key"

	// Aliases with more explicit names; both spellings are accepted.
	AuthMethodPassword = AuthPassword
	AuthMethodKey      = AuthKey
)

const (
	// DefaultPort is used when Config.Port is zero.
	DefaultPort = 22
	// DefaultTimeout bounds Dial (TCP connect, SSH handshake, SFTP init) when
	// Config.Timeout is not positive.
	DefaultTimeout = 15 * time.Second

	// HostKeyNotSavedWarning is reported by Client.HostKeyWarning when a
	// newly trusted host key could not be appended to known_hosts. The
	// connection is still allowed for this session, but the user will be
	// prompted again next time.
	HostKeyNotSavedWarning = "主机指纹未能保存，下次会再次询问"

	// maxPrivateKeyBytes bounds how much of a local private-key file is read
	// into memory during key authentication.
	maxPrivateKeyBytes = 1 << 20
)

// SSH application-level keepalive settings. Tests may shorten these package
// variables to exercise the loop deterministically.
var (
	sshKeepaliveInterval    = 30 * time.Second
	sshKeepaliveTimeout     = 10 * time.Second
	sshKeepaliveMaxFailures = 3
)

// Config describes one SFTP connection. Password and KeyPassphrase are
// secrets: they are never logged, never embedded in returned errors, and are
// redacted by String/GoString.
type Config struct {
	Host           string
	Port           int
	Username       string
	AuthMethod     string // AuthPassword ("password") or AuthKey ("key")
	Password       string
	KeyPath        string
	KeyPassphrase  string
	KnownHostsPath string
	Timeout        time.Duration
	Logger         *log.Logger // optional; receives rate-limited slow-op logs
}

// String implements fmt.Stringer with secrets redacted.
func (c Config) String() string {
	const redacted = "[REDACTED]"
	return fmt.Sprintf(
		"sftpfs.Config{Host:%q, Port:%d, Username:%q, AuthMethod:%q, Password:%q, KeyPath:%q, KeyPassphrase:%q, KnownHostsPath:%q, Timeout:%s}",
		c.Host, c.Port, c.Username, c.AuthMethod,
		redacted, c.KeyPath, redacted, c.KnownHostsPath, c.Timeout,
	)
}

// GoString implements fmt.GoStringer with secrets redacted.
func (c Config) GoString() string { return c.String() }

// HostKeyInfo is the information shown to the user before trusting a host
// key for the first time.
type HostKeyInfo struct {
	Host        string
	Port        int
	Algorithm   string
	Fingerprint string
}

// Address returns the address shown to the user: "host:port" for the default
// port 22 and the OpenSSH known_hosts form "[host]:port" for any other port.
// IPv6 literals are bracketed in both cases.
func (h HostKeyInfo) Address() string {
	host := strings.TrimSuffix(strings.TrimPrefix(h.Host, "["), "]")
	port := h.Port
	if port == 0 {
		port = DefaultPort
	}
	portText := strconv.Itoa(port)
	if port == DefaultPort {
		if strings.Contains(host, ":") {
			return net.JoinHostPort(host, portText)
		}
		return host + ":" + portText
	}
	return "[" + host + "]:" + portText
}

// String renders the address, key algorithm and SHA-256 fingerprint.
func (h HostKeyInfo) String() string {
	return fmt.Sprintf("%s (%s) %s", h.Address(), h.Algorithm, h.Fingerprint)
}

// HostKeyPrompt decides whether an unknown host key should be trusted for
// this and future connections. It must return promptly when ctx is done.
// Returning (false, nil) or an error rejects the connection.
type HostKeyPrompt func(ctx context.Context, info HostKeyInfo) (bool, error)

// Client is a read-only SFTP connection. It implements remote.FS and
// io.Closer and is safe for concurrent use.
type Client struct {
	ssh  *ssh.Client
	sftp *sftp.Client

	closed    atomic.Bool
	closeOnce sync.Once
	closeErr  error

	keepaliveStop chan struct{}
	keepaliveDone chan struct{}

	warningMu sync.Mutex
	warning   string

	keyMu     sync.RWMutex
	serverKey ssh.PublicKey

	obs *opObserver
}

var (
	_ remote.FS     = (*Client)(nil)
	_ io.Closer     = (*Client)(nil)
	_ remote.Reader = (*fileReader)(nil)
)

var errClientClosed = fmt.Errorf("sftpfs: client is closed: %w", net.ErrClosed)

// HostKeyWarning reports a non-fatal problem persisting a newly trusted host
// key. It is empty when the key was verified or saved normally.
func (c *Client) HostKeyWarning() string {
	if c == nil {
		return ""
	}
	c.warningMu.Lock()
	defer c.warningMu.Unlock()
	return c.warning
}

// HostKeySaveWarning is an alias for HostKeyWarning.
func (c *Client) HostKeySaveWarning() string { return c.HostKeyWarning() }

func (c *Client) setWarning(text string) {
	c.warningMu.Lock()
	c.warning = text
	c.warningMu.Unlock()
}

// ServerKey returns the server host key accepted during the SSH handshake.
// The optional thumbnail helper pins this exact key on its companion
// connection instead of prompting or consulting a second trust store.
func (c *Client) ServerKey() ssh.PublicKey {
	if c == nil {
		return nil
	}
	c.keyMu.RLock()
	defer c.keyMu.RUnlock()
	return c.serverKey
}

func (c *Client) setServerKey(key ssh.PublicKey) {
	if c == nil || key == nil {
		return
	}
	c.keyMu.Lock()
	c.serverKey = key
	c.keyMu.Unlock()
}

// Stats returns a snapshot of SFTP operation counters for this client.
func (c *Client) Stats() ClientStats {
	if c == nil {
		return ClientStats{}
	}
	return c.obs.stats()
}

// closeTransport closes the SSH transport and SFTP session once. The
// keepalive goroutine calls it with waitKeepalive=false so it never waits on
// itself; external Close calls wait for that goroutine to exit.
func (c *Client) closeTransport(waitKeepalive bool) error {
	if c == nil {
		return nil
	}
	c.closeOnce.Do(func() {
		start := c.obs.begin()
		c.closed.Store(true)
		if c.keepaliveStop != nil {
			close(c.keepaliveStop)
		}
		if c.ssh != nil {
			c.closeErr = c.ssh.Close()
		}
		if c.sftp != nil {
			// Closing the SSH transport first guarantees that any blocked
			// SFTP request is released; the SFTP session teardown is then
			// purely local and its secondary error is not useful.
			_ = c.sftp.Close()
		}
		c.obs.record("close", start, 0, -1, c.closeErr)
	})
	if waitKeepalive && c.keepaliveDone != nil {
		<-c.keepaliveDone
	}
	return c.closeErr
}

// Close closes the SSH transport and the SFTP session. It is safe to call
// multiple times and from multiple goroutines; subsequent calls return the
// first result. Closing the transport also unblocks any in-flight SFTP call.
func (c *Client) Close() error {
	return c.closeTransport(true)
}

func validateAndNormalizeDialConfig(cfg Config) (host string, port int, timeout time.Duration, err error) {
	host = normalizeHost(cfg.Host)
	if host == "" {
		return "", 0, 0, remote.Wrap(remote.KindOther, "config", errors.New("主机不能为空"))
	}
	port = cfg.Port
	if port == 0 {
		port = DefaultPort
	}
	if port < 1 || port > 65535 {
		return "", 0, 0, remote.Wrap(remote.KindOther, "config", fmt.Errorf("端口无效: %d", cfg.Port))
	}
	if cfg.Username == "" {
		return "", 0, 0, remote.Wrap(remote.KindOther, "config", errors.New("用户名不能为空"))
	}
	if cfg.KnownHostsPath == "" {
		return "", 0, 0, remote.Wrap(remote.KindOther, "config", errors.New("known_hosts 路径不能为空"))
	}
	timeout = cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	return host, port, timeout, nil
}

// Dial opens an SSH connection, authenticates, verifies the host key and
// starts an SFTP session. It never disables host key verification and never
// checks credentials other than those in cfg.
func Dial(ctx context.Context, cfg Config, prompt HostKeyPrompt) (*Client, error) {
	ctx = normalizeContext(ctx)
	if err := ctx.Err(); err != nil {
		return nil, ctxError("dial", err, nil)
	}

	host, port, timeout, err := validateAndNormalizeDialConfig(cfg)
	if err != nil {
		return nil, err
	}

	auth, err := buildAuth(cfg)
	if err != nil {
		return nil, err
	}

	strictCheck, err := loadKnownHostsCallback(cfg.KnownHostsPath)
	if err != nil {
		return nil, remote.Wrap(remote.KindOther, "known_hosts", fmt.Errorf("无法加载 known_hosts: %w", err))
	}

	addr := net.JoinHostPort(host, strconv.Itoa(port))
	client := &Client{obs: newOpObserver(cfg.Logger)}
	state := &hostKeyState{}
	hostKeyCallback := makeHostKeyCallback(hostKeyCallbackParams{
		host:           host,
		port:           port,
		addr:           addr,
		knownHostsPath: cfg.KnownHostsPath,
		ctx:            ctx,
		prompt:         prompt,
		strict:         strictCheck,
		client:         client,
		timeout:        timeout,
		state:          state,
	})

	sshCfg := &ssh.ClientConfig{
		User:            cfg.Username,
		Auth:            auth,
		HostKeyCallback: hostKeyCallback,
		Timeout:         timeout,
	}

	dialer := &net.Dialer{Timeout: timeout, KeepAlive: 30 * time.Second}
	nc, err := dialer.DialContext(ctx, "tcp", addr)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxError("connect", ctxErr, err)
		}
		return nil, classifyDialError("connect", err)
	}
	state.raw = nc

	deadline := time.Now().Add(timeout)
	if ctxDeadline, ok := ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
		deadline = ctxDeadline
	}
	_ = nc.SetDeadline(deadline)
	stopWatch := context.AfterFunc(ctx, func() { _ = nc.Close() })

	fail := func(op string, cause error) (*Client, error) {
		stopWatch()
		_ = nc.Close()
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxError(op, ctxErr, cause)
		}
		return nil, classifyDialError(op, cause)
	}

	sshConn, chans, reqs, err := ssh.NewClientConn(nc, addr, sshCfg)
	if err != nil {
		return fail("handshake", err)
	}
	sshClient := ssh.NewClient(sshConn, chans, reqs)

	sftpClient, err := sftp.NewClient(sshClient, sftp.UseConcurrentWrites(true))
	if err != nil {
		_ = sshClient.Close()
		return fail("sftp-init", err)
	}

	stopped := stopWatch()
	if ctxErr := ctx.Err(); ctxErr != nil || !stopped {
		_ = sshClient.Close()
		_ = sftpClient.Close()
		_ = nc.Close()
		if ctxErr == nil {
			ctxErr = context.Canceled
		}
		return nil, ctxError("dial", ctxErr, nil)
	}
	_ = nc.SetDeadline(time.Time{})

	client.ssh = sshClient
	client.sftp = sftpClient
	client.keepaliveStop = make(chan struct{})
	client.keepaliveDone = make(chan struct{})
	go runSSHKeepalive(
		client.keepaliveStop,
		client.keepaliveDone,
		sshKeepaliveInterval,
		sshKeepaliveTimeout,
		sshKeepaliveMaxFailures,
		func() (bool, error) {
			ok, _, err := sshClient.SendRequest("keepalive@openssh.com", true, nil)
			return ok, err
		},
		func() {
			_ = client.closeTransport(false)
		},
	)
	return client, nil
}

// runSSHKeepalive probes an otherwise idle SSH session at a low fixed rate.
// A negative acknowledgement still proves the peer is responsive and resets
// the failure count; transport errors or unanswered probes count toward the
// consecutive-failure limit. Reaching the limit aborts the transport so
// in-flight and future operations surface KindDisconnected. stop releases all
// timers; a probe blocked in the transport is released by the caller's
// transport close and writes to its buffered result channel.
func runSSHKeepalive(
	stop <-chan struct{},
	done chan<- struct{},
	interval, timeout time.Duration,
	maxFailures int,
	probe func() (bool, error),
	abort func(),
) {
	defer close(done)
	if interval <= 0 || timeout <= 0 || maxFailures <= 0 {
		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	timer := time.NewTimer(timeout)
	stopKeepaliveTimer(timer)
	defer stopKeepaliveTimer(timer)
	failures := 0
	for {
		select {
		case <-stop:
			return
		case <-ticker.C:
		}
		result := make(chan error, 1)
		go func() {
			_, err := probe()
			result <- err
		}()
		timer.Reset(timeout)
		select {
		case <-stop:
			stopKeepaliveTimer(timer)
			return
		case err := <-result:
			stopKeepaliveTimer(timer)
			if err == nil {
				failures = 0
				continue
			}
		case <-timer.C:
		}
		failures++
		if failures >= maxFailures {
			abort()
			return
		}
	}
}

func stopKeepaliveTimer(timer *time.Timer) {
	if !timer.Stop() {
		select {
		case <-timer.C:
		default:
		}
	}
}

func buildAuth(cfg Config) ([]ssh.AuthMethod, error) {
	switch cfg.AuthMethod {
	case AuthPassword:
		return []ssh.AuthMethod{ssh.Password(cfg.Password)}, nil
	case AuthKey:
		keyBytes, err := readPrivateKeyFile(cfg.KeyPath)
		if err != nil {
			return nil, remote.Wrap(remote.KindKeyPassphrase, "read-key", fmt.Errorf("无法读取私钥文件: %w", err))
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
			return nil, remote.Wrap(remote.KindKeyPassphrase, "parse-key", err)
		}
		return []ssh.AuthMethod{ssh.PublicKeys(signer)}, nil
	default:
		return nil, remote.Wrap(remote.KindOther, "config", fmt.Errorf("不支持的认证方式: %q", cfg.AuthMethod))
	}
}

// readPrivateKeyFile reads at most maxPrivateKeyBytes+1 bytes using a single
// bounded buffer for regular files so private key material is not left in
// discarded growth slices. Oversized data and partial reads are wiped before
// returning the error.
func readPrivateKeyFile(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if info, statErr := f.Stat(); statErr == nil && info.Mode().IsRegular() {
		if info.Size() > maxPrivateKeyBytes {
			return nil, fmt.Errorf("私钥文件过大（上限 %d 字节）", maxPrivateKeyBytes)
		}
		if info.Size() >= 0 {
			buf := make([]byte, int(info.Size())+1)
			n, readErr := io.ReadFull(f, buf)
			if readErr == nil {
				clear(buf)
				return nil, fmt.Errorf("私钥文件过大（上限 %d 字节）", maxPrivateKeyBytes)
			}
			if readErr != io.EOF && readErr != io.ErrUnexpectedEOF {
				clear(buf)
				return nil, readErr
			}
			return buf[:n], nil
		}
	}
	data, readErr := io.ReadAll(io.LimitReader(f, maxPrivateKeyBytes+1))
	if readErr != nil {
		clear(data[:cap(data)])
		return nil, readErr
	}
	if len(data) > maxPrivateKeyBytes {
		clear(data[:cap(data)])
		return nil, fmt.Errorf("私钥文件过大（上限 %d 字节）", maxPrivateKeyBytes)
	}
	return data, nil
}

// RealPath resolves p on the server and returns a cleaned absolute POSIX path.
func (c *Client) RealPath(ctx context.Context, p string) (string, error) {
	ctx = normalizeContext(ctx)
	const op = "realpath"
	start := c.obs.begin()
	res, err := callWithContext(ctx, c, op, func() (string, error) {
		return c.sftp.RealPath(p)
	}, nil)
	if err != nil {
		c.obs.record(op, start, 0, -1, err)
		return "", err
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		cerr := ctxError(op, ctxErr, nil)
		c.obs.record(op, start, 0, -1, cerr)
		return "", cerr
	}
	c.obs.record(op, start, 0, -1, nil)
	return normalizeAbsPath(res), nil
}

// List returns the entries of dir, excluding "." and "..". Entries carry
// lstat-style attributes (a symlink is reported as a symlink, not its
// target). The result is sorted by name for deterministic callers.
func (c *Client) List(ctx context.Context, dir string) ([]remote.Entry, error) {
	ctx = normalizeContext(ctx)
	const op = "list"
	if err := c.precheck(ctx, op); err != nil {
		return nil, err
	}
	abs, err := c.resolveInput(ctx, dir)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, ctxError(op, err, nil)
	}

	start := c.obs.begin()
	infos, err := callWithContext(ctx, c, op, func() ([]os.FileInfo, error) {
		// Drive pkg/sftp's directory read with a background context inside the
		// worker. Aborting ReadDirContext mid-OPENDIR can leave a late handle
		// unowned; letting the worker finish gives it a handle to close itself.
		// List still returns promptly when ctx is canceled and discards the
		// late result, without disturbing the shared session.
		return c.sftp.ReadDirContext(context.Background(), abs)
	}, nil)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			cerr := ctxError(op, ctxErr, err)
			c.obs.record(op, start, 0, -1, cerr)
			return nil, cerr
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			cerr := ctxError(op, err, nil)
			c.obs.record(op, start, 0, -1, cerr)
			return nil, cerr
		}
		c.obs.record(op, start, 0, -1, err)
		return nil, err
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		cerr := ctxError(op, ctxErr, nil)
		c.obs.record(op, start, 0, -1, cerr)
		return nil, cerr
	}

	prefix := abs
	if prefix != "/" {
		prefix += "/"
	}
	entries := make([]remote.Entry, 0, len(infos))
	for _, fi := range infos {
		name := fi.Name()
		if name == "" || name == "." || name == ".." || strings.IndexByte(name, '/') >= 0 || strings.IndexByte(name, 0) >= 0 {
			continue
		}
		entries = append(entries, entryFromInfo(prefix+name, name, fi))
	}
	slices.SortFunc(entries, func(a, b remote.Entry) int {
		return cmp.Compare(a.Name, b.Name)
	})
	c.obs.record(op, start, 0, len(entries), nil)
	return entries, nil
}

// Stat returns metadata for p, following a final symlink.
func (c *Client) Stat(ctx context.Context, p string) (remote.Entry, error) {
	ctx = normalizeContext(ctx)
	const op = "stat"
	if err := c.precheck(ctx, op); err != nil {
		return remote.Entry{}, err
	}
	abs, err := c.resolveInput(ctx, p)
	if err != nil {
		return remote.Entry{}, err
	}
	start := c.obs.begin()
	fi, err := callWithContext(ctx, c, op, func() (fs.FileInfo, error) {
		return c.sftp.Stat(abs)
	}, nil)
	if err != nil {
		c.obs.record(op, start, 0, -1, err)
		return remote.Entry{}, err
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		cerr := ctxError(op, ctxErr, nil)
		c.obs.record(op, start, 0, -1, cerr)
		return remote.Entry{}, cerr
	}
	c.obs.record(op, start, 0, -1, nil)
	return entryFromInfo(abs, path.Base(abs), fi), nil
}

// Open opens p read-only (SFTP READ flag only) and returns a random-access
// handle bound to ctx. Canceling ctx or calling Close releases the handle.
func (c *Client) Open(ctx context.Context, p string) (remote.Reader, error) {
	ctx = normalizeContext(ctx)
	const op = "open"
	if err := c.precheck(ctx, op); err != nil {
		return nil, err
	}
	abs, err := c.resolveInput(ctx, p)
	if err != nil {
		return nil, err
	}
	start := c.obs.begin()
	file, err := callWithContext(ctx, c, op, func() (*sftp.File, error) {
		return c.sftp.Open(abs)
	}, closeSFTPFile)
	if err != nil {
		c.obs.record(op, start, 0, -1, err)
		return nil, err
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		if file != nil {
			go closeSFTPFile(file)
		}
		cerr := ctxError(op, ctxErr, nil)
		c.obs.record(op, start, 0, -1, cerr)
		return nil, cerr
	}
	c.obs.record(op, start, 0, -1, nil)
	r := newFileReader(ctx, file, c)
	if ctxErr := ctx.Err(); ctxErr != nil {
		_ = r.Close()
		return nil, ctxError(op, ctxErr, nil)
	}
	return r, nil
}

func closeSFTPFile(file *sftp.File) {
	if file != nil {
		_ = file.Close()
	}
}

func (c *Client) precheck(ctx context.Context, op string) error {
	if err := ctx.Err(); err != nil {
		return ctxError(op, err, nil)
	}
	if c == nil || c.sftp == nil || c.closed.Load() {
		return remote.Wrap(remote.KindDisconnected, op, errClientClosed)
	}
	return nil
}

// resolveInput turns an absolute input into a cleaned absolute POSIX path
// without extra round trips. Relative inputs (and only those) are resolved by
// the server's RealPath first so they are interpreted against its working
// directory.
func (c *Client) resolveInput(ctx context.Context, p string) (string, error) {
	if path.IsAbs(p) {
		return normalizeAbsPath(p), nil
	}
	return c.RealPath(ctx, p)
}

type sessionCallResult[T any] struct {
	value T
	err   error
}

// callWithContext runs one pkg/sftp call that has no context support. The
// blocking call runs in a worker goroutine; canceling ctx makes the caller
// return promptly with KindCanceled without closing the shared Client or its
// transport. A late success is handed to release (when non-nil) and discarded,
// so files opened after cancellation are closed and stale results are ignored.
// The worker exits as soon as the underlying call returns; if the transport is
// later closed by Client.Close or lost, the pending pkg/sftp call returns and
// the worker exits too.
func callWithContext[T any](ctx context.Context, c *Client, op string, fn func() (T, error), release func(T)) (T, error) {
	var zero T
	if err := c.precheck(ctx, op); err != nil {
		return zero, err
	}
	results := make(chan sessionCallResult[T])
	go func() {
		value, err := fn()
		if ctx.Err() != nil {
			if err == nil && release != nil {
				release(value)
			}
			return
		}
		select {
		case results <- sessionCallResult[T]{value: value, err: err}:
		case <-ctx.Done():
			if err == nil && release != nil {
				release(value)
			}
		}
	}()

	select {
	case res := <-results:
		if res.err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return zero, ctxError(op, ctxErr, res.err)
			}
			var classified *remote.Error
			if errors.As(res.err, &classified) {
				return zero, res.err
			}
			return zero, classifySessionError(op, res.err)
		}
		return res.value, nil
	case <-ctx.Done():
		return zero, ctxError(op, ctx.Err(), nil)
	}
}

func normalizeAbsPath(p string) string {
	if p == "" {
		return "/"
	}
	cleaned := path.Clean(p)
	if cleaned == "." {
		return "/"
	}
	if !strings.HasPrefix(cleaned, "/") {
		cleaned = path.Clean("/" + cleaned)
	}
	return cleaned
}

func entryFromInfo(p, name string, fi fs.FileInfo) remote.Entry {
	mode := fi.Mode()
	e := remote.Entry{
		Path:      p,
		Name:      name,
		IsDir:     fi.IsDir(),
		IsSymlink: mode&fs.ModeSymlink != 0,
		Size:      fi.Size(),
		ModTime:   fi.ModTime(),
		Mode:      mode,
	}
	switch {
	case mode&fs.ModeSymlink != 0:
		e.Type = "symlink"
	case fi.IsDir():
		e.Type = "dir"
	case mode.IsRegular():
		e.Type = "file"
	default:
		e.Type = "other"
	}
	return e
}

func normalizeHost(host string) string {
	host = strings.TrimSpace(host)
	if len(host) > 2 && strings.HasPrefix(host, "[") && strings.HasSuffix(host, "]") {
		host = host[1 : len(host)-1]
	}
	return host
}

func normalizeContext(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

func contextKind(err error) remote.ErrorKind {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) {
		return remote.KindTimeout
	}
	return remote.KindCanceled
}

// ctxError builds a canceled/timeout classification while preserving both the
// context error and (if any) the underlying transport error for Unwrap.
func ctxError(op string, ctxErr error, cause error) error {
	if ctxErr == nil {
		ctxErr = context.Canceled
	}
	kind := contextKind(ctxErr)
	err := error(ctxErr)
	if cause != nil {
		if errors.Is(cause, ctxErr) {
			err = cause
		} else {
			err = fmt.Errorf("%w: %w", ctxErr, cause)
		}
	}
	return remote.Wrap(kind, op, err)
}

// classifyDialError maps errors from TCP connect, SSH handshake/authentication
// and SFTP session initialization.
func classifyDialError(op string, err error) error {
	if err == nil {
		return nil
	}
	var hke *hostKeyError
	if errors.As(err, &hke) {
		return remote.Wrap(hke.kind, op, err)
	}
	var revoked *knownhosts.RevokedError
	if errors.As(err, &revoked) {
		return remote.Wrap(remote.KindHostKeyMismatch, op, err)
	}
	var keyErr *knownhosts.KeyError
	if errors.As(err, &keyErr) {
		if len(keyErr.Want) > 0 {
			return remote.Wrap(remote.KindHostKeyMismatch, op, err)
		}
		return remote.Wrap(remote.KindHostKeyUnknown, op, err)
	}
	if isAuthFailure(err) {
		return remote.Wrap(remote.KindAuth, op, err)
	}
	if isTimeout(err) {
		return remote.Wrap(remote.KindTimeout, op, err)
	}
	if isRefused(err) {
		return remote.Wrap(remote.KindRefused, op, err)
	}
	return remote.Wrap(remote.KindOther, op, err)
}

// classifySessionError maps errors returned by SFTP operations on an
// established session.
func classifySessionError(op string, err error) error {
	if err == nil {
		return nil
	}
	var classified *remote.Error
	if errors.As(err, &classified) {
		return err
	}
	var kind remote.ErrorKind
	switch {
	case errors.Is(err, context.Canceled):
		kind = remote.KindCanceled
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, os.ErrDeadlineExceeded):
		kind = remote.KindTimeout
	case errors.Is(err, sftp.ErrSSHFxNoSuchFile), errors.Is(err, os.ErrNotExist), errors.Is(err, fs.ErrNotExist):
		kind = remote.KindNotExist
	case errors.Is(err, sftp.ErrSSHFxPermissionDenied), errors.Is(err, os.ErrPermission), errors.Is(err, fs.ErrPermission):
		kind = remote.KindPermission
	case isConnLost(err), isDisconnectedStatus(err):
		kind = remote.KindDisconnected
	case isTimeout(err):
		kind = remote.KindTimeout
	case isRefused(err):
		kind = remote.KindRefused
	default:
		kind = remote.KindOther
	}
	return remote.Wrap(kind, op, err)
}

func isDisconnectedStatus(err error) bool {
	var status *sftp.StatusError
	if !errors.As(err, &status) || status == nil {
		return false
	}
	code := status.FxCode()
	return code == sftp.ErrSSHFxConnectionLost || code == sftp.ErrSSHFxNoConnection
}

func isAuthFailure(err error) bool {
	if err == nil {
		return false
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "unable to authenticate") ||
		strings.Contains(msg, "no supported methods remain") ||
		strings.Contains(msg, "no authentication methods")
}

func isTimeout(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) {
		return true
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return true
	}
	return strings.Contains(strings.ToLower(err.Error()), "i/o timeout")
}

func isRefused(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, syscall.ECONNREFUSED) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "refused")
}

// isTransportLoss recognizes transport loss and closed-connection errors from
// pkg/sftp, net, os and the SSH layer, excluding bare io.EOF.
func isTransportLoss(err error) bool {
	if errors.Is(err, sftp.ErrSSHFxConnectionLost) ||
		errors.Is(err, sftp.ErrSSHFxNoConnection) ||
		errors.Is(err, net.ErrClosed) ||
		errors.Is(err, os.ErrClosed) ||
		errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	return containsAny(err.Error(),
		"connection lost", "connection closed", "broken pipe", "connection reset",
		"forcibly closed", "use of closed network connection", "wsarecv", "wsasend",
		"ssh: disconnect", "channel closed", "session not started", "unexpected eof",
	)
}

// isConnLost recognizes transport loss and closed-connection errors from
// pkg/sftp, net, os and the SSH layer. Plain io.EOF is intentionally treated
// as connection loss here; Reader.ReadAt handles its own normal-EOF case
// before calling classifySessionError.
func isConnLost(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, io.EOF) || isTransportLoss(err)
}

func containsAny(text string, tokens ...string) bool {
	lower := strings.ToLower(text)
	for _, token := range tokens {
		if strings.Contains(lower, token) {
			return true
		}
	}
	return false
}
