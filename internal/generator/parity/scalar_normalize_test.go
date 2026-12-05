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
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/pygen"
	"github.com/parable-work/superschematic/internal/generator/rustgen"
	"github.com/parable-work/superschematic/internal/generator/tsgen"
	"github.com/parable-work/superschematic/internal/generator/typegen"
	"github.com/parable-work/superschematic/internal/loader"
	"github.com/parable-work/superschematic/internal/testpaths"
)

const scalarNormalizeSchemaJSON = `{
  "scalars": {
    "Design.Color": { "name": "Design.Color", "languagePrimitive": "string" },
    "Contact.Email": { "name": "Contact.Email", "languagePrimitive": "string" },
    "Contact.PhoneNumber": { "name": "Contact.PhoneNumber", "languagePrimitive": "string" },
    "File.MediaType": { "name": "File.MediaType", "languagePrimitive": "string" },
    "Temporal.LocalDateTime": { "name": "Temporal.LocalDateTime", "languagePrimitive": "string" },
    "Temporal.Period": { "name": "Temporal.Period", "languagePrimitive": "string" }
  },
  "unions": {
    "SwatchChoice": {
      "name": "SwatchChoice",
      "types": ["HexSwatch", "NamedSwatch"]
    }
  },
  "types": {
    "HexSwatch": {
      "name": "HexSwatch",
      "role": "EmbeddedStruct",
      "jsonField": true,
      "fields": [
        { "name": "kind", "typeRef": { "name": "string" }, "required": true, "internalMetadata": true, "default": "hex" },
        { "name": "color", "typeRef": { "name": "Design.Color" }, "required": true }
      ]
    },
    "NamedSwatch": {
      "name": "NamedSwatch",
      "role": "EmbeddedStruct",
      "jsonField": true,
      "fields": [
        { "name": "kind", "typeRef": { "name": "string" }, "required": true, "internalMetadata": true, "default": "named" },
        { "name": "label", "typeRef": { "name": "string" }, "required": true },
        { "name": "color", "typeRef": { "name": "Design.Color" } }
      ]
    },
    "Theme": {
      "name": "Theme",
      "role": "EmbeddedStruct",
      "jsonField": true,
      "fields": [
        { "name": "accent", "typeRef": { "name": "Design.Color" }, "required": true },
        { "name": "email", "typeRef": { "name": "Contact.Email" } }
      ]
    },
    "Palette": {
      "name": "Palette",
      "role": "EmbeddedStruct",
      "jsonField": true,
      "fields": [
        { "name": "primary", "typeRef": { "name": "Design.Color" }, "required": true },
        { "name": "secondary", "typeRef": { "name": "Design.Color" } },
        { "name": "colors", "typeRef": { "name": "Design.Color", "isArray": true }, "required": true },
        { "name": "grid", "typeRef": { "name": "Design.Color", "isArray": true, "isArrayOfArrays": true } },
        { "name": "named", "typeRef": { "name": "Design.Color", "isMap": true }, "required": true },
        { "name": "groups", "typeRef": { "name": "Design.Color", "isMap": true, "isArray": true } },
        { "name": "email", "typeRef": { "name": "Contact.Email" } },
        { "name": "phone", "typeRef": { "name": "Contact.PhoneNumber" } },
        { "name": "mediaType", "typeRef": { "name": "File.MediaType" } },
        { "name": "localAt", "typeRef": { "name": "Temporal.LocalDateTime" } },
        { "name": "period", "typeRef": { "name": "Temporal.Period" } },
        { "name": "theme", "typeRef": { "name": "Theme" } },
        { "name": "swatch", "typeRef": { "name": "SwatchChoice" } }
      ]
    },
    "PatchPaletteInput": {
      "name": "PatchPaletteInput",
      "role": "APIInput",
      "fields": [
        { "name": "primary", "typeRef": { "name": "Design.Color" } },
        { "name": "colors", "typeRef": { "name": "Design.Color", "isArray": true } },
        { "name": "named", "typeRef": { "name": "Design.Color", "isMap": true } }
      ]
    }
  }
}`

const scalarNormalizeMarker = "SCALAR_NORMALIZE "

var scalarNormalizePayload = `{
  "primary": "#ff8800",
  "secondary": "rgb(0, 128, 255)",
  "colors": ["#abc", "red"],
  "grid": [["#00ff00", "#112233"]],
  "named": {"bg": "#ffffff", "fg": "#000"},
  "groups": {"warm": ["#ff0000", "#ff8800"]},
  "email": "  Alice@Example.COM  ",
  "phone": "+1 (415) 555-2671",
  "mediaType": "IMAGE/PNG",
  "localAt": "2026-10-31 09:00",
  "period": "P01Y00M02D",
  "theme": {"accent": "#ff8800", "email": "Bob@Example.ORG"},
  "swatch": {"kind": "hex", "color": "#00aaff"}
}`

var scalarNormalizeWant = `{
  "primary": "#FF8800FF",
  "secondary": "#0080FFFF",
  "colors": ["#AABBCCFF", "#FF0000FF"],
  "grid": [["#00FF00FF", "#112233FF"]],
  "named": {"bg": "#FFFFFFFF", "fg": "#000000FF"},
  "groups": {"warm": ["#FF0000FF", "#FF8800FF"]},
  "email": "alice@example.com",
  "phone": "+14155552671",
  "mediaType": "image/png",
  "localAt": "2026-10-31T09:00:00",
  "period": "P1Y2D",
  "theme": {"accent": "#FF8800FF", "email": "bob@example.org"},
  "swatch": {"kind": "hex", "color": "#00AAFFFF"}
}`

const scalarNormalizeBadPayload = `{"primary": "notcolor", "colors": [], "named": {}}`
const scalarNormalizeBadPeriodPayload = `{"primary": "#ff8800", "colors": [], "named": {}, "period": "not-a-period"}`

const scalarNormalizeInputPayload = `{"primary": "#ff8800", "colors": ["red"], "named": {"a": "#00ff00"}}`
const scalarNormalizeInputWant = `{"primary": "#FF8800FF", "colors": ["#FF0000FF"], "named": {"a": "#00FF00FF"}}`

// TestScalarNormalizationParity generates Go, TypeScript, Python and Rust
// decoders for string-backed scalars with HasCustomNormalize (D107) and
// verifies every language normalizes values to the same canonical form before
// validation, leaves unnormalizable values unchanged so validation reports the
// error, and keeps standalone TypeScript/Rust validators pure.
func TestScalarNormalizationParity(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping generated scalar normalization parity in -short mode")
	}

	serviceDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(serviceDir, "schema.config.json"), []byte(schemaConfigJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(serviceDir, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(serviceDir, "src", "palette.schema.json"), []byte(scalarNormalizeSchemaJSON), 0o644); err != nil {
		t.Fatal(err)
	}
	schema, err := loader.LoadService(serviceDir)
	if err != nil {
		t.Fatalf("load scalar normalize fixture: %v", err)
	}

	fixedClock := codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))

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
	check := func(t *testing.T, output string) {
		t.Helper()
		var line string
		for _, candidate := range strings.Split(output, "\n") {
			if _, rest, ok := strings.Cut(candidate, scalarNormalizeMarker); ok {
				line = rest
			}
		}
		var got map[string]any
		if err := json.Unmarshal([]byte(line), &got); err != nil {
			t.Fatalf("driver printed no result: %v\n%s", err, output)
		}
		var want, wantInput any
		if err := json.Unmarshal([]byte(scalarNormalizeWant), &want); err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal([]byte(scalarNormalizeInputWant), &wantInput); err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got["palette"], want) {
			t.Errorf("palette decoded\n  %v\nwant\n  %v", got["palette"], want)
		}
		if !reflect.DeepEqual(got["input"], wantInput) {
			t.Errorf("input decoded\n  %v\nwant\n  %v", got["input"], wantInput)
		}
	}

	t.Run("go", func(t *testing.T) {
		paths := testpaths.Local(t)
		out, err := typegen.Generate(schema, typegen.Options{
			SchemaName: "scalar-normalize",
			ModulePath: "example.com/schemas/types/go/scalar-normalize",
			Clock:      fixedClock,
		})
		if err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(testpaths.TempDir(t), "scalar-normalize")
		if err := typegen.SetReplacePaths(out, paths, dir); err != nil {
			t.Fatal(err)
		}
		if err := typegen.WriteTypes(out, dir); err != nil {
			t.Fatal(err)
		}
		write(t, dir, "normalize_driver_test.go", fmt.Sprintf(`package %s

import (
	"encoding/json"
	"fmt"
	"testing"
)

func TestNormalizeDriver(t *testing.T) {
	var palette Palette
	if err := json.Unmarshal([]byte(%q), &palette); err != nil {
		t.Fatalf("unmarshal palette: %%v", err)
	}
	if errs := palette.Validate(); errs.HasErrors() {
		t.Fatalf("validate normalized palette: %%v", errs)
	}

	var input PatchPaletteInput
	if err := json.Unmarshal([]byte(%q), &input); err != nil {
		t.Fatalf("unmarshal input: %%v", err)
	}
	if errs := input.Validate(); errs.HasErrors() {
		t.Fatalf("validate normalized input: %%v", errs)
	}

	// superscalar.DesignColor.UnmarshalJSON rejects invalid colors at decode.
	var bad Palette
	if err := json.Unmarshal([]byte(%q), &bad); err == nil {
		t.Fatalf("expected decode error for invalid Design.Color")
	}

	// Temporal.Period has no custom UnmarshalJSON in superscalar; our generated
	// decoder leaves an unnormalizable value unchanged so Validate reports it.
	var badPeriod Palette
	if err := json.Unmarshal([]byte(%q), &badPeriod); err != nil {
		t.Fatalf("unmarshal bad period: %%v", err)
	}
	if badPeriod.Period == nil || string(*badPeriod.Period) != "not-a-period" {
		t.Fatalf("unnormalizable period changed to %%v", badPeriod.Period)
	}
	badPeriodErrs := badPeriod.Validate()
	if !badPeriodErrs.HasErrors() || len(badPeriodErrs.GetFieldErrors("period")) != 1 || badPeriodErrs.GetFieldErrors("period")[0].Validator != "pattern" {
		t.Fatalf("bad period validate = %%v, want period pattern error", badPeriodErrs)
	}

	pJSON, err := json.Marshal(&palette)
	if err != nil {
		t.Fatal(err)
	}
	iJSON, err := json.Marshal(&input)
	if err != nil {
		t.Fatal(err)
	}
	out, err := json.Marshal(map[string]json.RawMessage{"palette": pJSON, "input": iJSON})
	if err != nil {
		t.Fatal(err)
	}
	fmt.Println(%q + string(out))
}
`, out.PackageName, scalarNormalizePayload, scalarNormalizeInputPayload, scalarNormalizeBadPayload, scalarNormalizeBadPeriodPayload, scalarNormalizeMarker))
		tidy := exec.Command("go", "mod", "tidy")
		tidy.Dir = dir
		if output, err := tidy.CombinedOutput(); err != nil {
			t.Skipf("go mod tidy failed (likely offline): %v\n%s", err, output)
		}
		check(t, run(t, dir, nil, "go", "test", "-count=1", "-v", "-run", "TestNormalizeDriver", "."))
	})

	t.Run("typescript", func(t *testing.T) {
		bunPath, err := exec.LookPath("bun")
		if err != nil {
			testpaths.RequireOrSkipTS(t, "bun not available for TypeScript scalar normalization parity")
		}
		paths := testpaths.Local(t)
		out, err := tsgen.Generate(schema, tsgen.Options{
			SchemaName: "scalar-normalize",
			Clock:      fixedClock,
		})
		if err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(testpaths.TempDir(t), "scalar-normalize")
		if err := tsgen.SetScalarLibSpec(out, paths, dir); err != nil {
			t.Fatal(err)
		}
		if err := tsgen.WriteTypes(out, dir); err != nil {
			t.Fatal(err)
		}
		write(t, dir, "normalize_driver.ts", fmt.Sprintf(`import {
  parsePaletteFromJSON,
  parsePaletteJson,
  validatePalette,
} from './validators/types/palette';
import {
  parsePatchPaletteInputFromJSON,
  parsePatchPaletteInputJson,
} from './validators/types/patchpaletteinput';
import { ParseError } from './validators/errors';
declare const console: { log(text: string): void };

const payload = %q;
const inputPayload = %q;
const badPayload = %q;

const parsed = parsePaletteJson(payload);
const fromJSON = parsePaletteFromJSON(JSON.parse(payload));
if (JSON.stringify(parsed) !== JSON.stringify(fromJSON)) {
  throw new Error('parsePaletteJson and parsePaletteFromJSON disagree: ' + JSON.stringify(parsed) + ' vs ' + JSON.stringify(fromJSON));
}

const parsedInput = parsePatchPaletteInputJson(inputPayload);
const inputFromJSON = parsePatchPaletteInputFromJSON(JSON.parse(inputPayload));
if (JSON.stringify(parsedInput) !== JSON.stringify(inputFromJSON)) {
  throw new Error('parsePatchPaletteInputJson and parsePatchPaletteInputFromJSON disagree');
}

// Standalone validatePalette stays pure and rejects unnormalized #ff8800.
const rawObj = JSON.parse(payload);
const pureResult = validatePalette(rawObj);
if (pureResult === true || !('primary' in pureResult)) {
  throw new Error('validatePalette must stay pure and reject unnormalized #ff8800');
}
if (rawObj.primary !== '#ff8800') {
  throw new Error('validatePalette mutated its input');
}

// Unnormalizable input fails validation with pattern error.
let sawBadError = false;
try {
  parsePaletteJson(badPayload);
} catch (err) {
  if (err instanceof ParseError && err.errors && 'primary' in err.errors) {
    sawBadError = true;
  }
}
if (!sawBadError) {
  throw new Error('bad palette must throw ParseError with primary field error');
}

console.log(%q + JSON.stringify({ palette: parsed, input: parsedInput }));
`, scalarNormalizePayload, scalarNormalizeInputPayload, scalarNormalizeBadPayload, scalarNormalizeMarker))
		install := exec.Command(bunPath, "install")
		install.Dir = dir
		if output, err := install.CombinedOutput(); err != nil {
			testpaths.RequireOrSkipTS(t, fmt.Sprintf("bun install failed (likely offline): %v\n%s", err, output))
		}
		run(t, dir, nil, bunPath, "x", "tsc", "--noEmit")
		check(t, run(t, dir, nil, bunPath, "run", "normalize_driver.ts"))
	})

	t.Run("python", func(t *testing.T) {
		uvPath, err := exec.LookPath("uv")
		if err != nil {
			t.Skip("uv not available; skipping Python scalar normalization parity")
		}
		project := filepath.Join(testpaths.RepoRoot(t), "runtime", "schema", "python")
		probe := exec.Command(uvPath, "run", "--project", project, "python", "-c", "import pydantic, superscalar")
		if output, err := probe.CombinedOutput(); err != nil {
			t.Skipf("runtime/schema/python environment lacks pydantic or superscalar: %v\n%s", err, output)
		}
		out, err := pygen.Generate(schema, pygen.Options{
			SchemaName: "scalar-normalize",
			Clock:      fixedClock,
		})
		if err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		if err := pygen.WriteTypes(out, dir); err != nil {
			t.Fatal(err)
		}
		write(t, dir, "normalize_driver.py", fmt.Sprintf(`import json
import sys
sys.path.insert(0, %q)
from %s import Palette, PatchPaletteInput

palette = Palette.model_validate_json(%q)
inp = PatchPaletteInput.model_validate_json(%q)

print(%q + json.dumps({
    "palette": palette.model_dump(mode="json", by_alias=True),
    "input": inp.model_dump(mode="json", by_alias=True, exclude_none=True),
}))
`, dir, out.PythonModuleName, scalarNormalizePayload, scalarNormalizeInputPayload, scalarNormalizeMarker))
		check(t, run(t, dir, nil, uvPath, "run", "--project", project, "python", "normalize_driver.py"))
	})

	t.Run("rust", func(t *testing.T) {
		cargoPath, err := exec.LookPath("cargo")
		if err != nil {
			t.Skip("cargo not available; skipping Rust scalar normalization parity")
		}
		out, err := rustgen.Generate(schema, rustgen.Options{
			SchemaName: "scalar-normalize",
			Clock:      fixedClock,
		})
		if err != nil {
			t.Fatal(err)
		}
		tempRoot := testpaths.TempDir(t)
		dir := filepath.Join(tempRoot, "scalar-normalize")
		if err := rustgen.SetLocalPaths(out, testpaths.Local(t), dir); err != nil {
			t.Fatal(err)
		}
		if err := rustgen.WriteTypes(out, dir); err != nil {
			t.Fatal(err)
		}
		crate := strings.ReplaceAll(out.CrateName, "-", "_")
		write(t, dir, "tests/normalize_driver.rs", fmt.Sprintf(`use serde_json::{json, Value};
use superschematic_schema_runtime::{ParseError, UnknownFields};
use %s::validators;

#[test]
fn driver() {
    let payload: Value = serde_json::from_str(%q).unwrap();
    let input_payload: Value = serde_json::from_str(%q).unwrap();
    let bad_payload: Value = serde_json::from_str(%q).unwrap();

    // Standalone validate_palette stays pure and rejects unnormalized #ff8800.
    let pure_errors = validators::validate_palette(&payload);
    assert!(pure_errors.get("primary").is_some(), "validate_palette must stay pure");

    let palette = validators::parse_palette(payload.clone(), UnknownFields::Refuse).unwrap();
    let palette_bytes = validators::parse_palette_bytes(%q.as_bytes(), UnknownFields::Refuse).unwrap();
    assert_eq!(serde_json::to_value(&palette).unwrap(), serde_json::to_value(&palette_bytes).unwrap());

    let input = validators::parse_patch_palette_input(input_payload.clone(), UnknownFields::Refuse).unwrap();
    let input_bytes = validators::parse_patch_palette_input_bytes(%q.as_bytes(), UnknownFields::Refuse).unwrap();
    assert_eq!(serde_json::to_value(&input).unwrap(), serde_json::to_value(&input_bytes).unwrap());

    match validators::parse_palette(bad_payload, UnknownFields::Refuse) {
        Err(ParseError::Invalid(errs)) => {
            let flat = errs.flatten();
            let primary = flat.get("primary").expect("primary error");
            assert_eq!(primary[0].validator, "pattern");
        }
        other => panic!("expected Invalid for bad palette, got {other:?}"),
    }

    let out = json!({
        "palette": serde_json::to_value(&palette).unwrap(),
        "input": serde_json::to_value(&input).unwrap(),
    });
    println!("%s{}", serde_json::to_string(&out).unwrap());
}
`, crate, scalarNormalizePayload, scalarNormalizeInputPayload, scalarNormalizeBadPayload, scalarNormalizePayload, scalarNormalizeInputPayload, scalarNormalizeMarker))
		targetDir := os.Getenv("CARGO_TARGET_DIR")
		if targetDir == "" {
			targetDir = filepath.Join(tempRoot, "target")
		}
		check(t, run(t, dir, []string{"CARGO_TARGET_DIR=" + targetDir}, cargoPath, "test", "--quiet", "--test", "normalize_driver", "--", "--nocapture"))
	})
}
