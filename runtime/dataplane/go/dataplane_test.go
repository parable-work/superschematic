//go:build dataplane_cgo

package dataplane_test

import (
	"bytes"
	"runtime"
	"slices"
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

	// A base62 UUID has no minimum padding.
	short := []byte(`{"id":"0","severity":"info","latencyMs":15,"actor":{"id":"u1","email":"alice@example.com"}}`)
	if errs, err := ct.ValidateJSON(short, true); err != nil || errs != nil {
		t.Fatalf("ValidateJSON(short UUID) = (%v, %v), want (nil, nil)", errs, err)
	}

	invalid := []byte(`{"id":"bad-uuid","severity":"nope","latencyMs":-3,"actor":{"email":"bad-email"},"extra":1}`)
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

	// Zero-copy Arrow C Data Interface decode + Cranelift filter pushdown.
	auditJSONL := []byte(
		"{\"id\":\"550e8400-e29b-41d4-a716-446655440001\",\"severity\":\"info\",\"latencyMs\":10,\"actor\":{\"id\":\"u1\"}}\n" +
			"{\"id\":\"550e8400-e29b-41d4-a716-446655440002\",\"severity\":\"error\",\"latencyMs\":250,\"actor\":{\"id\":\"u2\"}}\n" +
			"{\"id\":\"550e8400-e29b-41d4-a716-446655440003\",\"severity\":\"error\"}\n",
	)
	batch, rowErrs, err := ct.DecodeJSONLToArrow(auditJSONL, false, true)
	if err != nil {
		t.Fatalf("DecodeJSONLToArrow: %v", err)
	}
	defer batch.Close()
	if len(rowErrs) != 0 {
		t.Fatalf("unexpected row validation errors: %+v", rowErrs)
	}
	if batch.NumRows() != 3 || batch.NumColumns() != 4 {
		t.Fatalf("Arrow batch dims = (%d, %d), want (3, 4)", batch.NumRows(), batch.NumColumns())
	}
	names := batch.ColumnNames()
	if len(names) != 4 || names[0] != "id" || names[3] != "actor" {
		t.Fatalf("unexpected column names: %v", names)
	}
	formats := batch.ColumnFormats()
	if len(formats) != 4 || formats[0] != "u" || formats[2] != "l" || formats[3] != "+s" {
		t.Fatalf("unexpected Arrow C formats: %v", formats)
	}

	filterJSON := []byte(`{"allOf":[{"cmpStr":{"field":"severity","op":"eq","value":"error"}},{"cmpI64":{"field":"latencyMs","op":"gte","value":100}}]}`)
	flt, err := eng.CompileFilterJSON(ct, filterJSON)
	if err != nil {
		t.Fatalf("CompileFilterJSON: %v", err)
	}
	defer flt.Close()

	mask, err := flt.EvalJSONL(ct, auditJSONL)
	if err != nil {
		t.Fatalf("EvalJSONL: %v", err)
	}
	if len(mask) != 3 || mask[0] || !mask[1] || mask[2] {
		t.Fatalf("EvalJSONL mask = %v, want [false true false]", mask)
	}

	filtered, matched, total, err := ct.DecodeAndFilterJSONLToArrow(flt, auditJSONL)
	if err != nil {
		t.Fatalf("DecodeAndFilterJSONLToArrow: %v", err)
	}
	defer filtered.Close()
	if matched != 1 || total != 3 || filtered.NumRows() != 1 {
		t.Fatalf("filtered = (%d/%d, rows=%d), want (1/3, rows=1)", matched, total, filtered.NumRows())
	}

	// Single-pass exploded parent + child-table pipeline over Arrow C Data Interface.
	explodeIR := []byte(`{
	  "name": "go-explode-fixture",
	  "kind": "DB",
	  "types": {
	    "Target": {
	      "name": "Target",
	      "role": "EmbeddedStruct",
	      "fields": [
	        {"name": "kind", "typeRef": {"name": "string"}, "required": true},
	        {"name": "code", "typeRef": {"name": "Generic.Int64"}}
	      ]
	    },
	    "Event": {
	      "name": "Event",
	      "role": "DBTable",
	      "fields": [
	        {"name": "id", "typeRef": {"name": "string"}, "required": true},
	        {"name": "targets", "typeRef": {"name": "Target", "isArray": true}}
	      ]
	    }
	  }
	}`)
	pipe, err := eng.CompileExplodedPipelineIR(explodeIR, "Event", []dataplane.ChildTableSpec{
		{
			FieldName:       "targets",
			TableName:       "events__targets",
			ParentKeyField:  "id",
			ParentKeyColumn: "event_id",
		},
	})
	if err != nil {
		t.Fatalf("CompileExplodedPipelineIR: %v", err)
	}
	defer pipe.Close()

	explodeJSONL := []byte(
		"{\"id\":\"e1\",\"targets\":[{\"kind\":\"user\",\"code\":200},{\"kind\":\"role\",\"code\":201}]}\n" +
			"{\"targets\":[{\"kind\":\"api\",\"code\":500}],\"id\":\"e2\"}\n",
	)
	set, err := pipe.DecodeJSONL(explodeJSONL, false, true)
	if err != nil {
		t.Fatalf("ExplodedPipeline.DecodeJSONL: %v", err)
	}
	defer set.Close()

	info, err := set.Info()
	if err != nil {
		t.Fatalf("ExplodedBatchSet.Info: %v", err)
	}
	if info.ParentRows != 2 || info.Children["events__targets"] != 3 || len(info.Errors) != 0 {
		t.Fatalf("unexpected exploded info: %+v", info)
	}
	parentBatch, err := set.ExportParentArrow()
	if err != nil {
		t.Fatalf("ExportParentArrow: %v", err)
	}
	defer parentBatch.Close()
	if parentBatch.NumRows() != 2 || parentBatch.NumColumns() != 1 {
		t.Fatalf("parent Arrow dims = (%d, %d), want (2, 1)", parentBatch.NumRows(), parentBatch.NumColumns())
	}
	childBatch, err := set.ExportChildArrow("events__targets")
	if err != nil {
		t.Fatalf("ExportChildArrow: %v", err)
	}
	defer childBatch.Close()
	if childBatch.NumRows() != 3 || childBatch.NumColumns() != 4 {
		t.Fatalf("child Arrow dims = (%d, %d), want (3, 4)", childBatch.NumRows(), childBatch.NumColumns())
	}
}

// Exercise native calls as the last Go use of each handle. A deferred Close
// here would itself keep the owner live and hide early finalization.
func TestNativeHandlesSurviveGC(t *testing.T) {
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
				runtime.GC()
			}
		}
	}()
	defer func() {
		close(stop)
		<-done
	}()

	const rows = 4096
	data := bytes.Repeat([]byte("{\"slot_key\":\"0\",\"amount_cents\":5}\n"), rows)
	for range 3 {
		engine, err := dataplane.NewEngine()
		if err != nil {
			t.Fatal(err)
		}
		typ, err := engine.CompileArrowJSON([]byte(sampleArrow), "")
		if err != nil {
			t.Fatal(err)
		}
		filter, err := engine.CompileFilterJSON(typ, []byte(`{"cmpI64":{"field":"amount_cents","op":"gt","value":2}}`))
		if err != nil {
			t.Fatal(err)
		}
		batch, matched, total, err := typ.DecodeAndFilterJSONLToArrow(filter, data)
		if err != nil {
			t.Fatal(err)
		}
		if matched != rows || total != rows || batch.NumRows() != rows {
			t.Fatalf("got %d matches in %d rows, batch has %d", matched, total, batch.NumRows())
		}
		if names := batch.ColumnNames(); !slices.Equal(names, []string{"slot_key", "amount_cents"}) {
			t.Fatalf("column names: %v", names)
		}
	}
}
