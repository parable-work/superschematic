package rustgen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	"github.com/parable-work/superschematic/loader"
)

// TestTheGraphFacadeCarriesTheImportPermissionOnlyWhenSet: a version
// graph's facade names the DB service's outputs.sql.importPermission, as a
// constant its engine is made with, when the service sets it, and no
// constant and no engine of one otherwise (#1043). Either way it has
// save_with, and commit and merge take their options whole, so a caller
// may pass a time and its permissions, which a graph with no import
// permission refuses.
func TestTheGraphFacadeCarriesTheImportPermissionOnlyWhenSet(t *testing.T) {
	const service = "fixture-version-graph-db"
	schema, err := loader.LoadService(filepath.Join(fixturesDir, service))
	if err != nil {
		t.Fatalf("load %s: %v", service, err)
	}
	facade := func(permission string) string {
		t.Helper()
		output, err := Generate(schema, Options{SchemaName: service, Actor: sqlutil.Actor{ImportPermission: permission}})
		if err != nil {
			t.Fatalf("generate: %v", err)
		}
		dir := filepath.Join(t.TempDir(), service)
		if err := WriteTypes(output, dir); err != nil {
			t.Fatalf("write: %v", err)
		}
		text, err := os.ReadFile(filepath.Join(dir, "src", "versiongraph_recipe.rs"))
		if err != nil {
			t.Fatal(err)
		}
		return string(text)
	}
	const saveWith = "    pub async fn save_with(&self, actor: &IdentityUUID, ref_: &IdentityUUID, version: i64, edits: &RecipeEdits, options: &engine::SaveOptions) -> Result<RecipeSaveResult, engine::Error> {\n"
	// The name is written as a string literal, whatever it holds.
	for permission, literal := range map[string]string{
		"recipes.import":  `r#"recipes.import"#`,
		`rec"ipes\import`: `r#"rec"ipes\import"#`,
	} {
		text := facade(permission)
		for _, want := range []string{
			"pub const RECIPE_GRAPH_IMPORT_PERMISSION: &str = " + literal + ";\n",
			"        let engine = engine.with_import_permission(RECIPE_GRAPH_IMPORT_PERMISSION);\n",
			saveWith,
		} {
			if strings.Count(text, want) != 1 {
				t.Errorf("the facade of a database whose import permission is %s holds %q %d times, want once", permission, want, strings.Count(text, want))
			}
		}
	}
	text := facade("")
	if strings.Contains(text, "IMPORT_PERMISSION") || strings.Contains(text, "with_import_permission") {
		t.Errorf("the facade of a database that sets no import permission names one:\n%s", text)
	}
	if strings.Count(text, saveWith) != 1 {
		t.Errorf("the facade of a database that sets no import permission has no save_with")
	}
}
