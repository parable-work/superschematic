package console

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// The console reads a table's rows, a page at a time, with the migration
// runner (`superschematic-migrate read`), since the compiler holds no
// database driver (D27): this file writes the read document's statements,
// as internal/queueops writes a queue document's, and reads what the
// runner read. The statements mask what the console shows masked in the
// database itself: a masked column's value never leaves it, only whether
// it holds one, and a history table's row image leaves out the masked
// columns' keys. A filter's value is a parameter, bound as text, and the
// columns and operations come from the table's description, so nothing a
// request carries is written into a statement.

// ReadVersion is the version of the read document the console writes and
// of the result the runner prints (runtime/migrate/README.md, "Reads").
const ReadVersion = 1

// The page a read returns: DefaultLimit rows unless the request asks for
// more, up to MaxLimit.
const (
	DefaultLimit = 50
	MaxLimit     = 500
)

// maxFilterValues bounds the values of an in or notIn filter.
const maxFilterValues = 100

// readOps are the operations of the repositories' filters (sqlutil.FilterOps)
// a read offers: those that compare a column with one value or a list of
// values, and isNull. A list column's contains and overlaps, and a filter's
// between, which is gte and lte, are not among them.
var readOps = []string{
	sqlutil.FilterEq, sqlutil.FilterNe, sqlutil.FilterIn, sqlutil.FilterNotIn, sqlutil.FilterILike,
	sqlutil.FilterGt, sqlutil.FilterGte, sqlutil.FilterLt, sqlutil.FilterLte, sqlutil.FilterIsNull,
}

// columnFilters are the operations a read may filter column c by. A masked
// column is filtered by isNull alone, as is a JSON value, a list and a
// point. A field's column takes its repository filter's operations, and
// any other column the operations its type gives.
func columnFilters(c Column, repository *sqlutil.TableModel) []string {
	isNull := func() []string {
		if c.Nullable {
			return []string{sqlutil.FilterIsNull}
		}
		return nil
	}
	if c.Masked || len(c.MaskedKeys) > 0 {
		return isNull()
	}
	if repository != nil {
		if rc := repository.Column(c.Name); rc != nil && rc.Def != nil && rc.Filter != sqlutil.FilterNone {
			switch kind := rc.Filter; {
			case kind.IsList(), kind == sqlutil.FilterJSON, kind == sqlutil.FilterPoint, kind == sqlutil.FilterBlindIndex:
				return []string{sqlutil.FilterIsNull}
			default:
				var ops []string
				for _, op := range sqlutil.FilterOps(kind) {
					if slices.Contains(readOps, op) {
						ops = append(ops, op)
					}
				}
				return ops
			}
		}
	}
	return typeFilters(c.Type, c.Nullable)
}

// typeFilters are the operations of a column of type, in either dialect's
// spelling, that is no field's: equality for any value but JSON, a list or
// bytes, the comparisons for a number or a time, ilike for text, and
// isNull for a column that may be NULL.
func typeFilters(typ string, nullable bool) []string {
	t := strings.ToUpper(strings.TrimSpace(typ))
	base, _, _ := strings.Cut(t, "(")
	base = strings.TrimSpace(base)
	var ops []string
	switch {
	case strings.HasSuffix(t, "[]"), base == "JSON", base == "JSONB", base == "BYTEA", base == "BLOB", base == "POINT", strings.HasPrefix(base, "VECTOR"):
	case slices.Contains([]string{"TEXT", "VARCHAR", "CHARACTER VARYING", "CHAR", "CITEXT"}, base):
		ops = []string{sqlutil.FilterEq, sqlutil.FilterNe, sqlutil.FilterIn, sqlutil.FilterNotIn, sqlutil.FilterILike}
	case slices.Contains([]string{"INTEGER", "INT", "INT4", "INT8", "BIGINT", "SMALLINT", "REAL", "DOUBLE PRECISION", "FLOAT8", "NUMERIC", "DECIMAL",
		"TIMESTAMPTZ", "TIMESTAMP", "TIMESTAMP WITH TIME ZONE", "TIMESTAMP WITHOUT TIME ZONE", "DATE", "INTERVAL"}, base):
		ops = []string{sqlutil.FilterEq, sqlutil.FilterNe, sqlutil.FilterGt, sqlutil.FilterGte, sqlutil.FilterLt, sqlutil.FilterLte, sqlutil.FilterIn, sqlutil.FilterNotIn}
	default:
		ops = []string{sqlutil.FilterEq, sqlutil.FilterNe, sqlutil.FilterIn, sqlutil.FilterNotIn}
	}
	if nullable {
		ops = append(ops, sqlutil.FilterIsNull)
	}
	return ops
}

// fieldType is a field's type as the schema names it: its type's name,
// and [] for a list.
func fieldType(ref ir.TypeRef) string {
	name := ref.Name
	switch {
	case ref.IsArrayOfArrays:
		name += "[][]"
	case ref.IsArray:
		name += "[]"
	}
	if ref.IsMap {
		name = "map<string, " + name + ">"
	}
	return name
}

// Filter is one condition of a read: the column, the operation and its
// value, as the request wrote it. An in or notIn's values are separated by
// commas; isNull's is true or false.
type Filter struct {
	Column string `json:"column"`
	Op     string `json:"op"`
	Value  string `json:"value"`
}

// Page is what a read asks for: the filters, the order and the page.
type Page struct {
	Filters []Filter
	// Order is the column the rows are ordered by, then by the table's
	// key; empty orders them by the key alone.
	Order  string
	Desc   bool
	Limit  int
	Offset int
}

// ParsePage reads a read's request from its query: each filter
// <column>:<op>:<value> (filter=total:gt:10, filter=note:isNull:true),
// order=<column>, desc=true, limit and offset.
func ParsePage(query url.Values) (Page, error) {
	page := Page{Order: query.Get("order"), Limit: DefaultLimit}
	for _, f := range query["filter"] {
		column, rest, ok := strings.Cut(f, ":")
		op, value, ok2 := strings.Cut(rest, ":")
		if !ok || !ok2 || column == "" || op == "" {
			return Page{}, fmt.Errorf("filter %q: want <column>:<op>:<value>", f)
		}
		page.Filters = append(page.Filters, Filter{Column: column, Op: op, Value: value})
	}
	switch d := query.Get("desc"); d {
	case "", "false":
	case "true":
		page.Desc = true
	default:
		return Page{}, fmt.Errorf("desc %q: want true or false", d)
	}
	if s := query.Get("limit"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 1 || n > MaxLimit {
			return Page{}, fmt.Errorf("limit %q: want 1 to %d", s, MaxLimit)
		}
		page.Limit = n
	}
	if s := query.Get("offset"); s != "" {
		n, err := strconv.Atoi(s)
		if err != nil || n < 0 {
			return Page{}, fmt.Errorf("offset %q: want 0 or more", s)
		}
		page.Offset = n
	}
	return page, nil
}

// readDocument is the runner's read document (migrate.ReadDocument).
type readDocument struct {
	Version int      `json:"version"`
	Service string   `json:"service"`
	Dialect string   `json:"dialect,omitempty"`
	Rows    string   `json:"rows"`
	Count   string   `json:"count,omitempty"`
	Args    []string `json:"args,omitempty"`
}

// readResult is what the runner printed for a read document
// (migrate.ReadResult).
type readResult struct {
	Version int               `json:"version"`
	Service string            `json:"service"`
	Rows    []json.RawMessage `json:"rows"`
	Total   *int64            `json:"total,omitempty"`
}

// dialect is a database's SQL dialect as the console writes its statements.
type dialect struct {
	sqlite  bool
	clauses sqlutil.Clauses
}

func dialectOf(name string) (dialect, error) {
	switch name {
	case "", "postgres":
		return dialect{clauses: sqlutil.PostgresClauses()}, nil
	case "sqlite":
		return dialect{sqlite: true, clauses: sqlutil.SQLiteClauses()}, nil
	}
	return dialect{}, fmt.Errorf("the console reads rows on Postgres and SQLite, not on %s", name)
}

// quote quotes an identifier, always, so no name a model holds is read as
// a keyword.
func quote(name string) string { return `"` + strings.ReplaceAll(name, `"`, `""`) + `"` }

// rowAlias names the table in a read's statements.
const rowAlias = "t"

// qualified is column c of the read's table.
func qualified(c string) string { return rowAlias + "." + quote(c) }

// valuesPerArray bounds the values of one JSON array a row's statement
// builds, under each dialect's limit on a function's arguments: a row is
// an array of arrays of its columns' values.
const valuesPerArray = 50

// MaskedValue is the value a read answers for a masked column that holds
// one.
var MaskedValue = json.RawMessage(`{"masked":true}`)

// Rows is a page of a table's rows, as GET .../rows answers it.
type Rows struct {
	Version  int    `json:"version"`
	Database string `json:"database"`
	Service  string `json:"service"`
	Table    string `json:"table"`

	// Columns name the values of each row, in the table's order.
	Columns []string `json:"columns"`

	// Rows are the page's rows, each its values in Columns' order: a
	// masked column's is MaskedValue, or null when it holds none, and a
	// history's row image leaves out the masked columns' keys.
	Rows [][]json.RawMessage `json:"rows"`

	// Total is how many rows the filters keep, of which Rows are the page
	// at Offset.
	Total  int64    `json:"total"`
	Offset int      `json:"offset"`
	Limit  int      `json:"limit"`
	Order  string   `json:"order,omitempty"`
	Desc   bool     `json:"desc,omitempty"`
	Filter []Filter `json:"filters"`
}

// readOf is a read of table of service on a database of dialectName: the
// read document and how to read its result.
type readOf struct {
	service string
	table   Table
	page    Page
	doc     readDocument
}

// buildRead writes the read document of page of table, a table of
// service on a database of dialectName; conditions are added to the
// page's filters as they are, for a read of a queue's messages in one
// state. It refuses a filter or an order the table's description does not
// offer.
func buildRead(service, dialectName string, table Table, page Page, conditions ...string) (*readOf, error) {
	d, err := dialectOf(dialectName)
	if err != nil {
		return nil, err
	}
	columns := map[string]Column{}
	for _, c := range table.Columns {
		columns[c.Name] = c
	}
	var args []string
	param := func(value string) int {
		args = append(args, value)
		return len(args)
	}
	where := slices.Clone(conditions)
	for _, f := range page.Filters {
		c, ok := columns[f.Column]
		if !ok {
			return nil, fmt.Errorf("table %s has no column %s", table.Name, f.Column)
		}
		if !slices.Contains(c.Filters, f.Op) {
			offered := "none"
			if len(c.Filters) > 0 {
				offered = strings.Join(c.Filters, ", ")
			}
			return nil, fmt.Errorf("column %s.%s is not filtered by %s (its filters: %s)", table.Name, c.Name, f.Op, offered)
		}
		condition, err := d.condition(c, f, param)
		if err != nil {
			return nil, err
		}
		where = append(where, condition)
	}
	var key []string
	for _, c := range table.Columns {
		if c.PrimaryKey {
			key = append(key, c.Name)
		}
	}
	direction := "ASC"
	if page.Desc {
		direction = "DESC"
	}
	var order []string
	if page.Order != "" {
		c, ok := columns[page.Order]
		if !ok || !c.Sortable {
			return nil, fmt.Errorf("table %s is not ordered by %s", table.Name, page.Order)
		}
		order = append(order, fmt.Sprintf(d.clauses.OrderTerm, qualified(c.Name), direction))
	}
	for _, k := range key {
		if k != page.Order {
			order = append(order, fmt.Sprintf(d.clauses.OrderTerm, qualified(k), direction))
		}
	}

	var values []string
	for _, c := range table.Columns {
		values = append(values, d.value(c))
	}
	array := "jsonb_build_array"
	if d.sqlite {
		array = "json_array"
	}
	var chunks []string
	for len(values) > 0 {
		n := min(len(values), valuesPerArray)
		chunks = append(chunks, array+"("+strings.Join(values[:n], ", ")+")")
		values = values[n:]
	}
	row := array + "(" + strings.Join(chunks, ", ") + ")"
	if !d.sqlite {
		row += "::text"
	}
	from := " FROM " + quote(table.Name) + " AS " + rowAlias
	filter := ""
	if len(where) > 0 {
		filter = d.clauses.Where + strings.Join(where, d.clauses.And)
	}
	rows := "SELECT " + row + from + filter
	if len(order) > 0 {
		rows += d.clauses.OrderBy + strings.Join(order, ", ")
	}
	rows += fmt.Sprintf(d.clauses.Limit, page.Limit) + fmt.Sprintf(d.clauses.Offset, page.Offset)
	doc := readDocument{
		Version: ReadVersion,
		Service: service,
		Rows:    rows,
		Count:   "SELECT count(*)" + from + filter,
		Args:    args,
	}
	if d.sqlite {
		doc.Dialect = "sqlite"
	}
	return &readOf{service: service, table: table, page: page, doc: doc}, nil
}

// value is what a row's statement reads of column c: nothing of a masked
// column but whether it holds a value, a history's row image without the
// masked columns' keys, and a value a JSON number would round (a BIGINT, a
// NUMERIC) as its text. On SQLite, bytes, which a JSON array cannot hold,
// are written as Postgres writes a bytea's, \x and hex.
func (d dialect) value(c Column) string {
	column := qualified(c.Name)
	switch {
	case c.Masked:
		return "(" + column + " IS NOT NULL)"
	case len(c.MaskedKeys) > 0 && d.sqlite:
		paths := make([]string, len(c.MaskedKeys))
		for i, k := range c.MaskedKeys {
			paths[i] = sqlutil.QuoteLiteral("$." + quote(k))
		}
		return "json_remove(" + column + ", " + strings.Join(paths, ", ") + ")"
	case len(c.MaskedKeys) > 0:
		out := "(" + column + "::jsonb"
		for _, k := range c.MaskedKeys {
			out += " - " + sqlutil.QuoteLiteral(k)
		}
		return out + ")"
	case d.sqlite:
		return "CASE WHEN typeof(" + column + ") = 'blob' THEN '\\x' || lower(hex(" + column + ")) ELSE " + column + " END"
	}
	base, _, _ := strings.Cut(strings.ToUpper(strings.TrimSpace(c.Type)), "(")
	switch strings.TrimSpace(base) {
	case "BIGINT", "INT8", "NUMERIC", "DECIMAL":
		return column + "::text"
	}
	return column
}

// condition is filter f's condition on column c; param binds a value and
// returns its parameter's number. On Postgres each value is bound as text
// and cast to the column's type, so the runner binds every value alike.
func (d dialect) condition(c Column, f Filter, param func(string) int) (string, error) {
	column := qualified(c.Name)
	value := func(v string) string {
		v = d.literal(c, v)
		if d.sqlite {
			return fmt.Sprintf(d.clauses.Placeholder, param(v))
		}
		return fmt.Sprintf("CAST($%d::text AS %s)", param(v), c.Type)
	}
	compare := func(clause string, v string) string {
		// Each clause's parameter is its last verb: write the value there.
		clause = strings.Replace(clause, "$%d", "%s", 1)
		clause = strings.Replace(clause, "?%d", "%s", 1)
		return fmt.Sprintf(clause, column, value(v))
	}
	switch f.Op {
	case sqlutil.FilterEq:
		return compare(d.clauses.Eq, f.Value), nil
	case sqlutil.FilterNe:
		return compare(d.clauses.Ne, f.Value), nil
	case sqlutil.FilterGt:
		return compare(d.clauses.Gt, f.Value), nil
	case sqlutil.FilterGte:
		return compare(d.clauses.Gte, f.Value), nil
	case sqlutil.FilterLt:
		return compare(d.clauses.Lt, f.Value), nil
	case sqlutil.FilterLte:
		return compare(d.clauses.Lte, f.Value), nil
	case sqlutil.FilterILike:
		if d.sqlite {
			return fmt.Sprintf(d.clauses.ILike, column, param(f.Value)), nil
		}
		return fmt.Sprintf(d.clauses.ILike, column+"::text", param(f.Value)), nil
	case sqlutil.FilterIn, sqlutil.FilterNotIn:
		parts := strings.Split(f.Value, ",")
		if len(parts) > maxFilterValues {
			return "", fmt.Errorf("filter %s:%s takes up to %d values; got %d", c.Name, f.Op, maxFilterValues, len(parts))
		}
		placeholders := make([]string, len(parts))
		for i, part := range parts {
			placeholders[i] = value(strings.TrimSpace(part))
		}
		clause := d.clauses.In
		if f.Op == sqlutil.FilterNotIn {
			clause = d.clauses.NoneOf
		}
		return fmt.Sprintf(clause, column, strings.Join(placeholders, ", ")), nil
	case sqlutil.FilterIsNull:
		switch f.Value {
		case "true":
			return fmt.Sprintf(d.clauses.IsNull, column), nil
		case "false":
			return fmt.Sprintf(d.clauses.IsNotNull, column), nil
		}
		return "", fmt.Errorf("filter %s:isNull takes true or false; got %q", c.Name, f.Value)
	}
	return "", fmt.Errorf("the console has no filter %s", f.Op)
}

// literal is the text a value is bound as: on SQLite, which holds a
// boolean as 0 or 1, a boolean column's true or false as 1 or 0.
func (d dialect) literal(c Column, v string) string {
	if !d.sqlite || c.FieldType != "boolean" {
		return v
	}
	switch v {
	case "true":
		return "1"
	case "false":
		return "0"
	}
	return v
}

// rows reads the runner's result of the read: each row's values, the
// masked columns' marked, and the count.
func (r *readOf) rows(database string, data []byte) (*Rows, error) {
	var result readResult
	decoder := json.NewDecoder(bytes.NewReader(data))
	if err := decoder.Decode(&result); err != nil {
		return nil, fmt.Errorf("the migration runner's read of %s: %w", r.service, err)
	}
	switch {
	case result.Version != ReadVersion:
		return nil, fmt.Errorf("the migration runner's read of %s is version %d; this console reads version %d (is the runner older than this superschematic?)", r.service, result.Version, ReadVersion)
	case result.Service != r.service:
		return nil, fmt.Errorf("the migration runner's read is of %s, not of %s", result.Service, r.service)
	case result.Total == nil:
		return nil, fmt.Errorf("the migration runner's read of %s did not count the rows", r.service)
	}
	out := &Rows{
		Version:  Version,
		Database: database,
		Service:  r.service,
		Table:    r.table.Name,
		Columns:  make([]string, len(r.table.Columns)),
		Rows:     [][]json.RawMessage{},
		Total:    *result.Total,
		Offset:   r.page.Offset,
		Limit:    r.page.Limit,
		Order:    r.page.Order,
		Desc:     r.page.Desc,
		Filter:   r.page.Filters,
	}
	if out.Filter == nil {
		out.Filter = []Filter{}
	}
	for i, c := range r.table.Columns {
		out.Columns[i] = c.Name
	}
	for n, raw := range result.Rows {
		var chunks [][]json.RawMessage
		if err := json.Unmarshal(raw, &chunks); err != nil {
			return nil, fmt.Errorf("row %d of %s: %w", n+1, r.table.Name, err)
		}
		var values []json.RawMessage
		for _, chunk := range chunks {
			values = append(values, chunk...)
		}
		if len(values) != len(r.table.Columns) {
			return nil, fmt.Errorf("row %d of %s has %d values; the table has %d columns", n+1, r.table.Name, len(values), len(r.table.Columns))
		}
		for i, c := range r.table.Columns {
			if !c.Masked {
				continue
			}
			// The statement read whether the column holds a value: true
			// or false on Postgres, 1 or 0 on SQLite.
			switch strings.TrimSpace(string(values[i])) {
			case "true", "1":
				values[i] = MaskedValue
			default:
				values[i] = json.RawMessage("null")
			}
		}
		out.Rows = append(out.Rows, values)
	}
	return out, nil
}
