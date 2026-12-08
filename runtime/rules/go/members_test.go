package rules_test

import (
	"encoding/json"
	"testing"

	rules "github.com/parable-work/superschematic/runtime/rules/go"
)

// graphMembers is the members member of a layout document, as
// behaviorlayout writes it for a schema with a version graph and a table
// that composes Comments (#1037): each member of the graph by its type's
// name.
const graphMembers = `{
  "Item": {
    "type": "Item",
    "table": "item",
    "key": { "field": "entityKey", "column": "entity_key", "type": "Identity.UUID" },
    "ref": "ref_id",
    "tombstone": "deleted_on_ref",
    "root": "plan_id",
    "rootType": "Plan",
    "rootTable": "plan",
    "rootKey": { "field": "id", "column": "id", "type": "Identity.UUID" },
    "rootLive": { "column": "deleted_at" },
    "refTable": "plan_ref",
    "refKey": "id",
    "refDiscarded": "deleted_at"
  }
}`

// A layout document that names a version graph's members (#1037) parses,
// and reads as the same document without them: the Go adapter answers no
// row read by an entity key, so it passes over the members, and a ref block
// that names a member is refused as one that names no row, as before. The
// generated TypeScript repositories read them
// (runtime/http/typescript/src/rules.ts, readMember).
func TestParseLayoutPassesOverAGraphsMembers(t *testing.T) {
	plain, err := json.Marshal(orderLayout("Identity.UUID", true))
	if err != nil {
		t.Fatal(err)
	}
	var document map[string]json.RawMessage
	if err := json.Unmarshal(plain, &document); err != nil {
		t.Fatal(err)
	}
	document["members"] = json.RawMessage(graphMembers)
	with, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := rules.ParseLayout(with)
	if err != nil {
		t.Fatalf("a layout with members does not parse: %v", err)
	}
	if parsed.Types["Item"] != nil || len(parsed.Types) != 1 {
		t.Errorf("the members are among the types: %+v", parsed.Types)
	}
	again, err := json.Marshal(parsed)
	if err != nil {
		t.Fatal(err)
	}
	if !sameJSON(plain, again) {
		t.Errorf("the layout with members read back as %s, want the layout without them", again)
	}
}
