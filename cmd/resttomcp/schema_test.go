package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/google/jsonschema-go/jsonschema"
	"gopkg.in/yaml.v3"
)

const schemaPath = "../../schema/resttomcp.schema.json"

func loadSchema(t *testing.T) (*jsonschema.Resolved, map[string]any) {
	t.Helper()
	raw, err := os.ReadFile(schemaPath)
	if err != nil {
		t.Fatal(err)
	}
	var s jsonschema.Schema
	if err := json.Unmarshal(raw, &s); err != nil {
		t.Fatalf("schema is not valid JSON Schema: %v", err)
	}
	rs, err := s.Resolve(nil)
	if err != nil {
		t.Fatalf("schema does not resolve: %v", err)
	}
	var generic map[string]any
	if err := json.Unmarshal(raw, &generic); err != nil {
		t.Fatal(err)
	}
	return rs, generic
}

func yamlToJSONValue(t *testing.T, data []byte) any {
	t.Helper()
	var v any
	if err := yaml.Unmarshal(data, &v); err != nil {
		t.Fatal(err)
	}
	b, err := json.Marshal(v) // yaml.v3 gives string-keyed maps, so this is plain JSON
	if err != nil {
		t.Fatal(err)
	}
	var out any
	json.Unmarshal(b, &out)
	return out
}

// Every example and the built-in default config must satisfy the schema, and
// load with the real config loader too.
func TestExamplesMatchSchema(t *testing.T) {
	rs, _ := loadSchema(t)
	files, _ := filepath.Glob("../../examples/*.yaml")
	files = append(files, "default_config.yaml")
	if len(files) < 3 {
		t.Fatalf("expected the examples, found %v", files)
	}
	for _, f := range files {
		data, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(data), "yaml-language-server: $schema=") {
			t.Errorf("%s: missing the yaml-language-server schema comment", f)
		}
		if err := rs.Validate(yamlToJSONValue(t, data)); err != nil {
			t.Errorf("%s does not match the schema: %v", f, err)
		}
		if _, err := LoadConfig(f); err != nil {
			t.Errorf("%s does not load: %v", f, err)
		}
	}
}

func TestSchemaRejectsBadConfigs(t *testing.T) {
	rs, _ := loadSchema(t)
	tool := "tools:\n  - name: t\n    description: d\n    request: { method: GET, url: 'https://a.example/x' }\n"
	for name, doc := range map[string]string{
		"unknown top-level key":  "version: 1\nbogus: 1\n" + tool,
		"wrong version":          "version: 2\n" + tool,
		"no tools":               "version: 1\n",
		"unknown tool key":       strings.Replace(tool, "description: d", "description: d\n    profile: x", 1),
		"bad method":             strings.Replace(tool, "GET", "FETCH", 1),
		"templated host":         strings.Replace(tool, "https://a.example/x", "https://{{ params.h }}/x", 1),
		"GET with body":          strings.Replace(tool, "url:", "body: { a: 1 }, url:", 1),
		"bad param type":         "version: 1\ntools:\n  - name: t\n    description: d\n    params: { p: { type: date } }\n    request: { method: GET, url: 'https://a.example' }\n",
		"bad timeout":            "version: 1\ndefaults: { timeout: fast }\n" + tool,
		"agent with two sources": "version: 1\nserver:\n  agents:\n    a: { env: X, file: /y }\n" + tool,
		"agent client_header":    "version: 1\nserver:\n  agents:\n    a: { client_header: X }\n" + tool,
		"bad tool name":          strings.Replace(tool, "name: t", "name: 'a b'", 1),
		"negative agent limit":   "version: 1\nserver:\n  agents:\n    a: { env: X, requests_per_hour: -1 }\n" + tool,
		"secret with no source":  "version: 1\nsecrets:\n  K: {}\n" + tool,
	} {
		if err := rs.Validate(yamlToJSONValue(t, []byte(doc))); err == nil {
			t.Errorf("%s: schema accepted it", name)
		}
	}
	if err := rs.Validate(yamlToJSONValue(t, []byte("version: 1\n"+tool))); err != nil {
		t.Errorf("minimal config rejected: %v", err)
	}
}

// The schema must list exactly the keys the Go config structs read, so adding
// an option without documenting it in the schema fails this test.
func TestSchemaCoversEveryConfigKey(t *testing.T) {
	_, root := loadSchema(t)
	defs, _ := root["$defs"].(map[string]any)

	var check func(path string, typ reflect.Type, node map[string]any)
	resolve := func(node map[string]any) map[string]any {
		if ref, ok := node["$ref"].(string); ok {
			return defs[strings.TrimPrefix(ref, "#/$defs/")].(map[string]any)
		}
		return node
	}
	check = func(path string, typ reflect.Type, node map[string]any) {
		node = resolve(node)
		for typ.Kind() == reflect.Pointer {
			typ = typ.Elem()
		}
		switch typ.Kind() {
		case reflect.Slice:
			items, _ := node["items"].(map[string]any)
			if typ.Elem().Kind() == reflect.Struct && items != nil {
				check(path+"[]", typ.Elem(), items)
			}
			return
		case reflect.Map:
			add, _ := node["additionalProperties"].(map[string]any)
			if typ.Elem().Kind() == reflect.Pointer || typ.Elem().Kind() == reflect.Struct {
				if add == nil {
					t.Errorf("%s: schema has no additionalProperties for map values", path)
					return
				}
				check(path+".*", typ.Elem(), add)
			}
			return
		case reflect.Struct:
		default:
			return
		}
		props, _ := node["properties"].(map[string]any)
		var want []string
		var walk func(rt reflect.Type)
		walk = func(rt reflect.Type) {
			for i := 0; i < rt.NumField(); i++ {
				f := rt.Field(i)
				tag := f.Tag.Get("yaml")
				name, opts, _ := strings.Cut(tag, ",")
				switch {
				case !f.IsExported() || tag == "-":
					continue
				case opts == "inline":
					walk(f.Type)
					continue
				case name == "":
					name = strings.ToLower(f.Name)
				}
				want = append(want, name)
				sub, _ := props[name].(map[string]any)
				if sub == nil {
					continue
				}
				check(path+"."+name, f.Type, sub)
			}
		}
		walk(typ)
		var have []string
		for k := range props {
			have = append(have, k)
		}
		// The shared Source type also has client_header, which config validation
		// rejects for server tokens, so the schema leaves it out there.
		if path == "config.server.bearer_token" || path == "config.server.agents.*" || path == "config.server.clients.*.client_secret" {
			want = slices.DeleteFunc(want, func(k string) bool { return k == "client_header" })
		}
		sort.Strings(want)
		sort.Strings(have)
		if !slices.Equal(want, have) {
			t.Errorf("%s: config reads %v but the schema lists %v", path, want, have)
		}
	}
	check("config", reflect.TypeFor[Config](), root)
}
