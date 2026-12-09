package servergen_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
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
// serves report.ready from the log, on ts-tasks-db, whose DB service lists
// sqlite first and declares @mcpTasks("tasks"), @queue() @mcpTasks("work")
// and @mcpEvents("log"), deployed by ts-tasks-stack with its worker
// RunTasks, which claims the work queue.
var tsTasksOrder = []string{"ts-tasks-db", "ts-tasks", "ts-tasks-stack"}

// tsRunTasks is the deployable of ts-tasks' worker RunTasks.
const tsRunTasks = "ts-tasks-run-tasks"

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
		`import { mcpTaskWorkQueue } from '@schemas/ts-tasks-db-types/queues';`,
		`export const mcpTaskTable: McpTaskTable = { table: 'mcp_task', columns: { id: 'id', callerSubject: 'caller_subject'`,
		`return new SqlMcpTaskStore(db, { table: mcpTaskTable, work: mcpTaskWorkQueue, tools: mcpTools });`,
		`export const mcpEventLog: McpEventLogTable = { table: 'mcp_event_log', columns: { id: 'id', seq: 'seq', eventId: 'event_id'`,
		`retentionSeconds: { 'report.audited': 86400, 'report.ready': 86400 },`,
		`export const mcpEventRequirements: Readonly<Record<string, McpEventRequirement>> = { 'report.audited': { required: true, permissions: ['reports.audit'] } };`,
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
		"events: tsTasksApi.mcpEventStore(tsTasksDbDatabase, { subscriptions: tsTasksDbSubscriptions, permissionMatcher: tsTasksApi.matcherOptionsOf(tsTasksImpl).permissionMatcher })",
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
}

// tsTasksImplementation keeps each report in Deps.db, the SQLite file:
// runReport counts a report's rows, the length of its name, and fails the
// report boom; getReport reads one back.
const tsTasksImplementation = `import { notFound } from '@superschematic/http-runtime';
import type { AuthenticatorFactory, Constructor } from '@schemas/ts-tasks-api';

// Every caller is signed in, with the permissions its x-permissions header
// names.
export const authenticate: AuthenticatorFactory = () => async ctx => ({
  subject: 'user:' + (ctx.headers.get('x-user') ?? 'guest'),
  permissions: (ctx.headers.get('x-permissions') ?? '').split(',').filter(Boolean),
});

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
// run under Bun on one SQLite file (#1106). A tools/call of run_report from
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
	for _, dir := range []string{impl, serverDir, workerDir} {
		check(dir)
	}

	file := filepath.Join(t.TempDir(), "tasks_db.sqlite")
	url := "TS_TASKS_DB_DATABASE_URL=sqlite:" + filepath.ToSlash(file)
	model, err := sqlmigrate.BuildModel(f.schemas["ts-tasks-db"], sqlgen.Options{SchemaName: "ts-tasks-db"}, sqlmigrate.SQLite)
	if err != nil {
		t.Fatal(err)
	}
	ddl, err := sqlmigrate.CreateSQL(model)
	if err != nil {
		t.Fatal(err)
	}
	liteSQL(t, bun, file)(ddl)

	server := bunServer(t, bun, serverDir, url)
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

	runTaskWorker(t, bun, workerDir, url, func() bool {
		rows := liteSQL(t, bun, file)("SELECT status FROM mcp_task WHERE status = 'working'")
		return strings.TrimSpace(rows) == "[]"
	})

	server = bunServer(t, bun, serverDir, url)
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
		cmd.Env = append(os.Environ(), url)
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
		t.Errorf("events/list to a caller without reports.audit answered %v", listed)
	}
	// report.audited is an auditor's alone: a caller without the
	// permission neither lists it nor reads its occurrences.
	auditor := map[string]string{"x-permissions": "reports.audit"}
	if events, _ := server.modernAs(t, "events/list", map[string]any{}, auditor)["events"].([]any); len(events) != 2 {
		t.Errorf("events/list to an auditor answered %v, want report.ready and report.audited", events)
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
	server.stop(t)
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
func (s *started) modernError(t *testing.T, method string, params map[string]any) string {
	t.Helper()
	resp, err := s.modernPost(t, method, modernBody(method, params, false))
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
	resp, err := s.modernPost(t, "events/stream", modernBody("events/stream", map[string]any{"name": name, "cursor": cursor}, false))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if ct := resp.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		text, _ := io.ReadAll(resp.Body)
		t.Fatalf("events/stream answered %s %s", ct, text)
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
	case <-time.After(5 * time.Second):
		resp.Body.Close()
		<-done
	}
	return got.String()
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
func runTaskWorker(t *testing.T, bun, workerDir, url string, settled func() bool) {
	t.Helper()
	worker := exec.Command(bun, servergen.TypeScriptMainFile)
	worker.Dir = workerDir
	worker.Env = append(os.Environ(), url)
	var logs lockedBuffer
	worker.Stdout, worker.Stderr = &logs, &logs
	if err := worker.Start(); err != nil {
		t.Fatal(err)
	}
	exited := make(chan error, 1)
	go func() { exited <- worker.Wait() }()
	t.Cleanup(func() { _ = worker.Process.Kill() })
	deadline := time.Now().Add(30 * time.Second)
	for !settled() {
		select {
		case err := <-exited:
			t.Fatalf("the task worker exited: %v\n%s", err, logs.String())
		default:
		}
		if time.Now().After(deadline) {
			t.Fatalf("the task worker did not run the tasks:\n%s", logs.String())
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
