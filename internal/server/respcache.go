package server

import (
	"errors"
	"strings"
	"sync"
	"time"
)

const maxRespCacheEntries = 64

var errRespCacheAborted = errors.New("response cache computation aborted")

// respCache memoizes the JSON of an expensive read endpoint for a short TTL and
// collapses concurrent misses into a single computation (ADR-0028).
type respCache struct {
	mu  sync.Mutex
	m   map[string]*cacheEntry
	now func() time.Time
}

type cacheEntry struct {
	body    []byte
	err     error
	expires time.Time
	// ready is non-nil while a computation is in flight; waiters block on it and
	// then read body/err (the channel close publishes those writes).
	ready chan struct{}
}

func newRespCache(now func() time.Time) *respCache {
	return &respCache{m: make(map[string]*cacheEntry), now: now}
}

func (s *Server) cachedJSON(key string, ttl time.Duration, compute func() ([]byte, error)) ([]byte, error) {
	if s.readCache == nil {
		return compute()
	}
	return s.readCache.bytes(key, ttl, compute)
}

func (c *respCache) evictLocked(now time.Time) {
	if len(c.m) < maxRespCacheEntries {
		return
	}
	for k, entry := range c.m {
		if entry.ready == nil && !now.Before(entry.expires) {
			delete(c.m, k)
		}
	}
	for len(c.m) >= maxRespCacheEntries {
		oldestKey := ""
		var oldestExp time.Time
		for k, entry := range c.m {
			if entry.ready != nil {
				continue
			}
			if oldestKey == "" || entry.expires.Before(oldestExp) {
				oldestKey = k
				oldestExp = entry.expires
			}
		}
		if oldestKey == "" {
			break
		}
		delete(c.m, oldestKey)
	}
}

func (c *respCache) bytes(key string, ttl time.Duration, compute func() ([]byte, error)) ([]byte, error) {
	c.mu.Lock()
	now := c.now()
	if e := c.m[key]; e != nil {
		if e.ready != nil {
			ch := e.ready
			c.mu.Unlock()
			<-ch
			return e.body, e.err
		}
		if now.Before(e.expires) {
			body := e.body
			c.mu.Unlock()
			return body, nil
		}
	}
	c.evictLocked(now)
	e := &cacheEntry{ready: make(chan struct{})}
	c.m[key] = e
	c.mu.Unlock()

	completed := false
	defer func() {
		if completed {
			return
		}
		c.mu.Lock()
		e.err = errRespCacheAborted
		if c.m[key] == e {
			delete(c.m, key)
		}
		ch := e.ready
		e.ready = nil
		c.mu.Unlock()
		if ch != nil {
			close(ch)
		}
	}()

	body, err := compute()
	completed = true

	c.mu.Lock()
	e.body, e.err = body, err
	if err != nil {
		if c.m[key] == e {
			delete(c.m, key)
		}
	} else {
		e.expires = c.now().Add(ttl)
	}
	ch := e.ready
	e.ready = nil
	c.mu.Unlock()
	close(ch)

	return body, err
}

// invalidateLive drops short-lived live/telemetry entries so debounced SSE
// pushes and immediate /api/v1/live reads observe freshly ingested state while
// preserving longer-TTL overview caches (ADR-0028 / ADR-0031).
func (c *respCache) invalidateLive() {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.m, "live")
	for k := range c.m {
		if strings.HasPrefix(k, "telemetry:") {
			delete(c.m, k)
		}
	}
}

func (c *respCache) clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.m = make(map[string]*cacheEntry)
}
