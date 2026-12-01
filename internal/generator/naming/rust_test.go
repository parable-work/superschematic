package naming

import (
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

// TestParseRefusesAValueTheRustTableDoesNotTake names the key and the
// values it takes, and a key the table does not have.
func TestParseRefusesAValueTheRustTableDoesNotTake(t *testing.T) {
	for _, tc := range []struct{ file, want string }{
		{"[rust]\nlimit_constants = \"yes\"\n", `rust.limit_constants is "yes": use "on" or "off"`},
		{"[rust]\nvalidate_methods = \"typed\"\n", `rust.validate_methods is "typed": use "on" or "off"`},
		{"[rust]\nenv_fragment_macros = \"yes\"\n", `rust.env_fragment_macros is "yes": use "on" or "off"`},
		{"[rust]\nvalidate = \"on\"\n", "unknown keys: rust.validate"},
	} {
		_, err := Parse([]byte(tc.file), "superschematic.toml")
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%q: err = %v, want it to hold %q", tc.file, err, tc.want)
		}
	}
}
