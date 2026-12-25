package tsgen

import (
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

// TestPlTsMentionsWorkerInTenants holds the worker of a @mentions queue, and
// the notifier's own tables, to the tenant of the row that mentions somebody
// (#1348, #923), as a role that row-level security binds. Every table is a
// tenant's, or those the schema marks, where the build marks the mentions'
// own.
func TestPlTsMentionsWorkerInTenants(t *testing.T) {
	t.Run("every table a tenant's", func(t *testing.T) {
		runTenantScoped(t, "fixture-pl-ts-written-db", everyTableAWorkspaces, "pl_ts_tenant_mentions", []string{
			"a page's mention is told in its tenant, by workers that serve them all, on Postgres",
		})
	})
	t.Run("the tables of a page's rows", func(t *testing.T) {
		runTenantScoped(t, "fixture-pl-ts-written-db", func(schema *ir.Schema) {
			schema.Tenancy = &ir.TenancyConfig{Table: "Workspace"}
			for _, name := range []string{"Page", "Notice", "Delivery", "NoticeRoute", "NoticeWork"} {
				schema.Types[name].TenantScoped = true
			}
		}, "pl_ts_tenant_mentions", []string{
			"a page's mention is told in its tenant, by workers that serve them all, on Postgres",
		})
	})
}
