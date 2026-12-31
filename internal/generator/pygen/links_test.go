package pygen

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/parable-work/superschematic/loader"
)

// TestAPlainIDIsAsRequiredAsItsField: a model holds a plain ID that a foreign
// key holds (ForeignKey) as it holds any value, required where the field is,
// and a relation's row only when it was read.
func TestAPlainIDIsAsRequiredAsItsField(t *testing.T) {
	schema, err := loader.LoadService(filepath.Join("..", "..", "loader", "tsreader", "testdata", "services", "fixture-links-db"))
	if err != nil {
		t.Fatal(err)
	}
	out := runChecksPackage(t, "fixture-links-db", schema, `
import importlib, json, sys
model = importlib.import_module(sys.argv[1]).Comment
print(json.dumps({field.alias or name: field.is_required() for name, field in model.model_fields.items()}))
`)
	got := map[string]bool{}
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	for name, want := range map[string]bool{"text": true, "author": true, "replyTo": false, "reviewer": false, "album": false, "photo": false} {
		if required, known := got[name]; !known || required != want {
			t.Errorf("%s is required %v (in the model %v), want %v", name, required, known, want)
		}
	}
	if t.Failed() {
		t.Logf("the model holds %s", out)
	}
}
