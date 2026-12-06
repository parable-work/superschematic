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
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/pgtest"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

//go:embed testdata/workflow_named_rust.rs
var workflowNamedRustTest string

// TestWorkflowNamedRustServer builds fixture-workflow-named-db and
// fixture-workflow-named-api as a Rust server, once with the database's
// sqlite dialect listed first and once on Postgres (D116), and runs
// testdata/workflow_named_rust.rs over the generated router, with no
// socket under it, and the DDL the build writes: createIssue, a
// @tableOperation whose body may name the named state its row starts in,
// and its status's transition, which takes a named state's key (#817).
// The create route hands the body's stateId to the repositories' create as
// it is, and so to the behaviors' core (D103), whose refusals the server
// answers as 409 vetoed with the veto's code. Every case of
// workflowNamedServerCases must run on each database, and their answers
// must be the same.
//
// The test needs cargo, which it skips without, and runs outside -short;
// the Postgres half needs the database behaviorServerDatabaseEnv names.
func TestWorkflowNamedRustServer(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the generated Rust server's named states in -short mode")
	}
	cargo, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not found, skipping the generated Rust server's named states")
	}
	paths := testpaths.Local(t)
	// One target directory for both builds, so the second compiles only
	// what its dialect changes.
	target := os.Getenv("CARGO_TARGET_DIR")
	if target == "" {
		target = filepath.Join(testpaths.TempDir(t), "target")
	}
	onSQLite := runWorkflowNamedRustServer(t, cargo, paths, target, "sqlite")
	onPostgres := ""
	if os.Getenv(behaviorServerDatabaseEnv) == "" {
		t.Log("set " + behaviorServerDatabaseEnv + " to run the cases on Postgres too and hold the two runs' answers equal")
	} else {
		onPostgres = runWorkflowNamedRustServer(t, cargo, paths, target, "postgres")
	}
	checkRustRuns(t, "workflow_named", workflowNamedServerCases, onSQLite, onPostgres)
}

// runWorkflowNamedRustServer builds the two fixtures as a Rust server whose
// database's first dialect is dialect, lints the API's crate, and runs the
// named states' cases over its router: the test's output.
func runWorkflowNamedRustServer(t *testing.T, cargo string, paths naming.LocalPaths, target, dialect string) string {
	t.Helper()
	outputRoot := testpaths.TempDir(t)
	configure := func(service string, cfg *schemaconfig.SchemaConfig) {
		switch service {
		case workflowNamedDB:
			sql, _ := cfg.Outputs["sql"].(map[string]any)
			if sql == nil {
				sql = map[string]any{"enabled": true}
				cfg.Outputs["sql"] = sql
			}
			if dialect == "sqlite" {
				sql["dialects"] = []any{"sqlite", "postgres"}
			}
		case workflowNamedAPI:
			cfg.Outputs["api"] = map[string]any{"enabled": true, "language": APILanguageRust}
		}
	}
	for _, service := range []string{workflowNamedDB, workflowNamedAPI} {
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
		// Every operation of the API is served: none stays a method with a
		// warning.
		for _, warning := range result.Warnings {
			t.Errorf("%s: the build warned: %s", service, warning)
		}
	}

	apiDir := APIDir(outputRoot, workflowNamedAPI)
	crateDir := filepath.Join(outputRoot, "server", "workflow-named")
	for _, dir := range []string{"src", "tests"} {
		if err := os.MkdirAll(filepath.Join(crateDir, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	ddl := filepath.Join(crateDir, "create.sql")
	if dialect == "sqlite" {
		create, err := os.ReadFile(filepath.Join(SQLDir(outputRoot, workflowNamedDB), SQLiteSubdir, "create.sql"))
		if err != nil {
			t.Fatalf("the build wrote no SQLite DDL for %s: %v", workflowNamedDB, err)
		}
		if err := os.WriteFile(ddl, create, 0o644); err != nil {
			t.Fatal(err)
		}
	} else {
		pgtest.WriteCreateSQL(t, filepath.Join(SQLDir(outputRoot, workflowNamedDB), "create.sql"), ddl)
	}
	lock, err := os.ReadFile(filepath.Join(paths.HTTPRuntimeRust, "Cargo.lock"))
	if err != nil {
		t.Fatalf("the HTTP runtime's lockfile: %v", err)
	}
	for name, content := range map[string]string{
		"Cargo.toml":              fmt.Sprintf(workflowNamedRustManifest, naming.Default().RustAPICrate(workflowNamedAPI), filepath.ToSlash(apiDir)),
		"Cargo.lock":              string(lock),
		"src/lib.rs":              "//! The generated Rust server of " + workflowNamedAPI + ": see tests/.\n",
		"tests/workflow_named.rs": workflowNamedRustTest,
	} {
		if err := os.WriteFile(filepath.Join(crateDir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if keep := os.Getenv("RUST_E2E_KEEP"); keep != "" {
		_ = exec.Command("cp", "-R", outputRoot, keep).Run()
	}
	// The test crate's sqlite feature picks the store its test opens.
	lint, test := []string{"clippy", "--quiet", "--all-targets"}, []string{"test", "--quiet"}
	if dialect == "sqlite" {
		lint, test = append(lint, "--features", "sqlite"), append(test, "--features", "sqlite")
	}
	var out []byte
	for _, args := range [][]string{
		{"clippy", "--quiet", "--manifest-path", filepath.Join(apiDir, "Cargo.toml"), "--", "-D", "warnings"},
		append(lint, "--", "-D", "warnings"),
		append(test, "--", "--nocapture"),
	} {
		cmd := exec.Command(cargo, args...)
		cmd.Dir = crateDir
		cmd.Env = append(os.Environ(), "CARGO_TARGET_DIR="+target)
		out, err = cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("cargo %s in %s (%s): %v\n%s", strings.Join(args, " "), crateDir, dialect, err, out)
		}
	}
	return string(out)
}

// workflowNamedRustManifest is the test crate's Cargo.toml, given the API
// crate's name and its directory. Its sqlite feature says the API's
// database is a SQLite file.
const workflowNamedRustManifest = `# The generated Rust server of fixture-workflow-named-api (#817, D116).
[package]
name = "workflow-named"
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
