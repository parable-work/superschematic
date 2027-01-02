package sqlgen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/loader/mcpevents"
	"github.com/parable-work/superschematic/internal/loader/tenancy"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

func multiTenantTestSchema() *ir.Schema {
	schema := ir.NewSchema("saas-db", ir.SchemaKindDB)
	schema.Tenancy = &ir.TenancyConfig{
		Table:         "Workspace",
		DefaultScoped: true,
	}
	schema.Scalars = map[string]*ir.ScalarDef{
		"Identity.UUID":     {Name: "Identity.UUID", Primitive: "string", TypeMappings: map[string]string{"sql": "UUID"}},
		"Temporal.DateTime": {Name: "Temporal.DateTime", Primitive: "string", TypeMappings: map[string]string{"sql": "TIMESTAMPTZ"}},
		"Contact.Email":     {Name: "Contact.Email", Primitive: "string", TypeMappings: map[string]string{"sql": "TEXT"}},
		"Generic.Int64":     {Name: "Generic.Int64", Primitive: "integer", TypeMappings: map[string]string{"sql": "BIGINT"}},
	}

	uuidRef := ir.TypeRef{Name: "Identity.UUID"}
	dtRef := ir.TypeRef{Name: "Temporal.DateTime"}
	strRef := ir.TypeRef{Name: "string"}
	int64Ref := ir.TypeRef{Name: "Generic.Int64"}

	// @tenant table
	schema.Types["Workspace"] = &ir.TypeDef{
		Name:   "Workspace",
		Role:   ir.RoleDBTable,
		Tenant: &ir.TenantDef{HostField: "domain"},
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: uuidRef, Required: true, Key: true},
			{Name: "domain", TypeRef: strRef, Required: true, Unique: true},
			{Name: "title", TypeRef: strRef, Required: true},
		},
	}

	// @tenantMembers table (expanded by tenancy.Expand)
	schema.Types["WorkspaceMember"] = &ir.TypeDef{
		Name:          "WorkspaceMember",
		Role:          ir.RoleDBTable,
		TenantMembers: &ir.TenantMembersDef{},
	}

	// @tenantGlobal User + UserRole + tenant-scoped UserRoleGrant
	schema.Types["User"] = &ir.TypeDef{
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
	schema.Types["UserRole"] = &ir.TypeDef{
		Name:         "UserRole",
		Role:         ir.RoleDBTable,
		Origin:       ir.OriginIdentity,
		TenantGlobal: true,
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: uuidRef, Required: true, Key: true},
			{Name: "name", TypeRef: strRef, Required: true, Unique: true},
		},
	}
	schema.Types["UserRoleGrant"] = &ir.TypeDef{
		Name:         "UserRoleGrant",
		Role:         ir.RoleDBTable,
		Origin:       ir.OriginIdentity,
		TenantScoped: true,
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: uuidRef, Required: true, Key: true},
			{Name: "user", TypeRef: ir.TypeRef{Name: "User"}, Required: true, Relation: &ir.RelationDef{Type: "User", OnDelete: "CASCADE"}},
			{Name: "role", TypeRef: ir.TypeRef{Name: "UserRole"}, Required: true, Relation: &ir.RelationDef{Type: "UserRole", OnDelete: "CASCADE"}},
		},
		Indexes: []ir.IndexDef{
			{Keys: ir.IndexKeys("user", "role"), Unique: true, Name: "user_role"},
		},
	}

	// @tenantScoped Tag (for @manyToMany)
	schema.Types["Tag"] = &ir.TypeDef{
		Name:         "Tag",
		Role:         ir.RoleDBTable,
		TenantScoped: true,
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: uuidRef, Required: true, Key: true},
			{Name: "label", TypeRef: strRef, Required: true, Unique: true},
		},
	}

	// @tenantScoped Project: @unique slug, composite @index, unique expression @index, @versioned, @searchable, @attachments, @enqueueOnChange
	schema.Types["Project"] = &ir.TypeDef{
		Name:         "Project",
		Role:         ir.RoleDBTable,
		TenantScoped: true,
		Versioned:    true,
		Attachments:  &ir.AttachmentsDef{Released: "AttachmentReleased"},
		Searchable:   &ir.SearchableDef{Title: "title", Body: []string{"summary"}, Queue: "SearchIndexing"},
		EnqueueOnChange: []*ir.EnqueueOnChange{
			{
				Queue:   "ProjectUpdated",
				On:      []string{ir.EnqueueOnInsert, ir.EnqueueOnUpdate},
				Message: map[string]string{"projectId": "id"},
			},
		},
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: uuidRef, Required: true, Key: true},
			{Name: "slug", TypeRef: strRef, Required: true, Unique: true},
			{Name: "code", TypeRef: strRef, Required: true},
			{Name: "title", TypeRef: strRef, Required: true},
			{Name: "summary", TypeRef: strRef},
			{Name: "owner", TypeRef: ir.TypeRef{Name: "User"}, Required: true, Relation: &ir.RelationDef{Type: "User", OnDelete: "RESTRICT"}},
			{Name: "tags", TypeRef: ir.TypeRef{Name: "Tag", IsArray: true}, ManyToMany: true},
		},
		Indexes: []ir.IndexDef{
			{Keys: ir.IndexKeys("code", "slug"), Unique: true, Name: "code_slug"},
			{Keys: []ir.IndexKey{{Fields: []string{"slug"}, Expression: "lower(slug)"}}, Unique: true, Name: "slug_lower"},
			{Keys: ir.IndexKeys("title"), Name: "title"},
		},
	}

	// @tenantScoped Issue: scoped->scoped CASCADE FK, scoped->scoped SET NULL FK, scoped->global User FK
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

	// Shared behavior table (Numbering counts): BehaviorTable.RowField == "" -> composite PK ("tenant_id", "key")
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

	// Companion tables for @attachments and @searchable
	schema.Types["ProjectAttachments"] = &ir.TypeDef{
		Name:         "ProjectAttachments",
		Role:         ir.RoleDBTable,
		Origin:       ir.OriginAttachments,
		TenantScoped: true,
		RowTable:     &ir.RowTable{Row: "Project", RowField: "project"},
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: uuidRef, Required: true, Key: true},
			{Name: "project", TypeRef: ir.TypeRef{Name: "Project"}, Required: true, Relation: &ir.RelationDef{Type: "Project", OnDelete: "CASCADE"}},
			{Name: ir.AttObjectKeyField, TypeRef: strRef, Required: true},
			{Name: ir.AttContentHashField, TypeRef: strRef, Required: true},
			{Name: ir.AttStateField, TypeRef: strRef, Required: true},
			{Name: ir.AttExtractedField, TypeRef: strRef},
		},
	}
	schema.Types[ir.SearchIndexTypeName] = &ir.TypeDef{
		Name:         ir.SearchIndexTypeName,
		Role:         ir.RoleDBTable,
		Origin:       ir.OriginSearch,
		SearchIndex:  true,
		TenantScoped: true,
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: uuidRef, Required: true, Key: true, Origin: ir.OriginSearch},
			{Name: ir.SearchSourceTableField, TypeRef: strRef, Required: true, Origin: ir.OriginSearch},
			{Name: ir.SearchSourceKeyField, TypeRef: strRef, Required: true, Origin: ir.OriginSearch},
			{Name: ir.SearchTitleField, TypeRef: strRef, Required: true, Origin: ir.OriginSearch},
			{Name: ir.SearchBodyField, TypeRef: strRef, Required: true, Origin: ir.OriginSearch},
			{Name: ir.SearchCommentsField, TypeRef: strRef, Required: true, Origin: ir.OriginSearch},
			{Name: ir.SearchFilesField, TypeRef: strRef, Required: true, Origin: ir.OriginSearch},
			{Name: ir.SearchAudienceField, TypeRef: ir.TypeRef{Name: "Identity.UUID", IsArray: true}, Origin: ir.OriginSearch},
			{Name: ir.SearchAgentsField, TypeRef: strRef, Required: true, Origin: ir.OriginSearch},
			{Name: ir.SearchIndexedAtField, TypeRef: dtRef, Required: true, Origin: ir.OriginSearch},
		},
		Indexes: []ir.IndexDef{
			{Keys: ir.IndexKeys(ir.SearchSourceTableField, ir.SearchSourceKeyField), Unique: true, Name: "source", Origin: ir.OriginSearch},
		},
	}

	// Tenant-scoped queues
	schema.Types["ProjectUpdated"] = &ir.TypeDef{
		Name:         "ProjectUpdated",
		Role:         ir.RoleEmbeddedStruct,
		TenantScoped: true,
		Queue:        &ir.QueueDef{Key: "projectId", OnDuplicate: ir.QueueOnDuplicateReplace, Serialize: true},
		Fields: []*ir.FieldDef{
			{Name: "projectId", TypeRef: uuidRef, Required: true},
		},
	}
	schema.Types["AttachmentReleased"] = &ir.TypeDef{
		Name:         "AttachmentReleased",
		Role:         ir.RoleEmbeddedStruct,
		TenantScoped: true,
		Queue:        &ir.QueueDef{},
		Fields: []*ir.FieldDef{
			{Name: ir.AttObjectKeyField, TypeRef: strRef, Required: true},
			{Name: ir.AttContentHashField, TypeRef: strRef, Required: true},
			{Name: "reason", TypeRef: strRef, Required: true},
		},
	}
	schema.Types["SearchIndexing"] = &ir.TypeDef{
		Name:         "SearchIndexing",
		Role:         ir.RoleEmbeddedStruct,
		TenantScoped: true,
		Queue:        &ir.QueueDef{Keys: ir.SearchIndexingFields, OnDuplicate: ir.QueueOnDuplicateSkip, Serialize: true},
		Fields: []*ir.FieldDef{
			{Name: ir.SearchSourceTableField, TypeRef: strRef, Required: true},
			{Name: ir.SearchSourceKeyField, TypeRef: strRef, Required: true},
		},
	}

	tenancy.Expand(schema)
	tenancy.ExpandPostVerify(schema)
	return schema
}

func TestTenancyPostgresDDL(t *testing.T) {
	schema := multiTenantTestSchema()
	schema.Types["EventLog"] = &ir.TypeDef{
		Name: "EventLog", Role: ir.RoleDBTable, TenantScoped: true,
		MCPEvents: &ir.MCPEventsDef{Part: ir.MCPEventsPartLog},
	}
	schema.Scalars["Generic.JSON"] = &ir.ScalarDef{Name: "Generic.JSON", Primitive: "string", TypeMappings: map[string]string{"sql": "JSONB"}}
	mcpevents.Expand(schema)
	out, err := Generate(schema, Options{SchemaName: "saas-db"})
	if err != nil {
		t.Fatalf("Generate failed: %v", err)
	}
	dir := t.TempDir()
	if err := WriteDDL(out, dir); err != nil {
		t.Fatalf("WriteDDL failed: %v", err)
	}
	createBytes, err := os.ReadFile(filepath.Join(dir, "create.sql"))
	if err != nil {
		t.Fatal(err)
	}
	dropBytes, err := os.ReadFile(filepath.Join(dir, "drop.sql"))
	if err != nil {
		t.Fatal(err)
	}
	createSQL := string(createBytes)
	dropSQL := string(dropBytes)

	// Verify tenant_id column, composite uniques, composite PK, composite FKs,
	// Postgres 15+ ON DELETE SET NULL ("parent_id"), join table, history table,
	// queue table, triggers, and RLS statements.
	wantSubstrings := []string{
		"CREATE UNIQUE INDEX uq_workspace_tenant_host_lower ON workspace USING BTREE ((lower(domain)))",
		"CREATE INDEX idx_event_log_seq ON event_log USING BTREE (\"tenant_id\", seq)",
		"CREATE INDEX idx_event_log_event_id_name ON event_log USING BTREE (\"tenant_id\", event_id, \"name\")",
		// Project: tenant_id, inline PK, UNIQUE ("tenant_id", id), UNIQUE ("tenant_id", slug)
		`CREATE TABLE project (` + "\n" + `  "tenant_id" UUID NOT NULL,`,
		`UNIQUE ("tenant_id", id),`,
		`UNIQUE ("tenant_id", slug)` + "\n" + `);`,
		// Project unique indexes lead with "tenant_id"
		`CREATE UNIQUE INDEX uq_project_code_slug ON project USING BTREE ("tenant_id", code, slug);`,
		`CREATE UNIQUE INDEX uq_project_slug_lower ON project USING BTREE ("tenant_id", (lower(slug)));`,
		// Non-unique index does NOT prepend tenant_id
		`CREATE INDEX idx_project_title ON project USING BTREE (title);`,
		// Issue: composite same-tenant FKs (CASCADE and SET NULL ("parent_id")) and global User FK
		`FOREIGN KEY ("tenant_id", project_id)` + "\n" + `  REFERENCES project("tenant_id", id)` + "\n" + `  ON DELETE CASCADE;`,
		`FOREIGN KEY ("tenant_id", parent_id)` + "\n" + `  REFERENCES issue("tenant_id", id)` + "\n" + `  ON DELETE SET NULL ("parent_id");`,
		`FOREIGN KEY (reporter_id)` + "\n" + `  REFERENCES "user"(id)` + "\n" + `  ON DELETE RESTRICT;`,
		// Numbering shared behavior table: composite PRIMARY KEY ("tenant_id", "key"), no inline PRIMARY KEY on "key"
		`CREATE TABLE issue_numbering_counts (` + "\n" + `  "tenant_id" UUID NOT NULL,` + "\n" + `  "key" TEXT NOT NULL,`,
		`PRIMARY KEY ("tenant_id", "key")`,
		// @manyToMany join table: tenant_id, composite PK, tenant FK, composite Left/Right FKs
		`CREATE TABLE project_tag (` + "\n" + `  "tenant_id" UUID NOT NULL,`,
		`PRIMARY KEY ("tenant_id", project_id, tag_id)`,
		`ADD CONSTRAINT fk_project_tag_tenant_id` + "\n" + `  FOREIGN KEY ("tenant_id")` + "\n" + `  REFERENCES workspace(id)` + "\n" + `  ON DELETE CASCADE;`,
		`ADD CONSTRAINT fk_project_tag_project_id` + "\n" + `  FOREIGN KEY ("tenant_id", project_id)` + "\n" + `  REFERENCES project("tenant_id", id)` + "\n" + `  ON DELETE CASCADE;`,
		`ADD CONSTRAINT fk_project_tag_tag_id` + "\n" + `  FOREIGN KEY ("tenant_id", tag_id)` + "\n" + `  REFERENCES tag("tenant_id", id)` + "\n" + `  ON DELETE CASCADE;`,
		// @versioned history table: tenant_id column, tenant-prefixed indexes, capture function includes tenant_id
		`CREATE TABLE project_history (` + "\n" + `  history_id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,` + "\n" + `  "tenant_id" UUID NOT NULL,`,
		`CREATE UNIQUE INDEX uq_project_history_id_version ON project_history ("tenant_id", id, _version);`,
		`CREATE INDEX idx_project_history_id_recorded ON project_history ("tenant_id", id, recorded_at);`,
		`INSERT INTO project_history ("tenant_id", id, _version, operation, data)`,
		`OLD."tenant_id",`,
		`VALUES (NEW."tenant_id", NEW.id, NEW._version, TG_OP,`,
		// @queue: tenant_id column, FK to workspace, tenant-prefixed key indexes
		`CREATE TABLE project_updated_queue (` + "\n" + `  "tenant_id" UUID NOT NULL,`,
		`ADD CONSTRAINT fk_project_updated_queue_tenant_id` + "\n" + `  FOREIGN KEY ("tenant_id")` + "\n" + `  REFERENCES workspace(id)` + "\n" + `  ON DELETE CASCADE;`,
		`CREATE UNIQUE INDEX uq_project_updated_queue_ready_key ON project_updated_queue USING BTREE ("tenant_id", project_id) WHERE state = 'ready';`,
		`CREATE UNIQUE INDEX uq_project_updated_queue_claimed_key ON project_updated_queue USING BTREE ("tenant_id", project_id) WHERE state = 'claimed';`,
		// @enqueueOnChange trigger includes tenant_id
		`INSERT INTO project_updated_queue ("tenant_id", project_id) VALUES (NEW."tenant_id", NEW.id)`,
		// @attachments release trigger includes tenant_id
		`INSERT INTO attachment_released_queue ("tenant_id", object_key, content_hash, reason)`,
		`SELECT DISTINCT ON (o."tenant_id", o.object_key) o."tenant_id", o.object_key, o.content_hash, 'detached' FROM old_rows AS o;`,
		// @searchable trigger scopes search_index WHERE by tenant_id and enqueues with tenant_id
		`DELETE FROM search_index WHERE "tenant_id" = OLD."tenant_id" AND source_table = 'Project'`,
		`INSERT INTO search_indexing_queue ("tenant_id", source_table, source_key)`,
		`VALUES (NEW."tenant_id", 'Project', NEW.id::text)`,
		// UserRoleGrant is tenant-scoped
		`CREATE TABLE user_role_grant (` + "\n" + `  "tenant_id" UUID NOT NULL,`,
		`CREATE UNIQUE INDEX uq_user_role_grant_user_role ON user_role_grant USING BTREE ("tenant_id", user_id, role_id);`,
		// Postgres RLS enabled + forced + policy on entity, join, history, queue, and grant tables
		`ALTER TABLE "project" ENABLE ROW LEVEL SECURITY;`,
		`ALTER TABLE "project" FORCE ROW LEVEL SECURITY;`,
		`CREATE POLICY "project_tenant_isolation" ON "project"`,
		`USING (current_setting('app.tenant_bypass', true) = 'on' OR "tenant_id" = NULLIF(current_setting('app.tenant_id', true), '')::uuid)`,
		`ALTER TABLE "issue" ENABLE ROW LEVEL SECURITY;`,
		`ALTER TABLE "issue_numbering_counts" ENABLE ROW LEVEL SECURITY;`,
		`ALTER TABLE "project_tag" ENABLE ROW LEVEL SECURITY;`,
		`ALTER TABLE "project_history" ENABLE ROW LEVEL SECURITY;`,
		`ALTER TABLE "project_updated_queue" ENABLE ROW LEVEL SECURITY;`,
		`ALTER TABLE "search_index" ENABLE ROW LEVEL SECURITY;`,
		`ALTER TABLE "user_role_grant" ENABLE ROW LEVEL SECURITY;`,
	}
	for _, want := range wantSubstrings {
		if !strings.Contains(createSQL, want) {
			t.Errorf("create.sql missing expected snippet:\n%s\n\nFull create.sql:\n%s", want, createSQL)
		}
	}

	// Non-scoped tables (@tenant, @tenantMembers, @tenantGlobal) MUST NOT have RLS.
	for _, globalTable := range []string{"workspace", "workspace_member", "user", "user_role"} {
		forbidden := `ALTER TABLE "` + globalTable + `" ENABLE ROW LEVEL SECURITY;`
		if strings.Contains(createSQL, forbidden) {
			t.Errorf("create.sql unexpectedly emitted RLS on non-scoped table %s", globalTable)
		}
	}

	// Verify drop.sql drops all created tables cleanly.
	for _, drop := range []string{
		`DROP TABLE IF EXISTS project_history CASCADE;`,
		`DROP TABLE IF EXISTS project_tag CASCADE;`,
		`DROP TABLE IF EXISTS project CASCADE;`,
		`DROP TABLE IF EXISTS issue_numbering_counts CASCADE;`,
		`DROP TABLE IF EXISTS workspace CASCADE;`,
	} {
		if !strings.Contains(dropSQL, drop) {
			t.Errorf("drop.sql missing expected statement %q", drop)
		}
	}
}

// TestAUniqueIndexOfATenantLeadsWithIt: a unique index of a @tenantScoped table
// holds the tenant first, once where the schema says so itself, and also before
// a key that names it later.
func TestAUniqueIndexOfATenantLeadsWithIt(t *testing.T) {
	lower := ir.IndexKey{Fields: []string{"label"}, Expression: "lower(label)"}
	for _, tc := range []struct {
		keys []ir.IndexKey
		want string
	}{
		{ir.IndexKeys("label"), "(tenant_id, label)"},
		{ir.IndexKeys("tenantId", "label"), "(tenant_id, label)"},
		{ir.IndexKeys("label", "tenantId"), "(tenant_id, label, tenant_id)"},
		{[]ir.IndexKey{lower}, "(tenant_id, (lower(label)))"},
		{append(ir.IndexKeys("tenantId"), lower), "(tenant_id, (lower(label)))"},
		{append(ir.IndexKeys("-label"), lower), "(tenant_id, label DESC, (lower(label)))"},
	} {
		schema := multiTenantTestSchema()
		tag := schema.Types["Tag"]
		tag.Fields = append(tag.Fields, &ir.FieldDef{Name: "tenantId", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true})
		tag.Indexes = []ir.IndexDef{{Keys: tc.keys, Unique: true, Name: "once"}}
		out, err := Generate(schema, Options{SchemaName: "saas-db"})
		if err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		if err := WriteDDL(out, dir); err != nil {
			t.Fatal(err)
		}
		create, err := os.ReadFile(filepath.Join(dir, "create.sql"))
		if err != nil {
			t.Fatal(err)
		}
		_, line, _ := strings.Cut(string(create), "tag_once ON tag USING BTREE ")
		line, _, _ = strings.Cut(line, ";")
		if line = strings.ReplaceAll(line, `"`, ""); line != tc.want {
			t.Errorf("%v: the index is over %s, want %s", tc.keys, line, tc.want)
		}
	}
}

func TestTenancyPolicyNameTruncation(t *testing.T) {
	longName := strings.Repeat("a", 55) // + "_tenant_isolation" (17) = 72 > 63
	rls := buildTenantRLS(longName)
	if len(rls.PolicyName) > postgresIdentifierLimit {
		t.Fatalf("PolicyName length = %d, want <= %d: %q", len(rls.PolicyName), postgresIdentifierLimit, rls.PolicyName)
	}
	if len(rls.PolicyName) != postgresIdentifierLimit {
		t.Fatalf("PolicyName length = %d, want %d: %q", len(rls.PolicyName), postgresIdentifierLimit, rls.PolicyName)
	}
}

func enableTenancyOnFixture(schema *ir.Schema) {
	if schema.Scalars == nil {
		schema.Scalars = map[string]*ir.ScalarDef{}
	}
	if _, ok := schema.Scalars["Identity.UUID"]; !ok {
		schema.Scalars["Identity.UUID"] = &ir.ScalarDef{
			Name:              "Identity.UUID",
			LanguagePrimitive: ir.LanguageString,
			TypeMappings:      map[string]string{"sql": "UUID"},
		}
	}
	schema.Tenancy = &ir.TenancyConfig{
		Table:         "Workspace",
		DefaultScoped: true,
	}
	schema.Types["Workspace"] = &ir.TypeDef{
		Name:   "Workspace",
		Role:   ir.RoleDBTable,
		Tenant: &ir.TenantDef{},
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, Key: true},
		},
	}
	tenancy.Expand(schema)
	tenancy.ExpandPostVerify(schema)
}

func TestTenancyTriggersFromFixtures(t *testing.T) {
	t.Run("access_team_members_and_audience", func(t *testing.T) {
		schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-access-db"))
		if err != nil {
			t.Fatal(err)
		}
		enableTenancyOnFixture(schema)
		out, err := Generate(schema, Options{SchemaName: "fixture-access-db"})
		if err != nil {
			t.Fatalf("Generate failed: %v", err)
		}
		if len(out.TeamMemberChecks) != 1 {
			t.Fatalf("TeamMemberChecks = %d, want 1", len(out.TeamMemberChecks))
		}
		check := out.TeamMemberChecks[0]
		pgCheck := check.FunctionSQL()
		// Account (@user) stays global while Team is tenant-scoped.
		if !strings.Contains(pgCheck, `NOT EXISTS (SELECT 1 FROM team WHERE "tenant_id" = NEW."tenant_id" AND id = NEW.member)`) {
			t.Errorf("Postgres TeamMemberCheck should scope team lookup by tenant_id:\n%s", pgCheck)
		}
		if strings.Contains(pgCheck, `FROM account WHERE "tenant_id"`) {
			t.Errorf("Postgres TeamMemberCheck should not scope global account lookup by tenant_id:\n%s", pgCheck)
		}
		sqliteChecks := check.SQLiteTriggers(sqliteQuote)
		if len(sqliteChecks) != 2 {
			t.Fatalf("SQLite TeamMemberChecks = %d, want 2", len(sqliteChecks))
		}
		if !strings.Contains(sqliteChecks[0].Definition, `FROM "team" WHERE "tenant_id" = NEW."tenant_id" AND "id" = NEW."member"`) {
			t.Errorf("SQLite TeamMemberCheck should scope team lookup by tenant_id:\n%s", sqliteChecks[0].Definition)
		}
		// TeamMemberClear: team clear scopes by tenant_id; account clear does not.
		for _, clear := range out.TeamMemberClears {
			fn := clear.FunctionSQL()
			sq := clear.SQLiteTrigger(sqliteQuote).Definition
			if clear.Table == "team" {
				if !strings.Contains(fn, `WHERE m."tenant_id" = o."tenant_id" AND m.member = o.id;`) {
					t.Errorf("Postgres team clear missing tenant_id filter:\n%s", fn)
				}
				if !strings.Contains(sq, `WHERE "tenant_id" = OLD."tenant_id" AND "member" = OLD."id";`) {
					t.Errorf("SQLite team clear missing tenant_id filter:\n%s", sq)
				}
			} else if clear.Table == "account" {
				if strings.Contains(fn, `m."tenant_id" = o."tenant_id"`) {
					t.Errorf("Postgres global account clear should not filter by o.tenant_id:\n%s", fn)
				}
			}
		}
		// Audience triggers (with inheritFrom parent) and cascades include tenant_id.
		if len(out.AudienceTriggers) == 0 {
			t.Fatal("expected AudienceTriggers in fixture-access-db")
		}
		var sawInherit bool
		for _, a := range out.AudienceTriggers {
			if a.Parent != "" {
				sawInherit = true
				pg := a.FunctionSQL()
				if !strings.Contains(pg, `"tenant_id" = NEW."tenant_id"`) {
					t.Errorf("Postgres AudienceTrigger %s missing parent tenant_id filter:\n%s", a.FunctionName, pg)
				}
				sq := a.SQLiteTriggers(sqliteQuote)[0].Definition
				if !strings.Contains(sq, `audience_parent."tenant_id" = `) {
					t.Errorf("SQLite AudienceTrigger %s missing parent tenant_id filter:\n%s", a.FunctionName, sq)
				}
			}
		}
		if !sawInherit {
			t.Error("expected at least one AudienceTrigger with inheritFrom parent in fixture-access-db")
		}
		if len(out.AudienceCascades) == 0 {
			t.Fatal("expected AudienceCascades in fixture-access-db")
		}
		for _, c := range out.AudienceCascades {
			pg := c.FunctionSQL()
			if !strings.Contains(pg, `"tenant_id" = NEW."tenant_id"`) {
				t.Errorf("Postgres AudienceCascade %s missing tenant_id filter:\n%s", c.FunctionName, pg)
			}
			sqTrig, err := c.SQLiteTrigger(out.AudienceTriggers, sqliteQuote)
			if err != nil {
				t.Fatalf("SQLite AudienceCascade %s failed: %v", c.FunctionName, err)
			}
			if !strings.Contains(sqTrig.Definition, `"tenant_id" = NEW."tenant_id"`) {
				t.Errorf("SQLite AudienceCascade %s missing tenant_id filter:\n%s", c.FunctionName, sqTrig.Definition)
			}
		}
	})

	t.Run("references_and_attachments", func(t *testing.T) {
		schema, err := loader.LoadService(referencesFixture)
		if err != nil {
			t.Fatal(err)
		}
		enableTenancyOnFixture(schema)
		out, err := Generate(schema, Options{SchemaName: "fixture-references-db"})
		if err != nil {
			t.Fatalf("Generate failed: %v", err)
		}
		if len(out.ReferencesClears) == 0 {
			t.Fatal("expected ReferencesClears in fixture-references-db")
		}
		for _, rc := range out.ReferencesClears {
			pg := rc.FunctionSQL()
			sq := rc.SQLiteTrigger(sqliteQuote).Definition
			if rc.TenantScoped {
				if !strings.Contains(pg, `r."tenant_id" = o."tenant_id"`) {
					t.Errorf("Postgres ReferencesClear %s missing tenant_id match:\n%s", rc.FunctionName, pg)
				}
				if !strings.Contains(sq, `"tenant_id" = OLD."tenant_id"`) {
					t.Errorf("SQLite ReferencesClear %s missing tenant_id match:\n%s", rc.FunctionName, sq)
				}
			} else {
				// Non-scoped target (e.g. @tenant Workspace) has no tenant_id column of its own.
				if strings.Contains(pg, `o."tenant_id"`) {
					t.Errorf("Postgres ReferencesClear %s should not reference o.tenant_id:\n%s", rc.FunctionName, pg)
				}
				if strings.Contains(sq, `OLD."tenant_id"`) {
					t.Errorf("SQLite ReferencesClear %s should not reference OLD.tenant_id:\n%s", rc.FunctionName, sq)
				}
			}
			if !strings.Contains(pg, `RETURNING r."tenant_id" AS tenant_id,`) {
				t.Errorf("Postgres ReferencesClear %s missing tenant_id RETURNING:\n%s", rc.FunctionName, pg)
			}
			if !strings.Contains(sq, `INSERT INTO "reference_cleared_queue" ("tenant_id",`) {
				t.Errorf("SQLite ReferencesClear %s missing tenant_id queue INSERT:\n%s", rc.FunctionName, sq)
			}
		}
	})

	t.Run("change_and_target_change_triggers", func(t *testing.T) {
		schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-recurrence-db"))
		if err != nil {
			t.Fatal(err)
		}
		enableTenancyOnFixture(schema)
		out, err := Generate(schema, Options{SchemaName: "fixture-recurrence-db"})
		if err != nil {
			t.Fatalf("Generate failed: %v", err)
		}
		if len(out.ChangeTriggers) == 0 {
			t.Fatal("expected ChangeTriggers in fixture-recurrence-db")
		}
		for _, ct := range out.ChangeTriggers {
			pg := ct.FunctionSQL()
			if !strings.Contains(pg, `("tenant_id", "row_key",`) {
				t.Errorf("Postgres ChangeTrigger %s missing tenant_id column:\n%s", ct.FunctionName, pg)
			}
			if !strings.Contains(pg, `OLD."tenant_id"`) || !strings.Contains(pg, `NEW."tenant_id"`) {
				t.Errorf("Postgres ChangeTrigger %s missing OLD/NEW tenant_id:\n%s", ct.FunctionName, pg)
			}
			sq := ct.SQLiteTriggers(sqliteQuote)[0].Definition
			if !strings.Contains(sq, `("tenant_id", "row_key",`) {
				t.Errorf("SQLite ChangeTrigger %s missing tenant_id column:\n%s", ct.FunctionName, sq)
			}
		}
		if len(out.TargetChangeTriggers) == 0 {
			t.Fatal("expected TargetChangeTriggers in fixture-recurrence-db")
		}
		tc := out.TargetChangeTriggers[0]
		pgTC := tc.FunctionSQL()
		if !strings.Contains(pgTC, `("tenant_id", "row_key",`) {
			t.Errorf("Postgres TargetChangeTrigger missing tenant_id column:\n%s", pgTC)
		}
		if !strings.Contains(pgTC, `WHERE h."tenant_id" OPERATOR(pg_catalog.=) NEW."tenant_id" AND h."contract_id" OPERATOR(pg_catalog.=) NEW."id";`) {
			t.Errorf("Postgres TargetChangeTrigger missing tenant_id WHERE clause:\n%s", pgTC)
		}
		sqTC := tc.SQLiteTrigger(sqliteQuote).Definition
		if !strings.Contains(sqTC, `WHERE h."tenant_id" = NEW."tenant_id" AND h."contract_id" = NEW."id";`) {
			t.Errorf("SQLite TargetChangeTrigger missing tenant_id WHERE clause:\n%s", sqTC)
		}
	})

	t.Run("hasMany_composite_fk", func(t *testing.T) {
		schema := ir.NewSchema("hasmany-db", ir.SchemaKindDB)
		schema.Scalars["Identity.UUID"] = &ir.ScalarDef{Name: "Identity.UUID", LanguagePrimitive: ir.LanguageString, TypeMappings: map[string]string{"sql": "UUID"}}
		uuidRef := ir.TypeRef{Name: "Identity.UUID"}
		schema.Types["Board"] = &ir.TypeDef{
			Name: "Board",
			Role: ir.RoleDBTable,
			Fields: []*ir.FieldDef{
				{Name: "id", TypeRef: uuidRef, Required: true, Key: true},
				{Name: "cards", TypeRef: ir.TypeRef{Name: "Card", IsArray: true}, HasMany: true},
			},
		}
		schema.Types["Card"] = &ir.TypeDef{
			Name: "Card",
			Role: ir.RoleDBTable,
			Fields: []*ir.FieldDef{
				{Name: "id", TypeRef: uuidRef, Required: true, Key: true},
				{Name: "title", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
			},
		}
		enableTenancyOnFixture(schema)
		out, err := Generate(schema, Options{SchemaName: "hasmany-db"})
		if err != nil {
			t.Fatalf("Generate failed: %v", err)
		}
		createBytes, err := renderTemplate("create.tmpl", out)
		if err != nil {
			t.Fatal(err)
		}
		createSQL := string(createBytes)
		want := "ALTER TABLE card\n  ADD CONSTRAINT fk_card_board_id\n  FOREIGN KEY (\"tenant_id\", board_id)\n  REFERENCES board(\"tenant_id\", id)\n  ON DELETE CASCADE;"
		if !strings.Contains(createSQL, want) {
			t.Errorf("create.sql missing @hasMany composite FK:\nwant:\n%s\ngot:\n%s", want, createSQL)
		}
	})
}
