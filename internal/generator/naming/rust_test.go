package naming

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

// TestTheRustTableDefaultsToTheCore: a file without it, and a zero Naming
// filled by OrDefault, carry the core's Rust output.
func TestTheRustTableDefaultsToTheCore(t *testing.T) {
	n, err := Parse([]byte("npm_scope = \"@x\"\n"), "test")
	if err != nil {
		t.Fatal(err)
	}
	for name, got := range map[string]Naming{"a parsed file": n, "a zero Naming": (Naming{}).OrDefault()} {
		if got.Rust != defaultRustConfig() {
			t.Errorf("%s: [rust] = %+v, want %+v", name, got.Rust, defaultRustConfig())
		}
		if got.Rust.WritesLimitConstants() || got.Rust.WritesValidateMethods() {
			t.Errorf("%s: WritesLimitConstants() %t, WritesValidateMethods() %t; want both false",
				name, got.Rust.WritesLimitConstants(), got.Rust.WritesValidateMethods())
		}
		if got.Rust.WritesEnvFragmentMacros() {
			t.Errorf("%s: WritesEnvFragmentMacros() is true by default", name)
		}
		if got.Rust.OptionalJSONNull != RustOptionalJSONNullValue || got.Rust.ReadsOptionalJSONNullAsAbsent() {
			t.Errorf("%s: optional_json_null = %q, ReadsOptionalJSONNullAsAbsent() %t; want %q and false",
				name, got.Rust.OptionalJSONNull, got.Rust.ReadsOptionalJSONNullAsAbsent(), RustOptionalJSONNullValue)
		}
		if got.Rust.VersionField != RustOn || !got.Rust.WritesVersionField() {
			t.Errorf("%s: version_field = %q, WritesVersionField() %t; want %q and true",
				name, got.Rust.VersionField, got.Rust.WritesVersionField(), RustOn)
		}
		if got.Rust.DevCodegenBackend != RustCodegenLLVM || got.Rust.UsesCraneliftDevCodegen() {
			t.Errorf("%s: dev_codegen_backend = %q, UsesCraneliftDevCodegen() %t; want %q and false",
				name, got.Rust.DevCodegenBackend, got.Rust.UsesCraneliftDevCodegen(), RustCodegenLLVM)
		}
	}
}

// TestParseReadsTheRustTable reads every key, each apart from the other.
func TestParseReadsTheRustTable(t *testing.T) {
	for _, tc := range []struct {
		file            string
		limits, methods bool
	}{
		{"[rust]\nlimit_constants = \"on\"\nvalidate_methods = \"on\"\n", true, true},
		{"[rust]\nlimit_constants = \"on\"\n", true, false},
		{"[rust]\nvalidate_methods = \"on\"\n", false, true},
		{"[rust]\nlimit_constants = \"off\"\nvalidate_methods = \"off\"\n", false, false},
	} {
		n, err := Parse([]byte(tc.file), "test")
		if err != nil {
			t.Fatalf("%q: %v", tc.file, err)
		}
		if n.Rust.WritesLimitConstants() != tc.limits || n.Rust.WritesValidateMethods() != tc.methods {
			t.Errorf("%q: WritesLimitConstants() %t, WritesValidateMethods() %t; want %t and %t",
				tc.file, n.Rust.WritesLimitConstants(), n.Rust.WritesValidateMethods(), tc.limits, tc.methods)
		}
	}
}

// TestParseReadsTheRustTablesEnvFragmentMacros reads the key apart from the
// table's others.
func TestParseReadsTheRustTablesEnvFragmentMacros(t *testing.T) {
	n, err := Parse([]byte("[rust]\nenv_fragment_macros = \"on\"\n"), "test")
	if err != nil {
		t.Fatal(err)
	}
	want := defaultRustConfig()
	want.EnvFragmentMacros = RustOn
	if n.Rust != want {
		t.Errorf("[rust] = %+v, want %+v", n.Rust, want)
	}
	if !n.Rust.WritesEnvFragmentMacros() {
		t.Error("WritesEnvFragmentMacros() is false with the key on")
	}

	n, err = Parse([]byte("[rust]\nenv_fragment_macros = \"off\"\n"), "test")
	if err != nil {
		t.Fatal(err)
	}
	if n.Rust != defaultRustConfig() || n.Rust.WritesEnvFragmentMacros() {
		t.Errorf("[rust] = %+v with the key off, want the default", n.Rust)
	}
}

// TestParseReadsTheRustTablesOptionalJSONNull reads the key apart from the
// table's others: "absent" sets it, and "value", its default written out,
// parses to the table a file without the key parses to.
func TestParseReadsTheRustTablesOptionalJSONNull(t *testing.T) {
	n, err := Parse([]byte("[rust]\noptional_json_null = \"absent\"\n"), "test")
	if err != nil {
		t.Fatal(err)
	}
	want := defaultRustConfig()
	want.OptionalJSONNull = RustOptionalJSONNullAbsent
	if n.Rust != want {
		t.Errorf("[rust] = %+v, want %+v", n.Rust, want)
	}
	if !n.Rust.ReadsOptionalJSONNullAsAbsent() {
		t.Error("ReadsOptionalJSONNullAsAbsent() is false with the key at \"absent\"")
	}

	n, err = Parse([]byte("[rust]\noptional_json_null = \"value\"\n"), "test")
	if err != nil {
		t.Fatal(err)
	}
	if n.Rust != defaultRustConfig() || n.Rust.ReadsOptionalJSONNullAsAbsent() {
		t.Errorf("[rust] = %+v with the key at \"value\", want the default", n.Rust)
	}

	// Another key of the table leaves it at its default.
	n, err = Parse([]byte("[rust]\nvalidate_methods = \"on\"\n"), "test")
	if err != nil {
		t.Fatal(err)
	}
	if n.Rust.OptionalJSONNull != RustOptionalJSONNullValue || n.Rust.ReadsOptionalJSONNullAsAbsent() {
		t.Errorf("optional_json_null = %q beside validate_methods, want %q", n.Rust.OptionalJSONNull, RustOptionalJSONNullValue)
	}
}

// TestTheDefaultFileListsEveryRustKey: the repository's own
// superschematic.toml, the commented default file, sets each key of [rust]
// to its default, so the table it parses to is the core's output.
func TestTheDefaultFileListsEveryRustKey(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "..", FileName))
	if err != nil {
		t.Fatal(err)
	}
	_, table, found := strings.Cut(string(data), "\n[rust]\n")
	if !found {
		t.Fatalf("%s has no [rust] table", FileName)
	}
	if next := strings.Index(table, "\n["); next >= 0 {
		table = table[:next]
	}
	fields := reflect.TypeOf(RustConfig{})
	for i := 0; i < fields.NumField(); i++ {
		key := fields.Field(i).Tag.Get("toml")
		if !strings.Contains("\n"+table, "\n"+key+" = ") {
			t.Errorf("%s does not list rust.%s", FileName, key)
		}
	}
	if !strings.Contains("\n"+table, "\noptional_json_null = \"value\"\n") {
		t.Errorf("%s does not write rust.optional_json_null at its default, \"value\"", FileName)
	}
	if !strings.Contains("\n"+table, "\nversion_field = \"on\"\n") {
		t.Errorf("%s does not write rust.version_field at its default, \"on\"", FileName)
	}
	if !strings.Contains("\n"+table, "\ndev_codegen_backend = \"llvm\"\n") {
		t.Errorf("%s does not write rust.dev_codegen_backend at its default, \"llvm\"", FileName)
	}
	n, err := Parse(data, FileName)
	if err != nil {
		t.Fatal(err)
	}
	if n.Rust != defaultRustConfig() {
		t.Errorf("%s: [rust] = %+v, want %+v", FileName, n.Rust, defaultRustConfig())
	}
}

// TestParseReadsTheRustTablesDevCodegenBackend reads dev_codegen_backend apart
// from the table's other keys.
func TestParseReadsTheRustTablesDevCodegenBackend(t *testing.T) {
	n, err := Parse([]byte("[rust]\ndev_codegen_backend = \"cranelift\"\n"), "test")
	if err != nil {
		t.Fatal(err)
	}
	want := defaultRustConfig()
	want.DevCodegenBackend = RustCodegenCranelift
	if n.Rust != want {
		t.Errorf("[rust] = %+v, want %+v", n.Rust, want)
	}
	if !n.Rust.UsesCraneliftDevCodegen() {
		t.Error("UsesCraneliftDevCodegen() is false with the key at \"cranelift\"")
	}

	n, err = Parse([]byte("[rust]\ndev_codegen_backend = \"llvm\"\n"), "test")
	if err != nil {
		t.Fatal(err)
	}
	if n.Rust != defaultRustConfig() || n.Rust.UsesCraneliftDevCodegen() {
		t.Errorf("[rust] = %+v with the key at \"llvm\", want the default", n.Rust)
	}
}

// TestParseReadsTheRustTablesVersionField reads version_field apart from
// the table's other keys: "off" sets it, "on", its default written out,
// parses to the table a file without the key parses to, and a zero
// RustConfig, which no file filled, writes the field.
func TestParseReadsTheRustTablesVersionField(t *testing.T) {
	n, err := Parse([]byte("[rust]\nversion_field = \"off\"\n"), "test")
	if err != nil {
		t.Fatal(err)
	}
	want := defaultRustConfig()
	want.VersionField = RustOff
	if n.Rust != want {
		t.Errorf("[rust] = %+v, want %+v", n.Rust, want)
	}
	if n.Rust.WritesVersionField() {
		t.Error("WritesVersionField() is true with the key off")
	}

	n, err = Parse([]byte("[rust]\nversion_field = \"on\"\n"), "test")
	if err != nil {
		t.Fatal(err)
	}
	if n.Rust != defaultRustConfig() || !n.Rust.WritesVersionField() {
		t.Errorf("[rust] = %+v with the key on, want the default", n.Rust)
	}

	// Another key of the table leaves it at its default.
	n, err = Parse([]byte("[rust]\nvalidate_methods = \"on\"\n"), "test")
	if err != nil {
		t.Fatal(err)
	}
	if n.Rust.VersionField != RustOn || !n.Rust.WritesVersionField() {
		t.Errorf("version_field = %q beside validate_methods, want %q", n.Rust.VersionField, RustOn)
	}

	if !(RustConfig{}).WritesVersionField() {
		t.Error("a zero RustConfig does not write the field")
	}
}

// TestParseRefusesAValueTheRustTableDoesNotTake names the key and the
// values it takes, and a key the table does not have.
func TestParseRefusesAValueTheRustTableDoesNotTake(t *testing.T) {
	for _, tc := range []struct{ file, want string }{
		{"[rust]\nlimit_constants = \"yes\"\n", `rust.limit_constants is "yes": use "on" or "off"`},
		{"[rust]\nvalidate_methods = \"typed\"\n", `rust.validate_methods is "typed": use "on" or "off"`},
		{"[rust]\nenv_fragment_macros = \"yes\"\n", `rust.env_fragment_macros is "yes": use "on" or "off"`},
		{"[rust]\noptional_json_null = \"none\"\n", `rust.optional_json_null is "none": use "value" or "absent"`},
		{"[rust]\noptional_json_null = \"Absent\"\n", `rust.optional_json_null is "Absent": use "value" or "absent"`},
		{"[rust]\noptional_json_null = \"off\"\n", `rust.optional_json_null is "off": use "value" or "absent"`},
		{"[rust]\ndev_codegen_backend = \"gcc\"\n", `rust.dev_codegen_backend is "gcc": use "llvm" or "cranelift"`},
		{"[rust]\ndev_codegen_backend = \"Cranelift\"\n", `rust.dev_codegen_backend is "Cranelift": use "llvm" or "cranelift"`},
		{"[rust]\nversion_field = \"none\"\n", `rust.version_field is "none": use "on" or "off"`},
		{"[rust]\nversion_field = \"Off\"\n", `rust.version_field is "Off": use "on" or "off"`},
		{"[rust]\nversion_field = \"false\"\n", `rust.version_field is "false": use "on" or "off"`},
		{"[rust]\nvalidate = \"on\"\n", "unknown keys: rust.validate"},
	} {
		_, err := Parse([]byte(tc.file), "superschematic.toml")
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%q: err = %v, want it to hold %q", tc.file, err, tc.want)
		}
	}
}

// TestParseReadsTheRustTablesTaggedUnionDecode: a file without the key, and
// "structural" written out, decode a discriminated union by the structural
// predicate; "tag" decodes it by its tag; any other value fails the load,
// naming the key and its values.
func TestParseReadsTheRustTablesTaggedUnionDecode(t *testing.T) {
	for name, file := range map[string]string{"no key": "npm_scope = \"@x\"\n", "structural": "[rust]\ntagged_union_decode = \"structural\"\n"} {
		n, err := Parse([]byte(file), "test")
		if err != nil {
			t.Fatal(err)
		}
		if n.Rust.TaggedUnionDecode != RustTaggedUnionStructural || n.Rust.DecodesTaggedUnionsByTag() {
			t.Errorf("%s: tagged_union_decode = %q, DecodesTaggedUnionsByTag() %t; want structural and false", name, n.Rust.TaggedUnionDecode, n.Rust.DecodesTaggedUnionsByTag())
		}
	}
	if (Naming{}).OrDefault().Rust.DecodesTaggedUnionsByTag() {
		t.Error("a zero Naming decodes discriminated unions by their tag")
	}
	n, err := Parse([]byte("[rust]\ntagged_union_decode = \"tag\"\n"), "test")
	if err != nil {
		t.Fatal(err)
	}
	want := defaultRustConfig()
	want.TaggedUnionDecode = RustTaggedUnionTag
	if n.Rust != want || !n.Rust.DecodesTaggedUnionsByTag() {
		t.Errorf("[rust] = %+v, want %+v", n.Rust, want)
	}
	for _, value := range []string{"on", "discriminator", "Tag"} {
		_, err := Parse([]byte("[rust]\ntagged_union_decode = \""+value+"\"\n"), "superschematic.toml")
		if want := `rust.tagged_union_decode is "` + value + `": use "structural" or "tag"`; err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%q: err = %v, want it to hold %q", value, err, want)
		}
	}
}
