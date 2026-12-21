package main

import (
	"bytes"
	"cmp"
	"crypto/rand"
	"crypto/subtle"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"golang.org/x/time/rate"
)

// The admin page is read-only by design: it only ever answers GET and HEAD,
// and nothing it serves can change the config, tokens, limits or profiles.
// It is off unless server.admin_token is set.

//go:embed admin.html
var adminPage string

const (
	maxRecentCalls  = 200
	maxRecentArgs   = 500
	maxRecentErrors = 200
)

// RecentCall is one finished tool call kept in memory for the admin page.
type RecentCall struct {
	Time       time.Time `json:"time"`
	Agent      string    `json:"agent"`
	Profile    string    `json:"profile"`
	Tool       string    `json:"tool"`
	Outcome    string    `json:"outcome"`
	Status     int       `json:"status,omitempty"`
	DurationMS int64     `json:"duration_ms"`
	Cached     bool      `json:"cached,omitempty"`
	Args       string    `json:"args,omitempty"`
	Error      string    `json:"error,omitempty"`
}

func (m *Metrics) addRecent(c RecentCall) {
	if m == nil {
		return
	}
	m.mu.Lock()
	if len(m.recent) < maxRecentCalls {
		m.recent = append(m.recent, c)
	} else {
		m.recent[m.recentNext] = c
		m.recentNext = (m.recentNext + 1) % maxRecentCalls
	}
	m.mu.Unlock()
}

// recentNewestFirst returns a copy of the ring, newest call first.
func (m *Metrics) recentNewestFirst() []RecentCall {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]RecentCall, 0, len(m.recent))
	for i := len(m.recent) - 1; i >= 0; i-- {
		out = append(out, m.recent[(m.recentNext+i)%len(m.recent)])
	}
	return out
}

func (rt *Runtime) recordRecent(caller Caller, tool string, rawArgs json.RawMessage, secrets []string, r Result, took time.Duration) {
	if rt.adminToken == "" || rt.Metrics == nil {
		return
	}
	c := RecentCall{
		Time:       time.Now().UTC(),
		Agent:      caller.Agent,
		Profile:    caller.Profile,
		Tool:       tool,
		Outcome:    r.Outcome,
		Status:     r.Status,
		DurationMS: took.Milliseconds(),
		Cached:     r.Cached,
	}
	if rt.Cfg.Server.AdminShowArgs && len(bytes.TrimSpace(rawArgs)) > 0 {
		var buf bytes.Buffer
		s := string(rawArgs)
		if json.Compact(&buf, rawArgs) == nil {
			s = buf.String()
		}
		c.Args = truncate(scrub(s, secrets), maxRecentArgs)
	}
	if r.IsError {
		c.Error = truncate(scrub(r.Text, secrets), maxRecentErrors)
	}
	rt.Metrics.addRecent(c)
}

func (rt *Runtime) adminAuthorized(r *http.Request) bool {
	want := []byte("Bearer " + rt.adminToken)
	if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), want) == 1 {
		return true
	}
	// Browsers cannot send a bearer header on a page load, so the token is also
	// accepted as the password of HTTP Basic auth (the user name is ignored).
	_, pass, ok := r.BasicAuth()
	return ok && subtle.ConstantTimeCompare([]byte(pass), []byte(rt.adminToken)) == 1
}

func (rt *Runtime) adminHandler(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Referrer-Policy", "no-referrer")
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		h.Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed: the admin page is read-only", http.StatusMethodNotAllowed)
		return
	}
	if !rt.adminAuthorized(r) {
		rt.Metrics.RecordAuthRejected("/admin")
		rt.Log.AuthRejected(r)
		h.Set("WWW-Authenticate", `Basic realm="resttomcp admin", charset="UTF-8"`)
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	if r.URL.Path == "/admin/api/state" {
		h.Set("Content-Type", "application/json; charset=utf-8")
		if r.Method == http.MethodHead {
			return
		}
		_ = json.NewEncoder(w).Encode(rt.adminState())
		return
	}
	nonce := make([]byte, 16)
	_, _ = rand.Read(nonce)
	n := base64.RawStdEncoding.EncodeToString(nonce)
	h.Set("Content-Type", "text/html; charset=utf-8")
	h.Set("Content-Security-Policy", "default-src 'none'; script-src 'nonce-"+n+"'; style-src 'nonce-"+n+
		"'; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
	h.Set("X-Frame-Options", "DENY")
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write([]byte(strings.ReplaceAll(adminPage, "{{nonce}}", n)))
}

type adminLimit struct {
	Limit int `json:"limit"`
	Used  int `json:"used"`
}

type adminTool struct {
	Name         string            `json:"name"`
	Description  string            `json:"description"`
	Profiles     []string          `json:"profiles"`
	Hidden       bool              `json:"hidden"`
	Method       string            `json:"method"`
	URL          string            `json:"url"`
	Query        map[string]string `json:"query,omitempty"`
	HeaderNames  []string          `json:"header_names,omitempty"`
	BodyKeys     []string          `json:"body_keys,omitempty"`
	Pick         string            `json:"pick,omitempty"`
	Schema       map[string]any    `json:"input_schema"`
	Hints        any               `json:"hints"`
	TimeoutMS    int64             `json:"timeout_ms"`
	MaxBytes     int               `json:"max_response_bytes"`
	Retries      int               `json:"retries"`
	PerMinute    *adminLimit       `json:"per_minute,omitempty"`
	PerHour      *adminLimit       `json:"per_hour,omitempty"`
	CacheTTLMS   int64             `json:"cache_ttl_ms"`
	CacheEntries int               `json:"cache_entries"`
	Calls        map[string]uint64 `json:"calls"`
	Denied       uint64            `json:"denied"`
}

type adminCaller struct {
	Name         string   `json:"name"`
	Kind         string   `json:"kind"`
	Profile      string   `json:"profile"`
	ClientID     string   `json:"client_id,omitempty"`
	RedirectURIs []string `json:"redirect_uris,omitempty"`
	PerMinute    int      `json:"requests_per_minute"`
	PerHour      int      `json:"requests_per_hour"`
}

type adminProfile struct {
	Name    string   `json:"name"`
	Tools   []string `json:"tools"`
	Callers []string `json:"callers"`
}

type adminState struct {
	Version       string            `json:"version"`
	Now           time.Time         `json:"now"`
	Started       time.Time         `json:"started"`
	ConfigVersion uint64            `json:"config_version"`
	ConfigLoaded  time.Time         `json:"config_loaded"`
	ReloadError   string            `json:"reload_error,omitempty"`
	ReloadErrorAt *time.Time        `json:"reload_error_at,omitempty"`
	Server        map[string]any    `json:"server"`
	Defaults      map[string]any    `json:"defaults"`
	Profiles      []adminProfile    `json:"profiles"`
	Callers       []adminCaller     `json:"callers"`
	Tools         []adminTool       `json:"tools"`
	AuthRejected  map[string]uint64 `json:"auth_rejected"`
	ShowArgs      bool              `json:"show_args"`
	Recent        []RecentCall      `json:"recent"`
}

// limitState reports a limiter's size and how many of its tokens are spent.
// Tokens only looks, so reading it never uses up any of the budget.
func limitState(l *rate.Limiter) *adminLimit {
	used := max(l.Burst()-int(l.Tokens()), 0)
	return &adminLimit{Limit: l.Burst(), Used: used}
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// adminState gathers everything the page shows. Secret values are never read
// into it: header values and body values are left out, and configured text
// that could hold one is masked like the request log does.
func (rt *Runtime) adminState() adminState {
	c := rt.Cfg
	mask := func(s string) string { return scrub(s, rt.staticSecrets) }

	var calls map[string]map[string]uint64 = map[string]map[string]uint64{}
	var denied map[string]uint64 = map[string]uint64{}
	st := adminState{
		Version:      version,
		Now:          time.Now().UTC(),
		AuthRejected: map[string]uint64{},
		ShowArgs:     c.Server.AdminShowArgs,
		Recent:       rt.Metrics.recentNewestFirst(),
	}
	if m := rt.Metrics; m != nil {
		m.mu.Lock()
		st.Started = m.started.UTC()
		st.ConfigVersion = m.configVersion
		st.ConfigLoaded = m.loadedAt.UTC()
		st.ReloadError = m.reloadErr
		if m.reloadErr != "" {
			at := m.reloadErrAt.UTC()
			st.ReloadErrorAt = &at
		}
		for k, n := range m.calls {
			if calls[k.tool] == nil {
				calls[k.tool] = map[string]uint64{}
			}
			calls[k.tool][k.outcome] += n
		}
		for k, n := range m.toolDenied {
			denied[k.tool] += n
		}
		for p, n := range m.authRejected {
			st.AuthRejected[p] = n
		}
		m.mu.Unlock()
	}

	st.Server = map[string]any{
		"name":            c.Server.Name,
		"listen":          c.Server.Listen,
		"public_url":      c.Server.PublicURL,
		"unsafe_no_auth":  c.Server.UnsafeNoAuth,
		"metrics_enabled": rt.metricsToken != "",
		"oauth_enabled":   rt.oauth != nil,
		"auth_code_flow":  rt.oauth != nil && rt.oauth.authCodeEnabled(),
		"bearer_token":    c.Server.BearerToken != nil,
	}
	st.Defaults = map[string]any{
		"timeout_ms":          c.Defaults.Timeout.Milliseconds(),
		"max_response_bytes":  c.Defaults.MaxResponseBytes,
		"requests_per_minute": c.Defaults.RequestsPerMinute,
		"requests_per_hour":   c.Defaults.RequestsPerHour,
		"cache_ttl_ms":        c.Defaults.CacheTTL.Milliseconds(),
		"retries":             c.Defaults.Retries,
	}

	if c.Server.BearerToken != nil {
		st.Callers = append(st.Callers, adminCaller{Name: "default", Kind: "bearer_token", Profile: DefaultProfile,
			PerMinute: 0, PerHour: 0})
	}
	for _, name := range sortedKeys(c.Server.Agents) {
		a := c.Server.Agents[name]
		st.Callers = append(st.Callers, adminCaller{Name: name, Kind: "agent", Profile: cmp.Or(a.Profile, DefaultProfile),
			PerMinute: a.RequestsPerMinute, PerHour: a.RequestsPerHour})
	}
	for _, name := range sortedKeys(c.Server.Clients) {
		cl := c.Server.Clients[name]
		st.Callers = append(st.Callers, adminCaller{Name: name, Kind: "oauth_client", Profile: cmp.Or(cl.Profile, DefaultProfile),
			ClientID: cl.ClientID, RedirectURIs: cl.RedirectURIs, PerMinute: cl.RequestsPerMinute, PerHour: cl.RequestsPerHour})
	}

	for _, name := range sortedKeys(rt.Tools) {
		t := rt.Tools[name]
		tc := t.Cfg
		at := adminTool{
			Name:         tc.Name,
			Description:  mask(tc.Description),
			Profiles:     append([]string{}, tc.Profiles...),
			Hidden:       len(tc.Profiles) == 0,
			Method:       tc.Request.Method,
			URL:          mask(tc.Request.URL),
			Pick:         tc.Response.Pick,
			Schema:       tc.inputSchema(),
			Hints:        tc.annotations(),
			TimeoutMS:    t.timeout.Milliseconds(),
			MaxBytes:     t.maxBytes,
			Retries:      t.retries,
			CacheEntries: 0,
			Calls:        calls[tc.Name],
			Denied:       denied[tc.Name],
		}
		if at.Calls == nil {
			at.Calls = map[string]uint64{}
		}
		if len(tc.Request.Query) > 0 {
			at.Query = map[string]string{}
			for k, v := range tc.Request.Query {
				at.Query[k] = mask(v)
			}
		}
		at.HeaderNames = sortedKeys(tc.Request.Headers)
		at.BodyKeys = sortedKeys(tc.Request.Body)
		if t.minute != nil {
			at.PerMinute = limitState(t.minute)
		}
		if t.hour != nil {
			at.PerHour = limitState(t.hour)
		}
		if t.cache != nil {
			at.CacheTTLMS = t.cache.ttl.Milliseconds()
			at.CacheEntries = t.cache.len()
		}
		st.Tools = append(st.Tools, at)
	}

	profiles := c.Profiles()
	slices.Sort(profiles)
	for _, p := range profiles {
		ap := adminProfile{Name: p, Tools: []string{}, Callers: []string{}}
		for _, t := range st.Tools {
			if slices.Contains(t.Profiles, p) {
				ap.Tools = append(ap.Tools, t.Name)
			}
		}
		for _, cl := range st.Callers {
			if cl.Profile == p {
				ap.Callers = append(ap.Callers, cl.Name)
			}
		}
		st.Profiles = append(st.Profiles, ap)
	}
	return st
}
