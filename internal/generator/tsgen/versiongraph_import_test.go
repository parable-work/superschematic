package tsgen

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
// constant its FacadeGraph hands the engine, when the service sets it, and
// nothing of it otherwise (#1043), so a database that sets none generates
// the facade it generated before, whose writes take no time.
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
		dir := t.TempDir()
		if err := WriteTypes(output, dir); err != nil {
			t.Fatalf("write: %v", err)
		}
		text, err := os.ReadFile(filepath.Join(dir, "versiongraph", "recipe.ts"))
		if err != nil {
			t.Fatal(err)
		}
		return string(text)
	}
	// The name is written as a string literal, whatever it holds.
	for permission, literal := range map[string]string{
		"recipes.import":  `"recipes.import"`,
		`rec"ipes\import`: `"rec\"ipes\\import"`,
	} {
		text := facade(permission)
		for _, want := range []string{
			"export const RecipeGraphImportPermission = " + literal + ";\n",
			"  importPermission: RecipeGraphImportPermission,\n",
			"options.permissions covers RecipeGraphImportPermission",
		} {
			if strings.Count(text, want) != 1 {
				t.Errorf("the facade of a database whose import permission is %s holds %q %d times, want once", permission, want, strings.Count(text, want))
			}
		}
	}
	if text := facade(""); strings.Contains(text, "ImportPermission") || strings.Contains(text, "importPermission") {
		t.Errorf("the facade of a database that sets no import permission names one:\n%s", text)
	}
}
