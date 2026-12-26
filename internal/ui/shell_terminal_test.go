package ui

import (
	"context"
	"fmt"
	"io"
	"slices"
	"sync"
	"sync/atomic"
	"testing"

	mgo "github.com/egoist/mygo/ui"

	"linux-file-look/internal/app"
	"linux-file-look/internal/config"
	"linux-file-look/internal/remote"
)

type shellUITestConn struct {
	closed atomic.Bool
	once   sync.Once
	done   chan struct{}
}

func newShellUITestConn() *shellUITestConn {
	return &shellUITestConn{done: make(chan struct{})}
}

func (c *shellUITestConn) Read([]byte) (int, error) {
	<-c.done
	return 0, io.EOF
}

func (c *shellUITestConn) Write(p []byte) (int, error) { return len(p), nil }

func (c *shellUITestConn) Resize(int, int) error {
	if c.closed.Load() {
		return io.ErrClosedPipe
	}
	return nil
}

func (c *shellUITestConn) Close() error {
	c.closed.Store(true)
	c.once.Do(func() { close(c.done) })
	return nil
}

func (f *shellTestFS) setShellOpenHook(fn func(ctx context.Context, dir string) (remote.ShellConn, error)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.shellOpenHook = fn
}

func (f *shellTestFS) OpenShell(ctx context.Context, dir string) (remote.ShellConn, error) {
	f.mu.Lock()
	hook := f.shellOpenHook
	f.mu.Unlock()
	if hook == nil {
		return nil, fmt.Errorf("no shell hook")
	}
	return hook(ctx, dir)
}

func TestShellMenuOpensAtDirectoryAndCurrentFolder(t *testing.T) {
	fs := shellTestNewFS()
	var mu sync.Mutex
	var dirs []string
	var conns []*shellUITestConn
	fs.setShellOpenHook(func(ctx context.Context, dir string) (remote.ShellConn, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		c := newShellUITestConn()
		mu.Lock()
		dirs = append(dirs, dir)
		conns = append(conns, c)
		mu.Unlock()
		return c, nil
	})
	h := shellTestMount(t, fs, config.Default(), 1280, 800)
	tt := h.tt
	h.connect("h.example", "u", 22)

	// A directory cell offers 打开 Shell and passes that directory to the app.
	if err := tt.RightClick("docs"); err != nil {
		t.Fatalf("right-click docs: %v", err)
	}
	tt.Frame()
	if !slices.Contains(tt.Menu(), "打开 Shell") {
		t.Fatalf("directory menu missing 打开 Shell: %q", tt.Menu())
	}
	if enabled, present := directoryWindowMenuState(tt, "打开 Shell"); !present || !enabled {
		t.Fatalf("directory 打开 Shell present=%v enabled=%v; menu=%q", present, enabled, tt.Menu())
	}
	if err := tt.ChooseMenuItem("打开 Shell"); err != nil {
		t.Fatalf("choose 打开 Shell for docs: %v", err)
	}
	tt.Frame()
	h.waitFor("shell for docs", func() bool { return len(h.a.Shells()) == 1 })
	s1 := h.a.Shells()[0]
	if s1.Dir != "/home/u/docs" {
		t.Fatalf("shell opened at %q, want /home/u/docs", s1.Dir)
	}
	mu.Lock()
	if len(dirs) != 1 || dirs[0] != "/home/u/docs" {
		t.Fatalf("OpenShell calls = %q, want [/home/u/docs]", dirs)
	}
	mu.Unlock()

	// Blank area with one selected directory targets that directory.
	table, ok := tt.Find("文件列表")
	if !ok {
		t.Fatal("file table not found")
	}
	blank := mgo.Point{X: table.X + table.W/2, Y: table.Y + table.H - 12}
	tt.RightClickAt(blank)
	tt.Frame()
	if err := tt.ChooseMenuItem("打开 Shell"); err != nil {
		t.Fatalf("choose 打开 Shell from blank area with selected docs: %v", err)
	}
	tt.Frame()
	h.waitFor("second shell", func() bool { return len(h.a.Shells()) == 2 })
	if got := h.a.Shells()[1].Dir; got != "/home/u/docs" {
		t.Fatalf("blank menu with selected directory opened %q, want /home/u/docs", got)
	}

	// With a selected file, the blank-area menu still opens a shell at the
	// displayed folder rather than treating the file as a directory.
	if err := tt.Click("app.log"); err != nil {
		t.Fatalf("select app.log: %v", err)
	}
	tt.Frame()
	tt.RightClickAt(blank)
	tt.Frame()
	if err := tt.ChooseMenuItem("打开 Shell"); err != nil {
		t.Fatalf("choose 打开 Shell from blank area with selected file: %v", err)
	}
	tt.Frame()
	h.waitFor("third shell", func() bool { return len(h.a.Shells()) == 3 })
	if got := h.a.Shells()[2].Dir; got != "/home/u" {
		t.Fatalf("blank menu with selected file opened %q, want current folder /home/u", got)
	}

	// A file cell keeps the ordinary file menu without the directory action.
	if err := tt.RightClick("app.log"); err != nil {
		t.Fatalf("right-click app.log: %v", err)
	}
	tt.Frame()
	if slices.Contains(tt.Menu(), "打开 Shell") {
		t.Fatalf("file cell menu unexpectedly offers 打开 Shell: %q", tt.Menu())
	}
	tt.CloseMenu()
	tt.Frame()

	// Disconnecting closes every shell channel and removes the sessions.
	h.a.Disconnect()
	tt.Frame()
	if got := len(h.a.Shells()); got != 0 {
		t.Fatalf("after Disconnect: %d shells remain", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(conns) != 3 {
		t.Fatalf("created %d shell conns, want 3", len(conns))
	}
	for i, c := range conns {
		if !c.closed.Load() {
			t.Errorf("shell conn %d was not closed on Disconnect", i)
		}
	}
	if !slices.Equal(dirs, []string{"/home/u/docs", "/home/u/docs", "/home/u"}) {
		t.Fatalf("shell dirs = %q", dirs)
	}
}

func TestShellMenuIsDisabledWithoutConnection(t *testing.T) {
	fs := shellTestNewFS()
	h := shellTestMount(t, fs, config.Default(), 1280, 800)
	tt := h.tt

	if err := tt.RightClick("连接到 Linux 主机后，可在这里只读浏览远程文件。"); err != nil {
		t.Fatalf("right-click disconnected state: %v", err)
	}
	tt.Frame()
	if enabled, present := directoryWindowMenuState(tt, "打开 Shell"); !present || enabled {
		t.Fatalf("disconnected 打开 Shell present=%v enabled=%v; menu=%q", present, enabled, tt.Menu())
	}
	tt.CloseMenu()
	tt.Frame()
}

func TestShellWindowTitle(t *testing.T) {
	if got := shellWindowTitle(&app.ShellSession{HostLabel: "alice@server", Dir: "/var/log"}); got != "Shell — alice@server — /var/log" {
		t.Fatalf("shellWindowTitle with host = %q", got)
	}
	if got := shellWindowTitle(&app.ShellSession{Dir: "/tmp"}); got != "Shell — /tmp" {
		t.Fatalf("shellWindowTitle without host = %q", got)
	}
}
