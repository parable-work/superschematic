package generator

import (
	_ "embed"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/pgtest"
	"github.com/parable-work/superschematic/internal/testpaths"
)

//go:embed testdata/table_operations_computed_go.go
var tableOperationsComputedGoTest string

// computedViewGoCases are the cases testdata/table_operations_computed_go.go
// runs, by name: the TypeScript server's (tsrestgen's computedCases) and
// the Rust server's.
var computedViewGoCases = []string{
	"a read fills a batch's progress from its rollups, counted at the read",
	"a list reads each row's progress",
	"a create and a delete answer the progress of the row as it is and as it was",
	"a step's blocked is its Dependencies' view",
	"a step deleted leaves the count",
	"a batch's rollups view answers the values its progress holds",
}

// TestTableOperationsGoServerFillsComputedMembers builds fixture-steps-db
// and fixture-steps-view-api as a Go server, once with the database's
// sqlite dialect listed first and once on Postgres, then writes
// testdata/table_operations_computed_go.go into the generated API module
// and runs it, after go vet: a read, a list, a create and a delete fill
// each @computed member from its use's view, read through the behaviors'
// core as the caller (#812, #1008), as the TypeScript and Rust servers do
// (tsrestgen's TestGeneratedComputedViewEndToEnd,
// TestTableOperationsRustServerFillsComputedMembers). Every table
// operation of the API is served: none stays a method of the
// implementation's with a warning.
//
// The module links the behaviors' core's static archive, which
// scripts/rules-archive.sh stages; the test skips without it and in -short
// mode, and its Postgres half without the database
// behaviorServerDatabaseEnv names.
func TestTableOperationsGoServerFillsComputedMembers(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the generated Go server's computed members in -short mode")
	}
	paths := testpaths.Local(t)
	archive := filepath.Join(paths.RulesGo, "lib", runtime.GOOS+"_"+runtime.GOARCH, "libsuperschematic_rules.a")
	if _, err := os.Stat(archive); err != nil {
		t.Skipf("the behaviors' core's archive is not staged at %s: run scripts/rules-archive.sh (make rules-archive)", archive)
	}
	for _, dialect := range []string{"sqlite", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			if dialect == "postgres" && os.Getenv(behaviorServerDatabaseEnv) == "" {
				t.Skip("set " + behaviorServerDatabaseEnv + " to run the generated Go server's computed members against Postgres")
			}
			runComputedViewGoServer(t, paths, dialect)
		})
	}
}

// runComputedViewGoServer builds the two fixtures as a Go server whose
// database's first dialect is dialect, and runs the cases over its routes.
func runComputedViewGoServer(t *testing.T, paths naming.LocalPaths, dialect string) {
	outputRoot := testpaths.TempDir(t)
	for _, warning := range buildComputedView(t, paths, outputRoot, APILanguageGo, dialect) {
		t.Errorf("the build warned: %s", warning)
	}

	apiDir := APIDir(outputRoot, computedViewAPI)
	// tables.go fills each view's columns from the row and its @computed
	// members from the use's view, and the interface holds no table
	// operation.
	for file, wants := range map[string][]string{
		"tables.go": {
			"func asBatchView(row *fixturestepsdb.Batch) types.BatchView",
			"func computeBatchView(ctx context.Context, tx orm.TxInterface, row *fixturestepsdb.Batch, view *types.BatchView) error",
			"readRollups, err := tx.GetBatchRepository().Rollups().View(ctx, *row.Id)",
			`tableComputed(readRollups, "values", &view.Progress)`,
			"readDependencies, err := tx.GetStepRepository().Dependencies().View(ctx, *row.Id)",
			`tableComputed(readDependencies, "blocked", &view.Blocked)`,
		},
		"routes.go": {"tableBatchesGetBatch(", "tableStepsGetStep("},
	} {
		data, err := os.ReadFile(filepath.Join(apiDir, file))
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range wants {
			if !strings.Contains(string(data), want) {
				t.Errorf("%s lacks %s", file, want)
			}
		}
	}
	interfaces, err := os.ReadFile(filepath.Join(apiDir, "interfaces.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, method := range []string{"ListBatches(", "GetBatch(", "CreateBatch(", "DeleteBatch(", "CreateStep(", "GetStep("} {
		if strings.Contains(string(interfaces), method) {
			t.Errorf("interfaces.go holds %s, a table operation the server serves", method)
		}
	}

	if err := os.MkdirAll(filepath.Join(apiDir, "testdata"), 0o755); err != nil {
		t.Fatal(err)
	}
	ddl := filepath.Join(apiDir, "testdata", "create.sql")
	if dialect == "sqlite" {
		create, err := os.ReadFile(filepath.Join(SQLDir(outputRoot, computedViewDB), SQLiteSubdir, "create.sql"))
		if err != nil {
			t.Fatalf("the build wrote no SQLite DDL for %s: %v", computedViewDB, err)
		}
		if err := os.WriteFile(ddl, create, 0o644); err != nil {
			t.Fatal(err)
		}
	} else {
		pgtest.WriteCreateSQL(t, filepath.Join(SQLDir(outputRoot, computedViewDB), "create.sql"), ddl)
	}
	if err := os.WriteFile(filepath.Join(apiDir, "table_operations_computed_test.go"), []byte(tableOperationsComputedGoTest), 0o644); err != nil {
		t.Fatal(err)
	}
	env := []string{"CGO_LDFLAGS=" + archiveLDFlags(t), "COMPUTED_VIEW_DIALECT=" + dialect}
	var out []byte
	for _, args := range [][]string{
		{"mod", "edit", "-require=modernc.org/sqlite@" + sqliteDriverVersion},
		{"mod", "tidy"},
		{"vet", "./..."},
		{"test", "-count=1", "-v", "-run", "^TestComputedView$", "./..."},
	} {
		cmd := exec.Command("go", args...)
		cmd.Dir = apiDir
		// Environ sets PWD to Dir, which keeps the module's relative
		// replace paths valid under a symlinked temp dir.
		cmd.Env = append(cmd.Environ(), env...)
		out, err = cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("go %s in the generated API module: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
	t.Logf("generated API tests on %s:\n%s", dialect, out)
	for _, name := range computedViewGoCases {
		if want := "--- PASS: TestComputedView/" + strings.ReplaceAll(name, " ", "_") + " "; !strings.Contains(string(out), want) {
			t.Errorf("the generated module's test on %s did not pass %q", dialect, name)
		}
	}
}
