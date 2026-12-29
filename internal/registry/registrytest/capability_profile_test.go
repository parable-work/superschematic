package registrytest_test

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	validator "github.com/santhosh-tekuri/jsonschema/v6"
	yaml "go.yaml.in/yaml/v3"

	"github.com/parable-work/superschematic/generator"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader/schemafile"
	"github.com/parable-work/superschematic/internal/loader/tsreader"
	"github.com/parable-work/superschematic/internal/registry/registrytest"
	"github.com/parable-work/superschematic/internal/testpaths"
	"github.com/parable-work/superschematic/internal/writer"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
)

// curated is an extension that registers a capability profile: everything
// the registry holds when it registers, narrowed by narrow. It is what a
// downstream platform's extension does, in a test's process.
type curated struct {
	narrow func(p *registry.CapabilityProfile)
}

func (curated) Name() string { return "curated" }

func (c curated) Register(r *registry.Registry) error {
	p := registry.CapabilityProfile{
		Name:         "hosted",
		Kinds:        r.Kinds(),
		Decorators:   r.DecoratorNames(),
		TypeWrappers: r.TypeWrapperNames(),
		Behaviors:    r.BehaviorNames(),
		Bundles:      r.BundleNames(),
	}
	if c.narrow != nil {
		c.narrow(&p)
	}
	return r.RegisterCapabilityProfile(p)
}

// uncurated is the curated extension without its profile: a registry that
// links it differs from a curated one by the profile alone.
type uncurated struct{}

func (uncurated) Name() string                      { return "curated" }
func (uncurated) Register(*registry.Registry) error { return nil }

// assemble builds a registry as a binary's cli.New does, with the core's
// own auth provider and the extensions given.
func assemble(t *testing.T, exts ...registry.Extension) *registry.Registry {
	t.Helper()
	n := naming.Default()
	n.AuthProvider = sessionauth.Name
	reg, err := generator.Assemble(n, exts...)
	if err != nil {
		t.Fatal(err)
	}
	return reg
}

// curatedRegistry is a registry whose profile, "hosted", allows everything
// the core holds but what narrow takes out.
func curatedRegistry(t *testing.T, narrow func(p *registry.CapabilityProfile)) *registry.Registry {
	t.Helper()
	return assemble(t, curated{narrow: narrow})
}

// drop returns names without each of gone.
func drop(names []string, gone ...string) []string {
	return slices.DeleteFunc(slices.Clone(names), func(name string) bool { return slices.Contains(gone, name) })
}

// depotSource is a DB schema that uses one construct of each category a
// profile narrows: the bundle Barrier, the behavior Workflow as a field's
// type, the type wrappers Relation and RequiredNull among others, and the
// decorator @index.
const depotSource = `import { Identity } from "superscalar";
import { AutoGenerate, Barrier, HasMany, Relation, Workflow, index, key } from "@superschematic/db";
import { RequiredNull } from "@superschematic/schema";

export abstract class Rollout
  implements
    Barrier<Rollout, {
      rows: "Agent";
      link: "rollout";
      timeoutMs: 300000;
      releasePermission: "rollouts.release";
    }>
{
  @key
  id: AutoGenerate<Identity.UUID>;
  title: string;
  agents: HasMany<Agent>;
}

@index<Agent>(["name"], { name: "name" })
export abstract class Agent {
  @key
  id: AutoGenerate<Identity.UUID>;
  name: string;
  retired: RequiredNull;
  rollout: Relation<Rollout>;
  status: Workflow<{
    states: ["running", "ready", "gone"];
    transitions: [{ from: "running"; to: "ready" }, { from: "running"; to: "gone" }];
    outcomes: { gone: "neutral" };
  }>;
}
`

const depotConfig = `{"name": "depot", "kind": "DB", "outputs": {}}`

// positionOf is the line:col of the first marker in source, as a
// diagnostic writes it.
func positionOf(t *testing.T, source, marker string) string {
	t.Helper()
	at := strings.Index(source, marker)
	if at < 0 {
		t.Fatalf("the source does not hold %q", marker)
	}
	line := strings.Count(source[:at], "\n") + 1
	col := at - strings.LastIndex(source[:at], "\n")
	return fmt.Sprintf("%d:%d", line, col)
}

// depotForms writes the depot schema as a TypeScript service and, from its
// loaded IR, as a JSON and a YAML service, and returns each service's
// directory by its form. The three hold one schema, so a profile is held
// to the same answer from each.
func depotForms(t *testing.T) map[writer.Format]string {
	t.Helper()
	root := testpaths.RepoRoot(t)
	ts := filepath.Join(t.TempDir(), "depot")
	tsProject(t, ts)
	addTSPath(t, ts, "@superschematic/db", filepath.Join(root, "packages", "db", "src", "index.ts"))
	writeFiles(t, ts, map[string][]byte{
		"schema.config.json":  []byte(depotConfig),
		"src/depot.schema.ts": []byte(depotSource),
	})
	schema, err := loader.LoadService(ts, loader.WithRegistry(assemble(t)))
	if err != nil {
		t.Fatalf("loading the TypeScript form with no profile: %v", err)
	}
	forms := map[writer.Format]string{writer.FormatTS: ts}
	for _, format := range []writer.Format{writer.FormatJSON, writer.FormatYAML} {
		dir := filepath.Join(t.TempDir(), "depot")
		if _, err := writer.WriteService(schema, format, dir); err != nil {
			t.Fatalf("writing the %s form: %v", format, err)
		}
		writeFiles(t, dir, map[string][]byte{"schema.config.json": []byte(depotConfig)})
		forms[format] = dir
	}
	return forms
}

// A profile that allows what a schema uses loads it from every form, and a
// profile that leaves out one construct the schema uses, a kind, a
// decorator, a type wrapper, a behavior or a bundle, fails the load from
// every form with a finding that names the profile and the construct at
// the file that holds it: at the line of a decorator or a wrapper in
// TypeScript, at the property's path in JSON and YAML.
func TestCapabilityProfileAcrossEveryForm(t *testing.T) {
	forms := depotForms(t)
	sourceFile := map[writer.Format]string{
		writer.FormatTS:   "src/depot.schema.ts",
		writer.FormatJSON: "src/depot.schema.json",
		writer.FormatYAML: "src/depot.schema.yaml",
	}
	order := []writer.Format{writer.FormatTS, writer.FormatJSON, writer.FormatYAML}

	t.Run("accepts", func(t *testing.T) {
		registries := map[string]*registry.Registry{
			"no profile":              assemble(t),
			"a profile of everything": curatedRegistry(t, nil),
			// Exactly what the schema writes. Barrier's parts are behaviors
			// the profile does not list: a bundle's parts are the bundle's.
			"a profile of what the schema uses": curatedRegistry(t, func(p *registry.CapabilityProfile) {
				p.Kinds = []string{"DB"}
				p.Decorators = []string{"index", "key"}
				p.TypeWrappers = []string{"AutoGenerate", "HasMany", "Relation", "RequiredNull"}
				p.Behaviors = []string{"Workflow"}
				p.Bundles = []string{"Barrier"}
			}),
		}
		for _, name := range slices.Sorted(maps.Keys(registries)) {
			for _, format := range order {
				if _, err := loader.LoadService(forms[format], loader.WithRegistry(registries[name])); err != nil {
					t.Errorf("%s, %s form: %v", name, format, err)
				}
			}
		}
	})

	cases := []struct {
		name   string
		narrow func(p *registry.CapabilityProfile)
		// want is the finding from each form, after the file's name and,
		// for TypeScript, its position.
		typescript string
		data       string
	}{
		{
			name:       "kind",
			narrow:     func(p *registry.CapabilityProfile) { p.Kinds = drop(p.Kinds, "DB") },
			typescript: `service depot: schema kind DB is not allowed by capability profile "hosted" (allowed kinds: API, Bucket, General, MemoryStore, Site, Stack, Tasks)`,
			data:       `service depot: schema kind DB is not allowed by capability profile "hosted" (allowed kinds: API, Bucket, General, MemoryStore, Site, Stack, Tasks)`,
		},
		{
			name:       "decorator",
			narrow:     func(p *registry.CapabilityProfile) { p.Decorators = drop(p.Decorators, "index") },
			typescript: "src/depot.schema.ts:" + positionOf(t, depotSource, "@index") + `: @index is not allowed by capability profile "hosted"`,
			data:       `%s: types.Agent.indexes: @index is not allowed by capability profile "hosted"`,
		},
		{
			name:       "type wrapper",
			narrow:     func(p *registry.CapabilityProfile) { p.TypeWrappers = drop(p.TypeWrappers, "Relation") },
			typescript: "src/depot.schema.ts:" + positionOf(t, depotSource, "Relation<Rollout>") + `: type wrapper Relation is not allowed by capability profile "hosted"`,
			data:       `%s: types.Agent.fields[rollout].relation: type wrapper Relation is not allowed by capability profile "hosted"`,
		},
		{
			name:       "type wrapper with no argument",
			narrow:     func(p *registry.CapabilityProfile) { p.TypeWrappers = drop(p.TypeWrappers, "RequiredNull") },
			typescript: "src/depot.schema.ts:" + positionOf(t, depotSource, "RequiredNull;") + `: type wrapper RequiredNull is not allowed by capability profile "hosted"`,
			data:       `%s: types.Agent.fields[retired].requiredNull: type wrapper RequiredNull is not allowed by capability profile "hosted"`,
		},
		{
			name:       "behavior",
			narrow:     func(p *registry.CapabilityProfile) { p.Behaviors = drop(p.Behaviors, "Workflow") },
			typescript: `%s: type Agent: field status: behavior Workflow is not allowed by capability profile "hosted"`,
			data:       `%s: type Agent: field status: behavior Workflow is not allowed by capability profile "hosted"`,
		},
		{
			name:       "bundle",
			narrow:     func(p *registry.CapabilityProfile) { p.Bundles = drop(p.Bundles, "Barrier") },
			typescript: `%s: type Rollout: bundle Barrier is not allowed by capability profile "hosted"`,
			data:       `%s: type Rollout: bundle Barrier is not allowed by capability profile "hosted"`,
		},
		{
			// A nil category allows none of the core's constructs.
			name:       "category left out",
			narrow:     func(p *registry.CapabilityProfile) { p.Bundles = nil },
			typescript: `%s: type Rollout: bundle Barrier is not allowed by capability profile "hosted"`,
			data:       `%s: type Rollout: bundle Barrier is not allowed by capability profile "hosted"`,
		},
	}
	for _, tc := range cases {
		t.Run("rejects "+tc.name, func(t *testing.T) {
			reg := curatedRegistry(t, tc.narrow)
			for _, format := range order {
				want := tc.data
				if format == writer.FormatTS {
					want = tc.typescript
				}
				if strings.Contains(want, "%s") {
					want = fmt.Sprintf(want, sourceFile[format])
				}
				_, err := loader.LoadService(forms[format], loader.WithRegistry(reg))
				if err == nil {
					t.Errorf("%s form loaded under a profile that prohibits what it uses", format)
					continue
				}
				// One finding, at the construct: nothing else is wrong
				// with the schema, and nothing was built from it.
				findings := strings.Split(err.Error(), "\n")
				if len(findings) != 1 || !strings.HasSuffix(findings[0], want) {
					t.Errorf("%s form:\n got %s\nwant %s", format, err, want)
				}
			}
		})
	}

	// Every finding of a load comes back, not the first alone.
	t.Run("rejects several at once", func(t *testing.T) {
		reg := curatedRegistry(t, func(p *registry.CapabilityProfile) {
			p.Decorators = drop(p.Decorators, "index")
			p.TypeWrappers = drop(p.TypeWrappers, "Relation", "HasMany")
			p.Behaviors = nil
			p.Bundles = nil
		})
		for _, format := range order {
			_, err := loader.LoadService(forms[format], loader.WithRegistry(reg))
			if err == nil {
				t.Fatalf("%s form loaded", format)
			}
			for _, construct := range []string{"@index", "type wrapper Relation", "type wrapper HasMany", "behavior Workflow", "bundle Barrier"} {
				if !strings.Contains(err.Error(), construct+" is not allowed by capability profile") {
					t.Errorf("%s form: no finding for %s in:\n%s", format, construct, err)
				}
			}
		}
	})
}

// A profile narrows the core alone: a schema of an extension's kind, with
// its decorators and its behaviors, loads under a profile that lists none
// of them, from every form.
func TestCapabilityProfileLeavesAnExtensionsConstructsAlone(t *testing.T) {
	reg := assemble(t, registrytest.Acme{}, curated{narrow: func(p *registry.CapabilityProfile) {
		// Nothing of the extension, and of the core only what the stock
		// schemas write.
		p.Kinds = []string{"General"}
		p.Decorators = []string{"behavior"}
		p.TypeWrappers = nil
		p.Behaviors = nil
		p.Bundles = nil
	}})
	for _, service := range []string{"testdata/stock", "testdata/stock-json"} {
		schema, err := loader.LoadService(service, loader.WithRegistry(reg))
		if err != nil {
			t.Fatalf("%s: %v", service, err)
		}
		uses := 0
		for _, td := range schema.Types {
			uses += len(td.Behaviors)
		}
		if uses == 0 {
			t.Fatalf("%s composes no behavior: the fixture no longer tests the extension's", service)
		}
	}
	// The same profile without @behavior refuses the TypeScript form at the
	// decorator. The data forms have no property of @behavior's own: a
	// type's behaviors are what the profile's behaviors narrow.
	strict := assemble(t, registrytest.Acme{}, curated{narrow: func(p *registry.CapabilityProfile) {
		p.Kinds = []string{"General"}
		p.Decorators, p.TypeWrappers, p.Behaviors, p.Bundles = nil, nil, nil, nil
	}})
	if _, err := loader.LoadService("testdata/stock", loader.WithRegistry(strict)); err == nil || !strings.Contains(err.Error(), `@behavior is not allowed by capability profile "hosted"`) {
		t.Fatalf("the TypeScript form without @behavior allowed: %v", err)
	}
	if _, err := loader.LoadService("testdata/stock-json", loader.WithRegistry(strict)); err != nil {
		t.Fatalf("the JSON form, whose behaviors are the extension's: %v", err)
	}
}

// compileDefinition compiles the Document definition of the JSON Schema
// `superschematic json-schema` prints for reg.
func compileDefinition(t *testing.T, reg *registry.Registry) *validator.Schema {
	t.Helper()
	definition, err := schemafile.DefinitionFor(reg)
	if err != nil {
		t.Fatal(err)
	}
	resource, err := validator.UnmarshalJSON(bytes.NewReader(definition))
	if err != nil {
		t.Fatal(err)
	}
	const url = "superschematic://schema-file.json"
	compiler := validator.NewCompiler()
	if err := compiler.AddResource(url, resource); err != nil {
		t.Fatal(err)
	}
	compiled, err := compiler.Compile(url + "#/$defs/Document")
	if err != nil {
		t.Fatal(err)
	}
	return compiled
}

// documentOf reads a data-form schema file as the JSON value a validator
// takes, with its kind stated as a document may state it.
func documentOf(t *testing.T, path string) any {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if strings.HasSuffix(path, ".yaml") {
		var decoded map[string]any
		if err := yaml.Unmarshal(data, &decoded); err != nil {
			t.Fatal(err)
		}
		if data, err = json.Marshal(decoded); err != nil {
			t.Fatal(err)
		}
	}
	var payload map[string]any
	if err := json.Unmarshal(data, &payload); err != nil {
		t.Fatal(err)
	}
	payload["kind"] = "DB"
	if data, err = json.Marshal(payload); err != nil {
		t.Fatal(err)
	}
	document, err := validator.UnmarshalJSON(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	return document
}

// The JSON Schema of a profiled registry takes the JSON and YAML documents
// the profile allows and refuses the ones that use a prohibited kind,
// behavior, bundle or property, validated with a JSON Schema validator as
// an editor does. A registry with no profile, and one whose profile allows
// everything, print the same bytes.
func TestCapabilityProfileNarrowsTheJSONSchema(t *testing.T) {
	forms := depotForms(t)
	documents := map[string]any{
		"JSON": documentOf(t, filepath.Join(forms[writer.FormatJSON], "src", "depot.schema.json")),
		"YAML": documentOf(t, filepath.Join(forms[writer.FormatYAML], "src", "depot.schema.yaml")),
	}

	// The same extension with no profile: the schema lists an extension's
	// name, so the two registries differ by the profile alone.
	plain, err := schemafile.DefinitionFor(assemble(t, uncurated{}))
	if err != nil {
		t.Fatal(err)
	}
	whole, err := schemafile.DefinitionFor(curatedRegistry(t, nil))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(plain, whole) {
		t.Fatal("a profile that allows everything changed the JSON Schema")
	}
	for name, document := range documents {
		if err := compileDefinition(t, assemble(t)).Validate(document); err != nil {
			t.Fatalf("%s document against the schema of a registry with no profile: %v", name, err)
		}
	}

	cases := []struct {
		name   string
		narrow func(p *registry.CapabilityProfile)
		// want is part of the validator's refusal: where it points.
		want string
	}{
		{"kind", func(p *registry.CapabilityProfile) { p.Kinds = drop(p.Kinds, "DB") }, "/kind"},
		{"behavior", func(p *registry.CapabilityProfile) { p.Behaviors = drop(p.Behaviors, "Workflow") }, "/types/Agent/behaviors/0/name"},
		{"bundle", func(p *registry.CapabilityProfile) { p.Bundles = drop(p.Bundles, "Barrier") }, "/types/Rollout/bundles/0/name"},
		{"property of a decorator", func(p *registry.CapabilityProfile) { p.Decorators = drop(p.Decorators, "index") }, "'indexes'"},
		{"property of two type wrappers", func(p *registry.CapabilityProfile) { p.TypeWrappers = drop(p.TypeWrappers, "Relation", "ForeignKey") }, "'relation'"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reg := curatedRegistry(t, tc.narrow)
			compiled := compileDefinition(t, reg)
			for name, document := range documents {
				err := compiled.Validate(document)
				if err == nil {
					t.Errorf("the %s document validates against a schema whose profile prohibits what it uses", name)
					continue
				}
				if !strings.Contains(err.Error(), tc.want) {
					t.Errorf("%s document: the refusal does not point at %s:\n%v", name, tc.want, err)
				}
			}
			// What the schema refuses, the loader refuses: the two read
			// one profile.
			for _, format := range []writer.Format{writer.FormatJSON, writer.FormatYAML} {
				if _, err := loader.LoadService(forms[format], loader.WithRegistry(reg)); err == nil || !strings.Contains(err.Error(), `capability profile "hosted"`) {
					t.Errorf("the %s form loads, or fails for another reason: %v", format, err)
				}
			}
		})
	}

	// ForeignKey writes a field's relation too. So the schema of a profile
	// that has it takes the property of both, which the loader tells apart.
	either := compileDefinition(t, curatedRegistry(t, func(p *registry.CapabilityProfile) { p.TypeWrappers = drop(p.TypeWrappers, "Relation") }))
	for name, document := range documents {
		if err := either.Validate(document); err != nil {
			t.Errorf("%s document against the schema of a profile with ForeignKey: %v", name, err)
		}
	}

	// A profile of exactly what the documents use takes them.
	exact := curatedRegistry(t, func(p *registry.CapabilityProfile) {
		p.Kinds = []string{"DB"}
		p.Decorators = []string{"index", "key"}
		p.TypeWrappers = []string{"AutoGenerate", "HasMany", "Relation", "RequiredNull"}
		p.Behaviors = []string{"Workflow"}
		p.Bundles = []string{"Barrier"}
	})
	compiled := compileDefinition(t, exact)
	for name, document := range documents {
		if err := compiled.Validate(document); err != nil {
			t.Errorf("%s document against the schema of a profile of what it uses: %v", name, err)
		}
	}
	// And that schema names none of what the profile leaves out.
	definition, err := schemafile.DefinitionFor(exact)
	if err != nil {
		t.Fatal(err)
	}
	var root struct {
		Defs map[string]struct {
			Properties map[string]json.RawMessage `json:"properties"`
		} `json:"$defs"`
	}
	if err := json.Unmarshal(definition, &root); err != nil {
		t.Fatal(err)
	}
	for def, gone := range map[string][]string{
		"TypeDef":  {"rawSql", "sqlName", "optimistic", "tenantScoped", "searchable", "stack"},
		"FieldDef": {"secret", "encryptedAtRest", "unique", "fileUpload", "page", "restPath", "middleware", "serviceCallers"},
		// memoryStoreDeclarations stays: @key, which the profile allows,
		// is also a MemoryStore class's decorator.
		"Document": {"jobs", "workers", "apps", "derivers"},
	} {
		for _, property := range gone {
			if _, ok := root.Defs[def].Properties[property]; ok {
				t.Errorf("$defs/%s still has %q, which only prohibited constructs write", def, property)
			}
		}
	}
	for def, kept := range map[string][]string{
		"TypeDef":  {"name", "fields", "indexes", "behaviors", "bundles", "role"},
		"FieldDef": {"name", "typeRef", "required", "key", "relation", "hasMany", "autoGenerated", "requiredNull"},
		"Document": {"kind", "types", "enums", "imports"},
	} {
		for _, property := range kept {
			if _, ok := root.Defs[def].Properties[property]; !ok {
				t.Errorf("$defs/%s lost %q", def, property)
			}
		}
	}
}

// Every core decorator has a property in the data forms, by its name or by
// a listed one, or an entry that says why it has none. A decorator added to
// the core with neither fails here: a profile could not prohibit it in the
// JSON and YAML forms.
func TestEveryCoreDecoratorHasADataFormProperty(t *testing.T) {
	if unmapped := schemafile.UnmappedDecorators(assemble(t)); len(unmapped) != 0 {
		t.Fatalf("core decorators with no data-form property (internal/loader/schemafile/capabilities.go, decoratorProperties or decoratorsWithoutProperty): %v", unmapped)
	}
}

// The properties the data forms write for a decorator or a type wrapper
// (schemafile's capability properties) agree with what the TypeScript
// frontend reads, over every TypeScript fixture service of the frontend's
// tests. A property only some constructs write is set in a fixture's IR
// only when its source writes one of them, so a schema that passes a
// profile in TypeScript passes it as JSON and YAML; and every construct the
// fixtures write is held to a property somewhere, so one that fails in
// TypeScript fails in the data forms.
func TestCapabilityPropertiesAgreeWithTheTypeScriptFrontend(t *testing.T) {
	if testing.Short() {
		t.Skip("loads every TypeScript fixture service")
	}
	reg := curatedRegistry(t, nil)
	root := filepath.Join("..", "..", "loader", "tsreader", "testdata", "services")
	entries, err := os.ReadDir(root)
	if err != nil {
		t.Fatal(err)
	}
	loaded := 0
	written, held := map[string]bool{}, map[string]bool{}
	for _, entry := range entries {
		if !entry.IsDir() || !strings.HasPrefix(entry.Name(), "fixture-") {
			continue
		}
		schema, _, in, err := tsreader.LoadServiceWithConfig(filepath.Join(root, entry.Name()), tsreader.WithRegistry(reg))
		if err != nil {
			// A fixture that needs more than the reader alone (a naming
			// file, an extension, a generated tsconfig) is another test's.
			continue
		}
		loaded++
		writes := map[string]bool{}
		for _, use := range in.CapabilityUses {
			for _, name := range use.Decorators {
				writes["@"+name] = true
			}
			for _, name := range use.TypeWrappers {
				writes[name] = true
			}
		}
		maps.Copy(written, writes)
		for _, use := range schemafile.CapabilityUses(schema, reg) {
			names := make([]string, 0, len(use.Decorators)+len(use.TypeWrappers))
			for _, name := range use.Decorators {
				names = append(names, "@"+name)
			}
			names = append(names, use.TypeWrappers...)
			found := false
			for _, name := range names {
				held[name] = true
				found = found || writes[name]
			}
			if !found {
				t.Errorf("%s: %s is set, which only %s write, and the TypeScript source writes none of them", entry.Name(), use.Path, strings.Join(names, ", "))
			}
		}
	}
	if loaded < 150 {
		t.Fatalf("only %d fixture services loaded", loaded)
	}
	for _, name := range slices.Sorted(maps.Keys(written)) {
		decorator := strings.HasPrefix(name, "@")
		if !held[name] && !schemafile.CapabilityWithoutProperty(strings.TrimPrefix(name, "@"), decorator) {
			t.Errorf("the fixtures write %s, and no fixture's IR holds a property the data forms hold it to", name)
		}
	}
	var unseen []string
	for _, name := range reg.DecoratorNames() {
		if !written["@"+name] {
			unseen = append(unseen, "@"+name)
		}
	}
	for _, name := range reg.TypeWrapperNames() {
		if !written[name] {
			unseen = append(unseen, name)
		}
	}
	sort.Strings(unseen)
	t.Logf("%d fixture services loaded; no fixture writes %s", loaded, strings.Join(unseen, ", "))
}
