package ui

import (
	"errors"

	mygo "github.com/egoist/mygo"
	mgo "github.com/egoist/mygo/ui"
	mygovideo "github.com/egoist/mygo/ui/video"

	"linux-file-look/internal/app"
)

// previewController owns the video or audio player of one viewer window.
//
// It lives as long as the viewer window's root view. A Watch on the viewer's
// Preview signal stops and closes the current player on every model change and
// opens a new one only for a ready video or audio model. The player's Err
// watch reports playback failures back to the app; it is created in the
// Preview Watch's apply, so it belongs to that watch and is disposed before
// the next apply runs. The token and open-sequence checks make a late callback
// from an old player harmless even then.
type previewController struct {
	v *app.Viewer

	// Fullscreen mirrors whether the window was put in full screen for the
	// video. Esc leaves it.
	Fullscreen *mgo.Signal[bool]
	// Player is the open video player, or nil. The video controls bind to it.
	Player *mgo.Signal[*mgo.VideoPlayer]
	// AudioPlayer is the open audio-only player, or nil. The audio controls bind to it.
	AudioPlayer *mgo.Signal[audioPlayer]

	player  *mgo.VideoPlayer
	token   string
	openSeq uint64

	audioPlayer  audioPlayer
	audioToken   string
	audioOpenSeq uint64

	closed bool

	// Seams used by tests; production keeps the defaults set in
	// newPreviewController.
	openURL       func(string) (*mgo.VideoPlayer, error)
	openAudioURL  func(string) (audioPlayer, error)
	reportFailure func(token string, err error)
	setFullScreen func(on bool)
}

// newPreviewController creates the controller for one viewer window and starts
// following that viewer's Preview signal. It must be called on the main thread
// while the viewer root view is being made, as the Watches and the cleanup
// belong to the component that is current there.
func newPreviewController(v *app.Viewer) *previewController {
	// Capture the viewer window this controller belongs to while its view is
	// being built. A callback arriving after another window took focus must
	// still leave full screen on this viewer's own window.
	owner := mygo.CurrentWindow()
	c := &previewController{
		v:             v,
		Fullscreen:    mgo.NewSignal(false),
		Player:        mgo.NewSignal[*mgo.VideoPlayer](nil),
		AudioPlayer:   mgo.NewSignalFunc[audioPlayer](nil, func(a, b audioPlayer) bool { return a == b }),
		openURL:       mygovideo.OpenURL,
		openAudioURL:  openSystemAudioURL,
		reportFailure: v.PlaybackFailed,
		setFullScreen: func(on bool) {
			// owner is nil outside a live window (a Tester, or after the
			// window is gone), where there is nothing to switch.
			if owner != nil && !owner.IsDestroyed() {
				owner.SetFullScreen(on)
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
	// loading, error, idle, or a new media file. Pause then Close stops sound
	// at once and releases the system player.
	c.stopPlayer()
	c.stopAudioPlayer()
	if c.Fullscreen.Peek() {
		c.ExitFullscreen()
	}
	if cur == nil || cur.Phase != app.PreviewReady || cur.Token == "" {
		return
	}
	switch cur.Kind {
	case app.PreviewVideo:
		if cur.VideoURL == "" {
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
		vol, muted := c.v.VideoAudioPref()
		p.SetVolume(vol)
		p.SetMuted(muted)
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
	case app.PreviewAudio:
		if cur.AudioURL == "" {
			return
		}
		open := c.openAudioURL
		if open == nil {
			open = openSystemAudioURL
		}
		ap, err := open(cur.AudioURL)
		if err != nil {
			if ap != nil {
				ap.Pause()
				ap.Close()
			}
			c.fail(cur.Token, err)
			return
		}
		if ap == nil {
			c.fail(cur.Token, errors.New("audio: no player was opened"))
			return
		}
		vol, muted := c.v.VideoAudioPref()
		ap.SetVolume(vol)
		ap.SetMuted(muted)
		c.audioOpenSeq++
		seq := c.audioOpenSeq
		c.audioPlayer = ap
		c.audioToken = cur.Token
		token := cur.Token
		mgo.Watch(ap.Err, func(err, _ error) {
			c.handleAudioPlayerError(seq, token, ap, err)
		})
		c.AudioPlayer.Set(ap)
	}
}

// stopPlayer invalidates the current video player at once and then pauses and
// closes it. It may be called when there is no player.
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

// stopAudioPlayer invalidates the current audio player at once and then pauses
// and closes it. It may be called when there is no player.
func (c *previewController) stopAudioPlayer() {
	c.audioOpenSeq++
	ap := c.audioPlayer
	c.audioPlayer = nil
	c.audioToken = ""
	if ap != nil {
		ap.Pause()
		ap.Close()
	}
	c.AudioPlayer.Set(nil)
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

// handleAudioPlayerError reports an audio player's error to the app only if
// that player, its token and its open generation are still current.
func (c *previewController) handleAudioPlayerError(seq uint64, token string, ap audioPlayer, err error) {
	if err == nil || c.closed || ap == nil {
		return
	}
	if seq != c.audioOpenSeq || c.audioPlayer != ap || c.audioToken == "" || c.audioToken != token {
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

// ownsAudioPlayer reports whether ap is the audio player opened for token.
func (c *previewController) ownsAudioPlayer(ap audioPlayer, token string) bool {
	return ap != nil && c.audioPlayer == ap && token != "" && c.audioToken == token
}

// Close stops and closes any current players, clears the current tokens and
// leaves full screen. It is safe to call more than once, and is called from
// the viewer root cleanup.
func (c *previewController) Close() {
	if c == nil {
		return
	}
	c.closed = true
	c.stopPlayer()
	c.stopAudioPlayer()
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
