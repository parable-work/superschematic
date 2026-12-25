package tsgen

import (
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

// TestPlTsAudienceWorkerInTenants holds a parent that is no longer shared to
// its queued rows in a database with tenants (#734, #923): its write's own
// message, claimed and handled as a generated worker does, resolves them as a
// role that row-level security binds. A worker that ran in no tenant and past
// no policy would find none of them, say nothing, and leave them open. The
// queue is a tenant's, whose messages name it, or one all tenants share, whose
// messages name none.
func TestPlTsAudienceWorkerInTenants(t *testing.T) {
	cases := []string{"a folder made private closes its pages once the worker ran, in its tenant alone, on Postgres"}
	t.Run("a queue of each tenant", func(t *testing.T) {
		runTenantScoped(t, "fixture-audience-queue-db", everyTableAWorkspaces, "pl_ts_tenant_audience_worker", cases)
	})
	t.Run("a queue the tenants share", func(t *testing.T) {
		runTenantScoped(t, "fixture-audience-queue-db", func(schema *ir.Schema) {
			schema.Tenancy = &ir.TenancyConfig{Table: "Workspace"}
			schema.Types["Folder"].TenantScoped, schema.Types["Page"].TenantScoped = true, true
		}, "pl_ts_tenant_audience_worker", cases)
	})
}
