package sftpfs_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pkg/sftp"

	"linux-file-look/internal/remote"
	"linux-file-look/internal/remote/sftpfs"
)

func dialWritableFixture(t *testing.T) (*memVFS, *sftpfs.Client) {
	t.Helper()
	_, vfs, client := dialWritableFixtureServer(t)
	return vfs, client
}

func dialWritableFixtureServer(t *testing.T) (*testServer, *memVFS, *sftpfs.Client) {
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
	return srv, vfs, client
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

func TestUploadLstatDoesNotFollowFinalSymlink(t *testing.T) {
	vfs, client := dialWritableFixture(t)
	vfs.addSymlink("/docs/broken-link", "missing-target", fixtureMod)
	vfs.addSymlink("/docs/dir-link", "sub", fixtureMod)
	vfs.addFile("/docs/plain.txt", []byte("plain"), 0o644, fixtureMod)
	ctx := context.Background()

	for _, tc := range []struct {
		path    string
		isDir   bool
		symlink bool
	}{
		{"/docs/broken-link", false, true},
		{"/docs/dir-link", false, true},
		{"/docs/sub", true, false},
		{"/docs/plain.txt", false, false},
	} {
		entry, err := client.Lstat(ctx, tc.path)
		if err != nil {
			t.Fatalf("Lstat(%q): %v", tc.path, err)
		}
		if entry.IsSymlink != tc.symlink || entry.IsDir != tc.isDir {
			t.Errorf("Lstat(%q) = symlink:%v dir:%v, want symlink:%v dir:%v", tc.path, entry.IsSymlink, entry.IsDir, tc.symlink, tc.isDir)
		}
		if entry.Path != tc.path || entry.Name != strings.TrimPrefix(tc.path, "/docs/") {
			t.Errorf("Lstat(%q) path/name = %q/%q", tc.path, entry.Path, entry.Name)
		}
	}
	if _, err := client.Stat(ctx, "/docs/broken-link"); remote.KindOf(err) != remote.KindNotExist {
		t.Fatalf("Stat(broken-link) = %v, want not-exist", err)
	}
	if _, err := client.Lstat(ctx, "/docs/absent"); remote.KindOf(err) != remote.KindNotExist {
		t.Fatalf("Lstat(absent) = %v, want not-exist", err)
	}
}

func TestUploadMkdirAllRejectsFinalSymlink(t *testing.T) {
	vfs, client := dialWritableFixture(t)
	vfs.addSymlink("/docs/dir-link", "sub", fixtureMod)
	if err := client.MkdirAll(context.Background(), "/docs/dir-link"); err == nil {
		t.Fatal("MkdirAll followed a final symlink instead of rejecting it")
	}
	if entry, err := client.Lstat(context.Background(), "/docs/dir-link"); err != nil || !entry.IsSymlink {
		t.Fatalf("final symlink was modified: entry=%+v err=%v", entry, err)
	}
}

func writeRemoteFile(t *testing.T, client *sftpfs.Client, p string, data []byte) {
	t.Helper()
	w, err := client.Create(context.Background(), p)
	if err != nil {
		t.Fatalf("Create(%q): %v", p, err)
	}
	if _, err := w.Write(data); err != nil {
		t.Fatalf("Write(%q): %v", p, err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close(%q): %v", p, err)
	}
}

func TestUploadReplaceAtomicAndFailureLeavesTarget(t *testing.T) {
	vfs, client := dialWritableFixture(t)
	ctx := context.Background()
	vfs.addFile("/docs/target.bin", []byte("old"), 0o644, fixtureMod)
	writeRemoteFile(t, client, "/docs/replacement.part", []byte("new"))

	vfs.setCommandError("PosixRename", "/docs/replacement.part", sftp.ErrSSHFxPermissionDenied)
	err := client.Replace(ctx, "/docs/replacement.part", "/docs/target.bin")
	requireKind(t, err, remote.KindPermission)
	var classified *remote.Error
	if !errors.As(err, &classified) || classified.Op != "replace" {
		t.Fatalf("Replace error = %#v, want remote.Error op replace", err)
	}
	if got, _ := vfs.fileData("/docs/target.bin"); string(got) != "old" {
		t.Fatalf("failed Replace changed target to %q", got)
	}
	if _, err := client.Lstat(ctx, "/docs/replacement.part"); err != nil {
		t.Fatalf("failed Replace lost temp: %v", err)
	}

	vfs.setCommandError("PosixRename", "/docs/replacement.part", nil)
	if err := client.Replace(ctx, "/docs/replacement.part", "/docs/target.bin"); err != nil {
		t.Fatalf("Replace: %v", err)
	}
	if got, _ := vfs.fileData("/docs/target.bin"); string(got) != "new" {
		t.Fatalf("target after Replace = %q, want new", got)
	}
	if _, err := client.Lstat(ctx, "/docs/replacement.part"); remote.KindOf(err) != remote.KindNotExist {
		t.Fatalf("temp still exists after Replace: %v", err)
	}
	commands := vfs.commandSnapshot()
	if slicesContain(commands, "Remove /docs/target.bin") {
		t.Fatalf("atomic Replace removed target first: %v", commands)
	}
	if !slicesContain(commands, "PosixRename /docs/replacement.part") {
		t.Fatalf("atomic Replace did not use PosixRename: %v", commands)
	}
}

func slicesContain(items []string, want string) bool {
	for _, item := range items {
		if item == want {
			return true
		}
	}
	return false
}

func TestUploadReplaceUnsupportedAndNoReplaceRename(t *testing.T) {
	// pkg/sftp advertises its extension list from package state during SFTP
	// init. Remove posix-rename for this fixture and restore the defaults after
	// the server has been torn down.
	if err := sftp.SetSFTPExtensions("hardlink@openssh.com", "statvfs@openssh.com"); err != nil {
		t.Fatalf("disable posix-rename: %v", err)
	}
	t.Cleanup(func() {
		_ = sftp.SetSFTPExtensions("hardlink@openssh.com", "posix-rename@openssh.com", "statvfs@openssh.com")
	})

	vfs := newMemVFS()
	vfs.writable = true
	vfs.addFile("/docs/target.bin", []byte("old"), 0o644, fixtureMod)
	srv := newTestServer(t, vfs)
	client, err := sftpfs.Dial(context.Background(), startingConfig(srv, filepath.Join(t.TempDir(), "known_hosts")), acceptAllPrompt().prompt)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	ctx := context.Background()
	writeRemoteFile(t, client, "/docs/replacement.part", []byte("new"))

	err = client.Replace(ctx, "/docs/replacement.part", "/docs/target.bin")
	if !errors.Is(err, remote.ErrReplaceUnsupported) {
		t.Fatalf("Replace without extension = %v, want ErrReplaceUnsupported", err)
	}
	if got, _ := vfs.fileData("/docs/target.bin"); string(got) != "old" {
		t.Fatalf("unsupported Replace changed target to %q", got)
	}
	if _, err := client.Lstat(ctx, "/docs/replacement.part"); err != nil {
		t.Fatalf("unsupported Replace lost temp: %v", err)
	}

	err = client.RenameNoReplace(ctx, "/docs/replacement.part", "/docs/target.bin")
	if err == nil {
		t.Fatal("RenameNoReplace replaced an existing target")
	}
	if got, _ := vfs.fileData("/docs/target.bin"); string(got) != "old" {
		t.Fatalf("RenameNoReplace changed target to %q", got)
	}
	if err := client.RenameNoReplace(ctx, "/docs/replacement.part", "/docs/fresh.bin"); err != nil {
		t.Fatalf("RenameNoReplace to fresh target: %v", err)
	}
	if got, _ := vfs.fileData("/docs/fresh.bin"); string(got) != "new" {
		t.Fatalf("fresh target after RenameNoReplace = %q", got)
	}
}

func TestUploadReplaceRejectedExtensionMapsToUnsupported(t *testing.T) {
	vfs, client := dialWritableFixture(t)
	ctx := context.Background()
	vfs.addFile("/docs/target.bin", []byte("old"), 0o644, fixtureMod)
	writeRemoteFile(t, client, "/docs/replacement.part", []byte("new"))
	vfs.setCommandError("PosixRename", "/docs/replacement.part", sftp.ErrSSHFxOpUnsupported)

	err := client.Replace(ctx, "/docs/replacement.part", "/docs/target.bin")
	if !errors.Is(err, remote.ErrReplaceUnsupported) {
		t.Fatalf("Replace rejected as unsupported = %v, want ErrReplaceUnsupported", err)
	}
	if got, _ := vfs.fileData("/docs/target.bin"); string(got) != "old" {
		t.Fatalf("rejected extension changed target to %q", got)
	}
	if _, err := client.Lstat(ctx, "/docs/replacement.part"); err != nil {
		t.Fatalf("rejected extension lost temp: %v", err)
	}
}

func (v *memVFS) fileData(p string) ([]byte, bool) {
	v.mu.Lock()
	defer v.mu.Unlock()
	node := v.nodes[cleanVPath(p)]
	if node == nil || node.mode.IsDir() {
		return nil, false
	}
	return append([]byte(nil), node.data...), true
}

func TestUploadCloseClassifiesServerError(t *testing.T) {
	vfs, client := dialWritableFixture(t)
	vfs.setWriterCloseErr(sftp.ErrSSHFxPermissionDenied)
	w, err := client.Create(context.Background(), "/docs/close-denied.bin")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if _, err := w.Write([]byte("data")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	err = w.Close()
	requireKind(t, err, remote.KindPermission)
	var classified *remote.Error
	if !errors.As(err, &classified) || classified.Op != "close" || !errors.Is(err, os.ErrPermission) {
		t.Fatalf("Close error = %#v, want classified close wrapping permission", err)
	}
	if second := w.Close(); remote.KindOf(second) != remote.KindPermission {
		t.Fatalf("second Close = %v, want same permission classification", second)
	}
}

func TestUploadCloseAfterConnectionDropReportsDisconnected(t *testing.T) {
	srv, _, client := dialWritableFixtureServer(t)
	w, err := client.Create(context.Background(), "/docs/drop-before-close.bin")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if _, err := w.Write(bytes.Repeat([]byte("D"), 64<<10)); err != nil {
		t.Fatalf("Write: %v", err)
	}
	srv.dropAll()
	err = w.Close()
	requireKind(t, err, remote.KindDisconnected)
	if err == nil {
		t.Fatal("Close swallowed a disconnect during CLOSE")
	}
}

func TestUploadCloseWaitsForInFlightCloseResult(t *testing.T) {
	vfs, client := dialWritableFixture(t)
	w, err := client.Create(context.Background(), "/docs/slow-close.bin")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if _, err := w.Write([]byte("pending close")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	hook := vfs.hook("WriterClose", "/docs/slow-close.bin")
	t.Cleanup(hook.unblock)

	first := make(chan error, 1)
	go func() { first <- w.Close() }()
	await(t, hook.entered, 2*time.Second, "server CLOSE handler")
	second := make(chan error, 1)
	go func() { second <- w.Close() }()
	for name, ch := range map[string]chan error{"first": first, "second": second} {
		select {
		case err := <-ch:
			t.Fatalf("%s Close returned before the server finished CLOSE: %v", name, err)
		case <-time.After(30 * time.Millisecond):
		}
	}
	hook.unblock()
	for name, ch := range map[string]chan error{"first": first, "second": second} {
		if err := await(t, ch, 2*time.Second, name+" Close result"); err != nil {
			t.Fatalf("%s Close after release: %v", name, err)
		}
	}
}

func TestListSkipsInvalidEntryNames(t *testing.T) {
	_, vfs, client := dialFixture(t)
	vfs.addRawEntry("/docs", "escape/child", 0o644)
	vfs.addRawEntry("/docs", "nul\x00name", 0o644)
	vfs.addRawEntry("/docs", "extra-valid", 0o644)
	entries, err := client.List(context.Background(), "/docs")
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	found := false
	for _, entry := range entries {
		if entry.Name == "escape/child" || strings.ContainsAny(entry.Name, "/\x00") {
			t.Fatalf("List returned unsafe entry %+v", entry)
		}
		if entry.Path != "/docs/"+entry.Name {
			t.Errorf("entry path = %q, want under /docs/", entry.Path)
		}
		if entry.Name == "extra-valid" {
			found = true
		}
	}
	if !found {
		t.Fatal("List dropped the valid injected entry along with invalid names")
	}
}

func TestUploadConcurrentMultiChunkAndClientStats(t *testing.T) {
	_, client := dialWritableFixture(t)
	ctx := context.Background()

	// Write 1.5 MiB in three 512 KiB chunks (exceeds 32 KiB packet size so
	// pkg/sftp exercises UseConcurrentWrites on every chunk).
	const chunkSize = 512 << 10
	const totalSize = 3 * chunkSize
	want := make([]byte, totalSize)
	for i := range want {
		want[i] = byte((i*31 + i>>8) & 0xff)
	}

	w, err := client.Create(ctx, "/concurrent.part")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	for off := 0; off < totalSize; off += chunkSize {
		n, werr := w.Write(want[off : off+chunkSize])
		if werr != nil || n != chunkSize {
			t.Fatalf("Write off=%d: n=%d err=%v", off, n, werr)
		}
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close writer: %v", err)
	}
	if err := client.RenameNoReplace(ctx, "/concurrent.part", "/concurrent.bin"); err != nil {
		t.Fatalf("RenameNoReplace: %v", err)
	}

	entry, err := client.Stat(ctx, "/concurrent.bin")
	if err != nil || entry.Size != totalSize {
		t.Fatalf("Stat uploaded: %+v err=%v", entry, err)
	}

	r, err := client.Open(ctx, "/concurrent.bin")
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	readBuf := make([]byte, totalSize)
	n, rerr := r.ReadAt(readBuf, 0)
	if (rerr != nil && rerr.Error() != "EOF") || n != totalSize {
		t.Fatalf("ReadAt: n=%d err=%v", n, rerr)
	}
	_ = r.Close()
	if !bytes.Equal(readBuf, want) {
		t.Fatal("read-back bytes mismatch")
	}

	st := client.Stats()
	if st.BytesWritten != totalSize {
		t.Fatalf("Stats.BytesWritten = %d, want %d", st.BytesWritten, totalSize)
	}
	if st.BytesRead != totalSize {
		t.Fatalf("Stats.BytesRead = %d, want %d", st.BytesRead, totalSize)
	}
	if st.Errors != 0 {
		t.Fatalf("Stats.Errors = %d, want 0", st.Errors)
	}
	if st.Ops < 6 {
		t.Fatalf("Stats.Ops = %d, want >= 6", st.Ops)
	}
}
