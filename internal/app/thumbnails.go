package app

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"io"
	"path"
	"strings"
	"sync/atomic"
	"time"

	"github.com/egoist/mygo/ui"

	"linux-file-look/internal/config"
	"linux-file-look/internal/preview"
	"linux-file-look/internal/remote"
	"linux-file-look/internal/thumbhelper"
)

const (
	thumbnailConcurrency  = 2
	thumbnailGrace        = 800 * time.Millisecond
	thumbnailStatsTimeout = 3 * time.Second
)

// ThumbnailCacheInfo mirrors the helper's server-cache counters for the UI.
type ThumbnailCacheInfo struct {
	UsedBytes uint64
	MaxBytes  uint64
	Entries   uint64
	Hits      uint64
	Misses    uint64
	Evictions uint64
	Writes    uint64
	Errors    uint64
	Enabled   bool
	Safe      bool
}

// ThumbnailStatus is the immutable snapshot shown by the thumbnail dialog.
type ThumbnailStatus struct {
	Supported     bool
	Enabled       bool
	Active        bool
	Starting      bool
	BuildID       string
	Version       string
	RemoteVersion string
	RemoteBuildID string
	Message       string
	CacheKnown    bool
	Cache         ThumbnailCacheInfo
}

// ThumbnailView is what a list cell binds to: a small prepared bitmap or nil
// (show the original file-type icon).
type ThumbnailView struct {
	Bitmap *ui.Bitmap
	Width  int
	Height int
}

type thumbCacheKey struct {
	path         string
	size         int64
	mtimeSeconds int64
}

type thumbCached struct {
	bitmap   *ui.Bitmap
	width    int
	height   int
	bytes    int64
	lastUsed uint64
}

type thumbVisibleRow struct {
	token uint64
	tab   *BrowserTab
	entry remote.Entry
	order uint64
}

type thumbJob struct {
	key     thumbCacheKey
	req     thumbhelper.Request
	cancel  context.CancelFunc
	running bool
	retired bool
}

// IsThumbnailEntry reports whether entry is a regular image file eligible
// for the optional list-thumbnail helper. Symlinks and directories are never
// requested.
func IsThumbnailEntry(entry remote.Entry) bool {
	return isOrdinaryFile(entry) && preview.IsImageExt(entry.Name)
}

func thumbnailKey(entry remote.Entry) thumbCacheKey {
	return thumbCacheKey{path: entry.Path, size: entry.Size, mtimeSeconds: entry.ModTime.Unix()}
}

func thumbnailSettingsFromConfig(cfg *config.ThumbnailConfig, override thumbhelper.Settings) (thumbhelper.Settings, error) {
	if override != (thumbhelper.Settings{}) {
		return override.Normalize()
	}
	s := thumbhelper.DefaultSettings()
	if cfg != nil {
		if cfg.Quality != "" {
			maxSide, jpegQuality, ok := thumbhelper.QualityPreset(cfg.Quality)
			if !ok {
				return thumbhelper.Settings{}, fmt.Errorf("invalid thumbnail quality %q", cfg.Quality)
			}
			s.MaxSide = maxSide
			s.JPEGQuality = jpegQuality
		}
		if cfg.MaxSide != 0 {
			s.MaxSide = cfg.MaxSide
		}
		if cfg.SourceMaxBytes != 0 {
			s.SourceMaxBytes = cfg.SourceMaxBytes
		}
		if cfg.SourceMaxPixels != 0 {
			s.SourceMaxPixels = cfg.SourceMaxPixels
		}
		if cfg.TimeoutMS != 0 {
			s.Timeout = time.Duration(cfg.TimeoutMS) * time.Millisecond
		}
		if cfg.CacheMaxBytes != 0 {
			s.CacheMaxBytes = cfg.CacheMaxBytes
		}
		if cfg.CacheTTLHours != 0 {
			s.CacheTTL = time.Duration(cfg.CacheTTLHours) * time.Hour
		}
		if cfg.JPEGQuality != 0 {
			s.JPEGQuality = cfg.JPEGQuality
		}
	}
	return s.Normalize()
}

func (a *App) initThumbnails() {
	a.thumbVisible = make(map[uint64]*thumbVisibleRow)
	a.thumbVisibleByKey = make(map[thumbCacheKey]int)
	a.thumbSignals = make(map[thumbCacheKey]*ui.Signal[ThumbnailView])
	a.thumbJobs = make(map[thumbCacheKey]*thumbJob)
	a.thumbCache = make(map[thumbCacheKey]*thumbCached)
	a.thumbFailed = make(map[thumbCacheKey]uint64)
	if a.videoWarmups == nil {
		a.videoWarmups = newVideoWarmupStore(4, 8<<20)
	}
	if a.thumbSettings == (thumbhelper.Settings{}) {
		a.thumbSettings = thumbhelper.DefaultSettings()
	}
	if a.thumbProvider != nil {
		a.thumbStatus.Supported = a.thumbProvider.Available()
		a.thumbStatus.BuildID = a.thumbProvider.BuildID()
		a.thumbStatus.Version = a.thumbProvider.Version()
	}
	if !a.thumbStatus.Supported {
		a.thumbStatus.Message = "当前版本未提供可用的缩略图助手。"
	} else {
		a.thumbStatus.Message = "缩略图助手默认关闭；可在“设置”中显式启用。"
	}
	a.ThumbnailState.Set(a.thumbStatus)
}

// thumbnailProfileEnabled reports whether the saved profile has a valid
// opt-in for the currently embedded helper build.
func (a *App) thumbnailProfileEnabled(profile config.Connection) bool {
	if a.thumbProvider == nil || !a.thumbProvider.Available() {
		return false
	}
	return profile.ThumbnailsEnabled && profile.ThumbnailsBuildID != "" && profile.ThumbnailsBuildID == a.thumbProvider.BuildID()
}

func (a *App) setThumbStatus(fn func(*ThumbnailStatus)) {
	st := a.thumbStatus
	fn(&st)
	a.thumbStatus = st
	a.ThumbnailState.Set(st)
}

func (a *App) bumpThumbnailRevision() {
	a.thumbRevision++
	a.ThumbnailRevision.Set(a.thumbRevision)
}

// ThumbnailRowVisible registers a mounted image row and returns its token.
// The table's virtualization calls this only while a row's first cell is
// mounted, so only currently visible rows become eligible for requests.
func (a *App) ThumbnailRowVisible(tab *BrowserTab, entry remote.Entry) uint64 {
	token, _ := a.ThumbnailSignal(tab, entry)
	return token
}

// ThumbnailSignal registers a mounted image row and returns its token along
// with a per-key reactive ThumbnailView signal so thumbnail arrivals only
// invalidate cells showing that image instead of fanning out to every mounted
// row via ThumbnailRevision.
func (a *App) ThumbnailSignal(tab *BrowserTab, entry remote.Entry) (uint64, *ui.Signal[ThumbnailView]) {
	if a == nil {
		return 0, nil
	}
	a.thumbNextView++
	token := a.thumbNextView
	if a.closed || tab == nil || tab.closed || !IsThumbnailEntry(entry) {
		return token, nil
	}
	if a.thumbVisible == nil {
		a.thumbVisible = make(map[uint64]*thumbVisibleRow)
	}
	if a.thumbVisibleByKey == nil {
		a.thumbVisibleByKey = make(map[thumbCacheKey]int)
	}
	if a.thumbSignals == nil {
		a.thumbSignals = make(map[thumbCacheKey]*ui.Signal[ThumbnailView])
	}
	key := thumbnailKey(entry)
	sig := a.thumbSignals[key]
	if sig == nil {
		sig = ui.NewSignal(ThumbnailView{})
		a.thumbSignals[key] = sig
	}
	a.thumbUseSeq++
	a.thumbVisible[token] = &thumbVisibleRow{token: token, tab: tab, entry: entry, order: a.thumbUseSeq}
	a.thumbVisibleByKey[key]++
	if a.thumbActive && a.thumbSession != nil && a.Phase.Peek() == PhaseConnected {
		if c := a.thumbCache[key]; c != nil && c.bitmap != nil {
			a.thumbUseSeq++
			c.lastUsed = a.thumbUseSeq
			sig.Set(ThumbnailView{Bitmap: c.bitmap, Width: c.width, Height: c.height})
			return token, sig
		}
		if _, failed := a.thumbFailed[key]; failed {
			return token, sig
		}
		if _, running := a.thumbJobs[key]; running {
			return token, sig
		}
		if a.thumbRunning < thumbnailConcurrency {
			a.scheduleThumbnails()
		}
	}
	return token, sig
}

// ThumbnailRowHidden unregisters a row that scrolled out, closed or changed
// directory, canceling any request no longer backed by a visible row.
func (a *App) ThumbnailRowHidden(tab *BrowserTab, token uint64) {
	if a == nil || token == 0 {
		return
	}
	row, ok := a.thumbVisible[token]
	if !ok || (tab != nil && row.tab != tab) {
		return
	}
	delete(a.thumbVisible, token)
	key := thumbnailKey(row.entry)
	if a.thumbVisibleByKey != nil {
		if n := a.thumbVisibleByKey[key]; n > 1 {
			a.thumbVisibleByKey[key] = n - 1
			return
		}
		delete(a.thumbVisibleByKey, key)
	}
	delete(a.thumbSignals, key)
	if a.thumbActive {
		if job := a.thumbJobs[key]; job != nil {
			a.retireThumbJob(job)
			a.scheduleThumbnails()
		}
	}
}

// ThumbnailFor returns the prepared small bitmap matching entry's current
// listing identity. The UI calls it inside a binding that also reads
// ThumbnailRevision.
func (a *App) ThumbnailFor(tab *BrowserTab, entry remote.Entry) ThumbnailView {
	if a == nil || a.closed || !a.thumbActive || a.thumbSession == nil || tab == nil || tab.closed {
		return ThumbnailView{}
	}
	if a.Phase.Peek() != PhaseConnected || !IsThumbnailEntry(entry) {
		return ThumbnailView{}
	}
	if c := a.thumbCache[thumbnailKey(entry)]; c != nil && c.bitmap != nil {
		a.thumbUseSeq++
		c.lastUsed = a.thumbUseSeq
		return ThumbnailView{Bitmap: c.bitmap, Width: c.width, Height: c.height}
	}
	return ThumbnailView{}
}

func (a *App) clearThumbnailViewsForTab(tab *BrowserTab) {
	if a == nil || tab == nil {
		return
	}
	var emptiedKeys []thumbCacheKey
	removed := false
	for token, row := range a.thumbVisible {
		if row.tab != tab {
			continue
		}
		delete(a.thumbVisible, token)
		removed = true
		key := thumbnailKey(row.entry)
		if a.thumbVisibleByKey != nil {
			if n := a.thumbVisibleByKey[key]; n > 1 {
				a.thumbVisibleByKey[key] = n - 1
				continue
			}
			delete(a.thumbVisibleByKey, key)
		}
		delete(a.thumbSignals, key)
		emptiedKeys = append(emptiedKeys, key)
	}
	if removed && a.thumbActive {
		for _, key := range emptiedKeys {
			if job := a.thumbJobs[key]; job != nil {
				a.retireThumbJob(job)
			}
		}
		a.scheduleThumbnails()
	}
}

// reconcileThumbnailJobs cancels jobs that no longer have any visible row
// backing them (for example after scrolling the row away).
func (a *App) reconcileThumbnailJobs() {
	if a == nil || !a.thumbActive {
		return
	}
	if len(a.thumbJobs) > 0 && a.thumbSession != nil && a.Phase.Peek() == PhaseConnected {
		for key, job := range a.thumbJobs {
			if !a.isThumbKeyWanted(key) {
				a.retireThumbJob(job)
			}
		}
	} else {
		for _, job := range a.thumbJobs {
			a.retireThumbJob(job)
		}
	}
	a.scheduleThumbnails()
}

func (a *App) isThumbKeyWanted(key thumbCacheKey) bool {
	if _, done := a.thumbCache[key]; done {
		return false
	}
	if _, failed := a.thumbFailed[key]; failed {
		return false
	}
	return a.thumbVisibleByKey[key] > 0
}

func (a *App) retireThumbJob(job *thumbJob) {
	if job == nil || job.retired {
		return
	}
	job.retired = true
	if job.cancel != nil {
		job.cancel()
	}
	if a.thumbJobs[job.key] == job {
		delete(a.thumbJobs, job.key)
	}
}

func (a *App) scheduleThumbnails() {
	if a == nil || a.closed || !a.thumbActive || a.thumbSession == nil || a.Phase.Peek() != PhaseConnected {
		return
	}
	for a.thumbRunning < thumbnailConcurrency {
		var bestRow *thumbVisibleRow
		var bestKey thumbCacheKey
		for _, row := range a.thumbVisible {
			if row.tab == nil || row.tab.closed || !IsThumbnailEntry(row.entry) {
				continue
			}
			if bestRow != nil && row.order >= bestRow.order {
				continue
			}
			key := thumbnailKey(row.entry)
			if _, exists := a.thumbJobs[key]; exists {
				continue
			}
			if _, done := a.thumbCache[key]; done {
				continue
			}
			if _, failed := a.thumbFailed[key]; failed {
				continue
			}
			bestRow = row
			bestKey = key
		}
		if bestRow == nil {
			return
		}
		a.startThumbJob(bestKey, bestRow.entry)
	}
}

func (a *App) startThumbJob(key thumbCacheKey, entry remote.Entry) {
	sess := a.thumbSession
	if sess == nil {
		return
	}
	gen := a.gen
	epoch := a.thumbEpoch
	ctx, cancel := context.WithTimeout(a.connCtx, a.thumbSettings.Timeout+thumbnailGrace)
	job := &thumbJob{
		key:    key,
		req:    thumbhelper.Request{Path: entry.Path, Size: uint64(max(entry.Size, 0)), ModTimeSecs: entry.ModTime.Unix()},
		cancel: cancel,
	}
	a.thumbJobs[key] = job
	job.running = true
	a.thumbRunning++
	a.background.Add(1)
	go func() {
		defer a.background.Done()
		defer cancel()
		res, err := sess.Thumbnail(ctx, job.req)
		var bmp *ui.Bitmap
		var width, height int
		var decodeErr error
		if err == nil && res.Status == thumbhelper.StatusOK {
			bmp, width, height, decodeErr = decodeThumbnail(res)
		}
		a.dispatch(func() {
			a.finishThumbJob(gen, epoch, job, res, err, bmp, width, height, decodeErr)
		})
	}()
}

// decodeThumbnail runs off the UI thread and only accepts the tiny JPEG/PNG
// outputs produced by the helper. The encoded bytes and decoded bounds are
// checked before decoding so a misbehaving helper cannot allocate a full-size
// image in the client.
func decodeThumbnail(res thumbhelper.Result) (*ui.Bitmap, int, int, error) {
	return decodeThumbnailWith(res, image.DecodeConfig, image.Decode)
}

func decodeThumbnailWith(
	res thumbhelper.Result,
	decodeConfig func(io.Reader) (image.Config, string, error),
	decode func(io.Reader) (image.Image, string, error),
) (bmp *ui.Bitmap, width, height int, err error) {
	defer func() {
		if r := recover(); r != nil {
			bmp, width, height = nil, 0, 0
			err = fmt.Errorf("thumbnail decode panic: %v", r)
		}
	}()
	if res.Format != thumbhelper.FormatJPEG && res.Format != thumbhelper.FormatPNG {
		return nil, 0, 0, fmt.Errorf("unknown thumbnail format %d", res.Format)
	}
	if len(res.Data) == 0 || len(res.Data) > thumbhelper.MaxThumbnailBytes {
		return nil, 0, 0, errors.New("thumbnail bytes outside limit")
	}
	cfg, format, err := decodeConfig(bytes.NewReader(res.Data))
	if err != nil {
		return nil, 0, 0, err
	}
	wantFormat := "jpeg"
	if res.Format == thumbhelper.FormatPNG {
		wantFormat = "png"
	}
	if format != "jpeg" && format != "png" {
		return nil, 0, 0, fmt.Errorf("unexpected thumbnail format %q", format)
	}
	if format != wantFormat {
		return nil, 0, 0, errors.New("thumbnail encoding does not match reported format")
	}
	if cfg.Width <= 0 || cfg.Height <= 0 || cfg.Width > thumbhelper.MaxMaxSide || cfg.Height > thumbhelper.MaxMaxSide || cfg.Width*cfg.Height > thumbhelper.MaxMaxSide*thumbhelper.MaxMaxSide {
		return nil, 0, 0, errors.New("thumbnail dimensions outside small-image bound")
	}
	img, decodedFormat, err := decode(bytes.NewReader(res.Data))
	if err != nil {
		return nil, 0, 0, err
	}
	if img == nil {
		return nil, 0, 0, errors.New("thumbnail decoder returned no image")
	}
	if decodedFormat != wantFormat {
		return nil, 0, 0, fmt.Errorf("decoded thumbnail format %q does not match reported format", decodedFormat)
	}
	bounds := img.Bounds()
	if bounds.Dx() <= 0 || bounds.Dy() <= 0 || bounds.Dx() > thumbhelper.MaxMaxSide || bounds.Dy() > thumbhelper.MaxMaxSide ||
		bounds.Dx()*bounds.Dy() > thumbhelper.MaxMaxSide*thumbhelper.MaxMaxSide || bounds.Dx() != cfg.Width || bounds.Dy() != cfg.Height {
		return nil, 0, 0, errors.New("decoded thumbnail bounds outside small-image bound")
	}
	return ui.NewBitmap(img), cfg.Width, cfg.Height, nil
}

func (a *App) finishThumbJob(gen, epoch uint64, job *thumbJob, res thumbhelper.Result, err error, bmp *ui.Bitmap, width, height int, decodeErr error) {
	if job == nil {
		return
	}
	retired := job.retired
	job.retired = true
	if job.cancel != nil {
		job.cancel()
	}
	if job.running {
		job.running = false
		if epoch == a.thumbEpoch && a.thumbRunning > 0 {
			a.thumbRunning--
		}
	}
	if a.thumbJobs[job.key] == job {
		delete(a.thumbJobs, job.key)
	}
	if retired || a.closed || gen != a.gen || epoch != a.thumbEpoch || !a.thumbActive || a.Phase.Peek() != PhaseConnected {
		a.scheduleThumbnails()
		return
	}
	if err != nil {
		if errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
			a.scheduleThumbnails()
			return
		}
		if thumbhelper.IsFatal(err) || errors.Is(err, context.DeadlineExceeded) {
			a.handleThumbnailFatal(epoch, err)
			return
		}
		a.markThumbFailed(job.key)
		a.logf("thumbnail request failed path=%q err=%v", job.req.Path, err)
		a.scheduleThumbnails()
		return
	}
	if res.Status != thumbhelper.StatusOK {
		if res.Status == thumbhelper.StatusBusy || res.Status == thumbhelper.StatusCanceled {
			a.logf("thumbnail temporarily unavailable path=%q status=%s", job.req.Path, res.Status)
			a.scheduleThumbnails()
			return
		}
		a.markThumbFailed(job.key)
		a.logf("thumbnail unavailable path=%q status=%s", job.req.Path, res.Status)
		a.scheduleThumbnails()
		return
	}
	if decodeErr != nil || bmp == nil {
		a.markThumbFailed(job.key)
		a.logf("thumbnail decode failed path=%q err=%v", job.req.Path, decodeErr)
		a.scheduleThumbnails()
		return
	}
	a.storeThumbnail(job.key, bmp, width, height)
	a.bumpThumbnailRevision()
	a.scheduleThumbnails()
}

func (a *App) storeThumbnail(key thumbCacheKey, bmp *ui.Bitmap, width, height int) {
	bytes := int64(width) * int64(height) * 4
	if bytes <= 0 {
		bytes = 1
	}
	a.thumbUseSeq++
	if old := a.thumbCache[key]; old != nil {
		a.thumbCacheBytes -= old.bytes
	}
	a.thumbCache[key] = &thumbCached{bitmap: bmp, width: width, height: height, bytes: bytes, lastUsed: a.thumbUseSeq}
	a.thumbCacheBytes += bytes
	if a.thumbCacheBytes < 0 {
		a.thumbCacheBytes = 0
	}
	if sig := a.thumbSignals[key]; sig != nil {
		sig.Set(ThumbnailView{Bitmap: bmp, Width: width, Height: height})
	}
	a.evictThumbnailCache()
}

const thumbnailFailureCacheLimit = 512

func (a *App) markThumbFailed(key thumbCacheKey) {
	if _, exists := a.thumbFailed[key]; !exists && len(a.thumbFailed) >= thumbnailFailureCacheLimit {
		var oldestKey thumbCacheKey
		oldest := ^uint64(0)
		for k, seq := range a.thumbFailed {
			if seq < oldest {
				oldestKey, oldest = k, seq
			}
		}
		delete(a.thumbFailed, oldestKey)
	}
	a.thumbUseSeq++
	a.thumbFailed[key] = a.thumbUseSeq
}

func (a *App) evictThumbnailCache() {
	maxBytes := thumbhelper.ClientCacheBytesForMaxSide(a.thumbSettings.MaxSide)
	for len(a.thumbCache) > thumbhelper.DefaultClientCacheItems || a.thumbCacheBytes > maxBytes {
		var oldestKey thumbCacheKey
		var oldest *thumbCached
		for k, c := range a.thumbCache {
			if oldest == nil || c.lastUsed < oldest.lastUsed {
				oldestKey, oldest = k, c
			}
		}
		if oldest == nil {
			break
		}
		delete(a.thumbCache, oldestKey)
		a.thumbCacheBytes -= oldest.bytes
		if a.thumbCacheBytes < 0 {
			a.thumbCacheBytes = 0
		}
	}
}

func (a *App) clearThumbnailClientCache() {
	if len(a.thumbCache) > 0 || a.thumbCache == nil {
		a.thumbCache = make(map[thumbCacheKey]*thumbCached)
	}
	if len(a.thumbFailed) > 0 || a.thumbFailed == nil {
		a.thumbFailed = make(map[thumbCacheKey]uint64)
	}
	a.thumbCacheBytes = 0
	if a.videoWarmups != nil {
		a.videoWarmups.clear()
	}
}

// invalidateThumbnailDirectory drops cached/failed results for a directory
// that is being reloaded. Jobs in flight are already canceled by the tab's
// view cleanup; other tabs will request the fresh identity if needed.
func (a *App) invalidateThumbnailDirectory(dir string) {
	if a == nil || dir == "" {
		return
	}
	changed := false
	for k, c := range a.thumbCache {
		if path.Dir(k.path) == dir {
			a.thumbCacheBytes -= c.bytes
			delete(a.thumbCache, k)
			if sig := a.thumbSignals[k]; sig != nil {
				sig.Set(ThumbnailView{})
			}
			changed = true
		}
	}
	for k := range a.thumbFailed {
		if path.Dir(k.path) == dir {
			delete(a.thumbFailed, k)
			changed = true
		}
	}
	if a.thumbCacheBytes < 0 {
		a.thumbCacheBytes = 0
	}
	if changed {
		a.bumpThumbnailRevision()
		if a.thumbActive {
			a.scheduleThumbnails()
		}
	}
}

// onSessionConnected prepares thumbnail state for a fresh main connection.
func (a *App) onSessionConnected(gen uint64, profile config.Connection) {
	a.stopThumbnailRuntime(true, false)
	supported := a.thumbProvider != nil && a.thumbProvider.Available()
	buildID, version := "", ""
	if a.thumbProvider != nil {
		buildID = a.thumbProvider.BuildID()
		version = a.thumbProvider.Version()
	}
	enabled := a.thumbnailProfileEnabled(profile)
	message := "缩略图助手默认关闭；可在“设置”中显式启用。"
	if !supported {
		message = "当前版本未提供可用的缩略图助手。"
	} else if profile.ThumbnailsEnabled && profile.ThumbnailsBuildID != "" && profile.ThumbnailsBuildID != buildID {
		message = "缩略图助手构建已更新，请重新确认启用。"
	}
	a.setThumbStatus(func(st *ThumbnailStatus) {
		*st = ThumbnailStatus{Supported: supported, Enabled: enabled, BuildID: buildID, Version: version, Message: message}
	})
	if enabled {
		a.startThumbnailHelper(gen)
	}
}

func (a *App) startThumbnailHelper(gen uint64) {
	if a.closed || gen != a.gen || a.Phase.Peek() != PhaseConnected || a.activeProfile == nil {
		return
	}
	if a.thumbProvider == nil || !a.thumbProvider.Available() || a.thumbStarting || a.thumbActive {
		return
	}
	profile := *a.activeProfile
	creds := a.activeCreds
	keyBytes := append([]byte(nil), a.sessionKeyBytes...)
	keyType := a.sessionKeyType
	a.thumbEpoch++
	epoch := a.thumbEpoch
	a.thumbStarting = true
	a.setThumbStatus(func(st *ThumbnailStatus) {
		st.Enabled = true
		st.Active = false
		st.Starting = true
		st.RemoteVersion = ""
		st.RemoteBuildID = ""
		st.Message = "正在通过独立 SSH 连接准备缩略图助手…"
	})
	cfg := thumbhelper.ConnectConfig{
		Host:          profile.Host,
		Port:          profile.Port,
		Username:      profile.Username,
		AuthMethod:    profile.AuthMethod,
		Password:      creds.password,
		KeyPath:       profile.KeyPath,
		KeyPassphrase: creds.passphrase,
		Timeout:       a.dialTimeout,
		PinnedHostKey: keyBytes,
		PinnedKeyType: keyType,
		Settings:      a.thumbSettings,
	}
	ctx := a.connCtx
	a.logf("thumbnail helper start host=%s port=%d user=%s build=%s", profile.Host, profile.Port, profile.Username, a.thumbProvider.BuildID())
	a.background.Add(1)
	go func() {
		defer a.background.Done()
		sess, err := a.thumbProvider.Start(ctx, cfg)
		if ctx.Err() != nil {
			if sess != nil {
				_ = sess.Close()
			}
			return
		}
		if err == nil && sess == nil {
			err = errors.New("thumbnail provider returned no session")
		}
		if err != nil && sess != nil {
			_ = sess.Close()
			sess = nil
		}
		var claimed atomic.Bool
		var handled chan struct{}
		if sess != nil {
			handled = make(chan struct{})
		}
		a.dispatch(func() {
			cbSess := sess
			if cbSess != nil {
				if claimed.CompareAndSwap(false, true) {
					close(handled)
				} else {
					cbSess = nil
				}
			}
			if a.closed || gen != a.gen || epoch != a.thumbEpoch || a.Phase.Peek() != PhaseConnected || !a.thumbStarting {
				if cbSess != nil {
					if a.closed {
						_ = cbSess.Close()
					} else {
						a.background.Add(1)
						go func() {
							defer a.background.Done()
							_ = cbSess.Close()
						}()
					}
				}
				return
			}
			a.thumbStarting = false
			if err != nil || cbSess == nil {
				if err == nil {
					err = errors.New("thumbnail helper session is no longer available")
				}
				a.logf("thumbnail helper unavailable: %v", err)
				a.setThumbStatus(func(st *ThumbnailStatus) {
					st.Active = false
					st.Starting = false
					st.Message = "缩略图助手不可用，已恢复文件图标。"
				})
				a.Notify(NoticeWarning, "缩略图助手不可用，已恢复文件图标。", "")
				return
			}
			a.thumbSession = cbSess
			a.thumbActive = true
			remoteVersion := cbSess.RemoteVersion()
			remoteBuildID := cbSess.RemoteBuildID()
			if remoteVersion == "" {
				remoteVersion = a.thumbProvider.Version()
			}
			if remoteBuildID == "" {
				remoteBuildID = a.thumbProvider.BuildID()
			}
			a.setThumbStatus(func(st *ThumbnailStatus) {
				st.Active = true
				st.Starting = false
				st.RemoteVersion = remoteVersion
				st.RemoteBuildID = remoteBuildID
				st.Message = "helper 已启用；缩略图仅请求当前可见图片，大图预览在远端只读降采样。"
			})
			a.logf("thumbnail helper active build=%s remote_version=%s", remoteBuildID, remoteVersion)
			a.scheduleThumbnails()
			a.RefreshThumbnailCache()
		})
		if sess != nil {
			select {
			case <-handled:
			case <-ctx.Done():
				if claimed.CompareAndSwap(false, true) {
					_ = sess.Close()
				}
			}
		}
	}()
}

// handleThumbnailFatal disables only the helper session after a protocol,
// timeout or transport failure. The main SFTP connection is untouched.
func (a *App) handleThumbnailFatal(epoch uint64, err error) {
	if a.closed || epoch != a.thumbEpoch || !a.thumbActive {
		return
	}
	a.logf("thumbnail helper disabled after fatal error: %v", err)
	a.stopThumbnailRuntime(false, true)
	a.setThumbStatus(func(st *ThumbnailStatus) {
		st.Active = false
		st.Starting = false
		st.Message = "缩略图助手已停用，已恢复文件图标；主 SFTP 连接不受影响。"
	})
	a.Notify(NoticeWarning, "缩略图助手已停用，已恢复文件图标。", "")
}

// stopThumbnailRuntime invalidates helper callbacks, cancels queued/running
// jobs, clears client thumbnails and closes the companion session off the UI
// thread. It never touches the main SFTP session.
func (a *App) stopThumbnailRuntime(clearViews bool, keepEnabled bool) {
	a.stopThumbnailRuntimeMode(clearViews, keepEnabled, true)
}

// shutdownThumbnailRuntime is the signal-free shutdown variant: it cancels
// helper work, closes the companion session and drops all client bitmaps.
func (a *App) shutdownThumbnailRuntime() {
	a.stopThumbnailRuntimeMode(true, false, false)
}

func (a *App) stopThumbnailRuntimeMode(clearViews, keepEnabled, writeSignals bool) {
	if a == nil {
		return
	}
	a.thumbEpoch++
	a.thumbStarting = false
	a.thumbActive = false
	for _, job := range a.thumbJobs {
		a.retireThumbJob(job)
	}
	if len(a.thumbJobs) > 0 || a.thumbJobs == nil {
		a.thumbJobs = make(map[thumbCacheKey]*thumbJob)
	}
	a.thumbRunning = 0
	sess := a.thumbSession
	a.thumbSession = nil
	a.clearThumbnailClientCache()
	if writeSignals {
		for _, sig := range a.thumbSignals {
			if sig != nil {
				sig.Set(ThumbnailView{})
			}
		}
	}
	if clearViews {
		if len(a.thumbVisible) > 0 || a.thumbVisible == nil {
			a.thumbVisible = make(map[uint64]*thumbVisibleRow)
		}
		if len(a.thumbVisibleByKey) > 0 || a.thumbVisibleByKey == nil {
			a.thumbVisibleByKey = make(map[thumbCacheKey]int)
		}
		if len(a.thumbSignals) > 0 || a.thumbSignals == nil {
			a.thumbSignals = make(map[thumbCacheKey]*ui.Signal[ThumbnailView])
		}
	}
	if writeSignals && a.ThumbnailRevision != nil {
		a.bumpThumbnailRevision()
	}
	if sess != nil {
		a.background.Add(1)
		go func() {
			defer a.background.Done()
			_ = sess.Close()
		}()
	}
	if writeSignals && a.ThumbnailState != nil {
		a.setThumbStatus(func(st *ThumbnailStatus) {
			st.Active = false
			st.Starting = false
			st.RemoteVersion = ""
			st.RemoteBuildID = ""
			st.CacheKnown = false
			st.Cache = ThumbnailCacheInfo{}
			if !keepEnabled {
				st.Enabled = false
			}
		})
	}
}

func (a *App) setProfileThumbnails(profileID string, enabled bool, buildID string) bool {
	idx := profileIndex(a.cfg.Connections, profileID)
	if idx < 0 {
		return false
	}
	next := a.cfg
	next.Connections = append([]config.Connection(nil), a.cfg.Connections...)
	next.Connections[idx].ThumbnailsEnabled = enabled
	next.Connections[idx].ThumbnailsBuildID = buildID
	a.cfg = next
	a.publishProfiles()
	if err := a.persistConfig(); err != nil {
		a.logf("save thumbnail preference: %v", err)
		a.Notify(NoticeWarning, "无法保存缩略图设置："+err.Error(), "")
	}
	updated := next.Connections[idx]
	a.activeProfile = &updated
	a.ActiveProfile.Set(&updated)
	return true
}

// EnableThumbnails records the user's explicit consent for the current
// connection and embedded helper build, then starts the optional helper.
func (a *App) EnableThumbnails() error {
	if a.closed || a.Phase.Peek() != PhaseConnected || a.activeProfile == nil {
		return errors.New("请先连接到 Linux 主机")
	}
	if a.thumbProvider == nil || !a.thumbProvider.Available() {
		return errors.New("当前版本未提供可用的缩略图助手")
	}
	if strings.EqualFold(strings.TrimSpace(a.activeProfile.Username), "root") {
		return errors.New("缩略图助手不支持 root 账号，请使用普通用户")
	}
	profileID := a.activeProfile.ID
	buildID := a.thumbProvider.BuildID()
	if !a.setProfileThumbnails(profileID, true, buildID) {
		return errors.New("当前连接资料不存在")
	}
	a.setThumbStatus(func(st *ThumbnailStatus) {
		st.Enabled = true
		st.Supported = true
		st.BuildID = buildID
		st.Version = a.thumbProvider.Version()
		st.RemoteVersion = ""
		st.RemoteBuildID = ""
	})
	if !a.thumbActive && !a.thumbStarting {
		a.startThumbnailHelper(a.gen)
	}
	return nil
}

// SetThumbnailQuality selects one of the low, medium or high thumbnail
// presets, persists it to config.json, and restarts the helper session if one
// is currently active so the new dimensions and JPEG quality take effect.
func (a *App) SetThumbnailQuality(quality string) error {
	if a == nil || a.closed {
		return nil
	}
	if quality != config.ThumbnailQualityLow && quality != config.ThumbnailQualityMedium && quality != config.ThumbnailQualityHigh {
		return fmt.Errorf("不支持的缩略图画质：%q", quality)
	}
	if a.ThumbnailQuality != nil && a.ThumbnailQuality.Peek() == quality &&
		a.cfg.Thumbnail != nil && a.cfg.Thumbnail.Quality == quality &&
		a.cfg.Thumbnail.MaxSide == 0 && a.cfg.Thumbnail.JPEGQuality == 0 {
		return nil
	}
	var thumbCfg config.ThumbnailConfig
	if a.cfg.Thumbnail != nil {
		thumbCfg = *a.cfg.Thumbnail
	}
	thumbCfg.Quality = quality
	thumbCfg.MaxSide = 0
	thumbCfg.JPEGQuality = 0
	settings, err := thumbnailSettingsFromConfig(&thumbCfg, thumbhelper.Settings{})
	if err != nil {
		return err
	}
	a.cfg.Thumbnail = &thumbCfg
	a.thumbSettings = settings
	if a.ThumbnailQuality != nil {
		a.ThumbnailQuality.Set(quality)
	}
	a.savePreference("thumbnail_quality")
	if (a.thumbActive || a.thumbStarting) && a.Phase.Peek() == PhaseConnected && a.activeProfile != nil {
		a.stopThumbnailRuntime(false, true)
		a.startThumbnailHelper(a.gen)
	} else {
		a.clearThumbnailClientCache()
	}
	return nil
}

// DisableThumbnails revokes the preference and immediately clears thumbnail
// cells and pending work, then closes the helper process.
func (a *App) DisableThumbnails() {
	if a == nil || a.closed {
		return
	}
	if a.activeProfile != nil {
		a.setProfileThumbnails(a.activeProfile.ID, false, "")
	}
	a.stopThumbnailRuntime(false, false)
	a.setThumbStatus(func(st *ThumbnailStatus) {
		st.Enabled = false
		st.Active = false
		st.Starting = false
		st.Message = "缩略图助手已关闭，已恢复原文件图标。"
	})
	a.logf("thumbnail helper disabled by user")
}

// RefreshThumbnailCache queries the active helper's cache counters.
func (a *App) RefreshThumbnailCache() {
	sess := a.thumbSession
	if a.closed || sess == nil || !a.thumbActive {
		return
	}
	epoch := a.thumbEpoch
	gen := a.gen
	parent := a.connCtx
	if parent == nil {
		parent = context.Background()
	}
	a.background.Add(1)
	go func() {
		defer a.background.Done()
		ctx, cancel := context.WithTimeout(parent, thumbnailStatsTimeout)
		defer cancel()
		stats, err := sess.CacheStats(ctx)
		a.dispatch(func() {
			if a.closed || gen != a.gen || epoch != a.thumbEpoch || !a.thumbActive {
				return
			}
			if err != nil {
				if thumbhelper.IsFatal(err) {
					a.handleThumbnailFatal(epoch, err)
				}
				return
			}
			a.setThumbStatus(func(st *ThumbnailStatus) {
				st.CacheKnown = true
				st.Cache = ThumbnailCacheInfo{
					UsedBytes: stats.UsedBytes, MaxBytes: stats.MaxBytes, Entries: stats.Entries,
					Hits: stats.Hits, Misses: stats.Misses, Evictions: stats.Evictions,
					Writes: stats.Writes, Errors: stats.Errors, Enabled: stats.Enabled, Safe: stats.Safe,
				}
			})
		})
	}()
}

// ClearThumbnailCache removes the helper's own persistent cache entries and
// the bounded in-memory client LRU, then refreshes visible rows.
func (a *App) ClearThumbnailCache() {
	sess := a.thumbSession
	if a.closed || sess == nil || !a.thumbActive {
		a.Notify(NoticeWarning, "缩略图助手当前未启用。", "")
		return
	}
	epoch := a.thumbEpoch
	gen := a.gen
	parent := a.connCtx
	if parent == nil {
		parent = context.Background()
	}
	a.background.Add(1)
	go func() {
		defer a.background.Done()
		ctx, cancel := context.WithTimeout(parent, 5*time.Second)
		defer cancel()
		res, err := sess.ClearCache(ctx)
		a.dispatch(func() {
			if a.closed || gen != a.gen || epoch != a.thumbEpoch || !a.thumbActive {
				return
			}
			if err != nil {
				if thumbhelper.IsFatal(err) {
					a.handleThumbnailFatal(epoch, err)
				} else {
					a.Notify(NoticeWarning, "清空缩略图缓存失败。", "")
				}
				return
			}
			a.clearThumbnailClientCache()
			for _, sig := range a.thumbSignals {
				if sig != nil {
					sig.Set(ThumbnailView{})
				}
			}
			a.bumpThumbnailRevision()
			a.Notify(NoticeSuccess, "已清空缩略图缓存", fmt.Sprintf("删除 %d 项，共 %s", res.RemovedEntries, FormatSize(int64(res.RemovedBytes), false)))
			a.scheduleThumbnails()
			a.RefreshThumbnailCache()
		})
	}()
}
