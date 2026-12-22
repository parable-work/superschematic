package generator

import (
	_ "embed"
	"os"
	"testing"
)

//go:embed testdata/rich_derive_rust.rs
var richDeriveRustTest string

// richDeriveRustCases are the cases testdata/rich_derive_rust.rs runs on
// each dialect, tsgen's richDeriveCases in Rust.
var richDeriveRustCases = []string{
	"a page that links to another is in its backlinks until the link goes",
	"an app's references and a document's do not touch one another",
	"a backlink from a page its reader may not see stays hidden",
	"a Collaborative commit keeps the references of the document it commits",
	"search finds the words of a document its reader may see, and not its JSON's",
}

// TestRichDeriveInRust builds fixture-rich-derive-db's Rust types with
// their sqlite and postgres features and runs testdata/rich_derive_rust.rs
// over its repositories (#1348): on a SQLite file, and in a schema of its
// own on the Postgres behaviorServerDatabaseEnv names when it is set.
func TestRichDeriveInRust(t *testing.T) {
	dialects := []string{"sqlite"}
	if os.Getenv(behaviorServerDatabaseEnv) != "" {
		dialects = append(dialects, "postgres")
	}
	var cases []string
	for _, dialect := range dialects {
		for _, name := range richDeriveRustCases {
			cases = append(cases, name+", on "+dialect)
		}
	}
	runRustCrossTablesOnSQLite(t, "fixture-rich-derive-db", "rich-derive", richDeriveRustTest, cases, nil, true)
}
