package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Request logging is controlled by environment variables (see .env.example):
//
//	LOG_REQUESTS  true|false  log every tool call to stdout (default true)
//	LOG_FORMAT    json|text   one JSON object per line, or key=value (default json)
//	LOG_ARGS      true|false  include the tool arguments (default true)
//
// Secrets are never written: known secret values and bearer tokens are
// replaced with *** in the logged arguments, and tokens are never logged.

const maxLoggedArgs = 1024

type RequestLog struct {
	l        *slog.Logger
	json     bool
	withArgs bool
}

// NewRequestLog reads the LOG_* settings. It returns nil when logging is off;
// every method is safe to call on a nil *RequestLog.
func NewRequestLog(w io.Writer, getenv func(string) string) (*RequestLog, error) {
	on, err := envBool(getenv, "LOG_REQUESTS", true)
	if err != nil {
		return nil, err
	}
	withArgs, err := envBool(getenv, "LOG_ARGS", true)
	if err != nil {
		return nil, err
	}
	format := strings.ToLower(getenv("LOG_FORMAT"))
	if format != "" && format != "json" && format != "text" {
		return nil, fmt.Errorf("LOG_FORMAT must be json or text, got %q", format)
	}
	if !on {
		return nil, nil
	}
	rl := &RequestLog{json: format != "text", withArgs: withArgs}
	if rl.json {
		rl.l = slog.New(slog.NewJSONHandler(w, nil))
	} else {
		rl.l = slog.New(slog.NewTextHandler(w, nil))
	}
	return rl, nil
}

func envBool(getenv func(string) string, key string, def bool) (bool, error) {
	v := strings.TrimSpace(getenv(key))
	if v == "" {
		return def, nil
	}
	b, err := strconv.ParseBool(v)
	if err != nil {
		return false, fmt.Errorf("%s must be true or false, got %q", key, v)
	}
	return b, nil
}

// ToolCall records one tool call. agent is the label of the bearer token that
// made it and profile the profile it holds; client is the self-reported MCP client name and version, if any.
func (rl *RequestLog) ToolCall(agent, profile, client, tool string, rawArgs json.RawMessage, secrets []string, r Result, took time.Duration) {
	if rl == nil {
		return
	}
	attrs := []any{
		"agent", agent,
		"profile", profile,
		"client", client,
		"tool", tool,
		"outcome", r.Outcome,
		"status", r.Status,
		"duration_ms", took.Milliseconds(),
	}
	if rl.withArgs {
		attrs = append(attrs, "args", rl.args(rawArgs, secrets))
	}
	if r.IsError {
		attrs = append(attrs, "error", truncate(scrub(r.Text, secrets), 200))
	}
	rl.l.Info("tool_call", attrs...)
}

// ToolDenied records a call to a tool that exists but is not allowed for the
// caller's profile. The caller still sees the plain unknown-tool error.
func (rl *RequestLog) ToolDenied(agent, profile, tool string) {
	if rl == nil {
		return
	}
	rl.l.Warn("tool_denied", "agent", agent, "profile", profile, "tool", tool)
}

// AuthRejected records a request that failed bearer authentication. The
// presented token is never logged.
func (rl *RequestLog) AuthRejected(r *http.Request) {
	if rl == nil {
		return
	}
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		host = r.RemoteAddr
	}
	rl.l.Warn("auth_rejected", "remote", host, "path", r.URL.Path)
}

// args returns the arguments with secrets masked, as raw JSON when it is small
// and valid (so JSON logs nest properly), otherwise as a truncated string.
func (rl *RequestLog) args(raw json.RawMessage, secrets []string) any {
	if len(bytes.TrimSpace(raw)) == 0 {
		return nil
	}
	var buf bytes.Buffer
	if json.Compact(&buf, raw) != nil {
		return truncate(scrub(string(raw), secrets), maxLoggedArgs)
	}
	s := scrub(buf.String(), secrets)
	if len(s) > maxLoggedArgs {
		return truncate(s, maxLoggedArgs)
	}
	if rl.json && json.Valid([]byte(s)) {
		return json.RawMessage(s)
	}
	return s
}

func scrub(s string, secrets []string) string {
	for _, v := range secrets {
		if v != "" {
			s = strings.ReplaceAll(s, v, "***")
		}
	}
	return s
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return strings.ToValidUTF8(s[:n], "") + "…[truncated]"
}

type callerKey struct{}

// Caller is the authenticated agent behind a request and its profile.
type Caller struct{ Agent, Profile string }

// WithCaller returns ctx carrying the authenticated caller.
func WithCaller(ctx context.Context, c Caller) context.Context {
	return context.WithValue(ctx, callerKey{}, c)
}

// callerFrom returns the caller in ctx. A request that needed no token has the
// default profile and no agent name.
func callerFrom(ctx context.Context) Caller {
	if c, ok := ctx.Value(callerKey{}).(Caller); ok {
		return c
	}
	return Caller{Profile: DefaultProfile}
}

// secretValues lists every value that must never reach the log.
func (rt *Runtime) secretValues(header http.Header) []string {
	var out []string
	for _, v := range rt.Secrets {
		out = append(out, v)
	}
	for _, t := range rt.tokens {
		out = append(out, t.token)
	}
	if rt.oauth != nil {
		for _, c := range rt.oauth.clients {
			out = append(out, c.secret)
		}
	}
	for _, s := range rt.Cfg.Secrets {
		if s.ClientHeader != "" {
			out = append(out, header.Get(s.ClientHeader))
		}
	}
	return out
}
