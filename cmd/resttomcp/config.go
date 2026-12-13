package main

import (
	"fmt"
	"os"
	"regexp"
	"strings"
	"time"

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
	Name        string  `yaml:"name"`
	Listen      string  `yaml:"listen"`
	BearerToken *Source `yaml:"bearer_token"`
	// Agents gives each agent its own bearer token, so the request log can say
	// which one made a call. The map key is the agent's name.
	Agents map[string]Source `yaml:"agents"`
}

type Defaults struct {
	Timeout           time.Duration `yaml:"timeout"`
	MaxResponseBytes  int           `yaml:"max_response_bytes"`
	RequestsPerMinute int           `yaml:"requests_per_minute"`
	RequestsPerHour   int           `yaml:"requests_per_hour"`
}

type ToolCfg struct {
	Name              string               `yaml:"name"`
	Description       string               `yaml:"description"`
	RequestsPerMinute *int                 `yaml:"requests_per_minute"`
	RequestsPerHour   *int                 `yaml:"requests_per_hour"`
	Params            map[string]*ParamCfg `yaml:"params"`
	Request           RequestCfg           `yaml:"request"`
	Response          ResponseCfg          `yaml:"response"`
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

func LoadConfig(path string) (*Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var c Config
	dec := yaml.NewDecoder(strings.NewReader(string(data)))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if err := c.validate(); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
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
	if c.Defaults.Timeout == 0 {
		c.Defaults.Timeout = 10 * time.Second
	}
	if c.Defaults.MaxResponseBytes == 0 {
		c.Defaults.MaxResponseBytes = 65536
	}
	if c.Defaults.RequestsPerMinute < 0 || c.Defaults.RequestsPerHour < 0 {
		return fmt.Errorf("defaults: rate limits cannot be negative")
	}
	for name, s := range c.Secrets {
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
	for name, s := range c.Server.Agents {
		if !agentNameRe.MatchString(name) {
			return fmt.Errorf("server.agents: name %q must be 1-64 letters, digits, _ or -", name)
		}
		if err := s.check(); err != nil {
			return fmt.Errorf("server.agents.%s: %w", name, err)
		}
		if s.ClientHeader != "" {
			return fmt.Errorf("server.agents.%s: use env or file", name)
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
	for _, p := range []*int{t.RequestsPerMinute, t.RequestsPerHour} {
		if p != nil && *p < 0 {
			return fmt.Errorf("rate limits cannot be negative")
		}
	}
	for name, p := range t.Params {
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
	host, _, _ := strings.Cut(rest, "/")
	if host == "" || strings.Contains(host, "{{") {
		return fmt.Errorf("request.url host must be written out, not templated")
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
	if p.Pattern != "" {
		if p.Type != "string" {
			return fmt.Errorf("pattern only applies to strings")
		}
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
