package main

import (
	"context"
	"strings"
	"testing"
)

const hintsCfg = `
version: 1
server:
  bearer_token: { env: TOKEN_LEGACY }
tools:
  - { name: get_t,    description: d, profiles: [default], request: { method: GET,    url: UPSTREAM/a } }
  - { name: put_t,    description: d, profiles: [default], request: { method: PUT,    url: UPSTREAM/b } }
  - { name: delete_t, description: d, profiles: [default], request: { method: DELETE, url: UPSTREAM/c } }
  - { name: post_t,   description: d, profiles: [default], request: { method: POST,   url: UPSTREAM/d } }
  - { name: patch_t,  description: d, profiles: [default], request: { method: PATCH,  url: UPSTREAM/e } }
  - name: search_t
    description: d
    profiles: [default]
    hints: { read_only: true }
    request: { method: POST, url: UPSTREAM/f }
  - name: note_t
    description: d
    profiles: [default]
    hints: { destructive: false, idempotent: true, open_world: false }
    request: { method: POST, url: UPSTREAM/g }
  - name: odd_get
    description: d
    profiles: [default]
    hints: { read_only: false }
    request: { method: GET, url: UPSTREAM/h }
`

func TestToolHintsInList(t *testing.T) {
	_, srv := profileRuntime(t, hintsCfg)
	res, err := session(t, srv.URL, "tok-legacy").ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	type hint struct{ ro, destructive, idem, open bool }
	want := map[string]hint{
		"get_t":    {true, false, true, true},
		"put_t":    {false, true, true, true},
		"delete_t": {false, true, true, true},
		"post_t":   {false, true, false, true},
		"patch_t":  {false, true, false, true},
		"search_t": {true, false, false, true},
		"note_t":   {false, false, true, false},
		"odd_get":  {false, true, true, true},
	}
	if len(res.Tools) != len(want) {
		t.Fatalf("got %d tools, want %d", len(res.Tools), len(want))
	}
	for _, tl := range res.Tools {
		a := tl.Annotations
		if a == nil || a.DestructiveHint == nil || a.OpenWorldHint == nil {
			t.Errorf("%s: missing annotations: %+v", tl.Name, a)
			continue
		}
		got := hint{a.ReadOnlyHint, *a.DestructiveHint, a.IdempotentHint, *a.OpenWorldHint}
		if got != want[tl.Name] {
			t.Errorf("%s: hints = %+v, want %+v", tl.Name, got, want[tl.Name])
		}
	}
}

func TestToolHintsValidation(t *testing.T) {
	for name, tc := range map[string]struct{ hints, method, wantErr string }{
		"read_only on DELETE":       {"{ read_only: true }", "DELETE", "only allowed on GET and POST"},
		"read_only on PUT":          {"{ read_only: true }", "PUT", "only allowed on GET and POST"},
		"read_only and destructive": {"{ read_only: true, destructive: true }", "GET", "cannot both be true"},
		"read_only false on POST":   {"{ read_only: false }", "POST", ""},
		"unknown hint":              {"{ safe: true }", "GET", "safe"},
	} {
		t.Run(name, func(t *testing.T) {
			cfg := "version: 1\ntools:\n  - name: t\n    description: d\n    profiles: [default]\n    hints: " +
				tc.hints + "\n    request: { method: " + tc.method + ", url: https://api.example.com/x }\n"
			_, err := ParseConfig([]byte(cfg), "test.yaml")
			switch {
			case tc.wantErr == "" && err != nil:
				t.Fatalf("unexpected error: %v", err)
			case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
				t.Fatalf("error = %v, want it to contain %q", err, tc.wantErr)
			}
		})
	}
}
