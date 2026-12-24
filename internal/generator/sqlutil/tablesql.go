package sqlutil

import (
	"fmt"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
)

// TableStatements are the statements of a table on Postgres (D79), written
// here once for both ORMs: the Go ORM's repository.go and query.go carry
// them as Go format strings, and the TypeScript types' ./orm entry carries
// them as data, which the HTTP runtime's ormOf fills in the same order, so
// both run the same SQL. Each is a format string of the verbs %s and %d
// alone, filled by Go's fmt.Sprintf and by the runtime's fill, in the order
// each field's comment gives. Columns is the select list every statement
// that returns rows returns, in the table's column order.
type TableStatements struct {
	// Columns is every column, each in double quotes, joined by ", ": what
	// a read of a whole row selects and a write returns.
	Columns string
	// QualifiedColumns is every column qualified by the table, each part in
	// double quotes ("review"."title"): what FindMany and FindPage select.
	QualifiedColumns string
	// SelectColumn is one column of a selection, the column %s, unquoted,
	// qualified as QualifiedColumns qualifies it: what a read that selects
	// some columns, or includes a relation, lists (D90).
	SelectColumn string

	// GetOne reads the row whose key is $1; GetOneFields the columns %s of
	// it. GetMany reads the rows whose key is one of %s, the placeholders.
	GetOne       string
	GetOneFields string
	GetMany      string

	// Live, LiveWhere and LiveCondition leave a soft-deletable table's
	// deleted rows out: Live after a WHERE's conditions, LiveWhere as the
	// whole WHERE, and LiveCondition as one condition qualified by the
	// table. On the table of a graph member's released rows whose root is
	// soft-deletable (TableModel.LiveRoot, D139) they leave out the rows of
	// a deleted root. Empty for a table without deletedAt.
	Live          string
	LiveWhere     string
	LiveCondition string

	// FindOne reads the first row: the columns %s, the WHERE %s and the
	// ORDER BY %s. FindMany reads the columns %s, the WHERE %s, the ORDER BY
	// %s and the LIMIT and OFFSET %s. Count counts the rows of the WHERE %s.
	FindOne  string
	FindMany string
	Count    string

	// Page reads a page: the columns %s, the WHERE %s, the ORDER BY %s and
	// the limit %d, one more than the page holds. PageAfterKey is the
	// keyset of an order by the key: the comparison %s and the key's
	// placeholder %s. PageAfter is the keyset of an order by another
	// column: the column %s, the comparison %s, the column of the key's row
	// %s (its PageKey) and the key's placeholder %s twice. PageOrder orders
	// by the column %s in the direction %s, and PageTiebreak then by the key
	// in the direction %s. PageKeyExists reads whether the key $1 names a
	// row, deleted or not.
	//
	// PageAfterNulls and PageOrderNulls are the index-served keyset statement
	// and order of a column that may be null (D112), whose nulls come last in
	// either direction, in key order among themselves. PageAfterNulls reads
	// the cursor row once in a CTE (_pk) and joins three index-served branches
	// with UNION ALL: non-null rows past a non-null cursor, null rows after a
	// non-null cursor, and null rows past a null cursor, each wrapped in a
	// subquery so SQLite accepts per-branch ORDER BY and LIMIT, then wrapped
	// in an outer ORDER BY _page_sort <dir> NULLS LAST, _page_key <dir> LIMIT
	// N+1 and projected back to the requested columns. A key that names no row
	// makes _pk empty, so every branch returns zero rows and the caller's
	// PageKeyExists check reports ErrPageKey/PageKeyError.
	//
	// PageAfterNulls arguments (29 total, all %s or %d):
	//   pageKey, placeholder, pageKeyTenant,
	//   columns,
	//   columns, col, col, col, comparison, placeholder, baseAnd, order, limit,
	//   columns, col, col, baseAnd, order, limit,
	//   columns, col, col, afterKey, baseAnd, order, limit,
	//   direction, direction, limit
	//
	// PageOrderNulls takes what PageOrder takes. Postgres orders a null after
	// every value going up and before every value going down, and SQLite the
	// other way, so the order says where nulls go rather than leave it to
	// either.
	Page           string
	PageAfterKey   string
	PageAfter      string
	PageAfterNulls string
	PageOrder      string
	PageOrderNulls string
	PageTiebreak   string
	PageKeyExists  string

	// Insert inserts one row: the columns %s, their placeholders %s and the
	// columns returned %s. InsertMany inserts the rows %s, each a tuple of
	// placeholders and DEFAULT, of the columns %s first, then returns %s.
	Insert     string
	InsertMany string

	// Update sets %s on the row whose key is $%d. VersionFence follows it
	// for a write fenced on _version $%d, Live for a soft-deletable table,
	// and Returning last. UpdateMany sets %s on the rows of the WHERE %s.
	// UpdatedAt and UpdatedBy are the assignments an update stamps:
	// UpdatedAt the database's clock (StampNow), which takes no parameter
	// and which a repository fills as it fills any statement, and UpdatedBy
	// the acting user, $%d. On a table with a @fenced field, the assignments %s of Update, UpdateMany
	// and Upsert end with the bump of each fence they advance (D119,
	// TableModel.FenceBumps), which the repository that fills them adds.
	Update       string
	VersionFence string
	Returning    string
	UpdateMany   string
	UpdatedAt    string
	UpdatedBy    string

	// Upsert inserts the columns %s with the rows %s, each a tuple of
	// placeholders and DEFAULT as InsertMany's, and on a conflict on the
	// key %s (UniqueKey.Conflict) sets %s on the row it conflicts with,
	// when the WHERE %s holds: the live rows alone on a soft-deletable
	// table (LiveCondition), and, for an upsert only if changed, the rows
	// whose columns differ from the update's values (Clauses.Changed). It
	// returns each row it inserted or updated, and UpsertInserted, true for
	// a row it inserted (D89).
	Upsert string

	// SoftDelete stamps deleted_at $1 and deleted_by $2 on the live row
	// whose key is $3, or deleted_at $1 on the one whose key is $2 for a
	// table without deletedBy; SoftDeleteIfVersion fences it on _version
	// too. SoftDeleteMany stamps the rows of the WHERE %s, whose parameters
	// follow those. Each also advances a @fenced field that covers a column
	// it stamps, or that covers the row (D119). Empty for a table without
	// deletedAt.
	SoftDelete          string
	SoftDeleteIfVersion string
	SoftDeleteMany      string

	// Deleted keeps a statement that names a row by its key to a deleted
	// one, as Live keeps it to a live one: a restore (#1042, #1360) is an
	// Update that sets deleted_at and deleted_by NULL, with the own fields
	// it is given, and Deleted where an update has Live. DeletedCondition,
	// qualified, is the condition of a list of deleted rows (deletedOnly,
	// #1360): on a table that composes Tree it leaves out the rows another
	// row's delete took along, which come back with that row. Empty for a
	// table without deletedAt.
	Deleted          string
	DeletedCondition string

	// Delete removes the row whose key is $1, and DeleteIfVersion the one
	// at _version $2 too; DeleteMany the rows of the WHERE %s. On a
	// versioned table with a history actor they follow HistoryActorCTE,
	// whose $1 is the actor, so the key is $2.
	Delete          string
	DeleteIfVersion string
	DeleteMany      string

	// Version reads the _version of the live row whose key is $1, which
	// tells a fenced write's miss from a conflict.
	Version string

	// Stale and Reseal re-encrypt a table's Encrypted<T> columns under the
	// current key (D85); empty for a table without one. Stale reads the
	// key and the encrypted columns of the rows, deleted ones too, a column
	// of which another key sealed: $1 is the current key's envelope
	// prefix, a LIKE pattern, and $2 how many, in key order. Reseal sets
	// each encrypted column, in order, from $1, on the row whose key is the
	// parameter after them, when each still holds what Stale read, the
	// parameters after that: a write between the two, which sealed under
	// the current key, is left as it is. Reseal also advances a @fenced
	// field that covers an encrypted column, or that covers the row (D119).
	Stale  string
	Reseal string

	// Nearest reads the rows nearest a vector (D84): the columns %s, the
	// distance %s as _distance, the WHERE %s, the ORDER BY the distance %s
	// again, which a vector index of its metric serves, and the limit %d.
	// The distance is a vector column's NearestMetrics clause, whose
	// parameter, the vector, follows the WHERE's. Empty for a table
	// without a vector column.
	//
	// On SQLite, which has no vector type, no index and no distance (#662),
	// it is the scan the repository orders itself: the columns %s, the
	// vector column %s as _vector (NearestVector), the vector's JSON text,
	// and the WHERE %s, with no parameter of its own. The repository
	// computes each row's distance by the metric (VectorDistance), as
	// pgvector does, and keeps the k nearest, nearest first.
	Nearest string

	// Tenancy helper clauses (#923), non-empty only on a @tenantScoped table:
	// TenantColumn is ir.TenantIDColumn ("tenant_id"), TenantCondition is a
	// qualified equality predicate ("table"."tenant_id" = $%d or ?%d),
	// TenantAnd appends an unqualified tenant predicate ( AND "tenant_id" =
	// $%d or ?%d), and TenantSetLocal / TenantBypassLocal set the Postgres
	// transaction-local RLS GUCs (empty on SQLite).
	TenantColumn      string
	TenantCondition   string
	TenantAnd         string
	TenantSetLocal    string
	TenantBypassLocal string

	// Refresh and RefreshConcurrently refresh a materialized projection view
	// (#664). Empty for regular tables, plain views, and SQLite.
	Refresh             string
	RefreshConcurrently string
}

// NearestDistance is the alias Nearest selects a row's distance as, and
// NearestVector the alias SQLite's Nearest selects a row's vector as.
const (
	NearestDistance = "_distance"
	NearestVector   = "_vector"
)

// The metrics nearest orders by (D84): pgvector's cosine distance,
// Euclidean (L2) distance and negative inner product, each the operator
// class a vector index serves it with.
const (
	MetricCosine = "cosine"
	MetricL2     = "l2"
	MetricIP     = "ip"
)

// NearestMetric is a metric nearest orders by: its name, the distance of
// the vector column %s from the parameter $%d, and the operator class of
// the vector index that serves it.
type NearestMetric struct {
	Name     string
	Distance string
	Opclass  string
}

// NearestMetrics are the metrics in the order both ORMs name them, cosine
// first, the default.
func NearestMetrics() []NearestMetric {
	return []NearestMetric{
		{Name: MetricCosine, Distance: "%s <=> $%d", Opclass: "vector_cosine_ops"},
		{Name: MetricL2, Distance: "%s <-> $%d", Opclass: "vector_l2_ops"},
		{Name: MetricIP, Distance: "%s <#> $%d", Opclass: "vector_ip_ops"},
	}
}

// DefaultNearestK is the neighbours nearest reads unless told.
const DefaultNearestK = 10

// HistoryActorCTE prefixes a hard delete of a versioned table that has an
// actor column (D17, D32): it sets the transaction-local history actor
// setting, setting, to $1, which the history trigger reads the delete
// tombstone's actor from; an empty value keeps the row's own. The DELETE
// names history_actor in its USING clause so the CTE runs.
func HistoryActorCTE(setting string) string {
	return "WITH history_actor AS MATERIALIZED (\n\tSELECT set_config('" + setting + "', COALESCE($1::text, ''), true) AS _history_actor\n)\n"
}

// ClearHistoryActor empties the history actor setting after a hard delete
// in an open transaction, so a later statement in it does not record the
// same actor.
func ClearHistoryActor(setting string) string {
	return "SELECT set_config('" + setting + "', '', true)"
}

// Clauses are the parts of statements both ORMs write around a column or a
// table's statements, each a format string whose first %s is the column,
// as Qualify names it for a condition and an order and as QuoteIdentifier
// does for an assignment (D79). The Go ORM writes them into its statements
// at generation (FilterConditionsOf, ColumnStatementsOf) and the
// TypeScript types' ./orm entry carries them for the runtime to fill.
type Clauses struct {
	// Eq, Gt, Gte, Lt, Lte and ILike compare the column %s with the
	// parameter $%d; In with the placeholders %s; ListContains, ListOverlaps
	// and ListEq compare a native array column %s with an array parameter
	// $%d (@>, &&, = on Postgres; json_each/json_tree subqueries on SQLite);
	// IsNull and IsNotNull test it; Search matches one word of a search text,
	// its pattern the parameter, on the search column %s. Ne and NoneOf are
	// a filter's ne and notIn (D112): the rows Eq and In leave out, a row
	// whose column is NULL among them, which <> and NOT IN would drop.
	Eq, Ne, Gt, Gte, Lt, Lte, ILike, In, NoneOf, ListContains, ListOverlaps, ListEq, IsNull, IsNotNull, Search string
	// Exists and NotExists wrap a probe %s of the rows that point at a row.
	Exists, NotExists string
	// Set and SetNull assign the column %s in an update, Set the parameter
	// $%d. PageKey is the column %s of the row a page key names.
	Set, SetNull, PageKey string
	// Placeholder is the parameter $%d, and Default the value of a column a
	// row of a batch insert leaves unset.
	Placeholder, Default string
	// Or joins the branches of a filter's anyOf, and Group wraps a branch's
	// conditions and then the branches, %s, in parentheses (D90).
	Or, Group string
	// Where begins a WHERE of conditions joined by And. OrderBy begins an
	// ORDER BY of terms joined by ", ", each an OrderTerm: the column %s
	// and its direction %s, ASC or DESC. Limit and Offset end a FindMany:
	// the limit %d, DefaultLimit unless set, and the offset %d when there
	// is one.
	Where, And, OrderBy, OrderTerm, Limit, Offset string
	// SetExcluded assigns the column %s, in an upsert's update, the value
	// the row it would have inserted holds in the column %s, and Excluded
	// is that value. Changed is the condition of an upsert only if changed
	// (D89): the row's columns %s, each as ColumnModel.CompareAs writes it,
	// are distinct from the update's values %s. Never is the condition of
	// one whose update compares no column, which leaves every row as it is,
	// and Null the value an update that sets a column NULL compares. NotIn
	// keeps the rows whose column %s is none of the placeholders %s, as
	// nearest's excludeIds does.
	SetExcluded, Excluded, Changed, Never, Null, NotIn string
	// ListAddSet, ListAddChanged, ListAddWithinMax, ListRemoveSet,
	// ListRemoveChanged, ListPatchSet and ListPatchWithinMax update and
	// guard UUID[] list columns (PostgreSQL uuid[] arrays; SQLite JSON
	// arrays) while preserving existing element order and deduplicating
	// against the stored list (#814). Callers pass deduplicated parameter
	// lists and, for the patch clauses, subtract add from remove so the
	// remove and add lists are disjoint. Argument order is identical on
	// Postgres and SQLite:
	//   - ListAddSet:         (col, col, addParamIdx, col)
	//   - ListAddChanged:     (addParamIdx, col)
	//   - ListAddWithinMax:   (col, addParamIdx, col, maxParamIdx)
	//   - ListRemoveSet:      (col, col, removeParamIdx)
	//   - ListRemoveChanged:  (col, removeParamIdx)
	//   - ListPatchSet:       (col, col, removeParamIdx, addParamIdx, col)
	//   - ListPatchWithinMax: (col, col, removeParamIdx, addParamIdx, col, maxParamIdx)
	ListAddSet, ListAddChanged, ListAddWithinMax string
	ListRemoveSet, ListRemoveChanged             string
	ListPatchSet, ListPatchWithinMax             string
}

// PostgresClauses are the clauses on Postgres.
func PostgresClauses() Clauses {
	return Clauses{
		Eq:                 "%s = $%d",
		Ne:                 "%s IS DISTINCT FROM $%d",
		Gt:                 "%s > $%d",
		Gte:                "%s >= $%d",
		Lt:                 "%s < $%d",
		Lte:                "%s <= $%d",
		ILike:              "%s ILIKE $%d",
		In:                 "%s IN (%s)",
		NoneOf:             "(%s IN (%s)) IS NOT TRUE",
		ListContains:       "%s @> $%d",
		ListOverlaps:       "%s && $%d",
		ListEq:             "%s = $%d",
		IsNull:             "%s IS NULL",
		IsNotNull:          "%s IS NOT NULL",
		Search:             `%s ILIKE $%d ESCAPE '\'`,
		Exists:             "EXISTS (%s)",
		NotExists:          "NOT EXISTS (%s)",
		Set:                "%s = $%d",
		SetNull:            "%s = NULL",
		PageKey:            "page_key.%s",
		Placeholder:        "$%d",
		Default:            "DEFAULT",
		Or:                 " OR ",
		Group:              "(%s)",
		Where:              " WHERE ",
		And:                " AND ",
		OrderBy:            " ORDER BY ",
		OrderTerm:          "%s %s",
		Limit:              " LIMIT %d",
		Offset:             " OFFSET %d",
		SetExcluded:        "%s = EXCLUDED.%s",
		Excluded:           "EXCLUDED.%s",
		Changed:            "(%s) IS DISTINCT FROM (%s)",
		Never:              "FALSE",
		Null:               "NULL",
		NotIn:              "%s NOT IN (%s)",
		ListAddSet:         `%s = COALESCE(%s, '{}'::uuid[]) || ARRAY(SELECT _e FROM unnest($%d::uuid[]) WITH ORDINALITY AS _u(_e, _o) WHERE NOT (_e = ANY(COALESCE(%s, '{}'::uuid[]))) ORDER BY _o)`,
		ListAddChanged:     `EXISTS (SELECT 1 FROM unnest($%d::uuid[]) AS _u(_e) WHERE NOT (_e = ANY(COALESCE(%s, '{}'::uuid[]))))`,
		ListAddWithinMax:   `(cardinality(COALESCE(%s, '{}'::uuid[])) + (SELECT count(*) FROM unnest($%d::uuid[]) AS _u(_e) WHERE NOT (_e = ANY(COALESCE(%s, '{}'::uuid[]))))) <= $%d`,
		ListRemoveSet:      `%s = COALESCE(ARRAY(SELECT _e FROM unnest(COALESCE(%s, '{}'::uuid[])) WITH ORDINALITY AS _t(_e, _o) WHERE NOT (_e = ANY($%d::uuid[])) ORDER BY _o), '{}'::uuid[])`,
		ListRemoveChanged:  `COALESCE(%s, '{}'::uuid[]) && $%d::uuid[]`,
		ListPatchSet:       `%s = COALESCE(ARRAY(SELECT _e FROM unnest(COALESCE(%s, '{}'::uuid[])) WITH ORDINALITY AS _t(_e, _o) WHERE NOT (_e = ANY($%d::uuid[])) ORDER BY _o), '{}'::uuid[]) || ARRAY(SELECT _e FROM unnest($%d::uuid[]) WITH ORDINALITY AS _u(_e, _o) WHERE NOT (_e = ANY(COALESCE(%s, '{}'::uuid[]))) ORDER BY _o)`,
		ListPatchWithinMax: `(cardinality(COALESCE(%s, '{}'::uuid[])) - (SELECT count(*) FROM unnest(COALESCE(%s, '{}'::uuid[])) AS _t(_e) WHERE _e = ANY($%d::uuid[])) + (SELECT count(*) FROM unnest($%d::uuid[]) AS _u(_e) WHERE NOT (_e = ANY(COALESCE(%s, '{}'::uuid[]))))) <= $%d`,
	}
}

// SQLiteClauses are the clauses on SQLite (D116), written from Postgres's:
// a parameter is ?%d, which SQLite numbers as Postgres numbers $%d, where it
// reads $1 as a name. SQLite has no ILIKE: its LIKE folds the case of ASCII
// letters alone, and takes no escape character unless the pattern's
// condition names one, where Postgres's is a backslash unless it names
// another, so ILike and Search both name it. Default is empty: a VALUES list
// on SQLite takes no DEFAULT, so a repository there inserts a batch a row at
// a time, each row's statement listing the columns the row sets.
func SQLiteClauses() Clauses {
	c := PostgresClauses()
	for _, clause := range []*string{&c.Eq, &c.Ne, &c.Gt, &c.Gte, &c.Lt, &c.Lte, &c.Set, &c.Placeholder} {
		*clause = strings.Replace(*clause, "$%d", "?%d", 1)
	}
	c.ILike = `%s LIKE ?%d ESCAPE '\'`
	c.Search = `%s LIKE ?%d ESCAPE '\'`
	c.ListContains = `EXISTS (SELECT 1 FROM json_tree(%s) AS _r WHERE CASE WHEN _r.parent IS NULL THEN NOT EXISTS (SELECT 1 FROM json_each(?%d) AS _w WHERE NOT EXISTS (SELECT 1 FROM json_each(_r.value) AS _c WHERE _c.value = _w.value)) ELSE 0 END)`
	c.ListOverlaps = `EXISTS (SELECT 1 FROM json_each(%s) AS _a JOIN json_each(?%d) AS _b ON _a.value = _b.value)`
	c.ListEq = `EXISTS (SELECT 1 FROM json_tree(%s) AS _r JOIN json_tree(?%d) AS _w ON _r.parent IS NULL AND _w.parent IS NULL WHERE CASE WHEN _r.parent IS NULL AND _w.parent IS NULL THEN json_array_length(_r.value) = json_array_length(_w.value) AND NOT EXISTS (SELECT 1 FROM json_each(_r.value) AS _a JOIN json_each(_w.value) AS _b ON _a.key = _b.key WHERE _a.value IS NOT _b.value) ELSE 0 END)`
	c.ListAddSet = `%s = (SELECT json_group_array(_v) FROM (SELECT value AS _v FROM json_each(COALESCE(%s, '[]')) UNION ALL SELECT value AS _v FROM json_each(?%d) WHERE value NOT IN (SELECT value FROM json_each(COALESCE(%s, '[]')))))`
	c.ListAddChanged = `EXISTS (SELECT 1 FROM json_each(?%d) AS _u WHERE _u.value NOT IN (SELECT value FROM json_each(COALESCE(%s, '[]'))))`
	c.ListAddWithinMax = `(json_array_length(COALESCE(%s, '[]')) + (SELECT count(*) FROM json_each(?%d) AS _u WHERE _u.value NOT IN (SELECT value FROM json_each(COALESCE(%s, '[]'))))) <= ?%d`
	c.ListRemoveSet = `%s = COALESCE((SELECT json_group_array(_t.value) FROM json_each(COALESCE(%s, '[]')) AS _t WHERE _t.value NOT IN (SELECT value FROM json_each(?%d))), '[]')`
	c.ListRemoveChanged = `EXISTS (SELECT 1 FROM json_each(COALESCE(%s, '[]')) AS _t WHERE _t.value IN (SELECT value FROM json_each(?%d)))`
	c.ListPatchSet = `%s = (SELECT json_group_array(_v) FROM (SELECT value AS _v FROM json_each(COALESCE(%s, '[]')) WHERE value NOT IN (SELECT value FROM json_each(?%d)) UNION ALL SELECT value AS _v FROM json_each(?%d) WHERE value NOT IN (SELECT value FROM json_each(COALESCE(%s, '[]')))))`
	c.ListPatchWithinMax = `(json_array_length(COALESCE(%s, '[]')) - (SELECT count(*) FROM json_each(COALESCE(%s, '[]')) AS _t WHERE _t.value IN (SELECT value FROM json_each(?%d))) + (SELECT count(*) FROM json_each(?%d) AS _u WHERE _u.value NOT IN (SELECT value FROM json_each(COALESCE(%s, '[]'))))) <= ?%d`
	c.Default = ""
	return c
}

// JSONClauses are the conditions of a Generic.JSON column's filter
// (FilterJSON), which compare JSON values as JSONB compares them (D79):
// Eq and Ne of the column %s and its parameter $%d, In and NoneOf of the
// column %s and the list %s of its parameters, each a Value, $%d as the
// condition compares it.
type JSONClauses struct {
	Eq, Ne, In, NoneOf, Value string
}

// AllJSONClauses are the clauses by name, for the generators that carry
// them.
func (c JSONClauses) AllJSONClauses() []NamedStatement {
	return []NamedStatement{{"eq", c.Eq}, {"ne", c.Ne}, {"in", c.In}, {"noneOf", c.NoneOf}, {"value", c.Value}}
}

// PostgresJSONClauses are Postgres's: a JSONB column compares its values
// itself, so they are the Clauses of any other column.
func PostgresJSONClauses() JSONClauses {
	c := PostgresClauses()
	return JSONClauses{Eq: c.Eq, Ne: c.Ne, In: c.In, NoneOf: c.NoneOf, Value: c.Placeholder}
}

// sqliteJSONValue is the text by which SQLite compares a JSON value, %s
// (D116): every node json_tree reads of it, each its path, its type, a
// number's an integer's or a real's alike, and its atom, a real that holds
// an integer as that integer, in path order, each as a JSON array. Two
// documents whose objects list their members in another order, or that
// write a number another way, are one text, as JSONB holds them one value;
// SQL NULL is NULL.
const sqliteJSONValue = `(SELECT group_concat(json_array(fullkey, CASE WHEN type IN ('integer', 'real') THEN 'number' ELSE type END, CASE WHEN type = 'real' AND atom = CAST(atom AS INTEGER) THEN CAST(atom AS INTEGER) ELSE atom END), ',' ORDER BY fullkey) FROM json_tree(%s))`

// SQLiteJSONClauses are SQLite's (D116), which holds a JSON value as its
// text: each compares the column's value and each parameter's by
// sqliteJSONValue, so a filter keeps the rows Postgres's keeps. Ne is IS
// NOT, which keeps a NULL column as IS DISTINCT FROM does.
func SQLiteJSONClauses() JSONClauses {
	of := func(x string) string { return strings.Replace(sqliteJSONValue, "%s", x, 1) }
	column, param := of("%s"), of("?%d")
	return JSONClauses{
		Eq:     column + " = " + param,
		Ne:     column + " IS NOT " + param,
		In:     column + " IN (%s)",
		NoneOf: "(" + column + " IN (%s)) IS NOT TRUE",
		Value:  param,
	}
}

// DefaultLimit is the rows FindMany and FindPage read unless told.
const DefaultLimit = 100

// AllClauses are the clauses by name, in the order the struct declares
// them, for the generators that carry them and the tests that compare them.
func (c Clauses) AllClauses() []NamedStatement {
	return []NamedStatement{
		{"eq", c.Eq}, {"ne", c.Ne}, {"gt", c.Gt}, {"gte", c.Gte}, {"lt", c.Lt}, {"lte", c.Lte}, {"ilike", c.ILike},
		{"in", c.In}, {"noneOf", c.NoneOf},
		{"listContains", c.ListContains}, {"listOverlaps", c.ListOverlaps}, {"listEq", c.ListEq},
		{"isNull", c.IsNull}, {"isNotNull", c.IsNotNull}, {"search", c.Search},
		{"exists", c.Exists}, {"notExists", c.NotExists},
		{"set", c.Set}, {"setNull", c.SetNull}, {"pageKey", c.PageKey},
		{"placeholder", c.Placeholder}, {"default", c.Default}, {"or", c.Or}, {"group", c.Group},
		{"where", c.Where}, {"and", c.And}, {"orderBy", c.OrderBy}, {"orderTerm", c.OrderTerm},
		{"limit", c.Limit}, {"offset", c.Offset},
		{"setExcluded", c.SetExcluded}, {"excluded", c.Excluded}, {"changed", c.Changed}, {"never", c.Never}, {"null", c.Null}, {"notIn", c.NotIn},
		{"listAddSet", c.ListAddSet}, {"listAddChanged", c.ListAddChanged}, {"listAddWithinMax", c.ListAddWithinMax},
		{"listRemoveSet", c.ListRemoveSet}, {"listRemoveChanged", c.ListRemoveChanged},
		{"listPatchSet", c.ListPatchSet}, {"listPatchWithinMax", c.ListPatchWithinMax},
	}
}

// tableDialect is what a table's statements differ by between Postgres and
// SQLite: the clauses, how a numbered parameter is written, and whether the
// statements are SQLite's.
type tableDialect struct {
	clauses Clauses
	sqlite  bool
}

// param is the parameter numbered n: $n on Postgres and ?n on SQLite.
func (d tableDialect) param(n int) string {
	return fmt.Sprintf(d.clauses.Placeholder, n)
}

// numbered is the format of a parameter whose number its caller fills, $%d
// or ?%d.
func (d tableDialect) numbered() string {
	return d.clauses.Placeholder
}

// PostgresStampNow and SQLiteStampNow are the database's clock as an
// update stamps a row's updatedAt with it (StampNow).
const (
	PostgresStampNow = "statement_timestamp()"
	SQLiteStampNow   = sqliteNow
)

// StampNow is the database's clock as an update stamps a row's updatedAt
// with it, on Postgres if not sqlite: the time of the statement, the
// value an insert's default gives createdAt and updatedAt being the
// database's too, so a row's times come from one clock whatever the
// host's reads, and no update stamps a row earlier than its insert. The
// statement's time is later than every earlier statement of its
// transaction, where now() is the transaction's start, and every row one
// statement writes takes the same; SQLite's 'now' is the statement's
// already, in the form of its default, RFC 3339 in UTC to the
// millisecond.
func StampNow(sqlite bool) string {
	if sqlite {
		return SQLiteStampNow
	}
	return PostgresStampNow
}

// stampNow is StampNow in the dialect, as a statement's format writes it.
func (d tableDialect) stampNow() string {
	return strings.ReplaceAll(StampNow(d.sqlite), "%", "%%")
}

// TableStatementsOf writes the statements of table on Postgres.
func TableStatementsOf(table *TableModel) TableStatements {
	return tableStatements(table, tableDialect{clauses: PostgresClauses()})
}

// SQLiteTableStatementsOf writes the statements of table on SQLite (D116),
// from the one model Postgres's are written from, for a table
// SQLiteTableRefusal does not refuse. They are Postgres's but for these:
//
//   - A parameter is ?n.
//   - Upsert returns no UpsertInserted, since a row of SQLite holds no
//     xmax: a repository reads whether a row holds the key before the
//     statement, in the transaction that runs both, which on SQLite is the
//     one writer.
//   - On an @optimistic table, Update and Upsert's update set _version to
//     the next one themselves. SQLite's bump is an AFTER UPDATE trigger,
//     which runs after RETURNING has read the row, so the row a write
//     returned would hold the version before it; the trigger leaves an
//     update that moves _version as it is (sqlmigrate's sqliteBumpTrigger).
//
// InsertMany is as Postgres's and takes rows that set the same columns: a
// VALUES list on SQLite has no DEFAULT (SQLiteClauses).
//
// Nearest is a scan of the rows' vectors, which the repository orders by
// their distances (#662): SQLite holds a vector as its JSON text, and has
// no distance of two and no index that serves one.
//
// Upsert writes many rows a statement on SQLite as on Postgres (D89), with
// what Postgres's VALUES and returned rows give for free done by the
// repository that fills it:
//   - Each statement's rows set the same columns, since a VALUES list here
//     has no DEFAULT: a batch whose inputs set different columns is a
//     statement per set of columns, in the order the sets first appear,
//     in one transaction.
//   - A batch is TableModel.BatchRowsOf(SQLiteMaxParameters) rows, or
//     D1MaxParameters' on D1, not Postgres's MaxParameters'.
//   - Whether it inserted a row is read before the statements, in their
//     transaction, which on SQLite is the one writer: the rows that hold
//     the batch's keys, by UniqueKey.SQLiteRows over the tuples of their
//     values. A returned row whose key none held was inserted.
//   - Two inputs of one batch that hold one key are refused before it
//     runs: SQLite's upsert would update the row the first inserted,
//     where Postgres refuses to change a row twice in one statement.
//
// The assignments of its update are Clauses.SetExcluded, its comparison
// only if changed Clauses.Changed of Clauses.Excluded, and a row it leaves
// as it was is read back by UniqueKey.SQLiteRows, as on Postgres.
func SQLiteTableStatementsOf(table *TableModel) TableStatements {
	return tableStatements(table, tableDialect{clauses: SQLiteClauses(), sqlite: true})
}

// tableStatements writes the statements of table in the dialect d.
func tableStatements(table *TableModel, d tableDialect) TableStatements {
	t := table.Quoted
	key := QuoteIdentifier(table.Key)
	columns := make([]string, len(table.Columns))
	qualified := make([]string, len(table.Columns))
	for i, c := range table.Columns {
		columns[i] = quotedIdentifier(c.Name)
		qualified[i] = quotedIdentifier(table.Name) + "." + quotedIdentifier(c.Name)
	}
	list := strings.Join(columns, ", ")
	p, n := d.param, d.numbered()
	// bump moves _version in the statement itself, on SQLite, where the
	// trigger that moves it runs after RETURNING.
	bump := ""
	if d.sqlite && table.HasVersion {
		bump = ", " + VersionColumn + " = " + VersionColumn + " + 1"
	}
	s := TableStatements{
		Columns:          list,
		QualifiedColumns: strings.Join(qualified, ", "),
		SelectColumn:     quotedIdentifier(table.Name) + `."%s"`,
		GetOne:           "SELECT " + list + " FROM " + t + " WHERE " + key + " = " + p(1),
		GetOneFields:     "SELECT %s FROM " + t + " WHERE " + key + " = " + p(1),
		GetMany:          "SELECT " + list + " FROM " + t + " WHERE " + key + " IN (%s)",
		FindOne:          "SELECT %s FROM " + t + "%s%s LIMIT 1",
		FindMany:         "SELECT %s FROM " + t + "%s%s%s",
		Count:            "SELECT COUNT(*) FROM " + t + "%s",
		Page:             "SELECT %s FROM " + t + "%s%s LIMIT %d",
		PageAfterKey:     t + "." + key + " %s %s",
		PageAfter:        "(%s, " + t + "." + key + ") %s ((SELECT %s FROM " + t + " AS page_key WHERE page_key." + key + " = %s), %s)",
		PageAfterNulls: "WITH _pk AS (SELECT %s AS _v FROM " + t + " AS page_key WHERE page_key." + key + " = %s%s) " +
			"SELECT %s FROM (" +
			"SELECT * FROM (SELECT %s, %s AS _page_sort, " + t + "." + key + " AS _page_key FROM " + t + " WHERE %s IS NOT NULL AND (SELECT _v IS NOT NULL FROM _pk) AND (%s, " + t + "." + key + ") %s ((SELECT _v FROM _pk), %s)%s%s LIMIT %d) AS _v" +
			" UNION ALL " +
			"SELECT * FROM (SELECT %s, %s AS _page_sort, " + t + "." + key + " AS _page_key FROM " + t + " WHERE %s IS NULL AND (SELECT _v IS NOT NULL FROM _pk)%s%s LIMIT %d) AS _n1" +
			" UNION ALL " +
			"SELECT * FROM (SELECT %s, %s AS _page_sort, " + t + "." + key + " AS _page_key FROM " + t + " WHERE %s IS NULL AND (SELECT _v IS NULL FROM _pk) AND %s%s%s LIMIT %d) AS _n2" +
			" ORDER BY _page_sort %s NULLS LAST, _page_key %s LIMIT %d) AS " + t,
		PageOrder:      " ORDER BY %s %s",
		PageOrderNulls: " ORDER BY %s %s NULLS LAST",
		PageTiebreak:   ", " + t + "." + key + " %s",
		PageKeyExists:  "SELECT EXISTS (SELECT 1 FROM " + t + " WHERE " + t + "." + key + " = " + p(1) + ")",
		Insert:         "INSERT INTO " + t + " (%s) VALUES (%s) RETURNING %s",
		InsertMany:     "INSERT INTO " + t + " (%s) VALUES %s RETURNING %s",
		Update:         "UPDATE " + t + " SET %s" + bump + " WHERE " + key + " = " + n,
		VersionFence:   " AND " + VersionColumn + " = " + n,
		Returning:      " RETURNING " + list,
		UpdateMany:     "UPDATE " + t + " SET %s%s",
		UpdatedAt:      table.AuditQuoted(AuditUpdatedAt) + AssignmentInfix + d.stampNow(),
		UpdatedBy:      strings.Replace(d.clauses.Set, "%s", table.AuditQuoted(AuditUpdatedBy), 1),
		Version:        "SELECT " + VersionColumn + " FROM " + t + " WHERE " + key + " = " + p(1),
	}
	if table.SoftDelete {
		// The audit columns are the fields', as @column names them (D85).
		deletedAt, deletedBy := table.AuditQuoted(AuditDeletedAt), table.AuditQuoted(AuditDeletedBy)
		s.Live = " AND " + deletedAt + " IS NULL"
		s.LiveWhere = " WHERE " + deletedAt + " IS NULL"
		s.LiveCondition = t + "." + deletedAt + " IS NULL"
		s.Deleted = " AND " + deletedAt + " IS NOT NULL"
		s.DeletedCondition = t + "." + deletedAt + " IS NOT NULL"
		if with := table.deletedWith(); with != nil {
			s.DeletedCondition += " AND " + with.Qualified + " IS NULL"
		}
		s.Version += s.Live
		if table.DeletedBy {
			// The stamps, then each fence they advance (D119).
			stamps := deletedAt + " = " + p(1) + ", " + deletedBy + " = " + p(2) + table.fenced(deletedAt, deletedBy)
			s.SoftDelete = "UPDATE " + t + " SET " + stamps + " WHERE " + key + " = " + p(3) + " AND " + deletedAt + " IS NULL"
			s.SoftDeleteIfVersion = "UPDATE " + t + " SET " + stamps + " WHERE " + key + " = " + p(3) + " AND _version = " + p(4) + " AND " + deletedAt + " IS NULL"
			s.SoftDeleteMany = "UPDATE " + t + " SET " + stamps + "%s"
		} else {
			stamps := deletedAt + " = " + p(1) + table.fenced(deletedAt)
			s.SoftDelete = "UPDATE " + t + " SET " + stamps + " WHERE " + key + " = " + p(2) + " AND " + deletedAt + " IS NULL"
			s.SoftDeleteIfVersion = "UPDATE " + t + " SET " + stamps + " WHERE " + key + " = " + p(2) + " AND _version = " + p(3) + " AND " + deletedAt + " IS NULL"
			s.SoftDeleteMany = "UPDATE " + t + " SET " + stamps + "%s"
		}
	} else if table.LiveRoot != "" {
		// The released rows of a soft-deleted root (D139): every read
		// leaves them out, as a soft-deleted row's, and no write stamps
		// them.
		s.Live = " AND " + table.LiveRoot
		s.LiveWhere = " WHERE " + table.LiveRoot
		s.LiveCondition = table.LiveRoot
	}
	s.Upsert = "INSERT INTO " + t + " (%s) VALUES %s ON CONFLICT %s DO UPDATE SET %s" + bump + "%s RETURNING " + list
	if !d.sqlite {
		// xmax is 0 in the row version an insert wrote, and holds the
		// conflicting row's lock in the version an update wrote (D89).
		s.Upsert += ", (xmax = 0) AS " + UpsertInserted
	}
	s.Stale, s.Reseal = resealStatements(table, t, key, d)
	if len(table.VectorColumns()) > 0 {
		if d.sqlite {
			s.Nearest = "SELECT %s, %s AS " + NearestVector + " FROM " + t + "%s"
		} else {
			s.Nearest = "SELECT %s, %s AS " + NearestDistance + " FROM " + t + "%s ORDER BY %s LIMIT %d"
		}
	}
	if table.HistoryActor != "" && !d.sqlite {
		s.Delete = "DELETE FROM " + t + " USING history_actor WHERE " + key + " = $2"
		s.DeleteIfVersion = "DELETE FROM " + t + " USING history_actor WHERE " + key + " = $2 AND _version = $3"
		s.DeleteMany = "DELETE FROM " + t + " USING history_actor%s"
	} else {
		s.Delete = "DELETE FROM " + t + " WHERE " + key + " = " + p(1)
		s.DeleteIfVersion = "DELETE FROM " + t + " WHERE " + key + " = " + p(1) + " AND _version = " + p(2)
		s.DeleteMany = "DELETE FROM " + t + "%s"
	}
	if table.TenantScoped {
		col := table.TenantColumn
		if col == "" {
			col = ir.TenantIDColumn
		}
		s.TenantColumn = col
		s.TenantCondition = quotedIdentifier(table.Name) + "." + quotedIdentifier(col) + " = " + n
		s.TenantAnd = " AND " + quotedIdentifier(col) + " = " + n
		if !d.sqlite {
			s.TenantSetLocal = "SELECT set_config('app.tenant_id', $1, true)"
			s.TenantBypassLocal = "SELECT set_config('app.tenant_bypass', 'on', true)"
		}
	}
	if table.Materialized && !d.sqlite {
		s.Refresh = "REFRESH MATERIALIZED VIEW " + t
		s.RefreshConcurrently = "REFRESH MATERIALIZED VIEW CONCURRENTLY " + t
	}
	return s
}

// resealStatements are Stale and Reseal of table, whose name is t and key
// column key, both quoted, in the dialect d; empty for a table without an
// Encrypted<T> column. Reseal sets every encrypted column, and with them
// advances each fence they move (D119).
func resealStatements(table *TableModel, t, key string, d tableDialect) (stale, reseal string) {
	encrypted := table.EncryptedColumns()
	if len(encrypted) == 0 {
		return "", ""
	}
	var bidxCols []ColumnModel
	for _, c := range encrypted {
		if c.BlindIndex != "" {
			bidxCols = append(bidxCols, c)
		}
	}
	selected := []string{key}
	var older, sets, guards, sealed []string
	for i, c := range encrypted {
		selected = append(selected, c.Quoted)
		notCurrent := c.Quoted + " NOT LIKE " + d.param(1)
		if c.EncryptedTypeTag != "" {
			// $1 is "v1:<keyId>:%"; derive "v2:<keyId>:%" so Stale keeps its
			// 2-parameter signature across Go, TS and Rust (#661).
			notCurrent = c.Quoted + " NOT LIKE 'v2:' || SUBSTR(" + d.param(1) + ", 4)"
		}
		if c.BlindIndex != "" {
			notCurrent = "(" + notCurrent + " OR (" + c.Quoted + " IS NOT NULL AND (" + c.BlindIndexQuoted + " IS NULL OR " + c.BlindIndexQuoted + " NOT LIKE 'b1:' || SUBSTR(" + d.param(1) + ", 4))))"
		}
		older = append(older, notCurrent)
		sets = append(sets, c.Quoted+" = "+d.param(i+1))
		sealed = append(sealed, c.Quoted)
	}
	for j, c := range bidxCols {
		selected = append(selected, c.BlindIndexQuoted)
		sets = append(sets, c.BlindIndexQuoted+" = "+d.param(len(encrypted)+j+1))
	}
	keyParam := len(encrypted) + len(bidxCols) + 1
	for i, c := range encrypted {
		guards = append(guards, c.Quoted+" IS NOT DISTINCT FROM "+d.param(keyParam+1+i))
	}
	stale = "SELECT " + strings.Join(selected, ", ") + " FROM " + t + " WHERE " + strings.Join(older, " OR ") + " ORDER BY " + key + " LIMIT " + d.param(2)
	reseal = "UPDATE " + t + " SET " + strings.Join(sets, ", ") + table.fenced(sealed...) + " WHERE " + key + " = " + d.param(keyParam) + " AND " + strings.Join(guards, " AND ")
	return stale, reseal
}

// ColumnStatements are a column's parts of a table's statements: Qualified
// names it with its table, Set and SetNull assign it in an update (Set's
// $%d its value's number), PageKey is its value in the row a page key
// names, and Filter its conditions. SetExcluded assigns it, in an upsert's
// update, the value of the row the upsert would have inserted; Compared,
// CompareParam ($%d) and CompareExcluded are it, a parameter and that value
// as an upsert only if changed compares them (D89).
//
// List-update clauses (Clauses.ListAddSet, ListRemoveSet, ListPatchSet and
// their Changed/WithinMax guards) stay on Clauses directly rather than
// being pre-bound per column here: they apply only to UUID[] list columns,
// interleave multiple column references with parameter indices, and are
// consumed verbatim by Go Postgres, Go SQLite, TypeScript and Rust without
// duplicating long SQL templates on every column.
type ColumnStatements struct {
	Qualified       string
	Set             string
	SetNull         string
	PageKey         string
	Filter          FilterConditions
	SetExcluded     string
	Compared        string
	CompareParam    string
	CompareExcluded string
}

// ColumnStatementsOf writes the parts of column c of its table.
func ColumnStatementsOf(c *ColumnModel) ColumnStatements {
	clauses := PostgresClauses()
	on := func(clause string) string { return strings.Replace(clause, "%s", c.Quoted, 1) }
	compare := func(value string) string { return strings.Replace(c.CompareAs(), "%s", value, 1) }
	excluded := strings.Replace(clauses.Excluded, "%s", c.Quoted, 1)
	return ColumnStatements{
		Qualified:       c.Qualified,
		Set:             on(clauses.Set),
		SetNull:         on(clauses.SetNull),
		PageKey:         on(clauses.PageKey),
		Filter:          FilterConditionsOf(c.Qualified),
		SetExcluded:     strings.Replace(on(clauses.SetExcluded), "%s", c.Quoted, 1),
		Compared:        compare(c.Qualified),
		CompareParam:    compare(clauses.Placeholder),
		CompareExcluded: compare(excluded),
	}
}

// ReferenceProbe is the subquery of a filter on a reference: the rows of
// the source that point at the table's row, and Live, which leaves the
// source's deleted rows out, on a soft-deletable source. Exists and
// NotExists wrap it as a condition.
type ReferenceProbe struct {
	Probe     string
	Live      string
	Exists    string
	NotExists string
}

// ReferenceProbeOf is the probe of ref on table.
func ReferenceProbeOf(table *TableModel, ref Reference) ReferenceProbe {
	p := ReferenceProbe{
		Probe:     "SELECT 1 FROM " + ref.SourceTable + " WHERE " + ref.SourceTable + "." + ref.SourceColumn + " = " + table.Quoted + "." + QuoteIdentifier(table.Key),
		Exists:    PostgresClauses().Exists,
		NotExists: PostgresClauses().NotExists,
	}
	if ref.SourceSoftDelete {
		p.Live = " AND " + ref.SourceTable + "." + ref.SourceDeletedAt + " IS NULL"
	}
	return p
}

// SearchConditionOf is the condition of one word of a search on table's
// search column, a view's source's on a view (D99), or "" for a table
// without search fields.
func SearchConditionOf(table *TableModel) string {
	if !table.Search {
		return ""
	}
	return SearchCondition(table.SearchColumn)
}

// AllStatements are the table's statements by name, sorted, for the tests
// that hold the two ORMs to them.
func (s TableStatements) AllStatements() []NamedStatement {
	all := []NamedStatement{
		{"columns", s.Columns}, {"qualifiedColumns", s.QualifiedColumns}, {"selectColumn", s.SelectColumn},
		{"getOne", s.GetOne}, {"getOneFields", s.GetOneFields}, {"getMany", s.GetMany},
		{"live", s.Live}, {"liveWhere", s.LiveWhere}, {"liveCondition", s.LiveCondition},
		{"findOne", s.FindOne}, {"findMany", s.FindMany}, {"count", s.Count},
		{"page", s.Page}, {"pageAfterKey", s.PageAfterKey}, {"pageAfter", s.PageAfter}, {"pageAfterNulls", s.PageAfterNulls},
		{"pageOrder", s.PageOrder}, {"pageOrderNulls", s.PageOrderNulls}, {"pageTiebreak", s.PageTiebreak}, {"pageKeyExists", s.PageKeyExists},
		{"insert", s.Insert}, {"insertMany", s.InsertMany},
		{"update", s.Update}, {"versionFence", s.VersionFence}, {"returning", s.Returning},
		{"updateMany", s.UpdateMany}, {"updatedAt", s.UpdatedAt}, {"updatedBy", s.UpdatedBy},
		{"upsert", s.Upsert},
		{"softDelete", s.SoftDelete}, {"softDeleteIfVersion", s.SoftDeleteIfVersion}, {"softDeleteMany", s.SoftDeleteMany},
		{"deleted", s.Deleted}, {"deletedCondition", s.DeletedCondition},
		{"delete", s.Delete}, {"deleteIfVersion", s.DeleteIfVersion}, {"deleteMany", s.DeleteMany},
		{"version", s.Version}, {"nearest", s.Nearest},
		{"stale", s.Stale}, {"reseal", s.Reseal},
	}
	if s.TenantColumn != "" {
		all = append(all,
			NamedStatement{"tenantColumn", s.TenantColumn},
			NamedStatement{"tenantCondition", s.TenantCondition},
			NamedStatement{"tenantAnd", s.TenantAnd},
		)
		if s.TenantSetLocal != "" {
			all = append(all, NamedStatement{"tenantSetLocal", s.TenantSetLocal})
		}
		if s.TenantBypassLocal != "" {
			all = append(all, NamedStatement{"tenantBypassLocal", s.TenantBypassLocal})
		}
	}
	if s.Refresh != "" {
		all = append(all,
			NamedStatement{"refresh", s.Refresh},
			NamedStatement{"refreshConcurrently", s.RefreshConcurrently},
		)
	}
	return all
}

// Filled is statement, one that takes no argument, as a runtime fills it:
// each %% read as %.
func Filled(statement string) string {
	return strings.ReplaceAll(statement, "%%", "%")
}

// CheckFormat reports a statement that holds a verb other than %s, %d and
// %%, which the TypeScript runtime's fill does not read.
func CheckFormat(name, statement string) error {
	for i := 0; i < len(statement); i++ {
		if statement[i] != '%' {
			continue
		}
		if i+1 >= len(statement) || !strings.ContainsRune("sd%", rune(statement[i+1])) {
			return fmt.Errorf("sqlutil: statement %s holds %q, which is not %%s, %%d or %%%%", name, statement)
		}
		i++
	}
	return nil
}

// CheckFormats reports a statement of s with a verb the runtimes' fill
// does not read.
func (s TableStatements) CheckFormats() error {
	for _, st := range s.AllStatements() {
		if err := CheckFormat(st.Name, st.SQL); err != nil {
			return err
		}
	}
	return nil
}

// sqliteReserved are the words SQLite reads as keywords wherever a name
// may stand that QuoteIdentifier, which quotes for Postgres, leaves bare:
// a table or a column named one has no statement SQLite parses.
var sqliteReserved = map[string]bool{
	"alter": true, "autoincrement": true, "delete": true, "drop": true,
	"escape": true, "exists": true, "insert": true, "raise": true,
}

// SQLiteDurationNanoseconds returns a pure SQLite SQL expression that parses
// a canonical duration text column (e.g. "500ns", "100us", "250ms", "30s",
// "2m0s", "1h30m0.5s", "-10s") into exact signed integer nanoseconds, or NULL
// when expr is NULL. This lets SQLite range filters (gt, gte, lt, lte, between)
// compare durations numerically rather than lexicographically without requiring
// custom SQLite UDFs.
func SQLiteDurationNanoseconds(expr string) string {
	// abs strips a leading '-' sign.
	abs := "ltrim(" + expr + ", '-')"
	// afterH is the substring after 'h' when present, otherwise abs.
	afterH := "CASE WHEN instr(" + abs + ", 'h') > 0 THEN substr(" + abs + ", instr(" + abs + ", 'h') + 1) ELSE " + abs + " END"
	// afterM is the substring after 'm' when present, otherwise afterH.
	afterM := "CASE WHEN instr(" + afterH + ", 'm') > 0 THEN substr(" + afterH + ", instr(" + afterH + ", 'm') + 1) ELSE " + afterH + " END"
	hours := "(CASE WHEN instr(" + abs + ", 'h') > 0 THEN CAST(substr(" + abs + ", 1, instr(" + abs + ", 'h') - 1) AS INTEGER) * 3600000000000 ELSE 0 END)"
	mins := "(CASE WHEN instr(" + afterH + ", 'm') > 0 THEN CAST(substr(" + afterH + ", 1, instr(" + afterH + ", 'm') - 1) AS INTEGER) * 60000000000 ELSE 0 END)"
	// secBody is afterM without its trailing 's'.
	secBody := "substr(" + afterM + ", 1, length(" + afterM + ") - 1)"
	secs := "(CASE WHEN substr(" + afterM + ", -1) = 's' THEN " +
		"(CASE WHEN instr(" + secBody + ", '.') > 0 THEN " +
		"CAST(substr(" + secBody + ", 1, instr(" + secBody + ", '.') - 1) AS INTEGER) * 1000000000 + " +
		"CAST(substr(substr(" + secBody + ", instr(" + secBody + ", '.') + 1) || '000000000', 1, 9) AS INTEGER) " +
		"ELSE CAST(" + secBody + " AS INTEGER) * 1000000000 END) " +
		"ELSE 0 END)"
	return "(CASE WHEN " + expr + " IS NULL THEN NULL " +
		"WHEN substr(" + expr + ", -2) = 'ns' THEN CAST(substr(" + expr + ", 1, length(" + expr + ") - 2) AS INTEGER) " +
		"WHEN substr(" + expr + ", -2) = 'us' THEN CAST(substr(" + expr + ", 1, length(" + expr + ") - 2) AS INTEGER) * 1000 " +
		"WHEN substr(" + expr + ", -2) = 'ms' THEN CAST(substr(" + expr + ", 1, length(" + expr + ") - 2) AS INTEGER) * 1000000 " +
		"ELSE (CASE WHEN substr(" + expr + ", 1, 1) = '-' THEN -1 ELSE 1 END) * (" + hours + " + " + mins + " + " + secs + ") END)"
}

// SQLiteTableRefusal says why table has no repository on SQLite (D116), or
// is "" when it has one. The SQLite DDL refuses, for the whole service, a
// projection and a column SQLite has no storage for (sqlmigrate),
// so a table that reaches here is one its DDL holds; what is left is a name
// SQLite reserves and the statements leave bare, or a type SQLite has no
// storage for.
func SQLiteTableRefusal(table *TableModel) string {
	if sqliteReserved[strings.ToLower(table.Name)] && QuoteIdentifier(table.Name) == table.Name {
		return fmt.Sprintf("its table is named %s, a word SQLite reserves, which the repository's statements leave unquoted", table.Name)
	}
	for _, c := range table.Columns {
		if sqliteReserved[strings.ToLower(c.Name)] && QuoteIdentifier(c.Name) == c.Name {
			return fmt.Sprintf("its column %s is named for a word SQLite reserves, which the repository's statements leave unquoted", c.Name)
		}
		if IsBinaryType(c.SQLType()) {
			continue
		}
		if reason := SQLiteQueueRefusal(c.SQLType()); reason != "" {
			return fmt.Sprintf("its column %s %s", c.Name, reason)
		}
	}
	return ""
}
