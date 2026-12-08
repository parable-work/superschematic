package apigen_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/loader/verify"
	ir "github.com/parable-work/superschematic/ir"
)

// withReleasedPartOperations adds to fixture-graph-api a view of
// PartReleased, the released table the loader adds beside
// fixture-version-graph-db's Part (D139), and a read and two lists of it,
// and has the verifier fill them as the loader fills an authored
// @tableOperation. No TypeScript schema can name PartReleased, which is
// no class of the schema, so the test adds them to the loaded IR.
func withReleasedPartOperations(t *testing.T, api, db *ir.Schema) {
	t.Helper()
	uuid := ir.TypeRef{Name: "Identity.UUID"}
	str := ir.TypeRef{Name: "string"}
	api.Types["PartView"] = &ir.TypeDef{Name: "PartView", Owner: "src/parts.schema.ts", Role: ir.RoleAPIView,
		Source: &ir.SourceRef{Target: graphFixtures.db + ".PartReleased"}, Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: uuid, Required: true},
			{Name: "entityKey", TypeRef: uuid, Required: true},
			{Name: "rank", TypeRef: str, Required: true},
			{Name: "heading", TypeRef: str, Required: true},
		}}
	page := func() *ir.OperationPage { return &ir.OperationPage{DefaultLimit: 20, MaxLimit: 100} }
	id := &ir.ArgumentDef{Name: "id", TypeRef: uuid, Required: true}
	recipeID := &ir.ArgumentDef{Name: "recipeId", TypeRef: uuid, Required: true}
	api.OperationSets = append(api.OperationSets, &ir.OperationSet{Name: "ReleasedParts", Operations: []*ir.FieldDef{
		{Name: "getReleasedPart", HTTPMethod: "GET", RestPath: "released-parts/{id}", Required: true, Auth: true,
			TypeRef: ir.TypeRef{Name: "PartView"}, TableOperation: &ir.TableOperation{}, Arguments: []*ir.ArgumentDef{id}},
		{Name: "listReleasedParts", HTTPMethod: "GET", RestPath: "released-parts", Required: true, Auth: true, Page: page(),
			TypeRef: ir.TypeRef{Name: "PartView", IsArray: true}, TableOperation: &ir.TableOperation{}},
		{Name: "listRecipeReleasedParts", HTTPMethod: "GET", RestPath: "recipes/{recipeId}/released-parts", Required: true, Auth: true, Page: page(),
			TypeRef: ir.TypeRef{Name: "PartView", IsArray: true}, TableOperation: &ir.TableOperation{}, Arguments: []*ir.ArgumentDef{recipeID}},
	}})
	res := verify.CheckTableOperations(api, verify.Input{
		Database:      db,
		Dependencies:  map[string]ir.SchemaKind{graphFixtures.db: ir.SchemaKindDB},
		ExternalTypes: map[string]*ir.TypeDef{graphFixtures.db + ".PartReleased": db.Types["PartReleased"]},
	})
	if err := res.Err(); err != nil {
		t.Fatalf("the released table's operations: %v", err)
	}
}

// TestReleasedTableOperationsCompile builds and vets fixture-graph-api's
// Go API module with a read and lists of PartReleased beside the graph's
// operations: tables.go reads the released rows through the ORM's
// read-only repository of the table, which has no write (D139).
func TestReleasedTableOperationsCompile(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}
	api, db := loadFixturePair(t, graphFixtures)
	withReleasedPartOperations(t, api, db)
	apiDir, _ := writeFixtureModulesWith(t, graphFixtures, api, db, nil)
	buildGoModule(t, apiDir)
	tables, err := os.ReadFile(filepath.Join(apiDir, "tables.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"func tableReleasedPartsGetReleasedPart(",
		"func tableReleasedPartsListReleasedParts(",
		"func tableReleasedPartsListRecipeReleasedParts(",
		"PartReleased",
	} {
		if !strings.Contains(string(tables), want) {
			t.Errorf("tables.go holds no %q", want)
		}
	}
}
