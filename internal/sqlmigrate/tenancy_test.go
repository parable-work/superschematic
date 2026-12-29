package sqlmigrate

import (
	"bytes"
	"encoding/json"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/loader/tenancy"
	ir "github.com/parable-work/superschematic/ir"
)

func multiTenantMigrateSchema(scopeProject bool) *ir.Schema {
	schema := ir.NewSchema("saas-db", ir.SchemaKindDB)
	schema.Tenancy = &ir.TenancyConfig{
		Table:         "Workspace",
		DefaultScoped: false,
	}
	schema.Scalars = map[string]*ir.ScalarDef{
		"Identity.UUID": {Name: "Identity.UUID", Primitive: "string", LanguagePrimitive: ir.LanguageString, TypeMappings: map[string]string{"sql": "UUID"}},
		"Generic.Int64": {Name: "Generic.Int64", Primitive: "integer", TypeMappings: map[string]string{"sql": "BIGINT"}},
		"Contact.Email": {Name: "Contact.Email", Primitive: "string", LanguagePrimitive: ir.LanguageString, TypeMappings: map[string]string{"sql": "TEXT"}},
	}

	uuidRef := ir.TypeRef{Name: "Identity.UUID"}
	strRef := ir.TypeRef{Name: "string"}
	int64Ref := ir.TypeRef{Name: "Generic.Int64"}

	schema.Types["Workspace"] = &ir.TypeDef{
		Name:   "Workspace",
		Role:   ir.RoleDBTable,
		Tenant: &ir.TenantDef{HostField: "domain"},
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: uuidRef, Required: true, Key: true},
			{Name: "domain", TypeRef: strRef, Required: true, Unique: true},
		},
	}
	schema.Types["WorkspaceMember"] = &ir.TypeDef{
		Name:          "WorkspaceMember",
		Role:          ir.RoleDBTable,
		TenantMembers: &ir.TenantMembersDef{},
	}
	schema.Types["User"] = &ir.TypeDef{
		Name:         "User",
		Role:         ir.RoleDBTable,
		User:         &ir.UserTrait{Login: "email"},
		TenantGlobal: true,
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: uuidRef, Required: true, Key: true},
			{Name: "email", TypeRef: ir.TypeRef{Name: "Contact.Email"}, Required: true, Unique: true},
		},
	}
	schema.Types["Tag"] = &ir.TypeDef{
		Name:         "Tag",
		Role:         ir.RoleDBTable,
		TenantScoped: true,
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: uuidRef, Required: true, Key: true},
			{Name: "label", TypeRef: strRef, Required: true, Unique: true},
		},
	}
	schema.Types["Project"] = &ir.TypeDef{
		Name:         "Project",
		Role:         ir.RoleDBTable,
		TenantScoped: scopeProject,
		Versioned:    true,
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: uuidRef, Required: true, Key: true},
			{Name: "slug", TypeRef: strRef, Required: true, Unique: true},
			{Name: "code", TypeRef: strRef, Required: true},
			{Name: "owner", TypeRef: ir.TypeRef{Name: "User"}, Required: true, Relation: &ir.RelationDef{Type: "User", OnDelete: "RESTRICT"}},
			{Name: "tags", TypeRef: ir.TypeRef{Name: "Tag", IsArray: true}, ManyToMany: true},
		},
		Indexes: []ir.IndexDef{
			{Keys: ir.IndexKeys("code", "slug"), Unique: true, Name: "code_slug"},
			{Keys: []ir.IndexKey{{Fields: []string{"slug"}, Expression: "lower(slug)"}}, Unique: true, Name: "slug_lower"},
		},
	}
	schema.Types["Issue"] = &ir.TypeDef{
		Name:         "Issue",
		Role:         ir.RoleDBTable,
		TenantScoped: true,
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: uuidRef, Required: true, Key: true},
			{Name: "project", TypeRef: ir.TypeRef{Name: "Project"}, Required: true, Relation: &ir.RelationDef{Type: "Project", OnDelete: "CASCADE"}},
			{Name: "parent", TypeRef: ir.TypeRef{Name: "Issue"}, Required: false, Relation: &ir.RelationDef{Type: "Issue", OnDelete: "SET NULL"}},
			{Name: "reporter", TypeRef: ir.TypeRef{Name: "User"}, Required: true, Relation: &ir.RelationDef{Type: "User", OnDelete: "RESTRICT"}},
			{Name: "title", TypeRef: strRef, Required: true},
		},
	}
	schema.Types["IssueNumberingCounts"] = &ir.TypeDef{
		Name:         "IssueNumberingCounts",
		Role:         ir.RoleDBTable,
		Origin:       ir.OriginBehavior,
		TenantScoped: true,
		Optimistic:   true,
		BehaviorTable: &ir.BehaviorTable{
			Row:      "Issue",
			Use:      "numbering",
			Behavior: "Numbering",
			Table:    "counts",
			Key:      "key",
		},
		Fields: []*ir.FieldDef{
			{Name: "key", TypeRef: strRef, Required: true, Key: true},
			{Name: "next", TypeRef: int64Ref, Required: true},
		},
	}
	schema.Types["ProjectUpdated"] = &ir.TypeDef{
		Name:         "ProjectUpdated",
		Role:         ir.RoleEmbeddedStruct,
		TenantScoped: true,
		Queue:        &ir.QueueDef{Key: "projectId", OnDuplicate: ir.QueueOnDuplicateReplace, Serialize: true},
		Fields: []*ir.FieldDef{
			{Name: "projectId", TypeRef: uuidRef, Required: true},
		},
	}

	tenancy.Expand(schema)
	tenancy.ExpandPostVerify(schema)
	return schema
}

func tableByName(t *testing.T, m *Model, name string) *Table {
	t.Helper()
	for _, tb := range m.Tables {
		if tb.Name == name {
			return tb
		}
	}
	t.Fatalf("table %q not found in model", name)
	return nil
}

func TestTenancyPostgresAndSQLiteModels(t *testing.T) {
	schema := multiTenantMigrateSchema(true)

	pgModel, err := BuildModel(schema, sqlgen.Options{SchemaName: "saas-db"}, Postgres)
	if err != nil {
		t.Fatalf("BuildModel(Postgres) failed: %v", err)
	}
	sqModel, err := BuildModel(schema, sqlgen.Options{SchemaName: "saas-db"}, SQLite)
	if err != nil {
		t.Fatalf("BuildModel(SQLite) failed: %v", err)
	}

	// Postgres RLS metadata on scoped tables, absent on global/@tenant/@tenantMembers tables.
	for _, name := range []string{"project", "issue", "issue_numbering_counts", "project_tag", "project_history", "project_updated_queue", "tag"} {
		tb := tableByName(t, pgModel, name)
		if !tb.RLS || !tb.ForceRLS {
			t.Errorf("Postgres table %s: RLS=%v ForceRLS=%v, want true/true", name, tb.RLS, tb.ForceRLS)
		}
		if len(tb.Policies) != 1 || tb.Policies[0].Name != name+"_tenant_isolation" {
			t.Errorf("Postgres table %s policies = %+v, want 1 isolation policy", name, tb.Policies)
		}
		sqtb := tableByName(t, sqModel, name)
		if sqtb.RLS || sqtb.ForceRLS || len(sqtb.Policies) != 0 {
			t.Errorf("SQLite table %s must not carry native RLS: RLS=%v ForceRLS=%v Policies=%+v", name, sqtb.RLS, sqtb.ForceRLS, sqtb.Policies)
		}
	}
	for _, name := range []string{"workspace", "workspace_member", "user"} {
		tb := tableByName(t, pgModel, name)
		if tb.RLS || tb.ForceRLS || len(tb.Policies) != 0 {
			t.Errorf("Postgres non-scoped table %s unexpectedly has RLS: %+v", name, tb)
		}
	}

	// Composite PK on shared behavior table in both dialects.
	for _, pair := range []struct {
		name string
		m    *Model
	}{{"postgres", pgModel}, {"sqlite", sqModel}} {
		counts := tableByName(t, pair.m, "issue_numbering_counts")
		if counts.PrimaryKey == nil || !slices.Equal(counts.PrimaryKey.Columns, []string{"tenant_id", "key"}) {
			t.Errorf("%s issue_numbering_counts PK = %+v, want [tenant_id key]", pair.name, counts.PrimaryKey)
		}
	}

	// Postgres composite FKs including SetNullColumns on issue.parent_id and join table ref columns.
	pgIssue := tableByName(t, pgModel, "issue")
	var sawProjectFK, sawParentFK bool
	for _, fk := range pgIssue.ForeignKeys {
		if fk.Name == "fk_issue_project_id" {
			sawProjectFK = true
			if !slices.Equal(fk.Columns, []string{"tenant_id", "project_id"}) ||
				!slices.Equal(fk.RefColumns, []string{"tenant_id", "id"}) ||
				fk.OnDelete != "CASCADE" {
				t.Errorf("Postgres fk_issue_project_id = %+v", fk)
			}
		}
		if fk.Name == "fk_issue_parent_id" {
			sawParentFK = true
			if !slices.Equal(fk.Columns, []string{"tenant_id", "parent_id"}) ||
				!slices.Equal(fk.RefColumns, []string{"tenant_id", "id"}) ||
				fk.OnDelete != "SET NULL" ||
				!slices.Equal(fk.SetNullColumns, []string{"parent_id"}) {
				t.Errorf("Postgres fk_issue_parent_id = %+v", fk)
			}
		}
	}
	if !sawProjectFK || !sawParentFK {
		t.Fatalf("Postgres issue missing expected FKs: project=%v parent=%v", sawProjectFK, sawParentFK)
	}

	pgJoin := tableByName(t, pgModel, "project_tag")
	if pgJoin.PrimaryKey == nil || !slices.Equal(pgJoin.PrimaryKey.Columns, []string{"tenant_id", "project_id", "tag_id"}) {
		t.Errorf("Postgres project_tag PK = %+v", pgJoin.PrimaryKey)
	}
	if len(pgJoin.ForeignKeys) != 3 {
		t.Errorf("Postgres project_tag FKs = %d, want 3", len(pgJoin.ForeignKeys))
	}

	// SQLite rewrites composite same-tenant SET NULL FK into single-column FK + BEFORE INSERT/UPDATE triggers.
	sqIssue := tableByName(t, sqModel, "issue")
	for _, fk := range sqIssue.ForeignKeys {
		if fk.Name == "fk_issue_parent_id" {
			if !slices.Equal(fk.Columns, []string{"parent_id"}) ||
				!slices.Equal(fk.RefColumns, []string{"id"}) ||
				fk.OnDelete != "SET NULL" ||
				len(fk.SetNullColumns) != 0 {
				t.Errorf("SQLite fk_issue_parent_id = %+v, want single-column SET NULL", fk)
			}
		}
	}
	var sawInsertGuard, sawUpdateGuard bool
	for _, trg := range sqModel.Triggers {
		if trg.Name == "trg_issue_parent_id_same_tenant_insert" {
			sawInsertGuard = true
			if !trg.Refuses || !strings.Contains(trg.Definition, "cross-tenant foreign key violation") {
				t.Errorf("SQLite insert guard trigger unexpected: %+v", trg)
			}
		}
		if trg.Name == "trg_issue_parent_id_same_tenant_update" {
			sawUpdateGuard = true
			if !trg.Refuses || !strings.Contains(trg.Definition, "cross-tenant foreign key violation") {
				t.Errorf("SQLite update guard trigger unexpected: %+v", trg)
			}
		}
	}
	if !sawInsertGuard || !sawUpdateGuard {
		t.Errorf("SQLite missing same-tenant SET NULL guard triggers: insert=%v update=%v", sawInsertGuard, sawUpdateGuard)
	}

	// Unique expression index carries LeadTenant=true and renders ("tenant_id", (lower(slug))) in both dialects.
	pgProj := tableByName(t, pgModel, "project")
	var foundLeadTenant bool
	for _, idx := range pgProj.Indexes {
		if idx.Name == "uq_project_slug_lower" && idx.LeadTenant {
			foundLeadTenant = true
		}
	}
	if !foundLeadTenant {
		t.Errorf("Postgres project missing LeadTenant on uq_project_slug_lower: %+v", pgProj.Indexes)
	}

	pgPlan, err := Diff(nil, pgModel, Options{})
	if err != nil {
		t.Fatalf("Diff(nil, pgModel) failed: %v", err)
	}
	var pgBuf bytes.Buffer
	for _, st := range pgPlan.Steps {
		for _, stmt := range st.Statements {
			pgBuf.WriteString(stmt)
			pgBuf.WriteString(";\n")
		}
	}
	pgSQL := pgBuf.String()
	for _, want := range []string{
		`ALTER TABLE project ENABLE ROW LEVEL SECURITY`,
		`ALTER TABLE project FORCE ROW LEVEL SECURITY`,
		`CREATE POLICY project_tenant_isolation ON project`,
		`ON DELETE SET NULL (parent_id)`,
		`CREATE UNIQUE INDEX uq_project_slug_lower ON project USING BTREE (tenant_id, (lower(slug)))`,
	} {
		if !strings.Contains(pgSQL, want) {
			t.Errorf("Postgres from-empty plan SQL missing %q:\n%s", want, pgSQL)
		}
	}
}

func runSQLiteScript(t *testing.T, dbPath, sql string) (string, error) {
	t.Helper()
	bin, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Skip("sqlite3 CLI not installed")
	}
	cmd := exec.Command(bin, "-bail", dbPath)
	cmd.Stdin = strings.NewReader("PRAGMA foreign_keys = ON;\n" + sql + "\n")
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// TestTenancySQLiteRebuildOfAReferencedTable: a check on a tenant-scoped table
// copies it with the tables whose foreign keys name its tenant and its key, and
// their rows find the copy's unique index over the two.
func TestTenancySQLiteRebuildOfAReferencedTable(t *testing.T) {
	model := func(change func(*ir.Schema)) *Model {
		schema := multiTenantMigrateSchema(true)
		change(schema)
		m, err := BuildModel(schema, sqlgen.Options{SchemaName: "saas-db"}, SQLite)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	from := model(func(*ir.Schema) {})
	created, err := CreateSQL(from)
	if err != nil {
		t.Fatal(err)
	}
	plan, err := Diff(from, model(func(s *ir.Schema) { fieldNamed(s, "Project", "code").ValidateMaxLength = intPtr(20) }), Options{})
	if err != nil {
		t.Fatal(err)
	}
	dbPath := filepath.Join(t.TempDir(), "tenancy.sqlite")
	script := created + `
INSERT INTO "workspace" ("id", "domain") VALUES ('w', 'alpha.example');
INSERT INTO "user" ("id", "email") VALUES ('u', 'ada@example.com');
INSERT INTO "project" ("tenant_id", "id", "slug", "code", "owner_id") VALUES ('w', 'p', 'core', 'CORE', 'u');
INSERT INTO "issue" ("tenant_id", "id", "project_id", "reporter_id", "title") VALUES ('w', 'i', 'p', 'u', 'An issue');
`
	for _, step := range plan.Steps {
		script += "BEGIN IMMEDIATE;\n" + strings.Join(step.Statements, ";\n") + ";\nCOMMIT;\n"
	}
	script += `SELECT count(*) FROM "issue" JOIN "project" ON "project"."id" = "issue"."project_id";`
	if out, err := runSQLiteScript(t, dbPath, script); err != nil || strings.TrimSpace(out) != "1" {
		t.Fatalf("the plan leaves %q, %v, want the issue and its project\n%s", out, err, script)
	}
}

func TestTenancySQLiteExecution(t *testing.T) {
	if _, err := exec.LookPath("sqlite3"); err != nil {
		t.Skip("sqlite3 CLI not installed")
	}
	schema := multiTenantMigrateSchema(true)
	sqModel, err := BuildModel(schema, sqlgen.Options{SchemaName: "saas-db"}, SQLite)
	if err != nil {
		t.Fatalf("BuildModel(SQLite) failed: %v", err)
	}
	createSQL, err := CreateSQL(sqModel)
	if err != nil {
		t.Fatalf("CreateSQL(SQLite) failed: %v", err)
	}

	dbPath := filepath.Join(t.TempDir(), "tenancy.sqlite")
	if out, err := runSQLiteScript(t, dbPath, createSQL); err != nil {
		t.Fatalf("applying SQLite CreateSQL failed: %v\noutput:\n%s\nsql:\n%s", err, out, createSQL)
	}

	const (
		tenantAlpha = "11111111-1111-1111-1111-111111111111"
		tenantBeta  = "22222222-2222-2222-2222-222222222222"
		userID      = "33333333-3333-3333-3333-333333333333"
		projAlpha   = "44444444-4444-4444-4444-444444444444"
		projBeta    = "55555555-5555-5555-5555-555555555555"
		issueAlpha1 = "66666666-6666-6666-6666-666666666666"
		issueAlpha2 = "77777777-7777-7777-7777-777777777777"
		issueBeta1  = "88888888-8888-8888-8888-888888888888"
	)

	// 1. Two tenants can share identical @unique slug, unique expression lower(slug), and Numbering key "ISS".
	seed := `
INSERT INTO "workspace" ("id", "domain") VALUES
  ('` + tenantAlpha + `', 'alpha.example'),
  ('` + tenantBeta + `', 'beta.example');
INSERT INTO "user" ("id", "email") VALUES ('` + userID + `', 'ada@example.com');
INSERT INTO "project" ("tenant_id", "id", "slug", "code", "owner_id") VALUES
  ('` + tenantAlpha + `', '` + projAlpha + `', 'core', 'CORE', '` + userID + `'),
  ('` + tenantBeta + `', '` + projBeta + `', 'core', 'CORE', '` + userID + `');
INSERT INTO "issue_numbering_counts" ("tenant_id", "key", "next") VALUES
  ('` + tenantAlpha + `', 'ISS', 1),
  ('` + tenantBeta + `', 'ISS', 1);
INSERT INTO "issue" ("tenant_id", "id", "project_id", "parent_id", "reporter_id", "title") VALUES
  ('` + tenantAlpha + `', '` + issueAlpha1 + `', '` + projAlpha + `', NULL, '` + userID + `', 'Parent in Alpha'),
  ('` + tenantAlpha + `', '` + issueAlpha2 + `', '` + projAlpha + `', '` + issueAlpha1 + `', '` + userID + `', 'Child in Alpha'),
  ('` + tenantBeta + `', '` + issueBeta1 + `', '` + projBeta + `', NULL, '` + userID + `', 'Issue in Beta');
`
	if out, err := runSQLiteScript(t, dbPath, seed); err != nil {
		t.Fatalf("seed inserts failed: %v\n%s", err, out)
	}

	// 2. Duplicate slug within the SAME tenant fails.
	dupSlug := `INSERT INTO "project" ("tenant_id", "id", "slug", "code", "owner_id") VALUES ('` + tenantAlpha + `', '99999999-9999-9999-9999-999999999999', 'core', 'OTHER', '` + userID + `');`
	if out, err := runSQLiteScript(t, dbPath, dupSlug); err == nil {
		t.Fatalf("expected duplicate slug in same tenant to fail, succeeded: %s", out)
	}

	// 3. Cross-tenant CASCADE FK (Beta issue referencing Alpha project) fails via native composite FK.
	crossCascade := `INSERT INTO "issue" ("tenant_id", "id", "project_id", "parent_id", "reporter_id", "title") VALUES ('` + tenantBeta + `', 'aaaaaaaa-aaaa-aaaa-aaaa-aaaaaaaaaaaa', '` + projAlpha + `', NULL, '` + userID + `', 'Cross-tenant');`
	if out, err := runSQLiteScript(t, dbPath, crossCascade); err == nil {
		t.Fatalf("expected cross-tenant CASCADE FK insert to fail, succeeded: %s", out)
	} else if !strings.Contains(out, "FOREIGN KEY constraint failed") {
		t.Errorf("cross-tenant CASCADE FK error = %q, want FOREIGN KEY constraint failed", out)
	}

	// 4. Cross-tenant SET NULL FK (Beta issue referencing Alpha parent) fails via BEFORE INSERT trigger.
	crossSetNullInsert := `INSERT INTO "issue" ("tenant_id", "id", "project_id", "parent_id", "reporter_id", "title") VALUES ('` + tenantBeta + `', 'bbbbbbbb-bbbb-bbbb-bbbb-bbbbbbbbbbbb', '` + projBeta + `', '` + issueAlpha1 + `', '` + userID + `', 'Cross-tenant parent');`
	if out, err := runSQLiteScript(t, dbPath, crossSetNullInsert); err == nil {
		t.Fatalf("expected cross-tenant SET NULL INSERT to fail, succeeded: %s", out)
	} else if !strings.Contains(out, "cross-tenant foreign key violation") {
		t.Errorf("cross-tenant SET NULL INSERT error = %q, want cross-tenant foreign key violation", out)
	}

	// 5. Cross-tenant SET NULL FK UPDATE fails via BEFORE UPDATE trigger.
	crossSetNullUpdate := `UPDATE "issue" SET "parent_id" = '` + issueAlpha1 + `' WHERE "id" = '` + issueBeta1 + `';`
	if out, err := runSQLiteScript(t, dbPath, crossSetNullUpdate); err == nil {
		t.Fatalf("expected cross-tenant SET NULL UPDATE to fail, succeeded: %s", out)
	} else if !strings.Contains(out, "cross-tenant foreign key violation") {
		t.Errorf("cross-tenant SET NULL UPDATE error = %q, want cross-tenant foreign key violation", out)
	}

	// 6. Deleting same-tenant parent sets child parent_id to NULL while keeping child tenant_id intact.
	deleteParent := `
DELETE FROM "issue" WHERE "id" = '` + issueAlpha1 + `';
SELECT "tenant_id", COALESCE("parent_id", '<NULL>') FROM "issue" WHERE "id" = '` + issueAlpha2 + `';
`
	out, err := runSQLiteScript(t, dbPath, deleteParent)
	if err != nil {
		t.Fatalf("same-tenant parent delete failed: %v\n%s", err, out)
	}
	if strings.TrimSpace(out) != tenantAlpha+"|<NULL>" {
		t.Errorf("child after parent delete = %q, want %q", strings.TrimSpace(out), tenantAlpha+"|<NULL>")
	}

	// 7. @versioned history triggers record tenant_id on INSERT, UPDATE, and DELETE.
	versionCheck := `
UPDATE "project" SET "code" = 'CORE2' WHERE "id" = '` + projAlpha + `';
DELETE FROM "project" WHERE "id" = '` + projBeta + `';
SELECT "tenant_id", "operation", "_version" FROM "project_history" ORDER BY "tenant_id", "_version";
`
	out, err = runSQLiteScript(t, dbPath, versionCheck)
	if err != nil {
		t.Fatalf("version history check failed: %v\n%s", err, out)
	}
	wantHistory := strings.Join([]string{
		tenantAlpha + "|INSERT|1",
		tenantAlpha + "|UPDATE|2",
		tenantBeta + "|INSERT|1",
		tenantBeta + "|DELETE|2",
	}, "\n")
	if strings.TrimSpace(out) != wantHistory {
		t.Errorf("project_history rows =\n%s\nwant:\n%s", strings.TrimSpace(out), wantHistory)
	}
}

func assertExpandedRoundTrip(t *testing.T, plan *Plan, to *Model) {
	t.Helper()
	if plan.Expanded == "" {
		return
	}
	var expanded Model
	if err := json.Unmarshal(plan.ExpandedModel, &expanded); err != nil {
		t.Fatalf("unmarshal expandedModel: %v", err)
	}
	again, err := Diff(&expanded, to, Options{})
	if err != nil {
		t.Fatalf("Diff(expanded, to) failed: %v", err)
	}
	for _, st := range again.Steps {
		if st.Phase == Expand {
			t.Errorf("Diff(expanded, to) unexpectedly has expand step %s %s: %v", st.Op, st.Subject, st.Statements)
		}
	}
	var origContract, againContract []*Step
	for _, st := range plan.Steps {
		if st.Phase == Contract {
			origContract = append(origContract, st)
		}
	}
	for _, st := range again.Steps {
		if st.Phase == Contract {
			againContract = append(againContract, st)
		}
	}
	if len(origContract) != len(againContract) {
		t.Fatalf("contract step count from expandedModel = %d, want %d", len(againContract), len(origContract))
	}
	for i := range origContract {
		if origContract[i].Op != againContract[i].Op || origContract[i].Subject != againContract[i].Subject || !slices.Equal(origContract[i].Statements, againContract[i].Statements) {
			t.Errorf("contract step %d mismatch:\norig:  %s %s %v\nagain: %s %s %v",
				i, origContract[i].Op, origContract[i].Subject, origContract[i].Statements,
				againContract[i].Op, againContract[i].Subject, againContract[i].Statements)
		}
	}
}

func TestTenancyMigrationsAndRLSHazards(t *testing.T) {
	unscopedSchema := multiTenantMigrateSchema(false)
	scopedSchema := multiTenantMigrateSchema(true)

	unscopedModel, err := BuildModel(unscopedSchema, sqlgen.Options{SchemaName: "saas-db"}, Postgres)
	if err != nil {
		t.Fatalf("BuildModel(unscoped) failed: %v", err)
	}
	scopedModel, err := BuildModel(scopedSchema, sqlgen.Options{SchemaName: "saas-db"}, Postgres)
	if err != nil {
		t.Fatalf("BuildModel(scoped) failed: %v", err)
	}

	t.Run("add_tenant_scoped_to_existing_table", func(t *testing.T) {
		plan, err := Diff(unscopedModel, scopedModel, Options{})
		if err != nil {
			t.Fatalf("Diff(unscoped, scoped) failed: %v", err)
		}
		assertExpandedRoundTrip(t, plan, scopedModel)

		var sawCreatePolicy, sawEnableRLS bool
		var rlsHazards []string
		for _, st := range plan.Steps {
			if st.Op == "createPolicy" && strings.HasPrefix(st.Subject, "table/project/policy/") {
				sawCreatePolicy = true
				if st.Phase != Expand {
					t.Errorf("createPolicy phase = %s, want expand", st.Phase)
				}
			}
			if st.Op == "enableRLS" && st.Subject == "rls:project" {
				sawEnableRLS = true
				if st.Phase != Contract {
					t.Errorf("enableRLS on existing table phase = %s, want contract", st.Phase)
				}
				for _, h := range st.Hazards {
					rlsHazards = append(rlsHazards, h.ID)
				}
			}
		}
		if !sawCreatePolicy || !sawEnableRLS {
			t.Fatalf("missing expected RLS steps: createPolicy=%v enableRLS=%v", sawCreatePolicy, sawEnableRLS)
		}
		wantDataDep := HazardID(HazardDataDependent, "rls:project", "")
		wantCompat := HazardID(HazardCompat, "rls:project", "")
		if !slices.Contains(rlsHazards, wantDataDep) || !slices.Contains(rlsHazards, wantCompat) {
			t.Errorf("enableRLS hazards = %v, want %q and %q", rlsHazards, wantDataDep, wantCompat)
		}
		// Gate via Plan.Unallowed
		unallowed := plan.Unallowed([]HazardClass{HazardDataDependent}, nil)
		var foundID bool
		for _, h := range unallowed {
			if h.ID == wantDataDep {
				foundID = true
			}
		}
		if !foundID {
			t.Errorf("Plan.Unallowed did not report %q", wantDataDep)
		}
		// Explicitly allowing the hazard removes it from Unallowed.
		stillUnallowed := plan.Unallowed([]HazardClass{HazardDataDependent}, []string{wantDataDep})
		for _, h := range stillUnallowed {
			if h.ID == wantDataDep {
				t.Errorf("Plan.Unallowed still reported explicitly allowed %q", wantDataDep)
			}
		}
	})

	t.Run("remove_tenant_scoped_from_existing_table", func(t *testing.T) {
		plan, err := Diff(scopedModel, unscopedModel, Options{})
		if err != nil {
			t.Fatalf("Diff(scoped, unscoped) failed: %v", err)
		}
		assertExpandedRoundTrip(t, plan, unscopedModel)

		disableIdx, dropPolicyIdx, dropColIdx := -1, -1, -1
		var disableHazards []string
		for i, st := range plan.Steps {
			if st.Op == "disableRLS" && st.Subject == "rls:project" {
				disableIdx = i
				if st.Phase != Contract {
					t.Errorf("disableRLS phase = %s, want contract", st.Phase)
				}
				for _, h := range st.Hazards {
					disableHazards = append(disableHazards, h.ID)
				}
			}
			if st.Op == "dropPolicy" && strings.HasPrefix(st.Subject, "table/project/policy/") {
				dropPolicyIdx = i
			}
			if st.Op == "dropColumn" && st.Subject == "table/project/column/tenant_id" {
				dropColIdx = i
			}
		}
		if disableIdx < 0 || dropPolicyIdx < 0 || dropColIdx < 0 {
			t.Fatalf("missing contract steps: disableRLS=%d dropPolicy=%d dropColumn=%d", disableIdx, dropPolicyIdx, dropColIdx)
		}
		if !(disableIdx < dropPolicyIdx && dropPolicyIdx < dropColIdx) {
			t.Errorf("expected disableRLS (%d) < dropPolicy (%d) < dropColumn (%d)", disableIdx, dropPolicyIdx, dropColIdx)
		}
		wantDestructive := HazardID(HazardDestructive, "rls:project", "")
		wantCompat := HazardID(HazardCompat, "rls:project", "")
		if !slices.Contains(disableHazards, wantDestructive) || !slices.Contains(disableHazards, wantCompat) {
			t.Errorf("disableRLS hazards = %v, want %q and %q", disableHazards, wantDestructive, wantCompat)
		}
		report, err := AnalyzePlan(plan, SafetyOptions{})
		if err != nil {
			t.Fatalf("AnalyzePlan failed: %v", err)
		}
		if report.Verdict != SafetyBlocked || !slices.Contains(report.Blocked, wantDestructive) {
			t.Errorf("AnalyzePlan verdict=%s blocked=%v, want blocked containing %q", report.Verdict, report.Blocked, wantDestructive)
		}
		allowedReport, err := AnalyzePlan(plan, SafetyOptions{AllowDestructive: true})
		if err != nil {
			t.Fatalf("AnalyzePlan(AllowDestructive) failed: %v", err)
		}
		if allowedReport.Verdict != SafetyWarn {
			t.Errorf("AnalyzePlan(AllowDestructive) verdict = %s, want warn", allowedReport.Verdict)
		}
	})

	t.Run("replace_policy_and_drop_policy_with_rls_enabled", func(t *testing.T) {
		raw, err := scopedModel.CanonicalJSON()
		if err != nil {
			t.Fatal(err)
		}
		var modified Model
		if err := json.Unmarshal(raw, &modified); err != nil {
			t.Fatal(err)
		}
		proj := tableByName(t, &modified, "project")
		proj.Policies[0].Using = `"tenant_id" = NULLIF(current_setting('app.tenant_id', true), '')::uuid`
		proj.Policies[0].WithCheck = proj.Policies[0].Using

		replacePlan, err := Diff(scopedModel, &modified, Options{})
		if err != nil {
			t.Fatalf("Diff(replacePolicy) failed: %v", err)
		}
		if len(replacePlan.Steps) != 1 || replacePlan.Steps[0].Op != "replacePolicy" || replacePlan.Steps[0].Phase != Expand {
			t.Fatalf("replacePolicy plan steps = %+v", replacePlan.Steps)
		}
		stmts := strings.Join(replacePlan.Steps[0].Statements, "; ")
		if !strings.Contains(stmts, `DROP POLICY project_tenant_isolation ON project`) ||
			!strings.Contains(stmts, `CREATE POLICY project_tenant_isolation ON project`) {
			t.Errorf("replacePolicy statements = %q", stmts)
		}
		wantPolicyCompat := HazardID(HazardCompat, policySubject("project", "project_tenant_isolation"), "")
		if len(replacePlan.Steps[0].Hazards) != 1 || replacePlan.Steps[0].Hazards[0].ID != wantPolicyCompat {
			t.Errorf("replacePolicy hazards = %+v, want %q", replacePlan.Steps[0].Hazards, wantPolicyCompat)
		}

		// Dropping a policy while RLS remains enabled is destructive on rls:project.
		var noPolicy Model
		if err := json.Unmarshal(raw, &noPolicy); err != nil {
			t.Fatal(err)
		}
		tableByName(t, &noPolicy, "project").Policies = nil
		dropPlan, err := Diff(scopedModel, &noPolicy, Options{})
		if err != nil {
			t.Fatalf("Diff(dropPolicy) failed: %v", err)
		}
		assertExpandedRoundTrip(t, dropPlan, &noPolicy)
		if len(dropPlan.Steps) != 1 || dropPlan.Steps[0].Op != "dropPolicy" || dropPlan.Steps[0].Phase != Contract {
			t.Fatalf("dropPolicy plan steps = %+v", dropPlan.Steps)
		}
		var dropHazardIDs []string
		for _, h := range dropPlan.Steps[0].Hazards {
			dropHazardIDs = append(dropHazardIDs, h.ID)
		}
		if !slices.Contains(dropHazardIDs, HazardID(HazardDestructive, "rls:project", "")) {
			t.Errorf("dropPolicy hazards = %v, want destructive:rls:project", dropHazardIDs)
		}
	})
}

func TestAnalyzeSQLDestructiveRLS(t *testing.T) {
	sql := `
ALTER TABLE project DISABLE ROW LEVEL SECURITY;
ALTER TABLE project NO FORCE ROW LEVEL SECURITY;
DROP POLICY project_tenant_isolation ON project;
`
	report := AnalyzeSQL(sql, SafetyOptions{})
	if report.Verdict != SafetyBlocked {
		t.Fatalf("expected SafetyBlocked, got %s (findings=%+v)", report.Verdict, report.Findings)
	}
	if !report.HasDestructive {
		t.Fatal("expected HasDestructive=true")
	}
	if len(report.Blocked) != 3 {
		t.Fatalf("expected 3 blocked findings (DISABLE RLS, NO FORCE RLS, DROP POLICY), got %d: %v", len(report.Blocked), report.Blocked)
	}
	rules := map[string]bool{}
	for _, f := range report.Findings {
		rules[f.Rule] = true
		if f.Severity != SeverityDestructive {
			t.Errorf("finding %s severity = %s, want destructive", f.ID, f.Severity)
		}
	}
	for _, wantRule := range []string{"disable_rls", "no_force_rls", "drop_policy"} {
		if !rules[wantRule] {
			t.Errorf("missing expected safety rule %q in %+v", wantRule, report.Findings)
		}
	}
	allowed := AnalyzeSQL(sql, SafetyOptions{Allow: report.Blocked})
	if allowed.Verdict != SafetyWarn || len(allowed.Blocked) != 0 {
		t.Errorf("expected SafetyWarn with 0 blocked when explicitly allowed, got %s blocked=%v", allowed.Verdict, allowed.Blocked)
	}
}
