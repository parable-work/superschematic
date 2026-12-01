package registrytest_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader"
	"github.com/parable-work/superschematic/internal/registry"
	"github.com/parable-work/superschematic/internal/registry/registrytest"
	"github.com/parable-work/superschematic/internal/testpaths"
	"github.com/parable-work/superschematic/internal/writer"
	ir "github.com/parable-work/superschematic/ir"
)

// TestAcmeShopYAMLToTSRoundTrip verifies that the in-tree shop-yaml Catalog
// fixture (using @tagged, @meta, and @shelf) round-trips YAML -> IR -> TS -> IR
// with identical normalized IR.
func TestAcmeShopYAMLToTSRoundTrip(t *testing.T) {
	reg := acmeRegistry(t)
	yamlSchema, err := loader.LoadService("testdata/shop-yaml", loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("LoadService(shop-yaml): %v", err)
	}
	want := normalized(t, yamlSchema)

	tsDir := t.TempDir()
	tsProject(t, tsDir)
	writeFiles(t, tsDir, map[string][]byte{
		"schema.config.json": []byte(`{"name": "shop", "kind": "Catalog", "outputs": {"catalog": {"enabled": true}}}`),
	})
	if _, err := writer.WriteServiceFor(yamlSchema, writer.FormatTS, tsDir, reg); err != nil {
		t.Fatalf("WriteServiceFor(ts): %v", err)
	}

	tsBytes, err := os.ReadFile(filepath.Join(tsDir, "src", "product.schema.ts"))
	if err != nil {
		t.Fatal(err)
	}
	for _, snippet := range []string{
		`import { meta, shelf, tagged } from "@acme/schematic";`,
		`@meta({ region: "eu", tiers: [1, 2] })`,
		"@tagged\n",
		"@shelf({ aisle: 3 })",
	} {
		if !strings.Contains(string(tsBytes), snippet) {
			t.Errorf("written TS lacks %q:\n%s", snippet, tsBytes)
		}
	}

	reloaded, err := loader.LoadService(tsDir, loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("reloading generated TS: %v\nsource:\n%s", err, tsBytes)
	}
	if got := normalized(t, reloaded); got != want {
		t.Errorf("IR changed across YAML -> IR -> TS -> IR\nwant:\n%s\ngot:\n%s", want, got)
	}
}

// roundTripExt adds decorators on all four targets (including one sharing a
// name with core @rest and one sharing a name with a local class) to verify
// full YAML -> IR -> TS -> IR compilation and round-trip through tsreader.
type roundTripExt struct{}

func (roundTripExt) Name() string { return "extra" }

func (roundTripExt) Register(r *registry.Registry) error {
	const pkg = "@extra/schematic"
	type extraType struct {
		Rest    bool          `json:"rest,omitempty"`
		AWidget bool          `json:"AWidget,omitempty"`
		Label   string        `json:"label,omitempty"`
		Links   []ir.ClassRef `json:"links,omitempty"`
	}
	type extraField struct {
		FeedKey bool         `json:"feedKey,omitempty"`
		Target  *ir.ClassRef `json:"target,omitempty"`
	}
	type extraOpSet struct {
		Quota map[string]any `json:"quota,omitempty"`
	}
	type extraOp struct {
		Trace map[string]any `json:"trace,omitempty"`
	}
	for _, spec := range []registry.DecoratorSpec{
		{
			Name: "rest", Extension: "extra", Packages: []string{pkg}, Target: registry.TargetType,
			Apply: func(n registry.Node, _ []any, _ registry.Site) error {
				return ir.UpdateExtension(n.Type, "extra", func(e *extraType) { e.Rest = true })
			},
		},
		{
			Name: "AWidget", Extension: "extra", Packages: []string{pkg}, Target: registry.TargetType,
			Apply: func(n registry.Node, _ []any, _ registry.Site) error {
				return ir.UpdateExtension(n.Type, "extra", func(e *extraType) { e.AWidget = true })
			},
		},
		{
			Name: "label", Extension: "extra", Packages: []string{pkg}, Target: registry.TargetType,
			Args: json.RawMessage(`{"type":"string"}`),
			Apply: func(n registry.Node, args []any, _ registry.Site) error {
				var s string
				if err := registry.DecodeArgs(args, &s); err != nil {
					return err
				}
				return ir.UpdateExtension(n.Type, "extra", func(e *extraType) { e.Label = s })
			},
		},
		{
			Name: "links", Extension: "extra", Packages: []string{pkg}, Target: registry.TargetType,
			Args: json.RawMessage(`{"type":"array","items":{"type":"object","required":["class"],"properties":{"class":{"type":"string"}},"additionalProperties":false}}`),
			Apply: func(n registry.Node, args []any, _ registry.Site) error {
				var refs []ir.ClassRef
				if err := registry.DecodeArgs(args, &refs); err != nil {
					return err
				}
				return ir.UpdateExtension(n.Type, "extra", func(e *extraType) { e.Links = refs })
			},
		},
		{
			Name: "feedKey", Extension: "extra", Packages: []string{pkg}, Target: registry.TargetField,
			Apply: func(n registry.Node, _ []any, _ registry.Site) error {
				return ir.UpdateExtension(n.Field, "extra", func(e *extraField) { e.FeedKey = true })
			},
		},
		{
			Name: "target", Extension: "extra", Packages: []string{pkg}, Target: registry.TargetField,
			Args: registry.ClassRefSchema,
			Apply: func(n registry.Node, args []any, _ registry.Site) error {
				name, err := registry.DecodeClassRef(args[0])
				if err != nil {
					return err
				}
				return ir.UpdateExtension(n.Field, "extra", func(e *extraField) { e.Target = &ir.ClassRef{Class: name} })
			},
		},
		{
			Name: "quota", Extension: "extra", Packages: []string{pkg}, Target: registry.TargetOperationSet,
			Args: json.RawMessage(`{"type":"object"}`),
			Apply: func(n registry.Node, args []any, _ registry.Site) error {
				var m map[string]any
				if err := registry.DecodeArgs(args, &m); err != nil {
					return err
				}
				return ir.UpdateExtension(n.OperationSet, "extra", func(e *extraOpSet) { e.Quota = m })
			},
		},
		{
			Name: "trace", Extension: "extra", Packages: []string{pkg}, Target: registry.TargetOperation,
			Args: json.RawMessage(`{"type":"object"}`),
			Apply: func(n registry.Node, args []any, _ registry.Site) error {
				var m map[string]any
				if err := registry.DecodeArgs(args, &m); err != nil {
					return err
				}
				return ir.UpdateExtension(n.Field, "extra", func(e *extraOp) { e.Trace = m })
			},
		},
	} {
		if err := r.RegisterDecorator(spec); err != nil {
			return err
		}
	}
	return nil
}

// TestAllFourTargetsAndCollisionsRoundTripYAMLToTSToIR exercises an API
// service authored in YAML across two files with extension decorators on all
// four targets (type, field, operation set, operation), local and sibling
// ClassRef ordering and imports, cross-service ClassRef imports, and aliased
// extension decorators colliding with both a core decorator (@rest) and a
// local class (AWidget). The emitted TypeScript compiles and reloads through
// tsreader to the exact same IR.
func TestAllFourTargetsAndCollisionsRoundTripYAMLToTSToIR(t *testing.T) {
	n := naming.Default()
	n.AuthProvider = sessionauth.Name
	reg := registry.New(n)
	if err := generator.RegisterCore(reg); err != nil {
		t.Fatal(err)
	}
	if err := reg.Use(registrytest.Acme{}, roundTripExt{}); err != nil {
		t.Fatal(err)
	}
	if err := reg.Finalize(); err != nil {
		t.Fatal(err)
	}

	const apiConfig = `{"name": "shop-api", "kind": "API", "dependencies": [{"name": "depot", "kind": "General"}], "outputs": {}}`
	yamlDir := t.TempDir()
	writeFiles(t, yamlDir, map[string][]byte{
		"schema.config.json": []byte(apiConfig),
		"src/sibling.schema.yaml": []byte(`types:
  SiblingNote:
    name: SiblingNote
    role: EmbeddedStruct
    fields:
      - name: text
        typeRef: { name: string }
        required: true
`),
		"src/api.schema.yaml": []byte(`imports:
  - package: "@schemas/depot"
    types: [Warehouse]
types:
  AWidget:
    name: AWidget
    role: EmbeddedStruct
    extensions:
      acme:
        tagged: true
        pairsWith: { class: ZAccessory }
        meta: { region: eu, storedIn: [{ class: Warehouse }] }
      extra:
        rest: true
        AWidget: true
        label: primary
        links: [{ class: SiblingNote }, { class: ZAccessory }]
    fields:
      - name: code
        typeRef: { name: string }
        required: true
        extensions:
          extra:
            feedKey: true
            target: { class: ZFieldRef }
  ZAccessory:
    name: ZAccessory
    role: EmbeddedStruct
    fields:
      - name: name
        typeRef: { name: string }
        required: true
  ZFieldRef:
    name: ZFieldRef
    role: EmbeddedStruct
    fields:
      - name: id
        typeRef: { name: string }
        required: true
operationSets:
  - name: Widgets
    extensions:
      acme:
        audited: true
      extra:
        quota: { rpm: 120 }
    operations:
      - name: getWidget
        typeRef: { name: AWidget }
        required: true
        httpMethod: GET
        restPath: /widgets
        extensions:
          acme:
            audited: true
          extra:
            trace: { sample: 0.5 }
`),
	})

	yamlSchema, err := loader.LoadService(yamlDir, loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("LoadService(yaml): %v", err)
	}
	want := normalized(t, yamlSchema)

	tsRoot := t.TempDir()
	depot := filepath.Join(tsRoot, "depot")
	writeFiles(t, depot, map[string][]byte{
		"package.json": []byte(`{"name": "@schemas/depot", "private": true}`),
		"src/index.ts": []byte("export abstract class Warehouse {\n  name: string;\n}\n"),
	})
	extraPkg := filepath.Join(tsRoot, "extra-schematic")
	writeFiles(t, extraPkg, map[string][]byte{
		"package.json": []byte(`{"name": "@extra/schematic", "private": true}`),
		"src/index.ts": []byte(`const noop: ClassDecorator = () => {};
export const rest: ClassDecorator = noop;
export const AWidget: ClassDecorator = noop;
export function label(_v: string): ClassDecorator { return noop; }
export function links(_classes: readonly (abstract new (...args: never[]) => unknown)[]): ClassDecorator { return noop; }
export const feedKey: PropertyDecorator = () => {};
export function target(_c: abstract new (...args: never[]) => unknown): PropertyDecorator { return () => {}; }
export function quota(_cfg: Record<string, unknown>): ClassDecorator { return noop; }
export function trace(_cfg: Record<string, unknown>): MethodDecorator { return () => {}; }
`),
	})

	tsDir := filepath.Join(tsRoot, "shop-api")
	tsProject(t, tsDir)
	repoRoot := testpaths.RepoRoot(t)
	addTSPath(t, tsDir, "@superschematic/api", filepath.Join(repoRoot, "packages", "api", "src", "index.ts"))
	addTSPath(t, tsDir, "@schemas/depot", filepath.Join(depot, "src", "index.ts"))
	addTSPath(t, tsDir, "@extra/schematic", filepath.Join(extraPkg, "src", "index.ts"))
	writeFiles(t, tsDir, map[string][]byte{"schema.config.json": []byte(apiConfig)})

	if _, err := writer.WriteServiceFor(yamlSchema, writer.FormatTS, tsDir, reg); err != nil {
		t.Fatalf("WriteServiceFor(ts): %v", err)
	}

	apiTS, err := os.ReadFile(filepath.Join(tsDir, "src", "api.schema.ts"))
	if err != nil {
		t.Fatal(err)
	}
	for _, wantSnippet := range []string{
		`import { audited, meta, pairsWith, tagged } from "@acme/schematic";`,
		`import { AWidget as extraAWidget, feedKey, label, links, quota, rest as extraRest, target, trace } from "@extra/schematic";`,
		`import { Warehouse } from "@schemas/depot";`,
		`import { SiblingNote } from "./sibling.schema";`,
		`@extraAWidget`,
		`@extraRest`,
		`@label("primary")`,
		`@links([SiblingNote, ZAccessory])`,
		`@target(ZFieldRef)`,
		`@rest(HttpMethod.GET, "/widgets")`,
	} {
		if !strings.Contains(string(apiTS), wantSnippet) {
			t.Errorf("api.schema.ts lacks %q:\n%s", wantSnippet, apiTS)
		}
	}

	reloaded, err := loader.LoadService(tsDir, loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("reloading generated TS: %v\nsource:\n%s", err, apiTS)
	}
	if got := normalized(t, reloaded); got != want {
		t.Errorf("IR changed across YAML -> IR -> TS -> IR\nwant:\n%s\ngot:\n%s", want, got)
	}
}
