package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"
)

func loadRuntimeFromYAML(t *testing.T, yaml string) *Runtime {
	t.Helper()
	p := filepath.Join(t.TempDir(), "c.yaml")
	if err := os.WriteFile(p, []byte(yaml), 0o644); err != nil {
		t.Fatal(err)
	}
	c, err := LoadConfig(p)
	if err != nil {
		t.Fatal(err)
	}
	rt, err := NewRuntime(c)
	if err != nil {
		t.Fatal(err)
	}
	return rt
}

func TestRetriesOffByDefault(t *testing.T) {
	var hits atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer up.Close()

	rt := loadRuntimeFromYAML(t, "version: 1\ntools:\n  - name: g\n    description: d\n    request: { method: GET, url: '"+up.URL+"/x' }\n")
	res := rt.Call(context.Background(), rt.Tools["g"], nil, nil)
	if !res.IsError || res.Status != 503 || hits.Load() != 1 {
		t.Fatalf("got res=%+v hits=%d, want 503 with 1 hit", res, hits.Load())
	}
}

func TestRetriesGETSucceedsAndHonorsRetryAfter(t *testing.T) {
	var hits atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		if n == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		if n == 2 {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"ok":true}`))
	}))
	defer up.Close()

	rt := loadRuntimeFromYAML(t, "version: 1\ndefaults: { retries: 2 }\ntools:\n  - name: g\n    description: d\n    request: { method: GET, url: '"+up.URL+"/x' }\n")
	res := rt.Call(context.Background(), rt.Tools["g"], nil, nil)
	if res.IsError || res.Status != 200 || hits.Load() != 3 {
		t.Fatalf("got res=%+v hits=%d, want 200 with 3 hits", res, hits.Load())
	}
}

func TestRetriesSkipsNonRetryableAndPOST(t *testing.T) {
	var hits atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer up.Close()

	cfg := "version: 1\ndefaults: { retries: 2 }\ntools:\n" +
		"  - name: g\n    description: d\n    request: { method: GET, url: '" + up.URL + "/x' }\n" +
		"  - name: p\n    description: d\n    request: { method: POST, url: '" + up.URL + "/x' }\n" +
		"  - name: optout\n    description: d\n    retries: 0\n    request: { method: GET, url: '" + up.URL + "/x' }\n"
	rt := loadRuntimeFromYAML(t, cfg)
	if rt.Tools["p"].retries != 0 || rt.Tools["optout"].retries != 0 {
		t.Fatalf("expected POST and optout retries=0, got post=%d optout=%d", rt.Tools["p"].retries, rt.Tools["optout"].retries)
	}
	rt.Call(context.Background(), rt.Tools["g"], nil, nil)
	rt.Call(context.Background(), rt.Tools["p"], nil, nil)
	if hits.Load() != 2 {
		t.Fatalf("got %d hits, want 2 (no retry on 404 or POST)", hits.Load())
	}
}

func TestRetryAfterPastDeadlineReturnsStatus(t *testing.T) {
	var hits atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer up.Close()

	rt := loadRuntimeFromYAML(t, "version: 1\ntools:\n  - name: g\n    description: d\n    timeout: 100ms\n    retries: 2\n    request: { method: GET, url: '"+up.URL+"/x' }\n")
	res := rt.Call(context.Background(), rt.Tools["g"], nil, nil)
	if !res.IsError || res.Status != 429 || hits.Load() != 1 {
		t.Fatalf("got res=%+v hits=%d, want 429 with 1 hit", res, hits.Load())
	}
}

func TestRetriesConfigValidation(t *testing.T) {
	for name, cfg := range map[string]string{
		"negative default": "version: 1\ndefaults: { retries: -1 }\ntools:\n  - name: g\n    description: d\n    request: { method: GET, url: 'https://a.example/x' }\n",
		"negative tool":    "version: 1\ntools:\n  - name: g\n    description: d\n    retries: -1\n    request: { method: GET, url: 'https://a.example/x' }\n",
		"POST with retry":  "version: 1\ntools:\n  - name: p\n    description: d\n    retries: 1\n    request: { method: POST, url: 'https://a.example/x' }\n",
	} {
		p := filepath.Join(t.TempDir(), "c.yaml")
		os.WriteFile(p, []byte(cfg), 0o644)
		if _, err := LoadConfig(p); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

func TestRetryWaitAndParseRetryAfter(t *testing.T) {
	if got := retryWait(0, "99"); got != retryMaxDelay {
		t.Fatalf("cap = %v, want %v", got, retryMaxDelay)
	}
	if got := retryWait(0, ""); got != retryBaseDelay {
		t.Fatalf("base = %v, want %v", got, retryBaseDelay)
	}
	if got := retryWait(2, ""); got != 4*retryBaseDelay {
		t.Fatalf("backoff = %v, want %v", got, 4*retryBaseDelay)
	}
	now := time.Now().UTC().Truncate(time.Second)
	if d, ok := parseRetryAfter(now.Add(3*time.Second).Format(http.TimeFormat), now); !ok || d != 3*time.Second {
		t.Fatalf("http date = (%v, %v), want (3s, true)", d, ok)
	}
}
