package main

import (
	"context"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"

	"github.com/egoist/mygo"
	mgo "github.com/egoist/mygo/ui"

	"linux-file-look/internal/app"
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

var logFile *os.File

func main() {
	log.SetPrefix("[startup] ")
	log.SetFlags(log.LstdFlags | log.Lmicroseconds)
	mygo.App.WhenReady(func() {
		start()
	})
	if err := mygo.App.Run(); err != nil {
		log.Printf("application exited: %v", err)
		if logFile != nil {
			_ = logFile.Close()
		}
		os.Exit(1)
	}
	if logFile != nil {
		_ = logFile.Close()
	}
}

func start() {
	userData, err := mygo.App.Path(mygo.PathUserData)
	if err != nil {
		log.Fatalf("resolve user data directory: %v", err)
	}
	logsDir, err := mygo.App.Path(mygo.PathLogs)
	if err != nil {
		log.Fatalf("resolve log directory: %v", err)
	}
	logPath := filepath.Join(logsDir, "app.log")
	logFile, err = os.OpenFile(logPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		// File logging is best-effort: a read-only or sandboxed profile must
		// not prevent the browser window from appearing.
		logFile = nil
		log.Printf("open app log: %v (continuing without file logging)", err)
	}
	var logOut io.Writer = os.Stderr
	if logFile != nil {
		logOut = logFile
	}
	logger := log.New(logOut, "", log.LstdFlags|log.Lmicroseconds)
	logger.Printf("starting %s %s", mygo.App.Name(), mygo.App.Version())

	a, err := app.New(app.Options{
		ConfigPath:     filepath.Join(userData, "config.json"),
		KnownHostsPath: filepath.Join(userData, "known_hosts"),
		Secrets:        mygoSecrets{},
		Connector:      sftpConnector{},
		Logger:         logger,
		Thumbnails:     thumbhelper.NewProvider(),
	})
	if err != nil {
		logger.Printf("initialize app: %v", err)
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
