package main

import (
	"bytes"
	"crypto/subtle"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

var metricBuckets = []float64{0.01, 0.05, 0.1, 0.25, 0.5, 1, 2.5, 5, 10, 30}

type callMetricKey struct {
	tool, agent, outcome, status string
	cached                       bool
}

type retryMetricKey struct {
	tool, status string
}

type deniedMetricKey struct {
	tool, agent string
}

type histData struct {
	counts []uint64
	sum    float64
	total  uint64
}

type Metrics struct {
	mu            sync.Mutex
	calls         map[callMetricKey]uint64
	durations     map[string]*histData
	retries       map[retryMetricKey]uint64
	authRejected  map[string]uint64
	toolDenied    map[deniedMetricKey]uint64
	configVersion uint64
	loadedAt      time.Time
	reloadErr     string
	reloadErrAt   time.Time
	recent        []RecentCall
	recentNext    int
	started       time.Time
}

func newMetrics() *Metrics {
	return &Metrics{
		calls:        map[callMetricKey]uint64{},
		durations:    map[string]*histData{},
		retries:      map[retryMetricKey]uint64{},
		authRejected: map[string]uint64{},
		toolDenied:   map[deniedMetricKey]uint64{},
		started:      time.Now(),
	}
}

func (m *Metrics) RecordCall(tool, agent string, r Result, took time.Duration) {
	if m == nil {
		return
	}
	status := "0"
	if r.Status > 0 {
		status = strconv.Itoa(r.Status)
	}
	k := callMetricKey{
		tool:    tool,
		agent:   agent,
		outcome: r.Outcome,
		status:  status,
		cached:  r.Cached,
	}
	secs := took.Seconds()
	m.mu.Lock()
	m.calls[k]++
	h, ok := m.durations[tool]
	if !ok {
		h = &histData{counts: make([]uint64, len(metricBuckets))}
		m.durations[tool] = h
	}
	for i, b := range metricBuckets {
		if secs <= b {
			h.counts[i]++
		}
	}
	h.sum += secs
	h.total++
	m.mu.Unlock()
}

func (m *Metrics) RecordRetry(tool string, status int) {
	if m == nil {
		return
	}
	label := "network_error"
	if status > 0 {
		label = strconv.Itoa(status)
	}
	m.mu.Lock()
	m.retries[retryMetricKey{tool: tool, status: label}]++
	m.mu.Unlock()
}

func (m *Metrics) RecordAuthRejected(path string) {
	if m == nil {
		return
	}
	switch path {
	case "/mcp", "/metrics", "/admin", "/oauth/token":
	default:
		path = "other"
	}
	m.mu.Lock()
	m.authRejected[path]++
	m.mu.Unlock()
}

func (m *Metrics) RecordDenied(tool, agent string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.toolDenied[deniedMetricKey{tool: tool, agent: agent}]++
	m.mu.Unlock()
}

func (m *Metrics) SetConfigVersion(v uint64) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.configVersion = v
	m.loadedAt = time.Now()
	m.reloadErr = ""
	m.mu.Unlock()
}

func (m *Metrics) SetReloadError(msg string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.reloadErr = msg
	m.reloadErrAt = time.Now()
	m.mu.Unlock()
}

func promEscape(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, "\n", `\n`)
	return strings.ReplaceAll(s, `"`, `\"`)
}

func (m *Metrics) render(rt *Runtime) []byte {
	var b bytes.Buffer
	m.mu.Lock()
	defer m.mu.Unlock()

	fmt.Fprintln(&b, "# HELP resttomcp_calls_total Total MCP tool calls handled.")
	fmt.Fprintln(&b, "# TYPE resttomcp_calls_total counter")
	callKeys := make([]callMetricKey, 0, len(m.calls))
	for k := range m.calls {
		callKeys = append(callKeys, k)
	}
	slices.SortFunc(callKeys, func(a, c callMetricKey) int {
		if d := strings.Compare(a.tool, c.tool); d != 0 {
			return d
		}
		if d := strings.Compare(a.agent, c.agent); d != 0 {
			return d
		}
		if d := strings.Compare(a.outcome, c.outcome); d != 0 {
			return d
		}
		if d := strings.Compare(a.status, c.status); d != 0 {
			return d
		}
		switch {
		case a.cached == c.cached:
			return 0
		case !a.cached:
			return -1
		default:
			return 1
		}
	})
	for _, k := range callKeys {
		fmt.Fprintf(&b, "resttomcp_calls_total{tool=%q,agent=%q,outcome=%q,status=%q,cached=%q} %d\n",
			promEscape(k.tool), promEscape(k.agent), promEscape(k.outcome), promEscape(k.status), strconv.FormatBool(k.cached), m.calls[k])
	}

	fmt.Fprintln(&b, "# HELP resttomcp_call_duration_seconds Duration of MCP tool calls in seconds.")
	fmt.Fprintln(&b, "# TYPE resttomcp_call_duration_seconds histogram")
	durTools := make([]string, 0, len(m.durations))
	for tool := range m.durations {
		durTools = append(durTools, tool)
	}
	slices.Sort(durTools)
	for _, tool := range durTools {
		h := m.durations[tool]
		esc := promEscape(tool)
		for i, le := range metricBuckets {
			fmt.Fprintf(&b, "resttomcp_call_duration_seconds_bucket{tool=%q,le=%q} %d\n", esc, strconv.FormatFloat(le, 'g', -1, 64), h.counts[i])
		}
		fmt.Fprintf(&b, "resttomcp_call_duration_seconds_bucket{tool=%q,le=\"+Inf\"} %d\n", esc, h.total)
		fmt.Fprintf(&b, "resttomcp_call_duration_seconds_sum{tool=%q} %g\n", esc, h.sum)
		fmt.Fprintf(&b, "resttomcp_call_duration_seconds_count{tool=%q} %d\n", esc, h.total)
	}

	fmt.Fprintln(&b, "# HELP resttomcp_retries_total Total upstream GET retries attempted.")
	fmt.Fprintln(&b, "# TYPE resttomcp_retries_total counter")
	retryKeys := make([]retryMetricKey, 0, len(m.retries))
	for k := range m.retries {
		retryKeys = append(retryKeys, k)
	}
	slices.SortFunc(retryKeys, func(a, c retryMetricKey) int {
		if d := strings.Compare(a.tool, c.tool); d != 0 {
			return d
		}
		return strings.Compare(a.status, c.status)
	})
	for _, k := range retryKeys {
		fmt.Fprintf(&b, "resttomcp_retries_total{tool=%q,status=%q} %d\n", promEscape(k.tool), promEscape(k.status), m.retries[k])
	}

	fmt.Fprintln(&b, "# HELP resttomcp_auth_rejected_total Total authentication failures.")
	fmt.Fprintln(&b, "# TYPE resttomcp_auth_rejected_total counter")
	authPaths := make([]string, 0, len(m.authRejected))
	for p := range m.authRejected {
		authPaths = append(authPaths, p)
	}
	slices.Sort(authPaths)
	for _, p := range authPaths {
		fmt.Fprintf(&b, "resttomcp_auth_rejected_total{path=%q} %d\n", promEscape(p), m.authRejected[p])
	}

	fmt.Fprintln(&b, "# HELP resttomcp_tool_denied_total Total calls denied by profile.")
	fmt.Fprintln(&b, "# TYPE resttomcp_tool_denied_total counter")
	deniedKeys := make([]deniedMetricKey, 0, len(m.toolDenied))
	for k := range m.toolDenied {
		deniedKeys = append(deniedKeys, k)
	}
	slices.SortFunc(deniedKeys, func(a, c deniedMetricKey) int {
		if d := strings.Compare(a.tool, c.tool); d != 0 {
			return d
		}
		return strings.Compare(a.agent, c.agent)
	})
	for _, k := range deniedKeys {
		fmt.Fprintf(&b, "resttomcp_tool_denied_total{tool=%q,agent=%q} %d\n", promEscape(k.tool), promEscape(k.agent), m.toolDenied[k])
	}

	fmt.Fprintln(&b, "# HELP resttomcp_cache_entries Current number of cached responses per tool.")
	fmt.Fprintln(&b, "# TYPE resttomcp_cache_entries gauge")
	toolNames := make([]string, 0, len(rt.Tools))
	for name, t := range rt.Tools {
		if t.cache != nil {
			toolNames = append(toolNames, name)
		}
	}
	slices.Sort(toolNames)
	for _, name := range toolNames {
		fmt.Fprintf(&b, "resttomcp_cache_entries{tool=%q} %d\n", promEscape(name), rt.Tools[name].cache.len())
	}

	if rt.oauth != nil {
		fmt.Fprintln(&b, "# HELP resttomcp_oauth_tokens Current number of issued OAuth tokens in memory.")
		fmt.Fprintln(&b, "# TYPE resttomcp_oauth_tokens gauge")
		fmt.Fprintf(&b, "resttomcp_oauth_tokens %d\n", rt.oauth.tokenCount())
	}

	if m.configVersion > 0 {
		fmt.Fprintln(&b, "# HELP resttomcp_config_version Active encrypted config version.")
		fmt.Fprintln(&b, "# TYPE resttomcp_config_version gauge")
		fmt.Fprintf(&b, "resttomcp_config_version %d\n", m.configVersion)
	}
	return b.Bytes()
}

func (rt *Runtime) metricsHandler(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	got := []byte(r.Header.Get("Authorization"))
	if subtle.ConstantTimeCompare(got, []byte("Bearer "+rt.metricsToken)) != 1 {
		rt.Metrics.RecordAuthRejected(r.URL.Path)
		rt.Log.AuthRejected(r)
		w.Header().Set("WWW-Authenticate", "Bearer")
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	body := rt.Metrics.render(rt)
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	if r.Method == http.MethodHead {
		return
	}
	_, _ = w.Write(body)
}
