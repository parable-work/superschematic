package apigen_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/goldentest"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

// generateRefsAPI is the API output of fixture-refs-api, whose fields and
// arguments refer to the catalog's items and whose listing has a search
// (D61, D62).
func generateRefsAPI(t *testing.T) *apigen.APIOutput {
	t.Helper()
	schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-refs-api"))
	if err != nil {
		t.Fatalf("load fixture-refs-api: %v", err)
	}
	output, err := apigen.Generate(schema, apigen.Options{
		Provider:    sessionauth.Provider{},
		SchemaName:  "fixture-refs-api",
		ModulePath:  "example.com/schemas/api/fixture-refs-api",
		TypesModule: "example.com/schemas/types/go/fixture-refs-api",
		Clock:       codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
	})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	return output
}

// TestRefsOpenAPIGolden pins the OpenAPI document of fixture-refs-api: each
// value that refers to an item gives its resolved reference under
// x-superschematic-reference, on a field's property (a basket line's
// itemId, inside a list of lines; the gift's sku, every member said), on
// a query parameter (ids, the lookup, on the list) and on a path
// parameter (getItem's itemId); a kind's code, an enum's value, beside an
// allOf of its $ref (a shelf entry's kind, and shelveItem's body
// argument); the search argument's parameter says
// x-superschematic-search. Regenerate with:
// go test ./internal/generator/apigen -run TestRefsOpenAPIGolden -update
func TestRefsOpenAPIGolden(t *testing.T) {
	got := []byte(generateRefsAPI(t).OpenAPISpecRaw)
	goldenPath := filepath.Join("testdata", "golden", "fixture-refs-api", "openapi.json")
	if goldentest.Updating() {
		if err := os.MkdirAll(filepath.Dir(goldenPath), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(goldenPath, got, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(goldenPath)
	if err != nil {
		t.Fatalf("missing golden (run with -update): %v", err)
	}
	if string(got) != string(want) {
		t.Errorf("openapi.json differs from %s; run with -update and review the diff\ngot:\n%s", goldenPath, got)
	}
}

// TestRefsOpenAPIPlacesEachKey reads the placements the golden pins, so a
// regenerated golden that drops one fails here. listItems, the items'
// options, searches by q, so each reference to an item names it (D61,
// amended); the options are the API's own, so none names a service.
func TestRefsOpenAPIPlacesEachKey(t *testing.T) {
	doc := decodeOpenAPI(t, generateRefsAPI(t).OpenAPISpecRaw)
	byID := map[string]any{
		"target": "#/components/schemas/ItemView", "options": "CatalogListItemsHandler",
		"value": "id", "label": "name", "lookup": "ids", "search": "q",
	}
	bySku := map[string]any{
		"target": "#/components/schemas/ItemView", "options": "CatalogListItemsHandler",
		"value": "sku", "label": "name", "search": "q",
	}
	schemas := doc["components"].(map[string]any)["schemas"].(map[string]any)
	property := func(component, name string) map[string]any {
		t.Helper()
		return schemas[component].(map[string]any)["properties"].(map[string]any)[name].(map[string]any)
	}
	parameter := func(path, method, name string) map[string]any {
		t.Helper()
		operation := doc["paths"].(map[string]any)[path].(map[string]any)[method].(map[string]any)
		for _, p := range operation["parameters"].([]any) {
			if p := p.(map[string]any); p["name"] == name {
				return p
			}
		}
		t.Fatalf("%s %s has no parameter %s", method, path, name)
		return nil
	}
	for _, tc := range []struct {
		where string
		got   map[string]any
		want  any
	}{
		{"BasketLine.itemId", property("BasketLine", "itemId"), byID},
		{"BasketInput.giftSku", property("BasketInput", "giftSku"), bySku},
		{"listItems(ids)", parameter("/api/items", "get", "ids"), byID},
		{"getItem(itemId)", parameter("/api/items/{itemId}", "get", "itemId"), byID},
	} {
		if !reflect.DeepEqual(tc.got[apigen.OpenAPIReferenceKey], tc.want) {
			t.Errorf("%s: %s = %v, want %v", tc.where, apigen.OpenAPIReferenceKey, tc.got[apigen.OpenAPIReferenceKey], tc.want)
		}
	}
	listItems := doc["paths"].(map[string]any)["/api/items"].(map[string]any)["get"].(map[string]any)
	if listItems["operationId"] != byID["options"] {
		t.Errorf("options names %v, but listItems' operationId is %v", byID["options"], listItems["operationId"])
	}
	if ids := parameter("/api/items", "get", "ids"); ids["schema"].(map[string]any)[apigen.OpenAPIReferenceKey] != nil {
		t.Error("listItems(ids): the reference is on the list's items too; it sits on the parameter")
	}
	if q := parameter("/api/items", "get", "q"); q[apigen.OpenAPISearchKey] != true || q[apigen.OpenAPIReferenceKey] != nil {
		t.Errorf("listItems(q) = %v, want %s true and no reference", q, apigen.OpenAPISearchKey)
	}
	if p := parameter("/api/items", "get", "inStock"); p[apigen.OpenAPISearchKey] != nil || p[apigen.OpenAPIReferenceKey] != nil {
		t.Errorf("listItems(inStock) carries a vendor key: %v", p)
	}
	if line := property("BasketLine", "quantity"); line[apigen.OpenAPIReferenceKey] != nil {
		t.Errorf("BasketLine.quantity refers: %v", line)
	}

	// A reference whose value is an enum's sits beside an allOf that holds
	// the enum's $ref, on a field's property and a body argument's: OpenAPI
	// 3.0.3 ignores the siblings of a bare $ref.
	byCode := map[string]any{
		"target": "#/components/schemas/KindView", "options": "CatalogListKindsHandler",
		"value": "code", "label": "name",
	}
	shelve := doc["paths"].(map[string]any)["/api/items/{itemId}/shelf"].(map[string]any)["post"].(map[string]any)
	body := shelve["requestBody"].(map[string]any)["content"].(map[string]any)["application/json"].(map[string]any)["schema"].(map[string]any)
	wantKind := map[string]any{
		"allOf":                    []any{map[string]any{"$ref": "#/components/schemas/ItemKind"}},
		apigen.OpenAPIReferenceKey: byCode,
	}
	for where, got := range map[string]map[string]any{
		"ShelfEntry.kind":  property("ShelfEntry", "kind"),
		"shelveItem(kind)": body["properties"].(map[string]any)["kind"].(map[string]any),
	} {
		if !reflect.DeepEqual(got, wantKind) {
			t.Errorf("%s = %v, want %v", where, got, wantKind)
		}
	}
	if code := property("KindView", "code"); !reflect.DeepEqual(code, map[string]any{"$ref": "#/components/schemas/ItemKind"}) {
		t.Errorf("KindView.code, which refers to nothing, = %v, want its bare $ref", code)
	}
}

// TestAReferenceToAComponentSitsBesideAnAllOf: a field whose value is a
// component's, an enum's here, gives its reference on a schema that
// OpenAPI reads: beside an allOf that holds the $ref when the property is
// the $ref itself, with the field's description beside it too; beside the
// oneOf of a nullable value; and on a list, beside its items.
func TestAReferenceToAComponentSitsBesideAnAllOf(t *testing.T) {
	api := ir.NewSchema("shop", ir.SchemaKindAPI)
	api.Enums["Kind"] = &ir.EnumDef{Name: "Kind", Values: []ir.EnumValueDef{{Name: "A"}, {Name: "B"}}}
	refersToKind := func() *ir.ReferenceDef { return &ir.ReferenceDef{Type: "KindView", Value: "code", Label: "name"} }
	api.Types["KindView"] = &ir.TypeDef{Name: "KindView", Role: ir.RoleAPIView, Fields: []*ir.FieldDef{
		{Name: "code", TypeRef: ir.TypeRef{Name: "Kind"}, Required: true},
		{Name: "name", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
	}}
	api.Types["ThingView"] = &ir.TypeDef{Name: "ThingView", Role: ir.RoleAPIView, Fields: []*ir.FieldDef{
		{Name: "id", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
		{Name: "kind", TypeRef: ir.TypeRef{Name: "Kind"}, Required: true, Description: "The thing's kind.", References: refersToKind()},
		{Name: "maybeKind", TypeRef: ir.TypeRef{Name: "Kind"}, References: refersToKind()},
		{Name: "kinds", TypeRef: ir.TypeRef{Name: "Kind", IsArray: true}, Required: true, References: refersToKind()},
	}}
	api.OperationSets = []*ir.OperationSet{{Name: "Catalog", Operations: []*ir.FieldDef{
		{Name: "listKinds", HTTPMethod: "GET", RestPath: "kinds", TypeRef: ir.TypeRef{Name: "KindView", IsArray: true}, Required: true},
		{Name: "listThings", HTTPMethod: "GET", RestPath: "things", TypeRef: ir.TypeRef{Name: "ThingView", IsArray: true}, Required: true},
	}}}
	output, err := apigen.Generate(api, apigen.Options{
		Provider: sessionauth.Provider{}, SchemaName: "shop", ModulePath: "example.com/a", TypesModule: "example.com/b",
		Clock: codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
	})
	if err != nil {
		t.Fatal(err)
	}
	doc := decodeOpenAPI(t, output.OpenAPISpecRaw)
	properties := doc["components"].(map[string]any)["schemas"].(map[string]any)["ThingView"].(map[string]any)["properties"].(map[string]any)
	ref := map[string]any{"$ref": "#/components/schemas/Kind"}
	key := map[string]any{"target": "#/components/schemas/KindView", "options": "CatalogListKindsHandler", "value": "code", "label": "name"}
	for name, want := range map[string]map[string]any{
		"kind": {"allOf": []any{ref}, "description": "The thing's kind.", apigen.OpenAPIReferenceKey: key},
		"maybeKind": {"oneOf": []any{ref, map[string]any{"type": "string", "nullable": true, "enum": []any{nil}}},
			apigen.OpenAPIReferenceKey: key},
		"kinds": {"type": "array", "items": ref, apigen.OpenAPIReferenceKey: key},
	} {
		if got := properties[name]; !reflect.DeepEqual(got, any(want)) {
			t.Errorf("ThingView.%s = %v, want %v", name, got, want)
		}
	}
}

// TestADerivedReferenceIsDocumentedAsAWrittenOne: a relation's key on a
// type with @source, which declares no RefersTo, refers to the API's type
// sourced from the relation's table (D61, amended), and the documents
// write it as they write the RefersTo an author could have written.
func TestADerivedReferenceIsDocumentedAsAWrittenOne(t *testing.T) {
	derived := generateShop(t, nil)
	written := generateShop(t, &ir.ReferenceDef{Type: "ProductView"})

	key := func(output *apigen.APIOutput) any {
		t.Helper()
		doc := decodeOpenAPI(t, output.OpenAPISpecRaw)
		line := doc["components"].(map[string]any)["schemas"].(map[string]any)["OrderLineView"].(map[string]any)
		return line["properties"].(map[string]any)["productId"].(map[string]any)[apigen.OpenAPIReferenceKey]
	}
	want := map[string]any{"target": "#/components/schemas/ProductView", "options": "CatalogListProductsHandler", "value": "id", "label": "name"}
	if got := key(derived); !reflect.DeepEqual(got, want) {
		t.Fatalf("the derived reference is documented as %v, want %v", got, want)
	}
	if got := key(written); !reflect.DeepEqual(got, want) {
		t.Fatalf("the written reference is documented as %v, want %v", got, want)
	}

	toolReference := func(output *apigen.APIOutput) *apigen.Reference {
		t.Helper()
		for _, field := range output.TypeFields["OrderLineView"] {
			if field.Name == "productId" {
				return field.Reference
			}
		}
		t.Fatal("OrderLineView has no productId")
		return nil
	}
	wantTool := &apigen.Reference{
		Target: "ProductView", OptionsOperationID: "CatalogListProductsHandler", OptionsTool: "catalog.listProducts",
		Value: "id", Label: "name",
	}
	if got := toolReference(derived); !reflect.DeepEqual(got, wantTool) {
		t.Fatalf("the derived reference the tools read is %+v, want %+v", got, wantTool)
	}
	if got := toolReference(written); !reflect.DeepEqual(got, wantTool) {
		t.Fatalf("the written reference the tools read is %+v, want %+v", got, wantTool)
	}
}

// TestADependencysReferenceIsHeldToTheFieldsType: an API returns a type of
// an API dependency (D66) whose fields say RefersTo. The reference is read
// against the API, whose operations its documents name, so it holds only
// when the value it resolves to there is of the field's type: shelfItemId,
// a string, does not refer to ItemView, whose id is an Identity.UUID, in
// the document or the tools, and itemId does.
func TestADependencysReferenceIsHeldToTheFieldsType(t *testing.T) {
	uuid := &ir.ScalarDef{Name: "Identity.UUID", LanguagePrimitive: ir.LanguageString, TypeMappings: map[string]string{"go": "string"}}
	shelves := ir.NewSchema("shelves-api", ir.SchemaKindAPI)
	shelves.Scalars["Identity.UUID"] = uuid
	shelves.Types["ShelfLine"] = &ir.TypeDef{Name: "ShelfLine", Role: ir.RoleAPIView, Fields: []*ir.FieldDef{
		{Name: "itemId", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, References: &ir.ReferenceDef{Type: "ItemView"}},
		{Name: "shelfItemId", TypeRef: ir.TypeRef{Name: "string"}, Required: true, References: &ir.ReferenceDef{Type: "ItemView"}},
	}}

	api := ir.NewSchema("shop", ir.SchemaKindAPI)
	api.Scalars["Identity.UUID"] = uuid
	api.Imports = []ir.Import{{Package: "@schemas/shelves-api", Types: []string{"ShelfLine"}}}
	api.Types["ItemView"] = &ir.TypeDef{Name: "ItemView", Role: ir.RoleAPIView, Fields: []*ir.FieldDef{
		{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true},
	}}
	api.OperationSets = []*ir.OperationSet{{Name: "Catalog", Operations: []*ir.FieldDef{
		{Name: "listItems", HTTPMethod: "GET", RestPath: "items", TypeRef: ir.TypeRef{Name: "ItemView", IsArray: true}, Required: true},
		{Name: "listShelfLines", HTTPMethod: "GET", RestPath: "lines", TypeRef: ir.TypeRef{Name: "ShelfLine", IsArray: true}, Required: true},
	}}}
	output, err := apigen.Generate(api, apigen.Options{
		Provider:     sessionauth.Provider{},
		SchemaName:   "shop",
		ModulePath:   "example.com/schemas/api/shop",
		TypesModule:  "example.com/schemas/types/go/shop",
		Dependencies: map[string]*ir.Schema{"shelves-api": shelves},
		Clock:        codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
	})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}

	doc := decodeOpenAPI(t, output.OpenAPISpecRaw)
	properties := doc["components"].(map[string]any)["schemas"].(map[string]any)["ShelfLine"].(map[string]any)["properties"].(map[string]any)
	tools := map[string]*apigen.Reference{}
	for _, field := range output.TypeFields["ShelfLine"] {
		tools[field.Name] = field.Reference
	}
	for name, refers := range map[string]bool{"itemId": true, "shelfItemId": false} {
		key := properties[name].(map[string]any)[apigen.OpenAPIReferenceKey]
		if (key != nil) != refers || (tools[name] != nil) != refers {
			t.Errorf("ShelfLine.%s: the document's key is %v and the tools' reference %+v; want a reference: %v", name, key, tools[name], refers)
		}
	}
}

// TestAComponentTwoDependenciesDeclareIsTheImportedOne: a General
// dependency, a-types, and an API dependency, shelves-api, both declare
// ShelfView, and the API imports it from shelves-api, whose name sorts
// last. The component is built from the imported type on every run, the
// type a reference to ShelfView resolves to (D61, amended; D66), and its
// reference key reads that type's fields.
func TestAComponentTwoDependenciesDeclareIsTheImportedOne(t *testing.T) {
	uuid := &ir.ScalarDef{Name: "Identity.UUID", LanguagePrimitive: ir.LanguageString, TypeMappings: map[string]string{"go": "string"}}
	general := ir.NewSchema("a-types", ir.SchemaKindGeneral)
	general.Scalars["Identity.UUID"] = uuid
	general.Types["ShelfView"] = &ir.TypeDef{Name: "ShelfView", Role: ir.RoleAPIView, Fields: []*ir.FieldDef{
		{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true},
		{Name: "name", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
	}}
	shelves := ir.NewSchema("shelves-api", ir.SchemaKindAPI)
	shelves.Scalars["Identity.UUID"] = uuid
	shelves.Types["ShelfView"] = &ir.TypeDef{Name: "ShelfView", Role: ir.RoleAPIView, Fields: []*ir.FieldDef{
		{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true},
		{Name: "itemId", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, References: &ir.ReferenceDef{Type: "ItemView"}},
	}}

	api := ir.NewSchema("shop", ir.SchemaKindAPI)
	api.Scalars["Identity.UUID"] = uuid
	api.Imports = []ir.Import{{Package: "@schemas/shelves-api", Types: []string{"ShelfView"}}}
	api.Types["ItemView"] = &ir.TypeDef{Name: "ItemView", Role: ir.RoleAPIView, Fields: []*ir.FieldDef{
		{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true},
	}}
	api.OperationSets = []*ir.OperationSet{{Name: "Catalog", Operations: []*ir.FieldDef{
		{Name: "listItems", HTTPMethod: "GET", RestPath: "items", TypeRef: ir.TypeRef{Name: "ItemView", IsArray: true}, Required: true},
		{Name: "listShelves", HTTPMethod: "GET", RestPath: "shelves", TypeRef: ir.TypeRef{Name: "ShelfView", IsArray: true}, Required: true},
	}}}
	for run := 0; run < 20; run++ {
		output, err := apigen.Generate(api, apigen.Options{
			Provider:     sessionauth.Provider{},
			SchemaName:   "shop",
			ModulePath:   "example.com/schemas/api/shop",
			TypesModule:  "example.com/schemas/types/go/shop",
			Dependencies: map[string]*ir.Schema{"a-types": general, "shelves-api": shelves},
			Clock:        codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
		})
		if err != nil {
			t.Fatalf("generate: %v", err)
		}
		doc := decodeOpenAPI(t, output.OpenAPISpecRaw)
		properties := doc["components"].(map[string]any)["schemas"].(map[string]any)["ShelfView"].(map[string]any)["properties"].(map[string]any)
		item, ok := properties["itemId"].(map[string]any)
		if !ok || properties["name"] != nil {
			t.Fatalf("run %d: ShelfView's properties are %v, want shelves-api's id and itemId", run, properties)
		}
		if item[apigen.OpenAPIReferenceKey] == nil {
			t.Fatalf("run %d: ShelfView.itemId has no reference key: %v", run, item)
		}
	}
}

// TestAReferenceToADependencysOptionsNamesItsService: an API's input
// refers to ShelfView, which its API dependency shelves-api declares and
// lists, and none of the API's own operations lists (D61, amended; D66).
// The documents' reference names the dependency as its service, its
// options by the dependency's operationId and tool name, and the search
// and lookup of that operation. A reference whose options are the API's
// own names no service.
func TestAReferenceToADependencysOptionsNamesItsService(t *testing.T) {
	uuid := &ir.ScalarDef{Name: "Identity.UUID", LanguagePrimitive: ir.LanguageString, TypeMappings: map[string]string{"go": "string"}}
	shelves := ir.NewSchema("shelves-api", ir.SchemaKindAPI)
	shelves.Scalars["Identity.UUID"] = uuid
	shelves.Types["ShelfView"] = &ir.TypeDef{Name: "ShelfView", Role: ir.RoleAPIView, Display: &ir.TypeDisplay{TitleField: "title"}, Fields: []*ir.FieldDef{
		{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true},
		{Name: "title", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
	}}
	shelves.OperationSets = []*ir.OperationSet{{Name: "ShelfQueries", Operations: []*ir.FieldDef{
		{Name: "list_shelves", HTTPMethod: "GET", RestPath: "shelves", TypeRef: ir.TypeRef{Name: "ShelfView", IsArray: true}, Required: true, Arguments: []*ir.ArgumentDef{
			{Name: "q", TypeRef: ir.TypeRef{Name: "string"}, IsQuery: true, Search: true},
			{Name: "ids", TypeRef: ir.TypeRef{Name: "Identity.UUID", IsArray: true}, IsQuery: true, References: &ir.ReferenceDef{Type: "ShelfView"}},
		}},
	}}}

	api := ir.NewSchema("shop", ir.SchemaKindAPI)
	api.Scalars["Identity.UUID"] = uuid
	api.Imports = []ir.Import{{Package: "@schemas/shelves-api", Types: []string{"ShelfView"}}}
	api.Types["ItemView"] = &ir.TypeDef{Name: "ItemView", Role: ir.RoleAPIView, Fields: []*ir.FieldDef{
		{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true},
	}}
	api.Types["PlaceInput"] = &ir.TypeDef{Name: "PlaceInput", Role: ir.RoleAPIInput, Fields: []*ir.FieldDef{
		{Name: "shelfId", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, References: &ir.ReferenceDef{Type: "ShelfView"}},
		{Name: "itemId", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, References: &ir.ReferenceDef{Type: "ItemView"}},
	}}
	api.OperationSets = []*ir.OperationSet{{Name: "Catalog", Operations: []*ir.FieldDef{
		{Name: "listItems", HTTPMethod: "GET", RestPath: "items", TypeRef: ir.TypeRef{Name: "ItemView", IsArray: true}, Required: true},
		{Name: "place", HTTPMethod: "POST", RestPath: "places", TypeRef: ir.TypeRef{Name: "string"}, Required: true, Arguments: []*ir.ArgumentDef{
			{Name: "input", TypeRef: ir.TypeRef{Name: "PlaceInput"}, Required: true},
		}},
	}}}
	output, err := apigen.Generate(api, apigen.Options{
		Provider:     sessionauth.Provider{},
		SchemaName:   "shop",
		ModulePath:   "example.com/schemas/api/shop",
		TypesModule:  "example.com/schemas/types/go/shop",
		Dependencies: map[string]*ir.Schema{"shelves-api": shelves},
		Clock:        codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
	})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}

	doc := decodeOpenAPI(t, output.OpenAPISpecRaw)
	properties := doc["components"].(map[string]any)["schemas"].(map[string]any)["PlaceInput"].(map[string]any)["properties"].(map[string]any)
	for name, want := range map[string]map[string]any{
		"shelfId": {
			"target": "#/components/schemas/ShelfView", "options": "ShelfListShelvesHandler", "service": "shelves-api",
			"value": "id", "label": "title", "lookup": "ids", "search": "q",
		},
		"itemId": {"target": "#/components/schemas/ItemView", "options": "CatalogListItemsHandler", "value": "id"},
	} {
		if got := properties[name].(map[string]any)[apigen.OpenAPIReferenceKey]; !reflect.DeepEqual(got, any(want)) {
			t.Errorf("PlaceInput.%s: %s = %v, want %v", name, apigen.OpenAPIReferenceKey, got, want)
		}
	}

	tools := map[string]*apigen.Reference{}
	for _, field := range output.TypeFields["PlaceInput"] {
		tools[field.Name] = field.Reference
	}
	wantShelf := &apigen.Reference{
		Target: "ShelfView", OptionsOperationID: "ShelfListShelvesHandler", OptionsTool: "shelf.listShelves",
		Value: "id", Label: "title", Lookup: "ids", Search: "q", Service: "shelves-api",
	}
	if got := tools["shelfId"]; !reflect.DeepEqual(got, wantShelf) {
		t.Errorf("the tools read shelfId's reference as %+v, want %+v", got, wantShelf)
	}
	if got := tools["itemId"]; got == nil || got.Service != "" || got.OptionsTool != "catalog.listItems" {
		t.Errorf("the tools read itemId's reference as %+v, want the API's own catalog.listItems", got)
	}
}

// generateShop is the API output of a shop whose order line, sourced from
// shop-db's OrderLine, holds the key of its product relation, productId,
// with ref as its RefersTo (nil for none). ProductView is sourced from
// shop-db's Product, and listProducts lists it.
func generateShop(t *testing.T, ref *ir.ReferenceDef) *apigen.APIOutput {
	t.Helper()
	uuid := &ir.ScalarDef{Name: "Identity.UUID", LanguagePrimitive: ir.LanguageString, TypeMappings: map[string]string{"go": "string"}}
	db := ir.NewSchema("shop-db", ir.SchemaKindDB)
	db.Scalars["Identity.UUID"] = uuid
	db.Types["Product"] = &ir.TypeDef{Name: "Product", Role: ir.RoleDBTable, Fields: []*ir.FieldDef{
		{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, Key: true},
		{Name: "name", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
	}}
	db.Types["OrderLine"] = &ir.TypeDef{Name: "OrderLine", Role: ir.RoleDBTable, Fields: []*ir.FieldDef{
		{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, Key: true},
		{Name: "product", TypeRef: ir.TypeRef{Name: "Product"}, Required: true, Relation: &ir.RelationDef{Type: "Product"}},
		{Name: "quantity", TypeRef: ir.TypeRef{Name: "number"}, Required: true},
	}}

	api := ir.NewSchema("shop", ir.SchemaKindAPI)
	api.Scalars["Identity.UUID"] = uuid
	api.Types["OrderLineView"] = &ir.TypeDef{Name: "OrderLineView", Role: ir.RoleAPIView, Source: &ir.SourceRef{Target: "shop-db.OrderLine"}, Fields: []*ir.FieldDef{
		{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true},
		{Name: "productId", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, References: ref},
		{Name: "quantity", TypeRef: ir.TypeRef{Name: "number"}, Required: true},
	}}
	api.Types["ProductView"] = &ir.TypeDef{Name: "ProductView", Role: ir.RoleAPIView, Source: &ir.SourceRef{Target: "shop-db.Product"}, Display: &ir.TypeDisplay{TitleField: "name"}, Fields: []*ir.FieldDef{
		{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true},
		{Name: "name", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
	}}
	api.OperationSets = []*ir.OperationSet{{Name: "Catalog", Operations: []*ir.FieldDef{
		{Name: "listProducts", HTTPMethod: "GET", RestPath: "products", TypeRef: ir.TypeRef{Name: "ProductView", IsArray: true}, Required: true},
		{Name: "listOrderLines", HTTPMethod: "GET", RestPath: "lines", TypeRef: ir.TypeRef{Name: "OrderLineView", IsArray: true}, Required: true},
	}}}

	output, err := apigen.Generate(api, apigen.Options{
		Provider:     sessionauth.Provider{},
		SchemaName:   "shop",
		ModulePath:   "example.com/schemas/api/shop",
		TypesModule:  "example.com/schemas/types/go/shop",
		Dependencies: map[string]*ir.Schema{"shop-db": db},
		Clock:        codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
	})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	return output
}

func decodeOpenAPI(t *testing.T, raw string) map[string]any {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal([]byte(raw), &doc); err != nil {
		t.Fatalf("decode the OpenAPI document: %v", err)
	}
	return doc
}

func TestRefsSearchAndSortOpenAPIVendorExtensionPrefixAndHookPrecedence(t *testing.T) {
	names := naming.Naming{VendorExtensionPrefix: "x-acme"}

	refsSchema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-refs-api"))
	if err != nil {
		t.Fatalf("load fixture-refs-api: %v", err)
	}
	refsOutput, err := apigen.Generate(refsSchema, apigen.Options{
		Provider:    sessionauth.Provider{},
		SchemaName:  "fixture-refs-api",
		ModulePath:  "example.com/schemas/api/fixture-refs-api",
		TypesModule: "example.com/schemas/types/go/fixture-refs-api",
		Naming:      names,
		Clock:       codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
	})
	if err != nil {
		t.Fatalf("generate refs: %v", err)
	}
	if strings.Contains(refsOutput.OpenAPISpecRaw, "x-superschematic") {
		t.Errorf("refs OpenAPI spec leaked default prefix:\n%s", refsOutput.OpenAPISpecRaw)
	}
	refsDoc := decodeOpenAPI(t, refsOutput.OpenAPISpecRaw)
	schemas := refsDoc["components"].(map[string]any)["schemas"].(map[string]any)
	itemIDProp := schemas["BasketLine"].(map[string]any)["properties"].(map[string]any)["itemId"].(map[string]any)
	if itemIDProp["x-acme-reference"] == nil || itemIDProp[apigen.OpenAPIReferenceKey] != nil {
		t.Errorf("BasketLine.itemId = %v, want x-acme-reference only", itemIDProp)
	}
	findParam := func(doc map[string]any, path, method, name string) map[string]any {
		t.Helper()
		op := doc["paths"].(map[string]any)[path].(map[string]any)[method].(map[string]any)
		for _, p := range op["parameters"].([]any) {
			if m := p.(map[string]any); m["name"] == name {
				return m
			}
		}
		t.Fatalf("missing parameter %s on %s %s", name, method, path)
		return nil
	}
	if ids := findParam(refsDoc, "/api/items", "get", "ids"); ids["x-acme-reference"] == nil || ids[apigen.OpenAPIReferenceKey] != nil {
		t.Errorf("listItems(ids) = %v, want x-acme-reference only", ids)
	}
	if itemID := findParam(refsDoc, "/api/items/{itemId}", "get", "itemId"); itemID["x-acme-reference"] == nil || itemID[apigen.OpenAPIReferenceKey] != nil {
		t.Errorf("getItem(itemId) = %v, want x-acme-reference only", itemID)
	}
	if q := findParam(refsDoc, "/api/items", "get", "q"); q["x-acme-search"] != true || q[apigen.OpenAPISearchKey] != nil {
		t.Errorf("listItems(q) = %v, want x-acme-search true only", q)
	}
	shelve := refsDoc["paths"].(map[string]any)["/api/items/{itemId}/shelf"].(map[string]any)["post"].(map[string]any)
	kindProp := shelve["requestBody"].(map[string]any)["content"].(map[string]any)["application/json"].(map[string]any)["schema"].(map[string]any)["properties"].(map[string]any)["kind"].(map[string]any)
	if kindProp["x-acme-reference"] == nil || kindProp[apigen.OpenAPIReferenceKey] != nil {
		t.Errorf("shelveItem(kind) = %v, want x-acme-reference only", kindProp)
	}

	// OpenAPIHook runs after prefix seeding and takes precedence.
	hookedRefs, err := apigen.Generate(refsSchema, apigen.Options{
		Provider:    sessionauth.Provider{},
		SchemaName:  "fixture-refs-api",
		ModulePath:  "example.com/schemas/api/fixture-refs-api",
		TypesModule: "example.com/schemas/types/go/fixture-refs-api",
		Naming:      names,
		Clock:       codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
		OpenAPIHooks: []apigen.OpenAPIHook{{
			Name: "rename-search",
			Edit: func(_ *ir.Schema, doc map[string]any) error {
				op := doc["paths"].(map[string]any)["/api/items"].(map[string]any)["get"].(map[string]any)
				for _, p := range op["parameters"].([]any) {
					m := p.(map[string]any)
					if m["name"] == "q" {
						if m["x-acme-search"] != true {
							t.Errorf("OpenAPIHook did not see naming-seeded x-acme-search")
						}
						delete(m, "x-acme-search")
						m["x-custom-search"] = true
					}
				}
				return nil
			},
		}},
	})
	if err != nil {
		t.Fatalf("generate hooked refs: %v", err)
	}
	hookedDoc := decodeOpenAPI(t, hookedRefs.OpenAPISpecRaw)
	if q := findParam(hookedDoc, "/api/items", "get", "q"); q["x-custom-search"] != true || q["x-acme-search"] != nil {
		t.Errorf("hooked listItems(q) = %v, want x-custom-search true only", q)
	}

	// Paged API sort parameter uses <prefix>-sort.
	pagedSchema := loadPagedAPI(t)
	pagedOutput, err := apigen.Generate(pagedSchema, apigen.Options{
		Provider:    sessionauth.Provider{},
		SchemaName:  "fixture-paged-api",
		ModulePath:  "example.com/schemas/api/fixture-paged-api",
		TypesModule: "example.com/schemas/types/go/fixture-paged-api",
		Naming:      names,
		Clock:       codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
	})
	if err != nil {
		t.Fatalf("generate paged: %v", err)
	}
	if strings.Contains(pagedOutput.OpenAPISpecRaw, "x-superschematic") {
		t.Errorf("paged OpenAPI spec leaked default prefix:\n%s", pagedOutput.OpenAPISpecRaw)
	}
	pagedDoc := decodeOpenAPI(t, pagedOutput.OpenAPISpecRaw)
	if sortParam := findParam(pagedDoc, "/api/items", "get", "sort"); sortParam["x-acme-sort"] != true || sortParam[apigen.OpenAPISortKey] != nil {
		t.Errorf("listItems(sort) = %v, want x-acme-sort true only", sortParam)
	}
}
