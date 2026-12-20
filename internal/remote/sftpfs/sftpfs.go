// Package sftpfs implements the read-only remote filesystem contract on top
// of an SSH + SFTP session.
//
// The implementation deliberately exposes no SFTP write operation and never
// executes remote commands. Host keys are always verified against a
// known_hosts file; first-use confirmation is delegated to a HostKeyPrompt.
package sftpfs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path"
	"sort"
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

	warningMu sync.Mutex
	warning   string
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

// Close closes the SSH transport and the SFTP session. It is safe to call
// multiple times and from multiple goroutines; subsequent calls return the
// first result. Closing the transport also unblocks any in-flight SFTP call.
func (c *Client) Close() error {
	if c == nil {
		return nil
	}
	c.closeOnce.Do(func() {
		c.closed.Store(true)
		if c.ssh != nil {
			c.closeErr = c.ssh.Close()
		}
		if c.sftp != nil {
			// Closing the SSH transport first guarantees that any blocked
			// SFTP request is released; the SFTP session teardown is then
			// purely local and its secondary error is not useful.
			_ = c.sftp.Close()
		}
	})
	return c.closeErr
}

// Dial opens an SSH connection, authenticates, verifies the host key and
// starts an SFTP session. It never disables host key verification and never
// checks credentials other than those in cfg.
func Dial(ctx context.Context, cfg Config, prompt HostKeyPrompt) (*Client, error) {
	ctx = normalizeContext(ctx)
	if err := ctx.Err(); err != nil {
		return nil, ctxError("dial", err, nil)
	}

	host := normalizeHost(cfg.Host)
	if host == "" {
		return nil, remote.Wrap(remote.KindOther, "config", errors.New("主机不能为空"))
	}
	port := cfg.Port
	if port == 0 {
		port = DefaultPort
	}
	if port < 1 || port > 65535 {
		return nil, remote.Wrap(remote.KindOther, "config", fmt.Errorf("端口无效: %d", cfg.Port))
	}
	if cfg.Username == "" {
		return nil, remote.Wrap(remote.KindOther, "config", errors.New("用户名不能为空"))
	}
	if cfg.KnownHostsPath == "" {
		return nil, remote.Wrap(remote.KindOther, "config", errors.New("known_hosts 路径不能为空"))
	}
	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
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
	client := &Client{}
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

	sftpClient, err := sftp.NewClient(sshClient)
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
	return client, nil
}

func buildAuth(cfg Config) ([]ssh.AuthMethod, error) {
	switch cfg.AuthMethod {
	case AuthPassword:
		return []ssh.AuthMethod{ssh.Password(cfg.Password)}, nil
	case AuthKey:
		keyBytes, err := os.ReadFile(cfg.KeyPath)
		if err != nil {
			return nil, remote.Wrap(remote.KindKeyPassphrase, "read-key", fmt.Errorf("无法读取私钥文件: %w", err))
		}
		var signer ssh.Signer
		if cfg.KeyPassphrase == "" {
			signer, err = ssh.ParsePrivateKey(keyBytes)
		} else {
			signer, err = ssh.ParsePrivateKeyWithPassphrase(keyBytes, []byte(cfg.KeyPassphrase))
		}
		if err != nil {
			return nil, remote.Wrap(remote.KindKeyPassphrase, "parse-key", err)
		}
		return []ssh.AuthMethod{ssh.PublicKeys(signer)}, nil
	default:
		return nil, remote.Wrap(remote.KindOther, "config", fmt.Errorf("不支持的认证方式: %q", cfg.AuthMethod))
	}
}

// RealPath resolves p on the server and returns a cleaned absolute POSIX path.
func (c *Client) RealPath(ctx context.Context, p string) (string, error) {
	ctx = normalizeContext(ctx)
	const op = "realpath"
	res, err := withAbort(ctx, c, op, func() (string, error) {
		return c.sftp.RealPath(p)
	})
	if err != nil {
		return "", err
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return "", ctxError(op, ctxErr, nil)
	}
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

	infos, err := c.readDirContext(ctx, abs)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxError(op, ctxErr, err)
		}
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, ctxError(op, err, nil)
		}
		return nil, classifySessionError(op, err)
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return nil, ctxError(op, ctxErr, nil)
	}

	entries := make([]remote.Entry, 0, len(infos))
	for _, fi := range infos {
		name := fi.Name()
		if name == "" || name == "." || name == ".." {
			continue
		}
		entries = append(entries, entryFromInfo(path.Join(abs, name), name, fi))
	}
	sort.Slice(entries, func(i, j int) bool { return entries[i].Name < entries[j].Name })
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
	fi, err := withAbort(ctx, c, op, func() (fs.FileInfo, error) {
		return c.sftp.Stat(abs)
	})
	if err != nil {
		return remote.Entry{}, err
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		return remote.Entry{}, ctxError(op, ctxErr, nil)
	}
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
	file, err := withAbort(ctx, c, op, func() (*sftp.File, error) {
		return c.sftp.Open(abs)
	})
	if err != nil {
		return nil, err
	}
	if ctxErr := ctx.Err(); ctxErr != nil {
		if file != nil {
			_ = file.Close()
		}
		return nil, ctxError(op, ctxErr, nil)
	}
	r := newFileReader(ctx, file, c)
	if ctxErr := ctx.Err(); ctxErr != nil {
		_ = r.Close()
		return nil, ctxError(op, ctxErr, nil)
	}
	return r, nil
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

// listCancelGrace bounds how long ReadDirContext may linger after ctx is done
// before the transport is closed to release it. pkg/sftp's ReadDirContext
// returns promptly with ctx.Err() when a packet wait is canceled, but it then
// sends a CLOSE request for an already obtained directory handle using a
// background context. On a responsive connection that round trip completes
// quickly and the connection is kept. If the peer stops responding, the timer
// below closes the transport so List still returns promptly instead of
// blocking forever in that deferred CLOSE.
const listCancelGrace = 500 * time.Millisecond

func (c *Client) readDirContext(ctx context.Context, abs string) ([]os.FileInfo, error) {
	var mu sync.Mutex
	finished := false
	var timer *time.Timer
	stop := context.AfterFunc(ctx, func() {
		mu.Lock()
		defer mu.Unlock()
		if finished {
			return
		}
		timer = time.AfterFunc(listCancelGrace, func() {
			mu.Lock()
			defer mu.Unlock()
			if !finished {
				_ = c.Close()
			}
		})
	})
	infos, err := c.sftp.ReadDirContext(ctx, abs)
	mu.Lock()
	finished = true
	if timer != nil {
		timer.Stop()
	}
	mu.Unlock()
	stop()
	return infos, err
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

// withAbort runs fn, which uses an sftp.Client method that has no context
// parameter. If ctx is canceled while fn is blocked, the whole transport is
// closed to release the pending protocol request. The callback is registered
// with context.AfterFunc and stopped as soon as fn returns. When fn reports
// success the value is returned even if ctx raced with completion; callers
// check ctx.Err() so they can release resources (such as an opened handle)
// instead of losing them.
func withAbort[T any](ctx context.Context, c *Client, op string, fn func() (T, error)) (T, error) {
	var zero T
	if err := c.precheck(ctx, op); err != nil {
		return zero, err
	}
	stop := context.AfterFunc(ctx, func() { _ = c.Close() })
	value, err := fn()
	stopped := stop()
	ctxErr := ctx.Err()
	if err != nil {
		if ctxErr != nil && (!stopped || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
			return zero, ctxError(op, ctxErr, err)
		}
		var classified *remote.Error
		if errors.As(err, &classified) {
			return zero, err
		}
		return zero, classifySessionError(op, err)
	}
	return value, nil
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
	case isConnLost(err):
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

// isConnLost recognizes transport loss and closed-connection errors from
// pkg/sftp, net, os and the SSH layer. Plain io.EOF is intentionally treated
// as connection loss here; Reader.ReadAt handles its own normal-EOF case
// before calling classifySessionError.
func isConnLost(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, sftp.ErrSSHFxConnectionLost) ||
		errors.Is(err, sftp.ErrSSHFxNoConnection) ||
		errors.Is(err, net.ErrClosed) ||
		errors.Is(err, os.ErrClosed) ||
		errors.Is(err, io.EOF) ||
		errors.Is(err, io.ErrUnexpectedEOF) {
		return true
	}
	return containsAny(err.Error(),
		"connection lost", "connection closed", "broken pipe", "connection reset",
		"forcibly closed", "use of closed network connection", "wsarecv", "wsasend",
		"ssh: disconnect", "channel closed", "session not started", "unexpected eof",
	)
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
