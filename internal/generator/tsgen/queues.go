package tsgen

import (
	"fmt"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	"github.com/parable-work/superschematic/internal/registry"
	ir "github.com/parable-work/superschematic/ir"
)

// The queues of a DB schema in TypeScript (D53; docs/stack-model.md,
// section 8.8). There is no TypeScript ORM, so the database's types package
// carries each queue as data, in queues.ts, which package.json exports as
// "./queues", as it carries the identity descriptor (D50): its table, its
// arguments, the column each field of its message writes, and its
// statements on Postgres, which sqlutil.PostgresQueueStatements writes for
// the Go ORM too. The HTTP runtime's ./postgres entry runs them: enqueue in
// the caller's transaction, and the claims a worker makes. The file imports
// nothing but the message's type, so the package gains no dependency.

// QueuesFile is the file of a types package that holds its queues.
const QueuesFile = "queues.ts"

// QueueInfo is a queue as queues.ts writes it.
type QueueInfo struct {
	// Name is the @queue class, the message's type, and Const the name of
	// the definition queues.ts exports (orderPlacedQueue).
	Name  string
	Const string

	// Database is the DB service name (schema.Name), carried on the queue
	// definition so wakes key QUEUE_WAKES by "<database>/<queue>" (D145).
	Database string

	// DocLines are the lines of the class's comment.
	DocLines []string

	// Table is the queue's table, quoted for SQL where it must be.
	Table string

	// Retries, BackoffSeconds, MaxBackoffSeconds, LeaseSeconds and
	// RetainSeconds are the queue's arguments with their defaults
	// (registry.QueueSettingsOf).
	Retries           int
	BackoffSeconds    int
	MaxBackoffSeconds int
	LeaseSeconds      int
	RetainSeconds     int

	// Fields are the message's fields, in declaration order.
	Fields []QueueFieldInfo

	// Statements are the queue's statements on Postgres, the Go ORM's.
	Statements sqlutil.QueueStatements

	// SQLiteStatements are the queue's statements on SQLite
	// (sqlutil.SQLiteQueueStatements), for a database whose DB service
	// lists the sqlite dialect, or nil: one that does not, or a queue whose
	// message SQLiteUnsupported says the SQLite client cannot hold.
	SQLiteStatements *sqlutil.QueueStatements

	// SQLiteUnsupported says why the queue has no statements on SQLite in
	// a database that lists the sqlite dialect: a field the SQLite client
	// cannot hold. Empty otherwise.
	SQLiteUnsupported string

	// Unsupported says why queues.ts leaves the queue out: a field whose
	// value the TypeScript queue client cannot write and read back yet.
	// Empty for a queue it writes.
	Unsupported string

	// TenantScoped reports whether the queue is @tenantScoped (#923).
	TenantScoped bool
}

// QueueFieldInfo is a field of a queue's message and its column.
type QueueFieldInfo struct {
	// Name is the message's member, and Column its column, quoted for SQL
	// where it must be, as the Go ORM quotes it.
	Name   string
	Column string

	// JSON is a value the column holds as JSON, written with
	// JSON.stringify: a @jsonField type, a map, a list of lists, or a JSON
	// scalar, as the Go ORM marshals each.
	JSON bool

	// Shape is the kind of JSON value a JSON column holds for the field's
	// type (sqlutil.QueueJSONShape), which a claim holds the row to as Go's
	// and Rust's types do: "object" or "list". Empty for a JSON scalar,
	// which holds any value, and for a column that is not JSON.
	Shape string

	// List is a list the column holds as a Postgres array.
	List bool

	// Default is the schema's default of an enum field, which a message
	// that leaves the field unset writes, as the Go ORM writes it.
	Default string

	// DefaultNow is true for a required date, time or timestamp field that
	// declares Default<T, "now"> (D88), whose column the database fills in
	// when an enqueue leaves the member absent, null or empty.
	DefaultNow bool

	// Point is a location, {lat, lon}, or each element of a list, the
	// column holds as a POINT or POINT[], which the client writes as
	// (lon,lat), as the Go ORM writes a pgtype.Point.
	Point bool

	// Interval is a duration, or each element of a list, the column holds
	// as an INTERVAL or INTERVAL[], which the client writes as its whole
	// microseconds, as the Go ORM writes a time.Duration through pgx.
	Interval bool

	// UUID, Timestamp and Boolean mark a column, or each element of a
	// list, that holds a UUID, a timestamp or a boolean, which the client
	// converts on SQLite (sqlutil.QueueKindOf): a UUID to its lowercase
	// hyphenated text, a timestamp to RFC 3339 in UTC, and a boolean to 1
	// or 0, read back as true or false.
	UUID      bool
	Timestamp bool
	Boolean   bool

	// Numeric is a NUMERIC or NUMERIC[] column (Generic.Decimal), whose
	// value crosses as canonical decimal text.
	Numeric bool

	// Vector is a pgvector vector(n) or vector(n)[] column (Embedding.Vector),
	// of Dimensions numbers, which crosses as pgvector's text, [0.5,-1].
	Vector     bool
	Dimensions int
}

// QueuesEntry is the entry of a types package that exports its queues, as
// an import names it after the package's name.
const QueuesEntry = "/queues"

// QueueConst is the name queues.ts exports the definition of the queue
// whose class is name as: orderPlacedQueue.
func QueueConst(name string) string { return lowerFirst(name) + "Queue" }

// TypeScriptQueues reads the queues of schema, sorted by name, each with
// what queues.ts writes or why it leaves the queue out. sqlite is whether
// the DB service lists the sqlite dialect, whose statements each queue then
// carries beside Postgres's (D53, amended).
func TypeScriptQueues(schema *ir.Schema, sqlite bool) ([]QueueInfo, error) {
	sqlTypes := sqlutil.ScalarSQLTypes(schema)
	var queues []QueueInfo
	for _, td := range schema.Queues() {
		if err := registry.CheckQueue(td.Queue); err != nil {
			return nil, fmt.Errorf("queue %s: %w", td.Name, err)
		}
		settings := registry.QueueSettingsOf(td.Queue)
		q := QueueInfo{
			Name:              td.Name,
			Const:             QueueConst(td.Name),
			Database:          schema.Name,
			DocLines:          queueDocLines(codegen.DocText(td.Description, td.Comment)),
			Table:             sqlutil.QuoteIdentifier(sqlutil.QueueTableName(td)),
			Retries:           settings.Retries,
			BackoffSeconds:    settings.BackoffSeconds,
			MaxBackoffSeconds: settings.MaxBackoffSeconds,
			LeaseSeconds:      settings.LeaseSeconds,
			RetainSeconds:     settings.RetainSeconds,
		}
		var columns []string
		for _, f := range td.Fields {
			if f == nil {
				continue
			}
			field, unsupported := queueField(schema, f, sqlTypes)
			if unsupported != "" && q.Unsupported == "" {
				q.Unsupported = fmt.Sprintf("field %s %s", f.Name, unsupported)
			}
			if refusal := sqliteQueueRefusal(field, sqlutil.ColumnType(schema, f, sqlTypes)); refusal != "" && q.SQLiteUnsupported == "" {
				q.SQLiteUnsupported = fmt.Sprintf("field %s %s", f.Name, refusal)
			}
			q.Fields = append(q.Fields, field)
			columns = append(columns, field.Column)
		}
		spec := sqlutil.QueueSpecOf(td, q.Table, columns, q.RetainSeconds > 0)
		q.TenantScoped = spec.TenantScoped
		q.Statements = sqlutil.PostgresQueueStatements(spec)
		if !sqlite {
			q.SQLiteUnsupported = ""
		} else if q.SQLiteUnsupported == "" {
			statements := sqlutil.SQLiteQueueStatements(spec)
			q.SQLiteStatements = &statements
		}
		queues = append(queues, q)
	}
	return queues, nil
}

// queueField is a field of a queue's message as queues.ts writes it, or
// why the TypeScript queue client cannot hold it yet. It classifies the
// field as the Go ORM does (ormgen's extractField), so the two write each
// column alike.
func queueField(schema *ir.Schema, f *ir.FieldDef, sqlTypes map[string]string) (QueueFieldInfo, string) {
	ref := f.TypeRef
	field := QueueFieldInfo{
		Name:   f.Name,
		Column: sqlutil.QuoteIdentifier(sqlutil.ColumnName(f)),
	}
	if _, union := schema.Unions[ref.Name]; union {
		return field, "is a union, which a queue's message does not hold yet"
	}
	sqlType := strings.ToUpper(sqlTypes[ref.Name])
	target := schema.Types[ref.Name]
	anyJSON := sqlType == "JSON" || sqlType == "JSONB"
	field.JSON = f.JsonField || ref.IsMap || ref.IsArrayOfArrays || (target != nil && target.JsonField) || (anyJSON && !ref.IsArray)
	field.List = ref.IsArray && !field.JSON
	if field.JSON {
		field.Shape = sqlutil.QueueJSONShape(ref, target != nil)
	}
	if field.List && anyJSON {
		return field, "is a list of JSON values, which a queue's message does not hold yet; hold it in a @jsonField type"
	}
	colType := sqlutil.ColumnType(schema, f, sqlTypes)
	field.Point = !field.JSON && sqlType == "POINT"
	field.Interval = !field.JSON && sqlType == "INTERVAL"
	field.Numeric = !field.JSON && (sqlType == "NUMERIC" || sqlType == "DECIMAL")
	field.Vector = !field.JSON && (sqlutil.IsVectorType(colType) || sqlutil.IsVectorArrayType(colType))
	if field.Vector {
		field.Dimensions = sqlutil.VectorDimensions(colType)
	}
	if !field.JSON {
		kind := sqlutil.QueueKindOf(sqlType)
		field.UUID = kind == sqlutil.QueueKindUUID
		field.Timestamp = kind == sqlutil.QueueKindTimestamp
		field.Boolean = kind == sqlutil.QueueKindBoolean
	}
	if enum := schema.Enums[ref.Name]; enum != nil && f.Required && !ref.IsArray && !ref.IsMap && f.Default != nil {
		field.Default = *f.Default
	}
	field.DefaultNow = f.Required && !ref.IsArray && !ref.IsMap && codegen.IsDefaultNow(ref.Name, f.Default)
	return field, ""
}

// DefaultNowFields are the names of the message's fields that declare
// Default<T, "now"> (D88), in declaration order.
func (q QueueInfo) DefaultNowFields() []string {
	var out []string
	for _, f := range q.Fields {
		if f.DefaultNow {
			out = append(out, f.Name)
		}
	}
	return out
}

// sqliteQueueRefusal says why the SQLite queue client cannot hold a field
// whose column, or each element, is of SQL type sqlType, or is "": a JSON
// column holds any value as its text.
func sqliteQueueRefusal(field QueueFieldInfo, sqlType string) string {
	if field.JSON {
		return ""
	}
	return sqlutil.SQLiteQueueRefusal(sqlType)
}

// queueDocLines splits a comment into lines, each with "*/" escaped so it
// cannot close the class's JSDoc early (codegen.JSDocEscape), or returns
// none for an empty one.
func queueDocLines(doc string) []string {
	doc = strings.TrimSpace(doc)
	if doc == "" {
		return nil
	}
	var lines []string
	for _, line := range strings.Split(doc, "\n") {
		lines = append(lines, codegen.JSDocEscape(strings.TrimSpace(line)))
	}
	return lines
}

// WrittenQueues are the queues queues.ts writes.
func (o *ModuleOutput) WrittenQueues() []QueueInfo {
	var out []QueueInfo
	for _, q := range o.Queues {
		if q.Unsupported == "" {
			out = append(out, q)
		}
	}
	return out
}

// QueuesOnSQLite reports whether a queue queues.ts writes carries its
// statements on SQLite.
func (o *ModuleOutput) QueuesOnSQLite() bool {
	for _, q := range o.WrittenQueues() {
		if q.SQLiteStatements != nil {
			return true
		}
	}
	return false
}

// HasTenantScopedQueues reports whether any queue queues.ts writes is
// @tenantScoped (#923).
func (o *ModuleOutput) HasTenantScopedQueues() bool {
	for _, q := range o.WrittenQueues() {
		if q.TenantScoped {
			return true
		}
	}
	return false
}

// LeftOutQueues are the queues queues.ts leaves out, each with why.
func (o *ModuleOutput) LeftOutQueues() []QueueInfo {
	var out []QueueInfo
	for _, q := range o.Queues {
		if q.Unsupported != "" {
			out = append(out, q)
		}
	}
	return out
}

// tsTemplateLiteral is s as a TypeScript template literal, which holds its
// newlines as they are. A queue's statement holds no backquote, backslash
// or `${`, since its identifiers are snake case; one that did is refused
// rather than written wrong.
func tsTemplateLiteral(s string) (string, error) {
	if strings.ContainsAny(s, "`\\") || strings.Contains(s, "${") {
		return "", fmt.Errorf("tsgen: the statement %q holds a character a template literal escapes", s)
	}
	return "`" + s + "`", nil
}
