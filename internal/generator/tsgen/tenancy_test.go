package tsgen

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/loader"
	"github.com/parable-work/superschematic/internal/sqlmigrate"
	ir "github.com/parable-work/superschematic/ir"
)

func loadTenancyDBFixture(t *testing.T) *ir.Schema {
	t.Helper()
	root := t.TempDir()
	dbDir := filepath.Join(root, "app-db")
	write := func(rel, content string) {
		path := filepath.Join(dbDir, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("schema.config.json", `{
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
	write(filepath.Join("src", "models.schema.json"), `{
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
      "user": { "login": "email" },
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
    "GlobalSetting": {
      "name": "GlobalSetting",
      "role": "DBTable",
      "tenantGlobal": true,
      "fields": [
        { "name": "id", "typeRef": { "name": "Identity.UUID" }, "required": true, "key": true },
        { "name": "settingKey", "typeRef": { "name": "string" }, "required": true, "unique": true },
        { "name": "settingValue", "typeRef": { "name": "string" }, "required": true }
      ]
    },
    "Project": {
      "name": "Project",
      "role": "DBTable",
      "rowReferences": { "tables": ["Task"] },
      "searchable": { "title": "title", "queue": "SearchReindexJob" },
      "fields": [
        { "name": "id", "typeRef": { "name": "Identity.UUID" }, "required": true, "key": true },
        { "name": "slug", "typeRef": { "name": "string" }, "required": true, "unique": true },
        { "name": "title", "typeRef": { "name": "string" }, "required": true }
      ]
    },
    "Task": {
      "name": "Task",
      "role": "DBTable",
      "fields": [
        { "name": "id", "typeRef": { "name": "Identity.UUID" }, "required": true, "key": true },
        { "name": "project", "typeRef": { "name": "Project" }, "required": true, "relation": { "type": "Project", "onDelete": "CASCADE" } },
        { "name": "title", "typeRef": { "name": "string" }, "required": true }
      ]
    },
    "SearchReindexJob": {
      "name": "SearchReindexJob",
      "role": "EmbeddedStruct",
      "queue": {}
    },
    "ProjectSyncJob": {
      "name": "ProjectSyncJob",
      "role": "EmbeddedStruct",
      "queue": {},
      "fields": [
        { "name": "projectId", "typeRef": { "name": "Identity.UUID" }, "required": true },
        { "name": "action", "typeRef": { "name": "string" }, "required": true }
      ]
    },
    "FindProjectBySlugParams": {
      "name": "FindProjectBySlugParams",
      "role": "EmbeddedStruct",
      "fields": [
        { "name": "slug", "typeRef": { "name": "string" }, "required": true }
      ]
    },
    "FindProjectBySlugRow": {
      "name": "FindProjectBySlugRow",
      "role": "EmbeddedStruct",
      "fields": [
        { "name": "id", "typeRef": { "name": "Identity.UUID" }, "required": true },
        { "name": "slug", "typeRef": { "name": "string" }, "required": true },
        { "name": "title", "typeRef": { "name": "string" }, "required": true }
      ]
    },
    "FindProjectBySlug": {
      "name": "FindProjectBySlug",
      "role": "Query",
      "query": {
        "name": "findProjectBySlug",
        "params": "FindProjectBySlugParams",
        "row": "FindProjectBySlugRow",
        "dialects": ["postgres", "sqlite"],
        "sql": "SELECT p.id, p.slug, p.title FROM project p WHERE :tenant(p) AND p.slug = :slug"
      }
    }
  }
}`)
	schema, err := loader.LoadService(dbDir)
	if err != nil {
		t.Fatalf("LoadService(app-db): %v", err)
	}
	return schema
}

func TestTenancyORMGeneration(t *testing.T) {
	schema := loadTenancyDBFixture(t)
	out, err := Generate(schema, Options{
		SchemaName: "app-db",
		SQLite:     true,
	})
	if err != nil {
		t.Fatalf("tsgen.Generate: %v", err)
	}
	dir := t.TempDir()
	if err := WriteTypes(out, dir); err != nil {
		t.Fatalf("tsgen.WriteTypes: %v", err)
	}

	readFile := func(name string) string {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		return string(data)
	}

	// Verify orm.ts
	ormTS := readFile("orm.ts")
	for _, want := range []string{
		"export { NoTenantError, TenantContext, currentTenant, withTenant } from '@superschematic/http-runtime/postgres';",
		`tenantScoped: true,`,
		`tenantColumn: "tenant_id",`,
		`tenantCondition: "\"project\".\"tenant_id\" = $%d",`,
		`tenantAnd: " AND \"tenant_id\" = $%d",`,
		`tenantSetLocal: "SELECT set_config('app.tenant_id', $1, true)",`,
		`tenantBypassLocal: "SELECT set_config('app.tenant_bypass', 'on', true)",`,
		`conflict: "(tenant_id, slug)"`,
		`{ alias: "p", table: "Project", column: "p.\"tenant_id\"" }`,
		`"tenantScoped":true,"tenantColumn":"tenant_id"`,
	} {
		if !strings.Contains(ormTS, want) {
			t.Errorf("orm.ts missing %q", want)
		}
	}

	// Verify global and tenant tables do NOT get tenantScoped: true.
	for _, tableConst := range []string{"workspaceTable", "globalSettingTable", "userTable"} {
		idx := strings.Index(ormTS, "export const "+tableConst+": TableDefinition = {")
		if idx < 0 {
			t.Fatalf("orm.ts missing %s", tableConst)
		}
		end := strings.Index(ormTS[idx:], "\n};\n")
		if end < 0 {
			t.Fatalf("orm.ts %s has no closing brace", tableConst)
		}
		block := ormTS[idx : idx+end]
		if strings.Contains(block, "tenantScoped: true") {
			t.Errorf("%s should not be marked tenantScoped:\n%s", tableConst, block)
		}
	}

	// Verify UserRoleGrant table IS tenant-scoped.
	grantIdx := strings.Index(ormTS, "export const userRoleGrantTable: TableDefinition = {")
	if grantIdx < 0 {
		t.Fatal("orm.ts missing userRoleGrantTable")
	}
	grantEnd := strings.Index(ormTS[grantIdx:], "\n};\n")
	if grantEnd < 0 || !strings.Contains(ormTS[grantIdx:grantIdx+grantEnd], "tenantScoped: true") {
		t.Errorf("userRoleGrantTable should be marked tenantScoped")
	}

	// Verify orm-sqlite.ts
	sqliteTS := readFile("orm-sqlite.ts")
	for _, want := range []string{
		"export { NoTenantError, TenantContext, currentTenant, withTenant } from '@superschematic/http-runtime/d1';",
		`tenantScoped: true,`,
		`tenantColumn: "tenant_id",`,
		`tenantCondition: "\"project\".\"tenant_id\" = ?%d",`,
		`tenantAnd: " AND \"tenant_id\" = ?%d",`,
		`dialect: 'sqlite',`,
		`{ alias: "p", table: "Project", column: "p.\"tenant_id\"" }`,
	} {
		if !strings.Contains(sqliteTS, want) {
			t.Errorf("orm-sqlite.ts missing %q", want)
		}
	}
	if strings.Contains(sqliteTS, "tenantSetLocal") || strings.Contains(sqliteTS, "tenantBypassLocal") {
		t.Errorf("orm-sqlite.ts should omit Postgres-only tenantSetLocal/tenantBypassLocal")
	}

	// Verify queues.ts
	queuesTS := readFile("queues.ts")
	for _, want := range []string{
		"readonly tenantScoped?: boolean;",
		"export const projectSyncJobQueue:",
		"tenantScoped: true,",
		"tenant_id",
	} {
		if !strings.Contains(queuesTS, want) {
			t.Errorf("queues.ts missing %q", want)
		}
	}

	// Verify identity.ts contains tenancy descriptor and tenant column on roleGrant.
	identityTS := readFile("identity.ts")
	const prefix = "export const identityDescriptor = "
	const suffix = " as const;"
	start := strings.Index(identityTS, prefix)
	end := strings.LastIndex(identityTS, suffix)
	if start < 0 || end < 0 {
		t.Fatalf("identity.ts missing descriptor literal:\n%s", identityTS)
	}
	rawJSON := identityTS[start+len(prefix) : end]
	var desc struct {
		Tenancy *struct {
			TenantTable string `json:"tenantTable"`
			TenantKey   string `json:"tenantKey"`
			HostColumn  string `json:"hostColumn"`
			Members     *struct {
				Table string `json:"table"`
			} `json:"members"`
		} `json:"tenancy"`
		RoleGrant *struct {
			Columns struct {
				Tenant string `json:"tenant"`
			} `json:"columns"`
		} `json:"roleGrant"`
	}
	if err := json.Unmarshal([]byte(rawJSON), &desc); err != nil {
		t.Fatalf("parse identityDescriptor JSON: %v\n%s", err, rawJSON)
	}
	if desc.Tenancy == nil || desc.Tenancy.TenantTable != "workspace" || desc.Tenancy.TenantKey != "id" || desc.Tenancy.HostColumn != "domain" || desc.Tenancy.Members == nil || desc.Tenancy.Members.Table != "workspace_member" {
		t.Errorf("identityDescriptor.tenancy = %+v", desc.Tenancy)
	}
	if desc.RoleGrant == nil || desc.RoleGrant.Columns.Tenant != "tenant_id" {
		t.Errorf("identityDescriptor.roleGrant.columns.tenant = %+v", desc.RoleGrant)
	}
}

func TestTenancyEnvironmentSearchMetadata(t *testing.T) {
	schema := ir.NewSchema("search-db", ir.SchemaKindDB)
	schema.Scalars["Identity.UUID"] = &ir.ScalarDef{Name: "Identity.UUID", LanguagePrimitive: ir.LanguageString, TypeMappings: map[string]string{"sql": "UUID", "typescript": "string"}}
	schema.Types["Workspace"] = &ir.TypeDef{
		Name:   "Workspace",
		Role:   ir.RoleDBTable,
		Tenant: &ir.TenantDef{},
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, Key: true},
		},
	}
	schema.Types[ir.EnvironmentSearchIndexTypeName] = &ir.TypeDef{
		Name:         ir.EnvironmentSearchIndexTypeName,
		Role:         ir.RoleDBTable,
		Origin:       ir.OriginSearch,
		SearchIndex:  true,
		TenantScoped: true,
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, Key: true},
		},
	}
	out, err := Generate(schema, Options{SchemaName: "search-db"})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if out.ORM == nil || !strings.Contains(out.ORM.EnvironmentSearch, `"tenantScoped":true,"tenantColumn":"tenant_id"`) {
		t.Fatalf("EnvironmentSearch = %q, want tenantScoped and tenantColumn", out.ORM.EnvironmentSearch)
	}
}

func TestTenancyORMSQLiteRuntime(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping live SQLite tenancy test in -short mode")
	}
	schema := loadTenancyDBFixture(t)
	model, err := sqlmigrate.BuildModel(schema, sqlgen.Options{SchemaName: "app-db"}, sqlmigrate.SQLite)
	if err != nil {
		t.Fatalf("sqlmigrate.BuildModel: %v", err)
	}
	sqliteDDL, err := sqlmigrate.CreateSQL(model)
	if err != nil {
		t.Fatalf("sqlmigrate.CreateSQL: %v", err)
	}

	typesRoot, bunPath := buildTSPackages(t, []tsPackageCase{{name: "app-db", schema: schema, sqlite: true}})
	dir := filepath.Join(typesRoot, "app-db")
	if err := os.WriteFile(filepath.Join(dir, "create.sqlite.sql"), []byte(sqliteDDL), 0o644); err != nil {
		t.Fatal(err)
	}

	testScript := `import { Database } from 'bun:sqlite';
import { describe, expect, test } from 'bun:test';
import { readFileSync } from 'node:fs';
import { join } from 'node:path';
import { createTestTenantContext } from '@superschematic/http-runtime';
import { NotFoundError } from '@superschematic/http-runtime/d1';
import { enqueueSqlite, openSqlite, sqliteQueue } from '@superschematic/http-runtime/sqlite';
import { NoTenantError, createOrm, withTenant } from './orm-sqlite';
import { projectSyncJobQueue } from './queues';

const ddl = readFileSync(join(import.meta.dir, 'create.sqlite.sql'), 'utf8');
const dbFile = join(import.meta.dir, 'tenancy.sqlite');

const TENANT_ALPHA_ID = '00000000-0000-4000-8000-0000000000a1';
const TENANT_BETA_ID = '00000000-0000-4000-8000-0000000000b2';
const PROJ_ALPHA_ID = '00000000-0000-4000-8000-0000000010a1';
const PROJ_BETA_ID = '00000000-0000-4000-8000-0000000010b2';
const TASK_ALPHA_ID = '00000000-0000-4000-8000-0000000020a1';

describe('generated TypeScript ORM multi-tenancy on SQLite', () => {
  test('isolates @unique slugs, CRUD, queries, queues, and enforces NoTenantError', async () => {
    const setup = new Database(dbFile, { create: true });
    setup.exec(ddl);
    setup.close();
    const db = openSqlite(dbFile);
    try {
      const orm = createOrm(db);

      // Seed both tenants in the @tenant table (unscoped).
      const wsAlpha = await orm.workspace.createOne({ id: TENANT_ALPHA_ID, domain: 'alpha.example.com', name: 'Alpha' });
      const wsBeta = await orm.workspace.createOne({ id: TENANT_BETA_ID, domain: 'beta.example.com', name: 'Beta' });

      const tenantAlpha = createTestTenantContext(TENANT_ALPHA_ID, 'alpha.example.com');
      const tenantBeta = createTestTenantContext(TENANT_BETA_ID, 'beta.example.com');

      // Missing TenantContext fails closed with NoTenantError.
      await expect(orm.project.findMany({})).rejects.toThrow(NoTenantError);
      await expect(orm.project.createOne({ id: PROJ_ALPHA_ID, slug: 'core', title: 'No Tenant' })).rejects.toThrow(NoTenantError);
      await expect(orm.queries.findProjectBySlug({ slug: 'core' })).rejects.toThrow(NoTenantError);

      // Both tenants can insert the identical @unique slug 'core'.
      const alphaProj = await orm.inTenant(tenantAlpha).project.createOne({
        id: PROJ_ALPHA_ID,
        slug: 'core',
        title: 'Alpha Core',
      });
      const betaProj = await orm.inTenant(tenantBeta).project.createOne({
        id: PROJ_BETA_ID,
        slug: 'core',
        title: 'Beta Core',
      });
      expect(alphaProj.slug).toBe('core');
      expect(betaProj.slug).toBe('core');

      // Same tenant cannot duplicate the @unique slug.
      await expect(
        orm.inTenant(tenantAlpha).project.createOne({
          id: '00000000-0000-4000-8000-0000000010a9',
          slug: 'core',
          title: 'Duplicate Alpha Core',
        })
      ).rejects.toThrow();

      // Scoped -> scoped relation works within the same tenant.
      const alphaTask = await orm.inTenant(tenantAlpha).task.createOne({
        id: TASK_ALPHA_ID,
        projectId: alphaProj.id,
        title: 'Alpha Task',
      });
      expect(alphaTask.projectId).toBe(alphaProj.id);

      // Cross-tenant getOne, findMany, updateOne, deleteOne fail closed.
      await expect(orm.inTenant(tenantBeta).project.getOne(alphaProj.id)).rejects.toThrow(NotFoundError);
      const betaProjects = await orm.inTenant(tenantBeta).project.findMany({});
      expect(betaProjects.rows.map(r => r.title)).toEqual(['Beta Core']);

      await expect(
        orm.inTenant(tenantBeta).project.updateOne(alphaProj.id, { title: 'Tampered' })
      ).rejects.toThrow(NotFoundError);
      await expect(orm.inTenant(tenantBeta).project.deleteOne(alphaProj.id)).rejects.toThrow(NotFoundError);

      // Alpha's row is completely untouched.
      const reloadedAlpha = await orm.inTenant(tenantAlpha).project.getOne(alphaProj.id);
      expect(reloadedAlpha.title).toBe('Alpha Core');

      // :tenant(p) query scopes cleanly via inTenant and ambient withTenant.
      const foundAlpha = await orm.inTenant(tenantAlpha).queries.findProjectBySlug({ slug: 'core' });
      expect(foundAlpha.map(r => r.title)).toEqual(['Alpha Core']);

      const foundBeta = await withTenant(tenantBeta, () => orm.queries.findProjectBySlug({ slug: 'core' }));
      expect(foundBeta.map(r => r.title)).toEqual(['Beta Core']);

      // @tenantGlobal table remains readable without tenant filtering interference.
      await orm.globalSetting.createOne({
        id: '00000000-0000-4000-8000-000000009999',
        settingKey: 'maintenance',
        settingValue: 'false',
      });
      const globals = await orm.globalSetting.findMany({});
      expect(globals.rows.length).toBe(1);
      expect(wsAlpha.domain).toBe('alpha.example.com');
      expect(wsBeta.domain).toBe('beta.example.com');

      // Tenant-scoped queue stamps and restores tenantId on claim.
      await withTenant(tenantAlpha, () =>
        enqueueSqlite(db, projectSyncJobQueue, { projectId: alphaProj.id, action: 'sync-alpha' })
      );
      await withTenant(tenantBeta, () =>
        enqueueSqlite(db, projectSyncJobQueue, { projectId: betaProj.id, action: 'sync-beta' })
      );
      const q = sqliteQueue(db, projectSyncJobQueue);
      const claimed = new Map<string, string>();
      const batch1 = await q.claim(10, 30);
      expect(batch1.length).toBe(1);
      expect(batch1[0]!.tenantId).toBeDefined();
      claimed.set(batch1[0]!.tenantId!, batch1[0]!.message.action);
      await q.complete(batch1[0]!.id, batch1[0]!.token);

      const batch2 = await q.claim(10, 30);
      expect(batch2.length).toBe(1);
      expect(batch2[0]!.tenantId).toBeDefined();
      claimed.set(batch2[0]!.tenantId!, batch2[0]!.message.action);
      await q.complete(batch2[0]!.id, batch2[0]!.token);

      expect(claimed.get(TENANT_ALPHA_ID)).toBe('sync-alpha');
      expect(claimed.get(TENANT_BETA_ID)).toBe('sync-beta');
    } finally {
      db.close();
    }
  });
});
`
	testPath := filepath.Join(dir, "tenancy.test.ts")
	if err := os.WriteFile(testPath, []byte(testScript), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(bunPath, "test", testPath)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("bun test tenancy.test.ts failed: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), " 0 fail") {
		t.Fatalf("unexpected bun test output:\n%s", out)
	}
}
