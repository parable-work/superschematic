package tsgen

import (
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/parable-work/superschematic/internal/testpaths"
)

// runMergeDoc runs testdata/orm/merge_doc.test.ts, the end-to-end test of
// the documents a merge writes (D147, #1348), on either dialect. An editor's
// copy of a draft is loro-crdt's, which the browser package
// (runtime/richtext/typescript) installs.
func runMergeDoc(t *testing.T, sqlite bool) {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping the generated repositories' end-to-end check in -short mode")
	}
	bun, err := exec.LookPath("bun")
	if err != nil {
		testpaths.RequireOrSkipTS(t, "bun not found, which runs the generated repositories")
	}
	browser := filepath.Join(testpaths.RepoRoot(t), "runtime", "richtext", "typescript")
	testpaths.BuildTypeScriptPackage(t, bun, browser)
	runFeature(t, featureRun{
		fixture: "fixture-merge-doc-db",
		test:    "merge_doc.test.ts",
		cases: []string{
			"a table's documents name the row that stays",
			"a key that is a text, and a page that names itself",
			"documents people edit together name it, in the row and in the draft",
			"an editor who has a board open comes to the same document",
			"words that wait to commit go on waiting",
			"a board whose documents are frozen refuses no merge, and its draft waits",
			"a person whose accounts merge is not told again",
			"a caller who may not write a document's row is refused, and nothing is written",
			"a merge that fails leaves documents, drafts and editors as they were",
			"a deleted page has its documents written, and a deleted board keeps its own",
		},
		env:  []string{"LORO_CRDT=" + filepath.Join(browser, "node_modules", "loro-crdt")},
		keep: "MERGE_DOC_KEEP",
	}, sqlite)
}

// TestMergeDocEndToEnd generates fixture-merge-doc-db's TypeScript package
// and runs testdata/orm/merge_doc.test.ts in it with bun over the generated
// create.sql in a schema of its own at
// SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL. It skips without the database.
func TestMergeDocEndToEnd(t *testing.T) { runMergeDoc(t, false) }

// TestMergeDocEndToEndOnSQLite runs the same cases on SQLite, over the
// ./orm/sqlite entry's repositories.
func TestMergeDocEndToEndOnSQLite(t *testing.T) { runMergeDoc(t, true) }
