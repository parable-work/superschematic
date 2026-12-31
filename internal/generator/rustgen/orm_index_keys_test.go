package rustgen

import (
	_ "embed"
	"os"
	"os/exec"
	"strings"
	"testing"
)

//go:embed testdata/orm/index_keys.rs
var indexKeysTest string

// TestIndexKeysOnSQLiteAndPostgres generates the Rust types of
// fixture-index-keys-db with both dialects' repositories and runs one script
// through each, over the DDL the build writes for it: upserts by a key of
// several parts, one of them an expression, a unique index that holds deleted
// rows, and a merge over both.
//
// It needs cargo and the Postgres at
// SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL, which it skips without, and runs
// outside -short.
func TestIndexKeysOnSQLiteAndPostgres(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the repositories' indexes in -short mode")
	}
	if os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL") == "" {
		t.Skip("set SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL to run the repositories' indexes on SQLite and on Postgres")
	}
	cargo, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not found, skipping the repositories' indexes")
	}
	out := string(runRepositoriesOnBoth(t, cargo, "fixture-index-keys-db", "index_keys", indexKeysTest))
	for _, dialect := range []string{"SQLite", "Postgres"} {
		if !strings.Contains(out, "the script ran on "+dialect) {
			t.Fatalf("the script did not run on %s:\n%s", dialect, out)
		}
	}
}
