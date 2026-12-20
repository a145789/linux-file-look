package ui

import (
	"errors"
	"fmt"
	"math"
	"time"

	mygo "github.com/egoist/mygo"
	s "github.com/egoist/mygo/style"
	mgo "github.com/egoist/mygo/ui"
	mygovideo "github.com/egoist/mygo/ui/video"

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
)

// previewStartDownload opens the save dialog for the viewer's file. It is the
// window's startDownloadDialog; the indirection exists so tests can observe
// the button without opening a native dialog.
var previewStartDownload = func(a *app.App, v *app.Viewer) { startDownloadDialogForViewer(a, v) }

// previewController owns the video player of one viewer window.
//
// It lives as long as the viewer window's root view. A Watch on the viewer's
// Preview signal stops and closes the current player on every model change and
// opens a new one only for a ready video model. The player's Err watch reports
// playback failures back to the app; it is created in the Preview Watch's
// apply, so it belongs to that watch and is disposed before the next apply
// runs. The token and open-sequence checks make a late callback from an old
// player harmless even then.
type previewController struct {
	v *app.Viewer

	// Fullscreen mirrors whether the window was put in full screen for the
	// video. Esc leaves it.
	Fullscreen *mgo.Signal[bool]
	// Player is the open player, or nil. The video controls bind to it.
	Player *mgo.Signal[*mgo.VideoPlayer]

	player  *mgo.VideoPlayer
	token   string
	openSeq uint64
	closed  bool

	// Seams used by tests; production keeps the defaults set in
	// newPreviewController.
	openURL       func(string) (*mgo.VideoPlayer, error)
	reportFailure func(token string, err error)
	setFullScreen func(on bool)
}

// newPreviewController creates the controller for one viewer window and starts
// following that viewer's Preview signal. It must be called on the main thread
// while the viewer root view is being made, as the Watches and the cleanup
// belong to the component that is current there.
func newPreviewController(v *app.Viewer) *previewController {
	c := &previewController{
		v:             v,
		Fullscreen:    mgo.NewSignal(false),
		Player:        mgo.NewSignal[*mgo.VideoPlayer](nil),
		openURL:       mygovideo.OpenURL,
		reportFailure: v.PlaybackFailed,
		setFullScreen: func(on bool) {
			// CurrentWindow is nil outside a live window (a Tester, or after
			// the window is gone), where there is nothing to switch.
			if w := mygo.CurrentWindow(); w != nil {
				w.SetFullScreen(on)
			}
		},
	}
	mgo.Watch(func() *app.PreviewModel {
		return v.Preview.Get()
	}, func(cur, prev *app.PreviewModel) {
		c.applyPreview(cur)
	})
	mgo.OnCleanup(c.Close)
	return c
}

// applyPreview reconciles the player with a newly published preview model. It
// runs in the Preview Watch's apply on the main thread.
func (c *previewController) applyPreview(cur *app.PreviewModel) {
	if c.closed {
		return
	}
	// Every new model invalidates the previous player first: switched file,
	// loading, error, idle, or a new video. Pause then Close stops sound at
	// once and releases the system player.
	c.stopPlayer()
	if c.Fullscreen.Peek() {
		c.ExitFullscreen()
	}
	if cur == nil || cur.Phase != app.PreviewReady || cur.Kind != app.PreviewVideo || cur.Token == "" || cur.VideoURL == "" {
		return
	}
	open := c.openURL
	if open == nil {
		open = mygovideo.OpenURL
	}
	p, err := open(cur.VideoURL)
	if err != nil {
		if p != nil {
			p.Pause()
			p.Close()
		}
		c.fail(cur.Token, err)
		return
	}
	if p == nil {
		c.fail(cur.Token, errors.New("video: no player was opened"))
		return
	}
	p.SetVolume(previewDefaultVolume)
	c.openSeq++
	seq := c.openSeq
	c.player = p
	c.token = cur.Token
	token := cur.Token
	// Created in this apply: it belongs to the Preview Watch and is disposed
	// before apply runs again. handlePlayerError also checks seq, token and
	// player identity before reporting anything.
	mgo.Watch(p.Err, func(err, _ error) {
		c.handlePlayerError(seq, token, p, err)
	})
	c.Player.Set(p)
}

// stopPlayer invalidates the current player at once and then pauses and closes
// it. It may be called when there is no player.
func (c *previewController) stopPlayer() {
	c.openSeq++
	p := c.player
	c.player = nil
	c.token = ""
	if p != nil {
		p.Pause()
		p.Close()
	}
	c.Player.Set(nil)
}

// handlePlayerError reports a player's playback error to the app only if that
// player, its token and its open generation are still the current ones.
func (c *previewController) handlePlayerError(seq uint64, token string, p *mgo.VideoPlayer, err error) {
	if err == nil || c.closed || p == nil {
		return
	}
	if seq != c.openSeq || c.player != p || c.token == "" || c.token != token {
		return
	}
	c.fail(token, err)
}

func (c *previewController) fail(token string, err error) {
	if c.reportFailure != nil {
		c.reportFailure(token, err)
	}
}

// ownsPlayer reports whether p is the player opened for token, i.e. the video
// controls may show it instead of the preparing placeholder.
func (c *previewController) ownsPlayer(p *mgo.VideoPlayer, token string) bool {
	return p != nil && c.player == p && token != "" && c.token == token
}

// Close stops and closes the current player, clears the current token and
// leaves full screen. It is safe to call more than once, and is called from
// the viewer root cleanup.
func (c *previewController) Close() {
	if c == nil {
		return
	}
	c.closed = true
	c.stopPlayer()
	c.ExitFullscreen()
}

// ToggleFullscreen enters full screen for a ready video preview or leaves it
// when already full screen. Outside a live video preview it does nothing.
func (c *previewController) ToggleFullscreen() {
	if c == nil || c.closed {
		return
	}
	if c.Fullscreen.Peek() {
		c.ExitFullscreen()
		return
	}
	cur := c.v.Preview.Peek()
	if cur == nil || cur.Phase != app.PreviewReady || cur.Kind != app.PreviewVideo || !c.ownsPlayer(c.player, cur.Token) {
		return
	}
	if c.setFullScreen != nil {
		c.setFullScreen(true)
	}
	c.Fullscreen.Set(true)
}

// ExitFullscreen restores the window when the preview put it in full screen.
// It is a no-op otherwise, and safe to call repeatedly (Esc calls it too).
func (c *previewController) ExitFullscreen() {
	if c == nil || !c.Fullscreen.Peek() {
		return
	}
	if c.setFullScreen != nil {
		c.setFullScreen(false)
	}
	c.Fullscreen.Set(false)
}

// formatDuration renders a playback time as mm:ss, or h:mm:ss from an hour on.
// A zero or negative duration is unknown and shows as "--:--".
func formatDuration(d time.Duration) string {
	if d <= 0 {
		return "--:--"
	}
	total := int64(d / time.Second)
	h := total / 3600
	m := (total % 3600) / 60
	sec := total % 60
	if h > 0 {
		return fmt.Sprintf("%d:%02d:%02d", h, m, sec)
	}
	return fmt.Sprintf("%02d:%02d", m, sec)
}

// seekGuard keeps the progress slider and the player's position in step
// without feedback loops. All methods run on the main thread.
//
// While the slider is held, or briefly after it was released or stepped by
// the keyboard, or within previewSeekProtect of a seek, position updates do
// not move it. A position update that does move it marks the following slider
// change as a mirror, so the slider Watch does not seek the player again.
type seekGuard struct {
	holding   bool
	protected bool
	syncing   bool
	mirrored  float64
	gen       uint64
	lastSeek  time.Time
}

// press notes a primary press (or finger) on the slider.
func (g *seekGuard) press() {
	g.holding = true
	g.protected = true
	g.gen++
}

// release notes the press ending and returns the generation of the grace
// period that follows; expire with that generation ends it unless extended.
func (g *seekGuard) release() uint64 {
	g.holding = false
	g.protected = true
	g.gen++
	return g.gen
}

// hold starts a protection period for a keyboard step on the slider.
func (g *seekGuard) hold() uint64 {
	g.protected = true
	g.gen++
	return g.gen
}

// expire ends the protection period started with gen, unless the slider is
// still held or a newer period replaced it.
func (g *seekGuard) expire(gen uint64) {
	if gen == g.gen && !g.holding {
		g.protected = false
	}
}

// position decides whether a player position should move the slider. It
// returns the value to set and true when it should.
func (g *seekGuard) position(now time.Time, pos, slider float64) (float64, bool) {
	if g.holding || g.protected {
		return 0, false
	}
	if !g.lastSeek.IsZero() && now.Sub(g.lastSeek) < previewSeekProtect {
		return 0, false
	}
	if pos < 0 || math.IsNaN(pos) {
		pos = 0
	}
	if math.Abs(pos-slider) <= previewSeekSlack {
		return 0, false
	}
	g.syncing = true
	g.mirrored = pos
	return pos, true
}

// slider reports whether a change of the slider's value came from the user (or
// assistive technology) and should be sent to the player. A change that only
// mirrors the position the guard itself wrote is consumed here and ignored.
func (g *seekGuard) slider(v float64) bool {
	if g.syncing {
		g.syncing = false
		if v == g.mirrored {
			return false
		}
	}
	return true
}

// markSeek records when the user last seeked.
func (g *seekGuard) markSeek(now time.Time) {
	g.lastSeek = now
}

// viewerRootFor returns the root view function for one independent preview
// window. The manager wraps it to close the native window; onClosed (optional)
// removes the manager's mapping before the viewer is closed.
func viewerRootFor(a *app.App, v *app.Viewer, onClosed func()) func() {
	return func() {
		c := mgo.Current()
		applyExplorerTheme(c)
		ctrl := newPreviewController(v)
		mgo.OnCleanup(func() {
			if onClosed != nil {
				onClosed()
			}
			ctrl.Close()
			v.Close()
		})
		mgo.Shortcut(0, mgo.KeyEscape, func() {
			if ctrl.Fullscreen.Peek() {
				ctrl.ExitFullscreen()
			}
		})
		previewPane(a, v, ctrl)
	}
}

// previewPane is the viewer window: a compact file identity header above a
// calm, read-only content surface. It fills the whole window.
func previewPane(a *app.App, v *app.Viewer, c *previewController) {
	mgo.Column().Style(
		s.Width(s.Fill), s.Height(s.Fill), s.Background(colPreviewBg),
	).Children(func() {
		previewHeader(a, v)
		mgo.Box().Style(s.Width(s.Fill), s.Grow(1), s.MinHeight(0)).Children(func() {
			mgo.DynamicOn(func() *app.PreviewModel {
				return v.Preview.Get()
			}, func(p *app.PreviewModel) {
				previewContent(a, v, c, p)
			})
		})
	})
}

type previewHeaderKey struct {
	hasEntry bool
	name     string
}

// previewHeader shows the file identity: a type icon, name, type/size line,
// a download action for ready content and a quiet read-only badge.
func previewHeader(a *app.App, v *app.Viewer) {
	headerName := func() string {
		if p := v.Preview.Get(); p != nil && p.HasEntry && p.Name != "" {
			return p.Name
		}
		return "预览"
	}
	mgo.Row().Style(
		s.Width(s.Fill), s.NoShrink(true), s.Gap(10), s.Align(s.Center), s.Padding(10, 14),
		s.Background(colPreviewBg),
		s.BorderWidth(0, 0, 1, 0), s.BorderColor(colDivider),
	).Children(func() {
		mgo.DynamicOn(func() previewHeaderKey {
			p := v.Preview.Get()
			if p == nil || !p.HasEntry || p.Name == "" {
				return previewHeaderKey{}
			}
			return previewHeaderKey{hasEntry: true, name: p.Name}
		}, func(k previewHeaderKey) {
			mgo.Box().Style(
				s.Width(36), s.Height(36), s.Radius(9), s.NoShrink(true),
				s.Align(s.Center), s.Justify(s.Center),
				s.Background(func() s.Color {
					if k.hasEntry {
						return colTileBg
					}
					return colAccentSoft
				}),
			).Children(func() {
				if !k.hasEntry {
					mgo.Icon(icoPanelRight).Style(s.FontSize(18), s.TextColor(s.Palette.Accent), s.NoShrink(true))
					return
				}
				fileVisualByName(k.name, 24)
			})
		})
		mgo.Column().Style(s.Grow(1), s.MinWidth(0), s.Gap(1)).Children(func() {
			mgo.Text(headerName).Style(
				s.Width(s.Fill), s.FontWeight(s.Semibold), s.SingleLine(true), s.NoWrap(true),
			).Tooltip(headerName)
			mgo.Show(func() bool {
				p := v.Preview.Get()
				return p != nil && p.HasEntry
			}, func() {
				mgo.Text(func() string {
					p := v.Preview.Get()
					if p == nil {
						return ""
					}
					sub := app.FormatSize(p.Size, false)
					if p.TypeLabel != "" {
						sub = p.TypeLabel + " · " + sub
					}
					if p.Kind == app.PreviewImage && p.ImageWidth > 0 && p.ImageHeight > 0 {
						sub += fmt.Sprintf(" · %d × %d", p.ImageWidth, p.ImageHeight)
					}
					return sub
				}).Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted), s.Width(s.Fill), s.SingleLine(true))
			})
		})
		// Download is available from the header for ready content too; the
		// unsupported and error states below carry their own button.
		mgo.Show(func() bool {
			p := v.Preview.Get()
			return p != nil && p.HasEntry && p.CanDownload
		}, func() {
			mgo.Button("").Label("下载此文件").Tooltip("下载到本地…").
				Disabled(func() bool {
					return a.Phase.Get() != app.PhaseConnected || a.Download.Get() != nil
				}).
				OnClick(func() { previewStartDownload(a, v) }).
				Style(styleGhostIconButton).Children(func() {
				mgo.Icon(icoDownload).Style(s.FontSize(17), s.NoShrink(true))
			})
		})
		mgo.Row().Style(
			s.Height(22), s.Padding(0, 7), s.Gap(4), s.Align(s.Center), s.NoShrink(true),
			s.Background(colAccentTint), s.Radius(6),
		).Children(func() {
			mgo.Icon(icoLock).Style(s.FontSize(11), s.TextColor(s.Palette.Accent), s.NoShrink(true))
			mgo.Text("只读").Style(
				s.FontSize(11), s.FontWeight(s.Medium), s.TextColor(s.Palette.Accent), s.NoWrap(true),
			)
		}).Tooltip("预览为只读，不会修改远程文件")
	})
}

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
		mgo.Column().Style(previewCenterStyle(), s.Gap(12)).Children(func() {
			mgo.Box().Style(
				s.Width(56), s.Height(56), s.Radius(16), s.Background(colAccentSoft),
				s.Align(s.Center), s.Justify(s.Center),
			).Children(func() {
				mgo.Spinner().Label("正在加载")
			})
			mgo.Text("正在加载…").Style(s.FontSize(13), s.TextColor(s.Palette.TextMuted))
		})
	case app.PreviewUnsupported:
		previewUnsupportedView(a, v, p)
	case app.PreviewError:
		previewErrorView(a, v, p)
	case app.PreviewReady:
		switch p.Kind {
		case app.PreviewText:
			previewTextView(p)
		case app.PreviewImage:
			previewImageView(p)
		case app.PreviewVideo:
			previewVideoView(c, p)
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
			"选择一个文件以预览", "支持文本、图片和视频预览。预览全程只读，不会修改远程文件。", s.Color{}, nil)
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
	// Video failures are not retried from the pane: the player reported them
	// and the app marks them as not retryable. Guard the kind as well so a
	// video error never offers "retry".
	canRetry := p.CanRetry && p.Kind != app.PreviewVideo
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

func previewTextView(p *app.PreviewModel) {
	if p.Empty {
		previewStateView(icoFileOutline, s.Palette.Accent, colAccentSoft,
			"空文件", "这个文件没有可显示的内容。", s.Color{}, nil)
		return
	}
	mgo.Column().Style(s.Width(s.Fill), s.Grow(1), s.MinHeight(0), s.Gap(0)).Children(func() {
		if p.Truncated {
			mgo.Row().Style(
				s.Width(s.Fill), s.NoShrink(true), s.Padding(8, 14), s.Gap(8), s.Align(s.Center),
				s.Background(colBannerWarnBg), s.BorderWidth(0, 0, 1, 0), s.BorderColor(colDivider),
			).Children(func() {
				mgo.Icon(icoAlertTriangle).Style(s.FontSize(14), s.TextColor(s.Palette.Warning), s.NoShrink(true))
				mgo.Text("仅显示前 256 KiB，内容已截断").Style(s.FontSize(12), s.TextColor(s.Palette.Warning))
			})
		}
		previewTextArea(p.Text)
	})
}

// previewTextArea is the read-only text view: monospaced, unwrapped, selectable
// text in a container that scrolls both ways for long lines and long files.
func previewTextArea(text string) mgo.Element {
	return mgo.Box().Style(
		s.Width(s.Fill), s.Grow(1), s.MinHeight(0),
		s.Overflow(s.ScrollBoth), s.Padding(14, 16), s.Background(colCodeBg),
	).Label("文本内容").Children(func() {
		mgo.Text(text).Style(
			s.Font("monospace"), s.NoWrap(true), s.FontSize(13),
			s.LineHeight(1.55), s.NoShrink(true),
		).Selectable()
	})
}

func previewImageView(p *app.PreviewModel) {
	if p.Image == nil {
		previewMessageView("图片无法显示")
		return
	}
	label := "图片预览"
	if p.Name != "" {
		label = p.Name + " 图片预览"
	}
	mgo.Box().Style(
		s.Width(s.Fill), s.Grow(1), s.MinHeight(0), s.Padding(12), s.Background(colPreviewBg),
	).Children(func() {
		mgo.Box().Style(
			s.Width(s.Fill), s.Height(s.Fill), s.Radius(8), s.Overflow(s.Clip),
			s.Background(colPreviewCanvasBg), s.BorderWidth(1), s.BorderColor(colDivider),
		).Children(func() {
			mgo.Image(p.Image).Fit(mgo.Contain).
				Style(s.Width(s.Fill), s.Height(s.Fill)).Label(label)
		})
	})
}

// previewVideoView shows the player for the current model. The player signal
// is nil between publishing a video model and the controller opening it, and
// briefly out of step while a model change is being applied; those moments
// show the preparing placeholder.
func previewVideoView(c *previewController, m *app.PreviewModel) {
	mgo.DynamicOn(func() *mgo.VideoPlayer {
		return c.Player.Get()
	}, func(p *mgo.VideoPlayer) {
		if !c.ownsPlayer(p, m.Token) {
			mgo.Column().Style(previewCenterStyle(), s.Gap(12)).Children(func() {
				mgo.Box().Style(
					s.Width(56), s.Height(56), s.Radius(16), s.Background(colAccentSoft),
					s.Align(s.Center), s.Justify(s.Center),
				).Children(func() {
					mgo.Spinner().Label("正在准备视频")
				})
				mgo.Text("正在准备视频…").Style(s.FontSize(13), s.TextColor(s.Palette.TextMuted))
			})
			return
		}
		previewVideoPlayer(c, p)
	})
}

// previewVideoPlayer places the video on a dark rounded stage above a compact
// media-control card that fits the viewer window.
func previewVideoPlayer(c *previewController, p *mgo.VideoPlayer) {
	mgo.Column().Style(
		s.Width(s.Fill), s.Grow(1), s.MinHeight(0), s.Gap(8), s.Padding(12), s.Background(colPreviewBg),
	).Children(func() {
		mgo.Box().Style(
			s.Width(s.Fill), s.Grow(1), s.MinHeight(0), s.Radius(10), s.Overflow(s.Clip),
			s.Background(colVideoStage), s.BorderWidth(1), s.BorderColor(colVideoStageBorder),
			s.Align(s.Center), s.Justify(s.Center),
		).Children(func() {
			mgo.Video(p).Fit(mgo.Contain).
				Style(s.Width(s.Fill), s.Height(s.Fill), s.Background(colVideoStage)).
				Label("视频预览")
		})
		mgo.Show(func() bool { return !p.Ready() }, func() {
			mgo.Row().Style(
				s.Width(s.Fill), s.NoShrink(true), s.Gap(8), s.Align(s.Center), s.Justify(s.Center),
			).Children(func() {
				mgo.Spinner().Label("正在加载视频")
				mgo.Text("正在加载视频…").Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
			})
		})
		mgo.Show(func() bool { return p.Ready() && p.Buffering() }, func() {
			mgo.Row().Style(
				s.Width(s.Fill), s.NoShrink(true), s.Gap(8), s.Align(s.Center), s.Justify(s.Center),
			).Children(func() {
				mgo.Spinner().Label("视频缓冲中")
				mgo.Text("缓冲中…").Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
			})
		})
		previewVideoControls(c, p)
	})
}

// previewVideoControls builds the transport controls for p: play/pause,
// position slider with time, volume slider, mute and full screen. Its signals
// and Watches belong to the DynamicOn branch showing p and go with it when the
// player is replaced or closed.
func previewVideoControls(c *previewController, p *mgo.VideoPlayer) {
	ctx := mgo.Current()
	seek := mgo.NewSignal(0.0)
	volume := mgo.NewSignal(previewInitialVolume(p))
	muted := mgo.NewSignal(p.Muted())
	var guard seekGuard
	started := false

	// The player's position moves the slider when the user is not scrubbing
	// and no seek is in its protection window.
	mgo.Watch(func() time.Duration {
		return p.Position()
	}, func(pos, _ time.Duration) {
		if v, ok := guard.position(ctx.Now(), pos.Seconds(), seek.Peek()); ok {
			seek.Set(v)
		}
	})
	// A slider change that is not the guard mirroring the position is a seek.
	mgo.Watch(seek.Get, func(v, _ float64) {
		if !started {
			// Watch applies once as it is made; the initial zero is no seek.
			started = true
			return
		}
		if !guard.slider(v) {
			return
		}
		dur := p.Duration()
		if dur <= 0 {
			return
		}
		guard.markSeek(ctx.Now())
		d := time.Duration(v * float64(time.Second))
		if d < 0 {
			d = 0
		}
		if d > dur {
			d = dur
		}
		p.Seek(d)
	})
	mgo.Watch(volume.Get, func(v, _ float64) {
		p.SetVolume(v)
	})

	// OnPress runs before the slider's own pointer handler, and its release
	// before the release handler. Holding keeps the position from moving the
	// slider; after release a short grace keeps it still until the seek lands.
	onPress := func(down bool) {
		if down {
			guard.press()
			return
		}
		gen := guard.release()
		ctx.After(previewReleaseGrace, func() { guard.expire(gen) })
	}
	// OnKey runs before the slider's own handler; returning false lets the
	// slider apply its step, Home or End. The grace keeps stale positions from
	// pulling the knob back right after the step.
	onKey := func(ev mgo.KeyEvent) bool {
		if ev.Mods != 0 {
			return false
		}
		switch ev.Key {
		case mgo.KeyLeft, mgo.KeyRight, mgo.KeyUp, mgo.KeyDown, mgo.KeyHome, mgo.KeyEnd, mgo.KeyPageUp, mgo.KeyPageDown:
			if p.Duration() <= 0 {
				return false
			}
			gen := guard.hold()
			ctx.After(previewKeyGrace, func() { guard.expire(gen) })
		}
		return false
	}

	mgo.Column().Style(
		s.Width(s.Fill), s.NoShrink(true), s.Gap(8), s.Padding(8, 10), s.Radius(10),
		s.Background(s.Palette.Surface), s.BorderWidth(1), s.BorderColor(colDivider),
	).Children(func() {
		// Row 1: play/pause, progress, current/total time.
		mgo.Row().Style(s.Width(s.Fill), s.Gap(10), s.Align(s.Center)).Children(func() {
			mgo.Button("").Label(func() string {
				if p.IsPlaying() {
					return "暂停"
				}
				return "播放"
			}).Tooltip("播放或暂停").OnClick(func() {
				if p.Playing() {
					p.Pause()
				} else {
					p.Play()
				}
			}).Style(
				s.Width(34), s.Height(34), s.Padding(0), s.Shrink(0), s.Align(s.Center), s.Justify(s.Center),
				s.Radius(17), s.BorderWidth(0), s.Background(s.Palette.Accent), s.TextColor(s.Palette.AccentText),
				s.Hover(s.Background(s.Palette.AccentHover)), s.Pressed(s.Background(s.Palette.AccentPressed)),
			).Children(func() {
				mgo.Icon(func() *mgo.SVG {
					if p.IsPlaying() {
						return icoPause
					}
					return icoPlay
				}).Style(s.FontSize(15), s.NoShrink(true))
			})
			mgo.DynamicOn(func() float64 {
				if d := p.Duration().Seconds(); d > 0 {
					return d
				}
				return 0.001
			}, func(hi float64) {
				mgo.Slider(seek, 0, hi).Label("播放进度").
					Tooltip("拖动或使用方向键调整播放位置").
					Disabled(func() bool { return p.Duration() <= 0 }).
					Style(s.Grow(1), s.MinWidth(80)).
					OnPress(onPress).
					OnKey(onKey)
			})
			mgo.Text(func() string {
				pos := p.Position()
				posText := "00:00"
				if pos > 0 {
					posText = formatDuration(pos)
				}
				return posText + " / " + formatDuration(p.Duration())
			}).Style(
				s.Font("monospace"), s.FontSize(12), s.TextColor(s.Palette.TextMuted),
				s.NoWrap(true), s.NoShrink(true),
			)
		})
		// Row 2: mute, volume, full screen.
		mgo.Row().Style(s.Width(s.Fill), s.Gap(8), s.Align(s.Center)).Children(func() {
			mgo.Button("").Label(func() string {
				if muted.Get() {
					return "取消静音"
				}
				return "静音"
			}).Tooltip("静音或取消静音").OnClick(func() {
				// Muted() reads a plain field; the signal mirrors it so the
				// button's label follows the click.
				next := !muted.Peek()
				p.SetMuted(next)
				muted.Set(next)
			}).Style(styleGhostIconButton, s.Width(28), s.Height(28)).Children(func() {
				mgo.Icon(func() *mgo.SVG {
					if muted.Get() {
						return icoMute
					}
					return icoVolume
				}).Style(s.FontSize(17), s.NoShrink(true))
			})
			mgo.Slider(volume, 0, 1).Label("音量").Tooltip("调节音量").
				Style(s.Width(88), s.NoShrink(true))
			mgo.Spacer()
			mgo.Button("").Label(func() string {
				if c.Fullscreen.Get() {
					return "退出全屏"
				}
				return "全屏"
			}).Tooltip("切换全屏（Esc 退出）").OnClick(func() {
				c.ToggleFullscreen()
			}).Style(styleGhostIconButton, s.Width(28), s.Height(28)).Children(func() {
				mgo.Icon(func() *mgo.SVG {
					if c.Fullscreen.Get() {
						return icoExitFullscreen
					}
					return icoFullscreen
				}).Style(s.FontSize(16), s.NoShrink(true))
			})
		})
	})
}

func previewInitialVolume(p *mgo.VideoPlayer) float64 {
	v := p.Volume()
	if math.IsNaN(v) {
		return previewDefaultVolume
	}
	return min(max(v, 0), 1)
}
