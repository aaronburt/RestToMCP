package main

import (
	"context"
	"crypto/subtle"
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func (rt *Runtime) MCPServer(profile string) *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: rt.Cfg.Server.Name, Version: version},
		&mcp.ServerOptions{Instructions: rt.Cfg.Instructions})
	s.AddReceivingMiddleware(rt.logDenied(profile))
	for _, t := range rt.Tools {
		if !t.Cfg.allows(profile) {
			continue
		}
		s.AddTool(&mcp.Tool{
			Name:        t.Cfg.Name,
			Description: t.Cfg.Description,
			InputSchema: t.Cfg.inputSchema(),
			Annotations: t.Cfg.annotations(),
		}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			var header http.Header
			if req.Extra != nil {
				header = req.Extra.Header
			}
			start := time.Now()
			r := rt.Call(ctx, t, req.Params.Arguments, header)
			took := time.Since(start)
			caller := callerFrom(ctx)
			rt.Metrics.RecordCall(t.Cfg.Name, caller.Agent, r, took)
			rt.recordRecent(caller, t.Cfg.Name, req.Params.Arguments, rt.secretValues(header), r, took)
			if rt.Log != nil {
				rt.Log.ToolCall(caller.Agent, caller.Profile, clientName(req.ClientInfo()), t.Cfg.Name,
					req.Params.Arguments, rt.secretValues(header), r, took)
			}
			out := &mcp.CallToolResult{
				Content: []mcp.Content{&mcp.TextContent{Text: r.Text}},
				IsError: r.IsError,
			}
			if r.Structured != nil {
				out.StructuredContent = r.Structured
			}
			return out, nil
		})
	}
	return s
}

func (rt *Runtime) logDenied(profile string) mcp.Middleware {
	return func(next mcp.MethodHandler) mcp.MethodHandler {
		return func(ctx context.Context, method string, req mcp.Request) (mcp.Result, error) {
			if r, ok := req.(*mcp.CallToolRequest); ok && method == "tools/call" && r.Params != nil {
				if t, exists := rt.Tools[r.Params.Name]; exists && !t.Cfg.allows(profile) {
					agent := callerFrom(ctx).Agent
					rt.Metrics.RecordDenied(t.Cfg.Name, agent)
					rt.Log.ToolDenied(agent, profile, t.Cfg.Name)
				}
			}
			return next(ctx, method, req)
		}
	}
}

const maxRequestBytes = 1 << 20

func (rt *Runtime) baseURL(r *http.Request) string {
	if rt.Cfg.Server.PublicURL != "" {
		return rt.Cfg.Server.PublicURL
	}
	return baseURL(r)
}

func baseURL(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil || r.Header.Get("X-Forwarded-Proto") == "https" {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}

func (rt *Runtime) Handler() http.Handler {
	servers := map[string]*mcp.Server{}
	for _, p := range rt.Cfg.Profiles() {
		servers[p] = rt.MCPServer(p)
	}
	mcpH := mcp.NewStreamableHTTPHandler(func(r *http.Request) *mcp.Server { return servers[callerFrom(r.Context()).Profile] },
		&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok\n")) })
	if rt.metricsToken != "" {
		mux.HandleFunc("/metrics", rt.metricsHandler)
	}
	if rt.adminToken != "" {
		mux.HandleFunc("/admin", rt.adminHandler)
		mux.HandleFunc("/admin/api/state", rt.adminHandler)
	}
	if rt.oauth != nil {
		mux.HandleFunc("/oauth/token", rt.oauth.handleToken(rt))
		if rt.oauth.authCodeEnabled() {
			mux.HandleFunc("/oauth/authorize", rt.oauth.handleAuthorize)
		}
		mux.HandleFunc("/.well-known/oauth-authorization-server", rt.oauth.handleMetadata)
		mux.HandleFunc("/.well-known/oauth-protected-resource", rt.oauth.handleResource)
	}
	mux.Handle("/mcp", rt.auth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, maxRequestBytes)
		mcpH.ServeHTTP(w, r)
	})))
	return mux
}

func (rt *Runtime) auth(next http.Handler) http.Handler {
	if len(rt.tokens) == 0 && rt.oauth == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got := []byte(r.Header.Get("Authorization"))
		caller, ok := Caller{}, false
		for _, t := range rt.tokens {
			if subtle.ConstantTimeCompare(got, []byte("Bearer "+t.token)) == 1 {
				caller, ok = Caller{Agent: t.name, Profile: t.profile}, true
			}
		}
		if !ok && rt.oauth != nil {
			if tok, found := strings.CutPrefix(string(got), "Bearer "); found {
				caller, ok = rt.oauth.lookup(tok)
			}
		}
		if !ok {
			rt.Metrics.RecordAuthRejected(r.URL.Path)
			rt.Log.AuthRejected(r)
			challenge := "Bearer"
			if rt.oauth != nil {
				challenge = `Bearer resource_metadata="` + rt.baseURL(r) + `/.well-known/oauth-protected-resource"`
			}
			w.Header().Set("WWW-Authenticate", challenge)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r.WithContext(WithCaller(r.Context(), caller)))
	})
}

func clientName(c *mcp.Implementation) string {
	switch {
	case c == nil:
		return ""
	case c.Version == "":
		return c.Name
	}
	return c.Name + "/" + c.Version
}

func isLoopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func isLoopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	return isLoopbackHost(host)
}

func needsToken(listen string) bool { return !isLoopback(listen) }

func checkAuth(listen string, haveTokens, unsafeNoAuth bool) error {
	if needsToken(listen) && !haveTokens && !unsafeNoAuth {
		return fmt.Errorf("listening on %s needs server.bearer_token, server.agents or server.clients; set one, listen on 127.0.0.1, or (if something else in front authenticates callers) set server.unsafe_no_auth: true", listen)
	}
	return nil
}
