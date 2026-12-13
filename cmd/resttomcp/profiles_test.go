package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const profileCfg = `
version: 1
server:
  bearer_token: { env: TOKEN_LEGACY }
  agents:
    admin:  { env: TOKEN_ADMIN, profile: full }
    viewer: { env: TOKEN_VIEWER, profile: readonly }
    plain:  { env: TOKEN_PLAIN }
tools:
  - { name: open_tool,   description: d, profiles: [default, readonly, full], request: { method: GET, url: UPSTREAM/a } }
  - { name: read_tool,   description: d, profiles: [readonly, full],          request: { method: GET, url: UPSTREAM/b } }
  - { name: write_tool,  description: d, profiles: [full],                    request: { method: POST, url: UPSTREAM/c } }
  - { name: nobody_tool, description: d,                                      request: { method: GET, url: UPSTREAM/d } }
`

func profileRuntime(t *testing.T, cfg string) (*Runtime, *httptest.Server) {
	t.Helper()
	for _, k := range []string{"LEGACY", "ADMIN", "VIEWER", "PLAIN"} {
		t.Setenv("TOKEN_"+k, "tok-"+strings.ToLower(k))
	}
	var upstream []string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstream = append(upstream, r.URL.Path)
		w.Write([]byte(`{}`))
	}))
	t.Cleanup(up.Close)
	p := filepath.Join(t.TempDir(), "c.yaml")
	os.WriteFile(p, []byte(strings.ReplaceAll(cfg, "UPSTREAM", up.URL)), 0o644)
	c, err := LoadConfig(p)
	if err != nil {
		t.Fatal(err)
	}
	rt, err := NewRuntime(c)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(rt.Handler())
	t.Cleanup(srv.Close)
	return rt, srv
}

func session(t *testing.T, url, token string) *mcp.ClientSession {
	t.Helper()
	c := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "1"}, nil)
	sess, err := c.Connect(context.Background(), &mcp.StreamableClientTransport{
		Endpoint:             url + "/mcp",
		HTTPClient:           &http.Client{Transport: bearer{token}},
		DisableStandaloneSSE: true,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { sess.Close() })
	return sess
}

func listNames(t *testing.T, sess *mcp.ClientSession) []string {
	t.Helper()
	res, err := sess.ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tl := range res.Tools {
		names = append(names, tl.Name)
	}
	slices.Sort(names)
	return names
}

func TestProfilesFilterListAndCall(t *testing.T) {
	_, srv := profileRuntime(t, profileCfg)
	for _, tc := range []struct {
		token string
		want  []string
	}{
		{"tok-admin", []string{"open_tool", "read_tool", "write_tool"}},
		{"tok-viewer", []string{"open_tool", "read_tool"}},
		{"tok-plain", []string{"open_tool"}},  // no profile means "default"
		{"tok-legacy", []string{"open_tool"}}, // so does the legacy bearer_token
	} {
		if got := listNames(t, session(t, srv.URL, tc.token)); !slices.Equal(got, tc.want) {
			t.Errorf("%s sees %v, want %v", tc.token, got, tc.want)
		}
	}

	// A tool the profile cannot use fails exactly like one that does not exist.
	sess := session(t, srv.URL, "tok-viewer")
	_, errHidden := sess.CallTool(context.Background(), &mcp.CallToolParams{Name: "write_tool"})
	_, errMissing := sess.CallTool(context.Background(), &mcp.CallToolParams{Name: "no_such_tool"})
	_, errNobody := sess.CallTool(context.Background(), &mcp.CallToolParams{Name: "nobody_tool"})
	if errHidden == nil || errMissing == nil || errNobody == nil {
		t.Fatalf("calls should fail: %v / %v / %v", errHidden, errMissing, errNobody)
	}
	if strings.ReplaceAll(errHidden.Error(), "write_tool", "X") != strings.ReplaceAll(errMissing.Error(), "no_such_tool", "X") ||
		strings.ReplaceAll(errNobody.Error(), "nobody_tool", "X") != strings.ReplaceAll(errMissing.Error(), "no_such_tool", "X") {
		t.Errorf("errors differ:\n hidden:  %v\n missing: %v\n nobody:  %v", errHidden, errMissing, errNobody)
	}
	// The same call works for a profile that is allowed.
	if _, err := session(t, srv.URL, "tok-admin").CallTool(context.Background(), &mcp.CallToolParams{Name: "write_tool"}); err != nil {
		t.Errorf("admin call: %v", err)
	}
}

func TestProfilesWithoutAuthAreDefault(t *testing.T) {
	// A server with no tokens serves the "default" profile.
	_, srv := profileRuntime(t, `
version: 1
tools:
  - { name: a, description: d, profiles: [default], request: { method: GET, url: UPSTREAM/a } }
  - { name: b, description: d,                      request: { method: GET, url: UPSTREAM/b } }
`)
	c := mcp.NewClient(&mcp.Implementation{Name: "t", Version: "1"}, nil)
	sess, err := c.Connect(context.Background(), &mcp.StreamableClientTransport{Endpoint: srv.URL + "/mcp", DisableStandaloneSSE: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer sess.Close()
	if got := listNames(t, sess); !slices.Equal(got, []string{"a"}) {
		t.Errorf("no-auth caller sees %v, want [a]", got)
	}
}

func TestProfileConfigRejects(t *testing.T) {
	for name, tc := range map[string]struct{ from, to, want string }{
		"typo in tool profile": {"[readonly, full]", "[readonyl]", `unknown profile "readonyl"`},
		"bad agent profile":    {"profile: full", "profile: 'a b'", "profile"},
	} {
		p := filepath.Join(t.TempDir(), "c.yaml")
		os.WriteFile(p, []byte(strings.ReplaceAll(strings.Replace(profileCfg, tc.from, tc.to, 1), "UPSTREAM", "http://x")), 0o644)
		if _, err := LoadConfig(p); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: got %v, want error containing %q", name, err, tc.want)
		}
	}
}

func TestHiddenTools(t *testing.T) {
	rt, _ := profileRuntime(t, profileCfg)
	if got := rt.Cfg.Hidden(); !slices.Equal(got, []string{"nobody_tool"}) {
		t.Errorf("Hidden() = %v", got)
	}
	if got := rt.Cfg.Profiles(); !slices.Equal(got, []string{"default", "full", "readonly"}) {
		t.Errorf("Profiles() = %v", got)
	}
}
