package sftpfs

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"linux-file-look/internal/remote"
)

// errHostKeyNotTrusted is the cause reported when an unknown host key was
// declined (or no prompt was supplied).
var errHostKeyNotTrusted = errors.New("sftpfs: 未信任的主机密钥")

// hostKeyError lets the host key callback communicate its classification
// through the SSH handshake error chain.
type hostKeyError struct {
	kind remote.ErrorKind
	err  error
}

func (e *hostKeyError) Error() string {
	if e == nil || e.err == nil {
		return "sftpfs: host key rejected"
	}
	return e.err.Error()
}

func (e *hostKeyError) Unwrap() error {
	if e == nil {
		return nil
	}
	return e.err
}

// hostKeyState shares the raw connection with the host key callback so it can
// pause the handshake deadline while the user decides on an unknown key.
// Only the Dial goroutine touches state.raw.
type hostKeyState struct {
	raw net.Conn
}

type promptResult struct {
	trust bool
	err   error
}

type hostKeyCallbackParams struct {
	host           string
	port           int
	addr           string
	knownHostsPath string
	ctx            context.Context
	prompt         HostKeyPrompt
	strict         ssh.HostKeyCallback
	client         *Client
	timeout        time.Duration
	state          *hostKeyState
}

// makeHostKeyCallback wraps the strict known_hosts verifier. Unknown keys are
// offered to prompt; a trusted key is appended to known_hosts. Mismatched or
// revoked keys are always rejected and never rewritten. Failures to persist a
// newly trusted key leave the connection allowed but set a warning on client.
func makeHostKeyCallback(p hostKeyCallbackParams) ssh.HostKeyCallback {
	return func(hostname string, netAddr net.Addr, key ssh.PublicKey) error {
		err := p.strict(hostname, netAddr, key)
		if err == nil {
			p.client.setServerKey(key)
			return nil
		}

		var revoked *knownhosts.RevokedError
		if errors.As(err, &revoked) {
			return &hostKeyError{kind: remote.KindHostKeyMismatch, err: err}
		}
		var keyErr *knownhosts.KeyError
		if !errors.As(err, &keyErr) {
			// A certificate or known_hosts verification failure that is not an
			// "unknown host" result is treated as a mismatch, never as an
			// invitation to trust a new key.
			return &hostKeyError{kind: remote.KindHostKeyMismatch, err: err}
		}
		if len(keyErr.Want) != 0 {
			return &hostKeyError{kind: remote.KindHostKeyMismatch, err: keyErr}
		}

		// Unknown host: the key can only be accepted with explicit consent.
		if ctxErr := p.ctx.Err(); ctxErr != nil {
			return &hostKeyError{kind: contextKind(ctxErr), err: ctxErr}
		}
		if p.prompt == nil {
			return &hostKeyError{kind: remote.KindHostKeyUnknown, err: errHostKeyNotTrusted}
		}

		info := HostKeyInfo{
			Host:        p.host,
			Port:        p.port,
			Algorithm:   key.Type(),
			Fingerprint: ssh.FingerprintSHA256(key),
		}

		// The user may need an arbitrary amount of time to compare the
		// fingerprint; pause the handshake deadline while the prompt is open.
		if p.state != nil && p.state.raw != nil {
			_ = p.state.raw.SetDeadline(time.Time{})
		}

		// Run the prompt in its own goroutine so a prompt that does not return
		// promptly on cancellation cannot keep Dial blocked.
		results := make(chan promptResult, 1)
		go func() {
			trust, perr := p.prompt(p.ctx, info)
			results <- promptResult{trust: trust, err: perr}
		}()

		var res promptResult
		select {
		case res = <-results:
		case <-p.ctx.Done():
			ctxErr := p.ctx.Err()
			return &hostKeyError{kind: contextKind(ctxErr), err: ctxErr}
		}

		if p.state != nil && p.state.raw != nil {
			deadline := time.Now().Add(p.timeout)
			if ctxDeadline, ok := p.ctx.Deadline(); ok && ctxDeadline.Before(deadline) {
				deadline = ctxDeadline
			}
			_ = p.state.raw.SetDeadline(deadline)
		}
		if ctxErr := p.ctx.Err(); ctxErr != nil {
			return &hostKeyError{kind: contextKind(ctxErr), err: ctxErr}
		}
		if res.err != nil {
			if errors.Is(res.err, context.Canceled) || errors.Is(res.err, context.DeadlineExceeded) {
				return &hostKeyError{kind: contextKind(res.err), err: res.err}
			}
			return &hostKeyError{
				kind: remote.KindHostKeyUnknown,
				err:  fmt.Errorf("主机密钥确认失败: %w", res.err),
			}
		}
		if !res.trust {
			return &hostKeyError{kind: remote.KindHostKeyUnknown, err: errHostKeyNotTrusted}
		}

		if err := appendKnownHostLine(p.knownHostsPath, p.addr, key); err != nil {
			// The user trusted this key and the current session proceeds, but
			// make the persistence failure visible to the caller.
			p.client.setWarning(HostKeyNotSavedWarning)
		}
		p.client.setServerKey(key)
		return nil
	}
}

// loadKnownHostsCallback prepares the known_hosts file and returns the strict
// verifier built from it. A missing file is created empty with mode 0600.
// If the file is missing and cannot be created, an empty in-memory database
// (via a deleted temporary file) is used so that the strict verifier still
// rejects mismatches and any accepted key reports a save warning.
func loadKnownHostsCallback(knownHostsPath string) (ssh.HostKeyCallback, error) {
	info, err := os.Stat(knownHostsPath)
	switch {
	case err == nil:
		if info.IsDir() {
			// Not a readable known_hosts database and contains no records to
			// honor. Continue with an empty strict database: an unknown key
			// still requires explicit trust, and the failed append after
			// trusting reports HostKeyNotSavedWarning.
			return emptyKnownHostsCallback()
		}
		return knownhosts.New(knownHostsPath)
	case os.IsNotExist(err):
		ensureKnownHostsParent(knownHostsPath)
		f, createErr := os.OpenFile(knownHostsPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
		if createErr == nil {
			_ = f.Close()
			return knownhosts.New(knownHostsPath)
		}
		if os.IsExist(createErr) {
			return knownhosts.New(knownHostsPath)
		}
		return emptyKnownHostsCallback()
	default:
		return nil, err
	}
}

// ensureKnownHostsParent creates the parent directory of a local known_hosts
// file when it does not exist yet. It handles local filesystem separators
// only; remote paths always use the path package.
func ensureKnownHostsParent(knownHostsPath string) {
	i := strings.LastIndexAny(knownHostsPath, `/\`)
	if i <= 0 {
		return
	}
	parent := knownHostsPath[:i]
	if parent == "" || (len(parent) == 2 && parent[1] == ':') {
		return // filesystem root (POSIX or Windows volume)
	}
	_ = os.MkdirAll(parent, 0o700)
}

func emptyKnownHostsCallback() (ssh.HostKeyCallback, error) {
	f, err := os.CreateTemp("", "linux-file-look-knownhosts-*")
	if err != nil {
		return nil, err
	}
	name := f.Name()
	if err := f.Close(); err != nil {
		_ = os.Remove(name)
		return nil, err
	}
	defer os.Remove(name)
	return knownhosts.New(name)
}

var knownHostsAppendMu sync.Mutex

// appendKnownHostLine appends a single known_hosts record for addr/key. It
// preserves a missing trailing newline on the existing last line, and uses
// OpenSSH's bracketed [host]:port form for non-default ports.
func appendKnownHostLine(knownHostsPath, addr string, key ssh.PublicKey) error {
	knownHostsAppendMu.Lock()
	defer knownHostsAppendMu.Unlock()

	line := knownhosts.Line([]string{knownhosts.Normalize(addr)}, key)
	prefix := ""
	info, err := os.Stat(knownHostsPath)
	switch {
	case err == nil:
		if info.IsDir() {
			return fmt.Errorf("known_hosts 路径是目录: %s", knownHostsPath)
		}
		if info.Size() > 0 {
			f, openErr := os.Open(knownHostsPath)
			if openErr != nil {
				return openErr
			}
			var last [1]byte
			_, readErr := f.ReadAt(last[:], info.Size()-1)
			closeErr := f.Close()
			if readErr != nil {
				return readErr
			}
			if closeErr != nil {
				return closeErr
			}
			if last[0] != '\n' {
				prefix = "\n"
			}
		}
	case os.IsNotExist(err):
		// Created below.
		ensureKnownHostsParent(knownHostsPath)
	default:
		return err
	}

	f, err := os.OpenFile(knownHostsPath, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(prefix + line + "\n"); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}
