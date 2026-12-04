package writer

import (
	"encoding/json"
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

// TestTasksFamilyRoundTrip verifies that a Tasks schema carrying @taskFamily
// declarations (over, placeholders, family uses/after, sections, unitSections)
// and @task declarations referencing families round-trips identically across
// TypeScript, JSON, and YAML (#936).
func TestTasksFamilyRoundTrip(t *testing.T) {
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
	if err := reg.RegisterTaskResolver(registry.TaskResolverSpec{
		Kind: "go-module",
		Spec: json.RawMessage(`{"type":"object","required":["dir"],"additionalProperties":false,"properties":{"dir":{"type":"string","minLength":1}}}`),
		Resolve: func(registry.TaskResolveRequest) (registry.TaskResolution, error) {
			return registry.TaskResolution{}, nil
		},
		UnitsSpec: json.RawMessage(`{"type":"object","additionalProperties":false,"properties":{"dir":{"type":"string","minLength":1}}}`),
		Units:     func(registry.TaskUnitsRequest) ([]registry.TaskUnit, error) { return nil, nil },
	}); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterTaskSection(registry.TaskSectionSpec{
		Name: "forge",
		File: json.RawMessage(`{"type":"object","required":["tiers"],"additionalProperties":false,"properties":{"tiers":{"type":"array","items":{"type":"string"}}}}`),
		Task: json.RawMessage(`{"type":"object","required":["tier"],"additionalProperties":false,"properties":{"tier":{"type":"string"},"timeoutSeconds":{"type":"integer"}}}`),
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
			Sections: map[string]map[string]any{"forge": {"tiers": []any{"pr", "nightly"}}},
		},
	}
	schema.Types["Lint"] = &ir.TypeDef{
		Name:  "Lint",
		Owner: "src/tasks.schema.ts",
		Role:  ir.RoleEmbeddedStruct,
		Task: &ir.TaskDecl{
			Run:      []string{"golangci-lint", "run"},
			Inputs:   []ir.TaskInput{{Kind: ir.TaskPathInput, Spec: map[string]any{"paths": []any{"go"}}}},
			Outputs:  []ir.TaskOutput{{Name: "report", Kind: ir.TaskOutputValue}},
			Sections: map[string]map[string]any{"forge": {"tier": "pr"}},
		},
	}
	// Name classes so alphabetical order (A..., Z...) differs from dependency
	// order, exercising taskClassRefs topological sorting.
	schema.Types["ZBuildFamily"] = &ir.TypeDef{
		Name:  "ZBuildFamily",
		Owner: "src/tasks.schema.ts",
		Role:  ir.RoleEmbeddedStruct,
		TaskFamily: &ir.TaskFamilyDecl{
			Name: "go-build",
			Over: ir.TaskFamilyOver{
				Kind:       "go-module",
				Spec:       map[string]any{"dir": "go"},
				Include:    []string{"go/*"},
				Exclude:    []string{"go/legacy"},
				Holds:      []string{"**/*.go"},
				Name:       "dir",
				AllowEmpty: true,
			},
			Run:      []string{"go", "build", "-o", "dist/{unit}", "./{unit.dir}/..."},
			Inputs:   []ir.TaskInput{{Kind: ir.TaskPathInput, Spec: map[string]any{"paths": []any{"go.work"}}}},
			Outputs:  []ir.TaskOutput{{Name: "bin", Paths: []string{"dist/{unit}"}, KeyBy: ir.TaskOutputKeyByContent}},
			Env:      map[string]string{"UNIT": "{unit}", "DIR": "{unit.dir}", "FILE": "{unit.file}"},
			Sections: map[string]map[string]any{"forge": {"tier": "pr"}},
			UnitSections: map[string]map[string]map[string]any{
				"shop-api": {"forge": {"timeoutSeconds": float64(600)}},
			},
		},
	}
	schema.Types["ATestFamily"] = &ir.TypeDef{
		Name:  "ATestFamily",
		Owner: "src/tasks.schema.ts",
		Role:  ir.RoleEmbeddedStruct,
		TaskFamily: &ir.TaskFamilyDecl{
			Over: ir.TaskFamilyOver{Kind: "go-module"},
			Run:  []string{"go", "test", "./{unit.dir}/..."},
			Uses: []ir.TaskUse{
				{Task: "Lint", Output: "report"},
				{Family: "ZBuildFamily", Output: "bin", By: "unit", Optional: true},
			},
			After: []ir.TaskFamilyAfter{
				{Task: "Lint"},
				{Family: "ZBuildFamily", By: "unit", Optional: true},
			},
			Services: []ir.TaskService{{Name: "postgres", Image: "postgres@sha256:0b1c2d3e4f5061728394a5b6c7d8e9f00b1c2d3e4f5061728394a5b6c7d8e9f0"}},
			Image:    "sha256:1111111111111111111111111111111111111111111111111111111111111111",
			Platform: "linux/arm64",
			Hermetic: &no,
			Sections: map[string]map[string]any{"forge": {"tier": "pr"}},
		},
	}
	schema.Types["ADeploy"] = &ir.TypeDef{
		Name:  "ADeploy",
		Owner: "src/tasks.schema.ts",
		Role:  ir.RoleEmbeddedStruct,
		Task: &ir.TaskDecl{
			Run:      []string{"deploy.sh"},
			Uses:     []ir.TaskUse{{Family: "ZBuildFamily", Output: "bin", By: "covering"}},
			After:    []string{"ATestFamily"},
			Sections: map[string]map[string]any{"forge": {"tier": "nightly"}},
		},
	}

	dir := t.TempDir()
	if _, err := WriteService(schema, FormatTS, dir); err != nil {
		t.Fatalf("WriteService(TS): %v", err)
	}
	sourceBytes, err := os.ReadFile(filepath.Join(dir, "src", "tasks.schema.ts"))
	if err != nil {
		t.Fatalf("reading tasks.schema.ts: %v", err)
	}
	source := string(sourceBytes)
	for _, want := range []string{
		`import { task, taskFamily, tasks } from "@superschematic/tasks";`,
		`@taskFamily({ name: "go-build", over: { kind: "go-module", spec: { dir: "go" }, include: ["go/*"], exclude: ["go/legacy"], holds: ["**/*.go"], name: "dir", allowEmpty: true }`,
		`{ family: ZBuildFamily, output: "bin", by: "unit", optional: true }`,
		`after: [Lint, { family: ZBuildFamily, by: "unit", optional: true }]`,
		`unitSections: { "shop-api": { forge: { timeoutSeconds: 600 } } }`,
		`uses: [{ family: ZBuildFamily, output: "bin", by: "covering" }]`,
	} {
		if !strings.Contains(source, want) {
			t.Errorf("written TypeScript lacks %s:\n%s", want, source)
		}
	}
	if strings.Index(source, "class ZBuildFamily") > strings.Index(source, "class ATestFamily") {
		t.Errorf("ZBuildFamily must be declared before ATestFamily:\n%s", source)
	}
	if strings.Index(source, "class ATestFamily") > strings.Index(source, "class ADeploy") {
		t.Errorf("ATestFamily must be declared before ADeploy:\n%s", source)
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
