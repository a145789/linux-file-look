//go:build linux

package thumbhelper

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

// TestEmbeddedHelperLinux exercises the actual embedded Rust binary on a
// Linux host through the same stdio protocol client used by the app. It is
// compiled only on Linux; Windows CI/unit runs cover the protocol with fake
// helpers and the Rust crate runs its own platform-neutral tests.
func TestEmbeddedHelperLinux(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("helper intentionally refuses to run as root")
	}
	arch := runtime.GOARCH
	if arch != "amd64" && arch != "arm64" {
		t.Skipf("no embedded helper for %s", arch)
	}
	p := NewProvider()
	manifest, err := p.Manifest()
	if err != nil {
		t.Fatalf("embedded manifest: %v", err)
	}
	target := manifest.Targets[arch]
	binary, _, err := p.binaryForArch(arch)
	if err != nil {
		t.Fatalf("embedded helper: %v", err)
	}
	dir := t.TempDir()
	home := filepath.Join(dir, "home")
	cache := filepath.Join(dir, "cache")
	if err := os.MkdirAll(home, 0o700); err != nil {
		t.Fatal(err)
	}
	exe := filepath.Join(dir, "lfl-thumb-helper")
	if err := os.WriteFile(exe, binary, 0o700); err != nil {
		t.Fatal(err)
	}

	img := image.NewNRGBA(image.Rect(0, 0, 640, 480))
	for y := 0; y < 480; y++ {
		for x := 0; x < 640; x++ {
			img.SetNRGBA(x, y, color.NRGBA{R: uint8(x), G: uint8(y), B: 180, A: 255})
		}
	}
	var encoded bytes.Buffer
	if err := png.Encode(&encoded, img); err != nil {
		t.Fatal(err)
	}
	source := filepath.Join(home, "photo.png")
	if err := os.WriteFile(source, encoded.Bytes(), 0o400); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(source)
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(home, "link.png")
	if err := os.Symlink(source, link); err != nil {
		t.Fatal(err)
	}

	cmd := exec.Command(exe, "--stdio")
	cmd.Env = append(os.Environ(), "HOME="+home, "XDG_CACHE_HOME="+cache)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		t.Fatalf("start embedded helper: %v", err)
	}
	defer func() {
		_ = stdin.Close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
	}()
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	sess, err := newStdioSession(ctx, stdin, stdout, manifest, DefaultSettings(), target.SHA256)
	if err != nil {
		t.Fatalf("handshake: %v (stderr: %s)", err, stderr.String())
	}
	req := Request{Path: source, Size: uint64(st.Size()), ModTimeSecs: st.ModTime().Unix()}
	start := time.Now()
	first, err := sess.Thumbnail(ctx, req)
	if err != nil {
		t.Fatalf("first thumbnail: %v (stderr: %s)", err, stderr.String())
	}
	elapsed := time.Since(start)
	if first.Status != StatusOK || first.Format != FormatPNG || first.Width != 128 || first.Height != 96 {
		t.Fatalf("first result = %+v", first)
	}
	if len(first.Data) == 0 || len(first.Data) > MaxThumbnailBytes {
		t.Fatalf("encoded thumbnail length = %d", len(first.Data))
	}
	if first.CacheHit {
		t.Fatal("first request unexpectedly reported cache hit")
	}
	second, err := sess.Thumbnail(ctx, req)
	if err != nil {
		t.Fatalf("second thumbnail: %v", err)
	}
	if second.Status != StatusOK || !second.CacheHit || !bytes.Equal(second.Data, first.Data) {
		t.Fatalf("second result status=%s hit=%v bytes_equal=%v", second.Status, second.CacheHit, bytes.Equal(second.Data, first.Data))
	}
	stats, err := sess.CacheStats(ctx)
	if err != nil || !stats.Enabled || !stats.Safe || stats.Entries < 1 || stats.UsedBytes == 0 {
		t.Fatalf("cache stats = %+v, %v", stats, err)
	}
	t.Logf("embedded helper linux/%s: first=%s encoded=%d bytes cache_entries=%d", arch, elapsed, len(first.Data), stats.Entries)

	linkReq := Request{Path: link, Size: req.Size, ModTimeSecs: req.ModTimeSecs}
	linkRes, err := sess.Thumbnail(ctx, linkReq)
	if err != nil {
		t.Fatalf("symlink request: %v", err)
	}
	if linkRes.Status == StatusOK {
		t.Fatal("helper followed a final symlink")
	}
	// Change the source without changing the listing metadata passed in;
	// the helper must refuse to return the old or a newly generated bitmap.
	if err := os.Chmod(source, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(source, append(encoded.Bytes(), []byte("changed")...), 0o400); err != nil {
		t.Fatal(err)
	}
	changed, err := sess.Thumbnail(ctx, req)
	if err != nil {
		t.Fatalf("changed source request: %v", err)
	}
	if changed.Status != StatusSourceChanged {
		t.Fatalf("changed source status = %s, want source_changed", changed.Status)
	}
	cleared, err := sess.ClearCache(ctx)
	if err != nil || cleared.RemovedEntries < 1 {
		t.Fatalf("clear cache = %+v, %v", cleared, err)
	}
	_ = sess.shutdown()
	_ = stdin.Close()
	waitDone := make(chan error, 1)
	go func() { waitDone <- cmd.Wait() }()
	select {
	case err := <-waitDone:
		if err != nil {
			t.Fatalf("helper exit: %v (stderr: %s)", err, stderr.String())
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("helper did not exit after Shutdown; stderr: %s", stderr.String())
	}
}
