package rustgen

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/loader/identity"
	"github.com/parable-work/superschematic/internal/loader/tenancy"
	"github.com/parable-work/superschematic/internal/sqlmigrate"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
)

func multiTenantDBSchema(t *testing.T, withRowFeatures bool) *ir.Schema {
	t.Helper()
	s := ir.NewSchema("saas-db", ir.SchemaKindDB)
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
		Tenant: &ir.TenantDef{HostField: "host"},
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: uuidRef, Required: true, Key: true},
			{Name: "host", TypeRef: strRef, Required: true, Unique: true},
			{Name: "name", TypeRef: strRef, Required: true},
		},
	}
	s.Types["WorkspaceMember"] = &ir.TypeDef{
		Name:          "WorkspaceMember",
		Role:          ir.RoleDBTable,
		TenantMembers: &ir.TenantMembersDef{},
	}
	s.Types["User"] = &ir.TypeDef{
		Name:         "User",
		Role:         ir.RoleDBTable,
		User:         &ir.UserTrait{Login: "email"},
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

	project := &ir.TypeDef{
		Name:         "Project",
		Role:         ir.RoleDBTable,
		TenantScoped: true,
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: uuidRef, Required: true, Key: true},
			{Name: "slug", TypeRef: strRef, Required: true, Unique: true},
			{Name: "title", TypeRef: strRef, Required: true},
		},
	}
	if withRowFeatures {
		project.RowReferences = &ir.RowReferencesDef{Tables: []string{"Task"}}
		project.Attachments = &ir.AttachmentsDef{Released: "AttachmentReleased"}
		project.Searchable = &ir.SearchableDef{Title: "title", Queue: "SearchIndexing"}

		s.Types[ir.RowReferencesTypeName("Project")] = &ir.TypeDef{
			Name:         ir.RowReferencesTypeName("Project"),
			Role:         ir.RoleDBTable,
			TenantScoped: true,
			RowTable:     &ir.RowTable{Feature: ir.OriginReferences, Row: "Project", RowField: "project"},
			Fields: []*ir.FieldDef{
				{Name: "id", TypeRef: uuidRef, Required: true, Key: true},
				{Name: "project", TypeRef: ir.TypeRef{Name: "Project"}, Required: true, Relation: &ir.RelationDef{Type: "Project"}},
			},
		}
		s.Types[ir.AttachmentsTypeName("Project")] = &ir.TypeDef{
			Name:         ir.AttachmentsTypeName("Project"),
			Role:         ir.RoleDBTable,
			TenantScoped: true,
			RowTable:     &ir.RowTable{Feature: ir.OriginAttachments, Row: "Project", RowField: "project"},
			Fields: []*ir.FieldDef{
				{Name: "id", TypeRef: uuidRef, Required: true, Key: true},
				{Name: "project", TypeRef: ir.TypeRef{Name: "Project"}, Required: true, Relation: &ir.RelationDef{Type: "Project"}},
				{Name: ir.AttExtractedField, TypeRef: strRef},
				{Name: ir.AttStateField, TypeRef: strRef, Required: true},
			},
		}
		s.Types[ir.SearchIndexTypeName] = &ir.TypeDef{
			Name:         ir.SearchIndexTypeName,
			Role:         ir.RoleDBTable,
			TenantScoped: true,
			SearchIndex:  true,
			Fields: []*ir.FieldDef{
				{Name: "id", TypeRef: uuidRef, Required: true, Key: true},
			},
		}
		s.Types["AttachmentReleased"] = &ir.TypeDef{
			Name:         "AttachmentReleased",
			Role:         ir.RoleDBTable,
			TenantScoped: true,
			Queue:        &ir.QueueDef{},
			Fields: []*ir.FieldDef{
				{Name: "fileId", TypeRef: uuidRef, Required: true},
			},
		}
		s.Types["SearchIndexing"] = &ir.TypeDef{
			Name:         "SearchIndexing",
			Role:         ir.RoleDBTable,
			TenantScoped: true,
			Queue:        &ir.QueueDef{},
			Fields: []*ir.FieldDef{
				{Name: "rowId", TypeRef: uuidRef, Required: true},
			},
		}
	}
	s.Types["Project"] = project

	s.Types["Task"] = &ir.TypeDef{
		Name:         "Task",
		Role:         ir.RoleDBTable,
		TenantScoped: true,
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: uuidRef, Required: true, Key: true},
			{Name: "project", TypeRef: ir.TypeRef{Name: "Project"}, Required: true, Relation: &ir.RelationDef{Type: "Project", OnDelete: "CASCADE"}},
			{Name: "label", TypeRef: strRef, Required: true},
		},
	}

	s.Types["ProjectsBySlugParams"] = &ir.TypeDef{
		Name: "ProjectsBySlugParams",
		Role: ir.RoleEmbeddedStruct,
		Fields: []*ir.FieldDef{
			{Name: "slug", TypeRef: strRef, Required: true},
		},
	}
	s.Types["ProjectSummaryRow"] = &ir.TypeDef{
		Name: "ProjectSummaryRow",
		Role: ir.RoleEmbeddedStruct,
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: uuidRef, Required: true},
			{Name: "slug", TypeRef: strRef, Required: true},
			{Name: "title", TypeRef: strRef, Required: true},
		},
	}
	s.Types["ProjectsBySlug"] = &ir.TypeDef{
		Name: "ProjectsBySlug",
		Role: ir.RoleQuery,
		Query: &ir.QueryDef{
			Name:   "projectsBySlug",
			Params: "ProjectsBySlugParams",
			Row:    "ProjectSummaryRow",
			SQL:    "SELECT p.id, p.slug, p.title FROM project p WHERE :tenant(p) AND p.slug = :slug ORDER BY p.id",
		},
	}

	s.Types["TaskJob"] = &ir.TypeDef{
		Name:         "TaskJob",
		Role:         ir.RoleDBTable,
		TenantScoped: true,
		Queue:        &ir.QueueDef{},
		Fields: []*ir.FieldDef{
			{Name: "taskId", TypeRef: uuidRef, Required: true},
			{Name: "note", TypeRef: strRef, Required: true},
		},
	}

	identity.Expand(s, identity.Options{})
	tenancy.Expand(s)
	tenancy.ExpandPostVerify(s)
	return s
}

func extractRustRawString(t *testing.T, literal string) string {
	t.Helper()
	idx := strings.IndexByte(literal, '"')
	if idx < 0 {
		t.Fatalf("not a Rust raw string literal: %q", literal)
	}
	hashes := strings.Count(literal[:idx], "#")
	suffix := `"` + strings.Repeat("#", hashes)
	if !strings.HasSuffix(literal, suffix) {
		t.Fatalf("malformed Rust raw string literal suffix: %q", literal)
	}
	return literal[idx+1 : len(literal)-len(suffix)]
}

func TestTenancyORMDefinitionsAndIdentity(t *testing.T) {
	schema := multiTenantDBSchema(t, true)
	output, err := Generate(schema, Options{SchemaName: "saas-db", SQLite: true})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if !output.HasTenancy || output.ORM == nil || !output.ORM.HasTenancy {
		t.Fatalf("expected HasTenancy on output and ORM, got output=%v orm=%v", output.HasTenancy, output.ORM)
	}

	// Verify both Postgres and SQLite JSON definitions.
	for _, dialect := range []struct {
		name    string
		literal string
		pgOnly  bool
	}{
		{"postgres", output.ORM.Postgres, true},
		{"sqlite", output.ORM.SQLite, false},
	} {
		raw := extractRustRawString(t, dialect.literal)
		var def map[string]any
		if err := json.Unmarshal([]byte(raw), &def); err != nil {
			t.Fatalf("unmarshal %s definition: %v", dialect.name, err)
		}
		tables := map[string]map[string]any{}
		for _, item := range def["tables"].([]any) {
			tm := item.(map[string]any)
			tables[tm["name"].(string)] = tm
		}
		for _, scoped := range []string{"Project", "Task", "UserRoleGrant"} {
			tm := tables[scoped]
			if tm == nil {
				t.Fatalf("%s: missing table %s", dialect.name, scoped)
			}
			if tm["tenantScoped"] != true {
				t.Errorf("%s: %s.tenantScoped = %v, want true", dialect.name, scoped, tm["tenantScoped"])
			}
			if tm["tenantColumn"] != "tenant_id" {
				t.Errorf("%s: %s.tenantColumn = %v, want tenant_id", dialect.name, scoped, tm["tenantColumn"])
			}
			stmts := tm["statements"].(map[string]any)
			for _, key := range []string{"tenantColumn", "tenantCondition", "tenantAnd"} {
				if v, _ := stmts[key].(string); v == "" {
					t.Errorf("%s: %s.statements.%s missing", dialect.name, scoped, key)
				}
			}
			if dialect.pgOnly {
				for _, key := range []string{"tenantSetLocal", "tenantBypassLocal"} {
					if v, _ := stmts[key].(string); v == "" {
						t.Errorf("%s: %s.statements.%s missing", dialect.name, scoped, key)
					}
				}
			}
		}
		for _, nonScoped := range []string{"Workspace", "WorkspaceMember", "User", "UserRole"} {
			tm := tables[nonScoped]
			if tm == nil {
				t.Fatalf("%s: missing table %s", dialect.name, nonScoped)
			}
			if _, ok := tm["tenantScoped"]; ok {
				t.Errorf("%s: %s should omit tenantScoped", dialect.name, nonScoped)
			}
		}

		// Searchable tenant_scoped flag.
		projSearch := tables["Project"]["searchable"].(map[string]any)
		if projSearch["tenantScoped"] != true {
			t.Errorf("%s: Project.searchable.tenantScoped = %v, want true", dialect.name, projSearch["tenantScoped"])
		}

		// References and attachments holder tenant_scoped flags.
		refs := def["references"].(map[string]any)["holders"].(map[string]any)["Project"].(map[string]any)
		if refs["tenantScoped"] != true {
			t.Errorf("%s: references.holders.Project.tenantScoped = %v, want true", dialect.name, refs["tenantScoped"])
		}
		atts := def["attachments"].(map[string]any)["holders"].(map[string]any)["Project"].(map[string]any)
		if atts["tenantScoped"] != true {
			t.Errorf("%s: attachments.holders.Project.tenantScoped = %v, want true", dialect.name, atts["tenantScoped"])
		}

		// Query tenant marks.
		queries := def["queries"].([]any)
		if len(queries) != 1 {
			t.Fatalf("%s: queries len = %d, want 1", dialect.name, len(queries))
		}
		qm := queries[0].(map[string]any)
		marks := qm["tenant"].([]any)
		if len(marks) != 1 {
			t.Fatalf("%s: query tenant marks = %v, want 1", dialect.name, marks)
		}
		mark := marks[0].(map[string]any)
		if mark["alias"] != "p" || mark["table"] != "Project" || mark["column"] != `p."tenant_id"` {
			t.Errorf("%s: unexpected query tenant mark: %+v", dialect.name, mark)
		}
	}

	// Verify @tenantScoped queue descriptor.
	foundTaskJob := false
	for _, q := range output.WrittenQueues() {
		if q.Name != "TaskJob" {
			continue
		}
		foundTaskJob = true
		if !q.Descriptor.TenantScoped {
			t.Errorf("TaskJob queue descriptor TenantScoped = false, want true")
		}
		raw := extractRustRawString(t, q.Literal)
		var qd map[string]any
		if err := json.Unmarshal([]byte(raw), &qd); err != nil {
			t.Fatalf("unmarshal TaskJob descriptor: %v", err)
		}
		if qd["tenantScoped"] != true {
			t.Errorf("TaskJob JSON tenantScoped = %v, want true", qd["tenantScoped"])
		}
	}
	if !foundTaskJob {
		t.Fatalf("TaskJob queue missing from WrittenQueues")
	}

	// Verify IDENTITY_DESCRIPTOR carries tenancy metadata and roleGrant tenant column.
	if output.IdentityDescriptor == "" {
		t.Fatalf("expected IdentityDescriptor to be populated")
	}
	identRaw := extractRustRawString(t, output.IdentityDescriptor)
	var ident map[string]any
	if err := json.Unmarshal([]byte(identRaw), &ident); err != nil {
		t.Fatalf("unmarshal IdentityDescriptor: %v", err)
	}
	if ident["tenancy"] == nil {
		t.Errorf("IDENTITY_DESCRIPTOR missing tenancy section: %s", identRaw)
	}
	roleGrant := ident["roleGrant"].(map[string]any)["columns"].(map[string]any)
	if roleGrant["tenant"] != "tenant_id" {
		t.Errorf("IDENTITY_DESCRIPTOR roleGrant.columns.tenant = %v, want tenant_id", roleGrant["tenant"])
	}

	// Verify generated orm.rs and queues.rs expose tenant builder and enqueue wrappers.
	dir := t.TempDir()
	if err := WriteTypes(output, dir); err != nil {
		t.Fatalf("WriteTypes: %v", err)
	}
	ormSrc, err := os.ReadFile(filepath.Join(dir, "src", ORMFile))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"pub use superschematic_http_runtime::tenancy::TenantContext;",
		"pub fn with_tenant(self, tenant: TenantContext) -> Self",
		"pub fn in_tenant(self, tenant: TenantContext) -> Self",
		"pub fn tables_in_tenant(",
		"pub async fn enqueue_in_tenant<",
		"pub fn enqueue_in_tenant<",
	} {
		if !strings.Contains(string(ormSrc), want) {
			t.Errorf("orm.rs missing %q", want)
		}
	}
	queuesSrc, err := os.ReadFile(filepath.Join(dir, "src", QueuesFile))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"pub async fn enqueue_task_job_in_tenant<",
		"pub fn enqueue_task_job_sqlite_in_tenant<",
	} {
		if !strings.Contains(string(queuesSrc), want) {
			t.Errorf("queues.rs missing %q", want)
		}
	}
}

func TestTenancyORMRuntimeOnSQLite(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping live SQLite Rust tenancy test in -short mode")
	}
	cargo, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not found, skipping live SQLite Rust tenancy test")
	}

	paths := testpaths.Local(t)
	schema := multiTenantDBSchema(t, false)
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	typesDir := filepath.Join(root, "types", "rust", "saas-db")
	output, err := Generate(schema, Options{SchemaName: "saas-db", SQLite: true})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	if err := SetLocalPaths(output, paths, typesDir); err != nil {
		t.Fatal(err)
	}
	if err := WriteTypes(output, typesDir); err != nil {
		t.Fatal(err)
	}

	model, err := sqlmigrate.BuildModel(schema, sqlgen.Options{SchemaName: "saas-db"}, sqlmigrate.SQLite)
	if err != nil {
		t.Fatalf("BuildModel SQLite: %v", err)
	}
	ddl, err := sqlmigrate.CreateSQL(model)
	if err != nil {
		t.Fatalf("CreateSQL SQLite: %v", err)
	}

	crateDir := filepath.Join(root, "server", "tenancy-sqlite-test")
	if err := os.MkdirAll(filepath.Join(crateDir, "tests"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(crateDir, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	lock, err := os.ReadFile(filepath.Join(paths.HTTPRuntimeRust, "Cargo.lock"))
	if err != nil {
		t.Fatalf("read Cargo.lock: %v", err)
	}
	manifest := fmt.Sprintf(tenancySQLiteManifest,
		output.CrateName, filepath.ToSlash(typesDir),
		filepath.ToSlash(paths.HTTPRuntimeRust),
	)
	for file, content := range map[string]string{
		"Cargo.toml":           manifest,
		"Cargo.lock":           string(lock),
		"src/lib.rs":           "//! Live multi-tenancy ORM test on SQLite.\n",
		"create.sql":           ddl,
		"tests/tenancy_orm.rs": tenancySQLiteRustTest,
	} {
		if err := os.WriteFile(filepath.Join(crateDir, file), []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	target := os.Getenv("CARGO_TARGET_DIR")
	if target == "" {
		target = filepath.Join(root, "target")
	}

	// Verify both sqlite test execution and postgres feature compilation.
	testCmd := exec.Command(cargo, "test", "--quiet")
	testCmd.Dir = crateDir
	testCmd.Env = append(os.Environ(), "CARGO_TARGET_DIR="+target)
	if out, err := testCmd.CombinedOutput(); err != nil {
		t.Fatalf("cargo test failed: %v\n%s", err, out)
	}

	pgCheck := exec.Command(cargo, "check", "--quiet", "--manifest-path", filepath.Join(typesDir, "Cargo.toml"), "--features", "postgres")
	pgCheck.Env = append(os.Environ(), "CARGO_TARGET_DIR="+target)
	if out, err := pgCheck.CombinedOutput(); err != nil {
		t.Fatalf("cargo check --features postgres on types crate failed: %v\n%s", err, out)
	}
}

const tenancySQLiteManifest = `[package]
name = "rustgen-tenancy-sqlite-test"
version = "0.0.0"
edition = "2021"
publish = false

[dev-dependencies]
serde_json = "1.0.149"
tokio = { version = "1.52.2", features = ["macros", "rt-multi-thread"] }
db = { package = %q, path = %q, features = ["sqlite"] }
runtime = { package = "superschematic-http-runtime", path = %q, default-features = false, features = ["sqlite"] }

[workspace]
`

const tenancySQLiteRustTest = `use std::time::Duration;

use db::orm::sqlite::{rusqlite::Connection, Repositories};
use db::orm::{Error, FindOptions, ProjectCreate, TaskCreate, TenantContext, UserCreate, WorkspaceCreate};
use db::{
    enqueue_task_job_sqlite_in_tenant, ProjectsBySlugParams, TaskJob, TASK_JOB_QUEUE,
};
use runtime::queue::{QueueDefinition, QueueError, SqliteQueue};

const TENANT_ALPHA: &str = "11111111-1111-4111-8111-111111111111";
const TENANT_BETA: &str = "22222222-2222-4222-8222-222222222222";
const USER_ONE: &str = "33333333-3333-4333-8333-333333333333";

fn parse_uuid(s: &str) -> db::IdentityUUID {
    serde_json::from_value(serde_json::Value::String(s.to_owned())).expect("parse uuid")
}

fn open_db(path: &std::path::Path) -> Connection {
    let conn = Connection::open(path).expect("open sqlite");
    conn.execute_batch("PRAGMA foreign_keys = ON;").expect("fk pragma");
    conn.execute_batch(include_str!("../create.sql")).expect("apply DDL");
    conn
}

#[tokio::test]
async fn tenant_isolation_unique_slugs_queries_and_queues() {
    let dir = std::env::temp_dir().join(format!(
        "rustgen-tenancy-sqlite-{}",
        std::process::id()
    ));
    let _ = std::fs::create_dir_all(&dir);
    let db_path = dir.join("saas.sqlite");
    let _ = std::fs::remove_file(&db_path);

    let conn = open_db(&db_path);

    // Insert global tables (@tenant Workspace + @tenantGlobal User) without tenant context.
    let global_repos = Repositories::new(&conn).expect("repos");
    global_repos
        .workspace()
        .expect("workspace repo")
        .create_one(&WorkspaceCreate {
            id: Some(parse_uuid(TENANT_ALPHA)),
            host: "alpha.example.com".to_owned(),
            name: "Alpha".to_owned(),
        })
        .expect("create workspace alpha");
    global_repos
        .workspace()
        .expect("workspace repo")
        .create_one(&WorkspaceCreate {
            id: Some(parse_uuid(TENANT_BETA)),
            host: "beta.example.com".to_owned(),
            name: "Beta".to_owned(),
        })
        .expect("create workspace beta");
    global_repos
        .user()
        .expect("user repo")
        .create_one(&UserCreate {
            id: Some(parse_uuid(USER_ONE)),
            email: "alice@example.com".to_owned(),
            display_name: "Alice".to_owned(),
        })
        .expect("create global user");

    // 1. Missing TenantContext on @tenantScoped table fails closed with Error::NoTenant.
    let no_tenant_find = global_repos
        .project()
        .expect("project repo")
        .find_many(None, &FindOptions::default());
    assert!(
        matches!(no_tenant_find, Err(Error::NoTenant(_))),
        "expected Error::NoTenant on find_many without tenant, got: {no_tenant_find:?}"
    );
    let no_tenant_create = global_repos
        .project()
        .expect("project repo")
        .create_one(&ProjectCreate {
            id: None,
            slug: "blocked".to_owned(),
            title: "Blocked".to_owned(),
        });
    assert!(
        matches!(no_tenant_create, Err(Error::NoTenant(_))),
        "expected Error::NoTenant on create_one without tenant, got: {no_tenant_create:?}"
    );

    // 2. Two tenants insert identical @unique slugs without conflict.
    let alpha_tc = TenantContext::for_test(TENANT_ALPHA, Some("alpha.example.com".to_owned()));
    let beta_tc = TenantContext::for_test(TENANT_BETA, Some("beta.example.com".to_owned()));

    let alpha_repos = Repositories::new(&conn)
        .expect("alpha repos")
        .with_tenant(alpha_tc.clone());
    let beta_repos = Repositories::new(&conn)
        .expect("beta repos")
        .in_tenant(beta_tc.clone());

    let alpha_project = alpha_repos
        .project()
        .expect("alpha project repo")
        .create_one(&ProjectCreate {
            id: None,
            slug: "shared-slug".to_owned(),
            title: "Alpha Project".to_owned(),
        })
        .expect("alpha create project");
    let beta_project = beta_repos
        .project()
        .expect("beta project repo")
        .create_one(&ProjectCreate {
            id: None,
            slug: "shared-slug".to_owned(),
            title: "Beta Project".to_owned(),
        })
        .expect("beta create project with identical @unique slug");
    assert_ne!(alpha_project.id, beta_project.id);

    // Duplicate slug inside the same tenant must still fail with Constraint.
    let dup = alpha_repos
        .project()
        .expect("alpha project repo")
        .create_one(&ProjectCreate {
            id: None,
            slug: "shared-slug".to_owned(),
            title: "Duplicate Alpha".to_owned(),
        });
    assert!(
        matches!(dup, Err(Error::Constraint(_))),
        "expected Error::Constraint on same-tenant duplicate slug, got: {dup:?}"
    );

    // 3. Cross-tenant lookups fail closed.
    let cross_get = beta_repos
        .project()
        .expect("beta project repo")
        .get_one(&alpha_project.id);
    assert!(
        matches!(cross_get, Err(Error::NotFound(_))),
        "expected NotFound for cross-tenant get_one, got: {cross_get:?}"
    );
    let alpha_list = alpha_repos
        .project()
        .expect("alpha project repo")
        .find_many(None, &FindOptions::default())
        .expect("alpha list");
    assert_eq!(alpha_list.rows.len(), 1);
    assert_eq!(alpha_list.rows[0].title, "Alpha Project");
    let beta_list = beta_repos
        .project()
        .expect("beta project repo")
        .find_many(None, &FindOptions::default())
        .expect("beta list");
    assert_eq!(beta_list.rows.len(), 1);
    assert_eq!(beta_list.rows[0].title, "Beta Project");

    // 4. Scoped -> scoped Relation works within tenant and is invisible cross-tenant.
    let alpha_task = alpha_repos
        .task()
        .expect("alpha task repo")
        .create_one(&TaskCreate {
            id: None,
            project_id: alpha_project.id.clone(),
            label: "Alpha Task".to_owned(),
        })
        .expect("create alpha task");
    let cross_task = beta_repos
        .task()
        .expect("beta task repo")
        .get_one(&alpha_task.id);
    assert!(matches!(cross_task, Err(Error::NotFound(_))));

    // 5. Declared @query with :tenant(p) scopes cleanly and fails closed without tenant.
    let params = ProjectsBySlugParams {
        slug: "shared-slug".to_owned(),
    };
    let no_tenant_query = global_repos.queries().projects_by_slug(&params);
    assert!(
        matches!(no_tenant_query, Err(Error::NoTenant(_))),
        "expected Error::NoTenant on declared query without tenant, got: {no_tenant_query:?}"
    );
    let alpha_q = alpha_repos
        .queries()
        .projects_by_slug(&params)
        .expect("alpha query");
    assert_eq!(alpha_q.len(), 1);
    assert_eq!(alpha_q[0].title, "Alpha Project");
    let beta_q = beta_repos
        .queries()
        .projects_by_slug(&params)
        .expect("beta query");
    assert_eq!(beta_q.len(), 1);
    assert_eq!(beta_q[0].title, "Beta Project");

    // 6. @tenantScoped queue enqueue and claim carry tenant_id.
    let queue_def = QueueDefinition::parse(TASK_JOB_QUEUE).expect("parse queue def");
    assert!(queue_def.tenant_scoped);

    let msg_alpha = TaskJob {
        task_id: alpha_task.id.clone(),
        note: "alpha-job".to_owned(),
    };
    let msg_beta = TaskJob {
        task_id: beta_project.id.clone(),
        note: "beta-job".to_owned(),
    };

    // Enqueue without tenant fails closed.
    let no_tenant_enq = global_repos.enqueue(&queue_def, &msg_alpha);
    assert!(
        matches!(no_tenant_enq, Err(QueueError::Failed(_))),
        "expected QueueError::Failed without tenant, got: {no_tenant_enq:?}"
    );

    // Enqueue via Repositories::enqueue (forwards session tenant) and generated queue helper.
    alpha_repos
        .enqueue(&queue_def, &msg_alpha)
        .expect("enqueue alpha job");
    // A claim orders by due_at, in milliseconds, and then by a random id: the
    // beta job is due in a later one.
    std::thread::sleep(Duration::from_millis(5));
    enqueue_task_job_sqlite_in_tenant(&conn, &msg_beta, &beta_tc)
        .expect("enqueue beta job");
    drop(conn);

    // Claiming returns single-tenant batches with restored TenantContext.
    let sqlite_queue =
        SqliteQueue::<TaskJob>::open(&db_path, queue_def).expect("open sqlite queue");
    let lease = Duration::from_secs(30);
    let batch_one = sqlite_queue.claim(10, lease).await.expect("claim batch one");
    assert_eq!(batch_one.len(), 1);
    assert_eq!(batch_one[0].message.note, "alpha-job");
    let claimed_tc = batch_one[0]
        .tenant_context()
        .expect("valid tenant context")
        .expect("some tenant context");
    assert_eq!(claimed_tc.tenant_id(), TENANT_ALPHA);
    sqlite_queue
        .complete(&batch_one[0].id, &batch_one[0].token)
        .await
        .expect("complete alpha job");

    let batch_two = sqlite_queue.claim(10, lease).await.expect("claim batch two");
    assert_eq!(batch_two.len(), 1);
    assert_eq!(batch_two[0].message.note, "beta-job");
    let claimed_tc2 = batch_two[0]
        .tenant_context()
        .expect("valid tenant context")
        .expect("some tenant context");
    assert_eq!(claimed_tc2.tenant_id(), TENANT_BETA);
    let _ = std::fs::remove_dir_all(&dir);
}
`
