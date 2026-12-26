package app

import (
	"context"
	"errors"
	"io"
	"sync"
	"sync/atomic"
	"testing"

	"linux-file-look/internal/remote"
)

type fakeShellConn struct {
	closed atomic.Bool
	once   sync.Once
	done   chan struct{}
}

func newFakeShellConn() *fakeShellConn {
	return &fakeShellConn{done: make(chan struct{})}
}

func (c *fakeShellConn) Read([]byte) (int, error) {
	<-c.done
	return 0, io.EOF
}

func (c *fakeShellConn) Write(p []byte) (int, error) { return len(p), nil }

func (c *fakeShellConn) Resize(int, int) error {
	if c.closed.Load() {
		return io.ErrClosedPipe
	}
	return nil
}

func (c *fakeShellConn) Close() error {
	c.closed.Store(true)
	c.once.Do(func() { close(c.done) })
	return nil
}

func (f *fakeFS) setShellOpenHook(fn func(ctx context.Context, dir string) (remote.ShellConn, error)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.shellOpenHook = fn
}

func (f *fakeFS) OpenShell(ctx context.Context, dir string) (remote.ShellConn, error) {
	f.mu.Lock()
	hook := f.shellOpenHook
	f.mu.Unlock()
	if hook == nil {
		return nil, errors.New("shell unavailable in fake")
	}
	return hook(ctx, dir)
}

type fsWithoutShell struct {
	remote.FS
}

func TestOpenShellRequiresConnectedShellCapableSession(t *testing.T) {
	env := newTestEnv(t, nil)
	a := env.app

	if err := a.OpenShell("/tmp"); err == nil {
		t.Fatal("OpenShell while disconnected should fail")
	}
	env.connectOK()
	for _, dir := range []string{"", "relative/path", "/tmp/\x00bad"} {
		if err := a.OpenShell(dir); err == nil {
			t.Errorf("OpenShell(%q) should reject a non-absolute or NUL path", dir)
		}
	}

	a.sessionFS = fsWithoutShell{env.fsys}
	if err := a.OpenShell("/tmp"); err == nil {
		t.Fatal("OpenShell should fail when the active session has no ShellFS surface")
	}
	if got := len(a.Shells()); got != 0 {
		t.Fatalf("failed validation registered %d shells", got)
	}
}

func TestOpenShellRegistersSessionsAndDisconnectClosesThem(t *testing.T) {
	fsys := newFakeFS("/home/tester")
	fsys.setDir("/home/tester")
	env := newTestEnv(t, fsys)
	a := env.app
	env.connectOK()

	var mu sync.Mutex
	var dirs []string
	fsys.setShellOpenHook(func(ctx context.Context, dir string) (remote.ShellConn, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		c := newFakeShellConn()
		mu.Lock()
		dirs = append(dirs, dir)
		mu.Unlock()
		return c, nil
	})
	var opened, closed []*ShellSession
	a.SetShellHooks(func(s *ShellSession) { opened = append(opened, s) }, func(s *ShellSession) { closed = append(closed, s) })

	if err := a.OpenShell("/srv/one"); err != nil {
		t.Fatalf("OpenShell(/srv/one): %v", err)
	}
	if err := a.OpenShell("/srv/two/../one/"); err != nil {
		t.Fatalf("OpenShell(normalized /srv/one): %v", err)
	}
	env.pumpUntil("two shells registered", func() bool { return len(a.Shells()) == 2 && len(opened) == 2 })
	shells := a.Shells()
	if len(shells) != 2 || shells[0].ID == "" || shells[1].ID == "" || shells[0].ID == shells[1].ID {
		t.Fatalf("shells = %+v, want two distinct IDs", shells)
	}
	for _, s := range shells {
		if s.Dir != "/srv/one" {
			t.Errorf("shell Dir = %q, want normalized /srv/one", s.Dir)
		}
		c, ok := s.Conn.(*fakeShellConn)
		if !ok || c == nil {
			t.Fatalf("shell Conn = %T, want *fakeShellConn", s.Conn)
		}
	}
	mu.Lock()
	gotDirs := append([]string(nil), dirs...)
	mu.Unlock()
	if len(gotDirs) != 2 || gotDirs[0] != "/srv/one" || gotDirs[1] != "/srv/one" {
		t.Fatalf("OpenShell dirs = %q, want normalized /srv/one twice", gotDirs)
	}

	first, second := shells[0], shells[1]
	first.Close()
	first.Close() // idempotent
	if !first.Conn.(*fakeShellConn).closed.Load() {
		t.Error("closing first shell did not close its channel")
	}
	if got := a.Shells(); len(got) != 1 || got[0] != second {
		t.Fatalf("after closing first shell: %v, want second only", got)
	}
	if len(closed) != 1 || closed[0] != first {
		t.Fatalf("closed hook calls = %v, want once with first shell", closed)
	}

	a.Disconnect()
	if !second.Conn.(*fakeShellConn).closed.Load() {
		t.Error("Disconnect did not close the remaining shell channel")
	}
	if got := len(a.Shells()); got != 0 {
		t.Fatalf("after Disconnect: %d shells remain", got)
	}
	if len(closed) != 2 || closed[1] != second {
		t.Fatalf("closed hook after Disconnect = %v, want both shells", closed)
	}
}

func TestOpenShellFailureNotifiesWithoutRegistering(t *testing.T) {
	fsys := newFakeFS("/home/tester")
	fsys.setDir("/home/tester")
	fsys.setShellOpenHook(func(context.Context, string) (remote.ShellConn, error) {
		return nil, remote.Wrap(remote.KindPermission, "shell", errors.New("denied"))
	})
	env := newTestEnv(t, fsys)
	env.connectOK()

	if err := env.app.OpenShell("/srv/private"); err != nil {
		t.Fatalf("OpenShell should accept valid request: %v", err)
	}
	env.pumpUntil("shell failure notice", func() bool {
		n := env.app.Notice.Peek()
		return n != nil && n.Title == "无法打开 Shell"
	})
	n := env.app.Notice.Peek()
	if n.Kind != NoticeWarning || n.Description != "权限不足" {
		t.Fatalf("failure notice = %+v, want warning with 权限不足", n)
	}
	if got := len(env.app.Shells()); got != 0 {
		t.Fatalf("failed OpenShell registered %d shells", got)
	}
}

func TestOpenShellCancellationClosesLateConnectionSilently(t *testing.T) {
	fsys := newFakeFS("/home/tester")
	fsys.setDir("/home/tester")
	env := newTestEnv(t, fsys)
	env.connectOK()

	started := make(chan struct{})
	late := newFakeShellConn()
	fsys.setShellOpenHook(func(ctx context.Context, dir string) (remote.ShellConn, error) {
		close(started)
		<-ctx.Done()
		return late, nil
	})
	if err := env.app.OpenShell("/srv/slow"); err != nil {
		t.Fatalf("OpenShell: %v", err)
	}
	<-started
	env.app.Disconnect()
	env.waitQuiet("late shell connection closed", func() bool { return late.closed.Load() })
	if got := len(env.app.Shells()); got != 0 {
		t.Fatalf("canceled OpenShell registered %d shells", got)
	}
	if n := env.app.Notice.Peek(); n != nil && n.Title == "无法打开 Shell" {
		t.Fatalf("canceled OpenShell should not show an error notice: %+v", n)
	}
}

func TestActiveShellCountAndMarkExited(t *testing.T) {
	fsys := newFakeFS("/home/tester")
	fsys.setDir("/home/tester")
	env := newTestEnv(t, fsys)
	a := env.app
	env.connectOK()

	fsys.setShellOpenHook(func(ctx context.Context, dir string) (remote.ShellConn, error) {
		return newFakeShellConn(), nil
	})
	if got := a.ActiveShellCount(); got != 0 {
		t.Fatalf("initial ActiveShellCount = %d, want 0", got)
	}
	if err := a.OpenShell("/srv/one"); err != nil {
		t.Fatalf("OpenShell one: %v", err)
	}
	if err := a.OpenShell("/srv/two"); err != nil {
		t.Fatalf("OpenShell two: %v", err)
	}
	env.pumpUntil("two shells registered", func() bool { return len(a.Shells()) == 2 })
	if got := a.ActiveShellCount(); got != 2 {
		t.Fatalf("ActiveShellCount with two live shells = %d, want 2", got)
	}

	var nilSess *ShellSession
	nilSess.MarkExited() // safe no-op

	shells := a.Shells()
	shells[0].MarkExited()
	if got := a.ActiveShellCount(); got != 1 {
		t.Fatalf("ActiveShellCount after MarkExited = %d, want 1", got)
	}
	// The exited session remains listed until its window closes.
	if got := len(a.Shells()); got != 2 {
		t.Fatalf("Shells() after MarkExited = %d, want 2", got)
	}

	shells[1].Close()
	if got := a.ActiveShellCount(); got != 0 {
		t.Fatalf("ActiveShellCount after closing remaining live shell = %d, want 0", got)
	}
	shells[0].Close()
	if got := len(a.Shells()); got != 0 {
		t.Fatalf("Shells() after closing both = %d, want 0", got)
	}
}
