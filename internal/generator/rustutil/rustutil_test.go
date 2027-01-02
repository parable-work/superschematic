package rustutil

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// keywords lists every word IsRustKeyword reports.
var keywords = []string{
	"as", "break", "const", "continue", "crate", "else", "enum", "extern", "false",
	"fn", "for", "if", "impl", "in", "let", "loop", "match", "mod", "move", "mut", "pub",
	"ref", "return", "self", "Self", "static", "struct", "super", "trait", "true", "type",
	"unsafe", "use", "where", "while", "async", "await", "dyn", "abstract", "become", "box",
	"do", "final", "macro", "override", "priv", "try", "typeof", "unsized", "virtual", "yield",
}

func TestEscapeKeyword(t *testing.T) {
	for in, want := range map[string]string{
		"tenant": "tenant",
		"type":   "r#type",
		"match":  "r#match",
		"self":   "self_",
		"Self":   "Self_",
		"crate":  "crate_",
		"super":  "super_",
	} {
		if got := EscapeKeyword(in); got != want {
			t.Errorf("EscapeKeyword(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestEscapedKeywordsCompile binds every escaped keyword in a Rust function
// and compiles it: crate, self, Self and super are no raw identifiers, so an
// escape that wrote r#self would fail here.
func TestEscapedKeywordsCompile(t *testing.T) {
	rustc, err := exec.LookPath("rustc")
	if err != nil {
		t.Skip("rustc not available")
	}
	for _, kw := range keywords {
		if !IsRustKeyword(kw) {
			t.Errorf("IsRustKeyword(%q) = false", kw)
		}
	}
	var src strings.Builder
	src.WriteString("#![allow(non_snake_case, unused_variables)]\npub fn bindings() {\n")
	for _, kw := range keywords {
		src.WriteString("    let " + EscapeKeyword(kw) + " = 0;\n")
	}
	src.WriteString("}\n")
	dir := t.TempDir()
	file := filepath.Join(dir, "keywords.rs")
	if err := os.WriteFile(file, []byte(src.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(rustc, "--edition", "2021", "--crate-type", "lib", "--emit", "metadata", "-o", filepath.Join(dir, "keywords.rmeta"), file)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("rustc refused the escaped keywords: %v\n%s\n%s", err, out, src.String())
	}
}

// TestIdentifier pins the rule the Rust SDK names its fields and methods
// with and the Rust server its argument fields: snake_case of letters and
// digits, a leading digit prefixed, a keyword escaped and an empty name the
// fallback.
func TestIdentifier(t *testing.T) {
	for _, tc := range []struct{ name, want string }{
		{"includeArchived", "include_archived"},
		{"shadeByName", "shade_by_name"},
		{"pin-label", "pin_label"},
		{"2fa", "_2fa"},
		{"type", "r#type"},
		{"self", "self_"},
		{"__", "value"},
		{"", "value"},
	} {
		if got := Identifier(tc.name, "value"); got != tc.want {
			t.Errorf("Identifier(%q) = %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestIsRustKeyword(t *testing.T) {
	for _, kw := range []string{"type", "match", "self", "Self", "async", "yield"} {
		if !IsRustKeyword(kw) {
			t.Errorf("IsRustKeyword(%q) = false, want true", kw)
		}
	}
	for _, name := range []string{"tenant", "value", "Type", "selfish"} {
		if IsRustKeyword(name) {
			t.Errorf("IsRustKeyword(%q) = true, want false", name)
		}
	}
}

func TestCollapseUnderscores(t *testing.T) {
	cases := map[string]string{
		"a__b":    "a_b",
		"a___b_c": "a_b_c",
		"ab":      "ab",
	}
	for in, want := range cases {
		if got := CollapseUnderscores(in); got != want {
			t.Errorf("CollapseUnderscores(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestWrapOptionalType(t *testing.T) {
	if got := WrapOptionalType("String"); got != "Option<String>" {
		t.Errorf("WrapOptionalType(String) = %q", got)
	}
	if got := WrapOptionalType("Option<String>"); got != "Option<String>" {
		t.Errorf("WrapOptionalType(Option<String>) = %q", got)
	}
}

func TestCrateNameToModulePath(t *testing.T) {
	cases := map[string]string{
		"acme-fixture-db-types": "acme_fixture_db_types",
		"acme-web-api-types":    "acme_web_api_types",
		"":                      "dep",
		"123-crate":             "dep_123_crate",
		"type":                  "type_",
	}
	for in, want := range cases {
		if got := CrateNameToModulePath(in); got != want {
			t.Errorf("CrateNameToModulePath(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestUseLine: a use declaration sorts its items as rustfmt does, self,
// then lower case, then upper case, names one item without braces, and
// wraps past 98 columns, as rustfmt does a line of 99 or 100.
func TestUseLine(t *testing.T) {
	for _, tc := range []struct {
		path  string
		items []string
		want  string
	}{
		{"crate::runtime", []string{"ServiceAuthConfig"}, "use crate::runtime::ServiceAuthConfig;"},
		{"crate::runtime::stackconfig", []string{"self"}, "use crate::runtime::stackconfig::{self};"},
		{"crate::runtime", []string{"ServiceAuthConfig", "identity"}, "use crate::runtime::{identity, ServiceAuthConfig};"},
		{"crate::runtime::stackconfig", []string{"Service", "self", "Cors"}, "use crate::runtime::stackconfig::{self, Cors, Service};"},
		{"schemas_shop_api", []string{"Deps", "Handlers", "CartsImplementation", "ProductsImplementation", "StockImplementation", "CartsGetCartArgs"},
			"use schemas_shop_api::{\n    CartsGetCartArgs, CartsImplementation, Deps, Handlers, ProductsImplementation,\n    StockImplementation,\n};"},
		{"superschematic_http_runtime", []string{"cors", "IdentityAuthenticator", "JwtServiceAuthenticator", "Rate"},
			"use superschematic_http_runtime::{cors, IdentityAuthenticator, JwtServiceAuthenticator, Rate};"},
		{"superschematic_http_runtime", []string{"cors", "IdentityAuthenticator", "JwtServiceAuthenticator", "RateLimits"},
			"use superschematic_http_runtime::{\n    cors, IdentityAuthenticator, JwtServiceAuthenticator, RateLimits,\n};"},
		{"superschematic_http_runtime", []string{"DEFAULT_BODY_LIMIT", "IdentityAuthenticator", "body_limit_for"},
			"use superschematic_http_runtime::{body_limit_for, IdentityAuthenticator, DEFAULT_BODY_LIMIT};"},
	} {
		if got := UseLine(tc.path, tc.items); got != tc.want {
			t.Errorf("UseLine(%s, %v) =\n%s\nwant\n%s", tc.path, tc.items, got, tc.want)
		}
	}
}

func TestQuote(t *testing.T) {
	for in, want := range map[string]string{
		`plain`:         `"plain"`,
		`a"b\c`:         `"a\"b\\c"`,
		"tab\tnl\n":     `"tab\tnl\n"`,
		"bell\x07":      `"bell\u{7}"`,
		`^\w+@é$`:       `"^\\w+@é$"`,
		"nul\x00":       `"nul\0"`,
		"del\x7f":       `"del\u{7f}"`,
		`{"k":["v"]}`:   `"{\"k\":[\"v\"]}"`,
		"emoji 😀 stays": `"emoji 😀 stays"`,
	} {
		if got := Quote(in); got != want {
			t.Errorf("Quote(%q) = %s, want %s", in, got, want)
		}
	}
}

func TestGeneratedLayoutIgnoresIdentifierLength(t *testing.T) {
	for _, name := range []string{"api", strings.Repeat("api_", 30)} {
		if got, want := Use(name, []string{"TABLE", "Client", "self"}), "use "+name+"::{self, Client, TABLE};"; got != want {
			t.Errorf("generated use = %q, want %q", got, want)
		}
		if got, want := Call("    ", name, []string{"pool", "message"}, ".await?;"), "    "+name+"(pool, message).await?;"; got != want {
			t.Errorf("generated call = %q, want %q", got, want)
		}
		if got, want := Call("    ", name, []string{"pool", "message", "caller"}, ".await?;"), "    "+name+"(\n        pool,\n        message,\n        caller,\n    ).await?;"; got != want {
			t.Errorf("generated call = %q, want %q", got, want)
		}
	}
}
