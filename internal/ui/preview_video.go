package ui

import (
	"math"
	"time"

	s "github.com/egoist/mygo/style"
	mgo "github.com/egoist/mygo/ui"

	"linux-file-look/internal/app"
)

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
		previewVideoPlayer(c, p, c.v)
	})
}

// previewVideoPlayer places the video on a dark rounded stage above a compact
// media-control card that fits the viewer window.
func previewVideoPlayer(c *previewController, p *mgo.VideoPlayer, v *app.Viewer) {
	ctx := mgo.Current()
	showBuffering := mgo.NewSignal(false)
	var stallTimer func()
	cancelStallTimer := func() {
		if stallTimer != nil {
			stallTimer()
			stallTimer = nil
		}
	}
	mgo.OnCleanup(cancelStallTimer)
	type videoBufferingKey struct {
		ready     bool
		buffering bool
		playing   bool
		ended     bool
		pos       time.Duration
	}
	mgo.Watch(func() videoBufferingKey {
		return videoBufferingKey{
			ready:     p.Ready(),
			buffering: p.Buffering(),
			playing:   p.IsPlaying(),
			ended:     p.Ended(),
			pos:       p.Position(),
		}
	}, func(cur, _ videoBufferingKey) {
		cancelStallTimer()
		showBuffering.Set(false)
		if !cur.ready || !cur.buffering || !cur.playing || cur.ended {
			return
		}
		stallTimer = ctx.After(previewVideoBufferingDelay, func() {
			stallTimer = nil
			stillStalled := mgo.Untrack(func() bool {
				return p.Ready() && p.Buffering() && p.IsPlaying() && !p.Ended()
			})
			if stillStalled {
				showBuffering.Set(true)
			}
		})
	})

	var click1WasPlaying bool
	mgo.Column().Style(
		s.Width(s.Fill), s.Grow(1), s.MinHeight(0), s.Gap(8), s.Padding(12), s.Background(colPreviewBg),
	).Children(func() {
		mgo.Box().Style(
			s.Width(s.Fill), s.Grow(1), s.MinHeight(0), s.Radius(10), s.Overflow(s.Clip),
			s.Background(colVideoStage), s.BorderWidth(1), s.BorderColor(colVideoStageBorder),
			s.Align(s.Center), s.Justify(s.Center),
		).OnPointer(func(ev mgo.PointerEvent) {
			if ev.Kind != mgo.PointerPress || ev.Button != 0 {
				return
			}
			if ev.Clicks == 1 {
				click1WasPlaying = p.Playing()
				if click1WasPlaying {
					p.Pause()
				} else {
					p.Play()
				}
				return
			}
			if ev.Clicks == 2 {
				if click1WasPlaying {
					p.Play()
				} else {
					p.Pause()
				}
				c.ToggleFullscreen()
				return
			}
		}).Children(func() {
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
		mgo.Show(showBuffering.Get, func() {
			mgo.Row().Style(
				s.Width(s.Fill), s.NoShrink(true), s.Gap(8), s.Align(s.Center), s.Justify(s.Center),
			).Children(func() {
				mgo.Spinner().Label("视频缓冲中")
				mgo.Text("缓冲中…").Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted))
			})
		})
		if v != nil && v.VideoHint != nil {
			mgo.Show(func() bool { return v.VideoHint.Get() != "" }, func() {
				mgo.Text(func() string { return v.VideoHint.Get() }).Style(
					s.Width(s.Fill), s.NoShrink(true), s.FontSize(12), s.LineHeight(1.45),
					s.TextColor(s.Palette.Warning), s.TextAlign(s.Center),
				)
			})
		}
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
	volStarted := false
	muteStarted := false
	volDirty := false
	var releaseTimer, keyTimer, volTimer func()
	cancelReleaseTimer := func() {
		if releaseTimer != nil {
			releaseTimer()
			releaseTimer = nil
		}
	}
	cancelKeyTimer := func() {
		if keyTimer != nil {
			keyTimer()
			keyTimer = nil
		}
	}
	cancelVolTimer := func() {
		if volTimer != nil {
			volTimer()
			volTimer = nil
		}
	}
	// The timers belong to this player's controls: cancel them when the
	// player is replaced or the viewer closes, not only when they expire.
	mgo.OnCleanup(func() {
		cancelReleaseTimer()
		cancelKeyTimer()
		cancelVolTimer()
		if volDirty && c.v != nil {
			volDirty = false
			c.v.SetVideoAudioPref(volume.Peek(), muted.Peek())
		}
	})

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
		if !volStarted {
			volStarted = true
			return
		}
		if c.v == nil {
			return
		}
		volDirty = true
		cancelVolTimer()
		volTimer = ctx.After(300*time.Millisecond, func() {
			volTimer = nil
			if !volDirty {
				return
			}
			volDirty = false
			c.v.SetVideoAudioPref(volume.Peek(), muted.Peek())
		})
	})
	mgo.Watch(muted.Get, func(m, _ bool) {
		p.SetMuted(m)
		if !muteStarted {
			muteStarted = true
			return
		}
		cancelVolTimer()
		volDirty = false
		if c.v != nil {
			c.v.SetVideoAudioPref(volume.Peek(), m)
		}
	})

	togglePlay := func() {
		if p.Playing() {
			p.Pause()
		} else {
			p.Play()
		}
	}
	toggleMute := func() {
		muted.Set(!muted.Peek())
	}
	seekRelative := func(delta time.Duration) {
		dur := p.Duration()
		if dur <= 0 {
			return
		}
		now := ctx.Now()
		base := p.Position()
		if guard.inSeekWindow(now) {
			base = time.Duration(seek.Peek() * float64(time.Second))
		}
		target := base + delta
		if target < 0 {
			target = 0
		}
		if target > dur {
			target = dur
		}
		guard.markSeek(now)
		p.Seek(target)
		sec := target.Seconds()
		if sec != seek.Peek() {
			guard.mirror(sec)
			seek.Set(sec)
		}
	}
	mgo.Shortcut(0, mgo.KeySpace, togglePlay)
	mgo.Shortcut(0, mgo.KeyLeft, func() { seekRelative(-5 * time.Second) })
	mgo.Shortcut(0, mgo.KeyRight, func() { seekRelative(5 * time.Second) })
	mgo.Shortcut(0, mgo.KeyF, func() { c.ToggleFullscreen() })
	mgo.Shortcut(0, mgo.KeyM, toggleMute)

	// OnPress runs before the slider's own pointer handler, and its release
	// before the release handler. Holding keeps the position from moving the
	// slider; after release a short grace keeps it still until the seek lands.
	onPress := func(down bool) {
		if down {
			cancelReleaseTimer()
			guard.press()
			return
		}
		gen := guard.release()
		cancelReleaseTimer()
		releaseTimer = ctx.After(previewReleaseGrace, func() {
			releaseTimer = nil
			guard.expire(gen)
		})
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
			cancelKeyTimer()
			keyTimer = ctx.After(previewKeyGrace, func() {
				keyTimer = nil
				guard.expire(gen)
			})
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
			}).Tooltip("播放或暂停（Space）").OnClick(togglePlay).Style(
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
			type videoClockKey struct{ posSec, durSec int64 }
			clock := mgo.NewMemo(func() videoClockKey {
				posSec := int64(0)
				if pos := p.Position(); pos > 0 {
					posSec = int64(pos / time.Second)
				}
				durSec := int64(-1)
				if dur := p.Duration(); dur > 0 {
					durSec = int64(dur / time.Second)
				}
				return videoClockKey{posSec: posSec, durSec: durSec}
			})
			mgo.Text(func() string {
				k := clock.Get()
				posText := "00:00"
				if k.posSec > 0 {
					posText = formatDuration(time.Duration(k.posSec) * time.Second)
				}
				dur := time.Duration(0)
				if k.durSec > 0 {
					dur = time.Duration(k.durSec) * time.Second
				}
				return posText + " / " + formatDuration(dur)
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
			}).Tooltip("静音或取消静音（M）").OnClick(toggleMute).Style(styleGhostIconButton, s.Width(28), s.Height(28)).Children(func() {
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
			}).Tooltip("切换全屏（F / 双击画面，Esc 退出）").OnClick(func() {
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
