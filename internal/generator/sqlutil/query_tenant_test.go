package sqlutil_test

import (
	"reflect"
	"slices"
	"strings"
	"testing"

	. "github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

func tenantQuerySchema() *ir.Schema {
	s := ir.NewSchema("tenant-db", ir.SchemaKindDB)
	s.Scalars["Identity.UUID"] = &ir.ScalarDef{
		Name:              "Identity.UUID",
		LanguagePrimitive: ir.LanguageString,
		TypeMappings:      map[string]string{"sql": "UUID"},
	}
	s.Types["Workspace"] = &ir.TypeDef{
		Name:   "Workspace",
		Role:   ir.RoleDBTable,
		Tenant: &ir.TenantDef{},
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, Key: true},
		},
	}
	s.Types["Folder"] = &ir.TypeDef{
		Name:         "Folder",
		Role:         ir.RoleDBTable,
		TenantScoped: true,
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, Key: true},
			{Name: "slug", TypeRef: ir.TypeRef{Name: "string"}, Required: true, Unique: true},
		},
		Indexes: []ir.IndexDef{
			{Keys: []ir.IndexKey{{Fields: []string{"slug"}, Expression: "lower(slug)"}}, Unique: true, Name: "lower_slug"},
		},
	}
	s.Types["Document"] = &ir.TypeDef{
		Name:         "Document",
		Role:         ir.RoleDBTable,
		TenantScoped: true,
		Audience:     &ir.AudienceDef{},
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, Key: true},
			{Name: "folder", TypeRef: ir.TypeRef{Name: "Folder"}, Required: true, Relation: &ir.RelationDef{Type: "Folder"}},
			{Name: "title", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
			{Name: ir.EffectiveAudienceField, TypeRef: ir.TypeRef{Name: "Identity.UUID", IsArray: true}, Origin: ir.OriginAccess},
			{Name: ir.EffectiveAgentsField, TypeRef: ir.TypeRef{Name: "string"}, Required: true, Origin: ir.OriginAccess},
		},
	}
	s.Types["DocumentSummary"] = &ir.TypeDef{
		Name: "DocumentSummary",
		Role: ir.RoleProjection,
		Projection: &ir.ProjectionDef{
			Name:   "document_summary",
			Source: "Document",
		},
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true, ProjectedFrom: "base.id"},
			{Name: "title", TypeRef: ir.TypeRef{Name: "string"}, Required: true, ProjectedFrom: "base.title"},
		},
	}
	s.Types["DocCount"] = &ir.TypeDef{
		Name: "DocCount",
		Role: ir.RoleProjection,
		Projection: &ir.ProjectionDef{
			Name:   "doc_count",
			Source: "Document",
		},
		Fields: []*ir.FieldDef{
			{Name: "title", TypeRef: ir.TypeRef{Name: "string"}, Required: true, ProjectedFrom: "base.title"},
		},
	}
	s.Types["PlainParams"] = &ir.TypeDef{
		Name: "PlainParams",
		Role: ir.RoleEmbeddedStruct,
		Fields: []*ir.FieldDef{
			{Name: "search", TypeRef: ir.TypeRef{Name: "string"}},
		},
	}
	s.Types["PlainRow"] = &ir.TypeDef{
		Name: "PlainRow",
		Role: ir.RoleEmbeddedStruct,
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true},
			{Name: "title", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
		},
	}
	return s
}

func TestScanQueryTenantMarks(t *testing.T) {
	scan, err := ScanQuery(`SELECT d.id FROM public.document AS d JOIN folder f ON f.id = d.folder_id AND :tenant( F )
		WHERE :tenant("d") AND x = :tenant AND EXISTS (SELECT 1 FROM document WHERE :tenant(document))`)
	if err != nil {
		t.Fatal(err)
	}
	var aliases []string
	for _, use := range scan.Tenant {
		aliases = append(aliases, use.Alias)
	}
	if want := []string{"f", "d", "document"}; !reflect.DeepEqual(aliases, want) {
		t.Errorf("tenant marks = %v, want %v", aliases, want)
	}
	if len(scan.Params) != 1 || scan.Params[0].Name != "tenant" {
		t.Errorf("params = %+v, want [:tenant]", scan.Params)
	}
	for _, sql := range []string{
		"SELECT 1 FROM t WHERE :tenant()",
		"SELECT 1 FROM t WHERE :tenant(a b)",
		`SELECT 1 FROM t WHERE :tenant("a)`,
	} {
		if _, err := ScanQuery(sql); err == nil || !strings.Contains(err.Error(), ":tenant mark") {
			t.Errorf("%s: got %v, want :tenant mark error", sql, err)
		}
	}
}

func TestFillTenantMarks(t *testing.T) {
	got := FillTenantMarks("a %%T{0} %T{0} %A{0} %s %T{1}%d", func(i int) string {
		return []string{"d.\"tenant_id\" LIKE '5%'", "f.\"tenant_id\" = $1"}[i]
	})
	want := "a %%T{0} d.\"tenant_id\" LIKE '5%%' %A{0} %s f.\"tenant_id\" = $1%d"
	if got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
}

func TestQueriesOfTenantMarksAndInterleaving(t *testing.T) {
	s := tenantQuerySchema()
	s.Types["FolderDocs"] = &ir.TypeDef{
		Name: "FolderDocs",
		Role: ir.RoleQuery,
		Query: &ir.QueryDef{
			Name:   "folderDocs",
			Params: "PlainParams",
			Row:    "PlainRow",
			SQL:    "SELECT d.id, d.title FROM document d JOIN folder f ON f.id = d.folder_id AND :tenant(f) WHERE :tenant(d) AND :audience(d) AND (:search::text IS NULL OR d.title = :search)",
			Page:   &ir.QueryPage{Key: []string{"title", "id"}},
		},
	}
	s.Types["SummaryDocs"] = &ir.TypeDef{
		Name: "SummaryDocs",
		Role: ir.RoleQuery,
		Query: &ir.QueryDef{
			Name:   "summaryDocs",
			Params: "PlainParams",
			Row:    "PlainRow",
			SQL:    "SELECT s.id, s.title FROM document_summary s WHERE :tenant(s) AND :audience(s) AND :search::text IS NULL",
		},
	}

	queries, err := QueriesOf(s, nil)
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]QueryModel{}
	for _, q := range queries {
		byName[q.Name] = q
	}

	fd := byName["folderDocs"]
	if len(fd.TenantUnmarked) != 0 {
		t.Fatalf("folderDocs TenantUnmarked = %v, want empty", fd.TenantUnmarked)
	}
	wantMarks := []QueryTenantMark{
		{Alias: "f", Table: "Folder", Column: `f."tenant_id"`},
		{Alias: "d", Table: "Document", Column: `d."tenant_id"`},
	}
	if !reflect.DeepEqual(fd.Tenant, wantMarks) {
		t.Fatalf("folderDocs Tenant = %+v, want %+v", fd.Tenant, wantMarks)
	}
	if fd.Tenant[0].Directive(0) != "%T{0}" || fd.Tenant[1].Directive(1) != "%T{1}" {
		t.Errorf("unexpected directives: %q, %q", fd.Tenant[0].Directive(0), fd.Tenant[1].Directive(1))
	}
	if !strings.Contains(fd.Text, "AND %T{0} WHERE %T{1} AND %A{0}") {
		t.Errorf("folderDocs.Text = %s", fd.Text)
	}
	if !strings.Contains(fd.Page.First, "%T{0}") || !strings.Contains(fd.Page.SQLiteAfter, "%T{1}") {
		t.Errorf("paged statements did not preserve tenant directives: %s / %s", fd.Page.First, fd.Page.SQLiteAfter)
	}
	for _, st := range append(fd.Statements(), fd.SQLiteStatements()...) {
		if strings.Contains(st.SQL, "%T") || strings.Contains(st.SQL, "%A") {
			t.Errorf("statement %s still contains directives: %s", st.Label, st.SQL)
		}
		if !strings.Contains(st.SQL, `(f."tenant_id" IS NOT NULL)`) || !strings.Contains(st.SQL, `(d."tenant_id" IS NOT NULL)`) {
			t.Errorf("statement %s missing prepared tenant condition: %s", st.Label, st.SQL)
		}
	}

	sd := byName["summaryDocs"]
	if len(sd.Tenant) != 1 || sd.Tenant[0].Probe != `s.id IN (SELECT document.id FROM document%s)` || sd.Tenant[0].Column != `document."tenant_id"` {
		t.Fatalf("summaryDocs Tenant = %+v", sd.Tenant)
	}
	wantProbe := `s.id IN (SELECT document.id FROM document WHERE document."tenant_id" IS NOT NULL)`
	if got := sd.Tenant[0].PrepareCondition(); got != wantProbe {
		t.Fatalf("summaryDocs PrepareCondition = %q, want %q", got, wantProbe)
	}
	if st := sd.Statements()[0].SQL; !strings.Contains(st, wantProbe) {
		t.Fatalf("summaryDocs statement = %s", st)
	}
}

func TestQueriesOfTenantStrayAndUnmarked(t *testing.T) {
	t.Run("refuses stray :tenant alias", func(t *testing.T) {
		s := tenantQuerySchema()
		s.Types["Bad"] = &ir.TypeDef{
			Name: "Bad",
			Role: ir.RoleQuery,
			Query: &ir.QueryDef{
				Name:   "bad",
				Params: "PlainParams",
				Row:    "PlainRow",
				SQL:    "SELECT d.id, d.title FROM document d WHERE :tenant(x) AND :search::text IS NULL",
			},
		}
		if _, err := QueriesOf(s, nil); err == nil || !strings.Contains(err.Error(), ":tenant(x) names x, which is no alias of a @tenantScoped table") {
			t.Fatalf("got %v, want stray :tenant error", err)
		}
	})

	t.Run("lists unmarked table and non-source-keyed view", func(t *testing.T) {
		s := tenantQuerySchema()
		s.Types["Unmarked"] = &ir.TypeDef{
			Name: "Unmarked",
			Role: ir.RoleQuery,
			Query: &ir.QueryDef{
				Name:   "unmarked",
				Params: "PlainParams",
				Row:    "PlainRow",
				SQL:    "SELECT d.id, c.title FROM document d JOIN doc_count c ON c.title = d.title WHERE :search::text IS NULL",
			},
		}
		qs, err := QueriesOf(s, nil)
		if err != nil {
			t.Fatal(err)
		}
		want := []string{"document (as d)", "doc_count (as c), a view of the @tenantScoped table document no mark can hold"}
		if !reflect.DeepEqual(qs[0].TenantUnmarked, want) {
			t.Fatalf("TenantUnmarked = %v, want %v", qs[0].TenantUnmarked, want)
		}
	})
}

func TestTableModelAndStatementsTenancyHelpers(t *testing.T) {
	s := tenantQuerySchema()
	tables, err := TablesOf(s, nil)
	if err != nil {
		t.Fatal(err)
	}
	byType := map[string]*TableModel{}
	for i := range tables {
		byType[tables[i].Type] = &tables[i]
	}

	ws := byType["Workspace"]
	if ws.TenantScoped || ws.TenantColumn != "" {
		t.Fatalf("Workspace should not be tenant scoped: %+v", ws)
	}
	wsPG := TableStatementsOf(ws)
	if wsPG.TenantColumn != "" || wsPG.TenantCondition != "" || wsPG.TenantAnd != "" || wsPG.TenantSetLocal != "" || wsPG.TenantBypassLocal != "" {
		t.Fatalf("non-tenant TableStatements must leave tenancy fields empty: %+v", wsPG)
	}

	folder := byType["Folder"]
	if !folder.TenantScoped || folder.TenantColumn != "tenant_id" {
		t.Fatalf("Folder TenantScoped=%v TenantColumn=%q", folder.TenantScoped, folder.TenantColumn)
	}
	pk := folder.UniqueKeyNamed("id")
	if pk == nil || !slices.Equal(pk.Columns, []string{"tenant_id", "id"}) || pk.Conflict != "(tenant_id, id)" {
		t.Fatalf("Folder pk unique key = %+v", pk)
	}
	slug := folder.UniqueKeyNamed("slug")
	if slug == nil || !slices.Equal(slug.Columns, []string{"tenant_id", "slug"}) || slug.Conflict != "(tenant_id, slug)" {
		t.Fatalf("Folder slug unique key = %+v", slug)
	}
	if !strings.Contains(slug.Rows, "WHERE (tenant_id, slug) IN (%s)") {
		t.Errorf("slug.Rows = %s", slug.Rows)
	}
	if slug.Keep != "slug = folder.slug" {
		t.Errorf("slug.Keep = %q, want %q", slug.Keep, "slug = folder.slug")
	}

	// Test expression unique key on a separate column so it is not deduplicated with @unique slug.
	s.Types["Folder"].Fields = append(s.Types["Folder"].Fields, &ir.FieldDef{Name: "code", TypeRef: ir.TypeRef{Name: "string"}, Required: true})
	s.Types["Folder"].Indexes = append(s.Types["Folder"].Indexes, ir.IndexDef{Keys: []ir.IndexKey{{Fields: []string{"code"}, Expression: "lower(code)"}}, Unique: true, Name: "lower_code"})
	tables2, err := TablesOf(s, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := range tables2 {
		if tables2[i].Type == "Folder" {
			exprKey := tables2[i].UniqueKeyNamed("code")
			if exprKey == nil || exprKey.Conflict != "(tenant_id, (lower(code)))" {
				t.Fatalf("expression unique key = %+v", exprKey)
			}
		}
	}

	// An index of a table that declares the tenant's column names it once.
	s.Types["Folder"].Fields = append(s.Types["Folder"].Fields, &ir.FieldDef{Name: "tenantId", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true})
	s.Types["Folder"].Indexes = append(s.Types["Folder"].Indexes, ir.IndexDef{Keys: []ir.IndexKey{{Field: "tenantId"}, {Fields: []string{"code"}, Expression: "upper(code)"}}, Unique: true, Name: "upper_code"})
	tables3, err := TablesOf(s, nil)
	if err != nil {
		t.Fatal(err)
	}
	for i := range tables3 {
		if tables3[i].Type == "Folder" {
			exprKey := tables3[i].UniqueKeyNamed("tenantId,code")
			if exprKey == nil || exprKey.Conflict != "(tenant_id, (upper(code)))" {
				t.Fatalf("the unique key that begins with the tenant = %+v", exprKey)
			}
		}
	}

	pg := TableStatementsOf(folder)
	if err := pg.CheckFormats(); err != nil {
		t.Fatalf("Postgres CheckFormats: %v", err)
	}
	if pg.TenantColumn != "tenant_id" ||
		pg.TenantCondition != `"folder"."tenant_id" = $%d` ||
		pg.TenantAnd != ` AND "tenant_id" = $%d` ||
		pg.TenantSetLocal != "SELECT set_config('app.tenant_id', $1, true)" ||
		pg.TenantBypassLocal != "SELECT set_config('app.tenant_bypass', 'on', true)" {
		t.Fatalf("Postgres tenancy statements = %+v", pg)
	}

	sq := SQLiteTableStatementsOf(folder)
	if err := sq.CheckFormats(); err != nil {
		t.Fatalf("SQLite CheckFormats: %v", err)
	}
	if sq.TenantColumn != "tenant_id" ||
		sq.TenantCondition != `"folder"."tenant_id" = ?%d` ||
		sq.TenantAnd != ` AND "tenant_id" = ?%d` ||
		sq.TenantSetLocal != "" ||
		sq.TenantBypassLocal != "" {
		t.Fatalf("SQLite tenancy statements = %+v", sq)
	}
}

func TestTenantScopedQueueStatements(t *testing.T) {
	td := &ir.TypeDef{
		Name:         "InvoiceSync",
		TenantScoped: true,
		Queue:        &ir.QueueDef{Key: "invoiceId", OnDuplicate: ir.QueueOnDuplicateReplace, Serialize: true},
		Fields: []*ir.FieldDef{
			{Name: "invoiceId", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
			{Name: "payload", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
		},
	}
	spec := QueueSpecOf(td, "invoice_sync_queue", []string{"invoice_id", "payload"}, true)
	if !spec.TenantScoped {
		t.Fatal("QueueSpecOf did not set TenantScoped")
	}

	pg := PostgresQueueStatements(spec)
	if want := "ON CONFLICT (tenant_id, invoice_id) WHERE state = 'ready' DO UPDATE SET payload = excluded.payload, due_at = excluded.due_at, attempts = 0, last_error = NULL, traceparent = excluded.traceparent, updated_at = now()"; pg.Conflict != want {
		t.Errorf("Postgres conflict:\n%s\nwant:\n%s", pg.Conflict, want)
	}
	if !strings.HasSuffix(pg.Claim, "RETURNING q.id::text, q.claim_token::text, q.attempts, q.invoice_id, q.payload, q.traceparent, q.tenant_id::text") {
		t.Errorf("Postgres claim RETURNING:\n%s", pg.Claim)
	}
	if !strings.Contains(pg.Claim, "AND m.tenant_id IS NOT DISTINCT FROM (\n      SELECT m2.tenant_id FROM invoice_sync_queue AS m2") {
		t.Errorf("Postgres serialized claim missing single-tenant restriction:\n%s", pg.Claim)
	}
	if !strings.Contains(pg.Claim, "o.tenant_id = m.tenant_id AND o.invoice_id = m.invoice_id") ||
		!strings.Contains(pg.Claim, "o.tenant_id = m2.tenant_id AND o.invoice_id = m2.invoice_id") {
		t.Errorf("Postgres serialized claim missing tenant-scoped key equality:\n%s", pg.Claim)
	}
	if !strings.Contains(pg.Fail, "p.tenant_id = invoice_sync_queue.tenant_id AND p.invoice_id = invoice_sync_queue.invoice_id") {
		t.Errorf("Postgres fail missing tenant-scoped pending check:\n%s", pg.Fail)
	}

	sq := SQLiteQueueStatements(spec)
	if !strings.HasPrefix(sq.Conflict, "ON CONFLICT (tenant_id, invoice_id) WHERE state = 'ready' DO UPDATE SET") {
		t.Errorf("SQLite conflict:\n%s", sq.Conflict)
	}
	if !strings.HasSuffix(sq.Claim, "RETURNING id, claim_token, attempts, invoice_id, payload, traceparent, tenant_id") {
		t.Errorf("SQLite claim RETURNING:\n%s", sq.Claim)
	}
	if !strings.Contains(sq.Claim, "AND m.tenant_id IS (\n      SELECT m2.tenant_id FROM invoice_sync_queue AS m2") {
		t.Errorf("SQLite serialized claim missing single-tenant restriction:\n%s", sq.Claim)
	}

	// Non-serialized tenant-scoped queue.
	plainSpec := QueueSpec{Table: "email_queue", Columns: []string{"to_addr"}, KeepDone: true, TenantScoped: true}
	pgPlain := PostgresQueueStatements(plainSpec)
	if !strings.Contains(pgPlain.Claim, "AND tenant_id IS NOT DISTINCT FROM (\n      SELECT tenant_id FROM email_queue") {
		t.Errorf("Postgres plain claim missing single-tenant restriction:\n%s", pgPlain.Claim)
	}
	if !strings.HasSuffix(pgPlain.Claim, "RETURNING q.id::text, q.claim_token::text, q.attempts, q.to_addr, q.traceparent, q.tenant_id::text") {
		t.Errorf("Postgres plain claim RETURNING:\n%s", pgPlain.Claim)
	}
	sqPlain := SQLiteQueueStatements(plainSpec)
	if !strings.Contains(sqPlain.Claim, "AND tenant_id IS (\n      SELECT tenant_id FROM email_queue") {
		t.Errorf("SQLite plain claim missing single-tenant restriction:\n%s", sqPlain.Claim)
	}
	if !strings.HasSuffix(sqPlain.Claim, "RETURNING id, claim_token, attempts, to_addr, traceparent, tenant_id") {
		t.Errorf("SQLite plain claim RETURNING:\n%s", sqPlain.Claim)
	}
}
