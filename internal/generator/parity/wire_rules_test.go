package parity

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/pygen"
	"github.com/parable-work/superschematic/internal/generator/rustgen"
	"github.com/parable-work/superschematic/internal/generator/tsgen"
	"github.com/parable-work/superschematic/internal/generator/typegen"
	"github.com/parable-work/superschematic/internal/loader"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
)

// wireRuleFields are the fields of fixture-wire-rules' Manifest, in
// declaration order.
var wireRuleFields = []string{
	"label", "note", "weight", "sealed", "state", "tags", "entry", "count",
	"entries", "names", "extensions", "digests", "payloads", "entriesByName", "codes",
}

const (
	wireRuleDigests = `"digests":{"e":"5","b":"2","d":"4","a":"1","c":"3"}`
	wireRuleSorted  = `"digests":{"a":"1","b":"2","c":"3","d":"4","e":"5"}`
	wireRuleNulls   = `{"label":"a","note":null,"weight":null,"sealed":null,"state":null,"tags":null,"entry":null,"count":null,` + wireRuleSorted + `,"payloads":{},"codes":null}`
	wireRuleNoValue = `{"label":"a","note":null,"weight":null,"sealed":null,"state":null,"tags":null,"entry":null,"count":null,"entries":[],"names":[],"extensions":{},` + wireRuleSorted + `,"payloads":{},"entriesByName":null,"codes":null}`
)

// wireRuleVectors are the documents each language decodes. want is what
// every language reads for wireRuleFields: an absent @writeNull field and a
// null one read as no value, an absent @omitEmpty list or map reads as
// empty, and a map holds its entries whatever order they came in. written
// is the JSON the Go and the Rust type write back, byte for byte: a
// @writeNull field with no value is null, and its "", false, 0 and empty
// list are themselves; an empty @omitEmpty list or map is left out; and an
// @orderedKeys map is in key order.
//
// Each number that is not an integer has a fraction, since Go writes a
// float64 of 1 as 1 and Rust an f64 of 1 as 1.0, with or without a rule.
// An object inside a Generic.JSON value has one key: the rule orders the
// map's keys, not those of a value in it.
var wireRuleVectors = []struct {
	name, payload, want, written string
}{
	{
		name:    "absent",
		payload: `{"label":"a",` + wireRuleDigests + `}`,
		want:    wireRuleNoValue,
		written: wireRuleNulls,
	},
	{
		name:    "null",
		payload: `{"label":"a","note":null,"weight":null,"sealed":null,"state":null,"tags":null,"entry":null,"count":null,` + wireRuleDigests + `,"entriesByName":null,"codes":null}`,
		want:    wireRuleNoValue,
		written: wireRuleNulls,
	},
	{
		name:    "empty",
		payload: `{"label":"a","note":"","weight":0.5,"sealed":false,"tags":[],"count":0,"entries":[],"names":[],"extensions":{},"digests":{},"payloads":{},"codes":{}}`,
		want:    `{"label":"a","note":"","weight":0.5,"sealed":false,"state":null,"tags":[],"entry":null,"count":0,"entries":[],"names":[],"extensions":{},"digests":{},"payloads":{},"entriesByName":null,"codes":{}}`,
		written: `{"label":"a","note":"","weight":0.5,"sealed":false,"state":null,"tags":[],"entry":null,"count":0,"digests":{},"payloads":{},"codes":{}}`,
	},
	{
		name:    "set",
		payload: `{"label":"a","note":"n","weight":1.5,"sealed":true,"state":"sealed","tags":["x"],"entry":{"name":"e"},"count":3,"entries":[{"name":"e1"}],"names":["n1"],"extensions":{"z":{"k":1},"m":"v","a":[true]},` + wireRuleDigests + `,"payloads":{"y":"p","d":4,"b":2},"entriesByName":{"z":{"name":"z"},"c":{"name":"c"},"a":{"name":"a"}},"codes":{"q":2,"b":1}}`,
		want:    `{"label":"a","note":"n","weight":1.5,"sealed":true,"state":"sealed","tags":["x"],"entry":{"name":"e"},"count":3,"entries":[{"name":"e1"}],"names":["n1"],"extensions":{"a":[true],"m":"v","z":{"k":1}},` + wireRuleSorted + `,"payloads":{"b":2,"d":4,"y":"p"},"entriesByName":{"a":{"name":"a"},"c":{"name":"c"},"z":{"name":"z"}},"codes":{"b":1,"q":2}}`,
		written: `{"label":"a","note":"n","weight":1.5,"sealed":true,"state":"sealed","tags":["x"],"entry":{"name":"e"},"count":3,"entries":[{"name":"e1"}],"names":["n1"],"extensions":{"a":[true],"m":"v","z":{"k":1}},` + wireRuleSorted + `,"payloads":{"b":2,"d":4,"y":"p"},"entriesByName":{"a":{"name":"a"},"c":{"name":"c"},"z":{"name":"z"}},"codes":{"b":1,"q":2}}`,
	},
}

// wireRuleResult is one driver's output, printed as a line that starts with
// wireRuleMarker: the wireRuleFields each vector decoded to, and, from the
// Go and the Rust driver, the JSON each one writes.
type wireRuleResult struct {
	Decoded map[string]map[string]any `json:"decoded"`
	Written map[string]string         `json:"written"`
}

const wireRuleMarker = "WIRE_RULES "

// TestWireRulesParity generates fixture-wire-rules in Go, TypeScript,
// Python and Rust, decodes the same documents in each, and requires one
// reading of them all: the three wire rules, @writeNull, @omitEmpty and
// @orderedKeys, change what a writer writes and nothing a reader reads. The
// Go and the Rust leg also write each decoded value and compare the bytes
// with the rules', which are the same bytes in both. TypeScript and Python
// generate no writer.
func TestWireRulesParity(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping generated wire rule parity in -short mode")
	}
	schemaDir := filepath.Join("..", "..", "loader", "tsreader", "testdata", "services", "fixture-wire-rules")
	load := func(t *testing.T) *ir.Schema {
		t.Helper()
		schema, err := loader.LoadService(schemaDir)
		if err != nil {
			t.Fatal(err)
		}
		return schema
	}
	payloads := make(map[string]string, len(wireRuleVectors))
	writes := make(map[string]string, len(wireRuleVectors))
	for _, vector := range wireRuleVectors {
		payloads[vector.name] = vector.payload
		writes[vector.name] = vector.written
	}
	encodedPayloads, err := json.Marshal(payloads)
	if err != nil {
		t.Fatal(err)
	}
	encodedWritten, err := json.Marshal(writes)
	if err != nil {
		t.Fatal(err)
	}
	encodedFields, err := json.Marshal(wireRuleFields)
	if err != nil {
		t.Fatal(err)
	}
	write := func(t *testing.T, dir, name, contents string) {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	run := func(t *testing.T, dir string, env []string, program string, args ...string) string {
		t.Helper()
		cmd := exec.Command(program, args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), env...)
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%s %s: %v\n%s", program, strings.Join(args, " "), err, output)
		}
		return string(output)
	}
	// check reads the driver's result line and holds it to each vector.
	// writes says whether the driver writes the values back.
	check := func(t *testing.T, output string, writes bool) {
		t.Helper()
		var line string
		for _, candidate := range strings.Split(output, "\n") {
			if _, rest, ok := strings.Cut(candidate, wireRuleMarker); ok {
				line = rest
			}
		}
		var got wireRuleResult
		if err := json.Unmarshal([]byte(line), &got); err != nil {
			t.Fatalf("the driver printed no result: %v\n%s", err, output)
		}
		for _, vector := range wireRuleVectors {
			var want map[string]any
			if err := json.Unmarshal([]byte(vector.want), &want); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got.Decoded[vector.name], want) {
				t.Errorf("%s: decoded\n  %v\nwant\n  %v", vector.name, got.Decoded[vector.name], want)
			}
			if writes && got.Written[vector.name] != vector.written {
				t.Errorf("%s: wrote\n  %s\nwant\n  %s", vector.name, got.Written[vector.name], vector.written)
			}
		}
	}

	t.Run("go", func(t *testing.T) {
		paths := testpaths.Local(t)
		out, err := typegen.Generate(load(t), typegen.Options{
			SchemaName: "fixture-wire-rules",
			ModulePath: "example.com/schemas/types/go/fixture-wire-rules",
		})
		if err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(testpaths.TempDir(t), "fixture-wire-rules")
		if err := typegen.SetReplacePaths(out, paths, dir); err != nil {
			t.Fatal(err)
		}
		if err := typegen.WriteTypes(out, dir); err != nil {
			t.Fatal(err)
		}
		// Each field is encoded alone for the decoded side: the type's own
		// encoding leaves the empty @omitEmpty fields out.
		write(t, dir, "wire_rules_driver_test.go", fmt.Sprintf(`package %s

import (
	"encoding/json"
	"fmt"
	"testing"
)

func TestWireRulesDriver(t *testing.T) {
	var payloads map[string]string
	if err := json.Unmarshal([]byte(%q), &payloads); err != nil {
		t.Fatal(err)
	}
	var fields []string
	if err := json.Unmarshal([]byte(%q), &fields); err != nil {
		t.Fatal(err)
	}
	result := struct {
		Decoded map[string]map[string]json.RawMessage `+"`json:\"decoded\"`"+`
		Written map[string]string                     `+"`json:\"written\"`"+`
	}{Decoded: map[string]map[string]json.RawMessage{}, Written: map[string]string{}}
	for name, payload := range payloads {
		var value Manifest
		if err := json.Unmarshal([]byte(payload), &value); err != nil {
			t.Fatalf("%%s: %%v", name, err)
		}
		if errs := value.Validate(); errs.HasErrors() {
			t.Fatalf("%%s: %%v", name, errs)
		}
		decoded := map[string]any{
			"label":         value.Label,
			"note":          value.Note,
			"weight":        value.Weight,
			"sealed":        value.Sealed,
			"state":         value.State,
			"tags":          value.Tags,
			"entry":         value.Entry,
			"count":         value.Count,
			"entries":       value.Entries,
			"names":         value.Names,
			"extensions":    value.Extensions,
			"digests":       value.Digests,
			"payloads":      value.Payloads,
			"entriesByName": value.EntriesByName,
			"codes":         value.Codes,
		}
		result.Decoded[name] = map[string]json.RawMessage{}
		for _, field := range fields {
			encoded, err := json.Marshal(decoded[field])
			if err != nil {
				t.Fatal(err)
			}
			result.Decoded[name][field] = encoded
		}
		written, err := json.Marshal(&value)
		if err != nil {
			t.Fatal(err)
		}
		result.Written[name] = string(written)
	}
	encoded, err := json.Marshal(result)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Println(%q + string(encoded))
}
`, out.PackageName, encodedPayloads, encodedFields, wireRuleMarker))
		tidy := exec.Command("go", "mod", "tidy")
		tidy.Dir = dir
		if output, err := tidy.CombinedOutput(); err != nil {
			t.Skipf("go mod tidy failed (likely offline): %v\n%s", err, output)
		}
		check(t, run(t, dir, nil, "go", "test", "-count=1", "-v", "-run", "TestWireRulesDriver", "."), true)
	})

	t.Run("typescript", func(t *testing.T) {
		bunPath, err := exec.LookPath("bun")
		if err != nil {
			testpaths.RequireOrSkipTS(t, "bun not available for the TypeScript wire rule parity")
		}
		paths := testpaths.Local(t)
		out, err := tsgen.Generate(load(t), tsgen.Options{SchemaName: "fixture-wire-rules"})
		if err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(testpaths.TempDir(t), "fixture-wire-rules")
		if err := tsgen.SetScalarLibSpec(out, paths, dir); err != nil {
			t.Fatal(err)
		}
		if err := tsgen.WriteTypes(out, dir); err != nil {
			t.Fatal(err)
		}
		// A TypeScript reader leaves an absent optional key undefined, which
		// is no value as null is. The type has the same fields with the
		// rules as without them, which tsc checks against this driver.
		// parseManifestFromJSON is what an SDK reads a response with. It must
		// read what the Go and the Rust type write, where the empty
		// @omitEmpty fields are left out, to what the validating parse read
		// from the document, alone and as a manifest a shipment holds.
		write(t, dir, "wire_rules_driver.ts", fmt.Sprintf(`import type { Manifest } from './types';
import { parseManifestFromJSON, parseManifestJson } from './validators/types/manifest';
import { parseShipmentFromJSON } from './validators/types/shipment';
declare const console: { log(text: string): void };
const payloads: Record<string, string> = JSON.parse(%q);
const written: Record<string, string> = JSON.parse(%q);
const fields = JSON.parse(%q) as (keyof Manifest)[];
const pick = (value: Manifest) => Object.fromEntries(fields.map((field) => [field, value[field] ?? null]));
// same compares two values whatever order their keys are in.
const sorted = (value: unknown): unknown =>
  Array.isArray(value)
    ? value.map(sorted)
    : value !== null && typeof value === 'object'
      ? Object.fromEntries(Object.entries(value).sort(([a], [b]) => (a < b ? -1 : 1)).map(([key, item]) => [key, sorted(item)]))
      : value;
const text = (value: Manifest) => JSON.stringify(sorted(pick(value)));
const decoded: Record<string, Record<string, unknown>> = {};
for (const [name, payload] of Object.entries(payloads)) {
  const document = parseManifestJson(payload);
  decoded[name] = pick(document);
  const want = text(document);
  const shipment = parseShipmentFromJSON({
    manifest: JSON.parse(written[name]),
    history: [JSON.parse(written[name])],
    byDock: { d: JSON.parse(written[name]) },
  });
  const read = [parseManifestJson(written[name]), parseManifestFromJSON(JSON.parse(written[name])), shipment.manifest, shipment.history[0], shipment.byDock.d];
  for (const value of read) {
    if (text(value) !== want) {
      throw new Error(name + ': what a writer wrote read as ' + text(value) + ', want ' + want);
    }
  }
}
console.log(%q + JSON.stringify({ decoded }));
`, encodedPayloads, encodedWritten, encodedFields, wireRuleMarker))
		install := exec.Command(bunPath, "install")
		install.Dir = dir
		if output, err := install.CombinedOutput(); err != nil {
			testpaths.RequireOrSkipTS(t, fmt.Sprintf("bun install failed (likely offline): %v\n%s", err, output))
		}
		run(t, dir, nil, bunPath, "x", "tsc", "--noEmit")
		check(t, run(t, dir, nil, bunPath, "run", "wire_rules_driver.ts"), false)
	})

	t.Run("python", func(t *testing.T) {
		// The generated package runs in runtime/schema/python's environment,
		// as the validator parity's Python leg does.
		uvPath, err := exec.LookPath("uv")
		if err != nil {
			t.Skip("uv not available; skipping the Python wire rule parity")
		}
		project := filepath.Join(testpaths.RepoRoot(t), "runtime", "schema", "python")
		probe := exec.Command(uvPath, "run", "--project", project, "python", "-c", "import pydantic, superscalar")
		if output, err := probe.CombinedOutput(); err != nil {
			t.Skipf("runtime/schema/python's environment lacks pydantic or superscalar; skipping the Python wire rule parity: %v\n%s", err, output)
		}
		out, err := pygen.Generate(load(t), pygen.Options{SchemaName: "fixture-wire-rules"})
		if err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		if err := pygen.WriteTypes(out, dir); err != nil {
			t.Fatal(err)
		}
		// The model reads what the Go and the Rust type write to what it
		// read from the document, alone and as a manifest a shipment holds.
		write(t, dir, "wire_rules_driver.py", fmt.Sprintf(`import json
from %s import Manifest, Shipment
payloads = json.loads(%q)
written = json.loads(%q)
fields = json.loads(%q)
def pick(model):
    value = model.model_dump(mode="json", by_alias=True)
    return {field: value[field] for field in fields}
decoded = {}
for name, payload in payloads.items():
    decoded[name] = pick(Manifest.model_validate_json(payload))
    held = json.loads(written[name])
    shipment = Shipment.model_validate({"manifest": held, "history": [held], "byDock": {"d": held}})
    for model in (Manifest.model_validate_json(written[name]), shipment.manifest, shipment.history[0], shipment.by_dock["d"]):
        assert pick(model) == decoded[name], (name, pick(model), decoded[name])
print(%q + json.dumps({"decoded": decoded}))
`, out.PythonModuleName, encodedPayloads, encodedWritten, encodedFields, wireRuleMarker))
		check(t, run(t, dir, nil, uvPath, "run", "--project", project, "python", "wire_rules_driver.py"), false)
	})

	t.Run("rust", func(t *testing.T) {
		cargoPath, err := exec.LookPath("cargo")
		if err != nil {
			t.Skip("cargo not available; skipping the Rust wire rule parity")
		}
		out, err := rustgen.Generate(load(t), rustgen.Options{SchemaName: "fixture-wire-rules"})
		if err != nil {
			t.Fatal(err)
		}
		tempRoot := testpaths.TempDir(t)
		dir := filepath.Join(tempRoot, "fixture-wire-rules")
		if err := rustgen.SetLocalPaths(out, testpaths.Local(t), dir); err != nil {
			t.Fatal(err)
		}
		if err := rustgen.WriteTypes(out, dir); err != nil {
			t.Fatal(err)
		}
		// Each field is written alone for the decoded side, then the whole
		// value as the type writes it. The validating parse must read each
		// document to the value serde reads.
		crate := strings.ReplaceAll(out.CrateName, "-", "_")
		write(t, dir, "tests/wire_rules_driver.rs", fmt.Sprintf(`use std::collections::BTreeMap;

use superschematic_schema_runtime::UnknownFields::Allow;
use %s::validators::parse_manifest;
use %s::Manifest;

#[test]
fn driver() {
    let payloads: BTreeMap<String, String> = serde_json::from_str(%q).unwrap();
    let mut decoded = BTreeMap::new();
    let mut written = BTreeMap::new();
    for (name, payload) in payloads {
        let value: Manifest = serde_json::from_str(&payload).unwrap_or_else(|error| panic!("{name}: {error}"));
        let parsed = parse_manifest(serde_json::from_str(&payload).unwrap(), Allow).unwrap_or_else(|error| panic!("{name}: {error}"));
        assert_eq!(parsed, value, "{name}");
        let mut fields = BTreeMap::new();
        fields.insert("label", serde_json::to_value(&value.label).unwrap());
        fields.insert("note", serde_json::to_value(&value.note).unwrap());
        fields.insert("weight", serde_json::to_value(value.weight).unwrap());
        fields.insert("sealed", serde_json::to_value(value.sealed).unwrap());
        fields.insert("state", serde_json::to_value(&value.state).unwrap());
        fields.insert("tags", serde_json::to_value(&value.tags).unwrap());
        fields.insert("entry", serde_json::to_value(&value.entry).unwrap());
        fields.insert("count", serde_json::to_value(value.count).unwrap());
        fields.insert("entries", serde_json::to_value(&value.entries).unwrap());
        fields.insert("names", serde_json::to_value(&value.names).unwrap());
        fields.insert("extensions", serde_json::to_value(&value.extensions).unwrap());
        fields.insert("digests", serde_json::to_value(&value.digests).unwrap());
        fields.insert("payloads", serde_json::to_value(&value.payloads).unwrap());
        fields.insert("entriesByName", serde_json::to_value(&value.entries_by_name).unwrap());
        fields.insert("codes", serde_json::to_value(&value.codes).unwrap());
        decoded.insert(name.clone(), fields);
        written.insert(name, serde_json::to_string(&value).unwrap());
    }
    let result = serde_json::json!({ "decoded": decoded, "written": written });
    println!("%s{}", serde_json::to_string(&result).unwrap());
}
`, crate, crate, encodedPayloads, wireRuleMarker))
		targetDir := os.Getenv("CARGO_TARGET_DIR")
		if targetDir == "" {
			targetDir = filepath.Join(tempRoot, "target")
		}
		check(t, run(t, dir, []string{"CARGO_TARGET_DIR=" + targetDir}, cargoPath, "test", "--quiet", "--test", "wire_rules_driver", "--", "--nocapture"), true)
	})
}
