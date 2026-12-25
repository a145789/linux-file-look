package main

import (
	"context"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"runtime/debug"
	"sync"

	"github.com/egoist/mygo"
	mgo "github.com/egoist/mygo/ui"

	"linux-file-look/internal/app"
	"linux-file-look/internal/buildinfo"
	"linux-file-look/internal/remote"
	"linux-file-look/internal/remote/sftpfs"
	"linux-file-look/internal/thumbhelper"
	"linux-file-look/internal/ui"
)

// mygoSecrets keeps passwords and passphrases in the Windows Credential
// Manager through MyGo. Secret values are never logged or written to config.
type mygoSecrets struct{}

func (mygoSecrets) Get(key string) (string, bool, error) {
	value, err := mygo.Secrets.Get(key)
	if err != nil {
		if errors.Is(err, mygo.ErrSecretNotFound) {
			return "", false, nil
		}
		return "", false, err
	}
	return string(value), true, nil
}

func (mygoSecrets) Set(key, value string) error {
	return mygo.Secrets.Set(key, []byte(value))
}

func (mygoSecrets) Delete(key string) error {
	return mygo.Secrets.Delete(key)
}

// sftpConnector adapts the read-only SFTP client to the app's Connector.
type sftpConnector struct{}

func (sftpConnector) Connect(ctx context.Context, cfg sftpfs.Config, prompt sftpfs.HostKeyPrompt) (remote.FS, io.Closer, string, error) {
	client, err := sftpfs.Dial(ctx, cfg, prompt)
	if err != nil {
		return nil, nil, "", err
	}
	return client, client, client.HostKeyWarning(), nil
}

// mygoUpdater adapts mygo.Updater to the narrow app.UpdateClient boundary.
type mygoUpdater struct{}

func (mygoUpdater) Enabled() bool { return mygo.Updater.Enabled() }

func (mygoUpdater) CurrentVersion() string { return mygo.App.Version() }

func (mygoUpdater) SetPrereleases(on bool) { mygo.Updater.SetPrereleases(on) }

func (mygoUpdater) RolledBack() string { return mygo.Updater.RolledBack() }

func (mygoUpdater) Check(ctx context.Context) (*app.UpdateRelease, error) {
	up, err := mygo.Updater.Check(ctx)
	if err != nil || up == nil {
		return nil, err
	}
	return &app.UpdateRelease{
		Version: up.Version,
		Notes:   up.Notes,
		Date:    up.Date,
		Install: up.Install,
	}, nil
}

func (mygoUpdater) Relaunch() { mygo.App.Relaunch() }

const (
	// appLogMaxBytes bounds app.log. A write that would exceed it rotates the
	// current file to app.log.1 (replacing the previous backup) and starts a
	// fresh app.log; if rotation is not possible the file is truncated.
	appLogMaxBytes     = 5 << 20
	appLogBackupSuffix = ".1"
)

var (
	appLogCloser io.Closer

	errAppLogClosed      = errors.New("app log is closed")
	errAppLogUnavailable = errors.New("app log is unavailable")
)

func initRuntimeMemory() {
	if os.Getenv("GOGC") == "" {
		debug.SetGCPercent(60)
	}
}

func main() {
	initRuntimeMemory()
	log.SetPrefix("[startup] ")
	log.SetFlags(log.LstdFlags | log.Lmicroseconds)
	mygo.App.WhenReady(func() {
		start()
	})
	if err := mygo.App.Run(); err != nil {
		log.Printf("application exited: %v", err)
		closeAppLog()
		os.Exit(1)
	}
	closeAppLog()
}

func closeAppLog() {
	if appLogCloser == nil {
		return
	}
	if err := appLogCloser.Close(); err != nil {
		log.Printf("close app log: %v", err)
	}
	appLogCloser = nil
}

func start() {
	userData, err := mygo.App.Path(mygo.PathUserData)
	if err != nil {
		log.Fatalf("resolve user data directory: %v", err)
	}
	logsDir, logsErr := mygo.App.Path(mygo.PathLogs)
	// File logging is best-effort: an unresolvable log directory or an
	// unwritable app.log must not prevent the browser window from appearing.
	// Either failure degrades to stderr-only logging instead of exiting.
	logger, closer := newAppLogger(logsDir, logsErr)
	appLogCloser = closer
	logger.Printf("starting %s %s", mygo.App.Name(), mygo.App.Version())

	a, err := app.New(app.Options{
		ConfigPath:     filepath.Join(userData, "config.json"),
		KnownHostsPath: filepath.Join(userData, "known_hosts"),
		Secrets:        mygoSecrets{},
		Connector:      sftpConnector{},
		Logger:         logger,
		Thumbnails:       thumbhelper.NewProvider(),
		Updater:          mygoUpdater{},
		BuildInfo:        buildinfo.Resolve(mygo.App.Version()),
		EnableMemoryTrim: true,
	})
	if err != nil {
		logger.Printf("initialize app: %v", err)
		closeAppLog()
		log.Fatalf("initialize app: %v", err)
	}
	mygo.App.OnBeforeQuit(func(*mygo.QuitEvent) {
		a.Shutdown()
	})
	mygo.NewWindow(mygo.WindowOptions{
		Title:     "Linux File Look",
		Width:     1280,
		Height:    800,
		MinWidth:  900,
		MinHeight: 560,
		StateKey:  "main",
		Content:   mgo.View(ui.Root(a)),
	})
	logger.Printf("startup browser window created")
}

// newAppLogger builds the application logger. File logging is best-effort:
// when the log directory could not be resolved or app.log cannot be opened or
// rotated, the reason is reported on the standard logger (stderr) and the
// returned logger keeps writing to stderr with a nil closer.
func newAppLogger(logsDir string, logsErr error) (*log.Logger, io.Closer) {
	var out io.Writer = os.Stderr
	var closer io.Closer
	if logsErr != nil {
		log.Printf("resolve log directory: %v (continuing without file logging)", logsErr)
	} else if logsDir == "" {
		log.Printf("resolve log directory: empty path (continuing without file logging)")
	} else if w, err := openAppLog(filepath.Join(logsDir, "app.log"), appLogMaxBytes); err != nil {
		log.Printf("open app log: %v (continuing without file logging)", err)
	} else {
		aw := newAsyncLogWriter(w)
		out = aw
		closer = aw
	}
	return log.New(out, "", log.LstdFlags|log.Lmicroseconds), closer
}

// appLogWriter appends log lines to a single file while bounding its size.
// When the next write would take the file past maxBytes, the current file is
// closed and renamed to <path>.1 (replacing an older backup) and writes
// continue in a fresh file; if that rename fails, the old file is truncated in
// place. All methods are safe for concurrent use.
type appLogWriter struct {
	mu       sync.Mutex
	path     string
	maxBytes int64
	file     *os.File
	size     int64
	closed   bool
}

// openAppLog opens path for appending and rolls over an already oversized file
// from a previous run before returning the writer.
func openAppLog(path string, maxBytes int64) (*appLogWriter, error) {
	if maxBytes <= 0 {
		maxBytes = appLogMaxBytes
	}
	w := &appLogWriter{path: path, maxBytes: maxBytes}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	w.file = f
	w.size = info.Size()
	if w.size >= w.maxBytes {
		if err := w.rotateLocked(); err != nil {
			return nil, err
		}
	}
	return w, nil
}

// rotateLocked closes the current file, moves it to <path>.1 and opens a fresh
// file. If the old file cannot be moved aside it is truncated instead, so file
// logging stays bounded and the application keeps running.
func (w *appLogWriter) rotateLocked() error {
	if w.file != nil {
		_ = w.file.Close()
		w.file = nil
	}
	w.size = 0
	backup := w.path + appLogBackupSuffix
	_ = os.Remove(backup)
	flags := os.O_CREATE | os.O_APPEND | os.O_WRONLY
	if err := os.Rename(w.path, backup); err != nil {
		flags |= os.O_TRUNC
	}
	f, err := os.OpenFile(w.path, flags, 0o600)
	if err != nil {
		return err
	}
	w.file = f
	return nil
}

// reopenLocked opens the log file after an earlier transient rotation failure
// left w.file nil so logging can resume automatically.
func (w *appLogWriter) reopenLocked() error {
	f, err := os.OpenFile(w.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return err
	}
	w.file = f
	w.size = info.Size()
	return nil
}

// Write appends p as one entry, rotating first when it would exceed the size
// limit. Entries larger than the whole limit keep only their newest tail.
func (w *appLogWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return 0, errAppLogClosed
	}
	if w.file == nil {
		if err := w.reopenLocked(); err != nil {
			return 0, errAppLogUnavailable
		}
	}
	if len(p) == 0 {
		return 0, nil
	}
	originalLen := len(p)
	if w.size >= w.maxBytes || (w.size > 0 && w.size+int64(len(p)) > w.maxBytes) {
		if err := w.rotateLocked(); err != nil {
			return 0, err
		}
	}
	if int64(len(p)) > w.maxBytes {
		p = p[len(p)-int(w.maxBytes):]
	}
	n, err := w.file.Write(p)
	w.size += int64(n)
	if err != nil {
		return n, err
	}
	return originalLen, nil
}

// Close releases the underlying file. It is idempotent; later writes fail.
func (w *appLogWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed {
		return nil
	}
	w.closed = true
	if w.file == nil {
		return nil
	}
	err := w.file.Close()
	w.file = nil
	return err
}

const asyncLogQueueSize = 256

// asyncLogWriter decouples file log writes from the caller (typically the UI
// thread). Entries are copied into a bounded channel and drained by a single
// background goroutine; when the queue is full excess lines are dropped so a
// stalled disk can never stall a frame. Close drains queued lines before
// closing the underlying writer.
type asyncLogWriter struct {
	target io.WriteCloser
	ch     chan []byte
	done   chan struct{}

	mu     sync.Mutex
	closed bool
}

func newAsyncLogWriter(target io.WriteCloser) *asyncLogWriter {
	w := &asyncLogWriter{
		target: target,
		ch:     make(chan []byte, asyncLogQueueSize),
		done:   make(chan struct{}),
	}
	go w.loop()
	return w
}

func (w *asyncLogWriter) loop() {
	defer close(w.done)
	for entry := range w.ch {
		_, _ = w.target.Write(entry)
	}
	_ = w.target.Close()
}

func (w *asyncLogWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return 0, errAppLogClosed
	}
	cp := make([]byte, len(p))
	copy(cp, p)
	select {
	case w.ch <- cp:
	default:
		// Queue full: drop excess log line rather than blocking the UI thread.
	}
	w.mu.Unlock()
	return len(p), nil
}

func (w *asyncLogWriter) Close() error {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return nil
	}
	w.closed = true
	close(w.ch)
	w.mu.Unlock()
	<-w.done
	return nil
}
