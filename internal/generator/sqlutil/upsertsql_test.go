package sqlutil_test

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	. "github.com/parable-work/superschematic/internal/generator/sqlutil"
	"github.com/parable-work/superschematic/internal/loader"
)

// syncTables models fixture-sync-db's tables (D89).
func syncTables(t *testing.T) map[string]*TableModel {
	t.Helper()
	schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-sync-db"))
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

// TestUpsertStatementsOfASync holds what both ORMs upsert a bank sync's
// line items with (D89): the read of the rows a key holds, inside the
// key's partial index; the assignments and comparisons of an upsert only
// if changed, a location compared as its text; and how many rows one
// statement writes.
func TestUpsertStatementsOfASync(t *testing.T) {
	line := syncTables(t)["LineItem"]
	if line == nil {
		t.Fatal("fixture-sync-db has no LineItem")
	}
	columns := `"id", "plaid_transaction_id", "account_id", "reference", "name", "amount", "posted_at", "pending", "location", "details", "tags", "created_at", "updated_at", "updated_by", "deleted_at"`
	for _, tc := range []struct {
		key, conflict, rows string
	}{
		{"id", "(id)", "SELECT " + columns + " FROM line_item WHERE (id) IN (%s)"},
		{"plaidTransactionId", "(plaid_transaction_id) WHERE (plaid_transaction_id IS NOT NULL) AND deleted_at IS NULL",
			"SELECT " + columns + " FROM line_item WHERE (plaid_transaction_id) IN (%s) AND ((plaid_transaction_id IS NOT NULL) AND deleted_at IS NULL)"},
		{"account,reference", "(account_id, reference) WHERE deleted_at IS NULL",
			"SELECT " + columns + " FROM line_item WHERE (account_id, reference) IN (%s) AND (deleted_at IS NULL)"},
	} {
		key := line.UniqueKeyNamed(tc.key)
		if key == nil {
			t.Fatalf("LineItem has no key %s", tc.key)
		}
		if key.Conflict != tc.conflict || key.Rows != tc.rows || key.Expression {
			t.Errorf("LineItem's key %s = %+v, want the conflict %q and the read %q", tc.key, key, tc.conflict, tc.rows)
		}
		if err := CheckFormat(tc.key, key.Rows); err != nil {
			t.Error(err)
		}
	}
	s := TableStatementsOf(line)
	if want := "INSERT INTO line_item (%s) VALUES %s ON CONFLICT %s DO UPDATE SET %s%s RETURNING " + columns + ", (xmax = 0) AS _inserted"; s.Upsert != want {
		t.Errorf("LineItem's upsert = %q, want %q", s.Upsert, want)
	}
	name := ColumnStatementsOf(line.Column("name"))
	if name.SetExcluded != `"name" = EXCLUDED."name"` || name.Compared != `line_item."name"` || name.CompareParam != "$%d" || name.CompareExcluded != `EXCLUDED."name"` {
		t.Errorf("LineItem.name's upsert parts = %+v", name)
	}
	location := ColumnStatementsOf(line.Column("location"))
	if location.Compared != `CAST(line_item.location AS POINT)::text` || location.CompareParam != "CAST($%d AS POINT)::text" || location.CompareExcluded != `CAST(EXCLUDED.location AS POINT)::text` {
		t.Errorf("LineItem.location's upsert parts = %+v, want a point compared as its text", location)
	}
	var inserted []string
	for _, c := range line.InsertColumns() {
		inserted = append(inserted, c.Name)
	}
	if want := "id plaid_transaction_id reference name amount posted_at pending location details tags updated_by deleted_at account_id"; strings.Join(inserted, " ") != want {
		t.Errorf("LineItem's insert columns = %s, want %s", strings.Join(inserted, " "), want)
	}
	if got, want := line.BatchRows(), (65535-2)/13; got != want {
		t.Errorf("LineItem's batch = %d rows, want %d", got, want)
	}
	// A time and a boolean filter by a set too.
	if !slices.Contains(FilterOps(line.Column("posted_at").Filter), FilterIn) || !slices.Contains(FilterOps(line.Column("pending").Filter), FilterIn) {
		t.Errorf("LineItem's posted_at and pending filter by %v and %v", FilterOps(line.Column("posted_at").Filter), FilterOps(line.Column("pending").Filter))
	}
	for _, c := range PostgresClauses().AllClauses() {
		if c.SQL == "" {
			t.Errorf("the clause %s is empty", c.Name)
		}
	}
}

// TestSQLiteUpsertOfManyRows holds what a repository on SQLite upserts many
// rows of a ledger's entries with (D89), part for part with Postgres's:
// the statement, which takes the rows' tuples, the conflict target and the
// update as Postgres's does, and returns the row with no UpsertInserted;
// the update's assignments and comparison from EXCLUDED, which SQLite
// reads as Postgres does; the read of the rows a batch's keys hold, before
// the statement and after it, a list of row values as VALUES; and a batch
// bound by SQLite's parameters, and D1's.
func TestSQLiteUpsertOfManyRows(t *testing.T) {
	entry := ledgerTables(t)["Entry"]
	postgres, sqlite := TableStatementsOf(entry), SQLiteTableStatementsOf(entry)
	if want := strings.TrimSuffix(postgres.Upsert, ", (xmax = 0) AS "+UpsertInserted); sqlite.Upsert != want || !strings.Contains(sqlite.Upsert, "VALUES %s ON CONFLICT %s DO UPDATE SET %s%s RETURNING ") {
		t.Errorf("Entry's upsert on SQLite = %q, want Postgres's without its last column, %q", sqlite.Upsert, want)
	}
	pc, sc := PostgresClauses(), SQLiteClauses()
	for name, pair := range map[string][2]string{
		"setExcluded": {pc.SetExcluded, sc.SetExcluded},
		"excluded":    {pc.Excluded, sc.Excluded},
		"changed":     {pc.Changed, sc.Changed},
		"never":       {pc.Never, sc.Never},
	} {
		if pair[0] != pair[1] {
			t.Errorf("the clause %s on SQLite = %q, not Postgres's %q", name, pair[1], pair[0])
		}
	}
	if sc.Default != "" || pc.Default != "DEFAULT" {
		t.Errorf("a batch's unset cell is %q on SQLite and %q on Postgres", sc.Default, pc.Default)
	}
	key := entry.UniqueKeyNamed("account,externalId")
	if key == nil {
		t.Fatal("Entry has no key by account and externalId")
	}
	if got, want := key.SQLite().Rows, strings.Replace(key.Rows, "IN (%s)", "IN (VALUES %s)", 1); got != want || key.SQLite().Conflict != key.Conflict {
		t.Errorf("Entry's key on SQLite reads its rows with %q, want %q", got, want)
	}
	columns := len(entry.InsertColumns())
	if got, want := entry.BatchRowsOf(SQLiteMaxParameters), (32766-2)/columns; got != want {
		t.Errorf("Entry's batch on SQLite = %d rows, want %d", got, want)
	}
	if got, want := entry.BatchRowsOf(D1MaxParameters), (100-2)/columns; got != want {
		t.Errorf("Entry's batch on D1 = %d rows, want %d", got, want)
	}
	if entry.BatchRows() != entry.BatchRowsOf(MaxParameters) || entry.BatchRowsOf(3) != 1 {
		t.Errorf("a batch is at least a row: %d, %d", entry.BatchRows(), entry.BatchRowsOf(3))
	}
}

// TestExpressionKeysCannotBeReadBack holds that a unique @index over an
// expression has no read of its rows (D89): an upsert cannot match a row to
// its input by the expression's columns. Its keep leaves the held row's
// column as it is, and its held read finds the one row that holds an
// input's value of the expression, the expression evaluated over the
// input's values cast to their columns' types.
func TestExpressionKeysCannotBeReadBack(t *testing.T) {
	schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-ddl-db"))
	if err != nil {
		t.Fatal(err)
	}
	tables, err := TablesOf(schema, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, table := range tables {
		if table.Type != "Category" {
			continue
		}
		key := table.UniqueKeyNamed("label")
		if key == nil || !key.Expression || key.Rows != "" || key.Conflict != "((lower(label)))" || key.Keep != "label = category.label" {
			t.Errorf("Category's key by lower(label) = %+v", key)
		}
		held := `SELECT "id", "label", "kind", "active", "sort_order", "parent_id" FROM category WHERE (lower(label)) = (SELECT (lower(label)) FROM (VALUES (CAST($1 AS TEXT))) AS category (label))`
		if key != nil && key.Held != held {
			t.Errorf("Category's key by lower(label) reads its held row by\n%s\nnot\n%s", key.Held, held)
		}
		if key != nil {
			if key.ExpressionSQL != "lower(label)" || !slices.Equal(key.ColumnTypes, []string{"TEXT"}) {
				t.Errorf("Category's expression metadata = %q %v", key.ExpressionSQL, key.ColumnTypes)
			}
			wantEval := `SELECT _ss_ord, CAST((lower(label)) AS TEXT) AS _upsert_key FROM (VALUES %s) AS category (_ss_ord, label)`
			wantRows := `WITH _ss_eval AS (SELECT _ss_ord, (lower(label)) AS _ss_key FROM (VALUES %s) AS category (_ss_ord, label)) SELECT category.id, category.label, category.kind, category.active, category.sort_order, category.parent_id, _ss_eval._ss_ord FROM _ss_eval JOIN category ON (lower(label)) = _ss_eval._ss_key`
			if key.ExprEval != wantEval {
				t.Errorf("Category ExprEval =\n%s\nwant\n%s", key.ExprEval, wantEval)
			}
			if key.ExprRows != wantRows {
				t.Errorf("Category ExprRows =\n%s\nwant\n%s", key.ExprRows, wantRows)
			}
			sqliteKey := key.SQLite()
			wantSQEval := `SELECT _ss_ord, CAST((lower(label)) AS TEXT) AS _upsert_key FROM (SELECT column1 AS _ss_ord, column2 AS label FROM (VALUES %s)) AS category`
			wantSQRows := `WITH _ss_eval AS (SELECT _ss_ord, (lower(label)) AS _ss_key FROM (SELECT column1 AS _ss_ord, column2 AS label FROM (VALUES %s)) AS category) SELECT category.id, category.label, category.kind, category.active, category.sort_order, category.parent_id, _ss_eval._ss_ord FROM _ss_eval JOIN category ON (lower(label)) = _ss_eval._ss_key`
			if sqliteKey.ExprEval != wantSQEval {
				t.Errorf("Category SQLite ExprEval =\n%s\nwant\n%s", sqliteKey.ExprEval, wantSQEval)
			}
			if sqliteKey.ExprRows != wantSQRows {
				t.Errorf("Category SQLite ExprRows =\n%s\nwant\n%s", sqliteKey.ExprRows, wantSQRows)
			}
			for name, query := range map[string]string{
				"ExprEval":       key.ExprEval,
				"ExprRows":       key.ExprRows,
				"SQLiteExprEval": sqliteKey.ExprEval,
				"SQLiteExprRows": sqliteKey.ExprRows,
			} {
				if err := CheckFormat(name, query); err != nil {
					t.Error(err)
				}
			}
		}
		return
	}
	t.Fatal("fixture-ddl-db has no Category")
}

// TestMultiColumnExpressionKeyLookup checks that a multi-column expression
// unique index emits batched expression eval and lookup SQL with each column's
// Postgres cast type in order.
func TestMultiColumnExpressionKeyLookup(t *testing.T) {
	schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-merge-db"))
	if err != nil {
		t.Fatal(err)
	}
	tables, err := TablesOf(schema, nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, table := range tables {
		if table.Type != "LabelCode" {
			continue
		}
		key := table.UniqueKeyNamed("label,code")
		if key == nil || !key.Expression {
			t.Fatalf("LabelCode has no expression key label,code: %+v", key)
		}
		if !slices.Equal(key.ColumnTypes, []string{"UUID", "TEXT"}) {
			t.Errorf("LabelCode ColumnTypes = %v, want [UUID TEXT]", key.ColumnTypes)
		}
		if !strings.Contains(key.ExprEval, "AS label_code (_ss_ord, label_id, code)") {
			t.Errorf("LabelCode ExprEval = %s", key.ExprEval)
		}
		if !strings.Contains(key.ExprRows, "JOIN label_code ON ((CAST(label_id AS text) || ':' || lower(code))) = _ss_eval._ss_key") {
			t.Errorf("LabelCode ExprRows = %s", key.ExprRows)
		}
		sq := key.SQLite()
		if !strings.Contains(sq.ExprRows, "column1 AS _ss_ord, column2 AS label_id, column3 AS code") {
			t.Errorf("LabelCode SQLite ExprRows = %s", sq.ExprRows)
		}
		return
	}
	t.Fatal("fixture-merge-db has no LabelCode")
}

// TestNearestSettingsAndTransactions holds the settings nearest's options
// set and the statements a transaction of options and a nested one run
// (D89).
func TestNearestSettingsAndTransactions(t *testing.T) {
	var options, settings []string
	for _, s := range NearestSettingsOf() {
		options = append(options, s.Option)
		settings = append(settings, s.Setting)
		if err := CheckFormat(s.Setting, s.SQL); err != nil {
			t.Error(err)
		}
	}
	if want := "efSearch iterativeScan maxScanTuples probes iterativeScan maxProbes"; strings.Join(options, " ") != want {
		t.Errorf("nearest's options = %s, want %s", strings.Join(options, " "), want)
	}
	if want := "hnsw.ef_search hnsw.iterative_scan hnsw.max_scan_tuples ivfflat.probes ivfflat.iterative_scan ivfflat.max_probes"; strings.Join(settings, " ") != want {
		t.Errorf("nearest's settings = %s, want %s", strings.Join(settings, " "), want)
	}
	if s := NearestSettingsOf()[4]; slices.Contains(s.Values, IterativeScanStrict) {
		t.Errorf("ivfflat's iterative scan takes %v; it has no strict order", s.Values)
	}
	if got := NearestSettingsOf()[0].SQL; got != "set_config('hnsw.ef_search', $%d, true)" {
		t.Errorf("ef_search is set by %q", got)
	}
	for _, tc := range []struct {
		level    string
		readOnly bool
		want     string
	}{
		{"", false, "BEGIN"},
		{Serializable, false, "BEGIN ISOLATION LEVEL SERIALIZABLE"},
		{RepeatableRead, true, "BEGIN ISOLATION LEVEL REPEATABLE READ READ ONLY"},
		{"", true, "BEGIN READ ONLY"},
	} {
		got, err := BeginTransaction(tc.level, tc.readOnly)
		if err != nil || got != tc.want {
			t.Errorf("BeginTransaction(%q, %t) = %q, %v, want %q", tc.level, tc.readOnly, got, err, tc.want)
		}
	}
	if _, err := BeginTransaction("snapshot", false); err == nil {
		t.Error("BeginTransaction takes snapshot, which is no isolation level")
	}
	if SavepointName(2) != "sp_2" || Savepoint != "SAVEPOINT %s" {
		t.Errorf("a nested transaction's savepoint is %q, begun by %q", SavepointName(2), Savepoint)
	}
}
