package tsrestgen

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/sqlmigrate"
	ir "github.com/parable-work/superschematic/ir"
)

// TestGeneratedMultiplexSocketTenant serves the host-tenancy fixture's
// generated router with a multiplexed socket as a stack's main.ts mounts it,
// the upgrade answered before the router's middleware, and drives it over
// real sockets (#923, #927): the upgrade resolves the tenant with the
// router's tenant options (multiplexTenantResolver), so the identity
// service's membership check runs in the socket's tenant when a SUB opens,
// a member's read runs in that tenant, a non-member's SUB is refused with
// 403, and an unknown host's upgrade is refused with the routes' 404.
func TestGeneratedMultiplexSocketTenant(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the generated TypeScript multiplexed socket's tenant in -short mode")
	}
	fx := loadTenancyAPIFixture(t, true)
	zero := 0
	found := false
	for _, set := range fx.schema.OperationSets {
		for _, op := range set.Operations {
			if op.Name == "listProjects" {
				op.Subscribable = &ir.SubscribableConfig{
					Watches:         []string{"Project"},
					MinIntervalMs:   &zero,
					ResolvedWatches: []ir.SubscriptionWatch{{Table: "Project", SQLTable: "project"}},
				}
				found = true
			}
		}
	}
	if !found {
		t.Fatal("fixture has no listProjects operation")
	}
	endpoints, err := apigen.Generate(fx.schema, apigen.Options{
		Provider:       sessionauth.Provider{},
		SchemaName:     "app-api",
		Dependencies:   fx.deps,
		Clock:          fixedClock,
		ToolInvocation: fx.registry.ToolInvocationPolicy(),
		Subscriptions:  &apigen.SubscriptionsConfig{SSE: true, MultiplexWebSocket: "/api/subscriptions"},
	})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}
	fx.endpoints = endpoints

	model, err := sqlmigrate.BuildModel(fx.authDB, sqlgen.Options{SchemaName: "app-db"}, sqlmigrate.SQLite)
	if err != nil {
		t.Fatalf("sqlmigrate.BuildModel: %v", err)
	}
	ddl, err := sqlmigrate.CreateSQL(model)
	if err != nil {
		t.Fatalf("sqlmigrate.CreateSQL: %v", err)
	}
	tree := materializeAPI(t, fx)
	if err := os.WriteFile(filepath.Join(tree.apiDir, "create.sqlite.sql"), []byte(ddl), 0o644); err != nil {
		t.Fatal(err)
	}
	// The socket's wiring as main.ts writes it, checked with the package
	// against the generated router's types.
	if err := os.WriteFile(filepath.Join(tree.apiDir, "multiplex_wiring.ts"), []byte(multiplexTenantWiringTS), 0o644); err != nil {
		t.Fatal(err)
	}
	tree.typeCheck(t)
	tree.runTest(t, "multiplex_tenant_runtime.test.ts")
}

// multiplexTenantWiringTS mounts the socket as a generated main.ts does: its
// route's resolveTenant is the router's multiplexTenantResolver, and Bun's
// fetch answers the upgrade, which may be a promise.
const multiplexTenantWiringTS = `import { createSubscriptionHub, multiplexWebSockets, type MultiplexUpgradeServer } from '@superschematic/http-runtime';
import type { Hono } from 'hono';
import { createMultiplexOperations, multiplexMaxSubsPerConnection, multiplexTenantResolver, multiplexWebSocketPath } from './router';

export function serveSocket(
  router: Hono,
  server: MultiplexUpgradeServer
): (request: Request) => Response | Promise<Response> | Promise<Response | undefined> | undefined {
  const multiplex = multiplexWebSockets([
    {
      path: multiplexWebSocketPath,
      hub: createSubscriptionHub(),
      operations: createMultiplexOperations(router),
      maxSubsPerConnection: multiplexMaxSubsPerConnection,
      resolveTenant: multiplexTenantResolver(router),
    },
  ]);
  return request => {
    const upgraded = multiplex.upgrade(request, server);
    if (upgraded !== null) return upgraded;
    return router.fetch(request);
  };
}
`
