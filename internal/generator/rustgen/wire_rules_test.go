package rustgen

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader"
	ir "github.com/parable-work/superschematic/ir"
)

// wireRulesOutput is fixture-wire-rules' crate, with validate() methods.
func wireRulesOutput(t *testing.T) *ModuleOutput {
	t.Helper()
	schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-wire-rules"))
	if err != nil {
		t.Fatal(err)
	}
	output, err := Generate(schema, Options{
		SchemaName: "fixture-wire-rules",
		Naming:     rustTable(naming.RustOff, naming.RustOn),
		Clock:      codegen.FixedClock(time.Unix(0, 0).UTC()),
	})
	if err != nil {
		t.Fatal(err)
	}
	return output
}

// TestWireRulesRenderInRust pins the serde field of each rule and shape of
// fixture-wire-rules' Manifest:
//
//   - @writeNull: the Option has no skip_serializing_if, so None is null.
//   - @omitEmpty: skip_serializing_if with the type's is_empty, beside the
//     serde default that reads the absent key as empty.
//   - @orderedKeys: a BTreeMap, also as the type of its default function,
//     and a map of Generic.JSON decodes through the function that orders
//     what the lossless adapter read.
//
// An optional field with no rule keeps skip_serializing_if.
func TestWireRulesRenderInRust(t *testing.T) {
	types := writtenCrate(t, wireRulesOutput(t))["types.rs"]
	for _, want := range []string{
		"use serde::{Deserialize, Serialize};\nuse std::collections::BTreeMap;\nuse std::collections::HashMap;\n",
		// @writeNull optional fields are always serialized (no Option::is_none skip).
		"    pub note: Option<String>,\n",
		"    pub weight: Option<f64>,\n",
		"    pub tags: Option<Vec<String>>,\n",
		"    pub entry: Option<ManifestEntry>,\n",
		"    pub codes: Option<BTreeMap<String, Option<GenericInt64>>>,\n",
		"        state.serialize_field(\"note\", &self.note)?;\n",
		"        state.serialize_field(\"weight\", &self.weight)?;\n",
		"        state.serialize_field(\"tags\", &self.tags)?;\n",
		"        state.serialize_field(\"entry\", &self.entry)?;\n",
		"        state.serialize_field(\"codes\", &self.codes)?;\n",
		// @omitEmpty required lists/maps skip serialization when empty and default on deserialize.
		"    pub entries: Vec<ManifestEntry>,\n",
		"    pub names: Vec<String>,\n",
		"    pub extensions: BTreeMap<String, GenericJSON>,\n",
		"        if !self.entries.is_empty() {\n            state.serialize_field(\"entries\", &self.entries)?;\n        }\n",
		"        if !self.names.is_empty() {\n            state.serialize_field(\"names\", &self.names)?;\n        }\n",
		"        if !self.extensions.is_empty() {\n            state.serialize_field(\"extensions\", &self.extensions)?;\n        }\n",
		"unwrap_or_else(default_manifest_entries);\n",
		"unwrap_or_else(default_manifest_names);\n",
		"unwrap_or_else(default_manifest_extensions);\n",
		"    pub digests: BTreeMap<String, String>,\n",
		"    pub payloads: BTreeMap<String, GenericJSON>,\n",
		"unwrap_or_else(default_manifest_payloads);\n",
		"deserialize_ordered_generic_json(deserializer)\n",
		// Optional field without @writeNull skips when None.
		"    pub entries_by_name: Option<BTreeMap<String, Option<ManifestEntry>>>,\n",
		"        if let Some(ref value) = self.entries_by_name {\n            state.serialize_field(\"entriesByName\", value)?;\n        }\n",
		"fn default_manifest_extensions() -> BTreeMap<String, GenericJSON> {\n    BTreeMap::new()\n}\n",
		"trait OrderedJsonMap: Sized {\n",
		"    superscalar::scalars::json_scalar::serde::deserialize::<D, T::Unordered>(deserializer).map(T::from_unordered)\n",
		// The input type's list and map, and its optional text with no rule.
		"    pub labels: BTreeMap<String, String>,\n",
		"        if !self.labels.is_empty() {\n            state.serialize_field(\"labels\", &self.labels)?;\n        }\n",
		"unwrap_or_else(default_dispatch_input_labels);\n",
		"        if let Some(ref value) = self.note {\n            state.serialize_field(\"note\", value)?;\n        }\n",
		// A map with no rule stays a HashMap.
		"    pub by_dock: HashMap<String, Manifest>,\n",
		"        state.serialize_field(\"byDock\", &self.by_dock)?;\n",
	} {
		if !strings.Contains(types, want) {
			t.Errorf("src/types.rs misses:\n%s\ngot:\n%s", want, types)
		}
	}
}

// TestWireRulesNameOnlyTheMapsTheyUse: a crate whose maps are all
// @orderedKeys, none of Generic.JSON, imports BTreeMap and no HashMap, and
// has no function that orders a Generic.JSON map. The function reads a
// HashMap first, so a crate with an ordered Generic.JSON map imports both.
func TestWireRulesNameOnlyTheMapsTheyUse(t *testing.T) {
	empty := "{}"
	generate := func(valueType string) string {
		schema := ir.NewSchema("ordered-maps", ir.SchemaKindGeneral)
		schema.Scalars["Generic.JSON"] = &ir.ScalarDef{Name: "Generic.JSON", LanguagePrimitive: ir.LanguageString, Primitive: "String"}
		schema.Types["Ledger"] = &ir.TypeDef{Name: "Ledger", Role: ir.RoleEmbeddedStruct, Fields: []*ir.FieldDef{
			{Name: "totals", TypeRef: ir.TypeRef{Name: valueType, IsMap: true}, Required: true, Default: &empty, OmitEmpty: true, OrderedKeys: true},
			{Name: "notes", TypeRef: ir.TypeRef{Name: valueType, IsMap: true}, OrderedKeys: true},
		}}
		output, err := Generate(schema, Options{SchemaName: "ordered-maps", Clock: codegen.FixedClock(time.Unix(0, 0).UTC())})
		if err != nil {
			t.Fatal(err)
		}
		return writtenCrate(t, output)["types.rs"]
	}
	text := generate("string")
	if !strings.Contains(text, "use std::collections::BTreeMap;\n") || strings.Contains(text, "HashMap") || strings.Contains(text, "OrderedJsonMap") {
		t.Errorf("a crate of ordered text maps names more than a BTreeMap:\n%s", text)
	}
	for _, want := range []string{
		"    pub totals: BTreeMap<String, String>,\n",
		"        if !self.totals.is_empty() {\n            state.serialize_field(\"totals\", &self.totals)?;\n        }\n",
		"unwrap_or_else(default_ledger_totals);\n",
	} {
		if !strings.Contains(text, want) {
			t.Errorf("totals is not an ordered map left out when empty (missing %q):\n%s", want, text)
		}
	}
	json := generate("Generic.JSON")
	for _, want := range []string{"use std::collections::BTreeMap;\nuse std::collections::HashMap;\n", "trait OrderedJsonMap: Sized {\n", "    type Unordered = HashMap<String, V>;\n"} {
		if !strings.Contains(json, want) {
			t.Errorf("a crate with an ordered Generic.JSON map misses %q:\n%s", want, json)
		}
	}
}

// TestGeneratedWireRulesWriteTheBytes builds fixture-wire-rules' crate and
// holds what serde writes to the rules: a @writeNull field with no value is
// null, an empty @omitEmpty list or map is left out and reads back as
// empty, and a map is written in key order, the Generic.JSON maps among
// them. The validating parse reads each document to the same value. A
// Manifest a Shipment holds, in a map too, is written the same way, the
// validating parse reads the Shipment back though its manifests lack their
// empty lists, and validate() walks an ordered map down to its entries.
func TestGeneratedWireRulesWriteTheBytes(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping cargo test in -short mode")
	}
	cargoPath, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not available; skipping the compiled wire rule check")
	}
	output := wireRulesOutput(t)
	crate := strings.ReplaceAll(output.CrateName, "-", "_")
	targetDir := os.Getenv("CARGO_TARGET_DIR")
	if targetDir == "" {
		targetDir = t.TempDir()
	}
	cargoTestGeneratedCrate(t, cargoPath, output, targetDir, "wire_rules", strings.ReplaceAll(wireRulesCrateTest, "TYPES_CRATE", crate))
}

// wireRulesCrateTest runs in the generated crate.
const wireRulesCrateTest = `use std::collections::{BTreeMap, HashMap};

use superschematic_schema_runtime::UnknownFields::Allow;
use TYPES_CRATE::validators::{parse_manifest, parse_shipment, validate_manifest};
use TYPES_CRATE::{DispatchInput, Manifest, ManifestEntry, Shipment};

const DIGESTS: &str = r#""digests":{"e":"5","b":"2","d":"4","a":"1","c":"3"}"#;
const SORTED: &str = r#""digests":{"a":"1","b":"2","c":"3","d":"4","e":"5"}"#;

/// Each vector's name, the document read and the bytes written.
fn vectors() -> Vec<(&'static str, String, String)> {
    let nulls = format!(r#"{{"label":"a","note":null,"weight":null,"sealed":null,"state":null,"tags":null,"entry":null,"count":null,{SORTED},"payloads":{{}},"codes":null}}"#);
    vec![
        ("absent", format!(r#"{{"label":"a",{DIGESTS}}}"#), nulls.clone()),
        (
            "null",
            format!(r#"{{"label":"a","note":null,"weight":null,"sealed":null,"state":null,"tags":null,"entry":null,"count":null,{DIGESTS},"entriesByName":null,"codes":null}}"#),
            nulls,
        ),
        (
            "empty",
            r#"{"label":"a","note":"","weight":0.5,"sealed":false,"tags":[],"count":0,"entries":[],"names":[],"extensions":{},"digests":{},"payloads":{},"codes":{}}"#.to_string(),
            r#"{"label":"a","note":"","weight":0.5,"sealed":false,"state":null,"tags":[],"entry":null,"count":0,"digests":{},"payloads":{},"codes":{}}"#.to_string(),
        ),
        (
            "set",
            format!(r#"{{"label":"a","note":"n","weight":1.5,"sealed":true,"state":"sealed","tags":["x"],"entry":{{"name":"e"}},"count":3,"entries":[{{"name":"e1"}}],"names":["n1"],"extensions":{{"z":{{"k":1}},"m":"v","a":[true]}},{DIGESTS},"payloads":{{"y":"p","d":4,"b":2}},"entriesByName":{{"z":{{"name":"z"}},"c":{{"name":"c"}},"a":{{"name":"a"}}}},"codes":{{"q":2,"b":1}}}}"#),
            format!(r#"{{"label":"a","note":"n","weight":1.5,"sealed":true,"state":"sealed","tags":["x"],"entry":{{"name":"e"}},"count":3,"entries":[{{"name":"e1"}}],"names":["n1"],"extensions":{{"a":[true],"m":"v","z":{{"k":1}}}},{SORTED},"payloads":{{"b":2,"d":4,"y":"p"}},"entriesByName":{{"a":{{"name":"a"}},"c":{{"name":"c"}},"z":{{"name":"z"}}}},"codes":{{"b":1,"q":2}}}}"#),
        ),
    ]
}

#[test]
fn the_rules_decide_the_bytes() {
    for (name, payload, written) in vectors() {
        let value: Manifest = serde_json::from_str(&payload).unwrap_or_else(|error| panic!("{name}: {error}"));
        assert!(value.validate().is_empty(), "{name}: {:?}", value.validate());
        assert_eq!(serde_json::to_string(&value).unwrap(), written, "{name}");
        // The validating parse reads the document to the same value.
        let parsed = parse_manifest(serde_json::from_str(&payload).unwrap(), Allow).unwrap_or_else(|error| panic!("{name}: {error}"));
        assert_eq!(parsed, value, "{name}");
        // What is written reads back to the same value.
        let again: Manifest = serde_json::from_str(&written).unwrap();
        assert_eq!(again, value, "{name}");
    }
}

#[test]
fn an_absent_omit_empty_field_reads_as_empty() {
    let value: Manifest = serde_json::from_str(r#"{"label":"a","digests":{}}"#).unwrap();
    assert!(value.entries.is_empty() && value.names.is_empty() && value.extensions.is_empty());
    assert_eq!(value.tags, None);
    assert_eq!(value.codes, None);
}

#[test]
fn a_held_manifest_is_written_by_its_own_rules() {
    let bare = r#"{"label":"m","note":null,"weight":null,"sealed":null,"state":null,"tags":null,"entry":null,"count":null,"digests":{},"payloads":{},"codes":null}"#;
    let manifest: Manifest = serde_json::from_str(r#"{"label":"m","digests":{}}"#).unwrap();
    let shipment = Shipment {
        manifest: manifest.clone(),
        previous: Some(manifest.clone()),
        history: vec![manifest.clone()],
        by_dock: HashMap::from([("d".to_string(), manifest)]),
    };
    let written = serde_json::to_string(&shipment).unwrap();
    assert_eq!(written, format!(r#"{{"manifest":{bare},"previous":{bare},"history":[{bare}],"byDock":{{"d":{bare}}}}}"#));
    // The validating parse reads what was written, where each manifest
    // lacks its empty lists and map: the validator of a nested value does
    // not ask for a key an @omitEmpty field may leave out.
    let parsed = parse_shipment(serde_json::from_str(&written).unwrap(), Allow).unwrap_or_else(|error| panic!("{error}"));
    assert_eq!(parsed, shipment);
    assert!(validate_manifest(&serde_json::from_str(bare).unwrap()).is_empty());
    // A list that is there is still checked.
    let errors = validate_manifest(&serde_json::json!({"label": "m", "digests": {}, "names": [1]}));
    assert!(!errors.is_empty());
}

#[test]
fn validate_walks_an_ordered_map() {
    let mut manifest: Manifest = serde_json::from_str(r#"{"label":"m","digests":{}}"#).unwrap();
    manifest.entries_by_name = Some(BTreeMap::from([
        ("ok".to_string(), Some(ManifestEntry { name: "n".to_string() })),
        ("bad".to_string(), Some(ManifestEntry { name: String::new() })),
        ("none".to_string(), None),
    ]));
    let errors = manifest.validate();
    let paths: Vec<&String> = errors.iter().map(|(path, _)| path).collect();
    assert_eq!(paths, ["entriesByName.bad.name"], "{errors:?}");
}

#[test]
fn an_input_type_leaves_its_empty_list_and_map_out() {
    let mut input: DispatchInput = serde_json::from_str(r#"{"dock":"d"}"#).unwrap();
    assert!(input.names.is_empty() && input.labels.is_empty());
    assert_eq!(serde_json::to_string(&input).unwrap(), r#"{"dock":"d"}"#);
    input.names = vec!["n".to_string()];
    input.labels = BTreeMap::from([("z".to_string(), "1".to_string()), ("a".to_string(), "2".to_string())]);
    assert_eq!(serde_json::to_string(&input).unwrap(), r#"{"dock":"d","names":["n"],"labels":{"a":"2","z":"1"}}"#);
}
`
