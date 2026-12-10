package sqlgen

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	"github.com/parable-work/superschematic/internal/loader/notifications"
	ir "github.com/parable-work/superschematic/ir"
)

// raiseSchema is a table of tasks whose naming of an assignee raises
// task.assigned and whose move of status raises task.moved (#824), with
// the notifier's dispatch queue the triggers put the raise steps on.
func raiseSchema() *ir.Schema {
	s := ir.NewSchema("tasks-db", ir.SchemaKindDB)
	s.Scalars["Identity.UUID"] = &ir.ScalarDef{Name: "Identity.UUID", LanguagePrimitive: ir.LanguageString, TypeMappings: map[string]string{"sql": "UUID"}}
	s.Types["Task"] = &ir.TypeDef{Name: "Task", Role: ir.RoleDBTable, Fields: []*ir.FieldDef{
		{Name: "title", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
		{Name: "status", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
		{Name: "assignee", TypeRef: ir.TypeRef{Name: "Identity.UUID"}},
	}, Events: []*ir.EventDef{
		{Kind: "task.assigned", Payload: []string{"title"}, Raise: &ir.EventRaise{
			On: []string{ir.EnqueueOnInsert, ir.EnqueueOnUpdate}, Fields: []string{"assignee"},
			When: []*ir.EnqueueCondition{{Field: "assignee", NotNull: true}},
		}},
		{Kind: "task.statusMoved", Raise: &ir.EventRaise{On: []string{ir.EnqueueOnUpdate}, Fields: []string{"status"}}},
		{Kind: "task.overdue"},
	}}
	for name, part := range map[string]string{"Notice": ir.NotifierInbox, "Delivery": ir.NotifierDeliveries, "NoticeRoute": ir.NotifierRoutes} {
		s.Types[name] = &ir.TypeDef{Name: name, Role: ir.RoleDBTable, Notifier: &ir.NotifierDef{Part: part}}
	}
	s.Types["NoticeWork"] = &ir.TypeDef{Name: "NoticeWork", Role: ir.RoleEmbeddedStruct, Queue: &ir.QueueDef{}, Notifier: &ir.NotifierDef{Part: ir.NotifierDispatch}}
	notifications.Expand(s)
	return s
}

// raiseTriggers are the raise triggers of raiseSchema, by function name.
func raiseTriggers(t *testing.T) map[string]EnqueueTrigger {
	t.Helper()
	out, err := Generate(raiseSchema(), Options{SchemaName: "tasks-db"})
	if err != nil {
		t.Fatal(err)
	}
	triggers := map[string]EnqueueTrigger{}
	for _, e := range out.EnqueueTriggers {
		if e.Raise != nil {
			triggers[e.FunctionName] = e
		}
	}
	if len(triggers) != 2 {
		t.Fatalf("raise triggers = %+v, want task.assigned's and task.statusMoved's alone", out.EnqueueTriggers)
	}
	return triggers
}

// TestRaiseTriggerSQL (#824): an @event's raise is a trigger of the
// table's writes that puts a raise step on the notifier's dispatch queue,
// its event a new id, the table, the row's key as text and the kind, as JSON
// in each dialect, under the raise's fields and conditions; an event with
// no raise has none.
func TestRaiseTriggerSQL(t *testing.T) {
	triggers := raiseTriggers(t)
	assigned, moved := triggers["task_raise_task_assigned"], triggers["task_raise_task_status_moved"]
	if assigned.Queue != "NoticeWork" || assigned.Raise.Kind != "task.assigned" || moved.Raise.Kind != "task.statusMoved" {
		t.Fatalf("triggers = %+v / %+v", assigned, moved)
	}
	pg := assigned.FunctionSQL()
	for _, want := range []string{
		"CREATE OR REPLACE FUNCTION task_raise_task_assigned() RETURNS trigger AS $$",
		"  -- Raises task.assigned after a write to task: a raise step of NoticeWork (#824).",
		"  IF TG_OP OPERATOR(pg_catalog.=) 'UPDATE' AND NOT (OLD.assignee IS DISTINCT FROM NEW.assignee) THEN\n    RETURN NULL;\n  END IF;",
		"  IF NEW.assignee IS NOT NULL THEN\n    INSERT INTO notice_work_queue (step, event) VALUES ('raise', pg_catalog.jsonb_build_object('id', pg_catalog.gen_random_uuid()::pg_catalog.text, 'table', 'Task', 'key', NEW.id::pg_catalog.text, 'kind', 'task.assigned'));\n  END IF;",
	} {
		if !strings.Contains(pg, want) {
			t.Errorf("the function lacks\n%s\nin\n%s", want, pg)
		}
	}
	trigger, err := assigned.Trigger().SQL()
	if err != nil {
		t.Fatal(err)
	}
	if trigger != "CREATE TRIGGER trg_task_raise_task_assigned\n  AFTER INSERT OR UPDATE ON task\n  FOR EACH ROW EXECUTE FUNCTION task_raise_task_assigned()" {
		t.Errorf("trigger:\n%s", trigger)
	}
	quote := func(s string) string { return `"` + s + `"` }
	sqlite := assigned.SQLiteTriggers(quote)
	if len(sqlite) != 2 {
		t.Fatalf("SQLite triggers = %+v", sqlite)
	}
	want := `CREATE TRIGGER "trg_task_raise_task_assigned_update" AFTER UPDATE ON "task" FOR EACH ROW
WHEN (OLD."assignee" IS NOT NEW."assignee") AND NEW."assignee" IS NOT NULL
BEGIN
  INSERT INTO "notice_work_queue" ("step", "event") VALUES ('raise', json_object('id', ` + sqlutil.SQLiteNewUUID + `, 'table', 'Task', 'key', CAST(NEW."id" AS TEXT), 'kind', 'task.assigned'));
END`
	if got := sqlite[1].Definition; got != want {
		t.Errorf("SQLite trigger:\n%s\nwant\n%s", got, want)
	}
	if moved := moved.SQLiteTriggers(quote); len(moved) != 1 || !strings.HasPrefix(moved[0].Definition, `CREATE TRIGGER "trg_task_raise_task_status_moved_update" AFTER UPDATE ON "task" FOR EACH ROW`+"\n"+`WHEN (OLD."status" IS NOT NEW."status")`+"\n") {
		t.Errorf("task.statusMoved's SQLite triggers = %+v", moved)
	}
}

// TestRaiseTriggersRunOnSQLite (#824): on SQLite, an insert that names an
// assignee, an update that changes it and one that moves the status each
// put one raise step on the dispatch queue, and a write that changes none
// of a raise's fields, or whose row fails its conditions, puts none. It
// runs the sqlite3 shell, and skips without it.
func TestRaiseTriggersRunOnSQLite(t *testing.T) {
	sqlite3, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Skip("sqlite3 not found")
	}
	quote := func(s string) string { return `"` + s + `"` }
	var script strings.Builder
	script.WriteString(`CREATE TABLE "task" ("id" TEXT PRIMARY KEY, "title" TEXT NOT NULL, "status" TEXT NOT NULL, "assignee" TEXT);` + "\n")
	script.WriteString(`CREATE TABLE "notice_work_queue" ("id" INTEGER PRIMARY KEY, "step" TEXT NOT NULL, "event" TEXT, "notice" TEXT, "delivery" TEXT, "recipient" TEXT, "subscription" TEXT);` + "\n")
	for _, e := range raiseTriggers(t) {
		for _, trigger := range e.SQLiteTriggers(quote) {
			script.WriteString(trigger.Definition + ";\n")
		}
	}
	for _, write := range []string{
		`INSERT INTO "task" VALUES ('t-1', 'Fix valve', 'open', NULL);`,           // no assignee: nothing
		`UPDATE "task" SET "title" = 'Fix the valve' WHERE "id" = 't-1';`,         // no raise field: nothing
		`UPDATE "task" SET "assignee" = 'u-1' WHERE "id" = 't-1';`,                // task.assigned
		`UPDATE "task" SET "assignee" = 'u-1', "title" = 'x' WHERE "id" = 't-1';`, // the same assignee: nothing
		`UPDATE "task" SET "status" = 'done' WHERE "id" = 't-1';`,                 // task.statusMoved
		`UPDATE "task" SET "assignee" = NULL WHERE "id" = 't-1';`,                 // no assignee: nothing
		`INSERT INTO "task" VALUES ('t-2', 'Order parts', 'open', 'u-2');`,        // task.assigned
	} {
		script.WriteString(write + "\n")
	}
	// Each step's event, its id apart, and whether the id is a version 4
	// UUID of its own.
	script.WriteString(`SELECT "step" || ' ' || json_remove("event", '$.id') || ' ' || (json_extract("event", '$.id') GLOB '????????-????-4???-????-????????????') FROM "notice_work_queue" ORDER BY "id";` + "\n")
	script.WriteString(`SELECT count(DISTINCT json_extract("event", '$.id')) FROM "notice_work_queue";` + "\n")
	file := filepath.Join(t.TempDir(), "raise.sql")
	if err := os.WriteFile(file, []byte(script.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(sqlite3, ":memory:", ".read "+file).CombinedOutput()
	if err != nil {
		t.Fatalf("sqlite3: %v\n%s", err, out)
	}
	want := `raise {"table":"Task","key":"t-1","kind":"task.assigned"} 1
raise {"table":"Task","key":"t-1","kind":"task.statusMoved"} 1
raise {"table":"Task","key":"t-2","kind":"task.assigned"} 1
3
`
	if string(out) != want {
		t.Errorf("the dispatch queue holds\n%s\nwant\n%s", out, want)
	}
}

// TestRaiseTriggerNeedsTheDispatchQueue (#824): a raise in a schema with
// no dispatch queue is refused.
func TestRaiseTriggerNeedsTheDispatchQueue(t *testing.T) {
	s := raiseSchema()
	delete(s.Types, "NoticeWork")
	if _, err := Generate(s, Options{SchemaName: "tasks-db"}); err == nil || !strings.Contains(err.Error(), `the schema has no @notifier("dispatch") queue to put the raise step on`) {
		t.Errorf("Generate = %v, want the raise refused", err)
	}
}

// TestRaiseWithNoFieldsFiresOnceOnAnOptimisticTable: on SQLite, an
// @optimistic table's version bump is an update of its own after an
// update that leaves _version as it was, so a raise on update with no
// fields fires only on the update that moves the version. An update that
// leaves the version to the bump, and one that sets it itself as the
// repositories do, each put one raise step on the dispatch queue, not
// two. It runs the sqlite3 shell, and skips without it.
func TestRaiseWithNoFieldsFiresOnceOnAnOptimisticTable(t *testing.T) {
	sqlite3, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Skip("sqlite3 not found")
	}
	s := raiseSchema()
	task := s.Types["Task"]
	task.Optimistic = true
	task.Events = append(task.Events, &ir.EventDef{Kind: "task.changed", Raise: &ir.EventRaise{On: []string{ir.EnqueueOnUpdate}}})
	out, err := Generate(s, Options{SchemaName: "tasks-db"})
	if err != nil {
		t.Fatal(err)
	}
	quote := func(s string) string { return `"` + s + `"` }
	var changed *EnqueueTrigger
	for i, e := range out.EnqueueTriggers {
		if e.Raise != nil && e.Raise.Kind == "task.changed" {
			changed = &out.EnqueueTriggers[i]
		}
	}
	if changed == nil || !changed.VersionBump {
		t.Fatalf("task.changed's trigger = %+v, want one that knows the table's version bump", changed)
	}
	sqlite := changed.SQLiteTriggers(quote)
	if len(sqlite) != 1 || !strings.Contains(sqlite[0].Definition, "\nWHEN NEW.\"_version\" IS NOT OLD.\"_version\"\n") {
		t.Fatalf("task.changed's SQLite triggers = %+v", sqlite)
	}
	var script strings.Builder
	script.WriteString(`CREATE TABLE "task" ("id" TEXT PRIMARY KEY, "title" TEXT NOT NULL, "status" TEXT NOT NULL, "assignee" TEXT, "_version" INTEGER NOT NULL DEFAULT 1);` + "\n")
	script.WriteString(`CREATE TABLE "notice_work_queue" ("id" INTEGER PRIMARY KEY, "step" TEXT NOT NULL, "event" TEXT, "notice" TEXT, "delivery" TEXT, "recipient" TEXT, "subscription" TEXT);` + "\n")
	// sqlmigrate's sqliteBumpTrigger, which sqlgen cannot import.
	script.WriteString(`CREATE TRIGGER "trg_task_bump_version" AFTER UPDATE ON "task" FOR EACH ROW WHEN NEW._version = OLD._version BEGIN UPDATE "task" SET _version = OLD._version + 1 WHERE rowid = NEW.rowid; END;` + "\n")
	for _, trigger := range sqlite {
		script.WriteString(trigger.Definition + ";\n")
	}
	for _, write := range []string{
		`INSERT INTO "task" VALUES ('t-1', 'Fix valve', 'open', NULL, 1);`,                     // an insert: nothing
		`UPDATE "task" SET "title" = 'Fix the valve' WHERE "id" = 't-1';`,                      // the bump moves the version: one
		`UPDATE "task" SET "status" = 'done', "_version" = "_version" + 1 WHERE "id" = 't-1';`, // the write moves it: one
	} {
		script.WriteString(write + "\n")
	}
	script.WriteString(`SELECT count(*) FROM "notice_work_queue" WHERE json_extract("event", '$.kind') = 'task.changed';` + "\n")
	script.WriteString(`SELECT "_version" FROM "task" WHERE "id" = 't-1';` + "\n")
	file := filepath.Join(t.TempDir(), "raise.sql")
	if err := os.WriteFile(file, []byte(script.String()), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := exec.Command(sqlite3, ":memory:", ".read "+file).CombinedOutput()
	if err != nil {
		t.Fatalf("sqlite3: %v\n%s", err, got)
	}
	if want := "2\n3\n"; string(got) != want {
		t.Errorf("task.changed steps and the row's version:\n%s\nwant\n%s", got, want)
	}
}
