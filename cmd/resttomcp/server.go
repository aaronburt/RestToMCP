package main

import (
	"context"
	"crypto/subtle"
	"net"
	"net/http"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func (rt *Runtime) MCPServer() *mcp.Server {
	s := mcp.NewServer(&mcp.Implementation{Name: rt.Cfg.Server.Name, Version: version},
		&mcp.ServerOptions{Instructions: rt.Cfg.Instructions})
	for _, t := range rt.Tools {
		s.AddTool(&mcp.Tool{
			Name:        t.Cfg.Name,
			Description: t.Cfg.Description,
			InputSchema: t.Cfg.inputSchema(),
		}, func(ctx context.Context, req *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
			var header http.Header
			if req.Extra != nil {
				header = req.Extra.Header
			}
			start := time.Now()
			r := rt.Call(ctx, t, req.Params.Arguments, header)
			if rt.Log != nil {
				rt.Log.ToolCall(agentFrom(ctx), clientName(req.ClientInfo()), t.Cfg.Name,
					req.Params.Arguments, rt.secretValues(header), r, time.Since(start))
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

func (rt *Runtime) Handler() http.Handler {
	srv := rt.MCPServer()
	mcpH := mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return srv },
		&mcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true})

	mux := http.NewServeMux()
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { w.Write([]byte("ok\n")) })
	mux.Handle("/mcp", rt.auth(mcpH))
	return mux
}

func (rt *Runtime) auth(next http.Handler) http.Handler {
	if len(rt.tokens) == 0 {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got := []byte(r.Header.Get("Authorization"))
		agent, ok := "", false
		for _, t := range rt.tokens { // no early exit, so timing doesn't reveal which matched
			if subtle.ConstantTimeCompare(got, []byte("Bearer "+t.token)) == 1 {
				agent, ok = t.name, true
			}
		}
		if !ok {
			rt.Log.AuthRejected(r)
			w.Header().Set("WWW-Authenticate", "Bearer")
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		next.ServeHTTP(w, r.WithContext(WithAgent(r.Context(), agent)))
	})
}

// clientName formats the client's self-reported name and version, or "" if it
// sent none. Stateless HTTP only learns it from clients that send it with each
// request, so the agent (token) label is the dependable identity.
func clientName(c *mcp.Implementation) string {
	switch {
	case c == nil:
		return ""
	case c.Version == "":
		return c.Name
	}
	return c.Name + "/" + c.Version
}

func isLoopback(addr string) bool {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func needsToken(listen string) bool { return !isLoopback(listen) }
