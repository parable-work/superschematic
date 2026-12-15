package behaviorlayout_test

import (
	"path/filepath"
	"slices"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/behaviorlayout"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
)

// Exercise the public schema path as well as the core's logical transcript.
// Both timed behaviors on Claim must share the host's queues.
func TestFulfillmentLayout(t *testing.T) {
	const dir = "testdata/services/fixture-fulfillment-db"
	reg := registry.New(naming.Default())
	schema, err := loader.LoadService(filepath.FromSlash(dir), loader.WithRegistry(reg))
	if err != nil {
		t.Fatal(err)
	}
	layout, err := behaviorlayout.Of(schema, reg)
	if err != nil {
		t.Fatal(err)
	}
	checkFulfillmentTables(t, layout)
	checkFulfillmentTables(t, runtimeLayoutOf(t, dir))
}

func checkFulfillmentTables(t *testing.T, layout *behaviorlayout.Layout) {
	t.Helper()
	if claim := layout.Types["Claim"]; claim == nil || claim.Deadlines == nil || claim.Events == nil {
		t.Fatal("claim needs both deadline and event queues")
	}
	for _, want := range []struct {
		row, behavior, operation string
		tables                   []string
	}{
		{"Product", "EffectiveDates", "resolveAt", []string{"intervals"}},
		{"Claim", "Waitlist", "offer", []string{"queues", "entries"}},
		{"Claim", "ExternalAction", "reconcileAction", []string{"actions"}},
	} {
		table := layout.Types[want.row]
		if table == nil {
			t.Fatalf("missing table %s", want.row)
		}
		i := slices.IndexFunc(table.Uses, func(u behaviorlayout.Use) bool { return u.Behavior == want.behavior })
		if i < 0 {
			t.Fatalf("missing %s on %s", want.behavior, want.row)
		}
		use := table.Uses[i]
		var names []string
		if want.behavior == "Waitlist" {
			for _, shared := range use.Shared {
				if shared.Version != behaviorlayout.VersionColumn {
					t.Errorf("shared %s needs a version for concurrent promotions", shared.Name)
				}
				names = append(names, shared.Name)
			}
		} else {
			for _, sub := range use.Tables {
				names = append(names, sub.Name)
			}
		}
		if !slices.Equal(names, want.tables) {
			t.Errorf("%s tables = %v, want %v", want.behavior, names, want.tables)
		}
		if !slices.ContainsFunc(use.Operations, func(op behaviorlayout.Operation) bool { return op.Name == want.operation }) {
			t.Errorf("%s missing %s", want.behavior, want.operation)
		}
	}
}
