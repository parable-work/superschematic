package rustgen

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	ir "github.com/parable-work/superschematic/ir"
)

func textDefault(v string) *string { return &v }

// scalarDefaultsSchema is one type whose fields have defaults a number
// scalar, a text scalar and a map carry, beside a field without one.
func scalarDefaultsSchema() *ir.Schema {
	schema := ir.NewSchema("scalar-defaults", ir.SchemaKindGeneral)
	schema.Scalars["Test.Count"] = &ir.ScalarDef{Name: "Test.Count", LanguagePrimitive: ir.LanguageNumber, Primitive: "Int"}
	schema.Scalars["Test.Ratio"] = &ir.ScalarDef{Name: "Test.Ratio", LanguagePrimitive: ir.LanguageNumber, Primitive: "Float"}
	schema.Scalars["Test.Span"] = &ir.ScalarDef{Name: "Test.Span", LanguagePrimitive: ir.LanguageString, Primitive: "String"}
	schema.Types["Settings"] = &ir.TypeDef{Name: "Settings", Role: ir.RoleEmbeddedStruct, Fields: []*ir.FieldDef{
		{Name: "label", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
		{Name: "retries", TypeRef: ir.TypeRef{Name: "Test.Count"}, Required: true, Default: textDefault("2")},
		{Name: "maxDelay", TypeRef: ir.TypeRef{Name: "Test.Count"}, Default: textDefault("15")},
		{Name: "lookback", TypeRef: ir.TypeRef{Name: "Test.Span"}, Required: true, Default: textDefault("0s")},
		{Name: "sampleRatio", TypeRef: ir.TypeRef{Name: "Test.Ratio"}, Required: true, Default: textDefault("0.5")},
		{Name: "labels", TypeRef: ir.TypeRef{Name: "string", IsMap: true}, Required: true, Default: textDefault("{}")},
	}}
	return schema
}

func generateScalarDefaults(t *testing.T) *ModuleOutput {
	t.Helper()
	output, err := Generate(scalarDefaultsSchema(), Options{
		SchemaName: "scalar-defaults",
		Clock:      codegen.FixedClock(time.Unix(0, 0).UTC()),
	})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	return output
}

// TestScalarDefaultsRenderInRust: a default on a number scalar, on a text
// scalar and on a map is a serde default in the Rust type, as it is a
// default in the Go type. The literal is typed by the Rust type the
// scalar's alias stands for.
func TestScalarDefaultsRenderInRust(t *testing.T) {
	output := generateScalarDefaults(t)
	settings := output.Types[0]
	got := map[string]string{}
	for _, field := range settings.Fields {
		if field.HasDefault {
			got[field.Name] = field.RustType + " = " + field.DefaultLiteral
		}
	}
	want := map[string]string{
		"retries":     "TestCount = 2_i64",
		"maxDelay":    "Option<TestCount> = Some(15_i64)",
		"lookback":    `TestSpan = "0s".to_string()`,
		"sampleRatio": "TestRatio = 0.5_f64",
		"labels":      "HashMap<String, String> = HashMap::new()",
	}
	for name, literal := range want {
		if got[name] != literal {
			t.Errorf("default of %s: %q, want %q", name, got[name], literal)
		}
	}
	if len(got) != len(want) {
		t.Errorf("defaults %v, want %v", got, want)
	}
	if !settings.HasDefaults {
		t.Error("Settings has no Default impl, though every field has a default or a Default type")
	}
	dir := t.TempDir()
	if err := WriteTypes(output, dir); err != nil {
		t.Fatalf("write types: %v", err)
	}
	written, err := os.ReadFile(filepath.Join(dir, "src", "types.rs"))
	if err != nil {
		t.Fatal(err)
	}
	types := string(written)
	for _, wantText := range []string{
		"fn default_settings_retries() -> TestCount {\n    2_i64\n}\n",
		"    pub lookback: TestSpan,\n",
		"    pub max_delay: Option<TestCount>,\n",
		"unwrap_or_else(default_settings_lookback);\n",
		"unwrap_or_else(default_settings_max_delay);\n",
		"if let Some(ref value) = self.max_delay {\n            state.serialize_field(\"maxDelay\", value)?;\n        }\n",
		"impl Default for Settings {\n",
	} {
		if !strings.Contains(types, wantText) {
			t.Errorf("src/types.rs misses:\n%s\ngot:\n%s", wantText, types)
		}
	}
}

// TestFormatRustDefaultTypesTheLiteralByTheScalar: a default no literal of
// the scalar's Rust type can hold gets none: text on a Uuid, a fraction on
// an integer, and `{}` on a field that is no map.
func TestFormatRustDefaultTypesTheLiteralByTheScalar(t *testing.T) {
	for _, tc := range []struct {
		name  string
		raw   string
		kind  codegen.DefaultLiteralKind
		field FieldInfo
		want  string
	}{
		{"an integer scalar", "7", codegen.DefaultLiteralInt, FieldInfo{RustType: "GenericInt64", ScalarRustType: "i64", Required: true}, "7_i64"},
		{"a whole default on a float scalar", "7", codegen.DefaultLiteralInt, FieldInfo{RustType: "GenericFloat64", ScalarRustType: "f64", Required: true}, "7_f64"},
		{"an optional text scalar", "15m", codegen.DefaultLiteralString, FieldInfo{RustType: "Option<TemporalDuration>", ScalarRustType: "String"}, `Some("15m".to_string())`},
		{"text on a Uuid", "x", codegen.DefaultLiteralString, FieldInfo{RustType: "IdentityUUID", ScalarRustType: "superscalar::Uuid", Required: true}, ""},
		{"a fraction on an integer scalar", "0.5", codegen.DefaultLiteralFloat, FieldInfo{RustType: "GenericInt64", ScalarRustType: "i64", Required: true}, ""},
		{"a plain number", "0.5", codegen.DefaultLiteralFloat, FieldInfo{RustType: "f64", Required: true}, "0.5_f64"},
		{"a map", "{}", codegen.DefaultLiteralEmptyMap, FieldInfo{RustType: "HashMap<String, Widget>", Required: true}, "HashMap::new()"},
		{"an optional map", "{}", codegen.DefaultLiteralEmptyMap, FieldInfo{RustType: "Option<HashMap<String, Widget>>"}, "Some(HashMap::new())"},
		{"an empty map on a list", "{}", codegen.DefaultLiteralEmptyMap, FieldInfo{RustType: "Vec<Widget>", Required: true}, ""},
	} {
		got, ok := formatRustDefaultLiteral(tc.raw, tc.kind, tc.field, nil)
		if got != tc.want || ok != (tc.want != "") {
			t.Errorf("%s: formatRustDefaultLiteral = (%q, %t), want %q", tc.name, got, ok, tc.want)
		}
	}
}

// TestGeneratedScalarDefaultsApply builds the crate and decodes a Settings
// that omits every defaulted key: serde fills each default, where it
// refused the payload for a missing field.
func TestGeneratedScalarDefaultsApply(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping cargo test in -short mode")
	}
	cargoPath, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not available; skipping the compiled default check")
	}
	output := generateScalarDefaults(t)
	crate := strings.ReplaceAll(output.CrateName, "-", "_")
	cargoTestGeneratedCrate(t, cargoPath, output, t.TempDir(), "scalar_defaults", `use `+crate+`::Settings;

#[test]
fn absent_keys_take_their_defaults() {
    let value: Settings = serde_json::from_str(r#"{"label":"a"}"#).expect("decode without the defaulted keys");
    assert_eq!(value.retries, 2);
    assert_eq!(value.max_delay, Some(15));
    assert_eq!(value.lookback, "0s");
    assert_eq!(value.sample_ratio, 0.5);
    assert!(value.labels.is_empty());
    assert_eq!(Settings::default().retries, 2);
    assert_eq!(Settings::default().lookback, "0s");
}

#[test]
fn set_keys_win() {
    let value: Settings = serde_json::from_str(
        r#"{"label":"b","retries":7,"maxDelay":9,"lookback":"15m","sampleRatio":0.0,"labels":{"a":"b"}}"#,
    )
    .expect("decode with every key");
    assert_eq!(value.retries, 7);
    assert_eq!(value.max_delay, Some(9));
    assert_eq!(value.lookback, "15m");
    assert_eq!(value.sample_ratio, 0.0);
    assert_eq!(value.labels["a"], "b");
}

#[test]
fn a_required_key_without_a_default_is_still_required() {
    assert!(serde_json::from_str::<Settings>("{}").is_err());
}
`)
}
