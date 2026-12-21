package sftpfs_test

import (
	"bytes"
	"context"
	"path/filepath"
	"testing"
	"time"

	"linux-file-look/internal/remote"
	"linux-file-look/internal/remote/sftpfs"
)

func dialWritableFixture(t *testing.T) (*memVFS, *sftpfs.Client) {
	t.Helper()
	vfs := newMemVFS()
	vfs.writable = true
	srv := newTestServer(t, vfs)
	khPath := filepath.Join(t.TempDir(), "known_hosts")
	client, err := sftpfs.Dial(context.Background(), startingConfig(srv, khPath), acceptAllPrompt().prompt)
	if err != nil {
		t.Fatalf("Dial fixture: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return vfs, client
}

func TestUploadMkdirCreateRenameRemove(t *testing.T) {
	vfs, client := dialWritableFixture(t)
	ctx := context.Background()

	// MkdirAll creates missing parents and is idempotent.
	if err := client.MkdirAll(ctx, "/new/a/b"); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if err := client.MkdirAll(ctx, "/new/a/b"); err != nil {
		t.Fatalf("MkdirAll idempotent: %v", err)
	}
	if e, err := client.Stat(ctx, "/new/a/b"); err != nil || !e.IsDir {
		t.Fatalf("Stat new dir: %+v, %v", e, err)
	}

	// An existing regular file in the path is an error, not a directory.
	vfs.addFile("/new/a/file", []byte("x"), 0o644, fixtureMod)
	if err := client.MkdirAll(ctx, "/new/a/file/sub"); err == nil {
		t.Fatal("MkdirAll under a regular file must fail")
	}

	// Create, write in several chunks, close; content and size must match.
	payload := bytes.Repeat([]byte("0123456789abcdef"), 40*1024) // 640 KiB
	w, err := client.Create(ctx, "/new/a/b/data.bin")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	for off := 0; off < len(payload); off += 100 << 10 {
		end := min(off+100<<10, len(payload))
		n, werr := w.Write(payload[off:end])
		if werr != nil || n != end-off {
			t.Fatalf("Write at %d: n=%d err=%v", off, n, werr)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	entry, err := client.Stat(ctx, "/new/a/b/data.bin")
	if err != nil || entry.Size != int64(len(payload)) {
		t.Fatalf("Stat uploaded: %+v, %v", entry, err)
	}
	r, err := client.Open(ctx, "/new/a/b/data.bin")
	if err != nil {
		t.Fatalf("Open uploaded: %v", err)
	}
	got := make([]byte, len(payload))
	if _, err := r.ReadAt(got, 0); err != nil && err.Error() != "EOF" {
		// ReadAt may report a bare io.EOF after filling the buffer; accept it.
		t.Logf("ReadAt note: %v", err)
	}
	_ = r.Close()
	if !bytes.Equal(got, payload) {
		t.Fatal("uploaded content differs")
	}

	// Create truncates an existing file.
	w2, err := client.Create(ctx, "/new/a/b/data.bin")
	if err != nil {
		t.Fatalf("Create truncate: %v", err)
	}
	if _, err := w2.Write([]byte("short")); err != nil {
		t.Fatalf("Write truncate: %v", err)
	}
	if err := w2.Close(); err != nil {
		t.Fatalf("Close truncate: %v", err)
	}
	if e, err := client.Stat(ctx, "/new/a/b/data.bin"); err != nil || e.Size != 5 {
		t.Fatalf("truncated size = %+v, %v", e, err)
	}

	// Rename replaces an existing target through the POSIX rename extension.
	w3, err := client.Create(ctx, "/new/a/b/data.bin.part")
	if err != nil {
		t.Fatalf("Create temp: %v", err)
	}
	if _, err := w3.Write([]byte("replaced")); err != nil {
		t.Fatalf("Write temp: %v", err)
	}
	if err := w3.Close(); err != nil {
		t.Fatalf("Close temp: %v", err)
	}
	if err := client.Rename(ctx, "/new/a/b/data.bin.part", "/new/a/b/data.bin"); err != nil {
		t.Fatalf("Rename over existing: %v", err)
	}
	if _, err := client.Stat(ctx, "/new/a/b/data.bin.part"); remote.KindOf(err) != remote.KindNotExist {
		t.Fatalf("temp still exists after rename: %v", err)
	}
	if e, err := client.Stat(ctx, "/new/a/b/data.bin"); err != nil || e.Size != int64(len("replaced")) {
		t.Fatalf("renamed target = %+v, %v", e, err)
	}

	// Remove deletes the file and reports a missing path as not exist.
	if err := client.Remove(ctx, "/new/a/b/data.bin"); err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if err := client.Remove(ctx, "/new/a/b/data.bin"); remote.KindOf(err) != remote.KindNotExist {
		t.Fatalf("Remove missing kind = %v", err)
	}
}

func TestUploadWriteCancelKeepsSessionUsable(t *testing.T) {
	vfs, client := dialWritableFixture(t)
	ctx, cancel := context.WithCancel(context.Background())

	w, err := client.Create(ctx, "/docs/slow-upload.bin")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	hook := vfs.hook("WriteAt", "/docs/slow-upload.bin")
	writeDone := make(chan error, 1)
	go func() {
		_, werr := w.Write(bytes.Repeat([]byte("x"), 128<<10))
		writeDone <- werr
	}()
	await(t, hook.entered, 2*time.Second, "WriteAt hook entry")
	cancel()

	select {
	case werr := <-writeDone:
		requireKind(t, werr, remote.KindCanceled)
	case <-time.After(2 * time.Second):
		t.Fatal("Write did not return promptly after cancellation")
	}
	// The client returns promptly; the shared client is not closed. Closing
	// the canceled writer also returns promptly while the write is blocked.
	closeDone := make(chan error, 1)
	go func() { closeDone <- w.Close() }()
	select {
	case <-closeDone:
	case <-time.After(2 * time.Second):
		t.Fatal("Close blocked on a canceled in-flight write")
	}
	hook.unblock()
	// The shared session stays usable after the canceled write unwinds.
	eventually(t, 2*time.Second, "session usable after canceled write", func() bool {
		_, err := client.List(context.Background(), "/docs")
		return err == nil
	})

	// Create with an already canceled context performs no open.
	cctx, ccancel := context.WithCancel(context.Background())
	ccancel()
	if _, err := client.Create(cctx, "/docs/never.bin"); remote.KindOf(err) != remote.KindCanceled {
		t.Fatalf("Create canceled kind = %v", err)
	}
}

func TestUploadReadOnlyServerRejectsWrites(t *testing.T) {
	vfs := newMemVFS()
	srv := newTestServer(t, vfs)
	khPath := filepath.Join(t.TempDir(), "known_hosts")
	client, err := sftpfs.Dial(context.Background(), startingConfig(srv, khPath), acceptAllPrompt().prompt)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })

	if _, err := client.Create(context.Background(), "/docs/ro.bin"); err == nil {
		t.Fatal("Create on a read-only server must fail")
	}
	if err := client.MkdirAll(context.Background(), "/docs/newdir"); err == nil {
		t.Fatal("MkdirAll on a read-only server must fail")
	}
	if err := client.Remove(context.Background(), "/docs/hello.txt"); err == nil {
		t.Fatal("Remove on a read-only server must fail")
	}
	if err := client.Rename(context.Background(), "/docs/hello.txt", "/docs/renamed.txt"); err == nil {
		t.Fatal("Rename on a read-only server must fail")
	}
}
