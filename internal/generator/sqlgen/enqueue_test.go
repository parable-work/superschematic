package sqlgen

import (
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

// enqueueSchema is a table of tasks whose deletes, when the task is done,
// open and not urgent, enqueue the queue TaskGone, which appends; and
// whose writes of any other kind enqueue nothing.
func enqueueSchema(name string) *ir.Schema {
	s := ir.NewSchema("tasks-db", ir.SchemaKindDB)
	s.Enums["Status"] = &ir.EnumDef{Name: "Status", Values: []ir.EnumValueDef{{Name: "Open", SerializedAs: "open"}}}
	s.Types[name] = &ir.TypeDef{Name: name, Role: ir.RoleDBTable, Fields: []*ir.FieldDef{
		{Name: "title", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
		{Name: "done", TypeRef: ir.TypeRef{Name: "boolean"}, Required: true},
		{Name: "urgent", TypeRef: ir.TypeRef{Name: "boolean"}},
		{Name: "rank", TypeRef: ir.TypeRef{Name: "number"}, Required: true},
		{Name: "status", TypeRef: ir.TypeRef{Name: "Status"}, Required: true},
	}, EnqueueOnChange: []*ir.EnqueueOnChange{{
		Queue: "TaskGone",
		On:    []string{ir.EnqueueOnDelete},
		When: []*ir.EnqueueCondition{
			{Field: "done", Equals: true},
			{Field: "urgent", IsNull: true},
			{Field: "rank", Equals: 2.5},
			{Field: "title", Equals: "it's"},
			{Field: "status", Equals: "open"},
		},
		Message: map[string]string{"taskId": "id", "title": "title"},
	}}}
	s.Types["TaskGone"] = &ir.TypeDef{Name: "TaskGone", Role: ir.RoleEmbeddedStruct, Queue: &ir.QueueDef{}, Fields: []*ir.FieldDef{
		{Name: "taskId", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true},
		{Name: "title", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
	}}
	s.Scalars["Identity.UUID"] = &ir.ScalarDef{Name: "Identity.UUID", LanguagePrimitive: ir.LanguageString, TypeMappings: map[string]string{"sql": "UUID"}}
	return s
}

// TestEnqueueTriggerOfADelete: a declaration of a delete alone reads the
// row as it was, with no comparison of fields; each condition renders in
// its dialect, a boolean as TRUE on Postgres and 1 on SQLite, a text with
// its quote doubled; and a queue that appends ends the insert with no
// conflict (D80).
func TestEnqueueTriggerOfADelete(t *testing.T) {
	out, err := Generate(enqueueSchema("Task"), Options{SchemaName: "tasks-db"})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.EnqueueTriggers) != 1 {
		t.Fatalf("EnqueueTriggers = %+v", out.EnqueueTriggers)
	}
	e := out.EnqueueTriggers[0]
	pg := e.FunctionSQL()
	for _, want := range []string{
		"CREATE OR REPLACE FUNCTION task_enqueue_task_gone() RETURNS trigger AS $$",
		"  IF OLD.done OPERATOR(pg_catalog.=) TRUE AND OLD.urgent IS NULL AND OLD.rank OPERATOR(pg_catalog.=) 2.5 AND OLD.title OPERATOR(pg_catalog.=) 'it''s' AND OLD.status OPERATOR(pg_catalog.=) 'open' THEN\n" +
			"    INSERT INTO task_gone_queue (task_id, title) VALUES (OLD.id, OLD.title);\n  END IF;\n  RETURN NULL;\nEND;\n" + pgDefinerTail,
	} {
		if !strings.Contains(pg, want) {
			t.Errorf("the function lacks\n%s\nin\n%s", want, pg)
		}
	}
	if strings.Contains(pg, "TG_OP") || strings.Contains(pg, "ON CONFLICT") {
		t.Errorf("a delete's function of a queue that appends reads TG_OP or writes a conflict:\n%s", pg)
	}
	trigger, err := e.Trigger().SQL()
	if err != nil {
		t.Fatal(err)
	}
	if trigger != "CREATE TRIGGER trg_task_enqueue_task_gone\n  AFTER DELETE ON task\n  FOR EACH ROW EXECUTE FUNCTION task_enqueue_task_gone()" {
		t.Errorf("trigger:\n%s", trigger)
	}
	quote := func(s string) string { return `"` + s + `"` }
	sqlite := e.SQLiteTriggers(quote)
	if len(sqlite) != 1 || sqlite[0].Name != "trg_task_enqueue_task_gone_delete" {
		t.Fatalf("SQLite triggers = %+v", sqlite)
	}
	want := `CREATE TRIGGER "trg_task_enqueue_task_gone_delete" AFTER DELETE ON "task" FOR EACH ROW
WHEN OLD."done" = 1 AND OLD."urgent" IS NULL AND OLD."rank" = 2.5 AND OLD."title" = 'it''s' AND OLD."status" = 'open'
BEGIN
  INSERT INTO "task_gone_queue" ("task_id", "title") VALUES (OLD."id", OLD."title");
END`
	if sqlite[0].Definition != want {
		t.Errorf("SQLite trigger:\n%s\nwant\n%s", sqlite[0].Definition, want)
	}
}

// TestEnqueueTriggerNamesFitPostgres: a trigger's name over Postgres's
// 63 bytes is refused, naming the fix.
func TestEnqueueTriggerNamesFitPostgres(t *testing.T) {
	_, err := Generate(enqueueSchema("TaskWithANameLongEnoughToPassTheLimitOfPostgres"), Options{SchemaName: "tasks-db"})
	if err == nil || !strings.Contains(err.Error(), "over PostgreSQL's 63-byte limit; give the table or the queue a shorter name") {
		t.Errorf("Generate = %v, want the long name refused", err)
	}
}

// TestEnqueueTriggerLeavesADefaultedFieldToItsColumn: a required field of
// the message the declaration does not map, with a Default<T, V> its column
// carries (D83), is left out of the trigger's insert, and the queue's
// column has the DEFAULT that fills it (D80).
func TestEnqueueTriggerLeavesADefaultedFieldToItsColumn(t *testing.T) {
	s := enqueueSchema("Task")
	zero := "0"
	s.Types["TaskGone"].Fields = append(s.Types["TaskGone"].Fields, &ir.FieldDef{Name: "retries", TypeRef: ir.TypeRef{Name: "number"}, Required: true, Default: &zero})
	out, err := Generate(s, Options{SchemaName: "tasks-db"})
	if err != nil {
		t.Fatal(err)
	}
	e := out.EnqueueTriggers[0]
	if strings.Join(e.Columns, ",") != "task_id,title" {
		t.Errorf("the insert sets %v, want task_id and title", e.Columns)
	}
	for _, table := range out.Tables {
		if table.Name != "task_gone_queue" {
			continue
		}
		for _, c := range table.Columns {
			if c.Name == "retries" && c.DefaultValue != "0" {
				t.Errorf("retries defaults to %q, want 0", c.DefaultValue)
			}
		}
	}
}

// TestQueueDefaultNowDDL checks that Default<T, "now"> on a @queue message
// emits CURRENT_TIMESTAMP / CURRENT_DATE / CURRENT_TIME on Postgres and
// leaves those columns unmapped in @enqueueOnChange inserts (#667).
func TestQueueDefaultNowDDL(t *testing.T) {
	s := enqueueSchema("Task")
	s.Scalars["Temporal.DateTime"] = &ir.ScalarDef{Name: "Temporal.DateTime", LanguagePrimitive: ir.LanguageString, TypeMappings: map[string]string{"sql": "TIMESTAMPTZ"}}
	s.Scalars["Temporal.Date"] = &ir.ScalarDef{Name: "Temporal.Date", LanguagePrimitive: ir.LanguageString, TypeMappings: map[string]string{"sql": "DATE"}}
	s.Scalars["Temporal.Time"] = &ir.ScalarDef{Name: "Temporal.Time", LanguagePrimitive: ir.LanguageString, TypeMappings: map[string]string{"sql": "TIME"}}
	now := "now"
	s.Types["TaskGone"].Fields = append(s.Types["TaskGone"].Fields,
		&ir.FieldDef{Name: "at", TypeRef: ir.TypeRef{Name: "Temporal.DateTime"}, Required: true, Default: &now},
		&ir.FieldDef{Name: "on", TypeRef: ir.TypeRef{Name: "Temporal.Date"}, Required: true, Default: &now},
		&ir.FieldDef{Name: "clock", TypeRef: ir.TypeRef{Name: "Temporal.Time"}, Required: true, Default: &now},
	)
	out, err := Generate(s, Options{SchemaName: "tasks-db"})
	if err != nil {
		t.Fatal(err)
	}
	e := out.EnqueueTriggers[0]
	if strings.Join(e.Columns, ",") != "task_id,title" {
		t.Errorf("the trigger insert sets %v, want task_id,title", e.Columns)
	}
	wantDefaults := map[string]string{
		"at":    "CURRENT_TIMESTAMP",
		"on":    "CURRENT_DATE",
		"clock": "CURRENT_TIME",
	}
	found := map[string]string{}
	for _, table := range out.Tables {
		if table.Name != "task_gone_queue" {
			continue
		}
		for _, c := range table.Columns {
			if _, ok := wantDefaults[c.Name]; ok {
				found[c.Name] = c.DefaultValue
			}
		}
	}
	for col, want := range wantDefaults {
		if got := found[col]; got != want {
			t.Errorf("queue column %s default = %q, want %q", col, got, want)
		}
	}
}

// throughSchema is a table of tasks, each of a project, whose inserts and
// updates enqueue TaskSeen with the task's id and the value code names,
// project.code: a value read through the task's relation to its project,
// as a version graph's release reads its commit's sequence (D138).
func throughSchema(code string) *ir.Schema {
	s := ir.NewSchema("tasks-db", ir.SchemaKindDB)
	s.Types["Project"] = &ir.TypeDef{Name: "Project", Role: ir.RoleDBTable, Fields: []*ir.FieldDef{
		{Name: "code", TypeRef: ir.TypeRef{Name: "string"}},
	}}
	s.Types["Task"] = &ir.TypeDef{Name: "Task", Role: ir.RoleDBTable, Fields: []*ir.FieldDef{
		{Name: "title", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
		{Name: "project", TypeRef: ir.TypeRef{Name: "Project"}, Required: true},
	}, EnqueueOnChange: []*ir.EnqueueOnChange{{
		Queue:    "TaskSeen",
		On:       []string{ir.EnqueueOnInsert, ir.EnqueueOnUpdate},
		Message:  map[string]string{"taskId": "id", "code": code},
		Backfill: true,
	}}}
	s.Types["TaskSeen"] = &ir.TypeDef{Name: "TaskSeen", Role: ir.RoleEmbeddedStruct, Queue: &ir.QueueDef{}, Fields: []*ir.FieldDef{
		{Name: "taskId", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true},
		{Name: "code", TypeRef: ir.TypeRef{Name: "string"}},
	}}
	s.Scalars["Identity.UUID"] = &ir.ScalarDef{Name: "Identity.UUID", LanguagePrimitive: ir.LanguageString, TypeMappings: map[string]string{"sql": "UUID"}}
	return s
}

// TestEnqueueTriggerReadsAFieldThroughARelation: a message's value of
// <relation>.<field> is the related row's column, which the insert reads
// with a subquery on the row's key column, on Postgres, on SQLite and in
// the backfill; a path through a field that is no relation to a table,
// and one to a field the related table has no column of, is refused,
// naming it.
func TestEnqueueTriggerReadsAFieldThroughARelation(t *testing.T) {
	out, err := Generate(throughSchema("project.code"), Options{SchemaName: "tasks-db"})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.EnqueueTriggers) != 1 {
		t.Fatalf("EnqueueTriggers = %+v", out.EnqueueTriggers)
	}
	e := out.EnqueueTriggers[0]
	pg := e.FunctionSQL()
	if want := "INSERT INTO task_seen_queue (task_id, code) VALUES (NEW.id, (SELECT code FROM project WHERE id OPERATOR(pg_catalog.=) NEW.project_id));"; !strings.Contains(pg, want) {
		t.Errorf("the function lacks\n%s\nin\n%s", want, pg)
	}
	if !strings.HasSuffix(pg, pgDefinerTail) || !strings.Contains(pg, pgDefinerPath) {
		t.Errorf("the function is not created with its owner's rights on a search_path that ends at pg_temp:\n%s", pg)
	}
	quote := func(s string) string { return `"` + s + `"` }
	sqlite := e.SQLiteTriggers(quote)
	if want := `INSERT INTO "task_seen_queue" ("task_id", "code") VALUES (NEW."id", (SELECT "code" FROM "project" WHERE "id" = NEW."project_id"));`; len(sqlite) != 2 || !strings.Contains(sqlite[0].Definition, want) {
		t.Errorf("the SQLite triggers lack\n%s\nin\n%+v", want, sqlite)
	}
	if backfill, want := e.BackfillSQL(), "SELECT src.id, (SELECT code FROM project WHERE id OPERATOR(pg_catalog.=) src.project_id)\nFROM task AS src"; !strings.Contains(backfill, want) {
		t.Errorf("the backfill lacks\n%s\nin\n%s", want, backfill)
	}

	for path, want := range map[string]string{
		"title.code":   "the message reads title.code, and title is no to-one relation of Task to a table",
		"project.name": "the message reads project.name, and Project has no column of field name",
	} {
		if _, err := Generate(throughSchema(path), Options{SchemaName: "tasks-db"}); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("Generate with %s = %v, want %q", path, err, want)
		}
	}
}

func TestEnqueueTriggerExtendedWhenAndDelaySeconds(t *testing.T) {
	schema := ir.NewSchema("orders-db", ir.SchemaKindDB)
	schema.Types["OrderQueued"] = &ir.TypeDef{
		Name:   "OrderQueued",
		Role:   ir.RoleEmbeddedStruct,
		Queue:  &ir.QueueDef{Key: "orderId", OnDuplicate: "replace"},
		Fields: []*ir.FieldDef{{Name: "orderId", TypeRef: ir.TypeRef{Name: "string"}, Required: true}},
	}
	schema.Types["Order"] = &ir.TypeDef{
		Name: "Order",
		Role: ir.RoleDBTable,
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: ir.TypeRef{Name: "string"}, Required: true, Key: true},
			{Name: "status", TypeRef: ir.TypeRef{Name: "string"}},
			{Name: "tier", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
			{Name: "amount", TypeRef: ir.TypeRef{Name: "number"}, Required: true},
		},
		EnqueueOnChange: []*ir.EnqueueOnChange{{
			Queue:        "OrderQueued",
			On:           []string{"insert", "update"},
			DelaySeconds: 45,
			When: []*ir.EnqueueCondition{
				{Field: "status", NotEquals: "cancelled"},
				{Field: "tier", In: []any{"pro", "enterprise"}},
				{Field: "status", NotIn: []any{"archived", "deleted"}},
				{Field: "amount", Gt: 10.0},
				{Field: "amount", Lte: 500.0},
			},
			Message: map[string]string{"orderId": "id"},
		}},
	}

	out, err := Generate(schema, Options{SchemaName: "orders-db"})
	if err != nil {
		t.Fatal(err)
	}
	if len(out.EnqueueTriggers) != 1 {
		t.Fatalf("EnqueueTriggers = %d, want 1", len(out.EnqueueTriggers))
	}
	e := out.EnqueueTriggers[0]

	// Postgres trigger WHEN & function SQL with due_at delay.
	whenSQL := e.WhenSQL()
	for _, want := range []string{
		"status IS DISTINCT FROM 'cancelled'",
		"tier IN ('pro', 'enterprise')",
		"(status IS NULL OR status NOT IN ('archived', 'deleted'))",
		"amount > 10",
		"amount <= 500",
	} {
		if !strings.Contains(whenSQL, want) {
			t.Errorf("WhenSQL missing %q:\n%s", want, whenSQL)
		}
	}
	pgFn := e.FunctionSQL()
	for _, want := range []string{
		"IF NEW.status IS DISTINCT FROM 'cancelled' AND (NEW.tier OPERATOR(pg_catalog.=) 'pro' OR NEW.tier OPERATOR(pg_catalog.=) 'enterprise') AND (NEW.status IS NULL OR NOT (NEW.status OPERATOR(pg_catalog.=) 'archived' OR NEW.status OPERATOR(pg_catalog.=) 'deleted')) AND NEW.amount OPERATOR(pg_catalog.>) 10 AND NEW.amount OPERATOR(pg_catalog.<=) 500 THEN",
		"INSERT INTO order_queued_queue (order_id, due_at) VALUES (NEW.id, pg_catalog.clock_timestamp() OPERATOR(pg_catalog.+) pg_catalog.make_interval(secs => 45))",
	} {
		if !strings.Contains(pgFn, want) {
			t.Errorf("FunctionSQL missing %q:\n%s", want, pgFn)
		}
	}

	// SQLite triggers with IS NOT and strftime delay.
	quote := func(s string) string { return `"` + s + `"` }
	sqlite := e.SQLiteTriggers(quote)
	if len(sqlite) != 2 {
		t.Fatalf("SQLiteTriggers = %d, want 2", len(sqlite))
	}
	for _, want := range []string{
		`NEW."status" IS NOT 'cancelled'`,
		`NEW."tier" IN ('pro', 'enterprise')`,
		`(NEW."status" IS NULL OR NEW."status" NOT IN ('archived', 'deleted'))`,
		`NEW."amount" > 10`,
		`NEW."amount" <= 500`,
		`INSERT INTO "order_queued_queue" ("order_id", "due_at") VALUES (NEW."id", strftime('%Y-%m-%dT%H:%M:%fZ', 'now', '+45 seconds'))`,
	} {
		if !strings.Contains(sqlite[0].Definition, want) {
			t.Errorf("SQLite trigger missing %q:\n%s", want, sqlite[0].Definition)
		}
	}

	// Backfill SQL includes extended WHERE predicates and delayed due_at.
	backfill := e.BackfillSQL()
	for _, want := range []string{
		"INSERT INTO order_queued_queue (order_id, due_at)",
		"pg_catalog.clock_timestamp() OPERATOR(pg_catalog.+) pg_catalog.make_interval(secs => 45)",
		"src.status IS DISTINCT FROM 'cancelled'",
		"(src.status IS NULL OR src.status NOT IN ('archived', 'deleted'))",
	} {
		if !strings.Contains(backfill, want) {
			t.Errorf("BackfillSQL missing %q:\n%s", want, backfill)
		}
	}
}
