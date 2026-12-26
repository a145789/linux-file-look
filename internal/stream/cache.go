package stream

import (
	"context"
	"errors"
	"io"
	"os"
	"sync"
	"time"

	"linux-file-look/internal/remote"
)

const (
	// cacheBlockSize is the fixed unit stored in each slot of a cached media
	// temp file (256 KiB).
	cacheBlockSize = 256 << 10

	// defaultCacheMaxEntryBytes caps cached bytes per file (256 MiB / 1024 blocks).
	defaultCacheMaxEntryBytes = 256 << 20

	// defaultCacheMaxTotalBytes caps cached bytes across all files (512 MiB).
	defaultCacheMaxTotalBytes = 512 << 20

	// defaultCacheMaxEntries caps the number of distinct cached files.
	defaultCacheMaxEntries = 8

	// defaultCacheTTL expires idle cached files that are not referenced by any
	// active HTTP request.
	defaultCacheTTL = 10 * time.Minute
)

type fileCleanup struct {
	file *os.File
	path string
}

// streamCache stores short-term, session-scoped media blocks on disk inside a
// lazily created private temp directory. Each cached file uses a slot-mapped
// layout (blockIdx -> slotIdx, written at int64(slotIdx)*cacheBlockSize) so
// seeking near the end of a large file on NTFS never zero-fills uncached gaps.
//
// Lock ordering: always acquire c.mu before entry.mu. Never acquire c.mu while
// holding entry.mu.
type streamCache struct {
	mu         sync.RWMutex
	dir        string
	entries    map[string]*cachedMedia
	totalBytes int64
	liveFiles  int
	closed     bool

	maxEntryBytes int64
	maxTotalBytes int64
	maxEntries    int
	ttl           time.Duration
	now           func() time.Time
}

type cachedMedia struct {
	cache *streamCache
	key   string
	size  int64

	mu         sync.Mutex
	file       *os.File
	path       string
	blockSlots map[uint32]uint32 // blockIdx -> slotIdx
	slotBlocks []uint32          // slotIdx -> blockIdx (FIFO order for slot reuse)
	nextSlot   uint32
	lastAccess time.Time
	refs       int
	evicted    bool
	bytes      int64
}

func newStreamCache() *streamCache {
	return &streamCache{
		entries:       make(map[string]*cachedMedia),
		maxEntryBytes: defaultCacheMaxEntryBytes,
		maxTotalBytes: defaultCacheMaxTotalBytes,
		maxEntries:    defaultCacheMaxEntries,
		ttl:           defaultCacheTTL,
		now:           time.Now,
	}
}

func (c *streamCache) nowTime() time.Time {
	if c != nil && c.now != nil {
		return c.now()
	}
	return time.Now()
}

func (c *streamCache) maxEntryBlocks() int {
	n := int(c.maxEntryBytes / cacheBlockSize)
	if n < 1 {
		n = 1
	}
	return n
}

func (e *cachedMedia) blockLength(blockIdx uint32) int {
	if e == nil || e.size <= 0 {
		return 0
	}
	start := int64(blockIdx) * cacheBlockSize
	if start >= e.size {
		return 0
	}
	rem := e.size - start
	if rem > cacheBlockSize {
		return cacheBlockSize
	}
	return int(rem)
}

func (c *streamCache) acquire(key string, size int64) *cachedMedia {
	if c == nil || key == "" || size <= 0 {
		return nil
	}
	now := c.nowTime()
	var toClose []fileCleanup

	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return nil
	}
	toClose = append(toClose, c.sweepExpiredLocked(now)...)
	if e, ok := c.entries[key]; ok {
		e.mu.Lock()
		if e.size == size && !e.evicted {
			e.refs++
			e.lastAccess = now
			e.mu.Unlock()
			c.mu.Unlock()
			c.cleanupFiles(toClose)
			return e
		}
		e.mu.Unlock()
		if fc := c.evictEntryLocked(e); fc != nil {
			toClose = append(toClose, *fc)
		}
	}
	maxEntries := c.maxEntries
	if maxEntries <= 0 {
		maxEntries = defaultCacheMaxEntries
	}
	for len(c.entries) >= maxEntries && len(c.entries) > 0 {
		fc, evicted := c.evictOldestLocked("")
		if !evicted {
			break
		}
		if fc != nil {
			toClose = append(toClose, *fc)
		}
	}
	e := &cachedMedia{
		cache:      c,
		key:        key,
		size:       size,
		blockSlots: make(map[uint32]uint32),
		lastAccess: now,
		refs:       1,
	}
	c.entries[key] = e
	c.mu.Unlock()

	c.cleanupFiles(toClose)
	return e
}

func (c *streamCache) release(e *cachedMedia) {
	if c == nil || e == nil {
		return
	}
	var toClose []fileCleanup

	c.mu.Lock()
	e.mu.Lock()
	if e.refs > 0 {
		e.refs--
	}
	if e.refs <= 0 && e.evicted && e.file != nil {
		toClose = append(toClose, fileCleanup{file: e.file, path: e.path})
		e.file = nil
		e.path = ""
	}
	e.mu.Unlock()
	c.mu.Unlock()

	c.cleanupFiles(toClose)
}

func (e *cachedMedia) hasBlock(blockIdx uint32) bool {
	if e == nil {
		return false
	}
	e.mu.Lock()
	_, ok := e.blockSlots[blockIdx]
	hasFile := e.file != nil
	e.mu.Unlock()
	return ok && hasFile
}

func (e *cachedMedia) readBlock(blockIdx uint32, dst []byte) (int, bool) {
	return e.readBlockAt(blockIdx, 0, dst)
}

func (e *cachedMedia) readBlockAt(blockIdx uint32, offInBlock int, dst []byte) (int, bool) {
	if e == nil || len(dst) == 0 {
		return 0, false
	}
	expected := e.blockLength(blockIdx)
	if expected <= 0 || offInBlock < 0 || offInBlock >= expected {
		return 0, false
	}
	if len(dst) > expected-offInBlock {
		dst = dst[:expected-offInBlock]
	}
	e.mu.Lock()
	slot, ok := e.blockSlots[blockIdx]
	f := e.file
	if !ok || f == nil {
		e.mu.Unlock()
		return 0, false
	}
	// Hold e.mu across ReadAt so concurrent slot reuse cannot overwrite the
	// slot out from under this read.
	n, err := f.ReadAt(dst, int64(slot)*cacheBlockSize+int64(offInBlock))
	e.lastAccess = e.cache.nowTime()
	e.mu.Unlock()
	if err != nil && err != io.EOF {
		return 0, false
	}
	if n < len(dst) {
		return 0, false
	}
	return n, true
}

func (e *cachedMedia) writeBlock(blockIdx uint32, data []byte) {
	if e == nil || e.cache == nil {
		return
	}
	expected := e.blockLength(blockIdx)
	if expected <= 0 || len(data) != expected {
		return
	}
	c := e.cache
	now := c.nowTime()
	var toClose []fileCleanup

	c.mu.Lock()
	e.mu.Lock()
	if c.closed || e.evicted {
		e.mu.Unlock()
		c.mu.Unlock()
		return
	}
	e.lastAccess = now
	if _, exists := e.blockSlots[blockIdx]; exists {
		e.mu.Unlock()
		c.mu.Unlock()
		return
	}
	if e.file == nil {
		if c.dir == "" {
			dir, err := os.MkdirTemp("", "linux-file-look-stream-")
			if err != nil {
				e.mu.Unlock()
				c.mu.Unlock()
				return
			}
			c.dir = dir
		}
		f, err := os.CreateTemp(c.dir, "media-*.bin")
		if err != nil {
			e.mu.Unlock()
			c.mu.Unlock()
			return
		}
		e.file = f
		e.path = f.Name()
		c.liveFiles++
	}

	maxBlocks := c.maxEntryBlocks()
	if len(e.slotBlocks) < maxBlocks {
		slot := uint32(len(e.slotBlocks))
		if _, err := e.file.WriteAt(data, int64(slot)*cacheBlockSize); err != nil {
			e.mu.Unlock()
			c.mu.Unlock()
			return
		}
		e.slotBlocks = append(e.slotBlocks, blockIdx)
		e.blockSlots[blockIdx] = slot
		delta := int64(len(data))
		e.bytes += delta
		c.totalBytes += delta
	} else {
		slot := e.nextSlot % uint32(len(e.slotBlocks))
		if _, err := e.file.WriteAt(data, int64(slot)*cacheBlockSize); err != nil {
			e.mu.Unlock()
			c.mu.Unlock()
			return
		}
		oldBlock := e.slotBlocks[slot]
		delete(e.blockSlots, oldBlock)
		e.slotBlocks[slot] = blockIdx
		e.blockSlots[blockIdx] = slot
		e.nextSlot = (slot + 1) % uint32(len(e.slotBlocks))
		delta := int64(len(data)) - int64(e.blockLength(oldBlock))
		e.bytes += delta
		c.totalBytes += delta
	}
	e.mu.Unlock()

	for c.totalBytes > c.maxTotalBytes && len(c.entries) > 1 {
		fc, evicted := c.evictOldestLocked(e.key)
		if !evicted {
			break
		}
		if fc != nil {
			toClose = append(toClose, *fc)
		}
	}
	c.mu.Unlock()

	c.cleanupFiles(toClose)
}

func (c *streamCache) sweepExpired(now time.Time) {
	if c == nil {
		return
	}
	c.mu.Lock()
	toClose := c.sweepExpiredLocked(now)
	c.mu.Unlock()
	c.cleanupFiles(toClose)
}

func (c *streamCache) sweepExpiredLocked(now time.Time) []fileCleanup {
	if c.ttl <= 0 {
		return nil
	}
	var toClose []fileCleanup
	for _, e := range c.entries {
		e.mu.Lock()
		expired := now.Sub(e.lastAccess) >= c.ttl
		refs := e.refs
		e.mu.Unlock()
		if expired && refs <= 0 {
			if fc := c.evictEntryLocked(e); fc != nil {
				toClose = append(toClose, *fc)
			}
		}
	}
	return toClose
}

func (c *streamCache) evictOldestLocked(excludeKey string) (*fileCleanup, bool) {
	var bestUnref, bestRef *cachedMedia
	var bestUnrefTime, bestRefTime time.Time
	for k, e := range c.entries {
		if k == excludeKey {
			continue
		}
		e.mu.Lock()
		la := e.lastAccess
		refs := e.refs
		e.mu.Unlock()
		if refs <= 0 {
			if bestUnref == nil || la.Before(bestUnrefTime) {
				bestUnref = e
				bestUnrefTime = la
			}
		} else if bestRef == nil || la.Before(bestRefTime) {
			bestRef = e
			bestRefTime = la
		}
	}
	victim := bestUnref
	if victim == nil {
		victim = bestRef
	}
	if victim == nil {
		return nil, false
	}
	return c.evictEntryLocked(victim), true
}

func (c *streamCache) evictEntryLocked(e *cachedMedia) *fileCleanup {
	delete(c.entries, e.key)
	e.mu.Lock()
	if e.evicted {
		e.mu.Unlock()
		return nil
	}
	e.evicted = true
	c.totalBytes -= e.bytes
	if c.totalBytes < 0 {
		c.totalBytes = 0
	}
	e.bytes = 0
	var fc *fileCleanup
	if e.refs <= 0 && e.file != nil {
		fc = &fileCleanup{file: e.file, path: e.path}
		e.file = nil
		e.path = ""
	}
	e.mu.Unlock()
	return fc
}

func (c *streamCache) evictAllLocked() []fileCleanup {
	if len(c.entries) == 0 {
		return nil
	}
	old := make([]*cachedMedia, 0, len(c.entries))
	for _, e := range c.entries {
		old = append(old, e)
	}
	var toClose []fileCleanup
	for _, e := range old {
		if fc := c.evictEntryLocked(e); fc != nil {
			toClose = append(toClose, *fc)
		}
	}
	return toClose
}

func (c *streamCache) cleanupFiles(files []fileCleanup) {
	if len(files) == 0 {
		return
	}
	for _, fc := range files {
		_ = fc.file.Close()
		if fc.path != "" {
			_ = os.Remove(fc.path)
		}
	}
	var dirToRemove string
	c.mu.Lock()
	c.liveFiles -= len(files)
	if c.closed && c.liveFiles <= 0 && c.dir != "" {
		dirToRemove = c.dir
		c.dir = ""
	}
	c.mu.Unlock()
	if dirToRemove != "" {
		_ = os.RemoveAll(dirToRemove)
	}
}

func (c *streamCache) clear() {
	if c == nil {
		return
	}
	c.mu.Lock()
	toClose := c.evictAllLocked()
	var dirToRemove string
	if len(toClose) == 0 && c.liveFiles <= 0 && c.dir != "" {
		dirToRemove = c.dir
		c.dir = ""
	}
	c.mu.Unlock()

	if len(toClose) > 0 {
		c.cleanupFiles(toClose)
		c.mu.Lock()
		if c.liveFiles <= 0 && c.dir != "" {
			dirToRemove = c.dir
			c.dir = ""
		}
		c.mu.Unlock()
	}
	if dirToRemove != "" {
		_ = os.RemoveAll(dirToRemove)
	}
}

func (c *streamCache) close() {
	if c == nil {
		return
	}
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		return
	}
	c.closed = true
	toClose := c.evictAllLocked()
	var dirToRemove string
	if len(toClose) == 0 && c.liveFiles <= 0 && c.dir != "" {
		dirToRemove = c.dir
		c.dir = ""
	}
	c.mu.Unlock()

	c.cleanupFiles(toClose)
	if dirToRemove != "" {
		_ = os.RemoveAll(dirToRemove)
	}
}

// cachedReaderAt serves ReadAt requests from a ref-counted cachedMedia entry,
// lazily opening a remote reader only when a requested block is missing.
// Complete, cleanly read blocks are written back to the cache; partial,
// errored, or canceled blocks are never cached.
type cachedReaderAt struct {
	entry      *cachedMedia
	fileSize   int64
	ctx        context.Context
	openRemote func() (remote.Reader, error)

	mu       sync.Mutex
	remote   remote.Reader
	closed   bool
	released bool
}

func (r *cachedReaderAt) ensureRemote() (remote.Reader, error) {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		if r.ctx != nil && r.ctx.Err() != nil {
			return nil, r.ctx.Err()
		}
		return nil, context.Canceled
	}
	if r.remote != nil {
		rem := r.remote
		r.mu.Unlock()
		return rem, nil
	}
	openFn := r.openRemote
	r.mu.Unlock()

	if openFn == nil {
		return nil, errors.New("stream: no remote opener")
	}
	if r.ctx != nil {
		if err := r.ctx.Err(); err != nil {
			return nil, err
		}
	}
	rem, err := openFn()
	if err != nil {
		return nil, err
	}

	r.mu.Lock()
	if r.closed || (r.ctx != nil && r.ctx.Err() != nil) {
		r.mu.Unlock()
		_ = rem.Close()
		if r.ctx != nil && r.ctx.Err() != nil {
			return nil, r.ctx.Err()
		}
		return nil, context.Canceled
	}
	if r.remote != nil {
		existing := r.remote
		r.mu.Unlock()
		_ = rem.Close()
		return existing, nil
	}
	r.remote = rem
	r.mu.Unlock()
	return rem, nil
}

// closeRemote closes any opened remote handle and prevents future lazy opens
// without releasing the cache entry ref (which must stay alive until the
// caller finishes unwinding ReadAt).
func (r *cachedReaderAt) closeRemote() {
	r.mu.Lock()
	r.closed = true
	rem := r.remote
	r.remote = nil
	r.mu.Unlock()
	if rem != nil {
		_ = rem.Close()
	}
}

func (r *cachedReaderAt) Close() error {
	r.mu.Lock()
	r.closed = true
	rem := r.remote
	r.remote = nil
	entry := r.entry
	released := r.released
	r.released = true
	r.mu.Unlock()

	var err error
	if rem != nil {
		err = rem.Close()
	}
	if !released && entry != nil && entry.cache != nil {
		entry.cache.release(entry)
	}
	return err
}

func (r *cachedReaderAt) ReadAt(p []byte, off int64) (int, error) {
	if off < 0 {
		return 0, errors.New("stream: negative read offset")
	}
	if len(p) == 0 {
		return 0, nil
	}
	if off >= r.fileSize {
		return 0, io.EOF
	}
	want := len(p)
	hitFileEnd := false
	if rem := r.fileSize - off; int64(want) > rem {
		want = int(rem)
		hitFileEnd = true
	}

	maxBlocksPerFetch := streamPrefetchChunk / cacheBlockSize
	if maxBlocksPerFetch < 1 {
		maxBlocksPerFetch = 1
	}

	copied := 0
	for copied < want {
		curOff := off + int64(copied)
		blockIdx := uint32(curOff / cacheBlockSize)
		blockStart := int64(blockIdx) * cacheBlockSize
		offInBlock := int(curOff - blockStart)
		need := want - copied
		blockLen := r.entry.blockLength(blockIdx)
		inBlock := blockLen - offInBlock
		if need > inBlock {
			need = inBlock
		}

		// Local cache hit: zero remote calls.
		if n, ok := r.entry.readBlockAt(blockIdx, offInBlock, p[copied:copied+need]); ok && n == need {
			copied += n
			continue
		}

		// Cache miss: batch contiguous missing blocks up to streamPrefetchChunk.
		firstBlock := blockIdx
		endBlock := firstBlock
		lastNeededBlock := uint32((off + int64(want) - 1) / cacheBlockSize)
		for endBlock < lastNeededBlock && int(endBlock-firstBlock+1) < maxBlocksPerFetch {
			next := endBlock + 1
			if r.entry.hasBlock(next) {
				break
			}
			endBlock = next
		}

		fetchStart := int64(firstBlock) * cacheBlockSize
		fetchEnd := int64(endBlock+1) * cacheBlockSize
		if fetchEnd > r.fileSize {
			fetchEnd = r.fileSize
		}
		fetchLen := int(fetchEnd - fetchStart)

		remReader, err := r.ensureRemote()
		if err != nil {
			return copied, err
		}

		buf := make([]byte, fetchLen)
		got := 0
		var readErr error
		nextBlock := firstBlock
		for got < fetchLen {
			n, err := remReader.ReadAt(buf[got:], fetchStart+int64(got))
			if n < 0 {
				n = 0
			}
			if n > fetchLen-got {
				n = fetchLen - got
			}
			got += n
			if err == nil {
				for nextBlock <= endBlock {
					bEnd := int(int64(nextBlock+1)*cacheBlockSize - fetchStart)
					if bEnd > fetchLen {
						bEnd = fetchLen
					}
					if got < bEnd {
						break
					}
					bStart := int(int64(nextBlock)*cacheBlockSize - fetchStart)
					r.entry.writeBlock(nextBlock, buf[bStart:bEnd])
					nextBlock++
				}
				if n == 0 {
					readErr = io.ErrNoProgress
					break
				}
				continue
			}
			readErr = err
			if err == io.EOF && fetchStart+int64(got) == r.fileSize {
				for nextBlock <= endBlock {
					bEnd := int(int64(nextBlock+1)*cacheBlockSize - fetchStart)
					if bEnd > fetchLen {
						bEnd = fetchLen
					}
					if got < bEnd {
						break
					}
					bStart := int(int64(nextBlock)*cacheBlockSize - fetchStart)
					r.entry.writeBlock(nextBlock, buf[bStart:bEnd])
					nextBlock++
				}
			}
			break
		}

		reqStartInBuf := int(curOff - fetchStart)
		avail := got - reqStartInBuf
		if avail < 0 {
			avail = 0
		}
		wantFromFetch := want - copied
		maxFromFetch := fetchLen - reqStartInBuf
		if wantFromFetch > maxFromFetch {
			wantFromFetch = maxFromFetch
		}
		if avail > wantFromFetch {
			avail = wantFromFetch
		}
		if avail > 0 {
			copy(p[copied:copied+avail], buf[reqStartInBuf:reqStartInBuf+avail])
			copied += avail
		}

		if readErr != nil {
			if readErr != io.EOF {
				return copied, readErr
			}
			if copied < want {
				return copied, io.EOF
			}
		}
	}

	if hitFileEnd {
		return copied, io.EOF
	}
	return copied, nil
}
