package app

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"linux-file-look/internal/preview"
	"linux-file-look/internal/remote"
)

// previewProbe is one in-flight text-candidate preflight. It reads the file at
// most once; accepted candidates are materialized as viewers from this result
// without opening the remote file again. Several requests for the same path
// wait on one probe.
type previewProbe struct {
	entry     remote.Entry
	ordinary  bool
	kind      preview.Kind
	cancel    context.CancelFunc
	gate      previewGate
	listeners []*previewListener
	done      bool
}

// previewListener is one activation or batch waiting for a probe. target is
// used by direct API requests without an owning tab; tab requests resolve
// their browser window at delivery time, following a tab moved to another
// window and silently dropping if the tab was closed.
type previewListener struct {
	probe  *previewProbe
	target string
	tab    *BrowserTab
	batch  *previewBatch
	active bool
}

// previewBatch groups the entries of one "preview selected" action. It emits
// at most one notice, after every asynchronous probe has settled, and only if
// at least one ordinary file was skipped as unsupported.
type previewBatch struct {
	target    string
	tab       *BrowserTab
	listeners []*previewListener
	pending   int
	skipped   int
	opened    int
	finished  bool
}

// OpenPreviewEntries asks for a preview of every ordinary preview candidate in
// entries. Known-binary files are skipped immediately; text candidates are
// sniffed asynchronously and only non-binary files get a viewer. Unsupported
// entries never reach the viewer-opened hook. A batch with any skipped files
// emits one informational notice after all probes settle, naming how many were
// skipped; when every candidate is unsupported no window is opened. The
// returned slice holds viewers that were available synchronously (already
// open, image or non-ambiguous video); text and ambiguous .ts viewers arrive
// later through the hook.
func (a *App) OpenPreviewEntries(entries []remote.Entry) []*Viewer {
	return a.openPreviewEntries(nil, entries)
}

// OpenPreviewEntriesForTab is OpenPreviewEntries for a request made from tab.
// The skip notice is shown only in the tab's current browser window and the
// request is canceled when the tab closes or the connection goes away.
func (a *App) OpenPreviewEntriesForTab(tab *BrowserTab, entries []remote.Entry) []*Viewer {
	if tab == nil || tab.closed {
		return nil
	}
	return a.openPreviewEntries(tab, entries)
}

func (a *App) openPreviewEntries(tab *BrowserTab, entries []remote.Entry) []*Viewer {
	if a.closed || a.Phase.Peek() != PhaseConnected {
		return nil
	}
	ordinary := 0
	for _, entry := range entries {
		if isOrdinaryFile(entry) && entry.Path != "" {
			ordinary++
		}
	}
	if ordinary == 0 {
		return nil
	}
	batch := &previewBatch{tab: tab}
	a.previewBatches[batch] = struct{}{}
	seen := make(map[string]struct{}, ordinary)
	var out []*Viewer
	for _, entry := range entries {
		if !isOrdinaryFile(entry) || entry.Path == "" {
			continue
		}
		if _, dup := seen[entry.Path]; dup {
			continue
		}
		seen[entry.Path] = struct{}{}
		if v, _ := a.requestPreview(entry, true, "", tab, batch); v != nil {
			out = append(out, v)
		}
	}
	a.maybeFinishPreviewBatch(batch)
	return out
}

// requestPreview is the single policy shared by OpenViewer, tab activation and
// OpenPreviewEntries. It returns a viewer synchronously only when one already
// exists or the candidate needs no content preflight (image, or non-ambiguous
// video). Text candidates and ambiguous video extensions such as .ts return
// nil and a listener while their probe runs; a binary .ts probe resolves to a
// video viewer.
func (a *App) requestPreview(entry remote.Entry, ordinary bool, target string, owner *BrowserTab, batch *previewBatch) (*Viewer, *previewListener) {
	if a.closed || a.Phase.Peek() != PhaseConnected || a.sessionFS == nil || entry.Path == "" {
		return nil, nil
	}
	// An already-open viewer always wins: activation focuses it without
	// consulting the current file's type or starting another read.
	if existing := a.viewerByPath[entry.Path]; existing != nil && !existing.closed {
		a.focusViewer(existing)
		if batch != nil {
			batch.opened++
		}
		return existing, nil
	}

	kind := preview.Classify(entry.Name)
	switch kind {
	case preview.KindOther:
		if batch != nil {
			batch.skipped++
		} else {
			a.notifyPreviewUnsupported(target, owner, entry.Name)
		}
		return nil, nil
	case preview.KindImage, preview.KindVideo:
		// .ts may be an MPEG-TS video or TypeScript source: sniff the content
		// through the text preflight before deciding which viewer to open.
		if kind == preview.KindVideo && preview.IsAmbiguousVideoExt(entry.Name) {
			break
		}
		v := a.openImmediateViewer(entry, ordinary)
		if batch != nil {
			batch.opened++
		}
		return v, nil
	}

	probe := a.previewPending[entry.Path]
	if probe == nil {
		probe = a.startPreviewProbe(entry, ordinary)
	}
	if batch == nil {
		// Direct API calls for the same window while the probe is in flight
		// coalesce into one request instead of stacking identical outcomes.
		for _, other := range probe.listeners {
			if other.active && other.batch == nil && other.tab == owner && other.target == target {
				return nil, nil
			}
		}
	}
	listener := &previewListener{
		probe: probe, target: target, tab: owner, batch: batch, active: true,
	}
	probe.listeners = append(probe.listeners, listener)
	if batch != nil {
		batch.listeners = append(batch.listeners, listener)
		batch.pending++
	}
	return nil, listener
}

func (a *App) startPreviewProbe(entry remote.Entry, ordinary bool) *previewProbe {
	ctx, cancel := context.WithCancel(a.connCtx)
	probe := &previewProbe{
		entry: entry, ordinary: ordinary, kind: preview.KindText, cancel: cancel,
	}
	a.previewPending[entry.Path] = probe
	fs := a.sessionFS
	helper, helperEpoch, _ := a.textProbeHelper()
	gen := a.gen
	epoch := a.previewEpoch.Load()
	a.background.Add(1)
	go func() {
		defer a.background.Done()
		result, err := a.runPreviewTaskWithHelper(ctx, &probe.gate, epoch, fs, entry, preview.KindText, helper, helperEpoch)
		cancel()
		a.dispatch(func() { a.resolvePreviewProbe(probe, gen, result, err) })
	}()
	return probe
}

// resolvePreviewProbe runs on the UI thread. A probe canceled by a newer
// activation, tab close, disconnect or shutdown is already marked done and its
// late result is ignored without any notice or viewer.
func (a *App) resolvePreviewProbe(probe *previewProbe, gen uint64, result *previewTaskResult, err error) {
	if probe == nil || probe.done {
		return
	}
	if a.closed || gen != a.gen || a.Phase.Peek() != PhaseConnected {
		a.cancelPreviewProbe(probe)
		return
	}
	probe.done = true
	if result != nil && result.helperFatal != nil {
		a.handleThumbnailFatal(result.helperEpoch, result.helperFatal)
		result.helperFatal = nil
	}
	if probe.cancel != nil {
		probe.cancel()
		probe.cancel = nil
	}
	if a.previewPending[probe.entry.Path] == probe {
		delete(a.previewPending, probe.entry.Path)
	}
	listeners := probe.listeners
	probe.listeners = nil

	if errors.Is(err, context.Canceled) || remote.IsCanceled(err) {
		a.abandonPreviewListeners(listeners)
		return
	}
	if remote.IsDisconnect(err) || errors.Is(err, context.DeadlineExceeded) {
		// The connection is gone: invalidate all queued preview work before
		// abandoning this probe's batch frees a slot for an old-generation task.
		a.invalidatePreviewWork()
		a.abandonPreviewListeners(listeners)
		a.handleTransportError(gen, err)
		return
	}

	binary := err == nil && result != nil && result.text.Binary
	for _, listener := range listeners {
		if !listener.active {
			continue
		}
		if listener.batch != nil && listener.batch.finished {
			listener.active = false
			continue
		}
		if listener.tab != nil && listener.tab.closed {
			listener.active = false
			continue
		}
		listener.active = false
		if binary {
			if preview.IsAmbiguousVideoExt(probe.entry.Name) {
				// Binary .ts content is an MPEG-TS video: open the video viewer
				// from the already-completed preflight verdict.
				v := a.materializeVideoViewer(probe)
				if listener.batch != nil {
					listener.batch.pending--
					if v != nil {
						listener.batch.opened++
					}
					a.maybeFinishPreviewBatch(listener.batch)
				}
				continue
			}
			if listener.batch != nil {
				listener.batch.pending--
				listener.batch.skipped++
				a.maybeFinishPreviewBatch(listener.batch)
			} else {
				a.notifyPreviewUnsupported(listener.target, listener.tab, probe.entry.Name)
			}
			continue
		}
		// Non-binary text, including empty files, and ordinary read errors
		// become viewers from this already-read result (no second Open).
		v := a.materializeProbeViewer(probe, result, err)
		if listener.batch != nil {
			listener.batch.pending--
			if v != nil {
				listener.batch.opened++
			}
			a.maybeFinishPreviewBatch(listener.batch)
		}
	}
}

// materializeProbeViewer publishes the already-read text result directly,
// then announces the new window. It never calls reload, so a preflight pass
// never causes a second remote read.
func (a *App) materializeProbeViewer(probe *previewProbe, result *previewTaskResult, err error) *Viewer {
	if existing := a.viewerByPath[probe.entry.Path]; existing != nil && !existing.closed {
		return a.focusViewer(existing)
	}
	v := a.createViewerWithKind(probe.entry, probe.ordinary, probe.kind)
	v.finish(probe.kind, result, err)
	if hook := a.viewerOpened; hook != nil {
		hook(v, true)
	}
	return v
}

// materializeVideoViewer opens (or focuses) the video viewer for an ambiguous
// video extension whose preflight read found binary content. The probe has
// already resolved the kind, so no second text read is made; the video stream
// opens the remote file only when the player requests ranges.
func (a *App) materializeVideoViewer(probe *previewProbe) *Viewer {
	if existing := a.viewerByPath[probe.entry.Path]; existing != nil && !existing.closed {
		return a.focusViewer(existing)
	}
	v := a.createViewerWithKind(probe.entry, probe.ordinary, preview.KindVideo)
	v.reload(false)
	if hook := a.viewerOpened; hook != nil {
		hook(v, true)
	}
	return v
}

// abandonPreviewListeners silently cancels listeners of a probe that ended
// without a verdict (remote cancellation). Batches are canceled with no notice.
func (a *App) abandonPreviewListeners(listeners []*previewListener) {
	// Collect every affected batch and invalidate all shared probe gates
	// before canceling any batch context. Canceling batches one by one can
	// otherwise let a sibling wake after a slot is released while a probe it
	// shares with the next batch still appears valid.
	var batches []*previewBatch
	var seenBatches map[*previewBatch]struct{}
	for _, listener := range listeners {
		if listener == nil || !listener.active {
			continue
		}
		if listener.batch != nil && !listener.batch.finished {
			if seenBatches == nil {
				seenBatches = make(map[*previewBatch]struct{})
			}
			if _, seen := seenBatches[listener.batch]; !seen {
				seenBatches[listener.batch] = struct{}{}
				batches = append(batches, listener.batch)
			}
		}
		if listener.probe != nil {
			listener.probe.gate.invalidate()
		}
	}
	a.invalidateProbesForBatches(batches)
	for _, batch := range batches {
		a.cancelPreviewBatchNoInvalidate(batch)
	}
	for _, listener := range listeners {
		if listener == nil || !listener.active {
			continue
		}
		listener.active = false
	}
}

// removePreviewListener detaches one waiting request. The probe is canceled
// only when no active listener remains, so a closed tab or superseded
// activation cannot disturb another window waiting on the same path.
func (a *App) removePreviewListener(listener *previewListener) {
	if listener == nil || !listener.active {
		return
	}
	listener.active = false
	probe := listener.probe
	if probe == nil {
		return
	}
	for i, candidate := range probe.listeners {
		if candidate == listener {
			probe.listeners = slices.Delete(probe.listeners, i, i+1)
			break
		}
	}
	if len(probe.listeners) == 0 {
		a.cancelPreviewProbe(probe)
	}
}

// cancelPreviewProbe stops a preflight and marks it done before its goroutine
// can post back, so its late result cannot open a viewer or emit a notice.
func (a *App) cancelPreviewProbe(probe *previewProbe) {
	if probe == nil || probe.done {
		return
	}
	probe.done = true
	probe.gate.invalidate()
	if probe.cancel != nil {
		probe.cancel()
		probe.cancel = nil
	}
	if a.previewPending[probe.entry.Path] == probe {
		delete(a.previewPending, probe.entry.Path)
	}
	listeners := probe.listeners
	probe.listeners = nil
	for _, listener := range listeners {
		if !listener.active {
			continue
		}
		listener.active = false
		if listener.batch != nil && !listener.batch.finished {
			listener.batch.pending--
		}
	}
}

// invalidateProbesForBatches marks, before any context is canceled, every
// probe that will lose its last active listener when batches are canceled.
// Canceling one probe can wake its running task and free a slot while a queued
// sibling's context has not been canceled yet; the invalidated gate makes that
// sibling return without starting I/O. Probes that still have an active
// listener outside the canceled batches are left untouched.
func (a *App) invalidateProbesForBatches(batches []*previewBatch) {
	if len(batches) == 0 {
		return
	}
	canceling := make(map[*previewBatch]struct{}, len(batches))
	for _, batch := range batches {
		if batch != nil {
			canceling[batch] = struct{}{}
		}
	}
	seen := make(map[*previewProbe]struct{})
	for _, batch := range batches {
		if batch == nil {
			continue
		}
		for _, listener := range batch.listeners {
			if !listener.active || listener.probe == nil {
				continue
			}
			probe := listener.probe
			if _, ok := seen[probe]; ok {
				continue
			}
			seen[probe] = struct{}{}
			remaining := false
			for _, other := range probe.listeners {
				if !other.active {
					continue
				}
				if other.batch != nil {
					if _, canceled := canceling[other.batch]; canceled {
						continue
					}
				}
				remaining = true
				break
			}
			if !remaining {
				probe.gate.invalidate()
			}
		}
	}
}

// invalidateProbesForTab marks queued probes owned only by tab before closing
// cancels the tab's batches and pending activation. A probe shared with
// another tab, a direct request or a surviving batch keeps its gate valid.
func (a *App) invalidateProbesForTab(tab *BrowserTab) {
	for _, probe := range a.previewPending {
		owned := false
		kept := false
		for _, listener := range probe.listeners {
			if !listener.active {
				continue
			}
			if listener.tab == tab {
				owned = true
			} else {
				kept = true
				break
			}
		}
		if owned && !kept {
			probe.gate.invalidate()
		}
	}
}

// cancelPreviewBatch cancels a whole multi-selection request without notice.
func (a *App) cancelPreviewBatch(batch *previewBatch) {
	if batch == nil || batch.finished {
		return
	}
	a.invalidateProbesForBatches([]*previewBatch{batch})
	a.cancelPreviewBatchNoInvalidate(batch)
}

func (a *App) cancelPreviewBatchNoInvalidate(batch *previewBatch) {
	if batch == nil || batch.finished {
		return
	}
	batch.finished = true
	delete(a.previewBatches, batch)
	listeners := batch.listeners
	batch.listeners = nil
	batch.pending = 0
	for _, listener := range listeners {
		if listener.active {
			a.removePreviewListener(listener)
		}
	}
}

func (a *App) cancelPreviewBatchesForTab(tab *BrowserTab) {
	if tab == nil {
		return
	}
	a.invalidateProbesForTab(tab)
	var batches []*previewBatch
	for batch := range a.previewBatches {
		if batch.tab == tab {
			batches = append(batches, batch)
		}
	}
	a.invalidateProbesForBatches(batches)
	for _, batch := range batches {
		a.cancelPreviewBatchNoInvalidate(batch)
	}
}

// cancelAllPreviewWork cancels every pending preflight and batch. It is called
// before viewer teardown on disconnect, reconnect and shutdown, so stale
// probes cannot show skip notices or create viewers after the session ends.
func (a *App) cancelAllPreviewWork() {
	for _, probe := range a.previewPending {
		probe.gate.invalidate()
	}
	var batches []*previewBatch
	for batch := range a.previewBatches {
		batches = append(batches, batch)
	}
	for _, batch := range batches {
		a.cancelPreviewBatchNoInvalidate(batch)
	}
	var probes []*previewProbe
	for _, probe := range a.previewPending {
		probes = append(probes, probe)
	}
	for _, probe := range probes {
		a.cancelPreviewProbe(probe)
	}
}

// maybeFinishPreviewBatch emits the batch's single notice once all probes
// settle. No skipped files means no notice; some opened files are summarized
// alongside the count, and an all-unsupported selection says no window opened.
func (a *App) maybeFinishPreviewBatch(batch *previewBatch) {
	if batch == nil || batch.finished || batch.pending > 0 {
		return
	}
	batch.finished = true
	batch.listeners = nil
	delete(a.previewBatches, batch)
	if batch.skipped == 0 {
		return
	}
	windowID, ok := previewNoticeTarget(batch.target, batch.tab)
	if !ok {
		return
	}
	title := fmt.Sprintf("已跳过 %d 个不支持预览的文件", batch.skipped)
	description := "其余文件已在新窗口中打开或聚焦。"
	if batch.opened == 0 {
		description = "所选文件均不支持预览，未打开新窗口。"
	}
	a.notifyWindow(windowID, NoticeInfo, title, description)
}

// previewNoticeTarget resolves the initiating browser window. A tab request
// follows the tab if it moved; a closed tab has no target and emits nothing.
func previewNoticeTarget(target string, tab *BrowserTab) (string, bool) {
	if tab != nil {
		if tab.closed || tab.window == nil {
			return "", false
		}
		return tab.window.ID, true
	}
	return target, true
}

// notifyPreviewUnsupported shows the passive rejection in the initiating
// window. The original unsupported phrase stays the title; the file name is
// the description so multi-window targeting and text retention are clear.
func (a *App) notifyPreviewUnsupported(target string, tab *BrowserTab, name string) {
	windowID, ok := previewNoticeTarget(target, tab)
	if !ok {
		return
	}
	a.notifyWindow(windowID, NoticeInfo, "不支持预览此类型", "“"+name+"”无法在应用内预览。")
}
