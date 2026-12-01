package rustgen

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
)

// uncheckedTypesSchema has a type with no field and a type with a field
// that has a check.
func uncheckedTypesSchema() *ir.Schema {
	schema := ir.NewSchema("unchecked-types", ir.SchemaKindGeneral)
	schema.Types["Marker"] = &ir.TypeDef{Name: "Marker", Role: ir.RoleEmbeddedStruct}
	schema.Types["Label"] = &ir.TypeDef{Name: "Label", Role: ir.RoleEmbeddedStruct, Fields: []*ir.FieldDef{
		{Name: "text", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
	}}
	return schema
}

// uncheckedTypesValidators writes the crate of uncheckedTypesSchema to dir
// and returns its output and its src/validators.rs.
func uncheckedTypesValidators(t *testing.T, dir string) (*ModuleOutput, string) {
	t.Helper()
	output, err := Generate(uncheckedTypesSchema(), Options{
		SchemaName: "unchecked-types",
		Clock:      codegen.FixedClock(time.Unix(0, 0).UTC()),
	})
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	if err := SetLocalPaths(output, testpaths.Local(t), dir); err != nil {
		t.Fatal(err)
	}
	if err := WriteTypes(output, dir); err != nil {
		t.Fatalf("write types: %v", err)
	}
	validators, err := os.ReadFile(filepath.Join(dir, "src", "validators.rs"))
	if err != nil {
		t.Fatal(err)
	}
	return output, string(validators)
}

// TestValidatorWithoutChecksBindsNoMut: validate_<type> of a type none of
// whose fields has a check adds no error, so its errors binding is not
// `mut`, which rustc's unused_mut lint would warn about. A type with a
// check keeps `let mut`.
func TestValidatorWithoutChecksBindsNoMut(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	_, validators := uncheckedTypesValidators(t, dir)
	for fn, binding := range map[string]string{
		"validate_marker": "    let errors = ValidationErrors::new();\n",
		"validate_label":  "    let mut errors = ValidationErrors::new();\n",
	} {
		want := "pub fn " + fn + "(value: &Value) -> ValidationErrors {\n" + binding
		if !strings.Contains(validators, want) {
			t.Errorf("validators.rs lacks:\n%s\ngot:\n%s", want, validators)
		}
	}
}

// TestValidatorsCompileWithWarningsDenied builds the same crate with
// rustc's warnings denied, as a project that denies them builds it.
func TestValidatorsCompileWithWarningsDenied(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping cargo check in -short mode")
	}
	cargo, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not available; skipping the compiled validators check")
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	uncheckedTypesValidators(t, dir)
	cmd := exec.Command(cargo, "check", "--quiet")
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "CARGO_TARGET_DIR="+filepath.Join(dir, "target"), "RUSTFLAGS=-D warnings")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("cargo check with warnings denied: %v\n%s", err, out)
	}
}
