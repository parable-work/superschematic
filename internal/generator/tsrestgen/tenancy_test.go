package tsrestgen

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/sqlmigrate"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
)

func loadTenancyAPIFixture(t *testing.T, allowTenantGlobalDB bool) apiFixture {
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
    "sql": { "dialects": ["postgres", "sqlite"] },
    "types": { "typescript": { "enabled": true } }
  }
}`)
	write(filepath.Join(dbDir, "src", "models.schema.json"), `{
  "name": "app-db",
  "kind": "DB",
  "scalars": {
    "Identity.UUID": { "name": "Identity.UUID", "languagePrimitive": "string" },
    "Contact.Email": { "name": "Contact.Email", "languagePrimitive": "string" }
  },
  "types": {
    "Workspace": {
      "name": "Workspace",
      "role": "DBTable",
      "tenant": { "hostField": "domain" },
      "fields": [
        { "name": "id", "typeRef": { "name": "Identity.UUID" }, "required": true, "key": true },
        { "name": "domain", "typeRef": { "name": "string" }, "required": true, "unique": true },
        { "name": "name", "typeRef": { "name": "string" }, "required": true }
      ]
    },
    "WorkspaceMember": {
      "name": "WorkspaceMember",
      "role": "DBTable",
      "tenantMembers": {}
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
      "fields": [
        { "name": "id", "typeRef": { "name": "Identity.UUID" }, "required": true, "key": true },
        { "name": "name", "typeRef": { "name": "string" }, "required": true, "unique": true },
        { "name": "permissions", "typeRef": { "name": "string", "isArray": true }, "required": true }
      ]
    },
    "GlobalBanner": {
      "name": "GlobalBanner",
      "role": "DBTable",
      "tenantGlobal": true,
      "fields": [
        { "name": "id", "typeRef": { "name": "Identity.UUID" }, "required": true, "key": true },
        { "name": "message", "typeRef": { "name": "string" }, "required": true }
      ]
    },
    "Project": {
      "name": "Project",
      "role": "DBTable",
      "fields": [
        { "name": "id", "typeRef": { "name": "Identity.UUID" }, "required": true, "key": true },
        { "name": "slug", "typeRef": { "name": "string" }, "required": true, "unique": true },
        { "name": "title", "typeRef": { "name": "string" }, "required": true }
      ]
    }
  }
}`)

	allowGlobalJSON := "false"
	if allowTenantGlobalDB {
		allowGlobalJSON = "true"
	}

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
    { "package": "@schemas/app-db", "types": ["Project"] }
  ],
  "scalars": {
    "Identity.UUID": { "name": "Identity.UUID", "languagePrimitive": "string" }
  },
  "types": {
    "StatusView": {
      "name": "StatusView",
      "role": "APIView",
      "fields": [
        { "name": "ok", "typeRef": { "name": "boolean" }, "required": true },
        { "name": "banner", "typeRef": { "name": "string" }, "required": false }
      ]
    },
    "ProjectView": {
      "name": "ProjectView",
      "role": "APIView",
      "source": { "target": "app-db.Project" },
      "fields": [
        { "name": "id", "typeRef": { "name": "Identity.UUID" }, "required": true },
        { "name": "slug", "typeRef": { "name": "string" }, "required": true },
        { "name": "title", "typeRef": { "name": "string" }, "required": true }
      ]
    },
    "CreateProjectInput": {
      "name": "CreateProjectInput",
      "role": "APIInput",
      "source": { "target": "app-db.Project" },
      "fields": [
        { "name": "slug", "typeRef": { "name": "string" }, "required": true },
        { "name": "title", "typeRef": { "name": "string" }, "required": true }
      ]
    }
  },
  "operationSets": [
    {
      "name": "PublicInfo",
      "operations": [
        {
          "name": "getStatus",
          "httpMethod": "GET",
          "restPath": "/public/status",
          "public": true,
          "publicAllowTenantGlobalDb": `+allowGlobalJSON+`,
          "typeRef": { "name": "StatusView" },
          "required": true
        }
      ]
    },
    {
      "name": "ProjectRecords",
      "operations": [
        {
          "name": "listProjects",
          "httpMethod": "GET",
          "restPath": "/projects",
          "auth": true,
          "mcp": { "handle": "list_projects", "hidden": false, "invocationPolicy": "auto" },
          "tableOperation": {},
          "page": { "defaultLimit": 20, "maxLimit": 100 },
          "typeRef": { "name": "ProjectView", "isArray": true },
          "required": true
        },
        {
          "name": "getProject",
          "httpMethod": "GET",
          "restPath": "/projects/{id}",
          "auth": true,
          "tableOperation": {},
          "arguments": [
            { "name": "id", "typeRef": { "name": "Identity.UUID" }, "required": true }
          ],
          "typeRef": { "name": "ProjectView" },
          "required": true
        },
        {
          "name": "createProject",
          "httpMethod": "POST",
          "restPath": "/projects",
          "auth": true,
          "tableOperation": {},
          "arguments": [
            { "name": "input", "typeRef": { "name": "CreateProjectInput" }, "required": true }
          ],
          "typeRef": { "name": "ProjectView" },
          "required": true
        }
      ]
    },
    {
      "name": "Diagnostics",
      "operations": [
        {
          "name": "failWithRawDbError",
          "httpMethod": "POST",
          "restPath": "/diagnostics/fail",
          "auth": true,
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
	endpoints, err := apigen.Generate(apiSchema, apigen.Options{
		Provider:       sessionauth.Provider{},
		SchemaName:     "app-api",
		Dependencies:   deps,
		Clock:          fixedClock,
		ToolInvocation: reg.ToolInvocationPolicy(),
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
		sqlite:    true,
		depsInfo: DepsInfo{
			Database:             "app-db",
			Dialect:              SQLiteDialect,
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

func TestTenancyAPIGeneration(t *testing.T) {
	t.Run("without allowTenantGlobalDb", func(t *testing.T) {
		fx := loadTenancyAPIFixture(t, false)
		output, err := Generate(fx.schema, fx.endpoints, Options{
			SchemaName:   fx.name,
			Dependencies: fx.deps,
			AuthDB:       fx.authDB,
			MCP:          fx.mcp,
			Clock:        fixedClock,
		})
		if err != nil {
			t.Fatalf("Generate: %v", err)
		}
		if err := output.SetDeps(fx.depsInfo); err != nil {
			t.Fatalf("SetDeps: %v", err)
		}
		if !output.HasTenancy || output.TenancyMode != ir.TenancyResolveHost || !output.FailClosedOnUnknownHost {
			t.Fatalf("tenancy metadata = {HasTenancy:%v Mode:%q FailClosed:%v}", output.HasTenancy, output.TenancyMode, output.FailClosedOnUnknownHost)
		}
		if output.PublicDepsGlobalORM() {
			t.Fatal("PublicDepsGlobalORM should be false when no @publicRoute sets allowTenantGlobalDb")
		}

		dir := t.TempDir()
		if err := WriteAPI(output, dir); err != nil {
			t.Fatalf("WriteAPI: %v", err)
		}
		depsBytes, err := os.ReadFile(filepath.Join(dir, "deps.ts"))
		if err != nil {
			t.Fatal(err)
		}
		depsTS := string(depsBytes)
		pubStart := strings.Index(depsTS, "export interface PublicDeps {")
		if pubStart < 0 {
			t.Fatalf("deps.ts missing PublicDeps:\n%s", depsTS)
		}
		pubEnd := strings.Index(depsTS[pubStart:], "\n}\n")
		pubBlock := depsTS[pubStart : pubStart+pubEnd]
		for _, forbidden := range []string{"readonly db:", "readonly orm:", "readonly globalOrm:", "readonly uploads:", "readonly cache:"} {
			if strings.Contains(pubBlock, forbidden) {
				t.Errorf("PublicDeps must omit %q:\n%s", forbidden, pubBlock)
			}
		}
		for _, want := range []string{
			"export type PublicInfoImplementationConstructor = (deps: PublicDeps) => PublicInfoImplementation | Promise<PublicInfoImplementation>;",
			"export type DiagnosticsImplementationConstructor = (deps: Deps) => DiagnosticsImplementation | Promise<DiagnosticsImplementation>;",
			"export function publicDepsOf(deps: Deps): PublicDeps",
			"export function memoryStoreFor(store: MemoryStore, tenant?: TenantContext): MemoryStore",
			"export function bucketFor(bucket: Bucket, tenant?: TenantContext): Bucket",
			"export function memoryStoresFor(",
			"export function bucketsFor(",
			"export function tenantDepsOf(deps: Deps, tenant?: TenantContext): Deps",
		} {
			if !strings.Contains(depsTS, want) {
				t.Errorf("deps.ts missing %q", want)
			}
		}

		routerBytes, err := os.ReadFile(filepath.Join(dir, "router.ts"))
		if err != nil {
			t.Fatal(err)
		}
		routerTS := string(routerBytes)
		tenantUseIdx := strings.Index(routerTS, "router.use('*', async (c, next) => {")
		openAPIIdx := strings.Index(routerTS, "mountOpenAPI(")
		corsIdx := strings.Index(routerTS, "identityCorsRoutes(")
		mountOpIdx := strings.Index(routerTS, "mountOperation(")
		mcpIdx := strings.Index(routerTS, "mountMcp(")
		if tenantUseIdx < 0 {
			t.Fatalf("router.ts missing tenantMiddleware mount:\n%s", routerTS)
		}
		if !(tenantUseIdx < openAPIIdx && tenantUseIdx < corsIdx && tenantUseIdx < mountOpIdx && tenantUseIdx < mcpIdx) {
			t.Errorf("tenantMiddleware must mount BEFORE OpenAPI, CORS, route operations, and MCP (indices: tenant=%d openapi=%d cors=%d op=%d mcp=%d)",
				tenantUseIdx, openAPIIdx, corsIdx, mountOpIdx, mcpIdx)
		}
		for _, want := range []string{
			"tenancy?: Partial<TenantMiddlewareOptions>;",
			"router.onError(errorHandler(undefined, { logger: options.logger }));",
			"mode: 'host',",
			"failClosedOnUnknownHost: true,",
			"runtime.identity.store.resolveTenantByHost",
			"const active = currentTenant();",
			"return withTenant(active, () => next());",
		} {
			if !strings.Contains(routerTS, want) {
				t.Errorf("router.ts missing %q", want)
			}
		}

		// Verify implementation scaffold and per-route scaffolds type PublicInfo with PublicDeps.
		implDir := filepath.Join(t.TempDir(), "impl")
		if _, err := WriteImplementationScaffold(output, implDir); err != nil {
			t.Fatalf("WriteImplementationScaffold: %v", err)
		}
		implBytes, err := os.ReadFile(filepath.Join(implDir, ImplementationFile))
		if err != nil {
			t.Fatal(err)
		}
		implTS := string(implBytes)
		for _, want := range []string{
			"publicInfo: publicInfoImplementation(publicDepsOf(deps)),",
			"function publicInfoImplementation(deps: PublicDeps): PublicInfoImplementation",
			"function diagnosticsImplementation(deps: Deps): DiagnosticsImplementation",
		} {
			if !strings.Contains(implTS, want) {
				t.Errorf("implementation scaffold missing %q:\n%s", want, implTS)
			}
		}

		scaffoldsDir := filepath.Join(t.TempDir(), "scaffolds")
		if _, err := WriteScaffolds(output, scaffoldsDir); err != nil {
			t.Fatalf("WriteScaffolds: %v", err)
		}
		pubNsBytes, err := os.ReadFile(filepath.Join(scaffoldsDir, "public-info", "implementation.ts"))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(pubNsBytes), "export function createPublicInfoImplementation(deps: PublicDeps): PublicInfoImplementation") {
			t.Errorf("public-info scaffold namespace should take PublicDeps:\n%s", pubNsBytes)
		}
		pubEpBytes, err := os.ReadFile(filepath.Join(scaffoldsDir, "public-info", "get-status.ts"))
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(string(pubEpBytes), "_deps: PublicDeps,") {
			t.Errorf("public-info/get-status.ts should take PublicDeps:\n%s", pubEpBytes)
		}
	})

	t.Run("with allowTenantGlobalDb", func(t *testing.T) {
		fx := loadTenancyAPIFixture(t, true)
		output, err := Generate(fx.schema, fx.endpoints, Options{
			SchemaName:   fx.name,
			Dependencies: fx.deps,
			AuthDB:       fx.authDB,
			MCP:          fx.mcp,
			Clock:        fixedClock,
		})
		if err != nil {
			t.Fatalf("Generate: %v", err)
		}
		if err := output.SetDeps(fx.depsInfo); err != nil {
			t.Fatalf("SetDeps: %v", err)
		}
		if !output.PublicDepsGlobalORM() {
			t.Fatal("PublicDepsGlobalORM should be true when @publicRoute sets allowTenantGlobalDb: true")
		}
		dir := t.TempDir()
		if err := WriteAPI(output, dir); err != nil {
			t.Fatalf("WriteAPI: %v", err)
		}
		depsBytes, err := os.ReadFile(filepath.Join(dir, "deps.ts"))
		if err != nil {
			t.Fatal(err)
		}
		depsTS := string(depsBytes)
		pubStart := strings.Index(depsTS, "export interface PublicDeps {")
		pubEnd := strings.Index(depsTS[pubStart:], "\n}\n")
		pubBlock := depsTS[pubStart : pubStart+pubEnd]
		if !strings.Contains(pubBlock, "readonly globalOrm: Pick<AppDbOrm,") || !strings.Contains(pubBlock, "'globalBanner'") {
			t.Errorf("PublicDeps should expose globalOrm with globalBanner:\n%s", pubBlock)
		}
		if strings.Contains(pubBlock, "'project'") || strings.Contains(pubBlock, "readonly orm:") || strings.Contains(pubBlock, "readonly db:") {
			t.Errorf("PublicDeps must never expose @tenantScoped project or raw orm/db:\n%s", pubBlock)
		}
	})
}

func TestTenancyBehaviorWorkersGeneration(t *testing.T) {
	n := naming.Default()
	for _, tc := range []struct {
		name       string
		dialect    string
		wantImport string
	}{
		{
			name:       "postgres",
			dialect:    "postgres",
			wantImport: "import { postgresQueue, restoreWorkerTenantContext, withTenant, type CoreCaller } from '@superschematic/http-runtime/postgres';",
		},
		{
			name:       "sqlite",
			dialect:    "sqlite",
			wantImport: "import { claimsOver, restoreWorkerTenantContext, withTenant, type CoreCaller, type SqlDatabase } from '@superschematic/http-runtime/d1';",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			output := &APIOutput{
				SchemaName:         "tickets-api",
				PackageName:        n.NpmAPIPackage("tickets-api"),
				TypesPackage:       n.NpmTypesPackage("tickets-api"),
				RuntimePackage:     n.HTTPRuntimeNpmPackage,
				HasTenancy:         true,
				DatabaseHasTenancy: true,
				TenancyMode:        ir.TenancyResolveHost,
				Workers: []WorkerInfo{{
					Name:        "TicketTimers",
					Queue:       "TicketDeadline",
					Concurrency: 2,
					Behavior: &apigen.BehaviorWorkerInfo{
						Table:         "Ticket",
						Queues:        []string{"TicketDeadline", "TicketChange", "TicketEvent"},
						DeadlineQueue: "TicketDeadline",
						ChangeQueue:   "TicketChange",
						EventQueue:    "TicketEvent",
						Subject:       "tickets-api/TicketTimers",
						Events: []ir.BehaviorWorkerEvent{
							{Use: "timers", Member: "timers", Behavior: "Timers", Kind: "breached", Method: "ticketTimersBreached", Event: "TicketBreachedEvent", Payload: "TicketBreachedPayload"},
						},
					},
				}},
			}
			if err := output.SetDeps(DepsInfo{
				Database:             "tickets-db",
				Dialect:              tc.dialect,
				ORM:                  "TicketsDbOrm",
				DatabaseTypesPackage: n.NpmTypesPackage("tickets-db"),
			}); err != nil {
				t.Fatalf("SetDeps: %v", err)
			}
			dir := t.TempDir()
			if err := WriteAPI(output, dir); err != nil {
				t.Fatalf("WriteAPI: %v", err)
			}
			bwBytes, err := os.ReadFile(filepath.Join(dir, BehaviorWorkersFile))
			if err != nil {
				t.Fatal(err)
			}
			bw := string(bwBytes)
			for _, want := range []string{
				tc.wantImport,
				"...(claim.tenantId !== undefined ? { tenantId: claim.tenantId } : {}),",
				"const tenant = claim.tenantId !== undefined && claim.tenantId !== '' ? restoreWorkerTenantContext(claim.tenantId) : undefined;",
				"const scopedOrm = tenant ? orm.inTenant(tenant) : orm;",
				"const scopedOrm = (tenant ? orm.inTenant(tenant) : orm).withBehaviorCaller(ticketTimersCaller);",
				"withTenant(tenant, () => scopedOrm.transaction(tx => tx.ticket.runDeadline(",
				"withTenant(tenant, () => scopedOrm.transaction(tx => tx.ticket.runChange(",
				"withTenant(tenant, () => scopedOrm.transaction(tx => tx.ticket.runEvent(",
			} {
				if !strings.Contains(bw, want) {
					t.Errorf("behavior-workers.ts missing %q:\n%s", want, bw)
				}
			}
		})
	}
}

func TestTenancyPublicDepsCompileFenceAndHonoRuntime(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping Bun TypeScript compile & Hono runtime test in -short mode")
	}
	fx := loadTenancyAPIFixture(t, true)
	model, err := sqlmigrate.BuildModel(fx.authDB, sqlgen.Options{SchemaName: "app-db"}, sqlmigrate.SQLite)
	if err != nil {
		t.Fatalf("sqlmigrate.BuildModel: %v", err)
	}
	sqliteDDL, err := sqlmigrate.CreateSQL(model)
	if err != nil {
		t.Fatalf("sqlmigrate.CreateSQL: %v", err)
	}

	tree := materializeAPI(t, fx)
	if err := os.WriteFile(filepath.Join(tree.apiDir, "create.sqlite.sql"), []byte(sqliteDDL), 0o644); err != nil {
		t.Fatal(err)
	}

	// Stage a compile-time fence check that tsc --noEmit validates via @ts-expect-error.
	fenceTS := `import type { PublicDeps, PublicInfoImplementationConstructor } from './deps';

export const verifyPublicDepsFence: PublicInfoImplementationConstructor = (deps: PublicDeps) => {
  // @ts-expect-error PublicDeps must omit orm so @publicRoute handlers cannot reach @tenantScoped tables
  void deps.orm;
  // @ts-expect-error PublicDeps must omit raw db handle
  void deps.db;
  // @ts-expect-error PublicDeps.globalOrm must NEVER include @tenantScoped table repositories
  void deps.globalOrm.project;
  // @tenantGlobal repository IS allowed when allowTenantGlobalDb is true
  void deps.globalOrm.globalBanner;
  return {
    async getStatus() {
      const banners = await deps.globalOrm.globalBanner.findMany({});
      return { ok: true, banner: banners.rows[0]?.message };
    },
  };
};
`
	if err := os.WriteFile(filepath.Join(tree.apiDir, "public_fence_check.ts"), []byte(fenceTS), 0o644); err != nil {
		t.Fatal(err)
	}
	tree.typeCheck(t)

	runtimeTestTS := `import { Database } from 'bun:sqlite';
import { describe, expect, test } from 'bun:test';
import { readFileSync } from 'node:fs';
import { join } from 'node:path';
import { Hono } from 'hono';
import {
  InProcessMemoryStore,
  Key,
  NoTenantError,
  createLogger,
  createTestTenantContext,
  inMemoryBucket,
  withTenant,
} from '@superschematic/http-runtime';
import { bunSqlite, sqliteIdentityStore } from '@superschematic/http-runtime/identity';
import { openSqlite } from '@superschematic/http-runtime/sqlite';
import { identityDescriptor } from '@schemas/app-db-types/identity';
import { createOrm } from '@schemas/app-db-types/orm/sqlite';
import {
  bucketFor,
  bucketsFor,
  memoryStoreFor,
  memoryStoresFor,
  publicDepsOf,
  tenantDepsOf,
  type Deps,
  type DiagnosticsImplementationConstructor,
} from './deps';
import { buildRouter, identityService } from './router';
import { verifyPublicDepsFence } from './public_fence_check';

const ddl = readFileSync(join(import.meta.dir, 'create.sqlite.sql'), 'utf8');
const dbFile = join(import.meta.dir, 'tenancy-api.sqlite');

const TENANT_ALPHA_ID = '00000000-0000-4000-8000-0000000000a1';
const TENANT_BETA_ID = '00000000-0000-4000-8000-0000000000b2';

describe('generated TypeScript API multi-tenancy', () => {
  test('enforces fail-closed host middleware before auth/MCP, host isolation, helpers, and closed errors', async () => {
    const setup = new Database(dbFile, { create: true });
    setup.exec(ddl);
    setup.close();

    const rawIdentityDb = new Database(dbFile);
    const db = openSqlite(dbFile);
    try {
      const orm = createOrm(db);
      await orm.workspace.createOne({ id: TENANT_ALPHA_ID, domain: 'alpha.example.com', name: 'Alpha' });
      await orm.workspace.createOne({ id: TENANT_BETA_ID, domain: 'beta.example.com', name: 'Beta' });
      await orm.globalBanner.createOne({ id: '00000000-0000-4000-8000-000000009001', message: 'System OK' });

      const store = sqliteIdentityStore(bunSqlite(rawIdentityDb), identityDescriptor);
      const identity = identityService({ store });

      const cache = new InProcessMemoryStore('cache');
      const uploads = inMemoryBucket('uploads');
      const deps: Deps = {
        db,
        orm,
        uploads,
        cache,
        logger: createLogger({ service: 'app-api', sink: () => {} }),
      };

      // Verify publicDepsOf strips db, orm, buckets, memory stores, and @tenantScoped repos at runtime.
      const pubDeps = publicDepsOf(deps);
      expect('db' in pubDeps).toBe(false);
      expect('orm' in pubDeps).toBe(false);
      expect('uploads' in pubDeps).toBe(false);
      expect('cache' in pubDeps).toBe(false);
      expect('project' in pubDeps.globalOrm).toBe(false);
      expect('globalBanner' in pubDeps.globalOrm).toBe(true);

      let publicHandlerCalls = 0;
      const publicImpl = await verifyPublicDepsFence(pubDeps);
      const makeDiagnostics: DiagnosticsImplementationConstructor = () => ({
        async failWithRawDbError() {
          throw new Error('duplicate key value violates unique constraint "project_tenant_id_slug_key" DETAIL: Key (tenant_id, slug)=(abc, secret)');
        },
      });

      const apiRouter = buildRouter(
        {
          publicInfo: {
            async getStatus(args, ctx) {
              publicHandlerCalls++;
              return publicImpl.getStatus(args, ctx);
            },
          },
          diagnostics: await makeDiagnostics(deps),
        },
        {
          identity,
          orm,
          // Bypass end-user session auth for authenticated test calls via wrapAuthenticate so
          // we can verify tenantMiddleware runs BEFORE authentication AND test Host A vs Host B isolation.
          wrapAuthenticate: () => async req => {
            if (req.headers.get('x-test-user') === 'alice') {
              return { subject: '00000000-0000-4000-8000-000000000111', permissions: [] };
            }
            return null;
          },
        }
      );

      // Mount /healthz and /readyz on the same router to confirm tenantMiddleware skips only those paths.
      apiRouter.get('/healthz', c => c.json({ ok: true }));
      apiRouter.get('/readyz', c => c.json({ ok: true }));

      const app = new Hono();
      app.route('/', apiRouter);

      // 1. /healthz and /readyz skip tenant resolution even for unknown hosts.
      const healthRes = await app.request('http://unknown.example.com/healthz');
      expect(healthRes.status).toBe(200);
      const readyRes = await app.request('http://unknown.example.com/readyz');
      expect(readyRes.status).toBe(200);

      // 2. Unknown host fails closed with uniform RFC 9457 404 BEFORE auth, MCP, and route dispatch.
      const unknownPublic = await app.request('http://unknown.example.com/api/public/status');
      expect(unknownPublic.status).toBe(404);
      expect(publicHandlerCalls).toBe(0);
      const unknownPublicBody = (await unknownPublic.json()) as Record<string, unknown>;
      expect(unknownPublicBody.code).toBe('not_found');

      // Unknown host on auth-required route with NO credentials must still be 404 (not 401!).
      const unknownAuth = await app.request('http://unknown.example.com/api/projects');
      expect(unknownAuth.status).toBe(404);
      const unknownAuthBody = (await unknownAuth.json()) as Record<string, unknown>;
      expect(unknownAuthBody.code).toBe('not_found');
      expect(unknownAuthBody.title).toBe(unknownPublicBody.title);
      expect(unknownAuthBody.detail).toBe(unknownPublicBody.detail);

      // Unknown host on MCP must also fail closed with 404 BEFORE MCP auth/parsing.
      const unknownMcp = await app.request('http://unknown.example.com/api/mcp', {
        method: 'POST',
        headers: { 'content-type': 'application/json' },
        body: JSON.stringify({ jsonrpc: '2.0', id: 1, method: 'tools/list' }),
      });
      expect(unknownMcp.status).toBe(404);

      // 3. Known host reaches @publicRoute with @tenantGlobal access.
      const okPublic = await app.request('http://alpha.example.com/api/public/status');
      expect(okPublic.status).toBe(200);
      expect(publicHandlerCalls).toBe(1);
      const okPublicBody = (await okPublic.json()) as { data: { ok: boolean; banner: string } };
      expect(okPublicBody.data).toEqual({ ok: true, banner: 'System OK' });

      // 4. Known host still enforces auth (401 without credentials).
      const unauthAlpha = await app.request('http://alpha.example.com/api/projects');
      expect(unauthAlpha.status).toBe(401);

      // 5. Host A vs Host B full CRUD isolation via @tableOperation + identical @unique slugs.
      const createAlpha = await app.request('http://alpha.example.com/api/projects', {
        method: 'POST',
        headers: { 'content-type': 'application/json', 'x-test-user': 'alice' },
        body: JSON.stringify({ slug: 'shared-slug', title: 'Alpha Project' }),
      });
      expect(createAlpha.status).toBe(200);
      const alphaCreated = ((await createAlpha.json()) as { data: { id: string; slug: string; title: string } }).data;
      expect(alphaCreated.title).toBe('Alpha Project');

      const createBeta = await app.request('http://beta.example.com/api/projects', {
        method: 'POST',
        headers: { 'content-type': 'application/json', 'x-test-user': 'alice' },
        body: JSON.stringify({ slug: 'shared-slug', title: 'Beta Project' }),
      });
      expect(createBeta.status).toBe(200);
      const betaCreated = ((await createBeta.json()) as { data: { id: string; slug: string; title: string } }).data;
      expect(betaCreated.title).toBe('Beta Project');

      const listAlpha = await app.request('http://alpha.example.com/api/projects', {
        headers: { 'x-test-user': 'alice' },
      });
      expect(listAlpha.status).toBe(200);
      const alphaList = ((await listAlpha.json()) as { data: { items: Array<{ title: string }> } }).data.items;
      expect(alphaList.map(p => p.title)).toEqual(['Alpha Project']);

      const listBeta = await app.request('http://beta.example.com/api/projects', {
        headers: { 'x-test-user': 'alice' },
      });
      expect(listBeta.status).toBe(200);
      const betaList = ((await listBeta.json()) as { data: { items: Array<{ title: string }> } }).data.items;
      expect(betaList.map(p => p.title)).toEqual(['Beta Project']);

      // Cross-tenant GET by ID fails closed with 404.
      const crossRead = await app.request(` + "`" + `http://beta.example.com/api/projects/${alphaCreated.id}` + "`" + `, {
        headers: { 'x-test-user': 'alice' },
      });
      expect(crossRead.status).toBe(404);

      // 6. MCP tools/call inherits active TenantContext and stays isolated per host.
      const mcpAlphaRes = await app.request('http://alpha.example.com/api/mcp', {
        method: 'POST',
        headers: {
          'content-type': 'application/json',
          accept: 'application/json, text/event-stream',
          'x-test-user': 'alice',
        },
        body: JSON.stringify({
          jsonrpc: '2.0',
          id: 1,
          method: 'tools/call',
          params: { name: 'list_projects', arguments: {} },
        }),
      });
      expect(mcpAlphaRes.status).toBe(200);
      const mcpAlphaText = await mcpAlphaRes.text();
      expect(mcpAlphaText).toContain('Alpha Project');
      expect(mcpAlphaText).not.toContain('Beta Project');

      const mcpBetaRes = await app.request('http://beta.example.com/api/mcp', {
        method: 'POST',
        headers: {
          'content-type': 'application/json',
          accept: 'application/json, text/event-stream',
          'x-test-user': 'alice',
        },
        body: JSON.stringify({
          jsonrpc: '2.0',
          id: 2,
          method: 'tools/call',
          params: { name: 'list_projects', arguments: {} },
        }),
      });
      expect(mcpBetaRes.status).toBe(200);
      const mcpBetaText = await mcpBetaRes.text();
      expect(mcpBetaText).toContain('Beta Project');
      expect(mcpBetaText).not.toContain('Alpha Project');

      // 7. Closed Error Boundary: duplicate slug 409 & raw DB error 500 leak ZERO constraint/SQL details.
      const dupRes = await app.request('http://alpha.example.com/api/projects', {
        method: 'POST',
        headers: { 'content-type': 'application/json', 'x-test-user': 'alice' },
        body: JSON.stringify({ slug: 'shared-slug', title: 'Duplicate Alpha' }),
      });
      expect(dupRes.status).toBe(409);
      const dupText = await dupRes.text();
      for (const leak of ['UNIQUE constraint', 'SQLITE_CONSTRAINT', 'tenant_id', 'project.slug']) {
        expect(dupText).not.toContain(leak);
      }

      const rawErrRes = await app.request('http://alpha.example.com/api/diagnostics/fail', {
        method: 'POST',
        headers: { 'x-test-user': 'alice' },
      });
      expect(rawErrRes.status).toBe(500);
      const rawErrText = await rawErrRes.text();
      for (const leak of ['duplicate key', 'project_tenant_id_slug_key', 'tenant_id', 'secret']) {
        expect(rawErrText).not.toContain(leak);
      }
      const rawErrJson = JSON.parse(rawErrText) as { code: string; detail: string };
      expect(rawErrJson.code).toBe('internal_error');

      // 8. Per-request tenant-scoped MemoryStore and Bucket helpers isolate without manual prefixing.
      expect(() => memoryStoreFor(cache)).toThrow(NoTenantError);
      expect(() => bucketFor(uploads)).toThrow(NoTenantError);

      const tAlpha = createTestTenantContext(TENANT_ALPHA_ID, 'alpha.example.com');
      const tBeta = createTestTenantContext(TENANT_BETA_ID, 'beta.example.com');
      const counterKey = new Key({ declaration: 'hits', name: 'item' }, 60_000);

      await withTenant(tAlpha, async () => {
        const scopedCache = memoryStoreFor(cache);
        const scopedUploads = bucketFor(uploads);
        expect(await counterKey.increment(scopedCache)).toBe(1);
        await scopedUploads.put('doc.txt', 'alpha-doc');
        const allStores = memoryStoresFor(deps);
        const allBuckets = bucketsFor(deps);
        expect(await allBuckets.uploads.head('doc.txt')).toBeDefined();
        expect(await counterKey.count(allStores.cache)).toBe(1);
      });

      await withTenant(tBeta, async () => {
        const scopedDeps = tenantDepsOf(deps);
        // Beta sees empty namespace for same key and same object path.
        expect(await counterKey.count(scopedDeps.cache)).toBe(0);
        expect(await counterKey.increment(scopedDeps.cache)).toBe(1);
        expect(await scopedDeps.uploads.head('doc.txt')).toBeUndefined();
        await scopedDeps.uploads.put('doc.txt', 'beta-doc');
        const got = await scopedDeps.uploads.get('doc.txt');
        const bytes = await new Response(got.body).text();
        expect(bytes).toBe('beta-doc');
      });

      // Alpha's object is still untouched.
      const alphaDoc = await bucketFor(uploads, tAlpha).get('doc.txt');
      expect(await new Response(alphaDoc.body).text()).toBe('alpha-doc');
    } finally {
      db.close();
      rawIdentityDb.close();
    }
  });
});
`
	testPath := filepath.Join(tree.apiDir, "tenancy_runtime.test.ts")
	if err := os.WriteFile(testPath, []byte(runtimeTestTS), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(tree.bun, "test", testPath)
	cmd.Dir = tree.apiDir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("bun test tenancy_runtime.test.ts failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), " 0 fail") {
		t.Fatalf("unexpected bun test output:\n%s", out)
	}
}
