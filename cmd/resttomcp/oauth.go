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
	"sort"
	"sync"
	"time"
)

// tokenTTL is how long a token from /oauth/token stays valid.
const tokenTTL = time.Hour

type oauthClient struct {
	name, id, secret, profile string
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
	now     func() time.Time
}

func newOAuthStore(c *Config) (*oauthStore, error) {
	st := &oauthStore{tokens: map[[32]byte]issued{}, now: time.Now}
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
		st.clients = append(st.clients, oauthClient{name: n, id: cl.ClientID, secret: v, profile: cmp.Or(cl.Profile, DefaultProfile)})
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
		if r.PostForm.Get("grant_type") != "client_credentials" {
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
	writeJSON(w, map[string]any{
		"issuer":                                base,
		"token_endpoint":                        base + "/oauth/token",
		"grant_types_supported":                 []string{"client_credentials"},
		"token_endpoint_auth_methods_supported": []string{"client_secret_basic", "client_secret_post"},
		"response_types_supported":              []string{},
	})
}

func (s *oauthStore) handleResource(w http.ResponseWriter, r *http.Request) {
	base := baseURL(r)
	writeJSON(w, map[string]any{
		"resource":              base + "/mcp",
		"authorization_servers": []string{base},
	})
}
