package loader

import (
	"encoding/json"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/testpaths"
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

// TestRichTypeSourceRefusals: what a TypeScript schema writes that is no
// RichText field and no block. The declared types refuse a wrong option
// before the reader does.
func TestRichTypeSourceRefusals(t *testing.T) {
	base := filepath.ToSlash(filepath.Join(testpaths.RepoRoot(t), "internal", "loader", "tsreader", "testdata", "tsconfig.base.json"))
	const page = "export abstract class Page {\n  @key id: AutoGenerate<Identity.UUID>;\n  body: BODY;\n}\n"
	for name, c := range map[string]struct{ block, body, want string }{
		"another option":   {"", `RichText<{ marks: ["bold"] }>`, "no properties in common with type 'RichTextOptions'"},
		"no list":          {"@block({ content: \"none\" })\nexport abstract class Card { text: string; }\n", `RichText<{ blocks: Card }>`, "does not satisfy the constraint 'RichTextOptions'"},
		"no block":         {"@jsonField\nexport abstract class Card { text: string; }\n", `RichText<{ blocks: [Card] }>`, "names Card, which is no block"},
		"a list of them":   {"", `RichText[]`, "RichText field"},
		"other content":    {"@block({ content: \"inline\" })\nexport abstract class Card { text: string; }\n", `RichText<{ blocks: [Card] }>`, `is not assignable to type '"blocks" | "none"'`},
		"a standard block": {"@block({ content: \"none\" })\nexport abstract class Heading { text: string; }\n", `RichText<{ blocks: [Heading] }>`, "every document has a node of the type"},
	} {
		_, err := LoadService(writeService(t, map[string]string{
			"schema.config.json": `{"name": "temp-service", "kind": "DB", "outputs": {}}`,
			"tsconfig.json":      `{"extends": "` + base + `", "include": ["src/**/*.ts"]}`,
			"src/page.schema.ts": "import { Identity } from 'superscalar';\nimport { AutoGenerate, RichText, block, jsonField, key } from '@superschematic/db';\n\n" +
				c.block + strings.Replace(page, "BODY", c.body, 1),
		}))
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: want an error with %q, got %v", name, c.want, err)
		}
	}
}
