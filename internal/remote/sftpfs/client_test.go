package sftpfs_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"io/fs"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"linux-file-look/internal/remote"
	"linux-file-look/internal/remote/sftpfs"
)

var fixtureMod = time.Date(2025, 3, 4, 5, 6, 7, 0, time.UTC)

func fixtureRandomData() []byte {
	data := make([]byte, 100000)
	for i := range data {
		data[i] = byte((i*31 + i/251) % 251)
	}
	return data
}

func addBrowseFixture(v *memVFS) {
	const hello = "hello world"
	v.addFile("/docs/hello.txt", []byte(hello), 0o644, fixtureMod)
	v.addFile("/docs/space name (1).txt", []byte("中文内容\n"), 0o640, fixtureMod.Add(time.Hour))
	v.addDir("/docs/sub", 0o750)
	v.addFile("/docs/sub/nested.log", []byte("nested line\n"), 0o600, fixtureMod.Add(2*time.Hour))
	v.addFile("/docs/.secret", []byte("hidden"), 0o644, fixtureMod)
	v.addFile("/docs/empty", nil, 0o644, fixtureMod)
	v.addSymlink("/docs/link-file", "hello.txt", fixtureMod)
	v.addSymlink("/docs/link-dir", "sub", fixtureMod)
	v.addSymlink("/docs/link-abs", "/docs/sub", fixtureMod)
	v.addSymlink("/docs/link-broken", "missing-target", fixtureMod)
	v.addSymlink("/docs/link-loop-a", "link-loop-b", fixtureMod)
	v.addSymlink("/docs/link-loop-b", "link-loop-a", fixtureMod)
	v.addSpecial("/docs/fifo", fs.ModeNamedPipe|0o640, fixtureMod)
	v.addFile("/docs/random.bin", fixtureRandomData(), 0o644, fixtureMod)
	v.addFile("/other/other.txt", []byte("other"), 0o644, fixtureMod)
	v.addFile("/home/tester/hello", []byte("home hello"), 0o644, fixtureMod)
	// Files used as blocking targets by cancellation tests.
	v.addFile("/slow-open", []byte("slow-open-data"), 0o644, fixtureMod)
	v.addFile("/slow-read", []byte("slow-read-data"), 0o644, fixtureMod)
	v.addFile("/slow-read-close", []byte("slow-read-close-data"), 0o644, fixtureMod)
}

func dialFixture(t *testing.T) (*testServer, *memVFS, *sftpfs.Client) {
	t.Helper()
	vfs := newMemVFS()
	addBrowseFixture(vfs)
	srv := newTestServer(t, vfs)
	khPath := filepath.Join(t.TempDir(), "known_hosts")
	client, err := sftpfs.Dial(context.Background(), startingConfig(srv, khPath), acceptAllPrompt().prompt)
	if err != nil {
		t.Fatalf("Dial fixture: %v", err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return srv, vfs, client
}

func TestRealPath(t *testing.T) {
	_, _, client := dialFixture(t)
	ctx := context.Background()

	okCases := []struct {
		in, want string
	}{
		{"/docs/../docs/./sub/", "/docs/sub"},
		{"/docs/link-dir", "/docs/sub"},
		{"/docs/link-abs/nested.log", "/docs/sub/nested.log"},
		{"//docs///sub/..", "/docs"},
		{".", "/home/tester"},
		{"hello", "/home/tester/hello"},
		{"/", "/"},
	}
	for _, tc := range okCases {
		got, err := client.RealPath(ctx, tc.in)
		if err != nil {
			t.Errorf("RealPath(%q) error: %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("RealPath(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	_, err := client.RealPath(ctx, "/docs/missing")
	requireKind(t, err, remote.KindNotExist)
	if got := remote.Friendly(err); got != "路径不存在" {
		t.Errorf("Friendly(not exist) = %q", got)
	}
	_, err = client.RealPath(ctx, "/forbidden")
	requireKind(t, err, remote.KindPermission)
	if got := remote.Friendly(err); got != "权限不足" {
		t.Errorf("Friendly(permission) = %q", got)
	}
}

func TestListEntriesModesAndSymlinks(t *testing.T) {
	_, vfs, client := dialFixture(t)
	ctx := context.Background()

	entries, err := client.List(ctx, "/docs")
	if err != nil {
		t.Fatalf("List(/docs): %v", err)
	}
	byName := make(map[string]remote.Entry, len(entries))
	last := ""
	for _, e := range entries {
		if e.Name == "." || e.Name == ".." {
			t.Errorf("List returned dot entry %q", e.Name)
		}
		if _, dup := byName[e.Name]; dup {
			t.Errorf("duplicate entry %q", e.Name)
		}
		if last != "" && e.Name < last {
			t.Errorf("entries not sorted by name: %q after %q", e.Name, last)
		}
		last = e.Name
		byName[e.Name] = e
	}
	wantNames := []string{
		".secret", "empty", "fifo", "hello.txt", "link-abs", "link-broken",
		"link-dir", "link-file", "link-loop-a", "link-loop-b", "random.bin",
		"space name (1).txt", "sub",
	}
	if len(entries) != len(wantNames) {
		t.Fatalf("List(/docs) returned %d entries (%v), want %d", len(entries), namesOf(entries), len(wantNames))
	}
	for _, name := range wantNames {
		if _, ok := byName[name]; !ok {
			t.Errorf("List(/docs) missing entry %q", name)
		}
	}

	hello, ok := byName["hello.txt"]
	if !ok {
		t.Fatal("hello.txt missing")
	}
	if hello.Path != "/docs/hello.txt" || hello.Name != "hello.txt" || hello.IsDir || hello.IsSymlink ||
		hello.Size != int64(len("hello world")) || hello.Type != "file" ||
		!hello.Mode.IsRegular() || hello.Mode.Perm() != 0o644 ||
		hello.ModTime.Unix() != fixtureMod.Unix() {
		t.Errorf("unexpected hello.txt entry: %+v", hello)
	}

	space := byName["space name (1).txt"]
	if space.Path != "/docs/space name (1).txt" || space.Size != int64(len("中文内容\n")) ||
		space.Mode.Perm() != 0o640 || space.ModTime.Unix() != fixtureMod.Add(time.Hour).Unix() {
		t.Errorf("unexpected unicode/space entry: %+v", space)
	}

	hidden, ok := byName[".secret"]
	if !ok || hidden.IsDir || hidden.Type != "file" {
		t.Errorf("remote List should include hidden files: %+v", hidden)
	}

	empty := byName["empty"]
	if empty.Size != 0 || empty.Type != "file" {
		t.Errorf("unexpected empty file entry: %+v", empty)
	}

	sub := byName["sub"]
	if !sub.IsDir || sub.IsSymlink || sub.Type != "dir" || !sub.Mode.IsDir() || sub.Mode.Perm() != 0o750 ||
		sub.Path != "/docs/sub" {
		t.Errorf("unexpected sub dir entry: %+v", sub)
	}

	for _, name := range []string{"link-file", "link-dir", "link-abs", "link-broken", "link-loop-a", "link-loop-b"} {
		e := byName[name]
		if !e.IsSymlink || e.IsDir || e.Type != "symlink" || e.Mode&fs.ModeSymlink == 0 {
			t.Errorf("%s should carry lstat symlink semantics: %+v", name, e)
		}
		if e.Path != "/docs/"+name {
			t.Errorf("%s Path = %q", name, e.Path)
		}
	}
	if e := byName["link-broken"]; e.Size != int64(len("missing-target")) {
		t.Errorf("symlink lstat size = %d, want target length", e.Size)
	}
	fifo := byName["fifo"]
	if fifo.Type != "other" || fifo.IsDir || fifo.IsSymlink || fifo.Mode&fs.ModeNamedPipe == 0 {
		t.Errorf("unexpected fifo entry: %+v", fifo)
	}

	// Trailing/dot components are normalized in returned paths.
	entries, err = client.List(ctx, "/docs/./sub/../")
	if err != nil {
		t.Fatalf("List(non-canonical): %v", err)
	}
	for _, e := range entries {
		if e.Path != "/docs/"+e.Name {
			t.Errorf("normalized entry Path = %q, want /docs/%s", e.Path, e.Name)
		}
	}

	// Listing a relative path resolves it against the server home.
	entries, err = client.List(ctx, ".")
	if err != nil {
		t.Fatalf("List(.): %v", err)
	}
	if len(entries) != 1 || entries[0].Path != "/home/tester/hello" || entries[0].Name != "hello" {
		t.Errorf("List(.) = %+v", entries)
	}

	// Listing through a symlinked directory keeps the requested absolute path.
	entries, err = client.List(ctx, "/docs/link-dir")
	if err != nil {
		t.Fatalf("List(link-dir): %v", err)
	}
	if len(entries) != 1 || entries[0].Path != "/docs/link-dir/nested.log" || entries[0].Size != int64(len("nested line\n")) {
		t.Errorf("List(link-dir) = %+v", entries)
	}

	// Empty directory returns an empty, non-nil slice.
	entries, err = client.List(ctx, "/other/") // /other has other.txt actually; use a new empty dir
	if err != nil {
		t.Fatalf("List(/other): %v", err)
	}
	_ = entries

	_, err = client.List(ctx, "/docs/missing")
	requireKind(t, err, remote.KindNotExist)
	_, err = client.List(ctx, "/forbidden")
	requireKind(t, err, remote.KindPermission)
	_, err = client.List(ctx, "/docs/hello.txt")
	if err == nil {
		t.Error("List on a regular file should fail")
	}

	vfs.assertReadOnly(t)
}

func namesOf(entries []remote.Entry) []string {
	out := make([]string, len(entries))
	for i, e := range entries {
		out[i] = e.Name
	}
	return out
}

func TestListEmptyDirectory(t *testing.T) {
	vfs := newMemVFS()
	vfs.addDir("/empty-dir", 0o755)
	srv := newTestServer(t, vfs)
	khPath := filepath.Join(t.TempDir(), "known_hosts")
	client, err := sftpfs.Dial(context.Background(), startingConfig(srv, khPath), acceptAllPrompt().prompt)
	if err != nil {
		t.Fatalf("Dial: %v", err)
	}
	defer client.Close()
	entries, err := client.List(context.Background(), "/empty-dir")
	if err != nil {
		t.Fatalf("List(empty): %v", err)
	}
	if entries == nil || len(entries) != 0 {
		t.Errorf("List(empty) = %#v, want non-nil empty slice", entries)
	}
}

func TestStatFollowsSymlinks(t *testing.T) {
	_, vfs, client := dialFixture(t)
	ctx := context.Background()

	e, err := client.Stat(ctx, "/docs/hello.txt")
	if err != nil {
		t.Fatalf("Stat(file): %v", err)
	}
	if e.Path != "/docs/hello.txt" || e.Name != "hello.txt" || e.Size != int64(len("hello world")) ||
		e.IsDir || e.IsSymlink || e.Type != "file" || e.Mode.Perm() != 0o644 ||
		e.ModTime.Unix() != fixtureMod.Unix() {
		t.Errorf("unexpected file stat: %+v", e)
	}

	e, err = client.Stat(ctx, "/docs/./sub/..")
	if err != nil {
		t.Fatalf("Stat(non-canonical dir): %v", err)
	}
	if e.Path != "/docs" || e.Name != "docs" || !e.IsDir || e.IsSymlink || e.Type != "dir" || e.Mode.Perm() != 0o755 {
		t.Errorf("unexpected normalized dir stat: %+v", e)
	}

	// Stat follows a symlink to a regular file: not a symlink in the result.
	e, err = client.Stat(ctx, "/docs/link-file")
	if err != nil {
		t.Fatalf("Stat(link-file): %v", err)
	}
	if e.Path != "/docs/link-file" || e.Name != "link-file" || e.IsSymlink || e.IsDir ||
		e.Type != "file" || e.Size != int64(len("hello world")) {
		t.Errorf("Stat(link-file) should follow to target: %+v", e)
	}

	// Stat follows a symlink to a directory.
	for _, p := range []string{"/docs/link-dir", "/docs/link-abs"} {
		e, err = client.Stat(ctx, p)
		if err != nil {
			t.Fatalf("Stat(%s): %v", p, err)
		}
		if e.Path != p || !e.IsDir || e.IsSymlink || e.Type != "dir" {
			t.Errorf("Stat(%s) should follow to directory: %+v", p, e)
		}
	}

	// Broken and looping symlinks produce classified errors.
	_, err = client.Stat(ctx, "/docs/link-broken")
	requireKind(t, err, remote.KindNotExist)
	_, err = client.Stat(ctx, "/docs/link-loop-a")
	if err == nil {
		t.Fatal("Stat on a symlink loop should fail")
	}
	requireKind(t, err, remote.KindOther)
	if got := remote.Friendly(err); got == "" || got == "其他错误" {
		t.Errorf("loop error should include underlying detail, got %q", got)
	}

	_, err = client.Stat(ctx, "/docs/missing")
	requireKind(t, err, remote.KindNotExist)
	_, err = client.Stat(ctx, "/forbidden")
	requireKind(t, err, remote.KindPermission)

	vfs.assertReadOnly(t)
}

func readAtAll(t *testing.T, r io.ReaderAt, off int64, size int) ([]byte, error) {
	t.Helper()
	buf := make([]byte, size)
	n, err := r.ReadAt(buf, off)
	return buf[:n], err
}

func TestOpenReadAtRandomAccessAndClose(t *testing.T) {
	_, vfs, client := dialFixture(t)
	ctx := context.Background()

	// Small text file and symlink to it.
	for _, p := range []string{"/docs/hello.txt", "/docs/link-file"} {
		r, err := client.Open(ctx, p)
		if err != nil {
			t.Fatalf("Open(%s): %v", p, err)
		}
		buf := make([]byte, 5)
		n, err := r.ReadAt(buf, 0)
		if err != nil || n != 5 || string(buf) != "hello" {
			t.Errorf("%s ReadAt(0): n=%d err=%v data=%q", p, n, err, buf)
		}
		n, err = r.ReadAt(buf, 6)
		if err != nil || n != 5 || string(buf) != "world" {
			t.Errorf("%s ReadAt(6): n=%d err=%v data=%q", p, n, err, buf)
		}
		// Reading past the end reports io.EOF (normal ReaderAt semantics).
		n, err = r.ReadAt(buf, 11)
		if n != 0 || err != io.EOF {
			t.Errorf("%s ReadAt(past EOF): n=%d err=%v, want 0/io.EOF", p, n, err)
		}
		// Partial final read returns data plus io.EOF.
		tail := make([]byte, 3)
		n, err = r.ReadAt(tail, 10)
		if n != 1 || err != io.EOF || string(tail[:n]) != "d" {
			t.Errorf("%s ReadAt(partial EOF): n=%d err=%v data=%q", p, n, err, tail[:n])
		}
		// Zero-length read is harmless.
		n, err = r.ReadAt(nil, 0)
		if n != 0 || err != nil {
			t.Errorf("%s ReadAt(empty): n=%d err=%v", p, n, err)
		}
		if err := r.Close(); err != nil {
			t.Errorf("%s first Close: %v", p, err)
		}
		if err := r.Close(); err != nil {
			t.Errorf("%s second Close should be idempotent: %v", p, err)
		}
		_, err = r.ReadAt(buf[:1], 0)
		if err == nil {
			t.Errorf("%s ReadAt after Close should fail", p)
		} else if !remote.IsCanceled(err) {
			t.Errorf("%s ReadAt after Close error kind = %s, want canceled", p, remote.KindOf(err))
		}
	}

	// Symlinked directory path resolves on the server.
	r, err := client.Open(ctx, "/docs/link-dir/nested.log")
	if err != nil {
		t.Fatalf("Open via dir symlink: %v", err)
	}
	data, err := readAtAll(t, r, 0, 64)
	if (err != nil && !errors.Is(err, io.EOF)) || string(data) != "nested line\n" {
		t.Errorf("nested.log read = %q, err=%v", data, err)
	}
	_ = r.Close()

	// Relative path is resolved through RealPath against server home.
	r, err = client.Open(ctx, "hello")
	if err != nil {
		t.Fatalf("Open(relative): %v", err)
	}
	data, err = readAtAll(t, r, 0, 64)
	if (err != nil && !errors.Is(err, io.EOF)) || string(data) != "home hello" {
		t.Errorf("relative hello read = %q, err=%v", data, err)
	}
	_ = r.Close()

	// Empty file.
	r, err = client.Open(ctx, "/docs/empty")
	if err != nil {
		t.Fatalf("Open(empty): %v", err)
	}
	n, err := r.ReadAt(make([]byte, 4), 0)
	if n != 0 || err != io.EOF {
		t.Errorf("empty file ReadAt: n=%d err=%v, want 0/io.EOF", n, err)
	}
	_ = r.Close()

	// Missing file, directory and forbidden paths.
	_, err = client.Open(ctx, "/docs/missing")
	requireKind(t, err, remote.KindNotExist)
	_, err = client.Open(ctx, "/forbidden")
	requireKind(t, err, remote.KindPermission)
	if r, err := client.Open(ctx, "/docs"); err == nil {
		_ = r.Close()
		t.Error("Open on a directory should fail")
	}

	if got := vfs.readerCount(); got != 5 {
		t.Errorf("server tracked %d readers, want 5", got)
	}
	eventually(t, 2*time.Second, "all server-side readers closed", func() bool {
		vfs.mu.Lock()
		readers := append([]*trackedReader(nil), vfs.readers...)
		vfs.mu.Unlock()
		for _, tr := range readers {
			if tr.closeCount.Load() != 1 {
				return false
			}
		}
		return true
	})
	vfs.assertReadOnly(t)
}

func TestOpenReadAtLargeRandomFileAndConcurrency(t *testing.T) {
	_, vfs, client := dialFixture(t)
	ctx := context.Background()
	want := fixtureRandomData()

	r, err := client.Open(ctx, "/docs/random.bin")
	if err != nil {
		t.Fatalf("Open(random.bin): %v", err)
	}
	defer r.Close()

	// One large ReadAt (> one SFTP packet) exercises pipelined chunk reads.
	whole := make([]byte, len(want))
	n, err := r.ReadAt(whole, 0)
	if err != nil || n != len(want) || !bytes.Equal(whole, want) {
		t.Fatalf("whole-file ReadAt: n=%d err=%v equal=%v", n, err, bytes.Equal(whole, want))
	}

	cases := []struct {
		off, size int
	}{
		{0, 32768}, {32767, 2}, {32768, 32768}, {12345, 50000},
		{99999, 1}, {99990, 10}, {65536, 34464}, {0, len(want)},
	}
	for _, tc := range cases {
		buf := make([]byte, tc.size)
		n, err := r.ReadAt(buf, int64(tc.off))
		wantN := tc.size
		if tc.off+tc.size > len(want) {
			wantN = len(want) - tc.off
		}
		if n != wantN {
			t.Errorf("ReadAt(off=%d,len=%d): n=%d, want %d (err=%v)", tc.off, tc.size, n, wantN, err)
		}
		if !bytes.Equal(buf[:n], want[tc.off:tc.off+n]) {
			t.Errorf("ReadAt(off=%d,len=%d): data mismatch", tc.off, tc.size)
		}
		if tc.off+tc.size > len(want) {
			if !errors.Is(err, io.EOF) {
				t.Errorf("ReadAt(off=%d,len=%d): err=%v, want io.EOF", tc.off, tc.size, err)
			}
		} else if err != nil {
			t.Errorf("ReadAt(off=%d,len=%d): unexpected err=%v", tc.off, tc.size, err)
		}
	}

	// Concurrent random reads on one Reader must not interfere.
	var wg sync.WaitGroup
	errCh := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			off := i * 7000
			size := 40000
			if off+size > len(want) {
				size = len(want) - off
			}
			buf := make([]byte, size)
			n, err := r.ReadAt(buf, int64(off))
			if err != nil {
				errCh <- err
				return
			}
			if n != size || !bytes.Equal(buf, want[off:off+size]) {
				errCh <- errors.New("concurrent ReadAt data mismatch")
			}
		}(i)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Errorf("concurrent read: %v", err)
	}

	if err := r.Close(); err != nil {
		t.Errorf("Close: %v", err)
	}
	tr := vfs.lastReaderFor("/docs/random.bin")
	if tr == nil {
		t.Fatal("server did not track random.bin reader")
	}
	eventually(t, 2*time.Second, "server-side handle close", func() bool { return tr.closeCount.Load() == 1 })
	if tr.closeCount.Load() != 1 {
		t.Errorf("server-side close count = %d, want 1", tr.closeCount.Load())
	}
	// ReaderAt after Close must not reach the server again.
	if n, err := r.ReadAt(make([]byte, 1), 0); err == nil || n != 0 {
		t.Errorf("ReadAt after Close = %d, %v; want 0 and error", n, err)
	}
	if err := r.Close(); err != nil {
		t.Errorf("second Close: %v", err)
	}
	vfs.assertReadOnly(t)
}
