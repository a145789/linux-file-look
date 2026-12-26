package ui

import "time"

// audioPlayer abstracts an audio-only media player controlled on the UI thread.
// Getters read reactive signals when backed by the system engine so views and
// Watches update automatically as playback state changes.
type audioPlayer interface {
	Ready() bool
	Playing() bool
	Buffering() bool
	Ended() bool
	Duration() time.Duration
	Position() time.Duration
	Volume() float64
	Muted() bool
	Err() error
	Play()
	Pause()
	Seek(time.Duration)
	SetVolume(float64)
	SetMuted(bool)
	Close()
}
