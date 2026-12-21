package main

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"
)

var phRe = regexp.MustCompile(`\{\{\s*(params|secrets)\.([A-Za-z0-9_]+)\s*\}\}`)

type placeholder struct{ ns, name, raw string }

func placeholders(s string) []placeholder {
	var out []placeholder
	for _, m := range phRe.FindAllStringSubmatch(s, -1) {
		out = append(out, placeholder{m[1], m[2], m[0]})
	}
	return out
}

type Values struct {
	Params  map[string]any
	Secrets map[string]string
}

func (v *Values) render(s string, escape func(string) string) (out string, ok bool) {
	ok = true
	out = phRe.ReplaceAllStringFunc(s, func(raw string) string {
		m := phRe.FindStringSubmatch(raw)
		var val string
		if m[1] == "secrets" {
			val = v.Secrets[m[2]]
		} else {
			p, has := v.Params[m[2]]
			if !has {
				ok = false
				return ""
			}
			val = fmt.Sprint(p)
		}
		if escape != nil {
			val = escape(val)
		}
		return val
	})
	return out, ok
}

// renderURL fills in a request.url template. Values are escaped for where they
// land: as a path segment before the first "?", as a query component after it.
// Path escaping leaves "&", "=" and "+" alone, so without the second mode a
// param in an inline query string could add or override query parameters.
func (v *Values) renderURL(s string) string {
	path, query, hasQuery := strings.Cut(s, "?")
	out, _ := v.render(path, escapePathSegment)
	if hasQuery {
		q, _ := v.render(query, url.QueryEscape)
		out += "?" + q
	}
	return out
}

func (v *Values) renderBody(x any) (any, bool) {
	switch t := x.(type) {
	case string:
		if m := phRe.FindStringSubmatch(t); m != nil && strings.TrimSpace(t) == m[0] {
			if m[1] == "secrets" {
				return v.Secrets[m[2]], true
			}
			p, has := v.Params[m[2]]
			return p, has
		}
		return v.render(t, nil)
	case map[string]any:
		out := map[string]any{}
		for k, e := range t {
			if r, ok := v.renderBody(e); ok {
				out[k] = r
			}
		}
		return out, true
	case []any:
		out := []any{}
		for _, e := range t {
			if r, ok := v.renderBody(e); ok {
				out = append(out, r)
			}
		}
		return out, true
	}
	return x, true
}
