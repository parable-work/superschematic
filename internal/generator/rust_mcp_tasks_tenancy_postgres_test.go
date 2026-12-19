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

// The MCP tasks of a Rust API on a tenant-scoped database (#1269): under
// tenancy.defaultScoped the @mcpTasks("tasks") table and its
// @mcpTasks("work") queue are tenant-scoped like any other, with forced
// row-level security, and the task store and its worker name the tenant.

const (
	rustMcpTasksTenancyDBConfig = `{
  "name": "notes-db",
  "kind": "DB",
  "tenancy": {
    "table": "Workspace",
    "defaultScoped": true
  },
  "outputs": {
    "sql": { "dialects": ["postgres"] },
    "types": { "go": { "enabled": true }, "rust": { "enabled": true } }
  }
}`
	rustMcpTasksTenancyDBSchema = `import { Contact, Identity } from "superscalar";
import {
  AutoGenerate,
  User,
  UserRole,
  key,
  mcpTasks,
  queue,
  tenant,
  tenantGlobal,
  tenantMembers,
  unique,
} from "@superschematic/db";

@tenant({ hostField: "hostname" })
export abstract class Workspace {
  @key
  id: AutoGenerate<Identity.UUID>;
  @unique
  hostname: string;
  name: string;
}

@tenantMembers()
export abstract class WorkspaceMember {}

export abstract class Account implements User<{ login: "email"; name: "name" }> {
  @key
  id: AutoGenerate<Identity.UUID>;
  @unique
  email: Contact.Email;
  name: string;
}

@tenantGlobal()
export abstract class Role implements UserRole {
  @key
  id: AutoGenerate<Identity.UUID>;
  @unique
  name: string;
  permissions: string[];
}

// The MCP endpoint's tasks and the queue of their work: a tenant's, as
// every table here is.
@mcpTasks("tasks")
export abstract class AgentTask {}

@queue()
@mcpTasks("work")
export abstract class AgentTaskWork {}

export abstract class Note {
  @key
  id: AutoGenerate<Identity.UUID>;
  title: string;
}
`
	rustMcpTasksTenancyAPIConfig = `{
  "name": "notes-api",
  "kind": "API",
  "authDb": "notes-db",
  "dependencies": [
    { "name": "notes-db", "kind": "DB" }
  ],
  "tenancy": {
    "resolve": "host",
    "failClosedOnUnknownHost": true
  },
  "outputs": {
    "api": { "enabled": true, "language": "RUST", "mcp": true },
    "types": { "rust": { "enabled": true } }
  }
}`
	rustMcpTasksTenancyAPISchema = `import { Identity } from "superscalar";
import {
  Authenticated,
  HttpMethod,
  mcp,
  paginated,
  requirePermission,
  rest,
  source,
  tableOperation,
  userSessions,
} from "@superschematic/api";
import { Note } from "@schemas/notes-db";

@source(Note)
export abstract class NoteView {
  id: Identity.UUID;
  title: string;
}

@userSessions({ register: true })
export abstract class Auth {}

export class Notes extends Authenticated {
  // The tenant's notes. Its tool runs as a task when the client asks for
  // one, which the server runs in process: the API declares no @worker of
  // the tasks' work queue.
  @rest(HttpMethod.GET, "notes")
  @requirePermission(["notes.read"])
  @mcp({ handle: "list_notes", task: { mode: "optional", pollIntervalMs: 50, ttlSeconds: 600 } })
  @paginated()
  @tableOperation()
  listNotes(): NoteView[] {
    throw new Error("schema declaration only");
  }
}
`
)

// mcpTasksTenancyRustTest is the cargo test of the generated crate.
//
//go:embed testdata/mcp_tasks_tenancy_rust.rs
var mcpTasksTenancyRustTest string

const mcpTasksTenancyRustManifest = `# The MCP tasks of notes-api on a tenant-scoped database (#1269).
[package]
name = "mcp-tasks-tenancy"
version = "0.0.0"
edition = "2021"
publish = false

[dev-dependencies]
axum = "0.8.9"
deadpool-postgres = { version = "0.14.2", default-features = false, features = ["rt_tokio_1"] }
http = "1"
serde_json = "1.0.149"
tokio = { version = "1.52.2", features = ["macros", "rt-multi-thread", "time"] }
tokio-postgres = { version = "0.7.18", features = ["with-uuid-1"] }
tower = { version = "0.5", features = ["util"] }
api = { package = %q, path = %q, features = ["identity-postgres"] }

# Its own workspace, so no manifest above the test's directory claims it.
[workspace]
`

// stageMcpTasksTenancyServices writes notes-db and notes-api, TypeScript
// services over the local packages, and builds both into outputRoot.
func stageMcpTasksTenancyServices(t *testing.T, paths naming.LocalPaths, outputRoot string) {
	t.Helper()
	const dbName, apiName = "notes-db", "notes-api"
	srcRoot := t.TempDir()
	dirs := map[string]string{dbName: filepath.Join(srcRoot, dbName), apiName: filepath.Join(srcRoot, apiName)}
	repoRoot, err := filepath.Abs(filepath.Join("..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	local := func(rel string) string { return filepath.ToSlash(filepath.Join(repoRoot, rel)) }
	tsconfig := fmt.Sprintf(`{
  "compilerOptions": {
    "target": "ES2022",
    "module": "ESNext",
    "moduleResolution": "Bundler",
    "lib": ["ES2022"],
    "strict": true,
    "strictPropertyInitialization": false,
    "experimentalDecorators": true,
    "emitDecoratorMetadata": false,
    "esModuleInterop": true,
    "skipLibCheck": true,
    "noEmit": true,
    "baseUrl": ".",
    "paths": {
      "@superschematic/api": [%q],
      "@superschematic/db": [%q],
      "@superschematic/schema": [%q],
      "@superschematic/schema-config": [%q],
      "superscalar": [%q],
      "@schemas/notes-db": [%q]
    }
  },
  "include": ["src/**/*.ts"]
}`,
		local("packages/api/src/index.ts"), local("packages/db/src/index.ts"), local("packages/schema/src/index.ts"),
		local("packages/schema-config/src/index.ts"), local("third_party/superscalar/bindings/typescript/src/index.ts"),
		filepath.ToSlash(filepath.Join(dirs[dbName], "src/index.ts")))
	for path, content := range map[string]string{
		filepath.Join(dirs[dbName], "package.json"):            `{"name":"@schemas/notes-db","private":true}` + "\n",
		filepath.Join(dirs[dbName], "tsconfig.json"):           tsconfig,
		filepath.Join(dirs[dbName], "schema.config.json"):      rustMcpTasksTenancyDBConfig,
		filepath.Join(dirs[dbName], "src", "index.ts"):         `export * from "./models.schema";` + "\n",
		filepath.Join(dirs[dbName], "src", "models.schema.ts"): rustMcpTasksTenancyDBSchema,
		filepath.Join(dirs[apiName], "tsconfig.json"):          tsconfig,
		filepath.Join(dirs[apiName], "schema.config.json"):     rustMcpTasksTenancyAPIConfig,
		filepath.Join(dirs[apiName], "src", "index.ts"):        `export * from "./api.schema";` + "\n",
		filepath.Join(dirs[apiName], "src", "api.schema.ts"):   rustMcpTasksTenancyAPISchema,
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	schemas := map[string]*ir.Schema{}
	configs := map[string]*schemaconfig.SchemaConfig{}
	for _, service := range []string{dbName, apiName} {
		schema, cfg, err := loader.LoadServiceWithConfig(dirs[service])
		if err != nil {
			t.Fatalf("load %s: %v", service, err)
		}
		schemas[service], configs[service] = schema, cfg
	}
	for _, service := range []string{dbName, apiName} {
		if _, err := Run(schemas[service], configs[service], Options{
			OutputRoot: outputRoot,
			Paths:      paths,
			Naming:     naming.Default(),
			Clock:      codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
			LoadDependency: func(name string) (*ir.Schema, error) {
				if schema, ok := schemas[name]; ok {
					return schema, nil
				}
				return nil, fmt.Errorf("no service %s", name)
			},
			DependencyConfig: func(name string) (*schemaconfig.SchemaConfig, bool) {
				cfg, ok := configs[name]
				return cfg, ok
			},
		}); err != nil {
			t.Fatalf("run %s: %v", service, err)
		}
	}
}

// TestRustAPIRunsMcpTasksPerTenantOnPostgres builds notes-api's Rust crate
// over notes-db, whose tables are all tenant-scoped, and runs a cargo test
// over it on Postgres, under a superuser connection and a NOSUPERUSER
// NOBYPASSRLS role (#1269): a member of each of two tenants calls the task
// tool at its tenant's host; each task is kept with its tenant, as its
// work message is, and Wired::run_mcp_tasks, which the server runs in
// process, completes it through the tool's route with its own tenant's
// rows; tasks/get and tasks/cancel of a task at the other tenant's host
// answer Unknown task, to a person who is a member of both too; and the
// task of a caller who is no longer its tenant's member fails with the
// reason and runs nothing. Outside -short, with cargo.
func TestRustAPIRunsMcpTasksPerTenantOnPostgres(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the Rust API's MCP tasks under tenancy in -short mode")
	}
	adminDSN := securityPostgresDSN()
	if adminDSN == "" {
		t.Skip("set SUPERSCHEMATIC_POSTGRES_TEST_DATABASE_URL to run the Rust API's MCP tasks under tenancy")
	}
	cargo, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not found")
	}
	paths := testpaths.Local(t)
	outputRoot := testpaths.TempDir(t)
	stageMcpTasksTenancyServices(t, paths, outputRoot)
	apiDir := APIDir(outputRoot, "notes-api")
	crateDir := filepath.Join(outputRoot, "server", "mcp-tasks-tenancy")
	for _, dir := range []string{"src", "tests"} {
		if err := os.MkdirAll(filepath.Join(crateDir, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	pgtest.WriteCreateSQL(t, filepath.Join(SQLDir(outputRoot, "notes-db"), "create.sql"), filepath.Join(crateDir, "create.sql"))
	lock, err := os.ReadFile(filepath.Join(paths.HTTPRuntimeRust, "Cargo.lock"))
	if err != nil {
		t.Fatal(err)
	}
	manifest := fmt.Sprintf(mcpTasksTenancyRustManifest, naming.Default().RustAPICrate("notes-api"), filepath.ToSlash(apiDir))
	for name, content := range map[string]string{
		"Cargo.toml":     manifest,
		"Cargo.lock":     string(lock),
		"src/lib.rs":     "//! The MCP tasks of notes-api on a tenant-scoped database: see tests/.\n",
		"tests/tasks.rs": mcpTasksTenancyRustTest,
	} {
		if err := os.WriteFile(filepath.Join(crateDir, name), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	target := os.Getenv("CARGO_TARGET_DIR")
	if target == "" {
		target = filepath.Join(outputRoot, "target")
	}
	clippy := exec.Command(cargo, "clippy", "--quiet", "--manifest-path", filepath.Join(apiDir, "Cargo.toml"), "--", "-D", "warnings")
	clippy.Env = append(os.Environ(), "CARGO_TARGET_DIR="+target)
	if out, err := clippy.CombinedOutput(); err != nil {
		t.Fatalf("cargo clippy of the generated API failed: %v\n%s", err, out)
	}
	pgRole := "mcp_tasks_tenancy_app_" + securityRandomHex(t)
	// A password, since a server off loopback takes none on trust.
	const pgPass = "testpass"
	cmd := exec.Command(cargo, "test", "--quiet", "--", "--nocapture", "--test-threads=1")
	cmd.Dir = crateDir
	cmd.Env = append(os.Environ(),
		"CARGO_TARGET_DIR="+target,
		"MT_PG_ADMIN_DSN="+adminDSN,
		"MT_PG_ROLE_DSN="+securityRoleDSN(t, adminDSN, pgRole, pgPass),
		"MT_PG_SCHEMA=mcp_tasks_tenancy_"+securityRandomHex(t),
		"MT_PG_ROLE="+pgRole,
		"MT_PG_PASS="+pgPass,
		// What the API's config loads; the test builds its own pool.
		"NOTES_DB_DATABASE_URL="+adminDSN,
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("cargo test failed: %v\n%s", err, out)
	}
	for _, label := range []string{"superuser", "nobypassrls"} {
		if want := "each tenant's MCP tasks ran in it: " + label; !strings.Contains(string(out), want) {
			t.Fatalf("%q was not printed:\n%s", want, out)
		}
	}
}
