package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const logCfg = `
version: 1
server:
  agents:
    alice: { env: TOKEN_ALICE, profile: staff }
    bob:   { env: TOKEN_BOB }
secrets:
  K: { env: TEST_KEY }
tools:
  - name: weather
    description: w
    profiles: [default, staff]
    requests_per_minute: 3
    params:
      town: { type: string, required: true }
    request:
      method: GET
      url: UPSTREAM/w/{{ params.town }}
      query: { k: "{{ secrets.K }}" }
`

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) lines() []map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []map[string]any
	for _, l := range strings.Split(strings.TrimSpace(s.b.String()), "\n") {
		if l == "" {
			continue
		}
		m := map[string]any{}
		if err := json.Unmarshal([]byte(l), &m); err != nil {
			panic(l)
		}
		out = append(out, m)
	}
	return out
}

func logSetup(t *testing.T) (*httptest.Server, *syncBuf) {
	t.Helper()
	t.Setenv("TEST_KEY", "sekret")
	t.Setenv("TOKEN_ALICE", "tok-alice")
	t.Setenv("TOKEN_BOB", "tok-bob")
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.Contains(r.URL.Path, "Nowhere") {
			w.WriteHeader(404)
		}
		w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(up.Close)
	p := filepath.Join(t.TempDir(), "c.yaml")
	os.WriteFile(p, []byte(strings.Replace(logCfg, "UPSTREAM", up.URL, 1)), 0o644)
	c, err := LoadConfig(p)
	if err != nil {
		t.Fatal(err)
	}
	rt, err := NewRuntime(c)
	if err != nil {
		t.Fatal(err)
	}
	buf := &syncBuf{}
	rt.Log, err = NewRequestLog(buf, func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(rt.Handler())
	t.Cleanup(srv.Close)
	return srv, buf
}

type bearer struct{ token string }

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return http.DefaultTransport.RoundTrip(r)
}

func callTool(t *testing.T, url, token, args string) {
	t.Helper()
	ctx := context.Background()
	c := mcp.NewClient(&mcp.Implementation{Name: "test-client", Version: "9.9"}, nil)
	sess, err := c.Connect(ctx, &mcp.StreamableClientTransport{
		Endpoint:             url + "/mcp",
		HTTPClient:           &http.Client{Transport: bearer{token}},
		DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	var a map[string]any
	json.Unmarshal([]byte(args), &a)
	if _, err := sess.CallTool(ctx, &mcp.CallToolParams{Name: "weather", Arguments: a}); err != nil {
		t.Fatal(err)
	}
}

func TestRequestLogEndToEnd(t *testing.T) {
	srv, buf := logSetup(t)
	callTool(t, srv.URL, "tok-alice", `{"town":"Leeds"}`)
	callTool(t, srv.URL, "tok-bob", `{"town":"Nowhere"}`)
	callTool(t, srv.URL, "tok-bob", `{"town":"sekret"}`)
	callTool(t, srv.URL, "tok-bob", `{"nope":1}`)
	callTool(t, srv.URL, "tok-bob", `{"town":"A"}`)

	req, _ := http.NewRequest("POST", srv.URL+"/mcp", strings.NewReader("{}"))
	req.Header.Set("Authorization", "Bearer wrong-token")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatalf("want 401, got %d", resp.StatusCode)
	}

	lines := buf.lines()
	if len(lines) != 6 {
		t.Fatalf("want 6 log lines, got %d: %v", len(lines), lines)
	}
	want := []struct {
		msg, agent, outcome string
		status              float64
	}{
		{"tool_call", "alice", "ok", 200},
		{"tool_call", "bob", "upstream_error", 404},
		{"tool_call", "bob", "ok", 200},
		{"tool_call", "bob", "rejected", 0},
		{"tool_call", "bob", "rate_limited", 0},
	}
	for i, w := range want {
		l := lines[i]
		if l["msg"] != w.msg || l["agent"] != w.agent || l["outcome"] != w.outcome || l["status"] != w.status || l["tool"] != "weather" {
			t.Errorf("line %d: %v", i, l)
		}
	}
	if args, _ := lines[0]["args"].(map[string]any); args["town"] != "Leeds" {
		t.Errorf("args not logged as nested JSON: %v", lines[0]["args"])
	}
	if lines[5]["msg"] != "auth_rejected" {
		t.Errorf("last line: %v", lines[5])
	}
	if lines[0]["profile"] != "staff" || lines[1]["profile"] != "default" {
		t.Errorf("profile not logged: %v %v", lines[0]["profile"], lines[1]["profile"])
	}
	t.Logf("client field: %v", lines[0]["client"])

	raw := string(mustJSON(lines))
	for _, secret := range []string{"sekret", "tok-alice", "tok-bob", "wrong-token"} {
		if strings.Contains(raw, secret) {
			t.Errorf("log leaked %q: %s", secret, raw)
		}
	}
}

func TestArgsOffAndTextFormat(t *testing.T) {
	env := map[string]string{"LOG_ARGS": "false", "LOG_FORMAT": "text"}
	var b bytes.Buffer
	rl, err := NewRequestLog(&b, func(k string) string { return env[k] })
	if err != nil {
		t.Fatal(err)
	}
	rl.ToolCall("a", "p", "", "weather", json.RawMessage(`{"town":"Leeds"}`), nil, Result{Outcome: "ok", Status: 200}, 0)
	out := b.String()
	if strings.Contains(out, "Leeds") || !strings.Contains(out, "agent=a") || !strings.Contains(out, "profile=p") || !strings.Contains(out, "outcome=ok") {
		t.Fatalf("unexpected: %s", out)
	}
}

func TestLogEnv(t *testing.T) {
	get := func(m map[string]string) func(string) string { return func(k string) string { return m[k] } }
	if rl, err := NewRequestLog(&bytes.Buffer{}, get(map[string]string{"LOG_REQUESTS": "false"})); rl != nil || err != nil {
		t.Errorf("LOG_REQUESTS=false should disable logging: %v %v", rl, err)
	}
	rl, _ := NewRequestLog(&bytes.Buffer{}, get(nil))
	if rl == nil {
		t.Error("logging should default to on")
	}
	for _, m := range []map[string]string{{"LOG_REQUESTS": "maybe"}, {"LOG_ARGS": "x"}, {"LOG_FORMAT": "xml"}} {
		if _, err := NewRequestLog(&bytes.Buffer{}, get(m)); err == nil {
			t.Errorf("%v should be rejected", m)
		}
	}
	var nilLog *RequestLog
	nilLog.ToolCall("", "", "", "", nil, nil, Result{}, 0)
}

func TestAgentConfigRejects(t *testing.T) {
	t.Setenv("TEST_KEY", "k")
	t.Setenv("TOKEN_ALICE", "same")
	t.Setenv("TOKEN_BOB", "same")
	p := filepath.Join(t.TempDir(), "c.yaml")
	os.WriteFile(p, []byte(strings.Replace(logCfg, "UPSTREAM", "http://x", 1)), 0o644)
	c, err := LoadConfig(p)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := NewRuntime(c); err == nil || !strings.Contains(err.Error(), "own") {
		t.Fatalf("duplicate tokens should be rejected, got %v", err)
	}
}

func TestScrubLongestFirst(t *testing.T) {
	if got := scrub("k=abcdef and abc", []string{"abc", "", "abcdef"}); got != "k=*** and ***" {
		t.Fatalf("scrub() = %q, want %q", got, "k=*** and ***")
	}
}
