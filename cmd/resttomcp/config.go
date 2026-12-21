package main

import (
	"fmt"
	"net/url"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"gopkg.in/yaml.v3"
)

type Source struct {
	Env          string `yaml:"env"`
	File         string `yaml:"file"`
	ClientHeader string `yaml:"client_header"`
}

type Config struct {
	Version      int    `yaml:"version"`
	Instructions string `yaml:"instructions"`
	Server       ServerCfg
	Defaults     Defaults
	Secrets      map[string]Source `yaml:"secrets"`
	Tools        []ToolCfg         `yaml:"tools"`
}

type ServerCfg struct {
	Name          string               `yaml:"name"`
	Listen        string               `yaml:"listen"`
	PublicURL     string               `yaml:"public_url"`
	BearerToken   *Source              `yaml:"bearer_token"`
	MetricsToken  *Source              `yaml:"metrics_token"`
	AdminToken    *Source              `yaml:"admin_token"`
	AdminShowArgs bool                 `yaml:"admin_show_args"`
	Agents        map[string]AgentCfg  `yaml:"agents"`
	Clients       map[string]ClientCfg `yaml:"clients"`
	UnsafeNoAuth  bool                 `yaml:"unsafe_no_auth"`
}

type AgentCfg struct {
	Source            `yaml:",inline"`
	Profile           string `yaml:"profile"`
	RequestsPerMinute int    `yaml:"requests_per_minute"`
	RequestsPerHour   int    `yaml:"requests_per_hour"`
}

type ClientCfg struct {
	ClientID          string   `yaml:"client_id"`
	Secret            Source   `yaml:"client_secret"`
	Profile           string   `yaml:"profile"`
	RequestsPerMinute int      `yaml:"requests_per_minute"`
	RequestsPerHour   int      `yaml:"requests_per_hour"`
	RedirectURIs      []string `yaml:"redirect_uris"`
}

const DefaultProfile = "default"

type Defaults struct {
	Timeout           time.Duration `yaml:"timeout"`
	MaxResponseBytes  int           `yaml:"max_response_bytes"`
	RequestsPerMinute int           `yaml:"requests_per_minute"`
	RequestsPerHour   int           `yaml:"requests_per_hour"`
	CacheTTL          time.Duration `yaml:"cache_ttl"`
	Retries           int           `yaml:"retries"`
}

type ToolCfg struct {
	Name              string               `yaml:"name"`
	Description       string               `yaml:"description"`
	Profiles          []string             `yaml:"profiles"`
	Timeout           *time.Duration       `yaml:"timeout"`
	MaxResponseBytes  *int                 `yaml:"max_response_bytes"`
	RequestsPerMinute *int                 `yaml:"requests_per_minute"`
	RequestsPerHour   *int                 `yaml:"requests_per_hour"`
	CacheTTL          *time.Duration       `yaml:"cache_ttl"`
	Retries           *int                 `yaml:"retries"`
	Hints             HintsCfg             `yaml:"hints"`
	Params            map[string]*ParamCfg `yaml:"params"`
	Request           RequestCfg           `yaml:"request"`
	Response          ResponseCfg          `yaml:"response"`
}

// HintsCfg overrides the MCP tool annotations that are otherwise derived from
// the request method. Clients use them to decide when to ask the user first.
type HintsCfg struct {
	ReadOnly    *bool `yaml:"read_only"`
	Destructive *bool `yaml:"destructive"`
	Idempotent  *bool `yaml:"idempotent"`
	OpenWorld   *bool `yaml:"open_world"`
}

type ParamCfg struct {
	Type        string   `yaml:"type"`
	Description string   `yaml:"description"`
	Required    bool     `yaml:"required"`
	Default     any      `yaml:"default"`
	Enum        []string `yaml:"enum"`
	Pattern     string   `yaml:"pattern"`
	MinLength   *int     `yaml:"min_length"`
	MaxLength   *int     `yaml:"max_length"`
	Min         *float64 `yaml:"min"`
	Max         *float64 `yaml:"max"`

	re *regexp.Regexp
}

type RequestCfg struct {
	Method  string            `yaml:"method"`
	URL     string            `yaml:"url"`
	Query   map[string]string `yaml:"query"`
	Headers map[string]string `yaml:"headers"`
	Body    map[string]any    `yaml:"body"`
}

type ResponseCfg struct {
	Pick string `yaml:"pick"`
}

var toolNameRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
var agentNameRe = toolNameRe
var profileNameRe = toolNameRe
var templateNameRe = regexp.MustCompile(`^[A-Za-z0-9_]+$`)

func LoadConfig(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return ParseConfig(data, path)
}

func ParseConfig(data []byte, name string) (*Config, error) {
	var c Config
	dec := yaml.NewDecoder(strings.NewReader(string(data)))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	if err := c.validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", name, err)
	}
	return &c, nil
}

func (c *Config) validate() error {
	if c.Version != 1 {
		return fmt.Errorf("version must be 1")
	}
	if c.Server.Name == "" {
		c.Server.Name = "resttomcp"
	}
	if c.Server.Listen == "" {
		c.Server.Listen = "127.0.0.1:8080"
	}
	if c.Server.PublicURL != "" {
		u, err := url.Parse(c.Server.PublicURL)
		if err != nil || !u.IsAbs() || u.Host == "" || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || (u.Scheme != "https" && !isLocalhostURL(c.Server.PublicURL)) {
			return fmt.Errorf("server.public_url %q must be an absolute https URL (http only for localhost) with no query or fragment", c.Server.PublicURL)
		}
		c.Server.PublicURL = strings.TrimRight(c.Server.PublicURL, "/")
	}
	if c.Defaults.Timeout == 0 {
		c.Defaults.Timeout = 10 * time.Second
	}
	if c.Defaults.MaxResponseBytes == 0 {
		c.Defaults.MaxResponseBytes = 65536
	}
	if c.Defaults.Timeout < 0 || c.Defaults.MaxResponseBytes < 0 {
		return fmt.Errorf("defaults: timeout and max_response_bytes cannot be negative")
	}
	if c.Defaults.RequestsPerMinute < 0 || c.Defaults.RequestsPerHour < 0 {
		return fmt.Errorf("defaults: rate limits cannot be negative")
	}
	if c.Defaults.CacheTTL < 0 {
		return fmt.Errorf("defaults: cache_ttl cannot be negative")
	}
	if c.Defaults.Retries < 0 {
		return fmt.Errorf("defaults: retries cannot be negative")
	}
	for name, s := range c.Secrets {
		if !templateNameRe.MatchString(name) {
			return fmt.Errorf("secret %q: name must contain only letters, digits or _", name)
		}
		if err := s.check(); err != nil {
			return fmt.Errorf("secret %s: %w", name, err)
		}
	}
	if c.Server.BearerToken != nil {
		if err := c.Server.BearerToken.check(); err != nil {
			return fmt.Errorf("server.bearer_token: %w", err)
		}
		if c.Server.BearerToken.ClientHeader != "" {
			return fmt.Errorf("server.bearer_token: use env or file")
		}
	}
	if c.Server.MetricsToken != nil {
		if err := c.Server.MetricsToken.check(); err != nil {
			return fmt.Errorf("server.metrics_token: %w", err)
		}
		if c.Server.MetricsToken.ClientHeader != "" {
			return fmt.Errorf("server.metrics_token: use env or file")
		}
	}
	if c.Server.AdminToken != nil {
		if err := c.Server.AdminToken.check(); err != nil {
			return fmt.Errorf("server.admin_token: %w", err)
		}
		if c.Server.AdminToken.ClientHeader != "" {
			return fmt.Errorf("server.admin_token: use env or file")
		}
	}
	if c.Server.AdminShowArgs && c.Server.AdminToken == nil {
		return fmt.Errorf("server.admin_show_args needs server.admin_token")
	}
	if c.Server.UnsafeNoAuth && (c.Server.BearerToken != nil || len(c.Server.Agents) > 0 || len(c.Server.Clients) > 0) {
		return fmt.Errorf("server.unsafe_no_auth cannot be combined with bearer_token, agents or clients; remove one or the other")
	}
	for name, a := range c.Server.Agents {
		s := a.Source
		if !agentNameRe.MatchString(name) {
			return fmt.Errorf("server.agents: name %q must be 1-64 letters, digits, _ or -", name)
		}
		if err := s.check(); err != nil {
			return fmt.Errorf("server.agents.%s: %w", name, err)
		}
		if s.ClientHeader != "" {
			return fmt.Errorf("server.agents.%s: use env or file", name)
		}
		if a.RequestsPerMinute < 0 || a.RequestsPerHour < 0 {
			return fmt.Errorf("server.agents.%s: rate limits cannot be negative", name)
		}
		if a.Profile != "" && !profileNameRe.MatchString(a.Profile) {
			return fmt.Errorf("server.agents.%s: profile %q must be 1-64 letters, digits, _ or -", name, a.Profile)
		}
	}
	ids := map[string]string{}
	for name, cl := range c.Server.Clients {
		if !agentNameRe.MatchString(name) {
			return fmt.Errorf("server.clients: name %q must be 1-64 letters, digits, _ or -", name)
		}
		if _, dup := c.Server.Agents[name]; dup {
			return fmt.Errorf("server.clients.%s: name already used by an agent", name)
		}
		if cl.ClientID == "" || strings.ContainsAny(cl.ClientID, ": \t\r\n") {
			return fmt.Errorf("server.clients.%s: client_id is required and cannot contain a colon or whitespace", name)
		}
		if other, dup := ids[cl.ClientID]; dup {
			return fmt.Errorf("server.clients.%s: client_id already used by %s", name, other)
		}
		ids[cl.ClientID] = name
		if err := cl.Secret.check(); err != nil {
			return fmt.Errorf("server.clients.%s.client_secret: %w", name, err)
		}
		if cl.Secret.ClientHeader != "" {
			return fmt.Errorf("server.clients.%s.client_secret: use env or file", name)
		}
		if cl.RequestsPerMinute < 0 || cl.RequestsPerHour < 0 {
			return fmt.Errorf("server.clients.%s: rate limits cannot be negative", name)
		}
		for _, ru := range cl.RedirectURIs {
			u, err := url.Parse(ru)
			if err != nil || !u.IsAbs() || u.Host == "" || u.Fragment != "" || (u.Scheme != "https" && !isLocalhostURL(ru)) {
				return fmt.Errorf("server.clients.%s: redirect_uris entry %q must be an absolute https URL (http only for localhost) with no fragment", name, ru)
			}
		}
		if cl.Profile != "" && !profileNameRe.MatchString(cl.Profile) {
			return fmt.Errorf("server.clients.%s: profile %q must be 1-64 letters, digits, _ or -", name, cl.Profile)
		}
	}
	if len(c.Tools) == 0 {
		return fmt.Errorf("no tools defined")
	}
	seen := map[string]bool{}
	for i := range c.Tools {
		t := &c.Tools[i]
		if !toolNameRe.MatchString(t.Name) {
			return fmt.Errorf("tool %q: name must be 1-64 letters, digits, _ or -", t.Name)
		}
		if seen[t.Name] {
			return fmt.Errorf("tool %q defined twice", t.Name)
		}
		seen[t.Name] = true
		if err := t.validate(c); err != nil {
			return fmt.Errorf("tool %s: %w", t.Name, err)
		}
	}
	return nil
}

func (c *Config) Profiles() []string {
	set := map[string]bool{DefaultProfile: true}
	for _, a := range c.Server.Agents {
		if a.Profile != "" {
			set[a.Profile] = true
		}
	}
	for _, cl := range c.Server.Clients {
		if cl.Profile != "" {
			set[cl.Profile] = true
		}
	}
	out := make([]string, 0, len(set))
	for p := range set {
		out = append(out, p)
	}
	sort.Strings(out)
	return out
}

func (c *Config) Hidden() []string {
	var out []string
	for _, t := range c.Tools {
		if len(t.Profiles) == 0 {
			out = append(out, t.Name)
		}
	}
	return out
}

func (t *ToolCfg) allows(profile string) bool { return slices.Contains(t.Profiles, profile) }

func (s Source) check() error {
	n := 0
	for _, v := range []string{s.Env, s.File, s.ClientHeader} {
		if v != "" {
			n++
		}
	}
	if n != 1 {
		return fmt.Errorf("set exactly one of env, file, client_header")
	}
	return nil
}

func (t *ToolCfg) validate(c *Config) error {
	if t.Description == "" {
		return fmt.Errorf("description is required")
	}
	known := c.Profiles()
	for _, p := range t.Profiles {
		if !slices.Contains(known, p) {
			return fmt.Errorf("unknown profile %q (profiles in use: %s)", p, strings.Join(known, ", "))
		}
	}
	if t.Timeout != nil && *t.Timeout <= 0 {
		return fmt.Errorf("timeout must be greater than zero")
	}
	if t.MaxResponseBytes != nil && *t.MaxResponseBytes <= 0 {
		return fmt.Errorf("max_response_bytes must be greater than zero")
	}
	for _, p := range []*int{t.RequestsPerMinute, t.RequestsPerHour} {
		if p != nil && *p < 0 {
			return fmt.Errorf("rate limits cannot be negative")
		}
	}
	if t.CacheTTL != nil && *t.CacheTTL < 0 {
		return fmt.Errorf("cache_ttl cannot be negative")
	}
	if t.Retries != nil && *t.Retries < 0 {
		return fmt.Errorf("retries cannot be negative")
	}
	for name, p := range t.Params {
		if !templateNameRe.MatchString(name) {
			return fmt.Errorf("param %q: name must contain only letters, digits or _", name)
		}
		if p == nil {
			return fmt.Errorf("param %s is empty", name)
		}
		if err := p.validate(); err != nil {
			return fmt.Errorf("param %s: %w", name, err)
		}
	}
	r := &t.Request
	r.Method = strings.ToUpper(r.Method)
	switch r.Method {
	case "GET", "POST", "PUT", "PATCH", "DELETE":
	default:
		return fmt.Errorf("request.method must be GET, POST, PUT, PATCH or DELETE")
	}
	if t.Hints.ReadOnly != nil && *t.Hints.ReadOnly {
		if r.Method != "GET" && r.Method != "POST" {
			return fmt.Errorf("hints.read_only is only allowed on GET and POST tools")
		}
		if t.Hints.Destructive != nil && *t.Hints.Destructive {
			return fmt.Errorf("hints.read_only and hints.destructive cannot both be true")
		}
	}
	if t.Retries != nil && *t.Retries > 0 && r.Method != "GET" {
		return fmt.Errorf("retries only applies to GET requests")
	}
	if len(r.Body) > 0 && r.Method == "GET" {
		return fmt.Errorf("a GET request cannot have a body")
	}
	rest, ok := strings.CutPrefix(r.URL, "https://")
	if !ok {
		rest, ok = strings.CutPrefix(r.URL, "http://")
	}
	if !ok {
		return fmt.Errorf("request.url must start with http:// or https://")
	}
	authority := rest
	if i := strings.IndexAny(rest, "/?#"); i >= 0 {
		authority = rest[:i]
	}
	if authority == "" || strings.Contains(authority, "{{") {
		return fmt.Errorf("request.url host must be written out, not templated")
	}
	pu, err := url.Parse(phRe.ReplaceAllString(r.URL, "ph"))
	if err != nil || pu.Host == "" {
		return fmt.Errorf("request.url is not a valid URL")
	}
	var all []string
	all = append(all, r.URL)
	for _, v := range r.Query {
		all = append(all, v)
	}
	for _, v := range r.Headers {
		all = append(all, v)
	}
	collectStrings(r.Body, &all)
	for _, s := range all {
		for _, ph := range placeholders(s) {
			switch ph.ns {
			case "params":
				if _, ok := t.Params[ph.name]; !ok {
					return fmt.Errorf("template uses undefined param %q", ph.name)
				}
			case "secrets":
				if _, ok := c.Secrets[ph.name]; !ok {
					return fmt.Errorf("template uses undefined secret %q", ph.name)
				}
			}
		}
	}
	return nil
}

func (p *ParamCfg) validate() error {
	switch p.Type {
	case "string", "integer", "number", "boolean":
	default:
		return fmt.Errorf("type must be string, integer, number or boolean")
	}
	if p.Type != "string" {
		if p.Pattern != "" || len(p.Enum) > 0 || p.MinLength != nil || p.MaxLength != nil {
			return fmt.Errorf("pattern, enum, min_length and max_length only apply to strings")
		}
	}
	if p.Type != "integer" && p.Type != "number" {
		if p.Min != nil || p.Max != nil {
			return fmt.Errorf("min and max only apply to integers and numbers")
		}
	}
	if p.MinLength != nil && *p.MinLength < 0 {
		return fmt.Errorf("min_length cannot be negative")
	}
	if p.MaxLength != nil && *p.MaxLength < 0 {
		return fmt.Errorf("max_length cannot be negative")
	}
	if p.MinLength != nil && p.MaxLength != nil && *p.MinLength > *p.MaxLength {
		return fmt.Errorf("min_length cannot be greater than max_length")
	}
	if p.Min != nil && p.Max != nil && *p.Min > *p.Max {
		return fmt.Errorf("min cannot be greater than max")
	}
	if p.Pattern != "" {
		re, err := regexp.Compile(p.Pattern)
		if err != nil {
			return fmt.Errorf("bad pattern: %w", err)
		}
		p.re = re
	}
	if p.Default != nil {
		if err := p.check(p.Default); err != nil {
			return fmt.Errorf("default is invalid: %w", err)
		}
	}
	return nil
}

func collectStrings(v any, out *[]string) {
	switch x := v.(type) {
	case string:
		*out = append(*out, x)
	case map[string]any:
		for _, e := range x {
			collectStrings(e, out)
		}
	case []any:
		for _, e := range x {
			collectStrings(e, out)
		}
	}
}

// annotations builds the MCP tool hints. Defaults come from the request
// method: GET is read-only, PUT and DELETE are destructive but idempotent,
// POST and PATCH are destructive and not idempotent (the MCP default). Any
// field set under `hints:` wins. Every tool talks to an external API, so
// open_world defaults to true.
func (t *ToolCfg) annotations() *mcp.ToolAnnotations {
	h := t.Hints
	readOnly := t.Request.Method == "GET"
	idempotent := t.Request.Method == "GET" || t.Request.Method == "PUT" || t.Request.Method == "DELETE"
	if h.ReadOnly != nil {
		readOnly = *h.ReadOnly
	}
	if h.Idempotent != nil {
		idempotent = *h.Idempotent
	}
	destructive := !readOnly
	if h.Destructive != nil {
		destructive = *h.Destructive && !readOnly
	}
	openWorld := true
	if h.OpenWorld != nil {
		openWorld = *h.OpenWorld
	}
	return &mcp.ToolAnnotations{
		ReadOnlyHint:    readOnly,
		DestructiveHint: &destructive,
		IdempotentHint:  idempotent,
		OpenWorldHint:   &openWorld,
	}
}
