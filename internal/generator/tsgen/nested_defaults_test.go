package tsgen

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	ir "github.com/parable-work/superschematic/ir"
)

const (
	nestedDefaultsService = "nested-defaults"
	nestedDefaultsShared  = "nested-defaults-shared"
)

// nestedDefaultsSchemas returns a schema whose Request nests objects that
// declare a @default in every shape a validator walks, and the dependency
// schema one of them comes from:
//
//   - Toolbox, a single nested object, whose items are a list of Tool;
//   - Tool as a list item, a map value and an item of a list of lists;
//   - Request itself, as its own parent;
//   - StrictNote, a @strictJSON type;
//   - Badge, a type of the dependency schema;
//   - Choice, a union that picks its member by shape, single, in a list
//     and in a map of lists;
//   - Plain, a type with no default.
//
// StrictRequest is a @strictJSON type and Loose an @allowUnknownFields one
// that nest the same types, and Step holds Outcome, a variant union, whose
// member its kind names.
func nestedDefaultsSchemas() (shared, schema *ir.Schema) {
	text := func(value string) *string { return &value }
	field := func(name, typeName string, required bool) *ir.FieldDef {
		return &ir.FieldDef{Name: name, TypeRef: ir.TypeRef{Name: typeName}, Required: required}
	}
	defaulted := func(name, typeName, value string) *ir.FieldDef {
		return &ir.FieldDef{Name: name, TypeRef: ir.TypeRef{Name: typeName}, Required: true, Default: text(value)}
	}
	object := func(s *ir.Schema, name string, fields ...*ir.FieldDef) *ir.TypeDef {
		def := &ir.TypeDef{Name: name, Role: ir.RoleEmbeddedStruct, Fields: fields}
		s.Types[name] = def
		return def
	}

	shared = ir.NewSchema(nestedDefaultsShared, ir.SchemaKindGeneral)
	object(shared, "Badge", field("label", "string", true), defaulted("tone", "string", "plain"))

	schema = ir.NewSchema(nestedDefaultsService, ir.SchemaKindGeneral)
	schema.Imports = []ir.Import{{Package: "@schemas/" + nestedDefaultsShared, Types: []string{"Badge"}}}
	schema.Enums["Surface"] = &ir.EnumDef{Name: "Surface", Values: []ir.EnumValueDef{
		{Name: "Workspace", SerializedAs: "workspace"},
		{Name: "Direct", SerializedAs: "direct"},
	}}
	object(schema, "Tool", field("name", "string", true), defaulted("mode", "string", "auto"))
	object(schema, "Toolbox",
		defaulted("surface", "Surface", "workspace"),
		&ir.FieldDef{Name: "items", TypeRef: ir.TypeRef{Name: "Tool", IsArray: true}, Required: true},
	)
	object(schema, "StrictNote", field("text", "string", true), defaulted("tone", "string", "plain")).StrictJSON = true
	object(schema, "Plain", field("text", "string", true))
	object(schema, "Fast", field("speed", "number", true), defaulted("boost", "boolean", "true"))
	object(schema, "Slow", field("delay", "number", true), defaulted("mode", "string", "lazy"))
	schema.Unions["Choice"] = &ir.UnionDef{Name: "Choice", Types: []string{"Fast", "Slow"}}
	nested := func() []*ir.FieldDef {
		return []*ir.FieldDef{
			field("toolbox", "Toolbox", true),
			{Name: "tools", TypeRef: ir.TypeRef{Name: "Tool", IsArray: true}},
			{Name: "byName", TypeRef: ir.TypeRef{Name: "Tool", IsMap: true}},
			{Name: "groups", TypeRef: ir.TypeRef{Name: "Choice", IsMap: true, IsArray: true}},
			{Name: "grid", TypeRef: ir.TypeRef{Name: "Tool", IsArray: true, IsArrayOfArrays: true}},
			field("note", "StrictNote", false),
			field("badge", "Badge", false),
			field("choice", "Choice", false),
			{Name: "choices", TypeRef: ir.TypeRef{Name: "Choice", IsArray: true}},
			field("plain", "Plain", false),
		}
	}
	object(schema, "Request", append([]*ir.FieldDef{
		defaulted("surface", "Surface", "workspace"),
		field("parent", "Request", false),
	}, nested()...)...)
	object(schema, "StrictRequest", nested()...).StrictJSON = true
	object(schema, "Loose", append([]*ir.FieldDef{defaulted("level", "number", "1")}, nested()...)...).AllowUnknownFields = true

	object(schema, "QuickOutcome", defaulted("score", "number", "1"))
	object(schema, "SlowOutcome", field("reason", "string", true), defaulted("retries", "number", "3"))
	schema.Unions["Outcome"] = &ir.UnionDef{
		Name:  "Outcome",
		Types: []string{"QuickOutcome", "SlowOutcome"},
		By:    "kind",
		Arms:  map[string]string{"quick": "QuickOutcome", "slow": "SlowOutcome"},
	}
	object(schema, "Step", field("kind", "string", true), field("outcome", "Outcome", false))
	return shared, schema
}

// TestApplyDefaultsGeneratedShape checks the text of the validators the
// nested defaults schema generates: every type's module exports
// apply<Type>Defaults; a type's own defaults and its nested values are
// filled by the same statements in parse<Type>Input and in
// apply<Type>Defaults; each nested shape calls the nested type's
// apply<Nested>Defaults, imported beside its validator, from the dependency
// package for a type it declares; and a type with no default at any depth
// returns its input and is never called.
func TestApplyDefaultsGeneratedShape(t *testing.T) {
	shared, schema := nestedDefaultsSchemas()
	output, err := Generate(schema, Options{
		SchemaName:   nestedDefaultsService,
		Dependencies: map[string]*ir.Schema{nestedDefaultsShared: shared},
		Clock:        codegen.FixedClock(time.Unix(0, 0).UTC()),
	})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	if err := WriteTypes(output, dir); err != nil {
		t.Fatal(err)
	}
	read := func(rel string) string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	sharedValidators := naming.Default().NpmTypesPackage(nestedDefaultsShared) + "/validators"

	request := read("validators/types/request.ts")
	// Each statement is written twice: in parseRequestInput and in
	// applyRequestDefaults.
	for _, statement := range []string{
		`candidate["surface"] = "workspace" as Surface;`,
		`candidate["toolbox"] = applyToolboxDefaults(candidate["toolbox"]);`,
		`candidate["parent"] = applyRequestDefaults(candidate["parent"]);`,
		`candidate["tools"] = (candidate["tools"] as unknown[]).map((item) => applyToolDefaults(item));`,
		`Object.entries(candidate["byName"] as Record<string, unknown>).map(([key, item]) => [key, applyToolDefaults(item)])`,
		`Array.isArray(items) ? items.map((item) => applyChoiceDefaults(item)) : items,`,
		`Array.isArray(row) ? row.map((item) => applyToolDefaults(item)) : row`,
		`candidate["note"] = applyStrictNoteDefaults(candidate["note"]);`,
		`candidate["badge"] = applyBadgeDefaults(candidate["badge"]);`,
		`candidate["choice"] = applyChoiceDefaults(candidate["choice"]);`,
		`candidate["choices"] = (candidate["choices"] as unknown[]).map((item) => applyChoiceDefaults(item));`,
	} {
		if got := strings.Count(request, statement); got != 2 {
			t.Errorf("request.ts holds %q %d times, want 2", statement, got)
		}
	}
	for _, want := range []string{
		"export function applyRequestDefaults(input: unknown): unknown {",
		"import { parseToolboxFromJSON, validateToolbox, applyToolboxDefaults } from './toolbox';",
		"import { parseBadgeFromJSON, validateBadge, applyBadgeDefaults, normalizeBadgeScalars } from '" + sharedValidators + "';",
		"import { parseChoiceFromJSON, validateChoice, applyChoiceDefaults } from '../unions';",
		// Plain declares no default: its validator is imported without
		// applyPlainDefaults.
		"import { parsePlainFromJSON, validatePlain } from './plain';",
	} {
		if !strings.Contains(request, want) {
			t.Errorf("request.ts lacks %q", want)
		}
	}
	if strings.Contains(request, "applyPlainDefaults") {
		t.Error("request.ts calls applyPlainDefaults, which fills nothing")
	}
	// The defaults are filled before the unknown-field check and the
	// validator.
	input := request[strings.Index(request, "function parseRequestInput("):strings.Index(request, "export function parseRequestJson(")]
	filled := strings.Index(input, `applyToolboxDefaults(candidate["toolbox"])`)
	if unknown, validate := strings.Index(input, "if (strict) {"), strings.Index(input, "validateRequest(typedCandidate)"); filled < 0 || filled > unknown || unknown > validate {
		t.Errorf("parseRequestInput fills nested defaults at %d, checks unknown fields at %d and validates at %d", filled, unknown, validate)
	}

	// A @strictJSON type fills an absent key only, and any other type a
	// null one too.
	if note := read("validators/types/strictnote.ts"); strings.Count(note, `if (candidate["tone"] === undefined) {`) != 2 {
		t.Errorf("strictnote.ts does not fill tone for an absent key alone, twice:\n%s", note)
	}
	if tool := read("validators/types/tool.ts"); strings.Count(tool, `if (candidate["mode"] === undefined || candidate["mode"] === null) {`) != 2 {
		t.Errorf("tool.ts does not fill mode for an absent or null key, twice:\n%s", tool)
	}

	if plain := read("validators/types/plain.ts"); !strings.Contains(plain, "export function applyPlainDefaults(input: unknown): unknown {\n  return input;\n}") {
		t.Errorf("plain.ts's applyPlainDefaults does not return its input:\n%s", plain)
	}

	step := read("validators/types/step.ts")
	if got := strings.Count(step, `candidate["outcome"] = applyOutcomeDefaultsBy(candidate["kind"], candidate["outcome"]);`); got != 2 {
		t.Errorf("step.ts fills its variant field %d times, want 2:\n%s", got, step)
	}
	if want := "import { parseOutcomeFromJSONBy, validateOutcomeBy, applyOutcomeDefaultsBy } from '../unions';"; !strings.Contains(step, want) {
		t.Errorf("step.ts lacks %q", want)
	}

	unions := read("validators/unions.ts")
	for _, want := range []string{
		"import { parseSlowFromJSON, parseSlowJsonNonStrict, applySlowDefaults, normalizeSlowScalars } from './types/slow';",
		"[parseSlowFromJSON, parseSlowJsonNonStrict, applySlowDefaults, normalizeSlowScalars],",
		"export function applyChoiceDefaults(input: unknown): unknown {",
		"export function applyOutcomeDefaults(input: unknown): unknown {",
		"export function applyOutcomeDefaultsBy(by: unknown, input: unknown): unknown {",
	} {
		if !strings.Contains(unions, want) {
			t.Errorf("validators/unions.ts lacks %q", want)
		}
	}
	if strings.Contains(unions, "applyChoiceDefaultsBy") {
		t.Error("validators/unions.ts writes applyChoiceDefaultsBy for a union that is no variant union")
	}
	if index := read("index.ts"); !strings.Contains(index, "  applyBadgeDefaults,\n  normalizeBadgeScalars,\n} from '"+sharedValidators+"/types';") {
		t.Errorf("index.ts does not export the dependency's applyBadgeDefaults:\n%s", index)
	}
}

// TestDefaultedNames checks which names apply<Name>Defaults fills a value
// of: a type with a default, a type or union that reaches one through its
// fields or members, through a loop too, and every name a dependency
// declares. A loop that reaches no default is none.
func TestDefaultedNames(t *testing.T) {
	nestedField := func(typeName string) FieldInfo { return FieldInfo{Name: "f", Type: typeName} }
	output := &ModuleOutput{
		Types: []TypeInfo{
			{Name: "Leaf", HasDefaults: true},
			{Name: "Holder", Fields: []FieldInfo{nestedField("Leaf")}},
			{Name: "Outer", Fields: []FieldInfo{nestedField("Holder")}},
			{Name: "Picks", Fields: []FieldInfo{nestedField("Either")}},
			{Name: "LoopA", Fields: []FieldInfo{nestedField("LoopB")}},
			{Name: "LoopB", Fields: []FieldInfo{nestedField("LoopA"), nestedField("Outer")}},
			{Name: "BareA", Fields: []FieldInfo{nestedField("BareB"), nestedField("BareEither")}},
			{Name: "BareB", Fields: []FieldInfo{nestedField("BareA")}},
			{Name: "Scalar", Fields: []FieldInfo{{Name: "f", Type: "Leaf", IsScalar: true}}},
			{Name: "Foreign", Fields: []FieldInfo{nestedField("Imported")}},
		},
		Unions: []UnionInfo{
			{Name: "Either", Members: []UnionMemberInfo{{Name: "BareA"}, {Name: "Holder"}}},
			{Name: "BareEither", Members: []UnionMemberInfo{{Name: "BareA"}, {Name: "BareB"}}},
			{Name: "ForeignEither", Members: []UnionMemberInfo{{Name: "BareA"}, {Name: "Elsewhere"}}},
		},
	}
	got := defaultedNames(output, map[string]string{"Imported": "pkg/validators"}, map[string]string{"ImportedUnion": "pkg/validators"})
	want := map[string]bool{
		"Leaf": true, "Holder": true, "Outer": true, "Picks": true, "LoopA": true, "LoopB": true,
		"Foreign": true, "Either": true, "ForeignEither": true, "Imported": true, "ImportedUnion": true,
	}
	for _, name := range []string{"Leaf", "Holder", "Outer", "Picks", "LoopA", "LoopB", "BareA", "BareB", "Scalar", "Foreign", "Either", "BareEither", "ForeignEither", "Imported", "ImportedUnion"} {
		if got[name] != want[name] {
			t.Errorf("defaultedNames[%s] = %v, want %v", name, got[name], want[name])
		}
	}
}

// nestedDefaultsProbe is the bun test the nested defaults package runs.
const nestedDefaultsProbe = `import { expect, test } from 'bun:test';
import {
  applyPlainDefaults,
  applyRequestDefaults,
  parseLooseJson,
  parseRequestJson,
  parseRequestJsonNonStrict,
  parseRequestYaml,
  parseRequestYamlNonStrict,
  parseStepJson,
  parseStrictRequestJson,
  validateRequest,
} from './validators';

// errorsOf returns the field errors a parser refuses a document with.
function errorsOf(run: () => unknown): Record<string, unknown> {
  try {
    run();
  } catch (error) {
    return ((error as { errors?: Record<string, unknown> }).errors ?? { thrown: String(error) }) as Record<string, unknown>;
  }
  throw new Error('the document was accepted');
}

const toolbox = { surface: 'workspace', items: [] };

test('a nested object that leaves out a defaulted field is filled', () => {
  for (const parse of [parseRequestJson, parseRequestJsonNonStrict, parseRequestYaml, parseRequestYamlNonStrict]) {
    expect(parse('{"toolbox":{"items":[{"name":"a"}]}}') as unknown).toEqual({
      surface: 'workspace',
      toolbox: { surface: 'workspace', items: [{ name: 'a', mode: 'auto' }] },
    });
  }
});

test('every nested shape is filled', () => {
  const parsed = parseRequestJson({
    toolbox: { items: [] },
    tools: [{ name: 'a' }, { name: 'b', mode: 'manual' }],
    byName: { k: { name: 'c' } },
    groups: { g: [{ delay: 2 }, { speed: 1, boost: false }], empty: [] },
    grid: [[{ name: 'e' }], []],
    note: { text: 'n' },
    badge: { label: 'l' },
    plain: { text: 'p' },
  });
  expect(parsed as unknown).toEqual({
    surface: 'workspace',
    toolbox,
    tools: [{ name: 'a', mode: 'auto' }, { name: 'b', mode: 'manual' }],
    byName: { k: { name: 'c', mode: 'auto' } },
    groups: { g: [{ delay: 2, mode: 'lazy' }, { speed: 1, boost: false }], empty: [] },
    grid: [[{ name: 'e', mode: 'auto' }], []],
    note: { text: 'n', tone: 'plain' },
    badge: { label: 'l', tone: 'plain' },
    plain: { text: 'p' },
  });
});

test('a type nested in itself is filled at every depth', () => {
  const parsed = parseRequestJson('{"toolbox":{"items":[]},"parent":{"toolbox":{"items":[]},"parent":{"toolbox":{"items":[{"name":"a"}]}}}}');
  expect(parsed as unknown).toEqual({
    surface: 'workspace',
    toolbox,
    parent: {
      surface: 'workspace',
      toolbox,
      parent: { surface: 'workspace', toolbox: { surface: 'workspace', items: [{ name: 'a', mode: 'auto' }] } },
    },
  });
});

test('a stated value is kept', () => {
  const parsed = parseRequestJson('{"surface":"direct","toolbox":{"surface":"direct","items":[{"name":"a","mode":"manual"}]},"note":{"text":"n","tone":"warm"}}');
  expect(parsed as unknown).toEqual({
    surface: 'direct',
    toolbox: { surface: 'direct', items: [{ name: 'a', mode: 'manual' }] },
    note: { text: 'n', tone: 'warm' },
  });
});

test('a null takes the default, except in a @strictJSON type', () => {
  const parsed = parseRequestJson('{"surface":null,"toolbox":{"surface":null,"items":[{"name":"a","mode":null}]}}');
  expect(parsed as unknown).toEqual({ surface: 'workspace', toolbox: { surface: 'workspace', items: [{ name: 'a', mode: 'auto' }] } });
  expect(errorsOf(() => parseRequestJson('{"toolbox":{"items":[]},"note":{"text":"n","tone":null}}'))).toEqual({
    note: { tone: [{ validator: 'required', message: 'required field' }] },
  });
});

test('a field without a default is still required in a nested object', () => {
  expect(errorsOf(() => parseRequestJson('{"toolbox":{"items":[{}]},"byName":{"k":{}}}'))).toEqual({
    toolbox: { 'items[0]': { name: [{ validator: 'required', message: 'required field' }] } },
    'byName.k': { name: [{ validator: 'required', message: 'required field' }] },
  });
  expect(Object.keys(errorsOf(() => parseRequestJson('{}')))).toEqual(['toolbox']);
});

test('a value that is no object is refused as before', () => {
  expect(errorsOf(() => parseRequestJson('{"toolbox":5,"tools":["a",null],"byName":{"k":[]}}'))).toEqual({
    toolbox: [{ validator: 'type', message: 'expected an object' }],
    'tools[0]': [{ validator: 'type', message: 'expected an object' }],
    'tools[1]': [{ validator: 'required', message: 'required field' }],
    'byName.k': [{ validator: 'type', message: 'expected an object' }],
  });
});

test('the strict parsers still refuse an unknown field', () => {
  const document = '{"toolbox":{"items":[]},"extra":1}';
  expect(errorsOf(() => parseRequestJson(document))).toEqual({ extra: [{ validator: 'unknown', message: 'unknown field' }] });
  expect(errorsOf(() => parseRequestYaml(document))).toEqual({ extra: [{ validator: 'unknown', message: 'unknown field' }] });
  expect(parseRequestJsonNonStrict(document) as unknown).toEqual({ surface: 'workspace', toolbox, extra: 1 });
  // A nested @strictJSON type refuses its own unknown key, with its default filled.
  expect(errorsOf(() => parseRequestJsonNonStrict('{"toolbox":{"items":[]},"note":{"text":"n","extra":1}}'))).toEqual({
    note: { extra: [{ validator: 'unknown', message: 'unknown field' }] },
  });
});

test('a @strictJSON type fills its nested objects', () => {
  expect(parseStrictRequestJson('{"toolbox":{"items":[{"name":"a"}]},"note":{"text":"n"},"byName":{"k":{"name":"b"}}}') as unknown).toEqual({
    toolbox: { surface: 'workspace', items: [{ name: 'a', mode: 'auto' }] },
    note: { text: 'n', tone: 'plain' },
    byName: { k: { name: 'b', mode: 'auto' } },
  });
  expect(Object.keys(errorsOf(() => parseStrictRequestJson('{"toolbox":{"items":[]},"extra":1}')))).toEqual(['extra']);
});

test('an @allowUnknownFields type drops unknown keys and fills its nested objects', () => {
  expect(parseLooseJson('{"toolbox":{"items":[{"name":"a"}]},"extra":1}') as unknown).toEqual({
    level: 1,
    toolbox: { surface: 'workspace', items: [{ name: 'a', mode: 'auto' }] },
  });
});

test('a union value holds the defaults of the member it is', () => {
  const parsed = parseRequestJson('{"toolbox":{"items":[]},"choice":{"delay":5},"choices":[{"speed":2},{"delay":1,"mode":"eager"}]}');
  expect(parsed as unknown).toEqual({
    surface: 'workspace',
    toolbox,
    choice: { delay: 5, mode: 'lazy' },
    choices: [{ speed: 2, boost: true }, { delay: 1, mode: 'eager' }],
  });
});

test('a variant field holds the defaults of the member its sibling names', () => {
  expect(parseStepJson('{"kind":"slow","outcome":{"reason":"r"}}') as unknown).toEqual({ kind: 'slow', outcome: { reason: 'r', retries: 3 } });
  expect(parseStepJson('{"kind":"quick","outcome":{}}') as unknown).toEqual({ kind: 'quick', outcome: { score: 1 } });
  expect(errorsOf(() => parseStepJson('{"kind":"other","outcome":{"reason":"r"}}'))).toHaveProperty('outcome');
});

test('validateRequest fills nothing', () => {
  const value = { surface: 'workspace', toolbox: { items: [{ name: 'a' }] } };
  expect(validateRequest(value as never)).toEqual({
    toolbox: {
      surface: [{ validator: 'required', message: 'required field' }],
      'items[0]': { mode: [{ validator: 'required', message: 'required field' }] },
    },
  } as never);
  expect(value).toEqual({ surface: 'workspace', toolbox: { items: [{ name: 'a' }] } });
  expect(validateRequest({ surface: 'workspace', toolbox: { surface: 'direct', items: [{ name: 'a', mode: 'auto' }] } } as never)).toBe(true);
});

test('applyRequestDefaults returns a filled copy and leaves its input alone', () => {
  const input = { toolbox: { items: [{ name: 'a' }] }, byName: { k: { name: 'b' } } };
  const before = JSON.stringify(input);
  expect(applyRequestDefaults(input)).toEqual({
    surface: 'workspace',
    toolbox: { surface: 'workspace', items: [{ name: 'a', mode: 'auto' }] },
    byName: { k: { name: 'b', mode: 'auto' } },
  });
  expect(JSON.stringify(input)).toBe(before);
  const list = [input];
  for (const other of [null, undefined, 5, 'text', list]) {
    expect(applyRequestDefaults(other)).toBe(other);
  }
  const plain = { text: 'p' };
  expect(applyPlainDefaults(plain)).toBe(plain);
});
`

// TestNestedDefaultsFilledByParsers generates the nested defaults schema's
// TypeScript package and its dependency's, type-checks both and runs
// nestedDefaultsProbe: parse<Type>Json and its three siblings fill the
// @default values of every nested object, as they fill the document's own,
// in each nested shape, through the type itself, a dependency's type, a
// @strictJSON type, a union and a variant field; a field without a default
// stays required; the strict parsers refuse an unknown field as before;
// and validate<Type> fills nothing.
func TestNestedDefaultsFilledByParsers(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping generated-parser check in -short mode")
	}
	shared, schema := nestedDefaultsSchemas()
	typesRoot, bunPath := buildTSPackages(t, []tsPackageCase{
		{name: nestedDefaultsShared, schema: shared},
		{name: nestedDefaultsService, schema: schema, deps: map[string]*ir.Schema{nestedDefaultsShared: shared}},
	})
	if t.Failed() {
		return
	}
	dir := filepath.Join(typesRoot, nestedDefaultsService)
	if err := os.WriteFile(filepath.Join(dir, "nested_defaults.test.ts"), []byte(nestedDefaultsProbe), 0o644); err != nil {
		t.Fatal(err)
	}
	run := exec.Command(bunPath, "test", "./nested_defaults.test.ts")
	run.Dir = dir
	if out, err := run.CombinedOutput(); err != nil {
		t.Fatalf("nested defaults probe: %v\n%s", err, out)
	}
}
