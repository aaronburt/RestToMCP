package main

import (
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"unicode/utf8"
)

func (p *ParamCfg) norm(v any) (any, error) {
	switch p.Type {
	case "string":
		s, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf("must be a string")
		}
		return s, nil
	case "boolean":
		b, ok := v.(bool)
		if !ok {
			return nil, fmt.Errorf("must be a boolean")
		}
		return b, nil
	case "integer", "number":
		var f float64
		switch n := v.(type) {
		case json.Number:
			x, err := n.Float64()
			if err != nil {
				return nil, fmt.Errorf("must be a number")
			}
			f = x
		case int:
			f = float64(n)
		case int64:
			f = float64(n)
		case float64:
			f = n
		default:
			return nil, fmt.Errorf("must be a %s", p.Type)
		}
		if math.IsNaN(f) || math.IsInf(f, 0) {
			return nil, fmt.Errorf("must be a finite number")
		}
		if p.Type == "integer" {
			if f != math.Trunc(f) || math.Abs(f) > 1<<53 {
				return nil, fmt.Errorf("must be an integer")
			}
			return int64(f), nil
		}
		return f, nil
	}
	return nil, fmt.Errorf("unknown type")
}

func (p *ParamCfg) checkNorm(v any) (any, error) {
	n, err := p.norm(v)
	if err != nil {
		return nil, err
	}
	switch x := n.(type) {
	case string:
		l := utf8.RuneCountInString(x)
		if p.MinLength != nil && l < *p.MinLength {
			return nil, fmt.Errorf("must be at least %d characters", *p.MinLength)
		}
		if p.MaxLength != nil && l > *p.MaxLength {
			return nil, fmt.Errorf("must be at most %d characters", *p.MaxLength)
		}
		if len(p.Enum) > 0 && !slices.Contains(p.Enum, x) {
			return nil, fmt.Errorf("must be one of %v", p.Enum)
		}
		if p.re != nil && !p.re.MatchString(x) {
			return nil, fmt.Errorf("does not match the allowed format")
		}
	case int64:
		if err := p.checkRange(float64(x)); err != nil {
			return nil, err
		}
	case float64:
		if err := p.checkRange(x); err != nil {
			return nil, err
		}
	}
	return n, nil
}

func (p *ParamCfg) check(v any) error {
	_, err := p.checkNorm(v)
	return err
}

func (p *ParamCfg) checkRange(f float64) error {
	if p.Min != nil && f < *p.Min {
		return fmt.Errorf("must be at least %v", *p.Min)
	}
	if p.Max != nil && f > *p.Max {
		return fmt.Errorf("must be at most %v", *p.Max)
	}
	return nil
}

func (p *ParamCfg) schema() map[string]any {
	s := map[string]any{"type": p.Type}
	if p.Description != "" {
		s["description"] = p.Description
	}
	if len(p.Enum) > 0 {
		s["enum"] = p.Enum
	}
	if p.Pattern != "" {
		s["pattern"] = p.Pattern
	}
	if p.MinLength != nil {
		s["minLength"] = *p.MinLength
	}
	if p.MaxLength != nil {
		s["maxLength"] = *p.MaxLength
	}
	if p.Min != nil {
		s["minimum"] = *p.Min
	}
	if p.Max != nil {
		s["maximum"] = *p.Max
	}
	if p.Default != nil {
		s["default"] = p.Default
	}
	return s
}

func (t *ToolCfg) inputSchema() map[string]any {
	props := map[string]any{}
	required := []string{}
	for name, p := range t.Params {
		props[name] = p.schema()
		if p.Required {
			required = append(required, name)
		}
	}
	slices.Sort(required)
	s := map[string]any{"type": "object", "properties": props, "additionalProperties": false}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

func (t *ToolCfg) validateArgs(args map[string]any) (map[string]any, error) {
	out := map[string]any{}
	for k := range args {
		if _, ok := t.Params[k]; !ok {
			return nil, fmt.Errorf("unknown argument %q", k)
		}
	}
	for name, p := range t.Params {
		v, ok := args[name]
		if !ok || v == nil {
			if p.Default != nil {
				v = p.Default
			} else if p.Required {
				return nil, fmt.Errorf("missing required argument %q", name)
			} else {
				continue
			}
		}
		n, err := p.checkNorm(v)
		if err != nil {
			return nil, fmt.Errorf("argument %q %v", name, err)
		}
		out[name] = n
	}
	return out, nil
}
