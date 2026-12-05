package sqlutil_test

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	. "github.com/parable-work/superschematic/internal/generator/sqlutil"
	"github.com/parable-work/superschematic/internal/loader"
	ir "github.com/parable-work/superschematic/ir"
)

// financesTables models fixture-finances-db's tables and its views.
func financesTables(t *testing.T) (map[string]*TableModel, []TableModel) {
	t.Helper()
	schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-finances-db"))
	if err != nil {
		t.Fatal(err)
	}
	tables, err := TablesOf(schema, nil)
	if err != nil {
		t.Fatal(err)
	}
	out := map[string]*TableModel{}
	for i := range tables {
		out[tables[i].Type] = &tables[i]
	}
	views, err := ViewsOf(schema, nil)
	if err != nil {
		t.Fatal(err)
	}
	return out, views
}

// TestRelationsOfAFinanceSchema holds the relations both ORMs include and
// filter through (D90): a table's to-one relations in column order, each a
// probe of the target's keys that leaves a soft-deletable target's deleted
// rows out, and its one-to-many ones, a @hasMany field first, then the
// references no field holds, named for their source in the plural, and by
// the field too where a source points at the table twice.
func TestRelationsOfAFinanceSchema(t *testing.T) {
	tables, _ := financesTables(t)
	line := tables["LineItem"]
	var fields []string
	for _, rel := range line.ToOne {
		fields = append(fields, rel.Field)
	}
	if want := []string{"account", "category", "subCategory", "business", "user"}; !slices.Equal(fields, want) {
		t.Fatalf("LineItem's to-one relations = %v, want %v", fields, want)
	}
	account, category := line.ToOneOf("account"), line.ToOneOf("category")
	if account.Optional || account.Nullable || account.TargetLive != "" {
		t.Errorf("LineItem.account = %+v, want one row: required, and Account keeps no deleted rows", account)
	}
	if !category.Optional || !category.Nullable || category.TargetLive != "category.deleted_at IS NULL" {
		t.Errorf("LineItem.category = %+v, want one or none, its deleted rows left out", category)
	}
	if category.Probe != "line_item.category_id IN (SELECT category.id FROM category%s)" {
		t.Errorf("LineItem.category's probe = %q", category.Probe)
	}
	if parent := tables["Category"].ToOneOf("parent"); parent.Probe != "category.parent_id IN (SELECT category.id FROM category%s)" {
		t.Errorf("Category.parent's probe = %q, which reads its own level's rows", parent.Probe)
	}
	many := func(table string) []string {
		var names []string
		for _, rel := range tables[table].ToMany {
			names = append(names, rel.Name)
		}
		return names
	}
	if got, want := many("LineItem"), []string{"notes"}; !slices.Equal(got, want) {
		t.Errorf("LineItem's one-to-many relations = %v, want %v", got, want)
	}
	if got, want := many("Category"), []string{"categories", "lineItemsByCategory", "lineItemsBySubCategory"}; !slices.Equal(got, want) {
		t.Errorf("Category's one-to-many relations = %v, want %v", got, want)
	}
	// Account's line items are its @hasMany field, which holds the
	// reference of LineItem.account: no second name for them.
	if got, want := many("Account"), []string{"lineItems"}; !slices.Equal(got, want) {
		t.Errorf("Account's one-to-many relations = %v, want %v", got, want)
	}
	if lines := tables["Account"].ToManyNamed("lineItems"); !lines.HasMany || lines.Field != "account" || lines.Column != "account_id" {
		t.Errorf("Account.lineItems = %+v", lines)
	}
	s := TableStatementsOf(line)
	if s.SelectColumn != `"line_item"."%s"` {
		t.Errorf("LineItem's selectColumn = %q", s.SelectColumn)
	}
	if c := PostgresClauses(); c.Or != " OR " || c.Group != "(%s)" {
		t.Errorf("the anyOf clauses = %q and %q", c.Or, c.Group)
	}
}

// TestViewsOfAProjection holds a projection as the ORMs read it (D90): its
// view beside the tables, its columns in the declaration's order named in
// snake case, filtered and sorted as a table's columns of their types,
// keyed by the column that reads its source's key, and its statements the
// reads TableStatementsOf writes over the view; and its search over its
// source's search column (D99), one probe of the source's keys.
func TestViewsOfAProjection(t *testing.T) {
	tables, views := financesTables(t)
	if len(views) != 1 || views[0].Type != "TransactionListRow" {
		t.Fatalf("views = %+v, want TransactionListRow", views)
	}
	view := views[0]
	if view.Name != "transaction_list" || view.Quoted != "transaction_list" || view.Key != "id" || view.KeyField != "id" {
		t.Errorf("the view = %s (%s), keyed by %s", view.Name, view.Quoted, view.Key)
	}
	kinds := map[string]FilterKind{}
	sorts := map[string]bool{}
	for _, c := range view.Columns {
		kinds[c.Field] = c.Filter
		sorts[c.Field] = c.Sortable
	}
	for field, want := range map[string]FilterKind{"id": FilterUUID, "date": FilterDateTime, "amount": FilterInt, "accountName": FilterString, "parentCategoryId": FilterUUID} {
		if kinds[field] != want {
			t.Errorf("%s filters as %q, want %q", field, kinds[field], want)
		}
	}
	// A column that may be null is a sort too (D112).
	if !sorts["date"] || !sorts["amount"] || !sorts["categoryName"] {
		t.Errorf("the view sorts by %v, want date, amount and the nullable categoryName among them", sorts)
	}
	if c := view.Column("parent_category_name"); c == nil || c.Qualified != "transaction_list.parent_category_name" || c.Required {
		t.Errorf("parentCategoryName's column = %+v", c)
	}
	s := TableStatementsOf(&view)
	if s.GetOne != `SELECT "id", "date", "name", "description", "amount", "account_id", "account_name", "provider_name", "category_id", "category_name", "category_color", "parent_category_id", "parent_category_name", "business_id", "business_name", "user_id", "user_name" FROM transaction_list WHERE id = $1` {
		t.Errorf("the view's getOne = %q", s.GetOne)
	}
	if s.Page != "SELECT %s FROM transaction_list%s%s LIMIT %d" {
		t.Errorf("the view's page = %q", s.Page)
	}
	if line := tables["LineItem"]; !line.Search || line.SearchColumn != "line_item.search_text" || line.SearchProbe != "" {
		t.Errorf("LineItem's search = %v %q %q, want its own column and no probe", line.Search, line.SearchColumn, line.SearchProbe)
	}
	if !view.Search || view.SearchColumn != "line_item.search_text" {
		t.Errorf("the view's search = %v %q, want LineItem's column", view.Search, view.SearchColumn)
	}
	if view.SearchProbe != "transaction_list.id IN (SELECT line_item.id FROM line_item%s)" {
		t.Errorf("the view's search probe = %q", view.SearchProbe)
	}
	if got := SearchConditionOf(&view); got != `line_item.search_text ILIKE $%d ESCAPE '\'` {
		t.Errorf("a word of the view's search = %q", got)
	}
}

func TestManyToManyJoinRelations(t *testing.T) {
	schema := ir.NewSchema("m2m", ir.SchemaKindDB)
	schema.Scalars["Identity.UUID"] = &ir.ScalarDef{Name: "Identity.UUID", LanguagePrimitive: ir.LanguageString}
	schema.Scalars["Temporal.DateTime"] = &ir.ScalarDef{Name: "Temporal.DateTime", LanguagePrimitive: ir.LanguageString}
	uuidRef := ir.TypeRef{Name: "Identity.UUID"}
	dtRef := ir.TypeRef{Name: "Temporal.DateTime"}
	strRef := ir.TypeRef{Name: "string"}

	schema.Types["Document"] = &ir.TypeDef{
		Name: "Document",
		Role: ir.RoleDBTable,
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: uuidRef, Required: true, Key: true, AutoGenerated: true},
			{Name: "title", TypeRef: strRef, Required: true},
			{Name: "labels", TypeRef: ir.TypeRef{Name: "Label", IsArray: true}, ManyToMany: true},
			{Name: "tags", TypeRef: ir.TypeRef{Name: "Tag", IsArray: true}, ManyToMany: true},
			{Name: "related", TypeRef: ir.TypeRef{Name: "Document", IsArray: true}, ManyToMany: true},
		},
	}
	schema.Types["Label"] = &ir.TypeDef{
		Name: "Label",
		Role: ir.RoleDBTable,
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: uuidRef, Required: true, Key: true, AutoGenerated: true},
			{Name: "name", TypeRef: strRef, Required: true},
		},
	}
	schema.Types["Tag"] = &ir.TypeDef{
		Name: "Tag",
		Role: ir.RoleDBTable,
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: uuidRef, Required: true, Key: true, AutoGenerated: true},
			{Name: "name", TypeRef: strRef, Required: true},
			{Name: "deletedAt", TypeRef: dtRef},
		},
	}

	tables, err := TablesOf(schema, nil)
	if err != nil {
		t.Fatalf("TablesOf: %v", err)
	}
	byType := map[string]*TableModel{}
	for i := range tables {
		byType[tables[i].Type] = &tables[i]
	}
	doc := byType["Document"]
	if doc == nil {
		t.Fatal("missing Document table")
	}

	labels := doc.ToManyNamed("labels")
	if labels == nil || !labels.ManyToMany || labels.Join == nil {
		t.Fatalf("Document.labels = %+v, want ManyToMany join relation", labels)
	}
	if labels.Source != "Label" || labels.Join.Table != "document_label" || labels.Join.OwnerColumn != "document_id" || labels.Join.TargetColumn != "label_id" {
		t.Errorf("Document.labels join = %+v", labels.Join)
	}
	if labels.Join.TenantScoped {
		t.Errorf("Document.labels unexpectedly TenantScoped")
	}
	if want := "document.id IN (SELECT document_label.document_id FROM document_label INNER JOIN label ON label.id = document_label.label_id%s)"; labels.Join.Probe != want {
		t.Errorf("labels Probe = %q, want %q", labels.Join.Probe, want)
	}
	if want := "SELECT document_label.document_id, document_label.label_id FROM document_label WHERE document_label.document_id IN (%s)%s ORDER BY document_label.document_id, document_label.label_id LIMIT 1000000"; labels.Join.Pairs != want {
		t.Errorf("labels Pairs = %q, want %q", labels.Join.Pairs, want)
	}

	tags := doc.ToManyNamed("tags")
	if tags == nil || !tags.ManyToMany || tags.Join == nil {
		t.Fatalf("Document.tags = %+v, want ManyToMany join relation", tags)
	}
	if !strings.Contains(tags.Join.Pairs, "INNER JOIN tag ON tag.id = document_tag.tag_id") || !strings.Contains(tags.Join.Pairs, "tag.deleted_at IS NULL") {
		t.Errorf("soft-delete target Pairs = %q, want INNER JOIN tag with deleted_at IS NULL", tags.Join.Pairs)
	}

	// Self-join where both column names collide is skipped (matching mergeHiddenSteps).
	if related := doc.ToManyNamed("related"); related != nil {
		t.Errorf("self-join Document.related should be skipped, got %+v", related)
	}

	// Tenant-scoped owner/target sets Join.TenantScoped and tenant join predicates.
	schema.Types["Document"].TenantScoped = true
	schema.Types["Tag"].TenantScoped = true
	scopedTables, err := TablesOf(schema, nil)
	if err != nil {
		t.Fatalf("TablesOf scoped: %v", err)
	}
	for i := range scopedTables {
		if scopedTables[i].Type == "Document" {
			scopedLabels := scopedTables[i].ToManyNamed("labels")
			if scopedLabels == nil || scopedLabels.Join == nil || !scopedLabels.Join.TenantScoped {
				t.Fatalf("scoped Document.labels = %+v, want TenantScoped", scopedLabels)
			}
			if !strings.Contains(scopedLabels.Join.Probe, "document_label.tenant_id = document.tenant_id") {
				t.Errorf("scoped labels Probe = %q, want owner tenant join", scopedLabels.Join.Probe)
			}
			scopedTags := scopedTables[i].ToManyNamed("tags")
			if scopedTags == nil || scopedTags.Join == nil || !scopedTags.Join.TenantScoped {
				t.Fatalf("scoped Document.tags = %+v, want TenantScoped", scopedTags)
			}
			if !strings.Contains(scopedTags.Join.Pairs, "document_tag.tenant_id = tag.tenant_id") {
				t.Errorf("scoped soft-delete tags Pairs = %q, want target tenant join", scopedTags.Join.Pairs)
			}
		}
	}
}
