//go:build windows

package app

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"linux-file-look/internal/remote"
)

var procGetShortPathNameW = syscall.NewLazyDLL("kernel32.dll").NewProc("GetShortPathNameW")

func windowsShortPath(t *testing.T, p string) (string, bool) {
	t.Helper()
	in, err := syscall.UTF16FromString(p)
	if err != nil {
		return "", false
	}
	const size = 32768
	buf := make([]uint16, size)
	n, _, _ := procGetShortPathNameW.Call(
		uintptr(unsafe.Pointer(&in[0])),
		uintptr(unsafe.Pointer(&buf[0])),
		uintptr(len(buf)),
	)
	if n == 0 || n >= size {
		return "", false
	}
	return syscall.UTF16ToString(buf[:n]), true
}

func TestIsStagedDragPathMatchesWindows83ShortNames(t *testing.T) {
	home := "/home/tester"
	mod := time.Date(2026, 12, 2, 14, 0, 0, 0, time.UTC)
	filePath := home + "/long-staged-name-for-short-path-check.txt"
	data := []byte("short path alias")
	fsys := newFakeFS(home)
	fsys.setFile(filePath, data)
	fsys.setDir(home, fileEntry(filePath, data, mod))
	env := newTestEnv(t, fsys)
	a := env.app
	env.connectOK()

	var staged []DragOutFile
	done := 0
	_, err, pending := a.EnsureDragOut([]remote.Entry{fileEntry(filePath, data, mod)}, func(f []DragOutFile, e error) {
		staged = f
		done++
	})
	if err != nil || !pending {
		t.Fatalf("EnsureDragOut = err %v pending %v", err, pending)
	}
	env.pumpUntil("staged file for 8.3 path check", func() bool { return done == 1 })
	local := staged[0].LocalPath
	short, ok := windowsShortPath(t, local)
	if !ok {
		t.Fatalf("GetShortPathNameW(%q) failed", local)
	}
	if strings.EqualFold(short, local) {
		t.Skip("volume did not expose an 8.3 short path for the staged file")
	}
	if !a.IsStagedDragPath(short) {
		t.Errorf("IsStagedDragPath(8.3 short path %q) = false, want true", short)
	}
	if !a.IsStagedDragPath(strings.ToUpper(short)) {
		t.Errorf("IsStagedDragPath(uppercase 8.3 path %q) = false, want true", strings.ToUpper(short))
	}

	a.dragStage.mu.Lock()
	root := a.dragStage.root
	a.dragStage.mu.Unlock()
	shortRoot, ok := windowsShortPath(t, root)
	if !ok {
		t.Fatalf("GetShortPathNameW(root %q) failed", root)
	}
	viaShortRoot := filepath.Join(shortRoot, filepath.Base(filepath.Dir(local)), filepath.Base(local))
	if !a.IsStagedDragPath(viaShortRoot) {
		t.Errorf("IsStagedDragPath(short root variant %q) = false, want true", viaShortRoot)
	}
	if _, err := os.Stat(local); err != nil {
		t.Fatalf("staged file unexpectedly missing: %v", err)
	}
}
