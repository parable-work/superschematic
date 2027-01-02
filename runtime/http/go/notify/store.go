package notify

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

	"github.com/jackc/pgx/v5/pgtype"
	"github.com/parable-work/superschematic/runtime/http/go/tenancy"
	"github.com/parable-work/superschematic/runtime/schema/go/notifications"
	"github.com/parable-work/superschematic/runtime/schema/go/rowrefs"
	"github.com/parable-work/superschematic/runtime/schema/go/sqldialect"
)

// The statements over the notifier's own tables. Their fields are the
// loader's, the same in every database, so the notifier reads and writes
// them by the columns the generated ORM's definitions name, as the
// TypeScript notifier does through its untyped repositories: a row reads
// as its fields, a UUID in base62, a date-time a time.Time, a time of day
// its HH:MM:SS text, a JSON value decoded.

// table is one of the notifier's tables.
type table struct {
	notifications.Part
	part string
}

// c is the column of field, quoted.
func (t table) c(field string) string {
	if column, ok := t.Columns[field]; ok {
		return column.Name
	}
	return `"` + field + `"`
}

// selectList reads every column as its field.
func (t table) selectList() string {
	fields := slices.Sorted(maps.Keys(t.Columns))
	out := make([]string, len(fields))
	for i, field := range fields {
		out[i] = fmt.Sprintf(`%s AS "%s"`, t.Columns[field].Name, field)
	}
	return strings.Join(out, ", ")
}

// value is v as the column of field takes it: a UUID in the database's
// form.
func (t table) value(field string, v any) any {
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

// holds reports whether the column of field can hold id: any text, or a
// UUID in either form for a UUID column. A principal whose id is no UUID
// has no row of a table that keys principals by one.
func (t table) holds(field, id string) bool {
	if column, ok := t.Columns[field]; ok && (column.UUID || column.SQLite == notifications.SQLiteUUID) {
		return rowrefs.UUIDToDB(id) != ""
	}
	return true
}

// tenant is the tenant of ctx, which a statement on t names: "" for a table
// every tenant shares, and for a context past the tenants. A context that
// names none has no row of a tenant's table, and says so.
func (t table) tenant(ctx context.Context) (string, error) {
	if t.Tenant == "" {
		return "", nil
	}
	if tc, ok := tenancy.FromContext(ctx); ok {
		return tc.TenantID(), nil
	}
	if tenancy.IsSystemBypass(ctx) {
		return "", nil
	}
	return "", fmt.Errorf("notify: the rows of %s are a tenant's, and the context names none", t.Type)
}

// where is the conditions of a statement and their values. Each condition
// is written in the dialect of the host the statement runs on (#618).
type where struct {
	t     table
	conds []func(sqlite bool) string
	args  []any
}

// cond adds a condition that is the same in every dialect.
func (w *where) cond(text string) {
	w.conds = append(w.conds, func(bool) string { return text })
}

func (t table) where() *where { return &where{t: t} }

func (w *where) arg(v any) string {
	w.args = append(w.args, v)
	return "$" + strconv.Itoa(len(w.args))
}

// eq keeps the rows whose field is v.
func (w *where) eq(field string, v any) *where {
	w.cond(fmt.Sprintf("%s = %s", w.t.c(field), w.arg(w.t.value(field, v))))
	return w
}

// ne keeps the rows whose field is not v, null among them.
func (w *where) ne(field string, v any) *where {
	w.cond(fmt.Sprintf("%s IS DISTINCT FROM %s", w.t.c(field), w.arg(w.t.value(field, v))))
	return w
}

// in keeps the rows whose field is one of values, each as eq writes it.
func (w *where) in(field string, values ...string) *where {
	list := make([]any, 0, len(values))
	for _, v := range values {
		list = append(list, w.t.value(field, v))
	}
	column, placeholder := w.t.c(field), w.arg(list)
	w.conds = append(w.conds, func(sqlite bool) string { return notifications.InList(sqlite, column, placeholder) })
	return w
}

// null keeps the rows whose field is null.
func (w *where) null(field string) *where {
	w.cond(w.t.c(field) + " IS NULL")
	return w
}

// cmp keeps the rows whose field is op v.
func (w *where) cmp(field, op string, v any) *where {
	w.cond(fmt.Sprintf("%s %s %s", w.t.c(field), op, w.arg(v)))
	return w
}

func (w *where) sql(sqlite bool) string {
	if len(w.conds) == 0 {
		return ""
	}
	conds := make([]string, len(w.conds))
	for i, cond := range w.conds {
		conds[i] = cond(sqlite)
	}
	return " WHERE " + strings.Join(conds, " AND ")
}

// find reads up to limit rows w keeps, ordered by order ("" for none).
func (n *Notifier) find(ctx context.Context, h notifications.Host, w *where, order string, limit int) ([]row, error) {
	sqlite := notifications.OnSQLite(h)
	tenant, err := w.t.tenant(ctx)
	if err != nil {
		return nil, err
	}
	if tenant != "" {
		w.cond(w.t.Tenant + " = " + w.arg(tenant))
	}
	sql := fmt.Sprintf("SELECT %s FROM %s%s", w.t.selectList(), w.t.Table, w.sql(sqlite))
	if order != "" {
		sql += " ORDER BY " + order
	}
	if limit > 0 {
		sql += " LIMIT " + strconv.Itoa(limit)
	}
	sql, args := notifications.Statement(h, sql, w.args)
	rows, err := h.Query(ctx, sql, args...)
	if err != nil {
		return nil, fmt.Errorf("notify: read %s: %w", w.t.Type, err)
	}
	out := make([]row, len(rows))
	for i, r := range rows {
		out[i] = w.t.clean(r, sqlite)
	}
	return out, nil
}

// findOne is the first row w keeps, nil for none.
func (n *Notifier) findOne(ctx context.Context, h notifications.Host, w *where, order string) (row, error) {
	rows, err := n.find(ctx, h, w, order, 1)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	return rows[0], nil
}

// byID is the row of t whose id is id, nil for none.
func (n *Notifier) byID(ctx context.Context, h notifications.Host, t table, id string) (row, error) {
	if id == "" || rowrefs.UUIDToDB(id) == "" {
		return nil, nil
	}
	return n.findOne(ctx, h, t.where().eq("id", id), "")
}

// insert writes a row of values into t and reads it back.
func (n *Notifier) insert(ctx context.Context, h notifications.Host, t table, values map[string]any) (row, error) {
	fields := slices.Sorted(maps.Keys(values))
	columns := make([]string, len(fields))
	placeholders := make([]string, len(fields))
	args := make([]any, len(fields))
	sqlite := notifications.OnSQLite(h)
	for i, field := range fields {
		columns[i] = t.c(field)
		placeholders[i] = "$" + strconv.Itoa(i+1)
		args[i] = t.arg(field, values[field], sqlite)
	}
	tenant, err := t.tenant(ctx)
	if err != nil {
		return nil, err
	}
	if tenant != "" {
		args = append(args, tenant)
		columns, placeholders = append(columns, t.Tenant), append(placeholders, "$"+strconv.Itoa(len(args)))
	}
	sql := fmt.Sprintf("INSERT INTO %s (%s) VALUES (%s) RETURNING %s", t.Table, strings.Join(columns, ", "), strings.Join(placeholders, ", "), t.selectList())
	sql, args = notifications.Statement(h, sql, args)
	rows, err := h.Query(ctx, sql, args...)
	if err != nil {
		return nil, fmt.Errorf("notify: write %s: %w", t.Type, err)
	}
	if len(rows) == 0 {
		return nil, fmt.Errorf("notify: write %s: no row came back", t.Type)
	}
	return t.clean(rows[0], sqlite), nil
}

// update sets values on the row of t whose id is id.
func (n *Notifier) update(ctx context.Context, h notifications.Host, t table, id string, values map[string]any) error {
	fields := slices.Sorted(maps.Keys(values))
	sets := make([]string, len(fields))
	args := make([]any, 0, len(fields)+1)
	sqlite := notifications.OnSQLite(h)
	for i, field := range fields {
		args = append(args, t.arg(field, values[field], sqlite))
		sets[i] = fmt.Sprintf("%s = $%d", t.c(field), i+1)
	}
	args = append(args, t.value("id", id))
	sql := fmt.Sprintf("UPDATE %s SET %s WHERE %s = $%d", t.Table, strings.Join(sets, ", "), t.c("id"), len(args))
	tenant, err := t.tenant(ctx)
	if err != nil {
		return err
	}
	if tenant != "" {
		args = append(args, tenant)
		sql += fmt.Sprintf(" AND %s = $%d", t.Tenant, len(args))
	}
	sql, args = notifications.Statement(h, sql, args)
	if _, err := h.Exec(ctx, sql, args...); err != nil {
		return fmt.Errorf("notify: write %s: %w", t.Type, err)
	}
	return nil
}

// row is a row of one of the notifier's tables, by field.
type row map[string]any

// arg is v as the column of field takes it as a statement's parameter: a
// UUID in the database's form, and on SQLite as its column holds it.
func (t table) arg(field string, v any, sqlite bool) any {
	v = t.value(field, v)
	if sqlite {
		return notifications.SQLiteArg(t.Columns[field], v)
	}
	return v
}

// clean is a row of t as the notifier reads it: a UUID in base62, a JSON
// value decoded, and on SQLite each cell first as the Postgres driver
// reads its column (notifications.SQLiteCell).
func (t table) clean(r notifications.Row, sqlite bool) row {
	if sqlite {
		read := make(notifications.Row, len(r))
		for k, v := range r {
			read[k] = notifications.SQLiteCell(t.Columns[k], v)
		}
		r = read
	}
	return clean(r)
}

// clean is a row as the notifier reads it: a UUID in base62, a JSON
// value decoded.
func clean(r notifications.Row) row {
	out := make(row, len(r))
	for k, v := range r {
		out[k] = cleanValue(v)
	}
	return out
}

func cleanValue(v any) any {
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
			out[i] = cleanValue(item)
		}
		return out
	case pgtype.Time:
		// A time of day (a Temporal.Time column), which the driver reads
		// as microseconds of the day.
		if !value.Valid {
			return nil
		}
		seconds := value.Microseconds / 1_000_000
		text := fmt.Sprintf("%02d:%02d:%02d", seconds/3600, seconds/60%60, seconds%60)
		if micros := value.Microseconds % 1_000_000; micros != 0 {
			text += strings.TrimRight(fmt.Sprintf(".%06d", micros), "0")
		}
		return text
	}
	return v
}

// str is a field of r as text, "" for null.
func (r row) str(field string) string {
	return textOf(r[field])
}

// wall is a field of r as a wall date-time's text (Temporal.LocalDateTime),
// "" for null: a TIMESTAMP, which the Postgres driver reads as a time.Time
// of its wall reading in UTC, as 2026-01-05T08:00:00, the seconds always
// and a fraction only when not zero; SQLite's text as it is.
func (r row) wall(field string) string {
	if t, ok := r[field].(time.Time); ok {
		return t.Format("2006-01-02T15:04:05.999999999")
	}
	return r.str(field)
}

// textOf is a value as text, "" for null.
func textOf(v any) string {
	switch value := v.(type) {
	case nil:
		return ""
	case string:
		return value
	case json.Number:
		return value.String()
	case float64:
		return strconv.FormatFloat(value, 'f', -1, 64)
	case time.Time:
		return sqldialect.TimeText(value)
	case fmt.Stringer:
		return value.String()
	}
	return fmt.Sprint(v)
}

// int is a field of r as a number, 0 for null.
func (r row) int(field string) int64 {
	switch value := r[field].(type) {
	case int64:
		return value
	case int32:
		return int64(value)
	case int:
		return int64(value)
	case float64:
		return int64(value)
	case json.Number:
		n, _ := value.Int64()
		return n
	case string:
		n, _ := strconv.ParseInt(value, 10, 64)
		return n
	}
	return 0
}

// time is a field of r as an instant, nil for null.
func (r row) time(field string) *time.Time {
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

// strings is a field of r as a list of text; nil for null.
func (r row) strings(field string) []string {
	return stringsOf(r[field])
}

func stringsOf(v any) []string {
	switch value := v.(type) {
	case nil:
		return nil
	case []string:
		return value
	case []any:
		out := make([]string, 0, len(value))
		for _, item := range value {
			out = append(out, textOf(item))
		}
		return out
	}
	return nil
}

// isNull reports whether field of r is null.
func (r row) isNull(field string) bool { return r[field] == nil }
