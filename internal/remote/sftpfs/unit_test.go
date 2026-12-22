package sftpfs

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"

	"linux-file-look/internal/remote"
)

func TestNormalizeAbsPath(t *testing.T) {
	cases := []struct{ in, want string }{
		{"", "/"},
		{".", "/"},
		{"/", "/"},
		{"///", "/"},
		{"/a//b/", "/a/b"},
		{"/a/./b/../c", "/a/c"},
		{"a/b", "/a/b"},
		{"../x", "/x"},
		{"//docs///sub/..", "/docs"},
		{"/dir/中文 空格/..", "/dir"},
		{"/..", "/"},
		{"/a/b/..", "/a"},
		{"/a/.../b", "/a/.../b"},
	}
	for _, tc := range cases {
		if got := normalizeAbsPath(tc.in); got != tc.want {
			t.Errorf("normalizeAbsPath(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

type fakeFileInfo struct {
	name string
	mode fs.FileMode
	size int64
	mod  time.Time
}

func (f fakeFileInfo) Name() string       { return f.name }
func (f fakeFileInfo) Size() int64        { return f.size }
func (f fakeFileInfo) Mode() fs.FileMode  { return f.mode }
func (f fakeFileInfo) ModTime() time.Time { return f.mod }
func (f fakeFileInfo) IsDir() bool        { return f.mode.IsDir() }
func (f fakeFileInfo) Sys() any           { return nil }

func TestEntryFromInfo(t *testing.T) {
	mod := time.Unix(1700000000, 0)
	cases := []struct {
		name      string
		mode      fs.FileMode
		isDir     bool
		isSymlink bool
		typ       string
	}{
		{"file", 0o644, false, false, "file"},
		{"dir", fs.ModeDir | 0o755, true, false, "dir"},
		{"symlink", fs.ModeSymlink | 0o777, false, true, "symlink"},
		{"fifo", fs.ModeNamedPipe | 0o640, false, false, "other"},
		{"socket", fs.ModeSocket | 0o600, false, false, "other"},
		{"device", fs.ModeDevice | fs.ModeCharDevice | 0o600, false, false, "other"},
	}
	for _, tc := range cases {
		fi := fakeFileInfo{name: tc.name, mode: tc.mode, size: 42, mod: mod}
		e := entryFromInfo("/dir/"+tc.name, tc.name, fi)
		if e.Path != "/dir/"+tc.name || e.Name != tc.name || e.IsDir != tc.isDir || e.IsSymlink != tc.isSymlink ||
			e.Size != 42 || !e.ModTime.Equal(mod) || e.Mode != tc.mode || e.Type != tc.typ {
			t.Errorf("entryFromInfo(%s) = %+v, want type=%s isDir=%v isSymlink=%v", tc.name, e, tc.typ, tc.isDir, tc.isSymlink)
		}
	}
}

func TestConfigStringRedactsSecrets(t *testing.T) {
	const password = "P@ssw0rd-SECRET-123"
	const passphrase = "key-passphrase-SECRET-456"
	cfg := Config{
		Host: "example.com", Port: 2222, Username: "alice",
		AuthMethod: AuthKey, Password: password,
		KeyPath: "/home/alice/.ssh/id_ed25519", KeyPassphrase: passphrase,
		KnownHostsPath: "/home/alice/.config/lfl/known_hosts", Timeout: 7 * time.Second,
	}
	outputs := []string{
		cfg.String(),
		cfg.GoString(),
		fmt.Sprintf("%s", cfg),
		fmt.Sprintf("%v", cfg),
		fmt.Sprintf("%+v", cfg),
		fmt.Sprintf("%#v", cfg),
		fmt.Sprintf("%v", &cfg),
		fmt.Sprintf("%#v", &cfg),
	}
	for i, out := range outputs {
		if strings.Contains(out, password) || strings.Contains(out, passphrase) {
			t.Errorf("output[%d] leaked a secret: %q", i, out)
		}
		if !strings.Contains(out, "[REDACTED]") {
			t.Errorf("output[%d] does not mark redaction: %q", i, out)
		}
	}
	if !strings.Contains(cfg.String(), "example.com") || !strings.Contains(cfg.String(), "alice") {
		t.Errorf("Config.String lost non-secret fields: %q", cfg.String())
	}
}

func TestHostKeyInfoFormatting(t *testing.T) {
	const fp = "SHA256:abcdefghijklmnopqrstuvwxyz0123456789ABCDEFG"
	cases := []struct {
		info HostKeyInfo
		want string
	}{
		{HostKeyInfo{Host: "example.com", Port: 22}, "example.com:22"},
		{HostKeyInfo{Host: "example.com", Port: 2222}, "[example.com]:2222"},
		{HostKeyInfo{Host: "2001:db8::1", Port: 22}, "[2001:db8::1]:22"},
		{HostKeyInfo{Host: "2001:db8::1", Port: 2222}, "[2001:db8::1]:2222"},
		{HostKeyInfo{Host: "127.0.0.1", Port: 0}, "127.0.0.1:22"},
		{HostKeyInfo{Host: "[127.0.0.1]", Port: 2222}, "[127.0.0.1]:2222"},
	}
	for _, tc := range cases {
		if got := tc.info.Address(); got != tc.want {
			t.Errorf("Address(%+v) = %q, want %q", tc.info, got, tc.want)
		}
	}
	info := HostKeyInfo{Host: "example.com", Port: 2222, Algorithm: "ssh-ed25519", Fingerprint: fp}
	rendered := info.String()
	for _, part := range []string{"[example.com]:2222", "ssh-ed25519", fp} {
		if !strings.Contains(rendered, part) {
			t.Errorf("HostKeyInfo.String() = %q, missing %q", rendered, part)
		}
	}
}

func testPublicKey(t *testing.T) ssh.PublicKey {
	t.Helper()
	pub, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("generate key: %v", err)
	}
	sshPub, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatalf("ssh public key: %v", err)
	}
	return sshPub
}

func TestAppendKnownHostLineFormatsAndNewlines(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "known_hosts")
	key1 := testPublicKey(t)
	key2 := testPublicKey(t)

	// Existing last line without trailing newline: append must not glue lines.
	if err := os.WriteFile(path, []byte("# pre-existing comment"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := appendKnownHostLine(path, "example.com:2222", key1); err != nil {
		t.Fatalf("append first line: %v", err)
	}
	data, _ := os.ReadFile(path)
	want1 := knownhosts.Line([]string{"[example.com]:2222"}, key1) + "\n"
	if string(data) != "# pre-existing comment\n"+want1 {
		t.Errorf("content after first append = %q, want comment + newline + %q", string(data), want1)
	}
	// Default port uses the bare hostname form; existing newline not doubled.
	if err := appendKnownHostLine(path, "example.com:22", key2); err != nil {
		t.Fatalf("append second line: %v", err)
	}
	data, _ = os.ReadFile(path)
	want2 := knownhosts.Line([]string{"example.com"}, key2) + "\n"
	if string(data) != "# pre-existing comment\n"+want1+want2 {
		t.Errorf("content after second append = %q", string(data))
	}
	if _, err := knownhosts.New(path); err != nil {
		t.Errorf("knownhosts.New cannot parse appended file: %v", err)
	}

	// Missing file is created with mode 0600 on Unix-like systems.
	path2 := filepath.Join(dir, "nested", "known_hosts")
	if err := os.MkdirAll(filepath.Dir(path2), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := appendKnownHostLine(path2, "[2001:db8::1]:2222", key1); err != nil {
		t.Fatalf("append to new file: %v", err)
	}
	data, _ = os.ReadFile(path2)
	if string(data) != knownhosts.Line([]string{"[2001:db8::1]:2222"}, key1)+"\n" {
		t.Errorf("new file content = %q", string(data))
	}
	if runtime.GOOS != "windows" {
		if fi, err := os.Stat(path2); err != nil || fi.Mode().Perm() != 0o600 {
			t.Errorf("new known_hosts perm = %v, err=%v; want 0600", fi.Mode().Perm(), err)
		}
	}
}

func TestLoadKnownHostsCallbackCreatesStrictEmptyFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "known_hosts")
	cb, err := loadKnownHostsCallback(path)
	if err != nil {
		t.Fatalf("loadKnownHostsCallback(missing): %v", err)
	}
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("known_hosts was not created: %v", err)
	}
	if fi.Size() != 0 {
		t.Errorf("new known_hosts size = %d, want 0", fi.Size())
	}
	if runtime.GOOS != "windows" && fi.Mode().Perm() != 0o600 {
		t.Errorf("new known_hosts mode = %o, want 0600", fi.Mode().Perm())
	}
	// The empty database must strictly reject any key as unknown.
	key := testPublicKey(t)
	remoteAddr := &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 22}
	err = cb("example.com:22", remoteAddr, key)
	if err == nil {
		t.Fatal("empty known_hosts callback accepted a key")
	}
	var keyErr *knownhosts.KeyError
	if !errors.As(err, &keyErr) || len(keyErr.Want) != 0 {
		t.Errorf("empty DB error = %v, want KeyError with empty Want", err)
	}

	// A missing parent directory is created for the local known_hosts file.
	nested := filepath.Join(dir, "nested", "data", "known_hosts")
	if _, err := loadKnownHostsCallback(nested); err != nil {
		t.Fatalf("loadKnownHostsCallback(nested): %v", err)
	}
	if fi, err := os.Stat(nested); err != nil || fi.Size() != 0 {
		t.Errorf("nested known_hosts not created empty: fi=%v err=%v", fi, err)
	}

	// A directory at the known_hosts path cannot hold records; the loader
	// falls back to an empty strict database (unknown keys still rejected
	// without trust, and later append failure surfaces as a warning).
	dirPath := filepath.Join(dir, "as-dir")
	if err := os.Mkdir(dirPath, 0o700); err != nil {
		t.Fatal(err)
	}
	dirCB, err := loadKnownHostsCallback(dirPath)
	if err != nil {
		t.Fatalf("loadKnownHostsCallback(directory): %v", err)
	}
	if err := dirCB("example.com:22", remoteAddr, key); err == nil {
		t.Error("directory fallback accepted an unknown host key without trust")
	}
}

func TestClassifySessionError(t *testing.T) {
	cases := []struct {
		name string
		err  error
		want remote.ErrorKind
	}{
		{"sftp no such file", sftp.ErrSSHFxNoSuchFile, remote.KindNotExist},
		{"wrapped no such file", fmt.Errorf("ctx: %w", sftp.ErrSSHFxNoSuchFile), remote.KindNotExist},
		{"os not exist", os.ErrNotExist, remote.KindNotExist},
		{"sftp permission", sftp.ErrSSHFxPermissionDenied, remote.KindPermission},
		{"wrapped permission", fmt.Errorf("outer: %w", sftp.ErrSSHFxPermissionDenied), remote.KindPermission},
		{"os permission", os.ErrPermission, remote.KindPermission},
		{"sftp connection lost", sftp.ErrSSHFxConnectionLost, remote.KindDisconnected},
		{"status connection lost", &sftp.StatusError{Code: uint32(sftp.ErrSSHFxConnectionLost)}, remote.KindDisconnected},
		{"connection lost wrapping EOF", fmt.Errorf("%w: %w", sftp.ErrSSHFxConnectionLost, io.EOF), remote.KindDisconnected},
		{"sftp no connection", sftp.ErrSSHFxNoConnection, remote.KindDisconnected},
		{"net closed", net.ErrClosed, remote.KindDisconnected},
		{"plain EOF on session op", io.EOF, remote.KindDisconnected},
		{"unexpected EOF", io.ErrUnexpectedEOF, remote.KindDisconnected},
		{"context canceled", context.Canceled, remote.KindCanceled},
		{"wrapped context canceled", fmt.Errorf("x: %w", context.Canceled), remote.KindCanceled},
		{"context deadline", context.DeadlineExceeded, remote.KindTimeout},
		{"generic failure", errors.New("backend exploded"), remote.KindOther},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := classifySessionError("op", tc.err)
			if err == nil {
				t.Fatal("classifySessionError returned nil")
			}
			if got := remote.KindOf(err); got != tc.want {
				t.Errorf("kind = %q, want %q (err=%v)", got, tc.want, err)
			}
			if !errors.Is(err, tc.err) {
				t.Errorf("classified error does not unwrap to original cause: %v", err)
			}
		})
	}

	// An already classified error is returned unchanged (same pointer).
	pre := remote.Wrap(remote.KindNotExist, "stat", sftp.ErrSSHFxNoSuchFile)
	if got := classifySessionError("list", pre); got != pre {
		t.Errorf("already classified error was rewrapped: got %v want %v", got, pre)
	}
	if got := classifySessionError("op", nil); got != nil {
		t.Errorf("classifySessionError(nil) = %v, want nil", got)
	}
}

func TestContextErrorNeverMisclassifiedAsDisconnect(t *testing.T) {
	// A cancellation that unblocks a transport error must keep its canceled
	// classification while preserving both causes.
	err := ctxError("stat", context.Canceled, fmt.Errorf("%w: %w", sftp.ErrSSHFxConnectionLost, io.EOF))
	if !remote.IsCanceled(err) {
		t.Errorf("IsCanceled = false for %v", err)
	}
	if remote.IsDisconnect(err) {
		t.Errorf("canceled error was misclassified as disconnect: %v", err)
	}
	if !errors.Is(err, context.Canceled) || !errors.Is(err, sftp.ErrSSHFxConnectionLost) {
		t.Errorf("both causes should remain discoverable: %v", err)
	}
	if got := remote.Friendly(err); got != "操作已取消" {
		t.Errorf("Friendly = %q, want 操作已取消", got)
	}

	timeoutErr := ctxError("list", context.DeadlineExceeded, nil)
	if got := remote.KindOf(timeoutErr); got != remote.KindTimeout {
		t.Errorf("DeadlineExceeded kind = %q, want timeout", got)
	}
	if !errors.Is(timeoutErr, context.DeadlineExceeded) {
		t.Errorf("DeadlineExceeded cause lost: %v", timeoutErr)
	}
}

func TestIsNormalEOF(t *testing.T) {
	if !isNormalEOF(io.EOF) {
		t.Error("plain io.EOF should be a normal EOF")
	}
	if !isNormalEOF(fmt.Errorf("short read: %w", io.EOF)) {
		t.Error("wrapped plain io.EOF should be a normal EOF")
	}
	transportEOF := fmt.Errorf("%w: %w", sftp.ErrSSHFxConnectionLost, io.EOF)
	if isNormalEOF(transportEOF) {
		t.Errorf("connection loss wrapping io.EOF must not be treated as normal EOF: %v", transportEOF)
	}
	if isNormalEOF(io.ErrUnexpectedEOF) {
		t.Error("unexpected EOF must not be treated as normal EOF")
	}
}

func TestReadPrivateKeyFileEnforcesOneMiBLimit(t *testing.T) {
	dir := t.TempDir()
	atLimit := filepath.Join(dir, "at-limit")
	if err := os.WriteFile(atLimit, bytesOf('K', maxPrivateKeyBytes), 0o600); err != nil {
		t.Fatalf("write at-limit key: %v", err)
	}
	data, err := readPrivateKeyFile(atLimit)
	if err != nil || len(data) != maxPrivateKeyBytes {
		t.Fatalf("read at limit = len %d err %v", len(data), err)
	}
	clear(data)

	overLimit := filepath.Join(dir, "over-limit")
	if err := os.WriteFile(overLimit, bytesOf('S', maxPrivateKeyBytes+1), 0o600); err != nil {
		t.Fatalf("write oversized key: %v", err)
	}
	data, err = readPrivateKeyFile(overLimit)
	if err == nil || data != nil {
		t.Fatalf("oversized key returned len=%d err=%v", len(data), err)
	}
	if !strings.Contains(err.Error(), "过大") {
		t.Errorf("oversized key error = %v, want readable size-limit message", err)
	}
}

func bytesOf(b byte, n int) []byte {
	data := make([]byte, n)
	for i := range data {
		data[i] = b
	}
	return data
}

func TestRunSSHKeepaliveResetsFailuresAndAborts(t *testing.T) {
	stop := make(chan struct{})
	done := make(chan struct{})
	aborted := make(chan struct{})
	outcomes := []error{
		errors.New("fail-1"),
		errors.New("fail-2"),
		nil, // a negative acknowledgement still proves liveness
		errors.New("fail-3"),
		errors.New("fail-4"),
		errors.New("fail-5"),
	}
	var calls atomic.Int32
	probe := func() (bool, error) {
		idx := int(calls.Add(1)) - 1
		if idx >= len(outcomes) {
			return false, errors.New("unexpected extra probe")
		}
		return false, outcomes[idx]
	}
	go runSSHKeepalive(stop, done, time.Millisecond, 200*time.Millisecond, 3, probe, func() {
		close(aborted)
	})
	select {
	case <-aborted:
	case <-time.After(2 * time.Second):
		t.Fatal("keepalive did not abort after three consecutive failures")
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("keepalive loop did not exit after abort")
	}
	if got := calls.Load(); got != 6 {
		t.Fatalf("probe calls = %d, want 6 (failures reset by the liveness reply)", got)
	}
}

func TestRunSSHKeepaliveTimeoutAndStopExitCleanly(t *testing.T) {
	release := make(chan struct{})
	stop := make(chan struct{})
	done := make(chan struct{})
	aborted := make(chan struct{})
	probe := func() (bool, error) {
		<-release
		return true, nil
	}
	go runSSHKeepalive(stop, done, time.Millisecond, 2*time.Millisecond, 2, probe, func() {
		close(aborted)
	})
	select {
	case <-aborted:
	case <-time.After(2 * time.Second):
		t.Fatal("unanswered keepalive probes did not reach the failure limit")
	}
	close(release)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("keepalive loop did not exit after timeout abort")
	}

	// Stopping an idle keeper must return immediately and release its ticker.
	idleStop := make(chan struct{})
	idleDone := make(chan struct{})
	go runSSHKeepalive(idleStop, idleDone, time.Hour, time.Hour, 3, func() (bool, error) {
		return true, nil
	}, func() {})
	close(idleStop)
	select {
	case <-idleDone:
	case <-time.After(time.Second):
		t.Fatal("idle keepalive loop did not stop promptly")
	}
}
