//go:build windows && amd64

package ui

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	mgo "github.com/egoist/mygo/ui"
)

// makeMinimalMP3 builds 100 valid MPEG-1 Layer III frames (~2.6s) at 44100 Hz,
// 128 kbps, stereo (417 bytes/frame).
func makeMinimalMP3() []byte {
	frame := make([]byte, 417)
	frame[0] = 0xFF
	frame[1] = 0xFB
	frame[2] = 0x90
	frame[3] = 0x00
	var buf bytes.Buffer
	for range 100 {
		buf.Write(frame)
	}
	return buf.Bytes()
}

func TestOpenSystemAudioURLPlaysMP3(t *testing.T) {
	mp3 := makeMinimalMP3()
	var getCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			getCount.Add(1)
		}
		w.Header().Set("Content-Type", "audio/mpeg")
		w.Header().Set("Cache-Control", "no-store")
		http.ServeContent(w, r, "test.mp3", time.Time{}, bytes.NewReader(mp3))
	}))
	defer srv.Close()

	var p audioPlayer
	var openErr error
	tt := mgo.NewTester(func() {
		p, openErr = openSystemAudioURL(srv.URL + "/v/testtoken0123456789abcdef01234567")
		if p != nil {
			p.SetMuted(true)
			mgo.OnCleanup(p.Close)
		}
	}, 320, 200)
	defer tt.Close()

	if openErr != nil {
		t.Fatalf("openSystemAudioURL: %v", openErr)
	}
	if p == nil {
		t.Fatalf("openSystemAudioURL returned nil player")
	}

	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		tt.Frame()
		var ready bool
		var err error
		mgo.Untrack(func() bool {
			ready = p.Ready()
			err = p.Err()
			return true
		})
		if err != nil {
			t.Fatalf("audio player error: %v", err)
		}
		if ready {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	var ready bool
	var dur time.Duration
	var err error
	mgo.Untrack(func() bool {
		ready = p.Ready()
		dur = p.Duration()
		err = p.Err()
		return true
	})
	if err != nil {
		t.Fatalf("unexpected audio player error: %v", err)
	}
	if !ready {
		t.Fatalf("MP3 player did not become ready within timeout (GET count=%d)", getCount.Load())
	}
	if dur <= 0 {
		t.Fatalf("expected positive MP3 duration, got %v", dur)
	}
	if getCount.Load() == 0 {
		t.Fatalf("expected stream server to receive at least one GET request")
	}
}
