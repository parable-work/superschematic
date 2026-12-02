package generator

import (
	_ "embed"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
)

//go:embed testdata/behavior_blueprint_sqlite_go.go
var behaviorBlueprintSQLiteGoTest string

var behaviorBlueprintSQLiteGoCases = []string{
	"blueprint stamps jobs whose dependencies and workflow transitions serve over HTTP",
	"audit flag stamps four jobs with report blocked by audit over HTTP",
}

// TestBlueprintGoAPIOnSQLite builds fixture-blueprint-db (with SQLite) and
// fixture-blueprint-api as a Go API over it, then compiles, vets, and runs an
// end-to-end HTTP test over a SQLite file verifying Blueprint child stamping,
// Dependencies blockers, and Workflow transitions through the generated API
// routes. Skips in -short mode or without the rules archive.
func TestBlueprintGoAPIOnSQLite(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the generated Go Blueprint API end-to-end test in -short mode")
	}
	paths := testpaths.Local(t)
	archive := filepath.Join(paths.RulesGo, "lib", runtime.GOOS+"_"+runtime.GOARCH, "libsuperschematic_rules.a")
	if _, err := os.Stat(archive); err != nil {
		t.Skipf("the behaviors' core's archive is not staged at %s: run scripts/rules-archive.sh (make rules-archive)", archive)
	}
	outputRoot := testpaths.TempDir(t)
	configure := func(service string, cfg *schemaconfig.SchemaConfig) {
		if service != "fixture-blueprint-db" {
			return
		}
		sql, _ := cfg.Outputs["sql"].(map[string]any)
		if sql == nil {
			sql = map[string]any{}
			cfg.Outputs["sql"] = sql
		}
		sql["dialects"] = []any{"sqlite", "postgres"}
	}
	for _, service := range []string{"fixture-blueprint-db", "fixture-blueprint-api"} {
		schema, cfg, err := loader.LoadServiceWithConfig(filepath.Join(tsFixtures, service))
		if err != nil {
			t.Fatalf("load %s: %v", service, err)
		}
		configure(service, cfg)
		if _, err := Run(schema, cfg, Options{
			OutputRoot: outputRoot,
			Paths:      paths,
			Naming:     naming.Default(),
			Clock:      codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
			LoadDependency: func(name string) (*ir.Schema, error) {
				return loader.LoadService(filepath.Join(tsFixtures, name))
			},
			DependencyConfig: func(name string) (*schemaconfig.SchemaConfig, bool) {
				_, cfg, err := loader.LoadServiceWithConfig(filepath.Join(tsFixtures, name))
				if err != nil {
					return nil, false
				}
				configure(name, cfg)
				return cfg, true
			},
		}); err != nil {
			t.Fatalf("run %s: %v", service, err)
		}
	}

	apiDir := APIDir(outputRoot, "fixture-blueprint-api")
	if err := os.MkdirAll(filepath.Join(apiDir, "testdata"), 0o755); err != nil {
		t.Fatal(err)
	}
	ddl, err := os.ReadFile(filepath.Join(SQLDir(outputRoot, "fixture-blueprint-db"), SQLiteSubdir, "create.sql"))
	if err != nil {
		t.Fatalf("the build wrote no SQLite DDL for fixture-blueprint-db: %v", err)
	}
	if err := os.WriteFile(filepath.Join(apiDir, "testdata", "sqlite.sql"), ddl, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(apiDir, "behavior_blueprint_sqlite_test.go"), []byte(behaviorBlueprintSQLiteGoTest), 0o644); err != nil {
		t.Fatal(err)
	}
	env := []string{"CGO_LDFLAGS=" + archiveLDFlags(t)}
	var out []byte
	for _, args := range [][]string{
		{"mod", "edit", "-require=modernc.org/sqlite@" + sqliteDriverVersion},
		{"mod", "tidy"},
		{"vet", "./..."},
		{"test", "-count=1", "-v", "-run", "^TestBlueprintAPIOnSQLite$", "./..."},
	} {
		cmd := exec.Command("go", args...)
		cmd.Dir = apiDir
		cmd.Env = append(cmd.Environ(), env...)
		out, err = cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("go %s in the generated API module: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
	t.Logf("generated Blueprint API tests:\n%s", out)
	for _, name := range behaviorBlueprintSQLiteGoCases {
		if want := "--- PASS: TestBlueprintAPIOnSQLite/" + strings.ReplaceAll(name, " ", "_") + " "; !strings.Contains(string(out), want) {
			t.Errorf("the generated module's test did not pass %q", name)
		}
	}
}
