package app

import (
	"path"
	"strings"

	"github.com/egoist/mygo/ui"

	"linux-file-look/internal/remote"
)

const (
	dirCacheMaxDirs             = 20
	dirCacheMaxTotalEntries     = 25_000
	dirCacheMaxSingleDirEntries = 20_000
	scrollMemoryMaxEntries      = 64
)

type dirCacheNode struct {
	dir     string
	entries []remote.Entry
	prev    *dirCacheNode
	next    *dirCacheNode
}

// windowDirCache is a UI-thread-only LRU cache of immutable directory listings
// owned by a single BrowserWindow. It enforces both a directory-count limit and
// a total-entry budget so memory stays bounded even for large folders.
type windowDirCache struct {
	maxDirs      int
	maxTotal     int
	maxSingle    int
	nodes        map[string]*dirCacheNode
	head         *dirCacheNode // most recently used
	tail         *dirCacheNode // least recently used
	totalEntries int
}

func newWindowDirCache() *windowDirCache {
	return newWindowDirCacheWithLimits(dirCacheMaxDirs, dirCacheMaxTotalEntries, dirCacheMaxSingleDirEntries)
}

func newWindowDirCacheWithLimits(maxDirs, maxTotal, maxSingle int) *windowDirCache {
	return &windowDirCache{
		maxDirs:   maxDirs,
		maxTotal:  maxTotal,
		maxSingle: maxSingle,
		nodes:     make(map[string]*dirCacheNode),
	}
}

func cleanCacheDir(dir string) string {
	if dir == "" {
		return ""
	}
	cleaned := path.Clean(dir)
	if !strings.HasPrefix(cleaned, "/") {
		return ""
	}
	return cleaned
}

func (c *windowDirCache) Get(dir string) ([]remote.Entry, bool) {
	if c == nil {
		return nil, false
	}
	key := cleanCacheDir(dir)
	if key == "" {
		return nil, false
	}
	n, ok := c.nodes[key]
	if !ok {
		return nil, false
	}
	c.moveToFront(n)
	return n.entries, true
}

func (c *windowDirCache) Put(dir string, entries []remote.Entry) int {
	if c == nil {
		return 0
	}
	key := cleanCacheDir(dir)
	if key == "" {
		return 0
	}
	if len(entries) > c.maxSingle || c.maxDirs <= 0 || c.maxTotal < 0 {
		return c.Delete(key)
	}
	if entries == nil {
		entries = []remote.Entry{}
	}
	evicted := 0
	if n, ok := c.nodes[key]; ok {
		c.totalEntries += len(entries) - len(n.entries)
		n.entries = entries
		c.moveToFront(n)
	} else {
		n = &dirCacheNode{dir: key, entries: entries}
		c.nodes[key] = n
		c.totalEntries += len(entries)
		c.pushFront(n)
	}
	for c.tail != nil && (len(c.nodes) > c.maxDirs || c.totalEntries > c.maxTotal) {
		evicted += c.removeNode(c.tail)
	}
	return evicted
}

func (c *windowDirCache) Delete(dir string) int {
	if c == nil {
		return 0
	}
	key := cleanCacheDir(dir)
	if key == "" {
		return 0
	}
	n, ok := c.nodes[key]
	if !ok {
		return 0
	}
	return c.removeNode(n)
}

func (c *windowDirCache) DeleteSubtree(dir string) int {
	if c == nil || len(c.nodes) == 0 {
		return 0
	}
	key := cleanCacheDir(dir)
	if key == "" {
		return 0
	}
	if key == "/" {
		return c.Clear()
	}
	prefix := key + "/"
	evicted := 0
	for n := c.head; n != nil; {
		next := n.next
		if n.dir == key || strings.HasPrefix(n.dir, prefix) {
			evicted += c.removeNode(n)
		}
		n = next
	}
	return evicted
}

func (c *windowDirCache) Clear() int {
	if c == nil || len(c.nodes) == 0 {
		return 0
	}
	evicted := c.totalEntries
	clear(c.nodes)
	c.head = nil
	c.tail = nil
	c.totalEntries = 0
	return evicted
}

func (c *windowDirCache) Len() int {
	if c == nil {
		return 0
	}
	return len(c.nodes)
}

func (c *windowDirCache) TotalEntries() int {
	if c == nil {
		return 0
	}
	return c.totalEntries
}

func (c *windowDirCache) pushFront(n *dirCacheNode) {
	n.prev = nil
	n.next = c.head
	if c.head != nil {
		c.head.prev = n
	} else {
		c.tail = n
	}
	c.head = n
}

func (c *windowDirCache) moveToFront(n *dirCacheNode) {
	if c.head == n {
		return
	}
	c.unlink(n)
	c.pushFront(n)
}

func (c *windowDirCache) unlink(n *dirCacheNode) {
	if n.prev != nil {
		n.prev.next = n.next
	} else {
		c.head = n.next
	}
	if n.next != nil {
		n.next.prev = n.prev
	} else {
		c.tail = n.prev
	}
	n.prev = nil
	n.next = nil
}

func (c *windowDirCache) removeNode(n *dirCacheNode) int {
	c.unlink(n)
	delete(c.nodes, n.dir)
	count := len(n.entries)
	c.totalEntries -= count
	n.entries = nil
	return count
}

// entriesEqual compares two directory listings by observable entry fields,
// using ModTime.Equal so monotonic clocks and *time.Location pointers do not
// cause false mismatches during SWR revalidation.
func entriesEqual(a, b []remote.Entry) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		ea, eb := a[i], b[i]
		if ea.Path != eb.Path ||
			ea.Name != eb.Name ||
			ea.IsDir != eb.IsDir ||
			ea.IsSymlink != eb.IsSymlink ||
			ea.Size != eb.Size ||
			ea.Mode != eb.Mode ||
			ea.Type != eb.Type ||
			!ea.ModTime.Equal(eb.ModTime) {
			return false
		}
	}
	return true
}

type scrollMemKey struct {
	path string
	view BrowserViewMode
}

type scrollMemNode struct {
	key  scrollMemKey
	y    float32
	prev *scrollMemNode
	next *scrollMemNode
}

// scrollMemory is a UI-thread-only LRU map storing vertical scroll offsets per
// (directory, viewMode) for a single BrowserTab.
type scrollMemory struct {
	max   int
	nodes map[scrollMemKey]*scrollMemNode
	head  *scrollMemNode // most recently used
	tail  *scrollMemNode // least recently used
}

func newScrollMemory() *scrollMemory {
	return newScrollMemoryWithLimit(scrollMemoryMaxEntries)
}

func newScrollMemoryWithLimit(maxEntries int) *scrollMemory {
	return &scrollMemory{
		max:   maxEntries,
		nodes: make(map[scrollMemKey]*scrollMemNode),
	}
}

func (m *scrollMemory) Get(dir string, view BrowserViewMode) (float32, bool) {
	if m == nil {
		return 0, false
	}
	cleaned := cleanCacheDir(dir)
	if cleaned == "" {
		return 0, false
	}
	n, ok := m.nodes[scrollMemKey{path: cleaned, view: view}]
	if !ok {
		return 0, false
	}
	m.moveToFront(n)
	return n.y, true
}

func (m *scrollMemory) Set(dir string, view BrowserViewMode, y float32) {
	if m == nil || m.max <= 0 {
		return
	}
	cleaned := cleanCacheDir(dir)
	if cleaned == "" {
		return
	}
	if y < 0 {
		y = 0
	}
	key := scrollMemKey{path: cleaned, view: view}
	if n, ok := m.nodes[key]; ok {
		n.y = y
		m.moveToFront(n)
		return
	}
	n := &scrollMemNode{key: key, y: y}
	m.nodes[key] = n
	m.pushFront(n)
	for m.tail != nil && len(m.nodes) > m.max {
		m.removeNode(m.tail)
	}
}

func (m *scrollMemory) Clone() *scrollMemory {
	cp := newScrollMemoryWithLimit(scrollMemoryMaxEntries)
	if m == nil {
		return cp
	}
	if m.max > 0 {
		cp.max = m.max
	}
	// Walk from tail to head so pushFront preserves the exact LRU order.
	for n := m.tail; n != nil; n = n.prev {
		node := &scrollMemNode{key: n.key, y: n.y}
		cp.nodes[n.key] = node
		cp.pushFront(node)
	}
	return cp
}

func (m *scrollMemory) Clear() {
	if m == nil || len(m.nodes) == 0 {
		return
	}
	clear(m.nodes)
	m.head = nil
	m.tail = nil
}

func (m *scrollMemory) pushFront(n *scrollMemNode) {
	n.prev = nil
	n.next = m.head
	if m.head != nil {
		m.head.prev = n
	} else {
		m.tail = n
	}
	m.head = n
}

func (m *scrollMemory) moveToFront(n *scrollMemNode) {
	if m.head == n {
		return
	}
	m.unlink(n)
	m.pushFront(n)
}

func (m *scrollMemory) unlink(n *scrollMemNode) {
	if n.prev != nil {
		n.prev.next = n.next
	} else {
		m.head = n.next
	}
	if n.next != nil {
		n.next.prev = n.prev
	} else {
		m.tail = n.prev
	}
	n.prev = nil
	n.next = nil
}

func (m *scrollMemory) removeNode(n *scrollMemNode) {
	m.unlink(n)
	delete(m.nodes, n.key)
}

// readScrollY reads the logical vertical scroll offset of s without tracking
// any reactive dependency. When a ScrollTo target is still pending layout or
// animating, it returns that target so rapid navigations preserve the intent.
func readScrollY(s *ui.ScrollState) float32 {
	if s == nil {
		return 0
	}
	y := ui.Untrack(func() float32 {
		if _, ty, ok := s.Target(); ok {
			return ty
		}
		return s.Y()
	})
	if y < 0 {
		return 0
	}
	return y
}
