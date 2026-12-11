package sqlmigrate

import (
	"encoding/json"
	"strings"
	"testing"
)

// Every reader of a recorded model (migrate --from, the local target's
// migrate and the embedded binary's stack dev) goes through DecodeModel, so
// each refuses a model of another version rather than planning from it.
func TestDecodeModelRefusesAnotherVersionAndUnknownMembers(t *testing.T) {
	encode := func(m *Model) []byte {
		t.Helper()
		data, err := json.Marshal(m)
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	model := &Model{Version: ModelVersion, Dialect: SQLite, Service: "shop"}
	got, err := DecodeModel(encode(model))
	if err != nil || got.Service != "shop" {
		t.Fatalf("DecodeModel(version %d) = %v, %v", ModelVersion, got, err)
	}
	model.Version = ModelVersion + 1
	if _, err := DecodeModel(encode(model)); err == nil || !strings.Contains(err.Error(), "model version 2; this compiler reads version 1") {
		t.Fatalf("DecodeModel(version 2) err = %v", err)
	}
	if _, err := DecodeModel([]byte(`{"version":1,"dialect":"sqlite","service":"shop","unknown":true}`)); err == nil || !strings.Contains(err.Error(), "not a model") {
		t.Fatalf("DecodeModel(unknown member) err = %v", err)
	}
}
