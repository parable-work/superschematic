package rules_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	rules "github.com/parable-work/superschematic/runtime/rules/go"
	"github.com/parable-work/superschematic/runtime/rules/go/internal/rulestest"
)

// The recorded scenarios are the specification (D103): the transcripts
// superschematic-rules-testkit writes from core-workflow.json,
// core-timers.json, core-reactions.json, core-reactions-changes.json,
// core-constants.json, core-staterules.json and core-approvals.json, from
// the work queue's recordings workqueue-lease.json, workqueue-presence.json,
// workqueue-budget.json and workqueue-retries.json (core-lease,
// core-presence, core-budget and core-retries, D104), and from the
// scenarios written by hand in their format where the engine recorded
// none, core-workflow-principals.json, core-freezes-and-sign-offs.json,
// core-retries-waits.json, core-periods-and-presence.json, core-seats.json,
// core-reconcile.json, core-schedules.json and core-pool.json (D104), and
// core-recurrence.json (#601) and core-service-clock.json, whose transcripts
// hold each command's row version too. The transcripts for core-schedules,
// core-pool, core-recurrence and core-service-clock also hold the
// events each command wrote; core-pool's (Pool's row-less
// pick and its recheck events, D104) and core-lease's expireHolder hold
// commands without a row, each run through Execute with no row to read
// back, its result or refusal and the rows its calls wrote compared
// (runtime/engine/testdata/rules/*.transcript.json, whose format its
// transcript module states) replayed through this adapter on SQLite and on
// Postgres, as the TypeScript adapter replays them
// (runtime/http/typescript/src/rules-transcript.test.ts). Each scenario
// gets a table per type and database, its own fields' columns (a mapped
// link's <link>Id among them) beside the owned columns the layout rule
// gives each use of any version and _version, with @optimistic's trigger;
// for each use whose behavior declares tables, a sub-table per table, a
// child of the row; when a use's behavior arms deadlines, the type's
// deadline queue; and when a use's behavior declares events, the type's
// event queue (D104). A Generic.Int64 column is an integer column, as sqlgen
// writes one, and a command presents the preconditions the transcript's
// command holds (D104). Each check runs on the core alone, answering
// whether the type has rows from its table; each command runs through
// Execute in a transaction of its own over a layout of every type the
// step's database holds, each at the version live at it (a deadline the
// runner ran among them, which reads its arming and spends it, and a
// change the runner drained, whose listeners write rows of other types),
// its refusal compared whole and the row it names read back after it and
// compared, with its version when the transcript holds it (so a repeat is
// held to writing nothing), its sub-table rows, its armed deadlines, the
// other rows its change set wrote, and the events it wrote (D104), read
// from each of the database's types' event queues (ReadQueuedEvents) after
// it, compared type by type in the order written, and then deleted, so no
// queue holds an event the step's expect lacks; and each raw step writes
// owned columns with SQL past the adapter.
// The Postgres replay skips without SUPERSCHEMATIC_RULES_TEST_DATABASE_URL.
//
// The tables here follow the layout rule as the core's README states it,
// restated by this test (the corpus's uses are type-anchored: Workflow's
// workflow_status and workflow_entered_at, Timers' sub-table
// <table>_timers_deadlines, Approvals' <table>_approvals_sign_offs; but
// core-reconcile's Workflow and Reconcile, anchored on the fields status
// and observed: status and status_entered_at, observed and
// observed_observed_at). The
// layout the generator writes
// (internal/generator/behaviorlayout) is held by the generated packages'
// own end-to-end tests, not by this one.

// transcriptFile is a transcript and its floor: the steps it holds, the
// testkit's floor (tests/transcript.rs), each of which each dialect
// replays, so a regression cannot pass by skipping.
type transcriptFile struct {
	path  string
	floor int
}

var transcriptFiles = []transcriptFile{
	{"../../engine/testdata/rules/core-workflow.transcript.json", 96},
	{"../../engine/testdata/rules/core-timers.transcript.json", 138},
	{"../../engine/testdata/rules/core-reactions.transcript.json", 618},
	{"../../engine/testdata/rules/core-reactions-changes.transcript.json", 62},
	{"../../engine/testdata/rules/core-workflow-principals.transcript.json", 101},
	{"../../engine/testdata/rules/core-constants.transcript.json", 49},
	{"../../engine/testdata/rules/core-staterules.transcript.json", 88},
	{"../../engine/testdata/rules/core-approvals.transcript.json", 146},
	{"../../engine/testdata/rules/core-freezes-and-sign-offs.transcript.json", 115},
	{"../../engine/testdata/rules/core-lease.transcript.json", 474},
	{"../../engine/testdata/rules/core-presence.transcript.json", 141},
	{"../../engine/testdata/rules/core-budget.transcript.json", 513},
	{"../../engine/testdata/rules/core-retries.transcript.json", 282},
	{"../../engine/testdata/rules/core-retries-waits.transcript.json", 158},
	{"../../engine/testdata/rules/core-periods-and-presence.transcript.json", 79},
	{"../../engine/testdata/rules/core-seats.transcript.json", 88},
	{"../../engine/testdata/rules/core-leased-rows.transcript.json", 56},
	{"../../engine/testdata/rules/core-reconcile.transcript.json", 58},
	{"../../engine/testdata/rules/core-schedules.transcript.json", 161},
	{"../../engine/testdata/rules/core-service-clock.transcript.json", 10},
	{"../../engine/testdata/rules/core-fulfillment.transcript.json", 22},
	{"../../engine/testdata/rules/core-formulas.transcript.json", 216},
	{"../../engine/testdata/rules/core-ordered.transcript.json", 63},
	{"../../engine/testdata/rules/core-pool.transcript.json", poolFloor},
	{"../../engine/testdata/rules/core-recurrence.transcript.json", 101},
	{"../../engine/testdata/rules/core-rollups.transcript.json", 180},
	{"../../engine/testdata/rules/core-dependencies.transcript.json", 266},
	{"../../engine/testdata/rules/core-numbering.transcript.json", 104},
	{"../../engine/testdata/rules/core-lease-numbering.transcript.json", 14},
	{"../../engine/testdata/rules/core-revisions.transcript.json", 112},
	{"../../engine/testdata/rules/core-revisions-fold.transcript.json", 55},
	{"../../engine/testdata/rules/core-comments.transcript.json", 361},
	{"../../engine/testdata/rules/core-comments-beside.transcript.json", 25},
	{"../../engine/testdata/rules/core-derived-provenance.transcript.json", 75},
	// D70 on the core (D103's step 4): Stock and Holds through Supply,
	// each take a supply's lock.
	{"../../engine/testdata/rules/core-holds.transcript.json", 71},
	{"../../engine/testdata/rules/core-holds-timers.transcript.json", 14},
	{"../../engine/testdata/rules/core-commerce.transcript.json", 66},
	// Calendar's time held through a booking's Holds, under the desk's
	// lock, and findAvailability over the desks.
	{"../../engine/testdata/rules/core-bookings.transcript.json", 83},
	{"../../engine/testdata/rules/core-calendar.transcript.json", 47},
	// Payments (D70 on the core): the refund pair, each a call on the
	// other row, and the hand-written cases.
	{"../../engine/testdata/rules/core-refunds.transcript.json", 52},
	{"../../engine/testdata/rules/core-payments.transcript.json", 73},
	// Blueprint (D149): a create whose change set creates each child of
	// the template in the child's table, blocked after its steps.
	{"../../engine/testdata/rules/core-blueprint.transcript.json", 151},
	// Aliased (D147): names unique across rows in a shared table, a
	// removed alias's and a deleted row's rows deleted.
	{"../../engine/testdata/rules/core-aliased.transcript.json", 46},
	// The core's bundles (D103's step 5): Reservation, Barrier, Mailbox
	// and Assignment, each a table whose uses are the parts the loader
	// expands the bundle into.
	{"../../engine/testdata/rules/core-bundles.transcript.json", 90},
	// Timers' write start (#813): armed again at each write, its fire and
	// the fire's change starting it nothing again, a raw write's change
	// starting it from the write's time.
	{"../../engine/testdata/rules/core-timers-write.transcript.json", 35},
	// Workflow's named states (#817): a transition to a named state moves
	// the status to its category and sets the relation in one command.
	{"../../engine/testdata/rules/core-workflow-named.transcript.json", 37},
	// Reactions' set (#818): a rule's update of its row's own fields, of
	// the row its link points at, and of each unfinished row of another
	// type that points at it, to the next row by a field within a scope, in
	// the change command of the row it heard, each update heard in turn
	// from the row's own queue.
	{"../../engine/testdata/rules/core-reactions-set.transcript.json", 124},
	// The declarative vocabulary (D103's step 5): test.Votes, whose
	// declaration states its rules, which the transcript holds whole and
	// the core is handed (Declare) before the replay.
	{"../../engine/testdata/rules/core-declarative.transcript.json", 49},
	// acme.Rating as a declaration with no crate (D103's step 5): the acme
	// example's extension's file, which the transcript holds whole.
	{"../../engine/testdata/rules/acme-rating.transcript.json", 26},
}

// poolFloor is core-pool's floor, the testkit's POOL_FLOOR: the steps of
// its transcript, every one of which each dialect replays.
const poolFloor = 82

type transcript struct {
	File      string   `json:"file"`
	Behaviors []string `json:"behaviors"`
	// Declarations are the declaration files of the declarative behaviors
	// its scenarios compose (D103's step 5), each whole, which the core is
	// handed before the replay; none for a transcript of the core's own.
	Declarations []json.RawMessage `json:"declarations"`
	Scenarios    []scenario        `json:"scenarios"`
}

type scenario struct {
	Name    string           `json:"name"`
	Types   []transcriptType `json:"types"`
	Steps   []transcriptStep `json:"steps"`
	Skipped []struct {
		Step   int    `json:"step"`
		Call   string `json:"call"`
		Reason string `json:"reason"`
	} `json:"skipped"`
}

type transcriptType struct {
	Name   string `json:"name"`
	Fields []struct {
		Name     string `json:"name"`
		Type     string `json:"type"`
		Required bool   `json:"required"`
	} `json:"fields"`
	Versions []rules.TypeSpec `json:"versions"`
}

type transcriptStep struct {
	Kind     string                                `json:"kind"`
	Step     int                                   `json:"step"`
	Call     string                                `json:"call"`
	Database string                                `json:"database"`
	Type     string                                `json:"type"`
	Version  int                                   `json:"version"`
	Key      string                                `json:"key"`
	Spec     *rules.TypeSpec                       `json:"spec"`
	Command  *rules.Command                        `json:"command"`
	Owned    map[string]map[string]json.RawMessage `json:"owned"`
	Expect   struct {
		Refused   json.RawMessage `json:"refused"`
		Result    json.RawMessage `json:"result"`
		Key       *string         `json:"key"`
		Row       json.RawMessage `json:"row"`
		SubRows   json.RawMessage `json:"subRows"`
		Deadlines json.RawMessage `json:"deadlines"`
		// Others are the rows other than the command's own its change set
		// wrote, each read back after the step.
		Others json.RawMessage `json:"others"`
		// Version is the row's version after the step, which a
		// hand-written transcript's commands hold (D104) and a
		// recording's do not: compared, when present, with the version
		// read back.
		Version *int64 `json:"version"`
		// Events are the events the command's change set wrote, in its
		// order (D104); absent when none.
		Events []transcriptEvent `json:"events"`
	} `json:"expect"`
}

// transcriptEvent is an event a command's change set wrote, as a
// transcript's expect writes it (D104): the row's type and key, the use,
// the kind, the command's time and the payload.
type transcriptEvent struct {
	Type    string          `json:"type"`
	Key     string          `json:"key"`
	UseID   string          `json:"useId"`
	Kind    string          `json:"kind"`
	At      int64           `json:"at"`
	Payload json.RawMessage `json:"payload"`
}

// transcriptOther is a row other than a command's own that its change set
// wrote, as a transcript's expect writes it: its type, its key, and the row
// read back after the step, absent when it is gone.
type transcriptOther struct {
	Type string          `json:"type"`
	Key  string          `json:"key"`
	Row  json.RawMessage `json:"row,omitempty"`
}

func readTranscript(t *testing.T, path string) *transcript {
	t.Helper()
	text, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var out transcript
	if err := json.Unmarshal(text, &out); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return &out
}

func TestTranscriptOnSQLite(t *testing.T) {
	for _, file := range transcriptFiles {
		t.Run(filepath.Base(file.path), func(t *testing.T) {
			replayTranscript(t, rulestest.SQLite(t), file)
		})
	}
}

func TestTranscriptOnPostgres(t *testing.T) {
	for _, file := range transcriptFiles {
		t.Run(filepath.Base(file.path), func(t *testing.T) {
			replayTranscript(t, rulestest.Postgres(t), file)
		})
	}
}

// storageKey is a behavior's storage key: its name lowercased, each run of
// other characters one _ (the README's layout rule).
func storageKey(behavior string) string {
	return otherRun.ReplaceAllString(strings.ToLower(behavior), "_")
}

var otherRun = regexp.MustCompile(`[^a-z0-9]+`)

var snakeBoundary = regexp.MustCompile(`([a-z0-9])([A-Z])`)

// snake is a field's name in snake case as the generators write it
// (codegen.ToSnakeCase, the core README's layout rule): a _ before each
// capital that follows a lowercase letter or a digit, each - a _, the whole
// lowercased. enteredAt is entered_at, lastIPAddress last_ipaddress.
func snake(name string) string {
	return strings.ToLower(snakeBoundary.ReplaceAllString(strings.ReplaceAll(name, "-", "_"), "${1}_${2}"))
}

var camelBoundary = regexp.MustCompile(`_([a-z0-9])`)

// camel is a column's name in camel case, the IR field name a type
// anchor's owned column takes here.
func camel(column string) string {
	return camelBoundary.ReplaceAllStringFunc(column, func(m string) string { return strings.ToUpper(m[1:]) })
}

// irType is the IR type of an own field of a JSON type.
func irType(jsonType string) string {
	switch jsonType {
	case "string", "number", "boolean":
		return jsonType
	case "integer":
		return "number"
	}
	return "Generic.JSON"
}

// convertOf is how the layout converts a declared field of a type, as
// behaviorlayout.ConvertOf says: a date-time is epoch milliseconds in the
// core, a wall date-time its canonical text.
func convertOf(typeName string) rules.Convert {
	switch typeName {
	case "Temporal.DateTime":
		return rules.ConvertEpochMillis
	case "Temporal.LocalDateTime":
		return rules.ConvertLocalDateTime
	}
	return rules.ConvertNone
}

// sqlType is the SQL type of a column in the database's dialect: a
// Generic.Int64 an integer column, as sqlgen writes one (a TEXT column, on
// SQLite, would give its number back as text), any type it does not know
// JSON.
func sqlType(db *rulestest.DB, column rules.Column) string {
	types := db.ColumnTypes()
	if column.Convert == rules.ConvertEpochMillis {
		return types.Timestamp
	}
	if column.Convert == rules.ConvertLocalDateTime {
		// A wall date-time is a TIMESTAMP with no zone on Postgres and its
		// text on SQLite, as sqlgen writes one.
		if db.Dialect == rules.DialectPostgres {
			return "TIMESTAMP"
		}
		return types.Text
	}
	switch column.Type {
	case "string", "Crypto.SHA256", "Temporal.TimeZone", "Text.Markdown":
		// The scalars a declaration types a text field by (D201) are text.
		return types.Text
	case "number", "Generic.Probability":
		return types.Number
	case "Generic.Int64":
		return types.Integer
	case "boolean":
		return types.Boolean
	}
	return types.JSON
}

// usesOf is the uses of a type of a table across its versions, each with
// the owned columns the layout rule gives it, its declared operations and
// its declared sub-tables, whether a use's behavior arms deadlines, and
// whether one declares events (D104).
func usesOf(t *testing.T, declarations []rules.Declaration, typ transcriptType, table string) ([]rules.Use, bool, bool) {
	t.Helper()
	var uses []rules.Use
	arms, emits := false, false
	seen := map[string]bool{}
	for _, version := range typ.Versions {
		for _, use := range version.Uses {
			anchor := use.Anchor.Field
			id := anchor
			if id == "" {
				id = use.Behavior
			}
			if seen[id] {
				continue
			}
			seen[id] = true
			var declaration *rules.Declaration
			for i := range declarations {
				if declarations[i].Name == use.Behavior {
					declaration = &declarations[i]
				}
			}
			if declaration == nil {
				t.Fatalf("the core declares no behavior %s", use.Behavior)
			}
			member := anchor
			if member == "" {
				member = camel(storageKey(use.Behavior))
			}
			out := rules.Use{ID: id, Behavior: use.Behavior, Member: member, Anchor: anchor, Fields: []rules.OwnedField{}, Operations: []rules.Operation{}}
			arms = arms || declaration.ArmsDeadlines
			emits = emits || len(declaration.Events) > 0
			for _, declared := range declaration.Tables {
				sub := rules.SubTable{
					Name:   declared.Name,
					Table:  table + "_" + snake(member) + "_" + snake(declared.Name),
					Row:    snake(typ.Name) + "_id",
					Fields: []rules.OwnedField{},
				}
				for _, field := range declared.Fields {
					column := rules.OwnedField{Name: field.Name, Column: rules.Column{Field: field.Name, Column: snake(field.Name), Type: field.Type}}
					column.Convert = convertOf(field.Type)
					if field.Name == declared.Key {
						sub.Key = column
						continue
					}
					sub.Fields = append(sub.Fields, column)
				}
				if sub.Key.Name == "" {
					t.Fatalf("behavior %s's table %s names no key field %s", use.Behavior, declared.Name, declared.Key)
				}
				// A table kept for the table as a whole (D103's step 4):
				// keyed by its declared key alone, with a version of its own.
				if declared.Shared() {
					out.Shared = append(out.Shared, rules.SharedTable{Name: sub.Name, Table: sub.Table, Key: sub.Key, Fields: sub.Fields, Version: "_version"})
					continue
				}
				out.Tables = append(out.Tables, sub)
			}
			for _, field := range declaration.Fields {
				if field.Type == "" {
					continue
				}
				value := anchor != "" && field.Name == declaration.Value
				var column string
				switch {
				case anchor == "":
					column = storageKey(use.Behavior) + "_" + snake(field.Name)
				case value:
					column = snake(anchor)
				default:
					column = snake(anchor) + "_" + snake(field.Name)
				}
				owned := rules.OwnedField{Name: field.Name, Column: rules.Column{Field: camel(column), Column: column, Type: field.Type}, Value: value}
				owned.Convert = convertOf(field.Type)
				out.Fields = append(out.Fields, owned)
			}
			// An operation of the table as a whole is one of the layout's
			// too (D104); one of a namespace is left out, as the
			// generator's layout leaves it out.
			for _, operation := range declaration.Operations {
				switch operation.Scope {
				case "namespace":
					continue
				case "schema":
					out.Operations = append(out.Operations, rules.Operation{Name: operation.Name, Writes: operation.Writes, Table: true})
				default:
					out.Operations = append(out.Operations, rules.Operation{Name: operation.Name, Writes: operation.Writes})
				}
			}
			uses = append(uses, out)
		}
	}
	return uses, arms, emits
}

// mismatch is a step that answered otherwise than the transcript.
type mismatch struct {
	step     int
	call     string
	what     string
	expected string
	actual   string
}

func replayTranscript(t *testing.T, db *rulestest.DB, file transcriptFile) {
	tr := readTranscript(t, file.path)
	// The core runs the declarative behaviors the transcript declares, and
	// its declarations list them for the layout rule.
	if len(tr.Declarations) > 0 {
		if _, err := rules.Declare(tr.Declarations...); err != nil {
			t.Fatal(err)
		}
	}
	declarations, err := rules.Native().Declarations()
	if err != nil {
		t.Fatal(err)
	}
	core := rules.Native()
	ctx := context.Background()
	counts := map[string]int{}
	skipped := 0
	var mismatches []mismatch

	for index, sc := range tr.Scenarios {
		t.Run(sc.Name, func(t *testing.T) {
			skipped += len(sc.Skipped)
			for _, left := range sc.Skipped {
				if strings.TrimSpace(left.Reason) == "" {
					t.Errorf("step %d (%s) is left out with no reason", left.Step, left.Call)
				}
			}
			var databases []string
			for _, step := range sc.Steps {
				known := false
				for _, d := range databases {
					known = known || d == step.Database
				}
				if !known {
					databases = append(databases, step.Database)
				}
			}
			databaseIndex := func(database string) int {
				for i, d := range databases {
					if d == database {
						return i
					}
				}
				return -1
			}
			typeOf := func(name string) *transcriptType {
				for i := range sc.Types {
					if sc.Types[i].Name == name {
						return &sc.Types[i]
					}
				}
				return nil
			}
			// tableOf is the layout of a type's table in one of the
			// scenario's databases, with a version's spec.
			tableOf := func(database, typeName string, spec *rules.TypeSpec) *rules.Table {
				name := fmt.Sprintf("s%d_d%d_%s", index, databaseIndex(database), snake(typeName))
				table := &rules.Table{
					Type:    typeName,
					Table:   name,
					Key:     rules.Column{Field: "id", Column: "id", Type: "string"},
					Version: "_version",
					Own:     []rules.Column{},
					Uses:    []rules.Use{},
					Spec:    rules.TypeSpec{Name: typeName},
				}
				if typ := typeOf(typeName); typ != nil {
					for _, field := range typ.Fields {
						table.Own = append(table.Own, rules.Column{Field: field.Name, Column: field.Name, Type: irType(field.Type)})
					}
					uses, arms, emits := usesOf(t, declarations, *typ, name)
					table.Uses = uses
					if arms {
						table.Deadlines = &rules.Deadlines{Queue: typeName + "Deadline", Table: name + "_deadline_queue", RowKey: "row_key", Use: "use_id", Name: "name", At: "at", Payload: "payload"}
					}
					if emits {
						table.Events = &rules.Events{Queue: typeName + "Event", Table: name + "_event_queue", RowKey: "row_key", Use: "use_id", Kind: "kind", At: "at", Payload: "payload"}
					}
					if len(typ.Versions) > 0 {
						table.Spec = typ.Versions[0]
					}
				}
				if spec != nil {
					table.Spec = *spec
				}
				return table
			}
			var ensure func(table *rules.Table)
			// live is the version of each type live in each database, by its index
			// in the type's versions: a check the core took sets it to the version
			// whose spec it checked, and a command to its own.
			live := map[string]map[string]int{}
			setLive := func(database, typeName string, version int) {
				if live[database] == nil {
					live[database] = map[string]int{}
				}
				live[database][typeName] = version
			}
			// layoutOf is the layout of every type live in a database, each at its
			// live version, its table created.
			layoutOf := func(database string) *rules.Layout {
				layout := &rules.Layout{Types: map[string]*rules.Table{}}
				for typeName, version := range live[database] {
					typ := typeOf(typeName)
					if typ == nil || version >= len(typ.Versions) {
						continue
					}
					table := tableOf(database, typeName, &typ.Versions[version])
					ensure(table)
					layout.Types[typeName] = table
				}
				return layout
			}
			created := map[string]bool{}
			// ensure creates a table the first time a step needs it.
			ensure = func(table *rules.Table) {
				if created[table.Table] {
					return
				}
				created[table.Table] = true
				columns := []string{"id " + db.ColumnTypes().Key}
				for _, column := range table.Own {
					columns = append(columns, fmt.Sprintf(`"%s" %s`, column.Column, sqlType(db, column)))
				}
				for _, use := range table.Uses {
					for _, field := range use.Fields {
						columns = append(columns, fmt.Sprintf(`"%s" %s`, field.Column.Column, sqlType(db, field.Column)))
					}
				}
				columns = append(columns, "_version "+db.ColumnTypes().Version)
				db.Exec(t, fmt.Sprintf(`CREATE TABLE "%s" (%s)`, table.Table, strings.Join(columns, ", ")))
				for _, ddl := range db.BumpVersion(table.Table) {
					db.Exec(t, ddl)
				}
				// Each sub-table a child of the row, keyed within it, deleted
				// with it; and the deadline queue, keyed by the row's key as
				// text.
				for _, use := range table.Uses {
					for _, sub := range use.Tables {
						columns := []string{
							fmt.Sprintf(`"%s" %s NOT NULL REFERENCES "%s" (id) ON DELETE CASCADE`, sub.Row, db.ColumnTypes().Text, table.Table),
							fmt.Sprintf(`"%s" %s NOT NULL`, sub.Key.Column.Column, db.ColumnTypes().Text),
						}
						for _, field := range sub.Fields {
							columns = append(columns, fmt.Sprintf(`"%s" %s`, field.Column.Column, sqlType(db, field.Column)))
						}
						columns = append(columns, fmt.Sprintf(`PRIMARY KEY ("%s", "%s")`, sub.Row, sub.Key.Column.Column))
						db.Exec(t, fmt.Sprintf(`CREATE TABLE "%s" (%s)`, sub.Table, strings.Join(columns, ", ")))
					}
					for _, shared := range use.Shared {
						columns := []string{fmt.Sprintf(`"%s" %s`, shared.Key.Column.Column, db.ColumnTypes().Key)}
						for _, field := range shared.Fields {
							columns = append(columns, fmt.Sprintf(`"%s" %s`, field.Column.Column, sqlType(db, field.Column)))
						}
						columns = append(columns, fmt.Sprintf(`"%s" %s`, shared.Version, db.ColumnTypes().Version))
						db.Exec(t, fmt.Sprintf(`CREATE TABLE "%s" (%s)`, shared.Table, strings.Join(columns, ", ")))
						for _, ddl := range db.BumpVersion(shared.Table) {
							db.Exec(t, ddl)
						}
					}
				}
				if table.Deadlines != nil {
					for _, ddl := range db.DeadlineQueue(table.Deadlines.Table, db.ColumnTypes().Text) {
						db.Exec(t, ddl)
					}
				}
				if table.Events != nil {
					for _, ddl := range db.EventQueue(table.Events.Table, db.ColumnTypes().Text) {
						db.Exec(t, ddl)
					}
				}
			}
			var found []mismatch
			compare := func(step transcriptStep, what string, expected, actual json.RawMessage) {
				if len(expected) == 0 && len(actual) == 0 {
					return
				}
				if len(expected) == 0 || len(actual) == 0 || !sameJSON(expected, actual) {
					found = append(found, mismatch{step: step.Step, call: step.Call, what: what, expected: absentOr(expected), actual: absentOr(actual)})
				}
			}

			for _, step := range sc.Steps {
				counts[step.Kind]++
				switch step.Kind {
				case "check":
					// On the core alone: a publish asks whether the type has
					// rows, which its table in the step's database answers.
					ensure(tableOf(step.Database, step.Spec.Name, nil))
					var reads []rules.Answered
					var refused *rules.Refusal
					settled := false
					for round := 0; round < 16 && !settled; round++ {
						run, err := core.Run(*step.Spec, *step.Command, rules.Answers{Reads: reads})
						if err != nil {
							t.Fatalf("step %d: %v", step.Step, err)
						}
						switch {
						case run.Done != nil:
							refused = run.Done.Refused
							settled = true
						case run.Read != nil:
							for _, request := range run.Read {
								if request.Kind != rules.ReadKindHasRows {
									t.Fatalf("step %d: a check asked for %+v", step.Step, request)
								}
								table := tableOf(step.Database, request.Type, nil)
								ensure(table)
								rows := db.Rows(t, fmt.Sprintf(`SELECT 1 AS one FROM "%s" LIMIT 1`, table.Table))
								reads = append(reads, rules.Answered{Request: request, Answer: rules.Answer{Kind: rules.ReadKindHasRows, HasRows: len(rows) > 0}})
							}
						default:
							t.Fatalf("step %d: a check asked for %s", step.Step, jsonOf(t, run))
						}
					}
					if !settled {
						t.Fatalf("step %d: the check never settled", step.Step)
					}
					compare(step, "refused", step.Expect.Refused, refusalJSON(t, refused))
					if refused == nil {
						if typ := typeOf(step.Spec.Name); typ != nil {
							for i := range typ.Versions {
								if sameJSON(jsonOf(t, typ.Versions[i]), jsonOf(t, *step.Spec)) {
									setLive(step.Database, step.Spec.Name, i)
								}
							}
						}
						// A use a published version drops loses its shared
						// tables' rows, as the migration that drops its
						// tables does (D103's step 4).
						if step.Command.Action.Kind == rules.ActionPublish {
							kept := map[string]bool{}
							for _, use := range step.Spec.Uses {
								id := use.Anchor.Field
								if id == "" {
									id = use.Behavior
								}
								kept[id] = true
							}
							for _, use := range tableOf(step.Database, step.Spec.Name, nil).Uses {
								if kept[use.ID] {
									continue
								}
								for _, shared := range use.Shared {
									db.Exec(t, fmt.Sprintf(`DELETE FROM "%s"`, shared.Table))
								}
							}
						}
					}
				case "raw":
					// Past the adapter, as an operator's repair or the test's
					// own SQL: the escape hatch D103 keeps open.
					table := tableOf(step.Database, step.Type, nil)
					ensure(table)
					var sets []string
					var values []any
					for useID, fields := range step.Owned {
						var use *rules.Use
						for i := range table.Uses {
							if table.Uses[i].ID == useID {
								use = &table.Uses[i]
							}
						}
						if use == nil {
							t.Fatalf("step %d: %s has no use %s", step.Step, step.Type, useID)
						}
						for name, raw := range fields {
							var field *rules.OwnedField
							for i := range use.Fields {
								if use.Fields[i].Name == name {
									field = &use.Fields[i]
								}
							}
							if field == nil {
								t.Fatalf("step %d: %s's use %s has no field %s", step.Step, step.Type, useID, name)
							}
							values = append(values, rawValue(t, db, raw, field.Column))
							sets = append(sets, fmt.Sprintf(`"%s" = %s`, field.Column.Column, db.P(len(values))))
						}
					}
					values = append(values, step.Key)
					changed := db.Exec(t, fmt.Sprintf(`UPDATE "%s" SET %s WHERE id = %s`, table.Table, strings.Join(sets, ", "), db.P(len(values))), values...)
					compare(step, "raw.changes", json.RawMessage("1"), json.RawMessage(strconv.FormatInt(changed, 10)))
				case "command":
					typ := typeOf(step.Type)
					if typ == nil || step.Version >= len(typ.Versions) {
						t.Fatalf("step %d: no version %d of %s", step.Step, step.Version, step.Type)
					}
					setLive(step.Database, step.Type, step.Version)
					layout := layoutOf(step.Database)
					var result *rules.Result
					err := db.InTx(ctx, func(tx *rulestest.Tx) error {
						var err error
						result, err = rules.Execute(ctx, rules.Host{Core: core, Layout: layout, Store: tx.Store()}, step.Type, *step.Command, nil)
						return err
					})
					var refused *rules.Refusal
					if err != nil {
						var ok bool
						if refused, ok = rules.AsRefusal(err); !ok {
							t.Fatalf("step %d: %v", step.Step, err)
						}
					}
					compare(step, "refused", step.Expect.Refused, refusalJSON(t, refused))
					expectedResult := step.Expect.Result
					if len(expectedResult) == 0 {
						expectedResult = json.RawMessage("null")
					}
					actualResult := json.RawMessage("null")
					if refused == nil {
						actualResult = result.Result
					}
					compare(step, "result", expectedResult, actualResult)
					if step.Expect.Key != nil {
						actualKey := json.RawMessage("null")
						if result != nil {
							actualKey = jsonOf(t, result.Key)
						}
						compare(step, "key", jsonOf(t, *step.Expect.Key), actualKey)
					}
					action := step.Command.Action
					rowKey := action.Key
					if action.Kind == rules.ActionCreate {
						rowKey = action.ID
					}
					if rowKey != "" {
						var row *rules.Row
						err := db.InTx(ctx, func(tx *rulestest.Tx) error {
							var err error
							row, err = rules.ReadRow(ctx, rules.Host{Core: core, Layout: layout, Store: tx.Store()}, step.Type, rowKey)
							return err
						})
						if err != nil {
							t.Fatalf("step %d: read %s %s back: %v", step.Step, step.Type, rowKey, err)
						}
						var actualRow json.RawMessage
						if row != nil {
							actualRow = jsonOf(t, map[string]any{"own": row.Own, "owned": row.Owned})
						}
						compare(step, "row", step.Expect.Row, actualRow)
						if step.Expect.Version != nil {
							actualVersion := json.RawMessage("null")
							if row != nil {
								actualVersion = jsonOf(t, row.Version)
							}
							compare(step, "version", jsonOf(t, *step.Expect.Version), actualVersion)
						}
						subRows, deadlines := subStateOf(t, db, layout, step.Type, rowKey)
						compare(step, "subRows", step.Expect.SubRows, subRows)
						compare(step, "deadlines", step.Expect.Deadlines, deadlines)
					}
					var others json.RawMessage
					if result != nil {
						others = othersOf(t, db, layout, result.Changes, step.Type, rowKey)
					}
					compare(step, "others", step.Expect.Others, others)
					for _, each := range eventsOf(t, db, layout, step.Expect.Events) {
						compare(step, "events of "+each.typeName, each.expected, each.actual)
					}
				default:
					t.Fatalf("step %d: a step of kind %q", step.Step, step.Kind)
				}
			}
			for _, m := range found {
				t.Errorf("step %d (%s): %s\n  expected %s\n  actual   %s", m.step, m.call, m.what, m.expected, m.actual)
			}
			mismatches = append(mismatches, found...)
		})
	}

	replayed := counts["command"] + counts["check"] + counts["raw"]
	t.Logf("%s on %s: %d scenarios, %d steps replayed (%d commands, %d checks, %d raw writes), %d left out by the transcript with its reasons",
		tr.File, db.Name, len(tr.Scenarios), replayed, counts["command"], counts["check"], counts["raw"], skipped)
	if replayed < file.floor {
		t.Errorf("replayed %d steps, below the floor of %d", replayed, file.floor)
	}
	if len(mismatches) > 0 {
		t.Errorf("%d mismatches", len(mismatches))
	}
}

// subStateOf is a row's sub-table rows, by use id and then table, each
// table's rows in key order, and its armed deadlines, as a transcript's
// expect writes them: nil for none.
func subStateOf(t *testing.T, db *rulestest.DB, layout *rules.Layout, typeName, key string) (json.RawMessage, json.RawMessage) {
	t.Helper()
	tables := map[string]map[string][]rules.SubRow{}
	var deadlines []rules.ArmedDeadline
	err := db.InTx(context.Background(), func(tx *rulestest.Tx) error {
		host := rules.Host{Layout: layout, Store: tx.Store()}
		for _, use := range layout.Types[typeName].Uses {
			for _, sub := range use.Tables {
				rows, err := rules.ReadSubRows(context.Background(), host, typeName, key, use.ID, sub.Name)
				if err != nil {
					return err
				}
				if len(rows) == 0 {
					continue
				}
				if tables[use.ID] == nil {
					tables[use.ID] = map[string][]rules.SubRow{}
				}
				tables[use.ID][sub.Name] = rows
			}
		}
		var err error
		deadlines, err = rules.ReadDeadlines(context.Background(), host, typeName, key)
		return err
	})
	if err != nil {
		t.Fatalf("read %s %s's sub-table rows and deadlines back: %v", typeName, key, err)
	}
	var subRows, armed json.RawMessage
	if len(tables) > 0 {
		subRows = jsonOf(t, tables)
	}
	if len(deadlines) > 0 {
		armed = jsonOf(t, deadlines)
	}
	return subRows, armed
}

// othersOf is the rows other than the command's own (typeName's row of key)
// a change set wrote, each once in the change set's order, read back after
// the step as a transcript's expect writes them: nil for none.
func othersOf(t *testing.T, db *rulestest.DB, layout *rules.Layout, changes rules.ChangeSet, typeName, key string) json.RawMessage {
	t.Helper()
	var others []transcriptOther
	seen := map[[2]string]bool{{typeName, key}: true}
	for _, write := range changes.Rows {
		if write.Key == nil || seen[[2]string{write.Type, *write.Key}] {
			continue
		}
		seen[[2]string{write.Type, *write.Key}] = true
		var row *rules.Row
		err := db.InTx(context.Background(), func(tx *rulestest.Tx) error {
			var err error
			row, err = rules.ReadRow(context.Background(), rules.Host{Layout: layout, Store: tx.Store()}, write.Type, *write.Key)
			return err
		})
		if err != nil {
			t.Fatalf("read %s %s back: %v", write.Type, *write.Key, err)
		}
		other := transcriptOther{Type: write.Type, Key: *write.Key}
		if row != nil {
			other.Row = jsonOf(t, map[string]any{"own": row.Own, "owned": row.Owned})
		}
		others = append(others, other)
	}
	if len(others) == 0 {
		return nil
	}
	return jsonOf(t, others)
}

// typeEvents are one type's events a step's expect holds and those its
// event queue held after the step, each as JSON, nil for none.
type typeEvents struct {
	typeName         string
	expected, actual json.RawMessage
}

// eventsOf reads, after a command, the event queue of each type of the
// layout that keeps one (D104), in the order written, deletes the messages
// read, and pairs each type's events with those expected of it, in the
// expect's order, by type in code point order: a queue holding an event
// the expect lacks, or lacking one it holds, is a mismatch.
func eventsOf(t *testing.T, db *rulestest.DB, layout *rules.Layout, expected []transcriptEvent) []typeEvents {
	t.Helper()
	byType := map[string][]transcriptEvent{}
	for _, event := range expected {
		byType[event.Type] = append(byType[event.Type], event)
	}
	read := map[string][]transcriptEvent{}
	ctx := context.Background()
	for typeName, table := range layout.Types {
		if table.Events == nil {
			continue
		}
		err := db.InTx(ctx, func(tx *rulestest.Tx) error {
			queued, err := rules.ReadQueuedEvents(ctx, rules.Host{Layout: layout, Store: tx.Store()}, typeName)
			if err != nil {
				return err
			}
			for _, event := range queued {
				read[typeName] = append(read[typeName], transcriptEvent{Type: typeName, Key: event.Key, UseID: event.UseID, Kind: event.Kind, At: event.At, Payload: event.Payload})
			}
			_, err = tx.Exec(ctx, fmt.Sprintf(`DELETE FROM "%s"`, table.Events.Table))
			return err
		})
		if err != nil {
			t.Fatalf("read %s's event queue back: %v", typeName, err)
		}
	}
	names := map[string]bool{}
	for name := range byType {
		names[name] = true
	}
	for name := range read {
		names[name] = true
	}
	sorted := make([]string, 0, len(names))
	for name := range names {
		sorted = append(sorted, name)
	}
	sort.Strings(sorted)
	var out []typeEvents
	for _, name := range sorted {
		each := typeEvents{typeName: name}
		if len(byType[name]) > 0 {
			each.expected = jsonOf(t, byType[name])
		}
		if len(read[name]) > 0 {
			each.actual = jsonOf(t, read[name])
		}
		out = append(out, each)
	}
	return out
}

// rawValue is a raw step's value as the dialect binds its column.
func rawValue(t *testing.T, db *rulestest.DB, raw json.RawMessage, column rules.Column) any {
	t.Helper()
	if string(raw) == "null" {
		return nil
	}
	if column.Convert == rules.ConvertEpochMillis {
		millis, err := strconv.ParseInt(string(raw), 10, 64)
		if err != nil {
			t.Fatalf("%s: %s is no epoch milliseconds", column.Field, raw)
		}
		return db.Timestamp(time.UnixMilli(millis))
	}
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		t.Fatal(err)
	}
	switch value.(type) {
	case map[string]any, []any:
		return string(raw)
	}
	return value
}

// refusalJSON is a refusal's JSON, nil for none.
func refusalJSON(t *testing.T, refusal *rules.Refusal) json.RawMessage {
	t.Helper()
	if refusal == nil {
		return nil
	}
	return jsonOf(t, refusal)
}

func jsonOf(t *testing.T, value any) json.RawMessage {
	t.Helper()
	out, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func absentOr(raw json.RawMessage) string {
	if len(raw) == 0 {
		return "absent"
	}
	return string(raw)
}
