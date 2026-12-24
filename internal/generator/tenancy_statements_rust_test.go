package generator

import (
	_ "embed"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/loader/tenancy"
	"github.com/parable-work/superschematic/internal/pgtest"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

//go:embed testdata/tenancy_statements_rust.rs
var tenancyStatementsRustTest string

//go:embed testdata/tenancy_statements_rust_sqlite.rs
var tenancyStatementsRustSQLiteTest string

//go:embed testdata/tenancy_calendar_rust_sqlite.rs
var tenancyCalendarRustSQLiteTest string

// tenancyStatementsRustCases are the cases
// testdata/tenancy_statements_rust.rs runs.
var tenancyStatementsRustCases = []string{
	"the calendar as a transaction's first statement holds the occurrences of the tenant's rows alone",
	"a row and the reach of its tenant's grants are copied to the environment's index",
	"a reindex of the environment's index keeps and copies the rows of every tenant",
	"a caller's teams are those of the request's tenant, and a cache keeps each tenant's apart",
	"a caller's restriction is the request's tenant's alone",
	"a grant's token is its holder's in the grant's tenant alone",
	"a call made with a grant's token is recorded in the tenant's access log",
	"the calendar's routes serve the request's tenant, and a feed in its own tenant alone",
	"the calendar's MCP tool reads the tenant's calendar",
	"the search route and its MCP tool find the request's tenant's rows alone",
	"the environment's search route and its MCP tool find the request's tenant's rows alone",
	"the active grants' route lists the request's tenant's grants alone",
	"a run's token is the run's principal in the run's tenant alone",
	"a reader reads a row through its teams, grants and roles in the task's tenant alone",
	"a routed event's reader is held to the teams, grants and roles of the event's tenant",
	"an event is routed, delivered and answered in its tenant alone, and what its hook wrote is kept",
	"an address is added, verified by its code and resolved in its tenant alone",
	"a push device is registered, woken, pulled for and revoked in its tenant alone",
	"an agent's run starts in its tenant alone, and the grants of one that did not start are revoked",
	"a party's message asks for a run in the party's tenant, and waits as a stranger's in another",
	"a row, its reach and its tombstone are copied to a tenant's environment index in the row's tenant",
	"a reindex copies every tenant's rows to a tenant's environment index, each in its tenant, and deletes what is gone",
}

// tenancyStatementsRustSQLiteCases are the cases
// testdata/tenancy_statements_rust_sqlite.rs runs.
var tenancyStatementsRustSQLiteCases = []string{
	"a caller's teams on SQLite are those of the request's tenant, and a cache keeps each tenant's apart",
	"a caller's restriction on SQLite is the request's tenant's alone",
	"a grant's token on SQLite is its holder's in the grant's tenant alone",
	"a call made with a grant's token on SQLite is recorded in the tenant's access log",
	"the calendar's routes on SQLite serve the request's tenant, and a feed in its own tenant alone",
	"the calendar's MCP tool on SQLite reads the tenant's calendar",
	"the search route and its MCP tool on SQLite find the request's tenant's rows alone",
	"the active grants' route on SQLite lists the request's tenant's grants alone",
}

// tenantRequestsDB is a database each of whose tables is a Workspace's,
// with what the runtime reads of a caller while it authenticates a request
// (grants and their roles, D156, teams, #735, and restrictions, #931), the
// access log it records the call in, a calendar source (D152), a
// @searchable table whose rows have an audience (D155), and the notifier's
// tables (D153).
const (
	tenantRequestsDB = "tenant-requests-db"

	tenantRequestsConfig = `{
  "name": "tenant-requests-db",
  "kind": "DB",
  "tenancy": { "table": "Workspace", "defaultScoped": true },
  "outputs": { "sql": { "dialects": ["postgres"] }, "types": {} }
}`

	tenantRequestsSchema = `{
  "name": "tenant-requests-db",
  "kind": "DB",
  "scalars": {
    "Contact.Email": { "name": "Contact.Email", "languagePrimitive": "string" },
    "Identity.Slug": { "name": "Identity.Slug", "languagePrimitive": "string" },
    "Identity.UUID": { "name": "Identity.UUID", "languagePrimitive": "string" },
    "Temporal.DateTime": { "name": "Temporal.DateTime", "languagePrimitive": "string" }
  },
  "types": {
    "Workspace": {
      "name": "Workspace",
      "role": "DBTable",
      "tenant": {},
      "fields": [
        { "name": "id", "typeRef": { "name": "Identity.UUID" }, "required": true, "key": true, "autoGenerated": true },
        { "name": "name", "typeRef": { "name": "string" }, "required": true }
      ]
    },
    "Account": {
      "name": "Account",
      "role": "DBTable",
      "user": { "login": "email" },
      "fields": [
        { "name": "id", "typeRef": { "name": "Identity.UUID" }, "required": true, "key": true, "autoGenerated": true },
        { "name": "email", "typeRef": { "name": "Contact.Email" }, "required": true, "unique": true }
      ]
    },
    "Role": {
      "name": "Role",
      "role": "DBTable",
      "userRole": {},
      "fields": [
        { "name": "id", "typeRef": { "name": "Identity.UUID" }, "required": true, "key": true, "autoGenerated": true },
        { "name": "name", "typeRef": { "name": "Identity.Slug" }, "required": true, "unique": true },
        { "name": "permissions", "typeRef": { "name": "string", "isArray": true }, "required": true },
        { "name": "reaches", "typeRef": { "name": "string", "isArray": true } }
      ]
    },
    "Grant": { "name": "Grant", "role": "DBTable", "accessGrants": {} },
    "AccessEntry": { "name": "AccessEntry", "role": "DBTable", "accessLog": {} },
    "Team": {
      "name": "Team",
      "role": "DBTable",
      "team": {},
      "fields": [
        { "name": "id", "typeRef": { "name": "Identity.UUID" }, "required": true, "key": true, "autoGenerated": true },
        { "name": "name", "typeRef": { "name": "string" }, "required": true }
      ]
    },
    "TeamMember": { "name": "TeamMember", "role": "DBTable", "teamMembers": {} },
    "Meeting": {
      "name": "Meeting",
      "role": "DBTable",
      "calendarSources": [{ "name": "meeting", "field": "startsAt", "title": "title", "kind": "meeting" }],
      "fields": [
        { "name": "id", "typeRef": { "name": "Identity.UUID" }, "required": true, "key": true, "autoGenerated": true },
        { "name": "title", "typeRef": { "name": "string" }, "required": true },
        { "name": "startsAt", "typeRef": { "name": "Temporal.DateTime" }, "required": true }
      ]
    },
    "Memo": {
      "name": "Memo",
      "role": "DBTable",
      "audience": { "owner": "owner" },
      "searchable": { "title": "title", "queue": "SearchIndexing" },
      "fields": [
        { "name": "id", "typeRef": { "name": "Identity.UUID" }, "required": true, "key": true, "autoGenerated": true },
        { "name": "title", "typeRef": { "name": "string" }, "required": true },
        { "name": "owner", "typeRef": { "name": "Identity.UUID" }, "required": true }
      ]
    },
    "SearchIndexing": { "name": "SearchIndexing", "role": "EmbeddedStruct", "queue": {} },
    "Notice": { "name": "Notice", "role": "DBTable", "notifier": { "part": "inbox" } },
    "Delivery": { "name": "Delivery", "role": "DBTable", "notifier": { "part": "deliveries" } },
    "NoticeRoute": { "name": "NoticeRoute", "role": "DBTable", "notifier": { "part": "routes" } },
    "NoticePreference": { "name": "NoticePreference", "role": "DBTable", "notifier": { "part": "preferences" } },
    "ChannelTrust": { "name": "ChannelTrust", "role": "DBTable", "notifier": { "part": "channelTrust" } },
    "Reply": { "name": "Reply", "role": "DBTable", "notifier": { "part": "replies" } },
    "PushDevice": { "name": "PushDevice", "role": "DBTable", "notifier": { "part": "pushDevices" } },
    "ChannelIdentity": { "name": "ChannelIdentity", "role": "DBTable", "channelIdentities": {} },
    "NoticeWork": { "name": "NoticeWork", "role": "EmbeddedStruct", "queue": {}, "notifier": { "part": "dispatch" } },
    "ModerationReport": { "name": "ModerationReport", "role": "DBTable", "moderation": { "part": "reports" } },
    "ModerationRestriction": { "name": "ModerationRestriction", "role": "DBTable", "moderation": { "part": "restrictions" } },
    "ModerationDecision": { "name": "ModerationDecision", "role": "DBTable", "moderation": { "part": "audit" } }
  }
}`
)

// tenantIndexDB is the search database of an environment (#740) whose index
// is a tenant's, as its own @searchable table is.
const (
	tenantIndexDB = "tenant-index-db"

	tenantIndexConfig = `{
  "name": "tenant-index-db",
  "kind": "DB",
  "tenancy": { "table": "Workspace", "defaultScoped": true },
  "outputs": { "sql": { "dialects": ["postgres"], "search": { "environmentIndex": true } }, "types": {} }
}`

	tenantIndexSchema = `{
  "name": "tenant-index-db",
  "kind": "DB",
  "scalars": {
    "Identity.UUID": { "name": "Identity.UUID", "languagePrimitive": "string" }
  },
  "types": {
    "Workspace": {
      "name": "Workspace",
      "role": "DBTable",
      "tenant": {},
      "fields": [
        { "name": "id", "typeRef": { "name": "Identity.UUID" }, "required": true, "key": true, "autoGenerated": true },
        { "name": "name", "typeRef": { "name": "string" }, "required": true }
      ]
    },
    "SavedSearch": {
      "name": "SavedSearch",
      "role": "DBTable",
      "searchable": { "title": "name", "queue": "SavedSearchIndexing" },
      "fields": [
        { "name": "id", "typeRef": { "name": "Identity.UUID" }, "required": true, "key": true, "autoGenerated": true },
        { "name": "name", "typeRef": { "name": "string" }, "required": true }
      ]
    },
    "SavedSearchIndexing": { "name": "SavedSearchIndexing", "role": "EmbeddedStruct", "queue": {} }
  }
}`
)

// TestRustTenantScopedStatementsEndToEnd holds the statements the Rust
// runtime runs of its own over a calendar's occurrences (D152) and an
// environment's search (#740) to row-level security, as tsgen's
// TestTenantScopedCalendarEndToEnd and
// TestTenantScopedEnvironmentSearchEndToEnd hold the TypeScript runtime's.
// It makes each table of fixture-recurrence-db and fixture-search-env-db a
// Workspace's, builds their Rust types and those of fixture-search-index-db,
// whose index is no tenant's, and runs testdata/tenancy_statements_rust.rs
// on Postgres, in schemas of its own at
// SUPERSCHEMATIC_RULES_TEST_DATABASE_URL, as a role that is no superuser.
//
// It holds what the runtime reads while it authenticates a request, and
// what the calendar's routes and MCP tool serve, to the request's tenant
// too, over tenant-requests-db. So it holds what the search routes and MCP
// tools find, there and over tenant-index-db, whose environment's index is a
// tenant's; what the active grants' route lists; the principal a run's token
// is, over fixture-agent-runs-db with each table a Workspace's (D158); and
// whom the notifier says reads a row (D153). Then it holds two tenants' rows
// of the notifier's, the inbound path's (D157, over fixture-parties-db) and
// the agent dispatcher's own tables apart, and each row of a tenant's
// environment index to its tenant.
//
// The test needs cargo, which it skips without, the database, and runs
// outside -short.
func TestRustTenantScopedStatementsEndToEnd(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the Rust calendar and environment search under row-level security in -short mode")
	}
	dsn := os.Getenv(behaviorServerDatabaseEnv)
	if dsn == "" {
		t.Skip("set " + behaviorServerDatabaseEnv + " to run the Rust calendar and environment search under row-level security")
	}
	cargo, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not found, skipping the Rust calendar and environment search under row-level security")
	}
	paths := testpaths.Local(t)
	outputRoot := testpaths.TempDir(t)
	crateDir := filepath.Join(outputRoot, "tenancy-statements-rust")
	lock, err := os.ReadFile(filepath.Join(paths.HTTPRuntimeRust, "Cargo.lock"))
	if err != nil {
		t.Fatalf("the HTTP runtime's lockfile: %v", err)
	}
	manifest := fmt.Sprintf(tenancyStatementsRustManifest, filepath.ToSlash(paths.HTTPRuntimeRust))
	for _, db := range []struct {
		crate, name string
		scoped      bool
	}{
		{"calendar", "fixture-recurrence-db", true},
		{"source", searchEnvSourceFixture, true},
		{"index", searchEnvIndexFixture, false},
		{"agents", "fixture-agent-runs-db", true},
		{"parties", "fixture-parties-db", true},
		// Their configs scope their tables.
		{"requests", tenantRequestsDB, false},
		{"tenant_index", tenantIndexDB, false},
	} {
		dir := filepath.Join(tsFixtures, db.name)
		switch db.name {
		case tenantRequestsDB:
			dir = writeTenantDB(t, db.name, tenantRequestsConfig, tenantRequestsSchema)
		case tenantIndexDB:
			dir = writeTenantDB(t, db.name, tenantIndexConfig, tenantIndexSchema)
		}
		schema, cfg, err := loader.LoadServiceWithConfig(dir)
		if err != nil {
			t.Fatalf("load %s: %v", db.name, err)
		}
		if db.scoped {
			scopeToWorkspaces(schema)
		}
		types, _ := cfg.Outputs["types"].(map[string]any)
		if types == nil {
			types = map[string]any{}
			cfg.Outputs["types"] = types
		}
		types["rust"] = map[string]any{"enabled": true}
		types["go"] = map[string]any{"enabled": true}
		if _, err := Run(schema, cfg, Options{
			OutputRoot:       outputRoot,
			Paths:            paths,
			Naming:           naming.Default(),
			Clock:            codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
			DependencyConfig: func(string) (*schemaconfig.SchemaConfig, bool) { return nil, false },
		}); err != nil {
			t.Fatalf("run %s: %v", db.name, err)
		}
		manifest += fmt.Sprintf("%s_types = { package = %q, path = %q, features = [\"postgres\"] }\n",
			db.crate, naming.Default().RustTypesCrate(db.name), filepath.ToSlash(TypesDir(outputRoot, "rust", db.name)))
		if err := os.MkdirAll(crateDir, 0o755); err != nil {
			t.Fatal(err)
		}
		pgtest.WriteCreateSQL(t, filepath.Join(SQLDir(outputRoot, db.name), "create.sql"), filepath.Join(crateDir, "create_"+db.crate+".sql"))
	}
	for name, content := range map[string]string{
		"Cargo.toml":                  manifest,
		"Cargo.lock":                  string(lock),
		"src/lib.rs":                  "//! The calendar and environment search of a tenant's rows: see tests/.\n",
		"tests/tenancy_statements.rs": tenancyStatementsRustTest,
	} {
		path := filepath.Join(crateDir, name)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	target := os.Getenv("CARGO_TARGET_DIR")
	if target == "" {
		target = filepath.Join(outputRoot, "target")
	}
	cmd := exec.Command(cargo, "test", "--quiet", "--", "--nocapture")
	cmd.Dir = crateDir
	cmd.Env = append(os.Environ(), "CARGO_TARGET_DIR="+target, "TENANCY_TEST_DATABASE_URL="+dsn)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("cargo test in %s: %v\n%s", crateDir, err, out)
	}
	for _, name := range tenancyStatementsRustCases {
		if !strings.Contains(string(out), "case: "+name+"\n") {
			t.Errorf("the case %q did not run:\n%s", name, out)
		}
	}
}

// TestRustTenantScopedStatementsOnSQLite holds what the Rust runtime reads
// and writes of a tenant's rows by statements of its own on a SQLite file to
// the request's tenant: teams (#735), restrictions (#931), grants and the
// access log (D156), the calendar's routes and MCP tool (D152), the search
// route and its MCP tool (D155) and the active grants' route (#735). SQLite
// has no row-level security, so each statement names the tenant itself. It
// builds tenant-requests-db's Rust types with their sqlite feature and runs
// testdata/tenancy_statements_rust_sqlite.rs.
//
// The test needs cargo, which it skips without, and runs outside -short.
func TestRustTenantScopedStatementsOnSQLite(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the Rust runtime's statements over a tenant's rows on SQLite in -short mode")
	}
	schema, cfg, err := loader.LoadServiceWithConfig(writeTenantDB(t, tenantRequestsDB, tenantRequestsConfig, tenantRequestsSchema))
	if err != nil {
		t.Fatalf("load %s: %v", tenantRequestsDB, err)
	}
	runRustCrossTablesOnSQLiteOf(t, schema, cfg, "tenancy", tenancyStatementsRustSQLiteTest, tenancyStatementsRustSQLiteCases, func(cfg *schemaconfig.SchemaConfig) {
		cfg.Outputs["sql"] = map[string]any{"dialects": []any{"postgres", "sqlite"}}
	}, false)
}

// TestRustTenantScopedOccurrencesOnSQLite holds the calendar's occurrences
// on a SQLite file (D152, D188) to the tenant's, fixture-recurrence-db with
// each table a Workspace's: another tenant's take up none of a read's limit.
// It runs testdata/tenancy_calendar_rust_sqlite.rs.
//
// The test needs cargo, which it skips without, and runs outside -short.
func TestRustTenantScopedOccurrencesOnSQLite(t *testing.T) {
	const db = "fixture-recurrence-db"
	schema, cfg, err := loader.LoadServiceWithConfig(filepath.Join(tsFixtures, db))
	if err != nil {
		t.Fatalf("load %s: %v", db, err)
	}
	scopeToWorkspaces(schema)
	runRustCrossTablesOnSQLiteOf(t, schema, cfg, "tenancy-calendar", tenancyCalendarRustSQLiteTest, []string{
		"the calendar's occurrences on SQLite are the tenant's alone, within the read's limit",
	}, nil, false)
}

// TestRustTenantScopedRuntimeEndToEnd runs the notifier's, the inbound
// path's and the agent dispatcher's own suites (D153, D157, D158, #602) over
// databases whose tables are a Workspace's (#923), their own among them: on
// Postgres in a workspace's scope, as a role row-level security holds, which
// sees no row and writes none in a statement that does not name its tenant,
// and on a SQLite file, whose statements name the tenant themselves. The two
// databases' answers are held equal, as they are over tables that are no
// tenant's.
//
// The test needs cargo, which it skips without, the database, and runs
// outside -short.
func TestRustTenantScopedRuntimeEndToEnd(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the Rust notifier, inbound path and agent dispatcher over a tenant's tables in -short mode")
	}
	dsn := os.Getenv(behaviorServerDatabaseEnv)
	if dsn == "" {
		t.Skip("set " + behaviorServerDatabaseEnv + " to run the Rust notifier, inbound path and agent dispatcher over a tenant's tables")
	}
	cargo, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not found, skipping the Rust notifier, inbound path and agent dispatcher over a tenant's tables")
	}
	target := testpaths.TempDir(t)
	for _, suite := range []struct {
		name, db, manifest, source string
		cases                      []string
		// The tables that stay the deployment's: a seeded one is no tenant's.
		global []string
		// The cases, by how they begin, that do not run: the identity store
		// writes a login's channel identity in no tenant.
		without []string
	}{
		{"notifications", "fixture-notifications-db", notificationsRustManifest, notificationsRustTest, notificationsRustCases, []string{"NoticeRoute", "NoticePreference", "ChannelTrust"}, []string{"password reset ", "a person who registers "}},
		{"parties", "fixture-parties-db", partiesRustManifest, partiesRustTest, partiesRustCases, nil, nil},
		{"agents", "fixture-agent-runs-db", agentsRustManifestOf(t), agentsRustTest, agentsRustCases, nil, nil},
		{"reply_interpreter", "fixture-agent-runs-db", agentsRustManifestOf(t), replyInterpreterRustTest, replyInterpreterRustCases, nil, nil},
	} {
		t.Run(suite.name, func(t *testing.T) {
			run := writeRustRuntimeCrate(t, cargo, suite.db, suite.name, suite.manifest, suite.source, func(schema *ir.Schema) {
				scopeToWorkspaces(schema, suite.global...)
			}, target)
			onSQLite := run([]string{"RUST_E2E_STORE=tenant-sqlite"}, "test", "--quiet", "--", "--nocapture")
			onPostgres := run([]string{"RUST_E2E_STORE=tenant", "RUST_E2E_DATABASE_URL=" + dsn}, "test", "--quiet", "--", "--nocapture")
			cases := slices.DeleteFunc(slices.Clone(suite.cases), func(name string) bool {
				return slices.ContainsFunc(suite.without, func(start string) bool { return strings.HasPrefix(name, start) })
			})
			if len(cases) != len(suite.cases)-len(suite.without) {
				t.Fatalf("%q name not one case each", suite.without)
			}
			checkRustRuns(t, suite.name, cases, onSQLite, onPostgres)
		})
	}
}

// scopeToWorkspaces makes each table of schema a Workspace's, but those
// global names.
func scopeToWorkspaces(schema *ir.Schema, global ...string) {
	for _, name := range global {
		schema.Types[name].TenantGlobal = true
	}
	schema.Types["Workspace"] = &ir.TypeDef{
		Name:   "Workspace",
		Role:   ir.RoleDBTable,
		Tenant: &ir.TenantDef{},
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, Key: true, AutoGenerated: true},
			{Name: "name", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
		},
	}
	schema.Tenancy = &ir.TenancyConfig{Table: "Workspace", DefaultScoped: true}
	tenancy.Expand(schema)
	tenancy.ExpandPostVerify(schema)
}

// writeTenantDB writes the database db as a service's directory of the
// test's own, and answers its path.
func writeTenantDB(t *testing.T, db, config, schema string) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), db)
	if err := os.MkdirAll(filepath.Join(dir, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{
		"schema.config.json":                       config,
		filepath.Join("src", "models.schema.json"): schema,
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

// tenancyStatementsRustManifest is the test crate's Cargo.toml, given the
// HTTP runtime's directory; the test adds each database's types crate to its
// dependencies, which come last.
const tenancyStatementsRustManifest = `# The Rust runtime's own statements over a tenant's rows under row-level
# security (D152, D153, D155, D156, D158, #735, #740, #923, #931).
[package]
name = "tenancy-statements-rust"
version = "0.0.0"
edition = "2021"
publish = false

# Its own workspace, so no manifest above the test's directory claims it.
[workspace]

[dev-dependencies]
async-trait = "0.1.89"
axum = "0.8.9"
http = "1"
http-body-util = "0.1.3"
serde_json = "1.0.149"
tokio = { version = "1.52.2", features = ["macros", "rt-multi-thread", "time"] }
tower = { version = "0.5", features = ["util"] }
runtime = { package = "superschematic-http-runtime", path = %q, features = ["postgres", "server"] }
`
