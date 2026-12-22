package behaviorlayout_test

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/behaviorlayout"
	"github.com/parable-work/superschematic/loader"
)

// TestRichTypeCollaborativeOutput: the core is told a RichText field
// Collaborative names is a document (#1348), with the blocks it may hold,
// their attributes and which of those refer to a row, and nothing of a
// RichText field Collaborative does not name.
func TestRichTypeCollaborativeOutput(t *testing.T) {
	schema, err := loader.LoadService("../../loader/tsreader/testdata/services/fixture-rich-type-db")
	if err != nil {
		t.Fatal(err)
	}
	page := schema.Types["SharedPage"]
	if kind := behaviorlayout.CollaborativeFieldKind(schema, page.Fields[2]); kind != "document" {
		t.Errorf("SharedPage.%s is a %q, want a document", page.Fields[2].Name, kind)
	}
	var got, want any
	if err := json.Unmarshal(behaviorlayout.CollaborativeOutput(schema, page, "body"), &got); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(`{"type":["object","null"],"x-collaborative-kind":"document",
		"x-rich-text":{"blocks":[{"name":"InvoiceCard","content":"none","attrs":{
			"type":"object","additionalProperties":false,"required":["invoice"],
			"properties":{"invoice":{"type":"string","minLength":1,"maxLength":255},"note":{"type":["string","null"],"maxLength":20}}},
			"refs":[{"attr":"invoice","table":"Invoice"}]}]}}`), &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("SharedPage.body is described as %v, want %v", got, want)
	}
	if out := behaviorlayout.CollaborativeOutput(schema, schema.Types["Memo"], "body"); out != nil {
		t.Errorf("Memo is no Collaborative table, and its body is described as %s", out)
	}
}
