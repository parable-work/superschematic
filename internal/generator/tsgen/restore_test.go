package tsgen

import (
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

// ptRoutesFixture is the fixture whose tables a restore brings rows back to
// (#1360).
const ptRoutesFixture = "fixture-pt-routes-db"

// ptRoutesCases are the cases restore.test.ts runs.
var ptRoutesCases = []string{
	"a tenant's deleted rows are restored and listed, on bun:sqlite",
	"the caller's level holds a restore and a list of deleted rows, on bun:sqlite",
	"a tenant's deleted rows are restored and listed, on Postgres",
	"the caller's level holds a restore and a list of deleted rows, on Postgres",
}

// TestPtRoutesRestoreEndToEnd holds the TypeScript repositories' restore and
// deletedOnly (#1360) on both dialects: each table of fixture-pt-routes-db
// a Workspace's, testdata/orm/restore.test.ts restores a row with and
// without a patch, in its tenant alone, fences one on its version, refuses
// one of a live row, of a row the caller reads and may not write and under
// a parent it may not write, and lists the deleted rows the caller may
// read, the last deleted first, a page at a time. On Postgres the
// repositories run as a role row-level security holds.
func TestPtRoutesRestoreEndToEnd(t *testing.T) {
	runTenantScoped(t, ptRoutesFixture, func(schema *ir.Schema) {
		schema.Tenancy = &ir.TenancyConfig{Table: "Workspace", DefaultScoped: true}
	}, "restore", ptRoutesCases)
}
