package ruleshandler

// The recorded scenarios are the specification (D103), and development
// mode is a layout the core's host reads (D117): every transcript
// rules-dev's replay names (runtime/engine/rust/rules-dev/tests/
// transcript.rs's TRANSCRIPTS, with each one's floor, read from that file
// so the lists are one), replayed through the handler's bridge over this
// host's development layout on SQLite, as that replay and the TypeScript
// library's test/transcript.test.ts run it: each scenario's database a
// store of its own; each command over every type of it, the command's at
// the version live at it and each other at the version the scenario last
// made live, its refusal or its result compared whole, and the row it
// names read back after it and compared, with its version when the
// transcript holds one, its sub-table rows, its armed deadlines, the other
// rows its change set wrote, and the events it wrote. A check runs on the
// core alone, its type's rows read from the store, and a publish's drops
// the shared tables' rows of each use it no longer lists; a raw step writes
// owned fields past the bridge, moving the row's version as a table's
// trigger does.

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
)

type transcriptUse struct {
	Behavior string          `json:"behavior"`
	Anchor   json.RawMessage `json:"anchor"`
}

// useID is a use's id: its behavior's name when it anchors on the type,
// its field's otherwise.
func (u transcriptUse) useID() string {
	var field struct {
		Field string `json:"field"`
	}
	if json.Unmarshal(u.Anchor, &field) == nil && field.Field != "" {
		return field.Field
	}
	return u.Behavior
}

type transcriptSpec struct {
	Name string          `json:"name"`
	Uses []transcriptUse `json:"uses"`
}

type transcriptExpect struct {
	Refused   json.RawMessage   `json:"refused"`
	Result    json.RawMessage   `json:"result"`
	Key       *string           `json:"key"`
	Row       json.RawMessage   `json:"row"`
	Version   *int64            `json:"version"`
	SubRows   json.RawMessage   `json:"subRows"`
	Deadlines json.RawMessage   `json:"deadlines"`
	Others    json.RawMessage   `json:"others"`
	Events    []json.RawMessage `json:"events"`
}

type transcriptStep struct {
	Kind     string           `json:"kind"`
	Step     int              `json:"step"`
	Call     string           `json:"call"`
	Database string           `json:"database"`
	Type     string           `json:"type"`
	Version  int              `json:"version"`
	Command  json.RawMessage  `json:"command"`
	Spec     json.RawMessage  `json:"spec"`
	Key      string           `json:"key"`
	Owned    json.RawMessage  `json:"owned"`
	Expect   transcriptExpect `json:"expect"`
}

type transcriptType struct {
	Name     string            `json:"name"`
	Versions []json.RawMessage `json:"versions"`
}

type scenario struct {
	Name  string           `json:"name"`
	Types []transcriptType `json:"types"`
	Steps []transcriptStep `json:"steps"`
}

type transcript struct {
	Declarations []json.RawMessage `json:"declarations"`
	Scenarios    []scenario        `json:"scenarios"`
}

type listed struct {
	name  string
	floor int
}

// transcripts is rules-dev's TRANSCRIPTS: each transcript's name and floor.
func transcripts(t *testing.T) []listed {
	t.Helper()
	source, err := os.ReadFile(filepath.Join(checkout, "runtime/engine/rust/rules-dev/tests/transcript.rs"))
	if err != nil {
		t.Fatal(err)
	}
	list := regexp.MustCompile(`(?s)const TRANSCRIPTS: \[\(&str, usize\); \d+\] = \[(.*?)\];`).FindSubmatch(source)
	if list == nil {
		t.Fatal("rules-dev/tests/transcript.rs has no TRANSCRIPTS")
	}
	var out []listed
	for _, match := range regexp.MustCompile(`\("([a-z0-9-]+)",\s*(\d+)\)`).FindAllSubmatch(list[1], -1) {
		floor, _ := strconv.Atoi(string(match[2]))
		out = append(out, listed{string(match[1]), floor})
	}
	return out
}

func readTranscript(t *testing.T, name string) transcript {
	t.Helper()
	text, err := os.ReadFile(filepath.Join(checkout, "runtime/engine/testdata/rules", name+".transcript.json"))
	if err != nil {
		t.Fatal(err)
	}
	var recorded transcript
	if err := json.Unmarshal(text, &recorded); err != nil {
		t.Fatalf("%s: %v", name, err)
	}
	return recorded
}

// declared runs once: the handler runs the declarative behaviors the
// transcripts declare (D103's step 5), and its layout lists them, before
// any store of a replay is made.
var declared sync.Once

func declareTranscripts(t *testing.T) map[string]LayoutBehavior {
	t.Helper()
	declared.Do(func() {
		var files []json.RawMessage
		for _, entry := range transcripts(t) {
			files = append(files, readTranscript(t, entry.name).Declarations...)
		}
		if _, err := Declare(files, nil); err != nil {
			t.Fatal(err)
		}
	})
	layout, err := LayoutOf("")
	if err != nil {
		t.Fatal(err)
	}
	behaviors := map[string]LayoutBehavior{}
	for _, behavior := range layout.Behaviors {
		behaviors[behavior.Name] = behavior
	}
	return behaviors
}

type counts struct {
	commands, checks, raws int
}

type replay struct {
	t          *testing.T
	ctx        context.Context
	scenario   scenario
	behaviors  map[string]LayoutBehavior
	open       func() *SqliteStore
	stores     map[string]*SqliteStore
	live       map[string]int
	events     map[string]int64
	mismatches []string
}

func (r *replay) store(database string) *SqliteStore {
	store, ok := r.stores[database]
	if !ok {
		store = r.open()
		r.stores[database] = store
	}
	return store
}

// compare holds actual to expected, each JSON text (none is null).
func (r *replay) compare(step transcriptStep, what string, expected, actual []byte) {
	if len(expected) == 0 {
		expected = []byte("null")
	}
	if len(actual) == 0 {
		actual = []byte("null")
	}
	if !sameJSON(r.t, expected, actual) {
		r.mismatches = append(r.mismatches, fmt.Sprintf("step %d (%s) %s:\n    expected %s\n    actual   %s", step.Step, step.Call, what, expected, actual))
	}
}

func (r *replay) fail(step transcriptStep, format string, args ...any) {
	r.mismatches = append(r.mismatches, fmt.Sprintf("step %d (%s): ", step.Step, step.Call)+fmt.Sprintf(format, args...))
}

func (r *replay) versions(name string) []json.RawMessage {
	for _, known := range r.scenario.Types {
		if known.Name == name {
			return known.Versions
		}
	}
	return nil
}

// specs is every type of the scenario at the version it last made live,
// the command's own at own, in the scenario's order.
func (r *replay) specs(name string, own json.RawMessage) string {
	var entries []member
	for _, known := range r.scenario.Types {
		at := r.live[known.Name]
		if at < len(known.Versions) {
			entries = append(entries, member{known.Name, known.Versions[at]})
		}
	}
	set := false
	for n := range entries {
		if entries[n].name == name {
			entries[n].value = own
			set = true
		}
	}
	if !set {
		entries = append(entries, member{name, own})
	}
	return object(entries)
}

func (r *replay) run(c *counts) {
	for _, step := range r.scenario.Steps {
		switch step.Kind {
		case "check":
			c.checks++
			r.check(step)
		case "raw":
			c.raws++
			r.raw(step)
		default:
			c.commands++
			r.command(step)
		}
	}
}

func (r *replay) readRow(store *SqliteStore, typeName, id string) *struct {
	ID      string          `json:"id"`
	Version int64           `json:"version"`
	Data    json.RawMessage `json:"data"`
	Owned   json.RawMessage `json:"owned"`
} {
	answer, err := store.Read(r.ctx, StoreRead{Kind: "row", Type: typeName, ID: id})
	if err != nil {
		r.t.Fatal(err)
	}
	var read struct {
		Row *struct {
			ID      string          `json:"id"`
			Version int64           `json:"version"`
			Data    json.RawMessage `json:"data"`
			Owned   json.RawMessage `json:"owned"`
		} `json:"row"`
	}
	if err := json.Unmarshal(answer, &read); err != nil {
		r.t.Fatal(err)
	}
	return read.Row
}

func (r *replay) check(step transcriptStep) {
	var spec transcriptSpec
	if err := json.Unmarshal(step.Spec, &spec); err != nil {
		r.t.Fatal(err)
	}
	if len(step.Expect.Refused) == 0 || isNull(step.Expect.Refused) {
		for n, version := range r.versions(spec.Name) {
			if sameJSON(r.t, version, step.Spec) {
				r.live[spec.Name] = n
				break
			}
		}
	}
	store := r.store(step.Database)
	var reads []string
	refused := json.RawMessage("null")
	for round := 0; round < 16; round++ {
		out, err := Call(OpCore, []byte(`{"spec":`+string(step.Spec)+`,"command":`+string(step.Command)+`,"answers":{"reads":[`+strings.Join(reads, ",")+`]}}`))
		if err != nil {
			r.t.Fatalf("step %d: %v", step.Step, err)
		}
		var ran struct {
			Done *struct {
				Refused json.RawMessage `json:"refused"`
			} `json:"done"`
			Read []struct {
				Kind string `json:"kind"`
				Type string `json:"type"`
			} `json:"read"`
		}
		if err := json.Unmarshal(out, &ran); err != nil {
			r.t.Fatal(err)
		}
		if ran.Done != nil {
			if len(ran.Done.Refused) > 0 {
				refused = ran.Done.Refused
			}
			break
		}
		if ran.Read == nil {
			r.t.Fatalf("step %d: a check asked for %s", step.Step, out)
		}
		for _, request := range ran.Read {
			if request.Kind != "hasRows" {
				r.t.Fatalf("step %d: a check asked for %s", step.Step, out)
			}
			answer, err := store.Read(r.ctx, StoreRead{Kind: "rows", Type: request.Type})
			if err != nil {
				r.t.Fatal(err)
			}
			var rows struct {
				Rows []json.RawMessage `json:"rows"`
			}
			if err := json.Unmarshal(answer, &rows); err != nil {
				r.t.Fatal(err)
			}
			reads = append(reads, fmt.Sprintf(`{"request":%s,"answer":{"hasRows":%t}}`, text(r.t, request), len(rows.Rows) > 0))
		}
	}
	var action struct {
		Action struct {
			Kind string `json:"kind"`
		} `json:"action"`
	}
	_ = json.Unmarshal(step.Command, &action)
	if isNull(refused) && action.Action.Kind == "publish" {
		r.dropSharedOfRemovedUses(step.Database, spec)
	}
	r.compare(step, "refused", step.Expect.Refused, refused)
}

// dropSharedOfRemovedUses drops the shared tables' rows of each use of a
// type that a published version no longer lists, as development mode's
// publish does.
func (r *replay) dropSharedOfRemovedUses(database string, spec transcriptSpec) {
	var writes []StoreWrite
	for _, version := range r.versions(spec.Name) {
		var held transcriptSpec
		if err := json.Unmarshal(version, &held); err != nil {
			r.t.Fatal(err)
		}
		for _, entry := range held.Uses {
			kept := slices.ContainsFunc(spec.Uses, func(used transcriptUse) bool {
				return used.useID() == entry.useID() && used.Behavior == entry.Behavior
			})
			shares := slices.ContainsFunc(r.behaviors[entry.Behavior].Tables, func(table LayoutTable) bool { return table.Shared })
			write := StoreWrite{Write: "dropUse", Type: spec.Name, Behavior: entry.Behavior, UseID: entry.useID()}
			if !kept && shares && !slices.ContainsFunc(writes, func(known StoreWrite) bool {
				return known.Type == write.Type && known.Behavior == write.Behavior && known.UseID == write.UseID
			}) {
				writes = append(writes, write)
			}
		}
	}
	if len(writes) == 0 {
		return
	}
	store := r.store(database)
	if err := store.Begin(r.ctx); err != nil {
		r.t.Fatal(err)
	}
	applied, err := store.Apply(r.ctx, Unit{Writes: writes})
	if err != nil {
		r.t.Fatal(err)
	}
	if err := store.Commit(r.ctx); err != nil {
		r.t.Fatal(err)
	}
	if !applied {
		r.t.Fatal("a drop of a removed use's shared rows moved")
	}
}

// setOwned is owned fields with others set on them, a null clearing one,
// and a use left with none dropped, in the uses' order: the bridge's
// set_owned.
func setOwned(t *testing.T, held, owned json.RawMessage) string {
	t.Helper()
	uses, err := members(held)
	if err != nil {
		t.Fatal(err)
	}
	sets, err := members(owned)
	if err != nil {
		t.Fatal(err)
	}
	for _, set := range sets {
		fields, err := members(set.value)
		if err != nil {
			t.Fatal(err)
		}
		at := slices.IndexFunc(uses, func(use member) bool { return use.name == set.name })
		var slot []member
		if at >= 0 {
			if slot, err = members(uses[at].value); err != nil {
				t.Fatal(err)
			}
		}
		value := json.RawMessage(object(merged(slot, fields)))
		if at >= 0 {
			uses[at].value = value
		} else {
			uses = append(uses, member{set.name, value})
		}
	}
	uses = slices.DeleteFunc(uses, func(use member) bool { return string(use.value) == "{}" })
	sort.SliceStable(uses, func(i, j int) bool { return uses[i].name < uses[j].name })
	return object(uses)
}

func (r *replay) raw(step transcriptStep) {
	store := r.store(step.Database)
	row := r.readRow(store, step.Type, step.Key)
	if row == nil {
		r.fail(step, "no row %s %s to write", step.Type, step.Key)
		return
	}
	expected := row.Version
	unit := Unit{Writes: []StoreWrite{{
		Write: "update", Type: step.Type, ID: step.Key, Expected: &expected,
		Data: row.Data, Owned: json.RawMessage(setOwned(r.t, row.Owned, step.Owned)),
	}}}
	if err := store.Begin(r.ctx); err != nil {
		r.t.Fatal(err)
	}
	applied, err := store.Apply(r.ctx, unit)
	if err != nil {
		r.t.Fatal(err)
	}
	if err := store.Commit(r.ctx); err != nil {
		r.t.Fatal(err)
	}
	r.compare(step, "raw.applied", []byte("true"), []byte(strconv.FormatBool(applied)))
}

// changes is what a command changed: its result and the rows it wrote.
type changes struct {
	Result json.RawMessage `json:"result"`
	Rows   []struct {
		Type string  `json:"type"`
		Key  *string `json:"key"`
	} `json:"rows"`
}

// execute runs a command through the bridge in a transaction of its own,
// again from fresh state when a fence did not hold: its refusal, or what it
// changed.
func (r *replay) execute(specs string, spec, command json.RawMessage, store *SqliteStore) (json.RawMessage, *changes) {
	head := `{"specs":` + specs + `,"spec":` + string(spec) + `,"command":` + string(command)
	for attempt := 0; attempt < 8; attempt++ {
		if err := store.Begin(r.ctx); err != nil {
			r.t.Fatal(err)
		}
		var answers []string
		for {
			out, err := Call(OpBridge, []byte(head+`,"answers":{"reads":[`+strings.Join(answers, ",")+`]}}`))
			if err != nil {
				r.t.Fatal(err)
			}
			var ran struct {
				Read    []json.RawMessage `json:"read"`
				Refused json.RawMessage   `json:"refused"`
				Changed *struct {
					Changes changes      `json:"changes"`
					Writes  []StoreWrite `json:"writes"`
				} `json:"changed"`
			}
			if err := json.Unmarshal(out, &ran); err != nil {
				r.t.Fatal(err)
			}
			if ran.Read != nil {
				for _, raw := range ran.Read {
					var read StoreRead
					if err := json.Unmarshal(raw, &read); err != nil {
						r.t.Fatal(err)
					}
					answer, err := store.Read(r.ctx, read)
					if err != nil {
						r.t.Fatal(err)
					}
					answers = append(answers, "["+string(raw)+","+string(answer)+"]")
				}
				continue
			}
			if len(ran.Refused) > 0 {
				if err := store.Rollback(r.ctx); err != nil {
					r.t.Fatal(err)
				}
				return ran.Refused, nil
			}
			applied, err := store.Apply(r.ctx, Unit{Writes: ran.Changed.Writes})
			if err != nil {
				r.t.Fatal(err)
			}
			if applied {
				if err := store.Commit(r.ctx); err != nil {
					r.t.Fatal(err)
				}
				return nil, &ran.Changed.Changes
			}
			if err := store.Rollback(r.ctx); err != nil {
				r.t.Fatal(err)
			}
			break
		}
	}
	return json.RawMessage(`{"code":"internal","status":500,"class":"Error","message":"the command kept moving"}`), nil
}

func (r *replay) command(step transcriptStep) {
	versions := r.versions(step.Type)
	if step.Version >= len(versions) {
		r.fail(step, "no version %d of %s", step.Version, step.Type)
		return
	}
	spec := versions[step.Version]
	r.live[step.Type] = step.Version
	store := r.store(step.Database)
	refused, changed := r.execute(r.specs(step.Type, spec), spec, step.Command, store)
	var result json.RawMessage
	if changed != nil {
		result = changed.Result
	}
	r.compare(step, "refused", step.Expect.Refused, refused)
	r.compare(step, "result", step.Expect.Result, result)
	var command struct {
		Action struct {
			Kind string  `json:"kind"`
			ID   *string `json:"id"`
			Key  *string `json:"key"`
		} `json:"action"`
	}
	if err := json.Unmarshal(step.Command, &command); err != nil {
		r.t.Fatal(err)
	}
	rowKey := command.Action.Key
	if command.Action.Kind == "create" {
		rowKey = command.Action.ID
	}
	if step.Expect.Key != nil {
		r.compare(step, "key", []byte(text(r.t, *step.Expect.Key)), []byte(text(r.t, rowKey)))
	}
	if rowKey != nil && *rowKey != "" {
		r.compareRow(step, store, *rowKey)
	}
	var others []map[string]any
	if changed != nil {
		seen := map[[2]string]bool{}
		for _, write := range changed.Rows {
			if write.Key == nil {
				continue
			}
			key := [2]string{write.Type, *write.Key}
			mine := write.Type == step.Type && rowKey != nil && *rowKey == *write.Key
			if mine || seen[key] {
				continue
			}
			seen[key] = true
			entry := map[string]any{"type": write.Type, "key": *write.Key}
			if row := r.readRow(store, write.Type, *write.Key); row != nil {
				entry["row"] = map[string]json.RawMessage{"own": row.Data, "owned": row.Owned}
			}
			others = append(others, entry)
		}
	}
	var actualOthers []byte
	if len(others) > 0 {
		actualOthers = []byte(text(r.t, others))
	}
	r.compare(step, "others", step.Expect.Others, actualOthers)
	events, err := store.Events(r.ctx, r.events[step.Database])
	if err != nil {
		r.t.Fatal(err)
	}
	if len(events) > 0 {
		r.events[step.Database] = events[len(events)-1].Seq
	}
	written := make([]map[string]any, len(events))
	for n, event := range events {
		written[n] = map[string]any{"type": event.Type, "key": event.ID, "useId": event.UseID, "kind": event.Kind, "at": event.At, "payload": event.Payload}
	}
	expected := step.Expect.Events
	if expected == nil {
		expected = []json.RawMessage{}
	}
	r.compare(step, "events", []byte(text(r.t, expected)), []byte(text(r.t, written)))
}

func (r *replay) compareRow(step transcriptStep, store *SqliteStore, rowKey string) {
	row := r.readRow(store, step.Type, rowKey)
	var actual []byte
	if row != nil {
		actual = []byte(text(r.t, map[string]json.RawMessage{"own": row.Data, "owned": row.Owned}))
	}
	r.compare(step, "row", step.Expect.Row, actual)
	if step.Expect.Version != nil {
		var version []byte
		if row != nil {
			version = []byte(strconv.FormatInt(row.Version, 10))
		}
		r.compare(step, "version", []byte(strconv.FormatInt(*step.Expect.Version, 10)), version)
	}
	// The sub-table rows of each use of any of the type's versions.
	type use struct{ id, behavior string }
	var uses []use
	for _, version := range r.versions(step.Type) {
		var spec transcriptSpec
		if err := json.Unmarshal(version, &spec); err != nil {
			r.t.Fatal(err)
		}
		for _, entry := range spec.Uses {
			found := use{entry.useID(), entry.Behavior}
			if !slices.Contains(uses, found) {
				uses = append(uses, found)
			}
		}
	}
	subRows := map[string]map[string][]json.RawMessage{}
	for _, entry := range uses {
		declared, ok := r.behaviors[entry.behavior]
		if !ok {
			continue
		}
		tables := map[string][]json.RawMessage{}
		// A shared table is the type's as a whole, no row's.
		for _, table := range declared.Tables {
			if table.Shared {
				continue
			}
			rows, err := store.SubRows(r.ctx, step.Type, rowKey, entry.id, table.Name)
			if err != nil {
				r.t.Fatal(err)
			}
			if len(rows) > 0 {
				tables[table.Name] = rows
			}
		}
		if len(tables) > 0 {
			subRows[entry.id] = tables
		}
	}
	var actualSubRows []byte
	if len(subRows) > 0 {
		actualSubRows = []byte(text(r.t, subRows))
	}
	r.compare(step, "subRows", step.Expect.SubRows, actualSubRows)
	armed, err := store.Armed(r.ctx, step.Type, rowKey)
	if err != nil {
		r.t.Fatal(err)
	}
	var actualArmed []byte
	if len(armed) > 0 {
		actualArmed = []byte(text(r.t, armed))
	}
	r.compare(step, "deadlines", step.Expect.Deadlines, actualArmed)
}

// replayAll replays every scenario of every transcript named (all of them
// for none) over stores make makes, failing on any mismatch or on fewer
// steps than a floor.
func replayAll(t *testing.T, over string, names []string, open func(t *testing.T) *SqliteStore) {
	behaviors := declareTranscripts(t)
	all := transcripts(t)
	if len(all) < 27 {
		t.Fatalf("rules-dev names %d transcripts, fewer than 27", len(all))
	}
	for _, entry := range all {
		if len(names) > 0 && !slices.Contains(names, entry.name) {
			continue
		}
		t.Run(entry.name, func(t *testing.T) {
			recorded := readTranscript(t, entry.name)
			var c counts
			var failed []string
			steps := 0
			for _, s := range recorded.Scenarios {
				steps += len(s.Steps)
				r := &replay{
					t: t, ctx: context.Background(), scenario: s, behaviors: behaviors,
					open:   func() *SqliteStore { return open(t) },
					stores: map[string]*SqliteStore{}, live: map[string]int{}, events: map[string]int64{},
				}
				r.run(&c)
				if len(r.mismatches) > 0 {
					failed = append(failed, s.Name+":\n  "+strings.Join(r.mismatches, "\n  "))
				}
			}
			replayed := c.commands + c.checks + c.raws
			t.Logf("%s over %s: %d scenarios, %d steps (%d commands, %d checks, %d raw writes)", entry.name, over, len(recorded.Scenarios), replayed, c.commands, c.checks, c.raws)
			if len(failed) > 0 {
				t.Fatalf("mismatches:\n%s", strings.Join(failed, "\n"))
			}
			if replayed < entry.floor {
				t.Fatalf("replayed %d steps, fewer than the floor %d", replayed, entry.floor)
			}
			if replayed != steps {
				t.Fatalf("replayed %d steps of %d", replayed, steps)
			}
		})
	}
}

func TestTranscriptsReplayOverSqliteInMemory(t *testing.T) {
	replayAll(t, "SQLite in memory", nil, func(t *testing.T) *SqliteStore { return openStore(t, ":memory:") })
}

func TestTranscriptsReplayOverASqliteFile(t *testing.T) {
	dir := t.TempDir()
	n := 0
	replayAll(t, "a SQLite file", []string{"core-workflow", "core-timers", "core-approvals", "core-schedules", "core-service-clock", "core-fulfillment", "core-pool"}, func(t *testing.T) *SqliteStore {
		n++
		return openStore(t, filepath.Join(dir, fmt.Sprintf("s%d.db", n)))
	})
}
