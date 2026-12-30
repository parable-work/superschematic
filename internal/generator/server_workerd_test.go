package generator

import (
	"encoding/json"
	"maps"
	"slices"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/stack"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

func TestEnvironmentFactsLocalWorkerdBundles(t *testing.T) {
	reg := CoreRegistry(naming.Default())

	services := []stack.Service{
		{
			Name:     "notes-db",
			Kind:     ir.SchemaKindDB,
			Dialects: []string{registry.SQLDialectSQLite},
			Queues:   []string{"NotifyQueue"},
		},
		{
			Name:         "notes-api",
			Kind:         ir.SchemaKindAPI,
			Language:     APILanguageTypeScript,
			Dependencies: []ir.ServiceRef{{Name: "notes-db", Kind: ir.SchemaKindDB}},
			Jobs:         []ir.Job{{Name: "Prune", Schedule: "0 * * * *"}},
			Workers:      []ir.Worker{{Name: "Notify", Queue: "NotifyQueue"}},
		},
		{
			Name:     "billing-api",
			Kind:     ir.SchemaKindAPI,
			Language: APILanguageGo,
		},
	}

	makeStack := func(runtime string) *ir.Stack {
		env := &ir.Environment{Name: "Dev", Target: "local"}
		if runtime != "" {
			env.Values = map[string]any{"runtime": runtime}
		}
		return &ir.Stack{
			Name: "notes-stack",
			Deploy: []ir.ServiceRef{
				{Name: "notes-db", Kind: ir.SchemaKindDB},
				{Name: "notes-api", Kind: ir.SchemaKindAPI},
				{Name: "billing-api", Kind: ir.SchemaKindAPI},
			},
			Environments: []*ir.Environment{env},
		}
	}

	t.Run("default bun local env does not force Workers bundles", func(t *testing.T) {
		ctx := registry.GenerateContext{Registry: reg, Options: registry.Options{Naming: naming.Default()}}
		facts, err := environmentFacts(ctx, makeStack(""), services)
		if err != nil {
			t.Fatalf("environmentFacts: %v", err)
		}
		if len(facts.bundles) != 0 {
			t.Fatalf("expected no bundles for bun local env, got %v", facts.bundles)
		}
	})

	t.Run("local runtime workerd enables Workers bundles for TS deployables only", func(t *testing.T) {
		ctx := registry.GenerateContext{Registry: reg, Options: registry.Options{Naming: naming.Default()}}
		facts, err := environmentFacts(ctx, makeStack("workerd"), services)
		if err != nil {
			t.Fatalf("environmentFacts: %v", err)
		}
		for _, want := range []string{"notes-api", "notes-api-prune", "notes-api-notify"} {
			if !facts.bundles[want] {
				t.Errorf("expected facts.bundles[%q] == true, got %v", want, facts.bundles)
			}
		}
		if facts.bundles["billing-api"] {
			t.Errorf("expected Go server billing-api not to be marked for Workers bundle")
		}
	})
}

// hostExtension registers the target testhost, whose servers and jobs a
// managed host runs, in workerd when their settings say so.
type hostExtension struct{}

func (hostExtension) Name() string { return "testhost" }

func (hostExtension) Register(r *registry.Registry) error {
	platforms := map[ir.DeployableKind]string{ir.DeployableServer: "testhost.server", ir.DeployableJob: "testhost.job"}
	for kind, name := range platforms {
		if err := r.RegisterPlatform(registry.PlatformSpec{
			Name:      name,
			Extension: "testhost",
			Provider:  "testhost",
			Kind:      kind,
			Languages: []string{APILanguageTypeScript},
			Artifact:  ir.ArtifactHost,
			Settings:  json.RawMessage(`{"type":"object","properties":{"runtime":{"type":"string"}},"additionalProperties":false}`),
			NameOf:    func(ctx registry.PlatformContext) any { return ctx.Deployable.Name },
			AddressOf: func(registry.PlatformContext) any { return "http://box:8090" },
			Lower: func(ctx registry.PlatformContext) (registry.Lowered, error) {
				host := &ir.ResolvedHost{Host: "box", Hostname: "box"}
				if ctx.Deployable.Settings["runtime"] == "workerd" {
					host.Runtime, host.Workerd = "workerd", &ir.ResolvedHostWorkerd{}
				}
				return registry.Lowered{Host: host}, nil
			},
		}); err != nil {
			return err
		}
	}
	return r.RegisterTarget(registry.TargetSpec{Name: "testhost", Extension: "testhost", Platforms: platforms})
}

// TestEnvironmentFactsHostWorkerdBundles: a TypeScript server a managed
// host runs in workerd gets its Workers entrypoint and bundle.ts, which the
// host's deployer runs, though its platform's artifact is not a bundle. A
// job on the same host does not, nor does a server the host runs on Bun.
func TestEnvironmentFactsHostWorkerdBundles(t *testing.T) {
	reg, err := Assemble(naming.Default(), hostExtension{})
	if err != nil {
		t.Fatal(err)
	}
	services := []stack.Service{{
		Name:     "door-api",
		Kind:     ir.SchemaKindAPI,
		Language: APILanguageTypeScript,
		Jobs:     []ir.Job{{Name: "Prune", Schedule: "0 * * * *"}},
	}}
	door := ir.ServiceRef{Name: "door-api", Kind: ir.SchemaKindAPI}
	for runtime, want := range map[string][]string{"bun": nil, "workerd": {"door-api"}} {
		t.Run(runtime, func(t *testing.T) {
			settings := map[string]any{"runtime": runtime}
			facts, err := environmentFacts(registry.GenerateContext{Registry: reg, Options: registry.Options{Naming: naming.Default()}}, &ir.Stack{
				Name:   "door-stack",
				Deploy: []ir.ServiceRef{door},
				Environments: []*ir.Environment{{Name: "Production", Target: "testhost", Settings: []*ir.DeployableSettings{
					{Of: ir.DeployableRef{Service: &door}, Values: settings},
					{Of: ir.DeployableRef{Service: &door, Job: "Prune"}, Values: settings},
				}}},
			}, services)
			if err != nil {
				t.Fatalf("environmentFacts: %v", err)
			}
			if got := slices.Sorted(maps.Keys(facts.bundles)); !slices.Equal(got, want) {
				t.Errorf("bundles = %v, want %v", got, want)
			}
		})
	}
}
