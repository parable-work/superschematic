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
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
)

// TestTheImportPermissionIsANonEmptyName: outputs.sql.importPermission
// names the permission a write that names its own time needs (#1043,
// #1044): a string that is not empty and has no space around it, since a
// permission is held by its name.
func TestTheImportPermissionIsANonEmptyName(t *testing.T) {
	reg, err := assembleCore(naming.Default())
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		value any
		ok    bool
	}{
		{"data.import", true},
		{"import", true},
		{"", false},
		{" data.import", false},
		{"data.import\n", false},
		{" ", false},
		{true, false},
		{[]any{"data.import"}, false},
	} {
		parsed, err := registry.ParseOutputs(map[string]any{"sql": map[string]any{"importPermission": tc.value}}, reg)
		if (err == nil) != tc.ok {
			t.Errorf("importPermission %#v: %v", tc.value, err)
		}
		if tc.ok && parsed.ImportPermission() != tc.value {
			t.Errorf("importPermission %#v reads %q", tc.value, parsed.ImportPermission())
		}
	}
	for name, outputs := range map[string]map[string]any{
		"no outputs.sql":    {},
		"an empty block":    {"sql": map[string]any{}},
		"other members set": {"sql": map[string]any{"requireUpdatedBy": true}},
	} {
		parsed, err := registry.ParseOutputs(outputs, reg)
		if err != nil || parsed.ImportPermission() != "" {
			t.Errorf("%s: the import permission is %q (%v), want none", name, parsed.ImportPermission(), err)
		}
	}
	var none *registry.Outputs
	if none.ImportPermission() != "" {
		t.Error("no outputs name an import permission")
	}
}

// TestABuildHandsTheImportPermissionToEveryFacade: a DB service's
// outputs.sql.importPermission reaches what its build generates (#1043,
// #1044): the TypeScript ORM's definition, and its version graph's facade
// in TypeScript, Python, Rust and Go. A service that sets none generates
// none of it.
func TestABuildHandsTheImportPermissionToEveryFacade(t *testing.T) {
	const service = "fixture-version-graph-db"
	build := func(permission string) string {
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
		if permission != "" {
			cfg.Outputs["sql"] = map[string]any{"importPermission": permission}
		}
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
	module := pygen.ModuleNameFor(service, naming.Default())
	files := map[string][]string{
		filepath.Join("types", "typescript", service, "orm.ts"):                     {`  importPermission: "recipes.import",` + "\n"},
		filepath.Join("types", "typescript", service, "versiongraph", "recipe.ts"):  {`export const RecipeGraphImportPermission = "recipes.import";` + "\n", "  importPermission: RecipeGraphImportPermission,\n"},
		filepath.Join("types", "python", service, module, "versiongraph_recipe.py"): {`RECIPE_GRAPH_IMPORT_PERMISSION = "recipes.import"` + "\n", "    import_permission=RECIPE_GRAPH_IMPORT_PERMISSION,\n"},
		filepath.Join("types", "rust", service, "src", "versiongraph_recipe.rs"):    {`pub const RECIPE_GRAPH_IMPORT_PERMISSION: &str = r#"recipes.import"#;` + "\n", "engine.with_import_permission(RECIPE_GRAPH_IMPORT_PERMISSION)"},
		filepath.Join("orm", service, "versiongraph_recipe.go"):                     {`const RecipeGraphImportPermission = "recipes.import"` + "\n", "importPermission: RecipeGraphImportPermission,\n"},
	}
	read := func(root, name string) string {
		t.Helper()
		text, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(text)
	}
	set, unset := build("recipes.import"), build("")
	for name, wants := range files {
		text := read(set, name)
		for _, want := range wants {
			if strings.Count(text, want) != 1 {
				t.Errorf("%s of a service whose import permission is recipes.import holds %q %d times, want once", name, want, strings.Count(text, want))
			}
		}
		text = read(unset, name)
		for _, word := range []string{"importPermission:", "GraphImportPermission", "IMPORT_PERMISSION", "import_permission"} {
			if strings.Contains(text, word) {
				t.Errorf("%s of a service that sets no import permission holds %q", name, word)
			}
		}
	}
}
