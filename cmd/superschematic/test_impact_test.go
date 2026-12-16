package main

import (
	"slices"
	"testing"

	"github.com/parable-work/superschematic/generator"
	"github.com/parable-work/superschematic/internal/tasks"
	"github.com/parable-work/superschematic/registry"
)

func TestRustTestImpactFollowsWorkspacePathDependencies(t *testing.T) {
	reg, err := generator.Assemble(registry.DefaultNaming(), extensions()...)
	if err != nil {
		t.Fatal(err)
	}
	tree := func(source string) registry.TaskTree {
		files := map[string]tasks.MemoryFile{
			"Cargo.toml": {Data: []byte("[workspace]\nmembers = [\"lib\", \"app\", \"other\"]")},
		}
		for _, name := range []string{"lib", "app", "other"} {
			manifest := "[package]\nname = \"" + name + "\"\nversion = \"0.1.0\""
			if name == "app" {
				manifest += "\n[dev-dependencies]\nlib = {path = \"../lib\"}"
			}
			files[name+"/Cargo.toml"] = tasks.MemoryFile{Data: []byte(manifest)}
			files[name+"/src/lib.rs"] = tasks.MemoryFile{Data: []byte("pub fn run() {}")}
		}
		files["lib/src/lib.rs"] = tasks.MemoryFile{Data: []byte(source)}
		return tasks.MemoryTree(tasks.FormatSHA1, files)
	}
	report, err := tasks.CompareTests(tree("pub fn f() {}"), tree("pub fn g() {}"), reg, tasks.TestScope{Kind: "rust", Dir: ".", Shards: 2})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(report.Selected, []string{"app", "lib"}) {
		t.Fatalf("test candidates for a library edit: %+v", report)
	}
}
