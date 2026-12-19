package rustgen

import (
	_ "embed"
	"testing"
)

//go:embed testdata/orm/ordered_rules.rs
var orderedRulesTest string

// TestOrderedRepositoriesPageInTheTablesOrder runs fixture-ordered-db's
// Row, Task and View through the generated Rust repositories on both
// dialects (#1316): a create lands at the end of its sheet; moveBefore,
// moveAfter, moveToStart, moveToEnd and arrange place a row through the
// behaviors' core; and a find_page that names no sort reads the rows, a
// page at a time, in the order a person set, as a list with no sort reads
// in development and runtime mode (by what within holds, then by position,
// then by key, a row with no value of a term after those that hold one),
// over a sheet's foreign key, over a text compared bytewise whatever the
// column's collation, and over a table with one order, where a find_page
// that names a sort reads as it did. TestOrderedTablesOnPostgres and
// TestOrderedTablesOnSQLite hold the Go ORM to the same cases.
//
// It needs cargo, which it skips without, and runs outside -short. Without
// the database the Postgres half is skipped, and the test says so.
func TestOrderedRepositoriesPageInTheTablesOrder(t *testing.T) {
	runBehaviorRepositories(t, "fixture-ordered-db", "ordered_rules", orderedRulesTest)
}
