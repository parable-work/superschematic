package orchestration

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/parable-work/superschematic/runtime/schema/go/notifications"
	"github.com/parable-work/superschematic/runtime/schema/go/rowrefs"
)

// The statements over the orchestration's own tables. Their fields are
// the loader's, the same in every database, so the inbound path and the
// dispatcher read them by the columns the generated ORM's definitions
// name, as the notifier reads its own (D190): a row reads as its fields,
// a UUID in base62, a date-time a time.Time, a JSON value decoded.

// Statements is what a statement runs on: a Host, or a host in a
// transaction of it.
type Statements interface {
	Query(ctx context.Context, sql string, args ...any) ([]notifications.Row, error)
	Exec(ctx context.Context, sql string, args ...any) (int64, error)
}

// Table is one of the orchestration's tables, a part.
type Table struct {
	notifications.Part

	// ResolveTenant supplies the tenant of a statement on a tenant's table.
	// Only an explicit bypass permits an empty id. Shared tables need no resolver.
	ResolveTenant func(context.Context) (id string, bypass bool) `json:"-"`

	// DecodeValue translates driver-specific cells, such as a time of day.
	DecodeValue func(any) any `json:"-"`
}

// TenantID is the tenant a statement on t must name, or "" for a shared
// table or a system operation past the tenants.
func (t Table) TenantID(ctx context.Context) (string, error) {
	if t.Tenant == "" {
		return "", nil
	}
	if t.ResolveTenant != nil {
		if id, bypass := t.ResolveTenant(ctx); id != "" || bypass {
			return id, nil
		}
	}
	return "", fmt.Errorf("orchestration: the rows of %s are a tenant's, and the context names none", t.Type)
}

// C is the column of field, quoted.
func (t Table) C(field string) string {
	if column, ok := t.Columns[field]; ok {
		return column.Name
	}
	return `"` + field + `"`
}

// Has reports whether the table has field.
func (t Table) Has(field string) bool {
	_, ok := t.Columns[field]
	return ok
}

// selectList reads the requested columns as their fields, by default all.
func (t Table) selectList(fields []string) string {
	if len(fields) == 0 {
		fields = slices.Sorted(maps.Keys(t.Columns))
	}
	out := make([]string, len(fields))
	for i, field := range fields {
		out[i] = fmt.Sprintf(`%s AS "%s"`, t.Columns[field].Name, field)
	}
	return strings.Join(out, ", ")
}

// Value is v as the column of field takes it: a UUID in the database's
// form, "" as null for a UUID.
func (t Table) Value(field string, v any) any {
	if column, ok := t.Columns[field]; ok && (column.UUID || column.SQLite == notifications.SQLiteUUID) {
		if s, ok := v.(string); ok {
			if s == "" {
				return nil
			}
			if id := rowrefs.UUIDToDB(s); id != "" {
				return id
			}
		}
	}
	return v
}

// Holds reports whether the column of field can hold id: any text, or a
// UUID in either form for a UUID column.
func (t Table) Holds(field, id string) bool {
	if column, ok := t.Columns[field]; ok && (column.UUID || column.SQLite == notifications.SQLiteUUID) {
		return rowrefs.UUIDToDB(id) != ""
	}
	return true
}

// Where is the conditions of a statement and their values. Each condition
// is written in the dialect of the host the statement runs on (#618).
type Where struct {
	t     Table
	conds []func(sqlite bool) string
	args  []any
}

// cond adds a condition that is the same in every dialect.
func (w *Where) cond(text string) {
	w.conds = append(w.conds, func(bool) string { return text })
}

// Where starts the conditions of a statement over t.
func (t Table) Where() *Where { return &Where{t: t} }

func (w *Where) arg(v any) string {
	w.args = append(w.args, v)
	return "$" + strconv.Itoa(len(w.args))
}

// Eq keeps the rows whose field is v.
func (w *Where) Eq(field string, v any) *Where {
	w.cond(fmt.Sprintf("%s = %s", w.t.C(field), w.arg(w.t.Value(field, v))))
	return w
}

// Ne keeps the rows whose field differs from v, including null for non-null v.
func (w *Where) Ne(field string, v any) *Where {
	w.cond(fmt.Sprintf("%s IS DISTINCT FROM %s", w.t.C(field), w.arg(w.t.Value(field, v))))
	return w
}

// In keeps the rows whose field is one of values, each as Eq writes it.
func (w *Where) In(field string, values ...string) *Where {
	var list any = values
	if c := w.t.Columns[field]; c.UUID || c.SQLite == notifications.SQLiteUUID {
		ids := make([]any, len(values))
		for i, value := range values {
			ids[i] = w.t.Value(field, value)
		}
		list = ids
	}
	column, placeholder := w.t.C(field), w.arg(list)
	w.conds = append(w.conds, func(sqlite bool) string { return notifications.InList(sqlite, column, placeholder) })
	return w
}

// Null keeps the rows whose field is null, NotNull those whose field is
// not.
func (w *Where) Null(field string) *Where {
	w.cond(w.t.C(field) + " IS NULL")
	return w
}

func (w *Where) NotNull(field string) *Where {
	w.cond(w.t.C(field) + " IS NOT NULL")
	return w
}

// Cmp keeps the rows whose field is op v.
func (w *Where) Cmp(field, op string, v any) *Where {
	w.cond(fmt.Sprintf("%s %s %s", w.t.C(field), op, w.arg(v)))
	return w
}

func (w *Where) sql(sqlite bool) string {
	if len(w.conds) == 0 {
		return ""
	}
	conds := make([]string, len(w.conds))
	for i, cond := range w.conds {
		conds[i] = cond(sqlite)
	}
	return " WHERE " + strings.Join(conds, " AND ")
}

// scoped appends a tenant predicate for this statement only. A caller may
// reuse the same conditions across requests or transactions.
func (w *Where) scoped(ctx context.Context) (*Where, error) {
	tenant, err := w.t.TenantID(ctx)
	if err != nil {
		return nil, err
	}
	if tenant == "" {
		return w, nil
	}
	q := *w
	q.conds = slices.Clip(w.conds)
	q.args = slices.Clip(w.args)
	q.cond(q.t.Tenant + " = " + q.arg(tenant))
	return &q, nil
}

// Find reads up to limit rows w keeps (none for no limit), ordered by
// order, fields and DESC as SQL names them ("" for none).
func Find(ctx context.Context, h Statements, w *Where, order string, limit int) ([]Row, error) {
	return FindWithOffset(ctx, h, w, order, limit, 0)
}

// FindWithOffset reads up to limit rows w keeps after offset (none for no
// limit or no offset), ordered by order, fields and DESC as SQL names them
// ("" for none).
func FindWithOffset(ctx context.Context, h Statements, w *Where, order string, limit, offset int) ([]Row, error) {
	return find(ctx, h, w, order, limit, offset, nil, false)
}

func find(ctx context.Context, h Statements, w *Where, order string, limit, offset int, fields []string, forUpdate bool) ([]Row, error) {
	w, err := w.scoped(ctx)
	if err != nil {
		return nil, err
	}
	for _, field := range fields {
		if !w.t.Has(field) {
			return nil, fmt.Errorf("orchestration: read %s: unknown field %q", w.t.Type, field)
		}
	}
	sqlite := notifications.OnSQLite(h)
	sql := fmt.Sprintf("SELECT %s FROM %s%s", w.t.selectList(fields), w.t.Table, w.sql(sqlite))
	if order != "" {
		sql += " ORDER BY " + order
	}
	if limit > 0 {
		sql += " LIMIT " + strconv.Itoa(limit)
	} else if offset > 0 && sqlite {
		// SQLite accepts OFFSET only after a LIMIT clause.
		sql += " LIMIT -1"
	}
	if offset > 0 {
		sql += " OFFSET " + strconv.Itoa(offset)
	}
	if forUpdate && !sqlite {
		sql += " FOR UPDATE"
	}
	return w.t.query(ctx, h, "read", sql, w.args)
}

func (t Table) query(ctx context.Context, h Statements, action, sql string, args []any) ([]Row, error) {
	sql, args = notifications.Statement(h, sql, args)
	rows, err := h.Query(ctx, sql, args...)
	if err != nil {
		return nil, fmt.Errorf("orchestration: %s %s: %w", action, t.Type, err)
	}
	sqlite := notifications.OnSQLite(h)
	out := make([]Row, len(rows))
	for i, r := range rows {
		out[i] = t.clean(r, sqlite)
	}
	return out, nil
}

// FindOne is the first row w keeps, nil for none.
func FindOne(ctx context.Context, h Statements, w *Where, order string) (Row, error) {
	rows, err := Find(ctx, h, w, order, 1)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	return rows[0], nil
}

// ByID is the row of t whose id is id, nil for none.
func ByID(ctx context.Context, h Statements, t Table, id string) (Row, error) {
	if id == "" || !t.Holds("id", id) {
		return nil, nil
	}
	return FindOne(ctx, h, t.Where().Eq("id", id), "")
}

// writeColumns keeps the tenant column under the store's control.
// SQLite compares even quoted column names without regard to case.
func (t Table) writeColumns(fields []string) ([]string, error) {
	columns := make([]string, len(fields))
	for i, field := range fields {
		columns[i] = t.C(field)
		if t.Tenant != "" && strings.EqualFold(strings.Trim(columns[i], `"`), strings.Trim(t.Tenant, `"`)) {
			return nil, fmt.Errorf("orchestration: write %s: cannot set the tenant column", t.Type)
		}
	}
	return columns, nil
}

// Insert writes a row of values into t and reads it back.
func Insert(ctx context.Context, h Statements, t Table, values map[string]any) (Row, error) {
	tenant, err := t.TenantID(ctx)
	if err != nil {
		return nil, err
	}
	fields := slices.Sorted(maps.Keys(values))
	columns, err := t.writeColumns(fields)
	if err != nil {
		return nil, err
	}
	placeholders := make([]string, len(fields))
	args := make([]any, len(fields))
	sqlite := notifications.OnSQLite(h)
	for i, field := range fields {
		placeholders[i] = "$" + strconv.Itoa(i+1)
		args[i] = t.arg(field, values[field], sqlite)
	}
	if tenant != "" {
		args = append(args, tenant)
		columns = append(columns, t.Tenant)
		placeholders = append(placeholders, "$"+strconv.Itoa(len(args)))
	}
	sql := fmt.Sprintf("INSERT INTO %s (%s) VALUES (%s) RETURNING %s", t.Table, strings.Join(columns, ", "), strings.Join(placeholders, ", "), t.selectList(nil))
	rows, err := t.query(ctx, h, "write", sql, args)
	if err != nil {
		return nil, err
	}
	if len(rows) == 0 {
		return nil, fmt.Errorf("orchestration: write %s: no row came back", t.Type)
	}
	return rows[0], nil
}

func updateStatement(ctx context.Context, h Statements, w *Where, values map[string]any) (string, []any, error) {
	t := w.t
	fields := slices.Sorted(maps.Keys(values))
	sets, err := t.writeColumns(fields)
	if err != nil {
		return "", nil, err
	}
	// The conditions' placeholders come first, then the assignments
	// and finally the tenant. Leave the caller's conditions unchanged.
	stmt := *w
	stmt.args = make([]any, 0, len(w.args)+len(fields))
	stmt.args = append(stmt.args, w.args...)
	sqlite := notifications.OnSQLite(h)
	for i, field := range fields {
		sets[i] += " = " + stmt.arg(t.arg(field, values[field], sqlite))
	}
	q, err := stmt.scoped(ctx)
	if err != nil {
		return "", nil, err
	}
	sql := fmt.Sprintf("UPDATE %s SET %s%s", t.Table, strings.Join(sets, ", "), q.sql(sqlite))
	return sql, q.args, nil
}

// Update sets values on the rows w keeps and returns how many it set.
func Update(ctx context.Context, h Statements, w *Where, values map[string]any) (int64, error) {
	sql, args, err := updateStatement(ctx, h, w, values)
	if err != nil {
		return 0, err
	}
	sql, args = notifications.Statement(h, sql, args)
	n, err := h.Exec(ctx, sql, args...)
	if err != nil {
		return 0, fmt.Errorf("orchestration: write %s: %w", w.t.Type, err)
	}
	return n, nil
}

// UpdateReturning sets values and reads exactly the rows the statement changed.
func UpdateReturning(ctx context.Context, h Statements, w *Where, values map[string]any) ([]Row, error) {
	sql, args, err := updateStatement(ctx, h, w, values)
	if err != nil {
		return nil, err
	}
	return w.t.query(ctx, h, "write", sql+" RETURNING "+w.t.selectList(nil), args)
}

// UpdateID sets values on the row of t whose id is id and reads it back,
// nil when there is none.
func UpdateID(ctx context.Context, h Statements, t Table, id string, values map[string]any) (Row, error) {
	if _, err := Update(ctx, h, t.Where().Eq("id", id), values); err != nil {
		return nil, err
	}
	return ByID(ctx, h, t, id)
}

// Row is a row of one of the orchestration's tables, or of a repository's
// JSON, by field.
type Row map[string]any

// arg is v as the column of field takes it as a statement's parameter: a
// UUID in the database's form, and on SQLite as its column holds it.
func (t Table) arg(field string, v any, sqlite bool) any {
	v = t.Value(field, v)
	if sqlite {
		return notifications.SQLiteArg(t.Columns[field], v)
	}
	return v
}

// clean is a row of t as the orchestration reads it, on SQLite each cell
// first as the Postgres driver reads its column (notifications.SQLiteCell).
func (t Table) clean(r map[string]any, sqlite bool) Row {
	out := make(Row, len(r))
	for k, v := range r {
		if sqlite {
			v = notifications.SQLiteCell(t.Columns[k], v)
		}
		out[k] = t.cleanValue(v)
	}
	return out
}

// Clean is a row as the orchestration reads it: a UUID in base62, a JSON
// value decoded.
func Clean(r map[string]any) Row {
	return Table{}.clean(r, false)
}

func (t Table) cleanValue(v any) any {
	switch value := v.(type) {
	case [16]byte:
		b := value[:]
		return rowrefs.UUIDFromDB(fmt.Sprintf("%s-%s-%s-%s-%s", hex.EncodeToString(b[0:4]), hex.EncodeToString(b[4:6]), hex.EncodeToString(b[6:8]), hex.EncodeToString(b[8:10]), hex.EncodeToString(b[10:16])))
	case []byte:
		var decoded any
		if json.Unmarshal(value, &decoded) == nil {
			return decoded
		}
		return string(value)
	case []any:
		out := make([]any, len(value))
		for i, item := range value {
			out[i] = t.cleanValue(item)
		}
		return out
	}
	if t.DecodeValue != nil {
		return t.DecodeValue(v)
	}
	return v
}

// Str is a field of r as text, "" for null.
func (r Row) Str(field string) string {
	return TextOf(r[field])
}

// Wall reads a local date-time without shifting its wall clock to UTC.
// PostgreSQL timestamps always include seconds and any non-zero fraction.
// SQLite already returns the local date-time as text.
func (r Row) Wall(field string) string {
	if t, ok := r[field].(time.Time); ok {
		return t.Format("2006-01-02T15:04:05.999999999")
	}
	return r.Str(field)
}

// TextOf is a value as text, "" for null.
func TextOf(v any) string {
	switch value := v.(type) {
	case nil:
		return ""
	case string:
		return value
	case json.Number:
		return value.String()
	case float64:
		return strconv.FormatFloat(value, 'f', -1, 64)
	case bool:
		return strconv.FormatBool(value)
	case time.Time:
		return value.UTC().Format("2006-01-02T15:04:05.000Z")
	case fmt.Stringer:
		return value.String()
	}
	return fmt.Sprint(v)
}

// Int is a field of r as a number, 0 for null.
func (r Row) Int(field string) int64 {
	return IntOf(r[field])
}

// IntOf is a value as a number, 0 for null or none.
func IntOf(v any) int64 {
	switch value := v.(type) {
	case int64:
		return value
	case int32:
		return int64(value)
	case int:
		return int64(value)
	case float64:
		return int64(value)
	case json.Number:
		if n, err := value.Int64(); err == nil {
			return n
		}
		f, _ := value.Float64()
		return int64(f)
	case string:
		n, _ := strconv.ParseInt(value, 10, 64)
		return n
	}
	return 0
}

// Float is a field of r as a number, 0 for null.
func (r Row) Float(field string) float64 {
	switch value := r[field].(type) {
	case float64:
		return value
	case json.Number:
		f, _ := value.Float64()
		return f
	}
	return float64(r.Int(field))
}

// Bool is a field of r as a boolean, false for null.
func (r Row) Bool(field string) bool {
	b, _ := r[field].(bool)
	return b
}

// Time is a field of r as an instant, nil for null.
func (r Row) Time(field string) *time.Time {
	switch value := r[field].(type) {
	case time.Time:
		return &value
	case string:
		if t, err := time.Parse(time.RFC3339Nano, value); err == nil {
			return &t
		}
	}
	return nil
}

// Strings is a field of r as a list of text; nil for null.
func (r Row) Strings(field string) []string {
	return StringsOf(r[field])
}

// StringsOf is a value as a list of text; nil for null.
func StringsOf(v any) []string {
	switch value := v.(type) {
	case nil:
		return nil
	case []string:
		return value
	case []any:
		out := make([]string, 0, len(value))
		for _, item := range value {
			out = append(out, TextOf(item))
		}
		return out
	}
	return nil
}

// IsNull reports whether field of r is null.
func (r Row) IsNull(field string) bool { return r[field] == nil }

// Object is a field of r as a JSON object; nil for null or another value.
func (r Row) Object(field string) map[string]any {
	m, _ := r[field].(map[string]any)
	return m
}
