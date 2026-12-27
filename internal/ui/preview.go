package ui

import (
	"fmt"
	"time"

	s "github.com/egoist/mygo/style"
	mgo "github.com/egoist/mygo/ui"

	"linux-file-look/internal/app"
)

const (
	// previewDefaultVolume is the level a freshly opened video starts at.
	previewDefaultVolume = 0.8
	// previewSeekSlack is how far the slider may drift from the player's
	// position before the position moves it back.
	previewSeekSlack = 0.05
	// previewSeekProtect is how long after a user seek position updates leave
	// the slider alone, so a late position from before the seek cannot pull
	// the knob back.
	previewSeekProtect = 300 * time.Millisecond
	// previewReleaseGrace keeps a released slider protected a little longer,
	// so the widget's last value is seeked and the player has caught up.
	previewReleaseGrace = 250 * time.Millisecond
	// previewKeyGrace is the same protection after a keyboard step.
	previewKeyGrace = 300 * time.Millisecond
	// previewVideoBufferingDelay waits past VideoPlayer.Position's 250 ms
	// tick before showing the buffering indicator, so fast seeks do not
	// flicker and a stuck Media Foundation VideoBuffering state clears once
	// playback progresses.
	previewVideoBufferingDelay = 600 * time.Millisecond
)

// previewStartDownload opens the save dialog for the viewer's file. It is the
// window's startDownloadDialog; the indirection exists so tests can observe
// the button without opening a native dialog.
var previewStartDownload = func(a *app.App, v *app.Viewer) { startDownloadDialogForViewer(a, v) }

// previewCenterStyle is the style shared by the neutral states: fill the area
// left below the header and center their content.
func previewCenterStyle() s.Attr {
	return s.Of(
		s.Width(s.Fill), s.Grow(1), s.MinHeight(0),
		s.Align(s.Center), s.Justify(s.Center), s.Padding(24), s.Background(colPreviewBg),
	)
}

// previewStateView lays out an empty, unsupported or error state with the
// same icon-tile hierarchy as the file pane.
func previewStateView(icon *mgo.SVG, iconFg, iconBg s.Color, title, description string, descColor s.Color, actions func()) {
	mgo.Column().Style(previewCenterStyle()).Children(func() {
		mgo.Column().Style(
			s.Width(s.Fill), s.MaxWidth(310), s.Align(s.Center), s.Gap(8),
		).Children(func() {
			mgo.Box().Style(
				s.Width(64), s.Height(64), s.Radius(16), s.Background(iconBg),
				s.Align(s.Center), s.Justify(s.Center), s.MarginBottom(4), s.NoShrink(true),
			).Children(func() {
				mgo.Icon(icon).Style(s.FontSize(30), s.TextColor(iconFg), s.NoShrink(true))
			})
			if title != "" {
				mgo.Text(title).Style(
					s.FontSize(15), s.FontWeight(s.Semibold), s.TextAlign(s.Center), s.LineHeight(1.4), s.Width(s.Fill),
				)
			}
			if description != "" {
				if !descColor.IsSet() {
					descColor = s.Palette.TextMuted
				}
				mgo.Text(description).Style(
					s.FontSize(12.5), s.TextColor(descColor), s.TextAlign(s.Center),
					s.LineHeight(1.5), s.Width(s.Fill),
				)
			}
			if actions != nil {
				mgo.Box().Style(s.MarginTop(6)).Children(func() {
					mgo.Row().Style(s.Gap(8), s.Justify(s.Center), s.Wrap(true), s.Align(s.Center)).Children(actions)
				})
			}
		})
	})
}

// previewImageNavControls renders the previous / index / next controls for
// sibling images inside an image viewer toolbar.
func previewImageNavControls(v *app.Viewer) {
	mgo.Button("").Label("上一张").Tooltip("上一张图片（←）").
		Disabled(func() bool { return !v.ImageNav.Get().HasPrev }).
		OnClick(func() { v.StepImage(-1) }).
		Style(styleGhostIconButton, s.Width(28), s.Height(28)).Children(func() {
		mgo.Icon(icoBack).Style(s.FontSize(14), s.NoShrink(true))
	})
	mgo.Text(func() string {
		nav := v.ImageNav.Get()
		return fmt.Sprintf("%d / %d", nav.Index+1, nav.Total)
	}).Style(
		s.FontSize(12), s.TextColor(s.Palette.TextMuted),
		s.NoWrap(true), s.Padding(0, 2),
	)
	mgo.Button("").Label("下一张").Tooltip("下一张图片（→）").
		Disabled(func() bool { return !v.ImageNav.Get().HasNext }).
		OnClick(func() { v.StepImage(1) }).
		Style(styleGhostIconButton, s.Width(28), s.Height(28)).Children(func() {
		mgo.Icon(icoForward).Style(s.FontSize(14), s.NoShrink(true))
	})
}

// previewImageNavBar renders the sibling image navigation bar above loading or
// error views so users can still step past slow or broken images.
func previewImageNavBar(v *app.Viewer) {
	if v == nil || v.ImageNav == nil {
		return
	}
	mgo.Show(func() bool { return v.ImageNav.Get().Total > 1 }, func() {
		mgo.Row().Style(
			s.Width(s.Fill), s.NoShrink(true), s.Padding(6, 12), s.Gap(6), s.Align(s.Center),
			s.Background(colPreviewBg), s.BorderWidth(0, 0, 1, 0), s.BorderColor(colDivider),
		).Children(func() {
			previewImageNavControls(v)
		})
	})
}

// previewContent builds the branch for one preview model. It runs inside a
// DynamicOn, so it may use plain Go control flow, and must read p or Peek
// signals only: the model pointer is the key that remakes it.
func previewContent(a *app.App, v *app.Viewer, c *previewController, p *app.PreviewModel) {
	if p == nil {
		previewMessageView("选择一个文件以预览")
		return
	}
	switch p.Phase {
	case app.PreviewIdle:
		msg := p.Message
		if msg == "" {
			msg = "选择一个文件以预览"
		}
		previewMessageView(msg)
	case app.PreviewLoading:
		renderLoading := func() {
			mgo.Column().Style(previewCenterStyle(), s.Gap(12)).Children(func() {
				mgo.Box().Style(
					s.Width(56), s.Height(56), s.Radius(16), s.Background(colAccentSoft),
					s.Align(s.Center), s.Justify(s.Center),
				).Children(func() {
					mgo.Spinner().Label("正在加载")
				})
				mgo.Text("正在加载…").Style(s.FontSize(13), s.TextColor(s.Palette.TextMuted))
			})
		}
		if p.Kind == app.PreviewImage {
			mgo.Column().Style(s.Width(s.Fill), s.Grow(1), s.MinHeight(0), s.Background(colPreviewBg)).Children(func() {
				previewImageNavBar(v)
				renderLoading()
			})
		} else {
			renderLoading()
		}
	case app.PreviewUnsupported:
		previewUnsupportedView(a, v, p)
	case app.PreviewError:
		if p.Kind == app.PreviewImage {
			mgo.Column().Style(s.Width(s.Fill), s.Grow(1), s.MinHeight(0), s.Background(colPreviewBg)).Children(func() {
				previewImageNavBar(v)
				previewErrorView(a, v, p)
			})
		} else {
			previewErrorView(a, v, p)
		}
	case app.PreviewReady:
		switch p.Kind {
		case app.PreviewText:
			previewTextView(a, v, p)
		case app.PreviewImage:
			previewImageView(a, v, p)
		case app.PreviewVideo:
			previewVideoView(c, p)
		case app.PreviewAudio:
			previewAudioView(c, p)
		default:
			msg := p.Message
			if msg == "" {
				msg = "暂不支持预览此类型"
			}
			previewMessageView(msg)
		}
	default:
		msg := p.Message
		if msg == "" {
			msg = "选择一个文件以预览"
		}
		previewMessageView(msg)
	}
}

// previewMessageView shows a neutral, centered message.
func previewMessageView(msg string) {
	if msg == "" || msg == "选择一个文件以预览" {
		previewStateView(icoPanelRight, s.Palette.Accent, colAccentSoft,
			"选择一个文件以预览", "支持文本、图片、视频和音频预览。预览全程只读，不会修改远程文件。", s.Color{}, nil)
		return
	}
	previewStateView(icoInfo, s.Palette.Accent, colAccentSoft, msg, "", s.Color{}, nil)
}

// previewDownloadButton is the "download to local" action of unsupported and
// error states. It stays disabled while the app cannot download the file
// (busy download, disconnected, or non-ordinary entry).
func previewDownloadButton(a *app.App, v *app.Viewer) mgo.Element {
	return mgo.Button("").Label("下载到本地…").Tooltip("下载当前文件到本地").
		Disabled(func() bool {
			p := v.Preview.Get()
			return p == nil || !p.CanDownload ||
				a.Phase.Get() != app.PhaseConnected || a.Download.Get() != nil
		}).
		OnClick(func() { previewStartDownload(a, v) }).
		Style(styleCompactSecondary).Children(func() {
		mgo.Icon(icoDownload).Style(s.FontSize(15), s.NoShrink(true))
		mgo.Text("下载到本地…").Style(s.NoWrap(true), s.FontWeight(s.Medium))
	})
}

func previewUnsupportedView(a *app.App, v *app.Viewer, p *app.PreviewModel) {
	msg := p.Message
	if msg == "" {
		msg = "不支持预览此类型"
	}
	description := "此文件类型无法在应用内预览，可下载到本地后使用其他应用打开。"
	previewStateView(icoFileQuestion, s.Palette.Accent, colAccentSoft, msg, description, s.Color{}, func() {
		if p.CanDownload {
			previewDownloadButton(a, v)
		}
	})
}

func previewErrorView(a *app.App, v *app.Viewer, p *app.PreviewModel) {
	msg := p.Message
	if msg == "" {
		msg = "预览失败"
	}
	// Video and audio failures are not retried from the pane: the player
	// reported them and the app marks them as not retryable. Guard the kind as
	// well so a media error never offers "retry".
	canRetry := p.CanRetry && p.Kind != app.PreviewVideo && p.Kind != app.PreviewAudio
	previewStateView(icoAlertCircle, s.Palette.Danger, colDangerSoft,
		"无法预览此文件", msg, s.Palette.Danger, func() {
			if canRetry {
				compactPrimaryButton("重试", func() { v.Retry() }).Tooltip("重试预览")
			}
			if p.CanDownload {
				previewDownloadButton(a, v)
			}
		})
}
