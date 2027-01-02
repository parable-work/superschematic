// Package queueplan plans the queues of a DB schema once for every
// language that writes them (D53, D65; docs/stack-model.md, section 8.8):
// each queue's settings, table, tenant scope, statements on Postgres and
// SQLite, and the column each field of its message writes, classified as
// the TypeScript and Rust queue clients read it. The Go ORM, queues.ts and
// queues.rs each write a plan in their own syntax, so the three agree on
// what a queue is by construction rather than by a parity test.
package queueplan

import (
	"fmt"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// Queue is the plan of one @queue class.
type Queue struct {
	// Def is the @queue class.
	Def *ir.TypeDef

	// Name is the class, the message's type.
	Name string

	// Doc is the class's comment (codegen.DocText), which each language
	// splits into lines and escapes in its own syntax.
	Doc string

	// TableName is the queue's table, and Table the same quoted for SQL
	// where it must be.
	TableName string
	Table     string

	// Settings are the queue's arguments with their defaults.
	Settings registry.QueueSettings

	// TenantScoped reports whether the queue carries a tenant_id column
	// (#923): a @tenantScoped class in a schema with tenancy. Its
	// statements are scoped to match.
	TenantScoped bool

	// Fields are the message's fields, in declaration order, the order a
	// claim returns their columns in.
	Fields []Field

	// Unsupported says why the TypeScript and Rust queue clients cannot
	// write and read back the message yet, naming the first field they
	// cannot hold. Empty for a queue they hold.
	Unsupported string

	// SQLiteUnsupported says why the queue has no statements on SQLite in
	// a database whose DB service lists the sqlite dialect: the first
	// field the SQLite clients cannot hold. Empty otherwise.
	SQLiteUnsupported string

	// Spec is what the statements are written from.
	Spec sqlutil.QueueSpec

	// Statements are the queue's statements on Postgres.
	Statements sqlutil.QueueStatements

	// SQLiteStatements are its statements on SQLite, for a database that
	// lists the sqlite dialect, or nil: one that does not, or a queue whose
	// message SQLiteUnsupported says the SQLite clients cannot hold.
	SQLiteStatements *sqlutil.QueueStatements
}

// Field is a field of a queue's message and its column, as the TypeScript
// QueueDefinition and the Rust descriptor carry it: the JSON names are the
// keys both runtimes' parsers read.
type Field struct {
	// Def is the field.
	Def *ir.FieldDef `json:"-"`

	// Name is the message's member, as its type serializes it, and Column
	// its column, quoted for SQL where it must be, as the Go ORM quotes it.
	Name   string `json:"name"`
	Column string `json:"column"`

	// JSON is a value the column holds as JSON: a @jsonField type, a map,
	// a list of lists, or a JSON scalar, as the Go ORM marshals each.
	JSON bool `json:"json,omitempty"`

	// Shape is the kind of JSON value a JSON column holds for the field's
	// type (sqlutil.QueueJSONShape), which a claim holds the row to as Go's
	// types do: "object" or "list". Empty for a JSON scalar, which holds
	// any value, and for a column that is not JSON.
	Shape string `json:"shape,omitempty"`

	// List is a list the column holds as a Postgres array.
	List bool `json:"list,omitempty"`

	// Default is the schema's default of an enum field, which a message
	// that leaves the field unset writes, as the Go ORM writes it.
	Default string `json:"default,omitempty"`

	// DefaultNow is true for a required date, time or timestamp field that
	// declares Default<T, "now"> (D88), whose column the database fills in
	// when an enqueue leaves the member absent, null or empty.
	DefaultNow bool `json:"defaultNow,omitempty"`

	// Point is a location, {lat, lon}, or each element of a list, the
	// column holds as a POINT or POINT[], written as (lon,lat) as the Go ORM
	// writes a pgtype.Point. Interval is a duration, or each element of a
	// list, it holds as an INTERVAL or INTERVAL[], written as its whole
	// microseconds as the Go ORM writes a time.Duration through pgx.
	Point    bool `json:"point,omitempty"`
	Interval bool `json:"interval,omitempty"`

	// UUID, Timestamp and Boolean mark a column, or each element of a
	// list, that holds a UUID, a timestamp or a boolean, which the clients
	// convert on SQLite (sqlutil.QueueKindOf): a UUID to its lowercase
	// hyphenated text, a timestamp to RFC 3339 in UTC, and a boolean to 1
	// or 0, read back as true or false.
	UUID      bool `json:"uuid,omitempty"`
	Timestamp bool `json:"timestamp,omitempty"`
	Boolean   bool `json:"boolean,omitempty"`

	// Numeric marks a NUMERIC or NUMERIC[] column (Generic.Decimal), whose
	// value crosses as canonical decimal text.
	Numeric bool `json:"numeric,omitempty"`

	// Vector marks a pgvector vector(n) or vector(n)[] column
	// (Embedding.Vector), of Dimensions numbers, which crosses as
	// pgvector's text, [0.5,-1].
	Vector     bool `json:"vector,omitempty"`
	Dimensions int  `json:"dimensions,omitempty"`
}

// Plan plans the queues of schema, sorted by name. sqlite is whether the
// DB service lists the sqlite dialect, whose statements each queue then
// carries beside Postgres's (D53, amended). It refuses a queue whose
// arguments registry.CheckQueue refuses.
func Plan(schema *ir.Schema, sqlite bool) ([]Queue, error) {
	sqlTypes := sqlutil.ScalarSQLTypes(schema)
	var queues []Queue
	for _, td := range schema.Queues() {
		if err := registry.CheckQueue(td.Queue); err != nil {
			return nil, fmt.Errorf("queue %s: %w", td.Name, err)
		}
		table := sqlutil.QueueTableName(td)
		q := Queue{
			Def:          td,
			Name:         td.Name,
			Doc:          codegen.DocText(td.Description, td.Comment),
			TableName:    table,
			Table:        sqlutil.QuoteIdentifier(table),
			Settings:     registry.QueueSettingsOf(td.Queue),
			TenantScoped: td.TenantScoped && schema.HasTenancy(),
			Fields:       []Field{},
		}
		var columns []string
		for _, f := range td.Fields {
			if f == nil {
				continue
			}
			colType := sqlutil.ColumnType(schema, f, sqlTypes)
			field, unsupported := planField(schema, f, sqlTypes, colType)
			if unsupported != "" && q.Unsupported == "" {
				q.Unsupported = fmt.Sprintf("field %s %s", f.Name, unsupported)
			}
			if !field.JSON && q.SQLiteUnsupported == "" {
				if refusal := sqlutil.SQLiteQueueRefusal(colType); refusal != "" {
					q.SQLiteUnsupported = fmt.Sprintf("field %s %s", f.Name, refusal)
				}
			}
			q.Fields = append(q.Fields, field)
			columns = append(columns, field.Column)
		}
		q.Spec = sqlutil.QueueSpecOf(td, q.Table, columns, q.Settings.RetainSeconds > 0)
		q.Spec.TenantScoped = q.TenantScoped
		q.Statements = sqlutil.PostgresQueueStatements(q.Spec)
		switch {
		case !sqlite:
			q.SQLiteUnsupported = ""
		case q.SQLiteUnsupported == "":
			statements := sqlutil.SQLiteQueueStatements(q.Spec)
			q.SQLiteStatements = &statements
		}
		queues = append(queues, q)
	}
	return queues, nil
}

// planField is a field of a queue's message and its column of SQL type
// colType, or why the TypeScript and Rust queue clients cannot hold it yet.
// It classifies the field as the Go ORM does (ormgen's extractField), so
// every language writes each column alike.
func planField(schema *ir.Schema, f *ir.FieldDef, sqlTypes map[string]string, colType string) (Field, string) {
	ref := f.TypeRef
	field := Field{
		Def:    f,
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
	field.DefaultNow = f.Required && !ref.IsArray && !ref.IsMap && codegen.IsDefaultNow(ref.Name, f.Default, schema.Scalars[ref.Name])
	return field, ""
}
