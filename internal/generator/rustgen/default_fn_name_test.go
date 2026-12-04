package rustgen

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
)

// digitFieldSchema declares Envelope, whose defaulted fields have names that
// start with a digit, which Rust names with a leading underscore, beside a
// keyword field and a plain one.
func digitFieldSchema() *ir.Schema {
	schema := ir.NewSchema("digit-fields", ir.SchemaKindGeneral)
	three, label, kind, zero := "3", "first", "plain", "0"
	schema.Types["Envelope"] = &ir.TypeDef{Name: "Envelope", Role: ir.RoleEmbeddedStruct, Fields: []*ir.FieldDef{
		{Name: "1stPlace", TypeRef: ir.TypeRef{Name: "number"}, Required: true, Default: &three},
		{Name: "2ndLabel", TypeRef: ir.TypeRef{Name: "string"}, Default: &label},
		{Name: "type", TypeRef: ir.TypeRef{Name: "string"}, Required: true, Default: &kind},
		{Name: "count", TypeRef: ir.TypeRef{Name: "number"}, Required: true, Default: &zero},
	}}
	return schema
}

// TestDefaultFunctionNamesAreSnakeCase: a defaulted field whose Rust name
// starts with an underscore names its default function without a doubled
// underscore (`default_envelope_1st_place`), and the crate builds with
// rustc's warnings denied, non_snake_case among them; the defaults fill a
// missing key.
func TestDefaultFunctionNamesAreSnakeCase(t *testing.T) {
	output, err := Generate(digitFieldSchema(), Options{SchemaName: "digit-fields"})
	if err != nil {
		t.Fatal(err)
	}
	outDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := SetLocalPaths(output, testpaths.Local(t), outDir); err != nil {
		t.Fatal(err)
	}
	if err := WriteTypes(output, outDir); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(outDir, "src", "types.rs"))
	if err != nil {
		t.Fatal(err)
	}
	types := string(data)
	for _, want := range []string{"fn default_envelope_1st_place(", "fn default_envelope_2nd_label(", "fn default_envelope_count("} {
		if !strings.Contains(types, want) {
			t.Errorf("types.rs lacks %q:\n%s", want, types)
		}
	}
	if strings.Contains(types, "default_envelope__") {
		t.Errorf("types.rs names a default function with a doubled underscore:\n%s", types)
	}

	if testing.Short() {
		t.Skip("skipping the compiled default names in -short mode")
	}
	cargo, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not available; skipping the compiled default names")
	}
	if err := os.Mkdir(filepath.Join(outDir, "tests"), 0o755); err != nil {
		t.Fatal(err)
	}
	crate := strings.ReplaceAll(output.CrateName, "-", "_")
	test := `use ` + crate + `::Envelope;

#[test]
fn the_defaults_fill_missing_keys() {
    let envelope: Envelope = serde_json::from_str("{}").unwrap();
    let value = serde_json::to_value(&envelope).unwrap();
    assert_eq!(value["1stPlace"], serde_json::json!(3.0));
    assert_eq!(value["2ndLabel"], serde_json::json!("first"));
    assert_eq!(value["type"], serde_json::json!("plain"));
}
`
	if err := os.WriteFile(filepath.Join(outDir, "tests", "default_names.rs"), []byte(test), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(cargo, "test", "--quiet")
	cmd.Dir = outDir
	cmd.Env = append(os.Environ(), "RUSTFLAGS=-D warnings")
	if combined, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("cargo test with warnings denied: %v\n%s", err, combined)
	}
}
