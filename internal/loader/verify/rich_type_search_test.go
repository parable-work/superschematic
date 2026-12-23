package verify

import (
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

// TestRichTypeSearchable: @searchable takes a RichText field (#1348) as a
// body, whose document's text the index holds, and refuses one as the title
// or the scope.
func TestRichTypeSearchable(t *testing.T) {
	check := func(def ir.SearchableDef) *Result {
		schema := richTypeSchema()
		page := schema.Types["Page"]
		page.Fields = append(page.Fields, &ir.FieldDef{Name: "title", TypeRef: ir.TypeRef{Name: "string"}, Required: true})
		page.Searchable = &def
		schema.Types[ir.SearchIndexTypeName] = &ir.TypeDef{Name: ir.SearchIndexTypeName, Role: ir.RoleDBTable, SearchIndex: true}
		r := &Result{}
		checkSearchables(schema, Input{}, r)
		return r
	}
	r := check(ir.SearchableDef{Title: "title", Body: []string{"body", "title"}})
	if hasError(r, "body") {
		t.Errorf("a RichText body: %v", r.Errors)
	}
	if r := check(ir.SearchableDef{Title: "body"}); !hasError(r, "name a text field, and the document in body") {
		t.Errorf("a RichText title: %v", r.Errors)
	}
	if r := check(ir.SearchableDef{Title: "title", Scope: "body"}); !hasError(r, "a scope is one value") {
		t.Errorf("a RichText scope: %v", r.Errors)
	}
}
