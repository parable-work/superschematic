package generator

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/pygen"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

// TestABuildHandsTheEpochStepsToEveryFacade: a graph's @versionGraph epochs
// reach its facade in TypeScript, Python, Rust and Go, as a constant and in
// the options the facade builds its engine with (#1254). A graph that
// declares none generates none of it.
func TestABuildHandsTheEpochStepsToEveryFacade(t *testing.T) {
	const service = "fixture-version-graph-db"
	build := func(steps []ir.GraphEpochStep) string {
		t.Helper()
		schema, cfg, err := loader.LoadServiceWithConfig(filepath.Join(tsFixtures, service))
		if err != nil {
			t.Fatalf("load %s: %v", service, err)
		}
		types, _ := cfg.Outputs["types"].(map[string]any)
		if types == nil {
			types = map[string]any{}
			cfg.Outputs["types"] = types
		}
		for _, lang := range []string{"go", "typescript", "python", "rust"} {
			types[lang] = map[string]any{"enabled": true}
		}
		schema.Types["Recipe"].VersionGraph.Epochs = steps
		root := testpaths.TempDir(t)
		if _, err := Run(schema, cfg, Options{
			OutputRoot: root,
			Paths:      testpaths.Local(t),
			Naming:     naming.Default(),
			Clock:      codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
		}); err != nil {
			t.Fatalf("build %s: %v", service, err)
		}
		return root
	}
	const steps = `[
  {
    "epoch": 1,
    "kinds": {
      "part": [
        {
          "rename": {
            "from": "title",
            "to": "heading"
          }
        }
      ]
    }
  }
]`
	module := pygen.ModuleNameFor(service, naming.Default())
	files := map[string][]string{
		filepath.Join("types", "typescript", service, "versiongraph", "recipe.ts"):  {"  type EpochStep,\n", "export const RecipeGraphEpochs: readonly EpochStep[] = " + steps + ";\n", "  epochs: RecipeGraphEpochs,\n"},
		filepath.Join("types", "python", service, module, "versiongraph_recipe.py"): {`RECIPE_GRAPH_EPOCHS = """` + steps + `"""` + "\n", "    epochs=RECIPE_GRAPH_EPOCHS,\n"},
		filepath.Join("types", "rust", service, "src", "versiongraph_recipe.rs"):    {`pub const RECIPE_GRAPH_EPOCHS: &str = r#"` + steps + `"#;` + "\n", "let engine = engine.with_epochs(RECIPE_GRAPH_EPOCHS)?;\n"},
		filepath.Join("orm", service, "versiongraph_recipe.go"):                     {"const RecipeGraphEpochs = `" + steps + "`\n", "RecipeGraphEpochs,\n"},
	}
	read := func(root, name string) string {
		t.Helper()
		text, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(text)
	}
	set := build([]ir.GraphEpochStep{{Epoch: 1, Kinds: map[string][]ir.GraphEpochTransform{
		"part": {{Rename: &ir.GraphEpochRename{From: "title", To: "heading"}}},
	}}})
	unset := build(nil)
	for name, wants := range files {
		text := read(set, name)
		for _, want := range wants {
			if strings.Count(text, want) != 1 {
				t.Errorf("%s of a graph with an epoch step holds %q %d times, want once", name, want, strings.Count(text, want))
			}
		}
		if text = read(unset, name); strings.Contains(strings.ToLower(text), "epochs") || strings.Contains(text, "EpochStep") {
			t.Errorf("%s of a graph without epoch steps names them", name)
		}
	}
}
