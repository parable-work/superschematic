package ormgen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

func loadTenancyORMTestSchema(t *testing.T) *ir.Schema {
	t.Helper()
	dbDir := filepath.Join(t.TempDir(), "tenant-orm-db")
	writeFile := func(rel, content string) {
		path := filepath.Join(dbDir, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	writeFile("schema.config.json", `{
  "name": "tenant-orm-db",
  "kind": "DB",
  "tenancy": {
    "table": "Workspace",
    "defaultScoped": true
  },
  "outputs": {
    "types": { "go": { "enabled": true } }
  }
}`)
	writeFile("src/models.schema.json", `{
  "name": "tenant-orm-db",
  "kind": "DB",
  "scalars": {
    "Identity.UUID": { "name": "Identity.UUID", "languagePrimitive": "string" },
    "Contact.Email": { "name": "Contact.Email", "languagePrimitive": "string" }
  },
  "types": {
    "Workspace": {
      "name": "Workspace",
      "role": "DBTable",
      "tenant": { "hostField": "host" },
      "fields": [
        { "name": "id", "typeRef": { "name": "Identity.UUID" }, "required": true, "key": true },
        { "name": "name", "typeRef": { "name": "string" }, "required": true },
        { "name": "host", "typeRef": { "name": "string" }, "required": true, "unique": true }
      ]
    },
    "Account": {
      "name": "Account",
      "role": "DBTable",
      "user": { "login": "email" },
      "fields": [
        { "name": "id", "typeRef": { "name": "Identity.UUID" }, "required": true, "key": true },
        { "name": "email", "typeRef": { "name": "Contact.Email" }, "required": true, "unique": true }
      ]
    },
    "WorkspaceMember": {
      "name": "WorkspaceMember",
      "role": "DBTable",
      "tenantMembers": {}
    },
    "Document": {
      "name": "Document",
      "role": "DBTable",
      "tenantScoped": true,
      "fields": [
        { "name": "id", "typeRef": { "name": "Identity.UUID" }, "required": true, "key": true },
        { "name": "slug", "typeRef": { "name": "string" }, "required": true, "unique": true },
        { "name": "title", "typeRef": { "name": "string" }, "required": true }
      ]
    },
    "DocSearchParams": {
      "name": "DocSearchParams",
      "role": "EmbeddedStruct",
      "fields": [
        { "name": "prefix", "typeRef": { "name": "string" }, "required": true }
      ]
    },
    "DocSearchRow": {
      "name": "DocSearchRow",
      "role": "EmbeddedStruct",
      "fields": [
        { "name": "id", "typeRef": { "name": "Identity.UUID" }, "required": true },
        { "name": "slug", "typeRef": { "name": "string" }, "required": true },
        { "name": "title", "typeRef": { "name": "string" }, "required": true }
      ]
    },
    "SearchDocs": {
      "name": "SearchDocs",
      "role": "Query",
      "query": {
        "name": "searchDocs",
        "params": "DocSearchParams",
        "row": "DocSearchRow",
        "dialects": ["postgres", "sqlite"],
        "sql": "SELECT d.id, d.slug, d.title FROM document d WHERE :tenant(d) AND d.title LIKE :prefix"
      }
    },
    "DocJob": {
      "name": "DocJob",
      "role": "EmbeddedStruct",
      "tenantScoped": true,
      "queue": {},
      "fields": [
        { "name": "docSlug", "typeRef": { "name": "string" }, "required": true }
      ]
    }
  }
}`)
	schema, err := loader.LoadService(dbDir)
	if err != nil {
		t.Fatalf("loader.LoadService: %v", err)
	}
	return schema
}

const sqliteTenancyResultsTest = `package orm

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	types "example.com/schemas/types/go/tenant-orm-db"
	"github.com/parable-work/superschematic/runtime/http/go/tenancy"
	_ "modernc.org/sqlite"
)

func openTenancySQLite(t *testing.T) (*SQLiteDatabase, *sql.DB) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "tenancy.db")
	raw, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open sqlite: %v", err)
	}
	t.Cleanup(func() { _ = raw.Close() })
	ddl, err := os.ReadFile(filepath.Join("testdata", "sqlite.sql"))
	if err != nil {
		t.Fatalf("read sqlite.sql: %v", err)
	}
	if _, err := raw.Exec(string(ddl)); err != nil {
		t.Fatalf("exec sqlite.sql: %v", err)
	}
	db, err := OpenSQLite(context.Background(), raw)
	if err != nil {
		t.Fatalf("OpenSQLite: %v", err)
	}
	t.Cleanup(db.Close)
	return db, raw
}

func TestTenancySQLiteIsolationAndFailClosed(t *testing.T) {
	db, raw := openTenancySQLite(t)
	ctx := context.Background()

	wsAlpha, err := db.Workspace.CreateOne(ctx, &types.Workspace{Name: "Alpha", Host: "alpha.example.test"})
	if err != nil {
		t.Fatalf("create workspace alpha: %v", err)
	}
	wsBeta, err := db.Workspace.CreateOne(ctx, &types.Workspace{Name: "Beta", Host: "beta.example.test"})
	if err != nil {
		t.Fatalf("create workspace beta: %v", err)
	}
	tcAlpha := tenancy.NewForTest(wsAlpha.Id.String(), "alpha.example.test")
	tcBeta := tenancy.NewForTest(wsBeta.Id.String(), "beta.example.test")
	ctxAlpha := WithTenant(ctx, tcAlpha)
	ctxBeta := WithTenant(ctx, tcBeta)

	// 1. Missing tenant context MUST fail closed before executing SQL.
	if _, err := db.Document.CreateOne(ctx, &types.Document{Slug: "readme", Title: "No Tenant"}); !errors.Is(err, ErrNoTenantInContext) {
		t.Fatalf("CreateOne without tenant = %v, want ErrNoTenantInContext", err)
	}
	if _, err := db.Document.CreateMany(ctx, []*types.Document{{Slug: "readme", Title: "No Tenant"}}); !errors.Is(err, ErrNoTenantInContext) {
		t.Fatalf("CreateMany without tenant = %v, want ErrNoTenantInContext", err)
	}
	if _, err := db.Document.UpsertOne(ctx, &types.Document{Slug: "readme", Title: "No Tenant"}, DocumentUniqueBySlug, &DocumentUpdate{}); !errors.Is(err, ErrNoTenantInContext) {
		t.Fatalf("UpsertOne without tenant = %v, want ErrNoTenantInContext", err)
	}
	if _, err := db.Document.UpsertMany(ctx, []*types.Document{{Slug: "readme", Title: "No Tenant"}}, DocumentUniqueBySlug, DocumentFields{Title: true}, nil); !errors.Is(err, ErrNoTenantInContext) {
		t.Fatalf("UpsertMany without tenant = %v, want ErrNoTenantInContext", err)
	}
	if _, err := db.Document.GetOne(ctx, wsAlpha.Id, nil); !errors.Is(err, ErrNoTenantInContext) {
		t.Fatalf("GetOne without tenant = %v, want ErrNoTenantInContext", err)
	}
	if _, err := db.Document.GetManyByIDs(ctx, []types.IdentityUUID{wsAlpha.Id}); !errors.Is(err, ErrNoTenantInContext) {
		t.Fatalf("GetManyByIDs without tenant = %v, want ErrNoTenantInContext", err)
	}
	if _, err := db.Document.FindOne(ctx, nil, nil); !errors.Is(err, ErrNoTenantInContext) {
		t.Fatalf("FindOne without tenant = %v, want ErrNoTenantInContext", err)
	}
	if _, _, err := db.Document.FindMany(ctx, nil, &DocumentFindOptions{Fields: DocumentFields{Id: true, Slug: true, Title: true}}); !errors.Is(err, ErrNoTenantInContext) {
		t.Fatalf("FindMany without tenant = %v, want ErrNoTenantInContext", err)
	}
	if _, err := db.Document.FindPage(ctx, nil, &DocumentPageOptions{Fields: DocumentFields{Id: true, Slug: true}}); !errors.Is(err, ErrNoTenantInContext) {
		t.Fatalf("FindPage without tenant = %v, want ErrNoTenantInContext", err)
	}
	newTitle := "Nope"
	if _, err := db.Document.UpdateOne(ctx, wsAlpha.Id, &DocumentUpdate{Title: &newTitle}); !errors.Is(err, ErrNoTenantInContext) {
		t.Fatalf("UpdateOne without tenant = %v, want ErrNoTenantInContext", err)
	}
	if _, err := db.Document.UpdateMany(ctx, nil, &DocumentUpdate{Title: &newTitle}); !errors.Is(err, ErrNoTenantInContext) {
		t.Fatalf("UpdateMany without tenant = %v, want ErrNoTenantInContext", err)
	}
	if err := db.Document.DeleteOne(ctx, wsAlpha.Id); !errors.Is(err, ErrNoTenantInContext) {
		t.Fatalf("DeleteOne without tenant = %v, want ErrNoTenantInContext", err)
	}
	if _, err := db.Document.DeleteMany(ctx, nil); !errors.Is(err, ErrNoTenantInContext) {
		t.Fatalf("DeleteMany without tenant = %v, want ErrNoTenantInContext", err)
	}
	if _, err := db.GetQueries().SearchDocs(ctx, types.DocSearchParams{Prefix: "%"}); !errors.Is(err, ErrNoTenantInContext) {
		t.Fatalf("SearchDocs without tenant = %v, want ErrNoTenantInContext", err)
	}
	if err := EnqueueDocJobSQLite(ctx, raw, &types.DocJob{DocSlug: "readme"}); !errors.Is(err, ErrNoTenantInContext) {
		t.Fatalf("EnqueueDocJobSQLite without tenant = %v, want ErrNoTenantInContext", err)
	}

	// 2. Identical unique slugs across Tenant Alpha and Tenant Beta do NOT conflict.
	docA, err := db.Document.CreateOne(ctxAlpha, &types.Document{Slug: "shared-slug", Title: "Alpha Doc"})
	if err != nil {
		t.Fatalf("create alpha doc: %v", err)
	}
	// Use InTenant view for Tenant Beta without passing tenant in ctx.
	dbBeta := db.InTenant(tcBeta)
	docB, err := dbBeta.GetDocumentRepository().CreateOne(ctx, &types.Document{Slug: "shared-slug", Title: "Beta Doc"})
	if err != nil {
		t.Fatalf("create beta doc via InTenant: %v", err)
	}
	if docA.Id == docB.Id {
		t.Fatalf("expected distinct IDs for alpha and beta docs")
	}

	// 3. Cross-tenant reads and writes MUST fail closed.
	if _, err := db.Document.GetOne(ctxBeta, docA.Id, nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-tenant GetOne = %v, want ErrNotFound", err)
	}
	gotMap, err := db.Document.GetManyByIDs(ctxBeta, []types.IdentityUUID{docA.Id, docB.Id})
	if err != nil {
		t.Fatalf("GetManyByIDs beta: %v", err)
	}
	if len(gotMap) != 1 || gotMap[docB.Id] == nil || gotMap[docA.Id] != nil {
		t.Fatalf("GetManyByIDs beta leaked alpha row: %+v", gotMap)
	}
	betaRows, _, err := db.Document.FindMany(ctxBeta, nil, &DocumentFindOptions{Fields: DocumentFields{Id: true, Slug: true, Title: true}})
	if err != nil {
		t.Fatalf("FindMany beta: %v", err)
	}
	if len(betaRows) != 1 || betaRows[0].Title != "Beta Doc" {
		t.Fatalf("FindMany beta = %+v, want only Beta Doc", betaRows)
	}
	betaPage, err := db.Document.FindPage(ctxBeta, nil, &DocumentPageOptions{Fields: DocumentFields{Id: true, Title: true}})
	if err != nil {
		t.Fatalf("FindPage beta: %v", err)
	}
	if len(betaPage.Rows) != 1 || betaPage.Rows[0].Title != "Beta Doc" {
		t.Fatalf("FindPage beta = %+v, want only Beta Doc", betaPage.Rows)
	}
	hijack := "Hijacked"
	if _, err := db.Document.UpdateOne(ctxBeta, docA.Id, &DocumentUpdate{Title: &hijack}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-tenant UpdateOne = %v, want ErrNotFound", err)
	}
	if err := db.Document.DeleteOne(ctxBeta, docA.Id); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-tenant DeleteOne = %v, want ErrNotFound", err)
	}
	// UpsertOne in Beta with same slug updates Beta's row only and leaves Alpha intact.
	betaUpdated := "Beta Updated"
	upRes, err := db.Document.UpsertOneResult(ctxBeta, &types.Document{Slug: "shared-slug", Title: betaUpdated}, DocumentUniqueBySlug, &DocumentUpdate{Title: &betaUpdated}, nil)
	if err != nil {
		t.Fatalf("UpsertOneResult beta: %v", err)
	}
	if upRes.Status != UpsertUpdated || upRes.Row.Id != docB.Id {
		t.Fatalf("UpsertOneResult beta = %+v, want update of beta row", upRes)
	}
	// Verify Alpha row was never modified.
	checkA, err := db.Document.GetOne(ctxAlpha, docA.Id, nil)
	if err != nil {
		t.Fatalf("GetOne alpha after beta mutations: %v", err)
	}
	if checkA.Title != "Alpha Doc" {
		t.Fatalf("Alpha row modified: got %q, want %q", checkA.Title, "Alpha Doc")
	}

	// 4. Declared query :tenant(d) scoping and AsSystem bypass.
	qAlpha, err := db.GetQueries().SearchDocs(ctxAlpha, types.DocSearchParams{Prefix: "%Doc%"})
	if err != nil {
		t.Fatalf("SearchDocs alpha: %v", err)
	}
	if len(qAlpha) != 1 || qAlpha[0].Id != docA.Id {
		t.Fatalf("SearchDocs alpha = %+v, want only alpha doc", qAlpha)
	}
	qAll, err := db.GetQueries().SearchDocs(AsSystem(ctx), types.DocSearchParams{Prefix: "%"})
	if err != nil {
		t.Fatalf("SearchDocs AsSystem: %v", err)
	}
	if len(qAll) != 2 {
		t.Fatalf("SearchDocs AsSystem = %d rows, want 2", len(qAll))
	}
	// Inserts still require tenant even under AsSystem.
	if _, err := db.Document.CreateOne(AsSystem(ctx), &types.Document{Slug: "sys-insert", Title: "Should Fail"}); !errors.Is(err, ErrNoTenantInContext) {
		t.Fatalf("CreateOne under AsSystem without tenant = %v, want ErrNoTenantInContext", err)
	}

	// 5. Tenant-scoped queue: stamps tenant_id, returns claim.TenantID, and enforces single-tenant batches.
	if err := EnqueueDocJobSQLite(ctxAlpha, raw, &types.DocJob{DocSlug: "alpha-1"}); err != nil {
		t.Fatalf("enqueue alpha-1: %v", err)
	}
	if err := EnqueueDocJobSQLite(ctxBeta, raw, &types.DocJob{DocSlug: "beta-1"}); err != nil {
		t.Fatalf("enqueue beta-1: %v", err)
	}
	if err := EnqueueDocJobSQLite(ctxAlpha, raw, &types.DocJob{DocSlug: "alpha-2"}); err != nil {
		t.Fatalf("enqueue alpha-2: %v", err)
	}
	// Messages enqueued within one millisecond share due_at and tie on
	// their random ids, so which tenant a claim takes first is not fixed.
	// What is: a batch holds one tenant's due messages, all of them, and
	// the next batch the other tenant's.
	alphaID, betaID := wsAlpha.Id.String(), wsBeta.Id.String()
	held := map[string]int{alphaID: 2, betaID: 1}
	q := NewDocJobSQLiteQueue(raw)
	batch1, err := q.Claim(ctx, 10, time.Minute)
	if err != nil {
		t.Fatalf("claim batch 1: %v", err)
	}
	if len(batch1) == 0 {
		t.Fatalf("claim batch 1 claimed nothing")
	}
	first := batch1[0].TenantID
	if _, ok := held[first]; !ok {
		t.Fatalf("batch1[0].TenantID = %q, want %q or %q", first, alphaID, betaID)
	}
	for i, c := range batch1 {
		if id, token, attempt, parent, tenant := c.Meta(); id != c.ID || token != c.Token || attempt != c.Attempt || parent != c.Traceparent || tenant != first {
			t.Errorf("batch1[%d] returned inconsistent tenant claim metadata", i)
		}
		if c.TenantID != first {
			t.Fatalf("batch1[%d].TenantID = %q, want %q (one tenant per batch)", i, c.TenantID, first)
		}
	}
	if len(batch1) != held[first] {
		t.Fatalf("claim batch 1 = %d messages of tenant %s, want %d", len(batch1), first, held[first])
	}
	second := betaID
	if first == betaID {
		second = alphaID
	}
	batch2, err := q.Claim(ctx, 10, time.Minute)
	if err != nil {
		t.Fatalf("claim batch 2: %v", err)
	}
	if len(batch2) != held[second] {
		t.Fatalf("claim batch 2 = %+v, want %d messages of tenant %s", batch2, held[second], second)
	}
	for i, c := range batch2 {
		if c.TenantID != second {
			t.Fatalf("batch2[%d].TenantID = %q, want %q", i, c.TenantID, second)
		}
	}
}
`

func TestTenancyORMGenerationAndSQLiteExecution(t *testing.T) {
	schema := loadTenancyORMTestSchema(t)
	ormDir := generateORMModuleOf(t, schema, "tenant-orm-db", func(o *Options) {
		o.SQLite = true
	})

	// Check generated Postgres database and repository code for SET LOCAL and fail-closed scoping.
	dbBytes, err := os.ReadFile(filepath.Join(ormDir, "database.go"))
	if err != nil {
		t.Fatalf("read database.go: %v", err)
	}
	dbSrc := string(dbBytes)
	for _, want := range []string{
		"ErrNoTenantInContext",
		"func WithTenant(",
		"func TenantOf(",
		"func (db *Database) InTenant(",
		"set_config('app.tenant_id'",
		"set_config('app.tenant_bypass'",
		"tenancy.WithSystemBypass(",
	} {
		if !strings.Contains(dbSrc, want) {
			t.Errorf("database.go missing %q", want)
		}
	}

	docBytes, err := os.ReadFile(filepath.Join(ormDir, "repository_document.go"))
	if err != nil {
		t.Fatalf("read repository_document.go: %v", err)
	}
	docSrc := string(docBytes)
	for _, want := range []string{
		"func (r *DocumentRepository) requireTenant(",
		"inTransaction(ctx, r.database(), nil,",
		"batchInsertCell{column: `\"tenant_id\"`, value: tenantID, set: true}",
		`AND "tenant_id" = $%d`,
	} {
		if !strings.Contains(docSrc, want) {
			t.Errorf("repository_document.go missing %q", want)
		}
	}

	// Non-tenant-scoped table (Account) must NOT require tenant.
	acctBytes, err := os.ReadFile(filepath.Join(ormDir, "repository_account.go"))
	if err != nil {
		t.Fatalf("read repository_account.go: %v", err)
	}
	if strings.Contains(string(acctBytes), "requireTenant") {
		t.Errorf("repository_account.go should not require tenant on @user table")
	}

	// Build, vet, and execute the live SQLite isolation & fail-closed test.
	runSQLiteTestIn(t, ormDir, schema, "tenant-orm-db", sqliteTenancyResultsTest, "TestTenancySQLiteIsolationAndFailClosed")
}
