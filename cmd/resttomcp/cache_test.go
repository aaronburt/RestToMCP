package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestResponseCacheHitMissAndExpiry(t *testing.T) {
	var hits atomic.Int64
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		if r.URL.Query().Get("fail") == "true" {
			w.WriteHeader(http.StatusBadGateway)
			w.Write([]byte("boom"))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"n":%d,"q":%q}`, n, r.URL.Query().Get("q"))
	}))
	t.Cleanup(up.Close)

	c, err := loadCfg(t, strings.ReplaceAll(`
version: 1
tools:
  - name: search
    description: d
    cache_ttl: 30s
    params:
      q: { type: string, required: true }
      fail: { type: boolean, default: false }
    request:
      method: GET
      url: UPSTREAM/search
      query:
        q: "{{ params.q }}"
        fail: "{{ params.fail }}"
`, "UPSTREAM", up.URL))
	if err != nil {
		t.Fatal(err)
	}
	rt, err := NewRuntime(c)
	if err != nil {
		t.Fatal(err)
	}
	tool := rt.Tools["search"]
	now := time.Unix(1_700_000_000, 0)
	tool.cache.now = func() time.Time { return now }

	call := func(args string) Result {
		return rt.Call(context.Background(), tool, json.RawMessage(args), nil)
	}

	r1 := call(`{"q":"alpha"}`)
	if r1.IsError || r1.Outcome != "ok" || r1.Status != 200 || r1.Cached {
		t.Fatalf("r1: %+v", r1)
	}
	if hits.Load() != 1 {
		t.Fatalf("want 1 upstream hit, got %d", hits.Load())
	}

	r2 := call(`{"q":"alpha"}`)
	if r2.IsError || r2.Outcome != "ok" || r2.Status != 200 || !r2.Cached {
		t.Fatalf("r2: %+v", r2)
	}
	if r2.Text != r1.Text || fmt.Sprint(r2.Structured) != fmt.Sprint(r1.Structured) {
		t.Fatalf("r2 mismatch: got %+v, want %+v", r2, r1)
	}
	if hits.Load() != 1 {
		t.Fatalf("cache hit should not call upstream, got %d hits", hits.Load())
	}

	r3 := call(`{"q":"beta"}`)
	if r3.IsError || r3.Cached || hits.Load() != 2 {
		t.Fatalf("r3: %+v (hits=%d)", r3, hits.Load())
	}

	rf1 := call(`{"q":"err","fail":true}`)
	rf2 := call(`{"q":"err","fail":true}`)
	if rf1.Outcome != "upstream_error" || rf2.Outcome != "upstream_error" || rf2.Cached {
		t.Fatalf("error responses must not cache: %+v / %+v", rf1, rf2)
	}
	if hits.Load() != 4 {
		t.Fatalf("want 4 upstream hits, got %d", hits.Load())
	}

	now = now.Add(30 * time.Second)
	r4 := call(`{"q":"alpha"}`)
	if r4.IsError || r4.Cached || hits.Load() != 5 {
		t.Fatalf("r4 after expiry: %+v (hits=%d)", r4, hits.Load())
	}
}

func TestDefaultCacheTTLAndOptOut(t *testing.T) {
	var hits atomic.Int64
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "text/plain")
		w.Write([]byte("ok"))
	}))
	t.Cleanup(up.Close)

	c, err := loadCfg(t, strings.ReplaceAll(`
version: 1
defaults:
  cache_ttl: 1m
tools:
  - name: inherits
    description: d
    request: { method: GET, url: UPSTREAM/a }
  - name: opted_out
    description: d
    cache_ttl: 0s
    request: { method: GET, url: UPSTREAM/b }
  - name: post_search
    description: d
    request:
      method: POST
      url: UPSTREAM/search
      body: { q: test }
`, "UPSTREAM", up.URL))
	if err != nil {
		t.Fatal(err)
	}
	rt, err := NewRuntime(c)
	if err != nil {
		t.Fatal(err)
	}
	call := func(name string) Result {
		return rt.Call(context.Background(), rt.Tools[name], json.RawMessage(`{}`), nil)
	}

	call("inherits")
	if r := call("inherits"); !r.Cached || hits.Load() != 1 {
		t.Fatalf("inherits should use default cache_ttl: %+v (hits=%d)", r, hits.Load())
	}

	call("opted_out")
	if r := call("opted_out"); r.Cached || hits.Load() != 3 {
		t.Fatalf("opted_out should skip cache: %+v (hits=%d)", r, hits.Load())
	}

	call("post_search")
	if r := call("post_search"); !r.Cached || hits.Load() != 4 {
		t.Fatalf("POST tool with cache_ttl should cache: %+v (hits=%d)", r, hits.Load())
	}
}

func TestCacheHitSkipsRateLimits(t *testing.T) {
	t.Setenv("TOKEN_AGENT", "tok-agent")
	var hits atomic.Int64
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "text/plain")
		w.Write([]byte("ok"))
	}))
	t.Cleanup(up.Close)

	c, err := loadCfg(t, strings.ReplaceAll(`
version: 1
server:
  agents:
    alice:
      env: TOKEN_AGENT
      requests_per_minute: 1
tools:
  - name: t
    description: d
    profiles: [default]
    cache_ttl: 1m
    requests_per_minute: 1
    params:
      k: { type: string, required: true }
    request:
      method: GET
      url: UPSTREAM/t
      query: { k: "{{ params.k }}" }
`, "UPSTREAM", up.URL))
	if err != nil {
		t.Fatal(err)
	}
	rt, err := NewRuntime(c)
	if err != nil {
		t.Fatal(err)
	}
	ctx := WithCaller(context.Background(), Caller{Agent: "alice", Profile: DefaultProfile})
	tool := rt.Tools["t"]

	if r := rt.Call(ctx, tool, json.RawMessage(`{"k":"one"}`), nil); r.IsError || r.Cached {
		t.Fatalf("first call: %+v", r)
	}
	for i := 0; i < 3; i++ {
		if r := rt.Call(ctx, tool, json.RawMessage(`{"k":"one"}`), nil); r.IsError || !r.Cached {
			t.Fatalf("cached call %d: %+v", i, r)
		}
	}
	if r := rt.Call(ctx, tool, json.RawMessage(`{"k":"two"}`), nil); r.Outcome != "rate_limited" {
		t.Fatalf("uncached call should be rate_limited, got %+v", r)
	}
	if hits.Load() != 1 {
		t.Fatalf("want 1 upstream hit, got %d", hits.Load())
	}
}

func TestCacheIsolatesClientHeaderSecrets(t *testing.T) {
	var hits atomic.Int64
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "text/plain")
		switch r.Header.Get("X-Upstream") {
		case "secret-a":
			w.Write([]byte("for-a"))
		case "secret-b":
			w.Write([]byte("for-b"))
		default:
			w.Write([]byte("unknown"))
		}
	}))
	t.Cleanup(up.Close)

	c, err := loadCfg(t, strings.ReplaceAll(`
version: 1
secrets:
  USER_KEY:
    client_header: X-User-Key
tools:
  - name: whoami
    description: d
    cache_ttl: 1m
    request:
      method: GET
      url: UPSTREAM/me
      headers:
        X-Upstream: "{{ secrets.USER_KEY }}"
`, "UPSTREAM", up.URL))
	if err != nil {
		t.Fatal(err)
	}
	rt, err := NewRuntime(c)
	if err != nil {
		t.Fatal(err)
	}
	tool := rt.Tools["whoami"]

	hdrA := http.Header{"X-User-Key": {"secret-a"}}
	hdrB := http.Header{"X-User-Key": {"secret-b"}}

	rA1 := rt.Call(context.Background(), tool, nil, hdrA)
	if rA1.Text != "for-a" || rA1.Cached {
		t.Fatalf("rA1: %+v", rA1)
	}
	if rMiss := rt.Call(context.Background(), tool, nil, http.Header{}); rMiss.Outcome != "rejected" {
		t.Fatalf("missing client_header should reject, got %+v", rMiss)
	}
	rB1 := rt.Call(context.Background(), tool, nil, hdrB)
	if rB1.Text != "for-b" || rB1.Cached {
		t.Fatalf("rB1: %+v", rB1)
	}
	rA2 := rt.Call(context.Background(), tool, nil, hdrA)
	if rA2.Text != "for-a" || !rA2.Cached {
		t.Fatalf("rA2: %+v", rA2)
	}
	if hits.Load() != 2 {
		t.Fatalf("want 2 upstream hits, got %d", hits.Load())
	}
	for k := range tool.cache.entries {
		if strings.Contains(k, "secret-a") || strings.Contains(k, "secret-b") {
			t.Fatalf("raw secret leaked into cache key: %q", k)
		}
	}
}

func TestResponseCacheEvictionCap(t *testing.T) {
	now := time.Unix(1_700_000_000, 0)
	c := newResponseCache(10 * time.Second)
	c.now = func() time.Time { return now }

	for i := 0; i < maxCacheEntries; i++ {
		c.set(fmt.Sprintf("k%d", i), Result{Text: "v", Outcome: "ok", Status: 200})
		now = now.Add(time.Millisecond)
	}
	if len(c.entries) != maxCacheEntries {
		t.Fatalf("want %d entries, got %d", maxCacheEntries, len(c.entries))
	}

	c.set("newest", Result{Text: "v", Outcome: "ok", Status: 200})
	if len(c.entries) != maxCacheEntries {
		t.Fatalf("want %d entries after eviction, got %d", maxCacheEntries, len(c.entries))
	}
	if _, ok := c.entries["k0"]; ok {
		t.Fatal("expected earliest-expiring entry k0 to be evicted")
	}
	if _, ok := c.entries["newest"]; !ok {
		t.Fatal("expected newest entry to be stored")
	}

	now = time.Unix(1_700_000_000, 0).Add(10*time.Second + 5*time.Millisecond)
	c.set("after-sweep", Result{Text: "v", Outcome: "ok", Status: 200})
	if len(c.entries) > maxCacheEntries {
		t.Fatalf("cache exceeded cap: %d", len(c.entries))
	}
	if _, ok := c.entries["k1"]; ok {
		t.Fatal("expected expired entry k1 to be swept")
	}
	if _, ok := c.entries["after-sweep"]; !ok {
		t.Fatal("expected after-sweep entry to be stored")
	}
}

func TestCacheConfigRejectsNegative(t *testing.T) {
	base := `
version: 1
tools:
  - name: t
    description: d
    request: { method: GET, url: http://x/y }
`
	for name, tc := range map[string]struct{ from, to string }{
		"negative default cache_ttl": {"version: 1\n", "version: 1\ndefaults:\n  cache_ttl: -1s\n"},
		"negative tool cache_ttl":    {"    description: d\n", "    description: d\n    cache_ttl: -5s\n"},
	} {
		if _, err := loadCfg(t, strings.Replace(base, tc.from, tc.to, 1)); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

func TestCacheHitLogged(t *testing.T) {
	buf := &syncBuf{}
	rl, err := NewRequestLog(buf, func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	rl.ToolCall("alice", "default", "", "search", json.RawMessage(`{"q":"a"}`), nil, Result{Outcome: "ok", Status: 200, Cached: false}, 10*time.Millisecond)
	rl.ToolCall("alice", "default", "", "search", json.RawMessage(`{"q":"a"}`), nil, Result{Outcome: "ok", Status: 200, Cached: true}, time.Millisecond)

	lines := buf.lines()
	if len(lines) != 2 {
		t.Fatalf("want 2 log lines, got %d", len(lines))
	}
	if _, has := lines[0]["cached"]; has {
		t.Errorf("cache miss should omit cached field, got %v", lines[0])
	}
	if lines[1]["cached"] != true {
		t.Errorf("cache hit should log cached=true, got %v", lines[1])
	}
}
