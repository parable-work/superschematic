package validate

import (
	"reflect"
	"testing"

	"github.com/parable-work/superschematic/ir"
)

// TestRichTextFieldIsCheckedAsADocument: a RichText field is a Generic.JSON
// field whose value the document's rules hold (#1348).
func TestRichTextFieldIsCheckedAsADocument(t *testing.T) {
	card := &ir.RichTextBlock{Name: "Card", Content: ir.RichTextContentNone, Attrs: map[string]any{
		"type":       "object",
		"properties": map[string]any{"code": map[string]any{"type": "string", "pattern": "^[a-z]+$"}},
	}}
	v := New(&ir.Schema{
		Name:    "docs",
		Scalars: map[string]*ir.ScalarDef{"Generic.JSON": {Name: "Generic.JSON", TypeMappings: map[string]string{"json_schema": "any"}}},
		Types: map[string]*ir.TypeDef{"Page": {Name: "Page", Fields: []*ir.FieldDef{
			{Name: "body", TypeRef: ir.TypeRef{Name: "Generic.JSON"}, RichText: &ir.RichTextDef{Specs: []*ir.RichTextBlock{card}}},
		}}},
	})
	document := func(nodes ...any) map[string]any {
		return map[string]any{"body": map[string]any{"type": "doc", "content": nodes}}
	}
	block := func(code string) any {
		return map[string]any{"type": "Card", "attrs": map[string]any{"code": code}}
	}
	for _, value := range []map[string]any{{}, {"body": nil}, document(), document(block("abc"))} {
		if errs := v.ValidateType("Page", value); errs.HasErrors() {
			t.Errorf("%v: %v", value, errs)
		}
	}
	errs := v.ValidateType("Page", document(block("A1"), map[string]any{"type": "nope"}))
	want := []ValidationError{
		{Validator: "richText", Message: "/content/0/attrs/code: bad_attr"},
		{Validator: "richText", Message: "/content/1: unknown_type"},
	}
	if got := errs["body"]; !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}
