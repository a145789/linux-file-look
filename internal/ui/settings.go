package ui

import (
	"fmt"
	"slices"
	"strings"

	s "github.com/egoist/mygo/style"
	mgo "github.com/egoist/mygo/ui"

	"linux-file-look/internal/app"
	"linux-file-look/internal/config"
)

// settingsUI owns the settings dialog: the saved default connection used for
// startup auto-connect and the optional per-connection thumbnail helper. The
// helper switch is still an explicit opt-in; clicking it on first shows the
// same inline consent text before anything is uploaded or executed.
type settingsUI struct {
	a    *app.App
	Open *mgo.Signal[bool]

	defaultChoice *mgo.Signal[string]
	defaultError  *mgo.Signal[string]
	helperOn      *mgo.Signal[bool]
	confirming    *mgo.Signal[bool]
	helperError   *mgo.Signal[string]
	confirmClear  *mgo.Signal[bool]
}

type defaultConnectionInfo struct {
	Summary string
	Hint    string
	Ready   bool
}

func newSettingsUI(a *app.App) *settingsUI {
	u := &settingsUI{
		a:             a,
		Open:          mgo.NewSignal(false),
		defaultChoice: mgo.NewSignal(""),
		defaultError:  mgo.NewSignal(""),
		helperOn:      mgo.NewSignal(false),
		confirming:    mgo.NewSignal(false),
		helperError:   mgo.NewSignal(""),
		confirmClear:  mgo.NewSignal(false),
	}
	mgo.Watch(u.Open.Get, func(open, prev bool) {
		if open && !prev {
			u.defaultChoice.Set(a.DefaultConnectionID.Peek())
			u.defaultError.Set("")
			u.helperOn.Set(a.ThumbnailState.Peek().Enabled)
			u.confirming.Set(false)
			u.helperError.Set("")
			u.confirmClear.Set(false)
			a.RefreshThumbnailCache()
		}
		if !open && prev {
			u.defaultError.Set("")
			u.confirming.Set(false)
			u.helperError.Set("")
			u.confirmClear.Set(false)
		}
	})
	mgo.Watch(a.DefaultConnectionID.Get, func(id, prev string) {
		if u.defaultChoice.Peek() != id {
			u.defaultChoice.Set(id)
		}
	})
	mgo.Watch(u.defaultChoice.Get, func(id, prev string) {
		if id == prev || id == a.DefaultConnectionID.Peek() {
			return
		}
		if err := a.SetDefaultConnection(id); err != nil {
			u.defaultError.Set(err.Error())
			u.defaultChoice.Set(a.DefaultConnectionID.Peek())
			return
		}
		u.defaultError.Set("")
	})
	mgo.Watch(func() bool { return a.ThumbnailState.Get().Enabled }, func(enabled, prev bool) {
		if u.helperOn.Peek() != enabled {
			u.helperOn.Set(enabled)
		}
		if enabled {
			u.confirming.Set(false)
		}
	})
	mgo.Watch(u.helperOn.Get, func(on, prev bool) {
		if on == prev || on == a.ThumbnailState.Peek().Enabled {
			return
		}
		if on {
			// Turning the switch on first asks for explicit consent. Keep the
			// visual switch off until EnableThumbnails records the preference.
			u.helperError.Set("")
			u.confirming.Set(true)
			u.helperOn.Set(false)
			return
		}
		u.helperError.Set("")
		u.confirming.Set(false)
		a.DisableThumbnails()
	})
	return u
}

func (u *settingsUI) Dialogs() {
	mgo.Dialog(u.Open, u.dialog)
}

func (u *settingsUI) helperAvailable() bool {
	if u.a.Phase.Get() != app.PhaseConnected {
		return false
	}
	if !u.a.ThumbnailState.Get().Supported {
		return false
	}
	p := u.a.ActiveProfile.Get()
	return p != nil && !strings.EqualFold(strings.TrimSpace(p.Username), "root")
}

func (u *settingsUI) defaultInfo() defaultConnectionInfo {
	id := u.defaultChoice.Get()
	if id == "" {
		return defaultConnectionInfo{}
	}
	var profile config.Connection
	found := false
	for _, p := range u.a.Profiles.Get() {
		if p.ID == id {
			profile = p
			found = true
			break
		}
	}
	if !found {
		return defaultConnectionInfo{}
	}
	start := "家目录"
	if p := strings.TrimSpace(profile.StartPath); p != "" {
		start = "起始目录 " + p
	}
	summary := fmt.Sprintf("%s@%s:%d · 将进入：%s", profile.Username, profile.Host, profile.Port, start)
	saved := u.a.HasSavedSecret(profile)
	if profile.AuthMethod == config.AuthKey {
		if profile.RememberSecret && saved.Passphrase {
			return defaultConnectionInfo{Summary: summary, Hint: "已保存私钥口令，启动时将自动连接。", Ready: true}
		}
		return defaultConnectionInfo{
			Summary: summary,
			Hint:    "将使用私钥文件自动连接；如果私钥设置了口令，请先在“连接”中勾选“记住密码/口令”并连接一次。",
		}
	}
	if profile.RememberSecret && saved.Password {
		return defaultConnectionInfo{Summary: summary, Hint: "已保存密码，启动时将自动连接。", Ready: true}
	}
	return defaultConnectionInfo{
		Summary: summary,
		Hint:    "未保存密码，启动时无法自动连接；请先在“连接”中勾选“记住密码/口令”并连接一次。",
	}
}

func (u *settingsUI) enable() {
	if err := u.a.EnableThumbnails(); err != nil {
		u.helperError.Set(err.Error())
		return
	}
	u.helperError.Set("")
	u.confirming.Set(false)
}

func (u *settingsUI) clearCache() {
	u.a.ClearThumbnailCache()
	u.confirmClear.Set(false)
}

func (u *settingsUI) dialog(panel mgo.Element) {
	panel.Label("设置")
	panel.Style(
		s.Width(700), s.MaxWidth(s.Percent(94)),
		s.Height(610), s.MaxHeight(s.Percent(92)),
		s.Padding(0), s.Gap(0), s.Radius(12), s.Overflow(s.Clip),
		s.Background(s.Palette.Surface), s.BorderWidth(1), s.BorderColor(colDivider),
	)
	defaultOptions := mgo.NewMemoFunc(func() []string {
		profiles := u.a.Profiles.Get()
		ids := make([]string, 0, len(profiles)+1)
		ids = append(ids, "")
		for _, p := range profiles {
			ids = append(ids, p.ID)
		}
		return ids
	}, slices.Equal)
	optionName := func(id string) string {
		if id == "" {
			return "不自动连接"
		}
		for _, p := range u.a.Profiles.Get() {
			if p.ID == id {
				return config.DisplayName(p)
			}
		}
		return id
	}

	mgo.Column().Style(s.Width(s.Fill), s.Height(s.Fill), s.Gap(0), s.Background(s.Palette.Surface)).Children(func() {
		// Title band.
		mgo.Row().Style(
			s.Width(s.Fill), s.NoShrink(true), s.Padding(14, 20), s.Gap(12), s.Align(s.Center),
			s.Background(s.Palette.Surface), s.BorderWidth(0, 0, 1, 0), s.BorderColor(colDivider),
		).Children(func() {
			mgo.Box().Style(
				s.Width(38), s.Height(38), s.Radius(9), s.Background(colAccentSoft),
				s.Align(s.Center), s.Justify(s.Center), s.NoShrink(true),
			).Children(func() {
				mgo.Icon(icoGear).Style(s.FontSize(20), s.TextColor(s.Palette.Accent), s.NoShrink(true))
			})
			mgo.Column().Style(s.Grow(1), s.MinWidth(0), s.Gap(1)).Children(func() {
				mgo.Text("设置").Style(s.FontSize(18), s.FontWeight(s.Semibold), s.SingleLine(true))
				mgo.Text("默认连接与图片缩略图 helper").Style(
					s.FontSize(12), s.TextColor(s.Palette.TextMuted), s.SingleLine(true),
				)
			})
			ghostIconButton(icoClose, "关闭设置", "关闭", nil, func() { u.Open.Set(false) }).
				Style(s.Width(30), s.Height(30))
		})

		mgo.ScrollView().Style(s.Grow(1), s.MinHeight(0), s.Width(s.Fill)).Children(func() {
			mgo.Column().Style(s.Width(s.Fill), s.Padding(14, 20, 14, 20), s.Gap(14)).Children(func() {
				u.defaultSection(defaultOptions, optionName)
				u.helperSection()
			})
		})

		mgo.Row().Style(
			s.Width(s.Fill), s.NoShrink(true), s.Padding(12, 20, 14, 20), s.Gap(8), s.Align(s.Center),
			s.Background(colCardBg), s.BorderWidth(1, 0, 0, 0), s.BorderColor(colDivider),
		).Children(func() {
			mgo.Text("更改会立即保存").Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
			mgo.Spacer()
			compactSecondaryButton("完成", func() { u.Open.Set(false) })
		})
	})
}

func (u *settingsUI) defaultSection(options *mgo.Memo[[]string], name func(string) string) {
	mgo.Column().Style(
		s.Width(s.Fill), s.Padding(14, 16), s.Gap(10),
		s.Background(colCardBg), s.BorderWidth(1), s.BorderColor(colDivider), s.Radius(10),
	).Children(func() {
		mgo.Row().Style(s.Width(s.Fill), s.Gap(8), s.Align(s.Center)).Children(func() {
			mgo.Icon(icoServer).Style(s.FontSize(18), s.TextColor(s.Palette.Accent), s.NoShrink(true))
			mgo.Text("默认连接").Style(s.FontSize(15), s.FontWeight(s.Semibold))
			mgo.Spacer()
			mgo.Text("启动时自动连接").Style(s.FontSize(11.5), s.TextColor(s.Palette.TextMuted))
		})
		mgo.Text("从已保存的连接中选择。设置后，下次打开应用会自动连接并进入目录；选择“不自动连接”则保持手动连接。").Style(
			s.FontSize(12.5), s.TextColor(s.Palette.TextMuted), s.LineHeight(1.5),
		)
		mgo.SelectNamed(u.defaultChoice, options, name).Label("默认连接").
			Disabled(func() bool { return len(u.a.Profiles.Get()) == 0 }).
			Style(s.Width(s.Fill))
		mgo.Show(func() bool { return len(u.a.Profiles.Get()) == 0 }, func() {
			mgo.Text("还没有保存的连接。请先通过左侧栏底部的“连接”创建并保存连接。").Style(
				s.FontSize(12), s.TextColor(s.Palette.TextMuted), s.LineHeight(1.45),
			)
		})
		mgo.Show(func() bool { return u.defaultError.Get() != "" }, func() {
			settingsErrorRow(u.defaultError)
		})
		mgo.Show(func() bool { return u.defaultChoice.Get() != "" }, func() {
			mgo.DynamicOn(func() defaultConnectionInfo { return u.defaultInfo() }, func(info defaultConnectionInfo) {
				if info.Summary == "" {
					return
				}
				mgo.Column().Style(
					s.Width(s.Fill), s.Padding(10, 12), s.Gap(5),
					s.Background(s.Palette.Surface), s.BorderWidth(1), s.BorderColor(colDivider), s.Radius(8),
				).Children(func() {
					mgo.Text(info.Summary).Style(s.FontSize(12.5), s.FontWeight(s.Medium), s.LineHeight(1.45))
					hintColor := s.Palette.Warning
					if info.Ready {
						hintColor = s.Palette.Success
					}
					mgo.Text(info.Hint).Style(s.FontSize(12), s.TextColor(hintColor), s.LineHeight(1.45))
				})
			})
		})
	})
}

func (u *settingsUI) helperSection() {
	mgo.Column().Style(
		s.Width(s.Fill), s.Padding(14, 16), s.Gap(11),
		s.Background(colCardBg), s.BorderWidth(1), s.BorderColor(colDivider), s.Radius(10),
	).Children(func() {
		mgo.Row().Style(s.Width(s.Fill), s.Gap(10), s.Align(s.Center)).Children(func() {
			mgo.Box().Style(
				s.Width(34), s.Height(34), s.Radius(8), s.Background(colAccentSoft),
				s.Align(s.Center), s.Justify(s.Center), s.NoShrink(true),
			).Children(func() {
				mgo.Icon(icoPhoto).Style(s.FontSize(18), s.TextColor(s.Palette.Accent), s.NoShrink(true))
			})
			mgo.Column().Style(s.Grow(1), s.MinWidth(0), s.Gap(2)).Children(func() {
				mgo.Text("图片缩略图 helper").Style(s.FontSize(15), s.FontWeight(s.Semibold))
				mgo.Text("关闭时列表和大图标视图里的图片显示原图标；启用后默认展示当前可见图片的缩略图，并用于只读的大图预览降采样、文本预检、流式读取（下载、拖出暂存与视频 Range）、目录流式列举及视频容器头探针。").Style(
					s.FontSize(12.5), s.TextColor(s.Palette.TextMuted), s.LineHeight(1.45),
				)
			})
			mgo.Switch(u.helperOn, "启用缩略图 helper").
				Tooltip("启用后会在远端账号私有目录部署固定 helper，生成缩略图并只读加速大图预览、文本预检、流式读取、目录列举与视频头探测").
				Disabled(func() bool { return !u.helperAvailable() }).
				Style(s.NoShrink(true))
		})
		mgo.Show(func() bool { return u.a.Phase.Get() != app.PhaseConnected }, func() {
			mgo.Text("连接 Linux 主机后可启用。未启用时，图片保持原文件图标。").Style(
				s.FontSize(12), s.TextColor(s.Palette.TextMuted), s.LineHeight(1.45),
			)
		})
		mgo.Show(func() bool {
			return u.a.Phase.Get() == app.PhaseConnected && !u.a.ThumbnailState.Get().Supported
		}, func() {
			mgo.Text("当前版本未提供可用的缩略图助手。").Style(
				s.FontSize(12), s.TextColor(s.Palette.Warning), s.LineHeight(1.45),
			)
		})
		mgo.Show(func() bool {
			p := u.a.ActiveProfile.Get()
			return u.a.Phase.Get() == app.PhaseConnected && p != nil &&
				strings.EqualFold(strings.TrimSpace(p.Username), "root")
		}, func() {
			mgo.Text("root 账号不能启用缩略图 helper，请使用普通用户。").Style(
				s.FontSize(12), s.TextColor(s.Palette.Warning), s.LineHeight(1.45),
			)
		})

		mgo.Show(u.confirming, func() {
			mgo.Column().Style(
				s.Width(s.Fill), s.Padding(12, 14), s.Gap(8),
				s.Background(colAccentTint), s.BorderWidth(1), s.BorderColor(s.Palette.Accent), s.Radius(8),
			).Children(func() {
				mgo.Row().Style(s.Width(s.Fill), s.Gap(8), s.Align(s.Start)).Children(func() {
					mgo.Icon(icoShield).Style(s.FontSize(17), s.TextColor(s.Palette.Accent), s.NoShrink(true))
					mgo.Text("确认启用可选缩略图 helper？").Style(s.FontWeight(s.Semibold))
				})
				mgo.Text("我了解：应用将向此远端账号上传并执行固定程序，读取当前视图中可见的图片以生成缩略图，并在该账号私有目录写入缩略图缓存；此外，helper 还会用于只读的大图预览降采样、文本预检（快速判断文本/二进制并读取首段，不传输二进制正文）、流式读取（下载、拖出暂存与视频 Range，带内容摘要校验）、目录流式列举及视频容器头探针（仅读取有限头/尾字节并可在本地预热 moov），大图预览不写入缩略图缓存。仅在此连接上保存启用偏好；helper 构建变化后会再次询问。").Style(
					s.FontSize(12.5), s.LineHeight(1.55),
				)
				mgo.Row().Style(s.Width(s.Fill), s.Gap(8), s.Align(s.Center)).Children(func() {
					compactPrimaryButton("同意并启用", u.enable)
					compactSecondaryButton("取消", func() { u.confirming.Set(false) })
				})
			})
		})

		mgo.Show(func() bool { return u.helperError.Get() != "" }, func() {
			settingsErrorRow(u.helperError)
		})

		mgo.Show(func() bool { return u.a.ThumbnailState.Get().Enabled }, func() {
			u.statusPanel()
		})
	})
}

// statusPanel shows the helper runtime state, remote version and cache. Each
// changing value is a binding on its own; the panel's elements are made once
// so a cache-count refresh never rebuilds the subtree or drops keyboard focus
// from the refresh/clear buttons.
func (u *settingsUI) statusPanel() {
	mgo.Column().Style(
		s.Width(s.Fill), s.Padding(12, 14), s.Gap(8),
		s.Background(s.Palette.Surface), s.BorderWidth(1), s.BorderColor(colDivider), s.Radius(8),
	).Children(func() {
		statusColor := func() s.Color {
			if u.a.ThumbnailState.Get().Active {
				return s.Palette.Success
			}
			return s.Palette.Warning
		}
		mgo.Row().Style(s.Width(s.Fill), s.Gap(8), s.Align(s.Center)).Children(func() {
			mgo.Text("运行状态").Style(s.FontSize(12), s.FontWeight(s.Semibold), s.TextColor(s.Palette.TextMuted))
			mgo.Spacer()
			mgo.Box().Style(s.Width(8), s.Height(8), s.Radius(4), s.NoShrink(true), s.Background(statusColor)).AccessHidden(true)
			mgo.Text(func() string { return thumbnailRuntimeLabel(u.a.ThumbnailState.Get()) }).
				Style(s.FontSize(12.5), s.FontWeight(s.Semibold), s.TextColor(statusColor))
		})
		mgo.Row().Style(s.Width(s.Fill), s.Gap(8), s.Align(s.Center)).Children(func() {
			mgo.Text("远端应用版本").Style(s.FontSize(12), s.FontWeight(s.Semibold), s.TextColor(s.Palette.TextMuted))
			mgo.Spacer()
			mgo.Text(func() string { return thumbnailRemoteVersionText(u.a.ThumbnailState.Get()) }).
				Style(s.FontSize(12.5), s.FontWeight(s.Medium), s.TextColor(s.Palette.Text))
		})
		mgo.Text(func() string { return u.a.ThumbnailState.Get().Message }).
			Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted), s.LineHeight(1.45))
		mgo.Show(func() bool {
			st := u.a.ThumbnailState.Get()
			return st.Enabled && !st.Active && !st.Starting
		}, func() {
			mgo.Row().Style(s.Width(s.Fill), s.Gap(8), s.Align(s.Center)).Children(func() {
				compactPrimaryButton("重试启用", u.enable).Style(s.Height(30), s.Padding(0, 12))
				mgo.Text("主 SFTP 浏览不受影响。").Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
			})
		})
		u.cachePanel()
	})
}

func (u *settingsUI) cachePanel() {
	cacheDisabled := func() bool { return !u.a.ThumbnailState.Get().Active }
	mgo.Column().Style(
		s.Width(s.Fill), s.Padding(10, 12), s.Gap(8),
		s.Background(colCardBg), s.BorderWidth(1), s.BorderColor(colDivider), s.Radius(8),
	).Children(func() {
		mgo.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
			mgo.Text("服务端私有缓存").Style(s.FontSize(12), s.FontWeight(s.Semibold), s.TextColor(s.Palette.TextMuted))
			mgo.Spacer()
			compactSecondaryButton("刷新用量", func() { u.a.RefreshThumbnailCache() }).
				Disabled(cacheDisabled).Style(s.Height(26), s.Padding(0, 9))
			compactSecondaryButton("清空缓存", func() { u.confirmClear.Set(true) }).
				Disabled(cacheDisabled).Style(s.Height(26), s.Padding(0, 9))
		})
		mgo.Show(func() bool { return !u.a.ThumbnailState.Get().CacheKnown }, func() {
			mgo.Text("尚未获取缓存用量。").Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
		})
		mgo.Show(func() bool { return u.a.ThumbnailState.Get().CacheKnown }, func() {
			mgo.Text(func() string {
				c := u.a.ThumbnailState.Get().Cache
				state := "可用"
				if !c.Enabled || !c.Safe {
					state = "不可用（仍可生成缩略图，但不落盘）"
				}
				return fmt.Sprintf("已用 %s / %s · %d 项 · %s", app.FormatSize(int64(c.UsedBytes), false), app.FormatSize(int64(c.MaxBytes), false), c.Entries, state)
			}).Style(s.FontSize(12.5), s.LineHeight(1.45))
			mgo.Text(func() string {
				c := u.a.ThumbnailState.Get().Cache
				return fmt.Sprintf("命中 %d · 未命中 %d · 淘汰 %d · 写入 %d · 错误 %d", c.Hits, c.Misses, c.Evictions, c.Writes, c.Errors)
			}).Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted), s.LineHeight(1.45))
		})
		mgo.Show(u.confirmClear, func() {
			mgo.Column().Style(
				s.Width(s.Fill), s.Padding(10, 12), s.Gap(8),
				s.Background(colWarningSoft), s.BorderWidth(1), s.BorderColor(colDivider), s.Radius(8),
			).Children(func() {
				mgo.Text("确认清空此 helper 自己的缩略图缓存？不会删除用户文件、本次安装或其它目录。").Style(s.FontSize(12.5), s.LineHeight(1.5))
				mgo.Row().Style(s.Gap(8)).Children(func() {
					compactPrimaryButton("确认清空", u.clearCache).Disabled(cacheDisabled)
					compactSecondaryButton("取消", func() { u.confirmClear.Set(false) })
				})
			})
		})
	})
}

func settingsErrorRow(message *mgo.Signal[string]) {
	mgo.Row().Role(mgo.RoleAlert).Style(s.Width(s.Fill), s.Gap(6), s.Align(s.Start)).Children(func() {
		mgo.Icon(icoAlertCircle).Style(s.FontSize(14), s.TextColor(s.Palette.Danger), s.NoShrink(true))
		mgo.Text(message).Style(s.FontSize(12), s.TextColor(s.Palette.Danger), s.LineHeight(1.4), s.Grow(1), s.MinWidth(0))
	})
}

func thumbnailRuntimeLabel(st app.ThumbnailStatus) string {
	switch {
	case st.Active:
		return "运行中"
	case st.Starting:
		return "正在启动…"
	case st.Enabled:
		return "未运行"
	default:
		return "已关闭"
	}
}

func thumbnailRemoteVersionText(st app.ThumbnailStatus) string {
	if st.RemoteVersion == "" {
		if st.Starting {
			return "正在从远端读取…"
		}
		return "未获取（helper 未运行）"
	}
	if st.RemoteBuildID != "" {
		return fmt.Sprintf("%s（构建 %s）", st.RemoteVersion, st.RemoteBuildID)
	}
	return st.RemoteVersion
}
