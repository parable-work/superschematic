package ruleshandler

// Development mode's store over SQLite (D117): the development layout in a
// SQLite database, the tables and the statements superschematic-rules-dev's
// SqliteStore keeps (runtime/engine/rust/rules-dev/src/lib.rs and
// layout.rs) and the TypeScript library's (runtime/rules-handler/
// typescript/src/store.ts), so a file one host wrote the others read. It
// takes one connection of database/sql over any SQLite driver; OpenSqlite
// opens one on modernc.org/sqlite, the driver the repository's Go code
// uses (runtime/rules/go/sqlite's tests among it).
//
// | Table | What it holds |
// |-------|---------------|
// | dev_schema_versions | each type's published versions: the type (schema), the number, the schema document |
// | dev_schema_drafts | each type's version defined and not published yet |
// | dev_instances | the rows: the type, the id, the version, the own fields as one JSON column (data) and the owned fields as another (owned) |
// | dev_sub_<behavior> | one shared sub-table per behavior that keeps sub-table rows per row, keyed by type, id, use, table and key |
// | dev_shared | the rows of the uses' shared tables, keyed by type, use, table and key, each with its version |
// | dev_deadlines | the armed deadlines: the row, the use, the name, the time armed and when due |
// | dev_events | the event queue (D104), in the order written |
// | dev_changes | the change queue (D103): each heard write, run after the commit |
//
// Each request runs in one transaction begun IMMEDIATE, so it holds the
// database's one writer from its start. A unit applies in a savepoint,
// whole or not at all. A read answers with the JSON text the columns hold,
// spliced into its answer as it is.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	_ "modernc.org/sqlite" // the "sqlite" driver OpenSqlite opens
)

// LayoutVersion is the version of the layout this store writes, kept in
// dev_meta: rules-dev's LAYOUT_VERSION.
const LayoutVersion = "2"

// tables is the layout's fixed tables, the text the Rust and TypeScript
// hosts create them with, so a file's sqlite_master reads the same
// whichever host made it.
const tables = `CREATE TABLE IF NOT EXISTS dev_meta (key TEXT PRIMARY KEY, value TEXT NOT NULL);
             CREATE TABLE IF NOT EXISTS dev_schema_versions (
               namespace TEXT NOT NULL DEFAULT 'default', schema TEXT NOT NULL, version INTEGER NOT NULL, document TEXT NOT NULL,
               PRIMARY KEY (namespace, schema, version));
             CREATE TABLE IF NOT EXISTS dev_schema_drafts (
               namespace TEXT NOT NULL DEFAULT 'default', schema TEXT NOT NULL, document TEXT NOT NULL,
               PRIMARY KEY (namespace, schema));
             CREATE TABLE IF NOT EXISTS dev_instances (
               namespace TEXT NOT NULL DEFAULT 'default', schema TEXT NOT NULL, id TEXT NOT NULL, version INTEGER NOT NULL,
               data TEXT NOT NULL, owned TEXT NOT NULL,
               PRIMARY KEY (namespace, schema, id));
             CREATE TABLE IF NOT EXISTS dev_deadlines (
               namespace TEXT NOT NULL DEFAULT 'default', schema TEXT NOT NULL, id TEXT NOT NULL, use_id TEXT NOT NULL, name TEXT NOT NULL,
               at INTEGER NOT NULL, due INTEGER NOT NULL, payload TEXT NOT NULL,
               PRIMARY KEY (namespace, schema, id, use_id, name));
             CREATE INDEX IF NOT EXISTS dev_deadlines_due ON dev_deadlines (namespace, due);
             CREATE TABLE IF NOT EXISTS dev_events (
               seq INTEGER PRIMARY KEY AUTOINCREMENT, namespace TEXT NOT NULL DEFAULT 'default', schema TEXT NOT NULL, id TEXT NOT NULL,
               use_id TEXT NOT NULL, kind TEXT NOT NULL, at INTEGER NOT NULL, payload TEXT NOT NULL);
             CREATE TABLE IF NOT EXISTS dev_changes (
               seq INTEGER PRIMARY KEY AUTOINCREMENT, namespace TEXT NOT NULL DEFAULT 'default', schema TEXT NOT NULL, id TEXT NOT NULL,
               change TEXT NOT NULL);
             CREATE TABLE IF NOT EXISTS dev_shared (
               namespace TEXT NOT NULL DEFAULT 'default', schema TEXT NOT NULL, use_id TEXT NOT NULL, tbl TEXT NOT NULL, key TEXT NOT NULL,
               data TEXT NOT NULL, version INTEGER NOT NULL,
               PRIMARY KEY (namespace, schema, use_id, tbl, key));`

// subTableDDL is a behavior's shared sub-table, in the hosts' text.
func subTableDDL(table string) string {
	return `CREATE TABLE IF NOT EXISTS "` + table + `" (
                   namespace TEXT NOT NULL DEFAULT 'default', schema TEXT NOT NULL, id TEXT NOT NULL, use_id TEXT NOT NULL, tbl TEXT NOT NULL,
                   key TEXT NOT NULL, data TEXT NOT NULL,
                   PRIMARY KEY (namespace, schema, id, use_id, tbl, key));`
}

// failed is a store failure as the request's refusal: busy while another
// writer holds the database past the busy timeout, internal for any other.
func failed(err error) error {
	var refusal *RefusalError
	if errors.As(err, &refusal) {
		return err
	}
	var coded interface{ Code() int }
	busy := errors.As(err, &coded) && coded.Code()&0xff == 5
	message := err.Error()
	if busy || strings.Contains(message, "database is locked") || strings.Contains(message, "SQLITE_BUSY") {
		return &RefusalError{RefusalOf("busy", "the development store is busy with another writer: "+message)}
	}
	return &RefusalError{RefusalOf("internal", "the development store failed: "+message)}
}

// errFence is a write that stopped short: a fence that did not hold.
var errFence = errors.New("a fence did not hold")

// SqliteStore is the development layout in a SQLite database, over one
// connection. It is not safe for concurrent use: a host serves one request
// at a time over it, as the Rust and TypeScript hosts do.
type SqliteStore struct {
	conn       *sql.Conn
	db         *sql.DB
	subTables  map[string]string
	statements map[string]*sql.Stmt
	namespace  string
	open       bool
}

// OpenSqlite opens the development layout in a SQLite file, created when it
// is not there, or in a database in memory for ":memory:", on
// modernc.org/sqlite, for the behaviors the layout declares (LayoutOf).
// Close releases it.
func OpenSqlite(ctx context.Context, path string, layout Layout) (*SqliteStore, error) {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, failed(err)
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		_ = db.Close()
		return nil, failed(err)
	}
	store, err := NewSqliteStore(ctx, conn, layout)
	if err != nil {
		_ = conn.Close()
		_ = db.Close()
		return nil, err
	}
	store.db = db
	return store, nil
}

// NewSqliteStore is the store over one connection of any SQLite driver, its
// tables created when they are not there, for the behaviors the layout
// declares.
func NewSqliteStore(ctx context.Context, conn *sql.Conn, layout Layout) (*SqliteStore, error) {
	store := &SqliteStore{
		conn:       conn,
		subTables:  map[string]string{},
		statements: map[string]*sql.Stmt{},
		namespace:  "default",
	}
	if _, err := conn.ExecContext(ctx, "PRAGMA busy_timeout = 5000"); err != nil {
		return nil, failed(err)
	}
	if _, err := conn.ExecContext(ctx, tables); err != nil {
		return nil, failed(err)
	}
	if _, err := conn.ExecContext(ctx, "INSERT INTO dev_meta (key, value) VALUES ('layout', ?) ON CONFLICT (key) DO NOTHING", LayoutVersion); err != nil {
		return nil, failed(err)
	}
	behaviors := slices.Clone(layout.Behaviors)
	sort.Slice(behaviors, func(i, j int) bool { return behaviors[i].Name < behaviors[j].Name })
	for _, behavior := range behaviors {
		if !behavior.RowTables {
			continue
		}
		table := "dev_sub_" + behavior.StorageKey
		if _, err := conn.ExecContext(ctx, subTableDDL(table)); err != nil {
			return nil, failed(err)
		}
		store.subTables[behavior.Name] = table
	}
	return store, nil
}

// Conn is the connection, for a test's or an operator's own SQL.
func (s *SqliteStore) Conn() *sql.Conn {
	return s.conn
}

// Close releases the store's statements and its connection, and the
// database OpenSqlite opened.
func (s *SqliteStore) Close() error {
	for _, statement := range s.statements {
		_ = statement.Close()
	}
	s.statements = map[string]*sql.Stmt{}
	err := s.conn.Close()
	if s.db != nil {
		err = errors.Join(err, s.db.Close())
	}
	return err
}

// Namespace is the active namespace the store reads and writes.
func (s *SqliteStore) Namespace() string {
	return s.namespace
}

// SetNamespace selects the active namespace ("" for "default").
func (s *SqliteStore) SetNamespace(namespace string) {
	if namespace == "" {
		namespace = "default"
	}
	s.namespace = namespace
}

// Namespaces is every namespace holding state in the database, and the
// active one, sorted.
func (s *SqliteStore) Namespaces(ctx context.Context) ([]string, error) {
	rows, err := s.all(ctx, `SELECT namespace FROM dev_schema_versions
         UNION SELECT namespace FROM dev_schema_drafts
         UNION SELECT namespace FROM dev_instances
         UNION SELECT namespace FROM dev_deadlines
         UNION SELECT namespace FROM dev_events
         UNION SELECT namespace FROM dev_changes
         UNION SELECT namespace FROM dev_shared`)
	if err != nil {
		return nil, failed(err)
	}
	seen := map[string]bool{s.namespace: true}
	for _, row := range rows {
		seen[row.text(0)] = true
	}
	out := make([]string, 0, len(seen))
	for namespace := range seen {
		out = append(out, namespace)
	}
	sort.Strings(out)
	return out, nil
}

func (s *SqliteStore) statement(ctx context.Context, query string) (*sql.Stmt, error) {
	if statement, ok := s.statements[query]; ok {
		return statement, nil
	}
	statement, err := s.conn.PrepareContext(ctx, query)
	if err != nil {
		return nil, err
	}
	s.statements[query] = statement
	return statement, nil
}

// cells is one row of a query's result: each column text, a whole number
// or null.
type cells []any

func (c cells) text(at int) string {
	switch value := c[at].(type) {
	case string:
		return value
	case []byte:
		return string(value)
	case nil:
		return ""
	default:
		return fmt.Sprint(value)
	}
}

func (c cells) int(at int) int64 {
	switch value := c[at].(type) {
	case int64:
		return value
	case float64:
		return int64(value)
	default:
		var n int64
		_, _ = fmt.Sscan(c.text(at), &n)
		return n
	}
}

func (s *SqliteStore) all(ctx context.Context, query string, args ...any) ([]cells, error) {
	statement, err := s.statement(ctx, query)
	if err != nil {
		return nil, err
	}
	rows, err := statement.QueryContext(ctx, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	columns, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	var out []cells
	for rows.Next() {
		row := make(cells, len(columns))
		pointers := make([]any, len(columns))
		for n := range row {
			pointers[n] = &row[n]
		}
		if err := rows.Scan(pointers...); err != nil {
			return nil, err
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

func (s *SqliteStore) get(ctx context.Context, query string, args ...any) (cells, error) {
	rows, err := s.all(ctx, query, args...)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	return rows[0], nil
}

func (s *SqliteStore) run(ctx context.Context, query string, args ...any) (int64, error) {
	statement, err := s.statement(ctx, query)
	if err != nil {
		return 0, err
	}
	result, err := statement.ExecContext(ctx, args...)
	if err != nil {
		return 0, err
	}
	return result.RowsAffected()
}

// one runs a write and holds it to change one row.
func (s *SqliteStore) one(ctx context.Context, query string, args ...any) error {
	changed, err := s.run(ctx, query, args...)
	if err != nil {
		return err
	}
	if changed != 1 {
		return errFence
	}
	return nil
}

func (s *SqliteStore) subTable(behavior string) (string, error) {
	table, ok := s.subTables[behavior]
	if !ok {
		return "", &RefusalError{RefusalOf("internal", "the development store keeps no sub-table of "+behavior+", which declares none")}
	}
	return table, nil
}

// subTableNames is the store's sub-tables in the behaviors' name order, as
// the TypeScript store's map holds them.
func (s *SqliteStore) subTableNames() []string {
	names := make([]string, 0, len(s.subTables))
	for name := range s.subTables {
		names = append(names, name)
	}
	sort.Strings(names)
	out := make([]string, len(names))
	for n, name := range names {
		out[n] = s.subTables[name]
	}
	return out
}

func rowJSON(id string, version int64, data, owned string) string {
	return fmt.Sprintf(`{"id":%s,"version":%d,"data":%s,"owned":%s}`, quote(id), version, data, owned)
}

func (s *SqliteStore) row(ctx context.Context, typeName, id string) (string, bool, error) {
	row, err := s.get(ctx, "SELECT version, data, owned FROM dev_instances WHERE namespace = ? AND schema = ? AND id = ?", s.namespace, typeName, id)
	if err != nil || row == nil {
		return "", false, err
	}
	return rowJSON(id, row.int(0), row.text(1), row.text(2)), true, nil
}

type keyed struct {
	id, key, text string
}

func (s *SqliteStore) subRowsText(ctx context.Context, typeName, id, useID, table string) ([]string, error) {
	var out []keyed
	for _, subTable := range s.subTableNames() {
		rows, err := s.all(ctx, `SELECT key, data FROM "`+subTable+`" WHERE namespace = ? AND schema = ? AND id = ? AND use_id = ? AND tbl = ? ORDER BY key`, s.namespace, typeName, id, useID, table)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			key := row.text(0)
			out = append(out, keyed{key: key, text: `{"key":` + quote(key) + `,"values":` + row.text(1) + `}`})
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].key < out[j].key })
	texts := make([]string, len(out))
	for n, entry := range out {
		texts[n] = entry.text
	}
	return texts, nil
}

func (s *SqliteStore) tableSubRowsText(ctx context.Context, typeName, useID, table string) ([]string, error) {
	var out []keyed
	for _, subTable := range s.subTableNames() {
		rows, err := s.all(ctx, `SELECT id, key, data FROM "`+subTable+`" WHERE namespace = ? AND schema = ? AND use_id = ? AND tbl = ? ORDER BY id, key`, s.namespace, typeName, useID, table)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			id, key := row.text(0), row.text(1)
			out = append(out, keyed{id: id, key: key, text: `{"id":` + quote(id) + `,"row":{"key":` + quote(key) + `,"values":` + row.text(2) + `}}`})
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].id != out[j].id {
			return out[i].id < out[j].id
		}
		return out[i].key < out[j].key
	})
	texts := make([]string, len(out))
	for n, entry := range out {
		texts[n] = entry.text
	}
	return texts, nil
}

// shared is the values of a shared table's row, a null among them left
// out, as SharedRow::new reads them, with its version.
func (s *SqliteStore) shared(ctx context.Context, typeName, useID, table, key string) ([]member, int64, bool, error) {
	row, err := s.get(ctx, "SELECT data, version FROM dev_shared WHERE namespace = ? AND schema = ? AND use_id = ? AND tbl = ? AND key = ?", s.namespace, typeName, useID, table, key)
	if err != nil || row == nil {
		return nil, 0, false, err
	}
	values, err := members([]byte(row.text(0)))
	if err != nil {
		return nil, 0, false, err
	}
	return withoutNulls(values), row.int(1), true, nil
}

// SubRows is a row's rows of one use's sub-table, in key order, each
// {"key", "values"}.
func (s *SqliteStore) SubRows(ctx context.Context, typeName, id, useID, table string) ([]json.RawMessage, error) {
	texts, err := s.subRowsText(ctx, typeName, id, useID, table)
	if err != nil {
		return nil, failed(err)
	}
	out := make([]json.RawMessage, len(texts))
	for n, text := range texts {
		out[n] = json.RawMessage(text)
	}
	return out, nil
}

// Armed is one of a row's armed deadlines: its use, name, time and payload.
type Armed struct {
	UseID   string          `json:"useId"`
	Name    string          `json:"name"`
	At      int64           `json:"at"`
	Payload json.RawMessage `json:"payload"`
}

// Armed is a row's armed deadlines, by use and name.
func (s *SqliteStore) Armed(ctx context.Context, typeName, id string) ([]Armed, error) {
	rows, err := s.all(ctx, "SELECT use_id, name, at, payload FROM dev_deadlines WHERE namespace = ? AND schema = ? AND id = ? ORDER BY use_id, name", s.namespace, typeName, id)
	if err != nil {
		return nil, failed(err)
	}
	out := make([]Armed, len(rows))
	for n, row := range rows {
		out[n] = Armed{UseID: row.text(0), Name: row.text(1), At: row.int(2), Payload: json.RawMessage(row.text(3))}
	}
	return out, nil
}

// Due is the deadlines due at now, earliest first.
func (s *SqliteStore) Due(ctx context.Context, now int64) ([]DueDeadline, error) {
	rows, err := s.all(ctx, "SELECT schema, id, use_id, name, at, payload FROM dev_deadlines WHERE namespace = ? AND due <= ? ORDER BY due, schema, id, use_id, name", s.namespace, now)
	if err != nil {
		return nil, failed(err)
	}
	out := make([]DueDeadline, len(rows))
	for n, row := range rows {
		out[n] = DueDeadline{Type: row.text(0), ID: row.text(1), UseID: row.text(2), Name: row.text(3), At: row.int(4), Payload: json.RawMessage(row.text(5))}
	}
	return out, nil
}

// Queued is the change queue's messages, first in first out.
func (s *SqliteStore) Queued(ctx context.Context) ([]QueuedChange, error) {
	rows, err := s.all(ctx, "SELECT seq, schema, id, change FROM dev_changes WHERE namespace = ? ORDER BY seq", s.namespace)
	if err != nil {
		return nil, failed(err)
	}
	out := make([]QueuedChange, len(rows))
	for n, row := range rows {
		out[n] = QueuedChange{Seq: row.int(0), Type: row.text(1), ID: row.text(2), Change: json.RawMessage(row.text(3))}
	}
	return out, nil
}

// Events is the event queue's messages after a number, in the order
// written.
func (s *SqliteStore) Events(ctx context.Context, after int64) ([]QueuedEvent, error) {
	rows, err := s.all(ctx, "SELECT seq, schema, id, use_id, kind, at, payload FROM dev_events WHERE namespace = ? AND seq > ? ORDER BY seq", s.namespace, after)
	if err != nil {
		return nil, failed(err)
	}
	out := make([]QueuedEvent, len(rows))
	for n, row := range rows {
		out[n] = QueuedEvent{Seq: row.int(0), Type: row.text(1), ID: row.text(2), UseID: row.text(3), Kind: row.text(4), At: row.int(5), Payload: json.RawMessage(row.text(6))}
	}
	return out, nil
}

// Begin begins the request's transaction, IMMEDIATE, so it holds the
// database's one writer from its start.
func (s *SqliteStore) Begin(ctx context.Context) error {
	if _, err := s.conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return failed(err)
	}
	s.open = true
	return nil
}

// Commit commits the transaction, and rolls it back when the commit fails.
func (s *SqliteStore) Commit(ctx context.Context) error {
	if _, err := s.conn.ExecContext(ctx, "COMMIT"); err != nil {
		_ = s.Rollback(ctx)
		return failed(err)
	}
	s.open = false
	return nil
}

// Rollback rolls the transaction back; nothing when none is open.
func (s *SqliteStore) Rollback(ctx context.Context) error {
	if !s.open {
		return nil
	}
	s.open = false
	if _, err := s.conn.ExecContext(ctx, "ROLLBACK"); err != nil {
		// SQLite rolls a transaction back itself after some failures.
		if !strings.Contains(err.Error(), "no transaction is active") {
			return failed(err)
		}
	}
	return nil
}

// Read answers one read with the JSON text the columns hold.
func (s *SqliteStore) Read(ctx context.Context, read StoreRead) (json.RawMessage, error) {
	text, err := s.read(ctx, read)
	if err != nil {
		return nil, failed(err)
	}
	return json.RawMessage(text), nil
}

func (s *SqliteStore) read(ctx context.Context, read StoreRead) (string, error) {
	switch read.Kind {
	case "live":
		rows, err := s.all(ctx, `SELECT schema, version, document FROM dev_schema_versions AS v
                         WHERE namespace = ? AND version = (SELECT MAX(version) FROM dev_schema_versions WHERE namespace = v.namespace AND schema = v.schema)
                         ORDER BY schema`, s.namespace)
		if err != nil {
			return "", err
		}
		versions := make([]string, len(rows))
		for n, row := range rows {
			versions[n] = fmt.Sprintf(`{"type":%s,"version":%d,"document":%s}`, quote(row.text(0)), row.int(1), row.text(2))
		}
		return `{"live":[` + strings.Join(versions, ",") + `]}`, nil
	case "draft":
		row, err := s.get(ctx, "SELECT document FROM dev_schema_drafts WHERE namespace = ? AND schema = ?", s.namespace, read.Type)
		if err != nil {
			return "", err
		}
		if row == nil {
			return `{"draft":null}`, nil
		}
		return `{"draft":{"type":` + quote(read.Type) + `,"document":` + row.text(0) + `}}`, nil
	case "row":
		row, ok, err := s.row(ctx, read.Type, read.ID)
		if err != nil {
			return "", err
		}
		if !ok {
			return `{"row":null}`, nil
		}
		return `{"row":` + row + `}`, nil
	case "rows":
		rows, err := s.all(ctx, "SELECT id, version, data, owned FROM dev_instances WHERE namespace = ? AND schema = ? ORDER BY id", s.namespace, read.Type)
		if err != nil {
			return "", err
		}
		texts := make([]string, len(rows))
		for n, row := range rows {
			texts[n] = rowJSON(row.text(0), row.int(1), row.text(2), row.text(3))
		}
		return `{"rows":[` + strings.Join(texts, ",") + `]}`, nil
	case "subRows":
		texts, err := s.subRowsText(ctx, read.Type, read.ID, read.UseID, read.Table)
		if err != nil {
			return "", err
		}
		return `{"subRows":[` + strings.Join(texts, ",") + `]}`, nil
	case "tableSubRows":
		texts, err := s.tableSubRowsText(ctx, read.Type, read.UseID, read.Table)
		if err != nil {
			return "", err
		}
		return `{"tableSubRows":[` + strings.Join(texts, ",") + `]}`, nil
	case "sharedRow":
		values, version, ok, err := s.shared(ctx, read.Type, read.UseID, read.Table, read.Key)
		if err != nil {
			return "", err
		}
		if !ok {
			return `{"sharedRow":null}`, nil
		}
		return fmt.Sprintf(`{"sharedRow":{"key":%s,"values":%s,"version":%d}}`, quote(read.Key), object(values), version), nil
	case "armed":
		row, err := s.get(ctx, "SELECT at, payload FROM dev_deadlines WHERE namespace = ? AND schema = ? AND id = ? AND use_id = ? AND name = ?", s.namespace, read.Type, read.ID, read.UseID, read.Name)
		if err != nil {
			return "", err
		}
		if row == nil {
			return `{"armed":null}`, nil
		}
		return fmt.Sprintf(`{"armed":{"at":%d,"payload":%s}}`, row.int(0), row.text(1)), nil
	default:
		return "", &RefusalError{RefusalOf("internal", fmt.Sprintf("the development store answers no read of this kind: %q", read.Kind))}
	}
}

// Apply applies a unit in a savepoint, whole or not at all: true when
// every write applied, false when a fence did not hold.
func (s *SqliteStore) Apply(ctx context.Context, unit Unit) (bool, error) {
	if _, err := s.conn.ExecContext(ctx, "SAVEPOINT dev_unit"); err != nil {
		return false, failed(err)
	}
	for _, write := range unit.Writes {
		if err := s.apply(ctx, write); err != nil {
			if _, undo := s.conn.ExecContext(ctx, "ROLLBACK TO dev_unit"); undo != nil {
				return false, failed(undo)
			}
			if _, undo := s.conn.ExecContext(ctx, "RELEASE dev_unit"); undo != nil {
				return false, failed(undo)
			}
			if errors.Is(err, errFence) {
				return false, nil
			}
			return false, failed(err)
		}
	}
	if _, err := s.conn.ExecContext(ctx, "RELEASE dev_unit"); err != nil {
		return false, failed(err)
	}
	return true, nil
}

func (s *SqliteStore) dropRow(ctx context.Context, typeName, id string) error {
	for _, subTable := range s.subTableNames() {
		if _, err := s.run(ctx, `DELETE FROM "`+subTable+`" WHERE namespace = ? AND schema = ? AND id = ?`, s.namespace, typeName, id); err != nil {
			return err
		}
	}
	_, err := s.run(ctx, "DELETE FROM dev_deadlines WHERE namespace = ? AND schema = ? AND id = ?", s.namespace, typeName, id)
	return err
}

// rowChange reads a subRow's or a sharedRow's change, and its values'
// members.
func rowChange(write StoreWrite) (RowChange, []member, error) {
	var change RowChange
	if err := json.Unmarshal(write.Change, &change); err != nil {
		return RowChange{}, nil, fmt.Errorf("a %s write's change: %w", write.Write, err)
	}
	if change.Kind == "delete" {
		return change, nil, nil
	}
	values, err := members(change.Values)
	if err != nil {
		return RowChange{}, nil, fmt.Errorf("a %s write's values: %w", write.Write, err)
	}
	return change, values, nil
}

func (s *SqliteStore) apply(ctx context.Context, write StoreWrite) error {
	ns := s.namespace
	switch write.Write {
	case "putDraft":
		_, err := s.run(ctx, `INSERT INTO dev_schema_drafts (namespace, schema, document) VALUES (?, ?, ?)
                     ON CONFLICT (namespace, schema) DO UPDATE SET document = excluded.document`, ns, write.Type, orNull(write.Document))
		return err
	case "putVersion":
		row, err := s.get(ctx, "SELECT COALESCE(MAX(version), 0) AS live FROM dev_schema_versions WHERE namespace = ? AND schema = ?", ns, write.Type)
		if err != nil {
			return err
		}
		var live int64
		if row != nil {
			live = row.int(0)
		}
		if live != write.Version-1 {
			return errFence
		}
		if _, err := s.run(ctx, "INSERT INTO dev_schema_versions (namespace, schema, version, document) VALUES (?, ?, ?, ?)", ns, write.Type, write.Version, orNull(write.Document)); err != nil {
			return err
		}
		_, err = s.run(ctx, "DELETE FROM dev_schema_drafts WHERE namespace = ? AND schema = ?", ns, write.Type)
		return err
	case "insert":
		held, err := s.get(ctx, "SELECT 1 AS held FROM dev_instances WHERE namespace = ? AND schema = ? AND id = ?", ns, write.Type, write.ID)
		if err != nil {
			return err
		}
		if held != nil {
			return &RefusalError{RefusalOf("conflict", write.Type+" "+write.ID+" already exists")}
		}
		_, err = s.run(ctx, "INSERT INTO dev_instances (namespace, schema, id, version, data, owned) VALUES (?, ?, ?, 1, ?, ?)", ns, write.Type, write.ID, orNull(write.Data), orNull(write.Owned))
		return err
	case "update":
		var expected int64
		if write.Expected != nil {
			expected = *write.Expected
		}
		return s.one(ctx, `UPDATE dev_instances SET data = ?, owned = ?, version = version + 1
                 WHERE namespace = ? AND schema = ? AND id = ? AND version = ?`, orNull(write.Data), orNull(write.Owned), ns, write.Type, write.ID, expected)
	case "rewrite":
		return s.one(ctx, "UPDATE dev_instances SET data = ?, owned = ? WHERE namespace = ? AND schema = ? AND id = ?", orNull(write.Data), orNull(write.Owned), ns, write.Type, write.ID)
	case "delete":
		var err error
		if write.Expected != nil {
			err = s.one(ctx, "DELETE FROM dev_instances WHERE namespace = ? AND schema = ? AND id = ? AND version = ?", ns, write.Type, write.ID, *write.Expected)
		} else {
			err = s.one(ctx, "DELETE FROM dev_instances WHERE namespace = ? AND schema = ? AND id = ?", ns, write.Type, write.ID)
		}
		if err != nil {
			return err
		}
		return s.dropRow(ctx, write.Type, write.ID)
	case "gone":
		_, ok, err := s.row(ctx, write.Type, write.ID)
		if err != nil || ok {
			return err
		}
		return s.dropRow(ctx, write.Type, write.ID)
	case "subRow":
		return s.applySubRow(ctx, write)
	case "sharedRow":
		return s.applySharedRow(ctx, write)
	case "dropUse":
		if subTable, ok := s.subTables[write.Behavior]; ok {
			if _, err := s.run(ctx, `DELETE FROM "`+subTable+`" WHERE namespace = ? AND schema = ? AND use_id = ?`, ns, write.Type, write.UseID); err != nil {
				return err
			}
		}
		_, err := s.run(ctx, "DELETE FROM dev_shared WHERE namespace = ? AND schema = ? AND use_id = ?", ns, write.Type, write.UseID)
		return err
	case "arm":
		_, err := s.run(ctx, `INSERT INTO dev_deadlines (namespace, schema, id, use_id, name, at, due, payload)
                     VALUES (?, ?, ?, ?, ?, ?, ?, ?)
                     ON CONFLICT (namespace, schema, id, use_id, name)
                     DO UPDATE SET at = excluded.at, due = excluded.due, payload = excluded.payload`, ns, write.Type, write.ID, write.UseID, write.Name, write.At, write.At, orNull(write.Payload))
		return err
	case "clear":
		_, err := s.run(ctx, "DELETE FROM dev_deadlines WHERE namespace = ? AND schema = ? AND id = ? AND use_id = ? AND name = ?", ns, write.Type, write.ID, write.UseID, write.Name)
		return err
	case "clearUse":
		_, err := s.run(ctx, "DELETE FROM dev_deadlines WHERE namespace = ? AND schema = ? AND use_id = ?", ns, write.Type, write.UseID)
		return err
	case "spend":
		return s.one(ctx, "DELETE FROM dev_deadlines WHERE namespace = ? AND schema = ? AND id = ? AND use_id = ? AND name = ? AND at = ?", ns, write.Type, write.ID, write.UseID, write.Name, write.At)
	case "release":
		return s.one(ctx, "UPDATE dev_deadlines SET due = ? WHERE namespace = ? AND schema = ? AND id = ? AND use_id = ? AND name = ?", write.Due, ns, write.Type, write.ID, write.UseID, write.Name)
	case "event":
		_, err := s.run(ctx, "INSERT INTO dev_events (namespace, schema, id, use_id, kind, at, payload) VALUES (?, ?, ?, ?, ?, ?, ?)", ns, write.Type, write.ID, write.UseID, write.Kind, write.At, orNull(write.Payload))
		return err
	case "change":
		_, err := s.run(ctx, "INSERT INTO dev_changes (namespace, schema, id, change) VALUES (?, ?, ?, ?)", ns, write.Type, write.ID, orNull(write.Change))
		return err
	case "dequeue":
		return s.one(ctx, "DELETE FROM dev_changes WHERE namespace = ? AND seq = ?", ns, write.Seq)
	default:
		return &RefusalError{RefusalOf("internal", fmt.Sprintf("the development store takes no write of this kind: %q", write.Write))}
	}
}

func (s *SqliteStore) applySubRow(ctx context.Context, write StoreWrite) error {
	ns := s.namespace
	subTable, err := s.subTable(write.Behavior)
	if err != nil {
		return err
	}
	change, values, err := rowChange(write)
	if err != nil {
		return err
	}
	switch change.Kind {
	case "insert":
		return s.one(ctx, `INSERT INTO "`+subTable+`" (namespace, schema, id, use_id, tbl, key, data)
                                 VALUES (?, ?, ?, ?, ?, ?, ?) ON CONFLICT DO NOTHING`, ns, write.Type, write.ID, write.UseID, write.Table, write.Key, object(withoutNulls(values)))
	case "update":
		held, err := s.get(ctx, `SELECT data FROM "`+subTable+`" WHERE namespace = ? AND schema = ? AND id = ? AND use_id = ? AND tbl = ? AND key = ?`, ns, write.Type, write.ID, write.UseID, write.Table, write.Key)
		if err != nil {
			return err
		}
		if held == nil {
			return errFence
		}
		data, err := members([]byte(held.text(0)))
		if err != nil {
			return err
		}
		return s.one(ctx, `UPDATE "`+subTable+`" SET data = ? WHERE namespace = ? AND schema = ? AND id = ? AND use_id = ? AND tbl = ? AND key = ?`, object(merged(data, values)), ns, write.Type, write.ID, write.UseID, write.Table, write.Key)
	case "delete":
		return s.one(ctx, `DELETE FROM "`+subTable+`" WHERE namespace = ? AND schema = ? AND id = ? AND use_id = ? AND tbl = ? AND key = ?`, ns, write.Type, write.ID, write.UseID, write.Table, write.Key)
	default:
		return &RefusalError{RefusalOf("internal", fmt.Sprintf("the development store takes no sub-table change of this kind: %q", change.Kind))}
	}
}

func (s *SqliteStore) applySharedRow(ctx context.Context, write StoreWrite) error {
	ns := s.namespace
	change, values, err := rowChange(write)
	if err != nil {
		return err
	}
	switch change.Kind {
	case "insert":
		return s.one(ctx, `INSERT INTO dev_shared (namespace, schema, use_id, tbl, key, data, version)
                     VALUES (?, ?, ?, ?, ?, ?, 1) ON CONFLICT DO NOTHING`, ns, write.Type, write.UseID, write.Table, write.Key, object(values))
	case "update":
		held, _, ok, err := s.shared(ctx, write.Type, write.UseID, write.Table, write.Key)
		if err != nil {
			return err
		}
		if !ok {
			return errFence
		}
		return s.one(ctx, `UPDATE dev_shared SET data = ?, version = version + 1
                         WHERE namespace = ? AND schema = ? AND use_id = ? AND tbl = ? AND key = ? AND version = ?`, object(merged(held, values)), ns, write.Type, write.UseID, write.Table, write.Key, change.ExpectedVersion)
	// A delete held to its version (D147): one a writer moved or deleted
	// first deletes nothing, and the command runs again.
	case "delete":
		return s.one(ctx, "DELETE FROM dev_shared WHERE namespace = ? AND schema = ? AND use_id = ? AND tbl = ? AND key = ? AND version = ?", ns, write.Type, write.UseID, write.Table, write.Key, change.ExpectedVersion)
	default:
		return &RefusalError{RefusalOf("internal", fmt.Sprintf("the development store takes no shared-table change of this kind: %q", change.Kind))}
	}
}
