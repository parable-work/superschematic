package rustgen

import (
	_ "embed"
	"os"
	"os/exec"
	"strings"
	"testing"
)

//go:embed testdata/orm/json_kinds.rs
var jsonKindsTest string

// TestJSONKindsOnSQLiteAndPostgres generates the Rust types of
// fixture-json-kinds-db with both dialects' repositories and runs one script
// through each, over the DDL the build writes for it: null is no value of a
// list, a map or an object, and a create that leaves out a list or a map with
// a default takes it.
//
// It needs cargo and the Postgres at
// SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL, which it skips without, and runs
// outside -short.
func TestJSONKindsOnSQLiteAndPostgres(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the repositories' JSON columns in -short mode")
	}
	if os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL") == "" {
		t.Skip("set SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL to run the repositories' JSON columns on SQLite and on Postgres")
	}
	cargo, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not found, skipping the repositories' JSON columns")
	}
	out := string(runRepositoriesOnBoth(t, cargo, "fixture-json-kinds-db", "json_kinds", jsonKindsTest))
	for _, dialect := range []string{"SQLite", "Postgres"} {
		if !strings.Contains(out, "the script ran on "+dialect) {
			t.Fatalf("the script did not run on %s:\n%s", dialect, out)
		}
	}
}
