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
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

// mcpDurableWiringTest is the cargo test of the generated MCP task runner,
// with __DEPS__ the WiringDeps of the dialect the crate was built for.
//
//go:embed testdata/mcp_durable_wiring_rust.rs
var mcpDurableWiringTest string

// TestRustAPIRunsDurableMcpTasksOnSQLite builds fixture-mcp-durable-api's
// Rust crate over fixture-mcp-durable-db on SQLite (#1106) and runs a
// cargo test over it: a tools/call of the task-backed tool, through the
// generated router, makes a task in the database; Wired::run_mcp_tasks,
// which the server runs in process, runs it through the generated runner,
// the tool's own route, as its caller, to the ticket the table holds; a
// cancelled task never runs; a task whose caller's role was revoked since
// the call is refused by the route's permission check; and a second Wired
// and router over the file, as a restarted server builds them, read the
// result through tasks/get. The implementation names no task runner.
// Outside -short, with cargo.
func TestRustAPIRunsDurableMcpTasksOnSQLite(t *testing.T) {
	build := buildRustMcpDurableAPI(t, []any{"sqlite", "postgres"})
	file := filepath.Join(t.TempDir(), "mcp.sqlite")
	createSQL, err := os.ReadFile(filepath.Join(SQLDir(build.outputRoot, "fixture-mcp-durable-db"), "sqlite", "create.sql"))
	if err != nil {
		t.Fatal(err)
	}
	createSQL = append(createSQL, mcpDurableSeed...)
	deps := fmt.Sprintf(`let path = std::env::var("MCP_DURABLE_SQLITE_FILE").expect("MCP_DURABLE_SQLITE_FILE names the file");
    if !std::path::Path::new(&path).exists() {
        api::database_types::orm::sqlite::rusqlite::Connection::open(&path)
            .and_then(|connection| connection.execute_batch(%q))
            .expect("the file's tables");
    }
    WiringDeps {
        db: Arc::new(api::runtime::orm::sqlite::Database::open(&path).expect("open the file")),
        config: api::config::load_env_config().expect("the config"),
    }`, string(createSQL))
	out := runMcpDurableCrate(t, build, deps, "", "MCP_DURABLE_SQLITE_FILE="+file, "FIXTURE_MCP_DURABLE_DB_DATABASE_URL=sqlite:"+file)
	if !strings.Contains(out, "the generated MCP task runner ran") {
		t.Fatalf("the generated MCP task runner did not run on SQLite:\n%s", out)
	}
}

// TestRustAPIRunsDurableMcpTasksOnPostgres is the SQLite test's on the
// Postgres SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL names, in a schema of
// its own.
func TestRustAPIRunsDurableMcpTasksOnPostgres(t *testing.T) {
	dsn := os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL is unset")
	}
	build := buildRustMcpDurableAPI(t, []any{"postgres"})
	createSQL, err := os.ReadFile(filepath.Join(SQLDir(build.outputRoot, "fixture-mcp-durable-db"), "create.sql"))
	if err != nil {
		t.Fatal(err)
	}
	var ddl []string
	for _, line := range strings.Split(string(createSQL), "\n") {
		if !strings.HasPrefix(line, "CREATE EXTENSION") {
			ddl = append(ddl, line)
		}
	}
	ddl = append(ddl, mcpDurableSeed)
	schema := fmt.Sprintf("mcp_durable_%d", time.Now().UnixNano())
	separator := "?"
	if strings.Contains(dsn, "?") {
		separator = "&"
	}
	scoped := dsn + separator + "options=-csearch_path%3D" + schema + "%2Cpublic"
	// The schema's tables are made once, by the first Wired's deps; the
	// test drops the schema when it is done.
	deps := fmt.Sprintf(`static TABLES: std::sync::Once = std::sync::Once::new();
    TABLES.call_once(|| {
        let admin = std::env::var("MCP_DURABLE_ADMIN_URL").expect("MCP_DURABLE_ADMIN_URL");
        std::thread::spawn(move || {
            tokio::runtime::Runtime::new().expect("a runtime").block_on(async move {
                let pool = api::runtime::postgres::connect(&api::runtime::stackconfig::Database::Url(admin)).expect("a pool");
                let client = pool.get().await.expect("a connection");
                client.batch_execute(%q).await.expect("the schema");
            })
        })
        .join()
        .expect("the schema's tables");
    });
    let url = std::env::var("MCP_DURABLE_DATABASE_URL").expect("MCP_DURABLE_DATABASE_URL names the database");
    WiringDeps {
        db: api::runtime::postgres::connect(&api::runtime::stackconfig::Database::Url(url)).expect("a pool"),
        config: api::config::load_env_config().expect("the config"),
    }`, "CREATE SCHEMA "+schema+"; SET search_path TO "+schema+";\n"+strings.Join(ddl, "\n"))
	cleanup := fmt.Sprintf(`let admin = std::env::var("MCP_DURABLE_ADMIN_URL").expect("MCP_DURABLE_ADMIN_URL");
    let pool = api::runtime::postgres::connect(&api::runtime::stackconfig::Database::Url(admin)).expect("a pool");
    let client = pool.get().await.expect("a connection");
    client.batch_execute(%q).await.expect("drop the schema");`, "DROP SCHEMA "+schema+" CASCADE")
	out := runMcpDurableCrate(t, build, deps, cleanup, "MCP_DURABLE_DATABASE_URL="+scoped, "MCP_DURABLE_ADMIN_URL="+dsn, "FIXTURE_MCP_DURABLE_DB_DATABASE_URL="+scoped)
	if !strings.Contains(out, "the generated MCP task runner ran") {
		t.Fatalf("the generated MCP task runner did not run on Postgres:\n%s", out)
	}
}

// mcpDurableSeed is the ticket the test's tasks read, in either dialect.
const mcpDurableSeed = "\nINSERT INTO ticket (id, title, status, created_at) VALUES " +
	"('0b9a3c1e-5f6d-4e2a-9b8c-7d6e5f4a3b2c', 'Printer jam', 'open', '2026-01-02T03:04:05.000Z');\n"

type rustMcpDurableAPI struct {
	outputRoot, apiDir, target, cargo, repoRoot string
}

// buildRustMcpDurableAPI generates fixture-mcp-durable-db and
// fixture-mcp-durable-api, the database's SQL dialects dialects, the
// first the one the API opens, and lints the API crate.
func buildRustMcpDurableAPI(t *testing.T, dialects []any) rustMcpDurableAPI {
	t.Helper()
	if testing.Short() {
		t.Skip("skipping the Rust API's durable MCP tasks in -short mode")
	}
	cargo, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not found")
	}
	const db, api = "fixture-mcp-durable-db", "fixture-mcp-durable-api"
	repoRoot := testpaths.TempDir(t)
	outputRoot := filepath.Join(repoRoot, "schemas", "dist")
	schemas := map[string]*ir.Schema{}
	configs := map[string]*schemaconfig.SchemaConfig{}
	for _, name := range []string{db, api} {
		schema, cfg, err := loader.LoadServiceWithConfig(filepath.Join(tsFixtures, name))
		if err != nil {
			t.Fatalf("load %s: %v", name, err)
		}
		schemas[name], configs[name] = schema, cfg
	}
	cfg := *configs[db]
	cfg.Outputs = map[string]any{
		"types": map[string]any{"go": map[string]any{"enabled": true}, "rust": map[string]any{"enabled": true}},
		"sql":   map[string]any{"dialects": dialects},
	}
	configs[db] = &cfg
	configs[api].Outputs["api"] = map[string]any{"enabled": true, "language": APILanguageRust, "mcp": true}
	for _, service := range []string{db, api} {
		if _, err := Run(schemas[service], configs[service], Options{
			OutputRoot:     outputRoot,
			Paths:          testpaths.Local(t),
			Naming:         naming.Default(),
			Clock:          codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
			RepositoryRoot: repoRoot,
			LoadDependency: func(name string) (*ir.Schema, error) {
				if schema, ok := schemas[name]; ok {
					return schema, nil
				}
				return nil, fmt.Errorf("no fixture %s", name)
			},
			DependencyConfig: func(name string) (*schemaconfig.SchemaConfig, bool) {
				cfg, ok := configs[name]
				return cfg, ok
			},
			LoadDependencyConfig: func(name string) (*schemaconfig.SchemaConfig, error) {
				if cfg, ok := configs[name]; ok {
					return cfg, nil
				}
				return nil, fmt.Errorf("no fixture %s", name)
			},
		}); err != nil {
			t.Fatalf("run %s: %v", service, err)
		}
	}
	apiDir := APIDir(outputRoot, api)
	target := os.Getenv("CARGO_TARGET_DIR")
	if target == "" {
		target = filepath.Join(repoRoot, "target")
	}
	cmd := exec.Command(cargo, "clippy", "--quiet", "--manifest-path", filepath.Join(apiDir, "Cargo.toml"), "--", "-D", "warnings")
	cmd.Env = append(os.Environ(), "CARGO_TARGET_DIR="+target)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("cargo clippy of %s: %v\n%s", api, err, out)
	}
	return rustMcpDurableAPI{outputRoot: outputRoot, apiDir: apiDir, target: target, cargo: cargo, repoRoot: repoRoot}
}

const mcpDurableWiringManifest = `# The generated MCP task runner of fixture-mcp-durable-api (#1106).
[package]
name = "mcp-durable-wiring"
version = "0.0.0"
edition = "2021"
publish = false

[dev-dependencies]
async-trait = "0.1.89"
axum = "0.8.9"
http = "1"
serde_json = "1.0.149"
tokio = { version = "1.52.2", features = ["macros", "rt-multi-thread", "time"] }
tower = { version = "0.5", features = ["util"] }
api = { package = %q, path = %q }

# Its own workspace, so no manifest above the test's directory claims it.
[workspace]
`

// runMcpDurableCrate writes the cargo test over the built API crate, with
// deps the body of its WiringDeps and cleanup what it runs when done, and
// runs it with env.
func runMcpDurableCrate(t *testing.T, build rustMcpDurableAPI, deps, cleanup string, env ...string) string {
	t.Helper()
	crateDir := filepath.Join(build.repoRoot, "mcp-durable-wiring")
	lock, err := os.ReadFile(filepath.Join(testpaths.Local(t).HTTPRuntimeRust, "Cargo.lock"))
	if err != nil {
		t.Fatalf("the HTTP runtime's lockfile: %v", err)
	}
	manifest := fmt.Sprintf(mcpDurableWiringManifest, naming.Default().RustAPICrate("fixture-mcp-durable-api"), filepath.ToSlash(build.apiDir))
	for name, content := range map[string]string{
		"Cargo.toml":     manifest,
		"Cargo.lock":     string(lock),
		"src/lib.rs":     "//! The generated MCP task runner of fixture-mcp-durable-api: see tests/.\n",
		"tests/tasks.rs": strings.NewReplacer("__DEPS__", deps, "__CLEANUP__", cleanup).Replace(mcpDurableWiringTest),
	} {
		path := filepath.Join(crateDir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	run := exec.Command(build.cargo, "test", "--quiet", "--", "--nocapture")
	run.Dir = crateDir
	run.Env = append(append(os.Environ(), "CARGO_TARGET_DIR="+build.target), env...)
	out, err := run.CombinedOutput()
	if err != nil {
		t.Fatalf("cargo test of the generated MCP task runner: %v\n%s", err, out)
	}
	return string(out)
}
