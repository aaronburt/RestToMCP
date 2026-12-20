package main

import (
	"cmp"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"sort"
	"sync"
	"time"
)

// tokenTTL is how long a token from /oauth/token stays valid.
const tokenTTL = time.Hour

// codeTTL is how long an authorization code can be exchanged for a token.
const codeTTL = time.Minute

type oauthClient struct {
	name, id, secret, profile string
	redirectURIs              []string
}

type authCode struct {
	client      string
	redirectURI string
	challenge   string // PKCE S256 challenge, "" if the client sent none
	expires     time.Time
}

type issued struct {
	caller  Caller
	expires time.Time
}

// oauthStore holds the configured clients and the tokens issued to them.
// Tokens live in memory only, so they stop working when the server restarts
// and clients just ask for a new one.
type oauthStore struct {
	clients []oauthClient
	mu      sync.Mutex
	tokens  map[[32]byte]issued // keyed by SHA-256 of the token
	codes   map[[32]byte]authCode
	now     func() time.Time
}

func newOAuthStore(c *Config) (*oauthStore, error) {
	st := &oauthStore{tokens: map[[32]byte]issued{}, codes: map[[32]byte]authCode{}, now: time.Now}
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

// authenticate checks an ID and secret. It compares against every client with
// no early exit, so timing does not reveal which part matched.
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
	for k, v := range s.tokens { // drop expired tokens
		if now.After(v.expires) {
			delete(s.tokens, k)
		}
	}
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

func oauthError(w http.ResponseWriter, status int, code string) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	if status == http.StatusUnauthorized {
		w.Header().Set("WWW-Authenticate", `Basic realm="resttomcp"`)
	}
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(map[string]string{"error": code})
}

// handleToken implements the OAuth 2.0 client credentials grant. The ID and
// secret come from HTTP Basic auth or from the form body.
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
		id, secret, basic := r.BasicAuth()
		if !basic {
			id, secret = r.PostForm.Get("client_id"), r.PostForm.Get("client_secret")
		}
		c, ok := s.authenticate(id, secret)
		if !ok {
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

func (s *oauthStore) handleMetadata(w http.ResponseWriter, r *http.Request) {
	base := baseURL(r)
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
	base := baseURL(r)
	writeJSON(w, map[string]any{
		"resource":              base + "/mcp",
		"authorization_servers": []string{base},
	})
}

// authCodeEnabled reports whether any client has redirect URIs, which is what
// turns the authorization code flow on.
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

// handleAuthorize starts the authorization code flow. The operator configured
// the client and its redirect URIs, so there is no sign-in page: the request is
// approved if the client ID and redirect URI match the config. The code is
// useless without the client secret (and the PKCE verifier, if a challenge was
// sent), which the client must present at /oauth/token.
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
		// Never redirect to an unregistered URI.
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
	if challenge != "" && q.Get("code_challenge_method") != "S256" {
		back(url.Values{"error": {"invalid_request"}, "error_description": {"only S256 code_challenge_method is supported"}})
		return
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		panic(err)
	}
	code := base64.RawURLEncoding.EncodeToString(raw)
	s.mu.Lock()
	now := s.now()
	for k, v := range s.codes { // drop expired codes
		if now.After(v.expires) {
			delete(s.codes, k)
		}
	}
	s.codes[sha256.Sum256([]byte(code))] = authCode{c.name, redirect, challenge, now.Add(codeTTL)}
	s.mu.Unlock()
	back(url.Values{"code": {code}})
}

// redeem checks an authorization code against the token request and burns it.
// c is the client that authenticated at the token endpoint.
func (s *oauthStore) redeem(c oauthClient, form url.Values) bool {
	key := sha256.Sum256([]byte(form.Get("code")))
	s.mu.Lock()
	ac, ok := s.codes[key]
	delete(s.codes, key) // single use, even when the checks below fail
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
