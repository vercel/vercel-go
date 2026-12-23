package globalconfig

import (
	"container/list"
	"sync"
	"time"
)

const (
	maxCacheEntries = 128
	maxCacheBytes   = 8 << 20
)

type cachedResponse struct {
	key    string
	etag   string
	body   []byte
	digest string
	time   time.Time
	size   int
	elem   *list.Element
}

type cacheFlight struct {
	readers     int
	invalidated bool
}

type responseCache struct {
	mu      sync.Mutex
	entries map[string]*cachedResponse
	active  map[string]*cacheFlight
	order   list.List
	bytes   int
}

func (c *responseCache) begin(key string) (*cachedResponse, *cacheFlight) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry := c.entries[key]
	if entry != nil {
		c.order.MoveToFront(entry.elem)
	}
	if c.active == nil {
		c.active = make(map[string]*cacheFlight)
	}
	flight := c.active[key]
	if flight == nil {
		flight = &cacheFlight{}
		c.active[key] = flight
	}
	flight.readers++
	return entry, flight
}

func (c *responseCache) end(key string, flight *cacheFlight) {
	c.mu.Lock()
	defer c.mu.Unlock()
	flight.readers--
	if flight.readers == 0 && c.active[key] == flight {
		delete(c.active, key)
	}
}

func (c *responseCache) remove(entry *cachedResponse) {
	delete(c.entries, entry.key)
	c.order.Remove(entry.elem)
	c.bytes -= entry.size
}

func (c *responseCache) replaceIfUnchanged(key string, before *cachedResponse, flight *cacheFlight, body []byte, etag, digest string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.entries[key] != before || flight.invalidated {
		return
	}
	if before != nil {
		c.remove(before)
	}
	size := len(key) + len(body) + len(etag) + len(digest)
	if etag == "" || size > maxCacheBytes {
		return
	}
	if c.entries == nil {
		c.entries = make(map[string]*cachedResponse)
	}
	entry := &cachedResponse{key: key, body: append([]byte(nil), body...), etag: etag, digest: digest, time: time.Now(), size: size}
	entry.elem = c.order.PushFront(entry)
	c.entries[key] = entry
	c.bytes += size
	for len(c.entries) > maxCacheEntries || c.bytes > maxCacheBytes {
		oldest, ok := c.order.Back().Value.(*cachedResponse)
		if !ok {
			panic("globalconfig: invalid cache entry")
		}
		c.remove(oldest)
	}
}

func (c *responseCache) invalidate(key string, flight *cacheFlight) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if flight.invalidated || c.active[key] != flight {
		return
	}
	flight.invalidated = true
	delete(c.active, key)
	if entry := c.entries[key]; entry != nil {
		c.remove(entry)
	}
}

func (c *responseCache) stale(key string, before *cachedResponse, window time.Duration) (wireResponse, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if before == nil || c.entries[key] != before || window <= 0 || time.Since(before.time) > window {
		return wireResponse{}, false
	}
	c.order.MoveToFront(before.elem)
	return wireResponse{body: append([]byte(nil), before.body...), digest: before.digest}, true
}

func (c *responseCache) revalidate(key string, before *cachedResponse, flight *cacheFlight) (wireResponse, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if before == nil || flight.invalidated {
		return wireResponse{}, false
	}
	if c.entries[key] == before {
		before.time = time.Now()
		c.order.MoveToFront(before.elem)
	}
	return wireResponse{body: append([]byte(nil), before.body...), digest: before.digest}, true
}
