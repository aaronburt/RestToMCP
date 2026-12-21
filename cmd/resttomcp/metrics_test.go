package main

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestMetricsOffByDefault(t *testing.T) {
	rt := loadRuntimeFromYAML(t, "version: 1\ntools:\n  - name: g\n    description: d\n    request: { method: GET, url: 'https://a.example/x' }\n")
	srv := httptest.NewServer(rt.Handler())
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("GET /metrics = %d, want 404 when disabled", resp.StatusCode)
	}
}

func TestMetricsAuthAndFormat(t *testing.T) {
	t.Setenv("MCP_TOK", "mcp-secret")
	t.Setenv("METRICS_TOK", "metrics-secret")
	var hits atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"ok":true}`))
	}))
	defer up.Close()

	cfg := `
version: 1
server:
  bearer_token: { env: MCP_TOK }
  metrics_token: { env: METRICS_TOK }
tools:
  - name: ping
    description: d
    profiles: [default]
    cache_ttl: 30s
    retries: 1
    request: { method: GET, url: '` + up.URL + `/x' }
`
	rt := loadRuntimeFromYAML(t, cfg)
	if !slices.Contains(rt.staticSecrets, "metrics-secret") {
		t.Fatal("metrics_token missing from staticSecrets")
	}
	rt.Metrics.SetConfigVersion(42)
	srv := httptest.NewServer(rt.Handler())
	defer srv.Close()

	// Missing, wrong, and MCP bearer tokens must all be rejected on /metrics.
	for _, auth := range []string{"", "Bearer wrong", "Bearer mcp-secret"} {
		req, _ := http.NewRequest(http.MethodGet, srv.URL+"/metrics", nil)
		if auth != "" {
			req.Header.Set("Authorization", auth)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("auth=%q: got %d, want 401", auth, resp.StatusCode)
		}
	}

	// Non-GET/HEAD rejected.
	postReq, _ := http.NewRequest(http.MethodPost, srv.URL+"/metrics", nil)
	postReq.Header.Set("Authorization", "Bearer metrics-secret")
	postResp, err := http.DefaultClient.Do(postReq)
	if err != nil {
		t.Fatal(err)
	}
	postResp.Body.Close()
	if postResp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("POST /metrics = %d, want 405", postResp.StatusCode)
	}

	// Exercise a tool call with retry and cache population, plus a denied metric.
	res := rt.Call(context.Background(), rt.Tools["ping"], nil, nil)
	rt.Metrics.RecordCall("ping", "default", res, 25*time.Millisecond)
	rt.Metrics.RecordDenied("secret_tool", "default")

	req, _ := http.NewRequest(http.MethodGet, srv.URL+"/metrics", nil)
	req.Header.Set("Authorization", "Bearer metrics-secret")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /metrics = %d, want 200", resp.StatusCode)
	}
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/plain") {
		t.Fatalf("Content-Type = %q, want text/plain", ct)
	}
	raw, _ := io.ReadAll(resp.Body)
	body := string(raw)
	for _, want := range []string{
		`resttomcp_calls_total{tool="ping",agent="default",outcome="ok",status="200",cached="false"} 1`,
		`resttomcp_call_duration_seconds_count{tool="ping"} 1`,
		`resttomcp_retries_total{tool="ping",status="429"} 1`,
		`resttomcp_auth_rejected_total{path="/metrics"} 3`,
		`resttomcp_tool_denied_total{tool="secret_tool",agent="default"} 1`,
		`resttomcp_cache_entries{tool="ping"} 1`,
		`resttomcp_config_version 42`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing metric line %q in:\n%s", want, body)
		}
	}
}

func TestMetricsConfigValidation(t *testing.T) {
	p := filepath.Join(t.TempDir(), "c.yaml")
	os.WriteFile(p, []byte("version: 1\nserver:\n  metrics_token: { client_header: X-M }\ntools:\n  - name: g\n    description: d\n    request: { method: GET, url: 'https://a.example/x' }\n"), 0o644)
	if _, err := LoadConfig(p); err == nil {
		t.Error("expected client_header to be rejected for server.metrics_token")
	}

	t.Setenv("EMPTY_METRICS_TOK", "")
	p2 := filepath.Join(t.TempDir(), "c2.yaml")
	os.WriteFile(p2, []byte("version: 1\nserver:\n  metrics_token: { env: EMPTY_METRICS_TOK }\ntools:\n  - name: g\n    description: d\n    request: { method: GET, url: 'https://a.example/x' }\n"), 0o644)
	c, err := LoadConfig(p2)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewRuntime(c); err == nil {
		t.Error("expected empty metrics_token env var to fail NewRuntime")
	}
}

func TestLiveReloadPreservesMetrics(t *testing.T) {
	keyStr := mustKeyStr(t)
	key, _ := parseKey(keyStr)
	t.Setenv("METRICS_TOK", "m-tok")
	var blob atomic.Pointer[[]byte]
	cfgYAML := func(name string) []byte {
		return []byte("version: 1\nserver:\n  metrics_token: { env: METRICS_TOK }\ntools:\n  - name: " + name + "\n    description: d\n    profiles: [default]\n    request: { method: GET, url: 'https://example.com/x' }\n")
	}
	publish := func(name string, v uint64) {
		b, err := Encrypt(key, cfgYAML(name), v)
		if err != nil {
			t.Fatal(err)
		}
		blob.Store(&b)
	}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.Write(*blob.Load()) }))
	defer up.Close()
	publish("first", 1)

	src, err := newEncSource(up.URL+"/tools.enc", func(k string) string { return map[string]string{envKey: keyStr}[k] })
	if err != nil {
		t.Fatal(err)
	}
	data, ver, err := src.Fetch()
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := ParseConfig(data, src.spec)
	if err != nil {
		t.Fatal(err)
	}
	rt, err := NewRuntime(cfg)
	if err != nil {
		t.Fatal(err)
	}
	live := NewLive(rt, src, ver)
	rt.Metrics.RecordCall("first", "default", Result{Outcome: "ok", Status: 200}, 10*time.Millisecond)

	publish("second", 2)
	live.Reload()

	got := string(live.rt.Load().Metrics.render(live.rt.Load()))
	if !strings.Contains(got, `resttomcp_calls_total{tool="first",agent="default",outcome="ok",status="200",cached="false"} 1`) {
		t.Fatalf("expected counter to persist across reload, got:\n%s", got)
	}
	if !strings.Contains(got, "resttomcp_config_version 2") {
		t.Fatalf("expected config_version 2 after reload, got:\n%s", got)
	}
}
