// Package behaviorlayout is the layout of the tables that compose behaviors
// (D103, #587): how a host's adapter maps the pure core's
// logical names onto a build-time project's tables and columns. A
// behavior adds no code to any adapter or generator; each reads the layout
// document this package writes, which the generated TypeScript ORM embeds
// in its orm.ts and the HTTP runtime's adapter
// (runtime/http/typescript/src/rules.ts) reads.
//
// The layout rule lives here and nowhere else in Go: [OwnedFieldName] and
// [OwnedColumn] name the field and the column a behavior's declared field
// takes on a table, the loader's pass that adds the owned fields calls
// them, and [Of] reads the fields that pass added. The core's README
// (runtime/engine/rust/rules/README.md, "Logical names and a host's
// layout") states the same rule for the adapters of every language.
//
// The document of a schema is a [Layout]: each table that composes
// behaviors as a table, implemented or anchored on its fields, by its
// type's name. For an Order whose status is a Workflow:
//
//	{
//	  "types": {
//	    "Order": {
//	      "type": "Order",
//	      "table": "order",
//	      "key": { "field": "id", "column": "id", "type": "Identity.UUID" },
//	      "version": "_version",
//	      "live": { "column": "deleted_at" },
//	      "own": [
//	        { "field": "title", "column": "title", "type": "string" }
//	      ],
//	      "uses": [
//	        {
//	          "id": "status",
//	          "behavior": "Workflow",
//	          "anchor": "status",
//	          "member": "status",
//	          "fields": [
//	            { "name": "status", "field": "status", "column": "status", "type": "string", "value": true },
//	            { "name": "enteredAt", "field": "statusEnteredAt", "column": "status_entered_at", "type": "Temporal.DateTime", "convert": "epochMillis" }
//	          ],
//	          "operations": [ { "name": "transition", "writes": true } ]
//	        }
//	      ],
//	      "spec": {
//	        "name": "Order",
//	        "uses": [
//	          {
//	            "behavior": "Workflow",
//	            "config": { "initial": "draft", "states": ["draft", "paid", "shipped"], "transitions": [{ "from": "draft", "to": "paid" }, { "from": "paid", "to": "shipped" }] },
//	            "anchor": { "field": "status" }
//	          }
//	        ],
//	        "fields": [
//	          { "name": "title", "type": "string" }
//	        ]
//	      }
//	    }
//	  }
//	}
//
// A use the table implements, `implements Timers<Ticket, { ... }>`, has no
// anchor and sits under its member (timers); each sub-table its behavior
// declares is in the use's tables, by its declared name, with its table,
// its column of the row's key, its key and its fields; a table whose
// behaviors arm deadlines names its deadline queue's table and columns in
// deadlines (testdata/fixture-timers-db.layout.json is the whole document
// of such a schema); and a table whose writes its behaviors hear, or
// another table's do through a relation of it, names its change queue's
// table and columns in changes, and its spec's fields name each to-one
// relation an own field holds the key of
// (testdata/fixture-reactions-db.layout.json); and a table with a scalar
// createdBy that a Workflow transition's by names names it in audit, which
// a row read holds among its own fields and its spec's fields list after
// them (testdata/fixture-workflow-principals-db.layout.json).
//
// Beside types, a schema with a version graph and a table that composes
// Comments has members ([Member], #1037): each graph member by its type's
// name, with its table, its entity key, ref, tombstone and root columns,
// the root's type, table and key and the graph's ref table, so an adapter
// answers a ref block that names a member by its entity key.
package behaviorlayout

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/behaviorconfig"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// VersionColumn is the column a table that composes a behavior holds each
// row's version in: @optimistic's _version, which a trigger bumps on every
// update (BEFORE UPDATE on Postgres, AFTER UPDATE on SQLite and D1) and
// every change set holds a written row to (D103).
const VersionColumn = "_version"

// Convert says how an adapter converts a field's value between the core's
// JSON and the column that holds it.
type Convert string

const (
	// ConvertNone is a column that holds the core's value as it is: a
	// string, a number or a boolean, and a JSON column its JSON.
	ConvertNone Convert = ""

	// ConvertEpochMillis is a timestamp the core holds as epoch
	// milliseconds, the time a command runs at being one, in a column of a
	// date-time type: on Postgres a TIMESTAMPTZ, bound and read as a Date;
	// on SQLite a TEXT of the instant as Date.prototype.toISOString writes
	// it, read back with Date.parse.
	ConvertEpochMillis Convert = "epochMillis"

	// ConvertLocalDateTime is a wall date-time (Temporal.LocalDateTime),
	// which names no instant and which the core holds as its canonical
	// text, 2026-10-31T09:00:00: the seconds always, a fraction only when
	// not zero. Its column is a TIMESTAMP on Postgres, bound as the text
	// and read back as it, whatever the driver reads one as (a Date, a
	// time.Time, 2026-10-31 09:00:00); on SQLite a TEXT of it, read back
	// in the canonical form whichever form it holds.
	ConvertLocalDateTime Convert = "localDateTime"
)

// ConvertOf is how an adapter converts a value of the IR type typeName: a
// date-time type ([codegen.GuessScalarTraits]) is epoch milliseconds in
// the core, a wall date-time is its canonical text, and every other type
// is its value as it is.
func ConvertOf(typeName string) Convert {
	traits := codegen.GuessScalarTraits(typeName)
	switch {
	case traits.IsLocalDateTimeLike:
		return ConvertLocalDateTime
	case traits.IsDateTimeLike:
		return ConvertEpochMillis
	}
	return ConvertNone
}

// convertOfRef is how an adapter converts a field of type ref: ConvertOf
// its type for a value, and none for a list or a map, whose elements no
// adapter converts, so a list of date-times reaches the core as the column
// holds it.
func convertOfRef(ref ir.TypeRef) Convert {
	if ref.IsArray || ref.IsMap {
		return ConvertNone
	}
	return ConvertOf(ref.Name)
}

// columnOf is the column of the field named field, of type ref, which the
// column named column holds: its type's name, how an adapter converts it,
// and whether it holds a list of that type (a list of lists is JSON, which
// the layout does not mark).
func columnOf(field, column string, ref ir.TypeRef) Column {
	return Column{Field: field, Column: column, Type: ref.Name, Convert: convertOfRef(ref), List: ref.IsArray && !ref.IsArrayOfArrays && !ref.IsMap}
}

// Layout is the layout document of a DB schema: each table that composes a
// behavior as a table (ir.TypeDef.TableBehaviors: implements and field
// uses), by its type's name. A table with none is not in it, and a schema
// with none has no document.
type Layout struct {
	// Database is the DB service name (schema.Name), prefixed onto queue wake
	// keys ("<database>/<queue>", D145).
	Database string            `json:"database,omitempty"`
	Types    map[string]*Table `json:"types"`
	// Declarations are the declaration files of the declarative behaviors
	// (D103's step 5) the tables' uses name, by name: behaviors whose
	// declarations state their rules, which no Rust implements. An adapter
	// hands them to its core (the bindings' declare) before it checks the
	// layout's specs. Absent when no use names one.
	Declarations []json.RawMessage `json:"declarations,omitempty"`
	// Permissions is where an adapter answers the core's permissions read
	// (D200): the schema's identity tables; absent for a schema with none,
	// or whose tables compose no Approvals.
	Permissions *Permissions `json:"permissions,omitempty"`
	// Members are the members of the schema's version graphs, by type name,
	// which a Comments ref block may name by entity key (#1037): apart from
	// Types, since a member's entity key is no row's key and its type
	// composes no behavior of its own account. A member whose table
	// composes behaviors is in both. Absent for a schema with no version
	// graph, or whose tables compose no Comments.
	Members map[string]*Member `json:"members,omitempty"`
	// TenantTables lists every @tenantScoped SQL table and queue in the schema
	// (main tables, behavior sub-tables, shared behavior tables such as
	// Numbering counts, behavior queues, and tenant-scoped identity tables)
	// in sorted order so every language's behaviors store enforces tenant
	// isolation even under Postgres superusers or SQLite (#923).
	TenantTables []string `json:"tenantTables,omitempty"`
	// Features is what runtime mode's handler reads of a table's features
	// that are no behavior's (rustgen.RuntimeFeatures, #1325). Only a
	// publish's layout has it (`migrate plan --request` with layout), and
	// only for a schema that declares one.
	Features json.RawMessage `json:"features,omitempty"`
	// Borrowed is what the types point at of the service a build made in the
	// same database (#1325). Only a publish's layout has it, and only when
	// one of its types points there.
	Borrowed *Borrowed `json:"borrowed,omitempty"`
}

// Borrowed is what a published service's types borrow of a compiled service
// that stands in the same database (#1325): the tables they point at, which
// that service's build made and migrates, and those its tables point at in
// turn. A runtime environment reads a row of one, held to its type's own
// audience, and writes none.
type Borrowed struct {
	// Service is the compiled service, and Model the hash of the model its
	// database records, which the columns below were read from.
	Service string `json:"service"`
	Model   string `json:"model"`
	// Types lays each borrowed table out as a table that composes no
	// behavior, by its type's name.
	Types map[string]*Table `json:"types"`
	// Documents are the types' declarations, reduced to what a read of
	// their tables needs, as schema documents of the service.
	Documents []json.RawMessage `json:"documents"`
	// Tables are the tables, by name.
	Tables map[string]*BorrowedTable `json:"tables"`
}

// BorrowedTable is a table a published service borrows (#1325): what the
// runtime reads of it, and what a later deploy of its own service must
// keep.
type BorrowedTable struct {
	// Type is the table's type.
	Type string `json:"type"`
	// Columns are the columns the type's fields are read from, each with its
	// SQL type as the recorded model spells it.
	Columns map[string]string `json:"columns"`
	// Pinned are the columns the database itself needs for what the
	// published service made, sorted: the key a foreign key of it
	// references, and the columns its triggers read. By are the published
	// members that point at the table, sorted ("Record.page"). Both are
	// empty for a table only another borrowed one points at.
	Pinned []string `json:"pinned"`
	By     []string `json:"by"`
}

// Table is the layout of one table that composes behaviors: where the core's
// logical names of its rows live.
type Table struct {
	// Type is the type's name, as the core names it ([TypeSpec.Name]).
	Type string `json:"type"`

	// Table is the table, unquoted (sqlutil.TableName).
	Table string `json:"table"`

	// Key is the primary key: the field the core's row key names, its
	// column (sqlutil.KeyColumnOf) and its IR type, which the adapter
	// converts the core's string key to.
	Key Column `json:"key"`

	// Version is the column each row's version is in, [VersionColumn]; ""
	// for a table in the layout read-only, which composes no behavior and
	// a use reads (registry.BehaviorReads, D152), whose rows an adapter
	// reads at version 0 and no command writes.
	Version string `json:"version"`

	// Live is the condition a row of a soft-deletable table is live under,
	// which the repository's reads hold its rows to; absent for a table
	// without deletedAt. The adapter reads and writes a live row alone, so
	// no command reaches a row the repository holds deleted: the core
	// refuses it as not_found, and a soft delete made under a command
	// moves the row (D103).
	Live *Live `json:"live,omitempty"`

	// Own are the type's own fields the core reads and writes: each a
	// column of the table, in column order, that a row's own fields
	// (superschematic_rules::Row.own), a create's own fields and an
	// update's patch name by Field. The key, the version, the owned fields,
	// the audit fields and internal metadata are not among them, and
	// neither is a relation's list, which holds no column. A to-one
	// relation's column is its target's key, which Field names as a
	// generated row holds it, <field>Id, typed as the target's key.
	Own []Column `json:"own"`

	// Audit are the audit fields of the table the core reads beside its own
	// fields and no command writes: createdBy (D87), a scalar column the
	// repositories stamp with an operation's caller, when a Workflow
	// transition's by or a StateRules state's by names it, or an Approvals
	// gate excludes the creator (D104); and createdAt, the time the
	// repositories stamp a create with, when a use is Numbering's, whose
	// assignNumber numbers a row in the year it was made (D103's step 4). A
	// row read holds each in its own fields by Field; a create's own fields,
	// an update's patch and a change set never carry one, and a write's
	// image (ImageColumns) leaves it out. Absent for a table without such a
	// column, and for one whose behaviors read none.
	Audit []Column `json:"audit,omitempty"`

	// UpdatedAt is the updatedAt column of a table a rule writes another
	// row of: a Reactions rule's (#818), the table a then's link points at,
	// the table a then's each names, and the table of a use whose
	// allTerminal or anyTerminal rule moves or sets it on a linking row's
	// write; and a table whose behavior's operations a rule of another row
	// calls (#587, calledOnBehaviors): Lease, Derived, Budget, Payments and
	// a supply Holds holds from. An adapter sets it to the database's clock
	// on an update of such a row's own or owned fields that is not the
	// command's own row, as a repository's update would; the command's own
	// row takes its caller's NowColumns. Absent for a table no rule writes
	// so, and for one with no scalar updatedAt.
	UpdatedAt string `json:"updatedAt,omitempty"`

	// Uses are the type's table uses, implements and field uses, in the
	// type's list order.
	Uses []Use `json:"uses"`

	// Deadlines is where the deadlines its behaviors arm are kept, the
	// queue the loader adds (D103); absent for a table whose behaviors arm
	// none.
	Deadlines *Deadlines `json:"deadlines,omitempty"`

	// Changes is the queue the table's change trigger writes a message of
	// for each write its behaviors hear (D103); absent for a table nothing
	// hears.
	Changes *Changes `json:"changes,omitempty"`

	// Events is the queue the events its behaviors emit are messages of
	// (D104); absent for a table whose behaviors emit none.
	Events *Events `json:"events,omitempty"`

	// SearchQueue is the indexing queue of a @searchable table (D155), woken
	// after a command writes a row of this table; absent for any other table.
	SearchQueue string `json:"searchQueue,omitempty"`

	// Fences are the table's @fenced counters (D119), in declaration order,
	// with unquoted column names (matching Table, Key, Version and Live),
	// which the rules adapters advance on row updates and soft deletes;
	// absent for a table with none.
	Fences []Fence `json:"fences,omitempty"`

	// Spec is the type as the core runs it.
	Spec TypeSpec `json:"spec"`
}

// Fence is a @fenced counter of a behavior table (D119): Column is the
// unquoted counter column and Covers are the unquoted covered columns
// (empty when the fence covers every update of the row).
type Fence struct {
	Column string   `json:"column"`
	Covers []string `json:"covers,omitempty"`
}

// Deadlines is the queue a table's deadlines are messages of (D103): one
// live message per row, use and deadline, due when the deadline falls
// due, which an adapter arms and clears as a change set's deadline changes
// say and a behavior worker claims. Each column is unquoted.
type Deadlines struct {
	// Queue is the queue's type: TicketDeadline.
	Queue string `json:"queue"`
	// Table is the queue's table: ticket_deadline_queue.
	Table string `json:"table"`
	// RowKey is the column of the row's key, which binds as the row
	// table's key binds.
	RowKey string `json:"rowKey"`
	// Use is the column of the use's id.
	Use string `json:"use"`
	// Name is the column of the deadline's name.
	Name string `json:"name"`
	// At is the column of the time it was armed to fall due at, epoch
	// milliseconds.
	At string `json:"at"`
	// Payload is the column of the arming's payload, JSON.
	Payload string `json:"payload"`
}

// Changes is a hearing table's change queue (D103), each column unquoted:
// one message per write of a row, whoever makes it, which the table's
// change trigger writes and a behavior worker claims and runs through the
// core's change command.
type Changes struct {
	// Queue is the queue's type: TicketChange.
	Queue string `json:"queue"`
	// Table is the queue's table: ticket_change_queue.
	Table string `json:"table"`
	// RowKey is the column of the written row's key, which binds as the
	// row table's key binds.
	RowKey string `json:"rowKey"`
	// Write is the column of what the write did: insert, update or delete.
	Write string `json:"write"`
	// At is the column of the write's time, epoch milliseconds by the
	// database's clock.
	At string `json:"at"`
	// Before is the column of the row's image before the write, JSON by
	// column; null for an insert.
	Before string `json:"before"`
	// After is the column of the row's image after the write, JSON by
	// column; null for a delete.
	After string `json:"after"`
}

// Events is a table's event queue (D104), each column unquoted: one message
// per event a behavior emits about a row, which an adapter writes in the
// command's transaction and a behavior worker claims and hands to the
// project's handler.
type Events struct {
	// Queue is the queue's type: TicketEvent.
	Queue string `json:"queue"`
	// Table is the queue's table: ticket_event_queue.
	Table string `json:"table"`
	// RowKey is the column of the key of the row the event is about, which
	// binds as the row table's key binds.
	RowKey string `json:"rowKey"`
	// Use is the column of the id of the use that emitted it.
	Use string `json:"use"`
	// Kind is the column of the event's kind, as its behavior declares it.
	Kind string `json:"kind"`
	// At is the column of the command's time, epoch milliseconds.
	At string `json:"at"`
	// Payload is the column of the event's payload, JSON.
	Payload string `json:"payload"`
}

// Live is the condition a live row of a soft-deletable table meets: its
// deletedAt column is NULL.
type Live struct {
	// Column is the deletedAt column, unquoted.
	Column string `json:"column"`
}

// Column is a field of a table and the column that holds it.
type Column struct {
	// Field is the field's name in the IR: the member a generated row
	// holds it under, and the name the core gives an own field.
	Field string `json:"field"`

	// Column is its column, unquoted.
	Column string `json:"column"`

	// Type is its IR type's name (string, number, boolean, or a scalar
	// such as Temporal.DateTime or Identity.UUID). An Encrypted<T> own
	// field's is string, whatever T is: its column holds the envelope's
	// text, which the core holds as it is (#609).
	Type string `json:"type"`

	// Convert is how the adapter converts its value; absent for none, and
	// for a list or a map, whose depth the column does not carry.
	Convert Convert `json:"convert,omitempty"`

	// List is true for a column that holds a list of Type (a Postgres
	// array, SQLite's JSON text of one): an @audience table's audience ids,
	// a uuid[] (D156), which an adapter converts element by element.
	// Absent for one value, and for a map.
	List bool `json:"list,omitempty"`

	// UUIDVersion is 7 for a key of which a create that names none makes a
	// version 7 UUID (AutoGenerate<T, { version: 7 }>); absent for any
	// other column, and for a key that is version 4.
	UUIDVersion int `json:"uuidVersion,omitempty"`
}

// Use is one use of a behavior on a table: implemented by the table, or
// anchored on one of its fields.
type Use struct {
	// ID is the use's id, by which the core names its owned fields,
	// sub-tables and operations: its anchor field's name, or the
	// behavior's name for an implements use.
	ID string `json:"id"`

	// Behavior is the behavior's registered name.
	Behavior string `json:"behavior"`

	// Anchor is the anchor field's name; an implements use, anchored on
	// the type, has none.
	Anchor string `json:"anchor,omitempty"`

	// Member is the name the use's operations sit under in a repository and
	// an SDK ([UseMember]): the anchor field, or the behavior's storage key
	// in camel case for an implements use (timers).
	Member string `json:"member"`

	// Fields are the behavior's declared fields that take a column, each
	// the column it takes on the table, in the declaration's order. An
	// untyped field of an implements use (Timers' deadlines, a read the
	// behavior computes) takes none and is not here.
	Fields []OwnedField `json:"fields"`

	// Operations are the behavior's declared operations on a row, in the
	// declaration's order: each a method of the generated repository under
	// the use's member (orm.order.status.transition,
	// orm.ticket.timers.fireTimer).
	Operations []Operation `json:"operations"`

	// Tables are the sub-tables the behavior keeps per row, in the
	// declaration's order; absent when it declares none.
	Tables []SubTable `json:"tables,omitempty"`

	// Shared are the tables the behavior keeps for the table as a whole
	// (D103's step 4: Numbering's counts), in the declaration's order;
	// absent when it declares none.
	Shared []SharedTable `json:"shared,omitempty"`

	// View are the behavior's fields the core's read of a row computes
	// (registry.ComputedAtRead: Comments' unread, each reader's own;
	// Rollups' values; Dependencies' blocked), in the declaration's order,
	// which the use's view reads through the core as the caller (the core's
	// read, #713, #812): a method of the generated repository under the
	// use's member (orm.ticket.comments.view, orm.project.rollups.view),
	// which a @computed field of a @source view reads; absent when it
	// declares none.
	View []string `json:"view,omitempty"`
}

// SharedTable is a table a use keeps for the type's table as a whole
// (D103's step 4), whose rows every row of the type shares: a table the
// loader adds, keyed by its declared key alone, with no column of a row's
// key, each row held to a version of its own, which a row's delete leaves.
type SharedTable struct {
	// Name is the table's name in the behavior's declaration (counts).
	Name string `json:"name"`

	// Table is the table, unquoted (invoice_number_counts).
	Table string `json:"table"`

	// Key is the declared key field and its column, the table's primary
	// key.
	Key OwnedField `json:"key"`

	// Fields are its other declared fields and their columns, in the
	// declaration's order.
	Fields []OwnedField `json:"fields"`

	// Version is the column each row's version is in, [VersionColumn].
	Version string `json:"version"`
}

// SubTable is one sub-table a use keeps per row (D103): a child table of
// the row the loader adds, keyed within the row by its declared key.
type SubTable struct {
	// Name is the table's name in the behavior's declaration, as the core
	// names it in a read and a change set (deadlines).
	Name string `json:"name"`

	// Table is the table, unquoted (ticket_timers_deadlines).
	Table string `json:"table"`

	// Row is the column holding the row's key, which binds as the row
	// table's key binds.
	Row string `json:"row"`

	// Key is the declared key field and its column.
	Key OwnedField `json:"key"`

	// Fields are its other declared fields and their columns, in the
	// declaration's order.
	Fields []OwnedField `json:"fields"`

	// SearchQueue is the parent table's @searchable indexing queue when writes
	// to this sub-table trigger search indexing (Comments messages on a
	// @searchable table that indexes comments, D155); absent otherwise.
	SearchQueue string `json:"searchQueue,omitempty"`
}

// OwnedField is a behavior's declared field and the column it takes.
type OwnedField struct {
	// Name is the field's declared name, as the core names it in a row's
	// owned fields and a change set's (enteredAt).
	Name string `json:"name"`

	Column

	// Value is true for the use's value field, the anchor field itself.
	Value bool `json:"value,omitempty"`
}

// Operation is one operation a behavior declares on a row or on the table
// as a whole: its name, whether it writes, as the core's declaration has
// it, and which of the two it runs on.
type Operation struct {
	Name   string `json:"name"`
	Writes bool   `json:"writes"`
	// Table is true for an operation of the table as a whole (D104), a
	// declaration's scope "schema": a repository method that takes no key,
	// which the adapters run as a command without a row.
	Table bool `json:"table,omitempty"`
	// AnswersRow is, of an operation of the table as a whole, the member of
	// its answer that names one of the table's rows, an object whose key is
	// the row's key in its wire form, or null for none (Aliased's resolve:
	// row; registry.TableOperationRow). The core reads every row, so the
	// adapters keep it to the caller (D156): to one who may not read the
	// row, they answer null there, as for an answer of no row. Empty for any
	// other operation.
	AnswersRow string `json:"answersRow,omitempty"`
	// Level is, on a table whose @audience lists levels (#1324), the level
	// the operation's caller needs on the row ([OperationLevel]). Empty on
	// any other table, where Writes says what it needs, and for an operation
	// of the table as a whole.
	Level string `json:"level,omitempty"`
	// Asks is "read", on a table with no levels, for an operation that writes
	// and declares that its caller need only read the row
	// (registry.BehaviorOperation.Asks): the adapters then ask no more, as a
	// table with levels asks its level read (#1360). Empty for any other.
	Asks string `json:"asks,omitempty"`
	// Creates is true for an operation beside its row that makes rows of the
	// table (registry.BehaviorOperation.Creates, Tree's copy, #1360): a
	// server stamps them as rows its caller made.
	Creates bool `json:"creates,omitempty"`
}

// OperationLevel is the level of td's @audience the operation op of its use
// ref needs on a row (#1324): the one operationLevels gives it, by
// Behavior.operation, else the declaration's, raised to one the table
// lists; "" for a table with no levels.
func OperationLevel(td *ir.TypeDef, ref ir.BehaviorRef, op registry.BehaviorOperation) string {
	if td.Audience == nil || len(td.Audience.Levels) == 0 {
		return ""
	}
	if level := td.Audience.OperationLevels[ref.Name+"."+op.Name]; level != "" {
		return level
	}
	return td.Audience.LevelAt(op.AudienceLevel())
}

// TypeSpec is the type as the core runs it: superschematic_rules::TypeSpec
// in its JSON shape, which serde writes in camelCase. Uses are in the
// type's list order, and Fields are its own fields ([OwnFields]) and then
// its audit fields ([AuditFields]), what a config that names a field is
// held to (a Timers field start, a Workflow transition's by).
type TypeSpec struct {
	Name        string      `json:"name"`
	Uses        []UseSpec   `json:"uses"`
	Fields      []FieldSpec `json:"fields,omitempty"`
	ValidatedBy []string    `json:"validatedBy,omitempty"`
	// HeardBy are the types whose behaviors hear a write of this type's rows
	// on the rows of their own it concerns (a Formulas' lookups and its
	// before, #1315).
	HeardBy []string `json:"heardBy,omitempty"`
}

// FieldSpec is one own field as the core takes it,
// superschematic_rules::FieldSpec: its name, its IR type's name, whether
// its values are instants, epoch milliseconds from the adapter, and the
// to-one relation whose target's key it holds, if any (D103).
type FieldSpec struct {
	Name     string        `json:"name"`
	Type     string        `json:"type"`
	DateTime bool          `json:"dateTime,omitempty"`
	Relation *RelationSpec `json:"relation,omitempty"`
	// Schema is the field's JSON Schema, given for a field a Derived use
	// of the table derives, the output a deriver asks for (D73,
	// DerivedOutput), for one a Formulas use computes, what its value is
	// held to (FormulaOutput), for one a Collaborative use names, and for a
	// RichText field of a table that composes Tree, whose copy rewrites the
	// document's references (#1360); absent for any other field.
	Schema json.RawMessage `json:"schema,omitempty"`
	// Uncopied marks a field a copy of a row leaves out (#1360), so the new
	// row takes its own: given on a table that composes Tree
	// (uncopiedFields), false on any other.
	Uncopied bool `json:"uncopied,omitempty"`
	// Owner marks the own field @audience names as the row's owner, given as
	// Uncopied is (#1360): a copy of a row belongs to who makes it. An owner
	// a write stamps (createdBy) is uncopied, and stamped anew.
	Owner bool `json:"owner,omitempty"`
	// Unrestored marks a field that restoring an earlier version of a row
	// leaves as it is (#1360), given on a table that composes Revisions
	// (unrestoredFields), false on any other.
	Unrestored bool `json:"unrestored,omitempty"`
	// Required marks a field that takes no null, given as Unrestored is:
	// restoring a version from before the field was there leaves its value.
	Required bool `json:"required,omitempty"`
	// Structured marks a field whose every value is an object or a list
	// (#1314), which SQLite keeps as its JSON text and an adapter may give
	// so: a formula and a Retries read the value and not the text. Given
	// for the tables of a schema with a Formulas use, whose formulas may
	// read any of them, and for the fields a table's Retries names (#1260);
	// false on any other (structuredSpec).
	Structured bool `json:"structured,omitempty"`
	// Secret marks a Secret<T> field, an Encrypted<T> one among them, given
	// as Unrestored is: a revision and a proposal keep its value, and are
	// answered without it.
	Secret bool `json:"secret,omitempty"`
}

// RelationSpec is a to-one relation an own field holds the key of, as the
// core's spec names it: the relation field's name and its target type.
type RelationSpec struct {
	Name string `json:"name"` // project
	Type string `json:"type"` // Project
}

// UseSpec is one use as the core takes it, superschematic_rules::UseSpec:
// the behavior's name, the config the schema gives it, absent when it
// gives none or gives {} (ir.CanonicalizeBehaviors stores {} as none,
// which the core checks as {}), and the anchor.
type UseSpec struct {
	Behavior string          `json:"behavior"`
	Config   json.RawMessage `json:"config,omitempty"`
	Anchor   Anchor          `json:"anchor"`
}

// Anchor is superschematic_rules::Anchor: the whole type, which writes as
// "type", or one field, which writes as {"field": "<name>"}.
type Anchor struct {
	// Field is the anchor field's name; empty for the whole type.
	Field string
}

// MarshalJSON writes the anchor as serde writes the core's: "type", or
// {"field": name}.
func (a Anchor) MarshalJSON() ([]byte, error) {
	if a.Field == "" {
		return []byte(`"type"`), nil
	}
	return json.Marshal(map[string]string{"field": a.Field})
}

// UnmarshalJSON reads the anchor as serde reads the core's.
func (a *Anchor) UnmarshalJSON(data []byte) error {
	var whole string
	if json.Unmarshal(data, &whole) == nil {
		if whole != "type" {
			return fmt.Errorf("behaviorlayout: anchor %q is not \"type\" or {\"field\": name}", whole)
		}
		a.Field = ""
		return nil
	}
	var field struct {
		Field string `json:"field"`
	}
	if err := json.Unmarshal(data, &field); err != nil || field.Field == "" {
		return fmt.Errorf("behaviorlayout: anchor %s is not \"type\" or {\"field\": name}", data)
	}
	a.Field = field.Field
	return nil
}

// OwnedFieldName is the name of the field a behavior's declared field takes
// on a type that carries the behavior on the field anchor (D103): the
// value field is the anchor field itself, and every other field is the
// anchor's name with the declared name after it in Pascal case (status and
// enteredAt: statusEnteredAt). The loader's pass names each owned field it
// adds by it.
func OwnedFieldName(anchor, declared string, value bool) string {
	if value {
		return anchor
	}
	return anchor + codegen.ToPascalCase(declared)
}

// OwnedColumn is the column a behavior's declared field takes on a table
// (D103), the layout rule of runtime/engine/rust/rules/README.md. On a
// field anchor f the value field is f's column and every other field is
// f's column, an underscore and the declared name in snake case (Workflow
// on status: status, status_entered_at). On a type anchor every field is
// the behavior's storage key ([StorageKey]), an underscore and the
// declared name in snake case (workflow_status, workflow_entered_at), so
// an own field of the same name sits beside it.
func OwnedColumn(use ir.BehaviorRef, declared string, value bool) string {
	if use.FieldAnchored() {
		column := codegen.ToSnakeCase(use.Field)
		if value {
			return column
		}
		return column + "_" + codegen.ToSnakeCase(declared)
	}
	return StorageKey(use.Name) + "_" + codegen.ToSnakeCase(declared)
}

// UseMember is the name a use's operations sit under in a repository and
// an SDK, and the use's sub-tables' names begin with (D103): its anchor
// field for a field use, the behavior's storage key in camel case for a
// use anchored on the type (Timers: timers; acme.Rating: acmeRating). The
// loader, the operations' expansion and the ORM generators call it.
func UseMember(use ir.BehaviorRef) string {
	return registry.BehaviorUseMember(use)
}

// SubTableTypeName is the name of the type the loader adds for the
// sub-table table of the use on the table row (D103): the row's type, the
// use's member and the table's name, in Pascal case
// (TicketTimersDeadlines). Its table is the name in snake case
// (ticket_timers_deadlines).
func SubTableTypeName(row string, use ir.BehaviorRef, table string) string {
	return row + codegen.ToPascalCase(UseMember(use)) + codegen.ToPascalCase(table)
}

// DeadlineQueueTypeName is the name of the queue the loader adds for the
// deadlines the behaviors of the table row arm (D103): TicketDeadline,
// whose table is ticket_deadline_queue.
func DeadlineQueueTypeName(row string) string {
	return row + "Deadline"
}

// ChangeQueueTypeName is the name of the queue the loader adds for the
// writes of the table row that its behaviors hear (D103): TicketChange,
// whose table is ticket_change_queue.
func ChangeQueueTypeName(row string) string { return row + "Change" }

// EventQueueTypeName is the name of the queue the loader adds for the
// events the behaviors of the table row emit about its rows (D104):
// TicketEvent, whose table is ticket_event_queue.
func EventQueueTypeName(row string) string { return row + "Event" }

// The fields of the event queue's message (D104), by the core's names of an
// outbox event: the key of the row it is about, the id of the use that
// emitted it, its kind, the command's time and its payload.
const (
	EventRowKeyField  = "rowKey"
	EventUseField     = "useId"
	EventKindField    = "kind"
	EventAtField      = "at"
	EventPayloadField = "payload"
)

// The fields of the change queue's message (D103): the written row's key,
// what the write did, when, and the row's image before and after it.
const (
	ChangeRowKeyField = "rowKey"
	ChangeWriteField  = "write"
	ChangeAtField     = "at"
	ChangeBeforeField = "before"
	ChangeAfterField  = "after"
)

// The fields of the deadline queue's message, by the core's names of a
// deadline (D103): the row's key, the use's id, the deadline's name, the
// time it was armed to fall due at and the arming's payload.
const (
	DeadlineRowKeyField  = "rowKey"
	DeadlineUseField     = "useId"
	DeadlineNameField    = "name"
	DeadlineAtField      = "at"
	DeadlinePayloadField = "payload"
)

// StorageKey is a behavior's name as a type anchor's columns begin with
// it: lowercased, each run of other characters one underscore (Workflow:
// workflow; acme.Rating: acme_rating).
func StorageKey(behavior string) string {
	return registry.BehaviorStorageKey(behavior)
}

// Of is the layout document of schema, a DB schema: [TableOf] of each
// table that composes a behavior as a table, by its type's name. It
// returns nil for a schema with none.
func Of(schema *ir.Schema, reg *registry.Registry) (*Layout, error) {
	return OfTables(schema, reg, nil)
}

// OfTables builds [Of] from the strict models a generator already made
// with sqlutil.TablesOf. A nil slice requests fresh models. When the
// schema imports types, a generator may have resolved additional enums
// and unions from dependencies; keep the layout's own resolution there.
func OfTables(schema *ir.Schema, reg *registry.Registry, models []sqlutil.TableModel) (*Layout, error) {
	if schema == nil {
		return nil, nil
	}
	var tables tableModels
	var layout *Layout
	for _, td := range sqlutil.TableTypes(schema) {
		if len(td.TableBehaviors()) == 0 {
			continue
		}
		if tables == nil {
			if models == nil || len(schema.Imports) != 0 {
				var err error
				models, err = sqlutil.TablesOf(schema, nil)
				if err != nil {
					return nil, err
				}
			}
			tables = indexTables(models)
		}
		table, err := tableOf(schema, td, tables, reg)
		if err != nil {
			return nil, err
		}
		if layout == nil {
			layout = &Layout{Database: schema.Name, Types: map[string]*Table{}}
		}
		layout.Types[td.Name] = table
	}
	if layout == nil {
		return nil, nil
	}
	declarations, err := declarationsOf(schema, reg)
	if err != nil {
		return nil, err
	}
	layout.Declarations = declarations
	if layout.Permissions, err = permissionsOf(schema); err != nil {
		return nil, err
	}
	if layout.Members, err = membersOf(schema, tables); err != nil {
		return nil, err
	}
	// A table a use reads beside its own row's (registry.BehaviorReads:
	// Recurrence's holidays and relative target, D152; Derived's
	// linked-row input target tables, D73/#650; and the tables Formulas'
	// paths reach, #1315) that composes no behavior is in the layout
	// read-only, so an adapter answers the core's reads of its rows. A
	// table a Formulas set reads composes a behavior, which the build
	// holds it to, so it is in the layout already.
	for _, td := range sqlutil.TableTypes(schema) {
		for _, ref := range td.TableBehaviors() {
			reads := registry.BehaviorReadsFor(ref)
			if ref.Name == "Derived" || ref.Name == "Formulas" {
				reads = append(reads, derivedReadTables(schema, td, ref)...)
			}

			for _, name := range reads {
				if layout.Types[name] != nil {
					continue
				}
				read, err := readTableOf(schema, name, tables)
				if err != nil {
					return nil, fmt.Errorf("behaviorlayout: table %s implements %s, which reads %s: %w", td.Name, ref.Name, name, err)
				}
				layout.Types[name] = read
			}
		}
	}
	// Mark tables targeted by an Approvals gate's requirementsFrom so the core
	// validates requirement rows at write time (#625).
	attachRequirementValidators(schema, layout)
	attachHeardBy(schema, layout, reg)
	attachUpdatedAt(schema, layout, tables, reg)
	layout.TenantTables = tenantTablesOf(schema)
	return layout, nil
}

// SpecFields returns the same fields as [SpecFields] for a table in this
// build layout. Operation and field narrowing can read the layout directly.
func (l *Layout) SpecFields(td *ir.TypeDef) []Column {
	if td == nil || l.Types[td.Name] == nil {
		return nil
	}
	t := l.Types[td.Name]
	return slices.Concat(t.Own, t.Audit)
}

// tenantTablesOf returns the sorted, deduplicated SQL table names of every
// @tenantScoped table and queue in schema when tenancy is enabled.
func tenantTablesOf(schema *ir.Schema) []string {
	if schema == nil || !schema.HasTenancy() {
		return nil
	}
	seen := map[string]bool{}
	var out []string
	for _, td := range schema.Types {
		if td == nil || !td.TenantScoped {
			continue
		}
		var tbl string
		if td.Queue != nil {
			tbl = sqlutil.QueueTableName(td)
		} else if td.Role == ir.RoleDBTable {
			tbl = sqlutil.TableName(td)
		}
		if tbl != "" && !seen[tbl] {
			seen[tbl] = true
			out = append(out, tbl)
		}
	}
	slices.Sort(out)
	return out
}

// derivedReadTables returns every target table reached by dotted to-one
// relation paths in the `from` inputs of a Derived use, or of a Formulas
// use (#1315), single-hop and multi-hop, and in the conditions of a
// Formulas' sets, in deterministic order, so BehaviorReads exposes them as
// read-only tables in the layout when they compose no behaviors of their
// own (D73, #650).
func derivedReadTables(schema *ir.Schema, td *ir.TypeDef, ref ir.BehaviorRef) []string {
	var out []string
	follow := func(from *ir.TypeDef, input string) {
		if !strings.Contains(input, ".") {
			return
		}
		segments := strings.Split(input, ".")
		cur := from
		for _, seg := range segments[:len(segments)-1] {
			if seg == "" || cur == nil {
				break
			}
			var target string
			for _, fd := range cur.Fields {
				if fd != nil && !fd.Owned() && !fd.TypeRef.IsArray && sqlutil.IsTableRelation(schema, fd) && fd.Name == seg {
					target = fd.TypeRef.Name
					break
				}
			}
			if target == "" {
				break
			}
			if !slices.Contains(out, target) {
				out = append(out, target)
			}
			cur = schema.Types[target]
		}
	}
	if ref.Name == "Derived" {
		config, ok := behaviorconfig.Read[behaviorconfig.Derived](ref)
		if !ok {
			return nil
		}
		for _, name := range slices.Sorted(maps.Keys(config.Fields)) {
			for _, input := range config.Fields[name].From {
				follow(td, input)
			}
		}
		return out
	}
	config, ok := behaviorconfig.Read[behaviorconfig.Formulas](ref)
	if !ok || len(config.Fields) == 0 {
		return nil
	}
	for _, name := range slices.Sorted(maps.Keys(config.Fields)) {
		for _, input := range config.Fields[name].From {
			follow(td, input)
		}
	}
	for _, name := range slices.Sorted(maps.Keys(config.Sets)) {
		set := config.Sets[name]
		for _, condition := range append([]map[string]json.RawMessage{set.Where}, set.Or...) {
			for _, member := range slices.Sorted(maps.Keys(condition)) {
				follow(schema.Types[set.Schema], member)
			}
		}
	}
	return out
}

// attachRequirementValidators records on each table targeted by an Approvals
// gate's requirementsFrom the gated table's name in Spec.ValidatedBy (#625).
func attachRequirementValidators(schema *ir.Schema, layout *Layout) {
	for _, td := range sqlutil.TableTypes(schema) {
		for _, ref := range td.TableBehaviors() {
			if ref.Name != "Approvals" || len(ref.Config) == 0 {
				continue
			}
			cfg, read := behaviorconfig.Read[behaviorconfig.Approvals](ref)
			if !read {
				continue
			}
			for _, gate := range cfg.Gates {
				if gate.RequirementsFrom == nil || gate.RequirementsFrom.Schema == "" {
					continue
				}
				reqTable := layout.Types[gate.RequirementsFrom.Schema]
				if reqTable == nil {
					continue
				}
				if !slices.Contains(reqTable.Spec.ValidatedBy, td.Name) {
					reqTable.Spec.ValidatedBy = append(reqTable.Spec.ValidatedBy, td.Name)
					slices.Sort(reqTable.Spec.ValidatedBy)
				}
			}
		}
	}
}

// attachHeardBy records on each table of layout whose writes a behavior
// hears on the rows they concern (registry.BehaviorHears) the tables that
// compose it, by name (#1315).
func attachHeardBy(schema *ir.Schema, layout *Layout, reg *registry.Registry) {
	for _, td := range sqlutil.TableTypes(schema) {
		for _, ref := range td.TableBehaviors() {
			for _, name := range reg.BehaviorHearsFor(td.Name, ref) {
				heard := layout.Types[name]
				if heard == nil || layout.Types[td.Name] == nil || slices.Contains(heard.Spec.HeardBy, td.Name) {
					continue
				}
				heard.Spec.HeardBy = append(heard.Spec.HeardBy, td.Name)
				slices.Sort(heard.Spec.HeardBy)
			}
		}
	}
}

// attachUpdatedAt names on each table of layout a rule writes another row
// of its updatedAt column, a scalar one of the table's model, so an adapter
// stamps an update of such a row with the database's clock as a
// repository's update would: each table a Reactions rule writes
// (reactionsWritten, #818), and each table whose behavior's operations a
// rule of another row calls (calledOn, #587).
func attachUpdatedAt(schema *ir.Schema, layout *Layout, tables tableModels, reg *registry.Registry) {
	for _, td := range sqlutil.TableTypes(schema) {
		var written []string
		for _, ref := range td.TableBehaviors() {
			if ref.Name == "Reactions" {
				written = append(written, reactionsWritten(schema, td, ref)...)
			}
			if calledOn(reg, ref.Name) {
				written = append(written, td.Name)
			}
		}
		for _, name := range written {
			table := layout.Types[name]
			if table == nil || table.UpdatedAt != "" {
				continue
			}
			if model := tables[name]; model != nil {
				c := model.AuditColumn(sqlutil.AuditUpdatedAt)
				if c != nil && c.Def != nil && c.Relation == "" && !c.Def.TypeRef.IsArray && !c.Def.TypeRef.IsMap {
					table.UpdatedAt = c.Name
				}
			}
		}
	}
}

// calledOnBehaviors are the behaviors whose operations a rule of another
// row calls through the core (Cx::call_on), which writes the called row's
// owned fields as a caller's operation would (#587): Lease, whose
// expireHolder expires each row a holder holds, and on each table
// Presence's releaseLeases names; Derived, whose sweep applies each row's
// values; Budget, whose meters pass up to the scope's row; and Payments,
// whose refund asks the origin's row and settles it. Blueprint's children
// are created, not updated, and their updatedAt column's default stamps
// them.
// Tree (#1360) is there too: a delete, a restore and a purge write the rows
// below their row, a delete's deletedWith among them.
var calledOnBehaviors = []string{"Lease", "Derived", "Budget", "Payments", "Tree"}

// supplyContract is the contract whose implementers Holds calls on the
// supply row an item names (holdFor, commitFor, releaseFor, D70): Stock,
// Calendar, or a supply of the project's own.
const supplyContract = "Supply"

// calledOn reports whether a rule of another row calls the operations of
// behavior name on a row of the table that composes it (calledOnBehaviors,
// and the implementers of supplyContract the registry declares).
func calledOn(reg *registry.Registry, name string) bool {
	if slices.Contains(calledOnBehaviors, name) {
		return true
	}
	if reg == nil {
		return false
	}
	behavior, ok := reg.Behavior(name)
	if !ok {
		return false
	}
	contract, ok := behavior.Contract(supplyContract)
	return ok && contract.Role == registry.ContractRoleImplements
}

// reactionsWritten are the tables whose rows a Reactions use of td with
// config writes under another row's command (#818): the table each rule's
// then.link points at (a to-one relation of td's), the table its
// then.each names, and td when an allTerminal or anyTerminal rule moves or
// sets td's row on a linking row's write. None for a config that does not
// read; the build holds the names to the schema.
func reactionsWritten(schema *ir.Schema, td *ir.TypeDef, ref ir.BehaviorRef) []string {
	parsed, ok := behaviorconfig.Read[behaviorconfig.Reactions](ref)
	if !ok {
		return nil
	}
	var out []string
	add := func(name string) {
		if name != "" && !slices.Contains(out, name) {
			out = append(out, name)
		}
	}
	for _, rule := range parsed.Rules {
		switch {
		case rule.Then.Each != nil:
			add(rule.Then.Each.Schema)
		case rule.Then.Link != nil:
			for _, fd := range td.Fields {
				if fd != nil && fd.Name == *rule.Then.Link && !fd.TypeRef.IsArray && sqlutil.IsTableRelation(schema, fd) {
					add(fd.TypeRef.Name)
				}
			}
		case rule.When.AllTerminal != nil || rule.When.AnyTerminal != nil:
			add(td.Name)
		}
	}
	return out
}

// declarationsOf is the declaration file of each declarative behavior
// (D103's step 5) a table of schema composes, once, by name: the
// registry's declaration, its rules among it, which an adapter's core runs
// with no Rust of the behavior's own.
func declarationsOf(schema *ir.Schema, reg *registry.Registry) ([]json.RawMessage, error) {
	if reg == nil {
		return nil, nil
	}
	named := map[string]bool{}
	for _, td := range sqlutil.TableTypes(schema) {
		for _, ref := range td.TableBehaviors() {
			// The stock core runs its own declarative behaviors (Constants,
			// StateRules) from the declarations it embeds.
			if b, ok := reg.Behavior(ref.Name); ok && b.Declarative() && !registry.RunsOnTheCore(ref.Name) {
				named[ref.Name] = true
			}
		}
	}
	names := slices.Sorted(maps.Keys(named))
	var out []json.RawMessage
	for _, name := range names {
		b, _ := reg.Behavior(name)
		data, err := json.Marshal(b.BehaviorDeclaration)
		if err != nil {
			return nil, fmt.Errorf("behaviorlayout: behavior %s's declaration: %w", name, err)
		}
		out = append(out, data)
	}
	return out, nil
}

// readTableOf is the read-only layout of a table of schema that composes
// no behavior and a use reads (D152): its key, its own columns, its audit
// columns and its live condition, no use and no version column, which an
// adapter reads as version 0. No command writes it.
func readTableOf(schema *ir.Schema, name string, tables tableModels) (*Table, error) {
	model := tables[name]
	td := schema.Types[name]
	if model == nil || td == nil {
		return nil, fmt.Errorf("%s is not a table of schema %s", name, schema.Name)
	}
	own, relations := ownColumnsOf(schema, model)
	t := &Table{Type: name, Table: model.Name, Own: own, Audit: readAudit(td, model), Uses: []Use{}}
	if deletedAt := model.AuditColumn(sqlutil.AuditDeletedAt); model.SoftDelete && deletedAt != nil {
		t.Live = &Live{Column: deletedAt.Name}
	}
	for _, c := range model.Columns {
		if c.Key {
			t.Key = Column{Field: c.Field, Column: c.Name, Type: keyType(c), UUIDVersion: c.UUIDVersion}
			t.Key.Convert = ConvertOf(t.Key.Type)
		}
	}
	if t.Key.Column == "" {
		return nil, fmt.Errorf("table %s has no key column", name)
	}
	t.Spec = TypeSpec{Name: name, Uses: []UseSpec{}, Fields: fieldSpecs(t.Own, relations)}
	structuredSpec(schema, td, t)
	return t, nil
}

// TableOf is the layout of td, a table of schema that composes behaviors
// as a table, from the fields the loader's pass added
// (ir.FieldDef.Behavior), the sub-tables and the deadline queue it added
// (ir.TypeDef.BehaviorTable and BehaviorQueue), their columns
// (sqlutil.ColumnName) and the registry's declarations of its behaviors
// (each declared field, the value field, the tables, the operations). It
// fails when a declared typed field has no owned field on td, or a
// declared table no sub-table, which the loader's pass makes impossible,
// so a failure is a defect of the build.
func TableOf(schema *ir.Schema, td *ir.TypeDef, reg *registry.Registry) (*Table, error) {
	tables, err := sqlutil.TablesOf(schema, nil)
	if err != nil {
		return nil, err
	}
	return tableOf(schema, td, indexTables(tables), reg)
}

// tableOf is TableOf over the tables sqlutil models of schema.
func tableOf(schema *ir.Schema, td *ir.TypeDef, tables tableModels, reg *registry.Registry) (*Table, error) {
	if reg == nil {
		return nil, fmt.Errorf("behaviorlayout: table %s composes behaviors, and no registry declares them", td.Name)
	}
	model := tables[td.Name]
	if model == nil {
		return nil, fmt.Errorf("behaviorlayout: %s is not a table of schema %s", td.Name, schema.Name)
	}
	if !model.HasVersion {
		return nil, fmt.Errorf("behaviorlayout: table %s composes behaviors and keeps no %s column, which the loader gives it", td.Name, VersionColumn)
	}
	own, relations := ownColumnsOf(schema, model)
	t := &Table{Type: td.Name, Table: model.Name, Version: VersionColumn, Own: own, Audit: readAudit(td, model), Uses: []Use{}}
	for _, f := range model.Fences {
		t.Fences = append(t.Fences, Fence{
			Column: f.ColumnName,
			Covers: slices.Clone(f.CoverNames),
		})
	}
	if deletedAt := model.AuditColumn(sqlutil.AuditDeletedAt); model.SoftDelete && deletedAt != nil {
		t.Live = &Live{Column: deletedAt.Name}
	}
	for _, c := range model.Columns {
		if c.Key {
			t.Key = Column{Field: c.Field, Column: c.Name, Type: keyType(c), UUIDVersion: c.UUIDVersion}
			t.Key.Convert = ConvertOf(t.Key.Type)
		}
	}
	if t.Key.Column == "" {
		return nil, fmt.Errorf("behaviorlayout: table %s has no key column", td.Name)
	}
	t.Spec = TypeSpec{Name: td.Name, Uses: []UseSpec{}, Fields: fieldSpecs(t.Own, relations)}
	// A field a Derived use derives, a Formulas use computes or a
	// Collaborative use names carries its JSON Schema so the core holds
	// values to the field's scalars and Validate constraints (D73, #697).
	for i, spec := range t.Spec.Fields {
		for _, output := range []func(*ir.Schema, *ir.TypeDef, string) json.RawMessage{DerivedOutput, FormulaOutput, CollaborativeOutput} {
			if text := output(schema, td, spec.Name); text != nil {
				t.Spec.Fields[i].Schema = text
				break
			}
		}
	}
	structuredSpec(schema, td, t)
	for _, c := range t.Audit {
		t.Spec.Fields = append(t.Spec.Fields, FieldSpec{Name: c.Field, Type: c.Type, DateTime: c.Convert == ConvertEpochMillis})
	}
	treeSpec(schema, td, model, t)
	revisionsSpec(td, model, t)
	armsDeadlines := false
	for _, ref := range td.TableBehaviors() {
		where := fmt.Sprintf("behaviorlayout: table %s: field %s", td.Name, ref.Field)
		if !ref.FieldAnchored() {
			where = fmt.Sprintf("behaviorlayout: table %s: implements %s", td.Name, ref.Name)
		}
		behavior, ok := reg.Behavior(ref.Name)
		if !ok {
			return nil, fmt.Errorf("%s: behavior %s is not registered", where, ref.Name)
		}
		use := Use{ID: ref.UseID(), Behavior: ref.Name, Anchor: ref.Field, Member: UseMember(ref), Fields: []OwnedField{}, Operations: []Operation{}}
		for _, declared := range behavior.Fields {
			// A volatile field is computed at a read, and so is an
			// untyped one of a use the table implements (Timers'
			// deadlines): neither takes a column.
			if declared.Volatile || (declared.Type == "" && !ref.FieldAnchored()) {
				continue
			}
			value := declared.Name == behavior.Value
			fd := ownedField(td, ref, declared.Name)
			if fd == nil {
				return nil, fmt.Errorf("%s: behavior %s's field %s has no owned field on the table", where, ref.Name, declared.Name)
			}
			column := sqlutil.ColumnName(fd)
			if want := OwnedColumn(ref, declared.Name, value); column != want {
				return nil, fmt.Errorf("%s: behavior %s's field %s is the column %s, and the layout rule names it %s", where, ref.Name, declared.Name, column, want)
			}
			use.Fields = append(use.Fields, OwnedField{
				Name:   declared.Name,
				Column: columnOf(fd.Name, column, fd.TypeRef),
				Value:  value,
			})
		}
		for _, declared := range behavior.Fields {
			if registry.ComputedAtRead(ref.Name, declared) {
				use.View = append(use.View, declared.Name)
			}
		}
		// Its operations of a row and of the table as a whole, in
		// declaration order (D104); one of a namespace (Comments') the core
		// runs no command for, and one a table leaves out
		// (registry.TableLeavesOut: Dependencies' listDependents), neither.
		for _, op := range behavior.Operations {
			if registry.TableLeavesOut(ref.Name, op.Name) != "" {
				continue
			}
			switch op.Scope {
			case "", registry.OperationScopeInstance:
				operation := Operation{Name: op.Name, Writes: op.Writes, Level: OperationLevel(td, ref, op), Creates: op.Creates}
				if operation.Level == "" {
					operation.Asks = op.Asks
				}
				use.Operations = append(use.Operations, operation)
			case registry.OperationScopeSchema:
				use.Operations = append(use.Operations, Operation{Name: op.Name, Writes: op.Writes, Table: true, AnswersRow: registry.TableOperationRow(ref.Name, op.Name)})
			}
		}
		for _, declared := range behavior.Tables {
			if declared.Shared() {
				shared, err := sharedTableOf(schema, td, ref, declared, tables)
				if err != nil {
					return nil, fmt.Errorf("%s: %w", where, err)
				}
				use.Shared = append(use.Shared, shared)
				continue
			}
			sub, err := subTableOf(schema, td, ref, declared, tables)
			if err != nil {
				return nil, fmt.Errorf("%s: %w", where, err)
			}
			use.Tables = append(use.Tables, sub)
		}
		armsDeadlines = armsDeadlines || registry.TableArmsDeadlinesFor(ref, behavior.ArmsDeadlines)
		t.Uses = append(t.Uses, use)
		spec := UseSpec{Behavior: ref.Name, Anchor: Anchor{Field: ref.Field}}
		if len(ref.Config) > 0 {
			spec.Config = ref.Config
		}
		t.Spec.Uses = append(t.Spec.Uses, spec)
	}
	if armsDeadlines {
		deadlines, err := deadlinesOf(schema, td)
		if err != nil {
			return nil, err
		}
		t.Deadlines = deadlines
	}
	if queue := schema.BehaviorQueueOf(td.Name, ir.BehaviorQueueChanges); queue != nil {
		changes, err := changesOf(td, queue)
		if err != nil {
			return nil, err
		}
		t.Changes = changes
	}
	if queue := schema.BehaviorQueueOf(td.Name, ir.BehaviorQueueEvents); queue != nil {
		events, err := eventsOf(td, queue)
		if err != nil {
			return nil, err
		}
		t.Events = events
	}
	if td.Searchable != nil && td.Searchable.Queue != "" {
		t.SearchQueue = td.Searchable.Queue
	}
	return t, nil
}

// ownColumns are the own fields of the table model holds, of schema: each
// column but the key, the version, the owned fields, the audit fields,
// internal metadata and the generated ones, in column order. A to-one
// relation's column holds its target's key, which a generated row holds as
// <field>Id, typed as the target's key.
func ownColumns(schema *ir.Schema, model *sqlutil.TableModel) []Column {
	own, _ := ownColumnsOf(schema, model)
	return own
}

// ownColumnsOf is ownColumns with, beside each column, the to-one relation
// whose target's key it holds (its relation field and target type), nil
// for any other column.
func ownColumnsOf(schema *ir.Schema, model *sqlutil.TableModel) ([]Column, []*RelationSpec) {
	own := []Column{}
	var relations []*RelationSpec
	for _, c := range model.Columns {
		switch {
		case c.Key, c.Def == nil, c.Def.Owned(), c.Audit != "", c.Internal:
		case c.Relation != "":
			column := Column{Field: c.Field + "Id", Column: c.Name, Type: keyType(c)}
			if target := schema.Types[c.Relation]; target != nil {
				for _, f := range target.Fields {
					if f != nil && f.Key {
						column.Type = f.TypeRef.Name
					}
				}
			}
			column.Convert = ConvertOf(column.Type)
			own = append(own, column)
			relations = append(relations, &RelationSpec{Name: c.Field, Type: c.Relation})
		case c.Encrypted:
			// An Encrypted<T> column holds the envelope's text (D85, #661),
			// which the repository seals and opens around the core, so the
			// core reads and writes it as an opaque string: no list, no
			// UUID, no date-time to convert (#609).
			own = append(own, Column{Field: c.Field, Column: c.Name, Type: "string"})
			relations = append(relations, nil)
		default:
			own = append(own, columnOf(c.Field, c.Name, c.Def.TypeRef))
			relations = append(relations, nil)
		}
	}
	return own, relations
}

// OwnFields are td's own fields, a table of schema, as the layout's own
// holds them (D103): each column but the key, the version, the fields a
// behavior owns, the audit fields, internal metadata and the generated
// ones, in column order. A config that names a field is held to them, by
// the core at a command (the spec's fields) and by the loader's checks
// before it (a Timers field start), so both list the same names. It is nil
// when td cannot be modelled ([Unmodelled]), which the build reports
// elsewhere.
func OwnFields(schema *ir.Schema, td *ir.TypeDef) []Column {
	return NewModels(schema).OwnFields(td)
}

// OwnFields is [OwnFields] using the models of this pass.
func (m *Models) OwnFields(td *ir.TypeDef) []Column {
	model := m.modelOf(td)
	if model == nil {
		return nil
	}
	return ownColumns(m.schema, model)
}

// SpecFields are the fields of td, a table of schema, the core's spec of
// the type lists (D103, D104): [OwnFields] in column order, then the
// layout's audit, each audit field a use reads. A refusal of a config that
// names a field the type lacks names them as the core's does ("its fields:
// ..."), so the loader's checks that word it as the core does list these.
// It is nil when td cannot be modelled ([Unmodelled]), which the build
// reports elsewhere.
func SpecFields(schema *ir.Schema, td *ir.TypeDef) []Column {
	return NewModels(schema).SpecFields(td)
}

// SpecFields is [SpecFields] using the models of this pass.
func (m *Models) SpecFields(td *ir.TypeDef) []Column {
	model := m.modelOf(td)
	if model == nil {
		return nil
	}
	return append(ownColumns(m.schema, model), readAudit(td, model)...)
}

// auditColumn is the audit field name of the table model holds as the core
// reads it (D104): a scalar column of the type's own (no relation, no list,
// no map), which the repositories stamp with an operation's caller (D87).
// It is false for a table without one.
func auditColumn(model *sqlutil.TableModel, name string) (Column, bool) {
	c := model.AuditColumn(name)
	if c == nil || c.Def == nil || c.Relation != "" || c.Def.TypeRef.IsArray || c.Def.TypeRef.IsMap {
		return Column{}, false
	}
	return columnOf(name, c.Name, c.Def.TypeRef), true
}

// auditColumns are the audit fields of the table model holds that every by
// and an Approvals gate may read (D104): its createdBy, when it is a scalar
// column. A Workflow transition's by and a StateRules state's by may name
// updatedBy and deletedBy too (byAudit); the audit times are not among them.
func auditColumns(model *sqlutil.TableModel) []Column {
	c, ok := auditColumn(model, sqlutil.AuditCreatedBy)
	if !ok {
		return nil
	}
	return []Column{c}
}

// byAudit are the audit fields, beside createdBy, that a Workflow
// transition's by and a StateRules state's by may name (D104, #588):
// updatedBy, whom the row's last write was by, and deletedBy.
var byAudit = []string{sqlutil.AuditUpdatedBy, sqlutil.AuditDeletedBy}

// readAudit are the audit columns of the table model holds that the
// layout's audit names (D104): auditColumns when a use of td reads
// createdBy, then each of byAudit a Workflow transition's by or a
// StateRules state's by of td names, and none otherwise, so a table whose
// behaviors read no audit field converts none in its row reads. A use
// reads createdBy when a Workflow transition's by names it, when a
// StateRules state's by names it, and when an Approvals gate excludes the
// creator (excludeCreator absent or true), which creator_cannot_sign reads
// it for.
func readAudit(td *ir.TypeDef, model *sqlutil.TableModel) []Column {
	var out []Column
	for _, ref := range td.TableBehaviors() {
		if len(ref.Config) > 0 && readsCreatedBy(ref) {
			out = auditColumns(model)
			break
		}
	}
	for _, name := range byAudit {
		for _, ref := range td.TableBehaviors() {
			if !slices.Contains(byOf(ref), name) {
				continue
			}
			if c, ok := auditColumn(model, name); ok {
				out = append(out, c)
			}
			break
		}
	}
	// A Numbering use reads createdAt (D103's step 4): assignNumber
	// numbers a row made before the table composed Numbering in the UTC
	// year the row was made, as the engine read its created_at.
	for _, ref := range td.TableBehaviors() {
		if ref.Name != "Numbering" {
			continue
		}
		c := model.AuditColumn(sqlutil.AuditCreatedAt)
		if c != nil && c.Def != nil && c.Relation == "" && !c.Def.TypeRef.IsArray && !c.Def.TypeRef.IsMap {
			out = append(out, columnOf(sqlutil.AuditCreatedAt, c.Name, c.Def.TypeRef))
		}
		break
	}
	return out
}

// byOf are the entries ref's by names: a Workflow use's transitions'
// (workflowBy) or a StateRules use's states' (stateRulesBy), and none for
// another use.
func byOf(ref ir.BehaviorRef) []string {
	switch ref.Name {
	case "Workflow":
		return workflowBy(ref)
	case "StateRules":
		return stateRulesBy(ref)
	}
	return nil
}

// stateRulesBy are the entries the by of the states of ref, a StateRules
// use, name, sorted; none for a config that does not read.
func stateRulesBy(ref ir.BehaviorRef) []string {
	config, read := behaviorconfig.Read[behaviorconfig.StateRules](ref)
	if len(ref.Config) == 0 || !read {
		return nil
	}
	var out []string
	for _, rule := range config.States {
		out = append(out, rule.By...)
	}
	slices.Sort(out)
	return out
}

// workflowBy are the entries the by of the transitions of ref, a Workflow
// use, name, in config order; none for a config that does not read.
func workflowBy(ref ir.BehaviorRef) []string {
	config, read := behaviorconfig.Read[behaviorconfig.Workflow](ref)
	if len(ref.Config) == 0 || !read {
		return nil
	}
	var out []string
	for _, transition := range config.Transitions {
		out = append(out, transition.By...)
	}
	return out
}

// readsCreatedBy reports whether the table use ref reads the row's
// createdBy (D104): a Workflow whose transition's by names it, a StateRules
// whose state's by names it, or an Approvals with a gate that excludes the
// creator or reads its requirements from rows, any of which may (D200). A
// config that does not read reads none; the loader refuses it.
func readsCreatedBy(ref ir.BehaviorRef) bool {
	switch ref.Name {
	case "Workflow", "StateRules":
		return slices.Contains(byOf(ref), sqlutil.AuditCreatedBy)
	case "Approvals":
		config, read := behaviorconfig.Read[behaviorconfig.Approvals](ref)
		if !read {
			return false
		}
		for _, gate := range config.Gates {
			// A gate that reads its requirements from rows reads the
			// creator for any row that excludes it (D200).
			if gate.RequirementsFrom != nil || gate.ExcludeCreator == nil || *gate.ExcludeCreator {
				return true
			}
		}
	}
	return false
}

// AuditFields are td's audit fields, a table of schema, that a Workflow
// transition's by or a StateRules state's by may name, and an Approvals gate
// that excludes the creator reads (D104): its createdBy, when it is a scalar
// column, which the layout's audit names when a use reads it. A by is held to
// them beside [OwnFields], by the core at a command (the spec's fields) and
// by the loader's checks before it, so both list the same names. It is nil
// for a table without one, and when td cannot be modelled ([Unmodelled]),
// which the build reports elsewhere.
func AuditFields(schema *ir.Schema, td *ir.TypeDef) []Column {
	return NewModels(schema).AuditFields(td)
}

// AuditFields is [AuditFields] using the models of this pass.
func (m *Models) AuditFields(td *ir.TypeDef) []Column {
	model := m.modelOf(td)
	if model == nil {
		return nil
	}
	return auditColumns(model)
}

// structuredSpec marks the own fields of t, the layout of td, whose every
// value is an object or a list and which a behavior reads as one: each of
// them when a table of schema composes Formulas, and otherwise those that
// hold the caps and the result of td's Retries (#1260).
func structuredSpec(schema *ir.Schema, td *ir.TypeDef, t *Table) {
	every, named := composesFormulas(schema), retriesObjects(td)
	for i := range t.Spec.Fields {
		if !every && !slices.Contains(named, t.Spec.Fields[i].Name) {
			continue
		}
		fd := fieldNamed(td, t.Spec.Fields[i].Name)
		t.Spec.Fields[i].Structured = fd != nil && structured(schema, fd)
	}
}

func composesFormulas(schema *ir.Schema) bool {
	for _, td := range schema.Types {
		if slices.ContainsFunc(td.TableBehaviors(), func(ref ir.BehaviorRef) bool { return ref.Name == "Formulas" }) {
			return true
		}
	}
	return false
}

// retriesObjects are the own fields of td its Retries reads the caps from
// and merges a result into: its limitsField and its resultField.
func retriesObjects(td *ir.TypeDef) []string {
	var out []string
	for _, ref := range td.TableBehaviors() {
		var config struct {
			LimitsField string `json:"limitsField"`
			ResultField string `json:"resultField"`
		}
		if ref.Name != "Retries" || json.Unmarshal(ref.Config, &config) != nil {
			continue
		}
		out = append(out, config.LimitsField, config.ResultField)
	}
	return out
}

// structured reports whether every value of the field fd is an object or a
// list: a list or a map of any type, a value of a @jsonField class or of a
// union, and a scalar that is one (Generic.StringMap). A Generic.JSON may
// be a text as well, and an adapter reads one itself.
func structured(schema *ir.Schema, fd *ir.FieldDef) bool {
	ref := fd.TypeRef
	object := schema.Types[ref.Name]
	switch {
	case fd.EncryptedAtRest:
		// The core holds the envelope, which is a text (#609).
		return false
	case ref.IsArray, ref.IsMap, ref.IsArrayOfArrays:
		return true
	case object != nil:
		return fd.JsonField || object.JsonField
	}
	return sqlutil.IsUnionType(schema, ref.Name) || schema.Scalars[ref.Name].StructuredJSONType() != ""
}

// DerivedOutput is the JSON Schema of the own field name of td when a
// Derived use td implements derives it (D73): the output a deriver asks
// for, as the engine's describe wrote a field's (toolsutil's
// typeToJSONSchemaProperty), so a hash is the one the engine gave: a
// primitive's type and words, an enum's values, a whole-number scalar an
// integer and a decimal one a number, described by its name, and any other
// type a string described by its name; a field that is not required admits
// null. Its members are in key order, as the core hashes them. nil for a
// field no Derived use derives.
//
// A derivation is kept under a hash of this text, so another text for a
// type derives every row of it again, a call to a model each. That holds
// for the use order too: a Formulas use td lists after its Derived one has
// always left the derived fields no output.
func DerivedOutput(schema *ir.Schema, td *ir.TypeDef, name string) json.RawMessage {
	derived := false
	for _, ref := range td.TableBehaviors() {
		switch {
		case ref.FieldAnchored():
		case ref.Name == "Derived":
			derived = writesField(ref, name)
		case ref.Name == "Formulas":
			derived = false
		}
	}
	field := fieldNamed(td, name)
	if !derived || field == nil {
		return nil
	}
	kind, description := outputKind(field.TypeRef.Name)
	return outputSchema(schema, field, kind, description)
}

// FormulaOutput is the JSON Schema of the own field name of td when a
// Formulas use td implements computes it (#1312): what its function's value
// is held to, and whether the field may hold none. It is what DerivedOutput
// gives a field of the type, but for two whose column takes no string: a
// date-time, which is a number of epoch milliseconds to an adapter
// (ConvertEpochMillis), as an input of a function is; and a scalar whose
// name does not say that its values are numbers, or whole ones
// (Finance.Money). nil for a field no Formulas use computes.
func FormulaOutput(schema *ir.Schema, td *ir.TypeDef, name string) json.RawMessage {
	computed := slices.ContainsFunc(td.TableBehaviors(), func(ref ir.BehaviorRef) bool {
		return ref.Name == "Formulas" && !ref.FieldAnchored() && writesField(ref, name)
	})
	field := fieldNamed(td, name)
	if !computed || field == nil {
		return nil
	}
	ref := field.TypeRef
	kind, description := outputKind(ref.Name)
	scalar := schema.Scalars[ref.Name]
	switch {
	case ref.IsArray || ref.IsMap || kind != "string":
	case ConvertOf(ref.Name) == ConvertEpochMillis:
		kind, description = "number", description+", in epoch milliseconds"
	case scalar != nil && scalar.LanguagePrimitive == ir.LanguageNumber:
		kind = "number"
		if scalar.TypeMappings["json_schema"] == "integer" {
			kind = "integer"
		}
	}
	return outputSchema(schema, field, kind, description)
}

// writesField reports whether the config of ref, a Derived or a Formulas
// use, names name among the fields it writes.
func writesField(ref ir.BehaviorRef, name string) bool {
	if ref.Name == "Derived" {
		config, ok := behaviorconfig.Read[behaviorconfig.Derived](ref)
		_, writes := config.Fields[name]
		return ok && writes
	}
	config, ok := behaviorconfig.Read[behaviorconfig.Formulas](ref)
	_, writes := config.Fields[name]
	return ok && writes
}

func fieldNamed(td *ir.TypeDef, name string) *ir.FieldDef {
	for _, fd := range td.Fields {
		if fd != nil && fd.Name == name {
			return fd
		}
	}
	return nil
}

// outputKind is the JSON Schema type of a value of the type typeName, by
// its name alone, and the words that describe one.
func outputKind(typeName string) (kind, description string) {
	switch typeName {
	case "string", "String", "ID":
		return "string", "A string value"
	case "number", "Float":
		return "number", "A numeric value"
	case "boolean", "Boolean":
		return "boolean", "A boolean value (true or false)"
	case "Int":
		return "integer", "An integer value"
	}
	description = fmt.Sprintf("A %s value", typeName)
	switch {
	case strings.HasPrefix(typeName, "Generic.Int"), strings.HasPrefix(typeName, "Generic.UInt"):
		return "integer", description
	case strings.HasPrefix(typeName, "Generic.Float"), strings.HasPrefix(typeName, "Generic.Decimal"):
		return "number", description
	}
	return "string", description
}

// outputSchema writes the output of field: its description, its values when
// it is of an enum, and its kind, beside null when it is not required.
func outputSchema(schema *ir.Schema, field *ir.FieldDef, kind, description string) json.RawMessage {
	output := map[string]any{"description": description}
	if enum := schema.Enums[field.TypeRef.Name]; enum != nil && len(enum.Values) > 0 {
		values := make([]any, 0, len(enum.Values)+1)
		for _, value := range enum.Values {
			if value.SerializedAs != "" {
				values = append(values, value.SerializedAs)
			} else {
				values = append(values, value.Name)
			}
		}
		if !field.Required {
			values = append(values, nil)
		}
		output["enum"] = values
	}
	if field.Required {
		output["type"] = kind
	} else {
		output["type"] = []string{kind, "null"}
	}
	text, err := json.Marshal(output)
	if err != nil {
		return nil
	}
	return text
}

// CollaborativeFieldKind classifies an own field into the Loro CRDT container
// kind Collaborative serves (#697): "text" (LoroText), "map" (LoroMap),
// "list" (LoroMovableList), or, for a RichText field, "document", a movable
// tree of its blocks (#1348). Returns "" when the field is not an eligible
// collaborative type.
func CollaborativeFieldKind(schema *ir.Schema, fd *ir.FieldDef) string {
	if fd == nil {
		return ""
	}
	if fd.IsRichText() {
		return "document"
	}
	if fd.TypeRef.IsMap {
		return "map"
	}
	if fd.TypeRef.IsArray {
		return "list"
	}
	name := fd.TypeRef.Name
	if name == "Generic.JSON" {
		return "map"
	}
	if schema != nil {
		if target := schema.Types[name]; target != nil && target.JsonField {
			return "map"
		}
		if schema.Enums[name] != nil {
			return ""
		}
		if scalar := schema.Scalars[name]; scalar != nil {
			if scalar.IsAnyJSON() {
				return "map"
			}
			if scalar.LanguagePrimitive == ir.LanguageString {
				return "text"
			}
			return ""
		}
	}
	switch name {
	case "string", "String":
		return "text"
	}
	return ""
}

// CollaborativeOutput returns the JSON Schema (including scalar constraints,
// Validate rules, nested @jsonField properties, list bounds, and
// x-collaborative-kind) for an own field named by a Collaborative use on td
// (#697). Returns nil when Collaborative does not name the field.
func CollaborativeOutput(schema *ir.Schema, td *ir.TypeDef, name string) json.RawMessage {
	collab := false
	for _, ref := range td.TableBehaviors() {
		if ref.Name != "Collaborative" || ref.FieldAnchored() {
			continue
		}
		config, read := behaviorconfig.Read[behaviorconfig.Collaborative](ref)
		if read && slices.Contains(config.Fields, name) {
			collab = true
			break
		}
	}
	if !collab {
		return nil
	}
	var field *ir.FieldDef
	for _, fd := range td.Fields {
		if fd != nil && fd.Name == name {
			field = fd
			break
		}
	}
	if field == nil {
		return nil
	}
	kind := CollaborativeFieldKind(schema, field)
	if kind == "" {
		return nil
	}
	out := field.RichTextSchema()
	if out == nil {
		out = collaborativeFieldSchema(schema, field, map[string]bool{})
	}
	out["x-collaborative-kind"] = kind
	text, err := json.Marshal(out)
	if err != nil {
		return nil
	}
	return text
}

// FieldSchema returns the JSON Schema of field, an own field of a type of
// schema: its type, its scalar's rules and its Validate ones, and null when
// it is optional. A @block class's attributes are held to it (#1348).
func FieldSchema(schema *ir.Schema, field *ir.FieldDef) map[string]any {
	return collaborativeFieldSchema(schema, field, map[string]bool{})
}

func collaborativeFieldSchema(schema *ir.Schema, field *ir.FieldDef, seen map[string]bool) map[string]any {
	elem := collaborativeTypeSchema(schema, field.TypeRef.Name, field.ValueRules, seen)
	var out map[string]any
	switch {
	case field.TypeRef.IsMap && field.TypeRef.IsArray:
		arr := map[string]any{"type": "array", "items": elem}
		applyListBounds(arr, field.ValueRules)
		out = map[string]any{"type": "object", "additionalProperties": arr}
	case field.TypeRef.IsMap:
		out = map[string]any{"type": "object", "additionalProperties": elem}
	case field.TypeRef.IsArrayOfArrays:
		inner := map[string]any{"type": "array", "items": elem}
		out = map[string]any{"type": "array", "items": inner}
		applyListBounds(out, field.ValueRules)
	case field.TypeRef.IsArray:
		out = map[string]any{"type": "array", "items": elem}
		applyListBounds(out, field.ValueRules)
	default:
		out = elem
	}
	if !field.Required {
		if t, ok := out["type"].(string); ok {
			out["type"] = []string{t, "null"}
		}
		if vals, ok := out["enum"].([]any); ok {
			out["enum"] = append(vals, nil)
		}
	}
	return out
}

func applyListBounds(node map[string]any, rules ir.ValueRules) {
	if rules.ValidateListMin != nil {
		node["minItems"] = *rules.ValidateListMin
	}
	if rules.ValidateListMax != nil {
		node["maxItems"] = *rules.ValidateListMax
	}
}

func collaborativeTypeSchema(schema *ir.Schema, typeName string, rules ir.ValueRules, seen map[string]bool) map[string]any {
	if typeName == "Generic.JSON" {
		return map[string]any{}
	}
	if schema != nil {
		if enum := schema.Enums[typeName]; enum != nil && len(enum.Values) > 0 {
			vals := make([]any, 0, len(enum.Values))
			for _, v := range enum.Values {
				vals = append(vals, v.Serialized())
			}
			return map[string]any{"type": "string", "enum": vals}
		}
		if target := schema.Types[typeName]; target != nil && target.JsonField {
			if seen[typeName] {
				return map[string]any{"type": "object"}
			}
			seen[typeName] = true
			defer delete(seen, typeName)
			props := map[string]any{}
			var required []string
			for _, f := range target.Fields {
				if f == nil || f.Owned() {
					continue
				}
				props[f.Name] = collaborativeFieldSchema(schema, f, seen)
				if f.Required {
					required = append(required, f.Name)
				}
			}
			obj := map[string]any{"type": "object", "properties": props}
			if len(required) > 0 {
				obj["required"] = required
			}
			if target.StrictJSON {
				obj["additionalProperties"] = false
			}
			return obj
		}
		if scalar := schema.Scalars[typeName]; scalar != nil {
			if scalar.IsAnyJSON() {
				return map[string]any{}
			}
			node := map[string]any{}
			switch scalar.LanguagePrimitive {
			case ir.LanguageString:
				node["type"] = "string"
				if scalar.MinLength > 0 {
					node["minLength"] = scalar.MinLength
				}
				if scalar.MaxLength > 0 {
					node["maxLength"] = scalar.MaxLength
				}
				if scalar.Pattern != "" {
					node["pattern"] = scalar.Pattern
				}
				if scalar.Format != "" {
					node["format"] = scalar.Format
				}
			case ir.LanguageNumber:
				if strings.HasPrefix(typeName, "Generic.Int") || strings.HasPrefix(typeName, "Generic.UInt") {
					node["type"] = "integer"
				} else {
					node["type"] = "number"
				}
				if scalar.Minimum != nil {
					node["minimum"] = *scalar.Minimum
				}
				if scalar.Maximum != nil {
					node["maximum"] = *scalar.Maximum
				}
			case ir.LanguageBoolean:
				node["type"] = "boolean"
			case ir.LanguageObject:
				node["type"] = "object"
			default:
				node["type"] = "string"
			}
			applyValueRules(node, rules)
			return node
		}
	}
	node := map[string]any{}
	switch typeName {
	case "string", "String", "ID":
		node["type"] = "string"
	case "number", "Float":
		node["type"] = "number"
	case "Int":
		node["type"] = "integer"
	case "boolean", "Boolean":
		node["type"] = "boolean"
	default:
		switch {
		case strings.HasPrefix(typeName, "Generic.Int") || strings.HasPrefix(typeName, "Generic.UInt"):
			node["type"] = "integer"
		case strings.HasPrefix(typeName, "Generic.Float") || strings.HasPrefix(typeName, "Generic.Decimal"):
			node["type"] = "number"
		default:
			node["type"] = "string"
		}
	}
	applyValueRules(node, rules)
	return node
}

func applyValueRules(node map[string]any, rules ir.ValueRules) {
	if rules.ValidateMinLength != nil {
		if prev, ok := node["minLength"].(int); !ok || *rules.ValidateMinLength > prev {
			node["minLength"] = *rules.ValidateMinLength
		}
	}
	if rules.ValidateMaxLength != nil {
		if prev, ok := node["maxLength"].(int); !ok || *rules.ValidateMaxLength < prev {
			node["maxLength"] = *rules.ValidateMaxLength
		}
	}
	if rules.ValidatePattern != "" {
		node["pattern"] = rules.ValidatePattern
	}
	if rules.ValidateMin != nil {
		node["minimum"] = *rules.ValidateMin
	}
	if rules.ValidateMax != nil {
		node["maximum"] = *rules.ValidateMax
	}
	if rules.HasIn() {
		node["enum"] = rules.ValidateIn
	}
}

// fieldSpecs are own's columns as the core's spec holds the type's own
// fields: each by its name and IR type, a date-time (epoch milliseconds
// from the adapter) marked, and a to-one relation's column with its
// relation, relations[i] being own[i]'s.
func fieldSpecs(own []Column, relations []*RelationSpec) []FieldSpec {
	var specs []FieldSpec
	for i, c := range own {
		specs = append(specs, FieldSpec{Name: c.Field, Type: c.Type, DateTime: c.Convert == ConvertEpochMillis, Relation: relations[i]})
	}
	return specs
}

// ImageColumns are the columns of td's rows that its change trigger writes
// as a write's image (D103), unquoted: the layout's own columns and each
// use's owned columns, in the layout's order, a binary, vector or
// geometric column left out. It is nil when td cannot be modelled
// ([Unmodelled]).
func ImageColumns(schema *ir.Schema, td *ir.TypeDef) []string {
	return NewModels(schema).ImageColumns(td)
}

// ImageColumns is [ImageColumns] using the models of this pass.
func (m *Models) ImageColumns(td *ir.TypeDef) []string {
	model := m.modelOf(td)
	if model == nil {
		return nil
	}
	byName := map[string]sqlutil.ColumnModel{}
	for _, c := range model.Columns {
		byName[c.Name] = c
	}
	// A binary column (BYTEA, a BLOB on SQLite) or a vector is left out:
	// no behavior reads one, and SQLite's json_object refuses a BLOB. So is
	// a POINT, GEOGRAPHY or GEOMETRY column, which Postgres has no equality
	// for: the trigger's comparison of one would fail every write of the
	// table.
	imaged := func(name string) bool {
		c, ok := byName[name]
		if !ok || c.Name == VersionColumn {
			return false
		}
		return !sqlutil.IsBinaryType(c.Type) && (c.Def == nil || c.Def.TypeRef.Name != ir.VectorScalarName) && !sqlutil.IsVectorType(c.Type) && sqlutil.HasEquality(c.Type)
	}
	columns := []string{}
	for _, c := range ownColumns(m.schema, model) {
		if imaged(c.Column) {
			columns = append(columns, c.Column)
		}
	}
	for _, fd := range td.OwnedFields() {
		if column := sqlutil.ColumnName(fd); imaged(column) {
			columns = append(columns, column)
		}
	}
	return columns
}

// LiveColumn is the column a soft delete of td's rows stamps, deleted_at,
// unquoted, as the layout's live condition names it, or "" for a table
// that is not soft-deletable or when td cannot be modelled ([Unmodelled]).
// The change trigger hears a write that moves it alone (D103): a soft
// delete, or a restore.
func LiveColumn(schema *ir.Schema, td *ir.TypeDef) string {
	return NewModels(schema).LiveColumn(td)
}

// LiveColumn is [LiveColumn] using the models of this pass.
func (m *Models) LiveColumn(td *ir.TypeDef) string {
	model := m.modelOf(td)
	if model == nil || !model.SoftDelete {
		return ""
	}
	if deletedAt := model.AuditColumn(sqlutil.AuditDeletedAt); deletedAt != nil {
		return deletedAt.Name
	}
	return ""
}

// Unmodelled is why td, a table of schema, has no table model, so that
// [OwnFields], [SpecFields] and [AuditFields] are nil: the build's refusal
// of the table (an index or unique key that names no column of it), or nil
// when td has a model.
func Unmodelled(schema *ir.Schema, td *ir.TypeDef) error {
	return NewModels(schema).Unmodelled(td)
}

// subTableOf is the layout of the sub-table declared for the use ref on
// td: the type the loader added for it (ir.TypeDef.BehaviorTable), its
// row's column and each declared field's column.
func subTableOf(schema *ir.Schema, td *ir.TypeDef, ref ir.BehaviorRef, declared registry.BehaviorTable, tables tableModels) (SubTable, error) {
	var sub *ir.TypeDef
	for _, other := range schema.Types {
		if m := other.BehaviorTable; m != nil && m.Row == td.Name && m.Use == ref.UseID() && m.Table == declared.Name {
			sub = other
		}
	}
	if sub == nil {
		return SubTable{}, fmt.Errorf("behavior %s's table %s has no sub-table in the schema", ref.Name, declared.Name)
	}
	model := tables[sub.Name]
	if model == nil {
		return SubTable{}, fmt.Errorf("behavior %s's table %s is the type %s, which is no table of the schema", ref.Name, declared.Name, sub.Name)
	}
	out := SubTable{Name: declared.Name, Table: model.Name, Fields: []OwnedField{}}
	if ref.Name == "Comments" && declared.Name == "messages" && td.Searchable != nil && td.Searchable.IndexesComments() && td.Searchable.Queue != "" {
		out.SearchQueue = td.Searchable.Queue
	}
	columns := map[string]string{}
	for _, c := range model.Columns {
		if c.Def == nil {
			continue
		}
		if c.Def.Name == sub.BehaviorTable.RowField {
			out.Row = c.Name
			continue
		}
		columns[c.Def.Name] = c.Name
	}
	if out.Row == "" {
		return SubTable{}, fmt.Errorf("behavior %s's table %s, the type %s, has no column of its row %s", ref.Name, declared.Name, sub.Name, sub.BehaviorTable.RowField)
	}
	for _, field := range declared.Fields {
		fd := sqlutil.FieldNamed(sub, field.Name)
		column, ok := columns[field.Name]
		if fd == nil || !ok {
			return SubTable{}, fmt.Errorf("behavior %s's table %s, the type %s, has no column of its field %s", ref.Name, declared.Name, sub.Name, field.Name)
		}
		owned := OwnedField{Name: field.Name, Column: columnOf(fd.Name, column, fd.TypeRef)}
		if field.Name == declared.Key {
			out.Key = owned
			continue
		}
		out.Fields = append(out.Fields, owned)
	}
	return out, nil
}

// sharedTableOf is the layout of the table declared for the use ref on td
// that it keeps for the table as a whole (D103's step 4): the type the
// loader added for it (ir.TypeDef.BehaviorTable, with no row field), each
// declared field's column, the key's the primary key, and the version
// column @optimistic gives it.
func sharedTableOf(schema *ir.Schema, td *ir.TypeDef, ref ir.BehaviorRef, declared registry.BehaviorTable, tables tableModels) (SharedTable, error) {
	var shared *ir.TypeDef
	for _, other := range schema.Types {
		if m := other.BehaviorTable; m != nil && m.Row == td.Name && m.Use == ref.UseID() && m.Table == declared.Name {
			shared = other
		}
	}
	if shared == nil {
		return SharedTable{}, fmt.Errorf("behavior %s's table %s has no shared table in the schema", ref.Name, declared.Name)
	}
	model := tables[shared.Name]
	if model == nil {
		return SharedTable{}, fmt.Errorf("behavior %s's table %s is the type %s, which is no table of the schema", ref.Name, declared.Name, shared.Name)
	}
	out := SharedTable{Name: declared.Name, Table: model.Name, Fields: []OwnedField{}, Version: VersionColumn}
	columns := map[string]string{}
	for _, c := range model.Columns {
		if c.Def != nil {
			columns[c.Def.Name] = c.Name
		}
	}
	for _, field := range declared.Fields {
		fd := sqlutil.FieldNamed(shared, field.Name)
		column, ok := columns[field.Name]
		if fd == nil || !ok {
			return SharedTable{}, fmt.Errorf("behavior %s's table %s, the type %s, has no column of its field %s", ref.Name, declared.Name, shared.Name, field.Name)
		}
		owned := OwnedField{Name: field.Name, Column: columnOf(fd.Name, column, fd.TypeRef)}
		if field.Name == declared.Key {
			out.Key = owned
			continue
		}
		out.Fields = append(out.Fields, owned)
	}
	return out, nil
}

// deadlinesOf is the layout of the deadline queue the loader added for td
// (ir.TypeDef.BehaviorQueue).
func deadlinesOf(schema *ir.Schema, td *ir.TypeDef) (*Deadlines, error) {
	queue := schema.BehaviorQueueOf(td.Name, ir.BehaviorQueueDeadlines)
	if queue == nil {
		return nil, fmt.Errorf("behaviorlayout: table %s: its behaviors arm deadlines, and the schema has no deadline queue of it", td.Name)
	}
	column := func(field string) (string, error) {
		fd := sqlutil.FieldNamed(queue, field)
		if fd == nil {
			return "", fmt.Errorf("behaviorlayout: table %s: its deadline queue %s has no field %s", td.Name, queue.Name, field)
		}
		return sqlutil.ColumnName(fd), nil
	}
	out := &Deadlines{Queue: queue.Name, Table: sqlutil.QueueTableName(queue)}
	for _, f := range []struct {
		field string
		into  *string
	}{
		{DeadlineRowKeyField, &out.RowKey},
		{DeadlineUseField, &out.Use},
		{DeadlineNameField, &out.Name},
		{DeadlineAtField, &out.At},
		{DeadlinePayloadField, &out.Payload},
	} {
		c, err := column(f.field)
		if err != nil {
			return nil, err
		}
		*f.into = c
	}
	return out, nil
}

// changesOf is the layout of the change queue the loader added for td
// (ir.TypeDef.BehaviorQueue of kind changes).
func changesOf(td *ir.TypeDef, queue *ir.TypeDef) (*Changes, error) {
	out := &Changes{Queue: queue.Name, Table: sqlutil.QueueTableName(queue)}
	for _, f := range []struct {
		field string
		into  *string
	}{
		{ChangeRowKeyField, &out.RowKey},
		{ChangeWriteField, &out.Write},
		{ChangeAtField, &out.At},
		{ChangeBeforeField, &out.Before},
		{ChangeAfterField, &out.After},
	} {
		fd := sqlutil.FieldNamed(queue, f.field)
		if fd == nil {
			return nil, fmt.Errorf("behaviorlayout: table %s: its change queue %s has no field %s", td.Name, queue.Name, f.field)
		}
		*f.into = sqlutil.ColumnName(fd)
	}
	return out, nil
}

// eventsOf is the layout of the event queue the loader added for td
// (ir.TypeDef.BehaviorQueue of kind events, D104).
func eventsOf(td *ir.TypeDef, queue *ir.TypeDef) (*Events, error) {
	out := &Events{Queue: queue.Name, Table: sqlutil.QueueTableName(queue)}
	for _, f := range []struct {
		field string
		into  *string
	}{
		{EventRowKeyField, &out.RowKey},
		{EventUseField, &out.Use},
		{EventKindField, &out.Kind},
		{EventAtField, &out.At},
		{EventPayloadField, &out.Payload},
	} {
		fd := sqlutil.FieldNamed(queue, f.field)
		if fd == nil {
			return nil, fmt.Errorf("behaviorlayout: table %s: its event queue %s has no field %s", td.Name, queue.Name, f.field)
		}
		*f.into = sqlutil.ColumnName(fd)
	}
	return out, nil
}

// keyType is the IR type of a key or a relation's column: its field's, or
// Identity.UUID for the id the generator adds to a table without a @key.
func keyType(c sqlutil.ColumnModel) string {
	if c.Def != nil && c.Relation == "" {
		return c.Def.TypeRef.Name
	}
	return "Identity.UUID"
}

// ownedField is td's field that holds the use ref's declared field.
func ownedField(td *ir.TypeDef, ref ir.BehaviorRef, declared string) *ir.FieldDef {
	for _, fd := range td.OwnedFields() {
		if fd.Behavior.Use == ref.UseID() && fd.Behavior.Field == declared {
			return fd
		}
	}
	return nil
}
