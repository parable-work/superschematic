package rules_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	rules "github.com/parable-work/superschematic/runtime/rules/go"
)

// The generator fills every optional member in contract.layout.json.
// Read every layout through the adapter, then check what survived, including
// the exact spelling of every JSON tag. Keep production parsing permissive.
func TestGeneratedLayoutContract(t *testing.T) {
	dir := filepath.Join("..", "..", "..", "internal", "generator", "behaviorlayout", "testdata")
	files, err := filepath.Glob(filepath.Join(dir, "*.layout.json"))
	if err != nil {
		t.Fatal(err)
	}
	const contract = "contract.layout.json"
	if !slices.Contains(files, filepath.Join(dir, contract)) {
		t.Fatal("missing the generator's contract.layout.json")
	}
	for _, file := range files {
		t.Run(filepath.Base(file), func(t *testing.T) {
			data, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			layout, err := rules.ParseLayout(data)
			if err != nil {
				t.Fatal(err)
			}
			if filepath.Base(file) == contract {
				checkFullLayout(t, reflect.ValueOf(layout))
			}
			var document map[string]any
			if err := json.Unmarshal(data, &document); err != nil {
				t.Fatal(err)
			}
			// Only the publishing runtime reads borrowed and features. Go
			// has no entity-key lookup for members and does not read the
			// layout's tenantTables index. The generated repositories use
			// view and answersRow, not the Go command adapter.
			delete(document, "borrowed")
			delete(document, "features")
			delete(document, "members")
			delete(document, "tenantTables")
			for _, table := range document["types"].(map[string]any) {
				for _, use := range table.(map[string]any)["uses"].([]any) {
					u := use.(map[string]any)
					delete(u, "view")
					for _, op := range u["operations"].([]any) {
						delete(op.(map[string]any), "answersRow")
					}
				}
			}
			want, err := json.Marshal(document)
			if err != nil {
				t.Fatal(err)
			}
			wantJSON(t, "layout", layout, string(want))
		})
	}
}

// Also catch the reverse drift: an optional Go field whose tag the writer
// dropped. Every exported field in the complete example is nonzero.
func checkFullLayout(t *testing.T, v reflect.Value) {
	switch v.Kind() {
	case reflect.Pointer:
		checkFullLayout(t, v.Elem())
	case reflect.Map:
		for _, value := range v.Seq2() {
			checkFullLayout(t, value)
		}
	case reflect.Slice:
		if v.Len() > 0 {
			checkFullLayout(t, v.Index(0))
		}
	case reflect.Struct:
		for field := range v.Type().Fields() {
			if !field.IsExported() {
				continue
			}
			value := v.FieldByIndex(field.Index)
			if value.IsZero() {
				t.Errorf("the complete layout does not set %s.%s", v.Type(), field.Name)
			} else {
				checkFullLayout(t, value)
			}
		}
	}
}
