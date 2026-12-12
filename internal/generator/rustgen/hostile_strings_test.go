package rustgen

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/rustutil"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
)

// hostileText is schema text that ends a Rust string literal, a line
// comment or a doc comment early if it is written as it is: a quote, a
// backslash, a newline and a carriage return each followed by code, a
// tab, the line and paragraph separators, a block comment's close and
// open, a backtick, ${, an apostrophe, three quotes, NUL, BEL, DEL and a
// right-to-left override, which rustc refuses in a literal or a comment.
const hostileText = "q\" bs\\ cr\rcompile_error!(\"cr\"); lf\ncompile_error!(\"lf\"); tab\t ls  ps  close*/ open/* tick` dollar${x} apos' triple\"\"\" nul\x00 bell\x07 del\x7f rlo‮ end"

// hostileSchema carries hostileText in every place rustgen writes schema
// text: the descriptions and comments of a scalar, an enum and its values,
// a type and its fields, and a union; an enum's wire value; a field's
// title, placeholder and string default; and a union member's tag.
func hostileSchema() *ir.Schema {
	schema := paymentUnionSchema()
	schema.Name = "hostile"
	hostile := hostileText
	schema.Types["CardPayment"].Fields[0].Default = &hostile
	schema.Types["CardPayment"].Description = hostileText
	schema.Types["WirePayment"].Comment = hostileText
	schema.Unions["Payment"].Description = hostileText
	schema.Scalars["Text.Hostile"] = &ir.ScalarDef{Name: "Text.Hostile", LanguagePrimitive: ir.LanguageString, Description: hostileText}
	schema.Enums["Mode"] = &ir.EnumDef{Name: "Mode", Description: hostileText, Values: []ir.EnumValueDef{
		{Name: "Plain", Description: hostileText, Title: hostileText},
		{Name: "Hostile", SerializedAs: hostileText, Comment: hostileText},
	}}
	label := hostileText
	schema.Types["Note"] = &ir.TypeDef{Name: "Note", Role: ir.RoleEmbeddedStruct, Description: hostileText, Comment: hostileText, Fields: []*ir.FieldDef{
		{Name: "text", TypeRef: ir.TypeRef{Name: "Text.Hostile"}, Required: true, Description: hostileText, Title: hostileText, Placeholder: hostileText},
		{Name: "mode", TypeRef: ir.TypeRef{Name: "Mode"}, Required: true, Comment: hostileText},
		{Name: "label", TypeRef: ir.TypeRef{Name: "string"}, Default: &label, Description: hostileText},
		{Name: "payment", TypeRef: ir.TypeRef{Name: "Payment"}},
	}}
	return schema
}

// TestHostileSchemaTextCompiles builds the crate rustgen writes for
// hostileSchema with warnings denied, so no schema text ends a literal or a
// comment, and checks with serde that the enum's wire value, the string
// default and the union's tag are the schema's text.
func TestHostileSchemaTextCompiles(t *testing.T) {
	output, err := Generate(hostileSchema(), Options{SchemaName: "hostile"})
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
	for _, name := range []string{"types.rs", "enums.rs", "unions.rs"} {
		data, err := os.ReadFile(filepath.Join(outDir, "src", name))
		if err != nil {
			t.Fatal(err)
		}
		for i, line := range strings.Split(string(data), "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "compile_error!") {
				t.Errorf("%s:%d: schema text left its comment or literal: %s", name, i+1, line)
			}
		}
	}

	if testing.Short() {
		t.Skip("skipping the compiled hostile crate in -short mode")
	}
	cargo, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not available; skipping the compiled hostile crate")
	}
	if err := os.Mkdir(filepath.Join(outDir, "tests"), 0o755); err != nil {
		t.Fatal(err)
	}
	crate := strings.ReplaceAll(output.CrateName, "-", "_")
	hostile := rustutil.Quote(hostileText)
	test := `use ` + crate + `::{Mode, Note, Payment};

#[test]
fn schema_text_keeps_its_value() {
    let wire = serde_json::to_value(Mode::Hostile).unwrap();
    assert_eq!(wire, serde_json::json!(` + hostile + `));
    let back: Mode = serde_json::from_value(wire).unwrap();
    assert_eq!(back, Mode::Hostile);

    let note: Note = serde_json::from_value(serde_json::json!({"text": "t", "mode": "Plain"})).unwrap();
    assert_eq!(note.label.as_deref(), Some(` + hostile + `));

    let payment: Payment = serde_json::from_value(serde_json::json!({"kind": ` + hostile + `, "last4": "4242"})).unwrap();
    let value = serde_json::to_value(&payment).unwrap();
    assert_eq!(value["kind"], serde_json::json!(` + hostile + `));
}
`
	if err := os.WriteFile(filepath.Join(outDir, "tests", "hostile.rs"), []byte(test), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(cargo, "test", "--quiet")
	cmd.Dir = outDir
	cmd.Env = append(os.Environ(), "RUSTFLAGS=-D warnings")
	if combined, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("cargo test with warnings denied: %v\n%s", err, combined)
	}
}
