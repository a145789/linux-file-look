package ui

import (
	"fmt"

	s "github.com/egoist/mygo/style"
	mgo "github.com/egoist/mygo/ui"

	"linux-file-look/internal/app"
	"linux-file-look/internal/remote"
)

// thumbnailUI owns the opt-in consent, status and cache-management dialog.
// Enabling is always explicit: opening the dialog or connecting never uploads
// the helper by itself.
type thumbnailUI struct {
	a    *app.App
	Open *mgo.Signal[bool]

	confirming   *mgo.Signal[bool]
	confirmClear *mgo.Signal[bool]
	actionError  *mgo.Signal[string]
}

func newThumbnailUI(a *app.App) *thumbnailUI {
	t := &thumbnailUI{
		a:            a,
		Open:         mgo.NewSignal(false),
		confirming:   mgo.NewSignal(false),
		confirmClear: mgo.NewSignal(false),
		actionError:  mgo.NewSignal(""),
	}
	mgo.Watch(t.Open.Get, func(open, prev bool) {
		if open && !prev {
			t.confirming.Set(false)
			t.confirmClear.Set(false)
			t.actionError.Set("")
			t.a.RefreshThumbnailCache()
		}
		if !open && prev {
			t.confirming.Set(false)
			t.confirmClear.Set(false)
			t.actionError.Set("")
		}
	})
	return t
}

func (t *thumbnailUI) Dialogs() {
	mgo.Dialog(t.Open, t.dialog)
}

func (t *thumbnailUI) enable() {
	if err := t.a.EnableThumbnails(); err != nil {
		t.actionError.Set(err.Error())
		return
	}
	t.actionError.Set("")
	t.confirming.Set(false)
}

func (t *thumbnailUI) disable() {
	t.a.DisableThumbnails()
	t.confirming.Set(false)
	t.confirmClear.Set(false)
	t.actionError.Set("")
}

func (t *thumbnailUI) clearCache() {
	t.a.ClearThumbnailCache()
	t.confirmClear.Set(false)
}

func (t *thumbnailUI) dialog(panel mgo.Element) {
	panel.Label("图片缩略图")
	panel.Style(
		s.Width(620), s.MaxWidth(s.Percent(94)), s.Padding(0), s.Gap(0),
		s.Radius(12), s.Overflow(s.Clip), s.Background(s.Palette.Surface),
		s.BorderWidth(1), s.BorderColor(colDivider),
	)
	mgo.Column().Style(s.Width(s.Fill), s.Gap(0), s.Background(s.Palette.Surface)).Children(func() {
		mgo.Row().Style(
			s.Width(s.Fill), s.Padding(16, 20, 12, 20), s.Gap(12), s.Align(s.Center),
		).Children(func() {
			mgo.Box().Style(
				s.Width(40), s.Height(40), s.Radius(10), s.Background(colAccentSoft),
				s.Align(s.Center), s.Justify(s.Center), s.NoShrink(true),
			).Children(func() {
				mgo.Icon(icoPhoto).Style(s.FontSize(22), s.TextColor(s.Palette.Accent), s.NoShrink(true))
			})
			mgo.Column().Style(s.Gap(1), s.Grow(1), s.MinWidth(0)).Children(func() {
				mgo.Text("图片缩略图（可选 helper）").Style(s.FontSize(18), s.FontWeight(s.Semibold), s.SingleLine(true))
				mgo.Text("默认关闭 · 主 SFTP 浏览仍保持只读").Style(
					s.FontSize(12), s.TextColor(s.Palette.TextMuted), s.SingleLine(true),
				)
			})
			ghostIconButton(icoClose, "关闭缩略图设置", "关闭", nil, func() { t.Open.Set(false) }).
				Style(s.Width(30), s.Height(30))
		})

		mgo.DynamicOn(func() app.ThumbnailStatus { return t.a.ThumbnailState.Get() }, func(st app.ThumbnailStatus) {
			mgo.Column().Style(s.Width(s.Fill), s.Padding(2, 20, 12, 20), s.Gap(12)).Children(func() {
				statusColor := s.Palette.TextMuted
				if st.Active {
					statusColor = s.Palette.Success
				} else if st.Enabled && !st.Starting {
					statusColor = s.Palette.Warning
				}
				mgo.Row().Style(s.Width(s.Fill), s.Gap(8), s.Align(s.Center)).Children(func() {
					mgo.Box().Style(s.Width(8), s.Height(8), s.Radius(4), s.NoShrink(true), s.Background(statusColor)).AccessHidden(true)
					mgo.Text(st.Message).Style(s.Grow(1), s.MinWidth(0), s.LineHeight(1.45), s.TextColor(statusColor))
				})
				if st.Supported {
					mgo.Text(fmt.Sprintf("内置助手版本 %s · 构建 %s · 协议 v1", st.Version, st.BuildID)).Style(
						s.FontSize(12), s.TextColor(s.Palette.TextMuted), s.LineHeight(1.4),
					)
				}

				mgo.Column().Style(
					s.Width(s.Fill), s.Padding(12, 14), s.Gap(7),
					s.Background(colCardBg), s.BorderWidth(1), s.BorderColor(colDivider), s.Radius(8),
				).Children(func() {
					mgo.Text("工作方式").Style(s.FontSize(12), s.FontWeight(s.Semibold), s.TextColor(s.Palette.TextMuted))
					mgo.Text("• 仅为当前可见的普通图片行请求 128 px 以内的小缩略图，目录列表先显示，不等待缩略图。").
						Style(s.FontSize(12.5), s.LineHeight(1.5))
					mgo.Text("• 启用后，本应用会建立一条独立 SSH 连接（钉定主连接已确认的主机密钥），向远端账号的私有目录上传并执行固定的内置 helper；它只读可见图片，并在账号私有缓存目录写入缩略图。").
						Style(s.FontSize(12.5), s.LineHeight(1.5))
					mgo.Text("• 不上传或修改用户文件，不执行终端命令，不安装常驻服务；关闭、断线或退出时停止进程并清理本次安装。关闭后立即恢复原文件图标。").
						Style(s.FontSize(12.5), s.LineHeight(1.5))
				})

				mgo.Show(t.confirming, func() {
					mgo.Column().Style(
						s.Width(s.Fill), s.Padding(12, 14), s.Gap(8),
						s.Background(colAccentTint), s.BorderWidth(1), s.BorderColor(s.Palette.Accent), s.Radius(8),
					).Children(func() {
						mgo.Row().Style(s.Width(s.Fill), s.Gap(8), s.Align(s.Start)).Children(func() {
							mgo.Icon(icoShield).Style(s.FontSize(17), s.TextColor(s.Palette.Accent), s.NoShrink(true))
							mgo.Text("确认启用可选缩略图 helper？").Style(s.FontWeight(s.Semibold))
						})
						mgo.Text("我了解：应用将向此远端账号上传并执行固定程序，读取列表中可见的图片以生成小缩略图，并在该账号私有目录写入缩略图缓存。仅在此连接上保存启用偏好；helper 构建变化后会再次询问。").Style(
							s.FontSize(12.5), s.LineHeight(1.55),
						)
						mgo.Row().Style(s.Width(s.Fill), s.Gap(8), s.Align(s.Center)).Children(func() {
							compactPrimaryButton("同意并启用", t.enable)
							compactSecondaryButton("取消", func() { t.confirming.Set(false) })
						})
					})
				})

				mgo.Show(func() bool { return t.actionError.Get() != "" }, func() {
					mgo.Row().Role(mgo.RoleAlert).Style(s.Width(s.Fill), s.Gap(6), s.Align(s.Start)).Children(func() {
						mgo.Icon(icoAlertCircle).Style(s.FontSize(14), s.TextColor(s.Palette.Danger), s.NoShrink(true))
						mgo.Text(t.actionError).Style(s.FontSize(12), s.TextColor(s.Palette.Danger), s.LineHeight(1.4), s.Grow(1), s.MinWidth(0))
					})
				})

				if st.Enabled {
					t.cachePanel(st)
				}
			})
		})

		mgo.Row().Style(
			s.Width(s.Fill), s.Padding(12, 20, 16, 20), s.Gap(8), s.Align(s.Center), s.Wrap(true),
			s.Background(colCardBg), s.BorderWidth(1, 0, 0, 0), s.BorderColor(colDivider),
		).Children(func() {
			mgo.DynamicOn(func() app.ThumbnailStatus { return t.a.ThumbnailState.Get() }, func(st app.ThumbnailStatus) {
				connected := t.a.Phase.Peek() == app.PhaseConnected
				if !st.Enabled {
					if connected && st.Supported {
						compactPrimaryButton("启用缩略图…", func() {
							t.actionError.Set("")
							t.confirming.Set(true)
						})
					} else {
						compactPrimaryButton("启用缩略图…", func() {}).Disabled(true)
					}
				} else {
					if !st.Active && !st.Starting {
						compactPrimaryButton("重试启用", t.enable)
					}
					compactSecondaryButton("关闭缩略图", t.disable)
				}
			})
			mgo.Spacer()
			compactSecondaryButton("完成", func() { t.Open.Set(false) })
		})
	})
}

func (t *thumbnailUI) cachePanel(st app.ThumbnailStatus) {
	mgo.Column().Style(
		s.Width(s.Fill), s.Padding(12, 14), s.Gap(8),
		s.Background(colCardBg), s.BorderWidth(1), s.BorderColor(colDivider), s.Radius(8),
	).Children(func() {
		mgo.Row().Style(s.Width(s.Fill), s.Align(s.Center), s.Gap(8)).Children(func() {
			mgo.Text("服务端私有缓存").Style(s.FontSize(12), s.FontWeight(s.Semibold), s.TextColor(s.Palette.TextMuted))
			mgo.Spacer()
			compactSecondaryButton("刷新用量", func() { t.a.RefreshThumbnailCache() }).Style(s.Height(26), s.Padding(0, 9))
			compactSecondaryButton("清空缓存", func() { t.confirmClear.Set(true) }).Style(s.Height(26), s.Padding(0, 9))
		})
		if !st.CacheKnown {
			mgo.Text("尚未获取缓存用量。").Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
		} else {
			c := st.Cache
			state := "可用"
			if !c.Enabled || !c.Safe {
				state = "不可用（仍可生成缩略图，但不落盘）"
			}
			mgo.Text(fmt.Sprintf("已用 %s / %s · %d 项 · %s", app.FormatSize(int64(c.UsedBytes), false), app.FormatSize(int64(c.MaxBytes), false), c.Entries, state)).
				Style(s.FontSize(12.5), s.LineHeight(1.45))
			mgo.Text(fmt.Sprintf("命中 %d · 未命中 %d · 淘汰 %d · 写入 %d · 错误 %d", c.Hits, c.Misses, c.Evictions, c.Writes, c.Errors)).
				Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted), s.LineHeight(1.45))
		}
		mgo.Show(t.confirmClear, func() {
			mgo.Column().Style(
				s.Width(s.Fill), s.Padding(10, 12), s.Gap(8),
				s.Background(colWarningSoft), s.BorderWidth(1), s.BorderColor(colDivider), s.Radius(8),
			).Children(func() {
				mgo.Text("确认清空此 helper 自己的缩略图缓存？不会删除用户文件、本次安装或其它目录。").Style(s.FontSize(12.5), s.LineHeight(1.5))
				mgo.Row().Style(s.Gap(8)).Children(func() {
					compactPrimaryButton("确认清空", t.clearCache)
					compactSecondaryButton("取消", func() { t.confirmClear.Set(false) })
				})
			})
		})
	})
}

// fileVisualForCell replaces the type icon with a fixed 22 DIP thumbnail slot
// for ordinary image rows. Before a thumbnail arrives, on failure, or when
// the helper is disabled, the original 19 DIP icon remains in the same slot
// so row height, alignment and columns do not change.
func fileVisualForCell(a *app.App, tab *app.BrowserTab, e remote.Entry) {
	if !app.IsThumbnailEntry(e) {
		fileVisual(e.Name, e.IsDir, e.IsSymlink, 19)
		return
	}
	token := a.ThumbnailRowVisible(tab, e)
	mgo.OnCleanup(func() { a.ThumbnailRowHidden(tab, token) })
	mgo.DynamicOn(func() app.ThumbnailView {
		_ = a.ThumbnailRevision.Get()
		return a.ThumbnailFor(tab, e)
	}, func(v app.ThumbnailView) {
		if v.Bitmap != nil {
			mgo.Box().Style(
				s.Width(22), s.Height(22), s.NoShrink(true), s.Radius(4),
				s.Background(colThumbSlotBg), s.Align(s.Center), s.Justify(s.Center),
				s.Overflow(s.Clip),
			).AccessHidden(true).Children(func() {
				mgo.Image(v.Bitmap).Fit(mgo.Contain).Style(s.Width(22), s.Height(22))
			})
			return
		}
		mgo.Box().Style(
			s.Width(22), s.Height(22), s.NoShrink(true), s.Align(s.Center), s.Justify(s.Center),
		).AccessHidden(true).Children(func() {
			fileVisual(e.Name, e.IsDir, e.IsSymlink, 19)
		})
	})
}
