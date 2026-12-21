package main

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"sync"
	"time"
)

const maxCacheEntries = 512

type cacheEntry struct {
	res     Result
	expires time.Time
}

type responseCache struct {
	mu      sync.Mutex
	ttl     time.Duration
	now     func() time.Time
	entries map[string]cacheEntry
}

func newResponseCache(ttl time.Duration) *responseCache {
	if ttl <= 0 {
		return nil
	}
	return &responseCache{
		ttl:     ttl,
		now:     time.Now,
		entries: map[string]cacheEntry{},
	}
}

func (c *responseCache) get(key string) (Result, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e, ok := c.entries[key]
	if !ok {
		return Result{}, false
	}
	if !c.now().Before(e.expires) {
		delete(c.entries, key)
		return Result{}, false
	}
	res := e.res
	res.Cached = true
	return res, true
}

func (c *responseCache) set(key string, res Result) {
	if res.IsError || res.Outcome != "ok" {
		return
	}
	res.Cached = false
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if _, exists := c.entries[key]; !exists && len(c.entries) >= maxCacheEntries {
		for k, e := range c.entries {
			if !now.Before(e.expires) {
				delete(c.entries, k)
			}
		}
		if len(c.entries) >= maxCacheEntries {
			var oldestKey string
			var oldestExp time.Time
			first := true
			for k, e := range c.entries {
				if first || e.expires.Before(oldestExp) {
					oldestKey, oldestExp, first = k, e.expires, false
				}
			}
			delete(c.entries, oldestKey)
		}
	}
	c.entries[key] = cacheEntry{res: res, expires: now.Add(c.ttl)}
}

func cacheKey(params map[string]any, headerSecrets []string) string {
	h := sha256.New()
	if b, err := json.Marshal(params); err == nil {
		h.Write(b)
	}
	h.Write([]byte{0})
	var lenBuf [8]byte
	for _, s := range headerSecrets {
		binary.BigEndian.PutUint64(lenBuf[:], uint64(len(s)))
		h.Write(lenBuf[:])
		h.Write([]byte(s))
	}
	return hex.EncodeToString(h.Sum(nil))
}

func (c *responseCache) len() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.entries)
}
