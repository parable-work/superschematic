package rustgen

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
)

// jsonFieldsSchema declares Generic.JSON in every field shape (direct,
// optional, list, map, map of lists, nested in a list of structs) next to
// non-JSON fields, and in a member of a tagged and an untagged union.
func jsonFieldsSchema() *ir.Schema {
	schema := ir.NewSchema("json-fields", ir.SchemaKindGeneral)
	schema.Scalars["Generic.JSON"] = &ir.ScalarDef{
		Name: "Generic.JSON", LanguagePrimitive: ir.LanguageObject,
		TypeMappings: map[string]string{"rust": "serde_json::Value"},
	}
	schema.Scalars["Contact.Email"] = &ir.ScalarDef{
		Name: "Contact.Email", LanguagePrimitive: ir.LanguageString,
		TypeMappings: map[string]string{"rust": "String"},
	}
	schema.Types["Child"] = &ir.TypeDef{Name: "Child", Role: ir.RoleEmbeddedStruct, Fields: []*ir.FieldDef{
		{Name: "payload", TypeRef: ir.TypeRef{Name: "Generic.JSON"}, Required: true},
	}}
	jsonTag, plainTag := "json", "plain"
	schema.Types["Child"].Fields = append(schema.Types["Child"].Fields, &ir.FieldDef{Name: "kind", TypeRef: ir.TypeRef{Name: "string"}, Required: true, InternalMetadata: true, Default: &jsonTag})
	schema.Types["TaggedPlain"] = &ir.TypeDef{Name: "TaggedPlain", Role: ir.RoleEmbeddedStruct, Fields: []*ir.FieldDef{
		{Name: "kind", TypeRef: ir.TypeRef{Name: "string"}, Required: true, InternalMetadata: true, Default: &plainTag},
		{Name: "label", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
	}}
	schema.Types["Plain"] = &ir.TypeDef{Name: "Plain", Role: ir.RoleEmbeddedStruct, Fields: []*ir.FieldDef{
		{Name: "label", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
	}}
	schema.Unions["TaggedJson"] = &ir.UnionDef{Name: "TaggedJson", Types: []string{"Child", "TaggedPlain"}}
	schema.Unions["UntaggedJson"] = &ir.UnionDef{Name: "UntaggedJson", Types: []string{"Child", "Plain"}}
	schema.Types["JsonFields"] = &ir.TypeDef{Name: "JsonFields", Role: ir.RoleEmbeddedStruct, StrictJSON: true, Fields: []*ir.FieldDef{
		{Name: "value", TypeRef: ir.TypeRef{Name: "Generic.JSON"}, Required: true},
		{Name: "optionalValue", TypeRef: ir.TypeRef{Name: "Generic.JSON"}},
		{Name: "values", TypeRef: ir.TypeRef{Name: "Generic.JSON", IsArray: true}, Required: true},
		{Name: "optionalValues", TypeRef: ir.TypeRef{Name: "Generic.JSON", IsArray: true}},
		{Name: "mapping", TypeRef: ir.TypeRef{Name: "Generic.JSON", IsMap: true}, Required: true},
		{Name: "optionalMapping", TypeRef: ir.TypeRef{Name: "Generic.JSON", IsMap: true}},
		{Name: "mapOfArrays", TypeRef: ir.TypeRef{Name: "Generic.JSON", IsMap: true, IsArray: true}, Required: true},
		{Name: "children", TypeRef: ir.TypeRef{Name: "Child", IsArray: true}, Required: true},
		{Name: "email", TypeRef: ir.TypeRef{Name: "Contact.Email"}, Required: true},
		{Name: "count", TypeRef: ir.TypeRef{Name: "number"}, Required: true},
		{Name: "enabled", TypeRef: ir.TypeRef{Name: "boolean"}, Required: true},
	}}
	return schema
}

// TestGenericJSONFieldAdapters pins which fields decode through the lossless
// adapter: every Generic.JSON field and nothing else, with the adapter path
// taken from the naming file's scalar crate. An optional single value reads
// through it by way of an adapter that keeps a present null.
func TestGenericJSONFieldAdapters(t *testing.T) {
	output, err := Generate(jsonFieldsSchema(), Options{SchemaName: "json-fields"})
	if err != nil {
		t.Fatal(err)
	}
	if !output.UsesScalarLib {
		t.Fatal("a crate with a Generic.JSON field depends on the scalar crate for its adapter")
	}
	for _, typ := range output.Types {
		for _, field := range typ.Fields {
			if got, want := field.PreserveJSON, field.Type == "Generic.JSON"; got != want {
				t.Errorf("%s.%s adapter=%v, want %v", typ.Name, field.Name, got, want)
			}
		}
	}
	outDir := t.TempDir()
	if err := WriteTypes(output, outDir); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(outDir, "src", "types.rs"))
	if err != nil {
		t.Fatal(err)
	}
	if output.JSONFieldAdapter() != "superscalar::scalars::json_scalar::serde::deserialize" {
		t.Fatalf("adapter path = %q", output.JSONFieldAdapter())
	}
	if got := strings.Count(string(data), `#[serde(deserialize_with = "superscalar::scalars::json_scalar::serde::deserialize")]`); got != 7 {
		t.Fatalf("got %d JSON adapter attributes, want 7", got)
	}
	// The optional single value keeps null apart from absent through its own
	// adapter, defined once, over the lossless one.
	if got := strings.Count(string(data), `#[serde(deserialize_with = "deserialize_optional_generic_json")]`); got != 1 {
		t.Fatalf("got %d optional JSON adapter attributes, want 1", got)
	}
	if !strings.Contains(string(data), "fn deserialize_optional_generic_json<'de, D>(deserializer: D) -> Result<Option<serde_json::Value>, D::Error>") ||
		!strings.Contains(string(data), "superscalar::scalars::json_scalar::serde::deserialize(deserializer).map(Some)") {
		t.Fatalf("types.rs does not define the optional JSON adapter:\n%s", data)
	}
	for _, typ := range output.Types {
		for _, field := range typ.Fields {
			if got, want := field.KeepsJSONNull, typ.Name == "JsonFields" && field.Name == "optionalValue"; got != want {
				t.Errorf("%s.%s keeps JSON null = %v, want %v", typ.Name, field.Name, got, want)
			}
		}
	}
}

// TestGenericJSONUnionImportsAndRecursion pins that a union whose member is
// imported from a dependency, and reaches Generic.JSON through a recursive
// type, still reads its buffer through the adapter.
func TestGenericJSONUnionImportsAndRecursion(t *testing.T) {
	dep := jsonFieldsSchema()
	dep.Name = "json-dep"
	dep.Types["Child"].Fields = append(dep.Types["Child"].Fields, &ir.FieldDef{Name: "next", TypeRef: ir.TypeRef{Name: "Child"}})
	root := ir.NewSchema("json-import", ir.SchemaKindGeneral)
	root.Imports = []ir.Import{{Package: "@schemas/json-dep", Types: []string{"Child"}}}
	root.Types["Plain"] = &ir.TypeDef{Name: "Plain", Role: ir.RoleEmbeddedStruct, Fields: []*ir.FieldDef{{Name: "label", TypeRef: ir.TypeRef{Name: "string"}, Required: true}}}
	root.Unions["ImportedUnion"] = &ir.UnionDef{Name: "ImportedUnion", Types: []string{"Child", "Plain"}}
	output, err := Generate(root, Options{SchemaName: root.Name, Dependencies: map[string]*ir.Schema{dep.Name: dep}})
	if err != nil {
		t.Fatal(err)
	}
	if !output.UsesScalarLib || !output.Unions[0].PreserveJSON {
		t.Fatal("a union with an imported member that reaches Generic.JSON must read through the adapter")
	}
	for _, dependency := range output.ExternalCrateDeps {
		if dependency.Name == "serde_json" {
			return
		}
	}
	t.Fatal("an untagged union that reads through the adapter needs a direct serde_json dependency")
}

// TestGeneratedGenericJSONFields builds the crate against the real scalar
// crate and runs Rust tests: Generic.JSON keeps exact number digits and
// objects whose keys look like serde_json's private markers, in every field
// shape and through both union forms, from text and from a Value; the other
// fields and the missing, null and empty cases behave as before, but for an
// optional Generic.JSON value, whose null is a value apart from absent.
func TestGeneratedGenericJSONFields(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compiled generated JSON field contract in -short mode")
	}
	cargo, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not available; skipping compiled generated JSON field contract")
	}
	output, err := Generate(jsonFieldsSchema(), Options{SchemaName: "json-fields"})
	if err != nil {
		t.Fatal(err)
	}
	outDir := t.TempDir()
	outDir, err = filepath.EvalSymlinks(outDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := SetLocalPaths(output, testpaths.Local(t), outDir); err != nil {
		t.Fatal(err)
	}
	if err := WriteTypes(output, outDir); err != nil {
		t.Fatal(err)
	}
	testsDir := filepath.Join(outDir, "tests")
	if err := os.Mkdir(testsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	crate := strings.ReplaceAll(output.CrateName, "-", "_")
	test := `use ` + crate + `::{JsonFields, TaggedJson, UntaggedJson};
use serde_json::{json, Value};

fn evidence() -> Value {
    json!({"nested":[{"$serde_json::private::Number":"1"},{"$serde_json::private::RawValue":"true"},{"$serde_json::private::Number":"literal text","extra":[]}],"n":"12345678901234567890.12345678901234567890123456789".parse::<serde_json::Number>().unwrap()})
}

#[test]
fn generated_fields_preserve_json_and_other_types() {
    let expected = evidence();
    let input = json!({"value":expected,"optionalValue":expected,"values":[expected,null],"optionalValues":[expected],"mapping":{"$serde_json::private::Number":expected},"optionalMapping":{"a":expected},"mapOfArrays":{"a":[expected]},"children":[{"payload":expected}],"email":"test@example.com","count":1.25,"enabled":true});
    for value in [serde_json::from_str::<JsonFields>(&input.to_string()).unwrap(), serde_json::from_value::<JsonFields>(input).unwrap()] {
        assert_eq!(value.value, expected);
        assert_eq!(value.optional_value, Some(expected.clone()));
        assert_eq!(value.values, vec![expected.clone(),Value::Null]);
        assert_eq!(value.optional_values, Some(vec![expected.clone()]));
        assert_eq!(value.mapping["$serde_json::private::Number"], expected);
        assert_eq!(value.optional_mapping.as_ref().unwrap()["a"], Some(expected.clone()));
        assert_eq!(value.map_of_arrays["a"], vec![expected.clone()]);
        assert_eq!(value.children[0].payload, expected);
        assert_eq!(value.email, "test@example.com");
        assert_eq!(value.count, 1.25);
        assert!(value.enabled);
        let round_trip: JsonFields = serde_json::from_value(serde_json::to_value(&value).unwrap()).unwrap();
        assert_eq!(round_trip, value);
    }
}

#[test]
fn generated_union_buffering_keeps_json_literals_and_precision() {
    let expected = evidence();
    let tagged = json!({"kind":"json","payload":expected});
    for value in [serde_json::from_str::<TaggedJson>(&tagged.to_string()).unwrap(), serde_json::from_value::<TaggedJson>(tagged).unwrap()] {
        let TaggedJson::Child(child) = value else { panic!("wrong variant") };
        assert_eq!(child.payload, expected);
    }
    let untagged = json!({"payload":expected});
    for value in [serde_json::from_str::<UntaggedJson>(&untagged.to_string()).unwrap(), serde_json::from_value::<UntaggedJson>(untagged).unwrap()] {
        let UntaggedJson::Child(child) = value else { panic!("wrong variant") };
        assert_eq!(child.payload, expected);
    }
    assert!(serde_json::from_str::<TaggedJson>(r#"{"kind":"other","payload":null}"#).is_err());
    assert!(serde_json::from_str::<UntaggedJson>(r#"{"unrelated":true}"#).is_err());
}

#[test]
fn generated_missing_null_empty_and_non_json_semantics() {
    let input = json!({"value":null,"values":[],"mapping":{},"mapOfArrays":{},"children":[],"email":"test@example.com","count":0.0,"enabled":false});
    let value: JsonFields = serde_json::from_value(input.clone()).unwrap();
    assert!(value.value.is_null());
    assert!(value.optional_value.is_none() && value.optional_values.is_none() && value.optional_mapping.is_none());
    assert!(value.values.is_empty() && value.mapping.is_empty() && value.map_of_arrays.is_empty());
    // An optional list or map that is null is absent.
    for optional in ["optionalValues","optionalMapping"] {
        let mut changed = input.clone(); changed[optional] = Value::Null;
        assert_eq!(serde_json::from_value::<JsonFields>(changed).unwrap(), value);
    }
    // An optional Generic.JSON value takes null as a value, apart from
    // absent: it decodes to Some(Value::Null) and is written back as null.
    let mut nulled = input.clone(); nulled["optionalValue"] = Value::Null;
    for decoded in [serde_json::from_value::<JsonFields>(nulled.clone()).unwrap(), serde_json::from_str::<JsonFields>(&nulled.to_string()).unwrap()] {
        assert_eq!(decoded.optional_value, Some(Value::Null));
        assert_eq!(serde_json::to_value(&decoded).unwrap().get("optionalValue"), Some(&Value::Null));
    }
    assert!(serde_json::to_value(&value).unwrap().get("optionalValue").is_none());
    for (optional, empty) in [("optionalValue",json!({})),("optionalValues",json!([])),("optionalMapping",json!({}))] {
        let mut changed = input.clone(); changed[optional] = empty.clone();
        let decoded: JsonFields = serde_json::from_value(changed).unwrap();
        assert_eq!(serde_json::to_value(decoded).unwrap()[optional], empty);
    }
    for required in ["value","values","mapping","mapOfArrays","children","email","count","enabled"] {
        let mut missing = input.clone(); missing.as_object_mut().unwrap().remove(required);
        assert!(serde_json::from_value::<JsonFields>(missing).is_err(), "missing {required}");
    }
    for (field, wrong) in [("values",Value::Null),("mapping",Value::Null),("mapOfArrays",json!([])),("optionalValues",json!({})),("optionalMapping",json!([])),("email",json!(1)),("count",json!("0")),("enabled",json!(0)),("unknown",json!(true))] {
        let mut changed = input.clone(); changed[field] = wrong;
        assert!(serde_json::from_value::<JsonFields>(changed).is_err(), "bad {field}");
    }
}
`
	if err := os.WriteFile(filepath.Join(testsDir, "json_fields.rs"), []byte(test), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(cargo, "test", "--quiet")
	cmd.Dir = outDir
	cmd.Env = append(os.Environ(), "CARGO_TARGET_DIR="+filepath.Join(outDir, "target"))
	if data, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("generated Rust tests: %v\n%s", err, data)
	}
}

// optionalJSONNullSchema is jsonFieldsSchema with the types
// rust.optional_json_null bears on: Doc, whose one field is an optional
// Generic.JSON; and Step, which holds an optional Generic.JSON beside a
// variant field (D149) whose union reaches Generic.JSON through Blob, a
// member with an optional Generic.JSON of its own.
func optionalJSONNullSchema() *ir.Schema {
	schema := jsonFieldsSchema()
	schema.Name = "json-null"
	schema.Types["Doc"] = &ir.TypeDef{Name: "Doc", Role: ir.RoleEmbeddedStruct, Fields: []*ir.FieldDef{
		{Name: "body", TypeRef: ir.TypeRef{Name: "Generic.JSON"}},
	}}
	schema.Types["Blob"] = &ir.TypeDef{Name: "Blob", Role: ir.RoleEmbeddedStruct, Fields: []*ir.FieldDef{
		{Name: "payload", TypeRef: ir.TypeRef{Name: "Generic.JSON"}, Required: true},
		{Name: "meta", TypeRef: ir.TypeRef{Name: "Generic.JSON"}},
	}}
	schema.Types["Note"] = &ir.TypeDef{Name: "Note", Role: ir.RoleEmbeddedStruct, Fields: []*ir.FieldDef{
		{Name: "text", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
	}}
	schema.Unions["Detail"] = &ir.UnionDef{
		Name: "Detail", Types: []string{"Blob", "Note"},
		By: "kind", Arms: map[string]string{"blob": "Blob", "note": "Note"},
	}
	schema.Types["Step"] = &ir.TypeDef{Name: "Step", Role: ir.RoleEmbeddedStruct, Fields: []*ir.FieldDef{
		{Name: "kind", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
		{Name: "detail", TypeRef: ir.TypeRef{Name: "Detail"}},
		{Name: "extra", TypeRef: ir.TypeRef{Name: "Generic.JSON"}},
	}}
	return schema
}

// fieldWithAttributes is the first field types.rs declares as decl, with
// the attribute lines above it.
func fieldWithAttributes(t *testing.T, types, decl string) string {
	t.Helper()
	lines := strings.Split(types, "\n")
	for i, line := range lines {
		if line != decl {
			continue
		}
		first := i
		for first > 0 && strings.HasPrefix(lines[first-1], "    #[") {
			first--
		}
		return strings.Join(lines[first:i+1], "\n")
	}
	t.Fatalf("types.rs does not declare %q", decl)
	return ""
}

// TestOptionalJSONNullKey pins what rust.optional_json_null changes in the
// types crate. "value" written out is the core's crate, byte for byte.
// "absent" changes src/types.rs alone, and there only this: each optional
// single Generic.JSON field, and a variant field's wire field, names the
// scalar crate's lossless adapter where it named the optional adapter, and
// the optional adapter is not defined. A required value, a list and a map
// keep their attributes.
func TestOptionalJSONNullKey(t *testing.T) {
	const (
		lossless = `    #[serde(deserialize_with = "superscalar::scalars::json_scalar::serde::deserialize")]`
		optional = `    #[serde(deserialize_with = "deserialize_optional_generic_json")]`
	)
	write := func(n naming.Naming) (*ModuleOutput, map[string]string) {
		t.Helper()
		output, err := Generate(optionalJSONNullSchema(), Options{SchemaName: "json-null", Naming: n})
		if err != nil {
			t.Fatal(err)
		}
		outDir := t.TempDir()
		if err := WriteTypes(output, outDir); err != nil {
			t.Fatal(err)
		}
		files := map[string]string{}
		err = filepath.WalkDir(outDir, func(path string, entry os.DirEntry, err error) error {
			if err != nil || entry.IsDir() {
				return err
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(outDir, path)
			files[filepath.ToSlash(rel)] = string(data)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		return output, files
	}
	coreOutput, core := write(naming.Naming{})
	_, value := write(naming.Naming{Rust: naming.RustConfig{OptionalJSONNull: naming.RustOptionalJSONNullValue}})
	absentOutput, absent := write(naming.Naming{Rust: naming.RustConfig{OptionalJSONNull: naming.RustOptionalJSONNullAbsent}})

	for _, name := range []string{"src/types.rs", "src/unions.rs", "src/validators.rs"} {
		if core[name] == "" {
			t.Fatalf("the crate has no %s", name)
		}
	}
	if len(value) != len(core) || len(absent) != len(core) {
		t.Fatalf("the crate has %d files under the core, %d under \"value\" and %d under \"absent\"", len(core), len(value), len(absent))
	}
	for name, want := range core {
		if value[name] != want {
			t.Errorf("%s differs under optional_json_null = \"value\", the default written out", name)
		}
		if name != "src/types.rs" && absent[name] != want {
			t.Errorf("%s differs under optional_json_null = \"absent\", which changes src/types.rs alone", name)
		}
	}

	// The core's crate: the fields that keep null, and the adapter they
	// name, defined once. The fields are JsonFields.optionalValue, Doc.body,
	// Blob.meta, Step.extra in Step and in StepWire, and StepWire.detail.
	const keepers = 6
	coreTypes, absentTypes := core["src/types.rs"], absent["src/types.rs"]
	if got := strings.Count(coreTypes, optional+"\n"); got != keepers {
		t.Fatalf("the core's types.rs has %d optional JSON adapter attributes, want %d:\n%s", got, keepers, coreTypes)
	}
	const (
		helperStart = "\n/// Reads a present optional Generic.JSON field through the lossless adapter.\n"
		helperEnd   = "(deserializer).map(Some)\n}\n"
	)
	start, end := strings.Index(coreTypes, helperStart), strings.Index(coreTypes, helperEnd)
	if start < 0 || end < start || !coreOutput.HasOptionalJSONFields {
		t.Fatalf("the core's types.rs does not define the optional JSON adapter:\n%s", coreTypes)
	}
	end += len(helperEnd)
	if got := strings.Count(coreTypes[start:end], "fn deserialize_optional_generic_json<"); got != 1 {
		t.Fatalf("the optional JSON adapter's definition was not found whole:\n%s", coreTypes[start:end])
	}

	// "absent": no field keeps null, and nothing names the optional
	// adapter, its definition included.
	if absentOutput.HasOptionalJSONFields {
		t.Error("HasOptionalJSONFields is true under \"absent\"")
	}
	for _, typ := range absentOutput.Types {
		for _, field := range append(append([]FieldInfo{}, typ.Fields...), typ.WireFields...) {
			if field.KeepsJSONNull {
				t.Errorf("%s.%s keeps JSON null under \"absent\"", typ.Name, field.Name)
			}
		}
	}
	if strings.Contains(absentTypes, "deserialize_optional_generic_json") {
		t.Errorf("types.rs names the optional JSON adapter under \"absent\":\n%s", absentTypes)
	}
	if got, want := strings.Count(absentTypes, lossless+"\n"), strings.Count(coreTypes, lossless+"\n")+keepers; got != want {
		t.Errorf("types.rs has %d lossless adapter attributes under \"absent\", want the core's and %d more, %d", got, keepers, want)
	}
	// The whole file is the core's but for those attributes and the
	// adapter's definition.
	want := strings.ReplaceAll(coreTypes[:start]+coreTypes[end:], optional+"\n", lossless+"\n")
	if absentTypes != want {
		t.Errorf("types.rs under \"absent\" is not the core's with the optional adapter replaced and its definition left out.\n--- got ---\n%s\n--- want ---\n%s", absentTypes, want)
	}

	// The attributes of each field the key bears on, under each value.
	const skipNone = `    #[serde(default, skip_serializing_if = "Option::is_none")]`
	for _, tc := range []struct{ decl, serde string }{
		{"    pub optional_value: Option<GenericJSON>,", `    #[serde(default, rename = "optionalValue", skip_serializing_if = "Option::is_none")]`},
		{"    pub body: Option<GenericJSON>,", skipNone},
		{"    pub meta: Option<GenericJSON>,", skipNone},
		{"    pub extra: Option<GenericJSON>,", skipNone},
		// The variant field as StepWire holds it; Step holds a Detail.
		{"    pub detail: Option<serde_json::Value>,", skipNone},
	} {
		if got, want := fieldWithAttributes(t, coreTypes, tc.decl), tc.serde+"\n"+optional+"\n"+tc.decl; got != want {
			t.Errorf("the core's field:\n%s\nwant:\n%s", got, want)
		}
		if got, want := fieldWithAttributes(t, absentTypes, tc.decl), tc.serde+"\n"+lossless+"\n"+tc.decl; got != want {
			t.Errorf("the field under \"absent\":\n%s\nwant:\n%s", got, want)
		}
	}
	if got, want := fieldWithAttributes(t, absentTypes, "    pub detail: Option<Detail>,"), skipNone+"\n    pub detail: Option<Detail>,"; got != want {
		t.Errorf("Step's variant field under \"absent\":\n%s\nwant:\n%s", got, want)
	}

	// Every other shape of Generic.JSON reads through the lossless adapter
	// under both values, with the attributes it had.
	for _, decl := range []string{
		"    pub value: GenericJSON,",
		"    pub payload: GenericJSON,",
		"    pub values: Vec<GenericJSON>,",
		"    pub optional_values: Option<Vec<GenericJSON>>,",
		"    pub mapping: HashMap<String, GenericJSON>,",
		"    pub optional_mapping: Option<HashMap<String, Option<GenericJSON>>>,",
		"    pub map_of_arrays: HashMap<String, Vec<GenericJSON>>,",
	} {
		got, want := fieldWithAttributes(t, absentTypes, decl), fieldWithAttributes(t, coreTypes, decl)
		if got != want || !strings.Contains(got, lossless+"\n") {
			t.Errorf("the field under \"absent\":\n%s\nthe core's:\n%s\nwant them equal, on the lossless adapter", got, want)
		}
	}

	// The adapter is the one of the naming file's scalar crate.
	renamed := naming.Naming{ScalarRustCrate: "acme-scalars", Rust: naming.RustConfig{OptionalJSONNull: naming.RustOptionalJSONNullAbsent}}
	_, files := write(renamed)
	wantField := skipNone + "\n" +
		"    #[serde(deserialize_with = \"acme_scalars::scalars::json_scalar::serde::deserialize\")]\n" +
		"    pub body: Option<GenericJSON>,"
	if got := fieldWithAttributes(t, files["src/types.rs"], "    pub body: Option<GenericJSON>,"); got != wantField {
		t.Errorf("the field under \"absent\" with scalar_rust_crate = \"acme-scalars\":\n%s\nwant:\n%s", got, wantField)
	}
}

// optionalJSONNullRustTest is the Rust test of each crate
// TestGeneratedOptionalJSONNull builds. NULL_READS is what a null optional
// Generic.JSON reads as there, and NULL_DOC, NULL_STEP and NULL_MEMBER are
// what a document that held one is written back as.
const optionalJSONNullRustTest = `use TYPES_CRATE::{validators, Detail, Doc, JsonFields, Step};
use serde::{de::DeserializeOwned, Serialize};
use serde_json::{json, Value};
use superschematic_schema_runtime::UnknownFields;

/// What a null optional Generic.JSON reads as in this crate.
fn null_reads() -> Option<Value> {
    NULL_READS
}

/// Decodes text, from the text and from its Value alike, and returns what
/// it reads as and what that is written back as.
fn round_trip<T: DeserializeOwned + Serialize + PartialEq + std::fmt::Debug>(text: &str) -> (T, Value) {
    let read: T = serde_json::from_str(text).unwrap();
    let from_value: T = serde_json::from_value(serde_json::from_str(text).unwrap()).unwrap();
    assert_eq!(read, from_value, "{text}");
    let written = serde_json::to_value(&read).unwrap();
    // What is written reads as the same value.
    assert_eq!(serde_json::from_value::<T>(written.clone()).unwrap(), read, "{text}");
    (read, written)
}

#[test]
fn a_document_round_trips() {
    let (doc, written) = round_trip::<Doc>("{}");
    assert_eq!(doc.body, None);
    assert_eq!(written, json!({}));

    let (doc, written) = round_trip::<Doc>(r#"{"body":null}"#);
    assert_eq!(doc.body, null_reads());
    assert_eq!(written, NULL_DOC);

    let (doc, written) = round_trip::<Doc>(r#"{"body":{"a":1}}"#);
    assert_eq!(doc.body, Some(json!({"a":1})));
    assert_eq!(written, json!({"body":{"a":1}}));

    let (doc, written) = round_trip::<Doc>(r#"{"body":0}"#);
    assert_eq!(doc.body, Some(json!(0)));
    assert_eq!(written, json!({"body":0}));
}

// The key is about what a struct reads. A null set in code is written
// under either value.
#[test]
fn a_null_set_in_code_is_written() {
    let doc = Doc { body: Some(Value::Null) };
    assert_eq!(serde_json::to_value(&doc).unwrap(), json!({"body":null}));
    assert!(doc.validate().is_empty());
}

#[test]
fn a_variant_field_and_its_member_follow() {
    // A null variant field holds no member under either value.
    let (step, written) = round_trip::<Step>(r#"{"kind":"blob","detail":null,"extra":null}"#);
    assert_eq!(step.detail, None);
    assert_eq!(step.extra, null_reads());
    assert_eq!(written, NULL_STEP);

    // The member the sibling names reads its own field as any struct does.
    let (step, written) = round_trip::<Step>(r#"{"kind":"blob","detail":{"payload":{"n":1},"meta":null}}"#);
    let Some(Detail::Blob(blob)) = &step.detail else { panic!("{step:?}") };
    assert_eq!(blob.payload, json!({"n":1}));
    assert_eq!(blob.meta, null_reads());
    assert_eq!(written, NULL_MEMBER);

    let (step, written) = round_trip::<Step>(r#"{"kind":"note","detail":{"text":"t"},"extra":[1]}"#);
    assert!(matches!(step.detail, Some(Detail::Note(_))), "{step:?}");
    assert_eq!(step.extra, Some(json!([1])));
    assert_eq!(written, json!({"kind":"note","detail":{"text":"t"},"extra":[1]}));
}

// The validators of the JSON form pass a null and an absent one alike,
// prepare returns the JSON it was given, and parse decodes it as the struct
// reads it.
#[test]
fn the_validators_pass_null_and_parse_reads_it_as_the_struct_does() {
    for value in [json!({}), json!({"body":null}), json!({"body":0})] {
        assert!(validators::validate_doc(&value).is_empty(), "{value}");
    }
    let prepared = validators::prepare_doc(json!({"body":null}), UnknownFields::Refuse).unwrap();
    assert_eq!(prepared, json!({"body":null}));
    let doc = validators::parse_doc(json!({"body":null}), UnknownFields::Refuse).unwrap();
    assert_eq!(doc.body, null_reads());
    let doc = validators::parse_doc(json!({}), UnknownFields::Refuse).unwrap();
    assert_eq!(doc.body, None);
    let step = validators::parse_step(json!({"kind":"blob","detail":{"payload":1,"meta":null},"extra":null}), UnknownFields::Refuse).unwrap();
    assert_eq!(step.extra, null_reads());
    let Some(Detail::Blob(blob)) = &step.detail else { panic!("{step:?}") };
    assert_eq!(blob.meta, null_reads());
}

// A required value, a list and a map read null as they do under the core.
#[test]
fn the_other_shapes_read_null_as_before() {
    let input = json!({"value":null,"optionalValues":null,"optionalMapping":null,"values":[null,1],"mapping":{},"mapOfArrays":{},"children":[],"email":"test@example.com","count":0.0,"enabled":false});
    let fields: JsonFields = serde_json::from_value(input).unwrap();
    assert!(fields.value.is_null());
    assert_eq!(fields.optional_value, None);
    assert_eq!(fields.values, vec![Value::Null, json!(1)]);
    assert!(fields.optional_values.is_none() && fields.optional_mapping.is_none());
    let written = serde_json::to_value(&fields).unwrap();
    assert_eq!(written["value"], Value::Null);
    assert_eq!(written["values"], json!([null, 1]));
    for absent in ["optionalValue", "optionalValues", "optionalMapping"] {
        assert!(written.get(absent).is_none(), "{absent}");
    }
}
`

// TestGeneratedOptionalJSONNull builds the crate under each value of
// rust.optional_json_null, with validate() on, against the real scalar
// crate, and runs optionalJSONNullRustTest in it. Under "value" a null
// optional Generic.JSON is Some(Value::Null) and is written back as null;
// under "absent" it is None and its key is left out, so {"body":null}
// round-trips as {}. An absent key and a value that is not null read and
// write the same under both, as a variant field, a required value, a list
// and a map do. Each crate passes clippy with warnings denied: under
// "absent" nothing is left that only the optional adapter used.
func TestGeneratedOptionalJSONNull(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compiled optional JSON null contract in -short mode")
	}
	cargo, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not available; skipping compiled optional JSON null contract")
	}
	root := testpaths.TempDir(t)
	for _, tc := range []struct{ value, nullReads, nullDoc, nullStep, nullMember string }{
		{
			value:      naming.RustOptionalJSONNullValue,
			nullReads:  `Some(Value::Null)`,
			nullDoc:    `json!({"body":null})`,
			nullStep:   `json!({"kind":"blob","extra":null})`,
			nullMember: `json!({"kind":"blob","detail":{"payload":{"n":1},"meta":null}})`,
		},
		{
			value:      naming.RustOptionalJSONNullAbsent,
			nullReads:  `None`,
			nullDoc:    `json!({})`,
			nullStep:   `json!({"kind":"blob"})`,
			nullMember: `json!({"kind":"blob","detail":{"payload":{"n":1}}})`,
		},
	} {
		output, err := Generate(optionalJSONNullSchema(), Options{
			SchemaName: "json-null",
			Naming:     naming.Naming{Rust: naming.RustConfig{ValidateMethods: naming.RustOn, OptionalJSONNull: tc.value}},
		})
		if err != nil {
			t.Fatal(err)
		}
		outDir := filepath.Join(root, tc.value)
		if err := SetLocalPaths(output, testpaths.Local(t), outDir); err != nil {
			t.Fatal(err)
		}
		if err := WriteTypes(output, outDir); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(filepath.Join(outDir, "tests"), 0o755); err != nil {
			t.Fatal(err)
		}
		test := strings.NewReplacer(
			"TYPES_CRATE", strings.ReplaceAll(output.CrateName, "-", "_"),
			"NULL_READS", tc.nullReads,
			"NULL_DOC", tc.nullDoc,
			"NULL_STEP", tc.nullStep,
			"NULL_MEMBER", tc.nullMember,
		).Replace(optionalJSONNullRustTest)
		if err := os.WriteFile(filepath.Join(outDir, "tests", "optional_json_null.rs"), []byte(test), 0o644); err != nil {
			t.Fatal(err)
		}
		for _, args := range [][]string{{"clippy", "--quiet", "--all-targets", "--", "-D", "warnings"}, {"test", "--quiet"}} {
			cmd := exec.Command(cargo, args...)
			cmd.Dir = outDir
			cmd.Env = append(os.Environ(), "CARGO_TARGET_DIR="+filepath.Join(root, "target"))
			if combined, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("cargo %s under optional_json_null = %q failed: %v\n%s", args[0], tc.value, err, combined)
			}
		}
	}
}
