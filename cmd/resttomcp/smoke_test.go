package main

// Smoke test for a built binary. It starts the real resttomcp executable
// against a local fake upstream and speaks raw MCP JSON-RPC over HTTP to it,
// for both the 2026-07-28 protocol and a legacy one. It is skipped unless
// SMOKE_BINARY points at the binary, so a plain `go test` never runs it:
//
//	go build -o /tmp/resttomcp ./cmd/resttomcp
//	SMOKE_BINARY=/tmp/resttomcp go test -run TestSmoke ./cmd/resttomcp

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	smokeToken       = "smoke-test-token"  // legacy bearer_token, profile "default"
	smokeAdminToken  = "smoke-admin-token" // agent "admin", profile "full"
	smokeUpstreamKey = "smoke-upstream-secret"
	smokeNewVersion  = "2026-07-28"
	smokeOldVersion  = "2025-06-18"
)

const smokeConfig = `
version: 1
server:
  name: resttomcp
  bearer_token: { env: SMOKE_MCP_TOKEN }
  agents:
    admin:
      env: SMOKE_ADMIN_TOKEN
      profile: full
secrets:
  API_KEY: { env: SMOKE_UPSTREAM_KEY }
tools:
  - name: get_order
    description: Find an order by status.
    profiles:
      - default
      - full
    params:
      status: { type: string, required: true, enum: [open, shipped] }
    request:
      method: GET
      url: @UPSTREAM@/orders
      query: { status: "{{ params.status }}" }
      headers: { X-Api-Key: "{{ secrets.API_KEY }}" }
  - name: delete_order
    description: Delete an order. Only the full profile may use it.
    profiles:
      - full
    request:
      method: DELETE
      url: @UPSTREAM@/orders/1
  - name: unassigned
    description: Lists no profiles, so no agent can see it.
    request:
      method: GET
      url: @UPSTREAM@/unassigned
`

type smokeServer struct {
	url string

	mu       sync.Mutex
	upstream []*http.Request // requests the fake upstream received
}

func startSmokeServer(t *testing.T) *smokeServer {
	t.Helper()
	bin := os.Getenv("SMOKE_BINARY")
	if bin == "" {
		t.Skip("SMOKE_BINARY not set")
	}
	s := &smokeServer{}
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		s.mu.Lock()
		s.upstream = append(s.upstream, r)
		s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"id":"order-1","status":%q}`, r.URL.Query().Get("status"))
	}))
	t.Cleanup(up.Close)

	cfg := filepath.Join(t.TempDir(), "tools.yaml")
	if err := os.WriteFile(cfg, []byte(strings.ReplaceAll(smokeConfig, "@UPSTREAM@", up.URL)), 0o600); err != nil {
		t.Fatal(err)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()

	var out bytes.Buffer
	cmd := exec.Command(bin, "serve", "--config", cfg, "--listen", addr)
	cmd.Env = append(os.Environ(), "SMOKE_MCP_TOKEN="+smokeToken, "SMOKE_ADMIN_TOKEN="+smokeAdminToken, "SMOKE_UPSTREAM_KEY="+smokeUpstreamKey)
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cmd.Process.Kill()
		cmd.Wait()
		if t.Failed() {
			t.Logf("server output:\n%s", out.String())
		}
	})

	s.url = "http://" + addr
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		if resp, err := http.Get(s.url + "/healthz"); err == nil {
			resp.Body.Close()
			return s
		}
		if time.Now().After(deadline) {
			t.Fatalf("server did not start:\n%s", out.String())
		}
	}
}

// rpc posts one JSON-RPC request to /mcp and returns the HTTP status and the
// decoded response. A nil token sends no Authorization header.
func (s *smokeServer) rpc(t *testing.T, version, token, method string, params map[string]any) (int, map[string]any) {
	t.Helper()
	if params == nil {
		params = map[string]any{}
	}
	h := http.Header{
		"Content-Type":         {"application/json"},
		"Accept":               {"application/json, text/event-stream"},
		"Mcp-Protocol-Version": {version},
	}
	if token != "" {
		h.Set("Authorization", "Bearer "+token)
	}
	if version == smokeNewVersion {
		// 2026-07-28 has no initialize: every request carries its own _meta.
		params["_meta"] = map[string]any{
			"io.modelcontextprotocol/protocolVersion":    version,
			"io.modelcontextprotocol/clientInfo":         map[string]any{"name": "smoke", "version": "1"},
			"io.modelcontextprotocol/clientCapabilities": map[string]any{},
		}
		h.Set("Mcp-Method", method)
		if name, ok := params["name"].(string); ok && method == "tools/call" {
			h.Set("Mcp-Name", name)
		}
	}
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	req, _ := http.NewRequest("POST", s.url+"/mcp", bytes.NewReader(body))
	req.Header = h
	resp, err := (&http.Client{Timeout: 10 * time.Second}).Do(req)
	if err != nil {
		t.Fatalf("%s: %v", method, err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var out map[string]any
	if resp.StatusCode == http.StatusOK || resp.StatusCode == http.StatusBadRequest {
		if err := json.Unmarshal(raw, &out); err != nil {
			t.Fatalf("%s: response is not JSON (HTTP %d): %s", method, resp.StatusCode, raw)
		}
	}
	return resp.StatusCode, out
}

func smokeResult(t *testing.T, status int, resp map[string]any) map[string]any {
	t.Helper()
	res, ok := resp["result"].(map[string]any)
	if status != http.StatusOK || !ok {
		t.Fatalf("want a result, got HTTP %d: %v", status, resp)
	}
	return res
}

func smokeText(res map[string]any) string {
	c, _ := res["content"].([]any)
	if len(c) == 0 {
		return ""
	}
	m, _ := c[0].(map[string]any)
	s, _ := m["text"].(string)
	return s
}

func TestSmoke(t *testing.T) {
	s := startSmokeServer(t)

	t.Run("health", func(t *testing.T) {
		resp, err := http.Get(s.url + "/healthz")
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("healthz: %v %v", resp, err)
		}
		resp.Body.Close()
	})

	for _, version := range []string{smokeNewVersion, smokeOldVersion} {
		t.Run(version, func(t *testing.T) {
			callTool := func(token, name string, args map[string]any) (int, map[string]any) {
				return s.rpc(t, version, token, "tools/call", map[string]any{"name": name, "arguments": args})
			}

			t.Run("handshake", func(t *testing.T) {
				if version == smokeNewVersion {
					// 2026-07-28 has no initialize: clients call server/discover.
					st, resp := s.rpc(t, version, smokeToken, "server/discover", nil)
					res := smokeResult(t, st, resp)
					versions, _ := res["supportedVersions"].([]any)
					if !slicesHas(versions, smokeNewVersion) || !slicesHas(versions, smokeOldVersion) {
						t.Errorf("supportedVersions = %v, want both %s and %s", versions, smokeNewVersion, smokeOldVersion)
					}
					if res["resultType"] != "complete" {
						t.Errorf("resultType = %v, want complete", res["resultType"])
					}
					return
				}
				st, resp := s.rpc(t, version, smokeToken, "initialize", map[string]any{
					"protocolVersion": version,
					"capabilities":    map[string]any{},
					"clientInfo":      map[string]any{"name": "smoke", "version": "1"},
				})
				res := smokeResult(t, st, resp)
				if res["protocolVersion"] != version {
					t.Errorf("protocolVersion = %v, want %s", res["protocolVersion"], version)
				}
				info, _ := res["serverInfo"].(map[string]any)
				if info["name"] != "resttomcp" {
					t.Errorf("serverInfo = %v, want name resttomcp", info)
				}
			})

			t.Run("tools/list", func(t *testing.T) {
				st, resp := s.rpc(t, version, smokeToken, "tools/list", nil)
				tools, _ := smokeResult(t, st, resp)["tools"].([]any)
				if len(tools) != 1 {
					t.Fatalf("got %d tools, want 1: %v", len(tools), tools)
				}
				tool, _ := tools[0].(map[string]any)
				schema, _ := tool["inputSchema"].(map[string]any)
				props, _ := schema["properties"].(map[string]any)
				status, _ := props["status"].(map[string]any)
				if tool["name"] != "get_order" || !slicesHas(anySlice(schema["required"]), "status") ||
					fmt.Sprint(status["enum"]) != "[open shipped]" {
					t.Errorf("unexpected tool definition: %v", tool)
				}
			})

			t.Run("valid call", func(t *testing.T) {
				before := s.upstreamCount()
				st, resp := callTool(smokeToken, "get_order", map[string]any{"status": "open"})
				res := smokeResult(t, st, resp)
				if res["isError"] == true {
					t.Fatalf("unexpected tool error: %v", res)
				}
				text := smokeText(res)
				if !strings.Contains(text, "order-1") || !strings.Contains(text, "open") {
					t.Errorf("response does not carry the upstream body: %q", text)
				}
				if strings.Contains(text, smokeUpstreamKey) {
					t.Error("response leaked the upstream secret")
				}
				reqs := s.upstreamSince(before)
				if len(reqs) != 1 {
					t.Fatalf("upstream got %d requests, want 1", len(reqs))
				}
				if got := reqs[0].URL.Query().Get("status"); got != "open" {
					t.Errorf("upstream status = %q, want open", got)
				}
				if got := reqs[0].Header.Get("X-Api-Key"); got != smokeUpstreamKey {
					t.Errorf("upstream X-Api-Key = %q, want the configured secret", got)
				}
			})

			t.Run("bad arguments", func(t *testing.T) {
				before := s.upstreamCount()
				for name, args := range map[string]map[string]any{
					"not in enum":      {"status": "bogus"},
					"wrong type":       {"status": 5},
					"missing required": {},
				} {
					st, resp := callTool(smokeToken, "get_order", args)
					res := smokeResult(t, st, resp)
					if res["isError"] != true {
						t.Errorf("%s: isError = %v, want true (%v)", name, res["isError"], res)
					}
				}
				if n := len(s.upstreamSince(before)); n != 0 {
					t.Errorf("invalid calls reached the upstream %d time(s)", n)
				}
			})

			t.Run("unknown tool", func(t *testing.T) {
				_, resp := callTool(smokeToken, "nope", map[string]any{})
				e, _ := resp["error"].(map[string]any)
				if resp["result"] != nil || e["code"] != float64(-32602) {
					t.Errorf("want a -32602 error, got %v", resp)
				}
			})

			t.Run("profiles", func(t *testing.T) {
				names := func(token string) []string {
					st, resp := s.rpc(t, version, token, "tools/list", nil)
					var out []string
					for _, tl := range anySlice(smokeResult(t, st, resp)["tools"]) {
						m, _ := tl.(map[string]any)
						out = append(out, fmt.Sprint(m["name"]))
					}
					return out
				}
				if got := fmt.Sprint(names(smokeToken)); got != "[get_order]" {
					t.Errorf("default profile sees %s, want [get_order]", got)
				}
				if got := fmt.Sprint(names(smokeAdminToken)); got != "[get_order delete_order]" && got != "[delete_order get_order]" {
					t.Errorf("full profile sees %s, want get_order and delete_order (not unassigned)", got)
				}

				// Hidden tools fail exactly like a tool that does not exist, and never reach the upstream.
				before := s.upstreamCount()
				_, missing := callTool(smokeToken, "nope", map[string]any{})
				for _, hidden := range []string{"delete_order", "unassigned"} {
					for _, token := range []string{smokeToken, smokeAdminToken} {
						if token == smokeAdminToken && hidden == "delete_order" {
							continue // the full profile may call this one
						}
						_, resp := callTool(token, hidden, map[string]any{})
						want, _ := json.Marshal(missing["error"])
						got, _ := json.Marshal(resp["error"])
						if resp["result"] != nil || strings.ReplaceAll(string(got), hidden, "nope") != string(want) {
							t.Errorf("%s as %s: got %s, want the unknown-tool error %s", hidden, token, got, want)
						}
					}
				}
				if n := len(s.upstreamSince(before)); n != 0 {
					t.Errorf("hidden tools reached the upstream %d time(s)", n)
				}
				st, resp := callTool(smokeAdminToken, "delete_order", map[string]any{})
				if res := smokeResult(t, st, resp); res["isError"] == true {
					t.Errorf("full profile could not call delete_order: %v", res)
				}
			})

			t.Run("auth", func(t *testing.T) {
				for name, token := range map[string]string{"no token": "", "wrong token": "not-the-token"} {
					if st, _ := s.rpc(t, version, token, "tools/list", nil); st != http.StatusUnauthorized {
						t.Errorf("%s: HTTP %d, want 401", name, st)
					}
				}
			})
		})
	}
}

func (s *smokeServer) upstreamCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.upstream)
}

func (s *smokeServer) upstreamSince(n int) []*http.Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]*http.Request(nil), s.upstream[n:]...)
}

func anySlice(v any) []any { s, _ := v.([]any); return s }

func slicesHas(list []any, want string) bool {
	for _, v := range list {
		if v == want {
			return true
		}
	}
	return false
}
