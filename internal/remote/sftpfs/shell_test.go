package sftpfs

import (
	"context"
	"testing"
	"time"

	"linux-file-look/internal/remote"
)

func TestPOSIXShellQuote(t *testing.T) {
	cases := []struct{ in, want string }{
		{"/tmp/logs", `'/tmp/logs'`},
		{"/srv/a b", `'/srv/a b'`},
		{"/srv/a'b", `'/srv/a'\''b'`},
		{`/srv/$HOME";echo pwned`, `'/srv/$HOME";echo pwned'`},
		{"/srv/line1\nline2", "'/srv/line1\nline2'"},
	}
	for _, tc := range cases {
		if got := posixShellQuote(tc.in); got != tc.want {
			t.Errorf("posixShellQuote(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestShellStartCommand(t *testing.T) {
	dir := "/srv/a b"
	got := shellStartCommand(dir)
	want := `exec /bin/sh -c 'cd -- '\''/srv/a b'\'' && exec "${SHELL:-/bin/sh}" -l'`
	if got != want {
		t.Fatalf("shellStartCommand(%q) = %q, want %q", dir, got, want)
	}
}

func TestShellConnWaitExit(t *testing.T) {
	var _ remote.ShellExitWaiter = (*shellConn)(nil)

	var nilConn *shellConn
	if code, ok := nilConn.WaitExit(context.Background()); ok || code != 0 {
		t.Fatalf("nil WaitExit = (%d, %v), want (0, false)", code, ok)
	}

	empty := &shellConn{}
	if code, ok := empty.WaitExit(context.Background()); ok || code != 0 {
		t.Fatalf("uninitialized WaitExit = (%d, %v), want (0, false)", code, ok)
	}

	pending := &shellConn{waitDone: make(chan struct{})}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if code, ok := pending.WaitExit(ctx); ok || code != 0 {
		t.Fatalf("canceled WaitExit = (%d, %v), want (0, false)", code, ok)
	}

	pending.exitCode = 42
	pending.hasExit = true
	close(pending.waitDone)
	if code, ok := pending.WaitExit(context.Background()); !ok || code != 42 {
		t.Fatalf("completed WaitExit = (%d, %v), want (42, true)", code, ok)
	}
	if code, ok := pending.WaitExit(nil); !ok || code != 42 {
		t.Fatalf("completed WaitExit(nil) = (%d, %v), want (42, true)", code, ok)
	}

	noStatus := &shellConn{waitDone: make(chan struct{})}
	close(noStatus.waitDone)
	if code, ok := noStatus.WaitExit(context.Background()); ok || code != 0 {
		t.Fatalf("no-status WaitExit = (%d, %v), want (0, false)", code, ok)
	}
}
