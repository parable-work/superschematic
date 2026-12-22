package rustrestgen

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
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/rustgen"
	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	"github.com/parable-work/superschematic/internal/loader/idempotency"
	"github.com/parable-work/superschematic/internal/loader/identity"
	"github.com/parable-work/superschematic/internal/loader/tenancy"
	"github.com/parable-work/superschematic/internal/pgtest"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
)

func multiTenantPostgresDBSchema() *ir.Schema {
	s := ir.NewSchema("saas-pg-db", ir.SchemaKindDB)
	s.Tenancy = &ir.TenancyConfig{
		Table:         "Workspace",
		DefaultScoped: true,
	}
	s.Scalars = map[string]*ir.ScalarDef{
		"Identity.UUID": {
			Name:              "Identity.UUID",
			Primitive:         "string",
			LanguagePrimitive: ir.LanguageString,
			TypeMappings:      map[string]string{"sql": "UUID"},
		},
		"Temporal.DateTime": {
			Name:              "Temporal.DateTime",
			Primitive:         "string",
			LanguagePrimitive: ir.LanguageString,
			TypeMappings:      map[string]string{"sql": "TIMESTAMPTZ"},
		},
		"Contact.Email": {
			Name:              "Contact.Email",
			Primitive:         "string",
			LanguagePrimitive: ir.LanguageString,
			TypeMappings:      map[string]string{"sql": "CITEXT"},
		},
		"Crypto.SHA256": {
			Name:              "Crypto.SHA256",
			Primitive:         "string",
			LanguagePrimitive: ir.LanguageString,
			TypeMappings:      map[string]string{"sql": "TEXT"},
		},
		"Generic.Int64": {
			Name:              "Generic.Int64",
			Primitive:         "integer",
			LanguagePrimitive: ir.LanguageNumber,
			TypeMappings:      map[string]string{"sql": "BIGINT"},
		},
		"Generic.JSON": {
			Name:              "Generic.JSON",
			Primitive:         "object",
			LanguagePrimitive: ir.LanguageObject,
			TypeMappings:      map[string]string{"sql": "JSONB"},
		},
	}

	uuidRef := ir.TypeRef{Name: "Identity.UUID"}
	strRef := ir.TypeRef{Name: "string"}

	s.Types["Workspace"] = &ir.TypeDef{
		Name:   "Workspace",
		Role:   ir.RoleDBTable,
		Tenant: &ir.TenantDef{HostField: "hostname"},
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: uuidRef, Required: true, Key: true},
			{Name: "hostname", TypeRef: strRef, Required: true, Unique: true},
			{Name: "name", TypeRef: strRef, Required: true},
		},
	}
	s.Types["WorkspaceMember"] = &ir.TypeDef{
		Name:          "WorkspaceMember",
		Role:          ir.RoleDBTable,
		TenantMembers: &ir.TenantMembersDef{},
	}
	s.Types["IdempotencyKey"] = &ir.TypeDef{
		Name:            "IdempotencyKey",
		Role:            ir.RoleDBTable,
		IdempotencyKeys: &ir.IdempotencyKeysTrait{},
	}
	s.Types["User"] = &ir.TypeDef{
		Name:         "User",
		Role:         ir.RoleDBTable,
		User:         &ir.UserTrait{Login: "email", Name: "displayName"},
		TenantGlobal: true,
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: uuidRef, Required: true, Key: true},
			{Name: "email", TypeRef: ir.TypeRef{Name: "Contact.Email"}, Required: true, Unique: true},
			{Name: "displayName", TypeRef: strRef, Required: true},
		},
	}
	s.Types["UserRole"] = &ir.TypeDef{
		Name:         "UserRole",
		Role:         ir.RoleDBTable,
		UserRole:     &ir.UserRoleTrait{},
		TenantGlobal: true,
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: uuidRef, Required: true, Key: true},
			{Name: "name", TypeRef: strRef, Required: true, Unique: true},
			{Name: "permissions", TypeRef: ir.TypeRef{Name: "string", IsArray: true}, Required: true},
		},
	}
	s.Types["Issue"] = &ir.TypeDef{
		Name:         "Issue",
		Role:         ir.RoleDBTable,
		TenantScoped: true,
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: uuidRef, Required: true, Key: true},
			{Name: "slug", TypeRef: strRef, Required: true, Unique: true},
			{Name: "title", TypeRef: strRef, Required: true},
		},
	}
	s.Types["IssueComment"] = &ir.TypeDef{
		Name:         "IssueComment",
		Role:         ir.RoleDBTable,
		TenantScoped: true,
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: uuidRef, Required: true, Key: true},
			{
				Name:     "issue",
				TypeRef:  ir.TypeRef{Name: "Issue"},
				Required: true,
				Relation: &ir.RelationDef{Type: "Issue", OnDelete: "CASCADE"},
			},
			{Name: "body", TypeRef: strRef, Required: true},
		},
	}
	s.Types["IssuesBySlugParams"] = &ir.TypeDef{
		Name: "IssuesBySlugParams",
		Role: ir.RoleEmbeddedStruct,
		Fields: []*ir.FieldDef{
			{Name: "slug", TypeRef: strRef, Required: true},
		},
	}
	s.Types["IssueSummaryRow"] = &ir.TypeDef{
		Name: "IssueSummaryRow",
		Role: ir.RoleEmbeddedStruct,
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: uuidRef, Required: true},
			{Name: "slug", TypeRef: strRef, Required: true},
			{Name: "title", TypeRef: strRef, Required: true},
		},
	}
	s.Types["IssuesBySlug"] = &ir.TypeDef{
		Name: "IssuesBySlug",
		Role: ir.RoleQuery,
		Query: &ir.QueryDef{
			Name:   "issuesBySlug",
			Params: "IssuesBySlugParams",
			Row:    "IssueSummaryRow",
			SQL:    "SELECT i.id, i.slug, i.title FROM issue i WHERE :tenant(i) AND i.slug = :slug ORDER BY i.id",
		},
	}
	s.Types["IssueJob"] = &ir.TypeDef{
		Name:         "IssueJob",
		Role:         ir.RoleDBTable,
		TenantScoped: true,
		Queue:        &ir.QueueDef{},
		Fields: []*ir.FieldDef{
			{Name: "issueId", TypeRef: uuidRef, Required: true},
			{Name: "note", TypeRef: strRef, Required: true},
		},
	}

	if _, err := idempotency.Expand(s); err != nil {
		panic(err)
	}
	identity.Expand(s, identity.Options{})
	tenancy.Expand(s)
	tenancy.ExpandPostVerify(s)
	return s
}

func multiTenantPostgresAPISchema() *ir.Schema {
	failClosed := true
	s := ir.NewSchema("saas-pg-api", ir.SchemaKindAPI)
	s.Tenancy = &ir.TenancyConfig{
		Resolve:                 ir.TenancyResolveHost,
		FailClosedOnUnknownHost: &failClosed,
	}
	s.Scalars = map[string]*ir.ScalarDef{
		"Identity.UUID": {
			Name:              "Identity.UUID",
			Primitive:         "string",
			LanguagePrimitive: ir.LanguageString,
			TypeMappings:      map[string]string{"sql": "UUID"},
		},
		"Temporal.DateTime": {
			Name:              "Temporal.DateTime",
			Primitive:         "string",
			LanguagePrimitive: ir.LanguageString,
			TypeMappings:      map[string]string{"sql": "TIMESTAMPTZ"},
		},
	}

	uuidRef := ir.TypeRef{Name: "Identity.UUID"}
	strRef := ir.TypeRef{Name: "string"}
	timeRef := ir.TypeRef{Name: "Temporal.DateTime"}

	// The views of the @tenantMembers table (#1123): none names tenantId,
	// which the request's tenant fills.
	s.Types["MemberView"] = &ir.TypeDef{
		Name:   "MemberView",
		Role:   ir.RoleAPIView,
		Source: &ir.SourceRef{Target: "saas-pg-db.WorkspaceMember"},
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: uuidRef, Required: true},
			{Name: "userId", TypeRef: uuidRef, Required: true},
			{Name: "revokedAt", TypeRef: timeRef},
		},
	}
	s.Types["AddMemberInput"] = &ir.TypeDef{
		Name:   "AddMemberInput",
		Role:   ir.RoleAPIInput,
		Source: &ir.SourceRef{Target: "saas-pg-db.WorkspaceMember"},
		Fields: []*ir.FieldDef{
			{Name: "userId", TypeRef: uuidRef, Required: true},
		},
	}
	s.Types["EndMemberInput"] = &ir.TypeDef{
		Name:   "EndMemberInput",
		Role:   ir.RoleAPIInput,
		Source: &ir.SourceRef{Target: "saas-pg-db.WorkspaceMember"},
		Fields: []*ir.FieldDef{
			{Name: "revokedAt", TypeRef: timeRef},
		},
	}

	s.Types["StatusView"] = &ir.TypeDef{
		Name: "StatusView",
		Role: ir.RoleAPIView,
		Fields: []*ir.FieldDef{
			{Name: "ok", TypeRef: ir.TypeRef{Name: "boolean"}, Required: true},
			{Name: "label", TypeRef: strRef, Required: true},
		},
	}
	s.Types["WhoamiView"] = &ir.TypeDef{
		Name: "WhoamiView",
		Role: ir.RoleAPIView,
		Fields: []*ir.FieldDef{
			{Name: "tenantId", TypeRef: strRef, Required: true},
			{Name: "host", TypeRef: strRef},
			{Name: "userId", TypeRef: strRef, Required: true},
			{Name: "bucketPrefix", TypeRef: strRef, Required: true},
			{Name: "cacheValue", TypeRef: strRef},
		},
	}
	s.Types["IssueView"] = &ir.TypeDef{
		Name:   "IssueView",
		Role:   ir.RoleAPIView,
		Source: &ir.SourceRef{Target: "saas-pg-db.Issue"},
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: uuidRef, Required: true},
			{Name: "slug", TypeRef: strRef, Required: true},
			{Name: "title", TypeRef: strRef, Required: true},
		},
	}
	s.Types["CreateIssueInput"] = &ir.TypeDef{
		Name:   "CreateIssueInput",
		Role:   ir.RoleAPIInput,
		Source: &ir.SourceRef{Target: "saas-pg-db.Issue"},
		Fields: []*ir.FieldDef{
			{Name: "slug", TypeRef: strRef, Required: true},
			{Name: "title", TypeRef: strRef, Required: true},
		},
	}
	s.Types["UpdateIssueInput"] = &ir.TypeDef{
		Name:   "UpdateIssueInput",
		Role:   ir.RoleAPIInput,
		Source: &ir.SourceRef{Target: "saas-pg-db.Issue"},
		Fields: []*ir.FieldDef{
			{Name: "title", TypeRef: strRef, Required: false},
		},
	}

	publicSet := &ir.OperationSet{
		Name:                      "PublicInfo",
		Public:                    true,
		PublicAllowTenantGlobalDB: true,
		Operations: []*ir.FieldDef{
			{
				Name:                      "status",
				HTTPMethod:                "GET",
				RestPath:                  "/public/status",
				TypeRef:                   ir.TypeRef{Name: "StatusView"},
				Required:                  true,
				Public:                    true,
				PublicAllowTenantGlobalDB: true,
			},
		},
	}

	issuesSet := &ir.OperationSet{
		Name: "Issues",
		Operations: []*ir.FieldDef{
			{
				Name:        "createIssue",
				HTTPMethod:  "POST",
				RestPath:    "/issues",
				Auth:        true,
				Permissions: []string{"issues.write"},
				Arguments: []*ir.ArgumentDef{
					{Name: "input", TypeRef: ir.TypeRef{Name: "CreateIssueInput"}, Required: true},
				},
				TypeRef:    ir.TypeRef{Name: "IssueView"},
				Required:   true,
				Idempotent: &ir.IdempotentConfig{},
				TableOperation: &ir.TableOperation{
					Kind:     ir.TableOperationCreate,
					Database: "saas-pg-db",
					Type:     "Issue",
					Input:    "CreateIssueInput",
				},
			},
			{
				Name:        "listIssues",
				HTTPMethod:  "GET",
				RestPath:    "/issues",
				Auth:        true,
				Permissions: []string{"issues.read"},
				TypeRef:     ir.TypeRef{Name: "IssueView", IsArray: true},
				Required:    true,
				Page:        &ir.OperationPage{DefaultLimit: 25, MaxLimit: 100},
				Docs: &ir.OperationDocs{
					Title:         "List issues",
					Description:   "List issues for the active tenant.",
					Capability:    "issues.list",
					Lifecycle:     ir.DocsLifecycleActive,
					Visibility:    ir.DocsVisibilityPublic,
					MappingStatus: ir.DocsMappingStatusMapped,
					ReplayMode:    ir.DocsReplayModeReadOnly,
				},
				MCP: &ir.OperationMCP{
					Handle:     "issues_list_issues",
					Invocation: ir.MCPInvocation{Key: "invocationPolicy", Value: "auto"},
				},
				TableOperation: &ir.TableOperation{
					Kind:     ir.TableOperationList,
					Database: "saas-pg-db",
					Type:     "Issue",
				},
			},
			{
				Name:        "getIssue",
				HTTPMethod:  "GET",
				RestPath:    "/issues/{id}",
				Auth:        true,
				Permissions: []string{"issues.read"},
				Arguments: []*ir.ArgumentDef{
					{Name: "id", TypeRef: uuidRef, Required: true},
				},
				TypeRef:  ir.TypeRef{Name: "IssueView"},
				Required: true,
				TableOperation: &ir.TableOperation{
					Kind:     ir.TableOperationRead,
					Database: "saas-pg-db",
					Type:     "Issue",
					Key:      "id",
				},
			},
			{
				Name:        "updateIssue",
				HTTPMethod:  "PATCH",
				RestPath:    "/issues/{id}",
				Auth:        true,
				Permissions: []string{"issues.write"},
				Arguments: []*ir.ArgumentDef{
					{Name: "id", TypeRef: uuidRef, Required: true},
					{Name: "input", TypeRef: ir.TypeRef{Name: "UpdateIssueInput"}, Required: true},
				},
				TypeRef:  ir.TypeRef{Name: "IssueView"},
				Required: true,
				TableOperation: &ir.TableOperation{
					Kind:     ir.TableOperationUpdate,
					Database: "saas-pg-db",
					Type:     "Issue",
					Key:      "id",
					Input:    "UpdateIssueInput",
				},
			},
			{
				Name:        "deleteIssue",
				HTTPMethod:  "DELETE",
				RestPath:    "/issues/{id}",
				Auth:        true,
				Permissions: []string{"issues.write"},
				Arguments: []*ir.ArgumentDef{
					{Name: "id", TypeRef: uuidRef, Required: true},
				},
				TypeRef:  ir.TypeRef{Name: "IssueView"},
				Required: true,
				TableOperation: &ir.TableOperation{
					Kind:     ir.TableOperationDelete,
					Database: "saas-pg-db",
					Type:     "Issue",
					Key:      "id",
				},
			},
		},
	}

	workspaceOpsSet := &ir.OperationSet{
		Name: "WorkspaceOps",
		Operations: []*ir.FieldDef{
			{
				Name:       "whoami",
				HTTPMethod: "GET",
				RestPath:   "/workspace/whoami",
				TypeRef:    ir.TypeRef{Name: "WhoamiView"},
				Required:   true,
				Auth:       true,
				Docs: &ir.OperationDocs{
					Title:         "Who am I",
					Description:   "Return caller and active tenant identity.",
					Capability:    "workspace.whoami",
					Lifecycle:     ir.DocsLifecycleActive,
					Visibility:    ir.DocsVisibilityPublic,
					MappingStatus: ir.DocsMappingStatusMapped,
					ReplayMode:    ir.DocsReplayModeReadOnly,
				},
				MCP: &ir.OperationMCP{
					Handle:     "workspace_ops_whoami",
					Invocation: ir.MCPInvocation{Key: "invocationPolicy", Value: "auto"},
				},
			},
			{
				Name:       "failInternal",
				HTTPMethod: "GET",
				RestPath:   "/workspace/fail-internal",
				TypeRef:    ir.TypeRef{Name: "StatusView"},
				Required:   true,
				Auth:       true,
			},
		},
	}

	// The memberships of the request's tenant (#1123): the loader's check
	// fills Tenant, which this hand-built IR names.
	membersSet := &ir.OperationSet{
		Name: "Members",
		Operations: []*ir.FieldDef{
			{
				Name:        "listMembers",
				HTTPMethod:  "GET",
				RestPath:    "/members",
				Auth:        true,
				Permissions: []string{"issues.read"},
				TypeRef:     ir.TypeRef{Name: "MemberView", IsArray: true},
				Required:    true,
				Page:        &ir.OperationPage{DefaultLimit: 100, MaxLimit: 500},
				TableOperation: &ir.TableOperation{
					Kind:     ir.TableOperationList,
					Database: "saas-pg-db",
					Type:     "WorkspaceMember",
					Tenant:   "tenantId",
				},
			},
			{
				Name:        "addMember",
				HTTPMethod:  "POST",
				RestPath:    "/members",
				Auth:        true,
				Permissions: []string{"issues.write"},
				Arguments: []*ir.ArgumentDef{
					{Name: "input", TypeRef: ir.TypeRef{Name: "AddMemberInput"}, Required: true},
				},
				TypeRef:  ir.TypeRef{Name: "MemberView"},
				Required: true,
				TableOperation: &ir.TableOperation{
					Kind:     ir.TableOperationCreate,
					Database: "saas-pg-db",
					Type:     "WorkspaceMember",
					Input:    "AddMemberInput",
					Tenant:   "tenantId",
				},
			},
			{
				Name:        "endMember",
				HTTPMethod:  "PATCH",
				RestPath:    "/members/{id}",
				Auth:        true,
				Permissions: []string{"issues.write"},
				Arguments: []*ir.ArgumentDef{
					{Name: "id", TypeRef: uuidRef, Required: true},
					{Name: "input", TypeRef: ir.TypeRef{Name: "EndMemberInput"}, Required: true},
				},
				TypeRef:  ir.TypeRef{Name: "MemberView"},
				Required: true,
				TableOperation: &ir.TableOperation{
					Kind:     ir.TableOperationUpdate,
					Database: "saas-pg-db",
					Type:     "WorkspaceMember",
					Key:      "id",
					Input:    "EndMemberInput",
					Tenant:   "tenantId",
				},
			},
		},
	}

	s.OperationSets = []*ir.OperationSet{publicSet, issuesSet, workspaceOpsSet, membersSet}
	return s
}

func randomHexSuffix(t *testing.T) string {
	t.Helper()
	var buf [6]byte
	if _, err := rand.Read(buf[:]); err != nil {
		t.Fatalf("crypto/rand: %v", err)
	}
	return hex.EncodeToString(buf[:])
}

func roleDatabaseURL(t *testing.T, adminDSN, roleName, password string) string {
	t.Helper()
	parsed, err := url.Parse(adminDSN)
	if err != nil {
		t.Fatalf("parse admin database URL: %v", err)
	}
	parsed.User = url.UserPassword(roleName, password)
	return parsed.String()
}

// TestTenancyPostgresNonInterference runs the end-to-end Rust multi-tenancy
// non-interference suite against a live Postgres 16 database using generated
// sqlgen DDL, rustgen ORM, rustrestgen Axum server, identity::sql::SqlStore,
// TenantLayer, TenantMemoryStore, and TenantBucket under a non-superuser
// NOBYPASSRLS Postgres role (#923).
func TestTenancyPostgresNonInterference(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping live Rust Postgres tenancy non-interference test in -short mode")
	}
	adminDSN := os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL")
	if adminDSN == "" {
		adminDSN = os.Getenv("SUPERSCHEMATIC_POSTGRES_TEST_DATABASE_URL")
	}
	if adminDSN == "" {
		t.Skip("set SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL or SUPERSCHEMATIC_POSTGRES_TEST_DATABASE_URL to run live Rust Postgres tenancy E2E tests")
	}
	cargo, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not found, skipping live Rust Postgres tenancy test")
	}

	paths := testpaths.Local(t)
	clock := codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))
	names := naming.Default()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	db := multiTenantPostgresDBSchema()
	api := multiTenantPostgresAPISchema()

	sqlDir := filepath.Join(root, "sql", "saas-pg-db")
	dbTypesDir := filepath.Join(root, "types", "rust", "saas-pg-db")
	apiTypesDir := filepath.Join(root, "types", "rust", "saas-pg-api")
	apiDir := filepath.Join(root, "api", "saas-pg-api")

	// 1. Generate Postgres DDL (create.sql + drop.sql) via sqlgen.
	ddlOut, err := sqlgen.Generate(db, sqlgen.Options{SchemaName: "saas-pg-db"})
	if err != nil {
		t.Fatalf("sqlgen.Generate: %v", err)
	}
	if err := sqlgen.WriteDDL(ddlOut, sqlDir); err != nil {
		t.Fatalf("sqlgen.WriteDDL: %v", err)
	}
	createPath := filepath.Join(sqlDir, "create.sql")
	dropPath := filepath.Join(sqlDir, "drop.sql")
	createRaw, err := os.ReadFile(createPath)
	if err != nil {
		t.Fatalf("read create.sql: %v", err)
	}
	createSQL := string(createRaw)
	for _, want := range []string{
		`ALTER TABLE "issue" ENABLE ROW LEVEL SECURITY;`,
		`ALTER TABLE "issue" FORCE ROW LEVEL SECURITY;`,
		`ALTER TABLE "issue_comment" ENABLE ROW LEVEL SECURITY;`,
		`ALTER TABLE "issue_comment" FORCE ROW LEVEL SECURITY;`,
		`ALTER TABLE "issue_job_queue" ENABLE ROW LEVEL SECURITY;`,
		`ALTER TABLE "issue_job_queue" FORCE ROW LEVEL SECURITY;`,
		`ALTER TABLE "user_role_grant" ENABLE ROW LEVEL SECURITY;`,
		`ALTER TABLE "user_role_grant" FORCE ROW LEVEL SECURITY;`,
		`FOREIGN KEY ("tenant_id", issue_id)`,
		`REFERENCES issue("tenant_id", id)`,
	} {
		if !strings.Contains(createSQL, want) {
			t.Fatalf("generated create.sql missing %q:\n%s", want, createSQL)
		}
	}
	createPreparedPath := filepath.Join(sqlDir, "create_prepared.sql")
	if err := os.WriteFile(createPreparedPath, pgtest.CreateSQL(createRaw), 0o644); err != nil {
		t.Fatalf("write create_prepared.sql: %v", err)
	}

	// 2. Generate Rust DB types + Postgres ORM + queues + identity descriptor.
	dbOut, err := rustgen.Generate(db, rustgen.Options{
		SchemaName: "saas-pg-db",
		Naming:     names,
		Clock:      clock,
	})
	if err != nil {
		t.Fatalf("rustgen db: %v", err)
	}
	if err := rustgen.SetLocalPaths(dbOut, paths, dbTypesDir); err != nil {
		t.Fatal(err)
	}
	if err := rustgen.WriteTypes(dbOut, dbTypesDir); err != nil {
		t.Fatalf("WriteTypes db: %v", err)
	}

	// 3. Generate Rust API types crate.
	apiTypesOut, err := rustgen.Generate(api, rustgen.Options{
		SchemaName:   "saas-pg-api",
		Dependencies: map[string]*ir.Schema{"saas-pg-db": db},
		Naming:       names,
		Clock:        clock,
	})
	if err != nil {
		t.Fatalf("rustgen api types: %v", err)
	}
	if err := rustgen.SetLocalPaths(apiTypesOut, paths, apiTypesDir); err != nil {
		t.Fatal(err)
	}
	if err := rustgen.WriteTypes(apiTypesOut, apiTypesDir); err != nil {
		t.Fatalf("WriteTypes api: %v", err)
	}

	// 4. Generate Rust Axum API server crate (Postgres, Identity, MCP, Deps, PublicDeps).
	// The keys of createIssue (#1122), tenant-scoped under defaultScoped.
	keys, err := sqlutil.IdempotencyTableOf(db)
	if err != nil {
		t.Fatal(err)
	}
	if keys.Tenant != ir.TenantIDColumn {
		t.Fatalf("the keys table under defaultScoped names tenant %q, want %q", keys.Tenant, ir.TenantIDColumn)
	}
	apiOut, err := generateFrom(api, apiSource{authDB: db, idempotencyTable: keys}, Options{
		SchemaName:   "saas-pg-api",
		AuthDB:       db,
		Dependencies: map[string]*ir.Schema{"saas-pg-db": db},
		TypesCrate:   apiTypesOut.CrateName,
		TypesDir:     apiTypesDir,
		OutputDir:    apiDir,
		Naming:       names,
		Clock:        clock,
		MCP:          true,
	})
	if err != nil {
		t.Fatalf("generateFrom api: %v", err)
	}
	if apiOut.Identity == nil {
		t.Fatalf("expected Identity wiring on generated Postgres API crate")
	}
	dbTypesRel, err := naming.RelPath(apiDir, dbTypesDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := apiOut.SetDeps(DepsInfo{
		Database:           "saas-pg-db",
		SQLite:             false,
		DatabaseTypesCrate: dbOut.CrateName,
		DatabaseTypesPath:  dbTypesRel,
		Buckets:            []DepsBucket{{Service: "uploads", Field: "uploads"}},
		MemoryStores:       []DepsMemoryStore{{Service: "cache", Field: "cache"}},
	}); err != nil {
		t.Fatalf("SetDeps: %v", err)
	}
	if err := SetReplacePaths(apiOut, paths, apiDir); err != nil {
		t.Fatalf("SetReplacePaths: %v", err)
	}
	if err := WriteAPI(apiOut, apiDir); err != nil {
		t.Fatalf("WriteAPI: %v", err)
	}

	// 5. Build the integration test crate (includes pg_setup helper binary + live tests).
	crateDir := filepath.Join(root, "server", "tenancy-postgres-test")
	for _, sub := range []string{"src/bin", "tests"} {
		if err := os.MkdirAll(filepath.Join(crateDir, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	lock, err := os.ReadFile(filepath.Join(paths.HTTPRuntimeRust, "Cargo.lock"))
	if err != nil {
		t.Fatalf("read Cargo.lock: %v", err)
	}
	manifest := fmt.Sprintf(tenancyPostgresManifest,
		apiOut.CrateName, filepath.ToSlash(apiDir),
		dbOut.CrateName, filepath.ToSlash(dbTypesDir),
		filepath.ToSlash(paths.HTTPRuntimeRust),
	)
	for file, content := range map[string]string{
		"Cargo.toml":                manifest,
		"Cargo.lock":                string(lock),
		"src/lib.rs":                "//! Live Postgres 16 multi-tenancy non-interference integration crate.\n",
		"src/bin/pg_setup.rs":       tenancyPostgresSetupBin,
		"tests/tenancy_postgres.rs": tenancyPostgresRustTest,
	} {
		if err := os.WriteFile(filepath.Join(crateDir, file), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	target := os.Getenv("CARGO_TARGET_DIR")
	if target == "" {
		target = filepath.Join(root, "target")
	}

	// Build pg_setup binary first so setup and t.Cleanup run cleanly with zero extra DB driver in Go.
	buildSetup := exec.Command(cargo, "build", "--quiet", "--bin", "pg_setup")
	buildSetup.Dir = crateDir
	buildSetup.Env = append(os.Environ(), "CARGO_TARGET_DIR="+target)
	if out, err := buildSetup.CombinedOutput(); err != nil {
		t.Fatalf("cargo build --bin pg_setup failed: %v\n%s", err, out)
	}
	setupBin := filepath.Join(target, "debug", "pg_setup")

	suffix := randomHexSuffix(t)
	schemaName := "tenancy_rs_" + suffix
	roleName := "tenancy_rs_app_" + suffix
	const rolePassword = "testpass"
	roleDSN := roleDatabaseURL(t, adminDSN, roleName, rolePassword)

	// 6. Provision unique Postgres schema + NOSUPERUSER NOBYPASSRLS role + apply DDL.
	runSetup := func(args ...string) (string, error) {
		cmd := exec.Command(setupBin, args...)
		cmd.Dir = crateDir
		out, err := cmd.CombinedOutput()
		return string(out), err
	}

	if out, err := runSetup("setup", adminDSN, schemaName, roleName, rolePassword, createPreparedPath); err != nil {
		t.Fatalf("pg_setup setup failed: %v\n%s", err, out)
	}
	t.Cleanup(func() {
		if out, err := runSetup("cleanup", adminDSN, schemaName, roleName, dropPath); err != nil {
			t.Errorf("pg_setup cleanup failed: %v\n%s", err, out)
		}
	})

	// 7. Run all live Rust Postgres 16 non-interference tests against the NOBYPASSRLS role.
	testCmd := exec.Command(
		cargo, "test", "--test", "tenancy_postgres", "--", "--test-threads=1", "--nocapture",
	)
	testCmd.Dir = crateDir
	testCmd.Env = append(
		os.Environ(),
		"CARGO_TARGET_DIR="+target,
		"TENANCY_PG_ROLE_DSN="+roleDSN,
		"TENANCY_PG_SCHEMA="+schemaName,
		"TENANCY_PG_ROLE="+roleName,
	)
	out, err := testCmd.CombinedOutput()
	t.Logf("cargo test output:\n%s", out)
	if err != nil {
		t.Fatalf("live Postgres tenancy Rust tests failed: %v", err)
	}
	for _, wantTest := range []string{
		"test test_1_identical_unique_slugs_and_sanitized_conflict ... ok",
		"test test_2_cross_tenant_fail_closed_unknown_host_and_composite_fk ... ok",
		"test test_3_postgres_rls_raw_sql_and_single_conn_pool_non_leakage ... ok",
		"test test_4_global_user_per_workspace_roles_and_membership_revocation ... ok",
		"test test_5_memory_store_and_bucket_non_interference ... ok",
		"test test_6_declared_query_tenant_mark_and_queue_tenant_restoration ... ok",
		"test test_7_idempotency_keys_kept_apart_by_tenant ... ok",
		"test test_8_members_table_operations_keep_to_the_request_tenant ... ok",
	} {
		if !strings.Contains(string(out), wantTest) {
			t.Fatalf("missing expected passing test line %q in cargo test output", wantTest)
		}
	}
}

const tenancyPostgresManifest = `[package]
name = "rustrestgen-tenancy-postgres-test"
version = "0.0.0"
edition = "2021"
publish = false

[dependencies]
tokio = { version = "1.52.2", features = ["macros", "rt-multi-thread"] }
tokio-postgres = { version = "0.7.18", features = ["with-uuid-1"] }

[dev-dependencies]
async-trait = "0.1.89"
axum = "0.8.9"
deadpool-postgres = { version = "0.14.2", default-features = false, features = ["rt_tokio_1"] }
http = "1"
http-body-util = "0.1"
serde_json = "1.0.149"
tower = { version = "0.5", features = ["util"] }
tracing = { version = "0.1.41", default-features = false, features = ["std"] }
api = { package = %q, path = %q, features = ["identity-postgres"] }
db = { package = %q, path = %q, features = ["postgres"] }
runtime = { package = "superschematic-http-runtime", path = %q, default-features = false, features = ["server", "postgres", "identity-postgres"] }

[workspace]
`

const tenancyPostgresSetupBin = `use std::env;
use std::fs;
use std::process;

use tokio_postgres::NoTls;

fn valid_ident(s: &str) -> bool {
    !s.is_empty()
        && s.bytes()
            .all(|b| b.is_ascii_lowercase() || b.is_ascii_digit() || b == b'_')
}

#[tokio::main]
async fn main() {
    let args: Vec<String> = env::args().collect();
    if args.len() < 2 {
        eprintln!("usage: pg_setup <setup|cleanup> ...");
        process::exit(2);
    }
    match args[1].as_str() {
        "setup" => {
            if args.len() != 7 {
                eprintln!("usage: pg_setup setup <admin_dsn> <schema> <role> <password> <create_sql_path>");
                process::exit(2);
            }
            let admin_dsn = &args[2];
            let schema = &args[3];
            let role = &args[4];
            let password = &args[5];
            let create_path = &args[6];
            assert!(valid_ident(schema), "invalid schema identifier: {schema}");
            assert!(valid_ident(role), "invalid role identifier: {role}");
            let ddl = fs::read_to_string(create_path).expect("read create_prepared.sql");

            let (client, conn) = tokio_postgres::connect(admin_dsn, NoTls)
                .await
                .expect("connect as admin");
            tokio::spawn(async move {
                let _ = conn.await;
            });

            let escaped_pw = password.replace('\'', "''");
            client
                .batch_execute(&format!(
                    "CREATE SCHEMA {schema};\n\
                     CREATE ROLE {role} LOGIN PASSWORD '{escaped_pw}' NOSUPERUSER NOBYPASSRLS;\n\
                     SET search_path TO {schema}, public;"
                ))
                .await
                .expect("create schema and NOBYPASSRLS role");

            client
                .batch_execute(&ddl)
                .await
                .expect("apply generated create.sql into isolated schema");

            client
                .batch_execute(&format!(
                    "GRANT USAGE ON SCHEMA {schema} TO {role};\n\
                     GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA {schema} TO {role};\n\
                     GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA {schema} TO {role};\n\
                     GRANT EXECUTE ON ALL FUNCTIONS IN SCHEMA {schema} TO {role};\n\
                     ALTER ROLE {role} SET search_path TO {schema}, public;"
                ))
                .await
                .expect("grant privileges and set search_path on NOBYPASSRLS role");

            let role_row = client
                .query_one(
                    "SELECT rolsuper, rolbypassrls FROM pg_roles WHERE rolname = $1",
                    &[&role],
                )
                .await
                .expect("inspect created role");
            let rolsuper: bool = role_row.get(0);
            let rolbypassrls: bool = role_row.get(1);
            assert!(!rolsuper, "role {role} must be NOSUPERUSER");
            assert!(!rolbypassrls, "role {role} must be NOBYPASSRLS");

            for tbl in ["issue", "issue_comment", "issue_job_queue", "user_role_grant"] {
                let rls_row = client
                    .query_one(
                        "SELECT c.relrowsecurity, c.relforcerowsecurity \
                         FROM pg_class c \
                         JOIN pg_namespace n ON n.oid = c.relnamespace \
                         WHERE n.nspname = $1 AND c.relname = $2",
                        &[&schema, &tbl],
                    )
                    .await
                    .unwrap_or_else(|e| panic!("inspect RLS flags on {schema}.{tbl}: {e}"));
                let enabled: bool = rls_row.get(0);
                let forced: bool = rls_row.get(1);
                assert!(enabled, "{schema}.{tbl} missing ENABLE ROW LEVEL SECURITY");
                assert!(forced, "{schema}.{tbl} missing FORCE ROW LEVEL SECURITY");
            }
        }
        "cleanup" => {
            if args.len() != 6 {
                eprintln!("usage: pg_setup cleanup <admin_dsn> <schema> <role> <drop_sql_path>");
                process::exit(2);
            }
            let admin_dsn = &args[2];
            let schema = &args[3];
            let role = &args[4];
            let drop_path = &args[5];
            assert!(valid_ident(schema), "invalid schema identifier: {schema}");
            assert!(valid_ident(role), "invalid role identifier: {role}");
            let drop_sql = fs::read_to_string(drop_path).expect("read drop.sql");

            let (client, conn) = tokio_postgres::connect(admin_dsn, NoTls)
                .await
                .expect("connect as admin for cleanup");
            tokio::spawn(async move {
                let _ = conn.await;
            });

            let _ = client
                .execute(
                    "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE usename = $1",
                    &[&role],
                )
                .await;

            client
                .batch_execute(&format!("SET search_path TO {schema}, public;\n{drop_sql}"))
                .await
                .expect("apply generated drop.sql");

            client
                .batch_execute(&format!(
                    "DROP SCHEMA IF EXISTS {schema} CASCADE;\n\
                     DROP OWNED BY {role};\n\
                     DROP ROLE IF EXISTS {role};"
                ))
                .await
                .expect("drop isolated schema and NOBYPASSRLS role");
        }
        other => {
            eprintln!("unknown command: {other}");
            process::exit(2);
        }
    }
}
`

const tenancyPostgresRustTest = `use std::sync::{Arc, Mutex};
use std::time::{Duration, SystemTime, UNIX_EPOCH};

use api::identity as api_identity;
use api::types::{StatusView, WhoamiView};
use api::{
    build_router, tenancy_config, Deps, Handlers, Implementations, PublicDeps,
    PublicInfoImplementation, WorkspaceOpsImplementation,
};
use async_trait::async_trait;
use axum::body::Body;
use deadpool_postgres::{Manager, Pool};
use http::{Request, StatusCode};
use http_body_util::BodyExt;
use runtime::bucket::{
    Body as BucketBody, Bucket, BucketError, InMemoryBucket, ListOptions, PutOptions, TenantBucket,
};
use runtime::identity::{
    hash_password, parse_uuid, Argon2Params, Config as IdentityConfig, IdentityAuthenticator,
    LoginInput, NewUser, PostgresPool, Service as IdentityService, Store, StoreTenantHostLookup,
};
use runtime::memorystore::{
    check_segment, for_tenant, InProcessMemoryStore, MemoryStore, Ref as MemoryRef,
};
use runtime::queue::{PostgresQueue, QueueDefinition, QueueError};
use runtime::tenancy::{ResolvedFrom, TenantContext};
use runtime::{ApiError, Bytes, RequestContext};
use serde_json::{json, Value};
use tokio_postgres::NoTls;
use tower::ServiceExt;

const HOST_ALPHA: &str = "alpha.example.test";
const HOST_BETA: &str = "beta.example.test";
const HOST_UNKNOWN: &str = "unknown.example.test";

const TENANT_ALPHA: &str = "11111111-1111-4111-8111-111111111111";
const TENANT_BETA: &str = "22222222-2222-4222-8222-222222222222";

const FORBIDDEN_ERROR_LEAKS: &[&str] = &[
    "uq_",
    "fk_",
    "issue_tenant_id_slug_key",
    "issue_slug",
    "issue_comment",
    "tenant_id",
    "SQLSTATE",
    "23505",
    "23503",
    "42501",
    "DETAIL:",
    "Key (",
    "violates unique constraint",
    "violates foreign key",
    "row-level security",
    "pq:",
    "tokio_postgres",
];

fn role_pool_max_one() -> Pool {
    let dsn = std::env::var("TENANCY_PG_ROLE_DSN").expect("TENANCY_PG_ROLE_DSN must be set");
    let cfg: tokio_postgres::Config = dsn.parse().expect("parse role DSN");
    let mgr = Manager::new(cfg, NoTls);
    Pool::builder(mgr)
        .max_size(1)
        .build()
        .expect("build max_size(1) deadpool_postgres::Pool")
}

fn assert_sanitized_problem(status: StatusCode, ct: &str, body: &str, expected_code: &str) {
    assert!(
        ct.contains("application/problem+json"),
        "expected application/problem+json for {status}, got {ct:?}: {body}"
    );
    let parsed: Value = serde_json::from_str(body)
        .unwrap_or_else(|e| panic!("expected RFC 9457 JSON body ({e}): {body}"));
    assert_eq!(
        parsed["status"].as_u64(),
        Some(u64::from(status.as_u16())),
        "problem status mismatch: {body}"
    );
    assert_eq!(
        parsed["code"].as_str(),
        Some(expected_code),
        "problem code mismatch: {body}"
    );
    for forbidden in FORBIDDEN_ERROR_LEAKS {
        assert!(
            !body.contains(forbidden),
            "Inv_SanitizedErrors violated: response leaked {forbidden:?}: {body}"
        );
    }
}

struct PublicImpl {
    deps: Arc<PublicDeps>,
}

#[async_trait]
impl PublicInfoImplementation for PublicImpl {
    async fn status(&self, _ctx: RequestContext) -> Result<StatusView, ApiError> {
        let conn = self
            .deps
            .global_db
            .connect()
            .await
            .map_err(|_| ApiError::internal("failed connecting global_db"))?;
        let repos = conn
            .repos()
            .map_err(|_| ApiError::internal("failed opening global repos"))?;
        let found = repos
            .user()
            .map_err(|_| ApiError::internal("failed opening user repo"))?
            .find_many(None, &db::orm::FindOptions::default())
            .await
            .map_err(|_| ApiError::internal("failed reading global users"))?;
        Ok(StatusView {
            ok: true,
            label: format!("users:{}", found.rows.len()),
        })
    }
}

struct WorkspaceImpl {
    deps: Arc<Deps>,
}

#[async_trait]
impl WorkspaceOpsImplementation for WorkspaceImpl {
    async fn whoami(&self, ctx: RequestContext) -> Result<WhoamiView, ApiError> {
        let tenant = ctx
            .tenant()
            .cloned()
            .ok_or_else(|| ApiError::internal("missing tenant context"))?;
        let user_id = ctx
            .principal
            .as_ref()
            .map(|p| p.subject.clone())
            .unwrap_or_default();
        let bucket = self
            .deps
            .bucket_for(tenant.clone())
            .map_err(|_| ApiError::internal("bucket scope failed"))?;
        let prefix = bucket.prefix().to_owned();
        bucket
            .put(
                "marker.txt",
                BucketBody::full(Bytes::from(tenant.tenant_id().to_owned())),
                PutOptions::default(),
            )
            .await
            .map_err(|_| ApiError::internal("bucket put failed"))?;

        let store = self
            .deps
            .memory_store_for(tenant.clone())
            .map_err(|_| ApiError::internal("store scope failed"))?;
        let key = MemoryRef::new("hits", "whoami");
        let count = store
            .increment(&key, Duration::from_secs(60))
            .await
            .map_err(|_| ApiError::internal("store increment failed"))?;

        Ok(WhoamiView {
            tenant_id: tenant.tenant_id().to_owned(),
            host: tenant.host().map(str::to_owned),
            user_id,
            bucket_prefix: prefix,
            cache_value: Some(format!("{}={count}", store.name())),
        })
    }

    async fn fail_internal(&self, _ctx: RequestContext) -> Result<StatusView, ApiError> {
        Err(ApiError::internal(
            "pq: duplicate key value violates unique constraint \"issue_tenant_id_slug_key\" DETAIL: Key (tenant_id, slug)=(secret) SQLSTATE 23505",
        ))
    }
}

struct BaseHarness {
    pool: Pool,
    router: axum::Router,
    identity_store: Arc<dyn Store>,
    identity_service: Arc<IdentityService>,
    admin_role_id: String,
    viewer_role_id: String,
    now: SystemTime,
}

async fn setup_base_harness() -> BaseHarness {
    let pool = role_pool_max_one();
    let now = UNIX_EPOCH + Duration::from_secs(1_791_460_800);

    // Ensure both tenants exist (idempotent across sequential tests).
    {
        let client = pool.get().await.expect("pool conn for workspace seed");
        client
            .execute(
                "INSERT INTO workspace (id, hostname, name) VALUES ($1::text::uuid, $2, $3) ON CONFLICT (id) DO NOTHING",
                &[&TENANT_ALPHA, &HOST_ALPHA, &"Alpha Workspace"],
            )
            .await
            .expect("seed Alpha workspace");
        client
            .execute(
                "INSERT INTO workspace (id, hostname, name) VALUES ($1::text::uuid, $2, $3) ON CONFLICT (id) DO NOTHING",
                &[&TENANT_BETA, &HOST_BETA, &"Beta Workspace"],
            )
            .await
            .expect("seed Beta workspace");
    }

    let pg_client = PostgresPool::new(pool.clone());
    let sql_store =
        Arc::new(api_identity::store(pg_client).expect("construct api::identity::store"));
    let identity_store: Arc<dyn Store> = sql_store.clone();
    assert!(identity_store.has_tenancy(), "SqlStore must report has_tenancy()");
    assert!(
        identity_store.has_tenant_members(),
        "SqlStore must report has_tenant_members()"
    );
    assert!(
        identity_store.has_tenant_role_grants(),
        "SqlStore must report has_tenant_role_grants()"
    );

    let id_cfg = IdentityConfig::parse(
        br#"{
          "password": {"argon2": {"memoryKiB": 64, "iterations": 1, "parallelism": 1}},
          "cookie": {"secure": false},
          "trustedOrigins": ["http://alpha.example.test", "http://beta.example.test"]
        }"#,
    )
    .expect("parse identity config");
    let identity_service = Arc::new(
        api_identity::service(Arc::clone(&identity_store), id_cfg)
            .expect("construct api::identity::service")
            .with_clock(Arc::new(move || now)),
    );

    // Ensure admin and viewer roles exist.
    let admin_role_id = match identity_store
        .create_role(
            "admin",
            &["issues.read".to_owned(), "issues.write".to_owned()],
        )
        .await
    {
        Ok(role) => role.id,
        Err(_) => identity_store
            .list_roles()
            .await
            .expect("list roles")
            .into_iter()
            .find(|r| r.name == "admin")
            .expect("admin role")
            .id,
    };
    let viewer_role_id = match identity_store
        .create_role("viewer", &["issues.read".to_owned()])
        .await
    {
        Ok(role) => role.id,
        Err(_) => identity_store
            .list_roles()
            .await
            .expect("list roles")
            .into_iter()
            .find(|r| r.name == "viewer")
            .expect("viewer role")
            .id,
    };

    let bucket: Arc<dyn Bucket> = Arc::new(InMemoryBucket::new("uploads"));
    let store: Arc<dyn MemoryStore> = Arc::new(InProcessMemoryStore::new("cache"));
    let deps = Arc::new(Deps {
        db: pool.clone(),
        uploads: Arc::clone(&bucket),
        cache: Arc::clone(&store),
        span: tracing::Span::none(),
    });
    let public_deps = Arc::new(deps.public_deps());

    let handlers = Handlers {
        public_info: Arc::new(PublicImpl { deps: public_deps }),
        workspace_ops: Arc::new(WorkspaceImpl {
            deps: Arc::clone(&deps),
        }),
    };
    let authenticator = Arc::new(IdentityAuthenticator::new(Arc::clone(&identity_service)));
    let host_lookup = Arc::new(StoreTenantHostLookup::new(Arc::clone(&identity_store)));
    let tenancy = tenancy_config().with_host_lookup(host_lookup);

    let implementations = Implementations::new(handlers, authenticator, pool.clone(), tenancy);
    let router = build_router(implementations);

    BaseHarness {
        pool,
        router,
        identity_store,
        identity_service,
        admin_role_id,
        viewer_role_id,
        now,
    }
}

struct Harness {
    router: axum::Router,
    ops_token: String,
}

async fn setup_harness() -> Harness {
    let base = setup_base_harness().await;

    // Ensure shared ops user exists with active membership + admin role in both tenants.
    let pw_hash = hash_password(
        "ops-password-123",
        Argon2Params {
            memory_kib: 64,
            iterations: 1,
            parallelism: 1,
        },
    )
    .expect("hash password");
    let ops_user = match base
        .identity_store
        .create_user(NewUser {
            login: "ops@example.test".to_owned(),
            name: "Ops User".to_owned(),
            password_hash: pw_hash,
            at: base.now,
        })
        .await
    {
        Ok(u) => u,
        Err(_) => base
            .identity_store
            .find_login("ops@example.test")
            .await
            .expect("find ops user")
            .user,
    };
    let ops_uuid = parse_uuid(&ops_user.id)
        .expect("parse ops uuid")
        .hyphenated()
        .to_string();
    {
        let client = base.pool.get().await.expect("pool conn for ops membership");
        for ws in [TENANT_ALPHA, TENANT_BETA] {
            client
                .execute(
                    "INSERT INTO workspace_member (tenant_id, user_id, created_at, revoked_at) \
                     VALUES ($1::text::uuid, $2::text::uuid, NOW(), NULL) \
                     ON CONFLICT (tenant_id, user_id) DO UPDATE SET revoked_at = NULL",
                    &[&ws, &ops_uuid],
                )
                .await
                .expect("seed ops workspace_member");
        }
    }
    base.identity_store
        .grant_role_in_tenant(TENANT_ALPHA, &ops_user.id, &base.admin_role_id, base.now)
        .await
        .expect("grant admin role to ops in Alpha via SqlStore under NOBYPASSRLS");
    base.identity_store
        .grant_role_in_tenant(TENANT_BETA, &ops_user.id, &base.admin_role_id, base.now)
        .await
        .expect("grant admin role to ops in Beta via SqlStore under NOBYPASSRLS");

    let ops_session = base
        .identity_service
        .login(&LoginInput {
            login: "ops@example.test".to_owned(),
            password: "ops-password-123".to_owned(),
            session: "bearer".to_owned(),
        })
        .await
        .expect("login ops user");

    Harness {
        router: base.router,
        ops_token: ops_session.token,
    }
}

async fn seed_issue_via_orm(pool: &Pool, tenant: &TenantContext, slug: &str, title: &str) -> db::IdentityUUID {
    let mut conn = pool.get().await.expect("pool conn for seed_issue_via_orm");
    let tx = conn.transaction().await.expect("tx for seed_issue_via_orm");
    let repos = db::orm::postgres::Repositories::new(&tx)
        .expect("repos")
        .with_tenant(tenant.clone());
    let created = repos
        .issue()
        .expect("issue repo")
        .create_one(&db::orm::IssueCreate {
            id: None,
            slug: slug.to_owned(),
            title: title.to_owned(),
        })
        .await
        .expect("create issue via ORM");
    tx.commit().await.expect("commit seed issue");
    created.id
}

async fn send(
    router: &axum::Router,
    method: &str,
    uri: &str,
    host: Option<&str>,
    bearer: Option<&str>,
    body: Option<Value>,
) -> (StatusCode, String, String) {
    let mut builder = Request::builder().method(method).uri(uri);
    if let Some(h) = host {
        builder = builder.header("host", h);
    }
    if let Some(tok) = bearer {
        builder = builder.header("authorization", format!("Bearer {tok}"));
    }
    let req_body = match body {
        Some(v) => {
            builder = builder.header("content-type", "application/json");
            Body::from(v.to_string())
        }
        None => Body::empty(),
    };
    let req = builder.body(req_body).expect("build request");
    let resp = router.clone().oneshot(req).await.expect("oneshot router");
    let status = resp.status();
    let ct = resp
        .headers()
        .get("content-type")
        .and_then(|v| v.to_str().ok())
        .unwrap_or("")
        .to_owned();
    let bytes = resp
        .into_body()
        .collect()
        .await
        .expect("collect body")
        .to_bytes();
    (status, ct, String::from_utf8_lossy(&bytes).into_owned())
}

// Test 1: Identical @unique slugs across tenants succeed; same-tenant duplicate
// returns sanitized 409 conflict with zero constraint/table/SQLSTATE/key leaks.
#[tokio::test]
async fn test_1_identical_unique_slugs_and_sanitized_conflict() {
    let h = setup_harness().await;

    // Tenant A creates Issue with slug "dup-slug".
    let (st_a, _, body_a) = send(
        &h.router,
        "POST",
        "/api/issues",
        Some(HOST_ALPHA),
        Some(&h.ops_token),
        Some(json!({ "slug": "dup-slug", "title": "Alpha Issue" })),
    )
    .await;
    assert!(
        st_a.is_success(),
        "Tenant A create issue with dup-slug failed ({st_a}): {body_a}"
    );
    let json_a: Value = serde_json::from_str(&body_a).expect("alpha json");
    let id_a = json_a["data"]["id"].as_str().expect("alpha issue id");

    // Tenant B creates Issue with identical @unique slug "dup-slug" -> MUST succeed.
    let (st_b, _, body_b) = send(
        &h.router,
        "POST",
        "/api/issues",
        Some(HOST_BETA),
        Some(&h.ops_token),
        Some(json!({ "slug": "dup-slug", "title": "Beta Issue" })),
    )
    .await;
    assert!(
        st_b.is_success(),
        "Tenant B create issue with identical dup-slug failed ({st_b}): {body_b}"
    );
    let json_b: Value = serde_json::from_str(&body_b).expect("beta json");
    let id_b = json_b["data"]["id"].as_str().expect("beta issue id");
    assert_ne!(id_a, id_b);

    // Duplicate slug inside Tenant A returns sanitized 409 conflict (Inv_SanitizedErrors).
    let (st_dup, ct_dup, body_dup) = send(
        &h.router,
        "POST",
        "/api/issues",
        Some(HOST_ALPHA),
        Some(&h.ops_token),
        Some(json!({ "slug": "dup-slug", "title": "Alpha Duplicate" })),
    )
    .await;
    assert_eq!(
        st_dup,
        StatusCode::CONFLICT,
        "expected 409 conflict for same-tenant duplicate slug, got {st_dup}: {body_dup}"
    );
    assert_sanitized_problem(st_dup, &ct_dup, &body_dup, "conflict");
    assert!(
        !body_dup.contains("dup-slug"),
        "conflict response leaked key tuple value: {body_dup}"
    );

    // 5xx internal error boundary also scrubs raw Postgres error strings.
    let (st_500, ct_500, body_500) = send(
        &h.router,
        "GET",
        "/api/workspace/fail-internal",
        Some(HOST_ALPHA),
        Some(&h.ops_token),
        None,
    )
    .await;
    assert_eq!(st_500, StatusCode::INTERNAL_SERVER_ERROR);
    assert_sanitized_problem(st_500, &ct_500, &body_500, "internal_error");
    let parsed_500: Value = serde_json::from_str(&body_500).expect("500 json");
    assert_eq!(parsed_500["detail"], "An unexpected error occurred");
}

// Test 2: Cross-tenant fail-closed (GET/PATCH/DELETE), unknown host uniform 404
// before auth/routing/MCP, and Postgres composite same-tenant FK enforcement.
#[tokio::test]
async fn test_2_cross_tenant_fail_closed_unknown_host_and_composite_fk() {
    let base = setup_base_harness().await;

    // 2a. Unknown host fails closed with uniform sanitized 404 BEFORE auth, routes, MCP, and public routes.
    let mut uniform_body: Option<Value> = None;
    for (method, path) in [
        ("GET", "/api/issues"),
        ("GET", "/api/workspace/whoami"),
        ("POST", "/api/mcp"),
        ("GET", "/api/public/status"),
    ] {
        let (st, ct, body) = send(&base.router, method, path, Some(HOST_UNKNOWN), None, None).await;
        assert_eq!(
            st,
            StatusCode::NOT_FOUND,
            "unknown host on {method} {path} returned {st}: {body}"
        );
        assert_sanitized_problem(st, &ct, &body, "not_found");
        let parsed: Value = serde_json::from_str(&body).expect("404 json");
        assert_eq!(parsed["detail"], "Not found");
        assert!(!body.contains(HOST_UNKNOWN));
        assert!(!body.contains("tenant"));
        match &uniform_body {
            None => uniform_body = Some(parsed),
            Some(prev) => assert_eq!(prev, &parsed, "404 responses must be uniform across paths"),
        }
    }

    // 2b. Composite same-tenant FK check: inserting an IssueComment in Tenant A
    // referencing Tenant B's Issue ID fails at Postgres composite FK constraint.
    let tc_alpha = TenantContext::for_test(TENANT_ALPHA, Some(HOST_ALPHA.to_owned()));
    let tc_beta = TenantContext::for_test(TENANT_BETA, Some(HOST_BETA.to_owned()));
    let fk_issue_a = seed_issue_via_orm(&base.pool, &tc_alpha, "fk-alpha", "Alpha FK Parent").await;
    let fk_issue_b = seed_issue_via_orm(&base.pool, &tc_beta, "fk-beta", "Beta FK Parent").await;
    {
        let mut conn = base.pool.get().await.expect("conn for cross-tenant FK test");
        let tx = conn.transaction().await.expect("tx for cross-tenant FK");
        let repos_a = db::orm::postgres::Repositories::new(&tx)
            .expect("repos A")
            .with_tenant(tc_alpha.clone());
        let cross_fk = repos_a
            .issue_comment()
            .expect("issue_comment repo")
            .create_one(&db::orm::IssueCommentCreate {
                id: None,
                issue_id: fk_issue_b.clone(),
                body: "Should fail composite FK".to_owned(),
            })
            .await;
        assert!(
            matches!(
                cross_fk,
                Err(db::orm::Error::Constraint(db::orm::Constraint {
                    kind: db::orm::ConstraintKind::ForeignKey,
                    ..
                }))
            ),
            "expected ForeignKey constraint failure on cross-tenant child insert, got: {cross_fk:?}"
        );
        tx.rollback().await.expect("rollback failed FK tx");
    }

    // Same-tenant IssueComment succeeds in Tenant A and is invisible to Tenant B.
    let comment_id = {
        let mut conn = base.pool.get().await.expect("conn for same-tenant FK");
        let tx = conn.transaction().await.expect("tx for same-tenant FK");
        let repos_a = db::orm::postgres::Repositories::new(&tx)
            .expect("repos A")
            .with_tenant(tc_alpha);
        let created = repos_a
            .issue_comment()
            .expect("issue_comment repo")
            .create_one(&db::orm::IssueCommentCreate {
                id: None,
                issue_id: fk_issue_a,
                body: "Alpha Comment".to_owned(),
            })
            .await
            .expect("same-tenant issue_comment insert");
        tx.commit().await.expect("commit same-tenant comment");
        created.id
    };
    {
        let mut conn = base.pool.get().await.expect("conn for beta comment check");
        let tx = conn.transaction().await.expect("tx beta comment check");
        let repos_b = db::orm::postgres::Repositories::new(&tx)
            .expect("repos B")
            .with_tenant(tc_beta);
        let cross_comment = repos_b
            .issue_comment()
            .expect("issue_comment repo B")
            .get_one(&comment_id)
            .await;
        assert!(
            matches!(cross_comment, Err(db::orm::Error::NotFound(_))),
            "Beta must not see Alpha's IssueComment, got: {cross_comment:?}"
        );
        tx.commit().await.expect("commit beta check");
    }

    // 2c. Authenticated HTTP cross-tenant fail-closed on GET, PATCH, DELETE.
    let h = setup_harness().await;
    let (st_b, _, body_b) = send(
        &h.router,
        "POST",
        "/api/issues",
        Some(HOST_BETA),
        Some(&h.ops_token),
        Some(json!({ "slug": "cross-b", "title": "Beta Private" })),
    )
    .await;
    assert!(st_b.is_success(), "create issue B: {st_b} {body_b}");
    let id_b = serde_json::from_str::<Value>(&body_b).unwrap()["data"]["id"]
        .as_str()
        .unwrap()
        .to_owned();

    // Request on Host A referencing Tenant B's issue ID (GET, PATCH, DELETE) fails closed with 404.
    let (st_get, ct_get, body_get) = send(
        &h.router,
        "GET",
        &format!("/api/issues/{id_b}"),
        Some(HOST_ALPHA),
        Some(&h.ops_token),
        None,
    )
    .await;
    assert_eq!(st_get, StatusCode::NOT_FOUND, "cross-tenant GET: {body_get}");
    assert_sanitized_problem(st_get, &ct_get, &body_get, "not_found");

    let (st_patch, ct_patch, body_patch) = send(
        &h.router,
        "PATCH",
        &format!("/api/issues/{id_b}"),
        Some(HOST_ALPHA),
        Some(&h.ops_token),
        Some(json!({ "title": "Tampered By Alpha" })),
    )
    .await;
    assert_eq!(
        st_patch,
        StatusCode::NOT_FOUND,
        "cross-tenant PATCH: {body_patch}"
    );
    assert_sanitized_problem(st_patch, &ct_patch, &body_patch, "not_found");

    let (st_del, ct_del, body_del) = send(
        &h.router,
        "DELETE",
        &format!("/api/issues/{id_b}"),
        Some(HOST_ALPHA),
        Some(&h.ops_token),
        None,
    )
    .await;
    assert_eq!(
        st_del,
        StatusCode::NOT_FOUND,
        "cross-tenant DELETE: {body_del}"
    );
    assert_sanitized_problem(st_del, &ct_del, &body_del, "not_found");

    // Tenant B's issue remains intact on Host B.
    let (st_verify_b, _, body_verify_b) = send(
        &h.router,
        "GET",
        &format!("/api/issues/{id_b}"),
        Some(HOST_BETA),
        Some(&h.ops_token),
        None,
    )
    .await;
    assert_eq!(st_verify_b, StatusCode::OK, "verify issue B: {body_verify_b}");
    let v_b: Value = serde_json::from_str(&body_verify_b).unwrap();
    assert_eq!(v_b["data"]["title"], "Beta Private");
}

// Test 3: Postgres ENABLE + FORCE ROW LEVEL SECURITY raw-SQL proof under
// NOBYPASSRLS role + zero pool GUC carryover across alternating tenants on a
// max_size(1) connection pool.
#[tokio::test]
async fn test_3_postgres_rls_raw_sql_and_single_conn_pool_non_leakage() {
    let h = setup_base_harness().await;
    let tc_alpha = TenantContext::for_test(TENANT_ALPHA, Some(HOST_ALPHA.to_owned()));
    let tc_beta = TenantContext::for_test(TENANT_BETA, Some(HOST_BETA.to_owned()));

    // Seed dedicated issues in Tenant A and Tenant B via generated Postgres ORM.
    seed_issue_via_orm(&h.pool, &tc_alpha, "rls-alpha-only", "RLS Alpha").await;
    seed_issue_via_orm(&h.pool, &tc_beta, "rls-beta-only", "RLS Beta").await;

    // Confirm role is NOSUPERUSER NOBYPASSRLS and issue has ENABLE + FORCE RLS.
    let backend_pid: i32 = {
        let client = h.pool.get().await.expect("pool conn for RLS check");
        let role_row = client
            .query_one(
                "SELECT rolsuper, rolbypassrls, pg_backend_pid() FROM pg_roles WHERE rolname = current_user",
                &[],
            )
            .await
            .expect("query current role");
        let rolsuper: bool = role_row.get(0);
        let rolbypassrls: bool = role_row.get(1);
        let pid: i32 = role_row.get(2);
        assert!(!rolsuper, "pool must NOT connect as SUPERUSER");
        assert!(!rolbypassrls, "pool must NOT have BYPASSRLS");

        let rls_row = client
            .query_one(
                "SELECT c.relrowsecurity, c.relforcerowsecurity \
                 FROM pg_class c \
                 JOIN pg_namespace n ON n.oid = c.relnamespace \
                 WHERE n.nspname = current_schema() AND c.relname = 'issue'",
                &[],
            )
            .await
            .expect("query pg_class RLS flags");
        assert!(rls_row.get::<_, bool>(0), "issue must have ENABLE ROW LEVEL SECURITY");
        assert!(rls_row.get::<_, bool>(1), "issue must have FORCE ROW LEVEL SECURITY");

        // 3a. Raw SELECT with NO WHERE clause and NO app.tenant_id set -> MUST return 0 rows!
        let bare_rows = client
            .query("SELECT id::text, slug FROM issue", &[])
            .await
            .expect("raw SELECT without app.tenant_id");
        assert_eq!(
            bare_rows.len(),
            0,
            "raw SELECT on issue without app.tenant_id must return 0 rows under RLS, got {}",
            bare_rows.len()
        );
        pid
    };

    // 3b. Inside a tx with set_config('app.tenant_id', TENANT_ALPHA, true):
    // raw SELECT with NO WHERE clause returns ONLY Tenant A's rows, ZERO from Tenant B!
    {
        let mut client = h.pool.get().await.expect("pool conn for RLS tx");
        let tx = client.transaction().await.expect("begin RLS tx");
        tx.execute(
            "SELECT set_config('app.tenant_id', $1, true)",
            &[&TENANT_ALPHA],
        )
        .await
        .expect("set_config app.tenant_id = TENANT_ALPHA");
        let alpha_rows = tx
            .query("SELECT id::text, slug FROM issue", &[])
            .await
            .expect("raw SELECT inside Tenant A tx");
        let alpha_slugs: Vec<String> = alpha_rows.iter().map(|r| r.get(1)).collect();
        assert!(
            alpha_slugs.iter().any(|s| s == "rls-alpha-only"),
            "Tenant A raw SELECT missing rls-alpha-only: {alpha_slugs:?}"
        );
        assert!(
            !alpha_slugs.iter().any(|s| s == "rls-beta-only" || s == "cross-b"),
            "Tenant A raw SELECT leaked Tenant B rows: {alpha_slugs:?}"
        );
        tx.commit().await.expect("commit RLS tx");
    }

    // 3c. After commit on the SAME physical connection (max_size = 1), GUC is gone -> 0 rows again!
    {
        let client = h.pool.get().await.expect("pool conn post-commit");
        let pid_after: i32 = client
            .query_one("SELECT pg_backend_pid()", &[])
            .await
            .expect("pid")
            .get(0);
        assert_eq!(
            pid_after, backend_pid,
            "max_size(1) pool should reuse the exact same Postgres backend connection"
        );
        let post_rows = client
            .query("SELECT id::text, slug FROM issue", &[])
            .await
            .expect("raw SELECT post-commit");
        assert_eq!(
            post_rows.len(),
            0,
            "GUC leaked across transactions on pooled connection: got {} rows",
            post_rows.len()
        );
    }

    // 3d. Alternating ORM requests between Tenant A and Tenant B on the 1-connection pool.
    for round in 0..3 {
        // Tenant A ORM read
        {
            let mut client = h.pool.get().await.expect("pool conn A");
            let tx = client.transaction().await.expect("tx A");
            let pid: i32 = tx.query_one("SELECT pg_backend_pid()", &[]).await.unwrap().get(0);
            assert_eq!(pid, backend_pid);
            let repos = db::orm::postgres::Repositories::new(&tx)
                .unwrap()
                .with_tenant(tc_alpha.clone());
            let found = repos
                .issue()
                .unwrap()
                .find_many(None, &db::orm::FindOptions::default())
                .await
                .expect("ORM find_many A");
            let slugs: Vec<&str> = found.rows.iter().map(|r| r.slug.as_str()).collect();
            assert!(
                slugs.contains(&"rls-alpha-only"),
                "round {round} A missing rls-alpha-only: {slugs:?}"
            );
            assert!(
                !slugs.contains(&"rls-beta-only"),
                "round {round} A leaked rls-beta-only: {slugs:?}"
            );
            tx.commit().await.unwrap();
        }
        // Tenant B ORM read
        {
            let mut client = h.pool.get().await.expect("pool conn B");
            let tx = client.transaction().await.expect("tx B");
            let pid: i32 = tx.query_one("SELECT pg_backend_pid()", &[]).await.unwrap().get(0);
            assert_eq!(pid, backend_pid);
            let repos = db::orm::postgres::Repositories::new(&tx)
                .unwrap()
                .with_tenant(tc_beta.clone());
            let found = repos
                .issue()
                .unwrap()
                .find_many(None, &db::orm::FindOptions::default())
                .await
                .expect("ORM find_many B");
            let slugs: Vec<&str> = found.rows.iter().map(|r| r.slug.as_str()).collect();
            assert!(
                slugs.contains(&"rls-beta-only"),
                "round {round} B missing rls-beta-only: {slugs:?}"
            );
            assert!(
                !slugs.contains(&"rls-alpha-only"),
                "round {round} B leaked rls-alpha-only: {slugs:?}"
            );
            tx.commit().await.unwrap();
        }
    }

    // 3e. @publicRoute handler reads @tenantGlobal User table via PublicGlobalDb cleanly.
    let (st_pub, _, body_pub) = send(
        &h.router,
        "GET",
        "/api/public/status",
        Some(HOST_ALPHA),
        None,
        None,
    )
    .await;
    assert_eq!(st_pub, StatusCode::OK, "public status failed: {body_pub}");
    let pub_json: Value = serde_json::from_str(&body_pub).unwrap();
    assert_eq!(pub_json["data"]["ok"], true);
    assert!(
        pub_json["data"]["label"]
            .as_str()
            .unwrap_or("")
            .starts_with("users:"),
        "unexpected public status label: {body_pub}"
    );
}

// Test 4: Single global user signs in once (single session token), holds admin
// in Workspace A and viewer in Workspace B; revoking Workspace A membership
// immediately rejects Host A calls (403 forbidden) while Host B still succeeds.
#[tokio::test]
async fn test_4_global_user_per_workspace_roles_and_membership_revocation() {
    let h = setup_base_harness().await;

    let pw_hash = hash_password(
        "alice-secret-pass",
        Argon2Params {
            memory_kib: 64,
            iterations: 1,
            parallelism: 1,
        },
    )
    .expect("hash alice password");

    let alice = h
        .identity_store
        .create_user(NewUser {
            login: "alice@example.test".to_owned(),
            name: "Alice Global".to_owned(),
            password_hash: pw_hash,
            at: h.now,
        })
        .await
        .expect("create global user Alice");
    let alice_uuid = parse_uuid(&alice.id)
        .expect("parse alice uuid")
        .hyphenated()
        .to_string();

    // Active @tenantMembers rows in Workspace A and Workspace B.
    {
        let client = h.pool.get().await.expect("conn for alice memberships");
        for ws in [TENANT_ALPHA, TENANT_BETA] {
            client
                .execute(
                    "INSERT INTO workspace_member (tenant_id, user_id, created_at, revoked_at) \
                 VALUES ($1::text::uuid, $2::text::uuid, NOW(), NULL)",
                    &[&ws, &alice_uuid],
                )
                .await
                .expect("insert alice workspace_member");
        }
    }

    // Grant admin in Workspace A and viewer in Workspace B.
    h.identity_store
        .grant_role_in_tenant(TENANT_ALPHA, &alice.id, &h.admin_role_id, h.now)
        .await
        .expect("grant admin role to Alice in Workspace A");
    h.identity_store
        .grant_role_in_tenant(TENANT_BETA, &alice.id, &h.viewer_role_id, h.now)
        .await
        .expect("grant viewer role to Alice in Workspace B");

    // Sign in ONCE -> single global bearer session token.
    let issued = h
        .identity_service
        .login(&LoginInput {
            login: "alice@example.test".to_owned(),
            password: "alice-secret-pass".to_owned(),
            session: "bearer".to_owned(),
        })
        .await
        .expect("login alice globally");
    let token = issued.token.as_str();

    // Host A write succeeds (admin role has issues.write).
    let (st_write_a, _, body_write_a) = send(
        &h.router,
        "POST",
        "/api/issues",
        Some(HOST_ALPHA),
        Some(token),
        Some(json!({ "slug": "alice-alpha-write", "title": "Created By Alice" })),
    )
    .await;
    assert!(
        st_write_a.is_success(),
        "Alice write on Host A should succeed, got {st_write_a}: {body_write_a}"
    );

    // Host B write with the SAME token fails with 403 forbidden (viewer lacks issues.write).
    let (st_write_b, ct_write_b, body_write_b) = send(
        &h.router,
        "POST",
        "/api/issues",
        Some(HOST_BETA),
        Some(token),
        Some(json!({ "slug": "alice-beta-blocked", "title": "Blocked Write" })),
    )
    .await;
    assert_eq!(
        st_write_b,
        StatusCode::FORBIDDEN,
        "Alice write on Host B must return 403, got {st_write_b}: {body_write_b}"
    );
    assert_sanitized_problem(st_write_b, &ct_write_b, &body_write_b, "forbidden");

    // Host B read with the SAME token succeeds (viewer has issues.read).
    let (st_read_b, _, body_read_b) = send(
        &h.router,
        "GET",
        "/api/issues",
        Some(HOST_BETA),
        Some(token),
        None,
    )
    .await;
    assert_eq!(
        st_read_b,
        StatusCode::OK,
        "Alice read on Host B must succeed, got {st_read_b}: {body_read_b}"
    );
    assert!(
        !body_read_b.contains("alice-alpha-write"),
        "Host B list leaked Host A issue: {body_read_b}"
    );

    // Revoke Alice's membership in Workspace A ONLY (revoked_at = NOW()).
    {
        let client = h.pool.get().await.expect("conn for membership revoke");
        let updated = client
            .execute(
                "UPDATE workspace_member SET revoked_at = NOW() \
                 WHERE tenant_id = $1::text::uuid AND user_id = $2::text::uuid",
                &[&TENANT_ALPHA, &alice_uuid],
            )
            .await
            .expect("revoke Alice membership in Workspace A");
        assert_eq!(updated, 1, "expected 1 workspace_member row revoked");
    }

    // Host A calls immediately reject with 403 forbidden.
    for (method, path) in [("GET", "/api/issues"), ("GET", "/api/workspace/whoami")] {
        let (st_rev, ct_rev, body_rev) =
            send(&h.router, method, path, Some(HOST_ALPHA), Some(token), None).await;
        assert_eq!(
            st_rev,
            StatusCode::FORBIDDEN,
            "revoked Workspace A call {method} {path} must return 403, got {st_rev}: {body_rev}"
        );
        assert_sanitized_problem(st_rev, &ct_rev, &body_rev, "forbidden");
    }

    // Host B calls STILL succeed with the exact same global session token!
    let (st_b_after, _, body_b_after) = send(
        &h.router,
        "GET",
        "/api/issues",
        Some(HOST_BETA),
        Some(token),
        None,
    )
    .await;
    assert_eq!(
        st_b_after,
        StatusCode::OK,
        "Workspace B read must STILL succeed after Workspace A revocation: {body_b_after}"
    );
    let (st_who_b, _, body_who_b) = send(
        &h.router,
        "GET",
        "/api/workspace/whoami",
        Some(HOST_BETA),
        Some(token),
        None,
    )
    .await;
    assert_eq!(
        st_who_b,
        StatusCode::OK,
        "Workspace B whoami must STILL succeed: {body_who_b}"
    );
    let who_json: Value = serde_json::from_str(&body_who_b).unwrap();
    assert_eq!(who_json["data"]["tenantId"], TENANT_BETA);
    assert_eq!(who_json["data"]["host"], HOST_BETA);
}

// Test 5: MemoryStore (for_tenant) & TenantBucket isolate keys, channels, and
// objects across Tenant A vs Tenant B and reject delimiter/traversal inputs.
#[tokio::test]
async fn test_5_memory_store_and_bucket_non_interference() {
    let h = setup_base_harness().await;

    let tc_alpha = TenantContext::for_test(TENANT_ALPHA, Some(HOST_ALPHA.to_owned()));
    let tc_beta = TenantContext::for_test(TENANT_BETA, Some(HOST_BETA.to_owned()));

    // 5a. MemoryStore isolation (counters, claims, pub/sub) + delimiter rejection.
    let base_store: Arc<dyn MemoryStore> = Arc::new(InProcessMemoryStore::new("cache"));
    let store_a = for_tenant(Arc::clone(&base_store), tc_alpha.clone()).expect("alpha store");
    let store_b = for_tenant(Arc::clone(&base_store), tc_beta.clone()).expect("beta store");

    let key = MemoryRef::new("rate", "rate:login");
    let ttl = Duration::from_secs(60);
    assert_eq!(store_a.increment(&key, ttl).await.unwrap(), 1);
    assert_eq!(store_a.increment(&key, ttl).await.unwrap(), 2);
    assert_eq!(store_b.count(&key).await.unwrap(), 0);
    assert_eq!(store_b.increment(&key, ttl).await.unwrap(), 1);
    assert_eq!(store_a.count(&key).await.unwrap(), 2);

    let lock = MemoryRef::new("lock", "lock:deploy");
    assert!(store_a.claim(&lock, ttl).await.unwrap());
    assert!(!store_a.claim(&lock, ttl).await.unwrap());
    assert!(store_b.claim(&lock, ttl).await.unwrap());

    let chan = MemoryRef::new("events", "events:issue");
    let rx_a: Arc<Mutex<Vec<Vec<u8>>>> = Arc::new(Mutex::new(Vec::new()));
    let rx_b: Arc<Mutex<Vec<Vec<u8>>>> = Arc::new(Mutex::new(Vec::new()));
    let rx_a_cb = Arc::clone(&rx_a);
    let rx_b_cb = Arc::clone(&rx_b);
    let _sub_a = store_a
        .subscribe(&chan, Arc::new(move |m| rx_a_cb.lock().unwrap().push(m.to_vec())))
        .await
        .unwrap();
    let _sub_b = store_b
        .subscribe(&chan, Arc::new(move |m| rx_b_cb.lock().unwrap().push(m.to_vec())))
        .await
        .unwrap();
    store_a.publish(&chan, b"alpha-msg").await.unwrap();
    store_b.publish(&chan, b"beta-msg").await.unwrap();
    assert_eq!(*rx_a.lock().unwrap(), vec![b"alpha-msg".to_vec()]);
    assert_eq!(*rx_b.lock().unwrap(), vec![b"beta-msg".to_vec()]);

    for bad_seg in ["", "a:b", "a*b", "a?b", "a@b", "a\\b", "../escape"] {
        if bad_seg.contains(':') || bad_seg.contains('*') || bad_seg.contains('?') || bad_seg.contains('@') || bad_seg.contains('\\') || bad_seg.is_empty() {
            assert!(
                check_segment(bad_seg).is_err(),
                "check_segment must reject {bad_seg:?}"
            );
        }
        assert!(
            TenantContext::restore_for_worker(bad_seg).is_err(),
            "TenantContext::restore_for_worker must reject {bad_seg:?}"
        );
    }

    // 5b. TenantBucket isolation + traversal rejection (../, /etc/passwd, etc.).
    let backing = InMemoryBucket::new("uploads");
    let bucket_a = TenantBucket::new(backing.clone(), tc_alpha).expect("bucket A");
    let bucket_b = TenantBucket::new(backing.clone(), tc_beta).expect("bucket B");

    bucket_a
        .put("docs/note.txt", BucketBody::full("alpha-secret"), PutOptions::default())
        .await
        .unwrap();
    bucket_b
        .put("docs/note.txt", BucketBody::full("beta-secret"), PutOptions::default())
        .await
        .unwrap();
    bucket_a
        .put("only-alpha.bin", BucketBody::full("private"), PutOptions::default())
        .await
        .unwrap();

    assert_eq!(
        bucket_a.get("docs/note.txt").await.unwrap().bytes().await.unwrap(),
        b"alpha-secret"
    );
    assert_eq!(
        bucket_b.get("docs/note.txt").await.unwrap().bytes().await.unwrap(),
        b"beta-secret"
    );
    assert!(bucket_b.head("only-alpha.bin").await.unwrap().is_none());
    assert!(matches!(
        bucket_b.get("only-alpha.bin").await,
        Err(BucketError::NotFound { .. })
    ));

    let listed_b: Vec<String> = bucket_b
        .list(ListOptions::default())
        .await
        .unwrap()
        .objects
        .into_iter()
        .map(|o| o.name)
        .collect();
    assert_eq!(listed_b, vec!["docs/note.txt"]);

    for bad_path in [
        "../",
        "../beta/docs/note.txt",
        "/etc/passwd",
        "docs/../only-alpha.bin",
        "docs//note.txt",
        "docs\\note.txt",
        "",
    ] {
        assert!(
            matches!(
                bucket_a.put(bad_path, BucketBody::full("x"), PutOptions::default()).await,
                Err(BucketError::InvalidName(_))
            ),
            "TenantBucket::put must reject {bad_path:?}"
        );
        assert!(
            matches!(bucket_a.get(bad_path).await, Err(BucketError::InvalidName(_))),
            "TenantBucket::get must reject {bad_path:?}"
        );
        assert!(
            matches!(bucket_a.head(bad_path).await, Err(BucketError::InvalidName(_))),
            "TenantBucket::head must reject {bad_path:?}"
        );
        assert!(
            matches!(bucket_a.delete(bad_path).await, Err(BucketError::InvalidName(_))),
            "TenantBucket::delete must reject {bad_path:?}"
        );
    }

    // 5c. End-to-end Axum route using deps.bucket_for and deps.memory_store_for
    // with an authenticated user who is an active member of both workspaces.
    let pw_hash = hash_password(
        "member-pass-5",
        Argon2Params {
            memory_kib: 64,
            iterations: 1,
            parallelism: 1,
        },
    )
    .expect("hash password");
    let member = h
        .identity_store
        .create_user(NewUser {
            login: "member5@example.test".to_owned(),
            name: "Member Five".to_owned(),
            password_hash: pw_hash,
            at: h.now,
        })
        .await
        .expect("create member5");
    let member_uuid = parse_uuid(&member.id)
        .expect("parse member5 uuid")
        .hyphenated()
        .to_string();
    {
        let client = h.pool.get().await.expect("pool conn for member5");
        for ws in [TENANT_ALPHA, TENANT_BETA] {
            client
                .execute(
                    "INSERT INTO workspace_member (tenant_id, user_id, created_at, revoked_at) \
                     VALUES ($1::text::uuid, $2::text::uuid, NOW(), NULL)",
                    &[&ws, &member_uuid],
                )
                .await
                .expect("seed member5 workspace_member");
        }
    }
    let member_session = h
        .identity_service
        .login(&LoginInput {
            login: "member5@example.test".to_owned(),
            password: "member-pass-5".to_owned(),
            session: "bearer".to_owned(),
        })
        .await
        .expect("login member5");

    for (host, expected_tid) in [(HOST_ALPHA, TENANT_ALPHA), (HOST_BETA, TENANT_BETA)] {
        let (st, _, body) = send(
            &h.router,
            "GET",
            "/api/workspace/whoami",
            Some(host),
            Some(&member_session.token),
            None,
        )
        .await;
        assert_eq!(st, StatusCode::OK, "whoami on {host}: {body}");
        let v: Value = serde_json::from_str(&body).unwrap();
        assert_eq!(v["data"]["tenantId"], expected_tid);
        assert_eq!(v["data"]["bucketPrefix"], format!("tenants/{expected_tid}/"));
        assert_eq!(v["data"]["cacheValue"], format!("cache@{expected_tid}=1"));
    }
}

// Test 6: Declared @query with :tenant(i) returns only active tenant's rows on
// Postgres; @queue enqueue stamps tenant_id and claim returns single-tenant
// batches with restored TenantContext (claim.tenant_id == Some(tenant_a)).
#[tokio::test]
async fn test_6_declared_query_tenant_mark_and_queue_tenant_restoration() {
    let h = setup_base_harness().await;
    let tc_alpha = TenantContext::for_test(TENANT_ALPHA, Some(HOST_ALPHA.to_owned()));
    let tc_beta = TenantContext::for_test(TENANT_BETA, Some(HOST_BETA.to_owned()));

    // Seed identical slug "query-slug" in both Tenant A and Tenant B via generated ORM.
    let id_a = seed_issue_via_orm(&h.pool, &tc_alpha, "query-slug", "Query Alpha Title").await;
    let id_b = seed_issue_via_orm(&h.pool, &tc_beta, "query-slug", "Query Beta Title").await;

    let params = db::IssuesBySlugParams {
        slug: "query-slug".to_owned(),
    };

    // 6a. Declared @query without tenant fails closed with Error::NoTenant.
    {
        let mut conn = h.pool.get().await.expect("conn for no-tenant query");
        let tx = conn.transaction().await.expect("tx no-tenant query");
        let repos = db::orm::postgres::Repositories::new(&tx).expect("repos");
        let err = repos.queries().issues_by_slug(&params).await;
        assert!(
            matches!(err, Err(db::orm::Error::NoTenant(_))),
            "declared query with :tenant(i) must fail closed without tenant, got: {err:?}"
        );
        tx.rollback().await.unwrap();
    }

    // Declared @query with Tenant A sees ONLY Alpha; with Tenant B sees ONLY Beta.
    {
        let mut conn = h.pool.get().await.expect("conn for alpha query");
        let tx = conn.transaction().await.expect("tx alpha query");
        let repos_a = db::orm::postgres::Repositories::new(&tx)
            .expect("repos A")
            .with_tenant(tc_alpha.clone());
        let rows_a = repos_a
            .queries()
            .issues_by_slug(&params)
            .await
            .expect("issues_by_slug Alpha");
        assert_eq!(rows_a.len(), 1, "expected 1 Alpha row, got: {rows_a:?}");
        assert_eq!(rows_a[0].title, "Query Alpha Title");
        tx.commit().await.unwrap();
    }
    {
        let mut conn = h.pool.get().await.expect("conn for beta query");
        let tx = conn.transaction().await.expect("tx beta query");
        let repos_b = db::orm::postgres::Repositories::new(&tx)
            .expect("repos B")
            .with_tenant(tc_beta.clone());
        let rows_b = repos_b
            .queries()
            .issues_by_slug(&params)
            .await
            .expect("issues_by_slug Beta");
        assert_eq!(rows_b.len(), 1, "expected 1 Beta row, got: {rows_b:?}");
        assert_eq!(rows_b[0].title, "Query Beta Title");
        tx.commit().await.unwrap();
    }

    // 6b. @tenantScoped @queue enqueue stamps tenant_id and claim restores TenantContext
    // without mixing Tenant A and Tenant B rows in a single batch.
    let queue_def = QueueDefinition::parse(db::ISSUE_JOB_QUEUE).expect("parse ISSUE_JOB_QUEUE");
    assert!(queue_def.tenant_scoped, "IssueJob queue must be tenant_scoped");

    let msg_a = db::IssueJob {
        issue_id: id_a,
        note: "alpha-job".to_owned(),
    };
    let msg_b = db::IssueJob {
        issue_id: id_b,
        note: "beta-job".to_owned(),
    };

    // Enqueue without tenant fails closed.
    {
        let mut conn = h.pool.get().await.expect("conn for no-tenant enqueue");
        let tx = conn.transaction().await.expect("tx no-tenant enqueue");
        let repos = db::orm::postgres::Repositories::new(&tx).expect("repos");
        let res = repos.enqueue(&queue_def, &msg_a).await;
        assert!(
            matches!(res, Err(QueueError::Failed(_))),
            "enqueue on @tenantScoped queue without tenant must fail closed, got: {res:?}"
        );
        tx.rollback().await.unwrap();
    }

    // Enqueue inside Tenant A (sets tenant_id = TENANT_ALPHA) and Tenant B (TENANT_BETA).
    {
        let mut conn = h.pool.get().await.expect("conn for alpha enqueue");
        let tx = conn.transaction().await.expect("tx alpha enqueue");
        let repos_a = db::orm::postgres::Repositories::new(&tx)
            .expect("repos A")
            .with_tenant(tc_alpha.clone());
        // Ensure a tenant-scoped ORM tx sets app.tenant_id or enqueue_in_tenant sets it cleanly.
        repos_a
            .enqueue(&queue_def, &msg_a)
            .await
            .expect("enqueue Alpha IssueJob under NOBYPASSRLS");
        tx.commit().await.unwrap();
    }
    {
        let mut conn = h.pool.get().await.expect("conn for beta enqueue");
        let tx = conn.transaction().await.expect("tx beta enqueue");
        db::enqueue_issue_job_in_tenant(&tx, &msg_b, &tc_beta)
            .await
            .expect("enqueue Beta IssueJob under NOBYPASSRLS");
        tx.commit().await.unwrap();
    }

    // Claim batch with n=10: MUST NOT mix Tenant A and Tenant B in one batch!
    let pg_queue = PostgresQueue::<db::IssueJob>::new(h.pool.clone(), queue_def);
    let lease = Duration::from_secs(30);

    let batch_one = pg_queue
        .claim(10, lease)
        .await
        .expect("claim batch one under NOBYPASSRLS");
    assert_eq!(
        batch_one.len(),
        1,
        "claim(10) must NOT mix Tenant A and Tenant B in one batch, got: {batch_one:?}"
    );
    assert_eq!(batch_one[0].message.note, "alpha-job");
    assert_eq!(batch_one[0].tenant_id.as_deref(), Some(TENANT_ALPHA));
    let restored_a = batch_one[0]
        .tenant_context()
        .expect("valid tenant context")
        .expect("restored tenant context");
    assert_eq!(restored_a.tenant_id(), TENANT_ALPHA);
    assert_eq!(restored_a.resolved_from(), ResolvedFrom::Worker);
    pg_queue
        .complete(&batch_one[0].id, &batch_one[0].token)
        .await
        .expect("complete Alpha job");

    let batch_two = pg_queue
        .claim(10, lease)
        .await
        .expect("claim batch two under NOBYPASSRLS");
    assert_eq!(
        batch_two.len(),
        1,
        "second claim must return Tenant B job alone, got: {batch_two:?}"
    );
    assert_eq!(batch_two[0].message.note, "beta-job");
    assert_eq!(batch_two[0].tenant_id.as_deref(), Some(TENANT_BETA));
    let restored_b = batch_two[0]
        .tenant_context()
        .expect("valid tenant context")
        .expect("restored tenant context");
    assert_eq!(restored_b.tenant_id(), TENANT_BETA);
    assert_eq!(restored_b.resolved_from(), ResolvedFrom::Worker);
    pg_queue
        .complete(&batch_two[0].id, &batch_two[0].token)
        .await
        .expect("complete Beta job");
}

async fn send_keyed(
    router: &axum::Router,
    host: &str,
    bearer: &str,
    key: &str,
    body: Value,
) -> (StatusCode, Option<String>, String) {
    let req = Request::builder()
        .method("POST")
        .uri("/api/issues")
        .header("host", host)
        .header("authorization", format!("Bearer {bearer}"))
        .header("content-type", "application/json")
        .header("idempotency-key", key)
        .body(Body::from(body.to_string()))
        .expect("build keyed request");
    let resp = router.clone().oneshot(req).await.expect("oneshot router");
    let status = resp.status();
    let replay = resp
        .headers()
        .get("idempotent-replay")
        .and_then(|v| v.to_str().ok())
        .map(str::to_owned);
    let bytes = resp
        .into_body()
        .collect()
        .await
        .expect("collect body")
        .to_bytes();
    (status, replay, String::from_utf8_lossy(&bytes).into_owned())
}

async fn rows_in_tenant(pool: &Pool, tenant: &str, sql: &str) -> Vec<String> {
    let mut conn = pool.get().await.expect("pool conn");
    let tx = conn.transaction().await.expect("tx");
    tx.execute("SELECT set_config('app.tenant_id', $1, true)", &[&tenant])
        .await
        .expect("set tenant");
    let rows = tx.query(sql, &[]).await.expect("query in tenant");
    tx.commit().await.expect("commit");
    rows.iter().map(|row| row.get::<_, String>(0)).collect()
}

fn items_of(body: &str) -> Vec<Value> {
    let parsed: Value = serde_json::from_str(body).expect("list json");
    let data = &parsed["data"];
    data.get("items")
        .and_then(Value::as_array)
        .or_else(|| data.as_array())
        .cloned()
        .unwrap_or_else(|| panic!("no list in {body}"))
}

// Test 7 (#1122): the idempotency keys table is tenant-scoped under
// defaultScoped; a retry at a tenant is replayed, and the same key at
// another tenant runs, and is kept, apart.
#[tokio::test]
async fn test_7_idempotency_keys_kept_apart_by_tenant() {
    let h = setup_harness().await;
    let pool = role_pool_max_one();
    assert_eq!(api::IDEMPOTENCY_TABLE.tenant, Some("tenant_id"));
    let body = json!({ "slug": "idem-slug", "title": "Idempotent Issue" });

    let (st1, replay1, body1) =
        send_keyed(&h.router, HOST_ALPHA, &h.ops_token, "same-key-both-tenants", body.clone()).await;
    assert!(st1.is_success(), "first keyed create failed ({st1}): {body1}");
    assert_eq!(replay1, None);
    let id1 = serde_json::from_str::<Value>(&body1).unwrap()["data"]["id"].clone();

    let (st2, replay2, body2) =
        send_keyed(&h.router, HOST_ALPHA, &h.ops_token, "same-key-both-tenants", body.clone()).await;
    assert!(st2.is_success(), "keyed retry failed ({st2}): {body2}");
    assert_eq!(replay2.as_deref(), Some("true"), "retry not replayed: {body2}");
    assert_eq!(serde_json::from_str::<Value>(&body2).unwrap()["data"]["id"], id1);

    let (st3, replay3, body3) =
        send_keyed(&h.router, HOST_BETA, &h.ops_token, "same-key-both-tenants", body.clone()).await;
    assert!(st3.is_success(), "keyed create at Beta failed ({st3}): {body3}");
    assert_eq!(replay3, None, "Beta's call was replayed from Alpha's key: {body3}");
    let id3 = serde_json::from_str::<Value>(&body3).unwrap()["data"]["id"].clone();
    assert_ne!(id3, id1);

    let keys_sql = "SELECT tenant_id::text || ':' || state FROM idempotency_key";
    assert_eq!(
        rows_in_tenant(&pool, TENANT_ALPHA, keys_sql).await,
        vec![format!("{TENANT_ALPHA}:done")]
    );
    assert_eq!(
        rows_in_tenant(&pool, TENANT_BETA, keys_sql).await,
        vec![format!("{TENANT_BETA}:done")]
    );
}

// Test 8 (#1123): an API's table operations over the @tenantMembers table
// take the tenant from the request.
#[tokio::test]
async fn test_8_members_table_operations_keep_to_the_request_tenant() {
    let base = setup_base_harness().await;
    let h = setup_harness().await;
    let pool = role_pool_max_one();

    let pw_hash = hash_password(
        "newcomer-password-123",
        Argon2Params {
            memory_kib: 64,
            iterations: 1,
            parallelism: 1,
        },
    )
    .expect("hash password");
    let newcomer = base
        .identity_store
        .create_user(NewUser {
            login: "newcomer@example.test".to_owned(),
            name: "Newcomer".to_owned(),
            password_hash: pw_hash,
            at: base.now,
        })
        .await
        .expect("create newcomer");
    let newcomer_id = parse_uuid(&newcomer.id)
        .expect("parse newcomer uuid")
        .hyphenated()
        .to_string();

    let (st_add, _, body_add) = send(
        &h.router,
        "POST",
        "/api/members",
        Some(HOST_ALPHA),
        Some(&h.ops_token),
        Some(json!({ "userId": newcomer_id })),
    )
    .await;
    assert!(st_add.is_success(), "add member failed ({st_add}): {body_add}");
    let membership = serde_json::from_str::<Value>(&body_add).unwrap()["data"]["id"]
        .as_str()
        .expect("membership id")
        .to_owned();
    let membership_uuid = parse_uuid(&membership)
        .expect("parse membership uuid")
        .hyphenated()
        .to_string();

    // The row holds the request's tenant.
    let written = rows_in_tenant(
        &pool,
        TENANT_ALPHA,
        &format!("SELECT tenant_id::text FROM workspace_member WHERE id = '{membership_uuid}'::uuid"),
    )
    .await;
    assert_eq!(written, vec![TENANT_ALPHA.to_owned()]);

    // Each tenant's list holds its own memberships alone.
    for (host, tenant, holds) in [(HOST_ALPHA, TENANT_ALPHA, true), (HOST_BETA, TENANT_BETA, false)] {
        let (st, _, body) = send(&h.router, "GET", "/api/members", Some(host), Some(&h.ops_token), None).await;
        assert!(st.is_success(), "list members at {host} failed ({st}): {body}");
        let items = items_of(&body);
        let ids: Vec<&str> = items.iter().filter_map(|m| m["id"].as_str()).collect();
        assert_eq!(ids.contains(&membership.as_str()), holds, "{host}'s list: {body}");
        let rows = rows_in_tenant(
            &pool,
            tenant,
            &format!("SELECT id::text FROM workspace_member WHERE tenant_id = '{tenant}'::uuid"),
        )
        .await;
        assert_eq!(items.len(), rows.len(), "{host}'s list is not its tenant's rows: {body}");
    }

    // Another tenant's membership is not there to end.
    let (st_cross, _, body_cross) = send(
        &h.router,
        "PATCH",
        &format!("/api/members/{membership}"),
        Some(HOST_BETA),
        Some(&h.ops_token),
        Some(json!({ "revokedAt": "2026-12-10T00:00:00Z" })),
    )
    .await;
    assert_eq!(st_cross, StatusCode::NOT_FOUND, "cross-tenant update: {body_cross}");
    let still = rows_in_tenant(
        &pool,
        TENANT_ALPHA,
        &format!("SELECT COALESCE(revoked_at::text, 'active') FROM workspace_member WHERE id = '{membership_uuid}'::uuid"),
    )
    .await;
    assert_eq!(still, vec!["active".to_owned()]);

    let (st_end, _, body_end) = send(
        &h.router,
        "PATCH",
        &format!("/api/members/{membership}"),
        Some(HOST_ALPHA),
        Some(&h.ops_token),
        Some(json!({ "revokedAt": "2026-12-10T00:00:00Z" })),
    )
    .await;
    assert!(st_end.is_success(), "end membership failed ({st_end}): {body_end}");
    let ended = rows_in_tenant(
        &pool,
        TENANT_ALPHA,
        &format!("SELECT COALESCE(revoked_at::text, 'active') FROM workspace_member WHERE id = '{membership_uuid}'::uuid"),
    )
    .await;
    assert_ne!(ended, vec!["active".to_owned()]);
}

`
