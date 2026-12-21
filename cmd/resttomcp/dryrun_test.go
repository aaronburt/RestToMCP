package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestDryRunShowsRequestWithoutSendingOrLeakingSecrets(t *testing.T) {
	var hits atomic.Int32
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
	}))
	defer up.Close()
	rt, _ := setup(t)
	rt.Tools["weather"].Cfg.Request.URL = up.URL + "/w/{{ params.town }}"

	var out bytes.Buffer
	if err := dryRun(&out, rt, "weather", `{"town":"New York"}`); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	for _, want := range []string{"GET " + up.URL + "/w/New%20York?", "k={{ secrets.K }}", "n=3", "nothing was sent"} {
		if !strings.Contains(got, want) {
			t.Errorf("output missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "sekret") {
		t.Errorf("secret value leaked:\n%s", got)
	}
	if hits.Load() != 0 {
		t.Errorf("dry run sent %d request(s)", hits.Load())
	}
}

func TestDryRunErrors(t *testing.T) {
	rt, _ := setup(t)
	var out bytes.Buffer
	if err := dryRun(&out, rt, "nope", ""); err == nil || !strings.Contains(err.Error(), "weather") {
		t.Errorf("unknown tool: got %v, want an error listing the tools", err)
	}
	if err := dryRun(&out, rt, "weather", `{}`); err == nil || !strings.Contains(err.Error(), "town") {
		t.Errorf("missing required arg: got %v", err)
	}
	if err := dryRun(&out, rt, "weather", `{"town":"Leeds!"}`); err == nil {
		t.Error("pattern violation should be rejected")
	}
	if err := dryRun(&out, rt, "weather", `[1]`); err == nil {
		t.Error("non-object args should be rejected")
	}
}

func TestDryRunBodyAndHeaders(t *testing.T) {
	t.Setenv("TOK", "tok-value")
	cfg, err := ParseConfig([]byte(`
version: 1
secrets:
  S:
    env: TOK
tools:
  - name: post
    description: p
    profiles:
      - default
    params:
      msg:
        type: string
        required: true
    request:
      method: POST
      url: https://api.example.com/p
      headers:
        Authorization: "Bearer {{ secrets.S }}"
      body:
        text: "{{ params.msg }}"
`), "t.yaml")
	if err != nil {
		t.Fatal(err)
	}
	rt, err := NewRuntime(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := dryRun(&out, rt, "post", `{"msg":"hi"}`); err != nil {
		t.Fatal(err)
	}
	got := out.String()
	for _, want := range []string{"POST https://api.example.com/p", "Authorization: Bearer {{ secrets.S }}", `"text": "hi"`, "Content-Type: application/json"} {
		if !strings.Contains(got, want) {
			t.Errorf("output missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "tok-value") {
		t.Errorf("secret value leaked:\n%s", got)
	}
}
