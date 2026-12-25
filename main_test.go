package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func mustReadFileForTest(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return data
}

func TestAppLogWriterBoundsAndRotates(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "app.log")
	w, err := openAppLog(path, 100)
	if err != nil {
		t.Fatalf("openAppLog: %v", err)
	}
	defer w.Close()

	chunks := [][]byte{
		bytes.Repeat([]byte{'A'}, 40),
		bytes.Repeat([]byte{'B'}, 40),
		bytes.Repeat([]byte{'C'}, 40),
		bytes.Repeat([]byte{'D'}, 40),
		bytes.Repeat([]byte{'E'}, 40),
	}
	for i, chunk := range chunks {
		n, err := w.Write(chunk)
		if err != nil || n != len(chunk) {
			t.Fatalf("Write #%d = (%d,%v), want (%d,nil)", i, n, err, len(chunk))
		}
		info, err := os.Stat(path)
		if err != nil {
			t.Fatalf("stat app.log after write #%d: %v", i, err)
		}
		if info.Size() > 100 {
			t.Fatalf("app.log after write #%d = %d bytes, want <= 100", i, info.Size())
		}
	}

	// A+B filled the first file; C rotated it. C+D filled the second file;
	// E rotated it, replacing the older backup with the most recent one.
	if got, want := mustReadFileForTest(t, path), chunks[4]; !bytes.Equal(got, want) {
		t.Fatalf("app.log = %q, want %q", got, want)
	}
	backup := path + appLogBackupSuffix
	if got, want := mustReadFileForTest(t, backup), append(append([]byte{}, chunks[2]...), chunks[3]...); !bytes.Equal(got, want) {
		t.Fatalf("app.log.1 = %q, want %q", got, want)
	}
	if info, err := os.Stat(backup); err != nil || info.Size() > 100 {
		t.Fatalf("app.log.1 stat = (%v, %v), want <= 100 bytes", info, err)
	}

	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if _, err := w.Write([]byte("after close")); !errors.Is(err, errAppLogClosed) {
		t.Fatalf("Write after Close error = %v, want errAppLogClosed", err)
	}
}

func TestOpenAppLogRotatesOversizedExistingFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "app.log")
	old := bytes.Repeat([]byte("old-entry\n"), 40) // 400 bytes
	if err := os.WriteFile(path, old, 0o600); err != nil {
		t.Fatalf("seed app.log: %v", err)
	}
	w, err := openAppLog(path, 64)
	if err != nil {
		t.Fatalf("openAppLog: %v", err)
	}
	if got := mustReadFileForTest(t, path+appLogBackupSuffix); !bytes.Equal(got, old) {
		t.Fatalf("backup = %q, want previous %d bytes", got, len(old))
	}
	if info, err := os.Stat(path); err != nil || info.Size() != 0 {
		t.Fatalf("fresh app.log stat = (%v, %v), want size 0", info, err)
	}
	if _, err := w.Write([]byte("fresh\n")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if got := mustReadFileForTest(t, path); string(got) != "fresh\n" {
		t.Fatalf("app.log = %q, want %q", got, "fresh\n")
	}
}

func TestOpenAppLogAppendsToSmallExistingFile(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "app.log")
	if err := os.WriteFile(path, []byte("existing\n"), 0o600); err != nil {
		t.Fatalf("seed app.log: %v", err)
	}
	w, err := openAppLog(path, 64)
	if err != nil {
		t.Fatalf("openAppLog: %v", err)
	}
	if _, err := w.Write([]byte("next\n")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if got := mustReadFileForTest(t, path); string(got) != "existing\nnext\n" {
		t.Fatalf("app.log = %q, want appended existing content", got)
	}
	if _, err := os.Stat(path + appLogBackupSuffix); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("small existing file was rotated unexpectedly: %v", err)
	}
}

func TestAppLogWriterOversizedSingleEntryKeepsTail(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "app.log")
	w, err := openAppLog(path, 32)
	if err != nil {
		t.Fatalf("openAppLog: %v", err)
	}
	defer w.Close()

	payload := make([]byte, 100)
	for i := range payload {
		payload[i] = byte('a' + i%26)
	}
	n, err := w.Write(payload)
	if err != nil || n != len(payload) {
		t.Fatalf("Write oversized = (%d,%v), want (%d,nil)", n, err, len(payload))
	}
	tail := payload[len(payload)-32:]
	if got := mustReadFileForTest(t, path); !bytes.Equal(got, tail) {
		t.Fatalf("app.log = %q, want newest 32-byte tail %q", got, tail)
	}

	// The next write rotates the full-size file and starts a fresh one.
	if _, err := w.Write([]byte("new")); err != nil {
		t.Fatalf("Write after full file: %v", err)
	}
	if got := mustReadFileForTest(t, path+appLogBackupSuffix); !bytes.Equal(got, tail) {
		t.Fatalf("backup = %q, want %q", got, tail)
	}
	if got := mustReadFileForTest(t, path); string(got) != "new" {
		t.Fatalf("app.log = %q, want %q", got, "new")
	}
}

func TestAppLogWriterConcurrentWritesStayBounded(t *testing.T) {
	const (
		maxBytes = 1024
		writers  = 8
		lines    = 60
	)
	dir := t.TempDir()
	path := filepath.Join(dir, "app.log")
	w, err := openAppLog(path, maxBytes)
	if err != nil {
		t.Fatalf("openAppLog: %v", err)
	}

	var wg sync.WaitGroup
	errCh := make(chan error, writers*lines)
	for g := 0; g < writers; g++ {
		wg.Add(1)
		go func(g int) {
			defer wg.Done()
			for i := 0; i < lines; i++ {
				line := fmt.Sprintf("worker=%02d line=%03d payload=%s\n", g, i, strings.Repeat("x", 20))
				if _, err := w.Write([]byte(line)); err != nil {
					errCh <- err
				}
			}
		}(g)
	}
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatalf("concurrent Write: %v", err)
	}
	if err := w.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	nonEmpty := 0
	for _, p := range []string{path, path + appLogBackupSuffix} {
		info, err := os.Stat(p)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			t.Fatalf("stat %s: %v", p, err)
		}
		if info.Size() > maxBytes {
			t.Fatalf("%s = %d bytes, want <= %d", p, info.Size(), maxBytes)
		}
		data := mustReadFileForTest(t, p)
		if len(data) == 0 {
			continue
		}
		nonEmpty++
		if data[len(data)-1] != '\n' {
			t.Fatalf("%s ends with a torn line: %q", p, data)
		}
		for i, line := range strings.Split(strings.TrimSuffix(string(data), "\n"), "\n") {
			if !strings.HasPrefix(line, "worker=") || !strings.Contains(line, " payload=") || len(line) != len("worker=00 line=000 payload=")+20 {
				t.Fatalf("%s line %d was torn or interleaved: %q", p, i, line)
			}
		}
	}
	if nonEmpty != 2 {
		t.Fatalf("non-empty log files = %d, want rotated app.log and app.log.1", nonEmpty)
	}
}

func TestNewAppLoggerDegradesGracefully(t *testing.T) {
	oldWriter := log.Writer()
	oldFlags := log.Flags()
	log.SetOutput(io.Discard)
	t.Cleanup(func() {
		log.SetOutput(oldWriter)
		log.SetFlags(oldFlags)
	})

	t.Run("path logs resolution failure falls back to stderr", func(t *testing.T) {
		logger, closer := newAppLogger("", errors.New("PathLogs unavailable"))
		if logger == nil {
			t.Fatal("newAppLogger returned nil logger")
		}
		if closer != nil {
			t.Fatalf("closer = %v, want nil without file logging", closer)
		}
		logger.Printf("still logging after PathLogs failure")
	})

	t.Run("empty log directory falls back to stderr", func(t *testing.T) {
		logger, closer := newAppLogger("", nil)
		if logger == nil || closer != nil {
			t.Fatalf("newAppLogger(directory=\"\") = (%v, %v), want logger and nil closer", logger, closer)
		}
		logger.Printf("still logging without a log directory")
	})

	t.Run("unusable log directory falls back to stderr", func(t *testing.T) {
		dir := t.TempDir()
		blocker := filepath.Join(dir, "not-a-dir")
		if err := os.WriteFile(blocker, []byte("file"), 0o600); err != nil {
			t.Fatalf("seed blocker file: %v", err)
		}
		logger, closer := newAppLogger(filepath.Join(blocker, "logs"), nil)
		if logger == nil {
			t.Fatal("newAppLogger returned nil logger")
		}
		if closer != nil {
			t.Fatalf("closer = %v, want nil when log directory cannot be created", closer)
		}
		logger.Printf("still logging after open failure")
	})

	t.Run("app.log blocked by directory falls back to stderr", func(t *testing.T) {
		dir := t.TempDir()
		if err := os.Mkdir(filepath.Join(dir, "app.log"), 0o700); err != nil {
			t.Fatalf("seed app.log directory: %v", err)
		}
		logger, closer := newAppLogger(dir, nil)
		if logger == nil || closer != nil {
			t.Fatalf("newAppLogger on blocked app.log = (%v, %v), want logger and nil closer", logger, closer)
		}
		logger.Printf("still logging when app.log cannot be opened")
	})

	t.Run("valid log directory writes app.log", func(t *testing.T) {
		dir := t.TempDir()
		logger, closer := newAppLogger(dir, nil)
		if logger == nil || closer == nil {
			t.Fatalf("newAppLogger = (%v, %v), want logger and closer", logger, closer)
		}
		logger.Printf("hello file log")
		if err := closer.Close(); err != nil {
			t.Fatalf("Close: %v", err)
		}
		data := mustReadFileForTest(t, filepath.Join(dir, "app.log"))
		if !strings.Contains(string(data), "hello file log") {
			t.Fatalf("app.log = %q, want it to contain the logged message", data)
		}
	})
}

func TestAsyncLogWriterFlushesOnCloseAndRejectsAfterClose(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "app.log")
	base, err := openAppLog(path, 64<<10)
	if err != nil {
		t.Fatalf("openAppLog: %v", err)
	}
	aw := newAsyncLogWriter(base)
	for i := 0; i < 100; i++ {
		line := fmt.Sprintf("async-line-%03d\n", i)
		n, werr := aw.Write([]byte(line))
		if werr != nil || n != len(line) {
			t.Fatalf("Write %d = (%d, %v), want (%d, nil)", i, n, werr, len(line))
		}
	}
	if err := aw.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}
	if err := aw.Close(); err != nil {
		t.Fatalf("second Close: %v", err)
	}
	if _, err := aw.Write([]byte("late\n")); !errors.Is(err, errAppLogClosed) {
		t.Fatalf("Write after Close = %v, want errAppLogClosed", err)
	}
	data := string(mustReadFileForTest(t, path))
	for i := 0; i < 100; i++ {
		want := fmt.Sprintf("async-line-%03d\n", i)
		if !strings.Contains(data, want) {
			t.Fatalf("flushed log missing %q", want)
		}
	}
}
