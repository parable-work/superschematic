package naming

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// goJSONKeys are the [go] keys of JSON scalars, decode state and JSON
// nulls, each with its default, its other value, and the accessor that
// reports the other value.
var goJSONKeys = []struct {
	key, def, other string
	field           func(GoConfig) string
	isOther         func(GoConfig) bool
}{
	{"validate_json_scalars", GoOn, GoOff, func(c GoConfig) string { return c.ValidateJSONScalars }, func(c GoConfig) bool { return !c.ValidatesJSONScalars() }},
	{"decode_state_fields", GoOn, GoOff, func(c GoConfig) string { return c.DecodeStateFields }, func(c GoConfig) bool { return !c.WritesDecodeStateFields() }},
	{"json_list_null_elements", GoJSONListNullRefuse, GoJSONListNullKeep, func(c GoConfig) string { return c.JSONListNullElements }, GoConfig.KeepsNullJSONListElements},
	{"optional_json_null", GoOptionalJSONNullValue, GoOptionalJSONNullAbsent, func(c GoConfig) string { return c.OptionalJSONNull }, GoConfig.ReadsOptionalJSONNullAsAbsent},
}

// TestTheGoJSONKeys: each key is at its default in a file without it, in
// a zero Naming filled by OrDefault and in an unfilled GoConfig; a file
// sets either value; and a file that writes the default out reads as one
// that leaves the key out.
func TestTheGoJSONKeys(t *testing.T) {
	for _, k := range goJSONKeys {
		for file, want := range map[string]string{
			"npm_scope = \"@x\"\n":                        k.def,
			"[go]\nlimit_constants = \"on\"\n":            k.def,
			"[go]\n" + k.key + " = \"" + k.def + "\"\n":   k.def,
			"[go]\n" + k.key + " = \"" + k.other + "\"\n": k.other,
		} {
			n, err := Parse([]byte(file), "test")
			if err != nil {
				t.Fatalf("%q: %v", file, err)
			}
			if got := k.field(n.Go); got != want {
				t.Errorf("%q: %s = %q, want %q", file, k.key, got, want)
			}
			if got := k.isOther(n.Go); got != (want == k.other) {
				t.Errorf("%q: the accessor of %s reports %t, want %t", file, k.key, got, want == k.other)
			}
		}
		n, err := Parse([]byte("[go]\n"+k.key+" = \""+k.def+"\"\n"), "test")
		if err != nil {
			t.Fatal(err)
		}
		if n.Go != defaultGoConfig() {
			t.Errorf("[go] with %s written at its default = %+v, want %+v", k.key, n.Go, defaultGoConfig())
		}
		if got := k.field((Naming{}).OrDefault().Go); got != k.def {
			t.Errorf("a zero Naming filled by OrDefault has %s %q, want %q", k.key, got, k.def)
		}
		if k.isOther(GoConfig{}) {
			t.Errorf("an unfilled GoConfig reports %s = %q", k.key, k.other)
		}
	}
	n, err := Parse([]byte("[go]\nvalidate_json_scalars = \"off\"\ndecode_state_fields = \"off\"\njson_list_null_elements = \"keep\"\noptional_json_null = \"absent\"\n"), "test")
	if err != nil {
		t.Fatal(err)
	}
	want := defaultGoConfig()
	want.ValidateJSONScalars = GoOff
	want.DecodeStateFields = GoOff
	want.JSONListNullElements = GoJSONListNullKeep
	want.OptionalJSONNull = GoOptionalJSONNullAbsent
	if n.Go != want {
		t.Errorf("[go] = %+v, want %+v", n.Go, want)
	}
}

// TestParseRefusesAValueTheGoJSONKeysDoNotTake names the key and the
// values it takes.
func TestParseRefusesAValueTheGoJSONKeysDoNotTake(t *testing.T) {
	for _, tc := range []struct{ file, want string }{
		{"[go]\nvalidate_json_scalars = \"no\"\n", `go.validate_json_scalars is "no": use "on" or "off"`},
		{"[go]\nvalidate_json_scalars = \"On\"\n", `go.validate_json_scalars is "On": use "on" or "off"`},
		{"[go]\ndecode_state_fields = \"exported\"\n", `go.decode_state_fields is "exported": use "on" or "off"`},
		{"[go]\njson_list_null_elements = \"off\"\n", `go.json_list_null_elements is "off": use "refuse" or "keep"`},
		{"[go]\njson_list_null_elements = \"Keep\"\n", `go.json_list_null_elements is "Keep": use "refuse" or "keep"`},
		{"[go]\noptional_json_null = \"nil\"\n", `go.optional_json_null is "nil": use "value" or "absent"`},
		{"[go]\noptional_json_null = \"keep\"\n", `go.optional_json_null is "keep": use "value" or "absent"`},
	} {
		_, err := Parse([]byte(tc.file), "superschematic.toml")
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%q: err = %v, want it to hold %q", tc.file, err, tc.want)
		}
	}
}

// TestTheDefaultFileWritesTheGoJSONKeysAtTheirDefaults: the repository's
// own superschematic.toml has a line for each key, at its default, in its
// [go] table.
func TestTheDefaultFileWritesTheGoJSONKeysAtTheirDefaults(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "..", FileName))
	if err != nil {
		t.Fatal(err)
	}
	_, table, found := strings.Cut(string(data), "\n[go]\n")
	if !found {
		t.Fatalf("%s has no [go] table", FileName)
	}
	if next := strings.Index(table, "\n["); next >= 0 {
		table = table[:next]
	}
	for _, k := range goJSONKeys {
		if line := k.key + " = \"" + k.def + "\""; !strings.Contains("\n"+table+"\n", "\n"+line+"\n") {
			t.Errorf("%s does not write go.%s at its default: want the line %s", FileName, k.key, line)
		}
	}
}
