package ui

import (
	"fmt"
	"strings"

	s "github.com/egoist/mygo/style"
	mgo "github.com/egoist/mygo/ui"

	"linux-file-look/internal/app"
	"linux-file-look/internal/config"
)

// connectionDialog is the content of the connection manager modal.
func (c *connectionUI) connectionDialog(panel mgo.Element) {
	panel.Label("连接管理")
	panel.Style(
		s.Width(860), s.MaxWidth(s.Percent(94)),
		s.Height(576), s.MaxHeight(s.Percent(94)),
		styleDialogPanel,
	)
	mgo.Column().Style(s.Width(s.Fill), s.Height(s.Fill), s.Gap(0), s.Background(s.Palette.Surface)).Children(func() {
		dialogHeader(icoServer, "连接管理", "管理 SSH / SFTP 连接 · 仅只读访问", "关闭连接管理", func() { c.Open.Set(false) })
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
					return styleAccentActive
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
			Placeholder("例如 ubuntu").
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
	}, func() {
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
			inlineErrorRow(c.formError)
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
			compactSecondaryButton("保存", c.saveOnly).
				Tooltip("仅保存连接资料，不立即连接").
				Disabled(c.phaseBlocksChanges).
				Style(s.Height(34), s.Padding(0, 14))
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
