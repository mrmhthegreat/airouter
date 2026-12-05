package rag

import (
	"container/list"
	"context"
	"sync"
)

// Default limits of the in-memory search index cache. A knowledge base's index is
// built from its chunks the first time it is searched and kept here afterwards.
const (
	// DefaultCacheEntries is how many knowledge-base indexes may be held at once.
	DefaultCacheEntries = 12
	// DefaultCacheBytes is the (estimated) memory the cached indexes may use together.
	// A single index larger than this is still served: it is just not kept next to others.
	DefaultCacheBytes int64 = 768 << 20
)

// indexCache keeps recently used indexes, evicting the least recently used when
// there are too many of them or when together they take too much memory. At most one
// build of a given index runs at a time: concurrent searches of a cold knowledge
// base wait for the first one instead of each loading every vector from the database.
type indexCache struct {
	mu       sync.Mutex
	maxN     int
	maxBytes int64
	bytes    int64
	ll       *list.List // front = most recently used
	m        map[string]*list.Element
	flight   map[string]*flight
}

type cacheEntry struct {
	key  string
	ix   *index
	size int64
}

type flight struct {
	done chan struct{}
	ix   *index
	err  error
}

func newIndexCache(maxN int, maxBytes int64) *indexCache {
	if maxN <= 0 {
		maxN = DefaultCacheEntries
	}
	if maxBytes <= 0 {
		maxBytes = DefaultCacheBytes
	}
	return &indexCache{maxN: maxN, maxBytes: maxBytes, ll: list.New(), m: map[string]*list.Element{}, flight: map[string]*flight{}}
}

// SetCacheLimits changes how many indexes and how much (estimated) memory the search
// cache may use. A value of 0 or less keeps the current setting.
func (s *Service) SetCacheLimits(entries int, bytes int64) {
	c := s.cache
	c.mu.Lock()
	defer c.mu.Unlock()
	if entries > 0 {
		c.maxN = entries
	}
	if bytes > 0 {
		c.maxBytes = bytes
	}
	c.evictLocked("")
}

// sizeOf estimates the memory an index holds: vectors, text and the keyword postings.
func (ix *index) sizeOf() int64 {
	var n int64
	for i := range ix.chunks {
		c := &ix.chunks[i]
		n += int64(len(c.Vec))*4 + int64(len(c.Text)+len(c.Section)+len(c.DocName)) + 96
	}
	for _, ps := range ix.post {
		n += int64(len(ps))*8 + 48
	}
	return n + int64(len(ix.dl))*4 + int64(len(ix.byID))*48
}

// get returns the cached index when it is still current (same revision).
func (c *indexCache) get(key string, rev int64) *index {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.m[key]; ok {
		e := el.Value.(*cacheEntry)
		if e.ix.rev == rev {
			c.ll.MoveToFront(el)
			return e.ix
		}
	}
	return nil
}

// build returns the current index of key, building it with fn when it is not cached.
// Concurrent callers for the same key share one build; a caller whose context ends
// stops waiting, and the build carries on for the others.
func (c *indexCache) build(ctx context.Context, key string, rev int64, fn func() (*index, error)) (*index, error) {
	c.mu.Lock()
	if el, ok := c.m[key]; ok {
		if e := el.Value.(*cacheEntry); e.ix.rev == rev {
			c.ll.MoveToFront(el)
			c.mu.Unlock()
			return e.ix, nil
		}
	}
	if f, ok := c.flight[key]; ok {
		c.mu.Unlock()
		select {
		case <-f.done:
			if f.err == nil && f.ix != nil && f.ix.rev >= rev {
				return f.ix, nil
			}
			// the shared build is older than what we need, or failed: build our own
			return c.build(ctx, key, rev, fn)
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	f := &flight{done: make(chan struct{})}
	c.flight[key] = f
	c.mu.Unlock()

	f.ix, f.err = fn()

	c.mu.Lock()
	delete(c.flight, key)
	if f.err == nil {
		c.putLocked(key, f.ix)
	}
	c.mu.Unlock()
	close(f.done)
	return f.ix, f.err
}

func (c *indexCache) putLocked(key string, ix *index) {
	size := ix.sizeOf()
	if el, ok := c.m[key]; ok {
		old := el.Value.(*cacheEntry)
		c.bytes -= old.size
		old.ix, old.size = ix, size
		c.bytes += size
		c.ll.MoveToFront(el)
	} else {
		c.m[key] = c.ll.PushFront(&cacheEntry{key: key, ix: ix, size: size})
		c.bytes += size
	}
	c.evictLocked(key)
}

// evictLocked drops least recently used indexes until the limits hold. The index
// named keep (the one just stored) is never evicted, so a search always has its index.
func (c *indexCache) evictLocked(keep string) {
	for c.ll.Len() > 1 && (c.ll.Len() > c.maxN || c.bytes > c.maxBytes) {
		el := c.ll.Back()
		e := el.Value.(*cacheEntry)
		if e.key == keep {
			// the newest entry is alone at the limit: nothing older is left to drop
			prev := el.Prev()
			if prev == nil {
				return
			}
			el, e = prev, prev.Value.(*cacheEntry)
		}
		c.ll.Remove(el)
		delete(c.m, e.key)
		c.bytes -= e.size
	}
}

func (c *indexCache) drop(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if el, ok := c.m[key]; ok {
		c.bytes -= el.Value.(*cacheEntry).size
		c.ll.Remove(el)
		delete(c.m, key)
	}
}

// stats reports the cache fill (used by tests and diagnostics).
func (c *indexCache) stats() (entries int, bytes int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.ll.Len(), c.bytes
}
