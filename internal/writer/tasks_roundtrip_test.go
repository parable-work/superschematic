package writer

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader"
	"github.com/parable-work/superschematic/internal/registry"
	ir "github.com/parable-work/superschematic/ir"
)

// TestTasksKeyByRoundTrip verifies that a Tasks schema carrying content-keyed
// outputs (keyBy: "content"), explicit keyBy: "key", and default outputs
// round-trips identically across TypeScript, JSON, and YAML (#920).
func TestTasksKeyByRoundTrip(t *testing.T) {
	reg := registry.New(naming.Naming{})
	if err := reg.RegisterTaskResolver(registry.TaskResolverSpec{
		Kind: ir.TaskPathInput,
		Spec: registry.PathInputSpec(),
		Resolve: func(registry.TaskResolveRequest) (registry.TaskResolution, error) {
			return registry.TaskResolution{}, nil
		},
	}); err != nil {
		t.Fatal(err)
	}
	opts := loader.WithRegistry(reg)

	no := false
	schema := ir.NewSchema("repo-tasks", ir.SchemaKindTasks)
	schema.Types["Repo"] = &ir.TypeDef{
		Name:  "Repo",
		Owner: "src/tasks.schema.ts",
		Role:  ir.RoleEmbeddedStruct,
		Tasks: &ir.TasksDecl{
			Image:    "sha256:6a1f0c5d2b7e4f8093a1c6d5e4b3a29187f6e5d4c3b2a1908f7e6d5c4b3a2918",
			Platform: "linux/amd64",
		},
	}
	schema.Types["SchemaBuild"] = &ir.TypeDef{
		Name:  "SchemaBuild",
		Owner: "src/tasks.schema.ts",
		Role:  ir.RoleEmbeddedStruct,
		Task: &ir.TaskDecl{
			Run:    []string{"superschematic", "build-all"},
			Inputs: []ir.TaskInput{{Kind: ir.TaskPathInput, Spec: map[string]any{"paths": []any{"schemas"}}}},
			Outputs: []ir.TaskOutput{
				{Name: "generated", Paths: []string{"schemas/dist"}, KeyBy: ir.TaskOutputKeyByContent},
				{Name: "image", Kind: ir.TaskOutputImage, KeyBy: ir.TaskOutputKeyByContent},
				{Name: "version", Kind: ir.TaskOutputValue, KeyBy: ir.TaskOutputKeyByKey},
				{Name: "logs", Paths: []string{"schemas/logs"}},
			},
		},
	}
	schema.Types["GoTest"] = &ir.TypeDef{
		Name:  "GoTest",
		Owner: "src/tasks.schema.ts",
		Role:  ir.RoleEmbeddedStruct,
		Task: &ir.TaskDecl{
			Run:  []string{"go", "test", "./..."},
			Uses: []ir.TaskUse{{Task: "SchemaBuild", Output: "generated"}},
		},
	}
	schema.Types["Deploy"] = &ir.TypeDef{
		Name:  "Deploy",
		Owner: "src/tasks.schema.ts",
		Role:  ir.RoleEmbeddedStruct,
		Task: &ir.TaskDecl{
			Run:      []string{"deploy.sh"},
			Hermetic: &no,
			Outputs:  []ir.TaskOutput{{Name: "url", Kind: ir.TaskOutputValue}},
		},
	}

	// Verify the emitted TypeScript syntax for outputs with and without keyBy.
	dir := t.TempDir()
	if _, err := WriteService(schema, FormatTS, dir); err != nil {
		t.Fatalf("WriteService(TS): %v", err)
	}
	source, err := os.ReadFile(filepath.Join(dir, "src", "tasks.schema.ts"))
	if err != nil {
		t.Fatalf("reading tasks.schema.ts: %v", err)
	}
	for _, want := range []string{
		`{ name: "generated", paths: ["schemas/dist"], keyBy: "content" }`,
		`{ name: "image", kind: "image", keyBy: "content" }`,
		`{ name: "version", kind: "value", keyBy: "key" }`,
		`{ name: "logs", paths: ["schemas/logs"] }`,
	} {
		if !strings.Contains(string(source), want) {
			t.Errorf("written TypeScript lacks %s:\n%s", want, source)
		}
	}

	// Round-trip across TS <-> JSON <-> YAML.
	want := normalizeIR(t, schema)
	fromTS := writeAndReloadWith(t, schema, FormatTS, opts)
	if got := normalizeIR(t, fromTS); got != want {
		t.Fatalf("IR mismatch after IR -> TS round trip\nwant:\n%s\ngot:\n%s", want, got)
	}
	fromJSON := writeAndReloadWith(t, fromTS, FormatJSON, opts)
	if got := normalizeIR(t, fromJSON); got != want {
		t.Fatalf("IR mismatch after TS -> JSON round trip\nwant:\n%s\ngot:\n%s", want, got)
	}
	fromYAML := writeAndReloadWith(t, fromJSON, FormatYAML, opts)
	if got := normalizeIR(t, fromYAML); got != want {
		t.Fatalf("IR mismatch after JSON -> YAML round trip\nwant:\n%s\ngot:\n%s", want, got)
	}
	backToTS := writeAndReloadWith(t, fromYAML, FormatTS, opts)
	if got := normalizeIR(t, backToTS); got != want {
		t.Fatalf("IR mismatch after YAML -> TS round trip\nwant:\n%s\ngot:\n%s", want, got)
	}
}
