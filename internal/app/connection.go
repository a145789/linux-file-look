package app

import (
	"context"
	"errors"
	"fmt"
	"io"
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
	return a.SubmitConnectionForWindow(a.firstBrowserWindowID(), in)
}

// SubmitConnectionForWindow is SubmitConnection with an explicit initiating
// browser window for any first-use host-key confirmation.
func (a *App) SubmitConnectionForWindow(windowID string, in ConnectionInput) (warning string, err error) {
	if a.closed {
		return "", errors.New("应用正在退出")
	}
	if a.Phase.Peek() != PhaseDisconnected {
		return "", errors.New("请先断开当前连接")
	}

	profile, err := normalizeConnectionInput(in)
	if err != nil {
		return "", err
	}

	existing, exists := a.ConnectionByID(profile.ID)
	sameTarget := exists &&
		existing.Host == profile.Host &&
		existing.Port == profile.Port &&
		existing.Username == profile.Username
	if exists {
		if sameTarget && !strings.EqualFold(profile.Username, "root") {
			profile.ThumbnailsEnabled = existing.ThumbnailsEnabled
			profile.ThumbnailsBuildID = existing.ThumbnailsBuildID
		} else {
			// Helper consent is bound to one account on one target. Changing
			// host, port or username, or using root, requires fresh consent.
			profile.ThumbnailsEnabled = false
			profile.ThumbnailsBuildID = ""
		}
	}
	canReuse := exists && existing.RememberSecret
	// A saved credential belongs to the target, authentication method and key
	// path it was stored for. Never send an old host/user's password to a new
	// target, and never feed an old key's passphrase to a new key.
	canReusePassword := canReuse && sameTarget && existing.AuthMethod == config.AuthPassword
	canReusePassphrase := canReuse && existing.AuthMethod == config.AuthKey && existing.KeyPath == profile.KeyPath
	pwKey, ppKey := config.SecretKeys(profile.ID)
	password, passphrase, err := a.resolveSubmittedSecrets(profile, in, pwKey, ppKey, canReusePassword, canReusePassphrase)
	if err != nil {
		return "", err
	}

	// Save the non-sensitive profile first, as specified. The draft is not
	// written until Connect is pressed, and never includes secrets.
	next := a.cfg
	next.Connections = append([]config.Connection(nil), a.cfg.Connections...)
	if idx := profileIndex(next.Connections, profile.ID); idx >= 0 {
		next.Connections[idx] = profile
	} else {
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
	warning = a.syncSubmittedSecrets(profile, in, pwKey, ppKey, password, passphrase, canReusePassword, canReusePassphrase, false)

	creds := sessionCreds{}
	if profile.AuthMethod == config.AuthPassword {
		creds.password = password
	} else {
		creds.passphrase = passphrase
	}
	profileCopy := profile
	if err := a.beginConnectForWindow(profileCopy, creds, "", windowID); err != nil {
		return warning, err
	}
	if warning != "" {
		a.Notify(NoticeWarning, warning, "")
	}
	return warning, nil
}

// SaveConnection validates and persists a connection profile and its optional
// credentials without starting a connection. A password profile saved without
// a typed password keeps an already-saved secret when editing the same target;
// a brand-new password profile with no password still saves its non-secret
// metadata so users can organize connections offline.
func (a *App) SaveConnection(in ConnectionInput) (profile config.Connection, warning string, err error) {
	if a.closed {
		return config.Connection{}, "", errors.New("应用正在退出")
	}
	if a.Phase.Peek() != PhaseDisconnected {
		return config.Connection{}, "", errors.New("请先断开当前连接")
	}
	profile, err = normalizeConnectionInput(in)
	if err != nil {
		return config.Connection{}, "", err
	}
	existing, exists := a.ConnectionByID(profile.ID)
	sameTarget := exists &&
		existing.Host == profile.Host &&
		existing.Port == profile.Port &&
		existing.Username == profile.Username
	if exists {
		if sameTarget && !strings.EqualFold(profile.Username, "root") {
			profile.ThumbnailsEnabled = existing.ThumbnailsEnabled
			profile.ThumbnailsBuildID = existing.ThumbnailsBuildID
		} else {
			profile.ThumbnailsEnabled = false
			profile.ThumbnailsBuildID = ""
		}
	}
	canReuse := exists && existing.RememberSecret
	canReusePassword := canReuse && sameTarget && existing.AuthMethod == config.AuthPassword
	canReusePassphrase := canReuse && existing.AuthMethod == config.AuthKey && existing.KeyPath == profile.KeyPath
	pwKey, ppKey := config.SecretKeys(profile.ID)

	next := a.cfg
	next.Connections = append([]config.Connection(nil), a.cfg.Connections...)
	if idx := profileIndex(next.Connections, profile.ID); idx >= 0 {
		next.Connections[idx] = profile
	} else {
		next.Connections = append(next.Connections, profile)
	}
	if saveErr := config.Save(a.cfgPath, next); saveErr != nil {
		return config.Connection{}, "", fmt.Errorf("无法保存连接资料：%w", saveErr)
	}
	a.cfg = next
	a.publishProfiles()

	password := in.Password
	passphrase := in.KeyPassphrase
	if profile.AuthMethod == config.AuthPassword && password == "" && canReusePassword {
		if value, found, getErr := a.secrets.Get(pwKey); getErr == nil && found {
			password = value
		}
	}
	if profile.AuthMethod == config.AuthKey && passphrase == "" && canReusePassphrase {
		if value, found, getErr := a.secrets.Get(ppKey); getErr == nil && found {
			passphrase = value
		}
	}
	warning = a.syncSubmittedSecrets(profile, in, pwKey, ppKey, password, passphrase, canReusePassword, canReusePassphrase, true)
	if warning != "" {
		a.Notify(NoticeWarning, warning, "")
	}
	a.logf("connection saved conn=%s host=%s port=%d user=%s", profile.ID, profile.Host, profile.Port, profile.Username)
	return profile, warning, nil
}

// ConnectSavedProfileForWindow connects directly to a saved profile using its
// saved credentials (or key file without passphrase). When a required password
// is missing or unreadable it returns needsDialog=true without showing an
// error banner, so the UI can open the edit dialog on that profile.
func (a *App) ConnectSavedProfileForWindow(windowID, profileID string) (needsDialog bool, err error) {
	if a.closed {
		return false, errors.New("应用正在退出")
	}
	if a.Phase.Peek() != PhaseDisconnected {
		return false, errors.New("请先断开当前连接")
	}
	profile, ok := a.ConnectionByID(profileID)
	if !ok {
		return false, errors.New("连接不存在")
	}
	if err := config.ValidateConnection(profile); err != nil {
		return true, nil
	}
	creds, credErr := a.loadAutoConnectCreds(profile)
	if credErr != nil {
		return true, nil
	}
	next := a.cfg
	next.LastConnectionID = profile.ID
	if saveErr := config.Save(a.cfgPath, next); saveErr == nil {
		a.cfg = next
		a.publishProfiles()
	}
	return false, a.beginConnectForWindow(profile, creds, "", windowID)
}

// SwitchConnectionForWindow disconnects any active session and connects to
// profileID. If credentials are missing it leaves the app disconnected and
// returns needsDialog=true so the UI can prompt for them.
func (a *App) SwitchConnectionForWindow(windowID, profileID string) (needsDialog bool, err error) {
	if a.closed {
		return false, errors.New("应用正在退出")
	}
	if _, ok := a.ConnectionByID(profileID); !ok {
		return false, errors.New("连接不存在")
	}
	if a.Phase.Peek() == PhaseConnected {
		a.Disconnect()
	} else if a.Phase.Peek() != PhaseDisconnected {
		return false, errors.New("当前无法切换连接")
	}
	return a.ConnectSavedProfileForWindow(windowID, profileID)
}

func normalizeConnectionInput(in ConnectionInput) (config.Connection, error) {
	in.Host = strings.TrimSpace(in.Host)
	in.Username = strings.TrimSpace(in.Username)
	in.Name = strings.TrimSpace(in.Name)
	in.KeyPath = strings.TrimSpace(in.KeyPath)
	in.StartPath = strings.TrimSpace(in.StartPath)
	in.AuthMethod = strings.ToLower(strings.TrimSpace(in.AuthMethod))
	if in.Host == "" {
		return config.Connection{}, errors.New("请输入主机地址")
	}
	if in.Port == 0 {
		return config.Connection{}, errors.New("请输入端口（1–65535）")
	}
	if in.Username == "" {
		return config.Connection{}, errors.New("请输入用户名")
	}
	if in.AuthMethod != config.AuthPassword && in.AuthMethod != config.AuthKey {
		return config.Connection{}, errors.New("请选择认证方式")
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
			return config.Connection{}, fmt.Errorf("无法生成连接标识：%w", idErr)
		}
		profile.ID = id
	}
	if err := config.ValidateConnection(profile); err != nil {
		return config.Connection{}, err
	}
	return profile, nil
}

func (a *App) resolveSubmittedSecrets(profile config.Connection, in ConnectionInput, pwKey, ppKey string, canReusePassword, canReusePassphrase bool) (password, passphrase string, err error) {
	password = in.Password
	passphrase = in.KeyPassphrase
	if profile.AuthMethod == config.AuthPassword {
		if password == "" && canReusePassword {
			value, found, getErr := a.secrets.Get(pwKey)
			if getErr != nil {
				return "", "", errors.New("无法读取已保存的密码，请重新输入")
			}
			if found {
				password = value
			}
		}
		if password == "" {
			return "", "", errors.New("请输入密码")
		}
		return password, passphrase, nil
	}
	if passphrase == "" && canReusePassphrase {
		value, found, getErr := a.secrets.Get(ppKey)
		if getErr != nil {
			return "", "", errors.New("无法读取已保存的私钥口令，请重新输入（私钥无口令可留空）")
		}
		if found {
			passphrase = value
		}
	}
	return password, passphrase, nil
}

func (a *App) syncSubmittedSecrets(profile config.Connection, in ConnectionInput, pwKey, ppKey, password, passphrase string, canReusePassword, canReusePassphrase, offline bool) string {
	var warning string
	if !in.RememberSecret {
		if delErr := a.secrets.Delete(pwKey); delErr != nil {
			a.logf("secret delete failed: kind=password conn=%s", profile.ID)
		}
		if delErr := a.secrets.Delete(ppKey); delErr != nil {
			a.logf("secret delete failed: kind=key_passphrase conn=%s", profile.ID)
		}
		return ""
	}
	saveWarning := "凭据未保存，本次仍可使用"
	if offline {
		saveWarning = "连接资料已保存，但凭据未能写入系统凭据管理器"
	}
	if profile.AuthMethod == config.AuthPassword {
		if in.Password != "" {
			if setErr := a.secrets.Set(pwKey, password); setErr != nil {
				warning = saveWarning
				a.logf("secret save failed: kind=password conn=%s", profile.ID)
			}
		} else if !canReusePassword {
			if delErr := a.secrets.Delete(pwKey); delErr != nil {
				a.logf("secret cleanup failed: kind=password conn=%s", profile.ID)
			}
		}
		if delErr := a.secrets.Delete(ppKey); delErr != nil {
			a.logf("secret cleanup failed: kind=key_passphrase conn=%s", profile.ID)
		}
		return warning
	}
	reusedPassphrase := canReusePassphrase && in.KeyPassphrase == ""
	if in.KeyPassphrase != "" {
		if setErr := a.secrets.Set(ppKey, passphrase); setErr != nil {
			warning = saveWarning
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
	return warning
}

// DeleteConnection removes a saved profile, its credentials and its Quick
// Access pins. It is only allowed while disconnected.
func (a *App) DeleteConnection(id string) error {
	if a.Phase.Peek() != PhaseDisconnected {
		return errors.New("请先断开连接，再删除连接")
	}
	idx := profileIndex(a.cfg.Connections, id)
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
		a.clearRetryState()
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
	return a.beginConnectForWindow(profile, creds, "", a.firstBrowserWindowID())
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

func (a *App) firstBrowserWindowID() string {
	if a == nil || len(a.windows) == 0 {
		return ""
	}
	return a.windows[0].ID
}

func (a *App) clearRetryState() {
	a.retryProfile = nil
	a.retryCreds = sessionCreds{}
	a.retryResume = ""
	a.RetryAvailable.Set(false)
}

func (a *App) beginConnectForWindow(profile config.Connection, creds sessionCreds, resume, windowID string) error {
	if a.closed {
		return errors.New("应用正在退出")
	}
	a.gen++
	gen := a.gen
	a.teardownSession(false)

	ctx, cancel := context.WithCancel(a.rootCtx)
	a.connCtx = ctx
	a.connCancel = cancel

	active := profile
	a.activeProfile = &active
	a.activeCreds = creds
	a.ActiveProfile.Set(&active)
	a.setQuickAccessProfile(profile.ID)
	a.clearRetryState()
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
		Logger:         a.logger,
	}
	prompt := a.makeHostKeyPromptForWindow(gen, windowID)
	a.background.Add(1)
	go func() {
		defer a.background.Done()
		// Network phase timeouts are enforced by the connector (sftpfs uses
		// cfg.Timeout and pauses its handshake deadline while the first-use
		// host-key prompt is open). Do not put an overall deadline on ctx:
		// the user may need more than a few seconds to verify a fingerprint.
		fs, closer, warning, err := a.connector.Connect(ctx, cfg, prompt)
		if ctx.Err() != nil {
			// The attempt was canceled while the connector was finishing.
			// Close its late result right here instead of posting it to a UI
			// that may already be shut down.
			closeReturnedSession(fs, closer)
			return
		}
		var serverKey ssh.PublicKey
		if reporter, ok := fs.(interface{ ServerKey() ssh.PublicKey }); ok {
			serverKey = reporter.ServerKey()
		}
		a.dispatch(func() {
			if a.closed || gen != a.gen || a.Phase.Peek() != PhaseConnecting {
				closeReturnedSession(fs, closer)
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

func closeReturnedSession(fs remote.FS, closer io.Closer) {
	if closer != nil {
		_ = closer.Close()
		return
	}
	if fs != nil {
		if c, ok := fs.(interface{ Close() error }); ok {
			_ = c.Close()
		}
	}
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

func (a *App) makeHostKeyPromptForWindow(gen uint64, windowID string) sftpfs.HostKeyPrompt {
	return func(ctx context.Context, info sftpfs.HostKeyInfo) (bool, error) {
		decision := make(chan bool, 1)
		req := &HostKeyRequest{
			WindowID:    windowID,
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
				if a.closed {
					return
				}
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
	a.teardownSession(false)
	a.ActiveProfile.Set(nil)
	a.Phase.Set(PhaseDisconnected)
	a.Dropped.Set(false)

	kind := remote.KindOf(err)
	if kind == remote.KindCanceled || kind == remote.KindHostKeyUnknown {
		a.clearRetryState()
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
	return a.ReconnectForWindow(a.firstBrowserWindowID())
}

// ReconnectForWindow is Reconnect with an explicit initiating browser window
// for any first-use host-key confirmation.
func (a *App) ReconnectForWindow(windowID string) error {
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
	return a.beginConnectForWindow(profile, creds, resume, windowID)
}

// Disconnect closes the active connection at the user's request. Pending work
// is canceled and the retry state is cleared.
func (a *App) Disconnect() {
	if a.closed {
		return
	}
	phase := a.Phase.Peek()
	if phase == PhaseDisconnected || phase == PhaseDisconnecting {
		return
	}
	a.gen++
	if phase == PhaseConnected {
		a.Phase.Set(PhaseDisconnecting)
	}
	a.teardownSession(false)
	a.clearRetryState()
	a.ActiveProfile.Set(nil)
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
	a.teardownSession(false)
	a.ActiveProfile.Set(nil)
	a.Phase.Set(PhaseDisconnected)
	a.Dropped.Set(true)

	if keptProfile != nil && keptProfile.ID != "" {
		a.retryProfile = keptProfile
		a.retryCreds = keptCreds
		a.retryResume = resume
		a.RetryAvailable.Set(true)
	} else {
		a.clearRetryState()
	}
	a.Banner.Set(&Banner{Kind: BannerDisconnected, Message: "连接已断开", Action: ActionReconnect})
	a.logf("connection lost at %q: %v", resume, err)
}

// teardownSession is the single cleanup path shared by reconnects, failed
// connections, manual disconnects, transport loss and shutdown. Callers that
// keep running invalidate the generation and publish their next state after
// this returns. Shutdown passes true to use the signal-free variants, closes
// the loopback stream early and closes the main session synchronously before
// waiting for every tracked background worker (including asynchronous session
// closes from earlier disconnects).
func (a *App) teardownSession(shutdown bool) {
	a.invalidatePreviewWork()
	if shutdown {
		if a.rootCancel != nil {
			a.rootCancel()
		}
		if a.stream != nil {
			if err := a.stream.Close(); err != nil {
				a.logf("stream close: %v", err)
			}
		}
	} else if a.stream != nil {
		a.stream.ClearCache()
	}
	if a.connCancel != nil {
		a.connCancel()
		a.connCancel = nil
	}
	a.stopActiveWorkWithSignals(!shutdown)
	a.closeSessionMode(shutdown)
	if !shutdown {
		a.clearDirectoryState()
		a.PendingHostKey.Set(nil)
		a.scheduleMemoryTrim()
	} else {
		for _, w := range a.windows {
			if w.dirCache != nil {
				w.dirCache.Clear()
			}
		}
	}
	a.activeProfile = nil
	a.activeCreds = sessionCreds{}
}

func (a *App) closeSessionMode(syncClose bool) {
	closer := a.sessionCloser
	a.sessionCloser = nil
	a.sessionFS = nil
	if closer == nil {
		return
	}
	closeNow := func() {
		if err := closer.Close(); err != nil {
			a.logf("session close: %v", err)
		}
	}
	if syncClose {
		closeNow()
		return
	}
	a.background.Add(1)
	go func() {
		defer a.background.Done()
		closeNow()
	}()
}

func (a *App) stopActiveWorkWithSignals(writeSignals bool) {
	if a.copyCancel != nil {
		a.copyCancel()
		a.copyCancel = nil
	}
	a.copySeq++
	if writeSignals && a.DragCopy != nil {
		a.DragCopy.Set(nil)
	}
	a.clearDragStageItems()
	for _, w := range a.windows {
		for _, t := range w.Tabs.Peek() {
			t.cancelWork()
		}
	}
	a.cancelAllPreviewWork()
	a.closeAllViewers()
	a.closeAllShells()
	if a.downloadCancel != nil {
		a.downloadCancel()
		a.downloadCancel = nil
	}
	a.downloadID++
	if writeSignals && a.Download != nil {
		a.Download.Set(nil)
	}
	if a.uploadActive != nil {
		if a.uploadActive.cancel != nil {
			a.uploadActive.cancel()
		}
		a.uploadActive = nil
	}
	for _, b := range a.uploadQueue {
		if b != nil && b.cancel != nil {
			b.cancel()
		}
	}
	a.uploadQueue = nil
	if writeSignals {
		if a.UploadPrompt != nil {
			a.UploadPrompt.Set(nil)
		}
		if a.Upload != nil {
			a.Upload.Set(nil)
		}
		a.stopThumbnailRuntime(true, false)
	} else {
		a.shutdownThumbnailRuntime()
	}
	a.sessionKeyBytes = nil
	a.sessionKeyType = ""
}

func (a *App) clearDirectoryState() {
	for _, w := range a.windows {
		if w.dirCache != nil {
			w.dirCache.Clear()
		}
		for _, t := range w.Tabs.Peek() {
			t.resetForDisconnect()
		}
	}
	a.HomePath.Set("")
}
