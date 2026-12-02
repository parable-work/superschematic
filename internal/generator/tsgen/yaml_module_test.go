package tsgen

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
)

// yamlModuleOn is a naming file with typescript.yaml_package = "yaml".
var yamlModuleOn = naming.Naming{TypeScript: naming.TypeScriptConfig{YAMLPackage: naming.TypeScriptYAMLPackageYAML}}

// notesSchema is a schema of one object type, Note, with a required text
// field and an optional number.
func notesSchema(name string) *ir.Schema {
	schema := ir.NewSchema(name, ir.SchemaKindGeneral)
	schema.Types["Note"] = &ir.TypeDef{Name: "Note", Role: ir.RoleEmbeddedStruct, Fields: []*ir.FieldDef{
		{Name: "title", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
		{Name: "pages", TypeRef: ir.TypeRef{Name: "number"}},
	}}
	return schema
}

// TestYAMLPackageNamesTheReader: by default a type's validator module
// imports js-yaml's load and the package depends on js-yaml and its types.
// With typescript.yaml_package = "yaml" the package writes
// validators/yaml.ts, the validator module imports its loadYaml, and the
// package depends on yaml at YAMLVersion in place of both: no file of it
// names js-yaml. The rest of the validator module is the same text, and the
// manifest is JSON under either value. A package without object types
// writes no reader.
func TestYAMLPackageNamesTheReader(t *testing.T) {
	manifest := func(read func(string) string) (deps, dev map[string]string) {
		t.Helper()
		var parsed struct {
			Dependencies    map[string]string `json:"dependencies"`
			DevDependencies map[string]string `json:"devDependencies"`
		}
		if err := json.Unmarshal([]byte(read("package.json")), &parsed); err != nil {
			t.Fatalf("package.json is not JSON: %v\n%s", err, read("package.json"))
		}
		return parsed.Dependencies, parsed.DevDependencies
	}
	const jsImport = "import { load as loadYaml } from 'js-yaml';\n"
	const moduleImport = "import { loadYaml } from '../yaml';\n"

	for name, n := range map[string]naming.Naming{
		"no key":  {},
		"js-yaml": {TypeScript: naming.TypeScriptConfig{YAMLPackage: naming.TypeScriptYAMLPackageJSYAML}},
	} {
		read, exists := writePackage(t, notesSchema("notes"), "notes", nil, n)
		if exists("validators/yaml.ts") {
			t.Errorf("%s: the package has validators/yaml.ts", name)
		}
		if validator := read("validators/types/note.ts"); !strings.Contains(validator, jsImport) || strings.Contains(validator, "'../yaml'") {
			t.Errorf("%s: validators/types/note.ts does not import js-yaml's load alone:\n%s", name, validator)
		}
		deps, dev := manifest(read)
		if deps["js-yaml"] != "4.1.1" || dev["@types/js-yaml"] != "4.0.9" {
			t.Errorf("%s: dependencies %v, devDependencies %v; want js-yaml 4.1.1 and @types/js-yaml 4.0.9", name, deps, dev)
		}
		if _, ok := deps["yaml"]; ok {
			t.Errorf("%s: the package depends on yaml: %v", name, deps)
		}
	}

	offRead, _ := writePackage(t, notesSchema("notes"), "notes", nil, naming.Naming{})
	read, exists := writePackage(t, notesSchema("notes"), "notes", nil, yamlModuleOn)
	if !exists("validators/yaml.ts") {
		t.Fatal(`yaml_package = "yaml": the package has no validators/yaml.ts`)
	}
	reader := read("validators/yaml.ts")
	for _, want := range []string{"import { parseDocument } from 'yaml';", "export function loadYaml(text: string): unknown {"} {
		if !strings.Contains(reader, want) {
			t.Errorf("validators/yaml.ts lacks %q:\n%s", want, reader)
		}
	}
	// The reader names no type of the yaml package, so it type-checks where
	// the package resolves without its declarations.
	if strings.Contains(reader, "import type") || strings.Count(reader, "from 'yaml'") != 1 {
		t.Errorf("validators/yaml.ts imports more than parseDocument from yaml:\n%s", reader)
	}
	validator := read("validators/types/note.ts")
	if want := strings.Replace(offRead("validators/types/note.ts"), jsImport, moduleImport, 1); validator != want {
		t.Errorf("validators/types/note.ts differs from the default's by more than its import:\n%s\nwant:\n%s", validator, want)
	}
	deps, dev := manifest(read)
	if deps["yaml"] != YAMLVersion {
		t.Errorf("dependencies %v; want yaml %s", deps, YAMLVersion)
	}
	if _, ok := deps["js-yaml"]; ok {
		t.Errorf("the package depends on js-yaml: %v", deps)
	}
	if _, ok := dev["@types/js-yaml"]; ok {
		t.Errorf("the package depends on @types/js-yaml: %v", dev)
	}
	if dev["typescript"] == "" {
		t.Errorf("devDependencies %v lack typescript", dev)
	}
	for _, rel := range []string{"package.json", "index.ts", "validators/index.ts", "validators/types/index.ts", "validators/types/note.ts", "validators/errors.ts", "README.md"} {
		if !exists(rel) {
			continue
		}
		if strings.Contains(read(rel), "js-yaml") {
			t.Errorf("%s names js-yaml:\n%s", rel, read(rel))
		}
	}
	// The manifest's other lines are the default's.
	if got, want := strings.Count(read("package.json"), "\n"), strings.Count(offRead("package.json"), "\n")-1; got != want {
		t.Errorf("package.json has %d lines, want the default's less one, %d:\n%s", got, want, read("package.json"))
	}

	empty := ir.NewSchema("flags", ir.SchemaKindGeneral)
	empty.Enums["Flag"] = &ir.EnumDef{Name: "Flag", Values: []ir.EnumValueDef{{Name: "on"}}}
	_, exists = writePackage(t, empty, "flags", nil, yamlModuleOn)
	if exists("validators/yaml.ts") {
		t.Error("a package without object types writes validators/yaml.ts")
	}
}

// yamlReaderProbe runs the reader of validators/yaml.ts and js-yaml's load
// over the same documents. `same` lists documents both read to one value,
// or both refuse; `differs` lists the ones the reference page names as
// read differently, so a release of either package that moves one fails
// here.
const yamlReaderProbe = `import { expect, test } from 'bun:test';
import { load } from 'js-yaml';
import { loadYaml } from '../notes-yaml/validators/yaml';
import { parseNoteYaml as parseWithJSYAML, parseNoteYamlNonStrict as looseWithJSYAML } from './validators';
import { parseNoteYaml as parseWithYAML, parseNoteYamlNonStrict as looseWithYAML } from '../notes-yaml/validators';

const numbers = [
  '0', '-0', '+0', '00', '007', '0_7', '0_', '_0', '1_', '_1', '1__0', '-1_0', '+1_000_000', '1_000',
  '0b', '0b_', '0b1_', '0b_1', '0b11', '0b12', '-0b101', '+0b1', '0B11',
  '0o', '0o17', '0o17_', '0o_1_7', '0o8', '-0o17', '0O17', '017',
  '0x_1F', '0x1F', '0xfF_', '0xg', '-0x1f', '+0X1F', '0x',
  '1.', '1._', '1_0.5_0', '1_.5', '.5', '._5', '.5_', '-.5', '+.5', '1e3', '1E3', '1e+3', '1e-3', '1.5e3',
  '1_0e3', '1e3_', '1e', 'e3', '-1.5', '+1.5', '1.2.3', '.', '..', '-', '+',
  '.inf', '.Inf', '.INF', '+.inf', '-.inf', '-.Inf', '.iNf', '.nan', '.NaN', '.NAN', '-.nan', '+.nan', '.NAn',
  '0.0', '-0.0', '00.5', '0_0.5', '1_000.000_1', '12e03', '0x1.8', '1_e3', '0e0',
  '9007199254740993', '-9007199254740993', '0x7FFFFFFFFFFFFFFF', '123456789012345678901234567890',
  '1e400', '-1e400', '1e-400', '0.1_', 'infinity', 'NaN', 'Infinity', '1,000', '1 000', '1:20', '190:20:30',
];

const same: string[] = [
  ...numbers.flatMap((n) => ['a: ' + n + '\n', '- ' + n + '\n', 'a: [' + n + ']\n']),
  'a: !!int 0b11\n', 'a: !!int 1_000\n', 'a: !!int "0x1F"\n', 'a: !!float 1_0.5\n', 'a: !!float .inf\n',
  'a: !!int abc\n', 'a: !!float abc\n', 'a: !!int 1.5\n', 'a: !!float 1\n', 'a: !!str 1_000\n',
  '1_000: a\n0b11: b\n1.5: c\ntrue: d\n',
  'a: yes\nb: no\nc: on\nd: off\ne: y\nf: n\n',
  '%YAML 1.1\n---\na: yes\nb: 017\nc: 0o17\nd: 1_000\ne: 0b11\nf: 1:20\n',
  'a: true\nb: False\nc: TRUE\nd: tRue\n',
  'a: ~\nb: null\nc: Null\nd: NULL\ne:\n',
  'base: &b {x: 1, y: 2}\nitem:\n  <<: *b\n  y: 3\n',
  'a: &a {x: 1}\nb: &b {y: 2}\nc:\n  <<: [*a, *b]\n  z: 3\n',
  'x: &x {a: 1}\ny: {a: 2, <<: *x}\n', 'a: <<\n', '<<: {x: 1}\ny: 2\n', 'a: {<<: 1}\n',
  'd: 2024-03-09\n', 'd: 2024-03-09T10:11:12Z\n', 'd: 2024-03-09 10:11:12\n',
  'd: 2024-03-09T10:11:12.123456+05:30\n', 'd: 2024-03-09t10:11:12-08\n', 'd: 2024-03-09T10:11:12.5\n',
  'd: 2024-03-09T10:11:12 +01:00\n', 'd: 2024-03-09T10:11:12.1234Z\n', 'd: 2024-03-09 10:11:12 Z\n',
  'd: 2024-3-9\n', 'd: 2024-03-09 1:2:3\n', "d: '2024-03-09'\n", 'd: 2024-13-45\n', 'd: 0001-01-01\n', 'd: 2024-02-30\n',
  'd: !!timestamp 2024-03-09\n',
  'a: 1\na: 2\n', 'a: !custom 1\n', 'a: 1\n---\nb: 2\n', '---\na: 1\n...\n',
  '%TAG !e! tag:example.com,2000:\n---\na: !e!foo 1\n', 'a: !<tag:yaml.org,2002:str> 1\n',
  'a: &x {k: 1}\nb: *x\n', 'a: *missing\n',
  'a: |\n  line1\n  line2\nb: >\n  folded\n  text\nc: "q\\n\\u00e9"\n', 'a: "\\x41\\t"\n',
  'a: [1, two, 3.0, {k: v}]\n', 'a:\n- 1\n- 2\n',
  'a: !!binary aGVsbG8=\n', 'a: !!str 123\n', 'a: !!bool "true"\n', 'a: !!map {}\n', 'a: !!seq []\n',
  '# only a comment\n', '---\n', 'null\n', '~\n', 'plain\n', '12\n', '- a\n- b\n', '{}\n', '[]\n',
  'a: [1, 2\n', 'a: "unterminated\n', '\ta: 1\n', 'a: 1\n  b: 2\n',
  'a: "yes"\nb: "1"\nc: \'null\'\n', 'a: =\n', 'key with spaces: v\n"quoted key": v\n',
  'a: 1 # comment\nb: "#notcomment"\n', 'a: -\n', 'a: - 1\n', 'é: ü\n',
  '__proto__: {x: 1}\n', 'a: {__proto__: 1}\n',
];

const differs: string[] = [
  '', '   \n',
  'a: !!set {x, y}\n', 'a: !!omap [{x: 1}, {y: 2}]\n', 'a: !!pairs [{x: 1}, {x: 2}]\n',
  'a: !!null ""\n',
  '? [a, b]\n: c\n', '? {k: v}\n: c\n', 'null: c\n', '~: c\n',
];

function shown(value: unknown): unknown {
  if (value instanceof Date) return { $date: Number.isNaN(value.getTime()) ? 'invalid' : value.toISOString() };
  if (value instanceof Uint8Array) return { $bytes: Array.from(value) };
  if (value instanceof Set) return { $set: [...value].map(shown) };
  if (value instanceof Map) return { $map: [...value].map(([key, item]) => [shown(key), shown(item)]) };
  if (typeof value === 'number') {
    if (Number.isNaN(value)) return '$nan';
    if (Object.is(value, -0)) return '$-0';
    if (!Number.isFinite(value)) return value > 0 ? '$inf' : '$-inf';
    return value;
  }
  if (value === undefined) return '$undefined';
  if (Array.isArray(value)) return value.map(shown);
  if (value !== null && typeof value === 'object') {
    const fields: Record<string, unknown> = {};
    for (const key of Object.keys(value)) fields['key:' + key] = shown((value as Record<string, unknown>)[key]);
    return fields;
  }
  return value;
}

function outcome(read: (text: string) => unknown, text: string): string {
  try {
    return JSON.stringify(shown(read(text)));
  } catch {
    return 'refused';
  }
}

test('both readers read each document to one value', () => {
  const moved = same.filter((text) => outcome(load, text) !== outcome(loadYaml, text));
  expect(moved.map((text) => [text, outcome(load, text), outcome(loadYaml, text)])).toEqual([]);
});

test('the documents the reference names differ, and no other', () => {
  const alike = differs.filter((text) => outcome(load, text) === outcome(loadYaml, text));
  expect(alike).toEqual([]);
});

test('js-yaml reads these as numbers, and so does the reader', () => {
  expect(loadYaml('a: 1_000\nb: 0b11\nc: 1_0.5\nd: -.5\n')).toEqual({ a: 1000, b: 3, c: 10.5, d: '-.5' });
  expect(load('a: 1_000\nb: 0b11\nc: 1_0.5\nd: -.5\n')).toEqual({ a: 1000, b: 3, c: 10.5, d: '-.5' });
});

test('parse<Type>Yaml gives one answer under either package', () => {
  const documents = [
    'title: First\n', 'title: First\npages: 12\n', 'title: First\npages: 1_000\n', 'title: First\npages: 0b11\n',
    'title: 1_000\n', 'title: First\npages: twelve\n', 'title: First\nextra: 1\n', 'pages: 3\n',
    'title: yes\n', 'title: 2024-03-09\n', 'title: First\ntitle: Second\n', 'base: &b {title: First}\n<<: *b\n',
    '', '- a\n', 'title: [\n',
  ];
  for (const [withJSYAML, withYAML] of [[parseWithJSYAML, parseWithYAML], [looseWithJSYAML, looseWithYAML]] as const) {
    for (const text of documents) {
      let expected: unknown;
      let refusal: unknown;
      try {
        expected = withJSYAML(text);
      } catch (error) {
        refusal = error;
      }
      if (refusal === undefined) {
        expect(withYAML(text)).toEqual(expected as never);
      } else {
        expect(() => withYAML(text)).toThrow();
      }
    }
  }
  expect(parseWithYAML('title: First\npages: 1_000\n')).toEqual({ title: 'First', pages: 1000 } as never);
  expect(() => parseWithYAML('title: First\nextra: 1\n')).toThrow();
  expect(looseWithYAML('title: First\nextra: 1\n')).toEqual({ title: 'First', extra: 1 } as never);
});
`

// TestYAMLReaderGivesJSYAMLsValues builds a types package under each value
// of typescript.yaml_package, type-checks both, and runs the two readers
// over one list of documents: the reader of validators/yaml.ts gives the
// value js-yaml's load gives, or refuses where it refuses, for all but the
// documents the reference page names; and parse<Type>Yaml gives one answer
// under either package. The package with the reader type-checks from its
// own manifest, which names no js-yaml.
func TestYAMLReaderGivesJSYAMLsValues(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}
	bunPath, err := exec.LookPath("bun")
	if err != nil {
		requireOrSkipTSTooling(t, "bun unavailable")
	}
	paths := testpaths.Local(t)
	tempRoot, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	dirs := map[string]string{}
	for name, n := range map[string]naming.Naming{"notes": {}, "notes-yaml": yamlModuleOn} {
		output, err := Generate(notesSchema(name), Options{SchemaName: name, Naming: n, Clock: codegen.FixedClock(time.Unix(0, 0).UTC())})
		if err != nil {
			t.Fatal(err)
		}
		dir := filepath.Join(tempRoot, "types", "typescript", name)
		if err := SetScalarLibSpec(output, paths, dir); err != nil {
			t.Fatal(err)
		}
		if err := WriteTypes(output, dir); err != nil {
			t.Fatal(err)
		}
		dirs[name] = dir
	}
	if err := (WorkspaceRoot{OutputRoot: tempRoot, Paths: paths}).Write(); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"notes-yaml", "notes"} {
		install := exec.Command(bunPath, "install")
		install.Dir = dirs[name]
		if out, err := install.CombinedOutput(); err != nil {
			requireOrSkipTSTooling(t, "bun install failed (likely offline): "+err.Error()+"\n"+string(out))
		}
		check := exec.Command(bunPath, "x", "tsc", "--noEmit")
		check.Dir = dirs[name]
		if out, err := check.CombinedOutput(); err != nil {
			t.Fatalf("the %s package does not type-check: %v\n%s", name, err, out)
		}
	}
	if err := os.WriteFile(filepath.Join(dirs["notes"], "yaml_reader.test.ts"), []byte(yamlReaderProbe), 0o644); err != nil {
		t.Fatal(err)
	}
	run := exec.Command(bunPath, "test", "./yaml_reader.test.ts")
	run.Dir = dirs["notes"]
	if out, err := run.CombinedOutput(); err != nil {
		t.Fatalf("the two readers: %v\n%s", err, out)
	}
}
