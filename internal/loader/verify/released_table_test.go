package verify_test

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/loader/verify"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

// The released table of fixture-version-graph-db (D139): Part is a
// released member, so the loader adds PartReleased. No TypeScript schema
// can name it (it is no class of the schema), so these tests add the
// projection and the API's views of it to the loaded schemas.
const (
	releasedDB  = "fixture-version-graph-db"
	releasedAPI = "fixture-graph-api"
)

func loadReleased(t *testing.T) (api, db *ir.Schema) {
	t.Helper()
	services := filepath.Join("..", "tsreader", "testdata", "services")
	db, err := loader.LoadService(filepath.Join(services, releasedDB))
	if err != nil {
		t.Fatalf("load %s: %v", releasedDB, err)
	}
	if td := db.Types["PartReleased"]; td == nil || td.ReleasedOf != "Part" {
		t.Fatalf("%s has no PartReleased, the released table of Part: %+v", releasedDB, td)
	}
	api, err = loader.LoadService(filepath.Join(services, releasedAPI))
	if err != nil {
		t.Fatalf("load %s: %v", releasedAPI, err)
	}
	return api, db
}

// outlineProjection is a projection over PartReleased: the headings a
// recipe has released, in their order.
func outlineProjection(fields ...string) *ir.TypeDef {
	td := &ir.TypeDef{
		Name: "ReleasedOutline", Role: ir.RoleProjection, Owner: "src/outline.schema.ts",
		Projection: &ir.ProjectionDef{Name: "released_outline", Migration: "20261208120000", Source: "PartReleased"},
	}
	types := map[string]string{"id": "Identity.UUID", "entityKey": "Identity.UUID", "rank": "string", "heading": "string"}
	for _, f := range fields {
		name := types[f]
		if name == "" {
			name = "string"
		}
		td.Fields = append(td.Fields, &ir.FieldDef{Name: f, TypeRef: ir.TypeRef{Name: name}, Required: true})
	}
	return td
}

// A projection over a released table is checked against the table's
// columns as a projection over any table is.
func TestAProjectionOverAReleasedTable(t *testing.T) {
	_, db := loadReleased(t)
	db.Types["ReleasedOutline"] = outlineProjection("id", "entityKey", "rank", "heading")
	if res := verify.CheckProjections(db); res.Err() != nil {
		t.Fatalf("a projection over PartReleased: %v", res.Err())
	}

	db.Types["ReleasedOutline"] = outlineProjection("id", "instruction")
	res := verify.CheckProjections(db)
	if res.Err() == nil || !strings.Contains(res.Err().Error(), "PartReleased") {
		t.Fatalf("a projection of a field PartReleased lacks = %v, want an error naming PartReleased", res.Err())
	}
}

// releasedOperations adds to api a view and an input of PartReleased, a
// view of the ReleasedOutline projection, and the operations named.
func releasedOperations(api, db *ir.Schema, ops ...*ir.FieldDef) verify.Input {
	uuid := ir.TypeRef{Name: "Identity.UUID"}
	api.Types["PartView"] = &ir.TypeDef{Name: "PartView", Owner: "src/parts.schema.ts", Role: ir.RoleAPIView,
		Source: &ir.SourceRef{Target: releasedDB + ".PartReleased"}, Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: uuid, Required: true},
			{Name: "entityKey", TypeRef: uuid, Required: true},
			{Name: "rank", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
			{Name: "heading", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
		}}
	api.Inputs["PartInput"] = &ir.TypeDef{Name: "PartInput", Owner: "src/parts.schema.ts", Role: ir.RoleAPIInput,
		Source: &ir.SourceRef{Target: releasedDB + ".PartReleased"}, Fields: []*ir.FieldDef{
			{Name: "heading", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
		}}
	api.Types["OutlineView"] = &ir.TypeDef{Name: "OutlineView", Owner: "src/parts.schema.ts", Role: ir.RoleAPIView,
		Source: &ir.SourceRef{Target: releasedDB + ".ReleasedOutline"}, Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: uuid, Required: true},
			{Name: "heading", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
		}}
	db.Types["ReleasedOutline"] = outlineProjection("id", "entityKey", "rank", "heading")
	api.OperationSets = append(api.OperationSets, &ir.OperationSet{Name: "ReleasedParts", Operations: ops})
	deps := map[string]ir.SchemaKind{}
	for _, dep := range api.Dependencies {
		deps[dep.Name] = dep.Kind
	}
	return verify.Input{
		Database:     db,
		Dependencies: deps,
		ExternalTypes: map[string]*ir.TypeDef{
			releasedDB + ".PartReleased":    db.Types["PartReleased"],
			releasedDB + ".ReleasedOutline": db.Types["ReleasedOutline"],
		},
	}
}

// tableOp is a @tableOperation; a list is @paginated, as a generated list
// must be.
func tableOp(name, method, path, result string, list bool, args ...*ir.ArgumentDef) *ir.FieldDef {
	op := &ir.FieldDef{
		Name: name, HTTPMethod: method, RestPath: path, Required: true,
		TypeRef:        ir.TypeRef{Name: result, IsArray: list},
		TableOperation: &ir.TableOperation{},
		Arguments:      args,
	}
	if list {
		op.Page = &ir.OperationPage{DefaultLimit: 20, MaxLimit: 100}
	}
	return op
}

var (
	idArg       = &ir.ArgumentDef{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true}
	recipeIDArg = &ir.ArgumentDef{Name: "recipeId", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true}
	partBodyArg = &ir.ArgumentDef{Name: "input", TypeRef: ir.TypeRef{Name: "PartInput"}, Required: true}
)

// A @tableOperation reads and lists a released table, and a projection of
// one, through the paths every table has: the loader fills each as a read
// or a list of PartReleased, or of ReleasedOutline.
func TestTableOperationsReadAndListAReleasedTable(t *testing.T) {
	api, db := loadReleased(t)
	in := releasedOperations(api, db,
		tableOp("getPart", "GET", "parts/{id}", "PartView", false, idArg),
		tableOp("listParts", "GET", "parts", "PartView", true),
		tableOp("listRecipeParts", "GET", "recipes/{recipeId}/parts", "PartView", true, recipeIDArg),
		tableOp("getOutline", "GET", "outlines/{id}", "OutlineView", false, idArg),
		tableOp("listOutlines", "GET", "outlines", "OutlineView", true),
	)
	if res := verify.CheckTableOperations(api, in); res.Err() != nil {
		t.Fatalf("reads and lists of PartReleased: %v", res.Err())
	}
	want := map[string]ir.TableOperation{
		"getPart":         {Kind: ir.TableOperationRead, Type: "PartReleased", Key: "id"},
		"listParts":       {Kind: ir.TableOperationList, Type: "PartReleased"},
		"listRecipeParts": {Kind: ir.TableOperationList, Type: "PartReleased"},
		"getOutline":      {Kind: ir.TableOperationRead, Type: "ReleasedOutline", Key: "id", Projection: true},
		"listOutlines":    {Kind: ir.TableOperationList, Type: "ReleasedOutline", Projection: true},
	}
	set := api.OperationSets[len(api.OperationSets)-1]
	for _, op := range set.Operations {
		got, w := op.TableOperation, want[op.Name]
		if got.Kind != w.Kind || got.Type != w.Type || got.Key != w.Key || got.Projection != w.Projection || got.Database != releasedDB {
			t.Errorf("%s: TableOperation = %+v, want kind %s of %s.%s (key %q, projection %v)", op.Name, got, w.Kind, releasedDB, w.Type, w.Key, w.Projection)
		}
	}
	if parents := set.Operations[2].TableOperation.Parents; len(parents) != 1 || parents[0].Relation != "recipe" {
		t.Errorf("listRecipeParts: Parents = %+v, want the recipe relation", parents)
	}
}

// A @tableOperation that writes a released table is refused: the graph's
// release owns its rows (D139).
func TestTableOperationsRefuseAWriteOfAReleasedTable(t *testing.T) {
	for _, op := range []*ir.FieldDef{
		tableOp("createPart", "POST", "parts", "PartView", false, partBodyArg),
		tableOp("updatePart", "PATCH", "parts/{id}", "PartView", false, idArg, partBodyArg),
		tableOp("upsertPart", "PUT", "parts/{id}", "PartView", false, idArg, partBodyArg),
		tableOp("deletePart", "DELETE", "parts/{id}", "PartView", false, idArg),
	} {
		t.Run(op.Name, func(t *testing.T) {
			api, db := loadReleased(t)
			res := verify.CheckTableOperations(api, releasedOperations(api, db, op))
			want := "ReleasedParts." + op.Name + ": its result PartView is @source(PartReleased), the released rows of Part, which the graph's release writes"
			var msgs []string
			for _, d := range res.Errors {
				msgs = append(msgs, d.Error())
			}
			if !slices.ContainsFunc(msgs, func(m string) bool { return strings.Contains(m, want) }) {
				t.Fatalf("errors = %v, want one containing %q", msgs, want)
			}
		})
	}
}
