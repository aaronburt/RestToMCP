package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/url"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"golang.org/x/time/rate"
)

type Runtime struct {
	Cfg               *Config
	Secrets           map[string]string
	headerSecretNames []string
	staticSecrets     []string
	oauth             *oauthStore
	tokens            []agentToken
	metricsToken      string
	adminToken        string
	Metrics           *Metrics
	agentLimits       map[string][]*rate.Limiter
	Log               *RequestLog
	Tools             map[string]*Tool
	Client            *http.Client
}

type agentToken struct{ name, profile, token string }

type Tool struct {
	Cfg      *ToolCfg
	maxBytes int
	timeout  time.Duration
	retries  int
	minute   *rate.Limiter
	hour     *rate.Limiter
	cache    *responseCache
}

func (s Source) resolve() (string, error) {
	switch {
	case s.Env != "":
		v := os.Getenv(s.Env)
		if v == "" {
			return "", fmt.Errorf("environment variable %s is not set", s.Env)
		}
		return v, nil
	case s.File != "":
		b, err := os.ReadFile(s.File)
		if err != nil {
			return "", err
		}
		return strings.TrimSpace(string(b)), nil
	}
	return "", nil
}

func NewRuntime(c *Config) (*Runtime, error) {
	rt := &Runtime{Cfg: c, Secrets: map[string]string{}, Tools: map[string]*Tool{}, agentLimits: map[string][]*rate.Limiter{}}
	for name, s := range c.Secrets {
		if s.ClientHeader != "" {
			continue
		}
		v, err := s.resolve()
		if err != nil {
			return nil, fmt.Errorf("secret %s: %w", name, err)
		}
		rt.Secrets[name] = v
	}
	if c.Server.BearerToken != nil {
		v, err := c.Server.BearerToken.resolve()
		if err != nil {
			return nil, fmt.Errorf("server.bearer_token: %w", err)
		}
		if v == "" {
			return nil, fmt.Errorf("server.bearer_token is empty")
		}
		rt.tokens = append(rt.tokens, agentToken{name: "default", profile: DefaultProfile, token: v})
	}
	if c.Server.MetricsToken != nil {
		v, err := c.Server.MetricsToken.resolve()
		if err != nil {
			return nil, fmt.Errorf("server.metrics_token: %w", err)
		}
		if v == "" {
			return nil, fmt.Errorf("server.metrics_token is empty")
		}
		rt.metricsToken = v
	}
	names := make([]string, 0, len(c.Server.Agents))
	for name := range c.Server.Agents {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		a := c.Server.Agents[name]
		v, err := a.resolve()
		if err != nil {
			return nil, fmt.Errorf("server.agents.%s: %w", name, err)
		}
		if v == "" {
			return nil, fmt.Errorf("server.agents.%s: token is empty", name)
		}
		for _, t := range rt.tokens {
			if t.token == v {
				return nil, fmt.Errorf("server.agents.%s: same token as %s; each agent needs its own", name, t.name)
			}
		}
		rt.tokens = append(rt.tokens, agentToken{name: name, profile: cmp.Or(a.Profile, DefaultProfile), token: v})
		if ls := nonNil(limiter(a.RequestsPerMinute, time.Minute), limiter(a.RequestsPerHour, time.Hour)); len(ls) > 0 {
			rt.agentLimits[name] = ls
		}
	}
	if c.Server.AdminToken != nil {
		v, err := c.Server.AdminToken.resolve()
		if err != nil {
			return nil, fmt.Errorf("server.admin_token: %w", err)
		}
		if v == "" {
			return nil, fmt.Errorf("server.admin_token is empty")
		}
		for _, t := range rt.tokens {
			if t.token == v {
				return nil, fmt.Errorf("server.admin_token: same token as %s; the admin page needs its own", t.name)
			}
		}
		if v == rt.metricsToken {
			return nil, fmt.Errorf("server.admin_token: same token as server.metrics_token; each needs its own")
		}
		rt.adminToken = v
	}
	if rt.metricsToken != "" || rt.adminToken != "" {
		rt.Metrics = newMetrics()
	}
	if len(c.Server.Clients) > 0 {
		store, err := newOAuthStore(c)
		if err != nil {
			return nil, err
		}
		rt.oauth = store
		for name, cl := range c.Server.Clients {
			if ls := nonNil(limiter(cl.RequestsPerMinute, time.Minute), limiter(cl.RequestsPerHour, time.Hour)); len(ls) > 0 {
				rt.agentLimits[name] = ls
			}
		}
	}
	rt.Client = &http.Client{CheckRedirect: nil}
	for i := range c.Tools {
		tc := &c.Tools[i]
		t := &Tool{Cfg: tc, maxBytes: c.Defaults.MaxResponseBytes, timeout: c.Defaults.Timeout}
		if tc.MaxResponseBytes != nil {
			t.maxBytes = *tc.MaxResponseBytes
		}
		if tc.Timeout != nil {
			t.timeout = *tc.Timeout
		}
		perMin, perHour := c.Defaults.RequestsPerMinute, c.Defaults.RequestsPerHour
		if tc.RequestsPerMinute != nil {
			perMin = *tc.RequestsPerMinute
		}
		if tc.RequestsPerHour != nil {
			perHour = *tc.RequestsPerHour
		}
		t.minute = limiter(perMin, time.Minute)
		t.hour = limiter(perHour, time.Hour)
		cacheTTL := c.Defaults.CacheTTL
		if tc.CacheTTL != nil {
			cacheTTL = *tc.CacheTTL
		}
		t.cache = newResponseCache(cacheTTL)
		retries := c.Defaults.Retries
		if tc.Retries != nil {
			retries = *tc.Retries
		}
		if tc.Request.Method != http.MethodGet {
			retries = 0
		}
		t.retries = retries
		rt.Tools[tc.Name] = t
	}
	var static []string
	for name, s := range c.Secrets {
		if s.ClientHeader != "" {
			rt.headerSecretNames = append(rt.headerSecretNames, name)
		} else {
			static = append(static, rt.Secrets[name])
		}
	}
	sort.Strings(rt.headerSecretNames)
	for _, t := range rt.tokens {
		static = append(static, t.token)
	}
	if rt.metricsToken != "" {
		static = append(static, rt.metricsToken)
	}
	if rt.adminToken != "" {
		static = append(static, rt.adminToken)
	}
	if rt.oauth != nil {
		for _, cl := range rt.oauth.clients {
			static = append(static, cl.secret)
		}
	}
	rt.staticSecrets = sortLongestFirst(static)
	return rt, nil
}

func limiter(n int, per time.Duration) *rate.Limiter {
	if n <= 0 {
		return nil
	}
	return rate.NewLimiter(rate.Every(per/time.Duration(n)), n)
}

func nonNil(ls ...*rate.Limiter) []*rate.Limiter {
	var out []*rate.Limiter
	for _, l := range ls {
		if l != nil {
			out = append(out, l)
		}
	}
	return out
}

func (rt *Runtime) allow(agent string, t *Tool) (bool, time.Duration) {
	var res []*rate.Reservation
	var wait time.Duration
	now := time.Now()
	for _, l := range slices.Concat(rt.agentLimits[agent], nonNil(t.minute, t.hour)) {
		r := l.ReserveN(now, 1)
		res = append(res, r)
		wait = max(wait, r.DelayFrom(now))
	}
	if wait > 0 {
		for _, r := range res {
			r.CancelAt(now)
		}
		return false, wait
	}
	return true, 0
}

type Result struct {
	Text       string
	Structured map[string]any
	IsError    bool
	Outcome    string
	Status     int
	Cached     bool
}

func fail(format string, a ...any) Result {
	return Result{Text: fmt.Sprintf(format, a...), IsError: true, Outcome: "error"}
}

func reject(outcome, format string, a ...any) Result {
	r := fail(format, a...)
	r.Outcome = outcome
	return r
}

func (rt *Runtime) Call(ctx context.Context, t *Tool, rawArgs json.RawMessage, header http.Header) Result {
	args := map[string]any{}
	if len(bytes.TrimSpace(rawArgs)) > 0 {
		dec := json.NewDecoder(bytes.NewReader(rawArgs))
		dec.UseNumber()
		if err := dec.Decode(&args); err != nil {
			return reject("rejected", "arguments must be a JSON object")
		}
	}
	params, err := t.Cfg.validateArgs(args)
	if err != nil {
		return reject("rejected", "%v", err)
	}

	vals := &Values{Params: params, Secrets: map[string]string{}}
	for k, v := range rt.Secrets {
		vals.Secrets[k] = v
	}
	var headerSecrets []string
	for _, name := range rt.headerSecretNames {
		hdr := rt.Cfg.Secrets[name].ClientHeader
		v := header.Get(hdr)
		if v == "" {
			return reject("rejected", "missing required header %s from the MCP client", hdr)
		}
		vals.Secrets[name] = v
		headerSecrets = append(headerSecrets, v)
	}

	var key string
	if t.cache != nil {
		key = cacheKey(params, headerSecrets)
		if cached, ok := t.cache.get(key); ok {
			return cached
		}
	}
	if ok, wait := rt.allow(callerFrom(ctx).Agent, t); !ok {
		return reject("rate_limited", "rate limit reached, try again in %d seconds", int(wait.Seconds())+1)
	}
	mask := makeMasker(vals.Secrets)

	req, err := t.buildRequest(ctx, vals)
	if err != nil {
		return fail("%s", mask(err.Error()))
	}
	ctx, cancel := context.WithTimeout(ctx, t.timeout)
	defer cancel()
	req = req.WithContext(ctx)

	client := *rt.Client
	client.CheckRedirect = checkRedirect(req.URL.Host, req.URL.Scheme)
	var resp *http.Response
	for attempt := 0; ; attempt++ {
		if attempt > 0 {
			req, err = t.buildRequest(ctx, vals)
			if err != nil {
				return fail("%s", mask(err.Error()))
			}
		}
		resp, err = client.Do(req)
		canRetry := attempt < t.retries
		if err != nil {
			if ctx.Err() != nil {
				return fail("upstream request timed out after %s", t.timeout)
			}
			if !canRetry || !sleepRetry(ctx, retryWait(attempt, "")) {
				return fail("upstream request failed: %s", mask(errReason(err)))
			}
			rt.Metrics.RecordRetry(t.Cfg.Name, 0)
			continue
		}
		if canRetry && isRetryableStatus(resp.StatusCode) {
			wait := retryWait(attempt, resp.Header.Get("Retry-After"))
			if deadline, ok := ctx.Deadline(); !ok || !time.Now().Add(wait).After(deadline) {
				_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
				resp.Body.Close()
				if sleepRetry(ctx, wait) {
					rt.Metrics.RecordRetry(t.Cfg.Name, resp.StatusCode)
					continue
				}
				return fail("upstream request timed out after %s", t.timeout)
			}
		}
		break
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, int64(t.maxBytes)+1))
	if err != nil {
		return fail("reading upstream response failed: %s", mask(errReason(err)))
	}
	truncated := len(body) > t.maxBytes
	if truncated {
		body = body[:t.maxBytes]
	}
	text := mask(string(body))

	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		if len(text) > 2048 {
			text = text[:2048]
		}
		r := fail("upstream returned HTTP %d: %s", resp.StatusCode, text)
		r.Outcome, r.Status = "upstream_error", resp.StatusCode
		return r
	}
	ct := resp.Header.Get("Content-Type")
	isJSON, allowed := classifyContentType(ct)
	if !allowed {
		r := fail("upstream returned unsupported content type %q", ct)
		r.Status = resp.StatusCode
		return r
	}

	res := Result{Text: text, Outcome: "ok", Status: resp.StatusCode}
	if isJSON && !truncated {
		var data any
		if decodeJSON(body, &data) == nil {
			if p := t.Cfg.Response.Pick; p != "" {
				picked, ok := pick(data, p)
				if !ok {
					r := fail("response has no field %q", p)
					r.Status = resp.StatusCode
					return r
				}
				data = picked
			}
			out := marshalPlain(data)
			res.Text = mask(out)
			var m map[string]any
			if decodeJSON([]byte(res.Text), &m) == nil {
				res.Structured = m
			}
		}
	}
	if truncated {
		res.Text += fmt.Sprintf("\n[response cut at %d bytes]", t.maxBytes)
	}
	if t.cache != nil && !res.IsError && res.Outcome == "ok" {
		t.cache.set(key, res)
	}
	return res
}

// marshalPlain encodes v as JSON without escaping <, > and &. The default
// escaping would turn a secret such as "a<b" into "a\u003cb", which the
// masker (matching the plain value) would no longer find.
func marshalPlain(v any) string {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return ""
	}
	return strings.TrimSuffix(buf.String(), "\n")
}

func decodeJSON(b []byte, dst any) error {
	dec := json.NewDecoder(bytes.NewReader(b))
	dec.UseNumber()
	return dec.Decode(dst)
}

func escapePathSegment(s string) string {
	if s == "." || s == ".." {
		return strings.ReplaceAll(s, ".", "%2E")
	}
	return url.PathEscape(s)
}

func errReason(err error) string {
	if ue, ok := err.(*url.Error); ok {
		return ue.Err.Error()
	}
	return err.Error()
}

func pick(data any, path string) (any, bool) {
	for _, key := range strings.Split(path, ".") {
		m, ok := data.(map[string]any)
		if !ok {
			return nil, false
		}
		if data, ok = m[key]; !ok {
			return nil, false
		}
	}
	return data, true
}

func (t *Tool) buildRequest(ctx context.Context, v *Values) (*http.Request, error) {
	r := t.Cfg.Request
	u := v.renderURL(r.URL)
	pu, err := url.Parse(u)
	if err != nil {
		return nil, fmt.Errorf("bad request url")
	}
	q := pu.Query()
	for k, tpl := range r.Query {
		if val, ok := v.render(tpl, nil); ok {
			q.Set(k, val)
		}
	}
	pu.RawQuery = q.Encode()

	var body io.Reader
	if len(r.Body) > 0 {
		b, _ := v.renderBody(r.Body)
		data, err := json.Marshal(b)
		if err != nil {
			return nil, fmt.Errorf("bad request body")
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, r.Method, pu.String(), body)
	if err != nil {
		return nil, fmt.Errorf("bad request")
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json, text/plain")
	for k, tpl := range r.Headers {
		if val, ok := v.render(tpl, nil); ok {
			req.Header.Set(k, val)
		}
	}
	return req, nil
}

func sortLongestFirst(secrets []string) []string {
	vals := make([]string, 0, len(secrets))
	for _, v := range secrets {
		if v != "" {
			vals = append(vals, v)
		}
	}
	slices.SortFunc(vals, func(a, b string) int {
		if d := len(b) - len(a); d != 0 {
			return d
		}
		return strings.Compare(a, b)
	})
	return vals
}

func maskList(s string, sorted []string) string {
	for _, v := range sorted {
		s = strings.ReplaceAll(s, v, "***")
	}
	return s
}

func makeMasker(secrets map[string]string) func(string) string {
	raw := make([]string, 0, len(secrets))
	for _, v := range secrets {
		raw = append(raw, v)
	}
	vals := sortLongestFirst(raw)
	return func(s string) string {
		return maskList(s, vals)
	}
}

func checkRedirect(host, scheme string) func(*http.Request, []*http.Request) error {
	return func(r *http.Request, via []*http.Request) error {
		if r.URL.Host != host || len(via) > 5 {
			return http.ErrUseLastResponse
		}
		if strings.EqualFold(scheme, "https") && !strings.EqualFold(r.URL.Scheme, "https") {
			return http.ErrUseLastResponse
		}
		return nil
	}
}

func classifyContentType(ct string) (isJSON, allowed bool) {
	if ct == "" {
		return false, true
	}
	mediaType, _, err := mime.ParseMediaType(ct)
	if err != nil {
		return false, false
	}
	if strings.Contains(mediaType, "json") {
		return true, true
	}
	return false, strings.HasPrefix(mediaType, "text/")
}

const (
	retryBaseDelay = 200 * time.Millisecond
	retryMaxDelay  = 5 * time.Second
)

func isRetryableStatus(status int) bool {
	switch status {
	case http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		return true
	}
	return false
}

func retryWait(attempt int, retryAfter string) time.Duration {
	if d, ok := parseRetryAfter(retryAfter, time.Now()); ok {
		if d > retryMaxDelay {
			return retryMaxDelay
		}
		if d < 0 {
			return 0
		}
		return d
	}
	d := retryBaseDelay << min(attempt, 5)
	if d > retryMaxDelay {
		return retryMaxDelay
	}
	return d
}

func parseRetryAfter(v string, now time.Time) (time.Duration, bool) {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0, false
	}
	if secs, err := strconv.Atoi(v); err == nil {
		return time.Duration(secs) * time.Second, true
	}
	if t, err := http.ParseTime(v); err == nil {
		return t.Sub(now), true
	}
	return 0, false
}

func sleepRetry(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-timer.C:
		return true
	case <-ctx.Done():
		return false
	}
}
