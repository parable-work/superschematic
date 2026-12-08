package rules_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	rules "github.com/parable-work/superschematic/runtime/rules/go"
	"github.com/parable-work/superschematic/runtime/rules/go/internal/rulestest"
)

// A table's audit fields through the adapter (D104): createdBy, which the
// layout lists under audit, read into a row's own fields as an own column
// is, a UUID in its base62 wire form and NULL absent, by every row read
// the core asks for, and never written; and an operation the core answers
// with a result and no row write, as a Workflow's repeat, which writes
// nothing.

// The UUIDs of the question's two subjects: bob, whom it is asked of, and
// alice, who asked it, hyphenated as their columns hold them.
const (
	bobColumn   = "0f8fad5b-d9cb-469f-a165-70867728950e"
	aliceColumn = "7c9e6679-7425-40de-944b-e07fc1f90ae7"
)

// questionTable is Question's layout as the generator writes it for
// fixture-workflow-principals-db: its prompt, the UUID askedOf among its
// own fields, the audit field createdBy, and a Workflow on status.
func questionTable() *rules.Table {
	return &rules.Table{
		Type:    "Question",
		Table:   "question",
		Key:     rules.Column{Field: "id", Column: "id", Type: "Identity.UUID"},
		Version: "_version",
		Own: []rules.Column{
			{Field: "prompt", Column: "prompt", Type: "string"},
			{Field: "askedOf", Column: "asked_of", Type: "Identity.UUID"},
		},
		Audit: []rules.Column{{Field: "createdBy", Column: "created_by", Type: "Identity.UUID"}},
		Uses: []rules.Use{{
			ID:       "status",
			Behavior: "Workflow",
			Member:   "status",
			Anchor:   "status",
			Fields: []rules.OwnedField{
				{Name: "status", Column: rules.Column{Field: "status", Column: "status", Type: "string"}, Value: true},
				{Name: "enteredAt", Column: rules.Column{Field: "statusEnteredAt", Column: "status_entered_at", Type: "Temporal.DateTime", Convert: rules.ConvertEpochMillis}},
			},
			Operations: []rules.Operation{{Name: "transition", Writes: true}},
		}},
		Spec: rules.TypeSpec{
			Name: "Question",
			Uses: []rules.UseSpec{{Behavior: "Workflow", Config: json.RawMessage(workflowConfig), Anchor: rules.Anchor{Field: "status"}}},
			Fields: []rules.FieldSpec{
				{Name: "prompt", Type: "string"},
				{Name: "askedOf", Type: "Identity.UUID"},
				{Name: "createdBy", Type: "Identity.UUID"},
			},
		},
	}
}

func questionLayout() *rules.Layout {
	return &rules.Layout{Types: map[string]*rules.Table{"Question": questionTable()}}
}

// createQuestions writes Question's table as sqlgen writes it, its UUID
// columns uuid on Postgres and TEXT on SQLite, with @optimistic's trigger.
func createQuestions(t *testing.T, db *rulestest.DB) {
	t.Helper()
	types := db.ColumnTypes()
	uuid := "TEXT"
	if db.Dialect == rules.DialectPostgres {
		uuid = "UUID"
	}
	db.Exec(t, fmt.Sprintf(`CREATE TABLE "question" (id %s PRIMARY KEY, prompt %s, asked_of %s, created_by %s, status %s, status_entered_at %s, _version %s)`,
		uuid, types.Text, uuid, uuid, types.Text, types.Timestamp, types.Version))
	for _, ddl := range db.BumpVersion("question") {
		db.Exec(t, ddl)
	}
}

func TestReadRowHoldsTheAuditFields(t *testing.T) {
	rulestest.Each(t, func(t *testing.T, db *rulestest.DB) {
		createQuestions(t, db)
		db.Exec(t, fmt.Sprintf(`INSERT INTO "question" (id, prompt, asked_of, created_by, status) VALUES (%s, 'Which table?', %s, %s, 'open')`, db.P(1), db.P(2), db.P(3)), uuidColumn, bobColumn, aliceColumn)
		db.Exec(t, fmt.Sprintf(`INSERT INTO "question" (id, prompt, status) VALUES (%s, 'Whose?', 'open')`, db.P(1)), absentColumn)
		layout := questionLayout()
		ctx := context.Background()
		bob, alice := wire(t, bobColumn), wire(t, aliceColumn)

		// A row read selects the audit column after the own columns and
		// before the owned ones, and holds it among the own fields in its
		// wire form; a NULL one is absent.
		var rec *recorded
		err := inTx(t, db, coreHost(layout), func(_ *rulestest.Tx, store rules.Store) rules.Store {
			wrapped, r := record(store)
			rec = r
			return wrapped
		}, func(host rules.Host, _ *rulestest.Tx) error {
			row, err := rules.ReadRow(ctx, host, "Question", uuidKey)
			if err != nil {
				return err
			}
			wantJSON(t, "the row read", row, fmt.Sprintf(`{"own":{"prompt":"Which table?","askedOf":%q,"createdBy":%q},"owned":{"status":{"status":"open"}},"version":1}`, bob, alice))
			row, err = rules.ReadRow(ctx, host, "Question", absentKey)
			if err != nil {
				return err
			}
			wantJSON(t, "a row with no createdBy", row, `{"own":{"prompt":"Whose?"},"owned":{"status":{"status":"open"}},"version":1}`)
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		wantStatements(t, "the row read", rec.queries[:1], []rules.Statement{{
			Text:   `SELECT "prompt" AS c0, "asked_of" AS c1, "created_by" AS c2, "status" AS c3, "status_entered_at" AS c4, "_version" AS v FROM "question" WHERE "id" = ` + db.P(1),
			Values: []any{uuidColumn},
		}})

		// The core's row read and its read of the rows that link to a row
		// hold it too.
		linked := string(jsonOf(t, map[string]any{"kind": "linked", "type": "Question", "field": "askedOf", "key": bob, "limit": 10}))
		core := script(t, `{"read":[{"kind":"row","type":"Question","key":"`+uuidKey+`"},`+linked+`]}`, changed(""))
		err = inTx(t, db, coreHost(layout), nil, func(host rules.Host, _ *rulestest.Tx) error {
			host.Core = core
			_, err := rules.Execute(ctx, host, "Question", transition(uuidKey, "paid"), nil)
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		row := fmt.Sprintf(`{"own":{"prompt":"Which table?","askedOf":%q,"createdBy":%q},"owned":{"status":{"status":"open"}},"version":1}`, bob, alice)
		wantJSON(t, "the core's reads", core.answers[1], `{"reads":[
			{"request":{"kind":"row","type":"Question","key":"`+uuidKey+`"},"answer":{"row":`+row+`},"held":0},
			{"request":`+linked+`,"answer":{"linked":{"rows":[{"key":"`+uuidKey+`","row":`+row+`}],"more":false}},"held":0}]}`)

		// No write sets it: a change set that names it among a row's own
		// fields is the adapter's own failure, and writes nothing.
		core = script(t, changed(`{"rows":[{"kind":"update","type":"Question","key":"`+uuidKey+`","expectedVersion":1,"own":{"createdBy":"`+bob+`"}}]}`))
		err = inTx(t, db, coreHost(layout), nil, func(host rules.Host, _ *rulestest.Tx) error {
			host.Core = core
			_, err := rules.Execute(ctx, host, "Question", transition(uuidKey, "paid"), nil)
			return err
		})
		wantRefusal(t, err, rules.Refusal{Code: rules.CodeInternal, Status: 500, Class: "Error", Message: "rules: Question has no own field createdBy in the behaviors' layout"})
		if got := db.Rows(t, fmt.Sprintf(`SELECT CAST(created_by AS TEXT), _version FROM "question" WHERE id = %s`, db.P(1)), uuidColumn); len(got) != 1 || fmt.Sprint(got[0][0]) != aliceColumn || fmt.Sprint(got[0][1]) != "1" {
			t.Errorf("the row's created_by and version = %v, want %s at version 1", got, aliceColumn)
		}
	})
}

// An operation the core answers with a result and no row write, as a
// Workflow whose repeat is unchanged answers a move to the state the row is
// in (D104), applies no statement: the row keeps its version and when it
// entered its state, and the stamps the caller encoded for its write
// (updatedAt, updatedBy) bind to none.
func TestAnOperationTheCoreAnswersWithNoWriteWritesNothing(t *testing.T) {
	rulestest.Each(t, func(t *testing.T, db *rulestest.DB) {
		createOrders(t, db, "order")
		insertOrder(t, db, uuidColumn, "Desk", "paid", 1000)
		layout := orderLayout("Identity.UUID", false)
		core := script(t, `{"read":[{"kind":"row","type":"Order","key":"`+uuidKey+`"}]}`, changed(`{"result":{"from":"paid","to":"paid","unchanged":true}}`))
		var rec *recorded
		var result *rules.Result
		err := inTx(t, db, coreHost(layout), func(_ *rulestest.Tx, store rules.Store) rules.Store {
			wrapped, r := record(store)
			rec = r
			return wrapped
		}, func(host rules.Host, _ *rulestest.Tx) error {
			host.Core = core
			var err error
			result, err = rules.Execute(context.Background(), host, "Order", transition(uuidKey, "paid"), &rules.ExecuteOptions{OwnColumns: map[string]any{"updated_at": at(db, 7)}})
			return err
		})
		if err != nil {
			t.Fatal(err)
		}
		wantJSON(t, "the result", result.Result, `{"from":"paid","to":"paid","unchanged":true}`)
		for i, unit := range rec.applied {
			if len(unit) > 0 {
				t.Errorf("unit %d applied %d statements, want none: %+v", i, len(unit), unit)
			}
		}
		if got := storedOrder(t, db, uuidColumn); got == nil || *got != (stored{Title: "Desk", Status: "paid", EnteredAt: 1000, Version: 1}) {
			t.Errorf("the row = %+v, want paid since 1000 at version 1", got)
		}
	})
}

// ownedQuestionLayout is a Question as the generator lays it out when its
// status's by names the row's last writer, who deleted it and its owner
// (D104, #588): the audit fields updatedBy and deletedBy beside createdBy,
// and ownerId, the key of the to-one relation owner, which by names as
// owner.
func ownedQuestionLayout() *rules.Layout {
	table := questionTable()
	table.Own = []rules.Column{
		{Field: "prompt", Column: "prompt", Type: "string"},
		{Field: "ownerId", Column: "owner_id", Type: "Identity.UUID"},
	}
	table.Audit = []rules.Column{
		{Field: "createdBy", Column: "created_by", Type: "Identity.UUID"},
		{Field: "updatedBy", Column: "updated_by", Type: "Identity.UUID"},
		{Field: "deletedBy", Column: "deleted_by", Type: "Identity.UUID"},
	}
	const config = `{"states":["open","answered","withdrawn","closed"],"transitions":[
		{"from":"open","to":"answered","by":["updatedBy"]},
		{"from":"open","to":"withdrawn","by":["owner"]},
		{"from":"open","to":"closed","by":["deletedBy","createdBy"]}]}`
	table.Spec = rules.TypeSpec{
		Name: "Question",
		Uses: []rules.UseSpec{{Behavior: "Workflow", Config: json.RawMessage(config), Anchor: rules.Anchor{Field: "status"}}},
		Fields: []rules.FieldSpec{
			{Name: "prompt", Type: "string"},
			{Name: "ownerId", Type: "Identity.UUID", Relation: &rules.RelationSpec{Name: "owner", Type: "Person"}},
			{Name: "createdBy", Type: "Identity.UUID"},
			{Name: "updatedBy", Type: "Identity.UUID"},
			{Name: "deletedBy", Type: "Identity.UUID"},
		},
	}
	return &rules.Layout{Types: map[string]*rules.Table{"Question": table}}
}

// A Workflow transition's by that names updatedBy, deletedBy or a to-one
// relation by its name (D104, #588), on the archive's core over a real
// database of each dialect: the layout's audit holds each audit field by
// names, which a row read hands the core among the own fields, and the
// relation's key field stands for the relation. Only the subject the field
// holds makes the move; a field with no value names no one.
func TestAByNamesTheLastWriterAndARelation(t *testing.T) {
	rulestest.Each(t, func(t *testing.T, db *rulestest.DB) {
		types := db.ColumnTypes()
		uuid := "TEXT"
		if db.Dialect == rules.DialectPostgres {
			uuid = "UUID"
		}
		db.Exec(t, fmt.Sprintf(`CREATE TABLE "question" (id %[1]s PRIMARY KEY, prompt %[2]s, owner_id %[1]s, created_by %[1]s, updated_by %[1]s, deleted_by %[1]s, status %[2]s, status_entered_at %[3]s, _version %[4]s)`,
			uuid, types.Text, types.Timestamp, types.Version))
		for _, ddl := range db.BumpVersion("question") {
			db.Exec(t, ddl)
		}
		// alice wrote the row last and bob owns it; no one deleted it.
		db.Exec(t, fmt.Sprintf(`INSERT INTO "question" (id, prompt, owner_id, created_by, updated_by, status) VALUES (%s, 'Which table?', %s, %s, %s, 'open')`, db.P(1), db.P(2), db.P(3), db.P(4)),
			uuidColumn, bobColumn, carolColumn, aliceColumn)
		layout := ownedQuestionLayout()
		ctx := context.Background()
		alice, bob, carol := wire(t, aliceColumn), wire(t, bobColumn), wire(t, carolColumn)
		move := func(subject, to string) (json.RawMessage, error) {
			t.Helper()
			var out json.RawMessage
			err := inTx(t, db, coreHost(layout), nil, func(host rules.Host, _ *rulestest.Tx) error {
				var err error
				out, err = rules.RunOperation(ctx, host, "Question", uuidKey, "status", "transition", json.RawMessage(`{"to":"`+to+`"}`), rules.Caller{Subject: subject}, nil)
				return err
			})
			return out, err
		}
		vetoed := func(err error, by string) {
			t.Helper()
			refusal := refusalOf(t, err)
			if refusal.Code != rules.CodeVetoed || !strings.Contains(string(refusal.Details), `"vetoCode":"not_principal"`) || !strings.Contains(string(refusal.Details), by) {
				t.Errorf("refusal = %+v (%s), want not_principal naming %s", *refusal, refusal.Details, by)
			}
		}

		// deletedBy holds no one on a live row, and createdBy holds carol.
		_, err := move(alice, "closed")
		vetoed(err, `"deletedBy"`)
		// The relation's name stands for its key field, which holds bob.
		_, err = move(alice, "withdrawn")
		vetoed(err, `"owner"`)
		// updatedBy holds alice, hyphenated in its column and base62 as
		// her subject comes: bob and carol are not the last writer.
		for _, other := range []string{bob, carol} {
			_, err = move(other, "answered")
			vetoed(err, `"updatedBy"`)
		}
		out, err := move(alice, "answered")
		if err != nil {
			t.Fatalf("the last writer's move: %v", err)
		}
		wantJSON(t, "the last writer's move", out, `{"from":"open","to":"answered"}`)
		if got := db.Rows(t, fmt.Sprintf(`SELECT status, CAST(updated_by AS TEXT) FROM "question" WHERE id = %s`, db.P(1)), uuidColumn); len(got) != 1 || fmt.Sprint(got[0][0]) != "answered" || fmt.Sprint(got[0][1]) != aliceColumn {
			t.Errorf("the row's status and updated_by = %v, want answered and %s: no command writes an audit field", got, aliceColumn)
		}
	})
}

// frozenQuestionLayout is a Question as the generator lays it out when a
// StateRules state's by names the row's last writer and who deleted it
// (D104, #588): the audit fields updatedBy and deletedBy, which the spec
// lists after the own fields, and StateRules before the Workflow on
// status. draft freezes prompt but for updatedBy; paid freezes every
// field but for deletedBy.
func frozenQuestionLayout() *rules.Layout {
	table := questionTable()
	table.Audit = []rules.Column{
		{Field: "updatedBy", Column: "updated_by", Type: "Identity.UUID"},
		{Field: "deletedBy", Column: "deleted_by", Type: "Identity.UUID"},
	}
	stateRules := rules.Use{ID: "StateRules", Behavior: "StateRules", Member: "staterules", Fields: []rules.OwnedField{}, Operations: []rules.Operation{}}
	table.Uses = append([]rules.Use{stateRules}, table.Uses...)
	const config = `{"states":{"draft":{"frozen":["prompt"],"by":["updatedBy"]},"paid":{"frozen":"all","by":["deletedBy"]}}}`
	table.Spec = rules.TypeSpec{
		Name: "Question",
		Uses: []rules.UseSpec{
			{Behavior: "StateRules", Config: json.RawMessage(config)},
			{Behavior: "Workflow", Config: json.RawMessage(workflowConfig), Anchor: rules.Anchor{Field: "status"}},
		},
		Fields: []rules.FieldSpec{
			{Name: "prompt", Type: "string"},
			{Name: "askedOf", Type: "Identity.UUID"},
			{Name: "updatedBy", Type: "Identity.UUID"},
			{Name: "deletedBy", Type: "Identity.UUID"},
		},
	}
	return &rules.Layout{Types: map[string]*rules.Table{"Question": table}}
}

// A StateRules state's by that names updatedBy or deletedBy (D104, #588),
// on the archive's core over a real database of each dialect: a row read
// hands the core the audit fields the layout lists, and only the subject
// the field holds before the update changes what the state freezes. The
// stamp an update's caller encodes for its own write does not count, and a
// field with no value names no one.
func TestAStateRulesByNamesTheLastWriter(t *testing.T) {
	rulestest.Each(t, func(t *testing.T, db *rulestest.DB) {
		types := db.ColumnTypes()
		uuid := "TEXT"
		if db.Dialect == rules.DialectPostgres {
			uuid = "UUID"
		}
		db.Exec(t, fmt.Sprintf(`CREATE TABLE "question" (id %[1]s PRIMARY KEY, prompt %[2]s, asked_of %[1]s, updated_by %[1]s, deleted_by %[1]s, status %[2]s, status_entered_at %[3]s, _version %[4]s)`,
			uuid, types.Text, types.Timestamp, types.Version))
		for _, ddl := range db.BumpVersion("question") {
			db.Exec(t, ddl)
		}
		// alice wrote the draft last; no one deleted it.
		db.Exec(t, fmt.Sprintf(`INSERT INTO "question" (id, prompt, updated_by, status) VALUES (%s, 'Which table?', %s, 'draft')`, db.P(1), db.P(2)),
			uuidColumn, aliceColumn)
		layout := frozenQuestionLayout()
		ctx := context.Background()
		alice, bob := wire(t, aliceColumn), wire(t, bobColumn)
		update := func(subject, prompt, stamp string) error {
			t.Helper()
			return inTx(t, db, coreHost(layout), nil, func(host rules.Host, _ *rulestest.Tx) error {
				return rules.RunUpdate(ctx, host, "Question", uuidKey, map[string]any{"prompt": prompt}, rules.Caller{Subject: subject}, &rules.ExecuteOptions{OwnColumns: map[string]any{"updated_by": stamp}})
			})
		}
		frozen := func(err error, state, by string) {
			t.Helper()
			refusal := refusalOf(t, err)
			details := string(refusal.Details)
			if refusal.Code != rules.CodeVetoed || !strings.Contains(details, `"vetoCode":"frozen_fields"`) || !strings.Contains(details, `"state":"`+state+`"`) || !strings.Contains(details, `"by":["`+by+`"]`) {
				t.Errorf("refusal = %+v (%s), want frozen_fields in %s naming %s", *refusal, details, state, by)
			}
		}
		prompt := func() string {
			t.Helper()
			got := db.Rows(t, fmt.Sprintf(`SELECT prompt, CAST(updated_by AS TEXT) FROM "question" WHERE id = %s`, db.P(1)), uuidColumn)
			if len(got) != 1 {
				t.Fatalf("the question's rows = %v, want one", got)
			}
			return fmt.Sprint(got[0][0]) + " by " + fmt.Sprint(got[0][1])
		}

		// bob is not the last writer, though his own write's stamp names
		// him: by reads the row before the update.
		frozen(update(bob, "Bob's", bobColumn), "draft", "updatedBy")
		if got, want := prompt(), "Which table? by "+aliceColumn; got != want {
			t.Errorf("after bob's update: %s, want %s", got, want)
		}
		// alice is, hyphenated in the column and base62 as her subject
		// comes, and her write stamps her again.
		if err := update(alice, "Alice's", aliceColumn); err != nil {
			t.Fatalf("the last writer's update: %v", err)
		}
		if got, want := prompt(), "Alice's by "+aliceColumn; got != want {
			t.Errorf("after alice's update: %s, want %s", got, want)
		}
		// paid freezes every field but for deletedBy, which holds no one on
		// a live row.
		if err := inTx(t, db, coreHost(layout), nil, func(host rules.Host, _ *rulestest.Tx) error {
			_, err := rules.RunOperation(ctx, host, "Question", uuidKey, "status", "transition", json.RawMessage(`{"to":"paid"}`), rules.Caller{Subject: alice}, nil)
			return err
		}); err != nil {
			t.Fatalf("the move to paid: %v", err)
		}
		frozen(update(alice, "Again", aliceColumn), "paid", "deletedBy")
	})
}
