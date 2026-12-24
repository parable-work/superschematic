package sqlutil_test

import (
	"fmt"
	"math"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	. "github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

const fixturesDir = "../../loader/tsreader/testdata/services"

// ledgerTables models fixture-ledger-db's tables.
func ledgerTables(t *testing.T) map[string]*TableModel {
	t.Helper()
	schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-ledger-db"))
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
	return out
}

// TestTablesOfModelsALedger holds the model both ORMs read (D79): the
// columns in the DDL's order, a relation's foreign key named for its field,
// each column's filter kind, the sort fields, the unique keys with a
// partial index's predicate, and the relations that point at a table.
func TestTablesOfModelsALedger(t *testing.T) {
	tables := ledgerTables(t)
	if len(tables) != 2 || tables["Account"] == nil || tables["Entry"] == nil {
		t.Fatalf("tables = %v, want Account and Entry, the queue not among them", tables)
	}
	entry := tables["Entry"]
	var columns []string
	for _, c := range entry.Columns {
		columns = append(columns, c.Name)
	}
	if want := "id account_id transfer_id amount_cents booked_on kind memo external_id tags metadata reviewed_at settles_at created_at created_by updated_at updated_by deleted_at deleted_by"; strings.Join(columns, " ") != want {
		t.Errorf("Entry's columns = %s, want %s", strings.Join(columns, " "), want)
	}
	if !entry.SoftDelete || !entry.DeletedBy || !entry.Search || entry.Key != "id" {
		t.Errorf("Entry = %+v, want soft-deletable, searched, keyed by id", entry)
	}
	kinds := map[string]FilterKind{}
	for _, c := range entry.Columns {
		kinds[c.Name] = c.Filter
	}
	for column, want := range map[string]FilterKind{
		"id": FilterUUID, "account_id": FilterUUID, "amount_cents": FilterInt, "booked_on": FilterDate, "kind": FilterString,
		"memo": FilterString, "tags": FilterStringList, "metadata": FilterJSON, "reviewed_at": FilterDateTime, "settles_at": FilterLocalDateTime, "created_at": FilterDateTime,
		// deletedAt filters as a time (#1049), which a read that includes
		// deleted rows tells them by, and deletedBy keeps no filter.
		"created_by": FilterUUID, "deleted_at": FilterDateTime, "deleted_by": FilterNone,
	} {
		if kinds[column] != want {
			t.Errorf("Entry.%s filters as %q, want %q", column, kinds[column], want)
		}
	}
	if c := entry.Column("kind"); c.EnumDefault != "debit" || !c.Class.Enum {
		t.Errorf("Entry.kind = %+v, want the enum and its default debit", c)
	}
	var sorts []string
	for _, c := range entry.SortColumns() {
		sorts = append(sorts, c.Field)
	}
	// memo, externalId, reviewedAt and settlesAt may be null, and sort all the
	// same,
	// their nulls last (D112).
	if want := "id amountCents bookedOn memo externalId reviewedAt settlesAt createdAt updatedAt"; strings.Join(sorts, " ") != want {
		t.Errorf("Entry sorts by %s, want %s", strings.Join(sorts, " "), want)
	}
	if key := entry.UniqueKeyNamed("account,externalId"); key == nil || key.Conflict != "(account_id, external_id) WHERE deleted_at IS NULL" || key.Keep != "account_id = entry.account_id" {
		t.Errorf("Entry's key by account and externalId = %+v", key)
	}
	account := tables["Account"]
	if key := account.UniqueKeyNamed("code"); key == nil || key.Conflict != "(code)" {
		t.Errorf("Account's key by code = %+v, want a full one: Account has no deletedAt", key)
	}
	var refs []string
	for _, r := range account.ReferencedBy {
		refs = append(refs, r.Filter)
	}
	if !slices.Equal(refs, []string{"ReferencedByEntryAccount", "ReferencedByEntryTransfer"}) || !account.ReferencedBy[0].SourceSoftDelete {
		t.Errorf("Account is referenced by %v", account.ReferencedBy)
	}
}

// TestTableStatementsOfALedger holds the statements both ORMs run on
// Postgres, as format strings of %s and %d alone.
func TestTableStatementsOfALedger(t *testing.T) {
	tables := ledgerTables(t)
	entry := TableStatementsOf(tables["Entry"])
	if err := entry.CheckFormats(); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		"getOneFields":     "SELECT %s FROM entry WHERE id = $1",
		"live":             " AND deleted_at IS NULL",
		"liveCondition":    "entry.deleted_at IS NULL",
		"findMany":         "SELECT %s FROM entry%s%s%s",
		"pageAfter":        "(%s, entry.id) %s ((SELECT %s FROM entry AS page_key WHERE page_key.id = %s), %s)",
		"pageAfterNulls":   "WITH _pk AS (SELECT %s AS _v FROM entry AS page_key WHERE page_key.id = %s%s) SELECT %s FROM (SELECT * FROM (SELECT %s, %s AS _page_sort, entry.id AS _page_key FROM entry WHERE %s IS NOT NULL AND (SELECT _v IS NOT NULL FROM _pk) AND (%s, entry.id) %s ((SELECT _v FROM _pk), %s)%s%s LIMIT %d) AS _v UNION ALL SELECT * FROM (SELECT %s, %s AS _page_sort, entry.id AS _page_key FROM entry WHERE %s IS NULL AND (SELECT _v IS NOT NULL FROM _pk)%s%s LIMIT %d) AS _n1 UNION ALL SELECT * FROM (SELECT %s, %s AS _page_sort, entry.id AS _page_key FROM entry WHERE %s IS NULL AND (SELECT _v IS NULL FROM _pk) AND %s%s%s LIMIT %d) AS _n2 ORDER BY _page_sort %s NULLS LAST, _page_key %s LIMIT %d) AS entry",
		"pageOrder":        " ORDER BY %s %s",
		"pageOrderNulls":   " ORDER BY %s %s NULLS LAST",
		"insertMany":       "INSERT INTO entry (%s) VALUES %s RETURNING %s",
		"softDelete":       "UPDATE entry SET deleted_at = $1, deleted_by = $2 WHERE id = $3 AND deleted_at IS NULL",
		"softDeleteMany":   "UPDATE entry SET deleted_at = $1, deleted_by = $2%s",
		"deleted":          " AND deleted_at IS NOT NULL",
		"deletedCondition": "entry.deleted_at IS NOT NULL",
		"delete":           "DELETE FROM entry WHERE id = $1",
		"updatedBy":        "updated_by = $%d",
	} {
		var got string
		for _, st := range entry.AllStatements() {
			if st.Name == name {
				got = st.SQL
			}
		}
		if got != want {
			t.Errorf("Entry's %s = %q, want %q", name, got, want)
		}
	}
	// The upsert takes its rows and its WHERE, and returns whether it
	// inserted each row (D89).
	if !strings.HasPrefix(entry.Upsert, "INSERT INTO entry (%s) VALUES %s ON CONFLICT %s DO UPDATE SET %s%s RETURNING \"id\", \"account_id\"") ||
		!strings.HasSuffix(entry.Upsert, `"deleted_by", (xmax = 0) AS _inserted`) {
		t.Errorf("Entry's upsert = %q", entry.Upsert)
	}
	account := TableStatementsOf(tables["Account"])
	if account.Live != "" || account.SoftDelete != "" || account.Deleted != "" || account.DeletedCondition != "" || !strings.Contains(account.Upsert, "DO UPDATE SET %s%s RETURNING") {
		t.Errorf("Account, which has no deletedAt, has %+v", account)
	}
	c := ColumnStatementsOf(tables["Account"].Column("name"))
	if c.Qualified != `account."name"` || c.Set != `"name" = $%d` || c.Filter.In != `account."name" IN (%s)` || c.PageKey != `page_key."name"` {
		t.Errorf("Account.name's parts = %+v", c)
	}
	if got := SearchConditionOf(tables["Entry"]); got != `entry.search_text ILIKE $%d ESCAPE '\'` {
		t.Errorf("Entry's search = %q", got)
	}
	probe := ReferenceProbeOf(tables["Account"], tables["Account"].ReferencedBy[0])
	if probe.Probe != "SELECT 1 FROM entry WHERE entry.account_id = account.id" || probe.Live != " AND entry.deleted_at IS NULL" {
		t.Errorf("Account's probe = %+v", probe)
	}
}

// TestSQLiteTableStatementsOfALedger holds the statements a repository runs
// on SQLite (D116): Postgres's, with ?n for a parameter, an upsert that
// does not say whether it inserted, no ILIKE, and SQLite's clock for an
// update's updatedAt.
func TestSQLiteTableStatementsOfALedger(t *testing.T) {
	tables := ledgerTables(t)
	entry := SQLiteTableStatementsOf(tables["Entry"])
	if err := entry.CheckFormats(); err != nil {
		t.Fatal(err)
	}
	postgres := TableStatementsOf(tables["Entry"])
	for i, st := range entry.AllStatements() {
		if strings.Contains(st.SQL, "$") {
			t.Errorf("Entry's %s on SQLite holds a Postgres parameter: %q", st.Name, st.SQL)
		}
		// But for its parameters and the upsert's last column, a
		// statement is Postgres's.
		want := strings.ReplaceAll(strings.ReplaceAll(postgres.AllStatements()[i].SQL, "$%d", "?%d"), ", (xmax = 0) AS _inserted", "")
		want = strings.ReplaceAll(want, PostgresStampNow, strings.ReplaceAll(SQLiteStampNow, "%", "%%"))
		for n := 9; n >= 1; n-- {
			want = strings.ReplaceAll(want, fmt.Sprintf("$%d", n), fmt.Sprintf("?%d", n))
		}
		if st.SQL != want {
			t.Errorf("Entry's %s on SQLite = %q, want %q", st.Name, st.SQL, want)
		}
	}
	for name, want := range map[string]string{
		"getOne":           `SELECT "id", "account_id", "transfer_id", "amount_cents", "booked_on", "kind", "memo", "external_id", "tags", "metadata", "reviewed_at", "settles_at", "created_at", "created_by", "updated_at", "updated_by", "deleted_at", "deleted_by" FROM entry WHERE id = ?1`,
		"pageKeyExists":    "SELECT EXISTS (SELECT 1 FROM entry WHERE entry.id = ?1)",
		"update":           "UPDATE entry SET %s WHERE id = ?%d",
		"updatedAt":        "updated_at = strftime('%%Y-%%m-%%dT%%H:%%M:%%fZ', 'now')",
		"softDelete":       "UPDATE entry SET deleted_at = ?1, deleted_by = ?2 WHERE id = ?3 AND deleted_at IS NULL",
		"deleted":          " AND deleted_at IS NOT NULL",
		"deletedCondition": "entry.deleted_at IS NOT NULL",
		"delete":           "DELETE FROM entry WHERE id = ?1",
	} {
		var got string
		for _, st := range entry.AllStatements() {
			if st.Name == name {
				got = st.SQL
			}
		}
		if got != want {
			t.Errorf("Entry's %s on SQLite = %q, want %q", name, got, want)
		}
	}
	if !strings.HasSuffix(entry.Upsert, `DO UPDATE SET %s%s RETURNING "id", "account_id", "transfer_id", "amount_cents", "booked_on", "kind", "memo", "external_id", "tags", "metadata", "reviewed_at", "settles_at", "created_at", "created_by", "updated_at", "updated_by", "deleted_at", "deleted_by"`) {
		t.Errorf("Entry's upsert on SQLite = %q", entry.Upsert)
	}
	c := SQLiteClauses()
	for _, clause := range c.AllClauses() {
		if err := CheckFormat(clause.Name, clause.SQL); err != nil {
			t.Error(err)
		}
		if strings.Contains(clause.SQL, "$") || strings.Contains(clause.SQL, "ILIKE") {
			t.Errorf("the clause %s on SQLite = %q", clause.Name, clause.SQL)
		}
	}
	if c.Ne != "%s IS DISTINCT FROM ?%d" || c.ILike != `%s LIKE ?%d ESCAPE '\'` || c.Search != c.ILike || c.Default != "" || c.Placeholder != "?%d" {
		t.Errorf("the clauses on SQLite = %+v", c)
	}
	// A key's reads on SQLite: a list of row values is VALUES.
	key := tables["Entry"].UniqueKeyNamed("account,externalId")
	if got := key.SQLite().Rows; !strings.HasSuffix(got, "FROM entry WHERE (account_id, external_id) IN (VALUES %s) AND (deleted_at IS NULL)") {
		t.Errorf("Entry's key by account and externalId reads its rows on SQLite with %q", got)
	}
	if key.SQLite().Conflict != key.Conflict || key.SQLite().Keep != key.Keep || key.SQLite().Held != "" {
		t.Errorf("Entry's key on SQLite = %+v", key.SQLite())
	}
	for name, table := range tables {
		if reason := SQLiteTableRefusal(table); reason != "" {
			t.Errorf("%s has no repository on SQLite: %s", name, reason)
		}
	}
}

// TestSQLiteTableRefusal holds what keeps a table from a repository on
// SQLite: a name SQLite reserves that the statements leave bare, and bytes.
func TestSQLiteTableRefusal(t *testing.T) {
	table := &TableModel{Name: "event", Quoted: "event", Columns: []ColumnModel{{Name: "id"}, {Name: "exists"}}}
	if got := SQLiteTableRefusal(table); !strings.Contains(got, "column exists is named for a word SQLite reserves") {
		t.Errorf("a column named exists is refused with %q", got)
	}
	table = &TableModel{Name: "insert", Quoted: "insert", Columns: []ColumnModel{{Name: "id"}}}
	if got := SQLiteTableRefusal(table); !strings.Contains(got, "its table is named insert") {
		t.Errorf("a table named insert is refused with %q", got)
	}
	table = &TableModel{Name: "blob", Quoted: "blob", Columns: []ColumnModel{{Name: "id"}, {Name: "body", Type: "BYTEA"}}}
	if got := SQLiteTableRefusal(table); got != "" {
		t.Errorf("a column of bytes is refused with %q, want allowed", got)
	}
	// A name Postgres's quoting quotes is one SQLite reads too.
	table = &TableModel{Name: "order", Quoted: `"order"`, Columns: []ColumnModel{{Name: "id"}, {Name: "index"}}}
	if got := SQLiteTableRefusal(table); got != "" {
		t.Errorf("a table named order is refused with %q", got)
	}
}

// TestFilterOpsAndClauses holds the operations of each kind of filter and
// that every clause is a format both runtimes fill.
func TestFilterOpsAndClauses(t *testing.T) {
	if got := FilterOps(FilterInt); !slices.Equal(got, []string{"eq", "ne", "gt", "gte", "lt", "lte", "between", "in", "notIn", "isNull"}) {
		t.Errorf("an integer's ops = %v", got)
	}
	// A Generic.JSON column's: JSONB equality and IS NULL, no ILIKE (D79).
	if got := FilterOps(FilterJSON); !slices.Equal(got, []string{"eq", "ne", "in", "notIn", "isNull"}) {
		t.Errorf("a JSON column's ops = %v", got)
	}
	// A duration has no in, and so no notIn; ne negates its eq (D112).
	if got := FilterOps(FilterDuration); !slices.Equal(got, []string{"eq", "ne", "gt", "gte", "lt", "lte", "between", "isNull"}) {
		t.Errorf("a duration's ops = %v", got)
	}
	// ne and notIn keep a row whose column is NULL, which <> and NOT IN
	// would drop.
	conditions := FilterConditionsOf("entry.memo")
	if conditions.Ne != "entry.memo IS DISTINCT FROM $%d" || conditions.NotIn != "(entry.memo IN (%s)) IS NOT TRUE" {
		t.Errorf("a column's ne and notIn = %q and %q", conditions.Ne, conditions.NotIn)
	}
	if got := FilterOps(FilterNone); got != nil {
		t.Errorf("no filter's ops = %v", got)
	}
	for _, c := range PostgresClauses().AllClauses() {
		if err := CheckFormat(c.Name, c.SQL); err != nil {
			t.Error(err)
		}
	}
	if err := CheckFormat("bad", "LIKE '%x'"); err == nil {
		t.Error("a bare % is a verb the runtimes' fill refuses")
	}
}

// TestListFilterKindsAndClauses holds FilterKind for every native array
// class, POINT[] (IS NULL alone), non-filterable lists (nested arrays,
// vectors, JSON/object lists), FilterOps, and Postgres/SQLite list clauses.
func TestListFilterKindsAndClauses(t *testing.T) {
	cases := []struct {
		name  string
		class ColumnClass
		want  FilterKind
	}{
		{"string[]", ColumnClass{StringLike: true, List: true}, FilterStringList},
		{"enum[]", ColumnClass{Enum: true, List: true}, FilterStringList},
		{"uuid[]", ColumnClass{UUIDLike: true, StringLike: true, List: true}, FilterUUIDList},
		{"int[]", ColumnClass{IntLike: true, List: true}, FilterIntList},
		{"float[]", ColumnClass{FloatLike: true, List: true}, FilterFloatList},
		{"bool[]", ColumnClass{BoolLike: true, List: true}, FilterBoolList},
		{"datetime[]", ColumnClass{DateTimeLike: true, StringLike: true, List: true}, FilterDateTimeList},
		{"date[]", ColumnClass{DateLike: true, StringLike: true, List: true}, FilterDateList},
		{"localDateTime[]", ColumnClass{LocalDateTimeLike: true, StringLike: true, List: true}, FilterLocalDateTimeList},
		{"duration[]", ColumnClass{Interval: true, StringLike: true, List: true}, FilterDurationList},
		{"decimal[]", ColumnClass{Decimal: true, StringLike: true, List: true}, FilterDecimalList},
		{"point[]", ColumnClass{Point: true, JSONLike: true, StringLike: true, List: true}, FilterPoint},
		{"jsonField point[]", ColumnClass{JSON: true, JSONLike: true, StringLike: true}, FilterNone},
		{"nested array T[][]", ColumnClass{StringLike: true, JSON: true}, FilterNone},
		{"vector[]", ColumnClass{Vector: true, JSONLike: true, StringLike: true}, FilterNone},
		{"anyJSON[]", ColumnClass{AnyJSON: true, JSONLike: true, StringLike: true, List: true}, FilterNone},
		{"stringMap[]", ColumnClass{JSONLike: true, StringLike: true, List: true}, FilterNone},
		{"object[]", ColumnClass{List: true}, FilterNone},
		{"union[]", ColumnClass{Union: true, JSON: true}, FilterNone},
	}
	for _, tc := range cases {
		if got := tc.class.FilterKind(true); got != tc.want {
			t.Errorf("%s FilterKind(true) = %q, want %q", tc.name, got, tc.want)
		}
	}
	listKinds := []FilterKind{
		FilterUUIDList, FilterStringList, FilterIntList, FilterFloatList, FilterBoolList,
		FilterDateTimeList, FilterDateList, FilterLocalDateTimeList, FilterDurationList, FilterDecimalList,
	}
	for _, kind := range listKinds {
		if !kind.IsList() {
			t.Errorf("%q.IsList() = false, want true", kind)
		}
		if got := FilterOps(kind); !slices.Equal(got, []string{FilterContains, FilterOverlaps, FilterEq, FilterIsNull}) {
			t.Errorf("FilterOps(%q) = %v", kind, got)
		}
	}
	if FilterPoint.IsList() || FilterString.IsList() || FilterNone.IsList() {
		t.Error("non-list filter kind reported IsList() == true")
	}
	if got := FilterOps(FilterPoint); !slices.Equal(got, []string{FilterIsNull}) {
		t.Errorf("FilterOps(FilterPoint) = %v, want [isNull]", got)
	}
	pg := FilterConditionsOf("entry.tags")
	if pg.Contains != "entry.tags @> $%d" || pg.Overlaps != "entry.tags && $%d" || pg.ListEq != "entry.tags = $%d" {
		t.Errorf("Postgres list conditions = %+v", pg)
	}
	sq := SQLiteClauses()
	for name, clause := range map[string]string{
		"listContains": sq.ListContains,
		"listOverlaps": sq.ListOverlaps,
		"listEq":       sq.ListEq,
	} {
		if clause == "" || !strings.Contains(clause, "%s") || !strings.Contains(clause, "?%d") {
			t.Errorf("SQLite %s = %q, want non-empty clause with %%s and ?%%d", name, clause)
		}
		if err := CheckFormat(name, clause); err != nil {
			t.Error(err)
		}
	}
}

// TestTablesOfModelsVectorsDecimalsAndSealedNames holds fixture-vectors-db's
// model (D84, D85): a decimal filters as a number, an Encrypted<T> field
// and a vector have no filter, and Chunk's table, vector column and
// soft-delete column are the names @table and @column give them, quoted,
// through to the nearest statement and its live condition.
func TestTablesOfModelsVectorsDecimalsAndSealedNames(t *testing.T) {
	schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-vectors-db"))
	if err != nil {
		t.Fatal(err)
	}
	models, err := TablesOf(schema, nil)
	if err != nil {
		t.Fatal(err)
	}
	tables := map[string]*TableModel{}
	for i := range models {
		tables[models[i].Type] = &models[i]
	}
	line, chunk := tables["LedgerLine"], tables["Chunk"]
	if line == nil || chunk == nil {
		t.Fatalf("tables = %v, want LedgerLine and Chunk", tables)
	}
	for _, tc := range []struct {
		table  *TableModel
		column string
		want   FilterKind
	}{
		{line, "rate", FilterDecimal}, {line, "confidence", FilterDecimal}, {line, "quantity", FilterDecimal}, {line, "amount", FilterInt},
		{chunk, "note", FilterNone}, {chunk, "chunkVector", FilterNone}, {chunk, "chunkText", FilterString},
	} {
		c := tc.table.Column(tc.column)
		if c == nil {
			t.Fatalf("%s has no column %s", tc.table.Type, tc.column)
		}
		if c.Filter != tc.want {
			t.Errorf("%s.%s filters as %q, want %q", tc.table.Type, tc.column, c.Filter, tc.want)
		}
	}
	if note := chunk.Column("note"); !note.Encrypted || note.Type != "TEXT" {
		t.Errorf("Chunk.note = %+v, want an encrypted TEXT column", note)
	}
	if ops := FilterOps(FilterDecimal); !slices.Equal(ops, []string{"eq", "ne", "gt", "gte", "lt", "lte", "between", "in", "notIn", "isNull"}) {
		t.Errorf("a decimal's filter = %v", ops)
	}
	vectors := chunk.VectorColumns()
	if len(vectors) != 1 || vectors[0].Qualified != `"NoteChunk"."chunkVector"` || vectors[0].Type != "vector(3)" {
		t.Fatalf("Chunk's vector columns = %+v", vectors)
	}
	s := TableStatementsOf(chunk)
	if s.Nearest != `SELECT %s, %s AS _distance FROM "NoteChunk"%s ORDER BY %s LIMIT %d` || s.LiveCondition != `"NoteChunk"."removedAt" IS NULL` {
		t.Errorf("Chunk's nearest = %q, live condition %q", s.Nearest, s.LiveCondition)
	}
	// On SQLite nearest is the scan the repository orders (#662): the
	// columns, the vector's JSON text as _vector and the WHERE.
	if s := SQLiteTableStatementsOf(chunk); s.Nearest != `SELECT %s, %s AS _vector FROM "NoteChunk"%s` || s.LiveCondition != `"NoteChunk"."removedAt" IS NULL` {
		t.Errorf("Chunk's nearest on SQLite = %q, live condition %q", s.Nearest, s.LiveCondition)
	}
	if reason := SQLiteTableRefusal(chunk); reason != "" {
		t.Errorf("SQLiteTableRefusal(Chunk) = %q, want none: SQLite holds a vector as its JSON text", reason)
	}
}

// TestVectorDistance holds VectorDistance, which the repositories compute
// on SQLite (#662), to pgvector's distances: cosine's 1 less the
// similarity, NaN for a vector of zeros, L2's Euclidean distance and IP's
// negative inner product.
func TestVectorDistance(t *testing.T) {
	near := func(a, b float64) bool { return math.Abs(a-b) < 1e-12 }
	for _, tc := range []struct {
		metric string
		a, b   []float64
		want   float64
	}{
		{MetricCosine, []float64{1, 0}, []float64{1, 0}, 0},
		{MetricCosine, []float64{1, 0}, []float64{0, 2}, 1},
		{MetricCosine, []float64{1, 0}, []float64{-3, 0}, 2},
		{MetricCosine, []float64{1, 1}, []float64{1, 0}, 1 - 1/math.Sqrt2},
		{MetricL2, []float64{1, 2, 3}, []float64{4, 6, 3}, 5},
		{MetricL2, []float64{0.5, -1}, []float64{0.5, -1}, 0},
		{MetricIP, []float64{1, 2, 3}, []float64{4, -5, 6}, -12},
	} {
		got, ok := VectorDistance(tc.metric, tc.a, tc.b)
		if !ok || !near(got, tc.want) {
			t.Errorf("VectorDistance(%s, %v, %v) = %v, %t; want %v", tc.metric, tc.a, tc.b, got, ok, tc.want)
		}
	}
	if got, ok := VectorDistance(MetricCosine, []float64{0, 0}, []float64{1, 0}); !ok || !math.IsNaN(got) {
		t.Errorf("the cosine distance from a vector of zeros = %v, %t; want NaN", got, ok)
	}
	if _, ok := VectorDistance("hamming", []float64{1}, []float64{1}); ok {
		t.Error("VectorDistance takes no metric but cosine, l2 and ip")
	}
	if _, ok := VectorDistance(MetricL2, []float64{1}, []float64{1, 2}); ok {
		t.Error("VectorDistance takes no vectors of two lengths")
	}
}

func TestVectorArrayColumnDistinction(t *testing.T) {
	if !IsVectorType("vector(3)") || IsVectorType("vector(3)[]") {
		t.Error("IsVectorType must match vector(3) and reject vector(3)[]")
	}
	if !IsVectorArrayType("vector(3)[]") || IsVectorArrayType("vector(3)") {
		t.Error("IsVectorArrayType must match vector(3)[] and reject vector(3)")
	}
	if VectorDimensions("vector(3)") != 3 || VectorDimensions("vector(3)[]") != 3 {
		t.Error("VectorDimensions must return 3 for both vector(3) and vector(3)[]")
	}
	// SQLite holds a vector, and a list of them, as JSON text (#662).
	for _, sqlType := range []string{"vector(3)", "vector(3)[]", "halfvec(3)", "halfvec(3)[]"} {
		if reason := SQLiteQueueRefusal(sqlType); reason != "" {
			t.Errorf("SQLiteQueueRefusal(%s) = %q, want none", sqlType, reason)
		}
	}
	// halfvec(n), @halfvec's column (#662), is a vector as vector(n) is,
	// whose index takes the halfvec operator classes.
	if !IsVectorType("halfvec(3)") || IsVectorType("halfvec(3)[]") || !IsVectorArrayType("halfvec(3)[]") || IsVectorArrayType("halfvec(3)") {
		t.Error("IsVectorType and IsVectorArrayType must tell halfvec(3) from halfvec(3)[]")
	}
	if !IsHalfvecType("halfvec(3)") || !IsHalfvecType("HALFVEC(3)[]") || IsHalfvecType("vector(3)") || IsVectorType("halfvector(3)") {
		t.Error("IsHalfvecType must match halfvec(3) and halfvec(3)[] alone")
	}
	if VectorDimensions("halfvec(3072)") != 3072 || VectorDimensions("halfvec(4)[]") != 4 || VectorDimensions("TEXT") != 0 {
		t.Error("VectorDimensions must read a halfvec's dimensions")
	}
	for column, want := range map[string]string{"vector(3)": "vector", "halfvec(3)": "halfvec", "halfvec(3)[]": "", "TEXT": ""} {
		if got := VectorOpclassPrefix(column); got != want {
			t.Errorf("VectorOpclassPrefix(%q) = %q, want %q", column, got, want)
		}
	}

	dims := 3
	schema := &ir.Schema{
		Scalars: map[string]*ir.ScalarDef{
			"Identity.UUID":     {Name: "Identity.UUID", LanguagePrimitive: ir.LanguageString, Format: "uuid", TypeMappings: map[string]string{"sql": "UUID"}},
			ir.VectorScalarName: {Name: ir.VectorScalarName, LanguagePrimitive: ir.LanguageString, TypeMappings: map[string]string{"json_schema": ir.JSONSchemaArrayType}},
		},
		Types: map[string]*ir.TypeDef{
			"Doc": {
				Name: "Doc",
				Role: ir.RoleDBTable,
				Fields: []*ir.FieldDef{
					{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Key: true, Required: true},
					{Name: "primary", TypeRef: ir.TypeRef{Name: ir.VectorScalarName}, ValueRules: ir.ValueRules{ValidateDimensions: &dims}},
					{Name: "chunks", TypeRef: ir.TypeRef{Name: ir.VectorScalarName, IsArray: true}, ValueRules: ir.ValueRules{ValidateDimensions: &dims}},
					{Name: "half", TypeRef: ir.TypeRef{Name: ir.VectorScalarName}, ValueRules: ir.ValueRules{ValidateDimensions: &dims}, Halfvec: true},
					{Name: "halves", TypeRef: ir.TypeRef{Name: ir.VectorScalarName, IsArray: true}, ValueRules: ir.ValueRules{ValidateDimensions: &dims}, Halfvec: true},
				},
			},
		},
	}
	models, err := TablesOf(schema, nil)
	if err != nil {
		t.Fatal(err)
	}
	doc := &models[0]
	if got := doc.Column("primary").Type; got != "vector(3)" {
		t.Errorf("primary column type = %q, want vector(3)", got)
	}
	chunks := doc.Column("chunks")
	if chunks.Type != "vector(3)[]" || !chunks.Class.Vector || !chunks.IsArray() || chunks.Filter != FilterNone {
		t.Errorf("chunks column = %+v, want vector(3)[] with Vector=true, IsArray=true, FilterNone", chunks)
	}
	if half := doc.Column("half"); half.Type != "halfvec(3)" || !half.Class.Vector || half.IsArray() || half.Filter != FilterNone {
		t.Errorf("half column = %+v, want halfvec(3) with Vector=true", half)
	}
	if halves := doc.Column("halves"); halves.Type != "halfvec(3)[]" || !halves.Class.Vector || !halves.IsArray() {
		t.Errorf("halves column = %+v, want halfvec(3)[] with Vector=true, IsArray=true", halves)
	}
	vectors := doc.VectorColumns()
	if len(vectors) != 2 || vectors[0].Name != "primary" || vectors[1].Name != "half" {
		t.Errorf("VectorColumns() = %+v, want primary and half (excluding the lists)", vectors)
	}
}

// TestPtRoutesDeletedConditionOfATree holds the condition of a list of
// deleted rows (#1360): the deleted rows of the table, and on one that
// composes Tree the ones somebody deleted, so a subpage its parent's delete
// took along is not listed beside it. The key's condition of a restore says
// only that the row is deleted: what came with the row is the behaviors' to
// decide. Tree is not in the core yet, so a column stands in for the one it
// owns.
func TestPtRoutesDeletedConditionOfATree(t *testing.T) {
	entry := ledgerTables(t)["Entry"]
	memo := entry.Column("memo")
	def := *memo.Def
	memo.Def = &def
	for _, tc := range []struct{ behavior, field, want string }{
		{"Tree", "deletedWith", "entry.deleted_at IS NOT NULL AND entry.memo IS NULL"},
		{"Tree", "position", "entry.deleted_at IS NOT NULL"},
		{"Ordered", "deletedWith", "entry.deleted_at IS NOT NULL"},
	} {
		def.Behavior = &ir.FieldBehavior{Behavior: tc.behavior, Field: tc.field}
		for dialect, s := range map[string]TableStatements{"postgres": TableStatementsOf(entry), "sqlite": SQLiteTableStatementsOf(entry)} {
			if s.DeletedCondition != tc.want || s.Deleted != " AND deleted_at IS NOT NULL" {
				t.Errorf("%s: with %s.%s the deleted rows are %q and %q, want %q", dialect, tc.behavior, tc.field, s.DeletedCondition, s.Deleted, tc.want)
			}
		}
	}
}
