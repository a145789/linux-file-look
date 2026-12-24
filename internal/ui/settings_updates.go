package ui

import (
	"fmt"
	"strings"

	s "github.com/egoist/mygo/style"
	mgo "github.com/egoist/mygo/ui"

	"linux-file-look/internal/app"
)

func (u *settingsUI) updateSection() {
	c := mgo.Current()
	openHTTPS := func(raw string) {
		if strings.HasPrefix(raw, "https://") {
			c.OpenURL(raw)
		}
	}

	mgo.Column().Style(
		s.Width(s.Fill), s.Padding(14, 16), s.Gap(11),
		s.Background(colCardBg), s.BorderWidth(1), s.BorderColor(colDivider), s.Radius(10),
	).Children(func() {
		mgo.Row().Style(s.Width(s.Fill), s.Gap(10), s.Align(s.Center)).Children(func() {
			mgo.Box().Style(
				s.Width(34), s.Height(34), s.Radius(8), s.Background(colAccentSoft),
				s.Align(s.Center), s.Justify(s.Center), s.NoShrink(true),
			).Children(func() {
				mgo.Icon(icoRefresh).Style(s.FontSize(18), s.TextColor(s.Palette.Accent), s.NoShrink(true))
			})
			mgo.Column().Style(s.Grow(1), s.MinWidth(0), s.Gap(2)).Children(func() {
				mgo.Text("应用更新").Style(s.FontSize(15), s.FontWeight(s.Semibold))
				mgo.Text("签名校验的安全自动更新，支持后台静默下载安装与启动异常自动回滚。").Style(
					s.FontSize(12.5), s.TextColor(s.Palette.TextMuted), s.LineHeight(1.45),
				)
			})
			mgo.Text(func() string {
				return updateVersionBadge(u.a.UpdateState.Get())
			}).Style(
				s.FontSize(11.5), s.FontWeight(s.Semibold), s.TextColor(s.Palette.Accent),
				s.Background(colAccentSoft), s.Padding(3, 8), s.Radius(6), s.NoWrap(true), s.NoShrink(true),
			)
		})

		u.updateStatusPanel(openHTTPS)
		u.updatePrefsPanel()
	})
}

func (u *settingsUI) updateStatusPanel(openHTTPS func(string)) {
	info := u.a.BuildInfo()
	mgo.Column().Style(
		s.Width(s.Fill), s.Padding(12, 14), s.Gap(8),
		s.Background(s.Palette.Surface), s.BorderWidth(1), s.BorderColor(colDivider), s.Radius(8),
	).Children(func() {
		statusColor := func() s.Color {
			switch u.a.UpdateState.Get().Phase {
			case app.UpdateReady:
				return s.Palette.Success
			case app.UpdateAvailable:
				return s.Palette.Accent
			case app.UpdateError:
				return s.Palette.Danger
			case app.UpdateDisabled:
				return s.Palette.Warning
			default:
				return s.Palette.TextMuted
			}
		}
		mgo.Row().Style(s.Width(s.Fill), s.Gap(8), s.Align(s.Center)).Children(func() {
			mgo.Text("更新状态").Style(s.FontSize(12), s.FontWeight(s.Semibold), s.TextColor(s.Palette.TextMuted))
			mgo.Spacer()
			mgo.Box().Style(s.Width(8), s.Height(8), s.Radius(4), s.NoShrink(true), s.Background(statusColor)).AccessHidden(true)
			mgo.Text(func() string { return updatePhaseLabel(u.a.UpdateState.Get()) }).
				Style(s.FontSize(12.5), s.FontWeight(s.Semibold), s.TextColor(statusColor))
		})

		mgo.Text(func() string { return updateStatusMessage(u.a.UpdateState.Get()) }).
			Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted), s.LineHeight(1.45))

		mgo.Show(func() bool { return u.a.UpdateState.Get().RolledBackFrom != "" }, func() {
			mgo.Row().Role(mgo.RoleAlert).Style(
				s.Width(s.Fill), s.Padding(8, 10), s.Gap(8), s.Align(s.Start),
				s.Background(colWarningSoft), s.BorderWidth(1), s.BorderColor(colDivider), s.Radius(6),
			).Children(func() {
				mgo.Icon(icoAlertTriangle).Style(s.FontSize(15), s.TextColor(s.Palette.Warning), s.NoShrink(true))
				mgo.Text(func() string {
					return fmt.Sprintf("上一版本 v%s 启动异常，已自动回滚并跳过该版本。", u.a.UpdateState.Get().RolledBackFrom)
				}).Style(s.FontSize(12), s.LineHeight(1.45), s.Grow(1), s.MinWidth(0))
			})
		})

		mgo.Show(func() bool { return u.a.UpdateState.Get().Phase == app.UpdateDownloading }, func() {
			mgo.Column().Style(s.Width(s.Fill), s.Gap(4)).Children(func() {
				mgo.Box().Style(
					s.Width(s.Fill), s.Height(6), s.Radius(3), s.Background(colCardBg), s.Overflow(s.Clip),
				).Children(func() {
					mgo.Box().Style(
						s.Height(s.Fill), s.Radius(3), s.Background(s.Palette.Accent),
						s.Width(func() s.Length {
							st := u.a.UpdateState.Get()
							if st.Total <= 0 {
								return s.Percent(20)
							}
							pct := float32(st.Downloaded) * 100 / float32(st.Total)
							if pct < 0 {
								pct = 0
							}
							if pct > 100 {
								pct = 100
							}
							return s.Percent(pct)
						}),
					)
				})
				mgo.Text(func() string {
					st := u.a.UpdateState.Get()
					return shellByteAmount(st.Downloaded, st.Total, st.Total <= 0)
				}).Style(s.FontSize(11.5), s.TextColor(s.Palette.TextMuted))
			})
		})

		mgo.Show(func() bool { return u.a.UpdateState.Get().ReleaseNotes != "" }, func() {
			mgo.Column().Style(
				s.Width(s.Fill), s.Gap(5), s.Padding(8, 10),
				s.Background(colCardBg), s.BorderWidth(1), s.BorderColor(colDivider), s.Radius(6),
			).Children(func() {
				mgo.Text(func() string {
					ver := u.a.UpdateState.Get().AvailableVersion
					if ver == "" {
						return "更新说明"
					}
					return "更新说明 · v" + ver
				}).Style(s.FontSize(12), s.FontWeight(s.Semibold), s.TextColor(s.Palette.TextMuted))
				mgo.ScrollView().Style(s.Width(s.Fill), s.MaxHeight(120)).Children(func() {
					mgo.Text(func() string { return u.a.UpdateState.Get().ReleaseNotes }).
						Style(s.FontSize(12), s.LineHeight(1.5), s.Width(s.Fill))
				})
			})
		})

		mgo.Row().Style(s.Width(s.Fill), s.Gap(8), s.Align(s.Center), s.Wrap(true)).Children(func() {
			mgo.Show(func() bool { return u.a.UpdateState.Get().Phase == app.UpdateAvailable }, func() {
				compactPrimaryButton("下载并安装", func() { u.a.InstallUpdate() }).
					Style(s.Height(30), s.Padding(0, 12))
			})
			mgo.Show(func() bool { return u.a.UpdateState.Get().Phase == app.UpdateReady }, func() {
				compactPrimaryButton("立即重启", func() { u.a.RelaunchToUpdate() }).
					Style(s.Height(30), s.Padding(0, 12))
			})
			mgo.Show(func() bool { return u.a.UpdateState.Get().Phase == app.UpdateError }, func() {
				compactPrimaryButton("重试更新", func() {
					if u.a.UpdateState.Peek().AvailableVersion != "" {
						u.a.InstallUpdate()
						return
					}
					u.a.CheckForUpdates(true)
				}).Style(s.Height(30), s.Padding(0, 12))
			})
			compactSecondaryButton("检查更新", func() { u.a.CheckForUpdates(true) }).
				Disabled(func() bool {
					st := u.a.UpdateState.Get()
					return !st.Enabled || st.Phase == app.UpdateChecking || st.Phase == app.UpdateDownloading
				}).
				Style(s.Height(30), s.Padding(0, 12))
			mgo.Spacer()
			compactSecondaryButton("查看发行版", func() { openHTTPS(info.ReleasesURL) }).
				Style(s.Height(28), s.Padding(0, 10))
			compactSecondaryButton("变更日志", func() { openHTTPS(info.ChangelogURL) }).
				Style(s.Height(28), s.Padding(0, 10))
		})
	})
}

func (u *settingsUI) updatePrefsPanel() {
	mgo.Column().Style(s.Width(s.Fill), s.Gap(8)).Children(func() {
		updatePrefRow(u.autoCheckOn, "自动检查更新", "启用自动检查更新", "启动后及运行期间定期检查新版本。", nil)
		updatePrefRow(u.silentUpdateOn, "后台静默更新", "启用后台静默更新", "发现新版本后在后台自动下载并准备安装，下次启动生效。", func() bool {
			return !u.autoCheckOn.Get()
		})
		updatePrefRow(u.prereleasesOn, "接收预发布版本", "启用接收预发布版本", "订阅 beta / rc 测试版更新；关闭后等待下一正式版。", nil)
	})
}

func updatePrefRow(sig *mgo.Signal[bool], title, switchLabel, desc string, disabled func() bool) {
	mgo.Row().Style(
		s.Width(s.Fill), s.Padding(8, 12), s.Gap(10), s.Align(s.Center),
		s.Background(s.Palette.Surface), s.BorderWidth(1), s.BorderColor(colDivider), s.Radius(8),
	).Children(func() {
		mgo.Column().Style(s.Grow(1), s.MinWidth(0), s.Gap(1)).Children(func() {
			mgo.Text(title).Style(s.FontSize(13), s.FontWeight(s.Medium))
			mgo.Text(desc).Style(s.FontSize(11.5), s.TextColor(s.Palette.TextMuted), s.LineHeight(1.4))
		})
		sw := mgo.Switch(sig, switchLabel).Style(s.NoShrink(true))
		if disabled != nil {
			sw.Disabled(disabled)
		}
	})
}

func updateVersionBadge(st app.UpdateStatus) string {
	ver := strings.TrimPrefix(strings.TrimSpace(st.CurrentVersion), "v")
	if ver == "" || ver == "dev" {
		if st.Commit != "" {
			return "dev (" + st.Commit + ")"
		}
		return "dev"
	}
	if st.Commit != "" {
		return "v" + ver + " (" + st.Commit + ")"
	}
	return "v" + ver
}

func updatePhaseLabel(st app.UpdateStatus) string {
	switch st.Phase {
	case app.UpdateDisabled:
		return "未启用"
	case app.UpdateChecking:
		return "正在检查…"
	case app.UpdateAvailable:
		return "有新版本 v" + st.AvailableVersion
	case app.UpdateDownloading:
		return "正在下载 v" + st.AvailableVersion
	case app.UpdateReady:
		return "已就绪 v" + st.AvailableVersion
	case app.UpdateError:
		return "更新出错"
	default:
		return "已是最新"
	}
}

func updateStatusMessage(st app.UpdateStatus) string {
	switch st.Phase {
	case app.UpdateDisabled:
		return "当前为开发构建或只读目录运行环境，未启用应用内更新。可通过 GitHub Releases 获取最新版本。"
	case app.UpdateChecking:
		return "正在连接 GitHub Releases 检查签名更新…"
	case app.UpdateAvailable:
		return "发现经 Ed25519 签名验证的新版本 v" + st.AvailableVersion + "，可查看更新说明后下载并安装。"
	case app.UpdateDownloading:
		if st.SilentApplied {
			return "正在后台静默下载并验证更新包，不会中断当前操作。"
		}
		return "正在下载并校验签名更新包…"
	case app.UpdateReady:
		if st.SilentApplied {
			return "新版本 v" + st.AvailableVersion + " 已静默准备完成。下次启动自动生效，也可点击“立即重启”。"
		}
		return "新版本 v" + st.AvailableVersion + " 已安装完成。点击“立即重启”或下次启动时生效。"
	case app.UpdateError:
		if st.Error != "" {
			return st.Error
		}
		return "更新过程中发生错误，请稍后重试。"
	default:
		if !st.LastCheckedAt.IsZero() {
			return fmt.Sprintf("上次检查：%s", st.LastCheckedAt.Format("2006-01-02 15:04"))
		}
		return "尚未检查更新。"
	}
}
