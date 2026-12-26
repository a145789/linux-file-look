package ui

import (
	"fmt"
	"math"
	"time"
)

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

// inSeekWindow reports whether now is still within previewSeekProtect of the
// last user seek.
func (g *seekGuard) inSeekWindow(now time.Time) bool {
	return !g.lastSeek.IsZero() && now.Sub(g.lastSeek) < previewSeekProtect
}

// mirror marks the next slider change to v as a programmatic mirror so the
// slider Watch does not issue a duplicate player seek.
func (g *seekGuard) mirror(v float64) {
	g.syncing = true
	g.mirrored = v
}

// position decides whether a player position should move the slider. It
// returns the value to set and true when it should.
func (g *seekGuard) position(now time.Time, pos, slider float64) (float64, bool) {
	if g.holding || g.protected {
		return 0, false
	}
	if g.inSeekWindow(now) {
		return 0, false
	}
	if pos < 0 || math.IsNaN(pos) {
		pos = 0
	}
	if math.Abs(pos-slider) <= previewSeekSlack {
		return 0, false
	}
	g.mirror(pos)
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
