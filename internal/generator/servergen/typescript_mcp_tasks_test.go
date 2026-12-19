package servergen_test

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/servergen"
	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/generator/tsrestgen"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/sqlmigrate"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack/stacktest"
)

// The durable MCP tasks and events fixture (#1106): ts-tasks, a TypeScript
// API whose MCP endpoint runs run_report's calls as durable tasks and
// serves report.ready and report.filed from the log, on ts-tasks-db, whose
// DB service lists sqlite first and declares @mcpTasks("tasks"), @queue()
// @mcpTasks("work"), @mcpEvents("log"), @mcpEvents("subscriptions") and
// @queue() @mcpEvents("deliveries"), and the notifier, which routes the
// DB @event report.filed that filing a Report raises; deployed by
// ts-tasks-stack with its workers RunTasks, which claims the work queue,
// Notify, the notifier's, and DeliverEvents, the deliveries'.
var tsTasksOrder = []string{"ts-tasks-db", "ts-tasks", "ts-tasks-stack"}

// tsRunTasks, tsNotify and tsDeliverEvents are the deployables of
// ts-tasks' workers RunTasks, Notify and DeliverEvents.
const (
	tsRunTasks      = "ts-tasks-run-tasks"
	tsNotify        = "ts-tasks-notify"
	tsDeliverEvents = "ts-tasks-deliver-events"
)

func loadTypeScriptTasksFixture(t *testing.T) fixture {
	t.Helper()
	reg, err := generator.Assemble(registry.DefaultNaming(), &stacktest.Extension{})
	if err != nil {
		t.Fatal(err)
	}
	f := fixture{reg: reg, schemas: map[string]*ir.Schema{}, configs: map[string]*schemaconfig.SchemaConfig{}}
	for _, name := range tsTasksOrder {
		schema, cfg, err := loader.LoadServiceWithConfig(filepath.Join(tsServicesRoot, name), loader.WithRegistry(reg))
		if err != nil {
			t.Fatalf("load %s: %v", name, err)
		}
		f.schemas[name], f.configs[name] = schema, cfg
	}
	return f
}

// TestTypeScriptDurableMCPWiring: ts-tasks' mcp.ts builds the durable task
// set over the expanded task table with the work queue, and the event set
// over the log; its server hands both to the router as options.mcp, the
// event set woken by the database's hub; and the worker of the work queue
// runs each task through the router with mcpTaskRunner, the
// implementation's createWorkers unread.
func TestTypeScriptDurableMCPWiring(t *testing.T) {
	repoRoot := t.TempDir()
	f := loadTypeScriptTasksFixture(t)
	f.build(t, repoRoot, testpaths.Local(t), tsTasksOrder...)
	out := filepath.Join(repoRoot, "schemas", "dist")
	read := func(path string) string {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	mcp := read(filepath.Join(out, "api", "ts-tasks", tsrestgen.MCPFile))
	for _, want := range []string{
		`import { mcpTaskWorkQueue, mcpEventDeliveryQueue } from '@schemas/ts-tasks-db-types/queues';`,
		`export const mcpTaskTable: McpTaskTable = { table: 'mcp_task', columns: { id: 'id', callerSubject: 'caller_subject'`,
		`return new SqlMcpTaskStore(db, { table: mcpTaskTable, work: mcpTaskWorkQueue, tools: mcpTools });`,
		`export const mcpEventLog: McpEventLogTable = { table: 'mcp_event_log', columns: { id: 'id', seq: 'seq', eventId: 'event_id'`,
		`retentionSeconds: { 'report.audited': 86400, 'report.filed': 86400, 'report.ready': 86400 },`,
		"deliveries: mcpEventDeliveryQueue,",
		"webhookPolicy: rest.webhookPolicy ?? loadWebhookPolicy(),",
		`{ name: 'report.filed', table: 'Report', kind: 'report.filed', project: row => maskSecretsReportFiled(row as unknown as ReportFiled) },`,
		"return mcpWebhookDeliverer({ ...options, db, deliveries: mcpEventDeliveryQueue, subscriptionTable: mcpEventSubscriptions, policy: options.policy ?? loadWebhookPolicy() });",
		`export const mcpEventRequirements: Readonly<Record<string, McpEventRequirement>> = { 'report.audited': { required: true, permissions: ['reports.audit'] }, 'report.filed': { required: true, permissions: ['reports.read'] } };`,
		`authorizeEvent: (caller, def, who) => permitted(caller, def, who) && (authorizeEvent?.(caller, def, who) ?? true),`,
		`callerJson: 'caller_json'`,
	} {
		if !strings.Contains(mcp, want) {
			t.Errorf("mcp.ts lacks %s:\n%s", want, mcp)
		}
	}
	main := read(filepath.Join(servergen.ServerDir(out, "ts-tasks-stack", "ts-tasks"), servergen.TypeScriptMainFile))
	for _, want := range []string{
		"tasks: tsTasksApi.mcpTaskStore(tsTasksDbDatabase)",
		"events: tsTasksApi.mcpEventStore(tsTasksDbDatabase, { fieldKeys: tsTasksConfig.TS_TASKS_FIELD_KEYS, subscriptions: tsTasksDbSubscriptions, subjects: tsTasksDeps.orm, subscriberPrincipal: tsTasksApi.mcpEventSubscribers(tsTasksImpl, tsTasksDeps), permissionMatcher: tsTasksApi.matcherOptionsOf(tsTasksImpl).permissionMatcher })",
		"attachSqliteSubscriptions(tsTasksDbDatabase, tsTasksDbSubscriptions)",
	} {
		if !strings.Contains(main, want) {
			t.Errorf("the server's main.ts lacks %s:\n%s", want, main)
		}
	}
	worker := read(filepath.Join(servergen.ServerDir(out, "ts-tasks-stack", tsRunTasks), servergen.TypeScriptMainFile))
	for _, want := range []string{
		"const mcpTasks = mcpTaskRunner({",
		"tasks: tsTasksApi.mcpTaskStore(tsTasksDbDatabase),",
		"tools: tsTasksApi.mcpBridge(tsTasksRouter),",
		"handle: (handlerSignal: AbortSignal) => telemetry.message(queue.name, claim, () => mcpTasks.handle(claim.message, handlerSignal)),",
		"prune: async limit => (await queue.prune(limit)) + (await mcpTasks.prune(limit)),",
	} {
		if !strings.Contains(worker, want) {
			t.Errorf("the worker's main.ts lacks %s:\n%s", want, worker)
		}
	}
	if strings.Contains(worker, ".createWorkers(") || strings.Contains(worker, ".attachMcp(") {
		t.Errorf("the task worker builds the implementation's workers or attaches an agent bridge:\n%s", worker)
	}
	// The notifier writes report.filed into the log as it routes it.
	runtime := read(filepath.Join(out, "api", "ts-tasks", "runtime.ts"))
	if want := "onRouted: mcpEventBridge(mcpEventStore(ormMcpSql(base.orm), { subjects: base.orm, subscriberPrincipal: options.mcpEvents?.subscriberPrincipal }), mcpEventSources),"; !strings.Contains(runtime, want) {
		t.Errorf("runtime.ts lacks %s:\n%s", want, runtime)
	}
	// Its worker narrows each webhook subscriber by the implementation's
	// mcpEventSubscriberPrincipal.
	notify := read(filepath.Join(servergen.ServerDir(out, "ts-tasks-stack", tsNotify), servergen.TypeScriptMainFile))
	if want := "return { ...own, mcpEvents: { subscriberPrincipal: tsTasksApi.mcpEventSubscribers(tsTasksImpl, tsTasksDepsBase), ...own.mcpEvents } };"; !strings.Contains(notify, want) {
		t.Errorf("the notifier's worker lacks %s:\n%s", want, notify)
	}
	// The deliveries worker POSTs each delivery through the deliverer,
	// and buries one that failed for good.
	deliver := read(filepath.Join(servergen.ServerDir(out, "ts-tasks-stack", tsDeliverEvents), servergen.TypeScriptMainFile))
	for _, want := range []string{
		"const mcpDeliveries = tsTasksApi.mcpEventDeliverer(tsTasksDbDatabase, { fieldKeys: tsTasksConfig.TS_TASKS_FIELD_KEYS });",
		"() => mcpDeliveries.handle(claim, handlerSignal)),",
		"bury: (id, token, cause) => queue.bury!(id, token, cause),",
	} {
		if !strings.Contains(deliver, want) {
			t.Errorf("the deliveries worker's main.ts lacks %s:\n%s", want, deliver)
		}
	}
	if strings.Contains(deliver, ".createWorkers(") {
		t.Errorf("the deliveries worker builds the implementation's workers:\n%s", deliver)
	}
}

// tsTasksImplementation keeps each report in Deps.db, the SQLite file:
// runReport counts a report's rows, the length of its name, and fails the
// report boom; getReport reads one back.
const tsTasksImplementation = `import { notFound } from '@superschematic/http-runtime';
import type { AuthenticatorFactory, Constructor } from '@schemas/ts-tasks-api';

// Every caller is signed in, as the user its x-user header names, a UUID
// the repositories act as, or user:guest, with the permissions its
// x-permissions header names.
export const authenticate: AuthenticatorFactory = () => async ctx => ({
  subject: ctx.headers.get('x-user') ?? 'user:guest',
  permissions: (ctx.headers.get('x-permissions') ?? '').split(',').filter(Boolean),
});

// A webhook subscriber holds reports.read now unless revoked_reader
// names it: the fan-out narrows what it subscribed with to that (#1106).
export const mcpEventSubscriberPrincipal = (deps: { readonly db: { prepare(sql: string): any } }) => async (subscriber: { readonly subject?: string }) => {
  if (subscriber.subject === undefined) return null;
  const revoked = await deps.db.prepare('SELECT 1 AS n FROM revoked_reader WHERE subject = ?1').bind(subscriber.subject).first();
  return { subject: subscriber.subject, permissions: revoked ? [] : ['reports.read'] };
};

export const create: Constructor = async deps => ({
  reports: {
    async runReport({ name }) {
      if (name === 'boom') throw new Error('the report broke');
      await deps.db.prepare('INSERT INTO report (id, rows) VALUES (?1, ?2) ON CONFLICT (id) DO UPDATE SET rows = ?2').bind(name, name.length).run();
      return { name, rows: name.length };
    },
    async getReport({ name }) {
      const row = await deps.db.prepare('SELECT id, rows FROM report WHERE id = ?1').bind(name).first<{ id: string; rows: number }>();
      if (!row) throw notFound('no report ' + name);
      return { name: row.id, rows: row.rows };
    },
    async auditReport({ name }) {
      return { name, rows: 0 };
    },
  },
});
`

// tsTasksPublish publishes report.ready to the log of the SQLite file its
// URL names, as another replica's durable event set does, and prints the
// occurrence.
const tsTasksPublish = `import { openSqlite, sqliteFile } from '@superschematic/http-runtime/sqlite';
import { sqliteMcpEventStore } from '@superschematic/http-runtime/mcp';
import { mcpEventLog, mcpEvents } from '@schemas/ts-tasks-api';

const db = openSqlite(sqliteFile(process.env.TS_TASKS_DB_DATABASE_URL!));
const store = sqliteMcpEventStore(db, { definitions: mcpEvents, log: mcpEventLog });
console.log(JSON.stringify(await store.publish('report.ready', { name: process.argv[2], rows: 5 })));
db.close();
`

// TestTypeScriptDurableMCPTasksServe: ts-tasks' server and its task worker
// run under Bun on one SQLite file (#1106). The endpoint serves the search
// tool of the database's @searchable table beside the routes' (#1268). A
// tools/call of run_report from
// a client that takes tasks answers a task, which tasks/get reports
// working; a repeat with the call's idempotencyKey answers the same task;
// a task cancelled stays cancelled. The server stops, and the worker,
// started on the file alone, runs the working tasks through the router:
// a report it writes, a report that fails a tool error, and the cancelled
// one never runs. The server, started again, answers each task's result.
// It lists report.ready, polls the occurrences another process appended to
// the log, streams them from a cursor, refuses a webhook subscription of
// an event without webhook delivery, and unsubscribes no subscription it
// does not hold.
func TestTypeScriptDurableMCPTasksServe(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}
	bun, err := exec.LookPath("bun")
	if err != nil {
		testpaths.RequireOrSkipTS(t, fmt.Sprintf("bun not available: %v", err))
	}
	paths := testpaths.Local(t)
	installTypeScriptRuntime(t, bun, paths)
	repoRoot, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := loadTypeScriptTasksFixture(t)
	f.build(t, repoRoot, paths, tsTasksOrder...)
	out := filepath.Join(repoRoot, "schemas", "dist")
	install := exec.Command(bun, "install")
	install.Dir = out
	if output, err := install.CombinedOutput(); err != nil {
		testpaths.RequireOrSkipTS(t, fmt.Sprintf("bun install failed at the output root (likely offline): %v\n%s", err, output))
	}
	tsc := filepath.Join(paths.HTTPRuntimeTypeScript, "node_modules", ".bin", "tsc")
	check := func(dir string) {
		t.Helper()
		cmd := exec.Command(tsc, "--noEmit", "-p", "tsconfig.json")
		cmd.Dir = dir
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("tsc in %s: %v\n%s", dir, err, output)
		}
	}
	impl := naming.Default().TypeScriptImplementationDir(repoRoot, "ts-tasks")
	check(impl)
	if err := os.WriteFile(filepath.Join(impl, tsrestgen.ImplementationFile), []byte(tsTasksImplementation), 0o644); err != nil {
		t.Fatal(err)
	}
	serverDir := servergen.ServerDir(out, "ts-tasks-stack", "ts-tasks")
	workerDir := servergen.ServerDir(out, "ts-tasks-stack", tsRunTasks)
	for _, dir := range []string{impl, serverDir, workerDir, servergen.ServerDir(out, "ts-tasks-stack", tsNotify), servergen.ServerDir(out, "ts-tasks-stack", tsDeliverEvents)} {
		check(dir)
	}

	file := filepath.Join(t.TempDir(), "tasks_db.sqlite")
	// The database, the field keys its subscriptions' secrets are sealed
	// with, the notifier's channel, and a webhook target policy that lets
	// 127.0.0.1 through over plain http, which the receivers listen on.
	env := []string{
		"TS_TASKS_DB_DATABASE_URL=sqlite:" + filepath.ToSlash(file),
		"TS_TASKS_FIELD_KEYS=" + base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32)),
		"CHANNEL=ts-tasks-channel",
		"MCP_WEBHOOK_ALLOW_CIDRS=127.0.0.1/32",
		"MCP_WEBHOOK_ALLOW_HTTP=true",
	}
	model, err := sqlmigrate.BuildModel(f.schemas["ts-tasks-db"], sqlgen.Options{SchemaName: "ts-tasks-db"}, sqlmigrate.SQLite)
	if err != nil {
		t.Fatal(err)
	}
	ddl, err := sqlmigrate.CreateSQL(model)
	if err != nil {
		t.Fatal(err)
	}
	liteSQL(t, bun, file)(ddl)

	server := bunServer(t, bun, serverDir, env...)
	// The search tool of ts-tasks-db's @searchable Note is served beside
	// the routes' tools, so the endpoint serves the set that holds both
	// (#1268): run_report still makes a task below.
	var toolNames []string
	listedTools, _ := server.modern(t, "tools/list", map[string]any{}, false)["tools"].([]any)
	for _, tool := range listedTools {
		name, _ := tool.(map[string]any)["name"].(string)
		toolNames = append(toolNames, name)
	}
	for _, want := range []string{"run_report", "search"} {
		if !slices.Contains(toolNames, want) {
			t.Errorf("tools/list answered %v, want %s among them", toolNames, want)
		}
	}
	call := func(name, key string) map[string]any {
		t.Helper()
		args := map[string]any{"name": name}
		if key != "" {
			args["idempotencyKey"] = key
		}
		return server.modern(t, "tools/call", map[string]any{"name": "run_report", "arguments": args}, true)
	}
	taskOf := func(result map[string]any) string {
		t.Helper()
		id, _ := result["taskId"].(string)
		if result["resultType"] != "task" || !strings.HasPrefix(id, "tsk_") || result["status"] != "working" {
			t.Fatalf("tools/call answered %v, want a working task", result)
		}
		return id
	}
	sales := taskOf(call("sales", "k1"))
	if again := taskOf(call("sales", "k1")); again != sales {
		t.Errorf("a repeat of the call with its idempotencyKey made task %s, want %s", again, sales)
	}
	boom := taskOf(call("boom", ""))
	dropped := taskOf(call("dropped", ""))
	if got := server.modern(t, "tasks/cancel", map[string]any{"taskId": dropped}, false); got["status"] != "cancelled" {
		t.Errorf("tasks/cancel answered %v", got)
	}
	if got := server.modern(t, "tasks/get", map[string]any{"taskId": sales}, false); got["status"] != "working" {
		t.Errorf("tasks/get of a task no worker ran answered %v", got)
	}
	server.stop(t)

	runTaskWorker(t, bun, workerDir, env, func() bool {
		rows := liteSQL(t, bun, file)("SELECT status FROM mcp_task WHERE status = 'working'")
		return strings.TrimSpace(rows) == "[]"
	})

	server = bunServer(t, bun, serverDir, env...)
	if got := server.modern(t, "tasks/get", map[string]any{"taskId": sales}, false); got["status"] != "completed" {
		t.Errorf("tasks/get of sales after the worker ran answered %v", got)
	}
	done := server.modern(t, "tasks/get", map[string]any{"taskId": sales}, false)
	result, _ := done["result"].(map[string]any)
	if structured, _ := result["structuredContent"].(map[string]any); structured["rows"] != float64(5) || structured["name"] != "sales" {
		t.Errorf("tasks/get of sales answered %v, want its report", done)
	}
	server.expect(t, http.MethodGet, "/api/reports/sales", http.StatusOK, `"rows":5`)
	if got := server.modern(t, "tasks/get", map[string]any{"taskId": boom}, false); got["status"] != "completed" {
		t.Errorf("tasks/get of boom answered %v", got)
	}
	if got, _ := server.modern(t, "tasks/get", map[string]any{"taskId": boom}, false)["result"].(map[string]any); got["isError"] != true {
		t.Errorf("tasks/get of boom answered %v, want a tool error", got)
	}
	if got := server.modern(t, "tasks/get", map[string]any{"taskId": dropped}, false); got["status"] != "cancelled" {
		t.Errorf("tasks/get of the cancelled task answered %v", got)
	}
	server.expect(t, http.MethodGet, "/api/reports/dropped", http.StatusNotFound)

	// Events: another process appends to the log; this server reads it.
	if err := os.WriteFile(filepath.Join(serverDir, "publish.ts"), []byte(tsTasksPublish), 0o644); err != nil {
		t.Fatal(err)
	}
	var published []map[string]any
	for _, name := range []string{"sales", "costs"} {
		cmd := exec.Command(bun, "publish.ts", name)
		cmd.Dir = serverDir
		cmd.Env = append(os.Environ(), env...)
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("publish %s: %v\n%s", name, err, output)
		}
		var occurrence map[string]any
		if err := json.Unmarshal(output, &occurrence); err != nil {
			t.Fatalf("publish %s printed %q: %v", name, output, err)
		}
		published = append(published, occurrence)
	}
	listed := server.modern(t, "events/list", map[string]any{}, false)
	if events, _ := listed["events"].([]any); len(events) != 1 || events[0].(map[string]any)["name"] != "report.ready" {
		t.Errorf("events/list to a caller without reports.audit or reports.read answered %v", listed)
	}
	// report.audited is an auditor's alone: a caller without the
	// permission neither lists it nor reads its occurrences.
	auditor := map[string]string{"x-permissions": "reports.audit,reports.read"}
	if events, _ := server.modernAs(t, "events/list", map[string]any{}, auditor)["events"].([]any); len(events) != 3 {
		t.Errorf("events/list to an auditor answered %v, want report.audited, report.filed and report.ready", events)
	}
	if page := server.modernAs(t, "events/poll", map[string]any{"name": "report.audited", "cursor": "0"}, auditor); page["cursor"] == nil {
		t.Errorf("events/poll of report.audited to an auditor answered %v", page)
	}
	for _, method := range []string{"events/poll", "events/stream"} {
		if refused := server.modernError(t, method, map[string]any{"name": "report.audited", "cursor": "0"}); !strings.Contains(refused, "Unknown event") {
			t.Errorf("%s of report.audited to a caller without reports.audit answered %s", method, refused)
		}
	}
	if head := server.modern(t, "events/poll", map[string]any{"name": "report.ready", "cursor": nil}, false); head["cursor"] != "2" {
		t.Errorf("events/poll with no cursor answered %v, want the log's head, 2", head)
	}
	page := server.modern(t, "events/poll", map[string]any{"name": "report.ready", "cursor": "0", "arguments": map[string]any{"name": "costs"}}, false)
	if events, _ := page["events"].([]any); len(events) != 1 || events[0].(map[string]any)["eventId"] != published[1]["eventId"] {
		t.Errorf("events/poll of costs answered %v, want %v", page, published[1])
	}
	if frames := server.streamEvents(t, "report.ready", "1", published[1]["eventId"].(string)); !strings.Contains(frames, published[1]["eventId"].(string)) || strings.Contains(frames, published[0]["eventId"].(string)) {
		t.Errorf("events/stream from cursor 1 sent %s", frames)
	}
	refused := server.modernError(t, "events/subscribe", map[string]any{"name": "report.ready", "callbackUrl": "https://hooks.example.com/e", "secret": "a secret of at least sixteen"})
	if !strings.Contains(refused, "does not support delivery mode") {
		t.Errorf("events/subscribe of an event without webhook delivery answered %s", refused)
	}
	if got := server.modern(t, "events/unsubscribe", map[string]any{"subscriptionId": "sub_00000000000000000000000000000000"}, false); got["unsubscribed"] != false {
		t.Errorf("events/unsubscribe of no subscription answered %v", got)
	}

	// Out of the database: report.filed, the DB @event that filing a
	// report raises, goes into the log as the notifier routes it, and out
	// to its webhook subscriptions.
	tsTasksWebhooks(t, bun, server, env, file, out, serverDir)
	server.stop(t)
}

// tsTasksSecret signs ts-tasks' webhook deliveries in the test.
const tsTasksSecret = "whsec_MfKQ9r8GKYqrTwjUPD8ILPZIo2LaLaSw"

// tsTasksVerify verifies a delivery with the runtime's Standard Webhooks
// verifier: the secret, the headers as JSON and the body.
const tsTasksVerify = `import { verifyStandardWebhook } from '@superschematic/http-runtime/mcp';

const [secret, headers, body] = process.argv.slice(2);
console.log(String(await verifyStandardWebhook(secret!, JSON.parse(headers!), body!)));
`

// hookReceiver is a webhook endpoint on 127.0.0.1 that answers status and
// keeps each POST.
type hookReceiver struct {
	*httptest.Server
	mu    sync.Mutex
	posts []hookPost
}

type hookPost struct {
	header http.Header
	body   string
}

func newHookReceiver(t *testing.T, status int) *hookReceiver {
	t.Helper()
	h := &hookReceiver{}
	h.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		h.mu.Lock()
		h.posts = append(h.posts, hookPost{header: r.Header.Clone(), body: string(body)})
		h.mu.Unlock()
		w.WriteHeader(status)
	}))
	t.Cleanup(h.Close)
	return h
}

func (h *hookReceiver) received() []hookPost {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.posts)
}

// tsTasksWebhooks: the server refuses a subscription whose callback the
// policy refuses, and takes three of report.filed: one filtered to the
// report filed, one whose endpoint answers 503, and one whose callback,
// changed in the database since, names a local host the policy refuses.
// Two reports are filed. The notifier's worker routes report.filed for
// them and for sales, which the task worker filed, writing each into the
// log, where a stream the server opened before wakes on them, and
// fanning each out to the subscriptions. The deliveries worker POSTs the
// filed report to the first endpoint, signed so the runtime's verifier
// accepts it, and moves its subscription's lastSeq; retries each 503 once
// and then holds it dead; never contacts the refused endpoint, whose
// deliveries are dead at once; and disables both failing subscriptions
// after their third dead delivery.
func tsTasksWebhooks(t *testing.T, bun string, server *started, env []string, file, out, serverDir string) {
	t.Helper()
	sql := liteSQL(t, bun, file)
	// The implementation's mcpEventSubscriberPrincipal reads who lost
	// reports.read here.
	sql("CREATE TABLE revoked_reader (subject TEXT PRIMARY KEY)")
	readsReports := map[string]string{"x-permissions": "reports.read"}
	if refused := server.modernError(t, "events/subscribe", map[string]any{"name": "report.filed", "callbackUrl": "http://10.1.2.3/hook", "secret": tsTasksSecret}, readsReports); !strings.Contains(refused, "private") {
		t.Errorf("events/subscribe of a private callback answered %s", refused)
	}
	// A user the repositories act as, who reads every report: Report
	// has no audience.
	reader := map[string]string{"x-user": "6f9619ff-8b86-4d01-b42d-00cf4fc964ff", "x-permissions": "reports.read"}
	ok := newHookReceiver(t, http.StatusNoContent)
	failing := newHookReceiver(t, http.StatusServiceUnavailable)
	refused := newHookReceiver(t, http.StatusNoContent)
	subscribe := func(url string, arguments map[string]any) string {
		t.Helper()
		params := map[string]any{"name": "report.filed", "callbackUrl": url, "secret": tsTasksSecret}
		if arguments != nil {
			params["arguments"] = arguments
		}
		id, _ := server.modernAs(t, "events/subscribe", params, reader)["subscriptionId"].(string)
		if !strings.HasPrefix(id, "sub_") {
			t.Fatalf("events/subscribe of %s answered no subscription", url)
		}
		return id
	}
	okID := subscribe(ok.URL+"/hook", map[string]any{"id": "filed"})
	subscribe(failing.URL+"/hook", nil)
	subscribe(refused.URL+"/hook", nil)
	if secrets := sql("SELECT secret FROM mcp_event_subscription"); strings.Contains(secrets, tsTasksSecret) {
		t.Errorf("a subscription's secret is kept in the clear: %s", secrets)
	}
	// callerSubject records the subscriber as JSON, as the Go server does.
	if subscribers := sql("SELECT caller_subject FROM mcp_event_subscription"); !strings.Contains(subscribers, `\"subject\":\"`+reader["x-user"]+`\",\"kind\":\"user\"`) {
		t.Errorf("the subscriptions record their subscribers as %s", subscribers)
	}
	refusedPort := strings.TrimPrefix(refused.URL, "http://127.0.0.1:")
	sql("UPDATE mcp_event_subscription SET callback_url = 'http://localhost:" + refusedPort + "/hook' WHERE callback_url LIKE '%:" + refusedPort + "/hook'")

	streamed := make(chan string, 1)
	streamErr := make(chan error, 1)
	go func() {
		frames, err := server.streamFrames("report.filed", "2", `"id":"other"`, 60*time.Second, reader)
		streamed <- frames
		streamErr <- err
	}()
	time.Sleep(500 * time.Millisecond)
	sql("INSERT INTO report (id, rows) VALUES ('filed', 5)")
	sql("INSERT INTO report (id, rows) VALUES ('other', 3)")
	filed := func() bool {
		return strings.TrimSpace(sql("SELECT COUNT(*) AS n FROM mcp_event_log WHERE name = 'report.filed'")) == `[{"n":3}]`
	}
	runTaskWorker(t, bun, servergen.ServerDir(out, "ts-tasks-stack", tsNotify), env, filed)
	frames := <-streamed
	if err := <-streamErr; err != nil {
		t.Errorf("events/stream of report.filed: %v\n%s", err, server.out.String())
	}
	for _, want := range []string{`"id":"sales"`, `"id":"filed"`, `"id":"other"`} {
		if !strings.Contains(frames, want) {
			t.Errorf("events/stream of report.filed lacks %s:\n%s", want, frames)
		}
	}
	// A caller the repositories cannot act as reads no occurrence about a
	// row.
	if page := server.modernAs(t, "events/poll", map[string]any{"name": "report.filed", "cursor": "0"}, readsReports); len(page["events"].([]any)) != 0 {
		t.Errorf("events/poll of report.filed to user:guest answered %v", page)
	}
	if page := server.modernAs(t, "events/poll", map[string]any{"name": "report.filed", "cursor": "0"}, reader); len(page["events"].([]any)) != 3 {
		t.Errorf("events/poll of report.filed to a reader answered %v", page)
	}
	if subjects := sql("SELECT subject_table, subject_key FROM mcp_event_log WHERE name = 'report.filed' ORDER BY seq"); !strings.Contains(subjects, `{"subject_table":"Report","subject_key":"filed"}`) {
		t.Errorf("the log's report.filed occurrences carry subjects %s, want each its Report", subjects)
	}
	if queued := strings.TrimSpace(sql("SELECT COUNT(*) AS n FROM mcp_event_delivery_queue")); queued != `[{"n":7}]` {
		t.Errorf("the fan-out enqueued %s deliveries, want 7: one to the filtered subscription and three to each other", queued)
	}

	settled := func() bool {
		return len(ok.received()) == 1 && len(failing.received()) == 6 &&
			strings.TrimSpace(sql("SELECT COUNT(*) AS n FROM mcp_event_delivery_queue WHERE state = 'dead'")) == `[{"n":6}]`
	}
	runTaskWorker(t, bun, servergen.ServerDir(out, "ts-tasks-stack", tsDeliverEvents), append(slices.Clone(env), "WORKER_CONCURRENCY=1"), settled)
	if got := refused.received(); len(got) != 0 {
		t.Errorf("the refused endpoint was contacted %d times", len(got))
	}
	if errors := sql("SELECT last_error FROM mcp_event_delivery_queue WHERE state = 'dead' AND last_error LIKE '%refused%'"); strings.Count(errors, "last_error") != 3 {
		t.Errorf("the refused deliveries' errors are %s, want three refusals", errors)
	}
	post := ok.received()[0]
	// The body is the Go server's: the occurrence and its subscriptionId.
	var occurrence map[string]any
	if err := json.Unmarshal([]byte(post.body), &occurrence); err != nil || occurrence["name"] != "report.filed" || !strings.HasPrefix(fmt.Sprint(occurrence["eventId"]), "evt_") || post.header.Get("webhook-id") != occurrence["eventId"] || occurrence["subscriptionId"] != okID {
		t.Errorf("the delivery posted %s with webhook-id %s", post.body, post.header.Get("webhook-id"))
	}
	if keys := slices.Sorted(maps.Keys(occurrence)); !slices.Equal(keys, []string{"cursor", "data", "eventId", "name", "subscriptionId", "timestamp"}) {
		t.Errorf("the delivery's body has members %v", keys)
	}
	if data, _ := occurrence["data"].(map[string]any); data["id"] != "filed" {
		t.Errorf("the filtered subscription received %s, want the filed report alone", post.body)
	}
	if err := os.WriteFile(filepath.Join(serverDir, "verify.ts"), []byte(tsTasksVerify), 0o644); err != nil {
		t.Fatal(err)
	}
	verify := func(secret string) string {
		t.Helper()
		headers, _ := json.Marshal(map[string]string{
			"webhook-id":        post.header.Get("webhook-id"),
			"webhook-timestamp": post.header.Get("webhook-timestamp"),
			"webhook-signature": post.header.Get("webhook-signature"),
		})
		cmd := exec.Command(bun, "verify.ts", secret, string(headers), post.body)
		cmd.Dir = serverDir
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("verify.ts: %v\n%s", err, output)
		}
		return strings.TrimSpace(string(output))
	}
	if got := verify(tsTasksSecret); got != "true" {
		t.Errorf("the runtime's verifier answered %s for the delivery's signature", got)
	}
	if got := verify("whsec_" + base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{1}, 24))); got != "false" {
		t.Errorf("the runtime's verifier answered %s for another secret", got)
	}
	cursor := fmt.Sprint(occurrence["cursor"])
	if lastSeq := sql("SELECT last_seq FROM mcp_event_subscription WHERE callback_url LIKE '%" + strings.TrimPrefix(ok.URL, "http://") + "%'"); !strings.Contains(lastSeq, `"last_seq":`+cursor) {
		t.Errorf("the delivered subscription's lastSeq is %s, want %s", lastSeq, cursor)
	}
	if disabled := strings.TrimSpace(sql("SELECT COUNT(*) AS n FROM mcp_event_subscription WHERE expires_at <= strftime('%Y-%m-%dT%H:%M:%fZ', 'now')")); disabled != `[{"n":2}]` {
		t.Errorf("%s subscriptions are disabled, want the two failing ones", disabled)
	}

	// A subscriber narrowed to what it holds now: while the reader holds
	// reports.read, a new subscription takes the next report; once the
	// implementation says it lost it, the report after goes nowhere.
	late := newHookReceiver(t, http.StatusNoContent)
	subscribe(late.URL+"/hook", nil)
	logged := func(n int) func() bool {
		return func() bool {
			return strings.TrimSpace(sql("SELECT COUNT(*) AS n FROM mcp_event_log WHERE name = 'report.filed'")) == fmt.Sprintf(`[{"n":%d}]`, n)
		}
	}
	sql("INSERT INTO report (id, rows) VALUES ('kept', 4)")
	runTaskWorker(t, bun, servergen.ServerDir(out, "ts-tasks-stack", tsNotify), env, logged(4))
	if queued := strings.TrimSpace(sql("SELECT COUNT(*) AS n FROM mcp_event_delivery_queue")); queued != `[{"n":8}]` {
		t.Errorf("the fan-out of kept left %s deliveries, want 8: one more, to the new subscription", queued)
	}
	sql("INSERT INTO revoked_reader (subject) VALUES ('" + reader["x-user"] + "')")
	sql("INSERT INTO report (id, rows) VALUES ('late', 4)")
	runTaskWorker(t, bun, servergen.ServerDir(out, "ts-tasks-stack", tsNotify), env, logged(5))
	if queued := strings.TrimSpace(sql("SELECT COUNT(*) AS n FROM mcp_event_delivery_queue")); queued != `[{"n":8}]` {
		t.Errorf("after the reader lost reports.read, the fan-out left %s deliveries, want still 8", queued)
	}
}

// modernBody is a stateless 2026-07-28 MCP message of method with params,
// from a client that takes tasks when tasks is set.
func modernBody(method string, params map[string]any, tasks bool) string {
	capabilities := map[string]any{}
	if tasks {
		capabilities["extensions"] = map[string]any{"io.modelcontextprotocol/tasks": map[string]any{}}
	}
	withMeta := map[string]any{}
	for k, v := range params {
		withMeta[k] = v
	}
	withMeta["_meta"] = map[string]any{
		"io.modelcontextprotocol/protocolVersion":    "2026-07-28",
		"io.modelcontextprotocol/clientInfo":         map[string]any{"name": "tasks-test", "version": "1.0.0"},
		"io.modelcontextprotocol/clientCapabilities": capabilities,
	}
	body, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": withMeta})
	return string(body)
}

// modernPost sends a modern MCP message of method to the server, with
// headers beside the protocol's.
func (s *started) modernPost(t *testing.T, method, body string, headers ...map[string]string) (*http.Response, error) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, s.base+"/api/mcp", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Mcp-Protocol-Version", "2026-07-28")
	req.Header.Set("Mcp-Method", method)
	for _, set := range headers {
		for k, v := range set {
			req.Header.Set(k, v)
		}
	}
	return http.DefaultClient.Do(req)
}

// modernAs sends method with params and headers and returns its result,
// failing on an error.
func (s *started) modernAs(t *testing.T, method string, params map[string]any, headers map[string]string) map[string]any {
	t.Helper()
	resp, err := s.modernPost(t, method, modernBody(method, params, false), headers)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	text, _ := io.ReadAll(resp.Body)
	var message struct {
		Result map[string]any `json:"result"`
		Error  map[string]any `json:"error"`
	}
	if err := json.Unmarshal(text, &message); err != nil || message.Error != nil {
		t.Fatalf("%s answered %d %s: %v", method, resp.StatusCode, text, err)
	}
	return message.Result
}

// modern sends method with params and returns its result, failing on an
// error.
func (s *started) modern(t *testing.T, method string, params map[string]any, tasks bool) map[string]any {
	t.Helper()
	resp, err := s.modernPost(t, method, modernBody(method, params, tasks))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	text, _ := io.ReadAll(resp.Body)
	var message struct {
		Result map[string]any `json:"result"`
		Error  map[string]any `json:"error"`
	}
	if err := json.Unmarshal(text, &message); err != nil || message.Error != nil {
		t.Fatalf("%s answered %d %s: %v", method, resp.StatusCode, text, err)
	}
	return message.Result
}

// modernError sends method with params and returns the error it answers.
func (s *started) modernError(t *testing.T, method string, params map[string]any, headers ...map[string]string) string {
	t.Helper()
	resp, err := s.modernPost(t, method, modernBody(method, params, false), headers...)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	text, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(text), `"error"`) {
		t.Fatalf("%s answered %s, want an error", method, text)
	}
	return string(text)
}

// streamEvents opens events/stream of name from cursor and reads its
// frames until one carries until, or five seconds pass.
func (s *started) streamEvents(t *testing.T, name, cursor, until string) string {
	t.Helper()
	return s.streamEventsWithin(t, name, cursor, until, 5*time.Second)
}

// streamEventsWithin is streamEvents, reading for up to within.
func (s *started) streamEventsWithin(t *testing.T, name, cursor, until string, within time.Duration, headers ...map[string]string) string {
	t.Helper()
	frames, err := s.streamFrames(name, cursor, until, within, headers...)
	if err != nil {
		t.Fatal(err)
	}
	return frames
}

// streamFrames opens events/stream of name from cursor and reads its
// frames until one carries until, or within passes. It calls no t
// method, so a goroutine may run it.
func (s *started) streamFrames(name, cursor, until string, within time.Duration, headers ...map[string]string) (string, error) {
	req, err := http.NewRequest(http.MethodPost, s.base+"/api/mcp", strings.NewReader(modernBody("events/stream", map[string]any{"name": name, "cursor": cursor}, false)))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Mcp-Protocol-Version", "2026-07-28")
	req.Header.Set("Mcp-Method", "events/stream")
	for _, set := range headers {
		for k, v := range set {
			req.Header.Set(k, v)
		}
	}
	client := &http.Client{Timeout: within + 5*time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		text, _ := io.ReadAll(resp.Body)
		return "", fmt.Errorf("events/stream answered %s %s", ct, text)
	}
	var got strings.Builder
	done := make(chan struct{})
	go func() {
		defer close(done)
		buf := make([]byte, 4096)
		for {
			n, err := resp.Body.Read(buf)
			got.Write(buf[:n])
			if strings.Contains(got.String(), until) || err != nil {
				return
			}
		}
	}()
	select {
	case <-done:
	case <-time.After(within):
		resp.Body.Close()
		<-done
	}
	return got.String(), nil
}

// liteSQL returns a runner of SQL on the SQLite file through bun:sqlite: a
// SELECT prints its rows as JSON, anything else is executed.
func liteSQL(t *testing.T, bun, file string) func(sql string) string {
	t.Helper()
	script := filepath.Join(t.TempDir(), "sqlite.ts")
	if err := os.WriteFile(script, []byte(`import { Database } from 'bun:sqlite';
const [file, sql] = process.argv.slice(2);
const db = new Database(file, { create: true });
db.run('PRAGMA busy_timeout = 5000');
if (sql.startsWith('SELECT')) console.log(JSON.stringify(db.query(sql).all()));
else db.exec(sql);
db.close();
`), 0o644); err != nil {
		t.Fatal(err)
	}
	return func(sql string) string {
		t.Helper()
		output, err := exec.Command(bun, script, file, sql).CombinedOutput()
		if err != nil {
			t.Fatalf("bun sqlite.ts %q: %v\n%s", sql, err, output)
		}
		return string(output)
	}
}

// runTaskWorker runs the task worker until settled reports no task left
// working, then stops it with SIGTERM, which it exits 0 on.
func runTaskWorker(t *testing.T, bun, workerDir string, env []string, settled func() bool) {
	t.Helper()
	worker := exec.Command(bun, servergen.TypeScriptMainFile)
	worker.Dir = workerDir
	worker.Env = append(os.Environ(), env...)
	var logs lockedBuffer
	worker.Stdout, worker.Stderr = &logs, &logs
	if err := worker.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- worker.Wait() }()
	t.Cleanup(func() { _ = worker.Process.Kill() })
	deadline := time.Now().Add(60 * time.Second)
	for !settled() {
		select {
		case err := <-exited:
			t.Fatalf("the task worker exited: %v\n%s", err, logs.String())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("the worker in %s did not settle:\n%s", filepath.Base(workerDir), logs.String())
		}
		time.Sleep(200 * time.Millisecond)
	}
	if err := worker.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-exited:
		if err != nil {
			t.Errorf("the task worker exited %v on SIGTERM, want 0:\n%s", err, logs.String())
		}
	case <-time.After(15 * time.Second):
		t.Fatalf("the task worker did not stop on SIGTERM:\n%s", logs.String())
	}
	if !strings.Contains(logs.String(), `"msg":"worker started"`) {
		t.Errorf("the task worker's log lacks its start:\n%s", logs.String())
	}
}
