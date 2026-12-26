package ui

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/egoist/mygo"
	s "github.com/egoist/mygo/style"
	mgo "github.com/egoist/mygo/ui"

	"linux-file-look/internal/app"
	"linux-file-look/internal/config"
)

// connInputStyle gives dialog fields the slightly taller, calmer look of the
// rest of the Explorer-inspired interface.
var connInputStyle = s.Of(
	s.Height(34), s.MinHeight(34), s.Padding(0, 10), s.Radius(6),
	s.Background(colInputBg), s.BorderColor(colDivider),
)

var connDangerButtonStyle = s.Of(
	s.Height(30), s.Padding(0, 12), s.Radius(6), s.BorderWidth(0),
	s.Background(s.Palette.Danger), s.TextColor(colDangerOn),
	s.Hover(s.Background(colDangerHover)), s.Pressed(s.Background(colDangerPressed)),
)

const (
	connPortErrorText     = "端口必须是 1–65535 的数字"
	connNeedDisconnectMsg = "请先断开连接"
)

// connectionUI owns the local, unsaved draft of the connection manager and the
// first-use host-key confirmation dialog. Open is the public handle the shell
// uses to show the manager; everything else is private to the dialogs.
//
// Draft signals are created once, in the root view, and never written to the
// app's config or secret store directly. Only SubmitConnection and
// DeleteConnection persist anything.
type connectionUI struct {
	a        *app.App
	ctx      *mgo.Context
	windowID string

	// Open shows the connection manager dialog.
	Open *mgo.Signal[bool]

	// pendingProfile is a saved connection asked for by the sidebar (or a
	// caller of openProfile). The Open watch loads it once instead of
	// resetting to the last-used profile.
	pendingProfile *config.Connection
	// draftSeq increments whenever the draft is replaced. Async dialogs
	// capture it so a late result cannot overwrite a newer draft.
	draftSeq    uint64
	browsingKey bool

	// Connection form draft. Sensitive values live only in these signals
	// while the dialog is open and are cleared when it closes.
	editingID       *mgo.Signal[string]
	name            *mgo.Signal[string]
	host            *mgo.Signal[string]
	port            *mgo.Signal[string]
	username        *mgo.Signal[string]
	auth            *mgo.Signal[string]
	password        *mgo.Signal[string]
	keyPath         *mgo.Signal[string]
	keyPassphrase   *mgo.Signal[string]
	startPath       *mgo.Signal[string]
	remember        *mgo.Signal[bool]
	savedPassword   *mgo.Signal[bool]
	savedPassphrase *mgo.Signal[bool]
	savedKeyPath    *mgo.Signal[string]
	formError       *mgo.Signal[string]
	confirmDelete   *mgo.Signal[bool]

	// Host-key confirmation. a.PendingHostKey is mirrored into hostReq and
	// hostOpen so that dismissing the dialog (Escape, a click outside, or
	// Cancel) is observable and can answer the waiting dial goroutine.
	hostOpen *mgo.Signal[bool]
	hostReq  *mgo.Signal[*app.HostKeyRequest]

	// Switch-host confirmation dialog when clicking another saved profile
	// while connected.
	switchOpen   *mgo.Signal[bool]
	switchTarget *mgo.Signal[*config.Connection]

	// Guard dialog when disconnecting or closing the last browser window
	// while transfers or interactive shells are active.
	busyOpen    *mgo.Signal[bool]
	busySummary *mgo.Signal[string]
	busyTitle   *mgo.Signal[string]
	busyConfirm *mgo.Signal[string]
	busyAction  func()
}

// newConnectionUI creates the connection dialog state. It must be called
// inside the root view: it reads the window's context and registers the watch
// that resets the draft each time the manager opens.
func newConnectionUI(a *app.App, windowID string) *connectionUI {
	c := &connectionUI{
		a:               a,
		ctx:             mgo.Current(),
		windowID:        windowID,
		Open:            mgo.NewSignal(false),
		editingID:       mgo.NewSignal(""),
		name:            mgo.NewSignal(""),
		host:            mgo.NewSignal(""),
		port:            mgo.NewSignal(strconv.Itoa(config.DefaultPort)),
		username:        mgo.NewSignal(""),
		auth:            mgo.NewSignal(config.AuthPassword),
		password:        mgo.NewSignal(""),
		keyPath:         mgo.NewSignal(""),
		keyPassphrase:   mgo.NewSignal(""),
		startPath:       mgo.NewSignal(""),
		remember:        mgo.NewSignal(true),
		savedPassword:   mgo.NewSignal(false),
		savedPassphrase: mgo.NewSignal(false),
		savedKeyPath:    mgo.NewSignal(""),
		formError:       mgo.NewSignal(""),
		confirmDelete:   mgo.NewSignal(false),
		hostOpen:        mgo.NewSignal(false),
		hostReq:         mgo.NewSignal[*app.HostKeyRequest](nil),
		switchOpen:      mgo.NewSignal(false),
		switchTarget:    mgo.NewSignal[*config.Connection](nil),
		busyOpen:        mgo.NewSignal(false),
		busySummary:     mgo.NewSignal(""),
		busyTitle:       mgo.NewSignal(""),
		busyConfirm:     mgo.NewSignal(""),
	}
	mgo.Watch(c.Open.Get, func(open, prev bool) {
		switch {
		case open && !prev:
			// A saved connection picked from the sidebar opens with its own
			// draft; otherwise start from the last used saved connection, or
			// from a blank draft. Never auto-connect.
			pending := c.pendingProfile
			c.pendingProfile = nil
			if pending != nil {
				c.loadProfile(*pending)
			} else {
				c.resetToInitial()
			}
		case !open && prev:
			// Closing by Escape, a click outside, Cancel, or a successful
			// submit discards typed secrets and transient feedback.
			c.clearTransientDraft()
		}
	})
	return c
}

// openProfile opens the connection manager on a saved connection's draft. It
// is the sidebar's entry point; the dialog's own list keeps calling
// loadProfile directly. While a connection is active the request is refused
// with the same hint the dialog shows, never silently.
func (c *connectionUI) openProfile(profile config.Connection) {
	if c == nil {
		return
	}
	if c.a.Phase.Peek() != app.PhaseDisconnected {
		c.formError.Set(connNeedDisconnectMsg)
		return
	}
	if c.Open.Peek() {
		c.pendingProfile = nil
		c.loadProfile(profile)
		return
	}
	pending := profile
	c.pendingProfile = &pending
	c.Open.Set(true)
}

// connectOrOpenProfile connects directly to a saved profile using its saved
// credentials when disconnected; if credentials are missing it opens the
// dialog on that profile. When connected to a different profile it opens the
// switch-host confirmation dialog.
func (c *connectionUI) connectOrOpenProfile(profile config.Connection) {
	if c == nil {
		return
	}
	phase := c.a.Phase.Peek()
	if phase == app.PhaseConnecting || phase == app.PhaseDisconnecting {
		return
	}
	if phase == app.PhaseConnected {
		if ap := c.a.ActiveProfile.Peek(); ap != nil && ap.ID == profile.ID {
			return
		}
		target := profile
		c.switchTarget.Set(&target)
		c.switchOpen.Set(true)
		return
	}
	needsDialog, err := c.a.ConnectSavedProfileForWindow(c.windowID, profile.ID)
	if err != nil {
		c.a.Notify(app.NoticeWarning, "无法连接", err.Error())
		return
	}
	if needsDialog {
		c.openProfile(profile)
	}
}

func (c *connectionUI) requestDisconnect() {
	if c == nil {
		return
	}
	summary := c.a.ActiveBusySummary()
	if summary == "" {
		c.a.Disconnect()
		return
	}
	c.busyTitle.Set("确定断开连接？")
	c.busySummary.Set(summary)
	c.busyConfirm.Set("仍要断开")
	c.busyAction = func() { c.a.Disconnect() }
	c.busyOpen.Set(true)
}

func (c *connectionUI) requestCloseWindow(onConfirm func()) {
	if c == nil {
		return
	}
	summary := c.a.ActiveBusySummary()
	if summary == "" {
		if onConfirm != nil {
			onConfirm()
		}
		return
	}
	c.busyTitle.Set("确定关闭窗口？")
	c.busySummary.Set(summary)
	c.busyConfirm.Set("仍要关闭")
	c.busyAction = onConfirm
	c.busyOpen.Set(true)
}

func (c *connectionUI) confirmSwitch() {
	target := c.switchTarget.Peek()
	c.switchOpen.Set(false)
	c.switchTarget.Set(nil)
	if target == nil {
		return
	}
	needsDialog, err := c.a.SwitchConnectionForWindow(c.windowID, target.ID)
	if err != nil {
		c.a.Notify(app.NoticeWarning, "无法切换连接", err.Error())
		return
	}
	if needsDialog {
		c.openProfile(*target)
	}
}

// reconnect retries the last connection from this window so any host-key
// confirmation belongs to it.
func (c *connectionUI) reconnect() error {
	if c == nil {
		return nil
	}
	return c.a.ReconnectForWindow(c.windowID)
}

// close releases this window's pending dialogs when the browser window goes
// away. Only a host-key request that belongs to this window and is still
// pending is declined; another window's request is left untouched.
func (c *connectionUI) close() {
	if c == nil {
		return
	}
	c.browsingKey = false
	c.draftSeq++
	c.pendingProfile = nil
	if req := c.hostReq.Peek(); req != nil && req.WindowID == c.windowID && c.a.PendingHostKey.Peek() == req {
		c.a.AnswerHostKey(false)
	}
	c.hostReq.Set(nil)
	c.hostOpen.Set(false)
	c.busyAction = nil
	c.busyOpen.Set(false)
	c.switchOpen.Set(false)
	c.switchTarget.Set(nil)
	c.clearTransientDraft()
	if c.Open.Peek() {
		c.Open.Set(false)
	}
}

// Dialogs registers the connection manager dialog and the first-use host-key
// confirmation dialog. It must be called once from the root view.
func (c *connectionUI) Dialogs() {
	mgo.Watch(func() *app.HostKeyRequest { return c.a.PendingHostKey.Get() }, func(req, _ *app.HostKeyRequest) {
		if req != nil && req.WindowID == c.windowID {
			c.hostReq.Set(req)
			c.hostOpen.Set(true)
			return
		}
		c.hostOpen.Set(false)
		if req == nil {
			c.hostReq.Set(nil)
		}
	})
	mgo.Watch(c.hostOpen.Get, func(open, prev bool) {
		if open || !prev {
			return
		}
		// The dialog closed by Escape or a click outside: MyGo sets
		// hostOpen to false without touching a.PendingHostKey. Reject the
		// request so the dial goroutine never waits forever—but only when the
		// pending request is this window's own.
		if req := c.hostReq.Peek(); req != nil && req.WindowID == c.windowID && c.a.PendingHostKey.Peek() == req {
			c.a.AnswerHostKey(false)
		}
		c.hostReq.Set(nil)
	})
	mgo.Watch(c.busyOpen.Get, func(open, prev bool) {
		if !open && prev {
			c.busyAction = nil
		}
	})
	mgo.Dialog(c.Open, c.connectionDialog)
	mgo.Dialog(c.hostOpen, c.hostKeyDialog)
	mgo.Dialog(c.switchOpen, c.switchHostDialog)
	mgo.Dialog(c.busyOpen, c.busyGuardDialog)
}

func (c *connectionUI) busyGuardDialog(panel mgo.Element) {
	panel.Label("操作确认")
	panel.Style(s.Width(440), s.MaxWidth(s.Percent(92)), styleDialogPanel)
	mgo.Column().Style(s.Width(s.Fill), s.Gap(0), s.Background(s.Palette.Surface)).Children(func() {
		mgo.Column().Style(s.Width(s.Fill), s.Padding(18, 20, 14, 20), s.Gap(8)).Children(func() {
			mgo.Text(c.busyTitle.Get).Style(s.FontSize(16), s.FontWeight(s.Semibold))
			mgo.Text(func() string {
				return "当前仍有：" + c.busySummary.Get() + "。继续将中断上述任务或关闭终端窗口。"
			}).Style(s.FontSize(13), s.TextColor(s.Palette.TextMuted), s.LineHeight(1.45))
		})
		mgo.Row().Style(
			s.Width(s.Fill), s.Padding(12, 20, 16, 20), s.Gap(8), s.Justify(s.End),
			s.Background(colCardBg), s.BorderWidth(1, 0, 0, 0), s.BorderColor(colDivider),
		).Children(func() {
			compactSecondaryButton("取消", func() {
				c.busyOpen.Set(false)
				c.busyAction = nil
			}).Style(s.Padding(0, 16))
			mgo.PrimaryButton(c.busyConfirm.Get).OnClick(func() {
				fn := c.busyAction
				c.busyAction = nil
				c.busyOpen.Set(false)
				if fn != nil {
					fn()
				}
			}).Style(s.Height(30), s.Padding(0, 16), s.NoWrap(true))
		})
	})
}

func (c *connectionUI) switchHostDialog(panel mgo.Element) {
	panel.Label("切换主机")
	panel.Style(s.Width(440), s.MaxWidth(s.Percent(92)), styleDialogPanel)
	mgo.DynamicOn(func() *config.Connection { return c.switchTarget.Get() }, func(target *config.Connection) {
		if target == nil {
			return
		}
		name := config.DisplayName(*target)
		mgo.Column().Style(s.Width(s.Fill), s.Gap(0), s.Background(s.Palette.Surface)).Children(func() {
			mgo.Column().Style(s.Width(s.Fill), s.Padding(18, 20, 14, 20), s.Gap(8)).Children(func() {
				mgo.Textf("切换到连接“%s”？", name).Style(s.FontSize(16), s.FontWeight(s.Semibold))
				mgo.Text("将断开当前连接，并关闭已打开的预览与远程 Shell 窗口。").Style(
					s.FontSize(13), s.TextColor(s.Palette.TextMuted), s.LineHeight(1.45),
				)
				mgo.DynamicOn(func() string {
					if c.a == nil {
						return ""
					}
					_ = c.a.Upload.Get()
					_ = c.a.Download.Get()
					_ = c.a.DragCopy.Get()
					return c.a.ActiveBusySummary()
				}, func(summary string) {
					if summary == "" {
						return
					}
					mgo.Row().Style(
						s.Width(s.Fill), s.Padding(8, 10), s.Gap(8), s.Align(s.Start),
						s.Background(colBannerWarnBg), s.BorderWidth(1), s.BorderColor(colDivider), s.Radius(6),
					).Children(func() {
						mgo.Icon(icoAlertTriangle).Style(s.FontSize(14), s.TextColor(s.Palette.Warning), s.NoShrink(true))
						mgo.Text("当前仍有："+summary+"，切换将中断上述任务或关闭终端窗口。").Style(
							s.FontSize(12.5), s.TextColor(s.Palette.Warning), s.LineHeight(1.4), s.Grow(1), s.MinWidth(0),
						)
					})
				})
			})
			mgo.Row().Style(
				s.Width(s.Fill), s.Padding(12, 20, 16, 20), s.Gap(8), s.Justify(s.End),
				s.Background(colCardBg), s.BorderWidth(1, 0, 0, 0), s.BorderColor(colDivider),
			).Children(func() {
				compactSecondaryButton("取消", func() {
					c.switchOpen.Set(false)
					c.switchTarget.Set(nil)
				}).Style(s.Padding(0, 16))
				mgo.PrimaryButton("断开并切换").OnClick(c.confirmSwitch).
					Style(s.Height(30), s.Padding(0, 16), s.NoWrap(true))
			})
		})
	})
}

// resetToInitial loads the last used saved connection if it still exists,
// otherwise a blank new-connection draft.
func (c *connectionUI) resetToInitial() {
	if profile, ok := c.a.InitialConnection(); ok {
		c.loadProfile(profile)
		return
	}
	c.loadEmpty()
}

// loadEmpty resets every draft field to a new-connection default.
func (c *connectionUI) loadEmpty() {
	c.draftSeq++
	c.editingID.Set("")
	c.name.Set("")
	c.host.Set("")
	c.port.Set(strconv.Itoa(config.DefaultPort))
	c.username.Set("")
	c.auth.Set(config.AuthPassword)
	c.password.Set("")
	c.keyPath.Set("")
	c.keyPassphrase.Set("")
	c.startPath.Set("")
	c.remember.Set(true)
	c.savedPassword.Set(false)
	c.savedPassphrase.Set(false)
	c.savedKeyPath.Set("")
	c.formError.Set("")
	c.confirmDelete.Set(false)
}

// loadProfile fills the draft from a saved profile. Secret inputs are always
// cleared; placeholders report whether a saved credential can be reused.
func (c *connectionUI) loadProfile(profile config.Connection) {
	c.draftSeq++
	c.editingID.Set(profile.ID)
	c.name.Set(profile.Name)
	c.host.Set(profile.Host)
	c.port.Set(strconv.Itoa(profile.Port))
	c.username.Set(profile.Username)
	if profile.AuthMethod == config.AuthKey {
		c.auth.Set(config.AuthKey)
	} else {
		c.auth.Set(config.AuthPassword)
	}
	c.password.Set("")
	c.keyPath.Set(profile.KeyPath)
	c.keyPassphrase.Set("")
	c.startPath.Set(profile.StartPath)
	c.remember.Set(profile.RememberSecret)
	saved := c.a.HasSavedSecret(profile)
	c.savedPassword.Set(saved.Password)
	c.savedPassphrase.Set(saved.Passphrase)
	c.savedKeyPath.Set(profile.KeyPath)
	c.formError.Set("")
	c.confirmDelete.Set(false)
}

// clearTransientDraft drops typed secrets and transient feedback when the
// dialog closes. Non-sensitive draft fields are reset on the next open.
func (c *connectionUI) clearTransientDraft() {
	c.password.Set("")
	c.keyPassphrase.Set("")
	c.savedPassword.Set(false)
	c.savedPassphrase.Set(false)
	c.savedKeyPath.Set("")
	c.formError.Set("")
	c.confirmDelete.Set(false)
}

// connParsePort parses the port text field. The app applies the same range in
// config.ValidateConnection, but doing it here keeps a bad port as a local,
// inline error before anything is saved.
func connParsePort(text string) (int, error) {
	port, err := strconv.Atoi(strings.TrimSpace(text))
	if err != nil || port < 1 || port > 65535 {
		return 0, errors.New(connPortErrorText)
	}
	return port, nil
}

// submit validates the visible draft and hands it to the app. The app is the
// only place that writes config.json and the secret store.
func (c *connectionUI) submit() {
	if c.a.Phase.Peek() != app.PhaseDisconnected {
		c.formError.Set(connNeedDisconnectMsg)
		return
	}
	port, err := connParsePort(c.port.Peek())
	if err != nil {
		c.formError.Set(err.Error())
		return
	}
	input := app.ConnectionInput{
		ID:             c.editingID.Peek(),
		Name:           c.name.Peek(),
		Host:           c.host.Peek(),
		Port:           port,
		Username:       c.username.Peek(),
		AuthMethod:     c.auth.Peek(),
		Password:       c.password.Peek(),
		KeyPath:        c.keyPath.Peek(),
		KeyPassphrase:  c.keyPassphrase.Peek(),
		StartPath:      c.startPath.Peek(),
		RememberSecret: c.remember.Peek(),
	}
	_, err = c.a.SubmitConnectionForWindow(c.windowID, input)
	if err != nil {
		// Keep the dialog open with the draft intact so the user can fix it.
		c.formError.Set(err.Error())
		return
	}
	c.formError.Set("")
	c.Open.Set(false)
}

// saveOnly persists the connection profile without starting a connection.
func (c *connectionUI) saveOnly() {
	if c.a.Phase.Peek() != app.PhaseDisconnected {
		c.formError.Set(connNeedDisconnectMsg)
		return
	}
	port, err := connParsePort(c.port.Peek())
	if err != nil {
		c.formError.Set(err.Error())
		return
	}
	input := app.ConnectionInput{
		ID:             c.editingID.Peek(),
		Name:           c.name.Peek(),
		Host:           c.host.Peek(),
		Port:           port,
		Username:       c.username.Peek(),
		AuthMethod:     c.auth.Peek(),
		Password:       c.password.Peek(),
		KeyPath:        c.keyPath.Peek(),
		KeyPassphrase:  c.keyPassphrase.Peek(),
		StartPath:      c.startPath.Peek(),
		RememberSecret: c.remember.Peek(),
	}
	saved, warning, err := c.a.SaveConnection(input)
	if err != nil {
		c.formError.Set(err.Error())
		return
	}
	c.editingID.Set(saved.ID)
	c.password.Set("")
	c.keyPassphrase.Set("")
	creds := c.a.HasSavedSecret(saved)
	c.savedPassword.Set(creds.Password)
	c.savedPassphrase.Set(creds.Passphrase)
	c.savedKeyPath.Set(saved.KeyPath)
	c.formError.Set("")
	if warning == "" {
		c.a.Notify(app.NoticeSuccess, "已保存连接资料", "")
	}
}

// requestDelete shows the inline confirmation; nothing is removed yet.
func (c *connectionUI) requestDelete() {
	if c.editingID.Peek() == "" {
		return
	}
	if c.a.Phase.Peek() != app.PhaseDisconnected {
		c.formError.Set(connNeedDisconnectMsg)
		return
	}
	c.formError.Set("")
	c.confirmDelete.Set(true)
}

// deleteEditing removes the confirmed saved connection through the app, then
// reloads the default draft. Only the app touches config and secrets.
func (c *connectionUI) deleteEditing() {
	id := c.editingID.Peek()
	if id == "" {
		c.confirmDelete.Set(false)
		return
	}
	if err := c.a.DeleteConnection(id); err != nil {
		c.formError.Set(err.Error())
		return
	}
	c.formError.Set("")
	c.confirmDelete.Set(false)
	c.resetToInitial()
}

// deleteConfirmMessage names the saved connection being deleted.
func (c *connectionUI) deleteConfirmMessage() string {
	name := ""
	if id := c.editingID.Get(); id != "" {
		if profile, ok := c.a.ConnectionByID(id); ok {
			name = config.DisplayName(profile)
		}
	}
	if name == "" {
		name = strings.TrimSpace(c.name.Get())
		if name == "" {
			name = strings.TrimSpace(c.username.Get()) + "@" + strings.TrimSpace(c.host.Get())
		}
	}
	return fmt.Sprintf("删除连接“%s”及其已保存凭据？", name)
}

// openKeyFileDialog is the native file picker used by browseKeyFile. Tests
// replace it to drive the async path deterministically.
var openKeyFileDialog = func(opts mygo.OpenDialogOptions) ([]string, error) {
	return mygo.Dialog.Open(opts)
}

// browseKeyFile opens the system file picker off the UI thread and posts the
// chosen path back to the main thread. Canceling leaves the field unchanged.
// Only one picker is open at a time, and a result for a draft that was
// replaced while the picker was open is dropped.
func (c *connectionUI) browseKeyFile() {
	if c == nil || c.browsingKey {
		return
	}
	c.browsingKey = true
	seq := c.draftSeq
	ctx := c.ctx
	win := mygo.CurrentWindow()
	go func() {
		paths, err := openKeyFileDialog(mygo.OpenDialogOptions{
			Parent: win,
			Title:  "选择私钥文件",
		})
		ctx.Post(func() {
			c.browsingKey = false
			if !c.Open.Peek() || seq != c.draftSeq {
				return
			}
			if err != nil {
				c.formError.Set("无法打开文件选择对话框：" + err.Error())
				return
			}
			if len(paths) == 0 || strings.TrimSpace(paths[0]) == "" {
				return
			}
			c.keyPath.Set(paths[0])
			c.formError.Set("")
		})
	}()
}
