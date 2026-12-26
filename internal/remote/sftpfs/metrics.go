package sftpfs

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"linux-file-look/internal/remote"
)

const (
	defaultSlowOpThreshold = 250 * time.Millisecond
	defaultSlowLogInterval = time.Second
	defaultSlowLogBurst    = 4
	sftpTraceEnvVar        = "LFL_SFTP_TRACE"
)

// ClientStats is a snapshot of SFTP operation counters for one Client.
type ClientStats struct {
	Ops          uint64
	BytesRead    int64
	BytesWritten int64
	Errors       uint64
	SlowOps      uint64
}

// opObserver records per-operation timings and counters for one SFTP Client
// without changing remote semantics. Logs never include paths, secrets, token
// URLs, or file contents.
type opObserver struct {
	logger        *log.Logger
	slowThreshold time.Duration
	logInterval   time.Duration
	logBurst      int
	trace         bool
	now           func() time.Time

	ops          atomic.Uint64
	bytesRead    atomic.Int64
	bytesWritten atomic.Int64
	errors       atomic.Uint64
	slowOps      atomic.Uint64

	rateMu      sync.Mutex
	windowStart time.Time
	windowCount int
	suppressed  int
}

func newOpObserver(logger *log.Logger) *opObserver {
	return &opObserver{
		logger:        logger,
		slowThreshold: defaultSlowOpThreshold,
		logInterval:   defaultSlowLogInterval,
		logBurst:      defaultSlowLogBurst,
		trace:         parseTraceEnv(os.Getenv(sftpTraceEnvVar)),
		now:           time.Now,
	}
}

func parseTraceEnv(raw string) bool {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "true", "yes", "on":
		return true
	default:
		return false
	}
}

func (o *opObserver) stats() ClientStats {
	if o == nil {
		return ClientStats{}
	}
	return ClientStats{
		Ops:          o.ops.Load(),
		BytesRead:    o.bytesRead.Load(),
		BytesWritten: o.bytesWritten.Load(),
		Errors:       o.errors.Load(),
		SlowOps:      o.slowOps.Load(),
	}
}

func (o *opObserver) begin() time.Time {
	if o == nil {
		return time.Time{}
	}
	if o.now != nil {
		return o.now()
	}
	return time.Now()
}

func (o *opObserver) record(op string, start time.Time, n int64, entries int, err error) {
	if o == nil {
		return
	}
	var dur time.Duration
	if !start.IsZero() {
		now := time.Now()
		if o.now != nil {
			now = o.now()
		}
		if now.After(start) {
			dur = now.Sub(start)
		}
	}
	o.ops.Add(1)
	if n > 0 {
		switch op {
		case "read":
			o.bytesRead.Add(n)
		case "write":
			o.bytesWritten.Add(n)
		}
	}
	countedErr := isCountedOpError(err)
	if countedErr {
		o.errors.Add(1)
	}
	slow := o.slowThreshold > 0 && dur >= o.slowThreshold
	if slow {
		o.slowOps.Add(1)
	}
	if o.logger == nil || (!o.trace && !slow) {
		return
	}
	suppressed := 0
	if !o.trace {
		var allow bool
		allow, suppressed = o.allowSlowLog(start.Add(dur))
		if !allow {
			return
		}
	}
	var b strings.Builder
	fmt.Fprintf(&b, "sftp op=%s dur_ms=%d", op, dur.Milliseconds())
	if n > 0 {
		fmt.Fprintf(&b, " bytes=%d", n)
	}
	if entries >= 0 {
		fmt.Fprintf(&b, " entries=%d", entries)
	}
	if countedErr {
		fmt.Fprintf(&b, " err_kind=%s", remote.KindOf(err))
	}
	if o.trace && slow {
		b.WriteString(" slow=true")
	}
	if suppressed > 0 {
		fmt.Fprintf(&b, " suppressed=%d", suppressed)
	}
	o.logger.Print(b.String())
}

func (o *opObserver) allowSlowLog(now time.Time) (allow bool, suppressed int) {
	interval := o.logInterval
	if interval <= 0 {
		interval = defaultSlowLogInterval
	}
	burst := o.logBurst
	if burst <= 0 {
		burst = defaultSlowLogBurst
	}
	o.rateMu.Lock()
	defer o.rateMu.Unlock()
	if o.windowStart.IsZero() || now.Sub(o.windowStart) >= interval {
		suppressed = o.suppressed
		o.suppressed = 0
		o.windowStart = now
		o.windowCount = 1
		return true, suppressed
	}
	if o.windowCount < burst {
		suppressed = o.suppressed
		o.suppressed = 0
		o.windowCount++
		return true, suppressed
	}
	o.suppressed++
	return false, 0
}

func isCountedOpError(err error) bool {
	if err == nil || err == io.EOF {
		return false
	}
	if errors.Is(err, context.Canceled) || remote.IsCanceled(err) {
		return false
	}
	return true
}
