package ormgen

import (
	_ "embed"
	"os"
	"path/filepath"
	"testing"

	"github.com/parable-work/superschematic/internal/testpaths"
)

// ptTreeCopyFixture is the fixture whose rows Tree's copy copies (#1360).
const ptTreeCopyFixture = "fixture-pt-copy-db"

// The generated module's tests of fixture-pt-copy-db: the cases, which run
// over the repositories' interfaces, and each dialect's opening of the
// database.
var (
	//go:embed testdata/pttree/copy_cases_test.go
	ptTreeCasesTest string
	//go:embed testdata/pttree/copy_postgres_test.go
	ptTreePostgresTest string
	//go:embed testdata/pttree/copy_sqlite_test.go
	ptTreeSQLiteTest string
)

// TestPtTreeCopyOnPostgres holds the Go repositories to what tsgen's
// TestPtTreeCopyEndToEnd holds the TypeScript ones to (#1360): a copy of
// rows their caller reads and may not write, which stay as they were, and
// the new rows' owner, stamps and tenant.
func TestPtTreeCopyOnPostgres(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the generated ORM's end-to-end check in -short mode")
	}
	if os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL") == "" {
		t.Skip("set SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL to run the generated ORM against Postgres")
	}
	paths := testpaths.Local(t)
	orderedArchive(t, paths)
	reg, schema := workspacesSchema(t, ptTreeCopyFixture)
	ormDir := generateBehaviorORMModuleOf(t, paths, reg, schema, ptTreeCopyFixture)
	for name, source := range map[string]string{"copy_cases_test.go": ptTreeCasesTest, "copy_postgres_test.go": ptTreePostgresTest} {
		if err := os.WriteFile(filepath.Join(ormDir, name), []byte(source), 0o644); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	runORMModule(t, ormDir)
}

// TestPtTreeCopyOnSQLite holds the repositories on SQLite to the same cases,
// on a SQLite file.
func TestPtTreeCopyOnSQLite(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the generated ORM's SQLite check in -short mode")
	}
	paths := testpaths.Local(t)
	orderedArchive(t, paths)
	reg, schema := workspacesSchema(t, ptTreeCopyFixture)
	ormDir := generateBehaviorORMModuleOf(t, paths, reg, schema, ptTreeCopyFixture, func(o *Options) { o.SQLite = true })
	if err := os.WriteFile(filepath.Join(ormDir, "copy_cases_test.go"), []byte(ptTreeCasesTest), 0o644); err != nil {
		t.Fatalf("write the cases: %v", err)
	}
	runSQLiteTestIn(t, ormDir, schema, ptTreeCopyFixture, ptTreeSQLiteTest, "TestPtTreeCopy")
}
