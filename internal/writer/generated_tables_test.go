package writer

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/goldentest"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

// graphFixture is the DB fixture that declares a version graph.
const graphFixture = "../loader/tsreader/testdata/services/fixture-version-graph-db"

// TestGeneratedTablesOfTheFixtureAreCurrent: the tables the Recipe graph
// generates are declared in the fixture's src/tables.generated.ts as a
// build writes them (#1031), which fixture-graph-api's views name in
// @source. Rewrite it with:
//
//	go test ./internal/writer -run TestGeneratedTablesOfTheFixtureAreCurrent -update
func TestGeneratedTablesOfTheFixtureAreCurrent(t *testing.T) {
	schema, err := loader.LoadService(graphFixture)
	if err != nil {
		t.Fatalf("load the fixture: %v", err)
	}
	got, err := GeneratedTables(schema, nil)
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(graphFixture, "src", "tables.generated.ts")
	if goldentest.Updating() {
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v (rewrite it with -update)", path, err)
	}
	if string(got) != string(want) {
		t.Errorf("%s is stale: a build writes\n%s", path, got)
	}
	// Every type and enum the expansion added is declared, and nothing
	// the schema's own files declare.
	text := string(got)
	for name, td := range schema.Types {
		declared := strings.Contains(text, "export abstract class "+name+" {")
		if generated := td.Origin == ir.OriginVersionGraph; declared != generated {
			t.Errorf("%s: declared %v, generated %v", name, declared, generated)
		}
	}
	for _, name := range []string{"RecipeRef", "RecipeCommit", "RecipePatch", "RecipeRelease", "RecipeSnapshotEntry", "PartReleased"} {
		if !strings.Contains(text, "export abstract class "+name+" {") {
			t.Errorf("%s is not declared", name)
		}
	}
	for _, name := range []string{"RecipeEntityKind", "RecipePatchOperation"} {
		if !strings.Contains(text, "export enum "+name+" {") {
			t.Errorf("enum %s is not declared", name)
		}
	}
}

// TestGeneratedTablesOfASchemaWithoutAGraph: a schema with no version
// graph, and one that is no database, declare none.
func TestGeneratedTablesOfASchemaWithoutAGraph(t *testing.T) {
	for _, fixture := range []string{"fixture-db", "fixture-graph-api"} {
		schema, err := loader.LoadService(filepath.Join(filepath.Dir(graphFixture), fixture))
		if err != nil {
			t.Fatalf("load %s: %v", fixture, err)
		}
		got, err := GeneratedTables(schema, nil)
		if err != nil || got != nil {
			t.Errorf("%s: GeneratedTables = %q, %v, want none", fixture, got, err)
		}
	}
}
