package canitrace

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// schemaDirEnv overrides where canitrace's JSON schemas are read from. The
// default is a sibling canitrace checkout on the maintainer's machine; CI
// has neither, and the test skips.
const schemaDirEnv = "CANITRACE_SCHEMA_DIR"

func schemaDir(t *testing.T) string {
	t.Helper()
	dir := os.Getenv(schemaDirEnv)
	if dir == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			t.Skip("no home directory to find canitrace's schemas in")
		}
		dir = filepath.Join(home, "Projects", "canitrace", "src", "canitrace", "schemas")
	}
	if _, err := os.Stat(filepath.Join(dir, "recipe.v1.json")); err != nil {
		t.Skipf("canitrace's schemas aren't at %s (set %s): %v", dir, schemaDirEnv, err)
	}
	return dir
}

// TestFixtureMatchesSchemas checks the synthetic fixture against
// canitrace's own schemas, so it stays shaped like the real data. go.mod
// has no JSON Schema library, so this is a small validator for the
// keywords those schemas use (type, const, enum, required, properties,
// additionalProperties, propertyNames, items, min/maxItems, oneOf, $ref,
// pattern, min/maxLength, minimum/maximum); if/then is not checked.
func TestFixtureMatchesSchemas(t *testing.T) {
	dir := schemaDir(t)
	fixtureFS := os.DirFS("testdata")
	check := func(schemaFile, doc string) {
		t.Run(doc, func(t *testing.T) {
			var schema, v any
			readJSON(t, os.DirFS(dir), schemaFile, &schema)
			readJSON(t, fixtureFS, doc, &v)
			root := schema.(map[string]any)
			dropUnschemed(root, v)
			for _, err := range validate(root, root, v, "$") {
				t.Error(err)
			}
		})
	}
	check("recipe-index.v1.json", IndexPath)
	subjects, err := fs.Glob(fixtureFS, "api/v1/subjects/*.json")
	if err != nil || len(subjects) == 0 {
		t.Fatalf("no fixture subjects: %v", err)
	}
	for _, s := range subjects {
		check("recipe.v1.json", s)
	}
}

// The validator must catch what it claims to.
func TestValidatorCatches(t *testing.T) {
	schema := map[string]any{
		"type": "object", "additionalProperties": false, "required": []any{"a", "b"},
		"properties": map[string]any{
			"a": map[string]any{"$ref": "#/$defs/slug"},
			"b": map[string]any{"oneOf": []any{map[string]any{"type": "null"}, map[string]any{"type": "integer", "minimum": 1.0}}},
		},
		"$defs": map[string]any{"slug": map[string]any{"type": "string", "pattern": "^[a-z]+$"}},
	}
	for _, tc := range []struct {
		doc  string
		want string
	}{
		{`{"a":"ok","b":null}`, ""},
		{`{"a":"ok","b":3}`, ""},
		{`{"a":"ok"}`, "missing required"},
		{`{"a":"OK","b":null}`, "pattern"},
		{`{"a":"ok","b":0}`, "oneOf"},
		{`{"a":"ok","b":null,"c":1}`, "not allowed"},
	} {
		var v any
		if err := json.Unmarshal([]byte(tc.doc), &v); err != nil {
			t.Fatal(err)
		}
		errs := validate(schema, schema, v, "$")
		got := fmt.Sprint(errs)
		if tc.want == "" && len(errs) > 0 || tc.want != "" && !strings.Contains(got, tc.want) {
			t.Errorf("%s: errors %v, want %q", tc.doc, errs, tc.want)
		}
	}
}

func readJSON(t *testing.T, fsys fs.FS, name string, v any) {
	t.Helper()
	b, err := fs.ReadFile(fsys, name)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, v); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
}

func validate(root, s map[string]any, v any, at string) []error {
	if ref, ok := s["$ref"].(string); ok {
		name, ok := strings.CutPrefix(ref, "#/$defs/")
		def, _ := root["$defs"].(map[string]any)[name].(map[string]any)
		if !ok || def == nil {
			return []error{fmt.Errorf("%s: unsupported $ref %s", at, ref)}
		}
		return validate(root, def, v, at)
	}
	var errs []error
	fail := func(format string, args ...any) { errs = append(errs, fmt.Errorf(at+": "+format, args...)) }
	if c, ok := s["const"]; ok && !jsonEqual(c, v) {
		fail("want const %v, got %v", c, v)
	}
	if e, ok := s["enum"].([]any); ok && !containsJSON(e, v) {
		fail("%v not in enum %v", v, e)
	}
	if one, ok := s["oneOf"].([]any); ok {
		n := 0
		for _, alt := range one {
			if len(validate(root, alt.(map[string]any), v, at)) == 0 {
				n++
			}
		}
		if n != 1 {
			fail("matches %d of the oneOf alternatives, want 1", n)
		}
	}
	if typ, ok := s["type"]; ok && !hasType(typ, v) {
		fail("type %v, got %T", typ, v)
		return errs
	}
	switch x := v.(type) {
	case map[string]any:
		props, _ := s["properties"].(map[string]any)
		for _, r := range asList(s["required"]) {
			if _, ok := x[r.(string)]; !ok {
				fail("missing required %q", r)
			}
		}
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if pn, ok := s["propertyNames"].(map[string]any); ok {
				errs = append(errs, validate(root, pn, k, at+"."+k+"(name)")...)
			}
			if ps, ok := props[k].(map[string]any); ok {
				errs = append(errs, validate(root, ps, x[k], at+"."+k)...)
				continue
			}
			switch ap := s["additionalProperties"].(type) {
			case bool:
				if !ap {
					fail("property %q not allowed", k)
				}
			case map[string]any:
				errs = append(errs, validate(root, ap, x[k], at+"."+k)...)
			}
		}
	case []any:
		if n, ok := s["minItems"].(float64); ok && float64(len(x)) < n {
			fail("%d items, want at least %v", len(x), n)
		}
		if n, ok := s["maxItems"].(float64); ok && float64(len(x)) > n {
			fail("%d items, want at most %v", len(x), n)
		}
		if is, ok := s["items"].(map[string]any); ok {
			for i, item := range x {
				errs = append(errs, validate(root, is, item, fmt.Sprintf("%s[%d]", at, i))...)
			}
		}
	case string:
		if p, ok := s["pattern"].(string); ok && !regexp.MustCompile(p).MatchString(x) {
			fail("%q doesn't match pattern %s", x, p)
		}
		if n, ok := s["minLength"].(float64); ok && float64(len([]rune(x))) < n {
			fail("shorter than %v", n)
		}
		if n, ok := s["maxLength"].(float64); ok && float64(len([]rune(x))) > n {
			fail("longer than %v", n)
		}
	case float64:
		if n, ok := s["minimum"].(float64); ok && x < n {
			fail("%v below minimum %v", x, n)
		}
		if n, ok := s["maximum"].(float64); ok && x > n {
			fail("%v above maximum %v", x, n)
		}
	}
	return errs
}

func asList(v any) []any {
	l, _ := v.([]any)
	return l
}

func hasType(typ, v any) bool {
	if l, ok := typ.([]any); ok {
		for _, t := range l {
			if hasType(t, v) {
				return true
			}
		}
		return false
	}
	switch typ {
	case "object":
		_, ok := v.(map[string]any)
		return ok
	case "array":
		_, ok := v.([]any)
		return ok
	case "string":
		_, ok := v.(string)
		return ok
	case "boolean":
		_, ok := v.(bool)
		return ok
	case "null":
		return v == nil
	case "number":
		_, ok := v.(float64)
		return ok
	case "integer":
		f, ok := v.(float64)
		return ok && f == math.Trunc(f)
	}
	return false
}

func jsonEqual(a, b any) bool {
	x, _ := json.Marshal(a)
	y, _ := json.Marshal(b)
	return string(x) == string(y)
}

func containsJSON(list []any, v any) bool {
	for _, e := range list {
		if jsonEqual(e, v) {
			return true
		}
	}
	return false
}

// dropUnschemed removes the optional expect.content fields off_env and
// off_loses from a subject document while the schema doesn't define them
// yet (its content object forbids extra properties), so the fixture can
// carry them ahead of the schema. Once the schema has them, they are
// validated like the rest.
func dropUnschemed(schema map[string]any, doc any) {
	if strings.Contains(fmt.Sprint(schema), "off_env") {
		return
	}
	d, _ := doc.(map[string]any)
	recipes, _ := d["recipes"].([]any)
	for _, r := range recipes {
		rm, _ := r.(map[string]any)
		exp, _ := rm["expect"].(map[string]any)
		content, _ := exp["content"].(map[string]any)
		delete(content, "off_env")
		delete(content, "off_loses")
	}
}
