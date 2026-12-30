package rules_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	rules "github.com/parable-work/superschematic/runtime/rules/go"
	"github.com/parable-work/superschematic/runtime/rules/go/internal/rulestest"
)

// What a host with a formula evaluator does for Formulas (#1314), through
// the adapter's public functions on a real database of each dialect: the
// cases of the Rust adapter's tests/formulas.rs and of the HTTP runtime's
// rules-formulas.test.ts. Line's subtotal, total and halved give their
// sources, total after subtotal and halved overridable, and its discount
// names its function. The evaluator here is the test's own, which knows the
// sources by their text: the sandbox is runtime/formulas/go's to test.

const (
	formulasGoSubtotal = "({ quantity, unitPrice }) => quantity * unitPrice"
	formulasGoTotal    = "({ subtotal, taxRate }) => subtotal * (1 + (taxRate ?? 0))"
	formulasGoHalved   = "({ quantity }) => quantity / 2, up to 100"
)

// formulasGoFailure is a source's failure, as an evaluator of another module
// gives one.
type formulasGoFailure struct{ class, message string }

func (f formulasGoFailure) Error() string                    { return f.class + ": " + f.message }
func (f formulasGoFailure) FormulaFailure() (string, string) { return f.class, f.message }

// formulasGoRuns computes the sources above natively and counts its calls.
// lost fails each as a host does.
type formulasGoRuns struct {
	calls int
	lost  bool
}

func (r *formulasGoRuns) Evaluate(source string, inputs json.RawMessage) (json.RawMessage, error) {
	r.calls++
	if r.lost {
		return nil, errors.New("no engine")
	}
	var given struct {
		Quantity, UnitPrice, Subtotal, TaxRate float64
	}
	if err := json.Unmarshal(inputs, &given); err != nil {
		return nil, err
	}
	value := 0.0
	switch source {
	case formulasGoSubtotal:
		value = given.Quantity * given.UnitPrice
	case formulasGoTotal:
		value = given.Subtotal * (1 + given.TaxRate)
	case formulasGoHalved:
		if given.Quantity > 100 {
			// Wrapped, as a runner of a project's own may give it.
			return nil, fmt.Errorf("a line: %w", formulasGoFailure{"threw", "too many"})
		}
		value = given.Quantity / 2
	default:
		return nil, fmt.Errorf("an unknown source: %s", source)
	}
	return json.Marshal(value)
}

func formulasGoLayout(t *testing.T) *rules.Layout {
	t.Helper()
	column := func(field, name, kind string) string {
		return fmt.Sprintf(`{"field":%q,"column":%q,"type":%q}`, field, name, kind)
	}
	owned := func(name, field, column, kind string) string {
		return fmt.Sprintf(`{"name":%q,"field":%q,"column":%q,"type":%q}`, name, field, column, kind)
	}
	var fields []string
	for _, name := range []string{"quantity", "unitPrice", "taxRate", "subtotal", "total", "halved", "discount"} {
		fields = append(fields, fmt.Sprintf(`{"name":%q,"type":"number"}`, name))
	}
	source := func(text string) string {
		encoded, err := json.Marshal(text)
		if err != nil {
			t.Fatal(err)
		}
		return string(encoded)
	}
	config := `{"permission":"lines.compute","fields":{
		"total":{"from":["subtotal","taxRate"],"source":` + source(formulasGoTotal) + `},
		"subtotal":{"from":["quantity","unitPrice"],"source":` + source(formulasGoSubtotal) + `},
		"halved":{"from":["quantity"],"source":` + source(formulasGoHalved) + `,"overridable":true},
		"discount":{"from":["subtotal"],"function":"lines.discount"}}}`
	layout, err := rules.ParseLayout([]byte(`{"types":{"Line":{
		"type":"Line","table":"line",
		"key":{"field":"id","column":"id","type":"string"},
		"version":"_version","updatedAt":"updated_at",
		"live":{"column":"deleted_at"},
		"own":[` + strings.Join([]string{
		column("label", "label", "string"), column("quantity", "quantity", "number"),
		column("unitPrice", "unit_price", "number"), column("taxRate", "tax_rate", "number"),
		column("subtotal", "subtotal", "number"), column("total", "total", "number"),
		column("halved", "halved", "number"), column("discount", "discount", "number"),
	}, ",") + `],
		"uses":[{"id":"Formulas","behavior":"Formulas","member":"formulas","fields":[` + strings.Join([]string{
		owned("settled", "formulasSettled", "formulas_settled", "Generic.JSON"),
		owned("hasStale", "formulasHasStale", "formulas_has_stale", "boolean"),
		owned("hasError", "formulasHasError", "formulas_has_error", "boolean"),
	}, ",") + `],"operations":[{"name":"pending","writes":false},{"name":"settle","writes":true},{"name":"recompute","writes":true}]}],
		"spec":{"name":"Line","fields":[` + strings.Join(fields, ",") + `],
			"uses":[{"behavior":"Formulas","config":` + config + `,"anchor":"type"}]}}}}`))
	if err != nil {
		t.Fatal(err)
	}
	return layout
}

// formulasGoLines is a database of lines, whose clock moves a second a
// command.
type formulasGoLines struct {
	db     *rulestest.DB
	layout *rules.Layout
	now    int64
}

func formulasGoDatabase(t *testing.T, db *rulestest.DB) *formulasGoLines {
	t.Helper()
	types := db.ColumnTypes()
	db.Exec(t, fmt.Sprintf(`CREATE TABLE line (id %s, label %s, quantity %[3]s, unit_price %[3]s, tax_rate %[3]s, subtotal %[3]s, total %[3]s, halved %[3]s, discount %[3]s, formulas_settled %[4]s, formulas_has_stale %[5]s, formulas_has_error %[5]s, updated_at %[6]s, deleted_at %[6]s, _version %[7]s)`,
		types.Key, types.Text, types.Number, types.JSON, types.Boolean, types.Timestamp, types.Version))
	for _, statement := range db.BumpVersion("line") {
		db.Exec(t, statement)
	}
	return &formulasGoLines{db: db, layout: formulasGoLayout(t), now: 1_780_000_000_000}
}

// formulasGoRow is a line as the write's transaction holds it.
type formulasGoRow struct {
	own      map[string]json.RawMessage
	formulas map[string]json.RawMessage
}

func (r formulasGoRow) values(names ...string) string {
	held := make([]string, len(names))
	for i, name := range names {
		var number *float64
		if err := json.Unmarshal(slices.Concat(r.own[name], nil), &number); err != nil || number == nil {
			held[i] = "-"
			continue
		}
		held[i] = fmt.Sprint(*number)
	}
	return strings.Join(held, " ")
}

func (r formulasGoRow) computed() string {
	return r.values("subtotal", "total", "halved", "discount")
}

func (r formulasGoRow) flags() string {
	return fmt.Sprintf("stale %s error %s", r.formulas["hasStale"], r.formulas["hasError"])
}

// run runs a command on a line in a transaction of its own, then reads the
// row before the transaction ends: what the write's unit holds.
func (l *formulasGoLines) run(t *testing.T, id string, settling *rules.FormulaSettling, command func(ctx context.Context, host rules.Host) error) formulasGoRow {
	t.Helper()
	l.now += 1000
	host := rules.Host{Layout: l.layout, Now: func() int64 { return l.now }, Formulas: settling}
	var line formulasGoRow
	err := l.db.InTx(context.Background(), func(tx *rulestest.Tx) error {
		ctx := context.Background()
		host.Store = tx.Store()
		if err := command(ctx, host); err != nil {
			return err
		}
		row, err := rules.ReadRow(ctx, host, "Line", id)
		if err == nil {
			line = formulasGoRow{own: row.Own, formulas: row.Owned["Formulas"]}
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return line
}

var formulasGoAlice = rules.Caller{Subject: "alice"}

func (l *formulasGoLines) create(t *testing.T, id string, settling *rules.FormulaSettling, own map[string]any) formulasGoRow {
	t.Helper()
	return l.run(t, id, settling, func(ctx context.Context, host rules.Host) error {
		_, err := rules.RunCreate(ctx, host, "Line", own, formulasGoAlice, &rules.CreateOptions{ID: id})
		return err
	})
}

func (l *formulasGoLines) update(t *testing.T, id string, settling *rules.FormulaSettling, patch map[string]any) formulasGoRow {
	t.Helper()
	return l.run(t, id, settling, func(ctx context.Context, host rules.Host) error {
		return rules.RunUpdate(ctx, host, "Line", id, patch, formulasGoAlice, nil)
	})
}

// back soft-deletes a line, then restores it with a patch.
func (l *formulasGoLines) back(t *testing.T, id string, settling *rules.FormulaSettling, patch map[string]any) formulasGoRow {
	t.Helper()
	return l.run(t, id, settling, func(ctx context.Context, host rules.Host) error {
		gone := &rules.ExecuteOptions{SoftDelete: map[string]any{"deleted_at": l.db.Timestamp(time.UnixMilli(l.now))}}
		if err := rules.RunDelete(ctx, host, "Line", id, formulasGoAlice, gone); err != nil {
			return err
		}
		return rules.RunRestore(ctx, host, "Line", id, patch, formulasGoAlice, nil)
	})
}

func (l *formulasGoLines) operation(t *testing.T, id string, settling *rules.FormulaSettling, name string, params any) (json.RawMessage, formulasGoRow) {
	t.Helper()
	var result json.RawMessage
	row := l.run(t, id, settling, func(ctx context.Context, host rules.Host) (err error) {
		result, err = rules.RunOperation(ctx, host, "Line", id, "Formulas", name, params, rules.Caller{Subject: "alice", Permissions: []string{"lines.compute"}}, nil)
		return err
	})
	return result, row
}

func formulasGoWant(t *testing.T, what, got, want string) {
	t.Helper()
	if got != want {
		t.Errorf("%s: %s, want %s", what, got, want)
	}
}

func TestFormulasGoACommandSettlesTheSourcesItLeavesStale(t *testing.T) {
	rulestest.Each(t, func(t *testing.T, db *rulestest.DB) {
		lines := formulasGoDatabase(t, db)
		runs := &formulasGoRuns{}
		settles := &rules.FormulaSettling{Runner: runs, Caller: rules.Caller{Subject: "lines-api/Formulas"}}
		calls := func() int { n := runs.calls; runs.calls = 0; return n }

		// A create settles its sources in its transaction, for a writer who
		// holds no permission; the named function is left stale, alone.
		row := lines.create(t, "l1", settles, map[string]any{"label": "a", "quantity": 2, "unitPrice": 10, "taxRate": 0.5})
		formulasGoWant(t, "a create", row.computed(), "20 30 1 -")
		formulasGoWant(t, "a create", row.flags(), "stale true error false")
		formulasGoWant(t, "a create's calls", fmt.Sprint(calls()), "3")
		pending, _ := lines.operation(t, "l1", nil, "pending", nil)
		var listed struct{ Items []struct{ Field string } }
		if err := json.Unmarshal(pending, &listed); err != nil {
			t.Fatal(err)
		}
		formulasGoWant(t, "what is pending", fmt.Sprint(listed.Items), "[{discount}]")

		// The settle stamps the row's updatedAt, as any write of it does.
		if stamped := db.Rows(t, "SELECT updated_at FROM line WHERE id = 'l1'"); stamped[0][0] == nil {
			t.Error("the settle left updated_at unset")
		}

		// An update that moves an input settles what reads it; one that
		// moves none calls no source.
		row = lines.update(t, "l1", settles, map[string]any{"quantity": 3})
		formulasGoWant(t, "an update", row.computed(), "30 45 1.5 -")
		calls()
		row = lines.update(t, "l1", settles, map[string]any{"label": "b"})
		formulasGoWant(t, "an update of no input", fmt.Sprintf("%s after %d calls", row.own["label"], calls()), `"b" after 0 calls`)

		// A caller's value of an overridable field stands until recompute
		// gives the field back, which the operation's own unit computes.
		row = lines.update(t, "l1", settles, map[string]any{"halved": 9})
		formulasGoWant(t, "a value of a caller's", row.values("halved"), "9")
		_, row = lines.operation(t, "l1", settles, "recompute", map[string]any{"fields": []string{"halved"}})
		formulasGoWant(t, "a recompute", row.values("halved"), "1.5")

		// A host with no evaluator leaves the row stale, and the next write
		// on one that has it settles the row, though the write moves no
		// input.
		row = lines.create(t, "l2", nil, map[string]any{"label": "c", "quantity": 4, "unitPrice": 5})
		formulasGoWant(t, "a create with no evaluator", row.computed()+" "+row.flags(), "- - - - stale true error false")
		row = lines.update(t, "l2", settles, map[string]any{"label": "d"})
		formulasGoWant(t, "the next write", row.computed(), "20 20 2 -")

		// A restore settles as an update does (#1360): the fields whose
		// input its patch moves, and those of a row deleted stale.
		row = lines.back(t, "l2", settles, map[string]any{"quantity": 6})
		formulasGoWant(t, "a restore with a patch", row.computed(), "30 30 3 -")
		lines.create(t, "l5", nil, map[string]any{"label": "g", "quantity": 8, "unitPrice": 2})
		row = lines.back(t, "l5", settles, nil)
		formulasGoWant(t, "a restore of a stale row", row.computed(), "16 16 4 -")
	})
}

func TestFormulasGoAFailedSourceIsItsFieldsErrorAndALostHostNone(t *testing.T) {
	rulestest.Each(t, func(t *testing.T, db *rulestest.DB) {
		lines := formulasGoDatabase(t, db)
		settles := &rules.FormulaSettling{Runner: &formulasGoRuns{}, Caller: formulasGoAlice}

		// The write and the other fields stand, and the field has its value
		// once its input is back.
		row := lines.create(t, "l3", settles, map[string]any{"label": "e", "quantity": 200, "unitPrice": 1})
		formulasGoWant(t, "a failed source", row.computed()+" "+row.flags(), "200 200 - - stale true error true")
		var settled map[string]struct {
			Error struct{ Class, Message string }
		}
		if err := json.Unmarshal(row.formulas["settled"], &settled); err != nil {
			t.Fatal(err)
		}
		formulasGoWant(t, "its error", fmt.Sprint(settled["halved"].Error), "{threw too many}")
		row = lines.update(t, "l3", settles, map[string]any{"quantity": 50})
		formulasGoWant(t, "its input back", row.values("halved")+" "+row.flags(), "25 stale true error false")

		// A host whose evaluator cannot run says nothing of the source: the
		// write stands and the row stays stale, with no error.
		lost := &rules.FormulaSettling{Runner: &formulasGoRuns{lost: true}, Caller: formulasGoAlice}
		row = lines.create(t, "l4", lost, map[string]any{"label": "f", "quantity": 1, "unitPrice": 1})
		formulasGoWant(t, "a lost host", row.computed()+" "+row.flags(), "- - - - stale true error false")
	})
}

// formulasGoVisitRuns moves an epoch by minutes, as a source over date-times
// does, and holds the inputs each source was called with.
type formulasGoVisitRuns map[string]string

func (r formulasGoVisitRuns) Evaluate(source string, inputs json.RawMessage) (json.RawMessage, error) {
	r[source] = string(inputs)
	var given struct{ StartedAt, DueAt, Minutes int64 }
	if err := json.Unmarshal(inputs, &given); err != nil {
		return nil, err
	}
	return json.Marshal(given.StartedAt + given.DueAt + given.Minutes*60_000)
}

// A date-time formula's value is a number of epoch milliseconds, as its
// date-time inputs are: the adapter hands the number the source gave to the
// field that awaits it and to the settle as it is, and the column holds the
// instant.
func TestFormulasGoADateTimeIsANumberOfEpochMilliseconds(t *testing.T) {
	const started = int64(1_780_000_000_123)
	rulestest.Each(t, func(t *testing.T, db *rulestest.DB) {
		types := db.ColumnTypes()
		db.Exec(t, fmt.Sprintf(`CREATE TABLE visit (id %s, started_at %[2]s, minutes %[3]s, due_at %[2]s, remind_at %[2]s, formulas_settled %[4]s, formulas_has_stale %[5]s, formulas_has_error %[5]s, _version %[6]s)`,
			types.Key, types.Timestamp, types.Number, types.JSON, types.Boolean, types.Version))
		for _, statement := range db.BumpVersion("visit") {
			db.Exec(t, statement)
		}
		layout, err := rules.ParseLayout([]byte(`{"types":{"Visit":{
			"type":"Visit","table":"visit",
			"key":{"field":"id","column":"id","type":"string"},
			"version":"_version",
			"own":[
				{"field":"startedAt","column":"started_at","type":"Temporal.DateTime","convert":"epochMillis"},
				{"field":"minutes","column":"minutes","type":"number"},
				{"field":"dueAt","column":"due_at","type":"Temporal.DateTime","convert":"epochMillis"},
				{"field":"remindAt","column":"remind_at","type":"Temporal.DateTime","convert":"epochMillis"}],
			"uses":[{"id":"Formulas","behavior":"Formulas","member":"formulas","fields":[
				{"name":"settled","field":"formulasSettled","column":"formulas_settled","type":"Generic.JSON"},
				{"name":"hasStale","field":"formulasHasStale","column":"formulas_has_stale","type":"boolean"},
				{"name":"hasError","field":"formulasHasError","column":"formulas_has_error","type":"boolean"}],
				"operations":[{"name":"pending","writes":false},{"name":"settle","writes":true}]}],
			"spec":{"name":"Visit","fields":[
				{"name":"startedAt","type":"number"},{"name":"minutes","type":"number"},
				{"name":"dueAt","type":"number"},{"name":"remindAt","type":"number"}],
				"uses":[{"behavior":"Formulas","anchor":"type","config":{"permission":"visits.compute","fields":{
					"dueAt":{"from":["startedAt","minutes"],"source":"due"},
					"remindAt":{"from":["dueAt"],"source":"remind"}}}}]}}}}`))
		if err != nil {
			t.Fatal(err)
		}
		runs := formulasGoVisitRuns{}
		err = db.InTx(context.Background(), func(tx *rulestest.Tx) error {
			ctx := context.Background()
			host := rules.Host{Layout: layout, Store: tx.Store(), Now: func() int64 { return started }, Formulas: &rules.FormulaSettling{Runner: runs, Caller: formulasGoAlice}}
			if _, err := rules.RunCreate(ctx, host, "Visit", map[string]any{"startedAt": started, "minutes": 30}, formulasGoAlice, &rules.CreateOptions{ID: "v1"}); err != nil {
				return err
			}
			row, err := rules.ReadRow(ctx, host, "Visit", "v1")
			if err != nil {
				return err
			}
			formulasGoWant(t, "the visit", fmt.Sprintf("due %s remind %s stale %s error %s", row.Own["dueAt"], row.Own["remindAt"], row.Owned["Formulas"]["hasStale"], row.Owned["Formulas"]["hasError"]),
				"due 1780001800123 remind 1780001800123 stale false error false")
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		formulasGoWant(t, "the inputs of dueAt", runs["due"], `{"startedAt":1780000000123,"minutes":30}`)
		formulasGoWant(t, "the inputs of remindAt", runs["remind"], `{"dueAt":1780001800123}`)
	})
}

// A settle the core refuses leaves the row stale and the write stands. The
// value here is one the field does not hold, which the core refuses.
func TestFormulasGoARefusedSettleLeavesTheRowStaleAndTheWriteStands(t *testing.T) {
	rulestest.Each(t, func(t *testing.T, db *rulestest.DB) {
		lines := formulasGoDatabase(t, db)
		for _, refused := range []struct{ name, step string }{{"pending", "pending"}, {"settle", "settle"}} {
			core := &formulasGoRefusing{Core: rules.Native(), operation: refused.step}
			settles := &rules.FormulaSettling{Runner: &formulasGoRuns{}, Caller: formulasGoAlice}
			row := lines.run(t, refused.name, nil, func(ctx context.Context, host rules.Host) error {
				host.Core, host.Formulas = core, settles
				_, err := rules.RunCreate(ctx, host, "Line", map[string]any{"label": "h", "quantity": 2, "unitPrice": 3}, formulasGoAlice, &rules.CreateOptions{ID: refused.name})
				return err
			})
			formulasGoWant(t, "a refused "+refused.name, fmt.Sprintf("%s %s %s after %d", row.own["label"], row.computed(), row.flags(), core.refused), `"h" - - - - stale true error false after 1`)
		}
	})
}

// formulasGoRefusing is the core, refusing one operation.
type formulasGoRefusing struct {
	rules.Core
	operation string
	refused   int
}

func (c *formulasGoRefusing) Run(spec rules.TypeSpec, command rules.Command, answers rules.Answers) (rules.Step, error) {
	if command.Action.Kind == rules.ActionOperation && command.Action.Operation == c.operation {
		c.refused++
		return rules.Step{Done: &rules.Outcome{Refused: &rules.Refusal{Code: rules.CodeConflict, Status: 409, Class: "RuleError", Message: "no"}}}, nil
	}
	return c.Core.Run(spec, command, answers)
}

// A store that fails within a settle may leave a transaction that commits
// nothing, so the command fails with it and the caller rolls back.
func TestFormulasGoAStoreThatFailsWithinASettleFailsTheCommand(t *testing.T) {
	lines := formulasGoDatabase(t, rulestest.SQLite(t))
	runs := &formulasGoRuns{}
	err := lines.db.InTx(context.Background(), func(tx *rulestest.Tx) error {
		host := rules.Host{
			Layout:   lines.layout,
			Store:    formulasGoBusy{tx.Store(), runs},
			Formulas: &rules.FormulaSettling{Runner: runs, Caller: formulasGoAlice},
		}
		_, err := rules.RunCreate(context.Background(), host, "Line", map[string]any{"quantity": 1, "unitPrice": 1}, formulasGoAlice, &rules.CreateOptions{ID: "l1"})
		return err
	})
	if refusal := refusalOf(t, err); refusal.Code != rules.CodeBusy || runs.calls == 0 {
		t.Errorf("the command gave %v after %d calls, want busy", err, runs.calls)
	}
	if rows := lines.db.Rows(t, "SELECT id FROM line"); len(rows) != 0 {
		t.Errorf("the table holds %v", rows)
	}
}

// formulasGoBusy is a store another transaction keeps from the database once
// a source has run.
type formulasGoBusy struct {
	rules.Store
	runs *formulasGoRuns
}

func (s formulasGoBusy) Query(ctx context.Context, text string, values ...any) ([][]any, error) {
	if s.runs.calls > 0 {
		return nil, fmt.Errorf("%w: a lock", rules.ErrBusy)
	}
	return s.Store.Query(ctx, text, values...)
}
