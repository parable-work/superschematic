package parity

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/pygen"
	"github.com/parable-work/superschematic/internal/generator/rustgen"
	"github.com/parable-work/superschematic/internal/generator/tsgen"
	"github.com/parable-work/superschematic/internal/generator/typegen"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

// jsonDefaultSchemaJSON is one type whose Generic.JSON fields declare a
// default, Default<Generic.JSON, V>: a list, an object that holds every
// kind of JSON value and a string with " as " in it, and a string. One
// field declares none.
const jsonDefaultSchemaJSON = `{
  "scalars": {
    "Generic.JSON": { "name": "Generic.JSON", "languagePrimitive": "string" }
  },
  "types": {
    "Draft": {
      "name": "Draft",
      "role": "EmbeddedStruct",
      "fields": [
        { "name": "title", "typeRef": { "name": "string" }, "required": true },
        { "name": "tags", "typeRef": { "name": "Generic.JSON" }, "required": true, "default": "[]" },
        { "name": "layout", "typeRef": { "name": "Generic.JSON" }, "required": true, "default": "{ \"cols\": [1, 2.5, true, null, \"one as two\"], \"nested\": {} }" },
        { "name": "label", "typeRef": { "name": "Generic.JSON" }, "required": true, "default": "\"draft\"" },
        { "name": "plain", "typeRef": { "name": "Generic.JSON" }, "required": true }
      ]
    }
  }
}`

// The documents every leg of TestJSONDefaultParity decodes: one that leaves
// the defaulted fields out, one that states them, and one that leaves out
// the field without a default. jsonDefaultLayout is the object's default,
// compact.
const (
	jsonDefaultAbsent  = `{"title":"a","plain":1}`
	jsonDefaultStated  = `{"title":"a","tags":["t"],"layout":{"x":1},"label":7,"plain":{"p":"q"}}`
	jsonDefaultMissing = `{"title":"a"}`
	jsonDefaultLayout  = `{"cols":[1,2.5,true,null,"one as two"],"nested":{}}`
)

// jsonDefaultSchema loads jsonDefaultSchemaJSON, so Generic.JSON is the
// catalog's scalar.
func jsonDefaultSchema(t *testing.T) *ir.Schema {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "json-defaults")
	for name, contents := range map[string]string{
		"schema.config.json":    `{"name": "json-defaults", "kind": "General", "outputs": {}}`,
		"src/draft.schema.json": jsonDefaultSchemaJSON,
	} {
		path := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	schema, err := loader.LoadService(dir)
	if err != nil {
		t.Fatalf("load the JSON default fixture: %v", err)
	}
	return schema
}

// TestJSONDefaultParity generates a type whose Generic.JSON fields declare
// a default in Go, TypeScript, Python and Rust, and decodes the same
// documents in each (#1055). An absent key reads as the value the default's
// text parses to, a list, an object or a string, never as the text; a
// stated value is kept; and the field without a default is required.
func TestJSONDefaultParity(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping generated-decoder check in -short mode")
	}
	schema := jsonDefaultSchema(t)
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
	run := func(t *testing.T, dir string, env []string, program string, args ...string) {
		t.Helper()
		cmd := exec.Command(program, args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), env...)
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s %s: %v\n%s", program, strings.Join(args, " "), err, output)
		}
	}

	t.Run("go", func(t *testing.T) {
		paths := testpaths.Local(t)
		out, err := typegen.Generate(schema, typegen.Options{
			SchemaName: "json-defaults",
			ModulePath: "example.com/schemas/types/go/json-defaults",
		})
		if err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(testpaths.TempDir(t), "json-defaults")
		if err := typegen.SetReplacePaths(out, paths, dir); err != nil {
			t.Fatal(err)
		}
		if err := typegen.WriteTypes(out, dir); err != nil {
			t.Fatal(err)
		}
		write(t, dir, "json_defaults_test.go", fmt.Sprintf(`package %s

import (
	"encoding/json"
	"testing"
)

func TestAbsentJSONTakesTheDefault(t *testing.T) {
	for _, document := range []string{%q, %q} {
		var absent Draft
		if err := json.Unmarshal([]byte(document), &absent); err != nil {
			t.Fatal(err)
		}
		if string(absent.Tags) != "[]" || string(absent.Layout) != %q || string(absent.Label) != %q {
			t.Fatalf("%%s: tags %%s, layout %%s, label %%s", document, absent.Tags, absent.Layout, absent.Label)
		}
		if errs := absent.Validate(); errs.HasErrors() {
			t.Fatalf("%%s is refused: %%v", document, errs)
		}
	}
	if fresh := NewDraft(); string(fresh.Tags) != "[]" || string(fresh.Label) != %q {
		t.Fatalf("NewDraft: %%#v", fresh)
	}
}

func TestStatedJSONIsKept(t *testing.T) {
	var stated Draft
	if err := json.Unmarshal([]byte(%q), &stated); err != nil {
		t.Fatal(err)
	}
	if string(stated.Tags) != %q || string(stated.Layout) != %q || string(stated.Label) != "7" {
		t.Fatalf("stated: tags %%s, layout %%s, label %%s", stated.Tags, stated.Layout, stated.Label)
	}
}

func TestJSONWithoutADefaultIsRequired(t *testing.T) {
	var missing Draft
	if err := json.Unmarshal([]byte(%q), &missing); err != nil {
		t.Fatal(err)
	}
	if errs := missing.Validate(); !errs.HasErrors() {
		t.Fatal("a Generic.JSON field without a default was not required")
	}
}
`, out.PackageName, jsonDefaultAbsent, `{"title":"a","tags":null,"layout":null,"label":null,"plain":1}`, jsonDefaultLayout, `"draft"`, `"draft"`,
			jsonDefaultStated, `["t"]`, `{"x":1}`, jsonDefaultMissing))
		tidy := exec.Command("go", "mod", "tidy")
		tidy.Dir = dir
		if output, err := tidy.CombinedOutput(); err != nil {
			t.Skipf("go mod tidy failed (likely offline): %v\n%s", err, output)
		}
		run(t, dir, nil, "go", "test", "-count=1", ".")
	})

	t.Run("typescript", func(t *testing.T) {
		bunPath, err := exec.LookPath("bun")
		if err != nil {
			testpaths.RequireOrSkipTS(t, "bun not available for the TypeScript JSON default check")
		}
		paths := testpaths.Local(t)
		out, err := tsgen.Generate(schema, tsgen.Options{SchemaName: "json-defaults"})
		if err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(testpaths.TempDir(t), "json-defaults")
		if err := tsgen.SetScalarLibSpec(out, paths, dir); err != nil {
			t.Fatal(err)
		}
		if err := tsgen.WriteTypes(out, dir); err != nil {
			t.Fatal(err)
		}
		write(t, dir, "json_defaults.test.ts", fmt.Sprintf(`import { makeDraft, DraftDefaults } from './types';
import { parseDraftJson, parseDraftJsonNonStrict, parseDraftYaml } from './validators/types/draft';
function same(got: unknown, want: unknown, what: string): void {
  if (JSON.stringify(got) !== JSON.stringify(want)) {
    throw new Error(what + ': got ' + JSON.stringify(got) + ', want ' + JSON.stringify(want));
  }
}
const layout = JSON.parse(%q);
for (const parse of [parseDraftJson, parseDraftJsonNonStrict, parseDraftYaml]) {
  const absent = parse(%q);
  same(absent.tags, [], 'absent tags');
  same(absent.layout, layout, 'absent layout');
  same(absent.label, 'draft', 'absent label');
  const stated = parse(%q);
  same(stated.tags, ['t'], 'stated tags');
  same(stated.layout, { x: 1 }, 'stated layout');
  same(stated.label, 7, 'stated label');
  let refused = false;
  try {
    parse(%q);
  } catch {
    refused = true;
  }
  same(refused, true, 'a Generic.JSON field without a default is required');
}
same(DraftDefaults.tags, [], 'DraftDefaults.tags');
same(makeDraft({ title: 'a', plain: 1 }).layout, layout, 'makeDraft().layout');
`, jsonDefaultLayout, jsonDefaultAbsent, jsonDefaultStated, jsonDefaultMissing))
		install := exec.Command(bunPath, "install")
		install.Dir = dir
		if output, err := install.CombinedOutput(); err != nil {
			testpaths.RequireOrSkipTS(t, fmt.Sprintf("bun install failed (likely offline): %v\n%s", err, output))
		}
		run(t, dir, nil, bunPath, "x", "tsc", "--noEmit")
		run(t, dir, nil, bunPath, "run", "json_defaults.test.ts")
	})

	t.Run("python", func(t *testing.T) {
		// The generated package runs in runtime/schema/python's environment,
		// as the validator parity's Python leg does.
		uvPath, err := exec.LookPath("uv")
		if err != nil {
			t.Skip("uv not available; skipping the Python JSON default check")
		}
		project := filepath.Join(testpaths.RepoRoot(t), "runtime", "schema", "python")
		probe := exec.Command(uvPath, "run", "--project", project, "python", "-c", "import pydantic")
		if output, err := probe.CombinedOutput(); err != nil {
			t.Skipf("runtime/schema/python's environment lacks pydantic; skipping the Python JSON default check: %v\n%s", err, output)
		}
		out, err := pygen.Generate(schema, pygen.Options{SchemaName: "json-defaults"})
		if err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		if err := pygen.WriteTypes(out, dir); err != nil {
			t.Fatal(err)
		}
		write(t, dir, "json_defaults_test.py", fmt.Sprintf(`import json
from %s import Draft
from pydantic import ValidationError
layout = json.loads(%q)
absent = Draft.model_validate_json(%q)
assert absent.tags == [] and absent.layout == layout and absent.label == "draft", absent
assert not absent.validate_all().has_errors(), absent.validate_all()
other = Draft.model_validate_json(%q)
other.tags.append("t")
assert absent.tags == [], "two values share one default list"
stated = Draft.model_validate_json(%q)
assert stated.tags == ["t"] and stated.layout == {"x": 1} and stated.label == 7, stated
try:
    Draft.model_validate_json(%q)
except ValidationError:
    pass
else:
    raise AssertionError("a Generic.JSON field without a default was not required")
`, out.PythonModuleName, jsonDefaultLayout, jsonDefaultAbsent, jsonDefaultAbsent, jsonDefaultStated, jsonDefaultMissing))
		run(t, dir, nil, uvPath, "run", "--project", project, "python", "json_defaults_test.py")
	})

	t.Run("rust", func(t *testing.T) {
		cargoPath, err := exec.LookPath("cargo")
		if err != nil {
			t.Skip("cargo not available; skipping the Rust JSON default check")
		}
		out, err := rustgen.Generate(schema, rustgen.Options{SchemaName: "json-defaults"})
		if err != nil {
			t.Fatal(err)
		}
		tempRoot := testpaths.TempDir(t)
		dir := filepath.Join(tempRoot, "json-defaults")
		if err := rustgen.SetLocalPaths(out, testpaths.Local(t), dir); err != nil {
			t.Fatal(err)
		}
		if err := rustgen.WriteTypes(out, dir); err != nil {
			t.Fatal(err)
		}
		crate := strings.ReplaceAll(out.CrateName, "-", "_")
		// The serde type and the validating parse both read each document.
		write(t, dir, "tests/json_defaults.rs", fmt.Sprintf(`use %s::validators::parse_draft;
use %s::Draft;
use serde_json::json;
use superschematic_schema_runtime::UnknownFields::Allow;

fn both(document: &str) -> [Draft; 2] {
    [
        serde_json::from_str(document).expect("the serde type reads the document"),
        parse_draft(serde_json::from_str(document).unwrap(), Allow).expect("the parse reads the document"),
    ]
}

#[test]
fn absent_json_takes_the_default() {
    let layout: serde_json::Value = serde_json::from_str(r#"%s"#).unwrap();
    for value in both(r#"%s"#) {
        assert_eq!(value.tags, json!([]));
        assert_eq!(value.layout, layout);
        assert_eq!(value.label, json!("draft"));
    }
}

#[test]
fn stated_json_is_kept() {
    for value in both(r#"%s"#) {
        assert_eq!(value.tags, json!(["t"]));
        assert_eq!(value.layout, json!({"x": 1}));
        assert_eq!(value.label, json!(7));
    }
}

#[test]
fn json_without_a_default_is_required() {
    assert!(serde_json::from_str::<Draft>(r#"%s"#).is_err());
    assert!(parse_draft(serde_json::from_str(r#"%s"#).unwrap(), Allow).is_err());
}
`, crate, crate, jsonDefaultLayout, jsonDefaultAbsent, jsonDefaultStated, jsonDefaultMissing, jsonDefaultMissing))
		targetDir := os.Getenv("CARGO_TARGET_DIR")
		if targetDir == "" {
			targetDir = filepath.Join(tempRoot, "target")
		}
		run(t, dir, []string{"CARGO_TARGET_DIR=" + targetDir}, cargoPath, "test", "--quiet", "--test", "json_defaults")
	})
}
