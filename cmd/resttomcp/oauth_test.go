package main

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/url"
	"os"
	"strings"
	"testing"
	"time"
)

const oauthCfg = `
version: 1
server:
  clients:
    connector:
      client_id: abc123
      client_secret:
        env: CLIENT_SECRET
      profile: readonly
tools:
  - name: open_tool
    description: d
    profiles:
      - readonly
    request:
      method: GET
      url: UPSTREAM/a
  - name: write_tool
    description: d
    profiles:
      - default
    request:
      method: POST
      url: UPSTREAM/b
`

func tokenReq(t *testing.T, base string, form url.Values, basicID, basicSecret string) (int, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest("POST", base+"/oauth/token", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if basicID != "" {
		req.SetBasicAuth(basicID, basicSecret)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func TestOAuthClientCredentials(t *testing.T) {
	t.Setenv("CLIENT_SECRET", "s3cret")
	rt, srv := profileRuntime(t, oauthCfg)
	grant := url.Values{"grant_type": {"client_credentials"}}

	if code, _ := tokenReq(t, srv.URL, grant, "abc123", "wrong"); code != 401 {
		t.Fatalf("wrong secret: got %d", code)
	}
	if code, body := tokenReq(t, srv.URL, url.Values{"grant_type": {"password"}}, "abc123", "s3cret"); code != 400 || body["error"] != "unsupported_grant_type" {
		t.Fatalf("bad grant: %d %v", code, body)
	}

	code, body := tokenReq(t, srv.URL, grant, "abc123", "s3cret")
	if code != 200 || body["token_type"] != "Bearer" {
		t.Fatalf("basic auth: %d %v", code, body)
	}
	tok := body["access_token"].(string)

	// Form-body credentials work too.
	code, _ = tokenReq(t, srv.URL, url.Values{"grant_type": {"client_credentials"}, "client_id": {"abc123"}, "client_secret": {"s3cret"}}, "", "")
	if code != 200 {
		t.Fatalf("form creds: %d", code)
	}

	// The issued token reaches the MCP endpoint with the client's profile.
	sess := session(t, srv.URL, tok)
	tools, err := sess.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(tools.Tools) != 1 || tools.Tools[0].Name != "open_tool" {
		t.Fatalf("tools: %+v", tools.Tools)
	}

	// No token, a made-up token, and the secret itself are all refused.
	for _, h := range []string{"", "Bearer nope", "Bearer s3cret"} {
		req, _ := http.NewRequest("POST", srv.URL+"/mcp", strings.NewReader("{}"))
		if h != "" {
			req.Header.Set("Authorization", h)
		}
		resp, _ := http.DefaultClient.Do(req)
		if resp.StatusCode != 401 {
			t.Fatalf("%q: got %d", h, resp.StatusCode)
		}
		if !strings.Contains(resp.Header.Get("WWW-Authenticate"), "resource_metadata") {
			t.Fatalf("missing resource_metadata challenge: %q", resp.Header.Get("WWW-Authenticate"))
		}
	}

	// Expired tokens stop working.
	rt.oauth.now = func() time.Time { return time.Now().Add(2 * tokenTTL) }
	if _, ok := rt.oauth.lookup(tok); ok {
		t.Fatal("expired token accepted")
	}

	// Discovery documents point at the token endpoint.
	resp, _ := http.Get(srv.URL + "/.well-known/oauth-authorization-server")
	var meta map[string]any
	json.NewDecoder(resp.Body).Decode(&meta)
	if !strings.HasSuffix(meta["token_endpoint"].(string), "/oauth/token") {
		t.Fatalf("metadata: %v", meta)
	}
}

func TestOAuthConfigErrors(t *testing.T) {
	t.Setenv("CLIENT_SECRET", "s3cret")
	for name, tc := range map[string]struct{ old, new string }{
		"no id":       {"client_id: abc123", "client_id: \"\""},
		"colon in id": {"client_id: abc123", "client_id: a:b"},
		"no secret":   {"env: CLIENT_SECRET", "client_header: X"},
	} {
		p := t.TempDir() + "/c.yaml"
		os.WriteFile(p, []byte(strings.Replace(strings.ReplaceAll(oauthCfg, "UPSTREAM", "http://x"), tc.old, tc.new, 1)), 0o644)
		if _, err := LoadConfig(p); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

func TestOAuthAuthorizationCode(t *testing.T) {
	t.Setenv("CLIENT_SECRET", "s3cret")
	cfg := strings.Replace(oauthCfg, "      profile: readonly\ntools", "      profile: readonly\n      redirect_uris:\n        - https://app.example/cb\ntools", 1)
	_, srv := profileRuntime(t, cfg)
	noFollow := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	verifier := "a-long-random-verifier-string-0123456789"
	sum := sha256.Sum256([]byte(verifier))
	challenge := base64.RawURLEncoding.EncodeToString(sum[:])

	authorize := func(redirect string, extra url.Values) *http.Response {
		q := url.Values{"response_type": {"code"}, "client_id": {"abc123"}, "redirect_uri": {redirect}, "state": {"xyz"}}
		for k, v := range extra {
			q[k] = v
		}
		resp, err := noFollow.Get(srv.URL + "/oauth/authorize?" + q.Encode())
		if err != nil {
			t.Fatal(err)
		}
		return resp
	}
	getCode := func(extra url.Values) string {
		resp := authorize("https://app.example/cb", extra)
		loc, _ := url.Parse(resp.Header.Get("Location"))
		if resp.StatusCode != 302 || loc.Query().Get("state") != "xyz" || loc.Query().Get("code") == "" {
			t.Fatalf("authorize: %d %s", resp.StatusCode, loc)
		}
		return loc.Query().Get("code")
	}
	exchange := func(code, ver string) (int, map[string]any) {
		return tokenReq(t, srv.URL, url.Values{"grant_type": {"authorization_code"}, "code": {code},
			"redirect_uri": {"https://app.example/cb"}, "code_verifier": {ver}}, "abc123", "s3cret")
	}

	// Unregistered redirect URIs are never redirected to.
	if resp := authorize("https://evil.example/cb", nil); resp.StatusCode != 400 {
		t.Fatalf("bad redirect: %d", resp.StatusCode)
	}
	// Plain PKCE is refused.
	if resp := authorize("https://app.example/cb", url.Values{"code_challenge": {challenge}, "code_challenge_method": {"plain"}}); !strings.Contains(resp.Header.Get("Location"), "error=invalid_request") {
		t.Fatalf("plain pkce: %s", resp.Header.Get("Location"))
	}

	pk := url.Values{"code_challenge": {challenge}, "code_challenge_method": {"S256"}}
	code := getCode(pk)
	if c, body := exchange(code, "wrong"); c != 400 || body["error"] != "invalid_grant" {
		t.Fatalf("wrong verifier: %d %v", c, body)
	}
	if c, _ := exchange(code, verifier); c != 400 { // burned by the failed attempt
		t.Fatalf("code reused: %d", c)
	}
	code = getCode(pk)
	c, body := exchange(code, verifier)
	if c != 200 || body["access_token"] == "" {
		t.Fatalf("exchange: %d %v", c, body)
	}
	if c, _ := exchange(code, verifier); c != 400 {
		t.Fatalf("replay: %d", c)
	}
	// Without PKCE it still works, but the secret is required.
	code = getCode(nil)
	if c, _ := tokenReq(t, srv.URL, url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {"https://app.example/cb"}}, "abc123", "bad"); c != 401 {
		t.Fatalf("bad secret: %d", c)
	}
}
