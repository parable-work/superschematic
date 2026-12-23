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

//go:embed testdata/sqlite/rich_derive_results_test.go
var richDeriveResultsTest string

// richDeriveCases are the cases rich_derive_results_test.go runs, tsgen's
// richDeriveCases in Go.
var richDeriveCases = []string{
	"a page that links to another is in its backlinks until the link goes",
	"an app's references and a document's do not touch one another",
	"a backlink from a page its reader may not see stays hidden",
	"a Collaborative commit keeps the references of the document it commits",
	"search finds the words of a document its reader may see, and not its JSON's",
}

// TestRichDeriveInTheGoRepositories runs
// testdata/sqlite/rich_derive_results_test.go in fixture-rich-derive-db's
// generated Go ORM (#1348), over a SQLite file and, with the Postgres at
// SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL, there too: every case of
// richDeriveCases must pass on each.
func TestRichDeriveInTheGoRepositories(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the generated ORM's build in -short mode")
	}
	const fixture = "fixture-rich-derive-db"
	schema, err := loader.LoadService(filepath.Join(fixturesDir, fixture), loader.WithRegistry(registry.New(naming.Default())))
	if err != nil {
		t.Fatal(err)
	}
	ormDir := generateBehaviorORMModule(t, testpaths.Local(t), fixture, func(o *Options) { o.SQLite = true })
	out := runSQLiteTestIn(t, ormDir, schema, fixture, richDeriveResultsTest, "TestRichDeriveOnSQLite")
	dialects := []string{"sqlite"}
	if os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL") != "" {
		dialects = append(dialects, "postgres")
	}
	for _, dialect := range dialects {
		for _, name := range richDeriveCases {
			if want := "--- PASS: TestRichDeriveOnSQLite/" + dialect + "/" + strings.ReplaceAll(name, " ", "_") + " "; !strings.Contains(out, want) {
				t.Errorf("the generated module's test did not pass %q on %s:\n%s", name, dialect, out)
			}
		}
	}
}
