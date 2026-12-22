package uimodel

import (
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

// TestRichTypeFields: a record shows a RichText field (#1348) as its
// document's text. A form leaves an optional one out and says so, and holds
// a required one as its JSON text, an empty document to start.
func TestRichTypeFields(t *testing.T) {
	document := func(name string, required bool) *ir.FieldDef {
		return &ir.FieldDef{Name: name, TypeRef: ir.TypeRef{Name: ir.RichTextScalarName}, Required: required, RichText: &ir.RichTextDef{}}
	}
	schemas := formSchema()
	schemas[0].Types["Memo"] = &ir.TypeDef{Name: "Memo", Fields: []*ir.FieldDef{document("body", true), document("summary", false)}}
	memo := schemas.ObjectType("Memo")

	for _, field := range NewRecords(schemas).RecordOf(memo).Fields {
		if field.Shape.Kind != ShapeRichText {
			t.Errorf("%s shows as %s, want %s", field.Def.Name, field.Shape.Kind, ShapeRichText)
		}
	}

	var notes []string
	form := NewForms(schemas, func(note string) { notes = append(notes, note) }).StructOf(memo)
	if len(form.Fields) != 1 || form.Fields[0].Def.Name != "body" {
		t.Fatalf("the form has %d fields, want body alone", len(form.Fields))
	}
	body := form.Fields[0]
	if body.Control != ControlJSON || !body.Required || body.Default == nil || body.Default.Text != `{"type":"doc"}` {
		t.Errorf("body's control is %+v", body)
	}
	if len(notes) != 1 || !strings.HasPrefix(notes[0], "Memo.summary is left out of its form") {
		t.Errorf("notes %q", notes)
	}
}
