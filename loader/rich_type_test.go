package loader

import (
	"encoding/json"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// TestRichTypeLoads: what a loaded schema says of its RichText fields
// (#1348): the blocks each may hold, as a checker is given them, the
// references the blocks make, which are no relations and no columns, and
// the same of an API's view, from its column.
func TestRichTypeLoads(t *testing.T) {
	services := filepath.Join("..", "internal", "loader", "tsreader", "testdata", "services")
	db, err := LoadService(filepath.Join(services, "fixture-rich-type-db"))
	if err != nil {
		t.Fatal(err)
	}
	var columns []string
	for _, column := range db.RichTextColumns() {
		text := column.Table.Name + "." + column.Field.Name
		for _, ref := range column.Refs {
			text += " " + ref.Block + "." + ref.Attr + ">" + ref.Table
		}
		columns = append(columns, text)
	}
	if want := []string{"Memo.body InvoiceCard.invoice>Invoice Panel.backup>Invoice", "Memo.summary", "SharedPage.body InvoiceCard.invoice>Invoice"}; !reflect.DeepEqual(columns, want) {
		t.Errorf("the RichText columns are %q, want %q", columns, want)
	}
	card := db.Types["InvoiceCard"]
	if !card.JsonField || card.Fields[0].Relation != nil || card.Fields[0].TypeRef.Name != "string" {
		t.Errorf("InvoiceCard is %+v, its invoice %+v, want a JSON shape that holds a key", card, card.Fields[0])
	}

	var body map[string]any
	if err := json.Unmarshal([]byte(db.Types["SharedPage"].Fields[2].RichTextSpecJSON()), &body); err != nil {
		t.Fatal(err)
	}
	var want map[string]any
	if err := json.Unmarshal([]byte(`{"type":["object","null"],"x-rich-text":{"blocks":[{"name":"InvoiceCard","content":"none","attrs":{
		"type":"object","additionalProperties":false,"required":["invoice"],
		"properties":{"invoice":{"type":"string","minLength":1,"maxLength":255},"note":{"type":["string","null"],"maxLength":20}}},
		"refs":[{"attr":"invoice","table":"Invoice"}]}]}}`), &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(body, want) {
		t.Errorf("SharedPage.body's schema is %v, want %v", body, want)
	}

	api, err := LoadService(filepath.Join(services, "fixture-rich-type-api"))
	if err != nil {
		t.Fatal(err)
	}
	if got, want := api.Types["MemoView"].Fields[2].RichTextSpecJSON(), db.Types["Memo"].Fields[2].RichTextSpecJSON(); got != want {
		t.Errorf("MemoView.body's schema is %s, want its column's, %s", got, want)
	}
}

// TestRichTypeDataFormRefusals: a schema file is held to the rules a
// TypeScript schema is, and what the loader finds has no key in it.
func TestRichTypeDataFormRefusals(t *testing.T) {
	const schema = `name: temp-service
kind: DB
scalars:
  Generic.JSON: { name: Generic.JSON, languagePrimitive: string, typeMappings: { json_schema: any, sql: JSONB } }
types:
  Page:
    name: Page
    role: DBTable
    fields:
      - { name: id, typeRef: { name: string }, required: true, key: true }
      - { name: body, typeRef: { name: Generic.JSON }, richText: RICH }
`
	load := func(rich string) error {
		_, err := LoadService(writeService(t, map[string]string{
			"schema.config.yaml":   "name: temp-service\nkind: DB\noutputs: {}\n",
			"src/page.schema.yaml": strings.Replace(schema, "RICH", rich, 1),
		}))
		return err
	}
	if err := load("{}"); err != nil {
		t.Errorf("a page with a document: %v", err)
	}
	for rich, want := range map[string]string{
		"{ blocks: [Card] }": "names Card, which is no class of temp-service",
		"{ specs: [] }":      "'specs' not allowed",
		"{}, unique: true":   "drop @unique",
	} {
		if err := load(rich); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("richText: %s: want an error with %q, got %v", rich, want, err)
		}
	}
}
