package ormgen

import (
	"fmt"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/queueplan"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// Queue is a queue of the schema (docs/stack-model.md, section 8.8, D53):
// its message type, its table, its arguments with their defaults, and the
// message's fields, each a column of the table. The ORM enqueues a message
// in the caller's transaction (EnqueueOrderPlaced) and claims, completes,
// fails, extends and releases messages for a worker (OrderPlacedQueue), on
// Postgres, the Go ORM's one dialect. A field reaches its column and comes
// back as a table's field does through a repository: the same conversions,
// the same JSON encoding of a JSON column, and the same scans.
type Queue struct {
	// Name is the @queue class, the message's type in the types package.
	Name string

	// DocLines are the lines of the class's comment, which the queue type's
	// comment quotes after a blank line; none without one.
	DocLines []string

	// TableName is the queue's table, QuotedTableName quoted for SQL.
	TableName       string
	QuotedTableName string

	// Retries, BackoffSeconds, MaxBackoffSeconds, LeaseSeconds and
	// RetainSeconds are the queue's arguments with their defaults
	// (registry.QueueSettingsOf).
	Retries           int
	BackoffSeconds    int
	MaxBackoffSeconds int
	LeaseSeconds      int
	RetainSeconds     int

	// Fields are the message's fields, in declaration order, each the
	// column of its name.
	Fields []Field

	// Statements are the queue's statements on Postgres, which the
	// TypeScript types' queues.ts carries too (sqlutil.QueueStatements).
	Statements sqlutil.QueueStatements

	// SQLiteFields are the message's fields as queues_sqlite.go converts
	// them, and SQLiteStatements the queue's statements on SQLite
	// (sqlutil.SQLiteQueueStatements), which queues.ts and queues.rs carry
	// too, for a DB service that lists the sqlite dialect; nil otherwise,
	// or for a queue whose message SQLiteUnsupported says SQLite's clients
	// cannot hold (D53, amended).
	SQLiteFields      []SQLiteQueueField
	SQLiteStatements  *sqlutil.QueueStatements
	SQLiteUnsupported string

	// TenantScoped reports whether this queue carries a tenant_id column
	// (#923): Enqueue requires a tenant in ctx and stamps tenant_id, and
	// Claim returns tenant_id on <Queue>Claim.
	TenantScoped bool
}

// HasTenantQueues reports whether any generated queue is tenant-scoped (#923).
func (o *ORMOutput) HasTenantQueues() bool {
	for _, q := range o.Queues {
		if q.TenantScoped {
			return true
		}
	}
	return false
}

// HasTenantSQLiteQueues reports whether any generated SQLite queue is tenant-scoped (#923).
func (o *ORMOutput) HasTenantSQLiteQueues() bool {
	for _, q := range o.SQLiteQueues() {
		if q.TenantScoped {
			return true
		}
	}
	return false
}

// SQLiteQueueField is a field of a queue's message as the SQLite queue
// converts it between its JSON form, the member Name, and its column, as
// the TypeScript and Rust clients mark it: a JSON value as its text, a
// list as a JSON array, an enum's Default for an unset member, {} for an
// unset required map (EmptyMap), a UUID as its lowercase hyphenated text, a
// timestamp in RFC 3339 in UTC, a boolean as 1 or 0, and a duration, or each
// element of a list of them, as its canonical text.
type SQLiteQueueField struct {
	Name       string
	Column     string
	JSON       bool
	List       bool
	Default    string
	DefaultNow bool
	EmptyMap   bool
	UUID       bool
	Timestamp  bool
	Boolean    bool
	Interval   bool
	Numeric    bool
}

// queuesOf reads the schema's queues, sorted by name. It refuses a field
// the queues do not hold yet: a union and a list of Generic.JSON values in
// a native array, which the TypeScript and Rust clients leave out too.
// Locations and durations, single or in a list, it holds (D53, amended).
func queuesOf(schema *ir.Schema, scalars map[string]scalarLookup, unionNames, enumNames map[string]bool, sqlite bool, shapes codegen.GoOptionalShapes) ([]Queue, error) {
	plans, err := queueplan.Plan(schema, sqlite)
	if err != nil {
		return nil, err
	}
	sqlTypes := sqlutil.ScalarSQLTypes(schema)
	queues := make([]Queue, 0, len(plans))
	for _, p := range plans {
		q := Queue{
			Name:              p.Name,
			DocLines:          docLines(p.Doc),
			TableName:         p.TableName,
			QuotedTableName:   p.Table,
			Retries:           p.Settings.Retries,
			BackoffSeconds:    p.Settings.BackoffSeconds,
			MaxBackoffSeconds: p.Settings.MaxBackoffSeconds,
			LeaseSeconds:      p.Settings.LeaseSeconds,
			RetainSeconds:     p.Settings.RetainSeconds,
			Statements:        p.Statements,
			TenantScoped:      p.TenantScoped,
		}
		for _, pf := range p.Fields {
			f := pf.Def
			field := extractField(f, schema, scalars, unionNames, shapes)
			if enumNames[field.IRType] && field.IsRequired && !field.IsArray && f.Default != nil {
				field.EnumDefault = *f.Default
			}
			switch {
			case field.IsUnion:
				return nil, fmt.Errorf("queue %s: field %s is a union, which a queue's message does not hold yet; hold it in a @jsonField type", p.Name, f.Name)
			case field.NativeGenericJSONList():
				return nil, fmt.Errorf("queue %s: field %s is a list of Generic.JSON values, which a queue's message does not hold yet; hold it in a @jsonField type", p.Name, f.Name)
			}
			q.Fields = append(q.Fields, field)
			kind := ""
			if !field.IsJSONField {
				colType := sqlutil.ColumnType(schema, f, sqlTypes)
				kind = sqlutil.QueueKindOf(colType)
				if refusal := sqlutil.SQLiteQueueRefusal(colType); refusal != "" && q.SQLiteUnsupported == "" {
					q.SQLiteUnsupported = fmt.Sprintf("field %s %s", f.Name, refusal)
				}
			}
			q.SQLiteFields = append(q.SQLiteFields, SQLiteQueueField{
				Name:       f.Name,
				Column:     field.QuotedDBName,
				JSON:       field.IsJSONField || field.IsVector || field.IsVectorList, // a vector is its JSON text on SQLite (#662)
				List:       field.NativeList() && !field.IsVectorList,
				Default:    field.EnumDefault,
				DefaultNow: field.DefaultsToNow,
				EmptyMap:   field.JSONContainer() && field.JSONKind == sqlutil.JSONObject && field.IsRequired,
				UUID:       kind == sqlutil.QueueKindUUID,
				Timestamp:  kind == sqlutil.QueueKindTimestamp,
				Boolean:    kind == sqlutil.QueueKindBoolean,
				Interval:   field.IsInterval || field.IsIntervalList,
				Numeric:    field.IsDecimal,
			})
		}
		// The Go ORM classifies a field by its own rules (an encrypted
		// field is its ciphertext's TEXT), so it decides on SQLite itself
		// rather than taking the plan's SQLiteUnsupported.
		switch {
		case !sqlite:
			q.SQLiteFields, q.SQLiteUnsupported = nil, ""
		case q.SQLiteUnsupported != "":
			q.SQLiteFields = nil
		default:
			statements := sqlutil.SQLiteQueueStatements(p.Spec)
			q.SQLiteStatements = &statements
		}
		queues = append(queues, q)
	}
	return queues, nil
}

// HasJSONDefaults reports whether a list or a map of the message has a default
// that an enqueue fills in (Field.JSONDefault).
func (q Queue) HasJSONDefaults() bool { return anyJSONDefault(q.Fields) }

// HasSQLiteQueueMaps reports whether a queue queues_sqlite.go writes has a
// required map, which a message without one stores as {}.
func (o *ORMOutput) HasSQLiteQueueMaps() bool {
	return slices.ContainsFunc(o.SQLiteQueues(), func(q Queue) bool {
		return slices.ContainsFunc(q.SQLiteFields, func(f SQLiteQueueField) bool { return f.EmptyMap })
	})
}

// SQLiteQueues are the queues queues_sqlite.go claims on SQLite.
func (o *ORMOutput) SQLiteQueues() []Queue {
	var out []Queue
	for _, q := range o.Queues {
		if q.SQLiteStatements != nil {
			out = append(out, q)
		}
	}
	return out
}

// SQLiteLeftOut are the queues of a database that lists the sqlite dialect
// which queues_sqlite.go leaves out, each with why.
func (o *ORMOutput) SQLiteLeftOut() []Queue {
	var out []Queue
	for _, q := range o.Queues {
		if q.SQLiteUnsupported != "" {
			out = append(out, q)
		}
	}
	return out
}

// docLines splits a comment into lines, after a blank one, or returns none
// for an empty comment.
func docLines(doc string) []string {
	doc = strings.TrimSpace(doc)
	if doc == "" {
		return nil
	}
	lines := []string{""}
	for _, line := range strings.Split(doc, "\n") {
		lines = append(lines, strings.TrimSpace(line))
	}
	return lines
}

// QueueScanTemp is the Go type of the variable a claim scans the field's
// column into before it copies the value into the message, as a
// repository scans a table's field, or "" when it scans into the message's
// field itself.
func (f Field) QueueScanTemp() string {
	switch {
	case f.IsJSONField:
		return "[]byte"
	case f.ScansElementPointers():
		return "[]*" + f.ListElementScanType()
	case f.IsVector || f.IsVectorList:
		return ""
	case f.IsGeoPointList:
		return "[]pgtype.Point"
	case f.IsGeoPoint:
		return "pgtype.Point"
	case f.IsInterval && f.IsNullableScalar:
		return "*time.Duration"
	case f.IsInterval:
		return "time.Duration"
	case !f.IsArray && f.IsDateLike:
		return f.CalendarScanType()
	case !f.IsRequired && !f.IsArray && f.GoType == "string" && !f.IsNullableBool:
		return "sql.NullString"
	case !f.IsRequired && !f.IsArray:
		return "*" + f.GoType
	}
	return ""
}

// QueuesImportSQL, QueuesImportReflect and QueuesImportPgtype report
// whether queues.go uses database/sql (an optional string field), reflect
// (an optional field whose zero value is no nil) and pgtype (a date field,
// or a location or list of locations, which crosses as a POINT or POINT[]).
func (o *ORMOutput) QueuesImportSQL() bool {
	return queuesNeed(o.Queues, func(f Field) bool { return f.QueueScanTemp() == "sql.NullString" })
}

func (o *ORMOutput) QueuesImportReflect() bool {
	return queuesNeed(o.Queues, func(f Field) bool { return (!f.IsRequired || f.IsAutoGenerated) && !f.OptionalNilCheck })
}

func (o *ORMOutput) QueuesImportPgtype() bool {
	return queuesNeed(o.Queues, func(f Field) bool {
		return (!f.IsArray && f.IsDateLike && f.QueueScanTemp() == f.CalendarScanType()) || f.IsGeoPoint || f.IsGeoPointList
	})
}

// HasInterval reports whether a field of the queue is a duration or a list
// of durations, which crosses as its microseconds rather than as a table's
// field does.
func (q Queue) HasInterval() bool {
	return q.needs(func(f Field) bool { return f.IsInterval || f.IsIntervalList })
}

// needs reports whether a field of the queue matches.
func (q Queue) needs(match func(Field) bool) bool {
	for _, f := range q.Fields {
		if match(f) {
			return true
		}
	}
	return false
}

// queuesNeed reports whether a field of any queue matches.
func queuesNeed(queues []Queue, match func(Field) bool) bool {
	for _, q := range queues {
		if q.needs(match) {
			return true
		}
	}
	return false
}
