package topcoat_test

import (
	"path/filepath"
	"testing"

	"github.com/parable-work/superschematic/internal/testpaths"
)

// TestRichTypeCrateShowsText builds the crates of an API over
// fixture-rich-type-db, with forms and views on: a record holds a RichText
// field's document (#1348) as its plain text, and a record written as JSON
// reads back the same.
func TestRichTypeCrateShowsText(t *testing.T) {
	dir := filepath.Join(testpaths.TempDir(t), "fixture-rich-type-api")
	writeFile(t, filepath.Join(dir, "schema.config.yaml"), richTypeConfig)
	writeFile(t, filepath.Join(dir, "src", "memos.schema.yaml"), richTypeSchema)
	cargoTestCrateWith(t, "fixture-rich-type-api", richTypeCrateTest, crateOptions{
		dir:          dir,
		dependencies: []string{"fixture-rich-type-db"},
		depOutputs:   map[string]map[string]any{"fixture-rich-type-db": panelsDBOutputs()[panelsDB]},
	})
}

const richTypeConfig = `name: fixture-rich-type-api
kind: API
dependencies:
  - { name: fixture-rich-type-db, kind: DB }
outputs:
  types:
    rust: { enabled: true }
`

const richTypeSchema = `name: fixture-rich-type-api
kind: API
imports:
  - package: "@schemas/fixture-rich-type-db"
    types: [Memo]
scalars:
  Generic.JSON: { name: Generic.JSON, languagePrimitive: string, typeMappings: { json_schema: any, sql: JSONB } }
  Identity.UUID: { name: Identity.UUID, languagePrimitive: string, typeMappings: { sql: UUID } }
types:
  MemoView:
    name: MemoView
    role: APIView
    source: { target: fixture-rich-type-db.Memo }
    fields:
      - { name: id, typeRef: { name: Identity.UUID }, required: true }
      - { name: title, typeRef: { name: string }, required: true }
      - { name: body, typeRef: { name: Generic.JSON }, required: true, richText: {} }
      - { name: summary, typeRef: { name: Generic.JSON }, richText: {} }
  MemoInput:
    name: MemoInput
    role: APIView
    fields:
      - { name: title, typeRef: { name: string }, required: true }
      - { name: body, typeRef: { name: Generic.JSON }, required: true, richText: {} }
      - { name: summary, typeRef: { name: Generic.JSON }, richText: {} }
operationSets:
  - name: Memos
    operations:
      - name: createMemo
        typeRef: { name: MemoView }
        required: true
        auth: true
        httpMethod: POST
        restPath: memos
        arguments:
          - { name: input, typeRef: { name: MemoInput }, required: true }
`

const richTypeCrateTest = `use schemas_fixture_rich_type_api_topcoat::records::MemoViewRecord;
use serde_json::json;

#[test]
fn a_document_is_its_plain_text() {
    let memo = MemoViewRecord::from_wire(&json!({
        "id": "8d1f6c9e-0000-4000-8000-000000000001",
        "title": "Plan",
        "body": {"type": "doc", "content": [
            {"type": "heading", "content": [{"type": "text", "text": "One"}, {"type": "hardBreak"}, {"type": "text", "text": "two"}]},
            {"type": "InvoiceCard", "attrs": {"invoice": "i1"}},
            {"type": "Panel", "attrs": {"tone": "info"}, "content": [{"type": "paragraph"}, {"type": "image", "attrs": {"src": "/a", "alt": "A cat"}}]},
            {"type": "table", "content": [{"type": "tableColumn"}, {"type": "tableColumn"}, {"type": "tableRow", "content": [
                {"type": "tableCell", "content": [{"type": "text", "text": "Green "}, {"type": "text", "text": "tea"}]}, {"type": "tableCell"}
            ]}]}
        ]},
        "summary": null
    }));
    assert_eq!(memo.body, "One\ntwo\nA cat\nGreen tea");
    assert_eq!(memo.summary, None);
    let again = MemoViewRecord::from_wire(&serde_json::to_value(memo.to_wire()).unwrap_or_default());
    assert_eq!(again.body, memo.body);
}
`
