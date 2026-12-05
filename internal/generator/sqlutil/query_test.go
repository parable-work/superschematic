package sqlutil_test

import (
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	. "github.com/parable-work/superschematic/internal/generator/sqlutil"
	"github.com/parable-work/superschematic/internal/loader"
	ir "github.com/parable-work/superschematic/ir"
)

// TestScanQuery: a query's :name parameters are found outside strings,
// escaped strings, quoted identifiers, dollar-quoted bodies and comments,
// and past a :: cast; a comment's @notNull names fields; LEFT and FULL
// joins name the tables they may leave out (D86).
func TestScanQuery(t *testing.T) {
	for _, tc := range []struct {
		name     string
		sql      string
		params   []string
		notNull  []string
		outer    []string
		allOuter bool
		end      int
		err      string
	}{
		{name: "names and casts", sql: "SELECT :a::uuid[], x::int FROM t WHERE y = ANY(:a) AND z = :b_2", params: []string{"a", "a", "b_2"}},
		{name: "not in strings or identifiers", sql: `SELECT ':x', E'\':y', "c:d", $$ :e $$, $tag$ :f $tag$ FROM t WHERE a = :g`, params: []string{"g"}},
		{name: "not in comments", sql: "SELECT 1 -- :a\n/* :b /* :c */ */ WHERE :d", params: []string{"d"}},
		{name: "a notNull hint", sql: "SELECT a, b -- @notNull a, b\n/* @notNull c */ FROM t", notNull: []string{"a", "b", "c"}},
		{name: "a trailing semicolon", sql: "SELECT :a;  -- done\n", params: []string{"a"}, end: len("SELECT :a")},
		{name: "outer joins", sql: `SELECT 1 FROM line_item li JOIN account a ON true LEFT JOIN category c ON true LEFT OUTER JOIN public."Budget" b ON true`, outer: []string{"category", "Budget"}},
		{name: "a full join", sql: "SELECT 1 FROM a FULL OUTER JOIN b ON true", outer: []string{"a", "b"}},
		{name: "a right join", sql: "SELECT 1 FROM a RIGHT JOIN b ON true", outer: []string{"a"}},
		{name: "a subquery right join stays scoped", sql: "SELECT o.id FROM outer_tbl o WHERE EXISTS (SELECT 1 FROM x RIGHT JOIN y ON true)", outer: nil},
		{name: "a positional parameter", sql: "SELECT $1", err: "the SQL holds the positional parameter $1"},
		{name: "two statements", sql: "SELECT 1; SELECT 2", err: "the SQL holds more than one statement"},
		{name: "an open string", sql: "SELECT 'x", err: "a string is not closed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scan, err := ScanQuery(tc.sql)
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Fatalf("err = %v, want %q", err, tc.err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var params []string
			for _, p := range scan.Params {
				params = append(params, p.Name)
				if tc.sql[p.Start:p.End] != ":"+p.Name {
					t.Errorf("parameter %s spans %q", p.Name, tc.sql[p.Start:p.End])
				}
			}
			end := tc.end
			if end == 0 {
				end = len(tc.sql)
			}
			if !reflect.DeepEqual(params, tc.params) || !reflect.DeepEqual(scan.NotNull, tc.notNull) ||
				!reflect.DeepEqual(scan.OuterTables, tc.outer) || scan.AllOuter != tc.allOuter || scan.End != end {
				t.Fatalf("scan = params %v, notNull %v, outer %v %v, end %d", params, scan.NotNull, scan.OuterTables, scan.AllOuter, scan.End)
			}
		})
	}
}

// TestQueriesOf: fixture-queries-db's queries as both ORMs run them: each
// parameter positional by first use, a name used twice one parameter, a
// literal % doubled in the format string, an order's %s where its
// parameter stood, and a paged query in a subquery ordered by its key,
// the key's values after the query's own parameters (D86).
func TestQueriesOf(t *testing.T) {
	schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-queries-db"))
	if err != nil {
		t.Fatal(err)
	}
	queries, err := QueriesOf(schema, nil)
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]QueryModel{}
	var names []string
	for _, q := range queries {
		byName[q.Name] = q
		names = append(names, q.Name)
	}
	if want := []string{"accountLines", "accountNamed", "budgets", "categoryTotals", "dashboardCategories", "dashboardLines", "dashboardTotals", "matchingLine", "timeBuckets", "transactionList", "transferCandidates"}; !reflect.DeepEqual(names, want) {
		t.Fatalf("queries = %v, want %v", names, want)
	}
	args := func(q QueryModel) []string {
		var out []string
		for _, a := range q.Args {
			out = append(out, a.Name+"=$"+string(rune('0'+a.Position))+":"+a.SQLType)
		}
		return out
	}

	totals := byName["categoryTotals"]
	if want := []string{"start=$1:TIMESTAMPTZ", "end=$2:TIMESTAMPTZ", "accountIds=$3:UUID[]"}; !reflect.DeepEqual(args(totals), want) {
		t.Errorf("categoryTotals args = %v", args(totals))
	}
	if !strings.Contains(totals.Text, `li."date" BETWEEN $1 AND $2`) || !strings.Contains(totals.Text, "($3::uuid[] IS NULL OR li.account_id = ANY($3))") {
		t.Errorf("categoryTotals text = %s", totals.Text)
	}
	if !totals.NotNull["spent"] || !totals.NotNull["earned"] || !reflect.DeepEqual(totals.OuterTables, []string{"category", "category"}) {
		t.Errorf("categoryTotals notNull %v, outer %v", totals.NotNull, totals.OuterTables)
	}
	if len(totals.Tables) != 2 || !strings.HasPrefix(totals.Tables[0], "category(") || !strings.HasPrefix(totals.Tables[1], "line_item(") ||
		!strings.Contains(totals.Tables[1], "amount BIGINT NOT NULL") {
		t.Errorf("categoryTotals tables = %v", totals.Tables)
	}

	lines := byName["accountLines"]
	if want := []string{"accountId=$1:UUID", "limit=$2:BIGINT"}; !reflect.DeepEqual(args(lines), want) {
		t.Errorf("accountLines args = %v", args(lines))
	}
	if !strings.Contains(lines.Text, "ORDER BY %s, li.id\n    LIMIT $2") || lines.OrderBy == nil || lines.OrderBy.Param.Name != "order" || lines.OrderBy.Default != "newest" {
		t.Errorf("accountLines text %s, order %+v", lines.Text, lines.OrderBy)
	}
	statements := lines.Statements()
	if len(statements) != 3 || statements[0].Label != "order largest" || !strings.Contains(statements[0].SQL, "ORDER BY abs(li.amount) DESC, li.id") {
		t.Errorf("accountLines statements = %+v", statements)
	}

	list := byName["transactionList"]
	if !strings.Contains(list.Text, `ILIKE '%%' || $3 || '%%'`) {
		t.Errorf("transactionList text = %s", list.Text)
	}
	if list.Page == nil || !strings.HasSuffix(list.Page.First, `) AS q ORDER BY q."date" DESC, q.id DESC LIMIT %d`) ||
		!strings.Contains(list.Page.After, `) AS q WHERE (q."date", q.id) < ($5, $6) ORDER BY q."date" DESC, q.id DESC LIMIT %d`) {
		t.Errorf("transactionList page = %+v", list.Page)
	}
	if st := list.Statements(); len(st) != 2 || !strings.Contains(st[0].SQL, "ILIKE '%' || $3 || '%'") || !strings.HasSuffix(st[1].SQL, "LIMIT 101") {
		t.Errorf("transactionList statements = %+v", st)
	}

	buckets := byName["timeBuckets"]
	if want := []string{"unit=$1:TEXT", "start=$2:TIMESTAMPTZ", "end=$3:TIMESTAMPTZ"}; !reflect.DeepEqual(args(buckets), want) {
		t.Errorf("timeBuckets args = %v", args(buckets))
	}
	if !buckets.NotNull["bucket"] || !buckets.NotNull["lines"] {
		t.Errorf("timeBuckets notNull = %v", buckets.NotNull)
	}
	row := map[string]string{}
	for _, f := range byName["transactionList"].RowFields {
		row[f.Name] = f.Column + ":" + f.SQLType
	}
	if row["accountName"] != "account_name:VARCHAR(80)" || row["categoryId"] != "category_id:UUID" {
		t.Errorf("transactionList row = %v", row)
	}
	if totals.Returns != ir.QueryReturnsMany || byName["dashboardTotals"].Returns != ir.QueryReturnsOne || byName["matchingLine"].Returns != ir.QueryReturnsOptional {
		t.Errorf("returns = %s, %s, %s", totals.Returns, byName["dashboardTotals"].Returns, byName["matchingLine"].Returns)
	}
}

// TestQueriesOverAProjection: the dashboard's reports interpolate one
// filter; one reads the line_list projection's view, whose model, and the
// shapes of the tables it reads, join the tables its lock hash covers, and
// whose required columns are never null; a query of the tables alone holds
// no view (D95).
func TestQueriesOverAProjection(t *testing.T) {
	schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-queries-db"))
	if err != nil {
		t.Fatal(err)
	}
	queries, err := QueriesOf(schema, nil)
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]QueryModel{}
	for _, q := range queries {
		byName[q.Name] = q
	}
	filter := `li."date" BETWEEN $1 AND $2
      AND ($3::uuid[] IS NULL OR li.account_id = ANY($3))
      AND ($4::uuid[] IS NULL OR li.category_id = ANY($4))
      AND ($5::text IS NULL OR li."name" ILIKE '%%' || $5 || '%%')`
	for _, name := range []string{"dashboardTotals", "dashboardCategories", "dashboardLines", "matchingLine"} {
		if !strings.Contains(byName[name].Text, filter) {
			t.Errorf("%s does not hold the filter: %s", name, byName[name].Text)
		}
	}

	lines := byName["dashboardLines"]
	var shapes []string
	for _, table := range lines.Tables {
		shapes = append(shapes, strings.SplitN(table, "(", 2)[0])
	}
	if want := []string{"account", "category", "line_item", `view line_list {"def":{"name":"line_list","migration":"","source":"LineItem","joins":[{"type":"Account","alias":"account","kind":"inner","on":[{"left":"account.id","right":"base.account"}]},{"type":"Category","alias":"category","kind":"left","on":[{"left":"category.id","right":"base.category"}]}]},"columns":[{"name":"id","type":"UUID","from":"base.id"},{"name":"date","type":"TIMESTAMPTZ","from":"base.date"},{"name":"name","type":"TEXT","from":"base.name"},{"name":"account_id","type":"UUID","from":"base.account"},{"name":"account_name","type":"VARCHAR`}; len(shapes) != len(want) || !reflect.DeepEqual(shapes[:3], want[:3]) || !strings.HasPrefix(lines.Tables[3], want[3]) {
		t.Errorf("dashboardLines tables = %v", lines.Tables)
	}
	if !strings.Contains(lines.Tables[3], `{"name":"category_name","type":"VARCHAR(80)","nullable":true,"from":"category.name"}`) {
		t.Errorf("the view's shape = %s", lines.Tables[3])
	}
	for column, want := range map[string]bool{"line_list.id": true, "line_list.account_name": true, "line_list.category_id": false, "line_list.category_name": false} {
		if lines.ViewNotNull[column] != want {
			t.Errorf("view column %s never null = %v, want %v", column, lines.ViewNotNull[column], want)
		}
	}
	if totals := byName["dashboardTotals"]; len(totals.Tables) != 1 || !strings.HasPrefix(totals.Tables[0], "line_item(") || totals.ViewNotNull != nil {
		t.Errorf("dashboardTotals tables = %v, view columns %v", totals.Tables, totals.ViewNotNull)
	}

	// The view's shape follows the projection's declaration: a join made
	// left, and a column dropped.
	before := lines.Tables[3]
	projection := schema.Types["LineListEntry"]
	projection.Projection.Joins[0].Kind = "left"
	if after := ViewShape(schema, projection, ScalarSQLTypes(schema)); after == before {
		t.Error("a join made left leaves the view's shape")
	}
	projection.Projection.Joins[0].Kind = "inner"
	projection.Projection.Migration = "20991231000000"
	if after := ViewShape(schema, projection, ScalarSQLTypes(schema)); after != before {
		t.Errorf("a new migration stamp alone changes the view's shape:\n%s\n%s", before, after)
	}
	projection.Fields = projection.Fields[:len(projection.Fields)-1]
	if after := ViewShape(schema, projection, ScalarSQLTypes(schema)); after == before {
		t.Error("a column dropped leaves the view's shape")
	}

	// Required computed (ProjectedFunction) columns join ViewNotNull; optional
	// computed columns stay out of ViewNotNull, and changing Required changes
	// ViewShape so queries.lock invalidates automatically (#672).
	requiredComputed := &ir.FieldDef{
		Name:              "displayLabel",
		TypeRef:           ir.TypeRef{Name: "string"},
		Required:          true,
		ProjectedFunction: &ir.ProjectionFunctionCall{Function: "app.line_label", Args: []string{"base.id"}},
	}
	optionalComputed := &ir.FieldDef{
		Name:              "optionalNote",
		TypeRef:           ir.TypeRef{Name: "string"},
		Required:          false,
		ProjectedFunction: &ir.ProjectionFunctionCall{Function: "app.line_note", Args: []string{"base.id"}},
	}
	projection.Fields = append(projection.Fields, requiredComputed, optionalComputed)
	withComputed, err := QueriesOf(schema, nil)
	if err != nil {
		t.Fatal(err)
	}
	var computedLines QueryModel
	for _, q := range withComputed {
		if q.Name == "dashboardLines" {
			computedLines = q
			break
		}
	}
	if !computedLines.ViewNotNull["line_list.display_label"] {
		t.Errorf("required computed projection column missing from ViewNotNull: %v", computedLines.ViewNotNull)
	}
	if computedLines.ViewNotNull["line_list.optional_note"] {
		t.Errorf("optional computed projection column unexpectedly in ViewNotNull: %v", computedLines.ViewNotNull)
	}
	shapeRequired := ViewShape(schema, projection, ScalarSQLTypes(schema))
	requiredComputed.Required = false
	shapeOptional := ViewShape(schema, projection, ScalarSQLTypes(schema))
	if shapeRequired == shapeOptional {
		t.Error("changing a computed projection column from required to optional leaves ViewShape unchanged")
	}
}

// TestQueryManyRows: what a statement's text shows of the rows it may
// return, which a query that returns one row, or one or none, is held to
// (D95): its top level's GROUP BY, UNION, VALUES of several rows and
// set-returning functions, unless an aggregate makes one row of a
// function's, or LIMIT 1 holds it to one.
func TestQueryManyRows(t *testing.T) {
	for _, tc := range []struct {
		sql, want string
	}{
		{"SELECT COALESCE(SUM(amount), 0)::bigint AS total, COUNT(*) AS lines FROM line_item li LEFT JOIN category c ON c.id = li.category_id WHERE li.amount > :min", ""},
		{"SELECT a.id FROM account a WHERE a.name = :name", ""},
		{"SELECT category_id, SUM(amount) FROM line_item GROUP BY 1", "groups its rows with GROUP BY, which returns a row per group"},
		{"SELECT category_id, SUM(amount) FROM line_item GROUP BY 1 ORDER BY 2 DESC LIMIT 1", ""},
		{"SELECT category_id FROM line_item GROUP BY 1 FETCH FIRST ROW ONLY", ""},
		{"SELECT category_id FROM line_item GROUP BY 1 LIMIT 1 + :n", "groups its rows with GROUP BY, which returns a row per group"},
		{"SELECT percentile_cont(0.5) WITHIN GROUP (ORDER BY amount) FROM line_item", ""},
		{"SELECT b FROM generate_series(1, 3) AS b", "reads the set-returning function generate_series in its FROM, which returns a row per value"},
		{"SELECT COUNT(*) FROM generate_series(1, 3) AS b", ""},
		{"SELECT SUM(x) OVER () FROM unnest(:xs) AS x", "reads the set-returning function unnest in its FROM, which returns a row per value"},
		{"SELECT SUM(x) FILTER (WHERE x > 0) FROM unnest(:xs) AS x", ""},
		{"SELECT li.id FROM line_item li CROSS JOIN LATERAL jsonb_array_elements(li.tags) AS t", "reads the set-returning function jsonb_array_elements in its FROM, which returns a row per value"},
		{"SELECT 1 FROM line_item, ROWS FROM (generate_series(1, 2)) AS g", "reads the set-returning function ROWS FROM in its FROM, which returns a row per value"},
		{"SELECT unnest(:ids) AS id", "calls the set-returning function unnest in its select list, which returns a row per value"},
		{"SELECT 1 + pg_catalog.generate_series(1, 3) AS n", "calls the set-returning function generate_series in its select list, which returns a row per value"},
		{"SELECT (SELECT array_agg(x) FROM unnest(:ids) AS x) AS ids", ""},
		{"SELECT id FROM line_item WHERE id IN (SELECT unnest(:ids))", ""},
		{"SELECT extract(epoch FROM now()) AS at", ""},
		{"WITH t AS (SELECT * FROM generate_series(1, 3) AS x) SELECT COUNT(*) FROM t", ""},
		{"WITH t AS (SELECT 1) SELECT * FROM t UNION ALL SELECT 2", "is a UNION, which returns the rows of each of its branches"},
		{"VALUES (1, 'a'), (2, 'b')", "is a VALUES list of 2 rows"},
		{"VALUES (1, 'a')", ""},
		{"SELECT * FROM (VALUES (1), (2)) AS v(n)", ""},
	} {
		t.Run(tc.sql, func(t *testing.T) {
			scan, err := ScanQuery(tc.sql)
			if err != nil {
				t.Fatal(err)
			}
			if scan.ManyRows != tc.want {
				t.Fatalf("many rows = %q, want %q", scan.ManyRows, tc.want)
			}
		})
	}
}

// TestFinerOuterJoinNullability: ScanQuery tracks join depth, table aliases,
// and top-level SELECT qualifiers so an inner-joined alias of a table is not
// tainted by an outer-joined alias of the same table, and a RIGHT/FULL join
// inside a subquery stays scoped to that subquery (issue #665).
func TestFinerOuterJoinNullability(t *testing.T) {
	// Self-join: inner alias c1 and left-joined alias c2 of the same table.
	selfJoin := `SELECT c1.id AS id, c1.name AS name, c2.name AS parent_name FROM category c1 LEFT JOIN category c2 ON c2.id = c1.parent_id`
	scan, err := ScanQuery(selfJoin)
	if err != nil {
		t.Fatal(err)
	}
	if len(scan.JoinRefs) != 2 {
		t.Fatalf("JoinRefs = %+v, want 2 refs", scan.JoinRefs)
	}
	if scan.JoinRefs[0].Table != "category" || scan.JoinRefs[0].Alias != "c1" || scan.JoinRefs[0].Outer || scan.JoinRefs[0].Depth != 0 {
		t.Errorf("first ref = %+v, want inner c1 at depth 0", scan.JoinRefs[0])
	}
	if scan.JoinRefs[1].Table != "category" || scan.JoinRefs[1].Alias != "c2" || !scan.JoinRefs[1].Outer || scan.JoinRefs[1].Depth != 0 {
		t.Errorf("second ref = %+v, want outer c2 at depth 0", scan.JoinRefs[1])
	}
	if scan.SelectAliases["id"] != "c1" || scan.SelectAliases["name"] != "c1" || scan.SelectAliases["parent_name"] != "c2" {
		t.Errorf("SelectAliases = %+v", scan.SelectAliases)
	}

	// Subquery RIGHT JOIN does not taint the outer query's table.
	subRight := `SELECT o.id FROM orders o WHERE EXISTS (SELECT 1 FROM a RIGHT JOIN b ON b.id = a.id)`
	scan, err = ScanQuery(subRight)
	if err != nil {
		t.Fatal(err)
	}
	if scan.AllOuter || len(scan.OuterTables) != 0 {
		t.Fatalf("subquery right join leaked outer nullability: allOuter=%v outer=%v", scan.AllOuter, scan.OuterTables)
	}
	if len(scan.JoinRefs) != 3 || scan.JoinRefs[0].Outer || scan.JoinRefs[0].Depth != 0 ||
		!scan.JoinRefs[1].Outer || scan.JoinRefs[1].Depth != 1 || scan.JoinRefs[2].Outer || scan.JoinRefs[2].Depth != 1 {
		t.Fatalf("subquery right join refs = %+v", scan.JoinRefs)
	}

	// Top-level RIGHT JOIN marks only the left-hand table outer, not the right.
	topRight := `SELECT a.id AS a_id, b.id AS b_id FROM a RIGHT JOIN b ON b.a_id = a.id`
	scan, err = ScanQuery(topRight)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(scan.OuterTables, []string{"a"}) || scan.AllOuter {
		t.Fatalf("top right join: outer=%v allOuter=%v", scan.OuterTables, scan.AllOuter)
	}
}

// TestSQLitePagedSortsAndCodecs: SQLite parameter rewriting (?1, ?2),
// paged+sorted QueriesOf statements, and relaxed QueryValueProblem codecs
// (maps, T[][], unions, POINT, INTERVAL) (issue #665).
func TestSQLitePagedSortsAndCodecs(t *testing.T) {
	s := &ir.Schema{
		Name: "test-db",
		Kind: ir.SchemaKindDB,
		Scalars: map[string]*ir.ScalarDef{
			"Geo.Point":     {Name: "Geo.Point", LanguagePrimitive: ir.LanguageString, TypeMappings: map[string]string{"sql": "POINT"}},
			"Time.Duration": {Name: "Time.Duration", LanguagePrimitive: ir.LanguageString, TypeMappings: map[string]string{"sql": "INTERVAL"}},
		},
		Enums: map[string]*ir.EnumDef{
			"ItemOrder": {Name: "ItemOrder", Values: []ir.EnumValueDef{
				{Name: "Largest", SerializedAs: "largest"},
				{Name: "Title", SerializedAs: "title"},
			}},
		},
		Unions: map[string]*ir.UnionDef{
			"Payload": {Name: "Payload", Types: []string{"PayloadA"}},
		},
		Types: map[string]*ir.TypeDef{
			"PayloadA": {Name: "PayloadA", Role: ir.RoleEmbeddedStruct, Fields: []*ir.FieldDef{
				{Name: "a", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
			}},
			"Item": {Name: "Item", Role: ir.RoleDBTable, Fields: []*ir.FieldDef{
				{Name: "id", TypeRef: ir.TypeRef{Name: "number"}, Required: true, Key: true},
				{Name: "title", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
				{Name: "amount", TypeRef: ir.TypeRef{Name: "number"}, Required: true},
			}},
			"ListParams": {Name: "ListParams", Role: ir.RoleEmbeddedStruct, Fields: []*ir.FieldDef{
				{Name: "minAmount", TypeRef: ir.TypeRef{Name: "number"}, Required: true},
				{Name: "order", TypeRef: ir.TypeRef{Name: "ItemOrder"}, Required: false},
				{Name: "meta", TypeRef: ir.TypeRef{Name: "string", IsMap: true}, Required: false},
				{Name: "grid", TypeRef: ir.TypeRef{Name: "number", IsArray: true, IsArrayOfArrays: true}, Required: false},
				{Name: "payload", TypeRef: ir.TypeRef{Name: "Payload"}, Required: false},
				{Name: "spot", TypeRef: ir.TypeRef{Name: "Geo.Point"}, Required: false},
				{Name: "span", TypeRef: ir.TypeRef{Name: "Time.Duration"}, Required: false},
			}},
			"ListRow": {Name: "ListRow", Role: ir.RoleEmbeddedStruct, Fields: []*ir.FieldDef{
				{Name: "id", TypeRef: ir.TypeRef{Name: "number"}, Required: true},
				{Name: "title", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
				{Name: "amount", TypeRef: ir.TypeRef{Name: "number"}, Required: true},
			}},
			"ListItems": {Name: "ListItems", Role: ir.RoleQuery, Query: &ir.QueryDef{
				Name:     "listItems",
				Params:   "ListParams",
				Row:      "ListRow",
				Dialects: []string{"postgres", "sqlite"},
				SQL:      "SELECT id, title, amount FROM item WHERE amount >= :minAmount AND :meta IS NULL AND :grid IS NULL AND :payload IS NULL AND :spot IS NULL AND :span IS NULL",
				Page:     &ir.QueryPage{Key: []string{"id"}},
				OrderBy: &ir.QueryOrderBy{
					Param:   "order",
					Default: "largest",
					PageOptions: map[string]ir.QueryPageOrder{
						"largest": {Key: []string{"amount", "id"}, Desc: true},
						"title":   {Key: []string{"title", "id"}},
					},
				},
			}},
		},
	}

	for _, f := range s.Types["ListParams"].Fields {
		if prob := QueryValueProblem(s, f); prob != "" {
			t.Errorf("QueryValueProblem(%s) = %q, want empty", f.Name, prob)
		}
	}

	queries, err := QueriesOf(s, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(queries) != 1 {
		t.Fatalf("len(queries) = %d, want 1", len(queries))
	}
	q := queries[0]
	if !q.RunsOn("postgres") || !q.RunsOn("sqlite") {
		t.Fatalf("Dialects = %v, want postgres+sqlite", q.Dialects)
	}
	if !strings.Contains(q.SQLiteText, "?1") || strings.Contains(q.SQLiteText, "$1") {
		t.Errorf("SQLiteText = %q, want ?1 placeholders", q.SQLiteText)
	}
	if q.Page == nil || len(q.Page.Options) != 2 {
		t.Fatalf("Page = %+v, want 2 options", q.Page)
	}
	if !q.Page.SharedKey["id"] || q.Page.SharedKey["amount"] || q.Page.SharedKey["title"] {
		t.Errorf("SharedKey = %+v, want only id shared", q.Page.SharedKey)
	}
	pgStmts := q.Statements()
	if len(pgStmts) != 4 {
		t.Fatalf("len(pgStmts) = %d, want 4 (2 options x first/after)", len(pgStmts))
	}
	if len(pgStmts[1].AfterKey) != 2 || pgStmts[1].AfterKey[0].Name != "amount" || pgStmts[1].AfterKey[1].Name != "id" {
		t.Errorf("pgStmts[1].AfterKey = %+v", pgStmts[1].AfterKey)
	}
	sqStmts := q.SQLiteStatements()
	if len(sqStmts) != 4 {
		t.Fatalf("len(sqStmts) = %d, want 4", len(sqStmts))
	}
	if !strings.Contains(sqStmts[1].SQL, "(q.amount, q.id) < (?7, ?8)") {
		t.Errorf("sqStmts[1].SQL = %s, want SQLite row-value cursor comparison", sqStmts[1].SQL)
	}
}

// TestNullableQueryPageKeyStatements checks that a paged @query with a nullable
// leading key column emits NULLS LAST in ORDER BY and a null-aware lexicographic
// keyset predicate on both Postgres and SQLite (D86, D112).
func TestNullableQueryPageKeyStatements(t *testing.T) {
	s := &ir.Schema{
		Name: "nullpage",
		Kind: ir.SchemaKindDB,
		Types: map[string]*ir.TypeDef{
			"DueParams": {
				Name: "DueParams",
				Role: ir.RoleEmbeddedStruct,
			},
			"DueRow": {
				Name: "DueRow",
				Role: ir.RoleEmbeddedStruct,
				Fields: []*ir.FieldDef{
					{Name: "id", TypeRef: ir.TypeRef{Name: "int"}, Required: true},
					{Name: "due", TypeRef: ir.TypeRef{Name: "string"}, Required: false},
				},
			},
			"ByDueAsc": {
				Name: "ByDueAsc",
				Role: ir.RoleQuery,
				Query: &ir.QueryDef{
					Name:   "byDueAsc",
					Params: "DueParams",
					Row:    "DueRow",
					SQL:    "SELECT id, due FROM task",
					Page:   &ir.QueryPage{Key: []string{"due", "id"}, Desc: false},
				},
			},
			"ByDueDesc": {
				Name: "ByDueDesc",
				Role: ir.RoleQuery,
				Query: &ir.QueryDef{
					Name:   "byDueDesc",
					Params: "DueParams",
					Row:    "DueRow",
					SQL:    "SELECT id, due FROM task",
					Page:   &ir.QueryPage{Key: []string{"due", "id"}, Desc: true},
				},
			},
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
	asc := byName["byDueAsc"]
	if !strings.Contains(asc.Page.First, "ORDER BY q.due ASC NULLS LAST, q.id ASC LIMIT %d") {
		t.Errorf("asc First = %s", asc.Page.First)
	}
	wantAscWhere := "WHERE (((q.due > $1) OR (q.due IS NULL AND $1 IS NOT NULL)) OR (((q.due = $1) OR (q.due IS NULL AND $1 IS NULL)) AND q.id > $2))"
	if !strings.Contains(asc.Page.After, wantAscWhere) {
		t.Errorf("asc After = %s, want %s", asc.Page.After, wantAscWhere)
	}
	wantAscSQLite := "WHERE (((q.due > ?1) OR (q.due IS NULL AND ?1 IS NOT NULL)) OR (((q.due = ?1) OR (q.due IS NULL AND ?1 IS NULL)) AND q.id > ?2))"
	if !strings.Contains(asc.Page.SQLiteAfter, wantAscSQLite) {
		t.Errorf("asc SQLiteAfter = %s, want %s", asc.Page.SQLiteAfter, wantAscSQLite)
	}
	desc := byName["byDueDesc"]
	if !strings.Contains(desc.Page.First, "ORDER BY q.due DESC NULLS LAST, q.id DESC LIMIT %d") {
		t.Errorf("desc First = %s", desc.Page.First)
	}
	wantDescWhere := "WHERE (((q.due < $1) OR (q.due IS NULL AND $1 IS NOT NULL)) OR (((q.due = $1) OR (q.due IS NULL AND $1 IS NULL)) AND q.id < $2))"
	if !strings.Contains(desc.Page.After, wantDescWhere) {
		t.Errorf("desc After = %s, want %s", desc.Page.After, wantDescWhere)
	}
}
