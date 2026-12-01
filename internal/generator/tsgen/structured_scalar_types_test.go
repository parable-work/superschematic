package tsgen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	ir "github.com/parable-work/superschematic/ir"
)

// writePackage generates a schema's package with n into a temp directory
// and returns a reader of its files, and whether the package has a file.
func writePackage(t *testing.T, schema *ir.Schema, name string, deps map[string]*ir.Schema, n naming.Naming) (read func(rel string) string, exists func(rel string) bool) {
	t.Helper()
	output, err := Generate(schema, Options{SchemaName: name, Dependencies: deps, Naming: n, Clock: codegen.FixedClock(time.Unix(0, 0).UTC())})
	if err != nil {
		t.Fatalf("generate %s: %v", name, err)
	}
	dir := filepath.Join(t.TempDir(), name)
	if err := WriteTypes(output, dir); err != nil {
		t.Fatalf("write %s: %v", name, err)
	}
	read = func(rel string) string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatalf("read %s: %v", rel, err)
		}
		return string(data)
	}
	exists = func(rel string) bool {
		_, err := os.Stat(filepath.Join(dir, filepath.FromSlash(rel)))
		return err == nil
	}
	return read, exists
}

// TestStructuredScalarValidatorImportsItsType: a scalar whose value is a
// JSON object, whose primitive is string and whose TypeScript type is one
// the scalar library declares by name, has that type in its validator's
// signature, so the validator imports it and types/scalars.ts exports it.
// A scalar library of a distribution declares such scalars: a file's or an
// image's metadata. The catalog linked here has none, so the test gives
// Generic.StringMap the type of ScalarMetadata, a name the scalar library
// exports, and the package type-checks against it.
func TestStructuredScalarValidatorImportsItsType(t *testing.T) {
	schema := loadScalarService(t, "structured-type-fixture", []string{"Generic.StringMap"}, "", nil)
	scalar := schema.Scalars["Generic.StringMap"]
	if scalar == nil || scalar.LanguagePrimitive != ir.LanguageString || scalar.StructuredJSONType() != "object" {
		t.Fatalf("Generic.StringMap is not a JSON object scalar over a string: %+v", scalar)
	}
	scalar.TypeMappings["typescript"] = "ScalarMetadata"
	// The scalar library's parser returns a string map, not the type named
	// here, so the validator alone is generated.
	scalar.HasCustomParse, scalar.HasCustomNormalize = false, false

	read, _ := writePackage(t, schema, "structured-type-fixture", nil, naming.Naming{})
	validator := read("validators/scalars/generic_string_map.ts")
	for _, want := range []string{
		"import type { ScalarMetadata } from 'superscalar/scalars';",
		"export function validateGenericStringMap(\n  value: ScalarMetadata | null | undefined\n): ScalarValidationResult {",
	} {
		if !strings.Contains(validator, want) {
			t.Errorf("validators/scalars/generic_string_map.ts lacks %q:\n%s", want, validator)
		}
	}
	if scalars := read("types/scalars.ts"); !strings.Contains(scalars, "export type { ScalarMetadata } from 'superscalar/scalars';") {
		t.Errorf("types/scalars.ts does not export the scalar's type:\n%s", scalars)
	}

	output, err := Generate(schema, Options{SchemaName: "structured-type-fixture"})
	if err != nil {
		t.Fatal(err)
	}
	// tsc refuses a signature that names a type the module does not import.
	runGeneratedPackageScript(t, output, `
import type { ScalarMetadata } from './types';
import { validateGenericStringMap, validateGenericStringMapRequired } from './validators/scalars/generic_string_map';

const absent: ScalarMetadata | null = null;
if (!validateGenericStringMap(absent)[0]) throw new Error('an optional null is refused');
if (validateGenericStringMapRequired(absent)[0]) throw new Error('a required null is accepted');
`)
}

// TestDateTimeMapParserIsTyped: parse<Type>FromJSON reads each value of a
// map of date-times as a Date and gives an entry without a value the type
// the map's values have: null in an optional map, whose values may be
// null. The package type-checks, which it did not while the parser handed
// the entry's untyped value through.
func TestDateTimeMapParserIsTyped(t *testing.T) {
	schema := loadScalarService(t, "date-maps", []string{"Temporal.DateTime"}, "Stamped", []map[string]any{
		{"name": "writtenAt", "typeRef": map[string]any{"name": "Temporal.DateTime", "isMap": true}},
		{"name": "seenAt", "typeRef": map[string]any{"name": "Temporal.DateTime", "isMap": true}, "required": true},
	})
	read, _ := writePackage(t, schema, "date-maps", nil, naming.Naming{})
	if types := read("types/types.ts"); !strings.Contains(types, "writtenAt?: Record<string, TemporalDateTime | null> | null;") || !strings.Contains(types, "seenAt: Record<string, TemporalDateTime>;") {
		t.Fatalf("types/types.ts does not declare the two maps as the test expects:\n%s", types)
	}
	parser := read("validators/types/stamped.ts")
	for _, want := range []string{
		"[k, v != null ? (parseTemporalDateTimeFromLib(v as string) as JSDate) : null]",
		"[k, v != null ? (parseTemporalDateTimeFromLib(v as string) as JSDate) : (v as unknown as JSDate)]",
	} {
		if !strings.Contains(parser, want) {
			t.Errorf("validators/types/stamped.ts lacks %q:\n%s", want, parser)
		}
	}

	output, err := Generate(schema, Options{SchemaName: "date-maps"})
	if err != nil {
		t.Fatal(err)
	}
	runGeneratedPackageScript(t, output, `
import type { Stamped } from './types';
import { parseStampedFromJSON } from './validators/types/stamped';

const when = '2026-01-02T03:04:05Z';
const stamped: Stamped = parseStampedFromJSON({ seenAt: { a: when }, writtenAt: { a: when, b: null } });
const seen: Date = stamped.seenAt.a;
if (!(seen instanceof Date) || seen.toISOString() !== '2026-01-02T03:04:05.000Z') throw new Error('a required map value is not read as a Date');
const written: Date | null | undefined = stamped.writtenAt?.a;
if (!(written instanceof Date)) throw new Error('an optional map value is not read as a Date');
if (stamped.writtenAt?.b !== null) throw new Error('a null map value is not kept as null');
if (parseStampedFromJSON({ seenAt: {} }).writtenAt != null) throw new Error('an absent map is given a value');
`)
}
