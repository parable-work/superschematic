package verify

import (
	"slices"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

// TestRichTypeSearchable: @searchable takes a RichText field (#1348) as a
// body, which the index leaves out until its text is a column, and refuses
// one as the title or the scope.
func TestRichTypeSearchable(t *testing.T) {
	check := func(def ir.SearchableDef) (*Result, *ir.TypeDef) {
		schema := richTypeSchema()
		page := schema.Types["Page"]
		page.Fields = append(page.Fields, &ir.FieldDef{Name: "title", TypeRef: ir.TypeRef{Name: "string"}, Required: true})
		page.Searchable = &def
		schema.Types[ir.SearchIndexTypeName] = &ir.TypeDef{Name: ir.SearchIndexTypeName, Role: ir.RoleDBTable, SearchIndex: true}
		r := &Result{}
		checkSearchables(schema, Input{}, r)
		return r, page
	}
	r, page := check(ir.SearchableDef{Title: "title", Body: []string{"body", "title"}})
	if hasError(r, "body") || !slices.Equal(page.SearchBody(), []string{"title"}) {
		t.Errorf("a RichText body: %v, indexed %q", r.Errors, page.SearchBody())
	}
	if r, _ := check(ir.SearchableDef{Title: "body"}); !hasError(r, "name a text field, and the document in body") {
		t.Errorf("a RichText title: %v", r.Errors)
	}
	if r, _ := check(ir.SearchableDef{Title: "title", Scope: "body"}); !hasError(r, "a scope is one value") {
		t.Errorf("a RichText scope: %v", r.Errors)
	}
}
