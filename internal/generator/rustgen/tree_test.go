package rustgen

import (
	_ "embed"
	"strings"
	"testing"
)

//go:embed testdata/orm/tree_rules.rs
var ptRustTreeRules string

// TestPtRustRepositoriesKeepATree runs fixture-pt-tree-db's Page, which
// composes Tree with an order, an inherited audience and a trash (#1360),
// through the generated Rust repositories on both dialects: moves and the
// cycle they refuse, a delete that takes the pages below along and the one
// its caller's reach refuses, the deleted pages listed and restored, whole,
// in part and under another parent, the purge the trash's deadline runs, and
// on Postgres two moves at once that would close a cycle.
//
// It needs cargo, which it skips without, and runs outside -short. Without
// the database the Postgres half is skipped, and the test says so.
func TestPtRustRepositoriesKeepATree(t *testing.T) {
	out := runBehaviorRepositoriesOf(t, "fixture-pt-tree-db", "tree_rules", ptRustTreeRules, true, nil)
	if !strings.Contains(out, "the repositories ran on SQLite") {
		t.Errorf("the SQLite half did not finish:\n%s", out)
	}
}
