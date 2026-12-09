package loader

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/loader/verify"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
)

// The three authoring forms an event sink is read from (#1096).
var sinkForms = []string{"ts", "json", "yaml"}

// sinkAPI is an API over fixture-schedules-db's Problem whose worker
// declares sinks, as each form writes it: ProblemActions serves Problem's
// behavior operations under set, a clause of the set; ProblemWoke is a
// type a host sink's payload may be; Notes.addNote is an operation the
// project's implementation runs; and ProblemWakeUps holds permissions and
// the sinks.
type sinkAPI struct {
	// set is the user clause of ProblemActions: "auth", or a permission
	// its routes require.
	set string
	// permissions are the worker's, a JSON list.
	permissions string
	// sinks is the worker's sinks, a JSON list, which is a TypeScript
	// array literal and a YAML flow sequence too. A host sink's payload is
	// written "@ProblemWoke", which the TypeScript form reads as the class
	// and the data forms as its name.
	sinks string
	// ts, when set, is the sinks in TypeScript alone, for what JSON
	// cannot write: a function, a call, an operator.
	ts string
	// cast writes the TypeScript form's sinks `as never`, past the
	// authoring package's types, which refuse a sink of the wrong shape
	// before the reader sees it: the reader must refuse it on its own.
	cast bool
	// raw, when set, is the whole schema file as written, in the form
	// the case names.
	raw string
}

const sinkAPIConfig = `{"name": "sink-api", "kind": "API", "dependencies": [{"name": "fixture-schedules-db", "kind": "DB"}], "outputs": {}}`

// source is the API's schema file in form.
func (a sinkAPI) source(form string) string {
	if a.raw != "" {
		return a.raw
	}
	permissions := a.permissions
	if permissions == "" {
		permissions = `["problems.schedule"]`
	}
	if form == "ts" {
		clause := "@auth"
		if a.set != "" && a.set != "auth" {
			clause = `@requirePermission(["` + a.set + `"])`
		}
		sinks := a.ts
		if sinks == "" {
			sinks = strings.ReplaceAll(a.sinks, `"@ProblemWoke"`, "ProblemWoke")
		}
		if a.cast {
			sinks += " as never"
		}
		return `import { Generic, Identity } from "superscalar";
import { HttpMethod, auth, behaviorOperations, behaviorWorker, requirePermission, rest } from "@superschematic/api";
import { Problem } from "@schemas/fixture-schedules-db";

@behaviorOperations(Problem)
` + clause + `
export abstract class ProblemActions {}

export abstract class ProblemWoke {
  problem: Identity.UUID;
  schedule: string;
  run: Generic.Int64;
  nextAt?: Generic.Int64;
}

export class Notes {
  @auth
  @rest(HttpMethod.POST, "notes")
  addNote(text: string): ProblemWoke {
    throw new Error("schema declaration only");
  }
}

void requirePermission;

@behaviorWorker(Problem, { permissions: ` + permissions + `, sinks: ` + sinks + ` })
export abstract class ProblemWakeUps {}
`
	}
	clause := `"auth": true`
	if a.set != "" && a.set != "auth" {
		clause = `"permissions": ["` + a.set + `"]`
	}
	return `{
  "imports": [{"package": "@schemas/fixture-schedules-db", "types": ["Problem"]}],
  "scalars": {
    "Generic.Int64": {"name": "Generic.Int64", "languagePrimitive": "number"},
    "Identity.UUID": {"name": "Identity.UUID", "languagePrimitive": "string"}
  },
  "types": {
    "ProblemWoke": {"name": "ProblemWoke", "role": "EmbeddedStruct", "fields": [
      {"name": "problem", "typeRef": {"name": "Identity.UUID"}, "required": true},
      {"name": "schedule", "typeRef": {"name": "string"}, "required": true},
      {"name": "run", "typeRef": {"name": "Generic.Int64"}, "required": true},
      {"name": "nextAt", "typeRef": {"name": "Generic.Int64"}}
    ]}
  },
  "operationSets": [
    {"name": "ProblemActions", "operations": [], "behaviorOperations": {"type": "Problem"}, ` + clause + `},
    {"name": "Notes", "operations": [
      {"name": "addNote", "typeRef": {"name": "ProblemWoke"}, "required": true, "httpMethod": "POST", "restPath": "notes", "auth": true,
       "arguments": [{"name": "text", "typeRef": {"name": "string"}, "required": true}]}
    ]}
  ],
  "workers": [{"name": "ProblemWakeUps", "behaviorWorker": {"type": "Problem", "permissions": ` + permissions + `, "sinks": ` + strings.ReplaceAll(a.sinks, `"@ProblemWoke"`, `"ProblemWoke"`) + `}}]
}
`
}

// sinkService writes api in form into a directory of its own and returns
// it with the option that reads db, fixture-schedules-db, as a build's
// dependency loader does. The TypeScript form resolves the authoring
// packages, the scalar library and the database's package to their
// sources.
func sinkService(t *testing.T, form string, api sinkAPI, db *ir.Schema) (string, Option) {
	t.Helper()
	load := WithDependencyLoader(func(name string) (*ir.Schema, error) {
		if db == nil || name != db.Name {
			return nil, errors.New("no such service")
		}
		return db, nil
	})
	files := map[string]string{"schema.config.json": sinkAPIConfig}
	switch form {
	case "ts":
		root := testpaths.RepoRoot(t)
		pkg := func(name string) string {
			return filepath.ToSlash(filepath.Join(root, "packages", name, "src", "index.ts"))
		}
		files["package.json"] = `{"private": true}`
		files["src/sinks.schema.ts"] = api.source(form)
		files["tsconfig.json"] = `{
  "compilerOptions": {
    "target": "ES2022", "module": "ESNext", "moduleResolution": "Bundler", "lib": ["ES2022"],
    "strict": true, "strictPropertyInitialization": false, "experimentalDecorators": true,
    "emitDecoratorMetadata": false, "skipLibCheck": true, "noEmit": true, "baseUrl": ".",
    "paths": {
      "@superschematic/api": ["` + pkg("api") + `"],
      "@superschematic/db": ["` + pkg("db") + `"],
      "@superschematic/schema": ["` + pkg("schema") + `"],
      "@superschematic/schema-config": ["` + pkg("schema-config") + `"],
      "@schemas/fixture-schedules-db": ["` + filepath.ToSlash(filepath.Join(root, filepath.FromSlash("internal/loader/tsreader/testdata/services/fixture-schedules-db/src/index.ts"))) + `"],
      "superscalar": ["` + filepath.ToSlash(filepath.Join(testpaths.Local(t).ScalarTypeScript, "src", "index.ts")) + `"]
    }
  },
  "include": ["src/**/*.ts"]
}`
	case "json":
		files["src/sinks.schema.json"] = api.source(form)
	case "yaml":
		// JSON is YAML: the YAML reader reads the same text.
		files["src/sinks.schema.yaml"] = api.source(form)
	}
	dir := filepath.Join(t.TempDir(), "sink-api")
	for rel, contents := range files {
		path := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(contents), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir, load
}

// sinkDB loads fixture-schedules-db afresh, for a case to edit.
func sinkDB(t *testing.T) *ir.Schema {
	t.Helper()
	db, err := LoadService(filepath.FromSlash(schedulesDBFixture))
	if err != nil {
		t.Fatal(err)
	}
	return db
}

// The sinks the accepting cases declare: the run event's operation, with
// each required parameter set from the payload or a constant, and its host
// sink, whose optional field takes the payload's optional one.
const (
	reportRunSink = `{"use": "Schedules", "kind": "run", "operation": "ProblemActions.schedulesReportRun", "map": {"id": "event.key", "name": "payload.name", "run": "payload.run", "attempt": "payload.attempt"}, "constants": {"outcome": "told"}}`
	wakeSink      = `{"use": "Schedules", "kind": "run", "host": "wake", "payload": "@ProblemWoke", "map": {"problem": "event.key", "schedule": "payload.name", "run": "payload.run", "nextAt": "payload.nextAt"}}`
)

// TestEventSinksLoadInEveryForm (#1096): a worker's sinks load from
// TypeScript, JSON and YAML to the same thing: the sinks as declared, and
// what the loader resolved them to, the event's operation before its host
// sink, each value by name; and the event is no longer one the worker hands
// to a Workers method alone, since its sinks take it.
func TestEventSinksLoadInEveryForm(t *testing.T) {
	for _, form := range sinkForms {
		t.Run(form, func(t *testing.T) {
			// The host sink is declared first, and runs second.
			dir, load := sinkService(t, form, sinkAPI{sinks: "[" + wakeSink + ", " + reportRunSink + "]"}, sinkDB(t))
			schema, err := LoadService(dir, load)
			if err != nil {
				t.Fatal(err)
			}
			worker := schema.Worker("ProblemWakeUps")
			if worker == nil || worker.BehaviorWorker == nil {
				t.Fatalf("ProblemWakeUps = %+v", worker)
			}
			sinks := worker.BehaviorWorker.Sinks
			if len(sinks) != 2 || sinks[0].Host != "wake" || sinks[0].Payload != "ProblemWoke" || sinks[0].Map["nextAt"] != "payload.nextAt" ||
				sinks[1].Operation != "ProblemActions.schedulesReportRun" || sinks[1].Map["id"] != "event.key" || sinks[1].Constants["outcome"] != "told" {
				t.Errorf("declared sinks = %+v %+v", sinks[0], sinks[1])
			}
			bound := worker.SinksOf("Schedules", "run")
			if len(bound) != 2 || len(worker.BoundSinks) != 2 {
				t.Fatalf("bound sinks = %+v", worker.BoundSinks)
			}
			op := bound[0].Operation
			if op == nil || op.Set != "ProblemActions" || op.Name != "schedulesReportRun" || op.Type != "Problem" || op.Use != "Schedules" || op.Member != "schedules" || op.Operation != "reportRun" {
				t.Fatalf("the operation sink = %+v", op)
			}
			if op.Key == nil || *op.Key != (ir.EventSinkValue{Name: "id", From: ir.EventSinkFromKey}) {
				t.Errorf("its key = %+v", op.Key)
			}
			wantParams := []ir.EventSinkValue{
				{Name: "attempt", From: ir.EventSinkFromPayload, Field: "attempt"},
				{Name: "name", From: ir.EventSinkFromPayload, Field: "name"},
				{Name: "outcome", Constant: "told"},
				{Name: "run", From: ir.EventSinkFromPayload, Field: "run"},
			}
			if len(op.Params) != len(wantParams) {
				t.Fatalf("its params = %+v", op.Params)
			}
			for i, want := range wantParams {
				if op.Params[i] != want {
					t.Errorf("param %d = %+v, want %+v", i, op.Params[i], want)
				}
			}
			host := bound[1].Host
			if host == nil || host.Name != "wake" || host.Payload != "ProblemWoke" || len(host.Fields) != 4 {
				t.Fatalf("the host sink = %+v", host)
			}
			if host.Fields[0] != (ir.EventSinkValue{Name: "nextAt", From: ir.EventSinkFromPayload, Field: "nextAt", Optional: true}) || host.Fields[1] != (ir.EventSinkValue{Name: "problem", From: ir.EventSinkFromKey}) {
				t.Errorf("its fields = %+v", host.Fields)
			}
			if len(worker.Events) != 1 || worker.Events[0].Kind != "run" {
				t.Errorf("events = %+v", worker.Events)
			}
		})
	}
}

// TestEventSinkRefusals (#1096): each form refuses a sink that is no data,
// that names what the schema does not have, or that the worker may not
// run, in words that say which sink of which worker and why. A sink the
// form itself cannot read is refused where the form reads it: the
// TypeScript walk at the argument's line and column, the data forms by
// the schema file's JSON Schema or the worker's own check.
func TestEventSinkRefusals(t *testing.T) {
	const at = "ProblemWakeUps: @behaviorWorker(Problem) sinks[0] (Schedules.run)"
	for _, tc := range []struct {
		name string
		api  sinkAPI
		db   func(*ir.Schema)
		// want is what every form's refusal holds; wantTS and wantData
		// what the TypeScript form's and the data forms' hold beside it.
		want, wantTS, wantData string
		// forms are the forms the case runs in: all three unless set.
		forms []string
	}{
		{
			name: "an unknown event kind",
			api:  sinkAPI{sinks: `[{"use": "Schedules", "kind": "ran", "operation": "ProblemActions.schedulesReportRun"}]`},
			want: "ProblemWakeUps: @behaviorWorker(Problem) sinks[0] (Schedules.ran) names the event kind ran, which Problem's Schedules does not emit; its events are Schedules.run (#1096)",
		},
		{
			name: "a use that emits no events",
			api:  sinkAPI{sinks: `[{"use": "status", "kind": "transitioned", "operation": "ProblemActions.statusTransition"}]`},
			want: "ProblemWakeUps: @behaviorWorker(Problem) sinks[0] (status.transitioned) names the use status, which emits no events on Problem; its events are Schedules.run (#1096)",
		},
		{
			name: "a table whose behaviors emit no events",
			api:  sinkAPI{sinks: "[" + reportRunSink + "]"},
			db:   func(db *ir.Schema) { delete(db.Types, "ProblemEvent") },
			want: "ProblemWakeUps: @behaviorWorker(Problem) declares sinks, and Problem's behaviors emit no events: a sink takes an event of the table's event queue (#1096)",
		},
		{
			name: "an unknown operation set",
			api:  sinkAPI{sinks: `[{"use": "Schedules", "kind": "run", "operation": "TicketActions.statusTransition"}]`},
			want: at + " names the operation TicketActions.statusTransition, and sink-api declares no operation set TicketActions; its sets are ProblemActions, Notes (#1096)",
		},
		{
			name: "an unknown operation",
			api:  sinkAPI{sinks: `[{"use": "Schedules", "kind": "run", "operation": "ProblemActions.schedulesSnooze"}]`},
			want: at + " names the operation ProblemActions.schedulesSnooze, and ProblemActions has no operation schedulesSnooze; the operations of it a sink may run are schedulesSetSchedule, schedulesPauseSchedule, schedulesResumeSchedule, schedulesCancelSchedule, schedulesReportRun, statusTransition (#1096)",
		},
		{
			name:     "an operation of another schema, by its service",
			api:      sinkAPI{sinks: `[{"use": "Schedules", "kind": "run", "operation": "fixture-approvals-api/TaskActions.statusTransition"}]`},
			want:     `sinks[0] (Schedules.run): operation "fixture-approvals-api/TaskActions.statusTransition" names an operation of another schema: a sink runs an operation of its own schema, written as its set and its name joined by a dot`,
			wantTS:   "sinks.schema.ts:26:26: @behaviorWorker sinks[0]",
			wantData: "worker ProblemWakeUps: sinks[0]",
		},
		{
			name: "an operation the implementation runs",
			api:  sinkAPI{sinks: `[{"use": "Schedules", "kind": "run", "operation": "Notes.addNote", "map": {"text": "payload.name"}}]`},
			want: at + " names Notes.addNote, which the project's implementation runs: a sink runs no code of the project's; it runs an operation a @behaviorOperations set serves, through the behaviors' core (#1096)",
		},
		{
			name: "an operation that reads",
			api:  sinkAPI{sinks: `[{"use": "Schedules", "kind": "run", "operation": "ProblemActions.schedulesListSchedules", "map": {"id": "event.key"}}]`},
			want: at + " names ProblemActions.schedulesListSchedules, which reads and writes nothing: a sink runs an operation that writes (#1096)",
		},
		{
			name: "a permission the worker does not hold",
			api:  sinkAPI{set: "problems.admin", sinks: "[" + reportRunSink + "]"},
			want: at + " names ProblemActions.schedulesReportRun, which requires problems.admin, and the worker holds problems.schedule: the worker runs it as itself, so list one in @behaviorWorker's permissions (#1096)",
		},
		{
			name: "a required parameter not mapped",
			api:  sinkAPI{sinks: `[{"use": "Schedules", "kind": "run", "operation": "ProblemActions.schedulesReportRun", "map": {"id": "event.key", "name": "payload.name"}, "constants": {"outcome": "told"}}]`},
			want: at + " sets no run, which the operation ProblemActions.schedulesReportRun requires: map it from the event, or give it a constant (#1096)",
		},
		{
			name: "the key not mapped",
			api:  sinkAPI{sinks: `[{"use": "Schedules", "kind": "run", "operation": "ProblemActions.schedulesReportRun", "map": {"name": "payload.name", "run": "payload.run"}, "constants": {"outcome": "told"}}]`},
			want: at + " sets no id, which the operation ProblemActions.schedulesReportRun requires: map it from the event, or give it a constant (#1096)",
		},
		{
			name: "a parameter the operation does not have",
			api:  sinkAPI{sinks: `[{"use": "Schedules", "kind": "run", "operation": "ProblemActions.schedulesReportRun", "map": {"id": "event.key", "name": "payload.name", "run": "payload.run", "note": "payload.spec"}, "constants": {"outcome": "told"}}]`},
			want: at + " maps note, and the operation ProblemActions.schedulesReportRun has no parameter note; it has attempt, id, name, outcome, run (#1096)",
		},
		{
			name: "a payload field the event does not have",
			api:  sinkAPI{sinks: `[{"use": "Schedules", "kind": "run", "operation": "ProblemActions.schedulesReportRun", "map": {"id": "event.key", "name": "payload.title", "run": "payload.run"}, "constants": {"outcome": "told"}}]`},
			want: at + " maps name from payload.title, and the payload of Schedules.run has no field title; it has attempt, dueAt, firedAt, kind, name, nextAt, run, setAt, spec, timeZone (#1096)",
		},
		{
			name: "mismatched field types",
			api:  sinkAPI{sinks: `[{"use": "Schedules", "kind": "run", "operation": "ProblemActions.schedulesReportRun", "map": {"id": "event.key", "name": "payload.run", "run": "payload.name"}, "constants": {"outcome": "told"}}]`},
			want: at + " maps name from payload.run: name is string, and payload.run is Generic.Int64, which is not assignable to it (#1096)",
		},
		{
			name: "an optional field for a required parameter",
			api:  sinkAPI{sinks: `[{"use": "Schedules", "kind": "run", "operation": "ProblemActions.schedulesReportRun", "map": {"id": "event.key", "name": "payload.name", "run": "payload.nextAt"}, "constants": {"outcome": "told"}}]`},
			want: at + " maps run from payload.nextAt, which the event may leave out, and the operation ProblemActions.schedulesReportRun requires run: map it from a field the event always has, or give it a constant (#1096)",
		},
		{
			name: "a constant that is no value of its enum",
			api:  sinkAPI{sinks: `[{"use": "Schedules", "kind": "run", "operation": "ProblemActions.schedulesReportRun", "map": {"id": "event.key", "name": "payload.name", "run": "payload.run"}, "constants": {"outcome": "lost"}}]`},
			want: at + " sets the constant outcome to lost: outcome is ProblemSchedulesOutcome, and its values are told, resumed, held, missed (#1096)",
		},
		{
			name: "a constant of the wrong type",
			api:  sinkAPI{sinks: `[{"use": "Schedules", "kind": "run", "operation": "ProblemActions.schedulesReportRun", "map": {"id": "event.key", "name": "payload.name"}, "constants": {"outcome": "told", "run": "one"}}]`},
			want: at + " sets the constant run to one: run is Generic.Int64, and the constant is no number (#1096)",
		},
		{
			name: "two sinks with one target",
			api:  sinkAPI{sinks: "[" + reportRunSink + ", " + wakeSink + ", " + reportRunSink + "]"},
			want: "ProblemWakeUps: @behaviorWorker(Problem) sinks[2] (Schedules.run) binds the event to operation ProblemActions.schedulesReportRun, as sinks[0] does: the event would reach it twice; declare it once (#1096)",
		},
		{
			name: "two host sinks of one name",
			api:  sinkAPI{sinks: "[" + wakeSink + ", " + wakeSink + "]"},
			want: "ProblemWakeUps: @behaviorWorker(Problem) sinks[1] (Schedules.run) binds the event to host sink wake, as sinks[0] does: the event would reach it twice; declare it once (#1096)",
		},
		{
			name:     "a host sink's payload type the schema does not declare",
			api:      sinkAPI{sinks: `[{"use": "Schedules", "kind": "run", "host": "wake", "payload": "ProblemSlept", "map": {"problem": "event.key"}}]`},
			want:     at + " hands the host sink wake the type ProblemSlept, which sink-api does not declare (#1096)",
			forms:    []string{"json", "yaml"},
			wantData: "ProblemSlept",
		},
		{
			name: "a host sink's required field not mapped",
			api:  sinkAPI{sinks: `[{"use": "Schedules", "kind": "run", "host": "wake", "payload": "@ProblemWoke", "map": {"problem": "event.key", "schedule": "payload.name"}}]`},
			want: at + " sets no run, which the payload type ProblemWoke requires: map it from the event, or give it a constant (#1096)",
		},
		{
			name: "a host sink's field of another type",
			api:  sinkAPI{sinks: `[{"use": "Schedules", "kind": "run", "host": "wake", "payload": "@ProblemWoke", "map": {"problem": "event.id", "schedule": "payload.name", "run": "payload.run"}}]`},
			want: at + " maps problem from event.id: problem is Identity.UUID, and event.id is string, which is not assignable to it (#1096)",
		},
		{
			name: "a host sink's field the type does not have",
			api:  sinkAPI{sinks: `[{"use": "Schedules", "kind": "run", "host": "wake", "payload": "@ProblemWoke", "map": {"problem": "event.key", "schedule": "payload.name", "run": "payload.run", "spec": "payload.spec"}}]`},
			want: at + " maps spec, and the payload type ProblemWoke has no field spec; it has nextAt, problem, run, schedule (#1096)",
		},
		{
			name:     "a sink with both targets",
			api:      sinkAPI{cast: true, sinks: `[{"use": "Schedules", "kind": "run", "operation": "ProblemActions.schedulesReportRun", "host": "wake", "payload": "@ProblemWoke"}]`},
			want:     "sinks[0] (Schedules.run) names both operation ProblemActions.schedulesReportRun and host wake: a sink has one target; declare two sinks to reach both",
			wantTS:   "sinks.schema.ts:26:26: @behaviorWorker sinks[0]",
			wantData: "worker ProblemWakeUps: sinks[0]",
		},
		{
			name:     "a sink with no target",
			api:      sinkAPI{cast: true, sinks: `[{"use": "Schedules", "kind": "run", "map": {"id": "event.key"}}]`},
			want:     "sinks[0] (Schedules.run) names no target: give it operation, an operation of the schema as Set.operation, or host, a host sink's name",
			wantTS:   "sinks.schema.ts:26:26: @behaviorWorker sinks[0]",
			wantData: "worker ProblemWakeUps: sinks[0]",
		},
		{
			name:     "a member a sink does not have",
			api:      sinkAPI{cast: true, sinks: `[{"use": "Schedules", "kind": "run", "operation": "ProblemActions.schedulesReportRun", "handler": "reportTold"}]`},
			wantTS:   `sinks.schema.ts:26:26: @behaviorWorker sinks[0] has no member "handler"; a sink takes use, kind, operation or host, payload, map and constants`,
			wantData: "at '/workers/0/behaviorWorker/sinks/0': additional properties 'handler' not allowed",
			want:     "sinks.schema.",
		},
		// What is no data: an expression where a source is, in the words
		// of a string, which is all a data form can hold of one.
		{
			name:     "an expression for a source",
			api:      sinkAPI{sinks: `[{"use": "Schedules", "kind": "run", "operation": "ProblemActions.schedulesReportRun", "map": {"id": "event.key", "name": "payload.name + payload.spec"}}]`},
			wantTS:   `sinks.schema.ts:26:26: @behaviorWorker sinks[0] (Schedules.run): map.name is "payload.name + payload.spec", which is no source: a source is event.key, event.at, event.id or payload.<field>, one field by name; a sink holds no expression, path or code`,
			wantData: "at '/workers/0/behaviorWorker/sinks/0/map/name': 'payload.name + payload.spec' does not match pattern",
			want:     "sinks.schema.",
		},
		{
			name:     "a function's text for a source",
			api:      sinkAPI{cast: true, sinks: `[{"use": "Schedules", "kind": "run", "operation": "ProblemActions.schedulesReportRun", "map": {"id": "(event) => event.key"}}]`},
			wantTS:   `map.id is "(event) => event.key", which is no source`,
			wantData: "at '/workers/0/behaviorWorker/sinks/0/map/id': '(event) => event.key' does not match pattern",
			want:     "sinks.schema.",
		},
		{
			name:     "a path into a payload field",
			api:      sinkAPI{sinks: `[{"use": "Schedules", "kind": "run", "host": "wake", "payload": "@ProblemWoke", "map": {"schedule": "payload.name.first"}}]`},
			wantTS:   `map.schedule is "payload.name.first", which is no source`,
			wantData: "at '/workers/0/behaviorWorker/sinks/0/map/schedule': 'payload.name.first' does not match pattern",
			want:     "sinks.schema.",
		},
		{
			name:     "an object for a source",
			api:      sinkAPI{cast: true, sinks: `[{"use": "Schedules", "kind": "run", "operation": "ProblemActions.schedulesReportRun", "map": {"id": {"call": "keyOf", "args": ["event"]}}}]`},
			wantTS:   "sinks.schema.ts:26:26: @behaviorWorker sinks[0]: map.id is a source, one of event.key, event.at, event.id and payload.<field>, written as a string; a value the schema writes goes in constants",
			wantData: "at '/workers/0/behaviorWorker/sinks/0/map/id': got object, want string",
			want:     "sinks.schema.",
		},
		{
			name:     "a list for a constant",
			api:      sinkAPI{cast: true, sinks: `[{"use": "Schedules", "kind": "run", "operation": "ProblemActions.schedulesReportRun", "constants": {"outcome": ["told"]}}]`},
			wantTS:   "sinks.schema.ts:26:26: @behaviorWorker sinks[0] (Schedules.run): constants.outcome is a list; a constant is a string, a number or a boolean",
			wantData: "at '/workers/0/behaviorWorker/sinks/0/constants/outcome': 'oneOf' failed, none matched",
			want:     "sinks.schema.",
		},
		// What only TypeScript can write, and its walk refuses where it
		// is written: the walk reads literals, so a function, a call and
		// an operator never reach the sink.
		{
			name:   "an arrow function for a source",
			api:    sinkAPI{ts: `[{ use: "Schedules", kind: "run", operation: "ProblemActions.schedulesReportRun", map: { id: ((event: { key: string }) => event.key) as never } }]`},
			forms:  []string{"ts"},
			wantTS: "sinks.schema.ts:26:164: argument must be a literal: a string, a number, a boolean, null, an array or object of them, an enum member, a class",
		},
		{
			name:   "a function expression for a constant",
			api:    sinkAPI{ts: `[{ use: "Schedules", kind: "run", operation: "ProblemActions.schedulesReportRun", constants: { outcome: (function () { return "told"; }) as never } }]`},
			forms:  []string{"ts"},
			wantTS: "sinks.schema.ts:26:175: argument must be a literal: a string, a number, a boolean, null, an array or object of them, an enum member, a class",
		},
		{
			name:   "a handler method on a sink",
			api:    sinkAPI{ts: `[{ use: "Schedules", kind: "run", operation: "ProblemActions.schedulesReportRun", async handle() {} } as never]`},
			forms:  []string{"ts"},
			wantTS: "sinks.schema.ts:26:153: object arguments must use plain property assignments",
		},
		{
			name:   "a function the authoring types refuse",
			api:    sinkAPI{ts: `[{ use: "Schedules", kind: "run", operation: "ProblemActions.schedulesReportRun", map: { id: (event: { key: string }) => event.key } }]`},
			forms:  []string{"ts"},
			wantTS: "sinks.schema.ts:26:160: Type '(event: { key: string; }) => string' is not assignable to type 'EventSinkSource'.",
		},
		{
			name:   "a call for the sinks",
			api:    sinkAPI{ts: `[Object.assign({}, { use: "Schedules", kind: "run", operation: "ProblemActions.schedulesReportRun" }) as never]`},
			forms:  []string{"ts"},
			wantTS: "sinks.schema.ts:26:72: function calls are not statically evaluable (only service({...}) sentinels are)",
		},
		{
			name:   "an operator for a source",
			api:    sinkAPI{ts: `[{ use: "Schedules", kind: "run", operation: "ProblemActions.schedulesReportRun", map: { id: "event." + "key" as never } }]`},
			forms:  []string{"ts"},
			wantTS: "sinks.schema.ts:26:164: argument must be a literal; join strings with a template literal",
		},
		{
			name:   "a computed value for the operation",
			api:    sinkAPI{ts: `[{ use: "Schedules", kind: "run", operation: ["ProblemActions", "schedulesReportRun"].join(".") as never }]`},
			forms:  []string{"ts"},
			wantTS: "sinks.schema.ts:26:116: function calls are not statically evaluable (only service({...}) sentinels are)",
		},
	} {
		forms := tc.forms
		if len(forms) == 0 {
			forms = sinkForms
		}
		for _, form := range forms {
			t.Run(tc.name+"/"+form, func(t *testing.T) {
				db := sinkDB(t)
				if tc.db != nil {
					tc.db(db)
				}
				dir, load := sinkService(t, form, tc.api, db)
				_, err := LoadService(dir, load, WithWarnings(func(*verify.Diagnostic) {}))
				if err == nil {
					t.Fatalf("LoadService loaded it, want a refusal holding %q", tc.want)
				}
				wants := []string{tc.want, tc.wantData}
				if form == "ts" {
					wants = []string{tc.want, tc.wantTS}
				}
				for _, want := range wants {
					if want != "" && !strings.Contains(err.Error(), want) {
						t.Errorf("LoadService = %v\nwant a refusal holding %q", err, want)
					}
				}
			})
		}
	}
}

// TestEventSinkWarnsOfAPermissionTheCoreChecks (#1096): the permission a
// behavior's own config names is the behaviors' core's to check as the
// operation runs, so a worker that does not hold it loads with a warning,
// and the core then refuses it and the event fails.
func TestEventSinkWarnsOfAPermissionTheCoreChecks(t *testing.T) {
	for _, form := range sinkForms {
		t.Run(form, func(t *testing.T) {
			dir, load := sinkService(t, form, sinkAPI{permissions: `["problems.read"]`, sinks: "[" + reportRunSink + "]"}, sinkDB(t))
			var warnings []string
			if _, err := LoadService(dir, load, WithWarnings(func(d *verify.Diagnostic) { warnings = append(warnings, d.Msg) })); err != nil {
				t.Fatal(err)
			}
			want := "ProblemWakeUps: @behaviorWorker(Problem) sinks[0] (Schedules.run) runs ProblemActions.schedulesReportRun, whose behavior's config names the permission problems.schedule, and the worker holds problems.read: where the behaviors' core checks it, it refuses the worker and the event fails; list it in @behaviorWorker's permissions (#1096)"
			found := false
			for _, warning := range warnings {
				if warning == want {
					found = true
				}
			}
			if !found {
				t.Errorf("warnings = %q, want %q among them", warnings, want)
			}
		})
	}
}

// TestEventSinksFixtureExpands (#1096): fixture-event-sinks-api loads over
// fixture-schedules-db to the IR its golden holds: the worker's sinks as
// its schema declares them, the host sink first, and what the loader
// resolved them to, the operation first. Regenerate with:
//
//	go test ./loader -run TestEventSinksFixtureExpands -update
func TestEventSinksFixtureExpands(t *testing.T) {
	api, err := LoadService(filepath.FromSlash("../internal/loader/tsreader/testdata/services/fixture-event-sinks-api"), WithWarnings(func(*verify.Diagnostic) {}))
	if err != nil {
		t.Fatal(err)
	}
	compareExpanded(t, api, "fixture-event-sinks-api.expanded.json")
}

// TestEventSinkDocsExample (#1096): the worked example of the event sinks
// reference (docs/src/content/docs/reference/event-sinks.md), its
// TypeScript and its YAML, loads over fixture-schedules-db, which the
// page's schedules-db stands for, and the two forms declare and resolve to
// the same sinks.
func TestEventSinkDocsExample(t *testing.T) {
	page, err := os.ReadFile(filepath.Join(testpaths.RepoRoot(t), filepath.FromSlash("docs/src/content/docs/reference/event-sinks.md")))
	if err != nil {
		t.Fatal(err)
	}
	// block is the first fenced block of lang after the page's heading.
	block := func(lang string) string {
		_, example, found := strings.Cut(string(page), "## A worked example")
		if !found {
			t.Fatal("the page has no worked example")
		}
		_, body, found := strings.Cut(example, "```"+lang+"\n")
		if !found {
			t.Fatalf("the worked example has no %s block", lang)
		}
		body, _, _ = strings.Cut(body, "\n```")
		return strings.ReplaceAll(body, "@acme/schedules-db", "@schemas/fixture-schedules-db") + "\n"
	}
	workers := map[string]string{}
	for form, lang := range map[string]string{"ts": "ts", "yaml": "yaml"} {
		dir, load := sinkService(t, form, sinkAPI{raw: block(lang)}, sinkDB(t))
		schema, err := LoadService(dir, load)
		if err != nil {
			t.Fatalf("the %s example: %v", lang, err)
		}
		worker := schema.Worker("ProblemWakeUps")
		if worker == nil || len(worker.BehaviorWorker.Sinks) != 2 || len(worker.BoundSinks) != 2 || worker.BoundSinks[0].Operation == nil || worker.BoundSinks[1].Host == nil {
			t.Fatalf("the %s example's ProblemWakeUps = %+v", lang, worker)
		}
		data, err := json.Marshal(struct {
			Declared []*ir.EventSink
			Bound    []*ir.EventSinkBinding
			Payload  *ir.TypeDef
		}{worker.BehaviorWorker.Sinks, worker.BoundSinks, withoutOwner(schema.Types["ProblemWoke"])})
		if err != nil {
			t.Fatal(err)
		}
		workers[form] = string(data)
	}
	if workers["ts"] != workers["yaml"] {
		t.Errorf("the two forms differ:\nts:   %s\nyaml: %s", workers["ts"], workers["yaml"])
	}
}

// withoutOwner is td without the file that declares it and its comment,
// which differ between a schema's forms.
func withoutOwner(td *ir.TypeDef) *ir.TypeDef {
	if td == nil {
		return nil
	}
	copied := *td
	copied.Owner, copied.Comment = "", ""
	return &copied
}

// TestEventSinkTargetsTheWorkerMayNotRun (#1096): the verification pass
// refuses, on the loaded schema whatever form it came from, an operation a
// worker has no way to run or call: a @tableOperation, whose handler runs
// a route's request; a route that admits only a calling service, or that
// requires ownership; an operation set the schema imports, another
// schema's; a host sink's payload it imports; and one host sink's name
// with two payload types.
func TestEventSinkTargetsTheWorkerMayNotRun(t *testing.T) {
	const at = "ProblemWakeUps: @behaviorWorker(Problem) sinks[0] (Schedules.run)"
	reportRun := func(schema *ir.Schema) *ir.FieldDef {
		for _, set := range schema.OperationSets {
			for _, op := range set.Operations {
				if set.Name == "ProblemActions" && op.Name == "schedulesReportRun" {
					return op
				}
			}
		}
		t.Fatal("no ProblemActions.schedulesReportRun")
		return nil
	}
	for _, tc := range []struct {
		name string
		edit func(schema *ir.Schema)
		want string
	}{
		{"a table operation", func(schema *ir.Schema) {
			op := reportRun(schema)
			op.BehaviorOperation, op.TableOperation = nil, &ir.TableOperation{}
		}, at + " names ProblemActions.schedulesReportRun, a @tableOperation: its handler runs a route's request, as the caller a row's rule and audit fields name, and a worker is no such caller; a sink runs an operation a @behaviorOperations set serves (#1096)"},
		{"a route for a calling service alone", func(schema *ir.Schema) {
			reportRun(schema).ServiceCallers = &ir.ServiceCallers{Mode: ir.ServiceCallersRequire}
		}, at + " names ProblemActions.schedulesReportRun, which admits only a calling service (@requireService): the worker calls it as itself, sink-api/ProblemWakeUps, and is none (#1096)"},
		{"a route that requires ownership", func(schema *ir.Schema) {
			reportRun(schema).RequireOwnership = true
		}, at + " names ProblemActions.schedulesReportRun, which requires ownership: the worker owns no row (#1096)"},
		{"an operation set the schema imports", func(schema *ir.Schema) {
			schema.Imports = append(schema.Imports, ir.Import{Package: "@schemas/fixture-approvals-api", Types: []string{"TaskActions"}})
			schema.Worker("ProblemWakeUps").BehaviorWorker.Sinks[0].Operation = "TaskActions.statusTransition"
		}, at + " names the operation TaskActions.statusTransition, and sink-api imports TaskActions from fixture-approvals-api: a sink runs an operation of its own schema, not another's (#1096)"},
		{"a payload type the schema imports", func(schema *ir.Schema) {
			schema.Imports = append(schema.Imports, ir.Import{Package: "@schemas/fixture-approvals-api", Types: []string{"TaskAssignment"}})
			schema.Worker("ProblemWakeUps").BehaviorWorker.Sinks[0] = &ir.EventSink{Use: "Schedules", Kind: "run", Host: "wake", Payload: "TaskAssignment"}
		}, at + " hands the host sink wake the type TaskAssignment, which sink-api imports from fixture-approvals-api: a host sink's payload is a type the schema declares (#1096)"},
		{"one host sink's name with two payload types", func(schema *ir.Schema) {
			other := *schema.Types["ProblemWoke"]
			other.Name = "ProblemSlept"
			schema.Types["ProblemSlept"] = &other
			sinks := schema.Worker("ProblemWakeUps").BehaviorWorker.Sinks
			schema.Workers = append(schema.Workers, &ir.Worker{Name: "OtherWakeUps", BehaviorWorker: &ir.BehaviorWorkerConfig{Type: "Problem", Sinks: []*ir.EventSink{
				{Use: "Schedules", Kind: "run", Host: "wake", Payload: "ProblemSlept", Map: sinks[1].Map},
			}}})
		}, "OtherWakeUps: @behaviorWorker(Problem) sinks[0] (Schedules.run) hands the host sink wake the type ProblemSlept, and another sink hands it ProblemWoke: a host registers one handler for a name, of one payload type (#1096)"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := sinkDB(t)
			dir, load := sinkService(t, "json", sinkAPI{sinks: "[" + reportRunSink + ", " + wakeSink + "]"}, db)
			schema, err := LoadService(dir, load)
			if err != nil {
				t.Fatal(err)
			}
			if err := verify.CheckEventSinks(schema, verify.Input{Database: db}).Err(); err != nil {
				t.Fatalf("the schema as loaded: %v", err)
			}
			tc.edit(schema)
			err = verify.CheckEventSinks(schema, verify.Input{Database: db}).Err()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("CheckEventSinks = %v\nwant a refusal holding %q", err, tc.want)
			}
		})
	}
}

// TestEventSinkOfAnEventTheNotifierTakes (#1096): an event the database's
// notifier takes, Comments' on a database that declares one (D153), has its
// way out of the queue already, so a sink of it is refused.
func TestEventSinkOfAnEventTheNotifierTakes(t *testing.T) {
	db, err := LoadService(filepath.FromSlash("../internal/loader/tsreader/testdata/services/fixture-comments-inbox-db"))
	if err != nil {
		t.Fatal(err)
	}
	table := ""
	for name, td := range db.Types {
		for _, ref := range td.TableBehaviors() {
			if ref.Name == "Comments" && db.BehaviorQueueOf(name, ir.BehaviorQueueEvents) != nil {
				table = name
			}
		}
	}
	if table == "" {
		t.Fatal("fixture-comments-inbox-db has no table whose Comments emit events")
	}
	api := ir.NewSchema("inbox-api", ir.SchemaKindAPI)
	api.Workers = []*ir.Worker{{Name: "Inbox", BehaviorWorker: &ir.BehaviorWorkerConfig{Type: table, Sinks: []*ir.EventSink{
		{Use: "Comments", Kind: "mentioned", Host: "mention", Payload: "Mention"},
	}}}}
	err = verify.CheckEventSinks(api, verify.Input{Database: db}).Err()
	want := "Inbox: @behaviorWorker(" + table + ") sinks[0] (Comments.mentioned) takes an event of Comments, which fixture-comments-inbox-db's notifier takes (D153): an event has one way out of its queue, so drop the sink or raise it through the notifier (#1096)"
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Errorf("CheckEventSinks = %v\nwant a refusal holding %q", err, want)
	}
}
