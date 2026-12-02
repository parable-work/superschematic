package sqlutil_test

import (
	"strings"
	"testing"

	. "github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

func strLit(s string) *ir.ProjectionLiteral  { return &ir.ProjectionLiteral{String: &s} }
func boolLit(b bool) *ir.ProjectionLiteral   { return &ir.ProjectionLiteral{Bool: &b} }
func numLit(n float64) *ir.ProjectionLiteral { return &ir.ProjectionLiteral{Number: &n} }

func testProjectionScalars() map[string]*ir.ScalarDef {
	return map[string]*ir.ScalarDef{
		"Identity.UUID":     {Name: "Identity.UUID", LanguagePrimitive: ir.LanguageString, TypeMappings: map[string]string{"sql": "UUID"}},
		"Identity.Name":     {Name: "Identity.Name", LanguagePrimitive: ir.LanguageString, TypeMappings: map[string]string{"sql": "TEXT"}},
		"Temporal.DateTime": {Name: "Temporal.DateTime", LanguagePrimitive: ir.LanguageString, TypeMappings: map[string]string{"sql": "TIMESTAMPTZ"}},
		"Generic.Int64":     {Name: "Generic.Int64", LanguagePrimitive: ir.LanguageNumber, TypeMappings: map[string]string{"sql": "BIGINT"}},
	}
}

func viewByType(t *testing.T, schema *ir.Schema, typeName string) TableModel {
	t.Helper()
	views, err := ViewsOf(schema, nil)
	if err != nil {
		t.Fatalf("ViewsOf: %v", err)
	}
	for _, v := range views {
		if v.Type == typeName {
			if v.Search {
				if err := CheckFormat("searchProbe", v.SearchProbe); err != nil {
					t.Fatalf("%s invalid SearchProbe format: %v", typeName, err)
				}
			}
			return v
		}
	}
	t.Fatalf("projection %s not returned by ViewsOf", typeName)
	return TableModel{}
}

func TestViewsOfPlainSourceKeyedProjectionUnchanged(t *testing.T) {
	uuid := ir.TypeRef{Name: "Identity.UUID"}
	str := ir.TypeRef{Name: "string"}

	schema := &ir.Schema{
		Name:    "blog-db",
		Kind:    ir.SchemaKindDB,
		Scalars: testProjectionScalars(),
		Types: map[string]*ir.TypeDef{
			"Author": {
				Name: "Author",
				Role: ir.RoleDBTable,
				Fields: []*ir.FieldDef{
					{Name: "id", TypeRef: uuid, Required: true, Key: true},
					{Name: "name", TypeRef: str, Required: true},
				},
			},
			"Article": {
				Name: "Article",
				Role: ir.RoleDBTable,
				Fields: []*ir.FieldDef{
					{Name: "id", TypeRef: uuid, Required: true, Key: true},
					{Name: "title", TypeRef: str, Required: true, SearchField: true},
					{Name: "author", TypeRef: ir.TypeRef{Name: "Author"}, Required: true, Relation: &ir.RelationDef{Type: "Author"}},
				},
			},
			"PlainArticleRow": {
				Name: "PlainArticleRow",
				Role: ir.RoleProjection,
				Projection: &ir.ProjectionDef{
					Name:      "article_list",
					Migration: "20261201000000",
					Source:    "Article",
					Joins: []*ir.ProjectionJoin{
						{Type: "Author", Alias: "author", Kind: "inner", On: []*ir.ProjectionJoinKey{{Left: "author.id", Right: "base.author"}}},
					},
				},
				Fields: []*ir.FieldDef{
					{Name: "id", TypeRef: uuid, Required: true},
					{Name: "title", TypeRef: str, Required: true},
					{Name: "authorName", TypeRef: str, Required: true, ProjectedFrom: "author.name"},
				},
			},
			"UnsearchableAuthorRow": {
				Name: "UnsearchableAuthorRow",
				Role: ir.RoleProjection,
				Projection: &ir.ProjectionDef{
					Name:      "author_list",
					Migration: "20261201000001",
					Source:    "Author",
				},
				Fields: []*ir.FieldDef{
					{Name: "id", TypeRef: uuid, Required: true},
					{Name: "name", TypeRef: str, Required: true},
				},
			},
		},
	}

	article := viewByType(t, schema, "PlainArticleRow")
	if !article.Search {
		t.Fatal("PlainArticleRow.Search = false, want true")
	}
	if article.SearchColumn != "article.search_text" {
		t.Errorf("SearchColumn = %q, want %q", article.SearchColumn, "article.search_text")
	}
	wantProbe := "article_list.id IN (SELECT article.id FROM article%s)"
	if article.SearchProbe != wantProbe {
		t.Errorf("SearchProbe =\n  %q\nwant:\n  %q", article.SearchProbe, wantProbe)
	}
	if got := SearchConditionOf(&article); got != `article.search_text ILIKE $%d ESCAPE '\'` {
		t.Errorf("SearchConditionOf = %q", got)
	}

	author := viewByType(t, schema, "UnsearchableAuthorRow")
	if author.Search || author.SearchColumn != "" || author.SearchProbe != "" {
		t.Errorf("UnsearchableAuthorRow search = (%v, %q, %q), want disabled", author.Search, author.SearchColumn, author.SearchProbe)
	}
}

func TestViewsOfJoinedProjectionSearch(t *testing.T) {
	uuid := ir.TypeRef{Name: "Identity.UUID"}
	str := ir.TypeRef{Name: "string"}

	schema := &ir.Schema{
		Name:    "commerce-db",
		Kind:    ir.SchemaKindDB,
		Scalars: testProjectionScalars(),
		Types: map[string]*ir.TypeDef{
			"Category": {
				Name: "Category",
				Role: ir.RoleDBTable,
				Fields: []*ir.FieldDef{
					{Name: "id", TypeRef: uuid, Required: true, Key: true},
					{Name: "name", TypeRef: str, Required: true, SearchField: true},
					{Name: "parent", TypeRef: ir.TypeRef{Name: "Category"}, Required: false, Relation: &ir.RelationDef{Type: "Category"}},
				},
			},
			"Account": {
				Name: "Account",
				Role: ir.RoleDBTable,
				Fields: []*ir.FieldDef{
					{Name: "id", TypeRef: uuid, Required: true, Key: true},
					{Name: "label", TypeRef: str, Required: true},
					{Name: "owner", TypeRef: ir.TypeRef{Name: "User"}, Required: true, Relation: &ir.RelationDef{Type: "User"}},
				},
			},
			"User": {
				Name: "User",
				Role: ir.RoleDBTable,
				Fields: []*ir.FieldDef{
					{Name: "id", TypeRef: uuid, Required: true, Key: true},
					{Name: "name", TypeRef: str, Required: true, SearchField: true},
				},
			},
			// Source without @searchField.
			"Order": {
				Name: "Order",
				Role: ir.RoleDBTable,
				Fields: []*ir.FieldDef{
					{Name: "id", TypeRef: uuid, Required: true, Key: true},
					{Name: "code", TypeRef: str, Required: true},
					{Name: "account", TypeRef: ir.TypeRef{Name: "Account"}, Required: true, Relation: &ir.RelationDef{Type: "Account"}},
					{Name: "category", TypeRef: ir.TypeRef{Name: "Category"}, Required: false, Relation: &ir.RelationDef{Type: "Category"}},
				},
			},
			// Source WITH @searchField.
			"SearchableLine": {
				Name: "SearchableLine",
				Role: ir.RoleDBTable,
				Fields: []*ir.FieldDef{
					{Name: "id", TypeRef: uuid, Required: true, Key: true},
					{Name: "title", TypeRef: str, Required: true, SearchField: true},
					{Name: "category", TypeRef: ir.TypeRef{Name: "Category"}, Required: false, Relation: &ir.RelationDef{Type: "Category"}},
				},
			},
			// Only joined tables have @searchField (chained through non-searchable Account + LEFT JOIN Category).
			"OrderJoinedSearchRow": {
				Name: "OrderJoinedSearchRow",
				Role: ir.RoleProjection,
				Projection: &ir.ProjectionDef{
					Name:      "order_joined_view",
					Migration: "20261201000010",
					Source:    "Order",
					Joins: []*ir.ProjectionJoin{
						{Type: "Account", Alias: "account", Kind: "inner", On: []*ir.ProjectionJoinKey{{Left: "account.id", Right: "base.account"}}},
						{Type: "User", Alias: "owner", Kind: "inner", On: []*ir.ProjectionJoinKey{{Left: "owner.id", Right: "account.owner"}}},
						{Type: "Category", Alias: "category", Kind: "left", On: []*ir.ProjectionJoinKey{{Left: "category.id", Right: "base.category"}}},
					},
				},
				Fields: []*ir.FieldDef{
					{Name: "id", TypeRef: uuid, Required: true},
					{Name: "code", TypeRef: str, Required: true},
					{Name: "ownerName", TypeRef: str, Required: true, ProjectedFrom: "owner.name"},
					{Name: "categoryName", TypeRef: str, Required: false, ProjectedFrom: "category.name"},
				},
			},
			// Both source and self-joined Category/parent have @searchField.
			"LineAndCategoryRow": {
				Name: "LineAndCategoryRow",
				Role: ir.RoleProjection,
				Projection: &ir.ProjectionDef{
					Name:      "line_category_view",
					Migration: "20261201000011",
					Source:    "SearchableLine",
					Joins: []*ir.ProjectionJoin{
						{Type: "Category", Alias: "category", Kind: "left", On: []*ir.ProjectionJoinKey{{Left: "category.id", Right: "base.category"}}},
						{Type: "Category", Alias: "parent", Kind: "left", On: []*ir.ProjectionJoinKey{{Left: "parent.id", Right: "category.parent"}}},
					},
				},
				Fields: []*ir.FieldDef{
					{Name: "id", TypeRef: uuid, Required: true},
					{Name: "title", TypeRef: str, Required: true},
					{Name: "categoryName", TypeRef: str, Required: false, ProjectedFrom: "category.name"},
					{Name: "parentName", TypeRef: str, Required: false, ProjectedFrom: "parent.name"},
				},
			},
		},
	}

	// Only joined tables have @searchField (Order is reserved SQL keyword -> "order"; owner is reserved -> "owner"; User -> "user").
	orderView := viewByType(t, schema, "OrderJoinedSearchRow")
	if !orderView.Search || orderView.SearchColumn != "_search.search_text" {
		t.Fatalf("OrderJoinedSearchRow search = (%v, %q), want (true, _search.search_text)", orderView.Search, orderView.SearchColumn)
	}
	wantOrderProbe := `order_joined_view.id IN (SELECT _search._key FROM (` +
		`SELECT base.id AS _key, COALESCE("owner".search_text, '') || ' ' || COALESCE(category.search_text, '') AS search_text ` +
		`FROM "order" AS base ` +
		`INNER JOIN account AS account ON base.account_id = account.id ` +
		`INNER JOIN "user" AS "owner" ON account.owner_id = "owner".id ` +
		`LEFT JOIN category AS category ON base.category_id = category.id` +
		`) AS _search%s)`
	if orderView.SearchProbe != wantOrderProbe {
		t.Errorf("OrderJoinedSearchRow.SearchProbe =\n  %s\nwant:\n  %s", orderView.SearchProbe, wantOrderProbe)
	}

	// Both source and two joined aliases (category + parent) have @searchField.
	lineView := viewByType(t, schema, "LineAndCategoryRow")
	if !lineView.Search || lineView.SearchColumn != "_search.search_text" {
		t.Fatalf("LineAndCategoryRow search = (%v, %q)", lineView.Search, lineView.SearchColumn)
	}
	wantLineProbe := `line_category_view.id IN (SELECT _search._key FROM (` +
		`SELECT base.id AS _key, COALESCE(base.search_text, '') || ' ' || COALESCE(category.search_text, '') || ' ' || COALESCE(parent.search_text, '') AS search_text ` +
		`FROM searchable_line AS base ` +
		`LEFT JOIN category AS category ON base.category_id = category.id ` +
		`LEFT JOIN category AS parent ON category.parent_id = parent.id` +
		`) AS _search%s)`
	if lineView.SearchProbe != wantLineProbe {
		t.Errorf("LineAndCategoryRow.SearchProbe =\n  %s\nwant:\n  %s", lineView.SearchProbe, wantLineProbe)
	}
	if got := SearchConditionOf(&lineView); got != `_search.search_text ILIKE $%d ESCAPE '\'` {
		t.Errorf("SearchConditionOf = %q", got)
	}
}

func TestViewsOfCollapsedProjectionSearch(t *testing.T) {
	uuid := ir.TypeRef{Name: "Identity.UUID"}
	str := ir.TypeRef{Name: "string"}
	dt := ir.TypeRef{Name: "Temporal.DateTime"}
	i64 := ir.TypeRef{Name: "Generic.Int64"}

	schema := &ir.Schema{
		Name:    "catalog-db",
		Kind:    ir.SchemaKindDB,
		Scalars: testProjectionScalars(),
		Types: map[string]*ir.TypeDef{
			"Product": {
				Name: "Product",
				Role: ir.RoleDBTable,
				Fields: []*ir.FieldDef{
					{Name: "id", TypeRef: uuid, Required: true, Key: true},
					{Name: "name", TypeRef: str, Required: true, SearchField: true},
				},
			},
			"PriceRevision": {
				Name: "PriceRevision",
				Role: ir.RoleDBTable,
				Fields: []*ir.FieldDef{
					{Name: "id", TypeRef: uuid, Required: true, Key: true},
					{Name: "product", TypeRef: ir.TypeRef{Name: "Product"}, Required: true, Relation: &ir.RelationDef{Type: "Product"}},
					{Name: "tier", TypeRef: str, Required: true},
					{Name: "notes", TypeRef: str, Required: true, SearchField: true},
					{Name: "revision", TypeRef: i64, Required: true},
					{Name: "effectiveAt", TypeRef: dt, Required: false},
					{Name: "deletedAt", TypeRef: dt, Required: false},
				},
			},
			// Collapsed without joins, keyed by collapse column (base.product -> product_id).
			"LatestRevision": {
				Name: "LatestRevision",
				Role: ir.RoleProjection,
				Projection: &ir.ProjectionDef{
					Name:      "latest_revision",
					Migration: "20261201000020",
					Source:    "PriceRevision",
					Collapse: &ir.ProjectionCollapse{
						By: []string{"base.product"},
						Order: []*ir.ProjectionOrder{
							{Column: "base.tier", Rank: []string{"vip", "standard"}},
							{Column: "base.revision", Direction: "desc"},
							{Column: "base.effectiveAt", Direction: "asc", Nulls: "last"},
						},
					},
				},
				Fields: []*ir.FieldDef{
					{Name: "productId", TypeRef: uuid, Required: true, ProjectedFrom: "base.product"},
					{Name: "notes", TypeRef: str, Required: true},
					{Name: "revision", TypeRef: i64, Required: true},
				},
			},
			// Collapsed with searchable join and WHERE predicates (soft delete + literal).
			"LatestProductPricing": {
				Name: "LatestProductPricing",
				Role: ir.RoleProjection,
				Projection: &ir.ProjectionDef{
					Pool:         "catalog",
					Name:         "latest_pricing",
					SourceSchema: "archive",
					Migration:    "20261201000021",
					Source:       "PriceRevision",
					Joins: []*ir.ProjectionJoin{
						{Type: "Product", Alias: "product", Kind: "inner", On: []*ir.ProjectionJoinKey{{Left: "product.id", Right: "base.product"}}},
					},
					Predicates: []*ir.ProjectionPredicate{
						{Column: "base.deletedAt", IsNull: true},
						{Column: "base.tier", Equals: strLit("100% live")},
					},
					Collapse: &ir.ProjectionCollapse{
						By:    []string{"base.product"},
						Order: []*ir.ProjectionOrder{{Column: "base.revision", Direction: "desc"}},
					},
				},
				Fields: []*ir.FieldDef{
					{Name: "productId", TypeRef: uuid, Required: true, ProjectedFrom: "base.product"},
					{Name: "productName", TypeRef: str, Required: true, ProjectedFrom: "product.name"},
					{Name: "notes", TypeRef: str, Required: true},
				},
			},
			// Collapsed with no explicit order terms.
			"AnyRevision": {
				Name: "AnyRevision",
				Role: ir.RoleProjection,
				Projection: &ir.ProjectionDef{
					Name:      "any_revision",
					Migration: "20261201000022",
					Source:    "PriceRevision",
					Collapse:  &ir.ProjectionCollapse{By: []string{"base.product"}},
				},
				Fields: []*ir.FieldDef{
					{Name: "productId", TypeRef: uuid, Required: true, ProjectedFrom: "base.product"},
					{Name: "notes", TypeRef: str, Required: true},
				},
			},
		},
	}

	rev := viewByType(t, schema, "LatestRevision")
	if !rev.Search || rev.SearchColumn != "_search.search_text" {
		t.Fatalf("LatestRevision search = (%v, %q)", rev.Search, rev.SearchColumn)
	}
	wantRevProbe := `latest_revision.product_id IN (SELECT _search._key FROM (` +
		`SELECT _collapsed._key, _collapsed.search_text FROM (` +
		`SELECT base.product_id AS _key, COALESCE(base.search_text, '') AS search_text, ` +
		`ROW_NUMBER() OVER (PARTITION BY base.product_id ORDER BY CASE base.tier WHEN 'vip' THEN 0 WHEN 'standard' THEN 1 ELSE 2 END ASC, base.revision DESC NULLS FIRST, base.effective_at ASC NULLS LAST) AS _rn ` +
		`FROM price_revision AS base` +
		`) AS _collapsed WHERE _collapsed._rn = 1` +
		`) AS _search%s)`
	if rev.SearchProbe != wantRevProbe {
		t.Errorf("LatestRevision.SearchProbe =\n  %s\nwant:\n  %s", rev.SearchProbe, wantRevProbe)
	}

	pricing := viewByType(t, schema, "LatestProductPricing")
	if !pricing.Search || pricing.SearchColumn != "_search.search_text" {
		t.Fatalf("LatestProductPricing search = (%v, %q)", pricing.Search, pricing.SearchColumn)
	}
	// Literal '%' in '100% live' must be escaped to '%%' for fmt.Sprintf/fill.
	if !strings.Contains(pricing.SearchProbe, "base.tier = '100%% live'") {
		t.Errorf("expected escaped percent literal in SearchProbe, got:\n  %s", pricing.SearchProbe)
	}
	if !strings.Contains(pricing.SearchProbe, "FROM archive.price_revision AS base INNER JOIN archive.product AS product") {
		t.Errorf("expected SourceSchema-qualified tables in SearchProbe, got:\n  %s", pricing.SearchProbe)
	}
	if !strings.Contains(pricing.SearchProbe, "COALESCE(base.search_text, '') || ' ' || COALESCE(product.search_text, '') AS search_text") {
		t.Errorf("expected combined base + product search_text in SearchProbe, got:\n  %s", pricing.SearchProbe)
	}
	if !strings.HasPrefix(pricing.SearchProbe, "latest_pricing.product_id IN (") {
		t.Errorf("expected view-qualified key prefix in SearchProbe, got:\n  %s", pricing.SearchProbe)
	}

	anyRev := viewByType(t, schema, "AnyRevision")
	if !anyRev.Search || !strings.Contains(anyRev.SearchProbe, "ROW_NUMBER() OVER (PARTITION BY base.product_id) AS _rn") {
		t.Errorf("AnyRevision.SearchProbe = %s", anyRev.SearchProbe)
	}
}

func TestViewsOfPredicatesAndSoftDeletesInSearchProbe(t *testing.T) {
	uuid := ir.TypeRef{Name: "Identity.UUID"}
	str := ir.TypeRef{Name: "string"}
	dt := ir.TypeRef{Name: "Temporal.DateTime"}
	boolean := ir.TypeRef{Name: "boolean"}
	i64 := ir.TypeRef{Name: "Generic.Int64"}

	schema := &ir.Schema{
		Name:    "prefs-db",
		Kind:    ir.SchemaKindDB,
		Scalars: testProjectionScalars(),
		Types: map[string]*ir.TypeDef{
			"Channel": {
				Name: "Channel",
				Role: ir.RoleDBTable,
				Fields: []*ir.FieldDef{
					{Name: "id", TypeRef: uuid, Required: true, Key: true},
					{Name: "name", TypeRef: str, Required: true, SearchField: true},
					{Name: "deletedAt", TypeRef: dt, Required: false},
				},
			},
			"Preference": {
				Name: "Preference",
				Role: ir.RoleDBTable,
				Fields: []*ir.FieldDef{
					{Name: "id", TypeRef: uuid, Required: true, Key: true},
					{Name: "account", TypeRef: uuid, Required: true},
					{Name: "channel", TypeRef: ir.TypeRef{Name: "Channel"}, Required: true, Relation: &ir.RelationDef{Type: "Channel"}},
					{Name: "branch", TypeRef: ir.TypeRef{Name: "Channel"}, Required: false, Relation: &ir.RelationDef{Type: "Channel"}},
					{Name: "commit", TypeRef: uuid, Required: false},
					{Name: "scope", TypeRef: str, Required: true},
					{Name: "userId", TypeRef: uuid, Required: false},
					{Name: "slotKey", TypeRef: uuid, Required: true},
					{Name: "label", TypeRef: str, Required: true, SearchField: true},
					{Name: "priority", TypeRef: i64, Required: true},
					{Name: "hidden", TypeRef: boolean, Required: true},
					{Name: "archivedAt", TypeRef: dt, Required: false},
				},
			},
			"ScopedPreference": {
				Name: "ScopedPreference",
				Role: ir.RoleProjection,
				Projection: &ir.ProjectionDef{
					Pool:      "app",
					Name:      "scoped_preferences",
					Migration: "20261201000030",
					Source:    "Preference",
					Joins: []*ir.ProjectionJoin{
						{Type: "Channel", Alias: "channel", Kind: "inner", On: []*ir.ProjectionJoinKey{{Left: "channel.id", Right: "base.channel"}}},
						{Type: "Channel", Alias: "branch", Kind: "left", On: []*ir.ProjectionJoinKey{{Left: "branch.id", Right: "base.branch"}}},
					},
					Predicates: []*ir.ProjectionPredicate{
						{Column: "base.account", Setting: "app.account_id"},
						{Column: "base.userId", Setting: "app.user_id", When: &ir.ProjectionCondition{Column: "base.scope", Equals: "user"}},
						{
							AnyOf: []*ir.ProjectionPredicate{
								{Column: "base.branch", Setting: "app.branch_id", Optional: true},
								{Column: "base.commit", Setting: "app.commit_id", Optional: true},
							},
							When: &ir.ProjectionCondition{Column: "base.scope", Equals: "app"},
						},
						{Column: "base.archivedAt", IsNull: true},
						{Column: "channel.deletedAt", IsNull: true},
						{Column: "base.hidden", Equals: boolLit(false)},
						{Column: "base.priority", Equals: numLit(1)},
						{Column: "base.userId", NotNull: true, When: &ir.ProjectionCondition{Column: "base.scope", Equals: "user"}},
						{Function: "auth.can_read", Args: []string{"base.id"}, RequiredSettings: []string{"app.actor_id"}},
						{Column: "base.account", InFunction: "auth.allowed_accounts", RequiredSettings: []string{"app.actor_id"}},
					},
					Collapse: &ir.ProjectionCollapse{
						By: []string{"base.slotKey"},
						Order: []*ir.ProjectionOrder{
							{Column: "base.scope", Rank: []string{"user", "team", "app"}},
							{Column: "base.branch", Direction: "asc", Nulls: "last"},
						},
					},
				},
				Fields: []*ir.FieldDef{
					{Name: "slotKey", TypeRef: uuid, Required: true},
					{Name: "label", TypeRef: str, Required: true},
					{Name: "channelName", TypeRef: str, Required: true, ProjectedFrom: "channel.name"},
					{Name: "branchName", TypeRef: str, Required: false, ProjectedFrom: "branch.name"},
				},
			},
		},
	}

	view := viewByType(t, schema, "ScopedPreference")
	if !view.Search || view.SearchColumn != "_search.search_text" {
		t.Fatalf("ScopedPreference search = (%v, %q)", view.Search, view.SearchColumn)
	}
	for _, want := range []string{
		`base.account = current_setting('app.account_id')::uuid`,
		`(base.scope IS DISTINCT FROM 'user' OR base.user_id = current_setting('app.user_id')::uuid)`,
		`(base.scope IS DISTINCT FROM 'app' OR (base.branch_id = NULLIF(current_setting('app.branch_id', true), '')::uuid OR base."commit" = NULLIF(current_setting('app.commit_id', true), '')::uuid))`,
		`base.archived_at IS NULL`,
		`channel.deleted_at IS NULL`,
		`base.hidden = false`,
		`base.priority = 1`,
		`(base.scope IS DISTINCT FROM 'user' OR base.user_id IS NOT NULL)`,
		`(NULLIF(current_setting('app.actor_id'), '') IS NOT NULL AND ("auth"."can_read"(base.id)) IS TRUE)`,
		`(NULLIF(current_setting('app.actor_id'), '') IS NOT NULL AND base.account IN (SELECT "auth"."allowed_accounts"()))`,
		`COALESCE(base.search_text, '') || ' ' || COALESCE(channel.search_text, '') || ' ' || COALESCE(branch.search_text, '') AS search_text`,
		`PARTITION BY base.slot_key ORDER BY CASE base.scope WHEN 'user' THEN 0 WHEN 'team' THEN 1 WHEN 'app' THEN 2 ELSE 3 END ASC, base.branch_id ASC NULLS LAST`,
	} {
		if !strings.Contains(view.SearchProbe, want) {
			t.Errorf("SearchProbe missing %q\ngot:\n  %s", want, view.SearchProbe)
		}
	}
}
