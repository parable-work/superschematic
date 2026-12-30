package generator

import (
	_ "embed"
	"os"
	"testing"
)

//go:embed testdata/rich_adopt_rust.rs
var richAdoptRustTest string

// richAdoptRustCases are the cases testdata/rich_adopt_rust.rs runs on each
// dialect, tsgen's rich_adopt.test.ts in Rust.
var richAdoptRustCases = []string{
	"a Markdown column fills the document beside it, in batches",
	"a row whose document the field refuses is left, and the rest are filled",
	"a draft that waits starts again from what is written",
	"a draft committed first is what the document is filled from",
}

// TestAdoptDocInRust builds fixture-adopt-doc-db's Rust types with their
// sqlite and postgres features and runs testdata/rich_adopt_rust.rs, the
// rich text guide's "From a Markdown column", over its repositories
// (#1348): on a SQLite file, and in a schema of its own on the Postgres
// behaviorServerDatabaseEnv names when it is set.
func TestAdoptDocInRust(t *testing.T) {
	dialects := []string{"sqlite"}
	if os.Getenv(behaviorServerDatabaseEnv) != "" {
		dialects = append(dialects, "postgres")
	}
	var cases []string
	for _, dialect := range dialects {
		for _, name := range richAdoptRustCases {
			cases = append(cases, name+", on "+dialect)
		}
	}
	runRustCrossTablesOnSQLite(t, "fixture-adopt-doc-db", "rich-adopt", richAdoptRustTest, cases, nil, true)
}
