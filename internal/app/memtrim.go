package app

import (
	"runtime/debug"
	"sync"
	"time"
)

const defaultMemoryTrimDelay = 2500 * time.Millisecond

type memTrimRuntime struct {
	memTrimEnabled bool
	memTrimDelay   time.Duration
	memTrimFn      func()

	memTrimMu      sync.Mutex
	memTrimTimer   *time.Timer
	memTrimRunning bool
	memTrimStopped bool
}

func (a *App) initMemoryTrim(enabled bool) {
	a.memTrimEnabled = enabled
	a.memTrimDelay = defaultMemoryTrimDelay
	a.memTrimFn = debug.FreeOSMemory
}

// scheduleMemoryTrim debounces an off-UI-thread debug.FreeOSMemory call after
// large transient allocations (image previews, closed viewers/tabs, disconnects)
// so Windows reclaims unused committed heap pages without stalling frames.
func (a *App) scheduleMemoryTrim() {
	if a == nil || !a.memTrimEnabled {
		return
	}
	delay := a.memTrimDelay
	if delay <= 0 {
		delay = defaultMemoryTrimDelay
	}
	a.memTrimMu.Lock()
	defer a.memTrimMu.Unlock()
	if a.memTrimStopped {
		return
	}
	if a.memTrimTimer != nil {
		a.memTrimTimer.Reset(delay)
		return
	}
	a.memTrimTimer = time.AfterFunc(delay, a.runScheduledMemoryTrim)
}

func (a *App) runScheduledMemoryTrim() {
	a.memTrimMu.Lock()
	if a.memTrimStopped || a.memTrimRunning {
		a.memTrimMu.Unlock()
		return
	}
	a.memTrimRunning = true
	fn := a.memTrimFn
	a.memTrimMu.Unlock()

	if fn != nil {
		fn()
	}

	a.memTrimMu.Lock()
	a.memTrimRunning = false
	a.memTrimMu.Unlock()
}

func (a *App) stopMemoryTrim() {
	if a == nil {
		return
	}
	a.memTrimMu.Lock()
	a.memTrimStopped = true
	t := a.memTrimTimer
	a.memTrimTimer = nil
	a.memTrimMu.Unlock()
	if t != nil {
		t.Stop()
	}
}
