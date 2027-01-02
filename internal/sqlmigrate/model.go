// Package sqlmigrate plans the migration of a DB service's database from
// one version of its schema to another (D27).
//
// Both versions are resolved to a [Model], the relational schema sqlgen
// builds from the IR before it renders create.sql. [Diff] compares two
// models and returns a [Plan]: ordered steps in two phases, each with its
// SQL and its hazards. No database is read. The runner in
// runtime/migrate/go applies a plan; this package never does.
//
// A SQLite file built by hand has no version to resolve, so its model is
// read from what it holds (D116): the runner inspects the file's catalog,
// [ReadDatabase] turns the [Inspection] into a model, and [DiffDatabase]
// plans from it.
package sqlmigrate

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// ModelVersion is the version of the Model JSON form.
const ModelVersion = 1

// DecodeModel reads a model's JSON, as superschematic-migrate status --model
// prints it, refusing an unknown member and a version other than
// [ModelVersion]: a model of another version may mean other SQL by the same
// members, so a plan from it is not one this compiler can stand behind.
func DecodeModel(data []byte) (*Model, error) {
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var model Model
	if err := decoder.Decode(&model); err != nil {
		return nil, fmt.Errorf("not a model: %w", err)
	}
	if model.Version != ModelVersion {
		return nil, fmt.Errorf("model version %d; this compiler reads version %d", model.Version, ModelVersion)
	}
	return &model, nil
}

// Dialect names the database a model and a plan are for.
type Dialect string

const (
	Postgres Dialect = "postgres"
	SQLite   Dialect = "sqlite"
)

// Model is the relational schema of one DB service in one dialect: what
// create.sql creates, as data. Object lists are sorted by name so the JSON
// form, and so the hash, depend only on the schema and the compiler. Column
// order within a table is the order create.sql writes; the diff never
// reorders columns and ignores order when it compares.
type Model struct {
	Version int     `json:"version"`
	Dialect Dialect `json:"dialect"`
	Service string  `json:"service"`

	// Extensions are the Postgres extensions create.sql enables. A plan
	// creates the missing ones and never drops one.
	Extensions []string `json:"extensions,omitempty"`

	// Schemas are the namespaces the model creates besides the default
	// one: the projection views' pools.
	Schemas []string `json:"schemas,omitempty"`

	Tables    []*Table    `json:"tables,omitempty"`
	Functions []*Function `json:"functions,omitempty"`
	Triggers  []*Trigger  `json:"triggers,omitempty"`
	Views     []*View     `json:"views,omitempty"`

	// Graphs are the version graphs whose member tables the model holds,
	// so a change to a member's content columns can be reported (the
	// history hazard) with the graph's schema epoch.
	Graphs []*Graph `json:"graphs,omitempty"`

	// RawSQL is the raw SQL the schema declares for the dialect (@rawSql,
	// D83), in the order it runs, which the schema alone decides.
	RawSQL []*RawSQL `json:"rawSql,omitempty"`

	// Roles are the roles a UserRole table's @seedRoles keeps in it
	// (D88), by table and name.
	Roles []*RoleSeed `json:"roles,omitempty"`

	// Rows are the rows each table's @seedRows seeds it with (#625), by
	// table and key.
	Rows []*SeedRow `json:"rows,omitempty"`

	// Enums are the enumeration types referenced by the database schema
	// (table columns, JSON columns, queue messages, declared queries, and
	// projection views), with their wire-serialized member values (D31,
	// #647). Omitted when the schema references no enums, and absent in
	// older manifests.
	Enums []*Enum `json:"enums,omitempty"`
}

// EnumUseKind classifies where a database schema stores or exchanges an enum.
type EnumUseKind string

const (
	// EnumUseColumn is a direct scalar or 1D-list table column.
	EnumUseColumn EnumUseKind = "column"
	// EnumUseJSON is a JSON, embedded struct, union, map, or nested-list column.
	EnumUseJSON EnumUseKind = "json"
	// EnumUseQueue is a queue message column (scalar, list, or JSON).
	EnumUseQueue EnumUseKind = "queue"
	// EnumUseQuery is a declared @query parameter or result field.
	EnumUseQuery EnumUseKind = "query"
	// EnumUseProjection is a projection view column.
	EnumUseProjection EnumUseKind = "projection"
)

// Enum snapshots an enumeration type's wire contract: its wire-serialized
// member values and where the database schema stores or exchanges them
// (D31, #647).
type Enum struct {
	Name string `json:"name"`
	// Values lists the enum's wire-serialized member values (SerializedAs,
	// or Name when unset), sorted and deduplicated.
	Values []string `json:"values"`
	// Uses lists where the database schema references this enum, sorted.
	Uses []*EnumUse `json:"uses,omitempty"`
}

// EnumUse is one place a database service stores or exchanges an enum.
type EnumUse struct {
	Kind EnumUseKind `json:"kind"`
	// Table and Column name the database table and column when stored in a
	// table (entity, queue, or version-graph member table); empty for a
	// query or projection view.
	Table  string `json:"table,omitempty"`
	Column string `json:"column,omitempty"`
	// Target names the schema element ("Order.status", "Order.meta",
	// "OrderPlaced.priority", "listOrders.params.status", "app.prefs.scope").
	Target string `json:"target"`
}

// SeedRow is a row @seedRows declares: a row of a table the model seeded
// the table with. A plan inserts a new one, by its table and key, and
// never updates or deletes one: once it is in the table it is the app's to
// edit, so a seed whose other values change has no step.
type SeedRow struct {
	Table string `json:"table"`
	// Key is the row's key fields' values by field, as a JSON object.
	Key string `json:"key"`
	// Origin is the table's type.
	Origin string `json:"origin,omitempty"`
	// Insert adds the row unless the table holds a row of its key, or
	// another unique constraint refuses it: one statement in the model's
	// dialect, without a trailing semicolon.
	Insert string `json:"insert"`
}

// RoleSeed is a role @seedRoles declares: a row of a UserRole table the
// model keeps there. A plan inserts a new one and sets the permissions of
// one whose declaration changes; it never deletes one, since users may
// hold it.
type RoleSeed struct {
	Table string `json:"table"`
	Name  string `json:"name"`
	// Permissions are the role's permissions, in declaration order.
	Permissions []string `json:"permissions"`
	// Origin is the table's type.
	Origin string `json:"origin,omitempty"`
	// Insert adds the role when the table holds none of its name, and
	// gives one of its name with no permissions the seed's, as a role the
	// first registration created before the seed existed has (D81).
	// Update sets the permissions of the role of its name. Each is one
	// statement in the model's dialect, without a trailing semicolon.
	Insert string `json:"insert"`
	Update string `json:"update"`
}

// TableKind says what declared a table.
type TableKind string

const (
	// TableEntity is a table of a DB type.
	TableEntity TableKind = "entity"
	// TableJoin is a @manyToMany join table.
	TableJoin TableKind = "join"
	// TableHistory is a @versioned table's history table.
	TableHistory TableKind = "history"
)

// Table is one table and what hangs off it.
type Table struct {
	Name string    `json:"name"`
	Kind TableKind `json:"kind"`

	// Origin is the schema element the table comes from: the type name for
	// an entity table ("Order"), "Order.tags" for the join table that field
	// declares, and "Order" for its history table.
	Origin string `json:"origin,omitempty"`

	// Comment is the COMMENT ON TABLE text.
	Comment string `json:"comment,omitempty"`

	Columns     []*Column     `json:"columns"`
	PrimaryKey  *Constraint   `json:"primaryKey,omitempty"`
	Uniques     []*Constraint `json:"uniques,omitempty"`
	ForeignKeys []*ForeignKey `json:"foreignKeys,omitempty"`
	Indexes     []*Index      `json:"indexes,omitempty"`
	// Checks are the CHECK constraints the fields' enums and Validate rules
	// give their columns (D83).
	Checks []*Check `json:"checks,omitempty"`

	// PartitionBy is the partition clause of a partitioned table, as
	// create.sql writes it after PARTITION BY ("RANGE (recorded_at)").
	PartitionBy string `json:"partitionBy,omitempty"`
	// Partitions are the partitions create.sql creates of this table.
	Partitions []*Partition `json:"partitions,omitempty"`

	// History names the history table of a @versioned table; empty
	// otherwise.
	History string `json:"history,omitempty"`
	// HistoryExclude lists the columns @versioned({ exclude }) leaves out of
	// every history image, in declaration order. A plan seeds a new history
	// table with images that leave them out too.
	HistoryExclude []string `json:"historyExclude,omitempty"`
	// Optimistic is true for an @optimistic table (a _version bump with no
	// history).
	Optimistic bool `json:"optimistic,omitempty"`

	// Queue is a queue's key, for the table of a queue with one (D80); nil
	// for every other table. A plan that builds the index that keeps one
	// ready message per key first marks done the ready messages it would
	// refuse, keeping the one onDuplicate keeps.
	Queue *QueueKey `json:"queue,omitempty"`

	// Unmodeled lists what the table's definition holds that the model has
	// no form of, each as a phrase ("UNIQUE (email) in the table's
	// definition"). Only a model read from a database has any
	// (ReadDatabase, D116); a table the compiler writes has none. A plan
	// from a table with some rebuilds it as the new model writes it, which
	// drops each.
	Unmodeled []string `json:"unmodeled,omitempty"`

	// RLS, ForceRLS, and Policies record PostgreSQL Row-Level Security on a
	// tenant-scoped table (#923). Omitted when unset so non-tenant models are
	// unchanged.
	RLS      bool      `json:"rls,omitempty"`
	ForceRLS bool      `json:"forceRls,omitempty"`
	Policies []*Policy `json:"policies,omitempty"`
}

// Policy is one PostgreSQL Row-Level Security policy on a table (#923).
type Policy struct {
	Name      string `json:"name"`
	Using     string `json:"using"`
	WithCheck string `json:"withCheck"`
}

// QueueKey is a queue's key and what it does with it (D80).
type QueueKey struct {
	// Key is the key's column, for a key of one field, and Keys its
	// columns, in the key's order, for a key of several (D80, amended):
	// one of them is set, and Columns reads either.
	Key  string   `json:"key,omitempty"`
	Keys []string `json:"keys,omitempty"`
	// OnDuplicate is the queue's onDuplicate: append, replace or skip.
	OnDuplicate string `json:"onDuplicate,omitempty"`
	// Serialize is set for a queue that holds one claim per key.
	Serialize bool `json:"serialize,omitempty"`
}

// Column is one column of a table.
type Column struct {
	Name string `json:"name"`

	// Origin is the schema field the column stores ("Order.total"; a
	// relation field's foreign-key column has the relation field's origin).
	// Empty for a column the generator adds on its own (an added id,
	// _version, search_text, a history table's columns).
	Origin string `json:"origin,omitempty"`

	// Type is the column type in the dialect's spelling, as create.sql
	// writes it ("UUID", "TEXT[]", "TIMESTAMPTZ").
	Type     string `json:"type"`
	Nullable bool   `json:"nullable,omitempty"`

	// Default is the DEFAULT expression as create.sql writes it; empty
	// means none.
	Default string `json:"default,omitempty"`

	// Generated is the expression of a stored generated column; empty
	// means the column is not generated.
	Generated string `json:"generated,omitempty"`

	// Holds says what a SQLite column holds as JSON TEXT: "list" for a
	// list field's JSON array, "json" for a JSON value. It is empty for
	// every other column, and for every column of a Postgres model, whose
	// types tell a list and JSON from text.
	Holds string `json:"holds,omitempty"`

	// Element is what each element of a SQLite list column's JSON array
	// holds: TEXT, INTEGER, REAL or NUMERIC as SQLite stores the element's
	// type, BOOLEAN for JSON's true and false, JSON for a JSON value, and
	// BLOB for bytes. It is empty for every other column, and for every
	// column of a Postgres model, whose types name the element.
	Element string `json:"element,omitempty"`

	// document is true for the column of a RichText field (#1348). Only a
	// model BuildModel resolves from a schema says so: it is no part of the
	// model's JSON or its hash, which a database records, and the column's
	// type is a JSON value's. A plan from text to such a column says that a
	// cast makes no document (retypeHazards).
	document bool
}

// What a SQLite column holds as JSON TEXT (Column.Holds).
const (
	holdsList = "list"
	holdsJSON = "json"
)

// Constraint is a primary key or a unique constraint: its name, as the
// database gives it, and its columns.
type Constraint struct {
	Name    string   `json:"name"`
	Columns []string `json:"columns"`
}

// ForeignKey is one foreign key constraint.
type ForeignKey struct {
	Name           string   `json:"name"`
	Columns        []string `json:"columns"`
	RefTable       string   `json:"refTable"`
	RefColumns     []string `json:"refColumns"`
	OnDelete       string   `json:"onDelete"`
	SetNullColumns []string `json:"setNullColumns,omitempty"`
	// Deferrable is a key whose check a transaction may have wait (DEFERRABLE
	// INITIALLY IMMEDIATE), on Postgres: SQLite defers every key of a
	// transaction or none.
	Deferrable bool `json:"deferrable,omitempty"`
}

// Check is a CHECK constraint over one column (D83): the values an enum
// column holds, the bounds and pattern of a scalar or Validate rule, a 1D
// list's length and enum-element rules, or the kind of JSON the column's
// type says, ANDed. The dialect renders its
// predicate (sqlutil.Check.Expression / SQLiteExpression).
type Check struct {
	Name   string `json:"name"`
	Column string `json:"column"`
	// In lists the values an enum column holds, in declaration order. A
	// plan widens an enum's check in expand and narrows it in contract.
	In []string `json:"in,omitempty"`
	// ElementsIn lists the values a 1D enum list column holds, in
	// declaration order (Postgres only).
	ElementsIn []string `json:"elementsIn,omitempty"`
	// Min and Max bound a number column, MinLength and MaxLength a text
	// column's length in characters, and Pattern a text column's Postgres
	// regular expression (omitted on SQLite).
	Min       *float64 `json:"min,omitempty"`
	Max       *float64 `json:"max,omitempty"`
	MinLength *int     `json:"minLength,omitempty"`
	MaxLength *int     `json:"maxLength,omitempty"`
	Pattern   string   `json:"pattern,omitempty"`
	// ListMin and ListMax bound a 1D list column's element count.
	ListMin *int `json:"listMin,omitempty"`
	ListMax *int `json:"listMax,omitempty"`
	// JSON is the one kind of JSON value a JSON column holds, "array" or
	// "object". The models of earlier versions hold none.
	JSON sqlutil.JSONKind `json:"json,omitempty"`
	// JSONAsText says that the column is of Postgres's type JSON, not JSONB.
	JSONAsText bool `json:"jsonAsText,omitempty"`
	// Variant holds a variant field's JSON column to the member its
	// sibling column names (D149), which each dialect renders its own way.
	Variant *sqlutil.VariantCheck `json:"variant,omitempty"`
	// Row holds a row to a @check declaration, across its columns; Column
	// is then empty, and the declaration's name tells the check apart.
	Row *sqlutil.RowCheck `json:"row,omitempty"`
}

// place is what a check of a table is told apart by: the column it holds,
// which has at most one, or the name of its @check declaration.
func (c *Check) place() string {
	if c.Row != nil {
		return "@check " + c.Row.Name
	}
	return c.Column
}

// spec is the check's rule as sqlutil renders it.
func (c *Check) spec() sqlutil.Check {
	return sqlutil.Check{
		Column: c.Column, In: c.In, ElementsIn: c.ElementsIn,
		Min: c.Min, Max: c.Max, MinLength: c.MinLength, MaxLength: c.MaxLength,
		Pattern: c.Pattern, ListMin: c.ListMin, ListMax: c.ListMax, JSON: c.JSON, JSONAsText: c.JSONAsText, Variant: c.Variant, Row: c.Row,
	}
}

// sameRule reports whether two checks hold their columns to the same rule,
// whatever the columns' names.
func sameRule(a, b *Check) bool {
	eqF := func(x, y *float64) bool { return (x == nil) == (y == nil) && (x == nil || *x == *y) }
	eqI := func(x, y *int) bool { return (x == nil) == (y == nil) && (x == nil || *x == *y) }
	return slices.Equal(a.In, b.In) && slices.Equal(a.ElementsIn, b.ElementsIn) &&
		eqF(a.Min, b.Min) && eqF(a.Max, b.Max) &&
		eqI(a.MinLength, b.MinLength) && eqI(a.MaxLength, b.MaxLength) &&
		a.Pattern == b.Pattern && a.JSON == b.JSON && a.JSONAsText == b.JSONAsText &&
		eqI(a.ListMin, b.ListMin) && eqI(a.ListMax, b.ListMax) &&
		reflect.DeepEqual(a.Variant, b.Variant) && sameRowCheck(a.Row, b.Row)
}

// sameRowCheck reports whether two @check declarations hold a row to the
// same predicate. A declaration that is written another way and gives the
// same SQL is the same.
func sameRowCheck(a, b *sqlutil.RowCheck) bool {
	if a == nil || b == nil {
		return a == b
	}
	for name, how := range a.Columns {
		if other, both := b.Columns[name]; both && !how.ComparesAs(other) {
			return false // One text, and another comparison.
		}
	}
	left, right := sqlutil.Check{Row: a}, sqlutil.Check{Row: b}
	return left.Expression(sqlutil.QuoteIdentifier) == right.Expression(sqlutil.QuoteIdentifier)
}

// RawSQL is a piece of raw SQL the schema declares (@rawSql, D83). A plan
// runs it when it is new or its checksum changes, and its down when the
// schema no longer declares it.
type RawSQL struct {
	ID string `json:"id"`
	// Origin is the type that declares it.
	Origin string `json:"origin,omitempty"`
	// Position is where it runs: "tables", after the tables and before the
	// indexes, or "indexes", after every object the schema declares.
	Position string `json:"position"`
	// After is the piece it runs right after, or empty.
	After string `json:"after,omitempty"`
	// Statements are the piece's statements and Down its down's, each
	// without its semicolon.
	Statements []string `json:"statements"`
	Down       []string `json:"down,omitempty"`
	// Reads are the table columns the piece depends on (explicit reads
	// unioned with references scanned from Statements), sorted.
	Reads []*ColumnRef `json:"reads,omitempty"`
	// Checksum is the SHA-256 of the statements (sqlutil.StatementsChecksum).
	Checksum string `json:"checksum"`
}

// Partition is a partition of a partitioned table.
type Partition struct {
	Name string `json:"name"`
	// Bound is the partition bound as create.sql writes it ("DEFAULT").
	Bound string `json:"bound"`
}

// Function is a function the model creates, such as a history capture
// function.
type Function struct {
	Name string `json:"name"`
	// Arguments is the argument type list DROP FUNCTION names it by,
	// without parentheses ("INTEGER, INTEGER"; empty for none).
	Arguments string `json:"arguments,omitempty"`
	// Definition is the CREATE OR REPLACE FUNCTION statement, rendered as
	// create.sql renders it, without a trailing semicolon.
	Definition string `json:"definition"`
	// Origin is the type whose decorator adds it ("Order").
	Origin string `json:"origin,omitempty"`
}

// Trigger is a trigger the model creates.
type Trigger struct {
	Name  string `json:"name"`
	Table string `json:"table"`
	// Definition is the CREATE TRIGGER statement, without a trailing
	// semicolon.
	Definition string `json:"definition"`
	Origin     string `json:"origin,omitempty"`
	// Backfill is the statement an @enqueueOnChange({ backfill: true })
	// runs where a plan creates its trigger on a table the previous model
	// has (D88): a message for each row that meets the conditions. On
	// SQLite the declaration's first trigger holds it. Empty for every
	// other trigger.
	Backfill string `json:"backfill,omitempty"`
	// BackfillOnWhenChange is the statement an
	// @enqueueOnChange({ backfillOnWhenChange: true }) runs when a plan
	// changes its trigger's When predicate on a table the previous model
	// has (D88, #667). On SQLite the declaration's first trigger holds it.
	// An @audience table with levels sets it too (#1324), to the statement
	// that resolves its rows, and a table whose documents' references are
	// kept, to its Backfill (#1348). Empty for every other trigger.
	BackfillOnWhenChange string `json:"backfillOnWhenChange,omitempty"`
	// StaleOnWhenChange is the statement a plan runs just before
	// BackfillOnWhenChange, or empty: of a table whose documents' references
	// are kept, it deletes those the documents, as the trigger now reads
	// them, no longer hold (#1348).
	StaleOnWhenChange string `json:"staleOnWhenChange,omitempty"`
	// When is the canonical predicate of an @enqueueOnChange's when
	// conditions, in the trigger's table's column names (D88, #667). Empty
	// when the declaration has no when conditions or for non-enqueue triggers,
	// but for an @audience's with levels, whose levels, owner and parent it
	// holds (sqlgen.AudienceTrigger.LevelsKey), and for that of a table's
	// documents (sqlgen.ReferencesDocument.Reads, MentionsTrigger.Reads).
	When string `json:"when,omitempty"`
	// BackfillNote is what a plan says of the step that runs Backfill, when
	// the trigger's backfill is not @enqueueOnChange's: an @audience
	// table's, which resolves every row's audience (D156), or that of a
	// table whose documents' references are kept (#1348).
	BackfillNote string `json:"backfillNote,omitempty"`
	// Cleanup is the statement a plan runs with the step that drops the
	// trigger, when the new model still has CleanupTable: it deletes the
	// rows the trigger kept there, which nothing else would (#1348). On
	// SQLite the update's trigger holds it.
	Cleanup      string `json:"cleanup,omitempty"`
	CleanupTable string `json:"cleanupTable,omitempty"`
	// Refuses is set on a trigger that fails a write it does not allow, as
	// a @stateMachine's guard (D118) and a @fenced counter's trigger (D119)
	// do. A plan creates such a trigger on a table the previous model has
	// in the contract phase, when no server of the previous version is left
	// to make a write it refuses, and drops a changed one in expand
	// (diffTriggers), unless StateGuard is set on both models, in which
	// case expand installs the union guard and contract tightens to the
	// new one. Those of an @audience table are created and replaced in
	// expand instead (placeAudience).
	Refuses bool `json:"refuses,omitempty"`
	// StateGuard holds the structured transition rule of a @stateMachine
	// guard trigger (D118) so the planner can install a union guard between
	// expand and contract. Nil on older manifests and non-guard triggers.
	StateGuard *StateGuard `json:"stateGuard,omitempty"`
	// Audience says whether the rows of an @audience table may be public,
	// or be opened by a link (#1360). On SQLite its insert's trigger and its
	// update's always hold it, since a plan places them by a rule of their
	// own (placeAudience); on Postgres its trigger holds it on a table with
	// one of the two. Nil on every other trigger.
	Audience *AudienceOpening `json:"audience,omitempty"`
}

// AudienceOpening is what the options public and links of an @audience
// table make of its rows (#1360). A plan that turns one on or off tells
// whose access changes (audienceHazards).
type AudienceOpening struct {
	Public bool `json:"public,omitempty"`
	Links  bool `json:"links,omitempty"`
	// Inherits is whether the table has an inheritFrom.
	Inherits bool `json:"inherits,omitempty"`
	// Key is the table's key, and Lists the columns of the principals a row
	// names at each level, read's first.
	Key   string   `json:"key"`
	Lists []string `json:"lists"`
}

// members is whether everyone is ir.MembersPrincipal on the table, as
// ir.AudienceDef.Members says.
func (a AudienceOpening) members() bool { return a.Public || a.Links }

// modelAudience is the AudienceOpening of an audience trigger.
func modelAudience(t sqlgen.AudienceTrigger) *AudienceOpening {
	a := &AudienceOpening{Public: t.Public, Links: t.Links, Inherits: t.Parent != "", Key: sqlutil.Unquote(t.Key), Lists: []string{sqlutil.Unquote(t.Named)}}
	for _, level := range t.Levels {
		a.Lists = append(a.Lists, sqlutil.Unquote(level.Named))
	}
	return a
}

// StateGuard holds the structured @stateMachine transition rule of a guard
// trigger (D118).
type StateGuard struct {
	Field           string           `json:"field"`
	Column          string           `json:"column"`
	Terminal        []string         `json:"terminal,omitempty"`
	FromNull        []string         `json:"fromNull,omitempty"`
	Moves           []StateGuardMove `json:"moves,omitempty"`
	TerminalMessage string           `json:"terminalMessage,omitempty"`
	RefusedMessage  string           `json:"refusedMessage,omitempty"`
}

// StateGuardMove is one state of a StateGuard and where it may go.
type StateGuardMove struct {
	From   string   `json:"from"`
	To     []string `json:"to,omitempty"`
	ToNull bool     `json:"toNull,omitempty"`
}

// modelStateGuard converts a sqlgen.StateGuard into its manifest form,
// omitting message templates that match the defaults.
func modelStateGuard(g sqlgen.StateGuard) *StateGuard {
	sg := &StateGuard{
		Field:    g.Field,
		Column:   g.Column,
		Terminal: slices.Clone(g.Terminal),
		FromNull: slices.Clone(g.FromNull),
	}
	if g.TerminalMessage != "" && g.TerminalMessage != naming.DefaultGuardTerminal {
		sg.TerminalMessage = g.TerminalMessage
	}
	if g.RefusedMessage != "" && g.RefusedMessage != naming.DefaultGuardRefused {
		sg.RefusedMessage = g.RefusedMessage
	}
	for _, m := range g.Moves {
		sg.Moves = append(sg.Moves, StateGuardMove{
			From:   m.From,
			To:     slices.Clone(m.To),
			ToNull: m.ToNull,
		})
	}
	return sg
}

// sqlgenStateGuard reconstructs the sqlgen.StateGuard for a trigger carrying
// StateGuard metadata.
func (t *Trigger) sqlgenStateGuard(dialect Dialect) sqlgen.StateGuard {
	sg := t.StateGuard
	quote := sqlutil.QuoteIdentifier
	if dialect == SQLite {
		quote = qs
	}
	moves := make([]sqlgen.StateGuardMove, len(sg.Moves))
	for i, m := range sg.Moves {
		moves[i] = sqlgen.StateGuardMove{
			From:   m.From,
			To:     slices.Clone(m.To),
			ToNull: m.ToNull,
		}
	}
	return sqlgen.StateGuard{
		Origin:          t.Origin,
		Field:           sg.Field,
		Table:           t.Table,
		QuotedTable:     quote(t.Table),
		Column:          sg.Column,
		QuotedColumn:    quote(sg.Column),
		FunctionName:    t.Table + "_" + sg.Column + "_transition_guard",
		TriggerName:     t.Name,
		Terminal:        slices.Clone(sg.Terminal),
		FromNull:        slices.Clone(sg.FromNull),
		Moves:           moves,
		TerminalMessage: sg.TerminalMessage,
		RefusedMessage:  sg.RefusedMessage,
	}
}

// View is a projection view (plain or materialized, #664).
type View struct {
	// Schema is the view's pool; Name its name inside it. A view without a
	// pool is created beside the tables (D90), in outputs.sql.sourceSchema
	// or, empty, the search_path's schema.
	Schema string `json:"schema"`
	Name   string `json:"name"`
	// Materialized is true for a PostgreSQL MATERIALIZED VIEW (#664).
	Materialized bool `json:"materialized,omitempty"`
	// Owner is the role the view is created as (outputs.sql.viewOwner);
	// empty creates it as the runner.
	Owner string `json:"owner,omitempty"`
	// Definition is the CREATE [MATERIALIZED] VIEW statement, its unique key
	// index when materialized, and its COMMENT statements, each without a
	// trailing semicolon, in order.
	Definition []string `json:"definition"`
	// Origin is the projection type ("AppPreference").
	Origin string `json:"origin,omitempty"`
	// Columns are the columns the view publishes, in order: its readers'
	// contract.
	Columns []*ViewColumn `json:"columns"`
	// Reads are the table columns the view reads, sorted.
	Reads []*ColumnRef `json:"reads,omitempty"`
	// RowRule is true for a table's row-rule view (#1097), which publishes
	// its table's columns by name: a reader names the ones it reads, so a
	// column the view gains breaks none.
	RowRule bool `json:"rowRule,omitempty"`
}

// ViewColumn is one column a view publishes.
type ViewColumn struct {
	Name     string `json:"name"`
	Type     string `json:"type"`
	Nullable bool   `json:"nullable,omitempty"`
}

// ColumnRef names a table column.
type ColumnRef struct {
	Table  string `json:"table"`
	Column string `json:"column"`
}

// Graph is a version graph whose tables the model holds.
type Graph struct {
	Name        string `json:"name"`
	SchemaEpoch int    `json:"schemaEpoch"`
	// Members lists each member table with its content columns: the
	// columns a commit hashes and merges (D17), so not the audit fields,
	// the graph's own columns or an excluded conflict unit.
	Members []*GraphMember `json:"members"`
	// EpochSteps are the steps the schema declares for the graph
	// (@versionGraph epochs, #1254), as its engines read them. A graph that
	// declares none has no such member, so its model keeps its hash.
	EpochSteps []ir.GraphEpochStep `json:"epochSteps,omitempty"`

	// epochUnknown marks a graph of a model read from a database, which
	// records no schema epoch: SchemaEpoch and EpochSteps are those of the
	// schema it is read against. It is in no document, so a recorded model
	// keeps its hash.
	epochUnknown bool
}

// GraphMember is one member table of a version graph.
type GraphMember struct {
	Table   string   `json:"table"`
	Content []string `json:"content"`
}

// CanonicalJSON returns the model in the form its hash is taken over:
// ir.CanonicalJSON of its JSON encoding (compact, object keys sorted).
func (m *Model) CanonicalJSON() ([]byte, error) {
	raw, err := json.Marshal(m)
	if err != nil {
		return nil, err
	}
	return ir.CanonicalJSON(raw)
}

// Hash returns the lowercase hex SHA-256 of the model's canonical JSON.
func (m *Model) Hash() (string, error) {
	canonical, err := m.CanonicalJSON()
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(canonical)
	return hex.EncodeToString(sum[:]), nil
}
