package naming

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// TestTheRustAPITableDefaultsToTheCore: a file without it, and a zero
// Naming filled by OrDefault, leave every key of [rust_api] empty, the
// core's router.
func TestTheRustAPITableDefaultsToTheCore(t *testing.T) {
	n, err := Parse([]byte("npm_scope = \"@x\"\n"), "test")
	if err != nil {
		t.Fatal(err)
	}
	for name, got := range map[string]Naming{"a parsed file": n, "a zero Naming": (Naming{}).OrDefault()} {
		if !reflect.DeepEqual(got.RustAPI, RustAPIConfig{}) {
			t.Errorf("%s: [rust_api] = %+v, want the zero table", name, got.RustAPI)
		}
		if got.RustAPI.KeepsUndeclaredInputKeys() {
			t.Errorf("%s: the core's router keeps undeclared input keys", name)
		}
	}
}

// TestParseReadsTheRustAPITable reads every key, and leaves [go_api] as it
// was: each router reads its own table.
func TestParseReadsTheRustAPITable(t *testing.T) {
	n, err := Parse([]byte("[rust_api]\nundeclared_input_keys = \"keep\"\n"), "test")
	if err != nil {
		t.Fatal(err)
	}
	want := RustAPIConfig{UndeclaredInputKeys: RustAPIKeep}
	if !reflect.DeepEqual(n.RustAPI, want) {
		t.Errorf("[rust_api] = %+v, want %+v", n.RustAPI, want)
	}
	if !n.RustAPI.KeepsUndeclaredInputKeys() {
		t.Error(`undeclared_input_keys = "keep" does not keep undeclared input keys`)
	}
	if n.GoAPI.KeepsUndeclaredInputKeys() {
		t.Error("[rust_api] set a key of [go_api]")
	}

	n, err = Parse([]byte("[rust_api]\nundeclared_input_keys = \"refuse\"\n"), "test")
	if err != nil {
		t.Fatal(err)
	}
	if n.RustAPI.KeepsUndeclaredInputKeys() {
		t.Error(`undeclared_input_keys = "refuse" keeps undeclared input keys`)
	}
}

// TestParseRefusesAValueTheRustAPITableDoesNotTake names the key and what
// it takes, and refuses a key the table does not have.
func TestParseRefusesAValueTheRustAPITableDoesNotTake(t *testing.T) {
	for _, tc := range []struct{ file, want string }{
		{"[rust_api]\nundeclared_input_keys = \"drop\"\n", `rust_api.undeclared_input_keys is "drop": use "refuse" or "keep"`},
		{"[rust_api]\nundeclared_input_keys = \"Keep\"\n", `rust_api.undeclared_input_keys is "Keep": use "refuse" or "keep"`},
		{"[rust_api]\ninput_trailing_data = \"ignore\"\n", `rust_api.input_trailing_data`},
	} {
		_, err := Parse([]byte(tc.file), "superschematic.toml")
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%q: err = %v, want it to hold %q", tc.file, err, tc.want)
		}
	}
}

// TestTheDefaultFileListsEveryRustAPIKey: the repository's own
// superschematic.toml, the commented default file, sets each key of
// [rust_api] to its default, so the table it parses to is the core's
// router.
func TestTheDefaultFileListsEveryRustAPIKey(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "..", FileName))
	if err != nil {
		t.Fatal(err)
	}
	_, table, found := strings.Cut(string(data), "\n[rust_api]\n")
	if !found {
		t.Fatalf("%s has no [rust_api] table", FileName)
	}
	if next := strings.Index(table, "\n["); next >= 0 {
		table = table[:next]
	}
	fields := reflect.TypeOf(RustAPIConfig{})
	for i := 0; i < fields.NumField(); i++ {
		key := fields.Field(i).Tag.Get("toml")
		if !strings.Contains("\n"+table, "\n"+key+" = ") {
			t.Errorf("%s does not list rust_api.%s", FileName, key)
		}
	}
	n, err := Parse(data, FileName)
	if err != nil {
		t.Fatal(err)
	}
	if n.RustAPI.UndeclaredInputKeys != RustAPIRefuse || n.RustAPI.KeepsUndeclaredInputKeys() {
		t.Errorf("%s sets rust_api.undeclared_input_keys = %q, want its default %q", FileName, n.RustAPI.UndeclaredInputKeys, RustAPIRefuse)
	}
}
