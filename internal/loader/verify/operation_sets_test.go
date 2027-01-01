package verify

import (
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

func TestOperationDatabaseAndImports(t *testing.T) {
	api := ir.NewSchema("api", ir.SchemaKindAPI)
	api.OperationSets = []*ir.OperationSet{{Name: "Docs", GraphOperations: &ir.GraphOperationsConfig{Type: "Page"}}}
	api.Dependencies = []ir.ServiceRef{{Kind: ir.SchemaKindDB, Name: "accounts"}, {Kind: ir.SchemaKindDB, Name: "docs"}}
	r := CheckGraphOperations(api, Input{})
	if len(r.Errors) != 1 || r.Errors[0].Msg != "Docs: @graphOperations(Page) runs Page's version graph on the API's database, and api names 2 DB dependencies and no authDb: set its authDb to the one that declares Page" {
		t.Fatalf("ambiguous database: %v", r.Err())
	}
	api.AuthDB = "docs"
	api.Imports = []ir.Import{{Package: "a/first", Types: []string{"Page"}}, {Package: "b/last", Types: []string{"Page"}}}
	for _, tc := range []struct {
		style           importDiagnostic
		decorator, want string
	}{
		{tableImport, "@graphOperations", "first, not from docs, its database (its authDb, or its one DB dependency)"},
		{shareImport, webhookEndpointDecorator, "last, not from docs, its database"},
		{moderationImport, "@moderationOperations", "first, not from docs, its database (#931)"},
	} {
		r = &Result{}
		importedFromDatabase(api, "docs", "Docs", tc.decorator, "Page", tc.style, r)
		if len(r.Errors) != 1 || r.Errors[0].Msg != "Docs: "+tc.decorator+" names Page, which api imports from "+tc.want {
			t.Errorf("%s: %v", tc.decorator, r.Err())
		}
	}
	api.Imports = append(api.Imports, ir.Import{Package: "project/docs", Types: []string{"Page"}})
	if err := CheckGraphOperations(api, Input{}).Err(); err != nil {
		t.Fatal(err)
	}
}
