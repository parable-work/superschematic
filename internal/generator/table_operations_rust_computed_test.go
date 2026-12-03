package generator

import (
	_ "embed"
	"fmt"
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
	ir "github.com/parable-work/superschematic/ir"
)

//go:embed testdata/table_operations_computed.rs
var tableOperationsComputedTest string

// computedViewDB and computedViewAPI are the fixtures of a view whose
// members hold values the behaviors of its table compute at a read
// (#812): fixture-steps-view-api's BatchView's progress is
// @computed("rollups.values") and its StepView's blocked
// @computed("dependencies.blocked"), over fixture-steps-db.
const computedViewDB, computedViewAPI = "fixture-steps-db", "fixture-steps-view-api"

// buildComputedView builds fixture-steps-db and fixture-steps-view-api into
// outputRoot with the API in language, the database's first SQL dialect
// dialect, and returns the build's warnings, the API's.
func buildComputedView(t *testing.T, paths naming.LocalPaths, outputRoot, language, dialect string) []string {
	t.Helper()
	configure := func(service string, cfg *schemaconfig.SchemaConfig) {
		switch service {
		case computedViewDB:
			// A DB service always writes its Go types, which its Go ORM
			// imports.
			types := map[string]any{"go": map[string]any{"enabled": true}}
			if language == APILanguageRust {
				types["rust"] = map[string]any{"enabled": true}
			}
			dialects := []any{"postgres", "sqlite"}
			if dialect == "sqlite" {
				dialects = []any{"sqlite", "postgres"}
			}
			cfg.Outputs = map[string]any{"types": types, "sql": map[string]any{"dialects": dialects}}
		case computedViewAPI:
			lang := "rust"
			if language == APILanguageGo {
				lang = "go"
			}
			cfg.Outputs = map[string]any{
				"types": map[string]any{lang: map[string]any{"enabled": true}},
				"api":   map[string]any{"enabled": true, "language": language},
			}
		}
	}
	var warnings []string
	for _, service := range []string{computedViewDB, computedViewAPI} {
		schema, cfg, err := loader.LoadServiceWithConfig(filepath.Join(tsFixtures, service))
		if err != nil {
			t.Fatalf("load %s: %v", service, err)
		}
		configure(service, cfg)
		result, err := Run(schema, cfg, Options{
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
		})
		if err != nil {
			t.Fatalf("run %s: %v", service, err)
		}
		warnings = append(warnings, result.Warnings...)
	}
	return warnings
}

// TestGoServerLeavesComputedViewsToTheImplementation: the Go server serves
// a view of columns, so a table operation whose result holds a @computed
// member stays a method the project implements, of which the build warns
// (#812); the operations whose views hold none it serves.
func TestGoServerLeavesComputedViewsToTheImplementation(t *testing.T) {
	warnings := buildComputedView(t, testpaths.Local(t), testpaths.TempDir(t), APILanguageGo, "postgres")
	var left []string
	for _, warning := range warnings {
		if strings.Contains(warning, "@computed") {
			left = append(left, warning)
		}
	}
	for _, op := range []string{"Batches.listBatches", "Batches.getBatch", "Batches.createBatch", "Batches.deleteBatch", "Steps.createStep", "Steps.getStep"} {
		if !warnsOf(left, op) {
			t.Errorf("the build did not warn that the Go server leaves %s to the implementation: %q", op, warnings)
		}
	}
	for _, warning := range left {
		if !strings.Contains(warning, "the Go server writes handlers for a view of columns so far") {
			t.Errorf("warning %q does not say why", warning)
		}
	}
}

// warnsOf reports whether one of warnings names op.
func warnsOf(warnings []string, op string) bool {
	for _, warning := range warnings {
		if strings.Contains(warning, "the Go server writes no handler for "+op+", a @tableOperation") {
			return true
		}
	}
	return false
}

// TestTableOperationsRustServerFillsComputedMembers builds
// fixture-steps-db and fixture-steps-view-api as a Rust server, once with
// the database's sqlite dialect listed first and once on Postgres, and
// runs the generated router, with no socket under it, over the DDL the
// build writes (testdata/table_operations_computed.rs): a read, a list, a
// create and a delete fill each @computed member from its use's view, read
// through the behaviors' core as the caller (#812). The cases are the
// TypeScript server's (tsrestgen's TestGeneratedComputedViewEndToEnd).
//
// The test needs cargo, which it skips without, and runs outside -short;
// the Postgres half needs the database behaviorServerDatabaseEnv names.
func TestTableOperationsRustServerFillsComputedMembers(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the generated Rust server's computed members in -short mode")
	}
	cargo, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not found, skipping the generated Rust server's computed members")
	}
	paths := testpaths.Local(t)
	for _, dialect := range []string{"sqlite", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			if dialect == "postgres" && os.Getenv(behaviorServerDatabaseEnv) == "" {
				t.Skip("set " + behaviorServerDatabaseEnv + " to run the generated Rust server's computed members against Postgres")
			}
			runComputedViewRustServer(t, cargo, paths, dialect)
		})
	}
}

// runComputedViewRustServer builds the two fixtures as a Rust server whose
// database's first dialect is dialect, and runs the cases over its router.
func runComputedViewRustServer(t *testing.T, cargo string, paths naming.LocalPaths, dialect string) {
	outputRoot := testpaths.TempDir(t)
	// Every table operation of the API is served: none stays a method
	// with a warning.
	for _, warning := range buildComputedView(t, paths, outputRoot, APILanguageRust, dialect) {
		t.Errorf("the build warned: %s", warning)
	}

	apiDir := APIDir(outputRoot, computedViewAPI)
	crateDir := filepath.Join(outputRoot, "server", "computed-view")
	for _, dir := range []string{"src", "tests"} {
		if err := os.MkdirAll(filepath.Join(crateDir, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	ddl := filepath.Join(crateDir, "create.sql")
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
	lock, err := os.ReadFile(filepath.Join(paths.HTTPRuntimeRust, "Cargo.lock"))
	if err != nil {
		t.Fatalf("the HTTP runtime's lockfile: %v", err)
	}
	for name, content := range map[string]string{
		"Cargo.toml":             fmt.Sprintf(tableOperationsComputedManifest, naming.Default().RustAPICrate(computedViewAPI), filepath.ToSlash(apiDir)),
		"Cargo.lock":             string(lock),
		"src/lib.rs":             "//! The generated Rust server of fixture-steps-view-api: see tests/.\n",
		"tests/computed_view.rs": tableOperationsComputedTest,
	} {
		if err := os.WriteFile(filepath.Join(crateDir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	target := os.Getenv("CARGO_TARGET_DIR")
	if target == "" {
		target = filepath.Join(outputRoot, "target")
	}
	test := []string{"test", "--quiet"}
	if dialect == "sqlite" {
		test = append(test, "--features", "sqlite")
	}
	for _, args := range [][]string{
		{"clippy", "--quiet", "--manifest-path", filepath.Join(apiDir, "Cargo.toml"), "--", "-D", "warnings"},
		test,
	} {
		cmd := exec.Command(cargo, args...)
		cmd.Dir = crateDir
		cmd.Env = append(os.Environ(), "CARGO_TARGET_DIR="+target)
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("cargo %s in %s: %v\n%s", args[0], crateDir, err, out)
		}
		t.Logf("cargo %s:\n%s", args[0], out)
	}
}

// tableOperationsComputedManifest is the test crate's Cargo.toml, given the
// API crate's name and its directory. Its sqlite feature says the API's
// database is a SQLite file.
const tableOperationsComputedManifest = `# The generated Rust server of fixture-steps-view-api (#812).
[package]
name = "computed-view"
version = "0.0.0"
edition = "2021"
publish = false

[features]
sqlite = []

[dev-dependencies]
async-trait = "0.1.89"
axum = "0.8.9"
http = "1"
http-body-util = "0.1.3"
serde_json = "1.0.149"
tokio = { version = "1.52.2", features = ["macros", "rt-multi-thread"] }
tower = { version = "0.5", features = ["util"] }
api = { package = %q, path = %q }

# Its own workspace, so no manifest above the test's directory claims it.
[workspace]
`
