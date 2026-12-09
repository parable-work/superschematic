package generator

import (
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
