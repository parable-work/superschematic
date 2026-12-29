package ormgen

import (
	_ "embed"
	"os"
	"strings"
	"testing"
)

//go:embed testdata/sqlite/links_results_test.go
var linksORMTest string

// TestLinksOnBothDatabases generates the ORM module of fixture-links-db with
// its repositories on Postgres and on SQLite, and runs one script through each:
// a write that names nothing is refused at its link, the fields that a link
// holds equal on both rows cannot part, a merge moves both sides of them or is
// refused before it writes, and a delete does what onDelete says. The Postgres
// half runs on the database SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL names, and
// is skipped without it.
func TestLinksOnBothDatabases(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}
	out := runSQLiteModuleTest(t, "fixture-links-db", linksORMTest, "TestLinks")
	if os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL") != "" && !strings.Contains(out, "--- PASS: TestLinks/postgres") {
		t.Fatalf("the script did not run on Postgres:\n%s", out)
	}
}
