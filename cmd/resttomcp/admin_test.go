package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

const adminTestConfig = `
version: 1
server:
  bearer_token: { env: MCP_TOK }
  admin_token: { env: ADMIN_TOK }
  metrics_token: { env: METRICS_TOK }
  agents:
    reader:
      env: READER_TOK
      profile: readers
      requests_per_minute: 7
secrets:
  API_KEY: { env: UPSTREAM_KEY }
tools:
  - name: ping
    description: Ping the upstream.
    profiles:
      - default
      - readers
    requests_per_minute: 4
    params:
      who: { type: string, required: true }
    request:
      method: GET
      url: https://api.example.test/ping
      query: { who: "{{ params.who }}" }
      headers: { X-Api-Key: "{{ secrets.API_KEY }}" }
  - name: hidden_tool
    description: No profiles.
    request: { method: GET, url: 'https://api.example.test/hidden' }
`

func adminRuntime(t *testing.T, extra string) *Runtime {
	t.Helper()
	t.Setenv("MCP_TOK", "mcp-tok-value")
	t.Setenv("ADMIN_TOK", "admin-tok-value")
	t.Setenv("METRICS_TOK", "metrics-tok-value")
	t.Setenv("READER_TOK", "reader-tok-value")
	t.Setenv("UPSTREAM_KEY", "upstream-key-value")
	return loadRuntimeFromYAML(t, strings.Replace(adminTestConfig, "  admin_token: { env: ADMIN_TOK }\n", "  admin_token: { env: ADMIN_TOK }\n"+extra, 1))
}

func adminGet(t *testing.T, base, path string, set func(*http.Request)) (*http.Response, string) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodGet, base+path, nil)
	if set != nil {
		set(req)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp, string(b)
}

func TestAdminOffByDefault(t *testing.T) {
	rt := loadRuntimeFromYAML(t, "version: 1\ntools:\n  - name: g\n    description: d\n    request: { method: GET, url: 'https://a.example/x' }\n")
	srv := httptest.NewServer(rt.Handler())
	defer srv.Close()
	for _, p := range []string{"/admin", "/admin/api/state"} {
		if resp, _ := adminGet(t, srv.URL, p, nil); resp.StatusCode != http.StatusNotFound {
			t.Fatalf("GET %s = %d, want 404 when admin_token is unset", p, resp.StatusCode)
		}
	}
}

func TestAdminAuth(t *testing.T) {
	rt := adminRuntime(t, "")
	srv := httptest.NewServer(rt.Handler())
	defer srv.Close()
	for _, p := range []string{"/admin", "/admin/api/state"} {
		bad := map[string]func(*http.Request){
			"none":          nil,
			"wrong bearer":  func(r *http.Request) { r.Header.Set("Authorization", "Bearer nope") },
			"mcp token":     func(r *http.Request) { r.Header.Set("Authorization", "Bearer mcp-tok-value") },
			"agent token":   func(r *http.Request) { r.Header.Set("Authorization", "Bearer reader-tok-value") },
			"metrics token": func(r *http.Request) { r.Header.Set("Authorization", "Bearer metrics-tok-value") },
			"wrong basic":   func(r *http.Request) { r.SetBasicAuth("admin", "nope") },
			"mcp as basic":  func(r *http.Request) { r.SetBasicAuth("admin", "mcp-tok-value") },
		}
		for name, set := range bad {
			resp, _ := adminGet(t, srv.URL, p, set)
			if resp.StatusCode != http.StatusUnauthorized {
				t.Fatalf("GET %s with %s = %d, want 401", p, name, resp.StatusCode)
			}
			if !strings.HasPrefix(resp.Header.Get("WWW-Authenticate"), "Basic") {
				t.Fatalf("GET %s with %s: no Basic challenge, browsers would not prompt", p, name)
			}
		}
		good := map[string]func(*http.Request){
			"bearer": func(r *http.Request) { r.Header.Set("Authorization", "Bearer admin-tok-value") },
			"basic":  func(r *http.Request) { r.SetBasicAuth("anyone", "admin-tok-value") },
		}
		for name, set := range good {
			if resp, _ := adminGet(t, srv.URL, p, set); resp.StatusCode != http.StatusOK {
				t.Fatalf("GET %s with %s = %d, want 200", p, name, resp.StatusCode)
			}
		}
	}
	// The admin token must not open the MCP endpoint or /metrics.
	for _, p := range []string{"/mcp", "/metrics"} {
		resp, _ := adminGet(t, srv.URL, p, func(r *http.Request) { r.Header.Set("Authorization", "Bearer admin-tok-value") })
		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("admin token on %s = %d, want 401", p, resp.StatusCode)
		}
	}
}

// The admin page must stay read-only: no method other than GET and HEAD gets
// an answer, even with a valid token.
func TestAdminIsReadOnly(t *testing.T) {
	rt := adminRuntime(t, "")
	srv := httptest.NewServer(rt.Handler())
	defer srv.Close()
	for _, p := range []string{"/admin", "/admin/api/state"} {
		for _, m := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete, http.MethodOptions} {
			req, _ := http.NewRequest(m, srv.URL+p, strings.NewReader(`{"tools":[]}`))
			req.Header.Set("Authorization", "Bearer admin-tok-value")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			resp.Body.Close()
			if resp.StatusCode != http.StatusMethodNotAllowed || resp.Header.Get("Allow") != "GET, HEAD" {
				t.Fatalf("%s %s = %d (Allow %q), want 405 with Allow: GET, HEAD", m, p, resp.StatusCode, resp.Header.Get("Allow"))
			}
		}
	}
	// And no other route exists under /admin.
	if resp, _ := adminGet(t, srv.URL, "/admin/config", func(r *http.Request) { r.Header.Set("Authorization", "Bearer admin-tok-value") }); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("GET /admin/config = %d, want 404", resp.StatusCode)
	}
}

func TestAdminPageHeaders(t *testing.T) {
	rt := adminRuntime(t, "")
	srv := httptest.NewServer(rt.Handler())
	defer srv.Close()
	resp, body := adminGet(t, srv.URL, "/admin", func(r *http.Request) { r.SetBasicAuth("a", "admin-tok-value") })
	if strings.Contains(body, "{{nonce}}") {
		t.Fatal("nonce placeholder left in the page")
	}
	csp := resp.Header.Get("Content-Security-Policy")
	i := strings.Index(csp, "'nonce-")
	if i < 0 || !strings.Contains(body, `nonce="`+csp[i+len("'nonce-"):strings.Index(csp[i:], "'; ")+i]+`"`) {
		t.Fatalf("CSP %q does not carry the nonce used in the page", csp)
	}
	for _, want := range []string{"default-src 'none'", "frame-ancestors 'none'", "connect-src 'self'"} {
		if !strings.Contains(csp, want) {
			t.Fatalf("CSP %q missing %q", csp, want)
		}
	}
	if resp.Header.Get("Cache-Control") != "no-store" || resp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatal("missing no-store / nosniff headers")
	}
	if strings.Contains(body, "innerHTML") {
		t.Fatal("page must build the DOM with textContent only, never innerHTML")
	}
	_, other := adminGet(t, srv.URL, "/admin", func(r *http.Request) { r.SetBasicAuth("a", "admin-tok-value") })
	if body == other {
		t.Fatal("nonce must differ per response")
	}
}

func TestAdminStateHasNoSecrets(t *testing.T) {
	rt := adminRuntime(t, "")
	// A secret pasted straight into a config value must be masked too.
	rt.Tools["ping"].Cfg.Description = "uses upstream-key-value directly"
	rt.Metrics.RecordCall("ping", "reader", Result{Outcome: "ok", Status: 200}, 10*time.Millisecond)
	rt.Metrics.RecordDenied("ping", "reader")
	srv := httptest.NewServer(rt.Handler())
	defer srv.Close()
	resp, body := adminGet(t, srv.URL, "/admin/api/state", func(r *http.Request) { r.Header.Set("Authorization", "Bearer admin-tok-value") })
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("state = %d", resp.StatusCode)
	}
	for _, secret := range []string{"mcp-tok-value", "admin-tok-value", "metrics-tok-value", "reader-tok-value", "upstream-key-value"} {
		if strings.Contains(body, secret) {
			t.Fatalf("state leaks %q: %s", secret, body)
		}
	}
	var st adminState
	if err := json.Unmarshal([]byte(body), &st); err != nil {
		t.Fatal(err)
	}
	if len(st.Tools) != 2 || st.Tools[0].Name != "hidden_tool" || !st.Tools[0].Hidden {
		t.Fatalf("tools = %+v, want hidden_tool flagged hidden", st.Tools)
	}
	ping := st.Tools[1]
	if ping.PerMinute == nil || ping.PerMinute.Limit != 4 || ping.PerHour != nil {
		t.Fatalf("limits = %+v / %+v, want a 4/min limit and no hourly limit", ping.PerMinute, ping.PerHour)
	}
	if got := strings.Join(ping.HeaderNames, ","); got != "X-Api-Key" {
		t.Fatalf("header names = %q", got)
	}
	if ping.Calls["ok"] != 1 || ping.Denied != 1 {
		t.Fatalf("calls %v denied %d, want one ok and one denied", ping.Calls, ping.Denied)
	}
	readers := map[string][]string{}
	for _, p := range st.Profiles {
		readers[p.Name] = p.Callers
	}
	if strings.Join(readers["readers"], ",") != "reader" || strings.Join(readers["default"], ",") != "default" {
		t.Fatalf("profile callers = %v", readers)
	}
}

func TestAdminLimitUsageDoesNotConsumeBudget(t *testing.T) {
	rt := adminRuntime(t, "")
	l := rt.Tools["ping"].minute
	for i := 0; i < 5; i++ {
		if got := limitState(l); got.Used != 0 || got.Limit != 4 {
			t.Fatalf("read %d: %+v, want 0 used of 4 and unchanged by reading", i, got)
		}
	}
	l.Allow()
	l.Allow()
	if got := limitState(l); got.Used != 2 {
		t.Fatalf("used = %d, want 2", got.Used)
	}
}

func TestAdminRecentRingAndArgs(t *testing.T) {
	rt := adminRuntime(t, "")
	for i := 0; i < maxRecentCalls+5; i++ {
		rt.recordRecent(Caller{Agent: "a", Profile: "default"}, fmt.Sprintf("t%d", i), []byte(`{"q":"x"}`), rt.staticSecrets, Result{Outcome: "ok", Status: 200}, time.Millisecond)
	}
	got := rt.Metrics.recentNewestFirst()
	if len(got) != maxRecentCalls || got[0].Tool != fmt.Sprintf("t%d", maxRecentCalls+4) || got[len(got)-1].Tool != "t5" {
		t.Fatalf("ring holds %d calls, newest %q, oldest %q", len(got), got[0].Tool, got[len(got)-1].Tool)
	}
	if got[0].Args != "" {
		t.Fatalf("args recorded %q although admin_show_args is off", got[0].Args)
	}

	rt = adminRuntime(t, "  admin_show_args: true\n")
	rt.recordRecent(Caller{Agent: "a", Profile: "default"}, "ping", []byte(`{ "who": "upstream-key-value" }`), rt.staticSecrets,
		Result{Outcome: "upstream_error", Status: 500, IsError: true, Text: "boom upstream-key-value"}, time.Millisecond)
	c := rt.Metrics.recentNewestFirst()[0]
	if c.Args != `{"who":"***"}` || c.Error != "boom ***" {
		t.Fatalf("args %q error %q, want secrets masked", c.Args, c.Error)
	}
}

func TestAdminConfigValidation(t *testing.T) {
	t.Setenv("ADMIN_TOK", "same")
	t.Setenv("MCP_TOK", "same")
	if _, err := NewRuntime(mustParse(t, "version: 1\nserver:\n  bearer_token: { env: MCP_TOK }\n  admin_token: { env: ADMIN_TOK }\n")); err == nil || !strings.Contains(err.Error(), "same token") {
		t.Fatalf("admin token equal to the bearer token: err = %v, want a same-token error", err)
	}
	t.Setenv("METRICS_TOK", "same")
	if _, err := NewRuntime(mustParse(t, "version: 1\nserver:\n  metrics_token: { env: METRICS_TOK }\n  admin_token: { env: ADMIN_TOK }\n")); err == nil || !strings.Contains(err.Error(), "same token") {
		t.Fatalf("admin token equal to the metrics token: err = %v, want a same-token error", err)
	}
	if _, err := ParseConfig([]byte("version: 1\nserver:\n  admin_show_args: true\n"+oneTool), "t"); err == nil || !strings.Contains(err.Error(), "admin_token") {
		t.Fatalf("admin_show_args without a token: err = %v", err)
	}
	if _, err := ParseConfig([]byte("version: 1\nserver:\n  admin_token: { client_header: X }\n"+oneTool), "t"); err == nil {
		t.Fatal("admin_token from a client header must be rejected")
	}
}

const oneTool = "tools:\n  - name: g\n    description: d\n    request: { method: GET, url: 'https://a.example/x' }\n"

func mustParse(t *testing.T, y string) *Config {
	t.Helper()
	c, err := ParseConfig([]byte(y+oneTool), "t")
	if err != nil {
		t.Fatal(err)
	}
	return c
}
