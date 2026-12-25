package tsgen

import (
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

// TestPlTsNotifierInTenants holds the notifier's own tables to a tenant's
// rows (D153, #923), as a role that row-level security binds: an event is
// told by its tenant's routes alone. A message of a dispatch queue the tenants
// share names none and is refused, where it was handled and told nobody.
func TestPlTsNotifierInTenants(t *testing.T) {
	// A seeded row is of no tenant.
	withoutSeeds := func(schema *ir.Schema) {
		for _, td := range schema.Types {
			td.SeedRows = nil
		}
	}
	t.Run("a queue of each tenant", func(t *testing.T) {
		runTenantScoped(t, "fixture-notifications-db", func(schema *ir.Schema) {
			everyTableAWorkspaces(schema)
			withoutSeeds(schema)
		}, "pl_ts_tenant_notifier", []string{"an event is told by the routes of its tenant, on Postgres"})
	})
	t.Run("a queue the tenants share", func(t *testing.T) {
		runTenantScoped(t, "fixture-notifications-db", func(schema *ir.Schema) {
			schema.Tenancy = &ir.TenancyConfig{Table: "Workspace"}
			for _, name := range []string{"Ticket", "Notice", "Delivery", "NoticeRoute"} {
				schema.Types[name].TenantScoped = true
			}
			withoutSeeds(schema)
		}, "pl_ts_tenant_notifier", []string{"a message that names no tenant is refused, on Postgres"})
	})
}
