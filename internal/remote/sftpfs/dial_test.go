package sftpfs_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"linux-file-look/internal/remote"
	"linux-file-look/internal/remote/sftpfs"
)

func TestDialPasswordFirstTrustAndKnownHostReuse(t *testing.T) {
	vfs := newMemVFS()
	srv := newTestServer(t, vfs)
	khPath := filepath.Join(t.TempDir(), "known_hosts")
	prompt := acceptAllPrompt()
	cfg := startingConfig(srv, khPath)

	client, err := sftpfs.Dial(context.Background(), cfg, prompt.prompt)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	if got := prompt.count(); got != 1 {
		t.Fatalf("prompt calls = %d, want 1", got)
	}
	info := prompt.snapshot()[0]
	wantFP := ssh.FingerprintSHA256(srv.hostSigner.PublicKey())
	wantAlg := srv.hostSigner.PublicKey().Type()
	if info.Host != "127.0.0.1" || info.Port != srv.port {
		t.Errorf("HostKeyInfo host/port = %q/%d, want 127.0.0.1/%d", info.Host, info.Port, srv.port)
	}
	if info.Algorithm != wantAlg {
		t.Errorf("Algorithm = %q, want %q", info.Algorithm, wantAlg)
	}
	if info.Fingerprint != wantFP || !strings.HasPrefix(info.Fingerprint, "SHA256:") {
		t.Errorf("Fingerprint = %q, want %q", info.Fingerprint, wantFP)
	}
	rendered := info.String()
	for _, part := range []string{
		fmt.Sprintf("[127.0.0.1]:%d", srv.port), wantAlg, wantFP,
	} {
		if !strings.Contains(rendered, part) {
			t.Errorf("HostKeyInfo.String() = %q, missing %q", rendered, part)
		}
	}
	if got := client.HostKeyWarning(); got != "" {
		t.Errorf("HostKeyWarning = %q, want empty", got)
	}
	if got := client.HostKeySaveWarning(); got != "" {
		t.Errorf("HostKeySaveWarning = %q, want empty", got)
	}

	// The newly trusted key is appended in OpenSSH's known_hosts format using
	// the bracketed host:port form for a non-22 port.
	data, err := os.ReadFile(khPath)
	if err != nil {
		t.Fatalf("read known_hosts: %v", err)
	}
	wantLine := knownhosts.Line([]string{knownhosts.Normalize(srv.addr())}, srv.hostSigner.PublicKey()) + "\n"
	if string(data) != wantLine {
		t.Errorf("known_hosts content = %q, want %q", string(data), wantLine)
	}
	if !strings.HasPrefix(knownhosts.Normalize(srv.addr()), "[127.0.0.1]:") {
		t.Errorf("normalized non-22 address = %q, want bracketed form", knownhosts.Normalize(srv.addr()))
	}
	if _, err := knownhosts.New(khPath); err != nil {
		t.Errorf("written known_hosts does not parse: %v", err)
	}
	if runtime.GOOS != "windows" {
		if fi, err := os.Stat(khPath); err != nil {
			t.Errorf("stat known_hosts: %v", err)
		} else if perm := fi.Mode().Perm(); perm != 0o600 {
			t.Errorf("known_hosts permissions = %o, want 600", perm)
		}
	}

	// The same known_hosts must verify the host without prompting again.
	prompt2 := &promptLog{reply: func(context.Context, sftpfs.HostKeyInfo) (bool, error) {
		t.Errorf("prompt was called for an already known host")
		return false, nil
	}}
	client2, err := sftpfs.Dial(context.Background(), cfg, prompt2.prompt)
	if err != nil {
		t.Fatalf("second Dial with known host: %v", err)
	}
	defer client2.Close()
	if got := prompt2.count(); got != 0 {
		t.Errorf("second Dial prompted %d times, want 0", got)
	}
	if got := client2.HostKeyWarning(); got != "" {
		t.Errorf("second client warning = %q, want empty", got)
	}
	if entries, err := client2.List(context.Background(), "/docs"); err != nil || len(entries) == 0 {
		t.Errorf("List on second client = %d entries, err=%v", len(entries), err)
	}

	// Only subsystem requests (never remote shell/exec) were sent.
	for _, typ := range srv.requestTypes() {
		if typ != "subsystem" {
			t.Errorf("unexpected SSH session request type %q", typ)
		}
	}
	vfs.assertReadOnly(t)
}

func TestDialAgainstSFTPServerPackageServer(t *testing.T) {
	// Also exercise the canonical sftp.NewServer API (ReadOnly) over loopback.
	srv := newPlainTestServer(t)
	khPath := filepath.Join(t.TempDir(), "known_hosts")
	prompt := acceptAllPrompt()
	client, err := sftpfs.Dial(context.Background(), startingConfig(srv, khPath), prompt.prompt)
	if err != nil {
		t.Fatalf("Dial against sftp.NewServer: %v", err)
	}
	if got := prompt.count(); got != 1 {
		t.Errorf("prompt calls = %d, want 1", got)
	}
	if got := client.HostKeyWarning(); got != "" {
		t.Errorf("HostKeyWarning = %q, want empty", got)
	}
	if err := client.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
	if err := client.Close(); err != nil {
		t.Errorf("second Close: %v", err)
	}
	if _, err := client.List(context.Background(), "/"); !remote.IsDisconnect(err) {
		t.Errorf("List after Close = %v, want disconnected", err)
	}
}

func TestDialConfigValidation(t *testing.T) {
	base := sftpfs.Config{
		Host: "127.0.0.1", Port: 22, Username: "u",
		AuthMethod: sftpfs.AuthPassword, Password: "super-secret-password",
		KnownHostsPath: "known_hosts",
	}
	cases := []struct {
		name   string
		mutate func(*sftpfs.Config)
		want   string
	}{
		{"empty host", func(c *sftpfs.Config) { c.Host = "  " }, "主机不能为空"},
		{"negative port", func(c *sftpfs.Config) { c.Port = -1 }, "端口无效"},
		{"port too large", func(c *sftpfs.Config) { c.Port = 70000 }, "端口无效"},
		{"empty username", func(c *sftpfs.Config) { c.Username = "" }, "用户名不能为空"},
		{"empty known_hosts", func(c *sftpfs.Config) { c.KnownHostsPath = "" }, "known_hosts 路径不能为空"},
		{"bad auth method", func(c *sftpfs.Config) { c.AuthMethod = "agent" }, "不支持的认证方式"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := base
			tc.mutate(&cfg)
			c, err := sftpfs.Dial(context.Background(), cfg, nil)
			if c != nil {
				_ = c.Close()
				t.Fatal("Dial returned a client for invalid config")
			}
			requireKind(t, err, remote.KindOther)
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error %q does not contain %q", err.Error(), tc.want)
			}
			if got := remote.Friendly(err); !strings.Contains(got, "其他错误") || strings.Contains(got, "super-secret-password") {
				t.Errorf("Friendly = %q", got)
			}
		})
	}

	// AuthPassword / AuthKey constant spellings.
	if sftpfs.AuthPassword != "password" || sftpfs.AuthKey != "key" ||
		sftpfs.AuthMethodPassword != "password" || sftpfs.AuthMethodKey != "key" {
		t.Fatal("unexpected auth method constants")
	}
}

func TestDialWrongPasswordAndUsername(t *testing.T) {
	srv := newTestServer(t, newMemVFS())
	for _, tc := range []struct {
		name     string
		username string
		password string
	}{
		{"wrong password", srv.user, "definitely-the-wrong-password"},
		{"wrong username", "intruder", srv.password},
	} {
		t.Run(tc.name, func(t *testing.T) {
			khPath := filepath.Join(t.TempDir(), "known_hosts")
			prompt := acceptAllPrompt()
			cfg := startingConfig(srv, khPath)
			cfg.Username = tc.username
			cfg.Password = tc.password
			client, err := sftpfs.Dial(context.Background(), cfg, prompt.prompt)
			if client != nil {
				_ = client.Close()
				t.Fatal("Dial succeeded with bad credentials")
			}
			requireKind(t, err, remote.KindAuth)
			if got := remote.Friendly(err); got != "认证失败" {
				t.Errorf("Friendly = %q, want 认证失败", got)
			}
			msg := err.Error() + " " + remote.Friendly(err)
			for _, secret := range []string{tc.password, srv.password} {
				if strings.Contains(msg, secret) {
					t.Errorf("error output leaked a password")
				}
			}
			if remote.IsDisconnect(err) || remote.IsCanceled(err) {
				t.Errorf("auth error misclassified: %v", err)
			}
			if got := prompt.count(); got != 1 {
				t.Errorf("prompt calls = %d, want 1 (host must be confirmed before auth)", got)
			}
			// Trusting the host key happens before authentication; an auth
			// failure must not erase the newly trusted record.
			if fi, statErr := os.Stat(khPath); statErr != nil || fi.Size() == 0 {
				t.Errorf("trusted host key was not persisted before auth: stat err=%v", statErr)
			}
		})
	}
}

func TestDialKeyAuthenticationMatrix(t *testing.T) {
	srv := newTestServer(t, newMemVFS())
	khPath := filepath.Join(t.TempDir(), "known_hosts")

	// Establish a trusted host record once with password auth.
	bootstrap, err := sftpfs.Dial(context.Background(), startingConfig(srv, khPath), acceptAllPrompt().prompt)
	if err != nil {
		t.Fatalf("bootstrap Dial: %v", err)
	}
	_ = bootstrap.Close()

	noPrompt := &promptLog{reply: func(context.Context, sftpfs.HostKeyInfo) (bool, error) {
		t.Errorf("unexpected prompt for already known host")
		return false, nil
	}}

	// Unencrypted private key, no passphrase.
	keySigner, keyPEM := newTestClientKey(t, "")
	srv.allowKey(keySigner.PublicKey())
	keyPath := writeKeyFile(t, "id_ed25519", keyPEM)
	keyCfg := startingConfig(srv, khPath)
	keyCfg.AuthMethod = sftpfs.AuthKey
	keyCfg.Password = ""
	keyCfg.KeyPath = keyPath
	t.Run("unencrypted key without passphrase", func(t *testing.T) {
		client, err := sftpfs.Dial(context.Background(), keyCfg, noPrompt.prompt)
		if err != nil {
			t.Fatalf("Dial with key: %v", err)
		}
		defer client.Close()
		if _, err := client.RealPath(context.Background(), "."); err != nil {
			t.Errorf("RealPath on key-authenticated session: %v", err)
		}
		if got := client.HostKeyWarning(); got != "" {
			t.Errorf("warning = %q", got)
		}
	})

	// Encrypted private key with the correct passphrase.
	const passphrase = "correct-horse-battery-staple"
	encSigner, encPEM := newTestClientKey(t, passphrase)
	srv.allowKey(encSigner.PublicKey())
	encPath := writeKeyFile(t, "id_ed25519_enc", encPEM)
	encCfg := keyCfg
	encCfg.KeyPath = encPath
	encCfg.KeyPassphrase = passphrase
	t.Run("encrypted key correct passphrase", func(t *testing.T) {
		client, err := sftpfs.Dial(context.Background(), encCfg, noPrompt.prompt)
		if err != nil {
			t.Fatalf("Dial with encrypted key: %v", err)
		}
		defer client.Close()
		if entries, err := client.List(context.Background(), "/docs"); err != nil || len(entries) == 0 {
			t.Errorf("List = %d entries, err=%v", len(entries), err)
		}
	})

	// Encrypted key with wrong passphrase.
	t.Run("encrypted key wrong passphrase", func(t *testing.T) {
		cfg := encCfg
		const wrong = "wrong-passphrase-zzz"
		cfg.KeyPassphrase = wrong
		client, err := sftpfs.Dial(context.Background(), cfg, noPrompt.prompt)
		if client != nil {
			_ = client.Close()
			t.Fatal("Dial succeeded with wrong passphrase")
		}
		requireKind(t, err, remote.KindKeyPassphrase)
		if got := remote.Friendly(err); got != "私钥或口令错误" {
			t.Errorf("Friendly = %q", got)
		}
		out := err.Error() + " " + remote.Friendly(err)
		for _, secret := range []string{passphrase, wrong} {
			if strings.Contains(out, secret) {
				t.Errorf("error output leaked passphrase material")
			}
		}
		if strings.Contains(out, "PRIVATE KEY") {
			t.Errorf("error output leaked private key content")
		}
	})

	// Encrypted key with empty passphrase.
	t.Run("encrypted key empty passphrase", func(t *testing.T) {
		cfg := encCfg
		cfg.KeyPassphrase = ""
		client, err := sftpfs.Dial(context.Background(), cfg, noPrompt.prompt)
		if client != nil {
			_ = client.Close()
			t.Fatal("Dial succeeded without the key passphrase")
		}
		requireKind(t, err, remote.KindKeyPassphrase)
		var missing *ssh.PassphraseMissingError
		if !errors.As(err, &missing) {
			t.Errorf("error chain does not expose *ssh.PassphraseMissingError: %v", err)
		}
	})

	// Unencrypted key but a passphrase supplied: x/crypto rejects it.
	t.Run("unencrypted key with stray passphrase", func(t *testing.T) {
		cfg := keyCfg
		cfg.KeyPassphrase = "stray-passphrase"
		client, err := sftpfs.Dial(context.Background(), cfg, noPrompt.prompt)
		if client != nil {
			_ = client.Close()
			t.Fatal("Dial succeeded for unencrypted key with stray passphrase")
		}
		requireKind(t, err, remote.KindKeyPassphrase)
	})

	// Missing and malformed key files keep the cause via Unwrap.
	t.Run("missing key file", func(t *testing.T) {
		cfg := keyCfg
		cfg.KeyPath = filepath.Join(t.TempDir(), "does-not-exist")
		client, err := sftpfs.Dial(context.Background(), cfg, noPrompt.prompt)
		if client != nil {
			_ = client.Close()
			t.Fatal("Dial succeeded with missing key file")
		}
		requireKind(t, err, remote.KindKeyPassphrase)
		if !errors.Is(err, os.ErrNotExist) {
			t.Errorf("error %v should wrap os.ErrNotExist", err)
		}
	})
	t.Run("malformed key file", func(t *testing.T) {
		cfg := keyCfg
		cfg.KeyPath = writeKeyFile(t, "garbage", []byte("this is not a private key"))
		client, err := sftpfs.Dial(context.Background(), cfg, noPrompt.prompt)
		if client != nil {
			_ = client.Close()
			t.Fatal("Dial succeeded with malformed key file")
		}
		requireKind(t, err, remote.KindKeyPassphrase)
	})
	t.Run("oversized key file", func(t *testing.T) {
		cfg := keyCfg
		cfg.KeyPath = writeKeyFile(t, "oversized", bytes.Repeat([]byte("K"), (1<<20)+1))
		client, err := sftpfs.Dial(context.Background(), cfg, noPrompt.prompt)
		if client != nil {
			_ = client.Close()
			t.Fatal("Dial succeeded with an oversized private key file")
		}
		requireKind(t, err, remote.KindKeyPassphrase)
		if !strings.Contains(err.Error(), "过大") {
			t.Errorf("oversized key error = %v, want explicit size-limit message", err)
		}
	})

	// Valid but unauthorized key: server rejects the authentication.
	t.Run("valid key rejected by server", func(t *testing.T) {
		other, otherPEM := newTestClientKey(t, "")
		_ = other
		cfg := keyCfg
		cfg.KeyPath = writeKeyFile(t, "unauthorized", otherPEM)
		client, err := sftpfs.Dial(context.Background(), cfg, noPrompt.prompt)
		if client != nil {
			_ = client.Close()
			t.Fatal("Dial succeeded with unauthorized key")
		}
		requireKind(t, err, remote.KindAuth)
		if strings.Contains(err.Error(), "PRIVATE KEY") {
			t.Errorf("error output leaked private key content")
		}
	})
}

func TestHostKeyUnknownDeclinedAndPromptErrors(t *testing.T) {
	srv := newTestServer(t, newMemVFS())

	t.Run("declined", func(t *testing.T) {
		khPath := filepath.Join(t.TempDir(), "known_hosts")
		prompt := rejectAllPrompt()
		client, err := sftpfs.Dial(context.Background(), startingConfig(srv, khPath), prompt.prompt)
		if client != nil {
			_ = client.Close()
			t.Fatal("Dial succeeded after declining host key")
		}
		requireKind(t, err, remote.KindHostKeyUnknown)
		if got := remote.Friendly(err); got != "未信任主机" {
			t.Errorf("Friendly = %q, want 未信任主机", got)
		}
		if got := prompt.count(); got != 1 {
			t.Errorf("prompt calls = %d, want 1", got)
		}
		data, readErr := os.ReadFile(khPath)
		if readErr != nil {
			t.Fatalf("read known_hosts: %v", readErr)
		}
		if len(data) != 0 {
			t.Errorf("known_hosts was modified after declining: %q", string(data))
		}
		if remote.IsCanceled(err) || remote.IsDisconnect(err) {
			t.Errorf("declined host key misclassified: %v", err)
		}
	})

	t.Run("no prompt provided", func(t *testing.T) {
		khPath := filepath.Join(t.TempDir(), "known_hosts")
		client, err := sftpfs.Dial(context.Background(), startingConfig(srv, khPath), nil)
		if client != nil {
			_ = client.Close()
			t.Fatal("Dial succeeded without a prompt for unknown host")
		}
		requireKind(t, err, remote.KindHostKeyUnknown)
	})

	t.Run("prompt returns error", func(t *testing.T) {
		khPath := filepath.Join(t.TempDir(), "known_hosts")
		promptErr := errors.New("dialog closed by user")
		prompt := &promptLog{reply: func(context.Context, sftpfs.HostKeyInfo) (bool, error) {
			return false, promptErr
		}}
		client, err := sftpfs.Dial(context.Background(), startingConfig(srv, khPath), prompt.prompt)
		if client != nil {
			_ = client.Close()
			t.Fatal("Dial succeeded after prompt error")
		}
		requireKind(t, err, remote.KindHostKeyUnknown)
		if !errors.Is(err, promptErr) {
			t.Errorf("prompt error cause was not preserved: %v", err)
		}
		data, readErr := os.ReadFile(khPath)
		if readErr != nil || len(data) != 0 {
			t.Errorf("known_hosts modified after prompt error: %q, err=%v", string(data), readErr)
		}
	})
}

func TestHostKeyPromptCancellation(t *testing.T) {
	srv := newTestServer(t, newMemVFS())

	t.Run("context canceled while prompt awaits ctx", func(t *testing.T) {
		khPath := filepath.Join(t.TempDir(), "known_hosts")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		entered := make(chan struct{})
		prompt := &promptLog{reply: func(pctx context.Context, _ sftpfs.HostKeyInfo) (bool, error) {
			close(entered)
			<-pctx.Done()
			return false, pctx.Err()
		}}
		type dialResult struct {
			client *sftpfs.Client
			err    error
		}
		results := make(chan dialResult, 1)
		go func() {
			c, err := sftpfs.Dial(ctx, startingConfig(srv, khPath), prompt.prompt)
			results <- dialResult{client: c, err: err}
		}()

		await(t, entered, 3*time.Second, "prompt to be entered")
		cancel()
		res := await(t, results, 3*time.Second, "Dial to return after cancel")
		if res.client != nil {
			_ = res.client.Close()
			t.Fatal("Dial returned a client despite canceled context")
		}
		requireKind(t, res.err, remote.KindCanceled)
		if !remote.IsCanceled(res.err) || remote.IsDisconnect(res.err) {
			t.Errorf("cancel misclassified: %v", res.err)
		}
		if !errors.Is(res.err, context.Canceled) {
			t.Errorf("canceled error should wrap context.Canceled: %v", res.err)
		}
		if got := remote.Friendly(res.err); got != "操作已取消" {
			t.Errorf("Friendly = %q", got)
		}
		if data, readErr := os.ReadFile(khPath); readErr != nil || len(data) != 0 {
			t.Errorf("known_hosts was written despite cancellation: %q, err=%v", string(data), readErr)
		}
	})

	t.Run("context canceled while prompt ignores ctx", func(t *testing.T) {
		khPath := filepath.Join(t.TempDir(), "known_hosts")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		entered := make(chan struct{})
		release := make(chan struct{})
		t.Cleanup(func() {
			select {
			case <-release:
			default:
				close(release)
			}
		})
		prompt := &promptLog{reply: func(context.Context, sftpfs.HostKeyInfo) (bool, error) {
			close(entered)
			<-release
			return true, nil
		}}
		type dialResult struct {
			client *sftpfs.Client
			err    error
		}
		results := make(chan dialResult, 1)
		go func() {
			c, err := sftpfs.Dial(ctx, startingConfig(srv, khPath), prompt.prompt)
			results <- dialResult{client: c, err: err}
		}()

		await(t, entered, 3*time.Second, "prompt to be entered")
		cancel()
		res := await(t, results, 2*time.Second, "Dial to return even though prompt ignores ctx")
		if res.client != nil {
			_ = res.client.Close()
			t.Fatal("Dial returned a client despite canceled context")
		}
		requireKind(t, res.err, remote.KindCanceled)
		if data, readErr := os.ReadFile(khPath); readErr != nil || len(data) != 0 {
			t.Errorf("known_hosts was written despite cancellation: %q, err=%v", string(data), readErr)
		}
		close(release)
	})

	t.Run("context deadline while prompt waits", func(t *testing.T) {
		khPath := filepath.Join(t.TempDir(), "known_hosts")
		ctx, cancel := context.WithTimeout(context.Background(), 180*time.Millisecond)
		defer cancel()
		prompt := &promptLog{reply: func(pctx context.Context, _ sftpfs.HostKeyInfo) (bool, error) {
			<-pctx.Done()
			return false, pctx.Err()
		}}
		start := time.Now()
		client, err := sftpfs.Dial(ctx, startingConfig(srv, khPath), prompt.prompt)
		elapsed := time.Since(start)
		if client != nil {
			_ = client.Close()
			t.Fatal("Dial succeeded despite context deadline")
		}
		requireKind(t, err, remote.KindTimeout)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("deadline error does not wrap context.DeadlineExceeded: %v", err)
		}
		if elapsed > 3*time.Second {
			t.Errorf("Dial took %v to honor context deadline", elapsed)
		}
		if got := remote.Friendly(err); got != "连接超时" {
			t.Errorf("Friendly = %q, want 连接超时", got)
		}
	})
}

func TestHostKeySaveFailureStillConnectsWithWarning(t *testing.T) {
	vfs := newMemVFS()
	addBrowseFixture(vfs)
	srv := newTestServer(t, vfs)
	khPath := filepath.Join(t.TempDir(), "known_hosts")
	if err := os.WriteFile(khPath, nil, 0o600); err != nil {
		t.Fatalf("create empty known_hosts: %v", err)
	}

	// Prefer a real read-only file so we can also verify that the next Dial
	// prompts again. Some environments (root) can write read-only files; in
	// that case simulate the persistence failure during the prompt instead.
	readOnlyEnforced := false
	if err := os.Chmod(khPath, 0o444); err == nil {
		if f, err := os.OpenFile(khPath, os.O_WRONLY|os.O_APPEND, 0); err != nil {
			readOnlyEnforced = true
		} else {
			_ = f.Close()
		}
	}
	t.Cleanup(func() {
		if fi, statErr := os.Stat(khPath); statErr == nil && !fi.IsDir() {
			_ = os.Chmod(khPath, 0o644)
		}
	})

	var prompt *promptLog
	if readOnlyEnforced {
		prompt = acceptAllPrompt()
	} else {
		prompt = &promptLog{reply: func(context.Context, sftpfs.HostKeyInfo) (bool, error) {
			if err := os.Remove(khPath); err != nil {
				return false, err
			}
			if err := os.Mkdir(khPath, 0o700); err != nil {
				return false, err
			}
			return true, nil
		}}
	}

	client, err := sftpfs.Dial(context.Background(), startingConfig(srv, khPath), prompt.prompt)
	if err != nil {
		t.Fatalf("Dial must succeed even when saving the trusted host key fails: %v", err)
	}
	defer client.Close()

	if got := client.HostKeyWarning(); got != sftpfs.HostKeyNotSavedWarning {
		t.Errorf("HostKeyWarning = %q, want %q", got, sftpfs.HostKeyNotSavedWarning)
	}
	if got := client.HostKeyWarning(); got != "主机指纹未能保存，下次会再次询问" {
		t.Errorf("warning text = %q", got)
	}
	if got := client.HostKeySaveWarning(); got != sftpfs.HostKeyNotSavedWarning {
		t.Errorf("HostKeySaveWarning = %q", got)
	}
	entries, err := client.List(context.Background(), "/docs")
	if err != nil || len(entries) == 0 {
		t.Fatalf("connection unusable after failed host key save: entries=%d err=%v", len(entries), err)
	}

	if readOnlyEnforced {
		// The key was never saved, so a new connection must ask again and
		// again report the warning after the user consents.
		prompt2 := acceptAllPrompt()
		client2, err := sftpfs.Dial(context.Background(), startingConfig(srv, khPath), prompt2.prompt)
		if err != nil {
			t.Fatalf("second Dial with unsaved host key: %v", err)
		}
		defer client2.Close()
		if got := prompt2.count(); got != 1 {
			t.Errorf("second Dial prompt calls = %d, want 1", got)
		}
		if got := client2.HostKeyWarning(); got != sftpfs.HostKeyNotSavedWarning {
			t.Errorf("second client warning = %q, want %q", got, sftpfs.HostKeyNotSavedWarning)
		}
		if data, readErr := os.ReadFile(khPath); readErr != nil || len(data) != 0 {
			t.Errorf("read-only known_hosts changed: %q, err=%v", string(data), readErr)
		}
	}
}

func TestHostKeyMismatchAndRevocationRejected(t *testing.T) {
	srv := newTestServer(t, newMemVFS())

	t.Run("mismatched key rejected without overwrite", func(t *testing.T) {
		khPath := filepath.Join(t.TempDir(), "known_hosts")
		wrong := newTestSigner(t)
		original := knownhosts.Line([]string{knownhosts.Normalize(srv.addr())}, wrong.PublicKey()) + "\n"
		if err := os.WriteFile(khPath, []byte(original), 0o600); err != nil {
			t.Fatalf("write known_hosts: %v", err)
		}
		prompt := &promptLog{reply: func(context.Context, sftpfs.HostKeyInfo) (bool, error) {
			t.Errorf("prompt must not be shown for a mismatched host key")
			return true, nil
		}}
		client, err := sftpfs.Dial(context.Background(), startingConfig(srv, khPath), prompt.prompt)
		if client != nil {
			_ = client.Close()
			t.Fatal("Dial succeeded against a mismatched host key")
		}
		requireKind(t, err, remote.KindHostKeyMismatch)
		if got := remote.Friendly(err); got != "主机密钥不一致，已拒绝" {
			t.Errorf("Friendly = %q", got)
		}
		if prompt.count() != 0 {
			t.Errorf("prompt called %d times for mismatch, want 0", prompt.count())
		}
		var keyErr *knownhosts.KeyError
		if !errors.As(err, &keyErr) {
			t.Errorf("mismatch error does not chain to *knownhosts.KeyError: %v", err)
		} else if len(keyErr.Want) == 0 {
			t.Errorf("chain KeyError.Want is empty for mismatch")
		}
		after, readErr := os.ReadFile(khPath)
		if readErr != nil {
			t.Fatalf("read known_hosts: %v", readErr)
		}
		if string(after) != original {
			t.Errorf("known_hosts was overwritten on mismatch:\n got %q\nwant %q", string(after), original)
		}
	})

	t.Run("revoked key rejected without overwrite", func(t *testing.T) {
		khPath := filepath.Join(t.TempDir(), "known_hosts")
		original := "@revoked " + knownhosts.Line([]string{knownhosts.Normalize(srv.addr())}, srv.hostSigner.PublicKey()) + "\n"
		if err := os.WriteFile(khPath, []byte(original), 0o600); err != nil {
			t.Fatalf("write known_hosts: %v", err)
		}
		prompt := &promptLog{reply: func(context.Context, sftpfs.HostKeyInfo) (bool, error) {
			t.Errorf("prompt must not be shown for a revoked host key")
			return true, nil
		}}
		client, err := sftpfs.Dial(context.Background(), startingConfig(srv, khPath), prompt.prompt)
		if client != nil {
			_ = client.Close()
			t.Fatal("Dial succeeded against a revoked host key")
		}
		requireKind(t, err, remote.KindHostKeyMismatch)
		if prompt.count() != 0 {
			t.Errorf("prompt called %d times for revoked key, want 0", prompt.count())
		}
		var revoked *knownhosts.RevokedError
		if !errors.As(err, &revoked) {
			t.Errorf("error does not chain to *knownhosts.RevokedError: %v", err)
		}
		after, readErr := os.ReadFile(khPath)
		if readErr != nil {
			t.Fatalf("read known_hosts: %v", readErr)
		}
		if string(after) != original {
			t.Errorf("known_hosts was modified for a revoked key")
		}
	})
}

func TestHostKeyPathDirectoryConnectsWithWarning(t *testing.T) {
	srv := newTestServer(t, newMemVFS())
	khPath := t.TempDir() // a directory, not a known_hosts file
	prompt := acceptAllPrompt()
	client, err := sftpfs.Dial(context.Background(), startingConfig(srv, khPath), prompt.prompt)
	if err != nil {
		t.Fatalf("Dial with directory known_hosts path: %v", err)
	}
	defer client.Close()
	if got := prompt.count(); got != 1 {
		t.Errorf("prompt calls = %d, want 1", got)
	}
	if got := client.HostKeyWarning(); got != sftpfs.HostKeyNotSavedWarning {
		t.Errorf("HostKeyWarning = %q, want %q", got, sftpfs.HostKeyNotSavedWarning)
	}
	if entries, err := client.List(context.Background(), "/other"); err != nil || len(entries) != 0 {
		t.Errorf("List on connection with unsaved host key: entries=%d err=%v", len(entries), err)
	}
}

func TestDialPreCanceledContext(t *testing.T) {
	srv := newTestServer(t, newMemVFS())
	khPath := filepath.Join(t.TempDir(), "known_hosts")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	prompt := acceptAllPrompt()
	client, err := sftpfs.Dial(ctx, startingConfig(srv, khPath), prompt.prompt)
	if client != nil {
		_ = client.Close()
		t.Fatal("Dial succeeded with a pre-canceled context")
	}
	requireKind(t, err, remote.KindCanceled)
	if !remote.IsCanceled(err) || remote.IsDisconnect(err) {
		t.Errorf("pre-canceled error misclassified: %v", err)
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("error does not wrap context.Canceled: %v", err)
	}
	if prompt.count() != 0 {
		t.Errorf("prompt called %d times, want 0", prompt.count())
	}
	if _, statErr := os.Stat(khPath); !os.IsNotExist(statErr) {
		t.Errorf("known_hosts should not be created for a pre-canceled Dial; stat err=%v", statErr)
	}
}

func TestDialRefusedConnection(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	_ = ln.Close()

	khPath := filepath.Join(t.TempDir(), "known_hosts")
	cfg := sftpfs.Config{
		Host: "127.0.0.1", Port: port, Username: "u",
		AuthMethod: sftpfs.AuthPassword, Password: "p",
		KnownHostsPath: khPath, Timeout: 2 * time.Second,
	}
	prompt := acceptAllPrompt()
	client, err := sftpfs.Dial(context.Background(), cfg, prompt.prompt)
	if client != nil {
		_ = client.Close()
		t.Fatal("Dial succeeded on a closed port")
	}
	requireKind(t, err, remote.KindRefused)
	if got := remote.Friendly(err); got != "拒绝连接" {
		t.Errorf("Friendly = %q, want 拒绝连接", got)
	}
	if remote.IsCanceled(err) || remote.IsDisconnect(err) {
		t.Errorf("refused connection misclassified: %v", err)
	}
	if prompt.count() != 0 {
		t.Errorf("prompt called %d times for refused connection, want 0", prompt.count())
	}
}

func TestDialHandshakeProtocolFailureIsOther(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen: %v", err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	served := make(chan struct{})
	go func() {
		defer close(served)
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		_, _ = c.Write([]byte("this is not an SSH server banner\r\n"))
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		<-served
	})

	khPath := filepath.Join(t.TempDir(), "known_hosts")
	cfg := sftpfs.Config{
		Host: "127.0.0.1", Port: port, Username: "u",
		AuthMethod: sftpfs.AuthPassword, Password: "p",
		KnownHostsPath: khPath, Timeout: 2 * time.Second,
	}
	client, err := sftpfs.Dial(context.Background(), cfg, acceptAllPrompt().prompt)
	if client != nil {
		_ = client.Close()
		t.Fatal("Dial succeeded against a non-SSH peer")
	}
	requireKind(t, err, remote.KindOther)
	if got := remote.Friendly(err); !strings.HasPrefix(got, "其他错误：") {
		t.Errorf("Friendly = %q, want 其他错误 with detail", got)
	}
	if remote.IsCanceled(err) || remote.IsDisconnect(err) {
		t.Errorf("protocol failure misclassified: %v", err)
	}
}

// stallListener accepts TCP connections and never sends any bytes. It returns
// the listening port and a channel closed when the first connection arrives.
func stallListener(t *testing.T) (int, <-chan struct{}) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("stall listen: %v", err)
	}
	accepted := make(chan struct{})
	var acceptedOnce sync.Once
	var mu sync.Mutex
	var conns []net.Conn
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			conns = append(conns, c)
			mu.Unlock()
			acceptedOnce.Do(func() { close(accepted) })
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		mu.Lock()
		for _, c := range conns {
			_ = c.Close()
		}
		mu.Unlock()
	})
	return ln.Addr().(*net.TCPAddr).Port, accepted
}

func TestDialHandshakeTimeout(t *testing.T) {
	port, _ := stallListener(t)
	khPath := filepath.Join(t.TempDir(), "known_hosts")
	cfg := sftpfs.Config{
		Host: "127.0.0.1", Port: port, Username: "u",
		AuthMethod: sftpfs.AuthPassword, Password: "p",
		KnownHostsPath: khPath, Timeout: 180 * time.Millisecond,
	}
	start := time.Now()
	client, err := sftpfs.Dial(context.Background(), cfg, acceptAllPrompt().prompt)
	elapsed := time.Since(start)
	if client != nil {
		_ = client.Close()
		t.Fatal("Dial succeeded against a silent TCP peer")
	}
	requireKind(t, err, remote.KindTimeout)
	if got := remote.Friendly(err); got != "连接超时" {
		t.Errorf("Friendly = %q, want 连接超时", got)
	}
	if remote.IsCanceled(err) || remote.IsDisconnect(err) {
		t.Errorf("timeout misclassified: %v", err)
	}
	if elapsed < 100*time.Millisecond || elapsed > 4*time.Second {
		t.Errorf("handshake timeout elapsed = %v, want roughly the configured timeout", elapsed)
	}
}

func TestDialCancelDuringHandshake(t *testing.T) {
	port, accepted := stallListener(t)
	khPath := filepath.Join(t.TempDir(), "known_hosts")
	cfg := sftpfs.Config{
		Host: "127.0.0.1", Port: port, Username: "u",
		AuthMethod: sftpfs.AuthPassword, Password: "p",
		KnownHostsPath: khPath, Timeout: 10 * time.Second,
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type dialResult struct {
		client *sftpfs.Client
		err    error
	}
	results := make(chan dialResult, 1)
	go func() {
		c, err := sftpfs.Dial(ctx, cfg, acceptAllPrompt().prompt)
		results <- dialResult{client: c, err: err}
	}()
	await(t, accepted, 3*time.Second, "stalled peer to accept TCP connection")
	cancel()
	res := await(t, results, 3*time.Second, "Dial to abort a stalled handshake on cancel")
	if res.client != nil {
		_ = res.client.Close()
		t.Fatal("Dial returned a client after handshake cancellation")
	}
	requireKind(t, res.err, remote.KindCanceled)
	if !remote.IsCanceled(res.err) || remote.IsDisconnect(res.err) {
		t.Errorf("handshake cancel misclassified: %v", res.err)
	}
	if !errors.Is(res.err, context.Canceled) {
		t.Errorf("error should wrap context.Canceled: %v", res.err)
	}
	if got := remote.Friendly(res.err); got != "操作已取消" {
		t.Errorf("Friendly = %q", got)
	}
}

func TestDialContextDeadlineDuringHandshake(t *testing.T) {
	port, accepted := stallListener(t)
	khPath := filepath.Join(t.TempDir(), "known_hosts")
	cfg := sftpfs.Config{
		Host: "127.0.0.1", Port: port, Username: "u",
		AuthMethod: sftpfs.AuthPassword, Password: "p",
		KnownHostsPath: khPath, Timeout: 10 * time.Second,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 180*time.Millisecond)
	defer cancel()
	type dialResult struct {
		client *sftpfs.Client
		err    error
	}
	results := make(chan dialResult, 1)
	go func() {
		c, err := sftpfs.Dial(ctx, cfg, acceptAllPrompt().prompt)
		results <- dialResult{client: c, err: err}
	}()
	await(t, accepted, 3*time.Second, "stalled peer to accept TCP connection")
	res := await(t, results, 3*time.Second, "Dial to honor context deadline")
	if res.client != nil {
		_ = res.client.Close()
		t.Fatal("Dial returned a client after context deadline")
	}
	requireKind(t, res.err, remote.KindTimeout)
	if !errors.Is(res.err, context.DeadlineExceeded) {
		t.Errorf("error should wrap context.DeadlineExceeded: %v", res.err)
	}
}
