package tsrestgen

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/goldentest"
	"github.com/parable-work/superschematic/internal/loader/behaviorops"
	"github.com/parable-work/superschematic/internal/loader/verify"
	"github.com/parable-work/superschematic/internal/pgtest"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
)

// eventSinksAPI is the API over fixture-schedules-db's Problem whose
// behavior worker, ProblemWakeUps, takes the events its wake-ups emit by
// the sinks its schema declares (#1096) and no method of the project's:
// each run is reported told through the operation
// ProblemActions.schedulesReportRun, as the worker, and then handed to the
// host sink wake with a ProblemWoke.
const eventSinksAPI = "fixture-event-sinks-api"

// eventSinksFixture is fixture-event-sinks-api with its database,
// fixture-schedules-db, and apigen's endpoints for it, read with one
// registry.
func eventSinksFixture(t *testing.T) apiFixture {
	t.Helper()
	reg := registry.New(naming.Default())
	db, err := loader.LoadService(filepath.Join(fixturesDir, schedulesDB), loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load %s: %v", schedulesDB, err)
	}
	schema, err := loader.LoadService(filepath.Join(fixturesDir, eventSinksAPI), loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load %s: %v", eventSinksAPI, err)
	}
	deps := map[string]*ir.Schema{schedulesDB: db}
	endpoints, err := apigen.Generate(schema, apigen.Options{
		Provider:       sessionauth.Provider{},
		SchemaName:     eventSinksAPI,
		Dependencies:   deps,
		Clock:          fixedClock,
		ToolInvocation: reg.ToolInvocationPolicy(),
	})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}
	return apiFixture{name: eventSinksAPI, schema: schema, deps: deps, endpoints: endpoints, registry: reg, mcp: true, depsInfo: schedulesDeps}
}

// generateEventSinksFixture generates the package for
// fixture-event-sinks-api, its Deps set.
func generateEventSinksFixture(t *testing.T) *APIOutput {
	t.Helper()
	output := generateBehavior(t, eventSinksFixture(t))
	if err := output.SetDeps(schedulesDeps); err != nil {
		t.Fatalf("SetDeps: %v", err)
	}
	return output
}

// TestWriteAPIGoldenEventSinks pins the package for
// fixture-event-sinks-api: event-sinks.ts holds ProblemWakeUps' descriptors
// and the payload of its host sink; behavior-workers.ts's dispatcher hands
// the event run to them; deps.ts declares no Workers, since the worker's
// one event has sinks, and the type of the implementation's
// createEventSinks; and the scaffold stubs it. Regenerate with
// go test ./internal/generator/tsrestgen -run TestWriteAPIGoldenEventSinks -update
func TestWriteAPIGoldenEventSinks(t *testing.T) {
	output := generateEventSinksFixture(t)
	checkGolden(t, output, eventSinksAPI)
	dir := t.TempDir()
	if err := WriteAPI(output, dir); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{BehaviorWorkersFile, EventSinksFile} {
		got, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		golden := filepath.Join("testdata", "golden", eventSinksAPI, name)
		if goldentest.Updating() {
			if err := os.WriteFile(golden, got, 0o644); err != nil {
				t.Fatal(err)
			}
			continue
		}
		if want, err := os.ReadFile(golden); err != nil || string(got) != string(want) {
			t.Errorf("%s differs from golden (run with -update to accept): %v", name, err)
		}
	}
}

// TestGenerateEventSinks: the worker's one event has sinks, so the package
// hands it to no Workers method: Workers is not declared, the queues
// function takes the host's dispatcher in its place, and the descriptors
// list the event's operation before its host sink, whatever order the
// schema wrote them in, each value by name.
func TestGenerateEventSinks(t *testing.T) {
	output := generateEventSinksFixture(t)
	if !output.HasEventSinks() || !output.HasHostSinks() || output.HasWorkers() || output.HasWorkerBehaviorEvents() {
		t.Errorf("HasEventSinks %t, HasHostSinks %t, HasWorkers %t, HasWorkerBehaviorEvents %t", output.HasEventSinks(), output.HasHostSinks(), output.HasWorkers(), output.HasWorkerBehaviorEvents())
	}
	workers := output.SinkWorkers()
	if len(workers) != 1 {
		t.Fatalf("sink workers = %d, want ProblemWakeUps alone", len(workers))
	}
	w := workers[0]
	if w.Name != "ProblemWakeUps" || !w.Emits() || w.NeedsWorkers() || !w.HasSinks() || !w.HasHostSinks() || !w.TakesSignal() || !w.KeyUUID || w.SinksConst() != "problemWakeUpsEventSinks" || len(w.Events()) != 0 {
		t.Errorf("ProblemWakeUps = %+v", w)
	}
	if hosts := output.HostSinks(); len(hosts) != 1 || hosts[0] != (apigen.HostSinkInfo{Name: "wake", Payload: "ProblemWoke"}) {
		t.Errorf("host sinks = %+v", hosts)
	}
	bindings := w.SinkBindings()
	if len(bindings) != 1 || bindings[0].Use != "Schedules" || bindings[0].Kind != "run" || len(bindings[0].Sinks) != 2 {
		t.Fatalf("bindings = %+v", bindings)
	}
	wantOperation := "{ target: 'operation', name: 'ProblemActions.schedulesReportRun', repository: 'problem', member: 'schedules', operation: 'reportRun', key: { from: 'key' }, params: { attempt: { from: 'payload', field: 'attempt' }, name: { from: 'payload', field: 'name' }, outcome: { constant: 'told' }, run: { from: 'payload', field: 'run' } } }"
	wantHost := "{ target: 'host', sink: 'wake', payloadType: 'ProblemWoke', payload: { event: { from: 'id' }, firedAt: { from: 'payload', field: 'firedAt' }, kind: { from: 'payload', field: 'kind' }, nextAt: { from: 'payload', field: 'nextAt', optional: true }, problem: { from: 'key' }, run: { from: 'payload', field: 'run' }, schedule: { from: 'payload', field: 'name' }, source: { constant: 'schedules' } } }"
	if bindings[0].Sinks[0] != wantOperation {
		t.Errorf("the operation sink = %s\nwant %s", bindings[0].Sinks[0], wantOperation)
	}
	if bindings[0].Sinks[1] != wantHost {
		t.Errorf("the host sink = %s\nwant %s", bindings[0].Sinks[1], wantHost)
	}

	dir := t.TempDir()
	if err := WriteAPI(output, dir); err != nil {
		t.Fatal(err)
	}
	for file, wants := range map[string][]string{
		"index.ts": {"export * from './event-sinks';"},
		"deps.ts": {
			"import type { EventSinks } from './event-sinks';",
			"export type EventSinksConstructor = (deps: Deps) => EventSinks | Promise<EventSinks>;",
		},
		EventSinksFile: {
			"import type { ProblemWoke } from '@schemas/fixture-event-sinks-api-types/types';",
			"  'wake': ProblemWoke;",
			"export type EventSinks = EventSinkDispatcher<EventSinkPayloads>;",
			"export const problemWakeUpsEventSinks = {",
			"  keyUuid: true,",
			"  caller: { subject: 'fixture-event-sinks-api/ProblemWakeUps', permissions: ['problems.schedule'] },",
			"} as const satisfies EventSinkDescriptors;",
		},
		BehaviorWorkersFile: {
			"export function problemWakeUpsQueues(pool: Pool, orm: FixtureSchedulesDbOrm, sinks: EventSinks, logger?: Logger, telemetry?: WorkerTelemetry): WorkerQueue[] {",
			"() => problemWakeUpsEvent(sinks, tx as FixtureSchedulesDbTx, claim.message, claim, signal)",
			"return dispatchEventSinks(problemWakeUpsEventSinks, tx, { id: claim.id, attempt: claim.attempt, tenantId: claim.tenantId, message }, { dispatcher: sinks, signal });",
		},
	} {
		text, err := os.ReadFile(filepath.Join(dir, file))
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range wants {
			if !strings.Contains(string(text), want) {
				t.Errorf("%s has no %s", file, want)
			}
		}
	}
	deps, err := os.ReadFile(filepath.Join(dir, "deps.ts"))
	if err != nil {
		t.Fatal(err)
	}
	for _, absent := range []string{"export interface Workers", "WorkersConstructor", "problemWakeUpsSchedulesRun"} {
		if strings.Contains(string(deps), absent) {
			t.Errorf("deps.ts declares %s, and the worker's one event has sinks", absent)
		}
	}
}

// TestNoSinksNoEventSinksFile: an API that declares no sink has no
// event-sinks.ts, and one an earlier build wrote is removed.
func TestNoSinksNoEventSinksFile(t *testing.T) {
	output := generateSchedulesFixture(t)
	if output.HasEventSinks() || output.HasHostSinks() {
		t.Fatalf("fixture-schedules-api HasEventSinks %t, HasHostSinks %t", output.HasEventSinks(), output.HasHostSinks())
	}
	dir := t.TempDir()
	stale := filepath.Join(dir, EventSinksFile)
	if err := os.WriteFile(stale, []byte("// stale\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := WriteAPI(output, dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Errorf("%s is still there: %v", EventSinksFile, err)
	}
}

// TestUnresolvedSinksAreRefused: a sink the loader did not resolve is no
// sink a worker may run, and none it may leave out either. An API whose
// worker declares sinks without what the loader resolved them to, as one
// loaded without its database is, is refused: its worker would hand the
// event to a Workers method as if the schema declared no sink.
func TestUnresolvedSinksAreRefused(t *testing.T) {
	fixture := eventSinksFixture(t)
	fixture.schema.Worker("ProblemWakeUps").BoundSinks = nil
	_, err := Generate(fixture.schema, fixture.endpoints, Options{SchemaName: fixture.name, Dependencies: fixture.deps, Clock: fixedClock, MCP: fixture.mcp})
	want := "tsrestgen: worker ProblemWakeUps of fixture-event-sinks-api declares 2 event sinks, and the loader resolved 0: load the API with its database, which holds each sink to the schema before a worker runs it (#1096)"
	if err == nil || err.Error() != want {
		t.Fatalf("Generate = %v\nwant %s", err, want)
	}
}

// eventSinksCheck is the file tsc checks the package for
// fixture-event-sinks-api against beside it: the worker's queues are built
// over a pool, the repositories and the host's dispatcher, whose handler
// of wake takes a ProblemWoke; the descriptors are EventSinkDescriptors,
// which a worker runs with the runtime's eventSinkQueue and no more; a
// handler of a sink the schema does not name, and a dispatcher without
// wake's, do not type-check; and the package declares no Workers.
const eventSinksCheck = `import type { Pool } from 'pg';
import { postgresQueue } from '@superschematic/http-runtime/postgres';
import { eventSinkDispatcher, eventSinkQueue, type EventSinkDescriptors } from '@superschematic/http-runtime/event-sinks';
import type { WorkerQueue } from '@superschematic/http-runtime/worker';
import type { FixtureSchedulesDbOrm } from '@schemas/fixture-schedules-db-types/orm';
import { problemEventQueue } from '@schemas/fixture-schedules-db-types/queues';
import type { ProblemWoke } from '@schemas/fixture-event-sinks-api-types/types';
import * as api from './index';
import { problemWakeUpsEventSinks, problemWakeUpsQueues, type EventSinkPayloads, type EventSinks, type EventSinksConstructor } from './index';

declare const orm: FixtureSchedulesDbOrm;
declare const pool: Pool;

export const sinks: EventSinks = eventSinkDispatcher<EventSinkPayloads>({
  async wake(delivery) {
    const woke: ProblemWoke = delivery.payload;
    const id: string = delivery.eventId;
    void [woke, id];
  },
});
export const queues: WorkerQueue[] = problemWakeUpsQueues(pool, orm, sinks);
export const descriptors: EventSinkDescriptors = problemWakeUpsEventSinks;
export const generic: WorkerQueue = eventSinkQueue(postgresQueue(pool, problemEventQueue), orm, problemWakeUpsEventSinks, { dispatcher: sinks });
export const construct: EventSinksConstructor = () => sinks;
// @ts-expect-error the host's dispatcher is the queues' third argument.
export const without: WorkerQueue[] = problemWakeUpsQueues(pool, orm);
// @ts-expect-error a dispatcher has a handler of wake.
export const none = eventSinkDispatcher<EventSinkPayloads>({});
// @ts-expect-error the schema names no host sink page.
export const other = eventSinkDispatcher<EventSinkPayloads>({ async wake() {}, async page() {} });
// @ts-expect-error the worker's one event has sinks, so the package declares no Workers.
export type NoWorkers = api.Workers;
`

// TestGeneratedEventSinksAPICompiles type-checks the package for
// fixture-event-sinks-api against its type packages, fixture-schedules-db's
// repositories and queues, the real runtime and Hono, with
// eventSinksCheck, and its scaffolded implementation, whose
// createEventSinks is an EventSinksConstructor.
func TestGeneratedEventSinksAPICompiles(t *testing.T) {
	tree := materializeAPI(t, eventSinksFixture(t))
	if err := os.WriteFile(filepath.Join(tree.apiDir, "event-sinks.check.ts"), []byte(eventSinksCheck), 0o644); err != nil {
		t.Fatal(err)
	}
	tree.typeCheck(t)
}

// mixedSinksFixture is fixture-recurrence-api, whose worker FilingDeadlines
// hands four events of Filing's Recurrence to the API's Workers, with a
// sink bound to one of them, missed, as its schema would declare it: the
// host sink missed-filing, handed the event's own payload type. The sink
// is held to the schema and resolved as the loader does both.
func mixedSinksFixture(t *testing.T) apiFixture {
	t.Helper()
	fixture := recurrenceFixture(t)
	worker := fixture.schema.Worker("FilingDeadlines")
	if worker == nil || len(worker.Events) != 4 {
		t.Fatalf("FilingDeadlines = %+v", worker)
	}
	worker.BehaviorWorker.Sinks = []*ir.EventSink{{
		Use: "Recurrence", Kind: "missed", Host: "missed-filing", Payload: "FilingRecurrenceMissedPayload",
		Map: map[string]string{"key": "payload.key", "due": "payload.due", "dueAt": "payload.dueAt", "overdueAt": "payload.overdueAt"},
	}}
	db := fixture.deps[recurrenceDB]
	if err := verify.CheckEventSinks(fixture.schema, verify.Input{Database: db, Registry: fixture.registry}).Err(); err != nil {
		t.Fatalf("the sink: %v", err)
	}
	if err := behaviorops.BindEventSinks(fixture.schema, db); err != nil {
		t.Fatal(err)
	}
	return fixture
}

// TestGenerateSinksBesideWorkers: a schema may bind sinks to some of a
// worker's events and leave the rest to the implementation. The event with
// a sink is no method of Workers, which keeps a method for each of the
// others; the queues function takes both the Workers and the host's
// dispatcher; and the worker's dispatcher of an event hands the one to its
// sinks and the others to their methods. So no event has both: the build
// leaves the Workers interface no method a sink's event could reach.
func TestGenerateSinksBesideWorkers(t *testing.T) {
	fixture := mixedSinksFixture(t)
	output := generateBehavior(t, fixture)
	if err := output.SetDeps(recurrenceDeps); err != nil {
		t.Fatalf("SetDeps: %v", err)
	}
	if !output.HasEventSinks() || !output.HasHostSinks() || !output.HasWorkers() {
		t.Errorf("HasEventSinks %t, HasHostSinks %t, HasWorkers %t", output.HasEventSinks(), output.HasHostSinks(), output.HasWorkers())
	}
	var methods []string
	for _, event := range output.WorkerEvents() {
		methods = append(methods, event.TSMethod())
	}
	if got := strings.Join(methods, " "); got != "filingDeadlinesRecurrenceOpened filingDeadlinesRecurrenceReminded filingDeadlinesRecurrenceDue" {
		t.Errorf("the Workers methods = %s", got)
	}
	dir := t.TempDir()
	if err := WriteAPI(output, dir); err != nil {
		t.Fatal(err)
	}
	for file, wants := range map[string][]string{
		"deps.ts": {
			"filingDeadlinesRecurrenceDue(event: FilingRecurrenceDueEvent, tx: FixtureRecurrenceDbTx, signal: AbortSignal): Promise<void>;",
			"export type EventSinksConstructor",
			"export type WorkersConstructor",
		},
		EventSinksFile: {
			"  'missed-filing': FilingRecurrenceMissedPayload;",
			"{ target: 'host', sink: 'missed-filing', payloadType: 'FilingRecurrenceMissedPayload', payload: { due: { from: 'payload', field: 'due' }, dueAt: { from: 'payload', field: 'dueAt' }, key: { from: 'payload', field: 'key' }, overdueAt: { from: 'payload', field: 'overdueAt' } } },",
		},
		BehaviorWorkersFile: {
			"export function filingDeadlinesQueues(pool: Pool, orm: FixtureRecurrenceDbOrm, workers: Workers, sinks: EventSinks, logger?: Logger, telemetry?: WorkerTelemetry): WorkerQueue[] {",
			"() => filingDeadlinesEvent(workers, sinks, tx as FixtureRecurrenceDbTx, claim.message, claim, signal)",
			"  if (message.useId === 'Recurrence' && message.kind === 'missed') {\n    return dispatchEventSinks(filingDeadlinesEventSinks, tx, { id: claim.id, attempt: claim.attempt, tenantId: claim.tenantId, message }, { dispatcher: sinks, signal });\n  }",
			"return workers.filingDeadlinesRecurrenceDue(",
		},
	} {
		text, err := os.ReadFile(filepath.Join(dir, file))
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range wants {
			if !strings.Contains(string(text), want) {
				t.Errorf("%s has no %s", file, want)
			}
		}
	}
	for _, file := range []string{"deps.ts", BehaviorWorkersFile, filepath.Join("implementation", ImplementationFile)} {
		if file == filepath.Join("implementation", ImplementationFile) {
			if written, err := WriteImplementationScaffold(output, filepath.Join(dir, "implementation")); err != nil || !written {
				t.Fatalf("write implementation scaffold: %v, %v", written, err)
			}
		}
		text, err := os.ReadFile(filepath.Join(dir, file))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(text), "filingDeadlinesRecurrenceMissed") {
			t.Errorf("%s names filingDeadlinesRecurrenceMissed, and the event missed has a sink", file)
		}
	}
}

// mixedSinksCheck is the file tsc checks the mixed package against: the
// queues take the Workers and the host's dispatcher; Workers has the
// methods of the three events without a sink; and a Workers that also
// handles the event with one does not type-check where it is written.
const mixedSinksCheck = `import type { Pool } from 'pg';
import { eventSinkDispatcher } from '@superschematic/http-runtime/event-sinks';
import type { WorkerQueue } from '@superschematic/http-runtime/worker';
import type { FixtureRecurrenceDbOrm } from '@schemas/fixture-recurrence-db-types/orm';
import { filingDeadlinesQueues, type EventSinkPayloads, type EventSinks, type Workers } from './index';

declare const orm: FixtureRecurrenceDbOrm;
declare const pool: Pool;

export const workers: Workers = {
  async filingDeadlinesRecurrenceOpened() {},
  async filingDeadlinesRecurrenceReminded() {},
  async filingDeadlinesRecurrenceDue() {},
};
export const sinks: EventSinks = eventSinkDispatcher<EventSinkPayloads>({
  async 'missed-filing'(delivery) {
    const key: string = delivery.payload.key;
    void key;
  },
});
export const queues: WorkerQueue[] = filingDeadlinesQueues(pool, orm, workers, sinks);
export const both: Workers = {
  ...workers,
  // @ts-expect-error the event missed has a sink, so Workers has no method for it.
  async filingDeadlinesRecurrenceMissed() {},
};
`

// TestGeneratedSinksBesideWorkersCompile type-checks the mixed package
// against its type packages, the real runtime and Hono, with
// mixedSinksCheck.
func TestGeneratedSinksBesideWorkersCompile(t *testing.T) {
	tree := materializeAPI(t, mixedSinksFixture(t))
	if err := os.WriteFile(filepath.Join(tree.apiDir, "mixed-sinks.check.ts"), []byte(mixedSinksCheck), 0o644); err != nil {
		t.Fatal(err)
	}
	tree.typeCheck(t)
}

// eventSinksCases are the cases behavior_event_sinks_runtime.test.ts runs,
// by name.
var eventSinksCases = []string{
	"a run event is dispatched by its sinks: the operation reports the run told as the worker, then the host sink wake is handed its declared payload, and both commit with the event's completion",
	"a host sink that fails rolls the operation's write back with the event's completion, and the event is delivered again with the same event id",
	"a host that registers no handler for the sink fails the event by name, and nothing of it is kept",
	"an operation the behaviors' core refuses the worker fails the event before any host sink hears of it",
	"a worker built from the descriptors and the repositories alone dispatches the event",
}

// TestGeneratedEventSinksEndToEnd runs fixture-event-sinks-api's behavior
// worker under bun over fixture-schedules-db's generated repositories on
// Postgres, in a schema of its own at SUPERSCHEMATIC_RULES_TEST_DATABASE_URL
// with the database's create.sql applied: a wake-up set through the
// repository and made due with SQL fires on the worker's generated queues
// (problemWakeUpsQueues) and emits its run event, which the queues dispatch
// through the generated descriptors to the operation sink and to a host
// dispatcher of the test's own
// (testdata/behavior_event_sinks_runtime.test.ts): every case of
// eventSinksCases must pass. It skips without the database, and without
// bun unless SUPERSCHEMATIC_REQUIRE_TS_CHECKS says the gate must run.
func TestGeneratedEventSinksEndToEnd(t *testing.T) {
	dsn := os.Getenv("SUPERSCHEMATIC_RULES_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set SUPERSCHEMATIC_RULES_TEST_DATABASE_URL to run the generated TypeScript worker's event sinks against Postgres")
	}
	fixture := eventSinksFixture(t)
	tree := materializeAPI(t, fixture)
	tree.typeCheck(t)

	ddl, err := sqlgen.Generate(fixture.deps[schedulesDB], sqlgen.Options{SchemaName: schedulesDB})
	if err != nil {
		t.Fatalf("generate %s's DDL: %v", schedulesDB, err)
	}
	ddlDir := filepath.Join(tree.root, "sql", schedulesDB)
	if err := sqlgen.WriteDDL(ddl, ddlDir); err != nil {
		t.Fatalf("write %s's DDL: %v", schedulesDB, err)
	}
	createSQL := filepath.Join(ddlDir, "test-create.sql")
	pgtest.WriteCreateSQL(t, filepath.Join(ddlDir, "create.sql"), createSQL)

	testFile := tree.stage(t, "behavior_event_sinks_runtime.test.ts")
	report := filepath.Join(tree.root, "behavior_event_sinks.junit.xml")
	run := exec.Command(tree.bun, "test", testFile, "--timeout=120000", "--reporter=junit", "--reporter-outfile="+report)
	run.Dir = tree.apiDir
	run.Env = append(os.Environ(), "API_DIR="+tree.apiDir, "CREATE_SQL="+createSQL, "SUPERSCHEMATIC_RULES_TEST_DATABASE_URL="+dsn)
	out, err := run.CombinedOutput()
	if err != nil {
		t.Fatalf("behavior_event_sinks_runtime.test.ts failed: %v\n%s", err, out)
	}
	junit, err := os.ReadFile(report)
	if err != nil {
		t.Fatalf("read bun's report: %v\n%s", err, out)
	}
	cases, err := junitTestcases(junit)
	if err != nil {
		t.Fatalf("parse bun's report: %v\n%s", err, junit)
	}
	for _, name := range eventSinksCases {
		tc, ok := cases[name]
		switch {
		case !ok:
			t.Errorf("bun did not run %q:\n%s", name, junit)
		case tc.Failure != nil || tc.Skipped != nil:
			t.Errorf("%q did not pass:\n%s", name, junit)
		}
	}
	if len(cases) != len(eventSinksCases) {
		t.Errorf("bun ran %d cases, and eventSinksCases names %d:\n%s", len(cases), len(eventSinksCases), junit)
	}
	if testing.Verbose() {
		t.Logf("behavior_event_sinks_runtime.test.ts:\n%s", out)
	}
}
