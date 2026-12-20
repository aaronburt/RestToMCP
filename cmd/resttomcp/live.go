package main

import (
	"log"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

// Live serves MCP from a Runtime that can be swapped for a newer one without a
// restart. New tools show up on the next request an agent makes.
type Live struct {
	src     *encSource
	rt      atomic.Pointer[Runtime]
	h       atomic.Pointer[http.Handler]
	mu      sync.Mutex
	version uint64 // version of the encrypted config now running
}

func NewLive(rt *Runtime, src *encSource, version uint64) *Live {
	l := &Live{src: src, version: version}
	l.set(rt)
	return l
}

func (l *Live) set(rt *Runtime) {
	h := rt.Handler()
	l.rt.Store(rt)
	l.h.Store(&h)
}

func (l *Live) ServeHTTP(w http.ResponseWriter, r *http.Request) { (*l.h.Load()).ServeHTTP(w, r) }

// Watch polls the encrypted config until stop closes.
func (l *Live) Watch(stop <-chan struct{}) {
	t := time.NewTicker(l.src.poll)
	defer t.Stop()
	for {
		select {
		case <-stop:
			return
		case <-t.C:
			l.Reload()
		}
	}
}

// Reload fetches the config once and swaps it in if it is valid and newer than
// the running one. On any problem the running config keeps serving.
func (l *Live) Reload() {
	l.mu.Lock()
	defer l.mu.Unlock()
	data, version, err := l.src.Fetch()
	if err != nil {
		log.Printf("ERROR: config not reloaded, keeping version %d: %v", l.version, err)
		return
	}
	if version == l.version {
		return
	}
	if version < l.version {
		log.Printf("ERROR: ignoring config version %d: it is older than the running version %d", version, l.version)
		return
	}
	cur := l.rt.Load()
	cfg, err := ParseConfig(data, l.src.spec)
	if err != nil {
		log.Printf("ERROR: config version %d is invalid, keeping version %d: %v", version, l.version, err)
		return
	}
	cfg.Server.Listen = cur.Cfg.Server.Listen // the port can't move while running
	rt, err := NewRuntime(cfg)
	if err == nil {
		err = checkAuth(cfg.Server.Listen, len(rt.tokens) > 0 || rt.oauth != nil, cfg.Server.UnsafeNoAuth)
	}
	if err != nil {
		log.Printf("ERROR: config version %d cannot start, keeping version %d: %v", version, l.version, err)
		return
	}
	rt.Log = cur.Log
	warnHidden(cfg)
	l.set(rt)
	log.Printf("config reloaded: version %d -> %d, %d tool(s) now live", l.version, version, len(rt.Tools))
	l.version = version
}
