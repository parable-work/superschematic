package tsrestgen

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	"github.com/parable-work/superschematic/internal/pgtest"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
)

func loadTenancyPostgresFixture(t *testing.T) apiFixture {
	t.Helper()
	root := t.TempDir()
	dbDir := filepath.Join(root, "app-db")
	apiDir := filepath.Join(root, "app-api")
	write := func(path, content string) {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	write(filepath.Join(dbDir, "schema.config.json"), `{
  "name": "app-db",
  "kind": "DB",
  "tenancy": {
    "table": "Workspace",
    "defaultScoped": true
  },
  "outputs": {
    "sql": { "dialects": ["postgres"] },
    "types": { "typescript": { "enabled": true } }
  }
}`)
	write(filepath.Join(dbDir, "src", "models.schema.json"), `{
  "name": "app-db",
  "kind": "DB",
  "scalars": {
    "Identity.UUID": { "name": "Identity.UUID", "languagePrimitive": "string" },
    "Contact.Email": { "name": "Contact.Email", "languagePrimitive": "string" },
    "Temporal.DateTime": { "name": "Temporal.DateTime", "languagePrimitive": "string" }
  },
  "types": {
    "Workspace": {
      "name": "Workspace",
      "role": "DBTable",
      "tenant": { "hostField": "hostname" },
      "fields": [
        { "name": "id", "typeRef": { "name": "Identity.UUID" }, "required": true, "key": true },
        { "name": "hostname", "typeRef": { "name": "string" }, "required": true, "unique": true },
        { "name": "name", "typeRef": { "name": "string" }, "required": true }
      ]
    },
    "WorkspaceMember": {
      "name": "WorkspaceMember",
      "role": "DBTable",
      "tenantMembers": {}
    },
    "IdempotencyKey": {
      "name": "IdempotencyKey",
      "role": "DBTable",
      "idempotencyKeys": {}
    },
    "User": {
      "name": "User",
      "role": "DBTable",
      "user": { "login": "email", "name": "name" },
      "fields": [
        { "name": "id", "typeRef": { "name": "Identity.UUID" }, "required": true, "key": true },
        { "name": "email", "typeRef": { "name": "Contact.Email" }, "required": true, "unique": true },
        { "name": "name", "typeRef": { "name": "string" }, "required": true }
      ]
    },
    "Role": {
      "name": "Role",
      "role": "DBTable",
      "userRole": {},
      "tenantGlobal": true,
      "fields": [
        { "name": "id", "typeRef": { "name": "Identity.UUID" }, "required": true, "key": true },
        { "name": "name", "typeRef": { "name": "string" }, "required": true, "unique": true },
        { "name": "permissions", "typeRef": { "name": "string", "isArray": true }, "required": true }
      ]
    },
    "GlobalAnnouncement": {
      "name": "GlobalAnnouncement",
      "role": "DBTable",
      "tenantGlobal": true,
      "fields": [
        { "name": "id", "typeRef": { "name": "Identity.UUID" }, "required": true, "key": true },
        { "name": "message", "typeRef": { "name": "string" }, "required": true }
      ]
    },
    "Issue": {
      "name": "Issue",
      "role": "DBTable",
      "tenantScoped": true,
      "fields": [
        { "name": "id", "typeRef": { "name": "Identity.UUID" }, "required": true, "key": true },
        { "name": "slug", "typeRef": { "name": "string" }, "required": true, "unique": true },
        { "name": "title", "typeRef": { "name": "string" }, "required": true }
      ]
    },
    "IssueComment": {
      "name": "IssueComment",
      "role": "DBTable",
      "tenantScoped": true,
      "fields": [
        { "name": "id", "typeRef": { "name": "Identity.UUID" }, "required": true, "key": true },
        { "name": "issue", "typeRef": { "name": "Issue" }, "required": true, "relation": { "type": "Issue", "onDelete": "CASCADE" } },
        { "name": "body", "typeRef": { "name": "string" }, "required": true }
      ]
    },
    "IssueAuditJob": {
      "name": "IssueAuditJob",
      "role": "EmbeddedStruct",
      "queue": {},
      "fields": [
        { "name": "issueId", "typeRef": { "name": "Identity.UUID" }, "required": true },
        { "name": "action", "typeRef": { "name": "string" }, "required": true }
      ]
    },
    "FindIssueBySlugParams": {
      "name": "FindIssueBySlugParams",
      "role": "EmbeddedStruct",
      "fields": [
        { "name": "slug", "typeRef": { "name": "string" }, "required": true }
      ]
    },
    "FindIssueBySlugRow": {
      "name": "FindIssueBySlugRow",
      "role": "EmbeddedStruct",
      "fields": [
        { "name": "id", "typeRef": { "name": "Identity.UUID" }, "required": true },
        { "name": "slug", "typeRef": { "name": "string" }, "required": true },
        { "name": "title", "typeRef": { "name": "string" }, "required": true }
      ]
    },
    "FindIssueBySlug": {
      "name": "FindIssueBySlug",
      "role": "Query",
      "query": {
        "name": "findIssueBySlug",
        "params": "FindIssueBySlugParams",
        "row": "FindIssueBySlugRow",
        "dialects": ["postgres"],
        "sql": "SELECT i.id, i.slug, i.title FROM issue i WHERE :tenant(i) AND i.slug = :slug ORDER BY i.id ASC"
      }
    }
  }
}`)

	write(filepath.Join(apiDir, "schema.config.json"), `{
  "name": "app-api",
  "kind": "API",
  "authDb": "app-db",
  "dependencies": [
    { "name": "app-db", "kind": "DB" }
  ],
  "tenancy": {
    "resolve": "host",
    "failClosedOnUnknownHost": true
  },
  "outputs": {
    "api": { "enabled": true, "language": "TYPESCRIPT", "mcp": true },
    "types": { "typescript": { "enabled": true } }
  }
}`)
	write(filepath.Join(apiDir, "src", "ops.schema.json"), `{
  "name": "app-api",
  "kind": "API",
  "imports": [
    { "package": "@schemas/app-db", "types": ["Issue", "WorkspaceMember"] }
  ],
  "scalars": {
    "Identity.UUID": { "name": "Identity.UUID", "languagePrimitive": "string" },
    "Temporal.DateTime": { "name": "Temporal.DateTime", "languagePrimitive": "string" }
  },
  "types": {
    "MemberView": {
      "name": "MemberView",
      "role": "APIView",
      "source": { "target": "app-db.WorkspaceMember" },
      "fields": [
        { "name": "id", "typeRef": { "name": "Identity.UUID" }, "required": true },
        { "name": "userId", "typeRef": { "name": "Identity.UUID" }, "required": true },
        { "name": "revokedAt", "typeRef": { "name": "Temporal.DateTime" }, "required": false }
      ]
    },
    "AddMemberInput": {
      "name": "AddMemberInput",
      "role": "APIInput",
      "source": { "target": "app-db.WorkspaceMember" },
      "fields": [
        { "name": "userId", "typeRef": { "name": "Identity.UUID" }, "required": true }
      ]
    },
    "EndMemberInput": {
      "name": "EndMemberInput",
      "role": "APIInput",
      "source": { "target": "app-db.WorkspaceMember" },
      "fields": [
        { "name": "revokedAt", "typeRef": { "name": "Temporal.DateTime" }, "required": false }
      ]
    },
    "StatusView": {
      "name": "StatusView",
      "role": "APIView",
      "fields": [
        { "name": "ok", "typeRef": { "name": "boolean" }, "required": true },
        { "name": "announcement", "typeRef": { "name": "string" }, "required": false }
      ]
    },
    "IssueView": {
      "name": "IssueView",
      "role": "APIView",
      "source": { "target": "app-db.Issue" },
      "fields": [
        { "name": "id", "typeRef": { "name": "Identity.UUID" }, "required": true },
        { "name": "slug", "typeRef": { "name": "string" }, "required": true },
        { "name": "title", "typeRef": { "name": "string" }, "required": true }
      ]
    },
    "CreateIssueInput": {
      "name": "CreateIssueInput",
      "role": "APIInput",
      "source": { "target": "app-db.Issue" },
      "fields": [
        { "name": "slug", "typeRef": { "name": "string" }, "required": true },
        { "name": "title", "typeRef": { "name": "string" }, "required": true }
      ]
    },
    "UpdateIssueInput": {
      "name": "UpdateIssueInput",
      "role": "APIInput",
      "source": { "target": "app-db.Issue" },
      "fields": [
        { "name": "slug", "typeRef": { "name": "string" }, "required": false },
        { "name": "title", "typeRef": { "name": "string" }, "required": false }
      ]
    }
  },
  "operationSets": [
    {
      "name": "Auth",
      "userSessions": {
        "register": true
      },
      "operations": []
    },
    {
      "name": "PublicInfo",
      "operations": [
        {
          "name": "getStatus",
          "httpMethod": "GET",
          "restPath": "/public/status",
          "public": true,
          "publicAllowTenantGlobalDb": true,
          "typeRef": { "name": "StatusView" },
          "required": true
        }
      ]
    },
    {
      "name": "IssueRecords",
      "operations": [
        {
          "name": "listIssues",
          "httpMethod": "GET",
          "restPath": "/issues",
          "auth": true,
          "permissions": ["issues.read"],
          "mcp": { "handle": "list_issues", "hidden": false, "invocationPolicy": "auto" },
          "tableOperation": { "export": true },
          "page": { "defaultLimit": 20, "maxLimit": 100 },
          "typeRef": { "name": "IssueView", "isArray": true },
          "required": true
        },
        {
          "name": "getIssue",
          "httpMethod": "GET",
          "restPath": "/issues/{id}",
          "auth": true,
          "permissions": ["issues.read"],
          "tableOperation": {},
          "arguments": [
            { "name": "id", "typeRef": { "name": "Identity.UUID" }, "required": true }
          ],
          "typeRef": { "name": "IssueView" },
          "required": true
        },
        {
          "name": "createIssue",
          "httpMethod": "POST",
          "restPath": "/issues",
          "auth": true,
          "permissions": ["issues.write"],
          "idempotent": {},
          "tableOperation": {},
          "arguments": [
            { "name": "input", "typeRef": { "name": "CreateIssueInput" }, "required": true }
          ],
          "typeRef": { "name": "IssueView" },
          "required": true
        },
        {
          "name": "updateIssue",
          "httpMethod": "PATCH",
          "restPath": "/issues/{id}",
          "auth": true,
          "permissions": ["issues.write"],
          "tableOperation": { "batch": {} },
          "arguments": [
            { "name": "id", "typeRef": { "name": "Identity.UUID" }, "required": true },
            { "name": "input", "typeRef": { "name": "UpdateIssueInput" }, "required": true }
          ],
          "typeRef": { "name": "IssueView" },
          "required": true
        },
        {
          "name": "deleteIssue",
          "httpMethod": "DELETE",
          "restPath": "/issues/{id}",
          "auth": true,
          "permissions": ["issues.write"],
          "tableOperation": {},
          "arguments": [
            { "name": "id", "typeRef": { "name": "Identity.UUID" }, "required": true }
          ],
          "typeRef": { "name": "IssueView" },
          "required": true
        }
      ]
    },
    {
      "name": "Members",
      "operations": [
        {
          "name": "listMembers",
          "httpMethod": "GET",
          "restPath": "/members",
          "auth": true,
          "permissions": ["issues.read"],
          "tableOperation": {},
          "page": { "defaultLimit": 100, "maxLimit": 500 },
          "typeRef": { "name": "MemberView", "isArray": true },
          "required": true
        },
        {
          "name": "addMember",
          "httpMethod": "POST",
          "restPath": "/members",
          "auth": true,
          "permissions": ["issues.write"],
          "tableOperation": {},
          "arguments": [
            { "name": "input", "typeRef": { "name": "AddMemberInput" }, "required": true }
          ],
          "typeRef": { "name": "MemberView" },
          "required": true
        },
        {
          "name": "endMember",
          "httpMethod": "PATCH",
          "restPath": "/members/{id}",
          "auth": true,
          "permissions": ["issues.write"],
          "tableOperation": {},
          "arguments": [
            { "name": "id", "typeRef": { "name": "Identity.UUID" }, "required": true },
            { "name": "input", "typeRef": { "name": "EndMemberInput" }, "required": true }
          ],
          "typeRef": { "name": "MemberView" },
          "required": true
        }
      ]
    },
    {
      "name": "Diagnostics",
      "operations": [
        {
          "name": "failRawDb",
          "httpMethod": "POST",
          "restPath": "/diagnostics/fail",
          "auth": true,
          "permissions": ["issues.read"],
          "typeRef": { "name": "StatusView" },
          "required": true
        }
      ]
    }
  ]
}`)

	reg := registry.New(naming.Default())
	dbSchema, err := loader.LoadService(dbDir, loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("LoadService(app-db): %v", err)
	}
	apiSchema, err := loader.LoadService(apiDir, loader.WithRegistry(reg), loader.WithDependencies(map[string]*ir.Schema{"app-db": dbSchema}))
	if err != nil {
		t.Fatalf("LoadService(app-api): %v", err)
	}
	deps := map[string]*ir.Schema{"app-db": dbSchema}
	// The keys of createIssue (#1122), tenant-scoped under defaultScoped.
	keys, err := sqlutil.IdempotencyTableOf(dbSchema)
	if err != nil {
		t.Fatal(err)
	}
	if keys.Tenant != ir.TenantIDColumn {
		t.Fatalf("the keys table under defaultScoped names tenant %q, want %q", keys.Tenant, ir.TenantIDColumn)
	}
	endpoints, err := apigen.Generate(apiSchema, apigen.Options{
		Provider:         sessionauth.Provider{},
		SchemaName:       "app-api",
		Dependencies:     deps,
		Clock:            fixedClock,
		ToolInvocation:   reg.ToolInvocationPolicy(),
		IdempotencyTable: keys,
	})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}

	return apiFixture{
		name:      "app-api",
		schema:    apiSchema,
		deps:      deps,
		authDB:    dbSchema,
		endpoints: endpoints,
		mcp:       true,
		registry:  reg,
		depsInfo: DepsInfo{
			Database:             "app-db",
			Dialect:              "postgres",
			ORM:                  "AppDbOrm",
			DatabaseTypesPackage: "@schemas/app-db-types",
			Buckets: []DepsBucket{
				{Service: "uploads", Field: "uploads"},
			},
			MemoryStores: []DepsMemoryStore{
				{Service: "cache", Field: "cache"},
			},
		},
	}
}

func randomHexSuffix(t *testing.T) string {
	t.Helper()
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		t.Fatalf("rand.Read: %v", err)
	}
	return hex.EncodeToString(buf[:])
}

func withPostgresRoleCredentials(t *testing.T, adminDSN, role, password string) string {
	t.Helper()
	parsed, err := url.Parse(adminDSN)
	if err != nil {
		t.Fatalf("parse Postgres DSN: %v", err)
	}
	parsed.User = url.UserPassword(role, password)
	return parsed.String()
}

// TestTenancyPostgresNonInterference runs the full TypeScript multi-tenancy
// non-interference end-to-end suite against a live Postgres 16 database using a
// dedicated schema and a NOSUPERUSER NOBYPASSRLS application role so Postgres
// genuinely enforces ENABLE + FORCE ROW LEVEL SECURITY.
func TestTenancyPostgresNonInterference(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping live Postgres multi-tenancy E2E test in -short mode")
	}
	adminDSN := os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL")
	if adminDSN == "" {
		adminDSN = os.Getenv("SUPERSCHEMATIC_POSTGRES_TEST_DATABASE_URL")
	}
	if adminDSN == "" {
		t.Skip("set SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL or SUPERSCHEMATIC_POSTGRES_TEST_DATABASE_URL to run live Postgres multi-tenancy E2E tests")
	}

	fx := loadTenancyPostgresFixture(t)

	// Generate Postgres DDL via sqlgen (create.sql + drop.sql).
	ddlOut, err := sqlgen.Generate(fx.authDB, sqlgen.Options{SchemaName: "app-db"})
	if err != nil {
		t.Fatalf("sqlgen.Generate: %v", err)
	}
	sqlDir := t.TempDir()
	if err := sqlgen.WriteDDL(ddlOut, sqlDir); err != nil {
		t.Fatalf("sqlgen.WriteDDL: %v", err)
	}
	rawCreateSQL, err := os.ReadFile(filepath.Join(sqlDir, "create.sql"))
	if err != nil {
		t.Fatalf("read create.sql: %v", err)
	}
	dropSQL, err := os.ReadFile(filepath.Join(sqlDir, "drop.sql"))
	if err != nil {
		t.Fatalf("read drop.sql: %v", err)
	}
	createSQLText := string(rawCreateSQL)
	for _, want := range []string{
		`ALTER TABLE "issue" ENABLE ROW LEVEL SECURITY;`,
		`ALTER TABLE "issue" FORCE ROW LEVEL SECURITY;`,
		`ALTER TABLE "issue_comment" ENABLE ROW LEVEL SECURITY;`,
		`ALTER TABLE "issue_comment" FORCE ROW LEVEL SECURITY;`,
		`ALTER TABLE "issue_audit_job_queue" ENABLE ROW LEVEL SECURITY;`,
		`ALTER TABLE "issue_audit_job_queue" FORCE ROW LEVEL SECURITY;`,
		`ALTER TABLE "user_role_grant" ENABLE ROW LEVEL SECURITY;`,
		`ALTER TABLE "user_role_grant" FORCE ROW LEVEL SECURITY;`,
		`FOREIGN KEY ("tenant_id", issue_id)`,
		`UNIQUE ("tenant_id", slug)`,
	} {
		if !strings.Contains(createSQLText, want) {
			t.Fatalf("generated create.sql missing %q:\n%s", want, createSQLText)
		}
	}

	// Materialize the generated TypeScript types, ORM, queues, identity descriptor,
	// and Hono API server, and verify tsc --noEmit succeeds.
	tree := materializeAPI(t, fx)
	tree.typeCheck(t)

	// Stage create.sql (with pgtest extension preamble) and drop.sql in tree.apiDir.
	createSQLPath := filepath.Join(tree.apiDir, "create.sql")
	dropSQLPath := filepath.Join(tree.apiDir, "drop.sql")
	if err := os.WriteFile(createSQLPath, pgtest.CreateSQL(rawCreateSQL), 0o644); err != nil {
		t.Fatalf("write create.sql: %v", err)
	}
	if err := os.WriteFile(dropSQLPath, dropSQL, 0o644); err != nil {
		t.Fatalf("write drop.sql: %v", err)
	}

	suffix := randomHexSuffix(t)
	pgSchema := "tenancy_ts_" + suffix
	pgRole := "tenancy_ts_app_" + suffix
	const pgPass = "testpass"
	roleDSN := withPostgresRoleCredentials(t, adminDSN, pgRole, pgPass)

	setupScript := `import { readFileSync } from 'node:fs';
import pg from 'pg';

const adminDsn = process.env.PG_ADMIN_DSN!;
const schema = process.env.PG_SCHEMA!;
const role = process.env.PG_ROLE!;
const pass = process.env.PG_PASS!;
const createSql = readFileSync(process.env.CREATE_SQL_PATH!, 'utf8');

const admin = new pg.Client({ connectionString: adminDsn });
await admin.connect();
try {
  await admin.query(` + "`CREATE SCHEMA ${schema}`" + `);
  await admin.query(` + "`CREATE ROLE ${role} LOGIN PASSWORD '${pass}' NOSUPERUSER NOBYPASSRLS`" + `);
  await admin.query(` + "`SET search_path TO ${schema}, public`" + `);
  await admin.query(createSql);
  await admin.query(` + "`GRANT USAGE ON SCHEMA public TO ${role}`" + `);
  await admin.query(` + "`GRANT USAGE ON SCHEMA ${schema} TO ${role}`" + `);
  await admin.query(` + "`GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA ${schema} TO ${role}`" + `);
  await admin.query(` + "`GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA ${schema} TO ${role}`" + `);
  await admin.query(` + "`GRANT EXECUTE ON ALL FUNCTIONS IN SCHEMA ${schema} TO ${role}`" + `);
  await admin.query(` + "`ALTER ROLE ${role} SET search_path TO ${schema}, public`" + `);
  const check = await admin.query(
    'SELECT rolsuper, rolbypassrls FROM pg_roles WHERE rolname = $1',
    [role]
  );
  if (check.rows.length !== 1 || check.rows[0].rolsuper !== false || check.rows[0].rolbypassrls !== false) {
    throw new Error('role is not NOSUPERUSER NOBYPASSRLS: ' + JSON.stringify(check.rows));
  }
} finally {
  await admin.end();
}
`
	cleanupScript := `import { readFileSync } from 'node:fs';
import pg from 'pg';

const adminDsn = process.env.PG_ADMIN_DSN!;
const schema = process.env.PG_SCHEMA!;
const role = process.env.PG_ROLE!;
const dropSql = readFileSync(process.env.DROP_SQL_PATH!, 'utf8');

const admin = new pg.Client({ connectionString: adminDsn });
await admin.connect();
try {
  await admin.query(
    'SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE usename = $1 AND pid <> pg_backend_pid()',
    [role]
  );
  const exists = await admin.query(
    'SELECT 1 FROM information_schema.schemata WHERE schema_name = $1',
    [schema]
  );
  if (exists.rows.length > 0) {
    await admin.query(` + "`SET search_path TO ${schema}, public`" + `);
    await admin.query(dropSql);
  }
  await admin.query(` + "`DROP SCHEMA IF EXISTS ${schema} CASCADE`" + `);
  const roleExists = await admin.query('SELECT 1 FROM pg_roles WHERE rolname = $1', [role]);
  if (roleExists.rows.length > 0) {
    await admin.query(` + "`DROP OWNED BY ${role}`" + `);
    await admin.query(` + "`DROP ROLE IF EXISTS ${role}`" + `);
  }
} finally {
  await admin.end();
}
`
	setupPath := filepath.Join(tree.apiDir, "pg_setup.ts")
	cleanupPath := filepath.Join(tree.apiDir, "pg_cleanup.ts")
	if err := os.WriteFile(setupPath, []byte(setupScript), 0o644); err != nil {
		t.Fatalf("write pg_setup.ts: %v", err)
	}
	if err := os.WriteFile(cleanupPath, []byte(cleanupScript), 0o644); err != nil {
		t.Fatalf("write pg_cleanup.ts: %v", err)
	}

	pgEnv := []string{
		"PG_ADMIN_DSN=" + adminDSN,
		"PG_ROLE_DSN=" + roleDSN,
		"PG_SCHEMA=" + pgSchema,
		"PG_ROLE=" + pgRole,
		"PG_PASS=" + pgPass,
		"CREATE_SQL_PATH=" + createSQLPath,
		"DROP_SQL_PATH=" + dropSQLPath,
	}

	t.Cleanup(func() {
		cmd := exec.Command(tree.bun, "run", cleanupPath)
		cmd.Dir = tree.apiDir
		cmd.Env = append(os.Environ(), pgEnv...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Errorf("Postgres cleanup for schema %s / role %s failed: %v\n%s", pgSchema, pgRole, err, out)
		}
	})

	setupCmd := exec.Command(tree.bun, "run", setupPath)
	setupCmd.Dir = tree.apiDir
	setupCmd.Env = append(os.Environ(), pgEnv...)
	if out, err := setupCmd.CombinedOutput(); err != nil {
		t.Fatalf("Postgres setup failed: %v\n%s", err, out)
	}

	e2eTestTS := `import { afterAll, beforeAll, describe, expect, test } from 'bun:test';
import pg from 'pg';
import { Hono } from 'hono';
import {
  InProcessMemoryStore,
  Key,
  NoTenantError,
  ObjectNotFoundError,
  checkTenantId,
  createLogger,
  createTestTenantContext,
  inMemoryBucket,
  postgresIdempotencyStore,
  restoreWorkerTenantContext,
  tenantBucket,
  tenantMemoryStore,
  withTenant,
} from '@superschematic/http-runtime';
import { postgresIdentityStore } from '@superschematic/http-runtime/identity';
import { NotFoundError, enqueue, postgresQueue, uuidToDb } from '@superschematic/http-runtime/postgres';
import { identityDescriptor } from '@schemas/app-db-types/identity';
import { createOrm, type AppDbOrm } from '@schemas/app-db-types/orm';
import { issueAuditJobQueue } from '@schemas/app-db-types/queues';
import {
  bucketFor,
  bucketsFor,
  memoryStoreFor,
  memoryStoresFor,
  publicDepsOf,
  tenantDepsOf,
  type Deps,
  type PublicDeps,
} from './deps';
import { buildRouter, idempotencyTable, identityService } from './router';

const ROLE_DSN = process.env.PG_ROLE_DSN!;
const PG_SCHEMA = process.env.PG_SCHEMA!;
const PG_ROLE = process.env.PG_ROLE!;

const TENANT_ALPHA_ID = '00000000-0000-4000-8000-0000000000a1';
const TENANT_BETA_ID = '00000000-0000-4000-8000-0000000000b2';
const BANNER_ID = '00000000-0000-4000-8000-000000009001';

const HOST_ALPHA = 'alpha.example.test';
const HOST_BETA = 'beta.example.test';
const HOST_UNKNOWN = 'unknown.example.test';

const SHARED_SLUG = 'dup-slug';

const tenantAlpha = createTestTenantContext(TENANT_ALPHA_ID, HOST_ALPHA);
const tenantBeta = createTestTenantContext(TENANT_BETA_ID, HOST_BETA);

let appPool: pg.Pool;
let orm: AppDbOrm;
let app: Hono;
let deps: Deps;
let cache: InProcessMemoryStore;
let uploads: ReturnType<typeof inMemoryBucket>;
let identityStore: ReturnType<typeof postgresIdentityStore>;
let identity: ReturnType<typeof identityService>;
let adminRoleId = '';
let viewerRoleId = '';
let ownerBearer = '';
let publicHandlerCalls = 0;

let alphaIssueId = '';
let betaIssueId = '';

function assertNoErrorLeakage(rawText: string, forbidden: readonly string[]): void {
  for (const needle of forbidden) {
    expect(rawText).not.toContain(needle);
  }
}

beforeAll(async () => {
  // Single-connection pool (max: 1) as the NOSUPERUSER NOBYPASSRLS role so
  // Postgres enforces ENABLE + FORCE ROW LEVEL SECURITY AND tests GUC non-leakage.
  appPool = new pg.Pool({ connectionString: ROLE_DSN, max: 1 });

  // Verify the connected role is truly non-superuser and NOBYPASSRLS.
  const roleInfo = await appPool.query<{
    user_name: string;
    is_super: string;
    bypass: boolean;
  }>(
    "SELECT current_user AS user_name, current_setting('is_superuser') AS is_super, (SELECT rolbypassrls FROM pg_roles WHERE rolname = current_user) AS bypass"
  );
  expect(roleInfo.rows[0]?.user_name).toBe(PG_ROLE);
  expect(roleInfo.rows[0]?.is_super).toBe('off');
  expect(roleInfo.rows[0]?.bypass).toBe(false);

  // Verify RLS is ENABLED and FORCED on all @tenantScoped tables in our unique schema.
  const rlsInfo = await appPool.query<{
    relname: string;
    relrowsecurity: boolean;
    relforcerowsecurity: boolean;
  }>(
    ` + "`" + `SELECT c.relname, c.relrowsecurity, c.relforcerowsecurity
     FROM pg_class c
     JOIN pg_namespace n ON n.oid = c.relnamespace
     WHERE n.nspname = $1
       AND c.relname IN ('issue', 'issue_comment', 'issue_audit_job_queue', 'user_role_grant')
     ORDER BY c.relname` + "`" + `,
    [PG_SCHEMA]
  );
  expect(rlsInfo.rows.map(r => r.relname)).toEqual([
    'issue',
    'issue_audit_job_queue',
    'issue_comment',
    'user_role_grant',
  ]);
  for (const row of rlsInfo.rows) {
    expect(row.relrowsecurity).toBe(true);
    expect(row.relforcerowsecurity).toBe(true);
  }

  orm = createOrm(appPool);
  identityStore = postgresIdentityStore(appPool, identityDescriptor);
  identity = identityService({
    store: identityStore,
    config: {
      password: {
        argon2: { memoryKiB: 64, iterations: 1, parallelism: 1 },
      },
    },
  });

  cache = new InProcessMemoryStore('cache');
  uploads = inMemoryBucket('uploads');
  deps = {
    db: appPool,
    orm,
    uploads,
    cache,
    logger: createLogger({ service: 'app-api', sink: () => {} }),
  };

  // Seed global tables: two workspaces, one global announcement, two global roles.
  await orm.workspace.createOne({ id: TENANT_ALPHA_ID, hostname: HOST_ALPHA, name: 'Alpha Workspace' });
  await orm.workspace.createOne({ id: TENANT_BETA_ID, hostname: HOST_BETA, name: 'Beta Workspace' });
  await orm.globalAnnouncement.createOne({ id: BANNER_ID, message: 'All systems nominal' });

  const adminRole = await identityStore.createRole('admin', ['issues.read', 'issues.write']);
  const viewerRole = await identityStore.createRole('viewer', ['issues.read']);
  adminRoleId = adminRole.id;
  viewerRoleId = viewerRole.id;

  // Build the generated Hono router wired with real postgresIdentityStore + tenantMiddleware + orm.
  const pubDeps: PublicDeps = publicDepsOf(deps);
  const apiRouter = buildRouter(
    {
      publicInfo: {
        async getStatus() {
          publicHandlerCalls++;
          const rows = await pubDeps.globalOrm.globalAnnouncement.findMany({});
          return { ok: true, announcement: rows.rows[0]?.message };
        },
      },
      diagnostics: {
        async failRawDb() {
          throw new Error(
            'ERROR: duplicate key value violates unique constraint "issue_tenant_id_slug_key" SQLSTATE 23505 DETAIL: Key (tenant_id, slug)=(' +
              TENANT_ALPHA_ID +
              ', dup-slug) already exists.'
          );
        },
      },
    },
    {
      identity,
      orm,
      idempotencyStore: postgresIdempotencyStore(appPool, idempotencyTable),
    }
  );
  apiRouter.get('/healthz', c => c.json({ ok: true }));
  apiRouter.get('/readyz', c => c.json({ ready: true }));

  app = new Hono();
  app.route('/', apiRouter);

  // Register an owner user who is an active admin in BOTH workspaces for Tests 1-3 & 6.
  const ownerReg = await identity.register({
    login: 'owner@example.test',
    name: 'Owner',
    password: 'a very strong owner password',
    session: 'bearer',
  });
  expect(ownerReg.pending).toBe(false);
  if (ownerReg.pending) throw new Error('expected owner registration not pending');
  const ownerId = ownerReg.user.id;
  await orm.workspaceMember.createOne({ tenantId: TENANT_ALPHA_ID, userId: ownerId, createdAt: new Date() });
  await orm.workspaceMember.createOne({ tenantId: TENANT_BETA_ID, userId: ownerId, createdAt: new Date() });
  await withTenant(tenantAlpha, () => identityStore.grantRole(ownerId, adminRoleId, new Date()));
  await withTenant(tenantBeta, () => identityStore.grantRole(ownerId, adminRoleId, new Date()));

  const ownerLogin = await app.request('http://' + HOST_ALPHA + '/api/auth/login', {
    method: 'POST',
    headers: { 'content-type': 'application/json' },
    body: JSON.stringify({
      login: 'owner@example.test',
      password: 'a very strong owner password',
      session: 'bearer',
    }),
  });
  expect(ownerLogin.status).toBe(200);
  const ownerLoginJson = (await ownerLogin.json()) as { data: { token: string } };
  ownerBearer = ownerLoginJson.data.token;
  expect(ownerBearer.length).toBeGreaterThan(10);
});

afterAll(async () => {
  await cache?.close();
  await appPool?.end();
});

describe('Live Postgres 16 multi-tenancy non-interference (TypeScript)', () => {
  test('Test 1: identical @unique slugs succeed across tenants; same-tenant duplicate returns sanitized 409 conflict with zero oracle leakage', async () => {
    const createAlpha = await app.request('http://' + HOST_ALPHA + '/api/issues', {
      method: 'POST',
      headers: {
        'content-type': 'application/json',
        authorization: 'Bearer ' + ownerBearer,
      },
      body: JSON.stringify({ slug: SHARED_SLUG, title: 'Alpha Issue' }),
    });
    expect(createAlpha.status).toBe(200);
    const alphaData = ((await createAlpha.json()) as { data: { id: string; slug: string; title: string } }).data;
    expect(alphaData.slug).toBe(SHARED_SLUG);
    expect(alphaData.title).toBe('Alpha Issue');
    alphaIssueId = alphaData.id;

    const createBeta = await app.request('http://' + HOST_BETA + '/api/issues', {
      method: 'POST',
      headers: {
        'content-type': 'application/json',
        authorization: 'Bearer ' + ownerBearer,
      },
      body: JSON.stringify({ slug: SHARED_SLUG, title: 'Beta Issue' }),
    });
    expect(createBeta.status).toBe(200);
    const betaData = ((await createBeta.json()) as { data: { id: string; slug: string; title: string } }).data;
    expect(betaData.slug).toBe(SHARED_SLUG);
    expect(betaData.title).toBe('Beta Issue');
    expect(betaData.id).not.toBe(alphaIssueId);
    betaIssueId = betaData.id;

    // Duplicate slug within Tenant A -> sanitized 409 conflict with ZERO SQL/constraint/key-tuple leakage.
    const dupAlpha = await app.request('http://' + HOST_ALPHA + '/api/issues', {
      method: 'POST',
      headers: {
        'content-type': 'application/json',
        authorization: 'Bearer ' + ownerBearer,
      },
      body: JSON.stringify({ slug: SHARED_SLUG, title: 'Duplicate Alpha Issue' }),
    });
    expect(dupAlpha.status).toBe(409);
    expect(dupAlpha.headers.get('content-type')).toBe('application/problem+json');
    const dupText = await dupAlpha.text();
    const dupJson = JSON.parse(dupText) as Record<string, unknown>;
    expect(dupJson.status).toBe(409);
    expect(dupJson.code).toBe('conflict');
    assertNoErrorLeakage(dupText, [
      'issue_tenant_id_slug_key',
      'unique constraint',
      'duplicate key',
      'tenant_id',
      '23505',
      'SQLSTATE',
      'DETAIL:',
      'Key (',
      SHARED_SLUG,
      TENANT_ALPHA_ID,
      TENANT_BETA_ID,
      '"issue"',
      'issue_',
    ]);

    // Closed 500 error boundary strips raw Postgres error details completely.
    const raw500 = await app.request('http://' + HOST_ALPHA + '/api/diagnostics/fail', {
      method: 'POST',
      headers: { authorization: 'Bearer ' + ownerBearer },
    });
    expect(raw500.status).toBe(500);
    const raw500Text = await raw500.text();
    const raw500Json = JSON.parse(raw500Text) as Record<string, unknown>;
    expect(raw500Json.code).toBe('internal_error');
    expect(raw500Json.detail).toBe('An unexpected error occurred');
    assertNoErrorLeakage(raw500Text, [
      'issue_tenant_id_slug_key',
      '23505',
      'SQLSTATE',
      'tenant_id',
      TENANT_ALPHA_ID,
      'Key (',
      SHARED_SLUG,
    ]);
  });

  test('Test 2: unknown host fails closed 404 before auth/routing/MCP; cross-tenant GET/UPDATE/DELETE fail closed 404; composite same-tenant FK rejects cross-tenant parent', async () => {
    // Health endpoints skip tenant resolution even on unknown host.
    expect((await app.request('http://' + HOST_UNKNOWN + '/healthz')).status).toBe(200);
    expect((await app.request('http://' + HOST_UNKNOWN + '/readyz')).status).toBe(200);

    // Unknown host on @publicRoute fails closed 404 BEFORE handler invocation.
    const callsBefore = publicHandlerCalls;
    const unknownPublic = await app.request('http://' + HOST_UNKNOWN + '/api/public/status');
    expect(unknownPublic.status).toBe(404);
    expect(unknownPublic.headers.get('content-type')).toBe('application/problem+json');
    expect(publicHandlerCalls).toBe(callsBefore);
    const unknownPublicBody = (await unknownPublic.json()) as Record<string, unknown>;
    expect(unknownPublicBody.code).toBe('not_found');

    // Unknown host on auth-required route with NO credentials still returns uniform 404 (not 401!).
    const unknownAuth = await app.request('http://' + HOST_UNKNOWN + '/api/issues');
    expect(unknownAuth.status).toBe(404);
    const unknownAuthBody = (await unknownAuth.json()) as Record<string, unknown>;
    expect(unknownAuthBody.code).toBe('not_found');
    expect(unknownAuthBody.title).toBe(unknownPublicBody.title);
    expect(unknownAuthBody.detail).toBe(unknownPublicBody.detail);

    // Unknown host on MCP fails closed 404 BEFORE MCP auth/parsing.
    const unknownMcp = await app.request('http://' + HOST_UNKNOWN + '/api/mcp', {
      method: 'POST',
      headers: { 'content-type': 'application/json' },
      body: JSON.stringify({ jsonrpc: '2.0', id: 1, method: 'tools/list' }),
    });
    expect(unknownMcp.status).toBe(404);
    const unknownMcpBody = (await unknownMcp.json()) as Record<string, unknown>;
    expect(unknownMcpBody.code).toBe('not_found');
    expect(unknownMcpBody.detail).toBe(unknownPublicBody.detail);

    // Known host reaches @publicRoute with @tenantGlobal data.
    const okPublic = await app.request('http://' + HOST_ALPHA + '/api/public/status');
    expect(okPublic.status).toBe(200);
    expect(publicHandlerCalls).toBe(callsBefore + 1);
    const okPublicBody = (await okPublic.json()) as { data: { ok: boolean; announcement?: string } };
    expect(okPublicBody.data).toEqual({ ok: true, announcement: 'All systems nominal' });

    // Cross-tenant GET / UPDATE / DELETE on Host A targeting Tenant B's issue ID all fail closed 404.
    const crossGet = await app.request('http://' + HOST_ALPHA + '/api/issues/' + betaIssueId, {
      headers: { authorization: 'Bearer ' + ownerBearer },
    });
    expect(crossGet.status).toBe(404);
    expect(crossGet.headers.get('content-type')).toBe('application/problem+json');
    const crossGetText = await crossGet.text();
    const crossGetJson = JSON.parse(crossGetText) as Record<string, unknown>;
    expect(crossGetJson.code).toBe('not_found');
    assertNoErrorLeakage(crossGetText, ['tenant_id', TENANT_ALPHA_ID, TENANT_BETA_ID, 'SQLSTATE']);

    const crossPatch = await app.request('http://' + HOST_ALPHA + '/api/issues/' + betaIssueId, {
      method: 'PATCH',
      headers: {
        'content-type': 'application/json',
        authorization: 'Bearer ' + ownerBearer,
      },
      body: JSON.stringify({ title: 'Tampered From Alpha' }),
    });
    expect(crossPatch.status).toBe(404);
    expect(crossPatch.headers.get('content-type')).toBe('application/problem+json');
    const crossPatchText = await crossPatch.text();
    expect((JSON.parse(crossPatchText) as Record<string, unknown>).code).toBe('not_found');
    assertNoErrorLeakage(crossPatchText, ['tenant_id', TENANT_ALPHA_ID, TENANT_BETA_ID, 'SQLSTATE']);

    const crossDelete = await app.request('http://' + HOST_ALPHA + '/api/issues/' + betaIssueId, {
      method: 'DELETE',
      headers: { authorization: 'Bearer ' + ownerBearer },
    });
    expect(crossDelete.status).toBe(404);
    expect(crossDelete.headers.get('content-type')).toBe('application/problem+json');
    const crossDeleteText = await crossDelete.text();
    expect((JSON.parse(crossDeleteText) as Record<string, unknown>).code).toBe('not_found');
    assertNoErrorLeakage(crossDeleteText, ['tenant_id', TENANT_ALPHA_ID, TENANT_BETA_ID, 'SQLSTATE']);

    // A batch (#819) reaches the rows of the request's tenant alone: the
    // other tenant's is no row, and in one that continues the rest are
    // written.
    const alphaIssues = (await (
      await app.request('http://' + HOST_ALPHA + '/api/issues', { headers: { authorization: 'Bearer ' + ownerBearer } })
    ).json()) as { data: { items: { id: string; title: string }[] } };
    const alphaIssue = alphaIssues.data.items.find(issue => issue.title === 'Alpha Issue')!;
    const batch = (onError: string) =>
      app.request('http://' + HOST_ALPHA + '/api/issues/batch-update-issue', {
        method: 'POST',
        headers: { 'content-type': 'application/json', authorization: 'Bearer ' + ownerBearer },
        body: JSON.stringify({ ids: [alphaIssue.id, betaIssueId], input: { title: 'Alpha Issue' }, onError }),
      });
    const crossBatch = await batch('abort');
    expect(crossBatch.status).toBe(404);
    const crossBatchText = await crossBatch.text();
    expect((JSON.parse(crossBatchText) as { details: unknown }).details).toEqual({ batch: { id: betaIssueId, index: 1 } });
    assertNoErrorLeakage(crossBatchText, ['tenant_id', TENANT_ALPHA_ID, TENANT_BETA_ID, 'SQLSTATE']);
    const partBatch = await batch('continue');
    expect(partBatch.status).toBe(200);
    const partRows = ((await partBatch.json()) as { data: { results: { ok: boolean; problem?: { status: number } }[] } }).data.results;
    expect(partRows.map(row => row.ok)).toEqual([true, false]);
    expect(partRows[1]?.problem?.status).toBe(404);

    // An export (#820) reads the request's tenant, after its first page as
    // on it: its last line follows from a page the stream reads itself.
    const exported = await app.request('http://' + HOST_ALPHA + '/api/issues/export-issues', {
      headers: { authorization: 'Bearer ' + ownerBearer },
    });
    expect(exported.status).toBe(200);
    const exportedText = await exported.text();
    expect(exportedText).toContain('Alpha Issue');
    expect(exportedText).not.toContain('Beta Issue');
    expect(exportedText.trimEnd().split('\n').at(-1)).toBe('{"$end":{"rows":' + alphaIssues.data.items.length + '}}');

    // Verify Tenant B's issue is completely untouched.
    const betaGet = await app.request('http://' + HOST_BETA + '/api/issues/' + betaIssueId, {
      headers: { authorization: 'Bearer ' + ownerBearer },
    });
    expect(betaGet.status).toBe(200);
    expect(((await betaGet.json()) as { data: { title: string } }).data.title).toBe('Beta Issue');

    // MCP tools/call isolates list_issues strictly per host.
    const mcpAlpha = await app.request('http://' + HOST_ALPHA + '/api/mcp', {
      method: 'POST',
      headers: {
        'content-type': 'application/json',
        accept: 'application/json, text/event-stream',
        authorization: 'Bearer ' + ownerBearer,
      },
      body: JSON.stringify({
        jsonrpc: '2.0',
        id: 1,
        method: 'tools/call',
        params: { name: 'list_issues', arguments: {} },
      }),
    });
    expect(mcpAlpha.status).toBe(200);
    const mcpAlphaText = await mcpAlpha.text();
    expect(mcpAlphaText).toContain('Alpha Issue');
    expect(mcpAlphaText).not.toContain('Beta Issue');

    // Composite same-tenant FK check:
    // Same-tenant child insert succeeds.
    const okComment = await orm.inTenant(tenantAlpha).issueComment.createOne({
      issueId: alphaIssueId,
      body: 'Valid same-tenant comment',
    });
    expect(okComment.issueId).toBe(alphaIssueId);

    // Cross-tenant child insert (Tenant A child referencing Tenant B parent) MUST fail at Postgres composite FK!
    let ormFkErr: unknown;
    try {
      await orm.inTenant(tenantAlpha).issueComment.createOne({
        issueId: betaIssueId,
        body: 'Cross-tenant FK violation via ORM',
      });
    } catch (err) {
      ormFkErr = err;
    }
    expect(ormFkErr).toBeDefined();
    expect((ormFkErr as { code?: string }).code).toBe('23503');
    expect((ormFkErr as { constraint?: string }).constraint).toBe('fk_issue_comment_issue_id');

    // Direct raw SQL composite FK check inside a Tenant A RLS tx also rejects Tenant B parent ID.
    const client = await appPool.connect();
    let sqlFkErr: unknown;
    try {
      await client.query('BEGIN');
      await client.query("SELECT set_config('app.tenant_id', $1, true)", [TENANT_ALPHA_ID]);
      try {
        await client.query(
          'INSERT INTO issue_comment ("tenant_id", issue_id, body) VALUES ($1, $2, $3)',
          [TENANT_ALPHA_ID, uuidToDb(betaIssueId), 'Cross-tenant FK violation via SQL']
        );
      } catch (err) {
        sqlFkErr = err;
      } finally {
        await client.query('ROLLBACK');
      }
    } finally {
      client.release();
    }
    expect(sqlFkErr).toBeDefined();
    expect((sqlFkErr as { code?: string }).code).toBe('23503');
    expect((sqlFkErr as { constraint?: string }).constraint).toBe('fk_issue_comment_issue_id');
  });

  test('Test 3: Postgres ENABLE + FORCE RLS raw-SQL proof (0 rows without GUC, Tenant A only with set_config) and max:1 pool non-leakage', async () => {
    // Raw SQL with NO WHERE clause and NO app.tenant_id set returns 0 rows under NOBYPASSRLS!
    const rawIssues = await appPool.query('SELECT id, slug FROM issue');
    expect(rawIssues.rows.length).toBe(0);

    const rawComments = await appPool.query('SELECT id, body FROM issue_comment');
    expect(rawComments.rows.length).toBe(0);

    const rawGrants = await appPool.query('SELECT id FROM user_role_grant');
    expect(rawGrants.rows.length).toBe(0);

    // Missing TenantContext on ORM fails closed with NoTenantError.
    await expect(orm.issue.findMany({})).rejects.toThrow(NoTenantError);

    // Inside a tx with set_config('app.tenant_id', tenantA, true), raw SELECT with NO WHERE clause
    // returns ONLY Tenant A's rows and ZERO rows from Tenant B!
    const client = await appPool.connect();
    let txPid = 0;
    try {
      await client.query('BEGIN');
      await client.query("SELECT set_config('app.tenant_id', $1, true)", [TENANT_ALPHA_ID]);
      const pidRes = await client.query<{ pid: number }>('SELECT pg_backend_pid() AS pid');
      txPid = pidRes.rows[0]!.pid;
      const scopedRows = await client.query<{ id: string; slug: string; title: string }>(
        'SELECT id, slug, title FROM issue'
      );
      expect(scopedRows.rows.length).toBe(1);
      expect(scopedRows.rows[0]!.slug).toBe(SHARED_SLUG);
      expect(scopedRows.rows[0]!.title).toBe('Alpha Issue');
      await client.query('COMMIT');
    } finally {
      client.release();
    }

    // Immediately after COMMIT on the SAME single connection (max: 1), raw SELECT sees 0 rows again!
    const afterCommit = await appPool.query<{ pid: number }>('SELECT pg_backend_pid() AS pid');
    expect(afterCommit.rows[0]!.pid).toBe(txPid);
    const rawAfterCommit = await appPool.query('SELECT id, slug FROM issue');
    expect(rawAfterCommit.rows.length).toBe(0);

    // Alternating ORM requests between Tenant A and Tenant B on the single-connection pool (max: 1)
    // must exhibit ZERO GUC leakage across 10 interleaved rounds.
    for (let i = 0; i < 5; i++) {
      const aRows = await orm.inTenant(tenantAlpha).issue.findMany({});
      expect(aRows.rows.map(r => r.title)).toEqual(['Alpha Issue']);

      const bRows = await orm.inTenant(tenantBeta).issue.findMany({});
      expect(bRows.rows.map(r => r.title)).toEqual(['Beta Issue']);

      // Raw check between rounds confirms SET LOCAL never leaked onto the pooled session.
      const leakCheck = await appPool.query('SELECT id FROM issue');
      expect(leakCheck.rows.length).toBe(0);
    }
  });

  test('Test 4: single global user, per-workspace roles (admin in A, viewer in B), and immediate revocation in A only', async () => {
    const reg = await identity.register({
      login: 'alice@example.test',
      name: 'Alice Global',
      password: 'a very strong alice password',
      session: 'bearer',
    });
    expect(reg.pending).toBe(false);
    if (reg.pending) throw new Error('expected alice registration not pending');
    const aliceId = reg.user.id;

    // Active @tenantMembers rows in both Workspace A and Workspace B.
    await orm.workspaceMember.createOne({ tenantId: TENANT_ALPHA_ID, userId: aliceId, createdAt: new Date() });
    await orm.workspaceMember.createOne({ tenantId: TENANT_BETA_ID, userId: aliceId, createdAt: new Date() });

    // Grant admin in Workspace A and viewer in Workspace B.
    await withTenant(tenantAlpha, () => identityStore.grantRole(aliceId, adminRoleId, new Date()));
    await withTenant(tenantBeta, () => identityStore.grantRole(aliceId, viewerRoleId, new Date()));

    // Alice signs in ONCE (single bearer session token) and once with a cookie session.
    const loginBearerRes = await app.request('http://' + HOST_ALPHA + '/api/auth/login', {
      method: 'POST',
      headers: { 'content-type': 'application/json' },
      body: JSON.stringify({
        login: 'alice@example.test',
        password: 'a very strong alice password',
        session: 'bearer',
      }),
    });
    expect(loginBearerRes.status).toBe(200);
    const aliceToken = ((await loginBearerRes.json()) as { data: { token: string } }).data.token;

    const loginCookieRes = await app.request('http://' + HOST_ALPHA + '/api/auth/login', {
      method: 'POST',
      headers: { 'content-type': 'application/json' },
      body: JSON.stringify({
        login: 'alice@example.test',
        password: 'a very strong alice password',
        session: 'cookie',
      }),
    });
    expect(loginCookieRes.status).toBe(200);
    const rawSetCookie = loginCookieRes.headers.get('set-cookie') ?? '';
    const aliceCookie = rawSetCookie.split(';')[0] ?? '';
    expect(aliceCookie).toContain('=');

    // Host A write succeeds (Alice is admin in Workspace A).
    const writeA = await app.request('http://' + HOST_ALPHA + '/api/issues', {
      method: 'POST',
      headers: {
        'content-type': 'application/json',
        authorization: 'Bearer ' + aliceToken,
      },
      body: JSON.stringify({ slug: 'alice-alpha-issue', title: 'Alice Alpha Issue' }),
    });
    expect(writeA.status).toBe(200);
    const createdByAlice = ((await writeA.json()) as { data: { id: string; slug: string } }).data;
    expect(createdByAlice.slug).toBe('alice-alpha-issue');

    // Host B write with the EXACT SAME token fails with 403 forbidden (Alice is viewer in Workspace B).
    const writeB = await app.request('http://' + HOST_BETA + '/api/issues', {
      method: 'POST',
      headers: {
        'content-type': 'application/json',
        authorization: 'Bearer ' + aliceToken,
      },
      body: JSON.stringify({ slug: 'alice-beta-blocked', title: 'Should Fail' }),
    });
    expect(writeB.status).toBe(403);
    const writeBJson = (await writeB.json()) as Record<string, unknown>;
    expect(writeBJson.code).toBe('forbidden');

    // Host B read with the EXACT SAME token succeeds (viewer holds issues.read).
    const readB = await app.request('http://' + HOST_BETA + '/api/issues', {
      headers: { authorization: 'Bearer ' + aliceToken },
    });
    expect(readB.status).toBe(200);
    const readBItems = ((await readB.json()) as { data: { items: Array<{ title: string }> } }).data.items;
    expect(readBItems.map(i => i.title)).toEqual(['Beta Issue']);

    // Cookie session also reads Host A and Host B cleanly before revocation.
    expect(
      (await app.request('http://' + HOST_ALPHA + '/api/issues', { headers: { cookie: aliceCookie } })).status
    ).toBe(200);
    expect(
      (await app.request('http://' + HOST_BETA + '/api/issues', { headers: { cookie: aliceCookie } })).status
    ).toBe(200);

    // Revoke Alice's membership in Workspace A ONLY (revoked_at = NOW()).
    const revoked = await appPool.query(
      'UPDATE workspace_member SET revoked_at = NOW() WHERE "tenant_id" = $1 AND user_id = $2',
      [TENANT_ALPHA_ID, uuidToDb(aliceId)]
    );
    expect(revoked.rowCount).toBe(1);

    // Host A calls are IMMEDIATELY rejected with 403 forbidden (both bearer and cookie).
    const readAAfterRevoke = await app.request('http://' + HOST_ALPHA + '/api/issues', {
      headers: { authorization: 'Bearer ' + aliceToken },
    });
    expect(readAAfterRevoke.status).toBe(403);
    expect(((await readAAfterRevoke.json()) as Record<string, unknown>).code).toBe('forbidden');

    const writeAAfterRevoke = await app.request('http://' + HOST_ALPHA + '/api/issues', {
      method: 'POST',
      headers: {
        'content-type': 'application/json',
        authorization: 'Bearer ' + aliceToken,
      },
      body: JSON.stringify({ slug: 'revoked-write', title: 'Blocked' }),
    });
    expect(writeAAfterRevoke.status).toBe(403);
    expect(((await writeAAfterRevoke.json()) as Record<string, unknown>).code).toBe('forbidden');

    // Cookie on revoked Host A returns 403 and does NOT clear the global session cookie.
    const cookieAAfterRevoke = await app.request('http://' + HOST_ALPHA + '/api/issues', {
      headers: { cookie: aliceCookie },
    });
    expect(cookieAAfterRevoke.status).toBe(403);
    expect(cookieAAfterRevoke.headers.get('set-cookie')).toBeNull();

    // Host B calls with the EXACT SAME bearer token and cookie STILL SUCCEED!
    const readBAfterRevoke = await app.request('http://' + HOST_BETA + '/api/issues', {
      headers: { authorization: 'Bearer ' + aliceToken },
    });
    expect(readBAfterRevoke.status).toBe(200);
    const cookieBAfterRevoke = await app.request('http://' + HOST_BETA + '/api/issues', {
      headers: { cookie: aliceCookie },
    });
    expect(cookieBAfterRevoke.status).toBe(200);

    // Clean up Alice's extra Alpha issue so Test 6's assertions remain focused on SHARED_SLUG.
    const delRes = await app.request('http://' + HOST_ALPHA + '/api/issues/' + createdByAlice.id, {
      method: 'DELETE',
      headers: { authorization: 'Bearer ' + ownerBearer },
    });
    expect(delRes.status).toBe(200);
  });

  test('Test 5: tenantMemoryStore and tenantBucket isolate keys/channels/objects and reject delimiter/traversal inputs', async () => {
    // Missing ambient tenant throws NoTenantError on generated helpers.
    expect(() => memoryStoreFor(cache)).toThrow(NoTenantError);
    expect(() => bucketFor(uploads)).toThrow(NoTenantError);

    // Direct tenantMemoryStore + generated helpers isolate keys, claims, and pub/sub channels.
    const storeA = tenantMemoryStore(cache, tenantAlpha);
    const storeB = tenantMemoryStore(cache, tenantBeta);
    const hitsKey = new Key({ declaration: 'issue_hits', name: 'counter' }, 60_000);

    expect(await hitsKey.increment(storeA)).toBe(1);
    expect(await hitsKey.increment(storeA)).toBe(2);
    expect(await hitsKey.count(storeB)).toBe(0);
    expect(await hitsKey.increment(storeB)).toBe(1);
    expect(await hitsKey.count(storeA)).toBe(2);

    expect(await storeA.claim({ name: 'lock-1' }, 30_000)).toBe(true);
    expect(await storeA.claim({ name: 'lock-1' }, 30_000)).toBe(false);
    expect(await storeB.claim({ name: 'lock-1' }, 30_000)).toBe(true);

    const seenA: string[] = [];
    const seenB: string[] = [];
    const subA = await storeA.subscribe({ name: 'events' }, msg => seenA.push(msg));
    const subB = await storeB.subscribe({ name: 'events' }, msg => seenB.push(msg));
    await storeA.publish({ name: 'events' }, 'alpha-msg');
    await storeB.publish({ name: 'events' }, 'beta-msg');
    expect(seenA).toEqual(['alpha-msg']);
    expect(seenB).toEqual(['beta-msg']);
    await subA.unsubscribe();
    await subB.unsubscribe();

    // Generated memoryStoresFor / bucketsFor / tenantDepsOf isolate via ambient withTenant.
    await withTenant(tenantAlpha, async () => {
      const scoped = tenantDepsOf(deps);
      expect(await hitsKey.count(scoped.cache)).toBe(2);
      await scoped.uploads.put('reports/summary.txt', 'alpha-payload');
      const allBuckets = bucketsFor(deps);
      expect(await allBuckets.uploads.head('reports/summary.txt')).toBeDefined();
      const allStores = memoryStoresFor(deps);
      expect(await hitsKey.count(allStores.cache)).toBe(2);
    });

    await withTenant(tenantBeta, async () => {
      const scoped = tenantDepsOf(deps);
      expect(await hitsKey.count(scoped.cache)).toBe(1);
      expect(await scoped.uploads.head('reports/summary.txt')).toBeUndefined();
      await scoped.uploads.put('reports/summary.txt', 'beta-payload');
      const got = await scoped.uploads.get('reports/summary.txt');
      expect(got.object.name).toBe('reports/summary.txt');
      expect(await new Response(got.body).text()).toBe('beta-payload');
    });

    // Underlying raw bucket holds disjoint prefixed objects.
    const rawObjects = await uploads.list();
    expect(rawObjects.objects.map(o => o.name)).toEqual([
      'tenants/' + TENANT_ALPHA_ID + '/reports/summary.txt',
      'tenants/' + TENANT_BETA_ID + '/reports/summary.txt',
    ]);

    // Direct tenantBucket read/list/delete isolation and prefix stripping on ObjectNotFoundError.
    const bucketA = tenantBucket(uploads, tenantAlpha);
    const bucketB = tenantBucket(uploads, tenantBeta);
    expect((await bucketA.list({ prefix: 'reports/' })).objects.map(o => o.name)).toEqual(['reports/summary.txt']);
    expect(await new Response((await bucketA.get('reports/summary.txt')).body).text()).toBe('alpha-payload');
    await bucketA.delete('reports/summary.txt');
    expect(await bucketA.head('reports/summary.txt')).toBeUndefined();
    expect(await bucketB.head('reports/summary.txt')).toBeDefined();
    let notFoundErr: unknown;
    try {
      await bucketA.get('reports/summary.txt');
    } catch (err) {
      notFoundErr = err;
    }
    expect(notFoundErr).toBeInstanceOf(ObjectNotFoundError);
    expect((notFoundErr as Error).message).not.toContain(TENANT_ALPHA_ID);

    // Reject forged TenantContext objects on tenantMemoryStore and tenantBucket.
    expect(() => tenantMemoryStore(cache, { tenantId: TENANT_ALPHA_ID } as never)).toThrow(TypeError);
    expect(() => tenantBucket(uploads, { tenantId: TENANT_ALPHA_ID } as never)).toThrow(TypeError);

    // Reject delimiter and traversal inputs on tenant IDs and bucket paths.
    for (const badTenant of ['../', '/etc/passwd', 'a:b', 'a@b', 'a*b', 'a/b', 'a\\b', '..']) {
      expect(() => checkTenantId(badTenant)).toThrow();
      expect(() => createTestTenantContext(badTenant)).toThrow();
    }
    for (const badPath of ['../', '../beta/reports/summary.txt', 'reports/../../secret', '/etc/passwd', 'a\\b', 'a\0b', '.', '']) {
      await expect(bucketA.put(badPath, 'x')).rejects.toThrow();
      await expect(bucketA.head(badPath)).rejects.toThrow();
      await expect(bucketA.get(badPath)).rejects.toThrow();
    }
    for (const badPrefix of ['../', '../beta/', '/etc/passwd', 'reports/../secret']) {
      await expect(bucketA.list({ prefix: badPrefix })).rejects.toThrow();
    }
  });

  test('Test 6: :tenant(i) @query returns only active tenant rows; @queue stamps tenant_id and claims single-tenant batches with tenant restoration', async () => {
    // Declared @query with :tenant(i) fails closed without TenantContext.
    await expect(orm.queries.findIssueBySlug({ slug: SHARED_SLUG })).rejects.toThrow(NoTenantError);

    // Returns only Tenant A's issue under Tenant A, and only Tenant B's under Tenant B.
    const queryAlpha = await orm.inTenant(tenantAlpha).queries.findIssueBySlug({ slug: SHARED_SLUG });
    expect(queryAlpha.map(r => ({ slug: r.slug, title: r.title }))).toEqual([
      { slug: SHARED_SLUG, title: 'Alpha Issue' },
    ]);

    const queryBeta = await withTenant(tenantBeta, () =>
      orm.queries.findIssueBySlug({ slug: SHARED_SLUG })
    );
    expect(queryBeta.map(r => ({ slug: r.slug, title: r.title }))).toEqual([
      { slug: SHARED_SLUG, title: 'Beta Issue' },
    ]);

    // @queue enqueue without TenantContext fails closed with NoTenantError.
    await expect(
      enqueue(appPool, issueAuditJobQueue, { issueId: alphaIssueId, action: 'no-tenant' })
    ).rejects.toThrow(NoTenantError);

    // Enqueue 2 jobs inside Tenant A and 1 job inside Tenant B inside ORM transactions.
    await orm.inTenant(tenantAlpha).transaction(async tx => {
      await enqueue(tx, issueAuditJobQueue, { issueId: alphaIssueId, action: 'audit-alpha-first' });
      await enqueue(tx, issueAuditJobQueue, { issueId: alphaIssueId, action: 'audit-alpha-second' });
    });
    // Ensure Tenant B's enqueue transaction gets a strictly later due_at timestamp
    // so batch1 deterministically claims Tenant A's pair before Tenant B's row.
    await Bun.sleep(5);
    await orm.inTenant(tenantBeta).transaction(async tx => {
      await enqueue(tx, issueAuditJobQueue, { issueId: betaIssueId, action: 'audit-beta-only' });
    });

    // Verify RLS hides all queue rows when no GUC is set, and isolates per tenant when app.tenant_id is set.
    expect((await appPool.query('SELECT id FROM issue_audit_job_queue')).rows.length).toBe(0);

    const checkClient = await appPool.connect();
    try {
      await checkClient.query('BEGIN');
      await checkClient.query("SELECT set_config('app.tenant_id', $1, true)", [TENANT_ALPHA_ID]);
      const qAlphaRows = await checkClient.query<{ tenant_id: string; action: string }>(
        'SELECT "tenant_id", action FROM issue_audit_job_queue ORDER BY action ASC'
      );
      expect(qAlphaRows.rows).toEqual([
        { tenant_id: TENANT_ALPHA_ID, action: 'audit-alpha-first' },
        { tenant_id: TENANT_ALPHA_ID, action: 'audit-alpha-second' },
      ]);
      await checkClient.query('COMMIT');
    } finally {
      checkClient.release();
    }

    // Claim batch via postgresQueue: must NOT mix Tenant A and Tenant B rows in a single batch,
    // and must return tenantId so worker execution restores TenantContext cleanly!
    const q = postgresQueue(appPool, issueAuditJobQueue);
    const batch1 = await q.claim(10, 30);
    expect(batch1.length).toBe(2);
    for (const item of batch1) {
      expect(item.tenantId).toBe(TENANT_ALPHA_ID);
      const restored = restoreWorkerTenantContext(item.tenantId!);
      await withTenant(restored, async () => {
        const loaded = await orm.issue.getOne(item.message.issueId);
        expect(loaded.title).toBe('Alpha Issue');
        await expect(orm.issue.getOne(betaIssueId)).rejects.toThrow(NotFoundError);
      });
      await q.complete(item.id, item.token);
    }
    expect(batch1.map(c => c.message.action).sort()).toEqual(['audit-alpha-first', 'audit-alpha-second']);

    const batch2 = await q.claim(10, 30);
    expect(batch2.length).toBe(1);
    expect(batch2[0]!.tenantId).toBe(TENANT_BETA_ID);
    expect(batch2[0]!.message.action).toBe('audit-beta-only');
    const restoredBeta = restoreWorkerTenantContext(batch2[0]!.tenantId!);
    await withTenant(restoredBeta, async () => {
      const loaded = await orm.issue.getOne(batch2[0]!.message.issueId);
      expect(loaded.title).toBe('Beta Issue');
      await expect(orm.issue.getOne(alphaIssueId)).rejects.toThrow(NotFoundError);
    });
    await q.complete(batch2[0]!.id, batch2[0]!.token);

    // Queue is now empty.
    const batch3 = await q.claim(10, 30);
    expect(batch3.length).toBe(0);
  });

  test("Test 7: an @idempotent create keeps a tenant's keys apart: a retry at a tenant is replayed, and the same key at another tenant makes a row of its own (#1122)", async () => {
    expect(idempotencyTable.tenant).toBe('tenant_id');
    const create = (host: string, title: string) =>
      app.request('http://' + host + '/api/issues', {
        method: 'POST',
        headers: {
          'content-type': 'application/json',
          authorization: 'Bearer ' + ownerBearer,
          'idempotency-key': 'same-key-both-tenants',
        },
        body: JSON.stringify({ slug: 'idem-slug', title }),
      });
    const first = await create(HOST_ALPHA, 'Idempotent Issue');
    expect(first.status).toBe(200);
    const firstId = ((await first.json()) as { data: { id: string } }).data.id;
    const retry = await create(HOST_ALPHA, 'Idempotent Issue');
    expect(retry.status).toBe(200);
    expect(retry.headers.get('idempotent-replay')).toBe('true');
    expect(((await retry.json()) as { data: { id: string } }).data.id).toBe(firstId);

    const atBeta = await create(HOST_BETA, 'Idempotent Issue');
    expect(atBeta.status).toBe(200);
    expect(atBeta.headers.get('idempotent-replay')).toBeNull();
    const betaId = ((await atBeta.json()) as { data: { id: string } }).data.id;
    expect(betaId).not.toBe(firstId);

    // One key row per tenant, each under row-level security.
    const keysOf = async (tenantId: string): Promise<string[]> => {
      const client = await appPool.connect();
      try {
        await client.query('BEGIN');
        await client.query("SELECT set_config('app.tenant_id', $1, true)", [tenantId]);
        const rows = await client.query<{ tenant_id: string; state: string }>('SELECT "tenant_id", state FROM idempotency_key');
        await client.query('COMMIT');
        return rows.rows.map(row => row.tenant_id + ':' + row.state);
      } finally {
        client.release();
      }
    };
    expect(await keysOf(TENANT_ALPHA_ID)).toEqual([TENANT_ALPHA_ID + ':done']);
    expect(await keysOf(TENANT_BETA_ID)).toEqual([TENANT_BETA_ID + ':done']);
  });

  test("Test 8: an API's @tableOperation over the @tenantMembers table keeps to the request's tenant: a list returns its members alone, a create writes it, and an update of another tenant's membership answers 404 (#1123)", async () => {
    const auth = { authorization: 'Bearer ' + ownerBearer };
    const newcomer = await identity.register({
      login: 'newcomer@example.test',
      name: 'Newcomer',
      password: 'a very strong newcomer password',
      session: 'bearer',
    });
    if (newcomer.pending) throw new Error('expected newcomer registration not pending');

    const added = await app.request('http://' + HOST_ALPHA + '/api/members', {
      method: 'POST',
      headers: { 'content-type': 'application/json', ...auth },
      body: JSON.stringify({ userId: newcomer.user.id }),
    });
    expect(added.status).toBe(200);
    const membership = ((await added.json()) as { data: { id: string; userId: string; revokedAt?: string | null } }).data;

    // The row holds the request's tenant.
    const written = await appPool.query<{ tenant_id: string }>('SELECT "tenant_id" FROM workspace_member WHERE id = $1', [uuidToDb(membership.id)]);
    expect(written.rows.map(row => row.tenant_id)).toEqual([TENANT_ALPHA_ID]);

    type Listed = { data: { items: { id: string; userId: string }[] } };
    const list = async (host: string) => {
      const res = await app.request('http://' + host + '/api/members', { headers: auth });
      expect(res.status).toBe(200);
      return ((await res.json()) as Listed).data.items;
    };
    const alphaMembers = await list(HOST_ALPHA);
    const betaMembers = await list(HOST_BETA);
    expect(alphaMembers.map(m => m.id)).toContain(membership.id);
    expect(betaMembers.map(m => m.id)).not.toContain(membership.id);
    const alphaRows = await appPool.query<{ id: string }>('SELECT id FROM workspace_member WHERE "tenant_id" = $1', [TENANT_ALPHA_ID]);
    expect(alphaMembers.length).toBe(alphaRows.rows.length);
    const betaRows = await appPool.query<{ id: string }>('SELECT id FROM workspace_member WHERE "tenant_id" = $1', [TENANT_BETA_ID]);
    expect(betaMembers.length).toBe(betaRows.rows.length);

    // Another tenant's membership is not there to end.
    const revokedAt = new Date().toISOString();
    const crossTenant = await app.request('http://' + HOST_BETA + '/api/members/' + membership.id, {
      method: 'PATCH',
      headers: { 'content-type': 'application/json', ...auth },
      body: JSON.stringify({ revokedAt }),
    });
    expect(crossTenant.status).toBe(404);
    const stillActive = await appPool.query<{ revoked_at: Date | null }>('SELECT revoked_at FROM workspace_member WHERE id = $1', [uuidToDb(membership.id)]);
    expect(stillActive.rows[0]?.revoked_at).toBeNull();

    const ended = await app.request('http://' + HOST_ALPHA + '/api/members/' + membership.id, {
      method: 'PATCH',
      headers: { 'content-type': 'application/json', ...auth },
      body: JSON.stringify({ revokedAt }),
    });
    expect(ended.status).toBe(200);
    const endedRow = await appPool.query<{ revoked_at: Date | null }>('SELECT revoked_at FROM workspace_member WHERE id = $1', [uuidToDb(membership.id)]);
    expect(endedRow.rows[0]?.revoked_at).not.toBeNull();
  });
});
`
	testPath := filepath.Join(tree.apiDir, "tenancy_postgres_e2e.test.ts")
	if err := os.WriteFile(testPath, []byte(e2eTestTS), 0o644); err != nil {
		t.Fatalf("write tenancy_postgres_e2e.test.ts: %v", err)
	}

	cmd := exec.Command(tree.bun, "test", "--timeout=60000", testPath)
	cmd.Dir = tree.apiDir
	cmd.Env = append(os.Environ(), pgEnv...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("bun test tenancy_postgres_e2e.test.ts failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), " 0 fail") {
		t.Fatalf("unexpected bun test output:\n%s", out)
	}
	if testing.Verbose() {
		t.Logf("tenancy_postgres_e2e.test.ts:\n%s", fmt.Sprintf("%s", out))
	}
}

// tenancyTicketsDBSchema is a tenant-scoped table whose behaviors keep rows
// of their own at a create (#1079): Numbering's shared count table, scoped by
// a link and across the table, and Timers' deadlines sub-table. It holds
// files too, for the file processor's pass run with no tenant (#1080).
const tenancyTicketsDBSchema = `import { Contact, Identity } from "superscalar";
import {
  AutoGenerate,
  Numbering,
  Relation,
  Timers,
  User,
  UserRole,
  Workflow,
  attachments,
  key,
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

// One message per object a file named, once the file is gone.
@queue()
export abstract class FileReleased {}

export abstract class Desk {
  @key
  id: AutoGenerate<Identity.UUID>;
  name: string;
}

@attachments<Ticket>({ released: FileReleased })
export abstract class Ticket
  implements
    Timers<Ticket, {
      deadlines: {
        expire: { start: { create: true }; afterMs: 3600000; then: { transition: "expired"; from: ["open"] } };
      };
    }>
{
  @key
  id: AutoGenerate<Identity.UUID>;
  desk: Relation<Desk, { onDelete: "RESTRICT" }>;
  title: string;
  number: Numbering<{ format: "{seq}"; scope: { link: "desk" } }>;
  reference: Numbering<{ format: "T-{seq}" }>;
  status: Workflow<{
    states: ["open", "expired"];
    transitions: [{ from: "open"; to: "expired" }];
  }>;
}
`

// tenancyTicketsAPISchema creates desks and tickets as a member of a tenant.
const tenancyTicketsAPISchema = `import { Identity } from "superscalar";
import {
  Authenticated,
  HttpMethod,
  requirePermission,
  rest,
  source,
  tableOperation,
  userSessions,
} from "@superschematic/api";
import { Desk, Ticket } from "@schemas/tickets-db";

@source(Desk)
export abstract class DeskView {
  id: Identity.UUID;
  name: string;
}

@source(Desk)
export abstract class CreateDeskInput {
  name: string;
}

@source(Ticket)
export abstract class TicketView {
  id: Identity.UUID;
  deskId: Identity.UUID;
  title: string;
  status: string;
}

@source(Ticket)
export abstract class CreateTicketInput {
  title: string;
}

@userSessions({ register: true })
export abstract class Auth {}

export class Tickets extends Authenticated {
  @rest(HttpMethod.POST, "desks")
  @requirePermission(["tickets.write"])
  @tableOperation()
  createDesk(input: CreateDeskInput): DeskView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.POST, "desks/{deskId}/tickets")
  @requirePermission(["tickets.write"])
  @tableOperation()
  createTicket(deskId: Identity.UUID, input: CreateTicketInput): TicketView {
    throw new Error("schema declaration only");
  }
}
`

func loadTenancyTicketsPostgresFixture(t *testing.T) apiFixture {
	t.Helper()
	root := t.TempDir()
	dbDir := filepath.Join(root, "tickets-db")
	apiDir := filepath.Join(root, "tickets-api")
	write := func(path, content string) {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	repoRoot, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	tsconfig := `{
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
      "@superschematic/api": ["` + filepath.ToSlash(filepath.Join(repoRoot, "packages/api/src/index.ts")) + `"],
      "@superschematic/db": ["` + filepath.ToSlash(filepath.Join(repoRoot, "packages/db/src/index.ts")) + `"],
      "@superschematic/schema": ["` + filepath.ToSlash(filepath.Join(repoRoot, "packages/schema/src/index.ts")) + `"],
      "@superschematic/schema-config": ["` + filepath.ToSlash(filepath.Join(repoRoot, "packages/schema-config/src/index.ts")) + `"],
      "superscalar": ["` + filepath.ToSlash(filepath.Join(repoRoot, "third_party/superscalar/bindings/typescript/src/index.ts")) + `"],
      "@schemas/tickets-db": ["` + filepath.ToSlash(filepath.Join(dbDir, "src/index.ts")) + `"]
    }
  },
  "include": ["src/**/*.ts"]
}`
	write(filepath.Join(dbDir, "package.json"), `{"name":"@schemas/tickets-db","private":true}`+"\n")
	write(filepath.Join(dbDir, "tsconfig.json"), tsconfig)
	write(filepath.Join(dbDir, "src", "index.ts"), `export * from "./tickets.schema";`+"\n")
	write(filepath.Join(dbDir, "src", "tickets.schema.ts"), tenancyTicketsDBSchema)
	write(filepath.Join(dbDir, "schema.config.json"), `{
  "name": "tickets-db",
  "kind": "DB",
  "tenancy": {
    "table": "Workspace",
    "defaultScoped": true
  },
  "outputs": {
    "sql": { "dialects": ["postgres"] },
    "types": { "typescript": { "enabled": true } }
  }
}`)
	write(filepath.Join(apiDir, "tsconfig.json"), tsconfig)
	write(filepath.Join(apiDir, "src", "index.ts"), `export * from "./tickets.schema";`+"\n")
	write(filepath.Join(apiDir, "src", "tickets.schema.ts"), tenancyTicketsAPISchema)
	write(filepath.Join(apiDir, "schema.config.json"), `{
  "name": "tickets-api",
  "kind": "API",
  "authDb": "tickets-db",
  "dependencies": [
    { "name": "tickets-db", "kind": "DB" }
  ],
  "tenancy": {
    "resolve": "host",
    "failClosedOnUnknownHost": true
  },
  "outputs": {
    "api": { "enabled": true, "language": "TYPESCRIPT" },
    "types": { "typescript": { "enabled": true } }
  }
}`)

	reg := registry.New(naming.Default())
	dbSchema, err := loader.LoadService(dbDir, loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load tickets-db: %v", err)
	}
	apiSchema, err := loader.LoadService(apiDir, loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load tickets-api: %v", err)
	}
	deps := map[string]*ir.Schema{"tickets-db": dbSchema}
	endpoints, err := apigen.Generate(apiSchema, apigen.Options{
		Provider:       sessionauth.Provider{},
		SchemaName:     "tickets-api",
		Dependencies:   deps,
		Clock:          fixedClock,
		ToolInvocation: reg.ToolInvocationPolicy(),
	})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}
	return apiFixture{
		name:      "tickets-api",
		schema:    apiSchema,
		deps:      deps,
		authDB:    dbSchema,
		endpoints: endpoints,
		registry:  reg,
		depsInfo: DepsInfo{
			Database:             "tickets-db",
			Dialect:              "postgres",
			ORM:                  "TicketsDbOrm",
			DatabaseTypesPackage: "@schemas/tickets-db-types",
		},
	}
}

// TestTenancyPostgresNumberingTimersAndFiles creates a ticket whose table
// composes Numbering and Timers in two tenants (#1079), under a superuser
// connection and a NOSUPERUSER NOBYPASSRLS role: each create answers 200,
// each tenant counts from 1, and each deadline row is its ticket's tenant's.
// It then runs the file processor's pass once with no tenant active, as a
// job does (#1080): one pending file of each tenant is processed, and each
// result is recorded in its own tenant.
func TestTenancyPostgresNumberingTimersAndFiles(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping live Postgres tenancy tickets E2E test in -short mode")
	}
	adminDSN := os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL")
	if adminDSN == "" {
		adminDSN = os.Getenv("SUPERSCHEMATIC_POSTGRES_TEST_DATABASE_URL")
	}
	if adminDSN == "" {
		t.Skip("set SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL or SUPERSCHEMATIC_POSTGRES_TEST_DATABASE_URL to run live Postgres multi-tenancy E2E tests")
	}

	fx := loadTenancyTicketsPostgresFixture(t)
	ddlOut, err := sqlgen.Generate(fx.authDB, sqlgen.Options{SchemaName: "tickets-db"})
	if err != nil {
		t.Fatalf("sqlgen.Generate: %v", err)
	}
	sqlDir := t.TempDir()
	if err := sqlgen.WriteDDL(ddlOut, sqlDir); err != nil {
		t.Fatalf("sqlgen.WriteDDL: %v", err)
	}
	rawCreateSQL, err := os.ReadFile(filepath.Join(sqlDir, "create.sql"))
	if err != nil {
		t.Fatalf("read create.sql: %v", err)
	}
	// The behaviors' tables key on the tenant first, as the guide says.
	for _, want := range []string{
		`PRIMARY KEY ("tenant_id", scope)`,
		`ON ticket_timers_deadlines USING BTREE ("tenant_id", ticket_id, "name")`,
		`ALTER TABLE "ticket_attachments" FORCE ROW LEVEL SECURITY;`,
	} {
		if !strings.Contains(string(rawCreateSQL), want) {
			t.Fatalf("generated create.sql missing %q:\n%s", want, rawCreateSQL)
		}
	}

	tree := materializeAPI(t, fx)
	tree.typeCheck(t)
	createSQLPath := filepath.Join(tree.apiDir, "create.sql")
	if err := os.WriteFile(createSQLPath, pgtest.CreateSQL(rawCreateSQL), 0o644); err != nil {
		t.Fatalf("write create.sql: %v", err)
	}

	suffix := randomHexSuffix(t)
	pgSchema := "tenancy_tickets_ts_" + suffix
	pgRole := "tenancy_tickets_ts_app_" + suffix
	const pgPass = "testpass"
	roleDSN := withPostgresRoleCredentials(t, adminDSN, pgRole, pgPass)

	testScript := `import { afterAll, beforeAll, describe, expect, test } from 'bun:test';
import { readFileSync } from 'node:fs';
import { Hono } from 'hono';
import pg from 'pg';
import { NoTenantError, ObjectNotFoundError, createTestTenantContext, withTenant } from '@superschematic/http-runtime';
import { postgresIdentityStore } from '@superschematic/http-runtime/identity';
import { processFiles, uuidToDb } from '@superschematic/http-runtime/postgres';
import { defineProvider, providersFrom } from '@superschematic/http-runtime/providers';
import { identityDescriptor } from '@schemas/tickets-db-types/identity';
import { createOrm } from '@schemas/tickets-db-types/orm';
import { buildRouter, identityService } from './router';

const adminDsn = process.env.PG_ADMIN_DSN!;
const roleDsn = process.env.PG_ROLE_DSN!;
const pgSchema = process.env.PG_SCHEMA!;
const pgRole = process.env.PG_ROLE!;
const pgPass = process.env.PG_PASS!;
const createSql = readFileSync(process.env.CREATE_SQL_PATH!, 'utf8');

let admin: pg.Client;

beforeAll(async () => {
  admin = new pg.Client({ connectionString: adminDsn });
  await admin.connect();
  await admin.query('CREATE SCHEMA ' + pgSchema);
  await admin.query('SET search_path TO ' + pgSchema + ', public');
  await admin.query(createSql);
  await admin.query(
    "CREATE ROLE " + pgRole + " LOGIN PASSWORD '" + pgPass + "' NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE",
  );
  await admin.query('GRANT USAGE ON SCHEMA ' + pgSchema + ' TO ' + pgRole);
  await admin.query('GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA ' + pgSchema + ' TO ' + pgRole);
  await admin.query('GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA ' + pgSchema + ' TO ' + pgRole);
  await admin.query('GRANT EXECUTE ON ALL FUNCTIONS IN SCHEMA ' + pgSchema + ' TO ' + pgRole);
  await admin.query('ALTER ROLE ' + pgRole + ' SET search_path TO ' + pgSchema + ', public');
});

afterAll(async () => {
  try {
    await admin.query('SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE usename = $1', [pgRole]);
    await admin.query('DROP SCHEMA IF EXISTS ' + pgSchema + ' CASCADE');
    await admin.query('DROP OWNED BY ' + pgRole);
    await admin.query('DROP ROLE IF EXISTS ' + pgRole);
  } finally {
    await admin.end();
  }
});

/** A bucket in memory. */
function memoryBucket(objects: Map<string, Uint8Array>) {
  const objectOf = (name: string) => ({ name, size: objects.get(name)!.byteLength });
  return {
    name: 'mem',
    async put(name: string, body: Uint8Array | string) {
      objects.set(name, typeof body === 'string' ? new TextEncoder().encode(body) : body);
      return { ...objectOf(name), created: true };
    },
    async head(name: string) {
      return objects.has(name) ? objectOf(name) : undefined;
    },
    async get(name: string) {
      if (!objects.has(name)) throw new ObjectNotFoundError('mem', name);
      return { object: objectOf(name), body: new Response(objects.get(name)!).body! };
    },
    async delete(name: string) {
      objects.delete(name);
    },
    async list() {
      return { objects: [] };
    },
    async signedUrl(name: string) {
      return 'https://mem.example/' + name;
    },
  };
}

const textFiles = defineProvider({
  name: 'upper',
  implements: 'files',
  config: {},
  create() {
    return {
      mediaTypes: ['text/*'],
      async extractText(file: { bytes: Uint8Array }) {
        return { text: new TextDecoder().decode(file.bytes).toUpperCase() };
      },
      async preview() {
        return undefined;
      },
    };
  },
});

async function runScenario(label: string, dsn: string, tenantA: string, tenantB: string) {
  const hostA = 'alpha-' + label + '.tickets.test';
  const hostB = 'beta-' + label + '.tickets.test';
  await admin.query('INSERT INTO workspace (id, hostname, name) VALUES ($1::uuid, $2, $3)', [tenantA, hostA, 'Tenant A']);
  await admin.query('INSERT INTO workspace (id, hostname, name) VALUES ($1::uuid, $2, $3)', [tenantB, hostB, 'Tenant B']);
  const ctxA = createTestTenantContext(tenantA, hostA);
  const ctxB = createTestTenantContext(tenantB, hostB);

  const pool = new pg.Pool({ connectionString: dsn, options: '-c search_path=' + pgSchema + ',public', max: 4 });
  try {
    const roleInfo = await pool.query('SELECT rolsuper, rolbypassrls FROM pg_roles WHERE rolname = current_user');
    if (label === 'nobypassrls') {
      expect(roleInfo.rows[0].rolsuper).toBe(false);
      expect(roleInfo.rows[0].rolbypassrls).toBe(false);
    } else {
      expect(roleInfo.rows[0].rolsuper || roleInfo.rows[0].rolbypassrls).toBe(true);
    }

    const identityStore = postgresIdentityStore(pool, identityDescriptor);
    const identity = identityService({
      store: identityStore,
      config: { password: { argon2: { memoryKiB: 64, iterations: 1, parallelism: 1 } } },
    });
    const orm = createOrm(pool);
    const app = new Hono();
    app.route('/', buildRouter({}, { identity, orm }));

    const email = 'agent-' + label + '@tickets.test';
    const role = await identityStore.createRole('agent_' + label, ['tickets.write']);
    const reg = await identity.register({ login: email, name: 'Agent', password: 'a very strong agent password', session: 'bearer' });
    if (reg.pending) throw new Error('expected registration not pending');
    const userId = reg.user.id;
    await orm.workspaceMember.createOne({ tenantId: tenantA, userId, createdAt: new Date() });
    await orm.workspaceMember.createOne({ tenantId: tenantB, userId, createdAt: new Date() });
    await withTenant(ctxA, () => identityStore.grantRole(userId, role.id, new Date()));
    await withTenant(ctxB, () => identityStore.grantRole(userId, role.id, new Date()));
    const loginRes = await app.request('http://' + hostA + '/api/auth/login', {
      method: 'POST',
      headers: { 'content-type': 'application/json' },
      body: JSON.stringify({ login: email, password: 'a very strong agent password', session: 'bearer' }),
    });
    expect(loginRes.status).toBe(200);
    const token: string = (await loginRes.json()).data.token;

    const call = async (host: string, path: string, body: unknown) => {
      const res = await app.request('http://' + host + '/api' + path, {
        method: 'POST',
        headers: { authorization: 'Bearer ' + token, 'content-type': 'application/json' },
        body: JSON.stringify(body),
      });
      const text = await res.text();
      return { status: res.status, body: text ? JSON.parse(text) : null };
    };

    // #1079: a create on a table with Numbering and Timers, in each tenant.
    const deskA = await call(hostA, '/desks', { name: 'Support A' });
    expect(deskA.status).toBe(200);
    const deskB = await call(hostB, '/desks', { name: 'Support B' });
    expect(deskB.status).toBe(200);
    const created: { tenant: string; id: string }[] = [];
    for (const [host, tenant, desk, title] of [
      [hostA, tenantA, deskA.body.data.id, 'A first'],
      [hostA, tenantA, deskA.body.data.id, 'A second'],
      [hostB, tenantB, deskB.body.data.id, 'B first'],
    ] as const) {
      const ticket = await call(host, '/desks/' + desk + '/tickets', { title });
      expect(ticket.status, JSON.stringify(ticket.body)).toBe(200);
      expect(ticket.body.data.status).toBe('open');
      created.push({ tenant, id: ticket.body.data.id });
    }

    const numbered = await admin.query(
      'SELECT tenant_id::text AS tenant, title, number, reference FROM ticket WHERE tenant_id = ANY($1::uuid[]) ORDER BY title',
      [[tenantA, tenantB]],
    );
    expect(numbered.rows).toEqual([
      { tenant: tenantA, title: 'A first', number: '1', reference: 'T-1' },
      { tenant: tenantA, title: 'A second', number: '2', reference: 'T-2' },
      // Each tenant counts from 1, across the table as within a desk.
      { tenant: tenantB, title: 'B first', number: '1', reference: 'T-1' },
    ]);
    const counts = await admin.query(
      'SELECT tenant_id::text AS tenant, last FROM ticket_reference_counts WHERE tenant_id = ANY($1::uuid[]) ORDER BY last DESC',
      [[tenantA, tenantB]],
    );
    expect(counts.rows.map(r => [r.tenant, Number(r.last)])).toEqual([
      [tenantA, 2],
      [tenantB, 1],
    ]);
    const deadlines = await admin.query(
      'SELECT d.tenant_id::text AS tenant, t.tenant_id::text AS ticket_tenant, d.name, d.due_at IS NOT NULL AS due FROM ticket_timers_deadlines d JOIN ticket t ON t.id = d.ticket_id WHERE d.tenant_id = ANY($1::uuid[])',
      [[tenantA, tenantB]],
    );
    expect(deadlines.rows).toHaveLength(3);
    for (const row of deadlines.rows) {
      expect(row).toMatchObject({ name: 'expire', due: true });
      expect(row.tenant).toBe(row.ticket_tenant);
    }

    // #1080: one pending file in each tenant, and one pass with no tenant.
    const objects = new Map<string, Uint8Array>();
    const files: { tenant: string; key: string; text: string }[] = [];
    for (const [i, { tenant, id }] of [created[0]!, created[2]!].entries()) {
      const key = 'attachments/' + label + '-' + i;
      const text = 'file of ' + (tenant === tenantA ? 'alpha' : 'beta');
      objects.set(key, new TextEncoder().encode(text));
      await admin.query(
        "INSERT INTO ticket_attachments (tenant_id, ticket_id, name, media_type, size, content_hash, object_key, state, extraction) VALUES ($1::uuid, $2::uuid, 'notes.txt', 'text/plain', $3, $4, $5, 'ready', 'pending')",
        [tenant, uuidToDb(id), text.length, String(i).repeat(64), key],
      );
      files.push({ tenant, key, text: text.toUpperCase() });
    }
    // With no tenant and no bypass, the attachments still refuse to read.
    await expect(orm.attachments.pending('extraction')).rejects.toThrow(NoTenantError);

    const providers = providersFrom({ slots: { FILES: 'files' }, config: { FILES: 'upper' }, definitions: [textFiles] });
    const run = await processFiles({ orm, providers, bucket: memoryBucket(objects) as never });
    expect(run).toEqual({ extracted: 2, previewed: 0, failed: 0 });
    const processed = await admin.query(
      'SELECT tenant_id::text AS tenant, object_key, extraction, extracted_text FROM ticket_attachments WHERE tenant_id = ANY($1::uuid[]) ORDER BY object_key',
      [[tenantA, tenantB]],
    );
    expect(processed.rows).toEqual(files.map(f => ({ tenant: f.tenant, object_key: f.key, extraction: 'done', extracted_text: f.text })));
    // Nothing is left pending in either tenant.
    expect(await withTenant(ctxA, () => orm.attachments.pending('extraction'))).toEqual([]);
    expect(await withTenant(ctxB, () => orm.attachments.pending('extraction'))).toEqual([]);
  } finally {
    await pool.end();
  }
}

describe('tenancy with Numbering, Timers and the file processor on Postgres', () => {
  test('superuser role (RLS bypassed)', async () => {
    await runScenario('superuser', adminDsn, '11111111-1111-4111-8111-111111111111', '22222222-2222-4222-8222-222222222222');
  });

  test('NOSUPERUSER NOBYPASSRLS role (RLS enforced)', async () => {
    await runScenario('nobypassrls', roleDsn, '33333333-3333-4333-8333-333333333333', '44444444-4444-4444-8444-444444444444');
  });
});
`
	testFile := filepath.Join(tree.apiDir, "tenancy_tickets_postgres.test.ts")
	if err := os.WriteFile(testFile, []byte(testScript), 0o644); err != nil {
		t.Fatalf("write test file: %v", err)
	}
	run := exec.Command(tree.bun, "test", testFile, "--timeout=120000")
	run.Dir = tree.apiDir
	run.Env = append(os.Environ(),
		"PG_ADMIN_DSN="+adminDSN,
		"PG_ROLE_DSN="+roleDSN,
		"PG_SCHEMA="+pgSchema,
		"PG_ROLE="+pgRole,
		"PG_PASS="+pgPass,
		"CREATE_SQL_PATH="+createSQLPath,
	)
	out, err := run.CombinedOutput()
	if err != nil {
		t.Fatalf("tenancy_tickets_postgres.test.ts failed: %v\n%s", err, out)
	}
	if testing.Verbose() {
		t.Logf("tenancy_tickets_postgres.test.ts:\n%s", out)
	}
}
