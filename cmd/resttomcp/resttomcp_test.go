package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const testCfg = `
version: 1
secrets:
  K: { env: TEST_KEY }
tools:
  - name: weather
    description: w
    requests_per_minute: 2
    params:
      town: { type: string, required: true, pattern: "^[A-Za-z ]{1,20}$" }
      n: { type: integer, min: 1, max: 5, default: 3 }
    request:
      method: GET
      url: UPSTREAM/w/{{ params.town }}
      query: { k: "{{ secrets.K }}", n: "{{ params.n }}" }
    response: { pick: current }
`

func setup(t *testing.T) (*Runtime, *Tool) {
	t.Helper()
	t.Setenv("TEST_KEY", "sekret")
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"current": map[string]any{"path": r.URL.String()}})
	}))
	t.Cleanup(up.Close)
	p := filepath.Join(t.TempDir(), "c.yaml")
	os.WriteFile(p, []byte(strings.Replace(testCfg, "UPSTREAM", up.URL, 1)), 0o644)
	c, err := LoadConfig(p)
	if err != nil {
		t.Fatal(err)
	}
	rt, err := NewRuntime(c)
	if err != nil {
		t.Fatal(err)
	}
	return rt, rt.Tools["weather"]
}

func call(rt *Runtime, tl *Tool, args string) Result {
	return rt.Call(context.Background(), tl, json.RawMessage(args), nil)
}

func TestCallAndMasking(t *testing.T) {
	rt, tl := setup(t)
	r := call(rt, tl, `{"town":"Leeds"}`)
	if r.IsError || !strings.Contains(r.Text, "/w/Leeds?k=***") {
		t.Fatalf("unexpected: %+v", r)
	}
	if strings.Contains(r.Text, "sekret") || strings.Contains(string(mustJSON(r.Structured)), "sekret") {
		t.Fatal("secret leaked")
	}
}

func mustJSON(v any) []byte { b, _ := json.Marshal(v); return b }

func TestValidation(t *testing.T) {
	rt, tl := setup(t)
	for _, a := range []string{`{}`, `{"town":"Le/eds"}`, `{"town":"Leeds","x":1}`, `{"town":"Leeds","n":9}`, `{"town":"Leeds","n":1.5}`, `{"town":5}`} {
		if r := call(rt, tl, a); !r.IsError {
			t.Errorf("%s should fail", a)
		}
	}
}

func TestRateLimit(t *testing.T) {
	rt, tl := setup(t)
	call(rt, tl, `{"town":"A"}`)
	call(rt, tl, `{"town":"A"}`)
	r := call(rt, tl, `{"town":"A"}`)
	if !r.IsError || !strings.Contains(r.Text, "rate limit reached") {
		t.Fatalf("expected rate limit, got %+v", r)
	}
}

func TestConfigRejects(t *testing.T) {
	for name, cfg := range map[string]string{
		"templated host":  strings.Replace(testCfg, "UPSTREAM/w", "http://{{ params.town }}/w", 1),
		"undefined param": strings.Replace(testCfg, "params.n }}", "params.zzz }}", 1),
		"bad pattern":     strings.Replace(testCfg, `"^[A-Za-z ]{1,20}$"`, `"("`, 1),
	} {
		p := filepath.Join(t.TempDir(), "c.yaml")
		os.WriteFile(p, []byte(cfg), 0o644)
		if _, err := LoadConfig(p); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}

func TestDefaultConfigIsValid(t *testing.T) {
	p := filepath.Join(t.TempDir(), "tools.yaml")
	if err := ensureConfig(p); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadConfig(p); err != nil {
		t.Fatal(err)
	}
}

func TestCheckAuth(t *testing.T) {
	for _, c := range []struct {
		listen             string
		tokens, unsafeNoAu bool
		wantErr            bool
	}{
		{"127.0.0.1:8080", false, false, false},
		{"0.0.0.0:8080", false, false, true},
		{"0.0.0.0:8080", true, false, false},
		{"0.0.0.0:8080", false, true, false},
	} {
		if err := checkAuth(c.listen, c.tokens, c.unsafeNoAu); (err != nil) != c.wantErr {
			t.Errorf("checkAuth(%q, tokens=%v, unsafe=%v) = %v, wantErr %v", c.listen, c.tokens, c.unsafeNoAu, err, c.wantErr)
		}
	}
}

func TestUnsafeNoAuthConflictsWithTokens(t *testing.T) {
	cfg := "version: 1\nserver:\n  unsafe_no_auth: true\n  bearer_token: { env: T }\ntools:\n  - name: a\n    description: a\n    request: { method: GET, url: 'https://x.test' }\n"
	p := filepath.Join(t.TempDir(), "c.yaml")
	os.WriteFile(p, []byte(cfg), 0o600)
	if _, err := LoadConfig(p); err == nil || !strings.Contains(err.Error(), "unsafe_no_auth") {
		t.Fatalf("want unsafe_no_auth conflict error, got %v", err)
	}
	os.WriteFile(p, []byte(strings.Replace(cfg, "  bearer_token: { env: T }\n", "", 1)), 0o600)
	c, err := LoadConfig(p)
	if err != nil || !c.Server.UnsafeNoAuth {
		t.Fatalf("want ok with flag set, got %v", err)
	}
}

func TestCheckRedirect(t *testing.T) {
	fn := checkRedirect("api.example.com", "https")
	for _, tc := range []struct {
		name    string
		nextURL string
		viaLen  int
		wantErr bool
	}{
		{"same host https", "https://api.example.com/v2", 1, false},
		{"https downgrade to http", "http://api.example.com/v2", 1, true},
		{"different host", "https://other.example.com/v2", 1, true},
		{"too many redirects", "https://api.example.com/v2", 6, true},
	} {
		req, err := http.NewRequest(http.MethodGet, tc.nextURL, nil)
		if err != nil {
			t.Fatal(err)
		}
		via := make([]*http.Request, tc.viaLen)
		got := fn(req, via)
		if tc.wantErr && got != http.ErrUseLastResponse {
			t.Errorf("%s: got %v, want http.ErrUseLastResponse", tc.name, got)
		}
		if !tc.wantErr && got != nil {
			t.Errorf("%s: got unexpected error %v", tc.name, got)
		}
	}

	upgrade := checkRedirect("api.example.com", "http")
	req, _ := http.NewRequest(http.MethodGet, "https://api.example.com/v2", nil)
	if err := upgrade(req, make([]*http.Request, 1)); err != nil {
		t.Errorf("http->https upgrade on same host: got %v, want nil", err)
	}
}

func TestMakeMaskerLongestFirst(t *testing.T) {
	mask := makeMasker(map[string]string{
		"SHORT": "abc",
		"LONG":  "abcdef",
		"EMPTY": "",
	})
	if got := mask("token=abcdef and abc"); got != "token=*** and ***" {
		t.Fatalf("got %q, want %q", got, "token=*** and ***")
	}
}

func TestClassifyContentType(t *testing.T) {
	for _, tc := range []struct {
		ct          string
		wantJSON    bool
		wantAllowed bool
	}{
		{"application/json", true, true},
		{"Application/JSON; charset=utf-8", true, true},
		{"application/vnd.api+json", true, true},
		{"TEXT/PLAIN; charset=utf-8", false, true},
		{"", false, true},
		{"application/octet-stream", false, false},
		{"image/png", false, false},
		{"invalid///header", false, false},
	} {
		gotJSON, gotAllowed := classifyContentType(tc.ct)
		if gotJSON != tc.wantJSON || gotAllowed != tc.wantAllowed {
			t.Errorf("classifyContentType(%q) = (json=%v, allowed=%v), want (json=%v, allowed=%v)",
				tc.ct, gotJSON, gotAllowed, tc.wantJSON, tc.wantAllowed)
		}
	}
}

func TestEscapePathSegment(t *testing.T) {
	if got := escapePathSegment(".."); got != "%2E%2E" {
		t.Fatalf(".. -> %q, want %%2E%%2E", got)
	}
	if got := escapePathSegment("."); got != "%2E" {
		t.Fatalf(". -> %q, want %%2E", got)
	}
	if got := escapePathSegment("report.pdf"); got != "report.pdf" {
		t.Fatalf("report.pdf -> %q, want report.pdf", got)
	}
	if got := escapePathSegment("a/b"); got != "a%2Fb" {
		t.Fatalf("a/b -> %q, want a%%2Fb", got)
	}

	tl := &Tool{Cfg: &ToolCfg{Request: RequestCfg{Method: "GET", URL: "https://api.example.com/users/{{ params.id }}"}}}
	req, err := tl.buildRequest(context.Background(), &Values{Params: map[string]any{"id": ".."}})
	if err != nil {
		t.Fatal(err)
	}
	if got := req.URL.EscapedPath(); got != "/users/%2E%2E" {
		t.Fatalf("EscapedPath() = %q, want /users/%%2E%%2E", got)
	}
}

func TestPickPreservesLargeInteger(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{"data":{"id":9007199254740993}}`))
	}))
	defer up.Close()
	cfg := "version: 1\ntools:\n  - name: item\n    description: d\n    request: { method: GET, url: '" + up.URL + "/item' }\n    response: { pick: data }\n"
	p := filepath.Join(t.TempDir(), "c.yaml")
	os.WriteFile(p, []byte(cfg), 0o644)
	c, err := LoadConfig(p)
	if err != nil {
		t.Fatal(err)
	}
	rt, err := NewRuntime(c)
	if err != nil {
		t.Fatal(err)
	}
	res := call(rt, rt.Tools["item"], `{}`)
	if res.IsError || res.Text != `{"id":9007199254740993}` {
		t.Fatalf("got %+v, want exact large integer", res)
	}
	if got, ok := res.Structured["id"].(json.Number); !ok || got.String() != "9007199254740993" {
		t.Fatalf("structured id = %#v (%T), want json.Number(9007199254740993)", res.Structured["id"], res.Structured["id"])
	}
}

func TestValidationConstraints(t *testing.T) {
	base := "version: 1\ntools:\n  - name: t\n    description: d\n"
	req := "    request: { method: GET, url: 'https://api.example.com/x' }\n"
	for name, cfg := range map[string]string{
		"bad secret name":       "version: 1\nsecrets:\n  api-key: { env: K }\ntools:\n  - name: t\n    description: d\n" + req,
		"bad param name":        base + "    params: { bad-name: { type: string } }\n" + req,
		"min_length > max":      base + "    params: { s: { type: string, min_length: 5, max_length: 2 } }\n" + req,
		"negative min_length":   base + "    params: { s: { type: string, min_length: -1 } }\n" + req,
		"min > max":             base + "    params: { n: { type: integer, min: 10, max: 2 } }\n" + req,
		"enum on integer":       base + "    params: { n: { type: integer, enum: [a] } }\n" + req,
		"min on string":         base + "    params: { s: { type: string, min: 1 } }\n" + req,
		"min_length on boolean": base + "    params: { b: { type: boolean, min_length: 1 } }\n" + req,
		"templated query host":  base + "    params: { h: { type: string } }\n    request: { method: GET, url: 'https://{{ params.h }}?a=1' }\n",
		"templated userinfo":    base + "    params: { u: { type: string } }\n    request: { method: GET, url: 'https://{{ params.u }}@api.example.com/x' }\n",
		"invalid url port":      base + "    request: { method: GET, url: 'https://api.example.com:bad/x' }\n",
	} {
		p := filepath.Join(t.TempDir(), "c.yaml")
		os.WriteFile(p, []byte(cfg), 0o644)
		if _, err := LoadConfig(p); err == nil {
			t.Errorf("%s: expected error", name)
		}
	}
}
