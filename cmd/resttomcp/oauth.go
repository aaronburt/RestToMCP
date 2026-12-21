package main

import (
	"cmp"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"math"
	"net"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"strconv"
	"sync"
	"time"

	"golang.org/x/time/rate"
)

const tokenTTL = time.Hour

const codeTTL = time.Minute

const (
	maxOAuthTokens    = 10000
	maxOAuthCodes     = 1000
	maxOAuthFailKeys  = 4096
	oauthFailBurst    = 10
	oauthFailInterval = 6 * time.Second
	oauthFailIdleTTL  = 10 * time.Minute
)

type oauthClient struct {
	name, id, secret, profile string
	redirectURIs              []string
}

type authCode struct {
	client      string
	redirectURI string
	challenge   string
	expires     time.Time
}

type issued struct {
	caller  Caller
	expires time.Time
}

type failBucket struct {
	lim  *rate.Limiter
	last time.Time
}

type oauthStore struct {
	publicURL string
	clients   []oauthClient
	mu        sync.Mutex
	tokens    map[[32]byte]issued
	codes     map[[32]byte]authCode
	fails     map[string]*failBucket
	now       func() time.Time
}

func newOAuthStore(c *Config) (*oauthStore, error) {
	st := &oauthStore{
		publicURL: c.Server.PublicURL,
		tokens:    map[[32]byte]issued{},
		codes:     map[[32]byte]authCode{},
		fails:     map[string]*failBucket{},
		now:       time.Now,
	}
	names := make([]string, 0, len(c.Server.Clients))
	for n := range c.Server.Clients {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		cl := c.Server.Clients[n]
		v, err := cl.Secret.resolve()
		if err != nil {
			return nil, fmt.Errorf("server.clients.%s: %w", n, err)
		}
		if v == "" {
			return nil, fmt.Errorf("server.clients.%s: client_secret is empty", n)
		}
		st.clients = append(st.clients, oauthClient{name: n, id: cl.ClientID, secret: v, profile: cmp.Or(cl.Profile, DefaultProfile), redirectURIs: cl.RedirectURIs})
	}
	return st, nil
}

func evictIfFull[V any](m map[[32]byte]V, limit int, now time.Time, expires func(V) time.Time) {
	if len(m) < limit {
		return
	}
	for k, v := range m {
		if now.After(expires(v)) {
			delete(m, k)
		}
	}
	if len(m) < limit {
		return
	}
	var oldestKey [32]byte
	var oldestExp time.Time
	first := true
	for k, v := range m {
		exp := expires(v)
		if first || exp.Before(oldestExp) {
			oldestKey, oldestExp, first = k, exp, false
		}
	}
	delete(m, oldestKey)
}

func (s *oauthStore) authenticate(id, secret string) (oauthClient, bool) {
	var found oauthClient
	ok := false
	for _, c := range s.clients {
		a := sha256.Sum256([]byte(c.id + "\x00" + c.secret))
		b := sha256.Sum256([]byte(id + "\x00" + secret))
		if subtle.ConstantTimeCompare(a[:], b[:]) == 1 {
			found, ok = c, true
		}
	}
	return found, ok
}

func (s *oauthStore) issue(c oauthClient) string {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		panic(err)
	}
	tok := base64.RawURLEncoding.EncodeToString(raw)
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	for k, v := range s.tokens {
		if now.After(v.expires) {
			delete(s.tokens, k)
		}
	}
	evictIfFull(s.tokens, maxOAuthTokens, now, func(v issued) time.Time { return v.expires })
	s.tokens[sha256.Sum256([]byte(tok))] = issued{Caller{Agent: c.name, Profile: c.profile}, now.Add(tokenTTL)}
	return tok
}

func (s *oauthStore) lookup(tok string) (Caller, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v, ok := s.tokens[sha256.Sum256([]byte(tok))]
	if !ok || s.now().After(v.expires) {
		return Caller{}, false
	}
	return v.caller, true
}

func (s *oauthStore) tokenCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.tokens)
}

func oauthError(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if status == http.StatusUnauthorized {
		w.Header().Set("WWW-Authenticate", `Basic realm="resttomcp"`)
	}
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]string{"error": code})
}

func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

func (s *oauthStore) tokenRetryAfter(ip string) time.Duration {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.fails[ip]
	if !ok {
		return 0
	}
	now := s.now()
	res := b.lim.ReserveN(now, 1)
	delay := res.DelayFrom(now)
	res.CancelAt(now)
	return delay
}

func (s *oauthStore) recordTokenFail(ip string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.fails == nil {
		s.fails = map[string]*failBucket{}
	}
	now := s.now()
	b, ok := s.fails[ip]
	if !ok {
		if len(s.fails) >= maxOAuthFailKeys {
			for k, v := range s.fails {
				if now.Sub(v.last) > oauthFailIdleTTL {
					delete(s.fails, k)
				}
			}
			if len(s.fails) >= maxOAuthFailKeys {
				var oldestKey string
				var oldestTime time.Time
				first := true
				for k, v := range s.fails {
					if first || v.last.Before(oldestTime) {
						oldestKey, oldestTime, first = k, v.last, false
					}
				}
				delete(s.fails, oldestKey)
			}
		}
		b = &failBucket{
			lim:  rate.NewLimiter(rate.Every(oauthFailInterval), oauthFailBurst),
			last: now,
		}
		s.fails[ip] = b
	}
	b.last = now
	b.lim.AllowN(now, 1)
}

func (s *oauthStore) handleToken(rt *Runtime) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", "POST")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		r.Body = http.MaxBytesReader(w, r.Body, 1<<16)
		if err := r.ParseForm(); err != nil {
			oauthError(w, http.StatusBadRequest, "invalid_request")
			return
		}
		grant := r.PostForm.Get("grant_type")
		if grant != "client_credentials" && !(grant == "authorization_code" && s.authCodeEnabled()) {
			oauthError(w, http.StatusBadRequest, "unsupported_grant_type")
			return
		}
		ip := clientIP(r)
		if wait := s.tokenRetryAfter(ip); wait > 0 {
			rt.Metrics.RecordAuthRejected(r.URL.Path)
			rt.Log.AuthRejected(r)
			secs := max(1, int(math.Ceil(wait.Seconds())))
			w.Header().Set("Retry-After", strconv.Itoa(secs))
			oauthError(w, http.StatusTooManyRequests, "temporarily_unavailable")
			return
		}
		id, secret, basic := r.BasicAuth()
		if !basic {
			id, secret = r.PostForm.Get("client_id"), r.PostForm.Get("client_secret")
		}
		c, ok := s.authenticate(id, secret)
		if !ok {
			s.recordTokenFail(ip)
			rt.Metrics.RecordAuthRejected(r.URL.Path)
			rt.Log.AuthRejected(r)
			oauthError(w, http.StatusUnauthorized, "invalid_client")
			return
		}
		if grant == "authorization_code" && !s.redeem(c, r.PostForm) {
			oauthError(w, http.StatusBadRequest, "invalid_grant")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Cache-Control", "no-store")
		json.NewEncoder(w).Encode(map[string]any{
			"access_token": s.issue(c),
			"token_type":   "Bearer",
			"expires_in":   int(tokenTTL.Seconds()),
		})
	}
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(v)
}

func (s *oauthStore) baseURL(r *http.Request) string {
	if s.publicURL != "" {
		return s.publicURL
	}
	return baseURL(r)
}

func (s *oauthStore) handleMetadata(w http.ResponseWriter, r *http.Request) {
	base := s.baseURL(r)
	md := map[string]any{
		"issuer":                                base,
		"token_endpoint":                        base + "/oauth/token",
		"grant_types_supported":                 []string{"client_credentials"},
		"token_endpoint_auth_methods_supported": []string{"client_secret_basic", "client_secret_post"},
		"response_types_supported":              []string{},
	}
	if s.authCodeEnabled() {
		md["authorization_endpoint"] = base + "/oauth/authorize"
		md["grant_types_supported"] = []string{"client_credentials", "authorization_code"}
		md["response_types_supported"] = []string{"code"}
		md["code_challenge_methods_supported"] = []string{"S256"}
	}
	writeJSON(w, md)
}

func (s *oauthStore) handleResource(w http.ResponseWriter, r *http.Request) {
	base := s.baseURL(r)
	writeJSON(w, map[string]any{
		"resource":              base + "/mcp",
		"authorization_servers": []string{base},
	})
}

func (s *oauthStore) authCodeEnabled() bool {
	for _, c := range s.clients {
		if len(c.redirectURIs) > 0 {
			return true
		}
	}
	return false
}

func (s *oauthStore) clientByID(id string) (oauthClient, bool) {
	for _, c := range s.clients {
		if c.id == id {
			return c, true
		}
	}
	return oauthClient{}, false
}

func (s *oauthStore) handleAuthorize(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet && r.Method != http.MethodPost {
		w.Header().Set("Allow", "GET, POST")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	r.Body = http.MaxBytesReader(w, r.Body, 1<<16)
	if err := r.ParseForm(); err != nil {
		http.Error(w, "invalid_request", http.StatusBadRequest)
		return
	}
	q := r.Form
	c, ok := s.clientByID(q.Get("client_id"))
	redirect := q.Get("redirect_uri")
	if !ok || !slices.Contains(c.redirectURIs, redirect) {
		http.Error(w, "invalid client_id or redirect_uri", http.StatusBadRequest)
		return
	}
	u, err := url.Parse(redirect)
	if err != nil {
		http.Error(w, "invalid redirect_uri", http.StatusBadRequest)
		return
	}
	back := func(vals url.Values) {
		if st := q.Get("state"); st != "" {
			vals.Set("state", st)
		}
		qq := u.Query()
		for k, v := range vals {
			qq[k] = v
		}
		u.RawQuery = qq.Encode()
		w.Header().Set("Cache-Control", "no-store")
		http.Redirect(w, r, u.String(), http.StatusFound)
	}
	if q.Get("response_type") != "code" {
		back(url.Values{"error": {"unsupported_response_type"}})
		return
	}
	challenge := q.Get("code_challenge")
	if challenge == "" || q.Get("code_challenge_method") != "S256" {
		back(url.Values{"error": {"invalid_request"}, "error_description": {"S256 code_challenge is required"}})
		return
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		panic(err)
	}
	code := base64.RawURLEncoding.EncodeToString(raw)
	s.mu.Lock()
	now := s.now()
	for k, v := range s.codes {
		if now.After(v.expires) {
			delete(s.codes, k)
		}
	}
	evictIfFull(s.codes, maxOAuthCodes, now, func(v authCode) time.Time { return v.expires })
	s.codes[sha256.Sum256([]byte(code))] = authCode{c.name, redirect, challenge, now.Add(codeTTL)}
	s.mu.Unlock()
	back(url.Values{"code": {code}})
}

func (s *oauthStore) redeem(c oauthClient, form url.Values) bool {
	key := sha256.Sum256([]byte(form.Get("code")))
	s.mu.Lock()
	ac, ok := s.codes[key]
	delete(s.codes, key)
	now := s.now()
	s.mu.Unlock()
	if !ok || now.After(ac.expires) || ac.client != c.name || ac.redirectURI != form.Get("redirect_uri") {
		return false
	}
	if ac.challenge != "" {
		sum := sha256.Sum256([]byte(form.Get("code_verifier")))
		got := base64.RawURLEncoding.EncodeToString(sum[:])
		if subtle.ConstantTimeCompare([]byte(got), []byte(ac.challenge)) != 1 {
			return false
		}
	}
	return true
}
