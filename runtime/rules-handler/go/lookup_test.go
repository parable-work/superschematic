package ruleshandler

// A lookup (#1315) over the Go host's SQLite store: the one row a unique
// key's values name, answered as a get answers it, for a unique field, a
// unique index over two fields and the type's key; no row is not_found,
// and a key that names no unique key is refused with the keys it may name.

import (
	"encoding/json"
	"testing"
)

const lookupModelType = `{"name":"Model","fields":[{"name":"id","typeRef":{"name":"string"},"key":true},{"name":"slug","typeRef":{"name":"string"},"required":true,"unique":true},{"name":"source","typeRef":{"name":"string"}},{"name":"externalId","typeRef":{"name":"number"}},{"name":"title","typeRef":{"name":"string"}}],"indexes":[{"keys":["source","externalId"],"unique":true}]}`

func TestALookupAnswersTheRowAUniqueKeyNames(t *testing.T) {
	store := openStore(t, ":memory:")
	for _, request := range []string{
		`{"kind":"define","document":` + lookupModelType + `}`,
		`{"kind":"publish","type":"Model"}`,
		`{"kind":"create","type":"Model","data":{"id":"m1","slug":"openai/gpt-5","source":"crm","externalId":42,"title":"one"}}`,
		`{"kind":"create","type":"Model","data":{"id":"m2","slug":"acme/small","source":"crm","externalId":43,"title":"two"}}`,
	} {
		if outcome := serveAs(t, store, 1, request); !outcome.OK() {
			t.Fatalf("%s: %s", request, text(t, outcome.Refused))
		}
	}
	lookup := func(key string) Outcome {
		return serveAs(t, store, 2, `{"kind":"lookup","type":"Model","key":`+key+`}`)
	}

	for key, id := range map[string]string{
		`{"slug":"openai/gpt-5"}`:            "m1",
		`{"slug":"acme/small"}`:              "m2",
		`{"source":"crm","externalId":43}`:   "m2",
		`{"externalId":42.0,"source":"crm"}`: "m1",
		`{"id":"m2"}`:                        "m2",
	} {
		found := lookup(key)
		if !found.OK() {
			t.Fatalf("a lookup of %s was refused: %s", key, text(t, found.Refused))
		}
		got := serveAs(t, store, 2, `{"kind":"get","type":"Model","id":"`+id+`"}`)
		var looked, read any
		if err := json.Unmarshal(found.Response, &looked); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(got.Response, &read); err != nil {
			t.Fatal(err)
		}
		if text(t, looked) != text(t, read) {
			t.Fatalf("a lookup of %s answered %s, and a get of %s %s", key, found.Response, id, got.Response)
		}
	}

	for _, key := range []string{`{"slug":"acme/large"}`, `{"source":"erp","externalId":42}`, `{"id":"m9"}`} {
		if none := lookup(key); none.OK() || none.Refused.Code != "not_found" || none.Refused.Status != 404 {
			t.Fatalf("a lookup of %s, which no row holds, came to %s", key, text(t, none))
		}
	}

	refused := lookup(`{"title":"one"}`)
	if refused.OK() || refused.Refused.Code != "invalid_argument" {
		t.Fatalf("a lookup by a field that is not unique came to %s", text(t, refused))
	}
	if want := "lookup of Model: a key names the fields of one unique key of Model (id; slug; source and externalId), not title"; refused.Refused.Message != want {
		t.Fatalf("the refusal reads %q, not %q", refused.Refused.Message, want)
	}
	if wrong := lookup(`{"slug":7}`); wrong.OK() || wrong.Refused.Code != "invalid_argument" || wrong.Refused.Message != "lookup of Model: slug must be a string" {
		t.Fatalf("a lookup by a value of the wrong type came to %s", text(t, wrong))
	}

	// A delete leaves the row's keys naming none.
	if deleted := serveAs(t, store, 3, `{"kind":"delete","type":"Model","id":"m1"}`); !deleted.OK() {
		t.Fatalf("the delete was refused: %s", text(t, deleted.Refused))
	}
	if gone := lookup(`{"slug":"openai/gpt-5"}`); gone.OK() || gone.Refused.Code != "not_found" {
		t.Fatalf("a lookup of a deleted row's slug came to %s", text(t, gone))
	}
}
