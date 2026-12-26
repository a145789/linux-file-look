package ui

import (
	"math"
	"time"

	s "github.com/egoist/mygo/style"
	mgo "github.com/egoist/mygo/ui"

	"linux-file-look/internal/app"
)

// previewAudioView shows the audio-only player for the current model. Between
// publishing an audio model and the controller opening its player, it shows a
// calm preparing placeholder.
func previewAudioView(c *previewController, m *app.PreviewModel) {
	mgo.DynamicOn(func() audioPlayer {
		return c.AudioPlayer.Get()
	}, func(p audioPlayer) {
		if !c.ownsAudioPlayer(p, m.Token) {
			mgo.Column().Style(previewCenterStyle(), s.Gap(12)).Children(func() {
				mgo.Box().Style(
					s.Width(56), s.Height(56), s.Radius(16), s.Background(colAccentSoft),
					s.Align(s.Center), s.Justify(s.Center),
				).Children(func() {
					mgo.Spinner().Label("正在准备音频")
				})
				mgo.Text("正在准备音频…").Style(s.FontSize(13), s.TextColor(s.Palette.TextMuted))
			})
			return
		}
		previewAudioCard(c, p, m)
	})
}

// previewAudioCard renders a centered audio card with the file identity,
// playback status indicator, and compact transport controls.
func previewAudioCard(c *previewController, p audioPlayer, m *app.PreviewModel) {
	meta := app.FormatSize(m.Size, false)
	if m.TypeLabel != "" {
		meta = m.TypeLabel + " · " + meta
	}

	mgo.Column().Style(previewCenterStyle(), s.Gap(16)).Children(func() {
		mgo.Column().Style(
			s.Width(s.Fill), s.MaxWidth(460), s.Gap(16), s.Padding(24), s.Radius(14),
			s.Background(s.Palette.Surface), s.BorderWidth(1), s.BorderColor(colDivider),
			s.Align(s.Center),
		).Children(func() {
			mgo.Box().Style(
				s.Width(72), s.Height(72), s.Radius(18), s.Background(colTileBg),
				s.BorderWidth(1), s.BorderColor(colDivider),
				s.Align(s.Center), s.Justify(s.Center), s.NoShrink(true),
			).Children(func() {
				mgo.Image(icoFileAudio).Style(s.Width(42), s.Height(42), s.NoShrink(true))
			})
			mgo.Column().Style(s.Width(s.Fill), s.Gap(4), s.Align(s.Center)).Children(func() {
				mgo.Text(m.Name).Style(
					s.Width(s.Fill), s.FontSize(15), s.FontWeight(s.Semibold),
					s.TextAlign(s.Center), s.SingleLine(true), s.NoWrap(true),
				).Tooltip(m.Path)
				mgo.Text(meta).Style(
					s.FontSize(12), s.TextColor(s.Palette.TextMuted), s.TextAlign(s.Center), s.NoWrap(true),
				)
			})
			mgo.Row().Style(s.Gap(6), s.Align(s.Center), s.Justify(s.Center), s.NoShrink(true)).Children(func() {
				mgo.Show(func() bool {
					return !p.Ready() || p.Buffering()
				}, func() {
					mgo.Spinner().Label(func() string {
						if !p.Ready() {
							return "正在加载音频"
						}
						return "音频缓冲中"
					})
				})
				mgo.Text(func() string {
					switch {
					case !p.Ready():
						return "正在加载音频…"
					case p.Buffering():
						return "缓冲中…"
					case p.Ended():
						return "播放完毕"
					case p.Playing():
						return "播放中"
					default:
						return "已暂停"
					}
				}).Style(s.FontSize(12), s.TextColor(s.Palette.TextMuted), s.NoWrap(true))
			})
			previewAudioControls(c, p)
		})
	})
}

// previewAudioControls builds the transport controls for an audioPlayer:
// play/pause, position slider with clock, mute toggle and volume slider. Its
// signals, Watches and timers belong to the DynamicOn branch showing p.
func previewAudioControls(c *previewController, p audioPlayer) {
	ctx := mgo.Current()
	var initVol float64
	var initMuted bool
	mgo.Untrack(func() bool {
		initVol = previewAudioInitialVolume(p)
		initMuted = p.Muted()
		return true
	})
	seek := mgo.NewSignal(0.0)
	volume := mgo.NewSignal(initVol)
	muted := mgo.NewSignal(initMuted)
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
	mgo.OnCleanup(func() {
		cancelReleaseTimer()
		cancelKeyTimer()
		cancelVolTimer()
		if volDirty && c.v != nil {
			volDirty = false
			c.v.SetVideoAudioPref(volume.Peek(), muted.Peek())
		}
	})

	mgo.Watch(func() time.Duration {
		return p.Position()
	}, func(pos, _ time.Duration) {
		if v, ok := guard.position(ctx.Now(), pos.Seconds(), seek.Peek()); ok {
			seek.Set(v)
		}
	})
	mgo.Watch(seek.Get, func(v, _ float64) {
		if !started {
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
	mgo.Shortcut(0, mgo.KeyM, toggleMute)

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

	mgo.Column().Style(s.Width(s.Fill), s.NoShrink(true), s.Gap(10)).Children(func() {
		// Row 1: play/pause, progress, current/total time.
		mgo.Row().Style(s.Width(s.Fill), s.Gap(10), s.Align(s.Center)).Children(func() {
			mgo.Button("").Label(func() string {
				if p.Playing() {
					return "暂停"
				}
				return "播放"
			}).Tooltip("播放或暂停（Space）").OnClick(togglePlay).Style(
				s.Width(36), s.Height(36), s.Padding(0), s.Shrink(0), s.Align(s.Center), s.Justify(s.Center),
				s.Radius(18), s.BorderWidth(0), s.Background(s.Palette.Accent), s.TextColor(s.Palette.AccentText),
				s.Hover(s.Background(s.Palette.AccentHover)), s.Pressed(s.Background(s.Palette.AccentPressed)),
			).Children(func() {
				mgo.Icon(func() *mgo.SVG {
					if p.Playing() {
						return icoPause
					}
					return icoPlay
				}).Style(s.FontSize(16), s.NoShrink(true))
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
			type audioClockKey struct{ posSec, durSec int64 }
			clock := mgo.NewMemo(func() audioClockKey {
				posSec := int64(0)
				if pos := p.Position(); pos > 0 {
					posSec = int64(pos / time.Second)
				}
				durSec := int64(-1)
				if dur := p.Duration(); dur > 0 {
					durSec = int64(dur / time.Second)
				}
				return audioClockKey{posSec: posSec, durSec: durSec}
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
		// Row 2: mute and volume.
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
				Style(s.Width(100), s.NoShrink(true))
		})
	})
}

func previewAudioInitialVolume(p audioPlayer) float64 {
	v := p.Volume()
	if math.IsNaN(v) {
		return previewDefaultVolume
	}
	return min(max(v, 0), 1)
}
