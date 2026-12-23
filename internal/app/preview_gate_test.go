package app

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"linux-file-look/internal/preview"
	"linux-file-look/internal/remote"
)

// TestPreviewTaskRejectsQueuedTaskAfterInvalidation deterministically fills
// both preview slots with blocked reads, queues a third task, invalidates the
// task's gate (or the app epoch) and then releases the slots. The queued task
// must return canceled without calling fs.Open, while a fresh task created
// afterwards still runs.
func TestPreviewTaskRejectsQueuedTaskAfterInvalidation(t *testing.T) {
	for _, tc := range []struct {
		name       string
		invalidate func(a *App, gate *previewGate)
	}{
		{"gate", func(a *App, gate *previewGate) { gate.invalidate() }},
		{"epoch", func(a *App, gate *previewGate) { a.invalidatePreviewWork() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := previewBudgetHome
			fsys := newFakeFS(home)
			data := []byte("gate task body")
			blockA := home + "/block-a.txt"
			blockB := home + "/block-b.txt"
			queuedPath := home + "/queued.txt"
			for _, p := range []string{blockA, blockB, queuedPath} {
				fsys.setFile(p, data)
			}
			fsys.setDir(home)
			env := newTestEnv(t, fsys)
			env.connectOK()
			a := env.app

			entered := make(chan string, 2)
			release := make(chan struct{})
			var releaseOnce sync.Once
			defer releaseOnce.Do(func() { close(release) })
			for _, filePath := range []string{blockA, blockB} {
				filePath := filePath
				fsys.setReaderHook(filePath, func(ctx context.Context, r *fakeReader, p []byte, off int64) (int, error) {
					entered <- filePath
					<-release
					return readAtBytes(r.data, p, off)
				})
			}

			type outcome struct {
				result *previewTaskResult
				err    error
			}
			var wg sync.WaitGroup
			start := func(path string, gate *previewGate, epoch uint64) <-chan outcome {
				out := make(chan outcome, 1)
				ctx, cancel := context.WithCancel(a.connCtx)
				wg.Add(1)
				go func() {
					defer wg.Done()
					defer cancel()
					entry := remote.Entry{Path: path, Name: "note.txt", Size: int64(len(data)), Mode: 0o644}
					res, err := a.runPreviewTaskWithHelper(ctx, gate, epoch, fsys, entry, preview.KindText, nil, 0)
					out <- outcome{result: res, err: err}
				}()
				return out
			}
			waitOutcome := func(desc string, ch <-chan outcome) outcome {
				t.Helper()
				select {
				case got := <-ch:
					return got
				case <-time.After(defaultWait):
					t.Fatalf("timed out waiting for %s", desc)
					return outcome{}
				}
			}

			epoch := a.previewEpoch.Load()
			first := start(blockA, &previewGate{}, epoch)
			second := start(blockB, &previewGate{}, epoch)
			for i := 0; i < 2; i++ {
				select {
				case <-entered:
				case <-time.After(defaultWait):
					t.Fatalf("only %d blocked reads entered", i)
				}
			}
			queuedGate := &previewGate{}
			queued := start(queuedPath, queuedGate, a.previewEpoch.Load())
			tc.invalidate(a, queuedGate)

			releaseOnce.Do(func() { close(release) })
			for i, ch := range []<-chan outcome{first, second} {
				if got := waitOutcome("running task", ch); got.err != nil || got.result == nil {
					t.Fatalf("running task %d = (%+v, %v), want success", i, got.result, got.err)
				}
			}
			got := waitOutcome("queued task", queued)
			if !errors.Is(got.err, context.Canceled) || got.result != nil {
				t.Fatalf("queued task after invalidation = (%+v, %v), want context.Canceled", got.result, got.err)
			}
			if opens := fsys.openCount(queuedPath); opens != 0 {
				t.Fatalf("queued task called Open %d time(s) after invalidation, want 0", opens)
			}

			fresh := waitOutcome("fresh task", start(queuedPath, &previewGate{}, a.previewEpoch.Load()))
			if fresh.err != nil || fresh.result == nil || fresh.result.text.Text != string(data) {
				t.Fatalf("fresh task after invalidation = (%+v, %v), want success", fresh.result, fresh.err)
			}
			if opens := fsys.openCount(queuedPath); opens != 1 {
				t.Fatalf("fresh task Open count = %d, want 1", opens)
			}
			done := make(chan struct{})
			go func() {
				wg.Wait()
				close(done)
			}()
			waitClosed(t, done, "preview gate test tasks")
		})
	}
}

// TestPreviewCancelAllInvalidatesEveryProbeBeforeCanceling pins the two-phase
// ordering of cancelAllPreviewWork: every probe gate is invalidated before any
// probe context is canceled, so freeing one slot cannot admit a sibling.
func TestPreviewCancelAllInvalidatesEveryProbeBeforeCanceling(t *testing.T) {
	env := newTestEnv(t, newFakeFS(previewBudgetHome))
	a := env.app
	newProbe := func(name string) *previewProbe {
		p := &previewProbe{
			entry: remote.Entry{Path: "/audit/" + name, Name: name},
			kind:  preview.KindText,
		}
		a.previewPending[p.entry.Path] = p
		return p
	}
	probeA := newProbe("a.txt")
	probeB := newProbe("b.txt")
	var aSawBInvalid, aSawOwnInvalid, bSawOwnInvalid bool
	probeA.cancel = func() {
		aSawBInvalid = probeB.gate.invalid.Load()
		aSawOwnInvalid = probeA.gate.invalid.Load()
	}
	probeB.cancel = func() {
		bSawOwnInvalid = probeB.gate.invalid.Load()
	}
	a.cancelAllPreviewWork()
	if !aSawOwnInvalid || !aSawBInvalid {
		t.Fatalf("cancelAllPreviewWork canceled probe A before invalidating: own=%v sibling=%v", aSawOwnInvalid, aSawBInvalid)
	}
	if !bSawOwnInvalid {
		t.Fatal("probe B gate was valid when its context was canceled")
	}
	if !probeA.done || !probeB.done || len(a.previewPending) != 0 {
		t.Fatalf("cancelAllPreviewWork left probes: doneA=%v doneB=%v pending=%d",
			probeA.done, probeB.done, len(a.previewPending))
	}
}

// TestPreviewBatchCancelInvalidatesSiblingsBeforeCanceling pins the ordering
// inside cancelPreviewBatchesForTab for probes that lose their last active listener,
// and proves a probe shared with a listener outside the batch stays valid.
func TestPreviewBatchCancelInvalidatesSiblingsBeforeCanceling(t *testing.T) {
	env := newTestEnv(t, newFakeFS(previewBudgetHome))
	a := env.app
	newProbe := func(name string) *previewProbe {
		p := &previewProbe{
			entry: remote.Entry{Path: "/audit/" + name, Name: name},
			kind:  preview.KindText,
		}
		a.previewPending[p.entry.Path] = p
		return p
	}
	probeA := newProbe("a.txt")
	probeB := newProbe("b.txt")
	probeC := newProbe("c.txt")
	probeShared := newProbe("shared.txt")
	tab := &BrowserTab{}
	batch := &previewBatch{tab: tab}
	a.previewBatches[batch] = struct{}{}
	listenerFor := func(p *previewProbe, b *previewBatch) *previewListener {
		l := &previewListener{probe: p, batch: b, active: true}
		p.listeners = append(p.listeners, l)
		return l
	}
	batch.listeners = append(batch.listeners, listenerFor(probeA, batch))
	batch.listeners = append(batch.listeners, listenerFor(probeB, batch))
	batch.listeners = append(batch.listeners, listenerFor(probeC, batch))
	sharedBatchListener := listenerFor(probeShared, batch)
	batch.listeners = append(batch.listeners, sharedBatchListener)
	sharedOtherListener := &previewListener{probe: probeShared, active: true}
	probeShared.listeners = append(probeShared.listeners, sharedOtherListener)

	var sawSiblingInvalid, sawOwnInvalid bool
	var sharedCanceled bool
	probeA.cancel = func() {
		sawSiblingInvalid = probeB.gate.invalid.Load() && probeC.gate.invalid.Load()
		sawOwnInvalid = probeA.gate.invalid.Load()
	}
	probeB.cancel = func() {
		if !probeB.gate.invalid.Load() {
			t.Error("probe B cancel called before its gate was invalidated")
		}
	}
	probeC.cancel = func() {
		if !probeC.gate.invalid.Load() {
			t.Error("probe C cancel called before its gate was invalidated")
		}
	}
	probeShared.cancel = func() { sharedCanceled = true }

	a.cancelPreviewBatchesForTab(tab)
	if !sawOwnInvalid || !sawSiblingInvalid {
		t.Fatalf("cancelPreviewBatchesForTab canceled probe A before invalidating: own=%v siblings=%v", sawOwnInvalid, sawSiblingInvalid)
	}
	for _, p := range []*previewProbe{probeA, probeB, probeC} {
		if !p.done || !p.gate.invalid.Load() {
			t.Fatalf("batch probe %s done=%v gateInvalid=%v, want true/true", p.entry.Name, p.done, p.gate.invalid.Load())
		}
	}
	if probeShared.done || probeShared.gate.invalid.Load() || sharedCanceled {
		t.Fatalf("shared probe was invalidated/canceled by one batch: done=%v invalid=%v canceled=%v",
			probeShared.done, probeShared.gate.invalid.Load(), sharedCanceled)
	}
	if sharedBatchListener.active || !sharedOtherListener.active {
		t.Fatalf("shared listeners: batchActive=%v otherActive=%v, want false/true",
			sharedBatchListener.active, sharedOtherListener.active)
	}
	if len(probeShared.listeners) != 1 || probeShared.listeners[0] != sharedOtherListener {
		t.Fatalf("shared probe listeners = %v, want only the surviving listener", probeShared.listeners)
	}
}

// TestPreviewTabCancelInvalidatesBatchesAndActivationBeforeCancel covers a tab
// closing with two pending batches and a pending single activation. All probes
// owned only by the tab must be invalidated before the first cancel, while a
// probe shared with another tab stays valid.
func TestPreviewTabCancelInvalidatesBatchesAndActivationBeforeCancel(t *testing.T) {
	env := newTestEnv(t, newFakeFS(previewBudgetHome))
	a := env.app
	newProbe := func(name string) *previewProbe {
		p := &previewProbe{
			entry: remote.Entry{Path: "/audit/" + name, Name: name},
			kind:  preview.KindText,
		}
		a.previewPending[p.entry.Path] = p
		return p
	}
	tab := &BrowserTab{}
	otherTab := &BrowserTab{}
	batch1 := &previewBatch{tab: tab}
	batch2 := &previewBatch{tab: tab}
	a.previewBatches[batch1] = struct{}{}
	a.previewBatches[batch2] = struct{}{}
	probe1 := newProbe("one.txt")
	probe2 := newProbe("two.txt")
	probeActivation := newProbe("activation.txt")
	probeShared := newProbe("shared.txt")

	listenerFor := func(p *previewProbe, batch *previewBatch, owner *BrowserTab) *previewListener {
		l := &previewListener{probe: p, tab: owner, batch: batch, active: true}
		p.listeners = append(p.listeners, l)
		return l
	}
	batch1.listeners = append(batch1.listeners, listenerFor(probe1, batch1, tab))
	batch2.listeners = append(batch2.listeners, listenerFor(probe2, batch2, tab))
	activationListener := listenerFor(probeActivation, nil, tab)
	batch1.listeners = append(batch1.listeners, listenerFor(probeShared, batch1, tab))
	sharedOtherListener := listenerFor(probeShared, nil, otherTab)

	var firstSawAllInvalid, firstSawOwnInvalid bool
	probe1.cancel = func() {
		firstSawAllInvalid = probe2.gate.invalid.Load() && probeActivation.gate.invalid.Load()
		firstSawOwnInvalid = probe1.gate.invalid.Load()
	}
	probe2.cancel = func() {
		if !probe2.gate.invalid.Load() {
			t.Error("probe 2 cancel called before its gate was invalidated")
		}
	}
	probeActivation.cancel = func() {
		if !probeActivation.gate.invalid.Load() {
			t.Error("activation probe cancel called before its gate was invalidated")
		}
	}
	var sharedCanceled bool
	probeShared.cancel = func() { sharedCanceled = true }

	a.cancelPreviewBatchesForTab(tab)
	if !firstSawOwnInvalid || !firstSawAllInvalid {
		t.Fatalf("tab cancel canceled probe 1 before invalidating the tab's probes: own=%v others=%v",
			firstSawOwnInvalid, firstSawAllInvalid)
	}
	if !probe1.done || !probe2.done || !probe1.gate.invalid.Load() || !probe2.gate.invalid.Load() {
		t.Fatalf("batch probes after tab cancel: done=%v/%v invalid=%v/%v",
			probe1.done, probe2.done, probe1.gate.invalid.Load(), probe2.gate.invalid.Load())
	}
	if probeActivation.done || !probeActivation.gate.invalid.Load() {
		t.Fatalf("activation probe after tab cancel: done=%v invalid=%v, want false/true",
			probeActivation.done, probeActivation.gate.invalid.Load())
	}
	if !activationListener.active {
		t.Fatal("activation listener was removed by cancelPreviewBatchesForTab")
	}
	if probeShared.done || probeShared.gate.invalid.Load() || sharedCanceled || !sharedOtherListener.active {
		t.Fatalf("shared probe after tab cancel: done=%v invalid=%v canceled=%v otherActive=%v, want false/false/false/true",
			probeShared.done, probeShared.gate.invalid.Load(), sharedCanceled, sharedOtherListener.active)
	}
	if len(a.previewPending) != 2 {
		t.Fatalf("pending probes after tab cancel = %d, want 2 (activation + shared)", len(a.previewPending))
	}
}

// TestPreviewBulkCancellationAdvancesEpochBeforeContextCancel pins that
// Shutdown and Disconnect/transport-loss publish preview invalidation before
// they cancel the root/connection contexts whose propagation is not atomic.
func TestPreviewBulkCancellationAdvancesEpochBeforeContextCancel(t *testing.T) {
	t.Run("Shutdown", func(t *testing.T) {
		env := newTestEnv(t, nil)
		env.connectOK()
		a := env.app
		before := a.previewEpoch.Load()
		origRootCancel := a.rootCancel
		var epochAtRootCancel atomic.Uint64
		var rootCalled atomic.Bool
		a.rootCancel = func() {
			rootCalled.Store(true)
			epochAtRootCancel.Store(a.previewEpoch.Load())
			origRootCancel()
		}
		a.Shutdown()
		if !rootCalled.Load() {
			t.Fatal("Shutdown did not call rootCancel")
		}
		if got := epochAtRootCancel.Load(); got <= before {
			t.Fatalf("preview epoch at rootCancel = %d, want > %d (must invalidate before cancel propagation)", got, before)
		}
	})

	t.Run("Disconnect", func(t *testing.T) {
		env := newTestEnv(t, nil)
		env.connectOK()
		a := env.app
		before := a.previewEpoch.Load()
		origConnCancel := a.connCancel
		var epochAtConnCancel atomic.Uint64
		var connCalled atomic.Bool
		a.connCancel = func() {
			connCalled.Store(true)
			epochAtConnCancel.Store(a.previewEpoch.Load())
			origConnCancel()
		}
		a.Disconnect()
		if !connCalled.Load() {
			t.Fatal("Disconnect did not cancel the connection context")
		}
		if got := epochAtConnCancel.Load(); got <= before {
			t.Fatalf("preview epoch at connCancel = %d, want > %d (must invalidate before cancel propagation)", got, before)
		}
	})

	t.Run("TransportError", func(t *testing.T) {
		env := newTestEnv(t, nil)
		env.connectOK()
		a := env.app
		before := a.previewEpoch.Load()
		origConnCancel := a.connCancel
		var epochAtConnCancel atomic.Uint64
		a.connCancel = func() {
			epochAtConnCancel.Store(a.previewEpoch.Load())
			origConnCancel()
		}
		a.handleTransportError(a.gen, remote.Wrap(remote.KindDisconnected, "read", errors.New("lost")))
		if got := epochAtConnCancel.Load(); got <= before {
			t.Fatalf("preview epoch at connCancel = %d, want > %d (must invalidate before cancel propagation)", got, before)
		}
	})
}

// TestViewerReloadInvalidatesOldGateBeforeCancel pins the reload window: the
// old attempt's gate is invalidated before its context is canceled, and the
// new generation still runs to ready.
func TestViewerReloadInvalidatesOldGateBeforeCancel(t *testing.T) {
	home := previewBudgetHome
	path := home + "/note.txt"
	data := []byte("reload viewer body")
	fsys := newFakeFS(home)
	fsys.setFile(path, data)
	fsys.setDir(home, fileEntry(path, data, time.Time{}))
	env := newTestEnv(t, fsys)
	env.connectOK()
	a := env.app

	v := a.createViewer(fileEntry(path, data, time.Time{}), true)
	oldGate := &previewGate{}
	var oldCancelCalled, oldGateInvalidAtCancel bool
	v.gate = oldGate
	v.cancel = func() {
		oldCancelCalled = true
		oldGateInvalidAtCancel = oldGate.invalid.Load()
	}
	v.Retry()
	if !oldCancelCalled || !oldGateInvalidAtCancel || !oldGate.invalid.Load() {
		t.Fatalf("old attempt canceled before gate invalidation: canceled=%v invalidAtCancel=%v invalid=%v",
			oldCancelCalled, oldGateInvalidAtCancel, oldGate.invalid.Load())
	}
	m := env.waitViewer("reloaded viewer ready", v, PreviewReady)
	if m.Kind != PreviewText || m.Text != string(data) {
		t.Fatalf("reloaded viewer = %+v, want ready text %q", m, string(data))
	}
	v.Close()
}

func TestAbandonPreviewListenersInvalidatesSharedProbesAndCancelsBatches(t *testing.T) {
	a := &App{
		previewRuntime: previewRuntime{
			previewBatches: make(map[*previewBatch]struct{}),
			previewPending: make(map[string]*previewProbe),
		},
	}
	qCanceled := false
	var qInvalidWhenCanceled bool
	q := &previewProbe{entry: remote.Entry{Path: "/q"}, kind: preview.KindText}
	q.cancel = func() {
		qCanceled = true
		qInvalidWhenCanceled = q.gate.invalid.Load()
	}
	p := &previewProbe{entry: remote.Entry{Path: "/p"}, kind: preview.KindText, done: true}
	b1 := &previewBatch{}
	b2 := &previewBatch{}
	pL1 := &previewListener{probe: p, batch: b1, active: true}
	pL2 := &previewListener{probe: p, batch: b2, active: true}
	qL1 := &previewListener{probe: q, batch: b1, active: true}
	qL2 := &previewListener{probe: q, batch: b2, active: true}
	p.listeners = []*previewListener{pL1, pL2}
	q.listeners = []*previewListener{qL1, qL2}
	b1.listeners = []*previewListener{pL1, qL1}
	b1.pending = 2
	b2.listeners = []*previewListener{pL2, qL2}
	b2.pending = 2
	a.previewBatches[b1] = struct{}{}
	a.previewBatches[b2] = struct{}{}
	a.previewPending[q.entry.Path] = q

	a.abandonPreviewListeners(p.listeners)
	if !p.gate.invalid.Load() || !q.gate.invalid.Load() {
		t.Fatalf("abandoned probes not invalidated: p=%v q=%v", p.gate.invalid.Load(), q.gate.invalid.Load())
	}
	if !qCanceled || !qInvalidWhenCanceled || !q.done {
		t.Fatalf("shared probe cancel state canceled=%v invalidAtCancel=%v done=%v", qCanceled, qInvalidWhenCanceled, q.done)
	}
	if !b1.finished || !b2.finished || len(a.previewBatches) != 0 || len(a.previewPending) != 0 {
		t.Fatalf("batches/probes left after abandon: finished=%v/%v batches=%d pending=%d", b1.finished, b2.finished, len(a.previewBatches), len(a.previewPending))
	}
	for _, l := range []*previewListener{pL1, pL2, qL1, qL2} {
		if l.active {
			t.Fatal("abandoned listener remains active")
		}
	}
}
