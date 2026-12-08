package tsrestgen

import (
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	ir "github.com/parable-work/superschematic/ir"
)

// TestGeneratedMultiplexSocketCaller serves fixture-api's generated router
// with a multiplexed socket, as a stack's main.ts mounts it, and drives it
// with a WebSocket (#696): a SUB without a caller is refused and the socket
// closes; a SUB with one runs as that caller, so a watch narrowed by the
// caller hears its changes and not another caller's; a revoked token, and a
// token that comes to name another caller, end the socket at the next run.
func TestGeneratedMultiplexSocketCaller(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the generated TypeScript multiplexed socket in -short mode")
	}
	apiSchema, dbSchema := loadFixtureAPI(t)
	zero := 0
	for _, set := range apiSchema.OperationSets {
		for _, op := range set.Operations {
			if op.Name == "listTenants" {
				// A watch narrowed by the caller, as a row rule narrows one:
				// a tenant's change is heard by the caller it names.
				op.Subscribable = &ir.SubscribableConfig{
					Watches:       []string{"Tenant"},
					MinIntervalMs: &zero,
					ResolvedWatches: []ir.SubscriptionWatch{
						{Table: "Tenant", SQLTable: "tenant", By: []ir.SubscriptionWatchFilter{{Column: "owner_id"}}},
					},
				}
			}
		}
	}
	endpoints, err := apigen.Generate(apiSchema, apigen.Options{
		Provider:       sessionauth.Provider{},
		SchemaName:     "fixture-api",
		IsPublic:       true,
		UpstreamSchema: "fixture-db",
		UpstreamIR:     dbSchema,
		Dependencies:   map[string]*ir.Schema{"fixture-db": dbSchema},
		Clock:          fixedClock,
		Subscriptions:  &apigen.SubscriptionsConfig{SSE: true, MultiplexWebSocket: "/api/subscriptions"},
	})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}
	tree := materializeAPI(t, apiFixture{
		name:      "fixture-api",
		schema:    apiSchema,
		deps:      map[string]*ir.Schema{"fixture-db": dbSchema},
		endpoints: endpoints,
	})
	tree.typeCheck(t)
	tree.runTest(t, "multiplex_caller_runtime.test.ts")
}
