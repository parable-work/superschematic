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

//go:embed testdata/audience_levels_rust.rs
var audienceLevelsRustTest string

// audienceParity are the calls runtime mode's handler answers as the
// generated server does (#1325), which rules-runtime's tests make of it.
//
//go:embed testdata/audience_parity.json
var audienceParity string

//go:embed testdata/audience_levels_rust_postgres.rs
var audienceLevelsRustPostgres string

//go:embed testdata/audience_levels_rust_sqlite.rs
var audienceLevelsRustSQLite string

// audienceLevelsRustCases are the cases testdata/audience_levels_rust.rs
// runs, by name: the TypeScript server's (tsrestgen's audienceLevelsCases),
// and four of the Rust server's own.
var audienceLevelsRustCases = []string{
	"the answers runtime mode gives for the same rows and callers",
	"a reader reads the row and its conversation, and is refused each write with the level it lacks",
	"a commenter comments, resolves a thread and proposes a change, and may not change the row",
	"an editor changes and deletes the row, and may not change whom it is shared with",
	"its owner shares the row, and so does an editor who holds the permission to",
	"a row its caller does not read is not there, whatever the call",
	"a row everyone sees gives everyone the level it names, and the later ones to those it lists",
	"a row that inherits holds its parent's levels, and follows them through every folder between",
	"a create under a row, and a move there, needs its caller to be able to write that row",
	"a proposal asks for what its fields would ask of an update",
	"an agent run holds the level of whom it acts for, and reads alone where the row says so",
	"a reader reads the row's references and files, and an editor changes them",
	"a table with read and edit alone asks edit for a comment, and keeps its owner to its owner",
	"a proposal under a row that is not there for its caller is answered alike whether one holds the key",
	"repositories opened for no caller, and the system's, are held to no level",
	"a proposal asks the project's own rule who holds the permission to share",
}

// TestRustAudienceLevelsEndToEnd builds fixture-audience-levels-db's Rust
// types and fixture-audience-levels-api as a Rust server (#1324), and
// serves its router over the Rust repositories on Postgres, in a schema of
// its own at SUPERSCHEMATIC_RULES_TEST_DATABASE_URL:
// testdata/audience_levels_rust.rs holds each caller to the level it has on
// a row, and every case of audienceLevelsRustCases must run.
//
// The test needs cargo, which it skips without, the database, and runs
// outside -short.
func TestRustAudienceLevelsEndToEnd(t *testing.T) {
	dsn := os.Getenv(behaviorServerDatabaseEnv)
	if dsn == "" {
		t.Skip("set " + behaviorServerDatabaseEnv + " to run the generated Rust server's levels against Postgres")
	}
	runAudienceLevelsRust(t, "postgres", audienceLevelsRustPostgres, "LEVELS_TEST_DATABASE_URL="+dsn)
}

// TestRustAudienceLevelsEndToEndOnSQLite is TestRustAudienceLevelsEndToEnd
// over the repositories on a SQLite file (D116), which needs no database
// server.
func TestRustAudienceLevelsEndToEndOnSQLite(t *testing.T) {
	runAudienceLevelsRust(t, "sqlite", audienceLevelsRustSQLite)
}

// runAudienceLevelsRust builds the fixtures with dialect the API's
// database, and runs testdata/audience_levels_rust.rs with store, the
// dialect's half of it, in env.
func runAudienceLevelsRust(t *testing.T, dialect, store string, env ...string) {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping the generated Rust server's levels in -short mode")
	}
	cargo, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not found, skipping the generated Rust server's levels")
	}
	const db, api = "fixture-audience-levels-db", "fixture-audience-levels-api"
	paths := testpaths.Local(t)
	outputRoot := testpaths.TempDir(t)
	load := func(service string) (*ir.Schema, *schemaconfig.SchemaConfig) {
		t.Helper()
		schema, cfg, err := loader.LoadServiceWithConfig(filepath.Join(tsFixtures, service))
		if err != nil {
			t.Fatalf("load %s: %v", service, err)
		}
		switch service {
		case db:
			// The first dialect is the one the API's repositories run on.
			dialects := []any{"postgres", "sqlite"}
			if dialect == "sqlite" {
				dialects = []any{"sqlite", "postgres"}
			}
			cfg.Outputs["sql"].(map[string]any)["dialects"] = dialects
		case api:
			cfg.Outputs["types"] = map[string]any{"rust": map[string]any{"enabled": true}}
			cfg.Outputs["api"] = map[string]any{"enabled": true, "language": APILanguageRust}
		}
		return schema, cfg
	}
	for _, service := range []string{db, api} {
		schema, cfg := load(service)
		if _, err := Run(schema, cfg, Options{
			OutputRoot: outputRoot,
			Paths:      paths,
			Naming:     naming.Default(),
			Clock:      codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
			LoadDependency: func(name string) (*ir.Schema, error) {
				schema, _ := load(name)
				return schema, nil
			},
			DependencyConfig: func(name string) (*schemaconfig.SchemaConfig, bool) {
				_, cfg := load(name)
				return cfg, true
			},
		}); err != nil {
			t.Fatalf("run %s: %v", service, err)
		}
	}

	apiDir := APIDir(outputRoot, api)
	crateDir := filepath.Join(outputRoot, "server", "levels")
	for _, dir := range []string{"src", "tests/store"} {
		if err := os.MkdirAll(filepath.Join(crateDir, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	createSQL := filepath.Join(crateDir, "create.sql")
	if dialect == "sqlite" {
		ddl, err := os.ReadFile(filepath.Join(SQLDir(outputRoot, db), SQLiteSubdir, "create.sql"))
		if err != nil {
			t.Fatalf("the build wrote no SQLite DDL for %s: %v", db, err)
		}
		if err := os.WriteFile(createSQL, ddl, 0o644); err != nil {
			t.Fatal(err)
		}
	} else {
		pgtest.WriteCreateSQL(t, filepath.Join(SQLDir(outputRoot, db), "create.sql"), createSQL)
	}
	lock, err := os.ReadFile(filepath.Join(paths.HTTPRuntimeRust, "Cargo.lock"))
	if err != nil {
		t.Fatalf("the HTTP runtime's lockfile: %v", err)
	}
	for name, content := range map[string]string{
		"Cargo.toml":         fmt.Sprintf(audienceLevelsRustManifest, naming.Default().RustAPICrate(api), filepath.ToSlash(apiDir)),
		"Cargo.lock":         string(lock),
		"src/lib.rs":         "//! The generated Rust server of fixture-audience-levels-api: see tests/.\n",
		"tests/levels.rs":    audienceLevelsRustTest,
		"tests/store/mod.rs": store,

		"tests/audience_parity.json": audienceParity,
	} {
		if err := os.WriteFile(filepath.Join(crateDir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	target := os.Getenv("CARGO_TARGET_DIR")
	if target == "" {
		target = filepath.Join(outputRoot, "target")
	}
	var out []byte
	for _, args := range [][]string{
		{"clippy", "--quiet", "--manifest-path", filepath.Join(apiDir, "Cargo.toml"), "--", "-D", "warnings"},
		{"clippy", "--quiet", "--all-targets", "--", "-D", "warnings"},
		{"test", "--quiet", "--", "--nocapture"},
	} {
		cmd := exec.Command(cargo, args...)
		cmd.Dir = crateDir
		cmd.Env = append(append(os.Environ(), "CARGO_TARGET_DIR="+target), env...)
		out, err = cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("cargo %s in %s: %v\n%s", args[0], crateDir, err, out)
		}
	}
	for _, name := range audienceLevelsRustCases {
		if !strings.Contains(string(out), "case: "+name+"\n") {
			t.Errorf("the case %q did not run:\n%s", name, out)
		}
	}
}

// audienceLevelsRustManifest is the test crate's Cargo.toml, given the API
// crate's name and its directory.
const audienceLevelsRustManifest = `# The generated Rust server of fixture-audience-levels-api, its levels end
# to end (#1324).
[package]
name = "levels-rust"
version = "0.0.0"
edition = "2021"
publish = false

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
