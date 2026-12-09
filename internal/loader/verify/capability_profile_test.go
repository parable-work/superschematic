package verify

import (
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// capabilitySchema is a DB schema with one construct of each kind the
// profile check reads from the IR.
func capabilitySchema() *ir.Schema {
	schema := ir.NewSchema("depot", ir.SchemaKindDB)
	schema.References = []ir.ServiceRef{{Name: "edge", Kind: ir.SchemaKindStack}, {Name: "notes", Kind: ir.SchemaKindGeneral}}
	schema.Types["Rollout"] = &ir.TypeDef{
		Name: "Rollout", Owner: "src/rollout.schema.ts", Role: ir.RoleDBTable,
		Bundles: []ir.BundleRef{{Name: "Barrier"}},
		Behaviors: []ir.BehaviorRef{
			// Barrier's parts, which the loader added: the bundle's.
			{Name: "Timers", Implements: true, Bundle: "Barrier"},
			{Name: "Approvals", Implements: true, Bundle: "Barrier"},
		},
	}
	schema.Types["Agent"] = &ir.TypeDef{
		Name: "Agent", Owner: "src/agent.schema.ts", Role: ir.RoleDBTable,
		Behaviors: []ir.BehaviorRef{
			{Name: "Workflow", Field: "status"},
			{Name: "Timers", Implements: true},
			{Name: "acme.Rating"},
		},
	}
	return schema
}

func capabilityUses() []CapabilityUse {
	return []CapabilityUse{
		{Decorators: []string{"key"}, File: "/svc/src/agent.schema.ts", Line: 4, Col: 3},
		{Decorators: []string{"rawSql"}, File: "/svc/src/agent.schema.ts", Line: 9, Col: 1},
		{TypeWrappers: []string{"Secret"}, File: "/svc/src/agent.schema.ts", Line: 12, Col: 10},
		// A data form: the property's path, and every construct that
		// writes it.
		{Decorators: []string{"table"}, File: "src/depot.schema.yaml", Node: "types.Agent.sqlName"},
		{Decorators: []string{"jsonField"}, TypeWrappers: []string{"JsonField"}, File: "src/depot.schema.yaml", Node: "types.Agent.fields[notes].jsonField"},
		{TypeWrappers: []string{"Encrypted", "Secret"}, File: "src/depot.schema.yaml", Node: "types.Agent.fields[token].secret"},
		// The same site twice is one finding.
		{Decorators: []string{"rawSql"}, File: "/svc/src/agent.schema.ts", Line: 9, Col: 1},
	}
}

func findings(r *Result) []string {
	out := make([]string, len(r.Errors))
	for i, d := range r.Errors {
		out[i] = d.Error()
	}
	return out
}

// With no profile the check reports nothing, whatever the schema uses, and
// neither does it for the nil registry, which is the core's.
func TestCapabilityProfileCheckWithNoProfile(t *testing.T) {
	in := Input{Registry: registry.New(naming.Default()), CapabilityUses: capabilityUses()}
	if got := findings(CheckCapabilityProfile(capabilitySchema(), in)); len(got) != 0 {
		t.Fatalf("findings with no profile: %v", got)
	}
	if got := findings(CheckCapabilityProfile(capabilitySchema(), Input{CapabilityUses: capabilityUses()})); len(got) != 0 {
		t.Fatalf("findings with no registry: %v", got)
	}
}

// The check reports each construct the profile does not allow, with the
// profile's name: the kind and a referenced service's kind, a behavior and
// a bundle at their type's file, and a decorator or a type wrapper at its
// line in TypeScript and at its property's path in a data form. It leaves
// alone a bundle's parts, an extension's behavior, and a property one of
// whose writers the profile allows.
func TestCapabilityProfileCheck(t *testing.T) {
	reg := registry.New(naming.Default())
	if err := reg.RegisterBehavior(registry.BehaviorSpec{Extension: "acme", Declaration: []byte(`{"name": "acme.Rating"}`)}); err != nil {
		t.Fatal(err)
	}
	if err := reg.RegisterCapabilityProfile(registry.CapabilityProfile{
		Name:         "hosted",
		Kinds:        []string{"General"},
		Decorators:   []string{"key", "jsonField"},
		TypeWrappers: []string{"Encrypted"},
		Behaviors:    []string{"Workflow"},
	}); err != nil {
		t.Fatal(err)
	}
	in := Input{Registry: reg, CapabilityUses: capabilityUses()}
	got := findings(CheckCapabilityProfile(capabilitySchema(), in))
	want := []string{
		`service depot: schema kind DB is not allowed by capability profile "hosted" (allowed kinds: General)`,
		`service depot: referenced service edge is of schema kind Stack, which capability profile "hosted" does not allow`,
		`src/agent.schema.ts: type Agent: behavior Timers is not allowed by capability profile "hosted"`,
		`src/rollout.schema.ts: type Rollout: bundle Barrier is not allowed by capability profile "hosted"`,
		`/svc/src/agent.schema.ts:9:1: @rawSql is not allowed by capability profile "hosted"`,
		`/svc/src/agent.schema.ts:12:10: type wrapper Secret is not allowed by capability profile "hosted"`,
		`src/depot.schema.yaml: types.Agent.sqlName: @table is not allowed by capability profile "hosted"`,
	}
	if !slices.Equal(got, want) {
		t.Fatalf("findings:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	// Run holds the schema to the profile too, among its other checks.
	run := findings(Run(capabilitySchema(), in))
	for _, finding := range want {
		if !slices.Contains(run, finding) {
			t.Errorf("Run does not report: %s", finding)
		}
	}

	// A property no writer of which is allowed names them all.
	strict := registry.New(naming.Default())
	if err := strict.RegisterCapabilityProfile(registry.CapabilityProfile{Name: "strict", Kinds: []string{"DB", "General", "Stack"}}); err != nil {
		t.Fatal(err)
	}
	schema := ir.NewSchema("depot", ir.SchemaKindDB)
	got = findings(CheckCapabilityProfile(schema, Input{Registry: strict, CapabilityUses: capabilityUses()[4:6]}))
	want = []string{
		`src/depot.schema.yaml: types.Agent.fields[notes].jsonField: capability profile "strict" allows none of @jsonField, type wrapper JsonField, which write this property`,
		`src/depot.schema.yaml: types.Agent.fields[token].secret: capability profile "strict" allows none of type wrapper Encrypted, type wrapper Secret, which write this property`,
	}
	if !slices.Equal(got, want) {
		t.Fatalf("findings:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}
