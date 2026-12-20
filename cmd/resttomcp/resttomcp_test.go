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
