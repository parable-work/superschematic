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

//go:embed testdata/sqlite/rich_adopt_results_test.go
var adoptDocResultsTest string

// adoptDocCases are the cases rich_adopt_results_test.go runs, tsgen's
// adoptDocCases in Go.
var adoptDocCases = []string{
	"a Markdown column fills the document beside it, in batches",
	"a row whose document the field refuses is left, and the rest are filled",
	"a draft that waits starts again from what is written",
	"a draft committed first is what the document is filled from",
}

// TestAdoptDocInTheGoRepositories runs
// testdata/sqlite/rich_adopt_results_test.go in fixture-adopt-doc-db's
// generated Go ORM (#1348), over a SQLite file and, with the Postgres at
// SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL, there too: every case of
// adoptDocCases must pass on each.
func TestAdoptDocInTheGoRepositories(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the generated ORM's build in -short mode")
	}
	const fixture = "fixture-adopt-doc-db"
	schema, err := loader.LoadService(filepath.Join(fixturesDir, fixture), loader.WithRegistry(registry.New(naming.Default())))
	if err != nil {
		t.Fatal(err)
	}
	ormDir := generateBehaviorORMModule(t, testpaths.Local(t), fixture, func(o *Options) { o.SQLite = true })
	out := runSQLiteTestIn(t, ormDir, schema, fixture, adoptDocResultsTest, "TestAdoptDocOnSQLite")
	dialects := []string{"sqlite"}
	if os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL") != "" {
		dialects = append(dialects, "postgres")
	}
	for _, dialect := range dialects {
		for _, name := range adoptDocCases {
			if want := "--- PASS: TestAdoptDocOnSQLite/" + dialect + "/" + strings.ReplaceAll(name, " ", "_") + " "; !strings.Contains(out, want) {
				t.Errorf("the generated module's test did not pass %q on %s:\n%s", name, dialect, out)
			}
		}
	}
}
