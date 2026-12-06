package toolsutil_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	ir "github.com/parable-work/superschematic/ir"
)

// TestToolSchemasTypeADependencysScalars: an API's input type holds Route, a
// type its dependency draw-types declares, alone and in a list, and
// Recovery, a union of that dependency's. Their fields are scalars the
// API's own schema never names. Each is the scalar's JSON type with the
// scalar's bounds and its name under the scalar key, wherever its type
// sits. A bound the field declares itself stays the field's.
func TestToolSchemasTypeADependencysScalars(t *testing.T) {
	maxSafe := int64(9007199254740991)
	int64Scalar := &ir.ScalarDef{
		Name: "Generic.Int64", LanguagePrimitive: ir.LanguageNumber, Maximum: &maxSafe,
		TypeMappings: map[string]string{"go": "int64", "json_schema": "integer"},
	}
	mapScalar := &ir.ScalarDef{
		Name: "Generic.StringMap", LanguagePrimitive: ir.LanguageString,
		TypeMappings: map[string]string{"go": "map[string]string", "json_schema": "object"},
	}
	slugScalar := &ir.ScalarDef{
		Name: "Text.Slug", LanguagePrimitive: ir.LanguageString, MaxLength: 63, Pattern: "^[a-z0-9-]+$",
		TypeMappings: map[string]string{"go": "string"},
	}
	one := 1.0
	types := ir.NewSchema("draw-types", ir.SchemaKindGeneral)
	types.Scalars["Generic.Int64"] = int64Scalar
	types.Scalars["Generic.StringMap"] = mapScalar
	types.Scalars["Text.Slug"] = slugScalar
	types.Types["Route"] = &ir.TypeDef{Name: "Route", Fields: []*ir.FieldDef{
		{Name: "outputTokenLimit", TypeRef: ir.TypeRef{Name: "Generic.Int64"}, ValueRules: ir.ValueRules{ValidateMin: &one}},
		{Name: "speedHeaders", TypeRef: ir.TypeRef{Name: "Generic.StringMap"}},
		{Name: "model", TypeRef: ir.TypeRef{Name: "Text.Slug"}, Required: true},
	}}
	types.Types["Fallback"] = &ir.TypeDef{Name: "Fallback", Fields: []*ir.FieldDef{
		{Name: "kind", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
		{Name: "afterTokens", TypeRef: ir.TypeRef{Name: "Generic.Int64"}, Required: true},
	}}

	types.Types["Retry"] = &ir.TypeDef{Name: "Retry", Fields: []*ir.FieldDef{
		{Name: "kind", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
		{Name: "times", TypeRef: ir.TypeRef{Name: "number"}, Required: true},
	}}
	types.Unions["Recovery"] = &ir.UnionDef{Name: "Recovery", Types: []string{"Retry", "Fallback"}}

	api := ir.NewSchema("draw-api", ir.SchemaKindAPI)
	api.Imports = []ir.Import{{Package: "@schemas/draw-types", Types: []string{"Route", "Recovery"}}}
	api.Types["DrawInput"] = &ir.TypeDef{Name: "DrawInput", Role: ir.RoleAPIInput, Fields: []*ir.FieldDef{
		{Name: "prompt", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
		{Name: "route", TypeRef: ir.TypeRef{Name: "Route"}, Required: true},
		{Name: "routes", TypeRef: ir.TypeRef{Name: "Route", IsArray: true}},
		{Name: "recovery", TypeRef: ir.TypeRef{Name: "Recovery"}},
	}}
	api.Types["DrawView"] = &ir.TypeDef{Name: "DrawView", Role: ir.RoleAPIView, Fields: []*ir.FieldDef{
		{Name: "prompt", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
		{Name: "route", TypeRef: ir.TypeRef{Name: "Route"}, Required: true},
	}}
	api.OperationSets = []*ir.OperationSet{{Name: "Draw", Operations: []*ir.FieldDef{{
		Name: "draw", HTTPMethod: "POST", RestPath: "draw", TypeRef: ir.TypeRef{Name: "DrawView"}, Required: true,
		Arguments: []*ir.ArgumentDef{{Name: "input", TypeRef: ir.TypeRef{Name: "DrawInput"}, Required: true}},
	}}}}

	for _, name := range []string{"Generic.Int64", "Generic.StringMap", "Text.Slug"} {
		if api.Scalars[name] != nil {
			t.Fatalf("the API's own schema names %s, so the test reads nothing of the dependency's", name)
		}
	}
	output, err := apigen.Generate(api, apigen.Options{
		Provider:     sessionauth.Provider{},
		SchemaName:   "draw-api",
		ModulePath:   "example.com/schemas/api/draw-api",
		TypesModule:  "example.com/schemas/types/go/draw-api",
		Dependencies: map[string]*ir.Schema{"draw-types": types},
		Clock:        codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
	})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	tools := buildToolSchemas(t, output)
	if len(tools) != 1 {
		t.Fatalf("got %d tools, want draw's", len(tools))
	}
	encoded, err := json.Marshal(tools[0])
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(encoded, &doc); err != nil {
		t.Fatal(err)
	}
	at := func(path ...string) map[string]any {
		t.Helper()
		node := doc
		for _, key := range path {
			next, ok := node[key].(map[string]any)
			if !ok {
				t.Fatalf("no object at %v (stopped at %q) in\n%s", path, key, encoded)
			}
			node = next
		}
		return node
	}
	fallback := func() map[string]any {
		t.Helper()
		members, _ := at("parameters", "properties", "recovery")["oneOf"].([]any)
		for _, member := range members {
			object, _ := member.(map[string]any)
			properties, _ := object["properties"].(map[string]any)
			if after, ok := properties["afterTokens"].(map[string]any); ok {
				return after
			}
		}
		t.Fatalf("recovery has no member with afterTokens in\n%s", encoded)
		return nil
	}

	scalarKey := output.ToolKeys.Scalar
	cases := []struct {
		place  string
		node   map[string]any
		scalar string
		typ    any
		bounds map[string]any
	}{
		{"route.outputTokenLimit", at("parameters", "properties", "route", "properties", "outputTokenLimit"), "Generic.Int64", []any{"integer", "null"}, map[string]any{"minimum": 1.0, "maximum": float64(maxSafe)}},
		{"route.speedHeaders", at("parameters", "properties", "route", "properties", "speedHeaders"), "Generic.StringMap", []any{"object", "null"}, nil},
		{"route.model", at("parameters", "properties", "route", "properties", "model"), "Text.Slug", "string", map[string]any{"maxLength": 63.0, "pattern": "^[a-z0-9-]+$"}},
		{"routes[].outputTokenLimit", at("parameters", "properties", "routes", "items", "properties", "outputTokenLimit"), "Generic.Int64", []any{"integer", "null"}, map[string]any{"minimum": 1.0, "maximum": float64(maxSafe)}},
		{"routes[].speedHeaders", at("parameters", "properties", "routes", "items", "properties", "speedHeaders"), "Generic.StringMap", []any{"object", "null"}, nil},
		{"recovery's Fallback.afterTokens", fallback(), "Generic.Int64", "integer", map[string]any{"maximum": float64(maxSafe)}},
	}
	for _, c := range cases {
		if got, _ := json.Marshal(c.node["type"]); string(got) != mustJSON(t, c.typ) {
			t.Errorf("%s has type %s, want %s", c.place, got, mustJSON(t, c.typ))
		}
		if got := c.node[scalarKey]; got != c.scalar {
			t.Errorf("%s has %s %v, want %q", c.place, scalarKey, got, c.scalar)
		}
		for key, want := range c.bounds {
			if got := c.node[key]; got != want {
				t.Errorf("%s has %s %v, want %v", c.place, key, got, want)
			}
		}
	}
}

// mustJSON is value's JSON.
func mustJSON(t *testing.T, value any) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(encoded)
}
