package ormgen

import (
	_ "embed"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/testpaths"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
)

//go:embed testdata/sqlite/merge_doc_results_test.go
var mergeDocResultsTest string

// mergeDocCases are the cases merge_doc_results_test.go runs, tsgen's
// mergeDocCases in Go.
var mergeDocCases = []string{
	"a table's documents name the row that stays",
	"a key that is a text, and a page that names itself",
	"documents people edit together name it, in the row and in the draft",
	"words that wait to commit go on waiting",
	"a board whose documents are frozen refuses no merge, and its draft waits",
	"a person whose accounts merge is not told again",
	"a caller who may not write a document's row is refused, and nothing is written",
	"a merge that fails leaves documents, drafts and editors as they were",
	"a deleted page has its documents written, and a deleted board keeps its own",
}

// TestMergeDocInTheGoRepositories runs
// testdata/sqlite/merge_doc_results_test.go in fixture-merge-doc-db's
// generated Go ORM (D147, #1348), over a SQLite file and, with the Postgres
// at SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL, there too: every case of
// mergeDocCases must pass on each.
func TestMergeDocInTheGoRepositories(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the generated ORM's build in -short mode")
	}
	const fixture = "fixture-merge-doc-db"
	schema, err := loader.LoadService(filepath.Join(fixturesDir, fixture), loader.WithRegistry(registry.New(naming.Default())))
	if err != nil {
		t.Fatal(err)
	}
	ormDir := generateBehaviorORMModule(t, testpaths.Local(t), fixture, func(o *Options) { o.SQLite = true })
	out := runSQLiteTestIn(t, ormDir, schema, fixture, mergeDocResultsTest, "TestMergeDoc")
	dialects := []string{"sqlite"}
	if os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL") != "" {
		dialects = append(dialects, "postgres")
	}
	for _, dialect := range dialects {
		for _, name := range mergeDocCases {
			if want := "--- PASS: TestMergeDoc/" + dialect + "/" + strings.ReplaceAll(name, " ", "_") + " "; !strings.Contains(out, want) {
				t.Errorf("the generated module's test did not pass %q on %s:\n%s", name, dialect, out)
			}
		}
	}
}
