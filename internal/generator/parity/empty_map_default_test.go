package parity

import (
	"encoding/json"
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
)

// emptyMapDefaultSchema is one type with two maps that declare the empty
// default, Default<Record<string, T>, '{}'>, of text and of objects, a map
// without a default and a list with the empty default.
func emptyMapDefaultSchema(t *testing.T) *ir.Schema {
	t.Helper()
	schema := ir.NewSchema("map-defaults", ir.SchemaKindGeneral)
	for _, encoded := range []string{
		`{"name":"Settings","role":"EmbeddedStruct","fields":[
			{"name":"name","typeRef":{"name":"string"},"required":true},
			{"name":"labels","typeRef":{"name":"string","isMap":true},"required":true,"default":"{}"},
			{"name":"limits","typeRef":{"name":"Limit","isMap":true},"required":true,"default":"{}"},
			{"name":"tags","typeRef":{"name":"string","isArray":true},"required":true,"default":"[]"},
			{"name":"plain","typeRef":{"name":"string","isMap":true},"required":true}]}`,
		`{"name":"Limit","role":"EmbeddedStruct","fields":[{"name":"max","typeRef":{"name":"number"},"required":true}]}`,
	} {
		var model ir.TypeDef
		if err := json.Unmarshal([]byte(encoded), &model); err != nil {
			t.Fatal(err)
		}
		schema.Types[model.Name] = &model
	}
	return schema
}

// The documents every leg of TestEmptyMapDefaultParity decodes: one that
// leaves the defaulted maps out, one that states them, and one that leaves
// out the map without a default.
const (
	emptyMapAbsent  = `{"name":"a","plain":{}}`
	emptyMapStated  = `{"name":"a","labels":{"k":"v"},"limits":{"x":{"max":1}},"tags":["t"],"plain":{"p":"q"}}`
	emptyMapMissing = `{"name":"a"}`
)

// TestEmptyMapDefaultParity generates a type whose maps declare the empty
// default in Go, TypeScript, Python and Rust, and decodes the same
// documents in each. An absent key of such a map reads as an empty map, in
// the type's decoder and in the validating parse; a stated map is kept; and
// a map without a default takes none: TypeScript, Python and Rust refuse the
// document that leaves it out, and Go, whose Validate reports no absent
// map, leaves it nil.
func TestEmptyMapDefaultParity(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping generated-decoder check in -short mode")
	}
	schema := emptyMapDefaultSchema(t)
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
			SchemaName: "map-defaults",
			ModulePath: "example.com/schemas/types/go/map-defaults",
		})
		if err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(testpaths.TempDir(t), "map-defaults")
		if err := typegen.SetReplacePaths(out, paths, dir); err != nil {
			t.Fatal(err)
		}
		if err := typegen.WriteTypes(out, dir); err != nil {
			t.Fatal(err)
		}
		write(t, dir, "map_defaults_test.go", fmt.Sprintf(`package %s

import (
	"encoding/json"
	"testing"
)

func TestAbsentMapsAreEmpty(t *testing.T) {
	var absent Settings
	if err := json.Unmarshal([]byte(%q), &absent); err != nil {
		t.Fatal(err)
	}
	if absent.Labels == nil || len(absent.Labels) != 0 || absent.Limits == nil || len(absent.Limits) != 0 {
		t.Fatalf("absent maps: labels %%#v, limits %%#v", absent.Labels, absent.Limits)
	}
	if errs := absent.Validate(); errs.HasErrors() {
		t.Fatalf("absent maps are refused: %%v", errs)
	}
	written, err := json.Marshal(&absent)
	if err != nil {
		t.Fatal(err)
	}
	if want := %q; string(written) != want {
		t.Fatalf("wrote %%s, want %%s", written, want)
	}
	parsed, err := SettingsFromJSON([]byte(%q))
	if err != nil || parsed.Labels == nil || parsed.Limits == nil {
		t.Fatalf("SettingsFromJSON: %%#v, %%v", parsed, err)
	}
	if fresh := NewSettings(); fresh.Labels == nil || fresh.Limits == nil {
		t.Fatalf("NewSettings: %%#v", fresh)
	}
}

func TestStatedMapsAreKept(t *testing.T) {
	var stated Settings
	if err := json.Unmarshal([]byte(%q), &stated); err != nil {
		t.Fatal(err)
	}
	if stated.Labels["k"] != "v" || stated.Limits["x"].Max != 1 {
		t.Fatalf("stated maps: %%#v", stated)
	}
}

// Go's Validate does not report an absent map, so the map without a default
// shows that only the default fills one: it stays nil.
func TestAMapWithoutADefaultStaysNil(t *testing.T) {
	var missing Settings
	if err := json.Unmarshal([]byte(%q), &missing); err != nil {
		t.Fatal(err)
	}
	if missing.Plain != nil || missing.Labels == nil {
		t.Fatalf("plain %%#v, labels %%#v", missing.Plain, missing.Labels)
	}
}
`, out.PackageName, emptyMapAbsent, `{"name":"a","labels":{},"limits":{},"tags":[],"plain":{}}`, emptyMapAbsent, emptyMapStated, emptyMapMissing))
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
			testpaths.RequireOrSkipTS(t, "bun not available for the TypeScript empty map default check")
		}
		paths := testpaths.Local(t)
		out, err := tsgen.Generate(schema, tsgen.Options{SchemaName: "map-defaults"})
		if err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(testpaths.TempDir(t), "map-defaults")
		if err := tsgen.SetScalarLibSpec(out, paths, dir); err != nil {
			t.Fatal(err)
		}
		if err := tsgen.WriteTypes(out, dir); err != nil {
			t.Fatal(err)
		}
		write(t, dir, "map_defaults.test.ts", fmt.Sprintf(`import { makeSettings, SettingsDefaults } from './types';
import { parseSettingsJson, parseSettingsJsonNonStrict, parseSettingsYaml } from './validators/types/settings';
function same(got: unknown, want: unknown, what: string): void {
  if (JSON.stringify(got) !== JSON.stringify(want)) {
    throw new Error(what + ': got ' + JSON.stringify(got) + ', want ' + JSON.stringify(want));
  }
}
for (const parse of [parseSettingsJson, parseSettingsJsonNonStrict, parseSettingsYaml]) {
  const absent = parse(%q);
  same(absent.labels, {}, 'absent labels');
  same(absent.limits, {}, 'absent limits');
  const stated = parse(%q);
  same(stated.labels, { k: 'v' }, 'stated labels');
  same(stated.limits, { x: { max: 1 } }, 'stated limits');
  let refused = false;
  try {
    parse(%q);
  } catch {
    refused = true;
  }
  same(refused, true, 'a map without a default is required');
}
same(SettingsDefaults.labels, {}, 'SettingsDefaults.labels');
same(makeSettings({ name: 'a', plain: {} }).limits, {}, 'makeSettings().limits');
`, emptyMapAbsent, emptyMapStated, emptyMapMissing))
		install := exec.Command(bunPath, "install")
		install.Dir = dir
		if output, err := install.CombinedOutput(); err != nil {
			testpaths.RequireOrSkipTS(t, fmt.Sprintf("bun install failed (likely offline): %v\n%s", err, output))
		}
		run(t, dir, nil, bunPath, "x", "tsc", "--noEmit")
		run(t, dir, nil, bunPath, "run", "map_defaults.test.ts")
	})

	t.Run("python", func(t *testing.T) {
		// The generated package runs in runtime/schema/python's environment,
		// as the validator parity's Python leg does.
		uvPath, err := exec.LookPath("uv")
		if err != nil {
			t.Skip("uv not available; skipping the Python empty map default check")
		}
		project := filepath.Join(testpaths.RepoRoot(t), "runtime", "schema", "python")
		probe := exec.Command(uvPath, "run", "--project", project, "python", "-c", "import pydantic")
		if output, err := probe.CombinedOutput(); err != nil {
			t.Skipf("runtime/schema/python's environment lacks pydantic; skipping the Python empty map default check: %v\n%s", err, output)
		}
		out, err := pygen.Generate(schema, pygen.Options{SchemaName: "map-defaults"})
		if err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		if err := pygen.WriteTypes(out, dir); err != nil {
			t.Fatal(err)
		}
		write(t, dir, "map_defaults_test.py", fmt.Sprintf(`from %s import Settings
from pydantic import ValidationError
absent = Settings.model_validate_json(%q)
assert absent.labels == {} and absent.limits == {}, absent
assert not absent.validate_all().has_errors(), absent.validate_all()
other = Settings.model_validate_json(%q)
other.labels["k"] = "v"
assert absent.labels == {}, "two values share one default map"
stated = Settings.model_validate_json(%q)
assert stated.labels == {"k": "v"} and stated.limits["x"].max == 1, stated
try:
    Settings.model_validate_json(%q)
except ValidationError:
    pass
else:
    raise AssertionError("a map without a default was not required")
`, out.PythonModuleName, emptyMapAbsent, emptyMapAbsent, emptyMapStated, emptyMapMissing))
		run(t, dir, nil, uvPath, "run", "--project", project, "python", "map_defaults_test.py")
	})

	t.Run("rust", func(t *testing.T) {
		cargoPath, err := exec.LookPath("cargo")
		if err != nil {
			t.Skip("cargo not available; skipping the Rust empty map default check")
		}
		out, err := rustgen.Generate(schema, rustgen.Options{SchemaName: "map-defaults"})
		if err != nil {
			t.Fatal(err)
		}
		tempRoot := testpaths.TempDir(t)
		dir := filepath.Join(tempRoot, "map-defaults")
		if err := rustgen.SetLocalPaths(out, testpaths.Local(t), dir); err != nil {
			t.Fatal(err)
		}
		if err := rustgen.WriteTypes(out, dir); err != nil {
			t.Fatal(err)
		}
		// The serde type and the validating parse both read each document.
		write(t, dir, "tests/map_defaults.rs", fmt.Sprintf(`use %s::validators::parse_settings;
use %s::Settings;
use superschematic_schema_runtime::UnknownFields::Allow;

fn both(document: &str) -> [Settings; 2] {
    [
        serde_json::from_str(document).expect("the serde type reads the document"),
        parse_settings(serde_json::from_str(document).unwrap(), Allow).expect("the parse reads the document"),
    ]
}

#[test]
fn absent_maps_are_empty() {
    for value in both(r#"%s"#) {
        assert!(value.labels.is_empty() && value.limits.is_empty(), "{value:?}");
    }
}

#[test]
fn stated_maps_are_kept() {
    for value in both(r#"%s"#) {
        assert_eq!(value.labels["k"], "v");
        assert_eq!(value.limits["x"].max, 1.0);
    }
}

#[test]
fn a_map_without_a_default_is_required() {
    assert!(serde_json::from_str::<Settings>(r#"%s"#).is_err());
    assert!(parse_settings(serde_json::from_str(r#"%s"#).unwrap(), Allow).is_err());
}
`, strings.ReplaceAll(out.CrateName, "-", "_"), strings.ReplaceAll(out.CrateName, "-", "_"), emptyMapAbsent, emptyMapStated, emptyMapMissing, emptyMapMissing))
		targetDir := os.Getenv("CARGO_TARGET_DIR")
		if targetDir == "" {
			targetDir = filepath.Join(tempRoot, "target")
		}
		run(t, dir, []string{"CARGO_TARGET_DIR=" + targetDir}, cargoPath, "test", "--quiet", "--test", "map_defaults")
	})
}
