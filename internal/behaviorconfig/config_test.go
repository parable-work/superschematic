package behaviorconfig

import (
	"bytes"
	"encoding/json"
	"reflect"
	"testing"

	validator "github.com/santhosh-tekuri/jsonschema/v6"

	ir "github.com/parable-work/superschematic/ir"
)

func objectSchema(t *testing.T, required ...string) *validator.Schema {
	t.Helper()
	c := validator.NewCompiler()
	doc := map[string]any{"type": "object"}
	if len(required) > 0 {
		var fields []any
		for _, key := range required {
			fields = append(fields, key)
		}
		doc["required"] = fields
	}
	if err := c.AddResource("config.json", doc); err != nil {
		t.Fatal(err)
	}
	schema, err := c.Compile("config.json")
	if err != nil {
		t.Fatal(err)
	}
	return schema
}

func TestPreparedConfig(t *testing.T) {
	schema := objectSchema(t)
	ref := ir.BehaviorRef{Name: "Comments", Implements: true, Config: json.RawMessage(`{"blocks":[],"events":false,"maxAttempts":0,"extra":[9007199254740993,1e4]}`)}
	before, err := json.Marshal(ref)
	if err != nil {
		t.Fatal(err)
	}
	uncached := Object(ref)
	if err := Prepare(&ref, schema); err != nil {
		t.Fatal(err)
	}
	if got := Object(ref); !reflect.DeepEqual(got, uncached) || !reflect.DeepEqual(got["extra"], []any{json.Number("9007199254740993"), json.Number("1e4")}) {
		t.Fatalf("open members: got %#v; original %#v", got, uncached)
	}
	cfg, ok := Read[Comments](ref)
	if !ok || cfg.Blocks == nil || cfg.Events == nil || *cfg.Events || cfg.MaxAttempts == nil || *cfg.MaxAttempts != "0" || cfg.EditWindowMs != nil {
		t.Fatalf("omission versus zero: %+v", cfg)
	}
	after, err := json.Marshal(ref)
	if err != nil || !bytes.Equal(after, before) {
		t.Fatalf("wire data changed: %s -> %s (%v)", before, after, err)
	}
	var restored ir.BehaviorRef
	if err := json.Unmarshal(after, &restored); err != nil {
		t.Fatal(err)
	}
	if cfg2, ok := Read[Comments](restored); !ok || !reflect.DeepEqual(cfg2, cfg) || restored.CachedConfig() != nil {
		t.Fatal("deserialized use requires or populates a cache")
	}

	duplicate := ref
	if err := Prepare(&duplicate, schema); err != nil || cached(duplicate) != cached(ref) {
		t.Fatalf("copy recomputed view: %v", err)
	}
	if _, ok := Read[Workflow](duplicate); ok {
		t.Fatal("accepted a different top-level config type")
	}
	// Replacing the declaration must recheck the value. Keep even a failed
	// result for later diagnostics without affecting earlier copies.
	replacement := objectSchema(t, "missing")
	err = Prepare(&duplicate, replacement)
	if err == nil || Valid(duplicate) || !Valid(ref) {
		t.Fatalf("schema change: %v", err)
	}
	if again := Prepare(&duplicate, replacement); again != err {
		t.Fatalf("validation error not reused: %v", again)
	}
	duplicate.Name = "example.Other"
	if duplicate.CachedConfig() != nil {
		t.Fatal("changed name retained a stale config")
	}
	ref.Config[bytes.Index(ref.Config, []byte(":0"))+1] = '3'
	updated, ok := Read[Comments](ref)
	if !ok || *updated.MaxAttempts != "3" || ref.CachedConfig() != nil {
		t.Fatalf("stale view after edit: %+v", updated)
	}
	if err := Prepare(&ref, schema); err != nil || !Valid(ref) {
		t.Fatalf("cannot recheck edited use: %v", err)
	}
}

func TestRawAndPreparedExtensionConfigs(t *testing.T) {
	schema := objectSchema(t)
	for _, raw := range []string{"", "{}", `{"n":9007199254740993,"other":{"status":false}}`, `{"n":`, "null", "[]"} {
		ref := ir.BehaviorRef{Name: "example.Custom", Config: json.RawMessage(raw)}
		want, decodeErr := Value(ref)
		validationErr := Validate(schema, ref.Config, "behavior "+ref.Name, "config")
		err := Prepare(&ref, schema)
		if (err == nil) != (validationErr == nil) || err != nil && err.Error() != validationErr.Error() {
			t.Fatalf("%q validation: %v vs %v", raw, err, validationErr)
		}
		if !reflect.DeepEqual(want, Object(ref)) && validationErr == nil {
			t.Fatalf("%q lost extension members", raw)
		}
		got, err := Value(ref)
		if !reflect.DeepEqual(got, want) || (err == nil) != (decodeErr == nil) || err != nil && err.Error() != decodeErr.Error() {
			t.Fatalf("%q decoded as %#v (%v), want %#v (%v)", raw, got, err, want, decodeErr)
		}
	}
}

func TestConfigObjectAlternatives(t *testing.T) {
	ref := ir.BehaviorRef{Name: "Timers", Config: json.RawMessage(`{"deadlines":{"a":{"start":{"create":true},"until":{"enters":["done"]}},"b":{"start":{"field":"due"}}}}`)}
	if err := Prepare(&ref, objectSchema(t)); err != nil {
		t.Fatal(err)
	}
	config, ok := Read[Timers](ref)
	a, b := config.Deadlines["a"], config.Deadlines["b"]
	if !ok || !OrZero(a.Start.Create) || a.Start.Field != nil || a.Until == nil || !reflect.DeepEqual(a.Until.Enters, []string{"done"}) || b.Start.Create != nil || OrZero(b.Start.Field) != "due" || b.Until != nil {
		t.Fatalf("typed alternatives: %+v, %+v", a, b)
	}
}
