//go:build dataplane_cgo

package dataplane_test

import (
	"testing"

	dataplane "github.com/parable-work/superschematic/runtime/dataplane/go"
)

const sampleIR = `{
  "name": "go-bridge-fixture",
  "kind": "DB",
  "enums": {
    "Severity": {
      "name": "Severity",
      "values": [
        {"name": "Info", "serializedAs": "info"},
        {"name": "Error", "serializedAs": "error"}
      ]
    }
  },
  "types": {
    "Actor": {
      "name": "Actor",
      "role": "EmbeddedStruct",
      "fields": [
        {"name": "id", "typeRef": {"name": "string"}, "required": true},
        {"name": "email", "typeRef": {"name": "Contact.Email"}}
      ]
    },
    "AuditEvent": {
      "name": "AuditEvent",
      "role": "DBTable",
      "fields": [
        {"name": "id", "typeRef": {"name": "Identity.UUID"}, "required": true},
        {"name": "severity", "typeRef": {"name": "Severity"}, "required": true},
        {"name": "latencyMs", "typeRef": {"name": "Generic.Int64"}, "validateMin": 0},
        {"name": "actor", "typeRef": {"name": "Actor"}}
      ]
    }
  }
}`

const sampleArrow = `{
  "fields": [
    {
      "name": "slot_key",
      "data_type": "Utf8",
      "nullable": false,
      "dict_id": 0,
      "dict_is_ordered": false,
      "metadata": {
        "superschematic.scalar.canonical_name": "Identity.UUID",
        "superschematic.scalar.primitive": "String"
      }
    },
    {
      "name": "amount_cents",
      "data_type": "Int64",
      "nullable": true,
      "dict_id": 0,
      "dict_is_ordered": false,
      "metadata": {}
    }
  ],
  "metadata": {
    "superschematic.projection.type": "Preference"
  }
}`

func TestCraneliftDataplaneCGOBridge(t *testing.T) {
	eng, err := dataplane.NewEngine()
	if err != nil {
		t.Fatalf("NewEngine: %v", err)
	}
	defer eng.Close()

	ct, err := eng.CompileIRJSON([]byte(sampleIR), "AuditEvent")
	if err != nil {
		t.Fatalf("CompileIRJSON: %v", err)
	}
	defer ct.Close()

	if got := ct.FieldCount(); got != 4 {
		t.Fatalf("FieldCount = %d, want 4", got)
	}
	if got := ct.NestedDispatchCount(); got != 1 {
		t.Fatalf("NestedDispatchCount = %d, want 1", got)
	}

	if idx, ok := ct.DispatchField([]byte("latencyMs")); !ok || idx != 2 {
		t.Fatalf("DispatchField(latencyMs) = (%d, %v), want (2, true)", idx, ok)
	}
	if _, ok := ct.DispatchField([]byte("nonexistent")); ok {
		t.Fatal("DispatchField(nonexistent) unexpectedly succeeded")
	}

	valid := []byte(`{"id":"550e8400-e29b-41d4-a716-446655440001","severity":"info","latencyMs":15,"actor":{"id":"u1","email":"alice@example.com"}}`)
	if errs, err := ct.ValidateJSON(valid, true); err != nil || errs != nil {
		t.Fatalf("ValidateJSON(valid) = (%v, %v), want (nil, nil)", errs, err)
	}

	invalid := []byte(`{"id":"bad","severity":"nope","latencyMs":-3,"actor":{"email":"bad-email"},"extra":1}`)
	errs, err := ct.ValidateJSON(invalid, true)
	if err != nil {
		t.Fatalf("ValidateJSON(invalid) unexpected error: %v", err)
	}
	for _, field := range []string{"id", "severity", "latencyMs", "actor.id", "actor.email", "extra"} {
		if len(errs[field]) == 0 {
			t.Errorf("expected validation error on %q, got %v", field, errs)
		}
	}

	if _, err := ct.ValidateJSON([]byte(`{broken`), false); err == nil {
		t.Fatal("expected syntax error on malformed JSON")
	}

	arrowType, err := eng.CompileArrowJSON([]byte(sampleArrow), "")
	if err != nil {
		t.Fatalf("CompileArrowJSON: %v", err)
	}
	defer arrowType.Close()

	jsonl := []byte(
		"{\"slot_key\":\"550e8400-e29b-41d4-a716-446655440000\",\"amount_cents\":100}\n" +
			"{\"slot_key\":\"bad-uuid\",\"amount_cents\":200}\n" +
			"{\"slot_key\":\"550e8400-e29b-41d4-a716-446655440002\"}\n",
	)
	summary, err := arrowType.ValidateJSONLBatch(jsonl, false)
	if err != nil {
		t.Fatalf("ValidateJSONLBatch: %v", err)
	}
	if summary.TotalRows != 3 || summary.ValidRows != 2 || summary.InvalidRows != 1 {
		t.Fatalf("unexpected batch summary: %+v", summary)
	}
	if len(summary.Errors) != 1 || summary.Errors[0].Row != 1 {
		t.Fatalf("unexpected batch error entries: %+v", summary.Errors)
	}
	if got := summary.Errors[0].Errors["slot_key"][0].Validator; got != "pattern" {
		t.Fatalf("slot_key validator = %q, want pattern", got)
	}
}
