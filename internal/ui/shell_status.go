package ui

import (
	"fmt"
	"strings"
	"unicode/utf8"

	s "github.com/egoist/mygo/style"
	mgo "github.com/egoist/mygo/ui"

	"linux-file-look/internal/app"
	"linux-file-look/internal/remote"
)

var (
	styleStatusCard = s.Of(
		s.Height(24), s.Padding(0, 8), s.Gap(7), s.Align(s.Center), s.NoShrink(true),
		s.Background(s.Palette.Surface), s.BorderWidth(1), s.BorderColor(colDivider), s.Radius(6),
	)
	styleStatusCancelButton = s.Of(
		s.NoWrap(true), s.Shrink(0), s.Height(20), s.Padding(0, 7), s.Radius(5),
		s.Background(s.Transparent), s.BorderWidth(0),
		s.Hover(s.Background(colNavHover)), s.Pressed(s.Background(colNavPressed)),
	)
)

// shellStatusBar is the quiet footer: a status dot and connection text at the
// start, item and selection counts beside it, and the active download in a
// compact progress card at the end.
func shellStatusBar(a *app.App, tab *app.BrowserTab) {
	mgo.Row().Style(
		s.Width(s.Fill), s.Height(30), s.NoShrink(true), s.Padding(0, 12), s.Gap(8), s.Align(s.Center),
		s.Background(colNavPane),
		s.BorderWidth(1, 0, 0, 0), s.BorderColor(colDivider),
		s.FontSize(12),
	).Children(func() {
		mgo.Box().Style(
			s.Width(7), s.Height(7), s.Radius(4), s.NoShrink(true),
			s.Background(func() s.Color {
				switch a.Phase.Get() {
				case app.PhaseConnected:
					return s.Palette.Success
				case app.PhaseConnecting, app.PhaseDisconnecting:
					return s.Palette.Warning
				default:
					if a.Dropped.Get() {
						return s.Palette.Warning
					}
					return s.Palette.TextMuted
				}
			}),
		).AccessHidden(true)
		connStatus := mgo.NewMemo(func() string { return shellConnectionStatusText(a) })
		mgo.Text(connStatus.Get).
			Tooltip(connStatus.Get).
			Style(s.NoWrap(true), s.SingleLine(true), s.MaxWidth(260), s.TextColor(s.Palette.TextMuted))
		mgo.Box().Style(s.Width(1), s.Height(12), s.NoShrink(true), s.Background(colDivider)).AccessHidden(true)
		mgo.Text(func() string { return shellCountsText(a, tab) }).
			Style(s.NoWrap(true), s.TextColor(s.Palette.TextMuted))
		mgo.Row().Style(s.Grow(1), s.Justify(s.End), s.Align(s.Center), s.Gap(8)).Children(func() {
			mgo.Show(func() bool { return a.DragCopy.Get() != nil }, func() {
				copyDataFn, copyDragOpts := dragCopyChipOptions(a)
				copyName := mgo.NewMemo(func() string {
					if dc := a.DragCopy.Get(); dc != nil {
						return shellEllipsizeMiddle(dc.Name, 16)
					}
					return ""
				})
				copyCanceling := mgo.NewMemo(func() bool {
					dc := a.DragCopy.Get()
					return dc == nil || dc.Canceling
				})
				mgo.Show(func() bool {
					dc := a.DragCopy.Get()
					return dc != nil && dc.Ready
				}, func() {
					mgo.Row().Style(styleStatusCard, s.Padding(0, 4, 0, 8), s.Gap(4)).Children(func() {
						mgo.Row().Style(s.Align(s.Center), s.Gap(5), s.Cursor(s.CursorGrab)).
							Tooltip("按住此卡片拖到资源管理器或任意应用，或按 Ctrl+V 粘贴").
							DragDataFrom(copyDataFn, copyDragOpts).
							Children(func() {
								mgo.Icon(icoCopy).Style(s.FontSize(13), s.TextColor(s.Palette.Success), s.NoShrink(true))
								mgo.Text(func() string {
									if dc := a.DragCopy.Get(); dc != nil {
										return "已复制 " + shellEllipsizeMiddle(dc.Name, 14) + "（可拖出）"
									}
									return ""
								}).Style(s.NoShrink(true), s.NoWrap(true), s.SingleLine(true), s.FontWeight(s.Medium))
							})
						mgo.Button("").Label("关闭复制卡片").Tooltip("隐藏此提示（已复制文件仍保留到退出）").
							OnClick(a.ClearCopyFiles).
							Style(styleStatusCancelButton, s.Width(20), s.Padding(0)).Children(func() {
							mgo.Icon(icoClose).Style(s.FontSize(12), s.NoShrink(true))
						})
					})
				}, func() {
					mgo.Row().Style(styleStatusCard).Children(func() {
						mgo.Icon(icoCopy).Style(s.FontSize(13), s.TextColor(s.Palette.Accent), s.NoShrink(true))
						mgo.Text(copyName.Get).Style(
							s.NoShrink(true), s.NoWrap(true), s.SingleLine(true), s.FontWeight(s.Medium),
						)
						mgo.Text(func() string {
							if dc := a.DragCopy.Get(); dc != nil {
								return shellByteAmount(dc.Written, dc.Total, false)
							}
							return ""
						}).Style(s.NoWrap(true), s.TextColor(s.Palette.TextMuted))
						mgo.ProgressBar(func() float64 {
							if dc := a.DragCopy.Get(); dc != nil {
								return shellByteProgress(dc.Written, dc.Total, false)
							}
							return 0
						}).Label("复制进度").Style(s.Width(72), s.Shrink(0))
						mgo.Button(func() string {
							if dc := a.DragCopy.Get(); dc != nil && dc.Canceling {
								return "取消中…"
							}
							return "取消"
						}).Tooltip("取消准备复制文件").
							Disabled(copyCanceling.Get).
							OnClick(a.CancelCopyFiles).
							Style(styleStatusCancelButton)
					})
				})
			})
			mgo.Show(func() bool { return a.Upload.Get() != nil }, func() {
				uploadName := mgo.NewMemo(func() string {
					if u := a.Upload.Get(); u != nil {
						if u.Name == "" {
							return "正在准备上传…"
						}
						return shellEllipsizeMiddle(u.Name, 18)
					}
					return ""
				})
				uploadTip := mgo.NewMemo(func() string {
					if u := a.Upload.Get(); u != nil {
						if u.Dest != "" {
							return u.Dest
						}
						return "上传到 " + u.Dir
					}
					return ""
				})
				uploadCount := mgo.NewMemo(func() string {
					if u := a.Upload.Get(); u != nil && u.Name != "" && u.Count > 1 {
						return fmt.Sprintf("%d/%d", u.Index, u.Count)
					}
					return ""
				})
				uploadCanceling := mgo.NewMemo(func() bool {
					u := a.Upload.Get()
					return u == nil || u.Canceling
				})
				mgo.Row().Style(styleStatusCard).Children(func() {
					mgo.Icon(icoUpload).Style(s.FontSize(13), s.TextColor(s.Palette.Accent), s.NoShrink(true))
					mgo.Text(uploadName.Get).Style(
						s.NoShrink(true), s.NoWrap(true), s.SingleLine(true), s.FontWeight(s.Medium),
					).Tooltip(uploadTip.Get)
					mgo.Show(func() bool { return uploadCount.Get() != "" }, func() {
						mgo.Text(uploadCount.Get).Style(s.NoShrink(true), s.NoWrap(true), s.TextColor(s.Palette.TextMuted))
					})
					mgo.Show(func() bool {
						u := a.Upload.Get()
						return u != nil && u.QueuedBatches > 0
					}, func() {
						mgo.Text(func() string {
							if u := a.Upload.Get(); u != nil && u.QueuedBatches > 0 {
								return fmt.Sprintf("排队 +%d", u.QueuedBatches)
							}
							return ""
						}).Style(s.NoShrink(true), s.NoWrap(true), s.FontSize(11), s.TextColor(s.Palette.Accent))
					})
					mgo.Text(func() string {
						u := a.Upload.Get()
						if u != nil && u.Name != "" {
							return shellTransferAmountWithSpeed(u.Written, u.Total, false, u.BytesPerSec)
						}
						return ""
					}).Style(s.NoWrap(true), s.TextColor(s.Palette.TextMuted))
					mgo.ProgressBar(func() float64 {
						u := a.Upload.Get()
						if u == nil || u.Name == "" {
							return -1
						}
						return shellByteProgress(u.Written, u.Total, false)
					}).Label("上传进度").Style(s.Width(72), s.Shrink(0))
					mgo.Button(func() string {
						if u := a.Upload.Get(); u != nil && u.Canceling {
							return "取消中…"
						}
						return "取消上传"
					}).Tooltip("取消当前上传").
						Disabled(uploadCanceling.Get).
						OnClick(a.CancelUpload).
						Style(styleStatusCancelButton)
				})
			})
			mgo.Show(func() bool { return a.Download.Get() != nil }, func() {
				downloadName := mgo.NewMemo(func() string {
					if d := a.Download.Get(); d != nil {
						return shellEllipsizeMiddle(d.Name, 18)
					}
					return ""
				})
				downloadTip := mgo.NewMemo(func() string {
					if d := a.Download.Get(); d != nil {
						if d.BatchDir != "" {
							return d.BatchDir
						}
						return d.Dest
					}
					return ""
				})
				downloadCount := mgo.NewMemo(func() string {
					if d := a.Download.Get(); d != nil && d.Count > 1 {
						return fmt.Sprintf("%d/%d", d.Index, d.Count)
					}
					return ""
				})
				downloadCanceling := mgo.NewMemo(func() bool {
					d := a.Download.Get()
					return d == nil || d.Canceling
				})
				mgo.Row().Style(styleStatusCard).Children(func() {
					mgo.Text(downloadName.Get).Style(
						s.NoShrink(true), s.NoWrap(true), s.SingleLine(true), s.FontWeight(s.Medium),
					).Tooltip(downloadTip.Get)
					mgo.Show(func() bool { return downloadCount.Get() != "" }, func() {
						mgo.Text(downloadCount.Get).Style(s.NoShrink(true), s.NoWrap(true), s.TextColor(s.Palette.TextMuted))
					})
					mgo.Text(func() string {
						d := a.Download.Get()
						if d != nil {
							return shellTransferAmountWithSpeed(d.Written, d.Total, d.UnknownTotal, d.BytesPerSec)
						}
						return ""
					}).Style(s.NoWrap(true), s.TextColor(s.Palette.TextMuted))
					mgo.ProgressBar(func() float64 {
						if d := a.Download.Get(); d != nil {
							return shellDownloadProgress(d)
						}
						return 0
					}).Label("下载进度").Style(s.Width(72), s.Shrink(0))
					mgo.Button(func() string {
						if d := a.Download.Get(); d != nil && d.Canceling {
							return "取消中…"
						}
						return "取消"
					}).Tooltip("取消当前下载").
						Disabled(downloadCanceling.Get).
						OnClick(a.CancelDownload).
						Style(styleStatusCancelButton)
				})
			})
		})
	})
}

func shellConnectionStatusText(a *app.App) string {
	switch a.Phase.Get() {
	case app.PhaseConnecting:
		return "连接中…"
	case app.PhaseDisconnecting:
		return "正在断开…"
	case app.PhaseConnected:
		p := a.ActiveProfile.Get()
		if p == nil {
			return "已连接 · 只读"
		}
		host := p.Host
		if strings.Contains(host, ":") && !strings.HasPrefix(host, "[") {
			host = "[" + host + "]"
		}
		return fmt.Sprintf("已连接 %s@%s:%d · 只读", p.Username, host, p.Port)
	default:
		if a.Dropped.Get() {
			return "已断开"
		}
		return "未连接"
	}
}

func shellCountsText(a *app.App, tab *app.BrowserTab) string {
	if a.Phase.Get() != app.PhaseConnected {
		return ""
	}
	switch tab.NavPhase.Get() {
	case app.NavReady, app.NavLoading:
	default:
		return ""
	}
	entries := tab.Entries.Get()
	s := fmt.Sprintf("%d 项", len(entries))
	if n := tab.Selected.Len(); n > 0 {
		s += fmt.Sprintf(" · 已选 %d 项", n)
		if totalSize, hasFiles := selectedOrdinarySize(tab, entries); hasFiles {
			s += " (" + app.FormatSize(totalSize, false) + ")"
		}
	}
	return s
}

func selectedOrdinarySize(tab *app.BrowserTab, entries []remote.Entry) (int64, bool) {
	keys := tab.Selected.PeekKeys()
	if len(keys) == 0 || len(entries) == 0 {
		return 0, false
	}
	want := make(map[string]struct{}, len(keys))
	for _, k := range keys {
		want[k] = struct{}{}
	}
	var total int64
	hasFile := false
	for i := range entries {
		if _, ok := want[entries[i].Path]; !ok {
			continue
		}
		if app.IsOrdinaryFile(entries[i]) && entries[i].Size >= 0 {
			total += entries[i].Size
			hasFile = true
		}
	}
	return total, hasFile
}

func shellDownloadAmount(d *app.DownloadState) string {
	return shellByteAmount(d.Written, d.Total, d.UnknownTotal)
}

func shellByteAmount(written, total int64, unknown bool) string {
	writtenText := app.FormatSize(written, false)
	if unknown || total < 0 {
		return writtenText + " / 未知大小"
	}
	return writtenText + " / " + app.FormatSize(total, false)
}

func shellTransferAmountWithSpeed(written, total int64, unknown bool, bps float64) string {
	base := shellByteAmount(written, total, unknown)
	if bps <= 0 {
		return base
	}
	speed := app.FormatSpeed(bps)
	if speed == "" {
		return base
	}
	extra := speed
	if !unknown && total > written {
		if eta := app.FormatETA(total-written, bps); eta != "" {
			extra += " · " + eta
		}
	}
	return base + " · " + extra
}

// shellEllipsizeMiddle shortens a long file name while keeping both the
// beginning and the extension visible. The full name is still available as
// the tooltip.
func shellEllipsizeMiddle(text string, maxRunes int) string {
	if maxRunes < 3 || len(text) <= maxRunes || utf8.RuneCountInString(text) <= maxRunes {
		return text
	}
	runes := []rune(text)
	head := (maxRunes - 1) / 2
	tail := maxRunes - 1 - head
	return string(runes[:head]) + "…" + string(runes[len(runes)-tail:])
}

func shellDownloadProgress(d *app.DownloadState) float64 {
	return shellByteProgress(d.Written, d.Total, d.UnknownTotal)
}

func shellByteProgress(written, total int64, unknown bool) float64 {
	if unknown {
		return -1
	}
	if total <= 0 {
		if written > 0 {
			return 1
		}
		return 0
	}
	ratio := float64(written) / float64(total)
	if ratio < 0 {
		return 0
	}
	if ratio > 1 {
		return 1
	}
	return ratio
}
