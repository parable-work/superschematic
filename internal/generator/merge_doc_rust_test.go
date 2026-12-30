package generator

import (
	_ "embed"
	"os"
	"testing"
)

//go:embed testdata/merge_doc_rust.rs
var mergeDocRustTest string

// mergeDocRustCases are the cases testdata/merge_doc_rust.rs runs on each
// dialect, the Go and TypeScript repositories' merge_doc cases in Rust. An
// open editor's copy is held in rules-behaviors/tests/collaborative_repoint.rs.
var mergeDocRustCases = []string{
	"a table's documents name the row that stays",
	"a key that is a text",
	"documents people edit together name it, in the row and in the draft",
	"a board whose documents are frozen refuses no merge, and its draft waits",
	"a person whose accounts merge is not told again",
	"a merge that is refused or fails leaves documents and drafts as they were",
	"a deleted page has its documents written, and a deleted board keeps its own",
}

// TestMergeDocInRust builds fixture-merge-doc-db's Rust types with their
// sqlite and postgres features and runs testdata/merge_doc_rust.rs over its
// repositories (D147, #1348): on a SQLite file, and in a schema of its own
// on the Postgres behaviorServerDatabaseEnv names when it is set.
func TestMergeDocInRust(t *testing.T) {
	dialects := []string{"sqlite"}
	if os.Getenv(behaviorServerDatabaseEnv) != "" {
		dialects = append(dialects, "postgres")
	}
	var cases []string
	for _, dialect := range dialects {
		for _, name := range mergeDocRustCases {
			cases = append(cases, name+", on "+dialect)
		}
	}
	runRustCrossTablesOnSQLite(t, "fixture-merge-doc-db", "merge-doc", mergeDocRustTest, cases, nil, true)
}
