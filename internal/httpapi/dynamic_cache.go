package httpapi

import (
	"container/list"
	"context"
	"sync"
)

// dynamicCacheCapacity bounds the number of compiled releases held in memory.
// Deployments are never pruned, so an unbounded cache would keep every release
// ever served — including rollback targets and failed previews — alive for the
// lifetime of the process (F3).
const dynamicCacheCapacity = 64
const dynamicCacheMaxBytes = 128 << 20

// dynamicMaxConcurrentBuilds bounds how many releases are compiled at the same
// time. Compilation parses and validates untrusted templates, so a burst of
// first requests to distinct releases must not run them all at once on the
// shared process (F3).
const dynamicMaxConcurrentBuilds = 2

// dynamicCacheStore is a bounded LRU of compiled releases with single-flight
// compilation: concurrent first requests to the same release compile it once
// and share the result.
type dynamicCacheStore struct {
	mu       sync.Mutex
	capacity int
	weight   int
	maxBytes int
	metrics  *Metrics
	order    *list.List // front = most recently used
	entries  map[string]*list.Element
	inflight map[string]*buildCall
	sem      chan struct{}
}

type cacheEntry struct {
	key    string
	site   *dynamicSite
	weight int
}

// buildCall coordinates concurrent builders of one key.
type buildCall struct {
	done chan struct{}
	site *dynamicSite
	err  error
}

func newDynamicCacheStore(capacity int) *dynamicCacheStore {
	if capacity <= 0 {
		capacity = dynamicCacheCapacity
	}
	return &dynamicCacheStore{
		capacity: capacity,
		maxBytes: dynamicCacheMaxBytes,
		order:    list.New(),
		entries:  make(map[string]*list.Element),
		inflight: make(map[string]*buildCall),
		sem:      make(chan struct{}, dynamicMaxConcurrentBuilds),
	}
}

func (c *dynamicCacheStore) len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.order.Len()
}

// load returns a cached release and marks it most recently used.
func (c *dynamicCacheStore) load(key string) (*dynamicSite, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	element, ok := c.entries[key]
	if !ok {
		return nil, false
	}
	c.order.MoveToFront(element)
	return element.Value.(*cacheEntry).site, true
}

// store inserts or refreshes an entry, evicting the least recently used one.
func (c *dynamicCacheStore) store(key string, site *dynamicSite) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.storeLocked(key, site)
}

func (c *dynamicCacheStore) storeLocked(key string, site *dynamicSite) {
	weight := site.weight
	if weight > c.maxBytes {
		return
	}
	if element, ok := c.entries[key]; ok {
		c.removeLocked(element)
	}
	c.entries[key] = c.order.PushFront(&cacheEntry{key: key, site: site, weight: weight})
	c.weight += weight
	for c.order.Len() > c.capacity || c.weight > c.maxBytes {
		c.removeLocked(c.order.Back())
		c.metrics.observeDynamic("cache_eviction", 200, 0, 0)
	}
	c.metrics.setDynamicCache(c.order.Len(), c.weight)

}

func (c *dynamicCacheStore) removeLocked(element *list.Element) {
	entry := element.Value.(*cacheEntry)
	c.order.Remove(element)
	delete(c.entries, entry.key)
	c.weight -= entry.weight
}

// getOrBuild returns the cached release, building it at most once per key even
// when several requests race on the first access. Builds run under a bounded
// semaphore. A failed build is not cached.
func (c *dynamicCacheStore) getOrBuild(ctx context.Context, key string, build func() (*dynamicSite, error)) (*dynamicSite, error) {
	c.mu.Lock()
	if site, ok := c.loadLocked(key); ok {
		c.mu.Unlock()
		return site, nil
	}
	if call, ok := c.inflight[key]; ok {
		c.mu.Unlock()
		// Waiting for another request's build must be cancellable: a first cold
		// compile takes seconds, and a client that gave up should release its
		// slot instead of blocking on it (review P1).
		select {
		case <-call.done:
			return call.site, call.err
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	call := &buildCall{done: make(chan struct{})}
	c.inflight[key] = call
	c.mu.Unlock()

	site, err := func() (*dynamicSite, error) {
		select {
		case c.sem <- struct{}{}:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		defer func() { <-c.sem }()
		return build()
	}()

	c.mu.Lock()
	delete(c.inflight, key)
	if err == nil && site != nil {
		c.storeLocked(key, site)
	}
	c.mu.Unlock()

	call.site, call.err = site, err
	close(call.done)
	return site, err
}

func (c *dynamicCacheStore) loadLocked(key string) (*dynamicSite, bool) {
	element, ok := c.entries[key]
	if !ok {
		return nil, false
	}
	c.order.MoveToFront(element)
	return element.Value.(*cacheEntry).site, true
}
