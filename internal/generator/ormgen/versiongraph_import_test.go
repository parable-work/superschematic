package ormgen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/sqlutil"
)

// TestTheGraphFacadeCarriesTheImportPermissionOnlyWhenSet: a version
// graph's facade names the DB service's outputs.sql.importPermission, as a
// constant its engine is made with, when the service sets it, and no
// constant otherwise (#1043). Either way it has SaveWith and its commit
// options' At and Permissions, which reach the engine, so a caller may pass
// a time and its permissions, which a graph with no import permission
// refuses.
func TestTheGraphFacadeCarriesTheImportPermissionOnlyWhenSet(t *testing.T) {
	facade := func(permission string) (graph, database string) {
		t.Helper()
		output := generateFixture(t, versionGraphFixture, func(o *Options) { o.Actor = sqlutil.Actor{ImportPermission: permission} })
		dir := t.TempDir()
		if err := WriteORM(output, dir); err != nil {
			t.Fatalf("write: %v", err)
		}
		read := func(name string) string {
			text, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil {
				t.Fatal(err)
			}
			return string(text)
		}
		return read("versiongraph_recipe.go"), read("database.go")
	}
	passed := []string{
		"func (g *RecipeGraph) SaveWith(ctx context.Context, ref types.IdentityUUID, version int64, edits RecipeEdits, opts RecipeSaveOptions) (*RecipeSaveResult, error) {\n",
		"e.SaveWith(ctx, actor, uuidText(ref), version, canonicalEdits, engine.SaveOptions{At: opts.At, Permissions: opts.Permissions})",
		"e.Commit(ctx, actor, uuidText(ref), version, engine.CommitOptions{Message: opts.Message, Tag: opts.Tag, At: opts.At, Permissions: opts.Permissions})",
		"g.resolutions(resolutions), engine.CommitOptions{Message: opts.Message, Tag: opts.Tag, At: opts.At, Permissions: opts.Permissions})",
	}
	// The name is written as a string literal, whatever it holds.
	for permission, literal := range map[string]string{
		"recipes.import":  `"recipes.import"`,
		`rec"ipes\import`: `"rec\"ipes\\import"`,
	} {
		graph, database := facade(permission)
		for _, want := range append([]string{
			"const RecipeGraphImportPermission = " + literal + "\n",
			"importPermission: RecipeGraphImportPermission,\n",
		}, passed...) {
			if strings.Count(graph, want) != 1 {
				t.Errorf("the facade of a database whose import permission is %s holds %q %d times, want once", permission, want, strings.Count(graph, want))
			}
		}
		if !strings.Contains(database, "ImportPermission: r.importPermission}") {
			t.Errorf("database.go makes the graph's engine without its import permission")
		}
	}
	graph, _ := facade("")
	if strings.Contains(graph, "GraphImportPermission") || strings.Contains(graph, "importPermission:") {
		t.Errorf("the facade of a database that sets no import permission names one:\n%s", graph)
	}
	for _, want := range passed {
		if strings.Count(graph, want) != 1 {
			t.Errorf("the facade of a database that sets no import permission holds %q %d times, want once", want, strings.Count(graph, want))
		}
	}
}
