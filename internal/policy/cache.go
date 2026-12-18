package policy

import (
	"sync"
	"time"
)

// Hit is a cache lookup result.
type Hit[V any] struct {
	Value V
	Age   time.Duration
	// Fresh reports Age <= TTL. A non-fresh hit is "stale": still returned so
	// callers can fall back to it when OLX refuses to answer.
	Fresh bool
}

type entry[V any] struct {
	v   V
	set time.Time
}

// Cache is a bounded TTL cache that keeps entries for maxStale so they can be
// served as a fallback after the TTL has passed.
type Cache[K comparable, V any] struct {
	mu       sync.Mutex
	now      func() time.Time
	ttl      time.Duration
	maxStale time.Duration
	max      int
	m        map[K]entry[V]
}

func NewCache[K comparable, V any](ttl, maxStale time.Duration, maxEntries int, now func() time.Time) *Cache[K, V] {
	if now == nil {
		now = time.Now
	}
	if maxStale < ttl {
		maxStale = ttl
	}
	return &Cache[K, V]{now: now, ttl: ttl, maxStale: maxStale, max: maxEntries, m: make(map[K]entry[V])}
}

func (c *Cache[K, V]) Get(k K) (Hit[V], bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.m[k]
	if !ok {
		return Hit[V]{}, false
	}
	age := c.now().Sub(e.set)
	if age > c.maxStale {
		delete(c.m, k)
		return Hit[V]{}, false
	}
	return Hit[V]{Value: e.v, Age: age, Fresh: age <= c.ttl}, true
}

func (c *Cache[K, V]) Set(k K, v V) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	c.m[k] = entry[V]{v: v, set: now}
	for len(c.m) > c.max {
		c.evictOldest()
	}
}

func (c *Cache[K, V]) evictOldest() {
	var (
		oldK K
		oldT time.Time
		have bool
	)
	for k, e := range c.m {
		if !have || e.set.Before(oldT) {
			oldK, oldT, have = k, e.set, true
		}
	}
	if have {
		delete(c.m, oldK)
	}
}
