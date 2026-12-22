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

// reconnect retries the last connection from this window so any host-key
// confirmation belongs to it.
func (c *connectionUI) reconnect() error {
	if c == nil {
		return nil
	}
	return c.a.ReconnectForWindow(c.windowID)
}

// answerHostKey answers only the pending request this window is showing. A
// request that was already cleared or replaced is never answered by a stale
// dialog.
func (c *connectionUI) answerHostKey(trusted bool) {
	req := c.hostReq.Peek()
	if req == nil || req.WindowID != c.windowID || c.a.PendingHostKey.Peek() != req {
		c.hostOpen.Set(false)
		c.hostReq.Set(nil)
		return
	}
	c.a.AnswerHostKey(trusted)
	c.hostReq.Set(nil)
	c.hostOpen.Set(false)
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
	if c.Open.Peek() {
		c.Open.Set(false)
	}
}

// Dialogs registers the connection manager dialog and the first-use host-key
// confirmation dialog. It must be called once from the root view.
func (c *connectionUI) Dialogs() {
	mgo.Watch(func() *app.HostKeyRequest { return c.a.PendingHostKey.Get() }, func(req, prev *app.HostKeyRequest) {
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
	mgo.Dialog(c.Open, c.connectionDialog)
	mgo.Dialog(c.hostOpen, c.hostKeyDialog)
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

// connectionDialog is the content of the connection manager modal.
func (c *connectionUI) connectionDialog(panel mgo.Element) {
	panel.Label("连接管理")
	panel.Style(
		s.Width(860), s.MaxWidth(s.Percent(94)),
		s.Height(576), s.MaxHeight(s.Percent(94)),
		s.Padding(0), s.Gap(0), s.Radius(12), s.Overflow(s.Clip),
		s.Background(s.Palette.Surface), s.BorderWidth(1), s.BorderColor(colDivider),
	)
	mgo.Column().Style(s.Width(s.Fill), s.Height(s.Fill), s.Gap(0), s.Background(s.Palette.Surface)).Children(func() {
		// Dialog title band.
		mgo.Row().Style(
			s.Width(s.Fill), s.NoShrink(true), s.Padding(14, 20), s.Gap(12), s.Align(s.Center),
			s.Background(s.Palette.Surface),
			s.BorderWidth(0, 0, 1, 0), s.BorderColor(colDivider),
		).Children(func() {
			mgo.Box().Style(
				s.Width(38), s.Height(38), s.Radius(9), s.Background(colAccentSoft),
				s.Align(s.Center), s.Justify(s.Center), s.NoShrink(true),
			).Children(func() {
				mgo.Icon(icoServer).Style(s.FontSize(20), s.TextColor(s.Palette.Accent), s.NoShrink(true))
			})
			mgo.Column().Style(s.Grow(1), s.MinWidth(0), s.Gap(1)).Children(func() {
				mgo.Text("连接管理").Style(s.FontSize(18), s.FontWeight(s.Semibold), s.SingleLine(true))
				mgo.Text("管理 SSH / SFTP 连接 · 仅只读访问").Style(
					s.FontSize(12), s.TextColor(s.Palette.TextMuted), s.SingleLine(true),
				)
			})
			ghostIconButton(icoClose, "关闭连接管理", "关闭", nil, func() { c.Open.Set(false) }).
				Style(s.Width(30), s.Height(30))
		})

		mgo.Row().Style(
			s.Grow(1), s.MinHeight(0), s.Align(s.Stretch), s.Gap(0),
		).Children(func() {
			c.savedListPane()
			c.formPane()
		})
	})
}

// savedListPane is the left column: saved profiles and the "新建连接" button.
func (c *connectionUI) savedListPane() {
	mgo.Column().Style(
		s.Width(236), s.NoShrink(true), s.Gap(8), s.MinHeight(0),
		s.Padding(14, 12), s.Background(colNavPane),
		s.BorderWidth(0, 1, 0, 0), s.BorderColor(colDivider),
	).Children(func() {
		mgo.Text("已保存的连接").Style(
			s.FontSize(12), s.FontWeight(s.Semibold), s.TextColor(s.Palette.TextMuted),
			s.Padding(2, 4, 0, 4),
		)
		mgo.Button("").Label("新建连接").Tooltip("新建空白连接").OnClick(c.loadEmpty).Style(
			s.Width(s.Fill), s.Height(34), s.Padding(0, 10), s.Gap(7), s.Shrink(0),
			s.Align(s.Center), s.Justify(s.Center), s.Radius(8),
			s.BorderWidth(1), s.BorderColor(colDivider), s.Background(s.Palette.Surface),
			s.Hover(s.Background(colNavHover)), s.Pressed(s.Background(colNavPressed)),
		).Children(func() {
			mgo.Icon(icoPlus).Style(s.FontSize(15), s.NoShrink(true))
			mgo.Text("新建连接").Style(s.NoWrap(true), s.FontWeight(s.Medium))
		})
		mgo.ScrollView().Style(s.Grow(1), s.MinHeight(0), s.Width(s.Fill), s.MarginTop(2)).Children(func() {
			mgo.Column().Style(s.Width(s.Fill), s.Gap(2)).Children(func() {
				mgo.Show(func() bool { return len(c.a.Profiles.Get()) == 0 }, func() {
					mgo.Text("暂无已保存的连接").Style(
						s.FontSize(12), s.TextColor(s.Palette.TextMuted), s.Padding(6, 8),
					)
				})
				mgo.For(c.a.Profiles, func(p config.Connection) string { return p.ID }, func(p config.Connection) {
					c.savedRow(p)
				})
			})
		})
	})
}

// savedRow is one clickable saved connection in the list.
func (c *connectionUI) savedRow(profile config.Connection) {
	title := config.DisplayName(profile)
	summary := fmt.Sprintf("%s@%s:%d", profile.Username, profile.Host, profile.Port)
	selected := func() bool { return c.editingID.Get() == profile.ID }
	mgo.Button("").
		Label("选择连接 "+title).
		Tooltip(summary).
		OnClick(func() { c.loadProfile(profile) }).
		Style(
			s.Width(s.Fill), s.Padding(7, 9), s.Gap(10), s.Shrink(0),
			s.Align(s.Center), s.Justify(s.Start), s.Radius(8), s.BorderWidth(0),
			s.Background(s.Transparent), s.Hover(s.Background(colNavHover)), s.Pressed(s.Background(colNavPressed)),
			s.Dynamic(func() s.Attr {
				if selected() {
					return s.Of(
						s.Background(colAccentSoft), s.TextColor(s.Palette.Accent),
						s.Hover(s.Background(colAccentSoftHover)), s.Pressed(s.Background(colAccentSoftPress)),
					)
				}
				return s.Attr{}
			}),
		).
		Children(func() {
			mgo.Icon(icoServer).Style(
				s.FontSize(18), s.NoShrink(true), s.TextColor(func() s.Color {
					if selected() {
						return s.Palette.Accent
					}
					return s.Palette.TextMuted
				}),
			)
			mgo.Column().Style(s.Gap(2), s.Grow(1), s.MinWidth(0), s.Align(s.Start)).Children(func() {
				mgo.Text(title).Style(
					s.FontWeight(s.Medium), s.SingleLine(true), s.Width(s.Fill), s.NoWrap(true), s.Ellipsis("…"),
				)
				mgo.Text(summary).Style(
					s.FontSize(12), s.TextColor(s.Palette.TextMuted),
					s.SingleLine(true), s.Width(s.Fill), s.NoWrap(true), s.Ellipsis("…"),
				)
			})
		})
}

// formPane is the right column: a scrollable form above a fixed footer so the
// error text and the main buttons stay reachable at 900×560.
func (c *connectionUI) formPane() {
	mgo.Column().Style(
		s.Grow(1), s.MinWidth(0), s.MinHeight(0), s.Gap(0), s.Background(s.Palette.Surface),
	).Children(func() {
		mgo.Text("连接资料").Style(
			s.FontSize(12), s.FontWeight(s.Semibold), s.TextColor(s.Palette.TextMuted),
			s.Padding(14, 18, 4, 18),
		)
		mgo.ScrollView().Style(s.Grow(1), s.MinHeight(0), s.Width(s.Fill)).Children(func() {
			mgo.Column().Style(s.Gap(8), s.Width(s.Fill), s.Padding(4, 18, 10, 18)).Children(func() {
				c.formFields()
			})
		})
		c.formFooter()
	})
}

// formFields are the editable draft controls. Each control is labelled both
// visibly and for assistive technology.
func (c *connectionUI) formFields() {
	mgo.Field("名称", func() {
		mgo.TextInput(c.name).Label("名称").
			Placeholder("可选，留空为 user@host").
			Style(connInputStyle, s.Width(s.Fill))
	})
	mgo.Row().Style(s.Width(s.Fill), s.Gap(12), s.Align(s.Start)).Children(func() {
		mgo.Box().Style(s.Grow(1), s.MinWidth(0)).Children(func() {
			mgo.Field("主机", func() {
				mgo.TextInput(c.host).Label("主机").
					Placeholder("例如 192.168.1.10 或 host.example.com").
					Style(connInputStyle, s.Width(s.Fill))
			})
		})
		mgo.Box().Style(s.Width(112), s.Shrink(0)).Children(func() {
			mgo.Field("端口", func() {
				mgo.TextInput(c.port).Label("端口").
					Placeholder("22").
					Style(connInputStyle, s.Width(s.Fill))
			})
		})
	})
	mgo.Field("用户名", func() {
		mgo.TextInput(c.username).Label("用户名").
			Placeholder("例如 root").
			Style(connInputStyle, s.Width(s.Fill))
	})
	mgo.Field("认证方式", func() {
		mgo.RadioGroup(func() {
			mgo.Radio(c.auth, config.AuthPassword, "密码")
			mgo.Radio(c.auth, config.AuthKey, "私钥文件")
		}).Style(s.Direction(s.Horizontal), s.Gap(16))
	})
	mgo.Show(func() bool { return c.auth.Get() == config.AuthPassword }, func() {
		mgo.Field("密码", func() {
			mgo.TextInput(c.password).Password(true).Label("密码").
				Placeholder(func() string {
					if c.savedPassword.Get() {
						return "已保存，留空沿用"
					}
					return "请输入密码"
				}).
				Style(connInputStyle, s.Width(s.Fill))
		})
	})
	mgo.Show(func() bool { return c.auth.Get() == config.AuthKey }, func() {
		mgo.Field("私钥文件", func() {
			mgo.Row().Style(s.Gap(8), s.Width(s.Fill), s.Align(s.Center)).Children(func() {
				mgo.TextInput(c.keyPath).Label("私钥文件").
					Placeholder("可填私钥文件路径，或点击“浏览…”选择").
					Style(connInputStyle, s.Grow(1), s.MinWidth(0))
				mgo.Button("浏览…").Tooltip("选择私钥文件").OnClick(c.browseKeyFile).
					Style(s.Height(34), s.Padding(0, 12), s.Radius(8), s.BorderColor(colDivider),
						s.Background(colInputBg), s.Hover(s.Background(colNavHover)), s.Pressed(s.Background(colNavPressed)))
			})
		})
		mgo.Field("私钥口令（可选）", func() {
			mgo.TextInput(c.keyPassphrase).Password(true).Label("私钥口令（可选）").
				Placeholder(func() string {
					if c.savedPassphrase.Get() && strings.TrimSpace(c.keyPath.Get()) == strings.TrimSpace(c.savedKeyPath.Get()) {
						return "已保存，留空沿用"
					}
					return "私钥无口令时留空"
				}).
				Style(connInputStyle, s.Width(s.Fill))
		})
	})
	mgo.Field("起始目录", func() {
		mgo.TextInput(c.startPath).Label("起始目录").
			Placeholder("留空使用家目录；可填绝对路径或相对家目录").
			Style(connInputStyle, s.Width(s.Fill))
	})
	mgo.Checkbox(c.remember, "记住密码/口令").Tooltip("不勾选则只在本次运行的内存里使用，不保存到系统凭据管理器")
}

// formFooter shows inline feedback and the action buttons. It stays outside
// the scroll view so errors and "连接/取消/删除连接" are always visible.
func (c *connectionUI) formFooter() {
	mgo.Column().Style(
		s.Width(s.Fill), s.NoShrink(true), s.Padding(11, 18, 13, 18), s.Gap(8),
		s.Background(s.Palette.Surface), s.BorderWidth(1, 0, 0, 0), s.BorderColor(colDivider),
	).Children(func() {
		mgo.Show(func() bool { return c.formError.Get() != "" }, func() {
			mgo.Row().Role(mgo.RoleAlert).Style(s.Width(s.Fill), s.Gap(6), s.Align(s.Start)).Children(func() {
				mgo.Icon(icoAlertCircle).Style(s.FontSize(14), s.TextColor(s.Palette.Danger), s.NoShrink(true))
				mgo.Text(func() string { return c.formError.Get() }).
					Style(s.TextColor(s.Palette.Danger), s.FontSize(12), s.LineHeight(1.4), s.Grow(1), s.MinWidth(0))
			})
		})
		mgo.Show(func() bool { return c.a.Phase.Get() != app.PhaseDisconnected }, func() {
			mgo.Row().Style(s.Width(s.Fill), s.Gap(6), s.Align(s.Center)).Children(func() {
				mgo.Icon(icoInfo).Style(s.FontSize(14), s.TextColor(s.Palette.Warning), s.NoShrink(true))
				mgo.Text(connNeedDisconnectMsg).Style(s.TextColor(s.Palette.Warning), s.FontSize(12))
			})
		})
		mgo.Show(c.confirmDelete, func() {
			mgo.Column().Style(
				s.Gap(9), s.Width(s.Fill), s.Padding(10, 12),
				s.Background(colDangerSoft), s.BorderWidth(1), s.BorderColor(colDangerBorder), s.Radius(8),
			).Children(func() {
				mgo.Row().Style(s.Width(s.Fill), s.Gap(8), s.Align(s.Start)).Children(func() {
					mgo.Icon(icoAlertTriangle).Style(s.FontSize(16), s.TextColor(s.Palette.Danger), s.NoShrink(true))
					mgo.Text(c.deleteConfirmMessage).Style(s.FontSize(12.5), s.LineHeight(1.4), s.Grow(1), s.MinWidth(0))
				})
				mgo.Row().Style(s.Gap(8), s.Align(s.Center)).Children(func() {
					mgo.Button("确认删除").Disabled(c.phaseBlocksChanges).OnClick(c.deleteEditing).
						Style(connDangerButtonStyle, s.FontWeight(s.Medium))
					compactSecondaryButton("取消", func() { c.confirmDelete.Set(false) }).
						Style(s.Height(30), s.Padding(0, 12))
				})
			})
		})
		mgo.Row().Style(s.Gap(8), s.Width(s.Fill), s.Align(s.Center)).Children(func() {
			mgo.Show(func() bool { return c.editingID.Get() != "" }, func() {
				mgo.Button("").Label("删除连接").Tooltip("删除当前连接及其已保存凭据").
					Disabled(c.phaseBlocksChanges).OnClick(c.requestDelete).Style(
					s.Height(34), s.Padding(0, 10), s.Gap(6), s.Shrink(0), s.Align(s.Center), s.Justify(s.Center),
					s.Radius(8), s.BorderWidth(0), s.Background(s.Transparent), s.TextColor(s.Palette.Danger),
					s.Hover(s.Background(colDangerSoft)), s.Pressed(s.Background(colDangerSoftPress)),
				).Children(func() {
					mgo.Icon(icoTrash).Style(s.FontSize(15), s.NoShrink(true))
					mgo.Text("删除连接").Style(s.NoWrap(true), s.FontWeight(s.Medium))
				})
			})
			mgo.Spacer()
			compactSecondaryButton("取消", func() { c.Open.Set(false) }).
				Style(s.Padding(0, 16))
			mgo.Button("").Label("连接").Tooltip("保存资料并连接").Disabled(c.phaseBlocksChanges).
				OnClick(c.submit).Style(styleCompactPrimary, s.Padding(0, 16), s.Gap(6), s.Align(s.Center), s.Justify(s.Center)).
				Children(func() {
					mgo.Icon(icoPlug).Style(s.FontSize(15), s.NoShrink(true))
					mgo.Text("连接").Style(s.NoWrap(true), s.FontWeight(s.Medium))
				})
		})
	})
}

// phaseBlocksChanges disables actions that save or delete while a connection
// is connecting, connected or disconnecting.
func (c *connectionUI) phaseBlocksChanges() bool {
	return c.a.Phase.Get() != app.PhaseDisconnected
}

// hostKeyDialog is the first-use host-key confirmation. It is driven by
// hostOpen/hostReq rather than a.DialogFor so that Escape and outside clicks
// are seen by the hostOpen watch and reject the pending connection.
func (c *connectionUI) hostKeyDialog(panel mgo.Element) {
	panel.Label("确认主机指纹")
	panel.Style(
		s.Width(560), s.MaxWidth(s.Percent(92)), s.Padding(0), s.Gap(0),
		s.Radius(12), s.Overflow(s.Clip), s.Background(s.Palette.Surface),
		s.BorderWidth(1), s.BorderColor(colDivider),
	)
	mgo.DynamicOn(func() *app.HostKeyRequest { return c.hostReq.Get() }, func(req *app.HostKeyRequest) {
		if req == nil {
			return
		}
		mgo.Column().Style(s.Width(s.Fill), s.Gap(0)).Children(func() {
			mgo.Row().Style(
				s.Width(s.Fill), s.Padding(18, 22, 12, 22), s.Gap(12), s.Align(s.Center),
			).Children(func() {
				mgo.Box().Style(
					s.Width(42), s.Height(42), s.Radius(10), s.Background(colAccentSoft),
					s.Align(s.Center), s.Justify(s.Center), s.NoShrink(true),
				).Children(func() {
					mgo.Icon(icoShield).Style(s.FontSize(23), s.TextColor(s.Palette.Accent), s.NoShrink(true))
				})
				mgo.Column().Style(s.Gap(1), s.Grow(1), s.MinWidth(0)).Children(func() {
					mgo.Text("首次连接此主机").Style(s.FontSize(18), s.FontWeight(s.Semibold), s.SingleLine(true))
					mgo.Text("SSH 主机身份验证").Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted), s.SingleLine(true))
				})
			})

			mgo.Column().Style(s.Width(s.Fill), s.Padding(4, 22, 8, 22), s.Gap(12)).Children(func() {
				mgo.Text("无法确认此主机的真实性。请核对下面的指纹后再决定是否信任。").
					Style(s.FontSize(13.5), s.LineHeight(1.5))
				mgo.Column().Style(
					s.Gap(10), s.Width(s.Fill), s.Padding(14, 16),
					s.Background(colCardBg), s.BorderWidth(1), s.BorderColor(colDivider), s.Radius(10),
				).Children(func() {
					connHostKeyValueRow("主机", req.HostPort)
					connHostKeyValueRow("算法", req.Algorithm)
					mgo.Column().Style(s.Gap(5), s.Width(s.Fill)).Children(func() {
						mgo.Text("SHA-256 指纹").Style(
							s.FontSize(12), s.FontWeight(s.Medium), s.TextColor(s.Palette.TextMuted),
						)
						mgo.Box().Style(
							s.Width(s.Fill), s.Padding(8, 10), s.Background(colInputBg),
							s.BorderWidth(1), s.BorderColor(colDivider), s.Radius(6),
						).Children(func() {
							mgo.Text(req.Fingerprint).Style(
								s.Font("monospace"), s.FontSize(13), s.BreakAll(true),
								s.LineHeight(1.45), s.Width(s.Fill),
							).Selectable()
						})
					})
				})
				mgo.Row().Style(s.Width(s.Fill), s.Gap(7), s.Align(s.Start)).Children(func() {
					mgo.Icon(icoInfo).Style(s.FontSize(14), s.TextColor(s.Palette.TextMuted), s.NoShrink(true))
					mgo.Text("信任后，此主机的密钥将记录到应用的 known_hosts；如果指纹不一致，之后连接会被拒绝。").
						Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted), s.LineHeight(1.5), s.Grow(1), s.MinWidth(0))
				})
			})

			mgo.Row().Style(
				s.Width(s.Fill), s.Padding(12, 22, 16, 22), s.Gap(8), s.Justify(s.End), s.Wrap(true), s.Align(s.Center),
				s.Background(colCardBg), s.BorderWidth(1, 0, 0, 0), s.BorderColor(colDivider),
			).Children(func() {
				compactSecondaryButton("取消", func() {
					c.answerHostKey(false)
				}).Style(s.Padding(0, 16))
				mgo.Button("").Label("信任并连接").Tooltip("记录此主机密钥并继续连接").
					OnClick(func() {
						c.answerHostKey(true)
					}).Style(styleCompactPrimary, s.Padding(0, 16), s.Gap(6), s.Align(s.Center), s.Justify(s.Center)).
					Children(func() {
						mgo.Icon(icoShield).Style(s.FontSize(15), s.NoShrink(true))
						mgo.Text("信任并连接").Style(s.NoWrap(true), s.FontWeight(s.Medium))
					})
			})
		})
	})
}

// connHostKeyValueRow is one labelled value in the fingerprint card.
func connHostKeyValueRow(label, value string) {
	mgo.Row().Style(s.Gap(8), s.Width(s.Fill), s.Align(s.Start)).Children(func() {
		mgo.Text(label).Style(
			s.FontSize(12), s.TextColor(s.Palette.TextMuted),
			s.Width(60), s.NoShrink(true),
		)
		mgo.Text(value).Style(s.FontSize(13), s.FontWeight(s.Medium), s.Grow(1), s.MinWidth(0))
	})
}
