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

// serdeContractSchema declares the types serdeContractRustTest decodes: an
// enum, a type with a camelCase field, a @strictJSON item and a type that
// lists them, and an empty type with and without @strictJSON.
func serdeContractSchema() *ir.Schema {
	schema := ir.NewSchema("serde-contract", ir.SchemaKindGeneral)
	schema.Enums["Mode"] = &ir.EnumDef{Name: "Mode", Values: []ir.EnumValueDef{{Name: "FAST_PATH", SerializedAs: "fast_path"}, {Name: "SAFE_PATH", SerializedAs: "safe_path"}}}
	schema.Types["Account"] = &ir.TypeDef{Name: "Account", Role: ir.RoleEmbeddedStruct, Fields: []*ir.FieldDef{
		{Name: "userName", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
		{Name: "mode", TypeRef: ir.TypeRef{Name: "Mode"}},
	}}
	schema.Types["LineItem"] = &ir.TypeDef{Name: "LineItem", Role: ir.RoleEmbeddedStruct, StrictJSON: true, Fields: []*ir.FieldDef{
		{Name: "count", TypeRef: ir.TypeRef{Name: "number"}, Required: true},
	}}
	schema.Types["Basket"] = &ir.TypeDef{Name: "Basket", Role: ir.RoleEmbeddedStruct, Fields: []*ir.FieldDef{
		{Name: "label", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
		{Name: "items", TypeRef: ir.TypeRef{Name: "LineItem", IsArray: true}},
	}}
	schema.Types["EmptyOpen"] = &ir.TypeDef{Name: "EmptyOpen", Role: ir.RoleEmbeddedStruct}
	schema.Types["EmptyClosed"] = &ir.TypeDef{Name: "EmptyClosed", Role: ir.RoleEmbeddedStruct, StrictJSON: true}
	return schema
}

// serdeContractRustTest is what the generated Serialize and Deserialize
// impls hold to, beyond the cases the other compiled tests here cover.
const serdeContractRustTest = `use std::collections::HashMap;
use CRATE::{Account, Basket, EmptyClosed, EmptyOpen, LineItem, Mode};

#[test]
fn an_enum_reads_its_values_names_the_ones_it_takes_and_keys_a_map() {
    assert_eq!(serde_json::to_string(&Mode::FastPath).unwrap(), "\"fast_path\"");
    assert_eq!(serde_json::from_str::<Mode>("\"safe_path\"").unwrap(), Mode::SafePath);
    let err = serde_json::from_str::<Mode>("\"bogus\"").unwrap_err().to_string();
    assert!(err.contains("unknown variant") && err.contains("fast_path") && err.contains("safe_path"), "{err}");
    assert!(serde_json::from_str::<Mode>("123").is_err());

    let map: HashMap<Mode, u32> = serde_json::from_str(r#"{"fast_path":1,"safe_path":2}"#).unwrap();
    assert_eq!(map[&Mode::FastPath], 1);
    assert_eq!(map[&Mode::SafePath], 2);
    assert!(serde_json::from_str::<HashMap<Mode, u32>>(r#"{"bogus":1}"#).is_err());
}

#[test]
fn a_struct_reads_from_a_reader_with_an_escaped_key() {
    // A key that holds an escape cannot be borrowed from the input, and
    // from_reader lends no input at all: the keys are read as owned or
    // transient text.
    let raw = r#"{"userName":"alice","mode":"safe_path","ignored":{"nested":[1,2]}}"#;
    let account: Account = serde_json::from_reader(raw.as_bytes()).unwrap();
    assert_eq!(account.user_name, "alice");
    assert_eq!(account.mode, Some(Mode::SafePath));
    let value: Account = serde_json::from_str(r#"{"userName":"bob"}"#).unwrap();
    assert_eq!(value.user_name, "bob");
}

#[test]
fn a_decode_error_carries_the_path_of_the_value() {
    let payload = r#"{"label":"b","items":[{"count":1},{"count":"bad"}]}"#;
    let mut de = serde_json::Deserializer::from_str(payload);
    let err = serde_path_to_error::deserialize::<_, Basket>(&mut de).unwrap_err();
    assert_eq!(err.path().to_string(), "items[1].count");

    let payload = r#"{"label":"b","items":[{"count":1,"bogus":2}]}"#;
    let mut de = serde_json::Deserializer::from_str(payload);
    let err = serde_path_to_error::deserialize::<_, Basket>(&mut de).unwrap_err();
    assert!(err.path().to_string().starts_with("items[0]"), "{}", err.path());

    let err = serde_json::from_str::<LineItem>(r#"{"count":1,"bogus":2}"#).unwrap_err().to_string();
    assert!(err.contains("unknown field") && err.contains("bogus"), "{err}");
}

#[test]
fn an_empty_struct_reads_an_object_and_writes_an_empty_one() {
    let open: EmptyOpen = serde_json::from_str(r#"{"extra":123}"#).unwrap();
    assert_eq!(serde_json::to_string(&open).unwrap(), "{}");

    let closed: EmptyClosed = serde_json::from_str("{}").unwrap();
    assert_eq!(serde_json::to_string(&closed).unwrap(), "{}");
    let err = serde_json::from_str::<EmptyClosed>(r#"{"extra":1}"#).unwrap_err().to_string();
    assert!(err.contains("unknown field"), "{err}");
    assert!(serde_json::from_str::<EmptyClosed>("[]").is_err());
}
`

// TestGeneratedSerdeContract builds the types crate of
// serdeContractSchema and runs serdeContractRustTest in it: an enum's
// unknown value names the values it takes, a number is no enum value, and
// an enum keys a map; a struct reads from a reader, with an escaped key;
// serde_path_to_error finds the path of a value a nested item refuses; and
// an empty struct reads an object, refusing an unknown key under
// @strictJSON, and writes {}. The crate builds with warnings denied.
func TestGeneratedSerdeContract(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the compiled serde contract in -short mode")
	}
	cargo, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not available; skipping the compiled serde contract")
	}
	output, err := Generate(serdeContractSchema(), Options{SchemaName: "serde-contract"})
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
	manifest := filepath.Join(outDir, "Cargo.toml")
	cargoToml, err := os.ReadFile(manifest)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(cargoToml), "[dev-dependencies]") {
		t.Fatalf("Cargo.toml already has [dev-dependencies]; add serde_path_to_error to it:\n%s", cargoToml)
	}
	cargoToml = append(cargoToml, []byte("\n[dev-dependencies]\nserde_path_to_error = \"0.1\"\n")...)
	if err := os.WriteFile(manifest, cargoToml, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(outDir, "tests"), 0o755); err != nil {
		t.Fatal(err)
	}
	test := strings.ReplaceAll(serdeContractRustTest, "CRATE", strings.ReplaceAll(output.CrateName, "-", "_"))
	if err := os.WriteFile(filepath.Join(outDir, "tests", "serde_contract.rs"), []byte(test), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(cargo, "test", "--quiet")
	cmd.Dir = outDir
	cmd.Env = append(os.Environ(), "RUSTFLAGS=-D warnings")
	if combined, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("cargo test: %v\n%s", err, combined)
	}
}
