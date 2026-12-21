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

func runtimeFor(t *testing.T, cfg string, up http.HandlerFunc) *Runtime {
	t.Helper()
	srv := httptest.NewServer(up)
	t.Cleanup(srv.Close)
	p := filepath.Join(t.TempDir(), "c.yaml")
	if err := os.WriteFile(p, []byte(strings.ReplaceAll(cfg, "UPSTREAM", srv.URL)), 0o644); err != nil {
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

// A param placed in the query part of request.url must stay one value. Before
// the fix, "&" and "=" survived path escaping and let the caller add or
// override upstream query parameters (including ones the tool author fixed).
func TestParamCannotInjectQueryParamsViaURL(t *testing.T) {
	var got map[string][]string
	rt := runtimeFor(t, `
version: 1
tools:
  - name: search
    description: d
    profiles: [default]
    params:
      q: { type: string, required: true }
    request:
      method: GET
      url: UPSTREAM/search?scope=public&q={{ params.q }}
`, func(w http.ResponseWriter, r *http.Request) {
		got = r.URL.Query()
		w.Header().Set("Content-Type", "application/json")
		w.Write([]byte(`{}`))
	})
	r := rt.Call(context.Background(), rt.Tools["search"], json.RawMessage(`{"q":"x&scope=admin&extra=1"}`), nil)
	if r.IsError {
		t.Fatalf("unexpected error: %s", r.Text)
	}
	if v := got["q"]; len(v) != 1 || v[0] != "x&scope=admin&extra=1" {
		t.Errorf("q = %q, want the whole string as one value", v)
	}
	if v := got["scope"]; len(v) != 1 || v[0] != "public" {
		t.Errorf("scope = %q, want only the configured %q", v, "public")
	}
	if _, ok := got["extra"]; ok {
		t.Error("caller injected an extra query parameter")
	}
}

// A secret with characters that encoding/json escapes by default (<, > and &)
// must still be masked when the upstream echoes it back.
func TestMaskSecretWithHTMLCharacters(t *testing.T) {
	t.Setenv("HTML_SECRET", "ab<cd>&ef")
	rt := runtimeFor(t, `
version: 1
secrets:
  S: { env: HTML_SECRET }
tools:
  - name: echo
    description: d
    profiles: [default]
    request:
      method: GET
      url: UPSTREAM/echo
      headers: { X-Key: "{{ secrets.S }}" }
`, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(map[string]any{"seen": r.Header.Get("X-Key")})
	})
	r := rt.Call(context.Background(), rt.Tools["echo"], nil, nil)
	for _, leak := range []string{"ab<cd>&ef", `ab\u003ccd\u003e\u0026ef`} {
		if strings.Contains(r.Text, leak) || strings.Contains(string(mustJSON(r.Structured)), leak) {
			t.Fatalf("secret leaked as %q: %s", leak, r.Text)
		}
	}
	if !strings.Contains(r.Text, "***") {
		t.Fatalf("expected the secret to be masked, got %s", r.Text)
	}
}
