package main

import (
	"fmt"
	"log"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

type Live struct {
	src     *encSource
	rt      atomic.Pointer[Runtime]
	h       atomic.Pointer[http.Handler]
	mu      sync.Mutex
	version uint64
}

func NewLive(rt *Runtime, src *encSource, version uint64) *Live {
	l := &Live{src: src, version: version}
	rt.Metrics.SetConfigVersion(version)
	l.set(rt)
	return l
}

func (l *Live) set(rt *Runtime) {
	h := rt.Handler()
	l.rt.Store(rt)
	l.h.Store(&h)
}

func (l *Live) ServeHTTP(w http.ResponseWriter, r *http.Request) { (*l.h.Load()).ServeHTTP(w, r) }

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

// fail logs a failed reload and keeps the message for the admin page.
func (l *Live) fail(format string, a ...any) {
	msg := fmt.Sprintf(format, a...)
	log.Print("ERROR: " + msg)
	l.rt.Load().Metrics.SetReloadError(msg)
}

func (l *Live) Reload() {
	l.mu.Lock()
	defer l.mu.Unlock()
	data, version, err := l.src.Fetch()
	if err != nil {
		l.fail("config not reloaded, keeping version %d: %v", l.version, err)
		return
	}
	if version == l.version {
		l.rt.Load().Metrics.SetReloadError("")
		return
	}
	if version < l.version {
		l.fail("ignoring config version %d: it is older than the running version %d", version, l.version)
		return
	}
	cur := l.rt.Load()
	cfg, err := ParseConfig(data, l.src.spec)
	if err != nil {
		l.fail("config version %d is invalid, keeping version %d: %v", version, l.version, err)
		return
	}
	cfg.Server.Listen = cur.Cfg.Server.Listen
	rt, err := NewRuntime(cfg)
	if err == nil {
		err = checkAuth(cfg.Server.Listen, len(rt.tokens) > 0 || rt.oauth != nil, cfg.Server.UnsafeNoAuth)
	}
	if err != nil {
		l.fail("config version %d cannot start, keeping version %d: %v", version, l.version, err)
		return
	}
	rt.Log = cur.Log
	if rt.Metrics != nil && cur.Metrics != nil {
		rt.Metrics = cur.Metrics
	}
	rt.Metrics.SetConfigVersion(version)
	warnHidden(cfg)
	l.set(rt)
	log.Printf("config reloaded: version %d -> %d, %d tool(s) now live", l.version, version, len(rt.Tools))
	l.version = version
}
