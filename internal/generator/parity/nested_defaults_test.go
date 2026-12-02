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
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
)

// nestedDefaultsSchema is a Request that declares a default and nests a
// Toolbox, a list of Tool and a map of Tool, each of which declares
// defaults of its own: an enum, a string, a boolean and a number.
func nestedDefaultsSchema(t *testing.T) *ir.Schema {
	t.Helper()
	schema := ir.NewSchema("nested-defaults", ir.SchemaKindGeneral)
	schema.Enums["Surface"] = &ir.EnumDef{Name: "Surface", Values: []ir.EnumValueDef{
		{Name: "Workspace", SerializedAs: "workspace"},
		{Name: "Direct", SerializedAs: "direct"},
	}}
	for _, encoded := range []string{
		`{"name":"Tool","role":"EmbeddedStruct","fields":[
			{"name":"name","typeRef":{"name":"string"},"required":true},
			{"name":"mode","typeRef":{"name":"string"},"required":true,"default":"auto"},
			{"name":"enabled","typeRef":{"name":"boolean"},"required":true,"default":"true"},
			{"name":"retries","typeRef":{"name":"number"},"required":true,"default":"3"}]}`,
		`{"name":"Toolbox","role":"EmbeddedStruct","fields":[
			{"name":"surface","typeRef":{"name":"Surface"},"required":true,"default":"workspace"},
			{"name":"items","typeRef":{"name":"Tool","isArray":true},"required":true}]}`,
		`{"name":"Request","role":"EmbeddedStruct","fields":[
			{"name":"surface","typeRef":{"name":"Surface"},"required":true,"default":"workspace"},
			{"name":"toolbox","typeRef":{"name":"Toolbox"},"required":true},
			{"name":"tools","typeRef":{"name":"Tool","isArray":true},"required":true},
			{"name":"byName","typeRef":{"name":"Tool","isMap":true},"required":true}]}`,
	} {
		var model ir.TypeDef
		if err := json.Unmarshal([]byte(encoded), &model); err != nil {
			t.Fatal(err)
		}
		schema.Types[model.Name] = &model
	}
	return schema
}

// nestedDefaultVectors are the documents every leg of
// TestNestedDefaultsParity decodes, and the value each one reads as, whole:
// one whose nested object, list item and map value leave their defaulted
// fields out, one that states every field, false and 0 included, and one
// that states some.
var nestedDefaultVectors = []struct {
	name, payload, want string
}{
	{
		name:    "absent",
		payload: `{"toolbox":{"items":[{"name":"a"}]},"tools":[{"name":"b"}],"byName":{"k":{"name":"c"}}}`,
		want: `{"surface":"workspace","toolbox":{"surface":"workspace","items":[{"name":"a","mode":"auto","enabled":true,"retries":3}]},` +
			`"tools":[{"name":"b","mode":"auto","enabled":true,"retries":3}],"byName":{"k":{"name":"c","mode":"auto","enabled":true,"retries":3}}}`,
	},
	{
		name: "stated",
		payload: `{"surface":"direct","toolbox":{"surface":"direct","items":[{"name":"a","mode":"manual","enabled":false,"retries":0}]},` +
			`"tools":[{"name":"b","mode":"manual","enabled":false,"retries":0}],"byName":{"k":{"name":"c","mode":"manual","enabled":false,"retries":0}}}`,
		want: `{"surface":"direct","toolbox":{"surface":"direct","items":[{"name":"a","mode":"manual","enabled":false,"retries":0}]},` +
			`"tools":[{"name":"b","mode":"manual","enabled":false,"retries":0}],"byName":{"k":{"name":"c","mode":"manual","enabled":false,"retries":0}}}`,
	},
	{
		name:    "mixed",
		payload: `{"toolbox":{"surface":"direct","items":[]},"tools":[{"name":"b","enabled":false},{"name":"c","retries":7}],"byName":{"k":{"name":"d","mode":"manual"},"l":{"name":"e"}}}`,
		want: `{"surface":"workspace","toolbox":{"surface":"direct","items":[]},` +
			`"tools":[{"name":"b","mode":"auto","enabled":false,"retries":3},{"name":"c","mode":"auto","enabled":true,"retries":7}],` +
			`"byName":{"k":{"name":"d","mode":"manual","enabled":true,"retries":3},"l":{"name":"e","mode":"auto","enabled":true,"retries":3}}}`,
	},
}

const nestedDefaultsMarker = "NESTED_DEFAULTS "

// TestNestedDefaultsParity generates a type that nests objects with
// defaults in Go, TypeScript, Python and Rust, decodes the same documents
// in each, and requires one reading of them all: a default is filled
// wherever its type is decoded, in a nested object, a list item and a map
// value as in the document itself, and a stated value is kept. Go reads
// each document with the type's UnmarshalJSON, Python with the model, Rust
// with the type's Deserialize, and TypeScript with every validating parser.
func TestNestedDefaultsParity(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping generated nested default parity in -short mode")
	}
	schema := nestedDefaultsSchema(t)
	payloads := make(map[string]string, len(nestedDefaultVectors))
	for _, vector := range nestedDefaultVectors {
		payloads[vector.name] = vector.payload
	}
	encodedPayloads, err := json.Marshal(payloads)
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
	// check reads the driver's result line, the value each document
	// decoded to by name, and holds each to the vector's.
	check := func(t *testing.T, output string) {
		t.Helper()
		var line string
		for _, candidate := range strings.Split(output, "\n") {
			if _, rest, ok := strings.Cut(candidate, nestedDefaultsMarker); ok {
				line = rest
			}
		}
		var got map[string]any
		if err := json.Unmarshal([]byte(line), &got); err != nil {
			t.Fatalf("the driver printed no result: %v\n%s", err, output)
		}
		for _, vector := range nestedDefaultVectors {
			var want any
			if err := json.Unmarshal([]byte(vector.want), &want); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got[vector.name], want) {
				t.Errorf("%s: decoded\n  %v\nwant\n  %v", vector.name, got[vector.name], want)
			}
		}
	}

	t.Run("go", func(t *testing.T) {
		paths := testpaths.Local(t)
		out, err := typegen.Generate(schema, typegen.Options{
			SchemaName: "nested-defaults",
			ModulePath: "example.com/schemas/types/go/nested-defaults",
		})
		if err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(testpaths.TempDir(t), "nested-defaults")
		if err := typegen.SetReplacePaths(out, paths, dir); err != nil {
			t.Fatal(err)
		}
		if err := typegen.WriteTypes(out, dir); err != nil {
			t.Fatal(err)
		}
		write(t, dir, "nested_defaults_driver_test.go", fmt.Sprintf(`package %s

import (
	"encoding/json"
	"fmt"
	"testing"
)

func TestNestedDefaultsDriver(t *testing.T) {
	var payloads map[string]string
	if err := json.Unmarshal([]byte(%q), &payloads); err != nil {
		t.Fatal(err)
	}
	decoded := map[string]json.RawMessage{}
	for name, payload := range payloads {
		var value Request
		if err := json.Unmarshal([]byte(payload), &value); err != nil {
			t.Fatalf("%%s: %%v", name, err)
		}
		if errs := value.Validate(); errs.HasErrors() {
			t.Fatalf("%%s: %%v", name, errs)
		}
		written, err := json.Marshal(&value)
		if err != nil {
			t.Fatal(err)
		}
		decoded[name] = written
	}
	encoded, err := json.Marshal(decoded)
	if err != nil {
		t.Fatal(err)
	}
	fmt.Println(%q + string(encoded))
}
`, out.PackageName, encodedPayloads, nestedDefaultsMarker))
		tidy := exec.Command("go", "mod", "tidy")
		tidy.Dir = dir
		if output, err := tidy.CombinedOutput(); err != nil {
			t.Skipf("go mod tidy failed (likely offline): %v\n%s", err, output)
		}
		check(t, run(t, dir, nil, "go", "test", "-count=1", "-v", "-run", "TestNestedDefaultsDriver", "."))
	})

	t.Run("typescript", func(t *testing.T) {
		bunPath, err := exec.LookPath("bun")
		if err != nil {
			testpaths.RequireOrSkipTS(t, "bun not available for the TypeScript nested default parity")
		}
		paths := testpaths.Local(t)
		out, err := tsgen.Generate(schema, tsgen.Options{SchemaName: "nested-defaults"})
		if err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(testpaths.TempDir(t), "nested-defaults")
		if err := tsgen.SetScalarLibSpec(out, paths, dir); err != nil {
			t.Fatal(err)
		}
		if err := tsgen.WriteTypes(out, dir); err != nil {
			t.Fatal(err)
		}
		// Every validating parser reads a document to the one value the
		// driver prints.
		write(t, dir, "nested_defaults_driver.ts", fmt.Sprintf(`import {
  parseRequestJson,
  parseRequestJsonNonStrict,
  parseRequestYaml,
  parseRequestYamlNonStrict,
} from './validators/types/request';
declare const console: { log(text: string): void };
const payloads: Record<string, string> = JSON.parse(%q);
// text writes a value with its keys in order, at every depth.
const sorted = (value: unknown): unknown =>
  Array.isArray(value)
    ? value.map(sorted)
    : value !== null && typeof value === 'object'
      ? Object.fromEntries(Object.entries(value).sort(([a], [b]) => (a < b ? -1 : 1)).map(([key, item]) => [key, sorted(item)]))
      : value;
const text = (value: unknown) => JSON.stringify(sorted(value));
const decoded: Record<string, unknown> = {};
for (const [name, payload] of Object.entries(payloads)) {
  const document = parseRequestJson(payload);
  decoded[name] = document;
  const read = [
    parseRequestJsonNonStrict(payload),
    parseRequestYaml(payload),
    parseRequestYamlNonStrict(payload),
    parseRequestJson(JSON.parse(payload)),
  ];
  for (const value of read) {
    if (text(value) !== text(document)) {
      throw new Error(name + ': read as ' + text(value) + ', want ' + text(document));
    }
  }
}
console.log(%q + JSON.stringify(decoded));
`, encodedPayloads, nestedDefaultsMarker))
		install := exec.Command(bunPath, "install")
		install.Dir = dir
		if output, err := install.CombinedOutput(); err != nil {
			testpaths.RequireOrSkipTS(t, fmt.Sprintf("bun install failed (likely offline): %v\n%s", err, output))
		}
		run(t, dir, nil, bunPath, "x", "tsc", "--noEmit")
		check(t, run(t, dir, nil, bunPath, "run", "nested_defaults_driver.ts"))
	})

	t.Run("python", func(t *testing.T) {
		// The generated package runs in runtime/schema/python's environment,
		// as the validator parity's Python leg does.
		uvPath, err := exec.LookPath("uv")
		if err != nil {
			t.Skip("uv not available; skipping the Python nested default parity")
		}
		project := filepath.Join(testpaths.RepoRoot(t), "runtime", "schema", "python")
		probe := exec.Command(uvPath, "run", "--project", project, "python", "-c", "import pydantic")
		if output, err := probe.CombinedOutput(); err != nil {
			t.Skipf("runtime/schema/python's environment lacks pydantic; skipping the Python nested default parity: %v\n%s", err, output)
		}
		out, err := pygen.Generate(schema, pygen.Options{SchemaName: "nested-defaults"})
		if err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		if err := pygen.WriteTypes(out, dir); err != nil {
			t.Fatal(err)
		}
		write(t, dir, "nested_defaults_driver.py", fmt.Sprintf(`import json
from %s import Request
payloads = json.loads(%q)
decoded = {}
for name, payload in payloads.items():
    model = Request.model_validate_json(payload)
    assert not model.validate_all().has_errors(), (name, model.validate_all())
    decoded[name] = model.model_dump(mode="json", by_alias=True)
print(%q + json.dumps(decoded))
`, out.PythonModuleName, encodedPayloads, nestedDefaultsMarker))
		check(t, run(t, dir, nil, uvPath, "run", "--project", project, "python", "nested_defaults_driver.py"))
	})

	t.Run("rust", func(t *testing.T) {
		cargoPath, err := exec.LookPath("cargo")
		if err != nil {
			t.Skip("cargo not available; skipping the Rust nested default parity")
		}
		out, err := rustgen.Generate(schema, rustgen.Options{SchemaName: "nested-defaults"})
		if err != nil {
			t.Fatal(err)
		}
		tempRoot := testpaths.TempDir(t)
		dir := filepath.Join(tempRoot, "nested-defaults")
		if err := rustgen.SetLocalPaths(out, testpaths.Local(t), dir); err != nil {
			t.Fatal(err)
		}
		if err := rustgen.WriteTypes(out, dir); err != nil {
			t.Fatal(err)
		}
		crate := strings.ReplaceAll(out.CrateName, "-", "_")
		write(t, dir, "tests/nested_defaults_driver.rs", fmt.Sprintf(`use std::collections::BTreeMap;

use %s::Request;

#[test]
fn driver() {
    let payloads: BTreeMap<String, String> = serde_json::from_str(%q).unwrap();
    let mut decoded = BTreeMap::new();
    for (name, payload) in payloads {
        let value: Request = serde_json::from_str(&payload).unwrap_or_else(|error| panic!("{name}: {error}"));
        decoded.insert(name, serde_json::to_value(&value).unwrap());
    }
    println!("%s{}", serde_json::to_string(&decoded).unwrap());
}
`, crate, encodedPayloads, nestedDefaultsMarker))
		targetDir := os.Getenv("CARGO_TARGET_DIR")
		if targetDir == "" {
			targetDir = filepath.Join(tempRoot, "target")
		}
		check(t, run(t, dir, []string{"CARGO_TARGET_DIR=" + targetDir}, cargoPath, "test", "--quiet", "--test", "nested_defaults_driver", "--", "--nocapture"))
	})
}
