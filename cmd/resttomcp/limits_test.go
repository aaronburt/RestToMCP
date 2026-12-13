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
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func loadCfg(t *testing.T, cfg string) (*Config, error) {
	t.Helper()
	p := filepath.Join(t.TempDir(), "c.yaml")
	os.WriteFile(p, []byte(cfg), 0o644)
	return LoadConfig(p)
}

func TestDeniedCallIsLoggedAndLooksUnknown(t *testing.T) {
	rt, srv := profileRuntime(t, profileCfg)
	buf := &syncBuf{}
	var err error
	if rt.Log, err = NewRequestLog(buf, func(string) string { return "" }); err != nil {
		t.Fatal(err)
	}
	sess := session(t, srv.URL, "tok-viewer") // profile readonly
	ctx := context.Background()
	_, errDenied := sess.CallTool(ctx, &mcp.CallToolParams{Name: "write_tool"})
	_, errUnknown := sess.CallTool(ctx, &mcp.CallToolParams{Name: "no_such_tool"})
	if errDenied == nil || errUnknown == nil {
		t.Fatal("both calls should fail")
	}
	lines := buf.lines()
	if len(lines) != 1 {
		t.Fatalf("want exactly one log line (the denied call, not the unknown one), got %v", lines)
	}
	l := lines[0]
	if l["msg"] != "tool_denied" || l["agent"] != "viewer" || l["profile"] != "readonly" || l["tool"] != "write_tool" {
		t.Errorf("unexpected denied log: %v", l)
	}
	// A permitted call is not logged as denied.
	if _, err := sess.CallTool(ctx, &mcp.CallToolParams{Name: "read_tool"}); err != nil {
		t.Fatal(err)
	}
	for _, l := range buf.lines() {
		if l["msg"] == "tool_denied" && l["tool"] == "read_tool" {
			t.Error("allowed call logged as denied")
		}
	}
}

const limitCfg = `
version: 1
server:
  agents:
    noisy:
      env: TOKEN_ADMIN
      requests_per_minute: 2
    calm:
      env: TOKEN_VIEWER
defaults:
  requests_per_minute: 3
tools:
  - name: t
    description: d
    profiles:
      - default
    request:
      method: GET
      url: UPSTREAM/t
`

func TestPerAgentRateLimit(t *testing.T) {
	rt, _ := profileRuntime(t, limitCfg)
	tool := rt.Tools["t"]
	as := func(agent string) Result {
		return rt.Call(WithCaller(context.Background(), Caller{Agent: agent, Profile: DefaultProfile}), tool, nil, nil)
	}
	for i := 0; i < 2; i++ {
		if r := as("noisy"); r.IsError {
			t.Fatalf("call %d: %v", i, r.Text)
		}
	}
	if r := as("noisy"); r.Outcome != "rate_limited" {
		t.Fatalf("third call from the limited agent: outcome %q, want rate_limited", r.Outcome)
	}
	// The throttled call used none of the tool's budget (3 a minute, 2 spent),
	// so another agent still gets the last one, and then the tool's own limit applies.
	if r := as("calm"); r.IsError {
		t.Fatalf("other agent was throttled: %v", r.Text)
	}
	if r := as("calm"); r.Outcome != "rate_limited" {
		t.Fatalf("tool limit should now apply, got %q", r.Outcome)
	}
}

func TestPerToolTimeoutAndSizeCap(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/slow" {
			time.Sleep(500 * time.Millisecond)
		}
		w.Header().Set("Content-Type", "text/plain")
		w.Write(bytes.Repeat([]byte("x"), 1000))
	}))
	t.Cleanup(up.Close)
	c, err := loadCfg(t, strings.ReplaceAll(`
version: 1
defaults:
  timeout: 10s
  max_response_bytes: 65536
tools:
  - name: slow
    description: d
    timeout: 50ms
    request: { method: GET, url: UPSTREAM/slow }
  - name: big
    description: d
    max_response_bytes: 100
    request: { method: GET, url: UPSTREAM/big }
  - name: normal
    description: d
    request: { method: GET, url: UPSTREAM/big }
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
	if r := call("slow"); !r.IsError || !strings.Contains(r.Text, "timed out") {
		t.Errorf("slow: %+v", r)
	}
	if r := call("big"); r.IsError || len(r.Text) > 200 || !strings.Contains(r.Text, "[response cut at 100 bytes]") {
		t.Errorf("big: %q", r.Text)
	}
	if r := call("normal"); r.IsError || len(r.Text) < 1000 || strings.Contains(r.Text, "cut") {
		t.Errorf("normal tool should use the default cap: %q", r.Text)
	}
}

func TestLimitConfigRejects(t *testing.T) {
	base := `
version: 1
server:
  agents:
    a:
      env: X
tools:
  - name: t
    description: d
    request: { method: GET, url: http://x/y }
`
	for name, tc := range map[string]struct{ from, to string }{
		"negative agent limit": {"      env: X\n", "      env: X\n      requests_per_hour: -1\n"},
		"zero tool timeout":    {"    description: d\n", "    description: d\n    timeout: 0s\n"},
		"negative tool size":   {"    description: d\n", "    description: d\n    max_response_bytes: -5\n"},
		"negative default":     {"version: 1\n", "version: 1\ndefaults:\n  timeout: -1s\n"},
	} {
		if _, err := loadCfg(t, strings.Replace(base, tc.from, tc.to, 1)); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}
