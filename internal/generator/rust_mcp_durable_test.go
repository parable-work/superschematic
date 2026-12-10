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
	parts := mcpDurableParts{
		deps: deps,
		exec: `let sql = sql.to_owned();
    deps.db
        .write_async(move |connection| -> Result<(), BoxError> { Ok(connection.execute_batch(&sql)?) })
        .await
        .expect("the statement");`,
		scalar: `let sql = sql.to_owned();
    deps.db
        .read_async(move |connection| -> Result<i64, BoxError> {
            Ok(connection.query_row(&sql, [], |row| row.get::<_, i64>(0))?)
        })
        .await
        .expect("the number")`,
		reader: `// A commit to the file wakes a stream on any connection to it.
    wired.mcp_events()`,
	}
	out := runMcpDurableCrate(t, build, parts, "MCP_DURABLE_SQLITE_FILE="+file, "FIXTURE_MCP_DURABLE_DB_DATABASE_URL=sqlite:"+file)
	mcpDurableRan(t, out, "SQLite")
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
	parts := mcpDurableParts{
		deps:    deps,
		cleanup: cleanup,
		exec:    `deps.db.get().await.expect("a connection").batch_execute(sql).await.expect("the statement");`,
		scalar:  `deps.db.get().await.expect("a connection").query_one(sql, &[]).await.expect("the number").get::<_, i64>(0)`,
		reader: `// A replica's stream wakes on the change notice another's append sends.
    let hub = api::runtime::subscribe::SubscriptionHub::new();
    let url = std::env::var("MCP_DURABLE_DATABASE_URL").expect("MCP_DURABLE_DATABASE_URL");
    let listener = api::runtime::subscribe::spawn_postgres_subscription_listener(
        api::runtime::stackconfig::Database::Url(url),
        hub.clone(),
    );
    // The listener lives as long as the test's process.
    std::mem::forget(listener);
    wired.mcp_events_on(&hub)`,
	}
	out := runMcpDurableCrate(t, build, parts, "MCP_DURABLE_DATABASE_URL="+scoped, "MCP_DURABLE_ADMIN_URL="+dsn, "FIXTURE_MCP_DURABLE_DB_DATABASE_URL="+scoped)
	mcpDurableRan(t, out, "Postgres")
}

// mcpDurableRan fails t unless both of the crate's tests ran on dialect.
func mcpDurableRan(t *testing.T, out, dialect string) {
	t.Helper()
	for _, want := range []string{"the generated MCP task runner ran", "the bridged events were delivered"} {
		if !strings.Contains(out, want) {
			t.Fatalf("%q was not printed on %s:\n%s", want, dialect, out)
		}
	}
}

// mcpDurableParts are the dialect's parts of the cargo test: the body of
// its WiringDeps, what it drops when done, how it runs a statement and
// reads a number, and the event set a second replica streams from.
type mcpDurableParts struct {
	deps, cleanup, exec, scalar, reader string
}

// mcpDurableSeed is the ticket the test's tasks read and the one its
// events test changes, in either dialect.
const mcpDurableSeed = "\nINSERT INTO ticket (id, title, status, created_at) VALUES " +
	"('0b9a3c1e-5f6d-4e2a-9b8c-7d6e5f4a3b2c', 'Printer jam', 'open', '2026-01-02T03:04:05.000Z'), " +
	"('5d2c8e1a-3b4f-4a6e-8c9d-0e1f2a3b4c5d', 'Toner low', 'open', '2026-01-02T03:04:05.000Z');\n" +
	"UPDATE ticket SET note = 'n0te-SECRET-9f3a' WHERE id = '5d2c8e1a-3b4f-4a6e-8c9d-0e1f2a3b4c5d';\n"

// mcpDurableEnv is the environment both dialects' tests run in: the
// database's field keys, one 32-byte key, and a webhook policy that admits
// the test's receiver on 127.0.0.1 over plain HTTP.
var mcpDurableEnv = []string{
	"MCP_DURABLE_FIELD_KEYS=AAECAwQFBgcICQoLDA0ODxAREhMUFRYXGBkaGxwdHh8=",
	"MCP_WEBHOOK_ALLOW_CIDRS=127.0.0.1/32",
	"MCP_WEBHOOK_ALLOW_HTTP=true",
}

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
	// A secret note on the ticket and in its view, which a bridged
	// occurrence must not carry: the test's own field, not the fixture's.
	note := func() *ir.FieldDef {
		return &ir.FieldDef{Name: "note", TypeRef: ir.TypeRef{Name: "string"}, Secret: true}
	}
	schemas[db].Types["Ticket"].Fields = append(schemas[db].Types["Ticket"].Fields, note())
	schemas[api].Types["TicketView"].Fields = append(schemas[api].Types["TicketView"].Fields, note())
	cfg := *configs[db]
	cfg.Outputs = map[string]any{
		"types": map[string]any{"go": map[string]any{"enabled": true}, "rust": map[string]any{"enabled": true}},
		"sql":   map[string]any{"dialects": dialects, "encryption": map[string]any{"key": "McpDurableKeys.MCP_DURABLE_FIELD_KEYS"}},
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
tokio = { version = "1.52.2", features = ["macros", "net", "rt-multi-thread", "time"] }
tower = { version = "0.5", features = ["util"] }
api = { package = %q, path = %q }

# Its own workspace, so no manifest above the test's directory claims it.
[workspace]
`

// runMcpDurableCrate writes the cargo test over the built API crate, with
// parts the dialect's, and runs it with env, one test at a time, since
// both share the database.
func runMcpDurableCrate(t *testing.T, build rustMcpDurableAPI, parts mcpDurableParts, env ...string) string {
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
		"tests/tasks.rs": strings.NewReplacer("__DEPS__", parts.deps, "__CLEANUP__", parts.cleanup, "__EXEC__", parts.exec, "__SCALAR__", parts.scalar, "__READER__", parts.reader).Replace(mcpDurableWiringTest),
	} {
		path := filepath.Join(crateDir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	run := exec.Command(build.cargo, "test", "--quiet", "--", "--nocapture", "--test-threads=1")
	run.Dir = crateDir
	run.Env = append(append(append(os.Environ(), "CARGO_TARGET_DIR="+build.target), mcpDurableEnv...), env...)
	out, err := run.CombinedOutput()
	if err != nil {
		t.Fatalf("cargo test of the generated MCP task runner: %v\n%s", err, out)
	}
	return string(out)
}
