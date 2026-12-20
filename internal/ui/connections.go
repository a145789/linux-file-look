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

// connSavedRowStyle keeps a saved connection's row aligned to the top of its
// two lines instead of centering a single label.
var connSavedRowStyle = s.Of(
	s.Width(s.Fill),
	s.Justify(s.Start),
	s.Padding(8, 10),
)

// connSavedRowSelectedStyle marks the row of the connection loaded in the
// form. It is only a visual cue: edits stay in the draft until "连接".
var connSavedRowSelectedStyle = s.Of(s.Background(s.Palette.Selection))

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
	a   *app.App
	ctx *mgo.Context

	// Open shows the connection manager dialog.
	Open *mgo.Signal[bool]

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
func newConnectionUI(a *app.App) *connectionUI {
	c := &connectionUI{
		a:               a,
		ctx:             mgo.Current(),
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
			// Always start from the last used saved connection, or from a
			// blank draft. Never auto-connect.
			c.resetToInitial()
		case !open && prev:
			// Closing by Escape, a click outside, Cancel, or a successful
			// submit discards typed secrets and transient feedback.
			c.clearTransientDraft()
		}
	})
	return c
}

// Dialogs registers the connection manager dialog and the first-use host-key
// confirmation dialog. It must be called once from the root view.
func (c *connectionUI) Dialogs() {
	mgo.Watch(func() *app.HostKeyRequest { return c.a.PendingHostKey.Get() }, func(req, prev *app.HostKeyRequest) {
		if req != nil {
			c.hostReq.Set(req)
			c.hostOpen.Set(true)
			return
		}
		c.hostOpen.Set(false)
	})
	mgo.Watch(c.hostOpen.Get, func(open, prev bool) {
		if open || !prev {
			return
		}
		// The dialog closed by Escape or a click outside: MyGo sets
		// hostOpen to false without touching a.PendingHostKey. Reject the
		// request so the dial goroutine never waits forever.
		if req := c.hostReq.Peek(); req != nil && c.a.PendingHostKey.Peek() == req {
			c.a.AnswerHostKey(false)
		}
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
	warning, err := c.a.SubmitConnection(input)
	if err != nil {
		// Keep the dialog open with the draft intact so the user can fix it.
		c.formError.Set(err.Error())
		return
	}
	c.formError.Set("")
	c.Open.Set(false)
	if warning != "" {
		c.ctx.Toast(warning)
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

// browseKeyFile opens the system file picker off the UI thread and posts the
// chosen path back to the main thread. Canceling leaves the field unchanged.
func (c *connectionUI) browseKeyFile() {
	ctx := c.ctx
	win := mygo.CurrentWindow()
	go func() {
		paths, err := mygo.Dialog.Open(mygo.OpenDialogOptions{
			Parent: win,
			Title:  "选择私钥文件",
		})
		ctx.Post(func() {
			if !c.Open.Peek() {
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
		s.Width(840), s.MaxWidth(s.Percent(96)),
		s.Height(480), s.MaxHeight(s.Percent(94)),
		s.Padding(16),
	)
	mgo.Text("连接管理").Style(s.FontSize(16), s.FontWeight(s.Bold))
	mgo.Row().Style(
		s.Grow(1), s.Gap(16), s.Align(s.Stretch), s.MinHeight(0),
	).Children(func() {
		c.savedListPane()
		c.formPane()
	})
}

// savedListPane is the left column: saved profiles and the "新建连接" button.
func (c *connectionUI) savedListPane() {
	mgo.Column().Style(
		s.Width(224), s.NoShrink(true), s.Gap(8), s.MinHeight(0),
	).Children(func() {
		mgo.Text("已保存的连接").Style(
			s.FontSize(12), s.FontWeight(s.Semibold), s.TextColor(s.Palette.TextMuted),
		)
		mgo.Button("新建连接").Style(s.Width(s.Fill)).OnClick(c.loadEmpty)
		mgo.ScrollView().Style(s.Grow(1), s.MinHeight(0), s.Gap(4)).Children(func() {
			mgo.Show(func() bool { return len(c.a.Profiles.Get()) == 0 }, func() {
				mgo.Text("暂无已保存的连接").Style(
					s.FontSize(12), s.TextColor(s.Palette.TextMuted),
				)
			})
			mgo.For(c.a.Profiles, func(p config.Connection) string { return p.ID }, func(p config.Connection) {
				c.savedRow(p)
			})
		})
	})
}

// savedRow is one clickable saved connection in the list.
func (c *connectionUI) savedRow(profile config.Connection) {
	title := config.DisplayName(profile)
	summary := fmt.Sprintf("%s@%s:%d", profile.Username, profile.Host, profile.Port)
	mgo.Button("").
		Label("选择连接 " + title).
		Style(connSavedRowStyle).
		OnClick(func() { c.loadProfile(profile) }).
		Children(func() {
			mgo.Column().Style(s.Gap(2), s.Width(s.Fill), s.Align(s.Start)).Children(func() {
				mgo.Text(title).Style(
					s.FontWeight(s.Medium), s.SingleLine(true), s.Width(s.Fill),
				)
				mgo.Text(summary).Style(
					s.FontSize(12), s.TextColor(s.Palette.TextMuted),
					s.SingleLine(true), s.Width(s.Fill),
				)
			})
		}).
		Style(s.Dynamic(func() s.Attr {
			if c.editingID.Get() == profile.ID {
				return connSavedRowSelectedStyle
			}
			return s.Attr{}
		}))
}

// formPane is the right column: a scrollable form above a fixed footer so the
// error text and the main buttons stay reachable at 900×560.
func (c *connectionUI) formPane() {
	mgo.Column().Style(
		s.Grow(1), s.MinWidth(0), s.MinHeight(0), s.Gap(6),
	).Children(func() {
		mgo.Text("连接资料").Style(
			s.FontSize(12), s.FontWeight(s.Semibold), s.TextColor(s.Palette.TextMuted),
		)
		mgo.ScrollView().Style(s.Grow(1), s.MinHeight(0), s.Width(s.Fill)).Children(func() {
			mgo.Column().Style(s.Gap(6), s.Width(s.Fill), s.Padding(0, 10, 0, 0)).Children(func() {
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
			Style(s.Width(s.Fill))
	})
	mgo.Field("主机", func() {
		mgo.TextInput(c.host).Label("主机").
			Placeholder("例如 192.168.1.10 或 host.example.com").
			Style(s.Width(s.Fill))
	})
	mgo.Field("端口", func() {
		mgo.TextInput(c.port).Label("端口").
			Placeholder("22").
			Style(s.Width(120))
	})
	mgo.Field("用户名", func() {
		mgo.TextInput(c.username).Label("用户名").
			Placeholder("例如 root").
			Style(s.Width(s.Fill))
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
				Style(s.Width(s.Fill))
		})
	})
	mgo.Show(func() bool { return c.auth.Get() == config.AuthKey }, func() {
		mgo.Field("私钥文件", func() {
			mgo.Row().Style(s.Gap(8), s.Width(s.Fill), s.Align(s.Center)).Children(func() {
				mgo.TextInput(c.keyPath).Label("私钥文件").
					Placeholder("可填私钥文件路径，或点击“浏览…”选择").
					Style(s.Grow(1), s.MinWidth(0))
				mgo.Button("浏览…").Tooltip("选择私钥文件").OnClick(c.browseKeyFile)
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
				Style(s.Width(s.Fill))
		})
	})
	mgo.Field("起始目录", func() {
		mgo.TextInput(c.startPath).Label("起始目录").
			Placeholder("留空使用家目录；可填绝对路径或相对家目录").
			Style(s.Width(s.Fill))
	})
	mgo.Checkbox(c.remember, "记住密码/口令").Tooltip("不勾选则只在本次运行的内存里使用，不保存到系统凭据管理器")
}

// formFooter shows inline feedback and the action buttons. It stays outside
// the scroll view so errors and "连接/取消/删除连接" are always visible.
func (c *connectionUI) formFooter() {
	mgo.Show(func() bool { return c.formError.Get() != "" }, func() {
		mgo.Text(func() string { return c.formError.Get() }).
			Style(s.TextColor(s.Palette.Danger), s.FontSize(12), s.LineHeight(1.35)).
			Role(mgo.RoleAlert)
	})
	mgo.Show(func() bool { return c.a.Phase.Get() != app.PhaseDisconnected }, func() {
		mgo.Text(connNeedDisconnectMsg).Style(s.TextColor(s.Palette.Warning), s.FontSize(12))
	})
	mgo.Show(c.confirmDelete, func() {
		mgo.Column().Style(
			s.Gap(6), s.Width(s.Fill), s.Padding(8, 10),
			s.Background(s.Palette.Surface), s.BorderWidth(1), s.BorderColor(s.Palette.Border), s.Radius(6),
		).Children(func() {
			mgo.Text(c.deleteConfirmMessage).Style(s.FontSize(12))
			mgo.Row().Style(s.Gap(8)).Children(func() {
				mgo.Button("确认删除").Disabled(c.phaseBlocksChanges).OnClick(c.deleteEditing)
				mgo.Button("取消").OnClick(func() { c.confirmDelete.Set(false) })
			})
		})
	})
	mgo.Row().Style(s.Gap(8), s.Width(s.Fill), s.Align(s.Center)).Children(func() {
		mgo.Show(func() bool { return c.editingID.Get() != "" }, func() {
			mgo.Button("删除连接").Disabled(c.phaseBlocksChanges).OnClick(c.requestDelete)
		})
		mgo.Spacer()
		mgo.Button("取消").OnClick(func() { c.Open.Set(false) })
		mgo.PrimaryButton("连接").Disabled(c.phaseBlocksChanges).OnClick(c.submit)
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
		s.Width(520), s.MaxWidth(s.Percent(92)), s.Padding(20),
	)
	mgo.DynamicOn(func() *app.HostKeyRequest { return c.hostReq.Get() }, func(req *app.HostKeyRequest) {
		if req == nil {
			return
		}
		mgo.Column().Style(s.Gap(12), s.Width(s.Fill)).Children(func() {
			mgo.Text("首次连接此主机").Style(s.FontSize(18), s.FontWeight(s.Bold))
			mgo.Text("无法确认此主机的真实性。请核对下面的指纹后再决定是否信任。").
				Style(s.LineHeight(1.45))
			mgo.Column().Style(
				s.Gap(8), s.Width(s.Fill), s.Padding(12),
				s.Background(s.Palette.Surface), s.BorderWidth(1), s.BorderColor(s.Palette.Border), s.Radius(6),
			).Children(func() {
				connHostKeyValueRow("主机", req.HostPort)
				connHostKeyValueRow("算法", req.Algorithm)
				mgo.Column().Style(s.Gap(2), s.Width(s.Fill)).Children(func() {
					mgo.Text("SHA-256 指纹").Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
					mgo.Text(req.Fingerprint).Style(
						s.Font("monospace"), s.FontSize(13), s.BreakAll(true),
						s.LineHeight(1.45), s.Width(s.Fill),
					).Selectable()
				})
			})
			mgo.Text("信任后，此主机的密钥将记录到应用的 known_hosts；如果指纹不一致，之后连接会被拒绝。").
				Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted), s.LineHeight(1.45))
			mgo.Row().Style(s.Gap(8), s.Width(s.Fill), s.Justify(s.End), s.Wrap(true)).Children(func() {
				mgo.Button("取消").OnClick(func() {
					c.a.AnswerHostKey(false)
					c.hostOpen.Set(false)
				})
				mgo.PrimaryButton("信任并连接").OnClick(func() {
					c.a.AnswerHostKey(true)
					c.hostOpen.Set(false)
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
			s.Width(52), s.NoShrink(true),
		)
		mgo.Text(value).Style(s.FontSize(13), s.Grow(1))
	})
}
