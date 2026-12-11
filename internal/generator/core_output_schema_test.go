package generator

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/tasksgen"
	"github.com/parable-work/superschematic/registry"
)

// The core generators' output schemas are hand-written JSON Schemas that
// registry.ParseOutputs checks a config against before decoding it, while
// @superschematic/schema-config publishes the same sections, generated from
// its TypeScript types, as schema-config.schema.json. A member one adds and
// the other lacks is a config option the editor offers and the build
// refuses (or the other way round): outputs.ci.github.rustCodegen (#897)
// was refused that way.
func TestCoreOutputSchemasHoldThePublishedMembers(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "loader", "schemaconfig", "schema-config.schema.json"))
	if err != nil {
		t.Fatal(err)
	}
	var published struct {
		Definitions map[string]jsonSchemaObject `json:"definitions"`
	}
	if err := json.Unmarshal(data, &published); err != nil {
		t.Fatal(err)
	}

	var ci struct {
		AdditionalProperties jsonSchemaObject `json:"additionalProperties"`
	}
	if err := json.Unmarshal(ciOutputSchema, &ci); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		section    string
		core       jsonSchemaObject
		definition string
	}{
		{"outputs.sql", decodeSchemaObject(t, sqlOutputSchema), "SqlOutputConfig"},
		{"outputs.ci.<renderer>", ci.AdditionalProperties, "CiRendererConfig"},
		{"outputs.tasks", decodeSchemaObject(t, tasksgen.OutputSchema), "TasksOutputConfig"},
	} {
		def, ok := published.Definitions[tc.definition]
		if !ok {
			t.Fatalf("schema-config.schema.json has no definition %s", tc.definition)
		}
		got, want := tc.core.memberNames(), def.memberNames()
		if !slices.Equal(got, want) {
			t.Errorf("%s: the core output schema has members [%s]; schema-config's %s has [%s]",
				tc.section, strings.Join(got, ", "), tc.definition, strings.Join(want, ", "))
		}
	}
}

// A Stack service's outputs.ci passes the real core generators' schema with
// each member schema-config documents, and an unknown codegen backend is
// refused by the registry's own check, which names the choices.
func TestParseOutputsTakesCIRustCodegen(t *testing.T) {
	reg := registry.New(naming.Default())
	if err := RegisterCore(reg); err != nil {
		t.Fatal(err)
	}
	outputs, err := registry.ParseOutputs(map[string]any{
		"ci": map[string]any{"github": map[string]any{"rustCodegen": registry.CIRustCodegenCranelift}},
	}, reg)
	if err != nil {
		t.Fatalf("ParseOutputs refused outputs.ci.github.rustCodegen: %v", err)
	}
	if got := outputs.CI["github"].RustCodegen; got != registry.CIRustCodegenCranelift {
		t.Errorf("outputs.ci.github.rustCodegen = %q, want %q", got, registry.CIRustCodegenCranelift)
	}

	_, err = registry.ParseOutputs(map[string]any{
		"ci": map[string]any{"github": map[string]any{"rustCodegen": "gcc"}},
	}, reg)
	if err == nil || !strings.Contains(err.Error(), "rustCodegen") {
		t.Errorf("ParseOutputs with rustCodegen \"gcc\" = %v, want a rustCodegen refusal", err)
	}
}

type jsonSchemaObject struct {
	Properties map[string]json.RawMessage `json:"properties"`
}

func (o jsonSchemaObject) memberNames() []string {
	names := make([]string, 0, len(o.Properties))
	for name := range o.Properties {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}

func decodeSchemaObject(t *testing.T, schema []byte) jsonSchemaObject {
	t.Helper()
	var out jsonSchemaObject
	if err := json.Unmarshal(schema, &out); err != nil {
		t.Fatal(err)
	}
	return out
}
