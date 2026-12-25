package app

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"linux-file-look/internal/remote"
	"linux-file-look/internal/thumbhelper"
)

type videoWarmupKey struct {
	Path      string
	Size      int64
	ModTimeNS int64
}

func videoWarmupKeyFor(entry remote.Entry) videoWarmupKey {
	return videoWarmupKey{Path: entry.Path, Size: entry.Size, ModTimeNS: entry.ModTime.UnixNano()}
}

type videoWarmup struct {
	offset uint64
	data   []byte
}

type videoWarmupStore struct {
	mu         sync.Mutex
	entries    map[videoWarmupKey]*videoWarmup
	order      []videoWarmupKey
	bytes      int64
	maxEntries int
	maxBytes   int64
}

func newVideoWarmupStore(maxEntries int, maxBytes int64) *videoWarmupStore {
	return &videoWarmupStore{
		entries: make(map[videoWarmupKey]*videoWarmup), maxEntries: maxEntries, maxBytes: maxBytes,
	}
}

func (s *videoWarmupStore) put(key videoWarmupKey, offset uint64, data []byte) {
	if s == nil || len(data) == 0 || int64(len(data)) > s.maxBytes {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if old := s.entries[key]; old != nil {
		s.bytes -= int64(len(old.data))
		filtered := s.order[:0]
		for _, queued := range s.order {
			if queued != key {
				filtered = append(filtered, queued)
			}
		}
		s.order = filtered
	}
	s.entries[key] = &videoWarmup{offset: offset, data: data}
	s.bytes += int64(len(data))
	s.order = append(s.order, key)
	for len(s.entries) > s.maxEntries || s.bytes > s.maxBytes {
		if len(s.order) == 0 {
			break
		}
		oldest := s.order[0]
		s.order = s.order[1:]
		if current, ok := s.entries[oldest]; ok {
			delete(s.entries, oldest)
			s.bytes -= int64(len(current.data))
		}
	}
}

func (s *videoWarmupStore) get(key videoWarmupKey, offset uint64, length int) ([]byte, bool) {
	if s == nil || length <= 0 {
		return nil, false
	}
	s.mu.Lock()
	entry := s.entries[key]
	s.mu.Unlock()
	if entry == nil || offset < entry.offset {
		return nil, false
	}
	start := offset - entry.offset
	end := start + uint64(length)
	if end < start || end > uint64(len(entry.data)) {
		return nil, false
	}
	return entry.data[start:end], true
}

func (s *videoWarmupStore) clear() {
	if s == nil {
		return
	}
	s.mu.Lock()
	if len(s.entries) > 0 || s.entries == nil {
		s.entries = make(map[videoWarmupKey]*videoWarmup)
	}
	s.order = nil
	s.bytes = 0
	s.mu.Unlock()
}

func (a *App) videoProbeHelper() (thumbhelper.Session, uint64, bool) {
	if a == nil || a.closed || !a.thumbActive || a.thumbSession == nil || a.Phase.Peek() != PhaseConnected {
		return nil, 0, false
	}
	sess := a.thumbSession
	if !helperHasCapability(sess, thumbhelper.CapVideoProbe) {
		return nil, 0, false
	}
	if _, ok := sess.(thumbhelper.VideoProber); !ok {
		return nil, 0, false
	}
	return sess, a.thumbEpoch, true
}

func videoProbeHint(res thumbhelper.VideoProbeResult) string {
	if !res.CompatibilityRisk {
		return ""
	}
	if res.VideoCodec == "" {
		return "未能在限定范围内识别视频编码；该视频可能无法在内置播放器播放，建议下载观看。"
	}
	codecs := res.VideoCodec
	if res.AudioCodec != "" {
		codecs += " / " + res.AudioCodec
	}
	return fmt.Sprintf("检测到 %s；该视频编码可能无法在内置播放器播放，建议下载观看。", codecs)
}

func prefetchMoov(ctx context.Context, sess thumbhelper.Session, entry remote.Entry, offset uint64, length uint32) ([]byte, error) {
	if length == 0 || uint64(length) > thumbhelper.VideoMoovMaxPrefetch {
		return nil, errors.New("moov range exceeds prefetch budget")
	}
	if entry.Size >= 0 && offset+uint64(length) > uint64(entry.Size) {
		return nil, errors.New("moov range exceeds file size")
	}
	buf := make([]byte, 0, int(length))
	written, _, err := copyHelperStream(ctx, sess, thumbhelper.StreamReadRequest{
		Path: entry.Path, Size: uint64(max(entry.Size, 0)), ModTimeSecs: entry.ModTime.Unix(),
		Offset: offset, Length: uint64(length), AdaptiveCompression: false,
	}, func(chunk []byte) error {
		buf = append(buf, chunk...)
		return nil
	})
	if err != nil {
		return nil, err
	}
	if written != int64(length) {
		return nil, errors.New("moov prefetch length mismatch")
	}
	if len(buf) != int(length) {
		return nil, errors.New("moov prefetch size mismatch")
	}
	return buf, nil
}

// startVideoProbe launches the optional bounded container probe for a ready
// video viewer. A compatible result may prefetch a small trailing moov into
// helperRangeReader's local warm-up range; a risky codec publishes an early
// hint without blocking or interrupting the player.
func (v *Viewer) startVideoProbe(fs remote.FS) {
	_ = fs
	a := v.app
	if a == nil || a.closed || v.closed || a.Phase.Peek() != PhaseConnected || v.token == "" {
		return
	}
	sess, epoch, ok := a.videoProbeHelper()
	if !ok {
		return
	}
	provider, ok := sess.(thumbhelper.VideoProber)
	if !ok {
		return
	}
	if a.videoWarmups == nil {
		a.videoWarmups = newVideoWarmupStore(4, 8<<20)
	}
	store := a.videoWarmups
	entry := v.entry
	token := v.token
	gen := a.gen
	parent := a.connCtx
	if parent == nil {
		parent = context.Background()
	}
	if v.videoProbeCancel != nil {
		v.videoProbeCancel()
	}
	ctx, cancel := context.WithCancel(parent)
	v.videoProbeCancel = cancel
	v.videoProbeSeq++
	seq := v.videoProbeSeq
	a.background.Add(1)
	go func() {
		defer a.background.Done()
		defer cancel()
		res, err := provider.VideoProbe(ctx, thumbhelper.VideoProbeRequest{
			Path: entry.Path, Size: uint64(max(entry.Size, 0)), ModTimeSecs: entry.ModTime.Unix(),
		})
		if err != nil {
			if ctx.Err() == nil && thumbhelper.IsFatal(err) {
				fatalErr := err
				a.dispatch(func() {
					if !a.closed && epoch == a.thumbEpoch {
						a.handleThumbnailFatal(epoch, fatalErr)
					}
				})
			}
			return
		}
		if res.Status != thumbhelper.StatusOK {
			return
		}
		if res.MoovLength > 0 && uint64(res.MoovLength) <= thumbhelper.VideoMoovMaxPrefetch {
			if _, hasStream := sess.(thumbhelper.StreamReader); hasStream {
				if data, werr := prefetchMoov(ctx, sess, entry, res.MoovOffset, res.MoovLength); werr == nil {
					store.put(videoWarmupKeyFor(entry), res.MoovOffset, data)
				} else if ctx.Err() == nil && thumbhelper.IsFatal(werr) {
					fatalErr := werr
					a.dispatch(func() {
						if !a.closed && epoch == a.thumbEpoch {
							a.handleThumbnailFatal(epoch, fatalErr)
						}
					})
					return
				}
			}
		}
		hint := videoProbeHint(res)
		if hint == "" {
			return
		}
		a.dispatch(func() {
			if a.closed || v.closed || gen != a.gen || seq != v.videoProbeSeq || v.token != token {
				return
			}
			v.VideoHint.Set(hint)
		})
	}()
}
