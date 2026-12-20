package sftpfs_test

import (
	"context"
	"errors"
	"fmt"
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
	// An already-open reader exercises the read worker pool while the canceled
	// List's server handler is stalled.
	r, err := client.Open(context.Background(), "/docs/hello.txt")
	if err != nil {
		t.Fatalf("Open hello.txt: %v", err)
	}
	defer r.Close()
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
	res := await(t, results, 3*time.Second, "List to return despite stalled READDIR handler")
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
		t.Errorf("canceled List took %v; want prompt return", elapsed)
	}

	// The shared client must still be alive while the canceled server handler
	// is blocked: an existing reader's ReadAt stays pending behind the stalled
	// server dispatcher instead of returning KindDisconnected. Once the hook is
	// released it reads the real bytes.
	buf := make([]byte, 5)
	type readResult struct {
		n   int
		err error
	}
	readDone := make(chan readResult, 1)
	go func() {
		n, err := r.ReadAt(buf, 0)
		readDone <- readResult{n: n, err: err}
	}()
	select {
	case res := <-readDone:
		t.Fatalf("existing reader returned while server READDIR handler was blocked: n=%d err=%v; shared client was torn down", res.n, res.err)
	case <-time.After(80 * time.Millisecond):
	}

	// Releasing the stalled handler lets the abandoned worker finish and close
	// its directory handle; the existing reader and fresh operations succeed.
	hook.unblock()
	readRes := await(t, readDone, 3*time.Second, "existing reader after releasing stalled READDIR")
	if readRes.err != nil || readRes.n != 5 || string(buf) != "hello" {
		t.Fatalf("existing reader after canceled List: n=%d err=%v data=%q", readRes.n, readRes.err, buf)
	}
	eventually(t, 3*time.Second, "List(/other) after releasing stalled READDIR", func() bool {
		entries, err := client.List(context.Background(), "/other")
		return err == nil && len(entries) == 1 && entries[0].Name == "other.txt"
	})
	entries, err := client.List(context.Background(), "/docs")
	if err != nil || len(entries) == 0 {
		t.Fatalf("List(/docs) after canceled List: entries=%v err=%v", namesOf(entries), err)
	}
	r2, err := client.Open(context.Background(), "/docs/hello.txt")
	if err != nil {
		t.Fatalf("Open after canceled List: %v", err)
	}
	if n, err := r2.ReadAt(buf, 0); err != nil || n != 5 || string(buf) != "hello" {
		t.Errorf("new reader after canceled List: n=%d err=%v data=%q", n, err, buf)
	}
	_ = r2.Close()
}

func TestStatCancelAbortsBlockedCall(t *testing.T) {
	_, vfs, client := dialFixture(t)
	r, err := client.Open(context.Background(), "/docs/hello.txt")
	if err != nil {
		t.Fatalf("Open hello.txt: %v", err)
	}
	defer r.Close()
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
	start := time.Now()
	cancel()
	err = await(t, errCh, 3*time.Second, "Stat to return after cancel")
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
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Errorf("canceled Stat took %v; want prompt return", elapsed)
	}

	// The canceled Stat's server handler is still blocked, but the shared
	// client must remain alive: an existing reader is queued rather than
	// failing with KindDisconnected, then succeeds once the hook is released.
	buf := make([]byte, 5)
	type readResult struct {
		n   int
		err error
	}
	readDone := make(chan readResult, 1)
	go func() {
		n, err := r.ReadAt(buf, 0)
		readDone <- readResult{n: n, err: err}
	}()
	select {
	case res := <-readDone:
		t.Fatalf("existing reader returned while server Stat handler was blocked: n=%d err=%v; shared client was torn down", res.n, res.err)
	case <-time.After(80 * time.Millisecond):
	}
	hook.unblock()
	readRes := await(t, readDone, 3*time.Second, "existing reader after released Stat handler")
	if readRes.err != nil || readRes.n != 5 || string(buf) != "hello" {
		t.Fatalf("existing reader after canceled Stat: n=%d err=%v data=%q", readRes.n, readRes.err, buf)
	}
	eventually(t, 3*time.Second, "Stat after canceled Stat", func() bool {
		e, err := client.Stat(context.Background(), "/docs/hello.txt")
		return err == nil && e.Name == "hello.txt" && e.Size == int64(len("hello world"))
	})
	if entries, err := client.List(context.Background(), "/other"); err != nil || len(entries) != 1 {
		t.Fatalf("List after canceled Stat: entries=%v err=%v", namesOf(entries), err)
	}
}

func TestRealPathCancelAbortsBlockedCall(t *testing.T) {
	_, vfs, client := dialFixture(t)
	r, err := client.Open(context.Background(), "/docs/hello.txt")
	if err != nil {
		t.Fatalf("Open hello.txt: %v", err)
	}
	defer r.Close()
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
	err = await(t, errCh, 3*time.Second, "RealPath to return after cancel")
	requireKind(t, err, remote.KindCanceled)
	if !remote.IsCanceled(err) || remote.IsDisconnect(err) {
		t.Errorf("RealPath cancellation misclassified: %v", err)
	}
	if !errors.Is(err, context.Canceled) {
		t.Errorf("RealPath cancel error should wrap context.Canceled: %v", err)
	}
	if got := remote.Friendly(err); got != "操作已取消" {
		t.Errorf("Friendly = %q", got)
	}

	buf := make([]byte, 5)
	type readResult struct {
		n   int
		err error
	}
	readDone := make(chan readResult, 1)
	go func() {
		n, err := r.ReadAt(buf, 0)
		readDone <- readResult{n: n, err: err}
	}()
	select {
	case res := <-readDone:
		t.Fatalf("existing reader returned while server RealPath handler was blocked: n=%d err=%v; shared client was torn down", res.n, res.err)
	case <-time.After(80 * time.Millisecond):
	}
	hook.unblock()
	readRes := await(t, readDone, 3*time.Second, "existing reader after released RealPath handler")
	if readRes.err != nil || readRes.n != 5 || string(buf) != "hello" {
		t.Fatalf("existing reader after canceled RealPath: n=%d err=%v data=%q", readRes.n, readRes.err, buf)
	}

	eventually(t, 3*time.Second, "RealPath after canceled RealPath", func() bool {
		got, err := client.RealPath(context.Background(), "/docs/hello.txt")
		return err == nil && strings.HasSuffix(got, "/docs/hello.txt")
	})
	if entries, err := client.List(context.Background(), "/other"); err != nil || len(entries) != 1 {
		t.Fatalf("List after canceled RealPath: entries=%v err=%v", namesOf(entries), err)
	}
}

func TestOpenCancelAbortsBlockedCall(t *testing.T) {
	_, vfs, client := dialFixture(t)
	r, err := client.Open(context.Background(), "/docs/hello.txt")
	if err != nil {
		t.Fatalf("Open hello.txt: %v", err)
	}
	defer r.Close()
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
		reader, err := client.Open(ctx, "/slow-open")
		results <- openResult{reader: reader, err: err}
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
	if got := remote.Friendly(res.err); got != "操作已取消" {
		t.Errorf("Friendly = %q", got)
	}

	// The shared client is still alive while the server FileGet handler from
	// the canceled Open remains blocked: an existing reader stays pending
	// rather than failing as disconnected.
	buf := make([]byte, 5)
	type readResult struct {
		n   int
		err error
	}
	readDone := make(chan readResult, 1)
	go func() {
		n, err := r.ReadAt(buf, 0)
		readDone <- readResult{n: n, err: err}
	}()
	select {
	case res := <-readDone:
		t.Fatalf("existing reader returned while server FileGet handler was blocked: n=%d err=%v; shared client was torn down", res.n, res.err)
	case <-time.After(80 * time.Millisecond):
	}

	// Release the handler: the existing read completes, the abandoned Open may
	// succeed late, and its handle must be closed rather than leaked.
	hook.unblock()
	readRes := await(t, readDone, 3*time.Second, "existing reader after released FileGet handler")
	if readRes.err != nil || readRes.n != 5 || string(buf) != "hello" {
		t.Fatalf("existing reader after canceled Open: n=%d err=%v data=%q", readRes.n, readRes.err, buf)
	}
	eventually(t, 3*time.Second, "late Open handle from canceled Open released", func() bool {
		tr := vfs.lastReaderFor("/slow-open")
		return tr != nil && tr.closeCount.Load() == 1
	})
	// The client stays usable for Lists, new Opens and reads.
	if entries, err := client.List(context.Background(), "/other"); err != nil || len(entries) != 1 {
		t.Fatalf("List after canceled Open: entries=%v err=%v", namesOf(entries), err)
	}
	r2, err := client.Open(context.Background(), "/slow-open")
	if err != nil {
		t.Fatalf("Open after canceled Open: %v", err)
	}
	if n, err := r2.ReadAt(buf, 0); err != nil || n != 5 || string(buf) != "slow-" {
		t.Errorf("new Open after canceled Open: n=%d err=%v data=%q", n, err, buf)
	}
	_ = r2.Close()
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
	// Keep another reader open to prove a stalled CLOSE reply for one handle
	// does not disturb the shared session.
	other, err := client.Open(context.Background(), "/other/other.txt")
	if err != nil {
		t.Fatalf("Open other.txt: %v", err)
	}
	defer other.Close()
	r, err := client.Open(context.Background(), "/docs/hello.txt")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	hook := vfs.hook("ReaderClose", "/docs/hello.txt")
	t.Cleanup(hook.unblock)

	start := time.Now()
	closeCh := make(chan error, 1)
	go func() { closeCh <- r.Close() }()
	await(t, hook.entered, 3*time.Second, "server CLOSE handler to block")
	if err := await(t, closeCh, 3*time.Second, "Close to return while server CLOSE reply is stalled"); err != nil {
		t.Errorf("Close during stalled server CLOSE returned %v", err)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Errorf("Close took %v with stalled server CLOSE; want prompt return", elapsed)
	}
	if err := r.Close(); err != nil {
		t.Errorf("second Close: %v", err)
	}
	if _, err := r.ReadAt(make([]byte, 1), 0); !remote.IsCanceled(err) {
		t.Errorf("ReadAt after Close during stalled CLOSE kind = %s, want canceled", remote.KindOf(err))
	}

	// The shared client stays alive while the server is still stalling the
	// CLOSE reply: an unrelated reader stays pending instead of returning a
	// disconnect error, and reads the real bytes once the reply is released.
	buf := make([]byte, 5)
	type readResult struct {
		n   int
		err error
	}
	otherDone := make(chan readResult, 1)
	go func() {
		n, err := other.ReadAt(buf, 0)
		otherDone <- readResult{n: n, err: err}
	}()
	select {
	case res := <-otherDone:
		t.Fatalf("unrelated reader returned while server CLOSE handler was blocked: n=%d err=%v; shared client was torn down", res.n, res.err)
	case <-time.After(80 * time.Millisecond):
	}

	hook.unblock()
	otherRes := await(t, otherDone, 3*time.Second, "unrelated reader after released CLOSE handler")
	if otherRes.err != nil || otherRes.n != 5 || string(buf) != "other" {
		t.Fatalf("other reader after stalled CLOSE reply: n=%d err=%v data=%q", otherRes.n, otherRes.err, buf)
	}
	tr := vfs.lastReaderFor("/docs/hello.txt")
	eventually(t, 3*time.Second, "server-side reader cleanup after release", func() bool {
		return tr != nil && tr.closeCount.Load() == 1
	})
	if _, err := client.List(context.Background(), "/other"); err != nil {
		t.Fatalf("client unusable after stalled CLOSE reply: %v", err)
	}
	r2, err := client.Open(context.Background(), "/docs/hello.txt")
	if err != nil {
		t.Fatalf("Open after stalled CLOSE reply: %v", err)
	}
	if n, err := r2.ReadAt(buf, 0); err != nil || n != 5 || string(buf) != "hello" {
		t.Errorf("new reader after stalled CLOSE reply: n=%d err=%v data=%q", n, err, buf)
	}
	_ = r2.Close()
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
	start := time.Now()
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
	if elapsed := time.Since(start); elapsed > 3*time.Second {
		t.Errorf("canceled ReadAt took %v; want prompt return", elapsed)
	}

	// Close must also return promptly even though the underlying pkg/sftp read
	// is still blocked in the server hook.
	closeCh := make(chan error, 1)
	go func() { closeCh <- r.Close() }()
	if err := await(t, closeCh, 3*time.Second, "Close during canceled in-flight read"); err != nil {
		t.Errorf("Close after canceled read: %v", err)
	}
	if err := r.Close(); err != nil {
		t.Errorf("second Close after canceled read: %v", err)
	}

	// The shared client must stay alive while the canceled read's server
	// handler is still blocked. pkg/sftp preserves response order, so later
	// commands remain pending rather than returning KindDisconnected; once the
	// hook is released the queued List, Open and ReadAt all succeed.
	tr := vfs.lastReaderFor("/slow-read")
	if tr == nil {
		t.Fatal("server did not track /slow-read reader")
	}
	seqDone := make(chan error, 1)
	go func() {
		entries, err := client.List(context.Background(), "/other")
		if err != nil {
			seqDone <- fmt.Errorf("List: %w", err)
			return
		}
		if len(entries) != 1 || entries[0].Name != "other.txt" {
			seqDone <- fmt.Errorf("List entries = %v", namesOf(entries))
			return
		}
		r2, err := client.Open(context.Background(), "/docs/hello.txt")
		if err != nil {
			seqDone <- fmt.Errorf("Open: %w", err)
			return
		}
		defer r2.Close()
		buf := make([]byte, 5)
		n, err := r2.ReadAt(buf, 0)
		if err != nil || n != 5 || string(buf) != "hello" {
			seqDone <- fmt.Errorf("ReadAt: n=%d err=%v data=%q", n, err, buf)
			return
		}
		seqDone <- nil
	}()
	select {
	case err := <-seqDone:
		t.Fatalf("operations returned while canceled read was still blocked: %v (shared client was torn down?)", err)
	case <-time.After(80 * time.Millisecond):
	}
	if got := tr.closeCount.Load(); got != 0 {
		t.Errorf("handle closed (%d) while the underlying ReadAt was still in flight", got)
	}

	hook.unblock()
	if err := await(t, seqDone, 3*time.Second, "queued List/Open/ReadAt after releasing ReadAt handler"); err != nil {
		t.Fatal(err)
	}
	eventually(t, 3*time.Second, "server-side reader cleanup after blocked read finishes", func() bool {
		return tr.closeCount.Load() == 1
	})
	if entries, err := client.List(context.Background(), "/docs"); err != nil || len(entries) == 0 {
		t.Fatalf("client unusable after canceled read finished: entries=%v err=%v", namesOf(entries), err)
	}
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
	if err := await(t, closeResults, 3*time.Second, "Close to unblock a blocked ReadAt caller"); err != nil {
		t.Errorf("Close during blocked read returned %v", err)
	}
	res := await(t, readResults, 3*time.Second, "blocked ReadAt caller to return after Close")
	if res.err == nil || !remote.IsCanceled(res.err) {
		t.Errorf("ReadAt after Close: n=%d err=%v (kind=%s), want canceled", res.n, res.err, remote.KindOf(res.err))
	}
	if err := r.Close(); err != nil {
		t.Errorf("second Close: %v", err)
	}

	// The shared client stays alive while the closed reader's underlying read
	// remains blocked in the server hook. Later commands stay pending (response
	// order is preserved) instead of reporting KindDisconnected, and complete
	// normally once the hook is released.
	tr := vfs.lastReaderFor("/slow-read-close")
	if tr == nil {
		t.Fatal("server did not track /slow-read-close reader")
	}
	seqDone := make(chan error, 1)
	go func() {
		entries, err := client.List(context.Background(), "/other")
		if err != nil {
			seqDone <- fmt.Errorf("List: %w", err)
			return
		}
		if len(entries) != 1 || entries[0].Name != "other.txt" {
			seqDone <- fmt.Errorf("List entries = %v", namesOf(entries))
			return
		}
		r2, err := client.Open(context.Background(), "/docs/hello.txt")
		if err != nil {
			seqDone <- fmt.Errorf("Open: %w", err)
			return
		}
		defer r2.Close()
		buf := make([]byte, 5)
		n, err := r2.ReadAt(buf, 0)
		if err != nil || n != 5 || string(buf) != "hello" {
			seqDone <- fmt.Errorf("ReadAt: n=%d err=%v data=%q", n, err, buf)
			return
		}
		seqDone <- nil
	}()
	select {
	case err := <-seqDone:
		t.Fatalf("operations returned while closed reader's ReadAt was still blocked: %v (shared client was torn down?)", err)
	case <-time.After(80 * time.Millisecond):
	}
	if got := tr.closeCount.Load(); got != 0 {
		t.Errorf("handle closed (%d) while underlying ReadAt was still in flight", got)
	}

	hook.unblock()
	if err := await(t, seqDone, 3*time.Second, "queued List/Open/ReadAt after releasing ReadAt handler"); err != nil {
		t.Fatal(err)
	}
	eventually(t, 3*time.Second, "server-side reader cleanup after release", func() bool {
		return tr.closeCount.Load() >= 1
	})
	if entries, err := client.List(context.Background(), "/docs"); err != nil || len(entries) == 0 {
		t.Fatalf("client unusable after closed reader finished: entries=%v err=%v", namesOf(entries), err)
	}
}

func TestReadAtEarlyReturnNeverWritesCallerBufferLater(t *testing.T) {
	for _, tc := range []struct {
		name string
		stop func(r remote.Reader, cancel context.CancelFunc)
	}{
		{name: "context cancel", stop: func(r remote.Reader, cancel context.CancelFunc) { cancel() }},
		{name: "reader Close", stop: func(r remote.Reader, cancel context.CancelFunc) { _ = r.Close() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, vfs, client := dialFixture(t)
			hook := vfs.hook("ReadAt", "/slow-read")
			t.Cleanup(hook.unblock)

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			r, err := client.Open(ctx, "/slow-read")
			if err != nil {
				t.Fatalf("Open: %v", err)
			}
			defer r.Close()

			buf := make([]byte, 64)
			for i := range buf {
				buf[i] = 'x'
			}
			resCh := make(chan error, 1)
			go func() {
				_, err := r.ReadAt(buf, 0)
				resCh <- err
			}()
			await(t, hook.entered, 3*time.Second, "ReadAt handler to block")

			tc.stop(r, cancel)
			if err := await(t, resCh, 3*time.Second, "ReadAt caller to return early"); !remote.IsCanceled(err) {
				t.Fatalf("ReadAt after %s = %v (kind=%s), want canceled", tc.name, err, remote.KindOf(err))
			}

			// The caller is free to reuse p immediately after ReadAt returns.
			// The still-blocked pkg/sftp read must not write into it later.
			for i := range buf {
				buf[i] = 'Z'
			}

			// Release the server hook: the abandoned read now finishes with the
			// file's real bytes. It must write those only into its own scratch.
			hook.unblock()
			eventually(t, 3*time.Second, "abandoned read cleanup", func() bool {
				tr := vfs.lastReaderFor("/slow-read")
				return tr != nil && tr.closeCount.Load() == 1
			})
			// Ensure the client remains usable after the abandoned read ends.
			if entries, err := client.List(context.Background(), "/other"); err != nil || len(entries) != 1 {
				t.Fatalf("List after abandoned read: entries=%v err=%v", namesOf(entries), err)
			}

			for i, b := range buf {
				if b != 'Z' {
					t.Fatalf("caller buffer byte %d was overwritten after ReadAt returned early: got %q in %q", i, b, buf)
				}
			}
		})
	}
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

func TestClientCloseWithActiveReaderReportsDisconnected(t *testing.T) {
	_, vfs, client := dialFixture(t)
	hook := vfs.hook("ReadAt", "/slow-read")
	t.Cleanup(hook.unblock)

	r, err := client.Open(context.Background(), "/slow-read")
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

	// Explicit Client.Close stays destructive: it tears down the transport to
	// release the in-flight read, which reports KindDisconnected.
	if err := client.Close(); err != nil {
		t.Fatalf("Client.Close: %v", err)
	}
	res := await(t, results, 3*time.Second, "in-flight ReadAt after Client.Close")
	if !remote.IsDisconnect(res.err) {
		t.Fatalf("ReadAt after explicit Client.Close = %v (kind=%s), want KindDisconnected", res.err, remote.KindOf(res.err))
	}
	_, err = client.List(context.Background(), "/docs")
	requireKind(t, err, remote.KindDisconnected)
	if err := r.Close(); err != nil {
		t.Errorf("reader Close after Client.Close: %v", err)
	}
	hook.unblock()
	eventually(t, 3*time.Second, "server-side reader cleanup after Client.Close", func() bool {
		tr := vfs.lastReaderFor("/slow-read")
		return tr != nil && tr.closeCount.Load() >= 1
	})
}

func TestReaderReadAtAfterClientCloseReportsDisconnected(t *testing.T) {
	_, _, client := dialFixture(t)
	r, err := client.Open(context.Background(), "/docs/hello.txt")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	if err := client.Close(); err != nil {
		t.Fatalf("Client.Close: %v", err)
	}
	// A bare io.EOF from the closed transport write path must not be mistaken
	// for a normal end of file merely because the reader itself was not closed.
	if n, err := r.ReadAt(make([]byte, 5), 0); err == nil || n != 0 || !remote.IsDisconnect(err) {
		t.Fatalf("ReadAt after Client.Close = (n=%d, err=%v kind=%s), want (0, KindDisconnected)", n, err, remote.KindOf(err))
	}
	if err := r.Close(); err != nil {
		t.Errorf("Close after Client.Close: %v", err)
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
