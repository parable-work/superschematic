package behaviorlayout

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/parable-work/superschematic/internal/goldentest"
)

// TestLayoutContract writes a wire example with every member present, even
// optional members no service fixture uses. This is a shape, not a service
// to run. The Go, Rust and TypeScript adapters check this and every service
// layout in testdata. Regenerate with go test -run TestLayoutContract -update.
func TestLayoutContract(t *testing.T) {
	var layout Layout
	fillLayout(t, reflect.ValueOf(&layout).Elem(), "")
	data, err := json.MarshalIndent(layout, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	goldentest.File(t, "testdata/contract.layout.json", append(data, '\n'))
}

// Fill the actual writer types so json.Marshal covers embedded fields,
// omitempty, and Anchor's custom encoding. Raw JSON belongs to another
// contract, and must survive as an opaque value.
func fillLayout(t *testing.T, v reflect.Value, name string) {
	switch v.Type() {
	case reflect.TypeFor[json.RawMessage]():
		v.SetBytes([]byte(`{"opaque":true}`))
		return
	case reflect.TypeFor[Convert]():
		v.SetString(string(ConvertEpochMillis))
		return
	}
	switch v.Kind() {
	case reflect.Struct:
		for field := range v.Type().Fields() {
			if field.IsExported() {
				fillLayout(t, v.FieldByIndex(field.Index), field.Name)
			}
		}
	case reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
		fillLayout(t, v.Elem(), name)
	case reflect.Slice:
		v.Set(reflect.MakeSlice(v.Type(), 1, 1))
		fillLayout(t, v.Index(0), name)
	case reflect.Map:
		item := reflect.New(v.Type().Elem()).Elem()
		fillLayout(t, item, name)
		v.Set(reflect.MakeMap(v.Type()))
		// A table must be keyed by its Type.
		v.SetMapIndex(reflect.ValueOf("Type"), item)
	case reflect.String:
		if name == "Level" || name == "Asks" {
			name = "read"
		}
		v.SetString(name)
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int:
		v.SetInt(7) // Column.UUIDVersion
	default:
		t.Fatalf("supply a layout example for %s (%s)", name, v.Type())
	}
}
