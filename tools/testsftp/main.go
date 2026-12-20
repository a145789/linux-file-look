// Command testsftp is a local, loopback-only, read-only SSH/SFTP fixture
// server for manual acceptance testing of Linux File Look.
//
// It is a development/testing tool, not part of the product. The remote
// filesystem is rooted at -root using a small POSIX-to-Windows mapping layer
// (see fs.go), so Windows drive letters never leak into SFTP paths.
package main

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/subtle"
	"encoding/pem"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

func tempBase() string {
	if v := strings.TrimSpace(os.Getenv("TEMP")); v != "" {
		return v
	}
	return os.TempDir()
}

func defaultRoot() string {
	return filepath.Join(tempBase(), "lfl-e2e", "root")
}

// validateAddr accepts only host:port values whose host is exactly 127.0.0.1.
// Port 0 is allowed so callers can pick an ephemeral loopback port.
func validateAddr(addr string) (string, error) {
	host, portText, err := net.SplitHostPort(addr)
	if err != nil {
		return "", fmt.Errorf("-addr must be host:port: %w", err)
	}
	if host != "127.0.0.1" {
		return "", fmt.Errorf("-addr host must be 127.0.0.1 (loopback only), got %q", host)
	}
	port, err := strconv.Atoi(portText)
	if err != nil || port < 0 || port > 65535 {
		return "", fmt.Errorf("-addr has invalid port %q", portText)
	}
	return net.JoinHostPort(host, strconv.Itoa(port)), nil
}

// loadHostSigner uses an existing private key when path is set, otherwise it
// creates a fresh ephemeral ed25519 host key for this process.
func loadHostSigner(path string) (ssh.Signer, string, error) {
	if path == "" {
		_, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			return nil, "", fmt.Errorf("generate ephemeral host key: %w", err)
		}
		signer, err := ssh.NewSignerFromKey(priv)
		if err != nil {
			return nil, "", fmt.Errorf("create host signer: %w", err)
		}
		return signer, "ephemeral (new key each start)", nil
	}

	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, "", fmt.Errorf("resolve -host-key-file: %w", err)
	}
	data, err := os.ReadFile(abs)
	if err == nil {
		signer, parseErr := ssh.ParsePrivateKey(data)
		if parseErr != nil {
			return nil, "", fmt.Errorf("parse -host-key-file %s: %w", abs, parseErr)
		}
		return signer, "file " + abs, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, "", fmt.Errorf("read -host-key-file %s: %w", abs, err)
	}

	if err := os.MkdirAll(filepath.Dir(abs), 0o700); err != nil {
		return nil, "", fmt.Errorf("create host key directory: %w", err)
	}
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, "", fmt.Errorf("generate host key: %w", err)
	}
	block, err := ssh.MarshalPrivateKey(priv, "lfl-e2e-testsftp-host-key")
	if err != nil {
		return nil, "", fmt.Errorf("marshal host key: %w", err)
	}
	encoded := pem.EncodeToMemory(block)
	if err := os.WriteFile(abs, encoded, 0o600); err != nil {
		return nil, "", fmt.Errorf("write -host-key-file %s: %w", abs, err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		return nil, "", fmt.Errorf("create host signer: %w", err)
	}
	return signer, "file " + abs + " (newly created)", nil
}

// loadAuthorizedKeys reads a plain OpenSSH authorized_keys file. Blank lines
// and comment lines are ignored; malformed non-comment lines are an error.
func loadAuthorizedKeys(path string) ([]ssh.PublicKey, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read -authorized-key %s: %w", path, err)
	}
	var keys []ssh.PublicKey
	for i, line := range bytes.Split(data, []byte("\n")) {
		text := strings.TrimSpace(string(line))
		if text == "" || strings.HasPrefix(text, "#") {
			continue
		}
		key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(text))
		if err != nil {
			return nil, fmt.Errorf("parse -authorized-key %s line %d: %w", path, i+1, err)
		}
		keys = append(keys, key)
	}
	if len(keys) == 0 {
		return nil, fmt.Errorf("-authorized-key %s contains no public keys", path)
	}
	return keys, nil
}

type server struct {
	sshConfig *ssh.ServerConfig
	fs        *osFS
	logger    *log.Logger

	mu     sync.Mutex
	conns  map[net.Conn]struct{}
	closed atomic.Bool
	wg     sync.WaitGroup
}

func newServerConfig(user, password string, hostSigner ssh.Signer, authorizedKeys []ssh.PublicKey, logger *log.Logger) *ssh.ServerConfig {
	cfg := &ssh.ServerConfig{
		ServerVersion: "SSH-2.0-LinuxFileLook-testsftp",
		PasswordCallback: func(c ssh.ConnMetadata, pass []byte) (*ssh.Permissions, error) {
			ok := c.User() == user && subtle.ConstantTimeCompare(pass, []byte(password)) == 1
			if ok {
				logger.Printf("auth ok user=%q method=password remote=%s", c.User(), c.RemoteAddr())
				return nil, nil
			}
			// Never log the supplied password or any derived value.
			logger.Printf("auth failed user=%q method=password remote=%s", c.User(), c.RemoteAddr())
			return nil, errors.New("authentication failed")
		},
	}
	if len(authorizedKeys) > 0 {
		cfg.PublicKeyCallback = func(c ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			if c.User() == user {
				marshaled := key.Marshal()
				for _, allowed := range authorizedKeys {
					if bytes.Equal(marshaled, allowed.Marshal()) {
						logger.Printf("auth ok user=%q method=publickey key-type=%s remote=%s", c.User(), key.Type(), c.RemoteAddr())
						return nil, nil
					}
				}
			}
			logger.Printf("auth failed user=%q method=publickey key-type=%s remote=%s", c.User(), key.Type(), c.RemoteAddr())
			return nil, errors.New("authentication failed")
		}
	}
	cfg.AddHostKey(hostSigner)
	return cfg
}

func (s *server) acceptLoop(ln net.Listener) {
	defer s.wg.Done()
	for {
		nc, err := ln.Accept()
		if err != nil {
			if s.closed.Load() || errors.Is(err, net.ErrClosed) {
				return
			}
			s.logger.Printf("accept error: %v", err)
			time.Sleep(50 * time.Millisecond)
			continue
		}
		s.mu.Lock()
		if s.closed.Load() {
			s.mu.Unlock()
			_ = nc.Close()
			return
		}
		s.conns[nc] = struct{}{}
		s.mu.Unlock()

		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			defer s.closeConn(nc)
			s.handleConn(nc)
		}()
	}
}

func (s *server) closeConn(nc net.Conn) {
	s.mu.Lock()
	delete(s.conns, nc)
	s.mu.Unlock()
	_ = nc.Close()
}

func (s *server) handleConn(nc net.Conn) {
	sconn, chans, reqs, err := ssh.NewServerConn(nc, s.sshConfig)
	if err != nil {
		if !s.closed.Load() {
			s.logger.Printf("ssh handshake failed remote=%s: %v", nc.RemoteAddr(), err)
		}
		return
	}
	defer sconn.Close()
	s.logger.Printf("ssh connected user=%q remote=%s", sconn.User(), nc.RemoteAddr())
	go ssh.DiscardRequests(reqs)

	for newChannel := range chans {
		if newChannel.ChannelType() != "session" {
			s.logger.Printf("channel rejected type=%q remote=%s", newChannel.ChannelType(), nc.RemoteAddr())
			_ = newChannel.Reject(ssh.UnknownChannelType, "only session channels are supported")
			continue
		}
		ch, chReqs, err := newChannel.Accept()
		if err != nil {
			s.logger.Printf("session accept failed remote=%s: %v", nc.RemoteAddr(), err)
			continue
		}
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.serveSession(ch, chReqs, nc.RemoteAddr().String())
		}()
	}
}

func (s *server) serveSession(ch ssh.Channel, reqs <-chan *ssh.Request, remote string) {
	defer ch.Close()
	started := false
	for req := range reqs {
		if started {
			_ = req.Reply(false, nil)
			continue
		}
		if req.Type != "subsystem" {
			s.logger.Printf("session request rejected type=%q remote=%s", req.Type, remote)
			_ = req.Reply(false, nil)
			continue
		}
		var payload struct{ Name string }
		if err := ssh.Unmarshal(req.Payload, &payload); err != nil || payload.Name != "sftp" {
			s.logger.Printf("subsystem rejected name=%q remote=%s", payload.Name, remote)
			_ = req.Reply(false, nil)
			continue
		}
		if err := req.Reply(true, nil); err != nil {
			return
		}
		started = true
		s.logger.Printf("sftp subsystem started remote=%s", remote)
		handlers := sftp.Handlers{FileGet: s.fs, FilePut: s.fs, FileCmd: s.fs, FileList: s.fs}
		rs := sftp.NewRequestServer(ch, handlers, sftp.WithStartDirectory(s.fs.home))
		serveErr := rs.Serve()
		_ = rs.Close()
		if serveErr != nil && !errors.Is(serveErr, io.EOF) && !errors.Is(serveErr, io.ErrUnexpectedEOF) && !s.closed.Load() {
			s.logger.Printf("sftp session ended remote=%s: %v", remote, serveErr)
		} else {
			s.logger.Printf("sftp session ended remote=%s", remote)
		}
		return
	}
}

// shutdown stops accepting connections, closes all active transports and waits
// for every goroutine to return.
func (s *server) shutdown(ln net.Listener) {
	if s.closed.Swap(true) {
		return
	}
	_ = ln.Close()
	s.mu.Lock()
	conns := make([]net.Conn, 0, len(s.conns))
	for c := range s.conns {
		conns = append(conns, c)
	}
	s.mu.Unlock()
	for _, c := range conns {
		_ = c.Close()
	}
	s.wg.Wait()
}

func main() {
	addrFlag := flag.String("addr", "127.0.0.1:18022", "listen address; host must be 127.0.0.1")
	rootFlag := flag.String("root", defaultRoot(), "local directory exported as the virtual SFTP root /")
	userFlag := flag.String("user", "viewer", "SFTP username")
	passwordFlag := flag.String("password", "viewer-pass", "SFTP password (never logged)")
	hostKeyFile := flag.String("host-key-file", "", "optional persistent ed25519 host private key file; created on first use; empty means a new random key each start")
	authorizedKey := flag.String("authorized-key", "", "optional OpenSSH authorized_keys file enabling public-key auth for -user (password remains enabled)")
	initFixturesFlag := flag.Bool("init-fixtures", false, "create/refresh the acceptance fixtures under -root, then exit")
	quietFlag := flag.Bool("quiet", false, "suppress per-connection/per-request logs on stderr")
	flag.Parse()

	logger := log.New(os.Stderr, "testsftp ", log.LstdFlags)
	if *quietFlag {
		logger = log.New(io.Discard, "", 0)
	}

	addr, err := validateAddr(*addrFlag)
	if err != nil {
		fmt.Fprintf(os.Stderr, "testsftp: %v\n", err)
		os.Exit(2)
	}
	root, err := filepath.Abs(*rootFlag)
	if err != nil {
		fmt.Fprintf(os.Stderr, "testsftp: resolve -root: %v\n", err)
		os.Exit(2)
	}

	if *initFixturesFlag {
		if err := initFixtures(root); err != nil {
			fmt.Fprintf(os.Stderr, "testsftp: init fixtures: %v\n", err)
			os.Exit(1)
		}
		return
	}

	fsys, err := newOSFS(root, logger)
	if err != nil {
		fmt.Fprintf(os.Stderr, "testsftp: %v\n", err)
		os.Exit(2)
	}

	hostSigner, hostKeySource, err := loadHostSigner(*hostKeyFile)
	if err != nil {
		fmt.Fprintf(os.Stderr, "testsftp: %v\n", err)
		os.Exit(2)
	}
	var authorizedKeys []ssh.PublicKey
	if *authorizedKey != "" {
		authorizedKeys, err = loadAuthorizedKeys(*authorizedKey)
		if err != nil {
			fmt.Fprintf(os.Stderr, "testsftp: %v\n", err)
			os.Exit(2)
		}
	}

	ln, err := net.Listen("tcp", addr)
	if err != nil {
		fmt.Fprintf(os.Stderr, "testsftp: listen %s: %v\n", addr, err)
		os.Exit(1)
	}
	actualAddr := ln.Addr().String()

	srv := &server{
		sshConfig: newServerConfig(*userFlag, *passwordFlag, hostSigner, authorizedKeys, logger),
		fs:        fsys,
		logger:    logger,
		conns:     make(map[net.Conn]struct{}),
	}

	// Startup facts go to stdout; the final standalone READY line is the
	// readiness marker scripts can wait for. The password is never printed.
	fmt.Printf("testsftp: listening on %s\n", actualAddr)
	fmt.Printf("testsftp: root=%s\n", fsys.root)
	fmt.Printf("testsftp: virtual-home=%s\n", fsys.home)
	fmt.Printf("testsftp: user=%s\n", *userFlag)
	fmt.Printf("testsftp: auth=password enabled")
	if len(authorizedKeys) > 0 {
		fmt.Printf(", publickey enabled (%d key(s) from %s)", len(authorizedKeys), *authorizedKey)
	} else {
		fmt.Printf(", publickey disabled")
	}
	fmt.Println()
	fmt.Printf("testsftp: host-key=%s %s %s\n", hostSigner.PublicKey().Type(), ssh.FingerprintSHA256(hostSigner.PublicKey()), hostKeySource)
	fmt.Println("READY")

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	srv.wg.Add(1)
	go srv.acceptLoop(ln)

	<-ctx.Done()
	stop()
	srv.logger.Printf("shutting down")
	srv.shutdown(ln)
	srv.logger.Printf("stopped")
}
