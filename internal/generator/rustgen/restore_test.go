package rustgen

import (
	_ "embed"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/loader/tenancy"
	ir "github.com/parable-work/superschematic/ir"
)

//go:embed testdata/orm/restore_rules.rs
var ptRoutesRestoreRules string

// TestPtRoutesRepositoriesRestoreDeletedRows holds the Rust repositories'
// restore and deleted_only (#1360) on both dialects to what tsgen's
// TestPtRoutesRestoreEndToEnd holds the TypeScript ones to: each table of
// fixture-pt-routes-db a Workspace's, restore_rules.rs restores a row with
// and without a patch, in its tenant alone, fences one on its version,
// refuses one of a live row, of a row the caller reads and may not write
// and under a parent it may not write, and lists the deleted rows the
// caller may read, the last deleted first, a page at a time.
//
// It needs cargo, which it skips without, and runs outside -short. Without
// the database the Postgres half is skipped, and the test says so.
func TestPtRoutesRepositoriesRestoreDeletedRows(t *testing.T) {
	out := runBehaviorRepositoriesOf(t, "fixture-pt-routes-db", "restore_rules", ptRoutesRestoreRules, true, func(schema *ir.Schema) {
		ofAWorkspace(schema, &ir.TenancyConfig{Table: "Workspace", DefaultScoped: true})
		tenancy.Expand(schema)
	})
	if !strings.Contains(out, "the repositories ran on SQLite") {
		t.Errorf("the SQLite half did not finish:\n%s", out)
	}
}
