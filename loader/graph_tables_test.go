package loader

import (
	"path/filepath"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

// The API fixtures whose views are of the tables fixture-version-graph-db's
// Recipe graph generates (#1031).
const (
	graphTablesAPIFixture       = "../internal/loader/tsreader/testdata/services/fixture-graph-tables-api"
	brokenGraphTablesAPIFixture = "../internal/loader/tsreader/testdata/services/broken-graph-tables-api"
)

// TestSourceNamesTheTablesAVersionGraphGenerates: a TypeScript API schema
// imports the tables its database's version graph generates from the
// database's package, where the database's build declares them
// (src/tables.generated.ts), and names them in @source as it names a table
// a schema file declares (#1031). The view of PartReleased and the view of
// RecipeRef are checked against the generated tables' fields, a relation's
// key among them, and a @tableOperation over each is bound to the table of
// the API's database.
func TestSourceNamesTheTablesAVersionGraphGenerates(t *testing.T) {
	schema, err := LoadService(filepath.FromSlash(graphTablesAPIFixture))
	if err != nil {
		t.Fatalf("LoadService: %v", err)
	}
	for view, target := range map[string]string{
		"ReleasedPartView": "fixture-version-graph-db.PartReleased",
		"RecipeRefView":    "fixture-version-graph-db.RecipeRef",
	} {
		td := schema.Types[view]
		if td == nil || td.Source == nil || td.Source.Target != target {
			t.Errorf("%s = %+v, want a view of %s", view, td, target)
		}
	}
	// A field the view leaves out is the table's, as the reader read it
	// from the declaration: the released table's commit, the ref's audit.
	for view, omitted := range map[string]string{"ReleasedPartView": "commit", "RecipeRefView": "createdBy"} {
		td := schema.Types[view]
		if td == nil || td.Source == nil {
			continue
		}
		found := false
		for _, name := range td.Source.OmittedFromSource {
			found = found || name == omitted
		}
		if !found {
			t.Errorf("%s omits %v of its source, want %s among them", view, td.Source.OmittedFromSource, omitted)
		}
	}

	want := map[string]ir.TableOperation{
		"listReleasedParts": {Kind: ir.TableOperationList, Database: "fixture-version-graph-db", Type: "PartReleased"},
		"getReleasedPart":   {Kind: ir.TableOperationRead, Database: "fixture-version-graph-db", Type: "PartReleased", Key: "id"},
		"getRecipeRef":      {Kind: ir.TableOperationRead, Database: "fixture-version-graph-db", Type: "RecipeRef", Key: "id"},
	}
	seen := 0
	for _, set := range schema.OperationSets {
		for _, op := range set.Operations {
			wanted, ok := want[op.Name]
			if !ok {
				continue
			}
			seen++
			got := op.TableOperation
			if got == nil || got.Kind != wanted.Kind || got.Database != wanted.Database || got.Type != wanted.Type || got.Key != wanted.Key {
				t.Errorf("%s.TableOperation = %+v, want %+v", op.Name, got, wanted)
			}
		}
	}
	if seen != len(want) {
		t.Errorf("the API holds %d of the %d table operations", seen, len(want))
	}
}

// TestTableOperationWritesNoTableAVersionGraphGenerates: the graph's
// operations write the tables it generates, so a @tableOperation that
// would write one is refused, as one over a member's released rows is
// (D139): it reads and lists them.
func TestTableOperationWritesNoTableAVersionGraphGenerates(t *testing.T) {
	assertLoad(t, filepath.FromSlash(brokenGraphTablesAPIFixture),
		"RecipeRefs.deleteRecipeRef: its result RecipeRefView is @source(RecipeRef), a table a version graph generates, which the graph's operations write; a @tableOperation reads and lists its rows, and a delete would write past the graph")
}
