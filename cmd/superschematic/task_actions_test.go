package main

import (
	"reflect"
	"slices"
	"testing"

	"github.com/parable-work/superschematic/generator"
	"github.com/parable-work/superschematic/internal/tasks"
	"github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
	taskfile "github.com/parable-work/superschematic/tasks"
)

// Compare full plans, including content-keyed edges, with the equivalent
// explicit command. A change in authoring syntax must not cost a cache hit.
func TestTaskActionPlan(t *testing.T) {
	reg, err := generator.Assemble(registry.DefaultNaming(), extensions()...)
	if err != nil {
		t.Fatal(err)
	}
	decorator, ok := reg.Decorator("taskFamily", registry.TargetType)
	if !ok {
		t.Fatal("missing taskFamily")
	}
	plan := func(work map[string]any, files map[string]string) *taskfile.Plan {
		t.Helper()
		args := []any{work}
		if err := decorator.ValidateArgs(args); err != nil {
			t.Fatal(err)
		}
		td := &ir.TypeDef{Name: "Check"}
		if err := decorator.Apply(registry.Node{Type: td}, args, registry.Site{}); err != nil {
			t.Fatal(err)
		}
		schema := &ir.Schema{Kind: ir.SchemaKindTasks, Types: map[string]*ir.TypeDef{"Check": td}}
		if work["action"] == "build-commands" || work["outputs"] != nil {
			schema.Types["Package"] = &ir.TypeDef{Name: "Package", Task: &ir.TaskDecl{
				Run: []string{"package"}, Uses: []ir.TaskUse{{Family: "Check", Output: "bin"}},
			}}
		}
		file, err := tasks.Render(schema)
		if err != nil {
			t.Fatal(err)
		}
		file.Platform = "linux/amd64"
		file.Image = "sha256:aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		tree := map[string]tasks.MemoryFile{}
		for name, content := range files {
			tree[name] = tasks.MemoryFile{Data: []byte(content)}
		}
		result, err := tasks.Plan(tasks.PlanInput{Registry: reg, File: file, Format: tasks.FormatSHA1, Tree: tasks.MemoryTree(tasks.FormatSHA1, tree)})
		if err != nil {
			t.Fatal(err)
		}
		return result
	}
	over := map[string]any{"kind": "go-module"}
	files := map[string]string{"app/go.mod": "module example.com/app\n", "app/cmd/server/main.go": "package main\nfunc main() {}"}
	native := plan(map[string]any{"over": over, "action": "build-commands"}, files)
	explicit := plan(map[string]any{"over": over,
		"run":     []any{"go", "-C", "{unit.dir}", "build", "-trimpath", "-buildvcs=false", "-o", "bin/", "./cmd/..."},
		"outputs": []any{map[string]any{"name": "bin", "paths": []any{"{unit.dir}/bin"}, "keyBy": "content"}},
	}, files)
	if !reflect.DeepEqual(native, explicit) || len(native.Tasks["package"].Awaits) == 0 {
		t.Fatalf("build and packaging plans must agree and wait for the binary digest: %+v vs %+v", native, explicit)
	}
	for _, tc := range []struct{ kind, action, manifest, contents, config, unit string }{
		{"rust-crate", "nextest", "crate/Cargo.toml", "[package]\nname = \"app_lib\"\nversion = \"1.0.0\"\n", ".config/nextest.toml", "app-lib"},
		{"js-package", "vitest", "app/package.json", `{"name":"app"}`, "vitest.config.ts", "app"},
		{"go-module", "lint", "app/go.mod", "module example.com/app\n", ".golangci.yml", "app"},
	} {
		t.Run(tc.action, func(t *testing.T) {
			work := map[string]any{"over": map[string]any{"kind": tc.kind}, "action": tc.action}
			files := map[string]string{tc.manifest: tc.contents}
			before := plan(work, files).Tasks["check-"+tc.unit]
			files[tc.config] = "new configuration"
			after := plan(work, files).Tasks["check-"+tc.unit]
			if before.Key == nil || after.Key == nil || *before.Key == *after.Key {
				t.Fatalf("adding %s must invalidate the check", tc.config)
			}
			if tc.action == "nextest" && !slices.Contains(after.Run, tc.manifest) {
				t.Fatalf("select the original manifest: %v", after.Run)
			}
		})
	}
}
