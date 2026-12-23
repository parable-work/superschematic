package tsgen

import (
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

// TestPtTreeCopyEndToEnd holds the TypeScript repositories to what a copy of
// a row asks and writes (#1360), on both dialects: each table of
// fixture-pt-copy-db a Workspace's, testdata/orm/pt_copy.test.ts copies rows
// their caller reads and may not write, which stay as they were, and reads
// the new rows' owner, stamps, tenant and order. On Postgres the
// repositories run as a role row-level security holds.
func TestPtTreeCopyEndToEnd(t *testing.T) {
	runTenantScoped(t, "fixture-pt-copy-db", func(schema *ir.Schema) {
		schema.Tenancy = &ir.TenancyConfig{Table: "Workspace", DefaultScoped: true}
	}, "pt_copy", []string{
		"a copy reads its row and belongs to who makes it, on bun:sqlite",
		"a copy needs the level read of its row and edit of its parent, on bun:sqlite",
		"a copy reads its row and belongs to who makes it, on Postgres",
		"a copy needs the level read of its row and edit of its parent, on Postgres",
	})
}
