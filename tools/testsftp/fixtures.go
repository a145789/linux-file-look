package main

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"math/rand"
	"os"
	"path/filepath"
	"strings"
	"time"
)

var fixtureTime = time.Date(2026, 1, 15, 9, 30, 0, 0, time.UTC)

func writeFixture(root, virtualPath string, data []byte) (string, error) {
	phys := filepath.Join(root, filepath.FromSlash(strings.TrimPrefix(virtualPath, "/")))
	if err := os.MkdirAll(filepath.Dir(phys), 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(phys, data, 0o644); err != nil {
		return "", err
	}
	_ = os.Chtimes(phys, fixtureTime, fixtureTime)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:]), nil
}

func makeWelcomeLog() []byte {
	var b strings.Builder
	b.WriteString("欢迎使用 Linux File Look 只读预览夹具\n")
	b.WriteString("这是一份包含中文、空格与多行内容的 UTF-8 日志文件。\n")
	b.WriteString("文件名和内容都包含中文；编码为 UTF-8（无 BOM）。\n\n")
	for i := 1; i <= 28; i++ {
		fmt.Fprintf(&b, "2026-01-15 09:%02d:%02d INFO  第 %02d 行：只读 SFTP 会话运行正常，欢迎预览。\n", i%60, (i*7)%60, i)
	}
	b.WriteString("结束：看到这些中文说明 SFTP ReadAt 文本读取正常。\n")
	return []byte(b.String())
}

func makeNotes() []byte {
	var b strings.Builder
	b.WriteString("Linux File Look 验收笔记\n")
	b.WriteString("==========================\n\n")
	b.WriteString("1. 这是一个多行 UTF-8 文本文件，用于测试文本预览与滚动。\n")
	b.WriteString("2. Tab 字符\t在下一处停靠；中英文混排：SFTP 是只读的。\n")
	b.WriteString("3. 下面是一条超过 150 列的长行，用于测试横向滚动：\n")
	b.WriteString("LONG-LINE-200: " + strings.Repeat("0123456789", 19) + "\n")
	b.WriteString("4. 另一条含中文的长行：" + strings.Repeat("远程只读文件预览", 24) + "\n")
	b.WriteString("5. 最后一行：END-OF-NOTES。\n")
	return []byte(b.String())
}

func makeBigLog() []byte {
	var b strings.Builder
	b.WriteString("# Linux File Look 大文本夹具：本文件大于 300 KiB，用于触发截断提示。\n")
	for i := 0; b.Len() < 400*1024; i++ {
		fmt.Fprintf(&b, "2026-01-15T10:%02d:%02d.%03dZ INFO worker-%02d 处理第 %06d 条记录：只读文本预览截断测试，payload=abcdefghijklmnopqrstuvwxyz-0123456789\n",
			(i/60)%60, i%60, (i*13)%1000, i%8, i)
	}
	return []byte(b.String())
}

func makeRandomBytes(n int, seed int64) []byte {
	r := rand.New(rand.NewSource(seed))
	data := make([]byte, n)
	for i := range data {
		data[i] = byte(r.Intn(256))
	}
	return data
}

func makePhotoPNG() ([]byte, error) {
	const w, h = 64, 48
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			var c color.RGBA
			switch {
			case x < w/2 && y < h/2:
				c = color.RGBA{220, 48, 48, 255} // red quadrant
			case x >= w/2 && y >= h/2:
				c = color.RGBA{245, 200, 32, 255} // yellow quadrant
			case x >= w/2 && y < h/2:
				c = color.RGBA{24, 112, 178, 255} // blue quadrant
			default:
				c = color.RGBA{28, 150, 110, 255} // green quadrant
			}
			if x == w/2 || y == h/2 {
				c = color.RGBA{250, 250, 250, 255}
			}
			if x >= 26 && x <= 37 && y >= 18 && y <= 29 {
				c = color.RGBA{20, 20, 28, 255}
			}
			img.SetRGBA(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func makeArchiveZip() ([]byte, error) {
	var buf bytes.Buffer
	zw := zip.NewWriter(&buf)
	hdr := &zip.FileHeader{Name: "readme.txt", Method: zip.Deflate}
	hdr.Modified = fixtureTime
	w, err := zw.CreateHeader(hdr)
	if err != nil {
		return nil, err
	}
	if _, err := io.WriteString(w, "Linux File Look archive fixture\n只读预览测试归档文件\n"); err != nil {
		return nil, err
	}
	if err := zw.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func copyFile(src, dst string) (int64, string, error) {
	in, err := os.Open(src)
	if err != nil {
		return 0, "", err
	}
	defer in.Close()
	info, err := in.Stat()
	if err != nil {
		return 0, "", err
	}
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return 0, "", err
	}
	out, err := os.Create(dst)
	if err != nil {
		return 0, "", err
	}
	h := sha256.New()
	n, copyErr := io.Copy(io.MultiWriter(out, h), in)
	closeErr := out.Close()
	if copyErr != nil {
		return n, "", copyErr
	}
	if closeErr != nil {
		return n, "", closeErr
	}
	if n != info.Size() {
		return n, "", fmt.Errorf("short copy: wrote %d of %d bytes", n, info.Size())
	}
	_ = os.Chtimes(dst, info.ModTime(), info.ModTime())
	return n, hex.EncodeToString(h.Sum(nil)), nil
}

func fileSHA256(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", n, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}

func attemptSymlink(linkPath string, target string) error {
	if existing, err := os.Lstat(linkPath); err == nil {
		if existing.Mode()&os.ModeSymlink == 0 {
			return fmt.Errorf("refusing to replace non-symlink %s", linkPath)
		}
		if err := os.Remove(linkPath); err != nil {
			return err
		}
	}
	if err := os.Symlink(target, linkPath); err != nil {
		return err
	}
	info, err := os.Lstat(linkPath)
	if err != nil {
		return err
	}
	if info.Mode()&os.ModeSymlink == 0 {
		return fmt.Errorf("%s was created but is not reported as a symlink", linkPath)
	}
	return nil
}

func initFixtures(root string) error {
	absRoot, err := filepath.Abs(root)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(absRoot, 0o755); err != nil {
		return err
	}

	dirs := []string{
		"/home/viewer",
		"/home/viewer/media",
		"/home/viewer/中文 文件夹",
		"/docs",
		"/docs/sub",
		"/var/log",
	}
	for _, d := range dirs {
		phys := filepath.Join(absRoot, filepath.FromSlash(strings.TrimPrefix(d, "/")))
		if err := os.MkdirAll(phys, 0o755); err != nil {
			return err
		}
	}

	photo, err := makePhotoPNG()
	if err != nil {
		return fmt.Errorf("encode photo.png: %w", err)
	}
	archive, err := makeArchiveZip()
	if err != nil {
		return fmt.Errorf("encode archive.zip: %w", err)
	}
	binaryDat := makeRandomBytes(2048, 20260115)
	binaryDat[0], binaryDat[1], binaryDat[2], binaryDat[3] = 0x00, 0xFF, 0x00, 0x7F
	binaryDat[512] = 0x00
	dataBin := makeRandomBytes(1024, 20260116)
	copy(dataBin[0:8], []byte{'B', 'I', 'N', 0x00, 0x01, 0x02, 0xFF, 0xFE})

	var bashrc strings.Builder
	bashrc.WriteString("# ~/.bashrc — Linux File Look hidden-file fixture\n")
	bashrc.WriteString("export EDITOR=vim\n")
	bashrc.WriteString("alias ll='ls -alF'\n")
	bashrc.WriteString("alias ..='cd ..'\n")
	bashrc.WriteString("export LANG=zh_CN.UTF-8\n")

	var appLog strings.Builder
	for i := 1; i <= 12; i++ {
		fmt.Fprintf(&appLog, "2026-01-15T08:%02d:00Z INFO app 示例日志第 %02d 行：运行正常。\n", i*4, i)
	}

	files := []struct {
		path string
		data []byte
	}{
		{"/home/viewer/欢迎 日志.log", makeWelcomeLog()},
		{"/home/viewer/notes.txt", makeNotes()},
		{"/home/viewer/big.log", makeBigLog()},
		{"/home/viewer/empty.txt", []byte{}},
		{"/home/viewer/binary.dat", binaryDat},
		{"/home/viewer/data.bin", dataBin},
		{"/home/viewer/photo.png", photo},
		{"/home/viewer/broken.jpg", append([]byte{0xFF, 0xD8, 0xFF, 0xE0, 0x00, 0x10, 'J', 'F', 'I', 'F', 0x00, 0x01, 0x01, 0x00, 0x00, 0x01, 0x00, 0x01, 0x00, 0x00}, []byte("deliberately broken JPEG fixture: no frame, no EOI\x00\xff")...)},
		{"/home/viewer/.hidden.txt", []byte("这是一个隐藏文本文件（.hidden.txt）。\n打开“显示隐藏文件”后应当出现。\n")},
		{"/home/viewer/.bashrc", []byte(bashrc.String())},
		{"/home/viewer/archive.zip", archive},
		{"/home/viewer/中文 文件夹/说明.txt", []byte("中文文件夹与空格文件名夹具\n\n路径：/home/viewer/中文 文件夹/说明.txt\n内容为 UTF-8 文本。\n")},
		{"/docs/README.txt", []byte("Linux File Look /docs fixture\n根导航与目录跳转目标。\n")},
		{"/docs/sub/note.txt", []byte("This is /docs/sub/note.txt.\n用于验证多级目录浏览。\n")},
		{"/var/log/app.log", []byte(appLog.String())},
	}
	for _, f := range files {
		if _, err := writeFixture(absRoot, f.path, f.data); err != nil {
			return fmt.Errorf("write %s: %w", f.path, err)
		}
	}

	// Reset directory timestamps best-effort for deterministic listings.
	for i := len(dirs) - 1; i >= 0; i-- {
		phys := filepath.Join(absRoot, filepath.FromSlash(strings.TrimPrefix(dirs[i], "/")))
		_ = os.Chtimes(phys, fixtureTime, fixtureTime)
	}

	// Media: copy the pre-existing H.264/AAC sample without ever modifying the
	// source. If it is absent, leave /home/viewer/media empty and report it.
	mediaSrc := filepath.Join(tempBase(), "lfl-e2e", "media", "flower.mp4")
	mediaDst := filepath.Join(absRoot, "home", "viewer", "media", "flower.mp4")
	mediaStatus := "skipped: source media/flower.mp4 not found"
	if srcAbs, err := filepath.Abs(mediaSrc); err == nil {
		if dstAbs, err2 := filepath.Abs(mediaDst); err2 == nil && strings.EqualFold(srcAbs, dstAbs) {
			return fmt.Errorf("media source and destination are the same file: %s", srcAbs)
		}
	}
	if info, err := os.Stat(mediaSrc); err == nil && !info.IsDir() {
		beforeHash, beforeSize, err := fileSHA256(mediaSrc)
		if err != nil {
			return fmt.Errorf("hash media source: %w", err)
		}
		n, copiedHash, err := copyFile(mediaSrc, mediaDst)
		if err != nil {
			return fmt.Errorf("copy flower.mp4: %w", err)
		}
		afterHash, afterSize, err := fileSHA256(mediaSrc)
		if err != nil {
			return fmt.Errorf("re-hash media source: %w", err)
		}
		if beforeHash != afterHash || beforeSize != afterSize {
			return fmt.Errorf("media source changed while copying")
		}
		if n != beforeSize || copiedHash != beforeHash {
			return fmt.Errorf("flower.mp4 copy verification failed: size=%d hash=%s", n, copiedHash)
		}
		mediaStatus = fmt.Sprintf("copied flower.mp4 (%d bytes, sha256=%s; source unchanged)", n, copiedHash)
	} else if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("stat media source: %w", err)
	}

	// Symlinks: best-effort because Windows may deny symlink creation. Relative
	// targets are stored so the tree stays relocatable and do not embed drive
	// letters; the SFTP handler translates them back to virtual POSIX paths.
	viewerDir := filepath.Join(absRoot, "home", "viewer")
	type linkSpec struct {
		name   string
		target string // absolute physical target used to compute relative target
	}
	links := []linkSpec{
		{"link-to-docs", filepath.Join(absRoot, "docs")},
		{"link-to-notes.txt", filepath.Join(viewerDir, "notes.txt")},
		{"broken-link", filepath.Join(viewerDir, "missing-target-for-broken-link")},
	}
	var createdLinks, skippedLinks []string
	symlinkDisabled := false
	for _, spec := range links {
		linkPath := filepath.Join(viewerDir, spec.name)
		relTarget, err := filepath.Rel(viewerDir, spec.target)
		if err != nil {
			return fmt.Errorf("compute symlink target for %s: %w", spec.name, err)
		}
		if symlinkDisabled {
			skippedLinks = append(skippedLinks, spec.name)
			continue
		}
		if err := attemptSymlink(linkPath, relTarget); err != nil {
			symlinkDisabled = true
			skippedLinks = append(skippedLinks, spec.name)
			fmt.Fprintf(os.Stderr, "testsftp: symlink %s skipped: %v\n", spec.name, err)
			continue
		}
		createdLinks = append(createdLinks, spec.name)
	}

	fmt.Printf("testsftp: fixtures initialized under %s\n", absRoot)
	fmt.Printf("testsftp: home=/home/viewer files=%d dirs=%d\n", len(files), len(dirs))
	fmt.Printf("testsftp: media: %s\n", mediaStatus)
	if len(createdLinks) > 0 {
		fmt.Printf("testsftp: symlinks created: %s\n", strings.Join(createdLinks, ", "))
	}
	if len(skippedLinks) > 0 {
		fmt.Printf("testsftp: symlinks skipped: %s\n", strings.Join(skippedLinks, ", "))
	}
	return nil
}
