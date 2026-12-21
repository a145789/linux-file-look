package app

import (
	"context"
	"errors"
	"fmt"
	"net"
	"path"
	"strconv"
	"strings"

	"golang.org/x/crypto/ssh"

	"linux-file-look/internal/config"
	"linux-file-look/internal/remote"
	"linux-file-look/internal/remote/sftpfs"
)

// ConnectionInput is the editable draft from the connection dialog. Secrets
// live only in this value and in memory during the call; they are never saved
// to config.json.
type ConnectionInput struct {
	ID             string
	Name           string
	Host           string
	Port           int
	Username       string
	AuthMethod     string
	Password       string
	KeyPath        string
	KeyPassphrase  string
	StartPath      string
	RememberSecret bool
}

// SubmitConnection validates the draft, saves the non-secret profile, stores or
// removes credentials as requested, and starts connecting. A non-empty warning
// with a nil error means the connection started but a credential could not be
// saved; the user should be told "凭据未保存，本次仍可使用". That warning is
// also published as a passive Notice for the UI to show.
func (a *App) SubmitConnection(in ConnectionInput) (warning string, err error) {
	if a.closed {
		return "", errors.New("应用正在退出")
	}
	if a.Phase.Peek() != PhaseDisconnected {
		return "", errors.New("请先断开当前连接")
	}

	in.Host = strings.TrimSpace(in.Host)
	in.Username = strings.TrimSpace(in.Username)
	in.Name = strings.TrimSpace(in.Name)
	in.KeyPath = strings.TrimSpace(in.KeyPath)
	in.StartPath = strings.TrimSpace(in.StartPath)
	in.AuthMethod = strings.ToLower(strings.TrimSpace(in.AuthMethod))
	if in.Host == "" {
		return "", errors.New("请输入主机地址")
	}
	if in.Port == 0 {
		return "", errors.New("请输入端口（1–65535）")
	}
	if in.Username == "" {
		return "", errors.New("请输入用户名")
	}
	if in.AuthMethod != config.AuthPassword && in.AuthMethod != config.AuthKey {
		return "", errors.New("请选择认证方式")
	}
	if in.Name == "" {
		in.Name = in.Username + "@" + in.Host
	}

	profile := config.Connection{
		ID:             in.ID,
		Name:           in.Name,
		Host:           in.Host,
		Port:           in.Port,
		Username:       in.Username,
		AuthMethod:     in.AuthMethod,
		KeyPath:        in.KeyPath,
		StartPath:      in.StartPath,
		RememberSecret: in.RememberSecret,
	}
	if profile.ID == "" {
		id, idErr := config.GenerateID()
		if idErr != nil {
			return "", fmt.Errorf("无法生成连接标识：%w", idErr)
		}
		profile.ID = id
	}
	if err := config.ValidateConnection(profile); err != nil {
		return "", err
	}

	existing, exists := a.ConnectionByID(profile.ID)
	if exists {
		profile.ThumbnailsEnabled = existing.ThumbnailsEnabled
		profile.ThumbnailsBuildID = existing.ThumbnailsBuildID
	}
	canReuse := exists && existing.RememberSecret
	// A saved credential belongs to the authentication method and key path it
	// was stored for. Switching to another key must not silently feed the old
	// key's passphrase to the new key.
	canReusePassword := canReuse && existing.AuthMethod == config.AuthPassword
	canReusePassphrase := canReuse && existing.AuthMethod == config.AuthKey && existing.KeyPath == profile.KeyPath
	pwKey, ppKey := config.SecretKeys(profile.ID)
	password := in.Password
	passphrase := in.KeyPassphrase

	if profile.AuthMethod == config.AuthPassword {
		if password == "" && canReusePassword {
			value, found, getErr := a.secrets.Get(pwKey)
			if getErr != nil {
				return "", errors.New("无法读取已保存的密码，请重新输入")
			}
			if found {
				password = value
			}
		}
		if password == "" {
			return "", errors.New("请输入密码")
		}
	} else if passphrase == "" && canReusePassphrase {
		value, found, getErr := a.secrets.Get(ppKey)
		if getErr != nil {
			return "", errors.New("无法读取已保存的私钥口令，请重新输入（私钥无口令可留空）")
		}
		if found {
			passphrase = value
		}
	}

	// Save the non-sensitive profile first, as specified. The draft is not
	// written until Connect is pressed, and never includes secrets.
	next := a.cfg
	next.Connections = append([]config.Connection(nil), a.cfg.Connections...)
	replaced := false
	for i := range next.Connections {
		if next.Connections[i].ID == profile.ID {
			next.Connections[i] = profile
			replaced = true
			break
		}
	}
	if !replaced {
		next.Connections = append(next.Connections, profile)
	}
	next.LastConnectionID = profile.ID
	if saveErr := config.Save(a.cfgPath, next); saveErr != nil {
		return "", fmt.Errorf("无法保存连接资料：%w", saveErr)
	}
	a.cfg = next
	a.publishProfiles()

	// Credentials are managed after the profile is safely on disk. Failures
	// here do not block using the credentials for this connection.
	if in.RememberSecret {
		if profile.AuthMethod == config.AuthPassword {
			if in.Password != "" {
				if setErr := a.secrets.Set(pwKey, password); setErr != nil {
					warning = "凭据未保存，本次仍可使用"
					a.logf("secret save failed: kind=password conn=%s", profile.ID)
				}
			}
			if delErr := a.secrets.Delete(ppKey); delErr != nil {
				a.logf("secret cleanup failed: kind=key_passphrase conn=%s", profile.ID)
			}
		} else {
			reusedPassphrase := canReusePassphrase && in.KeyPassphrase == ""
			if in.KeyPassphrase != "" {
				if setErr := a.secrets.Set(ppKey, passphrase); setErr != nil {
					warning = "凭据未保存，本次仍可使用"
					a.logf("secret save failed: kind=key_passphrase conn=%s", profile.ID)
				}
			} else if !reusedPassphrase {
				if delErr := a.secrets.Delete(ppKey); delErr != nil {
					a.logf("secret cleanup failed: kind=key_passphrase conn=%s", profile.ID)
				}
			}
			if delErr := a.secrets.Delete(pwKey); delErr != nil {
				a.logf("secret cleanup failed: kind=password conn=%s", profile.ID)
			}
		}
	} else {
		if delErr := a.secrets.Delete(pwKey); delErr != nil {
			a.logf("secret delete failed: kind=password conn=%s", profile.ID)
		}
		if delErr := a.secrets.Delete(ppKey); delErr != nil {
			a.logf("secret delete failed: kind=key_passphrase conn=%s", profile.ID)
		}
	}

	creds := sessionCreds{}
	if profile.AuthMethod == config.AuthPassword {
		creds.password = password
	} else {
		creds.passphrase = passphrase
	}
	profileCopy := profile
	if err := a.beginConnect(profileCopy, creds, ""); err != nil {
		return warning, err
	}
	if warning != "" {
		a.Notify(NoticeWarning, warning, "")
	}
	return warning, nil
}

// DeleteConnection removes a saved profile, its credentials and its Quick
// Access pins. It is only allowed while disconnected.
func (a *App) DeleteConnection(id string) error {
	if a.Phase.Peek() != PhaseDisconnected {
		return errors.New("请先断开连接，再删除连接")
	}
	idx := -1
	for i := range a.cfg.Connections {
		if a.cfg.Connections[i].ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		return errors.New("连接不存在")
	}
	next := a.cfg
	next.Connections = append([]config.Connection(nil), a.cfg.Connections[:idx]...)
	next.Connections = append(next.Connections, a.cfg.Connections[idx+1:]...)
	if next.LastConnectionID == id {
		next.LastConnectionID = ""
	}
	if next.DefaultConnectionID == id {
		next.DefaultConnectionID = ""
	}
	if _, pinned := a.cfg.QuickAccess[id]; pinned {
		// Copy the map instead of deleting in place: a failed save below must
		// leave the in-memory pins untouched.
		next.QuickAccess = make(map[string][]string, len(a.cfg.QuickAccess))
		for profileID, paths := range a.cfg.QuickAccess {
			if profileID != id {
				next.QuickAccess[profileID] = paths
			}
		}
	}
	if err := config.Save(a.cfgPath, next); err != nil {
		return fmt.Errorf("无法保存连接资料：%w", err)
	}
	a.cfg = next
	a.publishProfiles()
	if a.quickAccessProfile == id {
		a.setQuickAccessProfile("")
	}
	pwKey, ppKey := config.SecretKeys(id)
	if err := a.secrets.Delete(pwKey); err != nil {
		a.logf("secret delete failed: kind=password conn=%s", id)
	}
	if err := a.secrets.Delete(ppKey); err != nil {
		a.logf("secret delete failed: kind=key_passphrase conn=%s", id)
	}
	if a.retryProfile != nil && a.retryProfile.ID == id {
		a.retryProfile = nil
		a.retryCreds = sessionCreds{}
		a.retryResume = ""
		a.RetryAvailable.Set(false)
		if b := a.Banner.Peek(); b != nil && (b.Action == ActionRetryConnect || b.Action == ActionReconnect) {
			a.Banner.Set(nil)
		}
	}
	a.logf("connection deleted conn=%s", id)
	return nil
}

// DefaultConnection returns the saved connection configured to auto-connect
// when the application starts, if it still exists.
func (a *App) DefaultConnection() (config.Connection, bool) {
	return profileByID(a.cfg.Connections, a.cfg.DefaultConnectionID)
}

// SetDefaultConnection chooses a saved connection for automatic startup, or
// clears the preference when id is empty. It may be changed while connected;
// it only affects the next application start.
func (a *App) SetDefaultConnection(id string) error {
	if a.closed {
		return errors.New("应用正在退出")
	}
	id = strings.TrimSpace(id)
	if id != "" {
		if _, ok := profileByID(a.cfg.Connections, id); !ok {
			return errors.New("连接不存在")
		}
	}
	if a.cfg.DefaultConnectionID == id {
		return nil
	}
	next := a.cfg
	next.DefaultConnectionID = id
	if err := config.Save(a.cfgPath, next); err != nil {
		return fmt.Errorf("无法保存默认连接：%w", err)
	}
	a.cfg = next
	a.publishProfiles()
	if id == "" {
		a.logf("default connection cleared")
	} else {
		a.logf("default connection set conn=%s", id)
	}
	return nil
}

// AutoConnectDefault performs the configured startup auto-connect at most
// once per App. It uses only the saved credential; when a required credential
// is absent it leaves the main session disconnected and shows an actionable
// banner instead of prompting or reading a secret from anywhere else.
func (a *App) AutoConnectDefault() error {
	if a.closed || a.autoConnectAttempted {
		return nil
	}
	a.autoConnectAttempted = true
	if a.Phase.Peek() != PhaseDisconnected {
		return nil
	}
	profile, ok := a.DefaultConnection()
	if !ok {
		return nil
	}
	if err := config.ValidateConnection(profile); err != nil {
		a.autoConnectFailed(profile, err)
		return err
	}
	creds, err := a.loadAutoConnectCreds(profile)
	if err != nil {
		a.autoConnectFailed(profile, err)
		return err
	}
	a.logf("auto-connect default conn=%s host=%s port=%d user=%s", profile.ID, profile.Host, profile.Port, profile.Username)
	return a.beginConnect(profile, creds, "")
}

func (a *App) loadAutoConnectCreds(profile config.Connection) (sessionCreds, error) {
	var creds sessionCreds
	pwKey, ppKey := config.SecretKeys(profile.ID)
	if profile.AuthMethod == config.AuthPassword {
		if !profile.RememberSecret {
			return creds, errors.New("未保存密码，请先手动连接并勾选“记住密码/口令”")
		}
		value, found, err := a.secrets.Get(pwKey)
		if err != nil {
			return creds, errors.New("无法读取已保存的密码，请手动连接")
		}
		if !found || value == "" {
			return creds, errors.New("未找到已保存的密码，请手动连接并勾选“记住密码/口令”后重新保存")
		}
		creds.password = value
		return creds, nil
	}
	if profile.AuthMethod == config.AuthKey && profile.RememberSecret {
		value, found, err := a.secrets.Get(ppKey)
		if err != nil {
			return creds, errors.New("无法读取已保存的私钥口令，请手动连接")
		}
		if found {
			creds.passphrase = value
		}
	}
	return creds, nil
}

func (a *App) autoConnectFailed(profile config.Connection, err error) {
	message := fmt.Sprintf("无法自动连接“%s”：%s", config.DisplayName(profile), err.Error())
	a.Banner.Set(&Banner{Kind: BannerError, Message: message, Action: ActionNone})
	a.logf("auto-connect default failed conn=%s: %v", profile.ID, err)
}

func (a *App) beginConnect(profile config.Connection, creds sessionCreds, resume string) error {
	if a.closed {
		return errors.New("应用正在退出")
	}
	a.gen++
	gen := a.gen
	a.invalidatePreviewWork()
	if a.connCancel != nil {
		a.connCancel()
		a.connCancel = nil
	}
	a.closeSession()
	a.stopActiveWork()
	a.clearDirectoryState()
	a.PendingHostKey.Set(nil)

	ctx, cancel := context.WithCancel(a.rootCtx)
	a.connCtx = ctx
	a.connCancel = cancel

	active := profile
	a.activeProfile = &active
	a.activeCreds = creds
	a.ActiveProfile.Set(&active)
	a.setQuickAccessProfile(profile.ID)
	a.retryProfile = nil
	a.retryCreds = sessionCreds{}
	a.retryResume = ""
	a.RetryAvailable.Set(false)
	a.Dropped.Set(false)
	a.Banner.Set(nil)
	a.Phase.Set(PhaseConnecting)
	a.logf("connecting host=%s port=%d user=%s auth=%s", profile.Host, profile.Port, profile.Username, profile.AuthMethod)

	cfg := sftpfs.Config{
		Host:           profile.Host,
		Port:           profile.Port,
		Username:       profile.Username,
		AuthMethod:     profile.AuthMethod,
		Password:       creds.password,
		KeyPath:        profile.KeyPath,
		KeyPassphrase:  creds.passphrase,
		KnownHostsPath: a.knownHostsPath,
		Timeout:        a.dialTimeout,
	}
	prompt := a.makeHostKeyPrompt(gen)
	a.background.Add(1)
	go func() {
		defer a.background.Done()
		// Network phase timeouts are enforced by the connector (sftpfs uses
		// cfg.Timeout and pauses its handshake deadline while the first-use
		// host-key prompt is open). Do not put an overall deadline on ctx:
		// the user may need more than a few seconds to verify a fingerprint.
		fs, closer, warning, err := a.connector.Connect(ctx, cfg, prompt)
		var serverKey ssh.PublicKey
		if reporter, ok := fs.(interface{ ServerKey() ssh.PublicKey }); ok {
			serverKey = reporter.ServerKey()
		}
		a.dispatch(func() {
			if a.closed || gen != a.gen || a.Phase.Peek() != PhaseConnecting {
				if closer != nil {
					_ = closer.Close()
				} else if c, ok := fs.(interface{ Close() error }); ok && fs != nil {
					_ = c.Close()
				}
				return
			}
			a.PendingHostKey.Set(nil)
			if err != nil {
				if closer != nil {
					_ = closer.Close()
				}
				a.failConnect(gen, err, profile, creds, resume)
				return
			}
			if fs == nil {
				if closer != nil {
					_ = closer.Close()
					closer = nil
				}
				a.failConnect(gen, remote.Wrap(remote.KindOther, "connect", errors.New("no session returned")), profile, creds, resume)
				return
			}
			a.sessionFS = fs
			a.sessionCloser = closer
			if serverKey != nil {
				a.sessionKeyBytes = append([]byte(nil), serverKey.Marshal()...)
				a.sessionKeyType = serverKey.Type()
			} else {
				a.sessionKeyBytes = nil
				a.sessionKeyType = ""
			}
			a.logf("transport connected host=%s port=%d user=%s", profile.Host, profile.Port, profile.Username)
			connCtx := a.connCtx
			a.background.Add(1)
			go func() {
				defer a.background.Done()
				a.resolveInitial(connCtx, gen, fs, profile, creds, resume, warning)
			}()
		})
	}()
	return nil
}

func (a *App) resolveInitial(ctx context.Context, gen uint64, fs remote.FS, profile config.Connection, creds sessionCreds, resume, warning string) {
	home, err := fs.RealPath(ctx, ".")
	if err != nil {
		a.dispatch(func() { a.failConnect(gen, err, profile, creds, resume) })
		return
	}
	if !strings.HasPrefix(home, "/") {
		home = "/" + home
	}
	home = path.Clean(home)

	start := strings.TrimSpace(resume)
	if start == "" {
		start = ResolveStartPath(home, profile.StartPath)
	} else {
		start = path.Clean(start)
	}
	target := start
	resolved, realErr := fs.RealPath(ctx, start)
	if realErr == nil {
		target = path.Clean(resolved)
		if !strings.HasPrefix(target, "/") {
			target = "/" + target
		}
	} else if remote.IsDisconnect(realErr) || remote.IsCanceled(realErr) || errors.Is(realErr, context.DeadlineExceeded) {
		a.dispatch(func() { a.failConnect(gen, realErr, profile, creds, resume) })
		return
	}

	a.dispatch(func() {
		if a.closed || gen != a.gen || a.Phase.Peek() != PhaseConnecting {
			return
		}
		a.Phase.Set(PhaseConnected)
		a.HomePath.Set(home)
		connected := profile
		a.activeProfile = &connected
		a.activeCreds = creds
		a.ActiveProfile.Set(&connected)
		a.setQuickAccessProfile(connected.ID)
		if warning != "" {
			a.Notify(NoticeWarning, warning, "")
		} else {
			a.Banner.Set(nil)
		}
		a.logf("connected host=%s port=%d user=%s start=%q", profile.Host, profile.Port, profile.Username, target)
		for _, w := range append([]*BrowserWindow(nil), a.windows...) {
			for _, t := range append([]*BrowserTab(nil), w.Tabs.Peek()...) {
				t.beginConnected(gen, target)
			}
		}
		a.onSessionConnected(gen, connected)
	})
}

func (a *App) makeHostKeyPrompt(gen uint64) sftpfs.HostKeyPrompt {
	return func(ctx context.Context, info sftpfs.HostKeyInfo) (bool, error) {
		decision := make(chan bool, 1)
		req := &HostKeyRequest{
			Host:        info.Host,
			Port:        info.Port,
			HostPort:    net.JoinHostPort(info.Host, strconv.Itoa(info.Port)),
			Algorithm:   info.Algorithm,
			Fingerprint: info.Fingerprint,
			decision:    decision,
		}
		a.dispatch(func() {
			if a.closed || gen != a.gen || a.Phase.Peek() != PhaseConnecting {
				select {
				case decision <- false:
				default:
				}
				return
			}
			a.PendingHostKey.Set(req)
		})
		select {
		case trusted := <-decision:
			return trusted, nil
		case <-ctx.Done():
			a.dispatch(func() {
				if a.PendingHostKey.Peek() == req {
					a.PendingHostKey.Set(nil)
				}
			})
			return false, ctx.Err()
		}
	}
}

// AnswerHostKey resolves the pending first-use host-key dialog.
func (a *App) AnswerHostKey(trusted bool) {
	req := a.PendingHostKey.Peek()
	if req == nil {
		return
	}
	a.PendingHostKey.Set(nil)
	select {
	case req.decision <- trusted:
	default:
	}
}

func friendlyError(err error) string {
	if err == nil {
		return ""
	}
	if errors.Is(err, context.DeadlineExceeded) || remote.KindOf(err) == remote.KindTimeout {
		return "连接超时，请检查主机地址、端口和网络。"
	}
	return remote.Friendly(err)
}

func (a *App) failConnect(gen uint64, err error, profile config.Connection, creds sessionCreds, resume string) {
	if a.closed || gen != a.gen || a.Phase.Peek() != PhaseConnecting {
		return
	}
	a.gen++
	a.invalidatePreviewWork()
	if a.connCancel != nil {
		a.connCancel()
		a.connCancel = nil
	}
	a.stopActiveWork()
	a.closeSession()
	a.clearDirectoryState()
	a.PendingHostKey.Set(nil)
	a.ActiveProfile.Set(nil)
	a.Phase.Set(PhaseDisconnected)
	a.Dropped.Set(false)
	a.activeProfile = nil
	a.activeCreds = sessionCreds{}

	kind := remote.KindOf(err)
	if kind == remote.KindCanceled || kind == remote.KindHostKeyUnknown {
		a.retryProfile = nil
		a.retryCreds = sessionCreds{}
		a.retryResume = ""
		a.RetryAvailable.Set(false)
		a.Banner.Set(nil)
		a.logf("connect canceled host=%s port=%d user=%s kind=%s", profile.Host, profile.Port, profile.Username, kind)
		return
	}
	failed := profile
	a.retryProfile = &failed
	a.retryCreds = creds
	a.retryResume = resume
	a.RetryAvailable.Set(true)
	a.Banner.Set(&Banner{Kind: BannerError, Message: friendlyError(err), Action: ActionRetryConnect})
	a.logf("connect failed host=%s port=%d user=%s err=%v", profile.Host, profile.Port, profile.Username, err)
}

// Reconnect retries the last connection with the same profile and in-memory
// credentials. After an unexpected disconnect it returns to the directory that
// was active; downloads and video playback are intentionally not restored.
func (a *App) Reconnect() error {
	if a.Phase.Peek() != PhaseDisconnected {
		return errors.New("当前无法重连")
	}
	if a.retryProfile == nil {
		return errors.New("没有可重连的连接")
	}
	profile := *a.retryProfile
	creds := a.retryCreds
	resume := a.retryResume
	if profile.ID == "" {
		return errors.New("没有可重连的连接")
	}
	a.logf("reconnecting host=%s port=%d user=%s resume=%q", profile.Host, profile.Port, profile.Username, resume)
	return a.beginConnect(profile, creds, resume)
}

// Disconnect closes the active connection at the user's request. Pending work
// is canceled and the retry state is cleared.
func (a *App) Disconnect() {
	phase := a.Phase.Peek()
	if phase == PhaseDisconnected || phase == PhaseDisconnecting {
		return
	}
	a.gen++
	a.invalidatePreviewWork()
	if a.connCancel != nil {
		a.connCancel()
		a.connCancel = nil
	}
	a.PendingHostKey.Set(nil)
	if phase == PhaseConnected {
		a.Phase.Set(PhaseDisconnecting)
	}
	a.stopActiveWork()
	a.closeSession()
	a.clearDirectoryState()
	a.activeProfile = nil
	a.activeCreds = sessionCreds{}
	a.retryProfile = nil
	a.retryCreds = sessionCreds{}
	a.retryResume = ""
	a.ActiveProfile.Set(nil)
	a.RetryAvailable.Set(false)
	a.Phase.Set(PhaseDisconnected)
	a.Dropped.Set(false)
	a.Banner.Set(nil)
	a.logf("disconnected by user")
}

// handleTransportError turns a transport failure from any background remote
// operation into the disconnected state. It must run on the UI thread.
func (a *App) handleTransportError(gen uint64, err error) {
	if a.closed || gen != a.gen || a.Phase.Peek() != PhaseConnected {
		return
	}
	resume := ""
	if t := a.primaryTab(); t != nil {
		resume = t.CurrentPath.Peek()
	}
	if resume == "" {
		resume = a.HomePath.Peek()
	}
	var keptProfile *config.Connection
	if a.activeProfile != nil {
		copyProfile := *a.activeProfile
		keptProfile = &copyProfile
	}
	keptCreds := a.activeCreds

	a.gen++ // invalidate every operation of the lost connection
	a.invalidatePreviewWork()
	if a.connCancel != nil {
		a.connCancel()
		a.connCancel = nil
	}
	a.stopActiveWork()
	a.closeSession()
	a.clearDirectoryState()
	a.PendingHostKey.Set(nil)
	a.ActiveProfile.Set(nil)
	a.Phase.Set(PhaseDisconnected)
	a.Dropped.Set(true)
	a.activeProfile = nil
	a.activeCreds = sessionCreds{}

	if keptProfile != nil && keptProfile.ID != "" {
		a.retryProfile = keptProfile
		a.retryCreds = keptCreds
		a.retryResume = resume
		a.RetryAvailable.Set(true)
	} else {
		a.retryProfile = nil
		a.retryCreds = sessionCreds{}
		a.retryResume = ""
		a.RetryAvailable.Set(false)
	}
	a.Banner.Set(&Banner{Kind: BannerDisconnected, Message: "连接已断开", Action: ActionReconnect})
	a.logf("connection lost at %q: %v", resume, err)
}

func (a *App) closeSession() {
	if a.sessionCloser != nil {
		if err := a.sessionCloser.Close(); err != nil {
			a.logf("session close: %v", err)
		}
		a.sessionCloser = nil
	}
	a.sessionFS = nil
}

// stopActiveWork cancels and invalidates every foreground task. It does not
// close the session itself. It must run on the UI thread.
func (a *App) stopActiveWork() {
	for _, w := range a.windows {
		for _, t := range w.Tabs.Peek() {
			t.cancelWork()
		}
	}
	a.cancelAllPreviewWork()
	a.closeAllViewers()
	if a.downloadCancel != nil {
		a.downloadCancel()
		a.downloadCancel = nil
	}
	a.downloadID++
	a.Download.Set(nil)
	if a.uploadActive != nil {
		a.uploadActive.cancel()
		a.uploadActive = nil
	}
	for _, b := range a.uploadQueue {
		b.cancel()
	}
	a.uploadQueue = nil
	if a.UploadPrompt != nil {
		a.UploadPrompt.Set(nil)
	}
	if a.Upload != nil {
		a.Upload.Set(nil)
	}
	a.stopThumbnailRuntime(true, false)
	a.sessionKeyBytes = nil
	a.sessionKeyType = ""
}

func (a *App) clearDirectoryState() {
	for _, w := range a.windows {
		for _, t := range w.Tabs.Peek() {
			t.resetForDisconnect()
		}
	}
	a.HomePath.Set("")
}
