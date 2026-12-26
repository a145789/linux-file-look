package sftpfs

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"strings"
	"testing"
	"time"

	"linux-file-look/internal/remote"
)

func TestOpObserverStatsAndErrorAccounting(t *testing.T) {
	var buf bytes.Buffer
	now := time.Unix(1000, 0)
	obs := newOpObserver(log.New(&buf, "", 0))
	obs.trace = false
	obs.now = func() time.Time { return now }

	// Fast read with bytes: counted in Ops and BytesRead, not logged.
	s := obs.begin()
	now = now.Add(10 * time.Millisecond)
	obs.record("read", s, 4096, -1, nil)

	// Fast write with bytes: counted in Ops and BytesWritten, not logged.
	s = obs.begin()
	now = now.Add(5 * time.Millisecond)
	obs.record("write", s, 8192, -1, nil)

	// Bare io.EOF and canceled errors are NOT counted as Errors.
	s = obs.begin()
	now = now.Add(1 * time.Millisecond)
	obs.record("read", s, 128, -1, io.EOF)

	s = obs.begin()
	now = now.Add(1 * time.Millisecond)
	obs.record("stat", s, 0, -1, context.Canceled)

	s = obs.begin()
	now = now.Add(1 * time.Millisecond)
	obs.record("list", s, 0, -1, remote.Wrap(remote.KindCanceled, "list", errors.New("canceled")))

	// Real error IS counted as Errors.
	s = obs.begin()
	now = now.Add(1 * time.Millisecond)
	obs.record("stat", s, 0, -1, remote.Wrap(remote.KindPermission, "stat", errors.New("denied")))

	st := obs.stats()
	if st.Ops != 6 {
		t.Fatalf("Ops = %d, want 6", st.Ops)
	}
	if st.BytesRead != 4224 {
		t.Fatalf("BytesRead = %d, want 4224", st.BytesRead)
	}
	if st.BytesWritten != 8192 {
		t.Fatalf("BytesWritten = %d, want 8192", st.BytesWritten)
	}
	if st.Errors != 1 {
		t.Fatalf("Errors = %d, want 1", st.Errors)
	}
	if st.SlowOps != 0 {
		t.Fatalf("SlowOps = %d, want 0", st.SlowOps)
	}
	if buf.Len() != 0 {
		t.Fatalf("unexpected slow logs for fast ops: %q", buf.String())
	}
}

func TestOpObserverSlowRateLimitAndSuppressedCount(t *testing.T) {
	var buf bytes.Buffer
	now := time.Unix(2000, 0)
	obs := newOpObserver(log.New(&buf, "", 0))
	obs.trace = false
	obs.slowThreshold = 250 * time.Millisecond
	obs.logInterval = time.Second
	obs.logBurst = 4
	obs.now = func() time.Time { return now }

	// Just below threshold: not slow, not logged.
	s := obs.begin()
	now = now.Add(249 * time.Millisecond)
	obs.record("stat", s, 0, -1, nil)
	if obs.stats().SlowOps != 0 || buf.Len() != 0 {
		t.Fatalf("249ms op should not be slow: stats=%+v log=%q", obs.stats(), buf.String())
	}

	// Emit 6 slow ops inside the same 1s window: 4 logged, 2 suppressed.
	for i := 0; i < 6; i++ {
		s = obs.begin()
		now = now.Add(300 * time.Millisecond)
		if i == 0 {
			obs.record("list", s, 0, 42, nil)
		} else {
			obs.record("read", s, 1024, -1, nil)
		}
		// Keep all 6 inside one 1s window by stepping back only slightly.
		now = time.Unix(2000, 0).Add(time.Duration(i+1) * 10 * time.Millisecond)
	}
	// Reset now forward past the 1s window and emit one more slow op.
	now = time.Unix(2002, 0)
	s = obs.begin()
	now = now.Add(400 * time.Millisecond)
	obs.record("write", s, 2048, -1, remote.Wrap(remote.KindOther, "write", errors.New("boom")))

	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != 5 {
		t.Fatalf("got %d log lines, want 5:\n%s", len(lines), buf.String())
	}
	if obs.stats().SlowOps != 7 {
		t.Fatalf("SlowOps = %d, want 7", obs.stats().SlowOps)
	}
	if !strings.Contains(lines[0], "op=list") || !strings.Contains(lines[0], "entries=42") {
		t.Fatalf("line[0] = %q, want list entries=42", lines[0])
	}
	last := lines[4]
	if !strings.Contains(last, "op=write") || !strings.Contains(last, "bytes=2048") ||
		!strings.Contains(last, "err_kind=other") || !strings.Contains(last, "suppressed=2") {
		t.Fatalf("last line = %q, missing expected fields", last)
	}
}

func TestOpObserverTraceEnvAndRedaction(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want bool
	}{
		{"", false},
		{"0", false},
		{"false", false},
		{"1", true},
		{"true", true},
		{" YES ", true},
		{"on", true},
	} {
		if got := parseTraceEnv(tc.raw); got != tc.want {
			t.Errorf("parseTraceEnv(%q) = %v, want %v", tc.raw, got, tc.want)
		}
	}

	var buf bytes.Buffer
	now := time.Unix(3000, 0)
	obs := newOpObserver(log.New(&buf, "", 0))
	obs.trace = true
	obs.now = func() time.Time { return now }

	s := obs.begin()
	now = now.Add(2 * time.Millisecond)
	obs.record("open", s, 0, -1, nil)

	s = obs.begin()
	now = now.Add(260 * time.Millisecond)
	obs.record("read", s, 512, -1, nil)

	out := buf.String()
	if !strings.Contains(out, "sftp op=open dur_ms=2") {
		t.Fatalf("trace missing fast open: %q", out)
	}
	if !strings.Contains(out, "sftp op=read dur_ms=260 bytes=512 slow=true") {
		t.Fatalf("trace missing slow read marker: %q", out)
	}

	cfg := Config{
		Host: "example.com", Port: 22, Username: "alice",
		AuthMethod: AuthPassword, Password: "super-secret-password",
		KeyPassphrase: "super-secret-passphrase",
		Logger:        log.New(&buf, "", 0),
	}
	rendered := cfg.String()
	if strings.Contains(rendered, "super-secret") {
		t.Fatalf("Config.String leaked secret: %q", rendered)
	}
}
