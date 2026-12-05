package naming

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestThePythonTable: a file without it, and a zero Naming filled by
// OrDefault, carry the core's Python output; a file sets each key; the
// default written out is the default; and a value a key does not take
// fails the load, naming the key and its values.
func TestThePythonTable(t *testing.T) {
	n, err := Parse([]byte("npm_scope = \"@x\"\n"), "test")
	if err != nil {
		t.Fatal(err)
	}
	for name, got := range map[string]Naming{"a parsed file": n, "a zero Naming": (Naming{}).OrDefault(), "Default()": Default()} {
		if got.Python != defaultPythonConfig() {
			t.Errorf("%s: [python] = %+v, want %+v", name, got.Python, defaultPythonConfig())
		}
		if got.Python.TaggedUnionDecode != PythonTaggedUnionStructural || got.Python.DecodesTaggedUnionsByTag() {
			t.Errorf("%s: tagged_union_decode = %q, DecodesTaggedUnionsByTag() %t; want structural, false", name, got.Python.TaggedUnionDecode, got.Python.DecodesTaggedUnionsByTag())
		}
		if got.Python.VersionField != PythonOn || !got.Python.WritesVersionField() {
			t.Errorf("%s: version_field = %q, WritesVersionField() %t; want on, true", name, got.Python.VersionField, got.Python.WritesVersionField())
		}
	}

	n, err = Parse([]byte("[python]\ntagged_union_decode = \"tag\"\n"), "test")
	if err != nil {
		t.Fatal(err)
	}
	if !n.Python.DecodesTaggedUnionsByTag() || !n.Python.WritesVersionField() {
		t.Errorf(`[python] = %+v: want tagged_union_decode alone set to "tag"`, n.Python)
	}

	n, err = Parse([]byte("[python]\nversion_field = \"off\"\n"), "test")
	if err != nil {
		t.Fatal(err)
	}
	if n.Python.WritesVersionField() || n.Python.DecodesTaggedUnionsByTag() {
		t.Errorf(`[python] = %+v: want version_field alone set to "off"`, n.Python)
	}
	// The [rust] key of the same name is its own.
	if n.Rust != defaultRustConfig() {
		t.Errorf("[rust] = %+v with [python] set, want the defaults", n.Rust)
	}

	n, err = Parse([]byte("[python]\ntagged_union_decode = \"structural\"\nversion_field = \"on\"\n"), "test")
	if err != nil {
		t.Fatal(err)
	}
	if n.Python != defaultPythonConfig() {
		t.Errorf("[python] = %+v with the defaults written out, want %+v", n.Python, defaultPythonConfig())
	}

	for _, tc := range []struct{ file, want string }{
		{"[python]\ntagged_union_decode = \"discriminator\"\n", `python.tagged_union_decode is "discriminator": use "structural" or "tag"`},
		{"[python]\ntagged_union_decode = \"on\"\n", `python.tagged_union_decode is "on": use "structural" or "tag"`},
		{"[python]\ntagged_union_decoding = \"tag\"\n", "tagged_union_decoding"},
		{"[python]\nversion_field = \"false\"\n", `python.version_field is "false": use "on" or "off"`},
		{"[python]\nversion_field = \"none\"\n", `python.version_field is "none": use "on" or "off"`},
	} {
		_, err := Parse([]byte(tc.file), "superschematic.toml")
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%q: err = %v, want it to hold %q", tc.file, err, tc.want)
		}
	}
}

// TestTheDefaultFileWritesThePythonTable: the naming file at the
// repository root, which lists every key at its default, lists the
// [python] table's.
func TestTheDefaultFileWritesThePythonTable(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "..", FileName))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "\n[python]\ntagged_union_decode = \"structural\"\nversion_field = \"on\"\nfinite_bounded_numbers = \"off\"\nrequired_json_null = \"missing\"\nsdk_response_errors = \"sdk\"\njson_scalar_parse = \"always\"\n") {
		t.Errorf("%s does not write the [python] table's keys at their defaults", FileName)
	}
	n, err := Parse(data, FileName)
	if err != nil {
		t.Fatal(err)
	}
	if n.Python != defaultPythonConfig() {
		t.Errorf("[python] = %+v, want %+v", n.Python, defaultPythonConfig())
	}
}

// TestThePythonValueKeys: finite_bounded_numbers, required_json_null,
// sdk_response_errors and json_scalar_parse default to the core's output,
// each accessor reports its own key alone, and a value a key does not take
// is refused with the values it does.
func TestThePythonValueKeys(t *testing.T) {
	d := defaultPythonConfig()
	if d.ChecksFiniteBoundedNumbers() || d.ReadsRequiredJSONNullAsValue() || d.RaisesSDKReaderErrors() || d.ParsesDeclaredJSONScalarsOnly() {
		t.Fatalf("the defaults set a value key: %+v", d)
	}
	for file, check := range map[string]func(PythonConfig) bool{
		"[python]\nfinite_bounded_numbers = \"on\"\n":  PythonConfig.ChecksFiniteBoundedNumbers,
		"[python]\nrequired_json_null = \"value\"\n":   PythonConfig.ReadsRequiredJSONNullAsValue,
		"[python]\nsdk_response_errors = \"reader\"\n": PythonConfig.RaisesSDKReaderErrors,
		"[python]\njson_scalar_parse = \"declared\"\n": PythonConfig.ParsesDeclaredJSONScalarsOnly,
	} {
		n, err := Parse([]byte(file), "test")
		if err != nil {
			t.Fatalf("%q: %v", file, err)
		}
		if !check(n.Python) {
			t.Errorf("%q: the key's accessor reports false", file)
		}
		set := 0
		for _, other := range []bool{n.Python.ChecksFiniteBoundedNumbers(), n.Python.ReadsRequiredJSONNullAsValue(), n.Python.RaisesSDKReaderErrors(), n.Python.ParsesDeclaredJSONScalarsOnly()} {
			if other {
				set++
			}
		}
		if set != 1 {
			t.Errorf("%q: %d keys set, want the one the file names", file, set)
		}
	}
	for _, tc := range []struct{ file, want string }{
		{"[python]\nfinite_bounded_numbers = \"yes\"\n", `python.finite_bounded_numbers is "yes": use "on" or "off"`},
		{"[python]\nrequired_json_null = \"null\"\n", `python.required_json_null is "null": use "missing" or "value"`},
		{"[python]\nsdk_response_errors = \"pydantic\"\n", `python.sdk_response_errors is "pydantic": use "sdk" or "reader"`},
		{"[python]\njson_scalar_parse = \"never\"\n", `python.json_scalar_parse is "never": use "always" or "declared"`},
	} {
		if _, err := Parse([]byte(tc.file), "superschematic.toml"); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%q: err = %v, want it to hold %q", tc.file, err, tc.want)
		}
	}
}
