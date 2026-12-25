//go:build linux

package thumbhelper

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/jpeg"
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
	// The source PNG is fully opaque (alpha 255 everywhere), so the helper
	// intentionally encodes the thumbnail as JPEG. Default preset is medium (256).
	if first.Status != StatusOK || first.Format != FormatJPEG || first.Width != 256 || first.Height != 192 {
		t.Fatalf("first result = %+v", first)
	}
	if len(first.Data) == 0 || len(first.Data) > MaxThumbnailBytes {
		t.Fatalf("encoded thumbnail length = %d", len(first.Data))
	}
	if cfg, err := jpeg.DecodeConfig(bytes.NewReader(first.Data)); err != nil || cfg.Width != 256 || cfg.Height != 192 {
		t.Fatalf("opaque PNG thumbnail is not a 256x192 JPEG: cfg=%+v err=%v", cfg, err)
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

	// A transparent PNG must stay PNG and preserve alpha; this also adds a
	// second cache entry so ClearCache's Linux directory listing regression
	// (P0-1) is covered with more than one entry.
	alpha := image.NewNRGBA(image.Rect(0, 0, 64, 32))
	for y := 0; y < 32; y++ {
		for x := 0; x < 64; x++ {
			if x < 32 {
				alpha.SetNRGBA(x, y, color.NRGBA{R: 220, G: 30, B: 40, A: 0})
			} else {
				alpha.SetNRGBA(x, y, color.NRGBA{R: 30, G: 120, B: 220, A: 180})
			}
		}
	}
	var alphaEncoded bytes.Buffer
	if err := png.Encode(&alphaEncoded, alpha); err != nil {
		t.Fatal(err)
	}
	alphaPath := filepath.Join(home, "alpha.png")
	if err := os.WriteFile(alphaPath, alphaEncoded.Bytes(), 0o400); err != nil {
		t.Fatal(err)
	}
	alphaStat, err := os.Stat(alphaPath)
	if err != nil {
		t.Fatal(err)
	}
	alphaReq := Request{Path: alphaPath, Size: uint64(alphaStat.Size()), ModTimeSecs: alphaStat.ModTime().Unix()}
	alphaFirst, err := sess.Thumbnail(ctx, alphaReq)
	if err != nil {
		t.Fatalf("transparent thumbnail: %v (stderr: %s)", err, stderr.String())
	}
	if alphaFirst.Status != StatusOK || alphaFirst.Format != FormatPNG || alphaFirst.Width != 64 || alphaFirst.Height != 32 || alphaFirst.CacheHit {
		t.Fatalf("transparent first result = %+v", alphaFirst)
	}
	alphaImage, err := png.Decode(bytes.NewReader(alphaFirst.Data))
	if err != nil {
		t.Fatalf("decode transparent thumbnail: %v", err)
	}
	if alphaImage.Bounds().Dx() != 64 || alphaImage.Bounds().Dy() != 32 {
		t.Fatalf("transparent thumbnail bounds = %v", alphaImage.Bounds())
	}
	if _, _, _, a := alphaImage.At(4, 4).RGBA(); a != 0 {
		t.Fatalf("transparent pixel alpha = %d, want 0", a)
	}
	if _, _, _, a := alphaImage.At(48, 4).RGBA(); a == 0 || a == 0xffff {
		t.Fatalf("semi-transparent pixel alpha = %d, want 0<a<65535", a)
	}
	alphaSecond, err := sess.Thumbnail(ctx, alphaReq)
	if err != nil || alphaSecond.Status != StatusOK || !alphaSecond.CacheHit || !bytes.Equal(alphaSecond.Data, alphaFirst.Data) {
		t.Fatalf("transparent second result = %+v, %v", alphaSecond, err)
	}
	stats, err = sess.CacheStats(ctx)
	if err != nil || !stats.Enabled || !stats.Safe || stats.Entries < 2 {
		t.Fatalf("cache stats after transparent image = %+v, %v", stats, err)
	}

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
	if err != nil || cleared.RemovedEntries < 2 || cleared.RemovedBytes == 0 {
		t.Fatalf("clear cache = %+v, %v", cleared, err)
	}
	afterClear, err := sess.CacheStats(ctx)
	if err != nil || !afterClear.Enabled || !afterClear.Safe || afterClear.Entries != 0 || afterClear.UsedBytes != 0 {
		t.Fatalf("cache stats after clear = %+v, %v", afterClear, err)
	}
	entriesDir := filepath.Join(cache, "linux-file-look", "thumbs", "v1", "entries")
	if leftovers, err := os.ReadDir(entriesDir); err != nil || len(leftovers) != 0 {
		t.Fatalf("cache entries directory after clear: %d leftovers, err=%v", len(leftovers), err)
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
