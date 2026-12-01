package generator

import (
	_ "embed"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/pgtest"
	"github.com/parable-work/superschematic/internal/testpaths"
)

//go:embed testdata/search_environment_go.go
var searchEnvironmentGoTest string

const (
	searchEnvSourceFixture = "fixture-search-env-db"
	searchEnvIndexFixture  = "fixture-search-index-db"
)

// searchEnvironmentGoCases are the cases testdata/search_environment_go.go runs:
// environment-wide search parity (#740) matching TypeScript's
// searchEnvironmentCases and Rust's searchEnvironmentRustCases.
var searchEnvironmentGoCases = []string{
	"one search ranks the rows of both databases, and two principals each get exactly their rows, with right totals",
	"a party's grant in one database reaches its rows there alone, and once revoked they stop showing after that database's worker drains",
	"a delete, a soft delete and an audience change leave the index once the worker drains, and a late write never overwrites a newer one",
	"the parity file's searches answer the same titles over the environment's index as over a database's (#740)",
}

func environmentSearchTestDSN() string {
	if dsn := os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL"); dsn != "" {
		return dsn
	}
	return os.Getenv(behaviorServerDatabaseEnv)
}

func generateGoEnvironmentSearchFixtures(t *testing.T, outputRoot string, paths naming.LocalPaths) {
	t.Helper()
	for _, db := range []string{searchEnvSourceFixture, searchEnvIndexFixture} {
		schema, cfg, err := loader.LoadServiceWithConfig(filepath.Join(tsFixtures, db))
		if err != nil {
			t.Fatalf("load %s: %v", db, err)
		}
		types, _ := cfg.Outputs["types"].(map[string]any)
		if types == nil {
			types = map[string]any{}
			cfg.Outputs["types"] = types
		}
		types["go"] = map[string]any{"enabled": true}
		if _, err := Run(schema, cfg, Options{
			OutputRoot:       outputRoot,
			Paths:            paths,
			Naming:           naming.Default(),
			Clock:            codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
			DependencyConfig: func(string) (*schemaconfig.SchemaConfig, bool) { return nil, false },
		}); err != nil {
			t.Fatalf("run %s: %v", db, err)
		}
	}
}

// TestGoEnvironmentSearchGenerates verifies under -short that both
// fixture-search-env-db and fixture-search-index-db generate Go types, ORMs,
// and crosstable.go cleanly (#740).
func TestGoEnvironmentSearchGenerates(t *testing.T) {
	paths := testpaths.Local(t)
	outputRoot := t.TempDir()
	generateGoEnvironmentSearchFixtures(t, outputRoot, paths)

	srcCross, err := os.ReadFile(filepath.Join(ORMDir(outputRoot, searchEnvSourceFixture), "crosstable.go"))
	if err != nil {
		t.Fatalf("read source crosstable.go: %v", err)
	}
	for _, want := range []string{"CrossTableDefinitions()", "crosstable.EnvironmentSource", "ReachCondition(", "GrantsTable()", "CopiedGrants("} {
		if !strings.Contains(string(srcCross), want) {
			t.Errorf("source crosstable.go missing %q", want)
		}
	}

	idxCross, err := os.ReadFile(filepath.Join(ORMDir(outputRoot, searchEnvIndexFixture), "crosstable.go"))
	if err != nil {
		t.Fatalf("read index crosstable.go: %v", err)
	}
	for _, want := range []string{".WithEnvironment(", "environment_search_index", "search_unaccent"} {
		if !strings.Contains(string(idxCross), want) {
			t.Errorf("index crosstable.go missing %q", want)
		}
	}
}

// TestGoEnvironmentSearchEndToEnd generates fixture-search-env-db and
// fixture-search-index-db Go types and ORMs (#740), applies their create.sql in
// three schemas (east, west, search) on Postgres, and runs
// testdata/search_environment_go.go including every parity case from
// runtime/http/testdata/search_tables_parity.json.
func TestGoEnvironmentSearchEndToEnd(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping Go environment search end to end in -short mode")
	}
	dsn := environmentSearchTestDSN()
	if dsn == "" {
		t.Skip("set SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL (or " + behaviorServerDatabaseEnv + ") to run Go environment search against Postgres")
	}
	paths := testpaths.Local(t)
	outputRoot := t.TempDir()
	generateGoEnvironmentSearchFixtures(t, outputRoot, paths)

	sourceORMDir := ORMDir(outputRoot, searchEnvSourceFixture)
	indexORMDir := ORMDir(outputRoot, searchEnvIndexFixture)
	indexTypesDir := TypesDir(outputRoot, "go", searchEnvIndexFixture)
	if err := os.MkdirAll(filepath.Join(sourceORMDir, "testdata"), 0o755); err != nil {
		t.Fatal(err)
	}
	pgtest.WriteCreateSQL(t, filepath.Join(SQLDir(outputRoot, searchEnvSourceFixture), "create.sql"), filepath.Join(sourceORMDir, "testdata", "create_source.sql"))
	pgtest.WriteCreateSQL(t, filepath.Join(SQLDir(outputRoot, searchEnvIndexFixture), "create.sql"), filepath.Join(sourceORMDir, "testdata", "create_index.sql"))
	if err := os.WriteFile(filepath.Join(sourceORMDir, "testdata", "search_tables_parity.json"), []byte(searchParityJSON(t)), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(sourceORMDir, "search_environment_test.go"), []byte(searchEnvironmentGoTest), 0o644); err != nil {
		t.Fatal(err)
	}

	n := naming.Default()
	indexORMMod := n.GoORMModule(searchEnvIndexFixture)
	indexTypesMod := n.GoTypesModule(searchEnvIndexFixture)
	env := []string{"CGO_LDFLAGS=" + archiveLDFlags(t), "SEARCH_TEST_DATABASE_URL=" + dsn}
	var out []byte
	for _, args := range [][]string{
		{
			"mod", "edit",
			"-require=" + indexORMMod + "@v0.0.0-00010101000000-000000000000",
			"-replace=" + indexORMMod + "=" + indexORMDir,
			"-require=" + indexTypesMod + "@v0.0.0-00010101000000-000000000000",
			"-replace=" + indexTypesMod + "=" + indexTypesDir,
		},
		{"mod", "tidy"},
		{"vet", "./..."},
		{"test", "-count=1", "-v", "-run", "TestEnvironmentSearch", "./..."},
	} {
		cmd := exec.Command("go", args...)
		cmd.Dir = sourceORMDir
		cmd.Env = append(cmd.Environ(), env...)
		var err error
		out, err = cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("go %s in generated ORM module: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
	t.Logf("generated Go environment search tests:\n%s", out)
	for _, name := range searchEnvironmentGoCases {
		if want := "--- PASS: TestEnvironmentSearch/" + strings.ReplaceAll(name, " ", "_") + " "; !strings.Contains(string(out), want) {
			t.Errorf("the generated module's test did not pass %q", name)
		}
	}
}
