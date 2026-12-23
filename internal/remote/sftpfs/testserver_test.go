package sftpfs_test

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"

	"linux-file-look/internal/remote"
	"linux-file-look/internal/remote/sftpfs"
)

// testServer is an in-process SSH + SFTP server bound to 127.0.0.1:0. It uses
// the real x/crypto/ssh server and pkg/sftp RequestServer protocol code, with
// the in-memory POSIX filesystem from testvfs_test.go as handlers.
type testServer struct {
	t          testing.TB
	listener   net.Listener
	host       string
	port       int
	hostSigner ssh.Signer
	user       string
	password   string
	vfs        *memVFS
	handlers   sftp.Handlers
	config     *ssh.ServerConfig

	mu          sync.Mutex
	conns       map[net.Conn]struct{}
	allowedKeys map[string]bool
	requests    []string
	closed      bool
	plainServer atomic.Bool
	wg          sync.WaitGroup

	// shellHandler, when set, serves interactive shell sessions opened on the
	// same SSH connection alongside the SFTP subsystem.
	shellHandler func(ch ssh.Channel, reqs <-chan *ssh.Request, first *ssh.Request)
}

func newTestServer(t testing.TB, vfs *memVFS) *testServer {
	t.Helper()
	handlers := sftp.Handlers{FileGet: vfs, FilePut: vfs, FileCmd: vfs, FileList: vfs}
	return newTestServerWithHandlers(t, vfs, handlers)
}

// newTestServerWithHandlers starts the same in-process SSH + SFTP server with
// arbitrary sftp.Handlers. Benchmarks use it with a virtual, allocation-free
// file reader; vfs may be nil for those servers.
func newTestServerWithHandlers(t testing.TB, vfs *memVFS, handlers sftp.Handlers) *testServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen on loopback: %v", err)
	}
	s := &testServer{
		t:           t,
		listener:    ln,
		host:        "127.0.0.1",
		port:        ln.Addr().(*net.TCPAddr).Port,
		hostSigner:  newTestSigner(t),
		user:        "tester",
		password:    "s3cret-password",
		vfs:         vfs,
		handlers:    handlers,
		conns:       make(map[net.Conn]struct{}),
		allowedKeys: make(map[string]bool),
	}

	cfg := &ssh.ServerConfig{
		PasswordCallback: func(c ssh.ConnMetadata, pass []byte) (*ssh.Permissions, error) {
			if c.User() == s.user && string(pass) == s.password {
				return nil, nil
			}
			return nil, errors.New("password rejected")
		},
		PublicKeyCallback: func(c ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			s.mu.Lock()
			ok := s.allowedKeys[string(key.Marshal())]
			s.mu.Unlock()
			if c.User() == s.user && ok {
				return nil, nil
			}
			return nil, errors.New("public key rejected")
		},
	}
	cfg.AddHostKey(s.hostSigner)
	s.config = cfg

	s.wg.Add(1)
	go s.acceptLoop()
	t.Cleanup(func() {
		s.close()
		s.wg.Wait()
	})
	return s
}

func (s *testServer) addr() string {
	return net.JoinHostPort(s.host, strconv.Itoa(s.port))
}

func (s *testServer) allowKey(pub ssh.PublicKey) {
	s.mu.Lock()
	s.allowedKeys[string(pub.Marshal())] = true
	s.mu.Unlock()
}

func (s *testServer) acceptLoop() {
	defer s.wg.Done()
	for {
		c, err := s.listener.Accept()
		if err != nil {
			return
		}
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			_ = c.Close()
			return
		}
		s.conns[c] = struct{}{}
		s.mu.Unlock()

		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			defer func() {
				s.mu.Lock()
				delete(s.conns, c)
				s.mu.Unlock()
				_ = c.Close()
			}()
			s.serveConn(c)
		}()
	}
}

func (s *testServer) serveConn(nc net.Conn) {
	sconn, chans, reqs, err := ssh.NewServerConn(nc, s.config)
	if err != nil {
		return
	}
	defer sconn.Close()
	go ssh.DiscardRequests(reqs)

	for newChannel := range chans {
		if newChannel.ChannelType() != "session" {
			_ = newChannel.Reject(ssh.UnknownChannelType, "only session channels are supported")
			continue
		}
		ch, chReqs, err := newChannel.Accept()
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

func (s *testServer) serveSession(ch ssh.Channel, reqs <-chan *ssh.Request) {
	defer ch.Close()
	for req := range reqs {
		s.mu.Lock()
		s.requests = append(s.requests, req.Type)
		shell := s.shellHandler
		s.mu.Unlock()
		if req.Type != "subsystem" {
			if shell != nil && (req.Type == "pty-req" || req.Type == "exec" || req.Type == "shell") {
				shell(ch, reqs, req)
				return
			}
			_ = req.Reply(false, nil)
			continue
		}
		var payload struct{ Name string }
		if err := ssh.Unmarshal(req.Payload, &payload); err != nil || payload.Name != "sftp" {
			_ = req.Reply(false, nil)
			continue
		}
		if err := req.Reply(true, nil); err != nil {
			return
		}
		if s.plainServer.Load() {
			// Used by one test to exercise the canonical sftp.NewServer
			// directly (against the real local filesystem) for subsystem
			// startup and shutdown.
			srv, err := sftp.NewServer(ch, sftp.ReadOnly())
			if err != nil {
				_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{1}))
				return
			}
			_ = srv.Serve()
			_ = srv.Close()
			_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
			return
		}
		srv := sftp.NewRequestServer(ch, s.handlers)
		_ = srv.Serve()
		_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
		return
	}
}

func newPlainTestServer(t *testing.T) *testServer {
	t.Helper()
	srv := newTestServer(t, newMemVFS())
	srv.plainServer.Store(true)
	return srv
}

// dropAll closes every accepted TCP connection, simulating a network drop.
func (s *testServer) dropAll() {
	s.mu.Lock()
	conns := make([]net.Conn, 0, len(s.conns))
	for c := range s.conns {
		conns = append(conns, c)
	}
	s.mu.Unlock()
	for _, c := range conns {
		_ = c.Close()
	}
}

func (s *testServer) requestTypes() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.requests...)
}

func (s *testServer) close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	_ = s.listener.Close()
	conns := make([]net.Conn, 0, len(s.conns))
	for c := range s.conns {
		conns = append(conns, c)
	}
	s.mu.Unlock()
	for _, c := range conns {
		_ = c.Close()
	}
}

func newTestSigner(t testing.TB) ssh.Signer {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate ed25519 key: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("create ssh signer: %v", err)
	}
	return signer
}

// newTestClientKey generates an ed25519 client key. When passphrase is
// non-empty the PEM is encrypted with it.
func newTestClientKey(t *testing.T, passphrase string) (ssh.Signer, []byte) {
	t.Helper()
	pub, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate client key: %v", err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatalf("client signer: %v", err)
	}
	var block *pem.Block
	if passphrase == "" {
		block, err = ssh.MarshalPrivateKey(priv, "linux-file-look-test")
	} else {
		block, err = ssh.MarshalPrivateKeyWithPassphrase(priv, "linux-file-look-test", []byte(passphrase))
	}
	if err != nil {
		t.Fatalf("marshal private key: %v", err)
	}
	_ = pub
	return signer, pem.EncodeToMemory(block)
}

func writeKeyFile(t *testing.T, name string, data []byte) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatalf("write key file: %v", err)
	}
	return p
}

// promptLog records every host key prompt and delegates the decision.
type promptLog struct {
	mu    sync.Mutex
	infos []sftpfs.HostKeyInfo
	reply func(ctx context.Context, info sftpfs.HostKeyInfo) (bool, error)
}

func (p *promptLog) prompt(ctx context.Context, info sftpfs.HostKeyInfo) (bool, error) {
	p.mu.Lock()
	p.infos = append(p.infos, info)
	reply := p.reply
	p.mu.Unlock()
	if reply == nil {
		return false, nil
	}
	return reply(ctx, info)
}

func (p *promptLog) count() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.infos)
}

func (p *promptLog) snapshot() []sftpfs.HostKeyInfo {
	p.mu.Lock()
	defer p.mu.Unlock()
	return append([]sftpfs.HostKeyInfo(nil), p.infos...)
}

func acceptAllPrompt() *promptLog {
	return &promptLog{reply: func(context.Context, sftpfs.HostKeyInfo) (bool, error) {
		return true, nil
	}}
}

func rejectAllPrompt() *promptLog {
	return &promptLog{reply: func(context.Context, sftpfs.HostKeyInfo) (bool, error) {
		return false, nil
	}}
}

// startingConfig returns a password Config pointing at srv. The supplied
// known_hosts path is usually filepath.Join(t.TempDir(), "known_hosts").
func startingConfig(srv *testServer, knownHostsPath string) sftpfs.Config {
	return startingConfigAt(srv.host, srv.port, srv.user, srv.password, knownHostsPath)
}

// startingConfigAt is startingConfig with an explicit endpoint, used by the
// WAN benchmarks to dial through a latency/bandwidth proxy.
func startingConfigAt(host string, port int, user, password, knownHostsPath string) sftpfs.Config {
	return sftpfs.Config{
		Host:           host,
		Port:           port,
		Username:       user,
		AuthMethod:     sftpfs.AuthPassword,
		Password:       password,
		KnownHostsPath: knownHostsPath,
		Timeout:        5 * time.Second,
	}
}

// await receives one value from ch or fails the test after timeout.
func await[T any](t *testing.T, ch <-chan T, timeout time.Duration, what string) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(timeout):
		var zero T
		t.Fatalf("timed out waiting for %s", what)
		return zero
	}
}

// eventually polls cond until it is true or the timeout expires.
func eventually(t *testing.T, timeout time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if cond() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func requireKind(t *testing.T, err error, want remote.ErrorKind) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected %s error, got nil", want)
	}
	if got := remote.KindOf(err); got != want {
		t.Fatalf("KindOf(%v) = %q, want %q", err, got, want)
	}
}
