package sftpfs_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"linux-file-look/internal/remote"
)

type shellCapture struct {
	mu       sync.Mutex
	ptyTerm  string
	cols     int
	rows     int
	commands []string
	resizes  [][2]int
}

func attachShellCapture(t *testing.T, srv *testServer) *shellCapture {
	t.Helper()
	c := &shellCapture{}
	srv.mu.Lock()
	srv.shellHandler = func(ch ssh.Channel, reqs <-chan *ssh.Request, first *ssh.Request) {
		handle := func(req *ssh.Request) {
			switch req.Type {
			case "pty-req":
				var p struct {
					Term     string
					Columns  uint32
					Rows     uint32
					Width    uint32
					Height   uint32
					Modelist string
				}
				if err := ssh.Unmarshal(req.Payload, &p); err != nil {
					_ = req.Reply(false, nil)
					return
				}
				c.mu.Lock()
				c.ptyTerm, c.cols, c.rows = p.Term, int(p.Columns), int(p.Rows)
				c.mu.Unlock()
				_ = req.Reply(true, nil)
			case "exec":
				var p struct{ Command string }
				if err := ssh.Unmarshal(req.Payload, &p); err != nil {
					_ = req.Reply(false, nil)
					return
				}
				c.mu.Lock()
				c.commands = append(c.commands, p.Command)
				c.mu.Unlock()
				_ = req.Reply(true, nil)
				go func() {
					_, _ = ch.Write([]byte("ready\r\n"))
					buf := make([]byte, 256)
					for {
						n, err := ch.Read(buf)
						if n > 0 {
							_, _ = ch.Write(buf[:n])
						}
						if err != nil {
							_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
							_ = ch.Close()
							return
						}
					}
				}()
			case "window-change":
				var p struct {
					Columns uint32
					Rows    uint32
					Width   uint32
					Height  uint32
				}
				if err := ssh.Unmarshal(req.Payload, &p); err == nil {
					c.mu.Lock()
					c.resizes = append(c.resizes, [2]int{int(p.Columns), int(p.Rows)})
					c.mu.Unlock()
				}
			default:
				_ = req.Reply(false, nil)
			}
		}
		handle(first)
		for req := range reqs {
			handle(req)
		}
	}
	srv.mu.Unlock()
	return c
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestOpenShellPTYInputResizeAndSFTPIsolation(t *testing.T) {
	srv, _, client := dialFixture(t)
	cap := attachShellCapture(t, srv)

	conn, err := client.OpenShell(context.Background(), "/srv/a b")
	if err != nil {
		t.Fatalf("OpenShell: %v", err)
	}
	defer conn.Close()

	waitFor(t, "PTY and exec requests", func() bool {
		cap.mu.Lock()
		defer cap.mu.Unlock()
		return len(cap.commands) == 1 && cap.cols == 80 && cap.rows == 24
	})
	cap.mu.Lock()
	if cap.ptyTerm != "xterm-256color" {
		t.Errorf("pty term = %q, want xterm-256color", cap.ptyTerm)
	}
	cmd := cap.commands[0]
	cap.mu.Unlock()
	wantCmd := `exec /bin/sh -c 'cd -- '\''/srv/a b'\'' && exec "${SHELL:-/bin/sh}" -l'`
	if cmd != wantCmd {
		t.Fatalf("exec command = %q, want %q", cmd, wantCmd)
	}

	// The shell is interactive: output arrives, input is written, and the
	// terminal resize reaches the remote PTY as (cols, rows).
	readCh := make(chan string, 16)
	readErr := make(chan error, 1)
	go func() {
		buf := make([]byte, 256)
		for {
			n, err := conn.Read(buf)
			if n > 0 {
				readCh <- string(buf[:n])
			}
			if err != nil {
				readErr <- err
				return
			}
		}
	}()
	readUntil := func(needle string) string {
		t.Helper()
		var got strings.Builder
		deadline := time.After(3 * time.Second)
		for {
			select {
			case chunk := <-readCh:
				got.WriteString(chunk)
				if strings.Contains(got.String(), needle) {
					return got.String()
				}
			case <-deadline:
				t.Fatalf("timed out reading %q; got %q", needle, got.String())
			}
		}
	}
	if got := readUntil("ready"); !strings.Contains(got, "ready") {
		t.Fatalf("initial output = %q, want ready", got)
	}
	if n, err := conn.Write([]byte("ping\n")); err != nil || n != len("ping\n") {
		t.Fatalf("Write = %d, %v; want %d, nil", n, err, len("ping\n"))
	}
	if got := readUntil("ping"); !strings.Contains(got, "ping") {
		t.Fatalf("echoed output = %q, want ping", got)
	}
	if err := conn.Resize(120, 40); err != nil {
		t.Fatalf("Resize(120, 40): %v", err)
	}
	waitFor(t, "window-change request", func() bool {
		cap.mu.Lock()
		defer cap.mu.Unlock()
		return len(cap.resizes) == 1
	})
	cap.mu.Lock()
	if got := cap.resizes[0]; got != [2]int{120, 40} {
		t.Errorf("window-change = %v, want [120 40]", got)
	}
	cap.mu.Unlock()

	// The main SFTP session stays usable while and after the shell runs.
	if _, err := client.RealPath(context.Background(), "."); err != nil {
		t.Fatalf("SFTP RealPath while shell open: %v", err)
	}
	if err := conn.Close(); err != nil {
		t.Fatalf("shell Close: %v", err)
	}
	if err := conn.Resize(100, 30); err == nil {
		t.Error("Resize after Close should fail")
	}
	if _, err := conn.Write([]byte("x")); err == nil {
		t.Error("Write after Close should fail")
	}
	if _, err := client.RealPath(context.Background(), "."); err != nil {
		t.Fatalf("SFTP RealPath after shell close: %v", err)
	}
}

func TestOpenShellContextCancelClosesOnlyShell(t *testing.T) {
	srv, _, client := dialFixture(t)
	cap := attachShellCapture(t, srv)

	ctx, cancel := context.WithCancel(context.Background())
	conn, err := client.OpenShell(ctx, "/")
	if err != nil {
		t.Fatalf("OpenShell: %v", err)
	}
	waitFor(t, "exec request", func() bool {
		cap.mu.Lock()
		defer cap.mu.Unlock()
		return len(cap.commands) == 1
	})
	cancel()
	done := make(chan error, 1)
	go func() {
		buf := make([]byte, 64)
		for {
			_, err := conn.Read(buf)
			if err != nil {
				done <- err
				return
			}
		}
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("Read returned nil error after cancellation")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("shell Read did not stop after context cancellation")
	}
	if _, err := client.RealPath(context.Background(), "."); err != nil {
		t.Fatalf("SFTP RealPath after canceling shell: %v", err)
	}
}

func TestOpenShellRejectsInvalidInputAndClosedClient(t *testing.T) {
	_, _, client := dialFixture(t)
	ctx := context.Background()

	for _, dir := range []string{"", "relative", "/tmp/\x00bad"} {
		if _, err := client.OpenShell(ctx, dir); err == nil {
			t.Errorf("OpenShell(%q) should reject invalid directory", dir)
		} else if remote.KindOf(err) != remote.KindOther {
			t.Errorf("OpenShell(%q) kind = %s, want other", dir, remote.KindOf(err))
		}
	}

	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := client.OpenShell(canceled, "/"); !errors.Is(err, context.Canceled) && remote.KindOf(err) != remote.KindCanceled {
		t.Errorf("OpenShell(canceled) error = %v, want context.Canceled", err)
	}

	if err := client.Close(); err != nil {
		t.Fatalf("client.Close: %v", err)
	}
	if _, err := client.OpenShell(ctx, "/"); remote.KindOf(err) != remote.KindDisconnected {
		t.Errorf("OpenShell on closed client kind = %s, want disconnected (err=%v)", remote.KindOf(err), err)
	}
}
