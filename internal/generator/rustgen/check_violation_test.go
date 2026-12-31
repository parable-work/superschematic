package rustgen

import (
	_ "embed"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/checktest"
)

//go:embed testdata/orm/check_violation.rs
var checkViolationTest string

// TestRepositoriesNameTheCheckARowBreaks runs checktest's tables through
// the generated Rust repositories on both dialects: a row that breaks a
// @check is an Error::CheckViolation, which names the check, for a plain
// table and for one whose rows the rules' core writes.
//
// It needs cargo, which it skips without, and runs outside -short. Without
// the database the Postgres half is skipped, and the test says so.
func TestRepositoriesNameTheCheckARowBreaks(t *testing.T) {
	runBehaviorRepositoriesOf(t, checktest.Fixture, "check_violation", checkViolationTest, false, checktest.Forbid)
}

//go:embed testdata/orm/check_of_another_table.rs
var checkOfAnotherTableTest string

// TestADeleteNamesTheCheckOfAnotherTable: a delete that empties the link of
// another table's row, which then breaks a @check of that table, names it, on
// both dialects. It needs what TestJSONKindsOnSQLiteAndPostgres needs.
func TestADeleteNamesTheCheckOfAnotherTable(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the repositories' checks in -short mode")
	}
	if os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL") == "" {
		t.Skip("set SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL to run the repositories' checks on SQLite and on Postgres")
	}
	cargo, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not found, skipping the repositories' checks")
	}
	out := string(runRepositoriesOnBoth(t, cargo, "fixture-checks-db", "check_of_another_table", checkOfAnotherTableTest))
	for _, dialect := range []string{"SQLite", "Postgres"} {
		if !strings.Contains(out, "the script ran on "+dialect) {
			t.Fatalf("the script did not run on %s:\n%s", dialect, out)
		}
	}
}
