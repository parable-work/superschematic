package rules

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
)

// Convert is how the adapter converts a value between the core's JSON and
// its column.
type Convert string

// The conversions a layout column names.
const (
	// ConvertNone binds and reads the value as it is.
	ConvertNone Convert = ""
	// ConvertEpochMillis is a timestamp the core holds as epoch
	// milliseconds: bound and read as a time.Time on Postgres, and as the
	// text Date.prototype.toISOString writes on SQLite.
	ConvertEpochMillis Convert = "epochMillis"
	// ConvertLocalDateTime is a wall date-time (Temporal.LocalDateTime)
	// the core holds as its canonical text, 2026-10-31T09:00:00: bound as
	// the text, and read back as it from a Postgres TIMESTAMP's time.Time
	// and from SQLite's text in whichever form it holds.
	ConvertLocalDateTime Convert = "localDateTime"
)

// Layout is a database's layout document, as internal/generator/behaviorlayout
// writes it and a generated ORM embeds it: each table that composes
// behaviors, by its type's name.
//
// A document may also name a version graph's members (its members member,
// #1037), which this adapter does not read: it answers no row read by an
// entity key, so a Comments ref block that names a member is refused as
// one that names no row. ParseLayout passes over them.
type Layout struct {
	// Database is the DB service name prefixed onto queue wake keys
	// ("<database>/<queue>", D145); empty in layouts written before it existed.
	Database string `json:"database,omitempty"`

	Types map[string]*Table `json:"types"`

	// Declarations are the declaration files of the declarative behaviors
	// (D103's step 5) the tables' uses name, each whole, which a command's
	// core is handed (Declarer) before the layout's specs are checked;
	// none for a layout whose uses name none.
	Declarations []json.RawMessage `json:"declarations,omitempty"`

	// Permissions is where a permissions read is answered (D200): the
	// database's identity tables; nil for a layout that names none, whose
	// reads answer no subject.
	Permissions *Permissions `json:"permissions,omitempty"`

	// checks is the define check of each type, made once per core a
	// command runs on over this layout.
	checks layoutChecks
}

// maxCheckedCores is how many cores' define checks a layout keeps; a check
// by one more forgets them all, to be made again.
const maxCheckedCores = 16

// layoutChecks is a layout's define checks, each by the core that made
// it.
type layoutChecks struct {
	mu   sync.Mutex
	made []checkBy
}

// checkBy is one core's define check: the refusal of each type whose spec
// it refused.
type checkBy struct {
	core     Core
	refusals map[string]*Refusal
}

// sameCore reports whether a and b are one core. A core whose value Go
// cannot compare (a struct holding a slice, say) is no other's, so each
// command's check by it is made again.
func sameCore(a, b Core) (same bool) {
	defer func() {
		if recover() != nil {
			same = false
		}
	}()
	return a == b
}

// Table is the layout of one table that composes behaviors.
type Table struct {
	// Type is the type's name, as the core names it.
	Type string `json:"type"`
	// Table is the table, unquoted.
	Table string `json:"table"`
	// Key is the primary key. The core's key of a row is the key's wire
	// form (a UUID's base62 text, any other key's text), which the adapter
	// converts by its type.
	Key Column `json:"key"`
	// Version is the version column, _version, which @optimistic's trigger
	// bumps on every update.
	Version string `json:"version"`
	// Live is the condition a soft-deletable table's live rows meet, its
	// deletedAt column NULL; nil for a table without deletedAt. The adapter
	// reads and writes a live row alone, so the core refuses a command on a
	// row the repository holds deleted as not_found, and a soft delete
	// another makes under a command moves the row.
	Live *Live `json:"live,omitempty"`
	// Own are the own fields the core reads (a row's own) and a create and
	// an update write, in column order.
	Own []Column `json:"own"`
	// Audit are the audit fields the core reads beside the own fields and
	// no command writes: createdBy (D87), which the repositories stamp with
	// an operation's caller and a Workflow transition's by may name (D104).
	// A row read holds each among its own fields, converted as an own
	// column is; a write never sets one, so a change set naming one is
	// refused as an own field the layout lacks. Absent for a table without
	// a scalar createdBy.
	Audit []Column `json:"audit,omitempty"`
	// UpdatedAt is the updatedAt column an update of a row's own or owned
	// fields sets to the database's clock when another row's command
	// writes it (a Reactions set or move through a link, on each row that
	// points at the row, or on hearing a linking row, #818; an operation of
	// the row's Lease, Derived, Budget, Payments or Supply that a rule of
	// another row calls, #587), as a repository's update of the row would;
	// the command's own row takes its caller's ExecuteOptions.NowColumns
	// instead. Empty for a table no rule writes so, or with no updatedAt.
	UpdatedAt string `json:"updatedAt,omitempty"`
	// Uses are the table's uses, each implements use and each field use,
	// in the type's list order.
	Uses []Use `json:"uses"`
	// Spec is the type as the core runs it.
	Spec TypeSpec `json:"spec"`
	// Deadlines is the queue the deadlines its uses arm are messages of;
	// nil for a table whose behaviors arm none.
	Deadlines *Deadlines `json:"deadlines,omitempty"`
	// Changes is the queue the table's change trigger writes a message of
	// for each write its behaviors hear (D103); nil for a table nothing
	// hears.
	Changes *Changes `json:"changes,omitempty"`
	// Events is the queue the events its behaviors emit are messages of
	// (D104); nil for a table whose behaviors emit none.
	Events *Events `json:"events,omitempty"`
	// SearchQueue is the indexing queue of a @searchable table (D155), woken
	// after a command writes a row of this table; empty for any other table.
	SearchQueue string `json:"searchQueue,omitempty"`
	// Fences are the table's @fenced counters (D119), in declaration order,
	// with unquoted column names, which the adapter advances on row updates
	// and soft deletes; empty for a table with none.
	Fences []Fence `json:"fences,omitempty"`
}

// Fence is a @fenced counter of a behavior table (D119): Column is the
// unquoted counter column and Covers are the unquoted covered columns
// (empty when the fence covers every update of the row).
type Fence struct {
	Column string   `json:"column"`
	Covers []string `json:"covers,omitempty"`
}

// Events is a table's event queue (D104): one message per event a
// behavior emits about a row (Cx::emit), which the adapter writes in the
// command's unit and a behavior worker claims and hands to the project's
// handler, spending it (SpendEvent). Each member but Queue is a column,
// unquoted.
type Events struct {
	// Queue is the queue's type (ProblemEvent), Table its table.
	Queue string `json:"queue"`
	Table string `json:"table"`
	// RowKey holds the key of the row the event is about, bound as the row
	// table's key binds; Use the id of the use that emitted it; Kind the
	// event's kind; At the command's time in epoch milliseconds; Payload
	// what the event says, JSON.
	RowKey  string `json:"rowKey"`
	Use     string `json:"use"`
	Kind    string `json:"kind"`
	At      string `json:"at"`
	Payload string `json:"payload"`
}

// Changes is a hearing table's change queue (D103): one message per write
// of a row, whoever makes it, which the table's trigger writes and a
// behavior worker claims and runs (RunChange). Each member but Queue is a
// column, unquoted.
type Changes struct {
	// Queue is the queue's type (TicketChange), Table its table.
	Queue string `json:"queue"`
	Table string `json:"table"`
	// RowKey holds the row's key, as the row table's key column holds it;
	// Write the write (insert, update or delete); At its time in epoch
	// milliseconds by the database's clock; Before and After the row's
	// columns before and after it, a JSON object by column or NULL.
	RowKey string `json:"rowKey"`
	Write  string `json:"write"`
	At     string `json:"at"`
	Before string `json:"before"`
	After  string `json:"after"`
}

// Deadlines is a table's deadline queue (D103): one live message per row,
// use and deadline name, due when the deadline falls due, which a behavior
// worker claims and runs. Each member but Queue is a column, unquoted.
type Deadlines struct {
	// Queue is the queue's type (TicketDeadline), Table its table.
	Queue string `json:"queue"`
	Table string `json:"table"`
	// RowKey holds the row's key, bound as the row table's key binds; Use
	// the use id; Name the deadline's name; At the epoch milliseconds it
	// was armed to fall due at; Payload the arming's payload, JSON.
	RowKey  string `json:"rowKey"`
	Use     string `json:"use"`
	Name    string `json:"name"`
	At      string `json:"at"`
	Payload string `json:"payload"`
}

// Live is what a live row of a soft-deletable table holds: NULL in its
// deletedAt column.
type Live struct {
	// Column is the deletedAt column, unquoted.
	Column string `json:"column"`
}

// Column is a field of a table and the column that holds it.
type Column struct {
	// Field is the field's name in the IR: the member a generated row holds
	// it under, and the name the core gives an own field.
	Field string `json:"field"`
	// Column is its column, unquoted.
	Column string `json:"column"`
	// Type is its IR type's name: string, number, boolean or a scalar
	// (Temporal.DateTime, Identity.UUID, Generic.JSON).
	Type string `json:"type"`
	// Convert is how the adapter converts it; ConvertNone for none, and
	// for a list, whose elements it converts by Type alone.
	Convert Convert `json:"convert,omitempty"`
	// List is true for a column that holds a list of Type: a Postgres
	// array, which pgx scans as a []any, or a jsonb list, and on SQLite
	// the JSON text of one. An @audience table's audience ids are one, a
	// uuid[] (D156), which the adapter converts element by element. False
	// for one value, and for a map.
	List bool `json:"list,omitempty"`
	// UUIDVersion is 7 for a key of which a create that names none makes a
	// version 7 UUID, which begins with the time in milliseconds. 0 for any
	// other column, and for a key that is version 4, all random.
	UUIDVersion int `json:"uuidVersion,omitempty"`
}

// OwnedField is a behavior's declared field and the column it takes.
type OwnedField struct {
	// Name is the declared name, as the core names it in a row's owned
	// fields (enteredAt).
	Name string `json:"name"`
	Column
	// Value is true for the use's value field, the anchor field itself.
	Value bool `json:"value,omitempty"`
}

// Use is one use of a behavior on a table: on a field, or implemented by
// the type.
type Use struct {
	// ID is the use's id: its anchor field's name, or the behavior's name
	// for a type anchor.
	ID       string `json:"id"`
	Behavior string `json:"behavior"`
	// Member is the name a repository puts its operations under: the
	// anchor field, or the behavior's storage key in camel case (timers).
	Member string `json:"member"`
	// Anchor is the anchor field; "" for a type anchor.
	Anchor     string       `json:"anchor,omitempty"`
	Fields     []OwnedField `json:"fields"`
	Operations []Operation  `json:"operations"`
	// Tables are the sub-tables the use's behavior keeps per row.
	Tables []SubTable `json:"tables,omitempty"`
	// Shared are the tables the use's behavior keeps for the table as a
	// whole (D103's step 4).
	Shared []SharedTable `json:"shared,omitempty"`
}

// SubTable is a sub-table a use keeps per row (D103): a child table of the
// row, keyed within it, which only the behavior's operations write.
type SubTable struct {
	// Name is the declared name (deadlines), Table the table, unquoted, and
	// Row the column holding the row's key, bound as the row table's key
	// binds.
	Name  string `json:"name"`
	Table string `json:"table"`
	Row   string `json:"row"`
	// Key is the declared key field and its column; Fields are the other
	// declared fields, in the declaration's order.
	Key    OwnedField   `json:"key"`
	Fields []OwnedField `json:"fields"`
	// SearchQueue is the parent table's @searchable indexing queue when writes
	// to this sub-table trigger search indexing (Comments messages, D155);
	// empty otherwise.
	SearchQueue string `json:"searchQueue,omitempty"`
}

// Operation is an operation a behavior declares on a row, or on the table
// as a whole.
type Operation struct {
	Name   string `json:"name"`
	Writes bool   `json:"writes"`
	// Table is true for an operation of the table as a whole (D104), a
	// declaration's scope schema: a repository method that takes no key,
	// which the adapter runs as a command without a row (RunTableOperation).
	Table bool `json:"table,omitempty"`
	// Level is, on a table whose @audience lists levels (#1324), the level
	// the operation's caller needs on the row: read, comment or edit. Empty
	// on any other table, where Writes says whether the caller must be able
	// to write the row.
	Level string `json:"level,omitempty"`
	// Asks is, on a table whose @audience lists no levels, read for an
	// operation that writes and asks its caller only to read the row, since
	// it writes nothing of it (Comments' markRead, Tree's copy, #1360).
	// Empty for any other.
	Asks string `json:"asks,omitempty"`
	// Creates is true for an operation that makes rows of the table (Tree's
	// copy, #1360).
	Creates bool `json:"creates,omitempty"`
}

// ParseLayout reads a layout document, refusing one whose table names no
// table, key column or version column, or whose entry's type is not its
// name.
func ParseLayout(data []byte) (*Layout, error) {
	var layout Layout
	if err := json.Unmarshal(data, &layout); err != nil {
		return nil, fmt.Errorf("rules: the behaviors' layout does not parse: %w", err)
	}
	if layout.Types == nil {
		return nil, fmt.Errorf("rules: the behaviors' layout holds no types member")
	}
	for name, table := range layout.Types {
		switch {
		case table == nil:
			return nil, fmt.Errorf("rules: the behaviors' layout's type %s is null", name)
		case table.Type != name:
			return nil, fmt.Errorf("rules: the behaviors' layout holds type %s under %s", table.Type, name)
		case table.Table == "" || table.Key.Column == "":
			return nil, fmt.Errorf("rules: the behaviors' layout's type %s names no table or key column", name)
		case table.Version == "" && len(table.Uses) > 0:
			// A table with no version column is one the layout holds
			// read-only (D152), which composes no behavior.
			return nil, fmt.Errorf("rules: the behaviors' layout's type %s composes behaviors and names no version column", name)
		}
	}
	return &layout, nil
}

// MustParseLayout is ParseLayout for a generated package's variable; it
// panics on a document that does not parse.
func MustParseLayout(data []byte) *Layout {
	layout, err := ParseLayout(data)
	if err != nil {
		panic(err)
	}
	return layout
}

// table is the table of a type, or the internal refusal naming the types
// the layout holds.
func (l *Layout) table(typeName string) (*Table, error) {
	if table := l.Types[typeName]; table != nil {
		return table, nil
	}
	known := slices.Sorted(maps.Keys(l.Types))
	held := "none"
	if len(known) > 0 {
		held = strings.Join(known, ", ")
	}
	return nil, Internal("the behaviors' layout has no type %s; it holds %s", typeName, held)
}

// refusalOf is the define check's refusal of a type: nil for a type the
// core takes. The check of every type the layout holds is made once per
// core, the first time a command runs on it over the layout, as rules.ts
// keeps it per core and layout; a check that fails with an error is made
// again by the next command.
func (l *Layout) refusalOf(core Core, typeName string) (*Refusal, error) {
	l.checks.mu.Lock()
	defer l.checks.mu.Unlock()
	var refusals map[string]*Refusal
	for _, made := range l.checks.made {
		if sameCore(made.core, core) {
			refusals = made.refusals
			break
		}
	}
	if refusals == nil {
		names := slices.Sorted(maps.Keys(l.Types))
		specs := make([]TypeSpec, len(names))
		for i, name := range names {
			specs[i] = l.Types[name].Spec
		}
		// The core runs the declarative behaviors the layout's uses name
		// (D103's step 5) before it checks the specs that name them.
		if declarer, ok := core.(Declarer); ok && len(l.Declarations) > 0 {
			if _, err := declarer.Declare(l.Declarations...); err != nil {
				return nil, err
			}
		}
		found, err := core.Check(specs)
		if err != nil {
			return nil, err
		}
		refusals = map[string]*Refusal{}
		for i, name := range names {
			if i < len(found) && found[i] != nil {
				refusals[name] = found[i]
			}
		}
		if len(l.checks.made) >= maxCheckedCores {
			l.checks.made = nil
		}
		l.checks.made = append(l.checks.made, checkBy{core: core, refusals: refusals})
	}
	refusal := refusals[typeName]
	if refusal == nil {
		return nil, nil
	}
	// A copy, so no command's caller changes another's refusal.
	copied := *refusal
	return &copied, nil
}
