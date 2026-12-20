package sftpfs_test

import (
	"context"
	"errors"
	"io"
	"net"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pkg/sftp"

	"linux-file-look/internal/remote"
	"linux-file-look/internal/remote/sftpfs"
)

func TestListCancelKeepsConnectionUsable(t *testing.T) {
	_, vfs, client := dialFixture(t)
	hook := vfs.hook("List", "/docs")
	t.Cleanup(hook.unblock)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type listResult struct {
		entries []remote.Entry
		err     error
	}
	results := make(chan listResult, 1)
	go func() {
		entries, err := client.List(ctx, "/docs")
		results <- listResult{entries: entries, err: err}
	}()

	await(t, hook.entered, 3*time.Second, "List handler to block")
	cancel()
	res := await(t, results, 3*time.Second, "List to return after cancel")
	if res.err == nil {
		t.Fatal("List succeeded despite cancellation")
	}
	requireKind(t, res.err, remote.KindCanceled)
	if !remote.IsCanceled(res.err) || remote.IsDisconnect(res.err) {
		t.Errorf("List cancellation misclassified: %v", res.err)
	}
	if !errors.Is(res.err, context.Canceled) {
		t.Errorf("List cancel error should wrap context.Canceled: %v", res.err)
	}
	if got := remote.Friendly(res.err); got != "操作已取消" {
		t.Errorf("Friendly = %q, want 操作已取消", got)
	}

	// A pre-canceled context is classified as canceled before any I/O.
	preCtx, preCancel := context.WithCancel(context.Background())
	preCancel()
	_, err := client.List(preCtx, "/docs")
	requireKind(t, err, remote.KindCanceled)

	// The SFTP server processes requests sequentially, so release the blocked
	// handler before issuing more requests. ReadDirContext cancellation itself
	// must not have torn down the shared connection: even a late reply for the
	// canceled opendir is tolerated and later List calls succeed.
	hook.unblock()
	var entries []remote.Entry
	eventually(t, 3*time.Second, "List(/docs) after releasing canceled handler", func() bool {
		entries, err = client.List(context.Background(), "/docs")
		return err == nil && len(entries) > 0
	})
	entries, err = client.List(context.Background(), "/other")
	if err != nil || len(entries) != 1 || entries[0].Name != "other.txt" {
		t.Fatalf("List after canceled List failed: entries=%v err=%v", namesOf(entries), err)
	}
}

func TestListCancelUnblocksStalledDirectoryRead(t *testing.T) {
	_, vfs, client := dialFixture(t)
	hook := vfs.hook("Readdir", "/docs")
	t.Cleanup(hook.unblock)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type listResult struct {
		entries []remote.Entry
		err     error
	}
	results := make(chan listResult, 1)
	go func() {
		entries, err := client.List(ctx, "/docs")
		results <- listResult{entries: entries, err: err}
	}()

	// The server has returned a directory handle but now stalls on READDIR.
	await(t, hook.entered, 3*time.Second, "READDIR handler to block after OPENDIR")
	start := time.Now()
	cancel()
	res := await(t, results, 3*time.Second, "List to return despite stalled deferred CLOSE")
	elapsed := time.Since(start)
	if res.err == nil {
		t.Fatal("List succeeded despite cancellation")
	}
	requireKind(t, res.err, remote.KindCanceled)
	if !remote.IsCanceled(res.err) || remote.IsDisconnect(res.err) {
		t.Errorf("List cancellation misclassified: %v", res.err)
	}
	if got := remote.Friendly(res.err); got != "操作已取消" {
		t.Errorf("Friendly = %q", got)
	}
	if elapsed > 3*time.Second {
		t.Errorf("canceled List took %v; expected prompt return via grace abort", elapsed)
	}
	t.Logf("List returned %v after cancel while READDIR remained stalled", elapsed)

	// pkg/sftp's deferred CLOSE could not complete because the server never
	// answered the READDIR; the grace timer therefore closed the transport.
	if _, err := client.List(context.Background(), "/other"); !remote.IsDisconnect(err) {
		t.Errorf("List after grace abort error = %v (kind=%s), want disconnected", err, remote.KindOf(err))
	}
	hook.unblock()
}

func TestStatCancelAbortsBlockedCall(t *testing.T) {
	_, vfs, client := dialFixture(t)
	hook := vfs.hook("Stat", "/docs/hello.txt")
	t.Cleanup(hook.unblock)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() {
		_, err := client.Stat(ctx, "/docs/hello.txt")
		errCh <- err
	}()

	await(t, hook.entered, 3*time.Second, "Stat handler to block")
	cancel()
	err := await(t, errCh, 3*time.Second, "Stat to return after cancel")
	requireKind(t, err, remote.KindCanceled)
	if !remote.IsCanceled(err) || remote.IsDisconnect(err) {
		t.Errorf("Stat cancellation misclassified: %v", err)
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("Stat cancel error should wrap context.Canceled: %v", err)
	}
	if got := remote.Friendly(err); got != "操作已取消" {
		t.Errorf("Friendly = %q", got)
	}

	// Stat has no context API in pkg/sftp, so canceling it closes the shared
	// transport to unblock the pending request; later calls report disconnect.
	_, err = client.List(context.Background(), "/other")
	requireKind(t, err, remote.KindDisconnected)
	if err := client.Close(); err != nil {
		t.Errorf("Close after cancellation teardown: %v", err)
	}
}

func TestRealPathCancelAbortsBlockedCall(t *testing.T) {
	_, vfs, client := dialFixture(t)
	hook := vfs.hook("RealPath", "/docs/hello.txt")
	t.Cleanup(hook.unblock)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	errCh := make(chan error, 1)
	go func() {
		_, err := client.RealPath(ctx, "/docs/hello.txt")
		errCh <- err
	}()

	await(t, hook.entered, 3*time.Second, "RealPath handler to block")
	cancel()
	err := await(t, errCh, 3*time.Second, "RealPath to return after cancel")
	requireKind(t, err, remote.KindCanceled)
	if !remote.IsCanceled(err) || remote.IsDisconnect(err) {
		t.Errorf("RealPath cancellation misclassified: %v", err)
	}
	if got := remote.Friendly(err); got != "操作已取消" {
		t.Errorf("Friendly = %q", got)
	}
	_, err = client.List(context.Background(), "/other")
	requireKind(t, err, remote.KindDisconnected)
}

func TestOpenCancelAbortsBlockedCall(t *testing.T) {
	_, vfs, client := dialFixture(t)
	hook := vfs.hook("FileGet", "/slow-open")
	t.Cleanup(hook.unblock)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	type openResult struct {
		reader remote.Reader
		err    error
	}
	results := make(chan openResult, 1)
	go func() {
		r, err := client.Open(ctx, "/slow-open")
		results <- openResult{reader: r, err: err}
	}()

	await(t, hook.entered, 3*time.Second, "Open handler to block")
	cancel()
	res := await(t, results, 3*time.Second, "Open to return after cancel")
	if res.reader != nil {
		_ = res.reader.Close()
		t.Fatal("Open returned a reader despite cancellation")
	}
	requireKind(t, res.err, remote.KindCanceled)
	if !remote.IsCanceled(res.err) || remote.IsDisconnect(res.err) {
		t.Errorf("Open cancellation misclassified: %v", res.err)
	}
	if !errors.Is(res.err, context.Canceled) {
		t.Errorf("Open cancel error should wrap context.Canceled: %v", res.err)
	}
	_, err := client.List(context.Background(), "/other")
	requireKind(t, err, remote.KindDisconnected)
}

func TestReaderCancelWhenIdleClosesOnlyHandle(t *testing.T) {
	_, vfs, client := dialFixture(t)
	ctx, cancel := context.WithCancel(context.Background())

	r, err := client.Open(ctx, "/docs/hello.txt")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	buf := make([]byte, 5)
	if n, err := r.ReadAt(buf, 0); err != nil || n != 5 || string(buf) != "hello" {
		t.Fatalf("ReadAt before cancel: n=%d err=%v data=%q", n, err, buf)
	}

	cancel()

	// The reader is bound to ctx: after cancellation reads report canceled.
	if _, err := r.ReadAt(buf, 0); !remote.IsCanceled(err) {
		t.Errorf("ReadAt after cancel error = %v, kind=%s; want canceled", err, remote.KindOf(err))
	} else if !errors.Is(err, context.Canceled) {
		t.Errorf("ReadAt after cancel should wrap context.Canceled: %v", err)
	}
	if err := r.Close(); err != nil {
		t.Errorf("Close after cancel: %v", err)
	}
	if err := r.Close(); err != nil {
		t.Errorf("second Close after cancel: %v", err)
	}
	tr := vfs.lastReaderFor("/docs/hello.txt")
	if tr == nil {
		t.Fatal("server did not track hello.txt reader")
	}
	eventually(t, 3*time.Second, "server-side reader close after idle cancel", func() bool {
		return tr.closeCount.Load() == 1
	})

	// No read was in flight, so only the handle was closed; the connection
	// remains usable.
	entries, err := client.List(context.Background(), "/other")
	if err != nil || len(entries) != 1 {
		t.Fatalf("client unusable after idle reader cancel: entries=%d err=%v", len(entries), err)
	}
	if entries, err := client.List(context.Background(), "/docs"); err != nil || len(entries) == 0 {
		t.Errorf("List(/docs) after idle cancel failed: %v", err)
	}
}

func TestReaderCloseIdleIsIdempotentAndKeepsClient(t *testing.T) {
	_, vfs, client := dialFixture(t)
	r, err := client.Open(context.Background(), "/docs/hello.txt")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	var wg sync.WaitGroup
	errCh := make(chan error, 4)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errCh <- r.Close()
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		if err != nil {
			t.Errorf("concurrent Close returned %v", err)
		}
	}
	if err := r.Close(); err != nil {
		t.Errorf("repeated Close returned %v", err)
	}
	if _, err := r.ReadAt(make([]byte, 1), 0); !remote.IsCanceled(err) {
		t.Errorf("ReadAt after Close kind = %s, want canceled", remote.KindOf(err))
	}

	tr := vfs.lastReaderFor("/docs/hello.txt")
	eventually(t, 3*time.Second, "server-side reader close after Close", func() bool {
		return tr.closeCount.Load() == 1
	})

	if _, err := client.List(context.Background(), "/other"); err != nil {
		t.Fatalf("client unusable after idle reader Close: %v", err)
	}
	vfs.assertReadOnly(t)
}

func TestReaderCloseGraceWhenServerStallsClose(t *testing.T) {
	_, vfs, client := dialFixture(t)
	hook := vfs.hook("ReaderClose", "/docs/hello.txt")
	t.Cleanup(hook.unblock)

	r, err := client.Open(context.Background(), "/docs/hello.txt")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	start := time.Now()
	closeCh := make(chan error, 1)
	go func() { closeCh <- r.Close() }()
	await(t, hook.entered, 3*time.Second, "server CLOSE handler to block")
	if err := await(t, closeCh, 3*time.Second, "Close to return via grace abort"); err != nil {
		t.Errorf("Close during stalled server CLOSE returned %v", err)
	}
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Errorf("Close took %v with stalled server CLOSE", elapsed)
	}
	if err := r.Close(); err != nil {
		t.Errorf("second Close: %v", err)
	}
	// The idle-close grace timer closed the transport because the server did
	// not answer the CLOSE request.
	if _, err := client.List(context.Background(), "/other"); !remote.IsDisconnect(err) {
		t.Errorf("List after stalled CLOSE grace abort = %v (kind=%s), want disconnected", err, remote.KindOf(err))
	}
	hook.unblock()
	tr := vfs.lastReaderFor("/docs/hello.txt")
	eventually(t, 3*time.Second, "server-side reader cleanup after release", func() bool {
		return tr.closeCount.Load() == 1
	})
}

func TestReaderCancelDuringBlockedRead(t *testing.T) {
	_, vfs, client := dialFixture(t)
	hook := vfs.hook("ReadAt", "/slow-read")
	t.Cleanup(hook.unblock)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	r, err := client.Open(ctx, "/slow-read")
	if err != nil {
		t.Fatalf("Open(/slow-read): %v", err)
	}

	type readResult struct {
		n   int
		err error
	}
	results := make(chan readResult, 1)
	go func() {
		buf := make([]byte, 64)
		n, err := r.ReadAt(buf, 0)
		results <- readResult{n: n, err: err}
	}()

	await(t, hook.entered, 3*time.Second, "ReadAt handler to block")
	cancel()
	res := await(t, results, 3*time.Second, "blocked ReadAt to return after cancel")
	if res.err == nil {
		t.Fatal("blocked ReadAt succeeded despite cancellation")
	}
	if !remote.IsCanceled(res.err) || remote.IsDisconnect(res.err) {
		t.Errorf("ReadAt cancellation misclassified: kind=%s err=%v", remote.KindOf(res.err), res.err)
	}
	if !errors.Is(res.err, context.Canceled) {
		t.Errorf("ReadAt cancel error should wrap context.Canceled: %v", res.err)
	}
	if got := remote.Friendly(res.err); got != "操作已取消" {
		t.Errorf("Friendly = %q, want 操作已取消", got)
	}
	if err := r.Close(); err != nil {
		t.Errorf("Close after canceled read: %v", err)
	}
	if err := r.Close(); err != nil {
		t.Errorf("second Close after canceled read: %v", err)
	}

	// The shared transport was closed to release the blocked read.
	_, err = client.List(context.Background(), "/other")
	requireKind(t, err, remote.KindDisconnected)

	hook.unblock()
	tr := vfs.lastReaderFor("/slow-read")
	if tr == nil {
		t.Fatal("server did not track /slow-read reader")
	}
	eventually(t, 3*time.Second, "server-side reader cleanup after transport abort", func() bool {
		return tr.closeCount.Load() >= 1
	})
}

func TestReaderCloseDuringBlockedReadUnblocks(t *testing.T) {
	_, vfs, client := dialFixture(t)
	hook := vfs.hook("ReadAt", "/slow-read-close")
	t.Cleanup(hook.unblock)

	r, err := client.Open(context.Background(), "/slow-read-close")
	if err != nil {
		t.Fatalf("Open(/slow-read-close): %v", err)
	}

	type readResult struct {
		n   int
		err error
	}
	readResults := make(chan readResult, 1)
	go func() {
		buf := make([]byte, 64)
		n, err := r.ReadAt(buf, 0)
		readResults <- readResult{n: n, err: err}
	}()
	await(t, hook.entered, 3*time.Second, "ReadAt handler to block")

	closeResults := make(chan error, 1)
	go func() { closeResults <- r.Close() }()
	if err := await(t, closeResults, 3*time.Second, "Close to unblock a blocked ReadAt"); err != nil {
		t.Errorf("Close during blocked read returned %v", err)
	}
	res := await(t, readResults, 3*time.Second, "blocked ReadAt to return after Close")
	if res.err == nil || !remote.IsCanceled(res.err) {
		t.Errorf("ReadAt after Close: n=%d err=%v (kind=%s), want canceled", res.n, res.err, remote.KindOf(res.err))
	}
	if err := r.Close(); err != nil {
		t.Errorf("second Close: %v", err)
	}

	hook.unblock()
	tr := vfs.lastReaderFor("/slow-read-close")
	eventually(t, 3*time.Second, "server-side reader cleanup", func() bool {
		return tr.closeCount.Load() >= 1
	})
	_, err = client.List(context.Background(), "/other")
	requireKind(t, err, remote.KindDisconnected)
}

func TestClientCloseIdempotentAndRejectsOperations(t *testing.T) {
	_, _, client := dialFixture(t)
	ctx := context.Background()

	var wg sync.WaitGroup
	errCh := make(chan error, 4)
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			errCh <- client.Close()
		}()
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		if err != nil {
			t.Errorf("concurrent Close returned %v", err)
		}
	}
	if err := client.Close(); err != nil {
		t.Errorf("repeated Close returned %v", err)
	}

	_, err := client.List(ctx, "/docs")
	requireKind(t, err, remote.KindDisconnected)
	if !remote.IsDisconnect(err) || remote.IsCanceled(err) {
		t.Errorf("List after Close misclassified: %v", err)
	}
	if got := remote.Friendly(err); got != "连接已断开" {
		t.Errorf("Friendly = %q, want 连接已断开", got)
	}
	_, err = client.Stat(ctx, "/docs/hello.txt")
	requireKind(t, err, remote.KindDisconnected)
	_, err = client.RealPath(ctx, "/docs")
	requireKind(t, err, remote.KindDisconnected)
	_, err = client.Open(ctx, "/docs/hello.txt")
	requireKind(t, err, remote.KindDisconnected)

	// A canceled context is classified as canceled even on a closed client:
	// cancellation must never be misreported as a disconnect.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	_, err = client.List(canceledCtx, "/docs")
	requireKind(t, err, remote.KindCanceled)
	if remote.IsDisconnect(err) {
		t.Errorf("canceled context on closed client was classified as disconnected: %v", err)
	}
	_, err = client.Stat(canceledCtx, "/docs/hello.txt")
	requireKind(t, err, remote.KindCanceled)
	_, err = client.RealPath(canceledCtx, "/docs")
	requireKind(t, err, remote.KindCanceled)
	_, err = client.Open(canceledCtx, "/docs/hello.txt")
	requireKind(t, err, remote.KindCanceled)

	if err := client.Close(); err != nil {
		t.Errorf("Close after rejected operations returned %v", err)
	}
}

func TestConnectionDropClassifiedDisconnected(t *testing.T) {
	srv, _, client := dialFixture(t)
	ctx := context.Background()

	if _, err := client.List(ctx, "/other"); err != nil {
		t.Fatalf("List before drop: %v", err)
	}
	srv.dropAll()

	var lastErr error
	eventually(t, 4*time.Second, "connection drop to surface", func() bool {
		_, lastErr = client.List(ctx, "/other")
		return lastErr != nil && remote.IsDisconnect(lastErr)
	})
	if !remote.IsDisconnect(lastErr) {
		t.Fatalf("List after drop = %v (kind=%s), want disconnected", lastErr, remote.KindOf(lastErr))
	}
	if got := remote.Friendly(lastErr); got != "连接已断开" {
		t.Errorf("Friendly = %q, want 连接已断开", got)
	}
	if remote.IsCanceled(lastErr) {
		t.Errorf("transport loss misclassified as canceled: %v", lastErr)
	}
	if !errors.Is(lastErr, sftp.ErrSSHFxConnectionLost) && !errors.Is(lastErr, io.EOF) {
		t.Errorf("disconnect error %v should unwrap to sftp.ErrSSHFxConnectionLost or io.EOF", lastErr)
	}
	eventually(t, 3*time.Second, "Open after drop to report disconnected", func() bool {
		r, err := client.Open(ctx, "/docs/hello.txt")
		if r != nil {
			_ = r.Close()
		}
		return err != nil && remote.IsDisconnect(err)
	})
	_ = client.Close()
}

func TestReadAtConnectionLossIsDisconnected(t *testing.T) {
	srv, _, client := dialFixture(t)
	ctx := context.Background()
	r, err := client.Open(ctx, "/docs/random.bin")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer r.Close()

	buf := make([]byte, 16)
	if n, err := r.ReadAt(buf, 0); err != nil || n != 16 {
		t.Fatalf("ReadAt before drop: n=%d err=%v", n, err)
	}
	srv.dropAll()

	var lastErr error
	eventually(t, 4*time.Second, "ReadAt connection loss to surface", func() bool {
		_, lastErr = r.ReadAt(buf, 0)
		return lastErr != nil && remote.IsDisconnect(lastErr)
	})
	if lastErr == io.EOF {
		t.Fatal("connection loss was reported as a plain io.EOF")
	}
	if !remote.IsDisconnect(lastErr) {
		t.Errorf("ReadAt after drop = %v (kind=%s), want disconnected", lastErr, remote.KindOf(lastErr))
	}
	if got := remote.Friendly(lastErr); got != "连接已断开" {
		t.Errorf("Friendly = %q", got)
	}
	if !errors.Is(lastErr, sftp.ErrSSHFxConnectionLost) && !errors.Is(lastErr, io.EOF) && !errors.Is(lastErr, net.ErrClosed) {
		t.Errorf("ReadAt disconnect error should unwrap to a transport cause: %v", lastErr)
	}
}

func TestErrorsDoNotContainSecrets(t *testing.T) {
	srv := newTestServer(t, newMemVFS())
	khPath := filepath.Join(t.TempDir(), "known_hosts")
	cfg := startingConfig(srv, khPath)
	cfg.Password = "wrong-" + cfg.Password
	client, err := sftpfs.Dial(context.Background(), cfg, acceptAllPrompt().prompt)
	if client != nil {
		_ = client.Close()
		t.Fatal("Dial with wrong password succeeded")
	}
	out := err.Error() + " | " + remote.Friendly(err)
	if strings.Contains(out, cfg.Password) || strings.Contains(out, srv.password) {
		t.Errorf("error output leaked a password: %q", out)
	}
}
