package mcp

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"

	"github.com/google/uuid"

	"github.com/parable-work/superschematic/runtime/http/go/internal/sqldialect"
	"github.com/parable-work/superschematic/runtime/http/go/tenancy"
	"github.com/parable-work/superschematic/runtime/schema/go/rowrefs"
)

// The durable task and event sets (SEP-2663, SEP-3415) keep their state in
// the tables the loader expands from @mcpTasks and @mcpEvents (#1106): the
// fields of each part are the same in every database and every language,
// so the stores read and write them by statements over the columns the
// build names, through a database/sql handle, as the idempotency keys
// (D140) and the identity store do. A statement is written once, with ?
// placeholders, and numbered for Postgres. A time is the store's clock,
// to the millisecond: a TIMESTAMPTZ on Postgres, and on SQLite the RFC
// 3339 text its schema's defaults write, which orders as text. A UUID is
// its hyphenated text in the database and its base62 form on the wire.

// Dialect is the SQL a durable store writes.
type Dialect int

const (
	// Postgres numbers its placeholders and holds times as TIMESTAMPTZ.
	Postgres Dialect = iota
	// SQLite takes ? placeholders and holds times as RFC 3339 text.
	SQLite
)

// EventsNotifyChannel is the Postgres channel a durable event set notifies
// on when it appends to the @mcpEvents("log") table, with the appended
// row's seq as the payload's text, so a replica's events/stream wakes for
// another replica's event (#1106). Every runtime uses the same channel.
const EventsNotifyChannel = "superschematic_mcp_events"

// sqlTable is one of the expanded tables: its name and its columns by
// field, each quoted, and its tenant column, quoted, when tenancy scopes
// it (#1166), empty for a table of the deployment.
type sqlTable struct {
	name    string
	columns map[string]string
	tenant  string
}

// scopedBy is t with tenant, the column of the tenant a row belongs to,
// unquoted; t as it is for none.
func (t sqlTable) scopedBy(tenant string) sqlTable {
	if tenant != "" {
		t.tenant = sqldialect.QuoteIdent(tenant)
	}
	return t
}

// ErrNoTenant refuses a statement on an event or a task table tenancy
// scopes when its context carries no tenant (#1166, #1269), as a
// repository refuses one.
var ErrNoTenant = errors.New("mcp: no tenant context: the MCP tables are a tenant's")

// tenantOf is the tenant a statement on t names: the tenant of ctx, the
// request's or the one a worker restored, for a table tenancy scopes;
// "" for one it does not. ErrNoTenant when t is a tenant's and ctx carries
// none.
func (t sqlTable) tenantOf(ctx context.Context) (string, error) {
	if t.tenant == "" {
		return "", nil
	}
	tc, ok := tenancy.FromContext(ctx)
	if !ok || tc.IsZero() {
		return "", ErrNoTenant
	}
	return tc.TenantID(), nil
}

// where is the condition that keeps a statement on t to tenant, with its
// argument, leading " AND "; none for a table tenancy does not scope.
func (t sqlTable) where(tenant string) (string, []any) {
	if t.tenant == "" {
		return "", nil
	}
	return " AND " + t.tenant + " = ?", []any{tenant}
}

// newSQLTable is the table name with columns, by field; a field the map
// does not name is its snake_case, as sqlgen names a column.
func newSQLTable(name string, columns map[string]string, fields ...string) sqlTable {
	t := sqlTable{name: sqldialect.QuoteIdent(name), columns: map[string]string{}}
	for _, field := range fields {
		column := columns[field]
		if column == "" {
			column = snakeCase(field)
		}
		t.columns[field] = sqldialect.QuoteIdent(column)
	}
	return t
}

// c is the quoted column of field.
func (t sqlTable) c(field string) string {
	if column, ok := t.columns[field]; ok {
		return column
	}
	return sqldialect.QuoteIdent(snakeCase(field))
}

// snakeCase is field as sqlgen names its column: callerSubject is
// caller_subject.
func snakeCase(field string) string {
	var b strings.Builder
	for i, r := range field {
		if unicode.IsUpper(r) {
			if i > 0 {
				b.WriteByte('_')
			}
			b.WriteRune(unicode.ToLower(r))
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// sqlStore is what both stores run their statements through.
type sqlStore struct {
	db      *sql.DB
	dialect Dialect
	now     func() time.Time
}

// querier is a handle or a transaction.
type querier interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// bind writes a statement's ? placeholders as the dialect numbers them.
func (s sqlStore) bind(query string) string {
	if s.dialect == Postgres {
		return sqldialect.NumberPlaceholders(query)
	}
	return query
}

func (s sqlStore) exec(ctx context.Context, q querier, query string, args ...any) (int64, error) {
	result, err := q.ExecContext(ctx, s.bind(query), args...)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

func (s sqlStore) query(ctx context.Context, q querier, query string, args ...any) (*sql.Rows, error) {
	return q.QueryContext(ctx, s.bind(query), args...)
}

func (s sqlStore) queryRow(ctx context.Context, q querier, query string, args ...any) *sql.Row {
	return q.QueryRowContext(ctx, s.bind(query), args...)
}

// within runs fn against the database: on Postgres, when scoped (a
// statement on a table tenancy scopes), in a transaction that sets
// tenant for row-level security, or with an empty tenant the bypass of a
// sweep across tenants, as the ORM sets them (#1166); otherwise on the
// handle.
func (s sqlStore) within(ctx context.Context, scoped bool, tenant string, fn func(q querier) error) error {
	if !scoped || s.dialect != Postgres {
		return fn(s.db)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer rollback(tx)
	if err := setTenant(ctx, tx, tenant); err != nil {
		return err
	}
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// setTenant sets tenant, or with an empty one the bypass, for the rest of
// the Postgres transaction tx.
func setTenant(ctx context.Context, tx querier, tenant string) error {
	var err error
	if tenant != "" {
		_, err = tx.ExecContext(ctx, "SELECT set_config('app.tenant_id', $1, true)", tenant)
	} else {
		_, err = tx.ExecContext(ctx, "SELECT set_config('app.tenant_bypass', 'on', true)")
	}
	if err != nil {
		return fmt.Errorf("mcp: set the tenant: %w", err)
	}
	return nil
}

// clock is the store's time now, in UTC, to the millisecond both dialects
// hold.
func (s sqlStore) clock() time.Time {
	return s.now().UTC().Truncate(time.Millisecond)
}

// at is t as a statement's parameter in the dialect.
func (s sqlStore) at(t time.Time) any { return atIn(s.dialect, t) }

// jsonArg is v's JSON text as a parameter: null for nil.
func jsonArg(v any) any {
	if v == nil {
		return nil
	}
	if raw, ok := v.(json.RawMessage); ok {
		return string(raw)
	}
	data, err := json.Marshal(v)
	if err != nil {
		return nil
	}
	return string(data)
}

// forUpdate locks the rows a statement reads in its transaction, on
// Postgres; SQLite's transaction holds the database.
func (s sqlStore) forUpdate() string {
	if s.dialect == Postgres {
		return " FOR UPDATE"
	}
	return ""
}

// timeOf reads a time cell: a time.Time from Postgres, RFC 3339 text from
// SQLite.
func timeOf(cell any) time.Time {
	switch v := cell.(type) {
	case time.Time:
		return v.UTC()
	case string:
		return parseTimeText(v)
	case []byte:
		return parseTimeText(string(v))
	}
	return time.Time{}
}

func parseTimeText(text string) time.Time {
	for _, layout := range []string{time.RFC3339Nano, "2006-01-02 15:04:05.999999999Z07:00", "2006-01-02 15:04:05.999999999", "2006-01-02T15:04:05.999999999"} {
		if t, err := time.Parse(layout, text); err == nil {
			return t.UTC()
		}
	}
	return time.Time{}
}

// textOf reads a text cell, "" for null.
func textOf(cell any) string {
	switch v := cell.(type) {
	case string:
		return v
	case []byte:
		return string(v)
	case nil:
		return ""
	}
	return fmt.Sprint(cell)
}

// jsonOf decodes a JSON cell, nil for null.
func jsonOf(cell any) (any, error) {
	var data []byte
	switch v := cell.(type) {
	case nil:
		return nil, nil
	case string:
		data = []byte(v)
	case []byte:
		data = v
	default:
		return cell, nil
	}
	if len(data) == 0 {
		return nil, nil
	}
	var out any
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// int64Of reads an integer cell.
func int64Of(cell any) int64 {
	switch v := cell.(type) {
	case int64:
		return v
	case int32:
		return int64(v)
	case int:
		return int64(v)
	case float64:
		return int64(v)
	case []byte:
		var n int64
		_, _ = fmt.Sscan(string(v), &n)
		return n
	case string:
		var n int64
		_, _ = fmt.Sscan(v, &n)
		return n
	}
	return 0
}

// boolOf reads a boolean cell: a bool from Postgres, 0 or 1 from SQLite;
// false for null.
func boolOf(cell any) bool {
	if b, ok := cell.(bool); ok {
		return b
	}
	return int64Of(cell) != 0
}

// newRowID is a new row's key, hyphenated.
func newRowID() string {
	return uuid.NewString()
}

// rowIDOf is a wire id as the key column holds it: either form of a UUID,
// hyphenated; "" for text that is no UUID.
func rowIDOf(wire string) string {
	return rowrefs.UUIDToDB(wire)
}

// wireIDOf is a key cell as the wire carries it: base62.
func wireIDOf(cell any) string {
	return rowrefs.UUIDFromDB(textOf(cell))
}

// eventIDNamespace is the namespace an upstream event id that is no UUID
// is named in, so the same id names the same row's eventId every time.
var eventIDNamespace = uuid.MustParse("6f0f6f4e-7a52-5d0b-9a39-2f1c4c5e8d10")

// EventRowID is the UUID the eventId column holds for an upstream event
// id: the id itself when it is a UUID in either form, and otherwise the
// name-based (version 5) UUID of the id in a fixed namespace, so an id
// that is no UUID deduplicates as itself. "" makes a new random one.
func EventRowID(eventID string) string {
	if eventID == "" {
		return newRowID()
	}
	if id := rowIDOf(eventID); id != "" {
		return id
	}
	return uuid.NewSHA1(eventIDNamespace, []byte(eventID)).String()
}

// rollback ends tx when it did not commit.
func rollback(tx *sql.Tx) { _ = tx.Rollback() }
