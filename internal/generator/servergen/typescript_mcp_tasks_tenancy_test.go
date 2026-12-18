package servergen_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/servergen"
	"github.com/parable-work/superschematic/internal/generator/tsrestgen"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
)

// The tenant tasks fixture (#1269): tenant-tasks-db, whose tenancy makes
// every table and queue a workspace's (defaultScoped), the @mcpTasks
// tasks table AgentTask and its work queue AgentTaskWork among them;
// tenant-tasks-api, a TypeScript API that resolves a request's workspace
// from its host, signs callers in with the identity runtime, and runs
// run_report's calls as durable tasks; and tenant-tasks-stack, which
// deploys it with its worker RunTasks.
const (
	tenantTasksRoot   = "testdata/tenant-tasks"
	tenantTasksDB     = "tenant-tasks-db"
	tenantTasksAPI    = "tenant-tasks-api"
	tenantTasksStack  = "tenant-tasks-stack"
	tenantTasksWorker = "tenant-tasks-api-run-tasks"
)

var tenantTasksOrder = []string{tenantTasksDB, tenantTasksAPI, tenantTasksStack}

func loadTenantTasksFixture(t *testing.T) fixture {
	t.Helper()
	reg, err := generator.Assemble(registry.DefaultNaming())
	if err != nil {
		t.Fatal(err)
	}
	f := fixture{reg: reg, schemas: map[string]*ir.Schema{}, configs: map[string]*schemaconfig.SchemaConfig{}}
	for _, name := range tenantTasksOrder {
		schema, cfg, err := loader.LoadServiceWithConfig(filepath.Join(tenantTasksRoot, name), loader.WithRegistry(reg))
		if err != nil {
			t.Fatalf("load %s: %v", name, err)
		}
		f.schemas[name], f.configs[name] = schema, cfg
	}
	return f
}

// TestTypeScriptTenantMCPTasksWiring: on a database whose tenancy scopes
// the @mcpTasks tables (#1269), the task table tenant-tasks-api's mcp.ts
// hands the store names its tenant column, the work queue's definition is
// tenant-scoped, so an enqueue stamps the tenant and a claim returns it,
// and the worker of the queue restores each claim's tenant around the
// task's run. The tables' DDL holds the tenant and its row-level security.
func TestTypeScriptTenantMCPTasksWiring(t *testing.T) {
	repoRoot := t.TempDir()
	f := loadTenantTasksFixture(t)
	f.build(t, repoRoot, testpaths.Local(t), tenantTasksOrder...)
	out := filepath.Join(repoRoot, "schemas", "dist")
	read := func(path string) string {
		t.Helper()
		data, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	lacks := func(what, text string, wants ...string) {
		t.Helper()
		for _, want := range wants {
			if !strings.Contains(text, want) {
				t.Errorf("%s lacks %s:\n%s", what, want, text)
			}
		}
	}
	lacks("mcp.ts", read(filepath.Join(out, "api", tenantTasksAPI, tsrestgen.MCPFile)),
		`export const mcpTaskTable: McpTaskTable = { table: 'agent_task', tenant: 'tenant_id', columns: { id: 'id', callerSubject: 'caller_subject'`,
		`return new SqlMcpTaskStore(db, { table: mcpTaskTable, work: agentTaskWorkQueue, tools: mcpTools });`,
	)
	lacks("the worker's main.ts", read(filepath.Join(servergen.ServerDir(out, tenantTasksStack, tenantTasksWorker), servergen.TypeScriptMainFile)),
		"const tenant = restoreWorkerTenantContext(claim.tenantId ?? '');",
		"return withTenant(tenant, () => telemetry.message(queue.name, claim, () => mcpTasks.handle(claim.message, handlerSignal)));",
		"prune: async limit => (await queue.prune(limit)) + (await mcpTasks.prune(limit)),",
	)
	lacks("create.sql", read(filepath.Join(generator.SQLDir(out, tenantTasksDB), "create.sql")),
		`ALTER TABLE "agent_task" FORCE ROW LEVEL SECURITY;`,
		`ALTER TABLE "agent_task_work_queue" FORCE ROW LEVEL SECURITY;`,
	)
}

// tenantTasksImplementation writes a report through Deps.orm, which keeps
// to the workspace the call runs in, and answers every report that
// workspace holds.
const tenantTasksImplementation = `import type { Constructor } from '@schemas/tenant-tasks-api-api';

export const create: Constructor = deps => ({
  reports: {
    async runReport({ name }) {
      await deps.orm.report.createOne({ name });
      const held = await deps.orm.report.findMany({});
      return { name, reports: held.rows.map(row => row.name).sort() };
    },
  },
});
`

// tenantTasksTool prepares and reads the fixture's database from the
// server's package, as the superuser at base, past row-level security:
//
//	create base schema role password create.sql  a schema of the tables, and
//	    a role with a password that row-level security holds (no superuser,
//	    no BYPASSRLS), which finds the schema first on its search path
//	drop base schema role                        drops both
//	workspaces base schema json                  inserts the workspaces
//	members base schema json                     makes each account a member
//	    of its workspace and grants it the role there
//	query base schema sql                        prints the rows as JSON
const tenantTasksTool = `import { readFileSync } from 'node:fs';
import pg from 'pg';
import { createTestTenantContext, withTenant } from '@superschematic/http-runtime';
import { postgresIdentityStore } from '@superschematic/http-runtime/identity';
import { identityDescriptor } from '@schemas/tenant-tasks-db-types/identity';

const [command, base, schema, ...rest] = process.argv.slice(2);
const admin = new pg.Client({ connectionString: base });
await admin.connect();
try {
  if (command === 'create') {
    const [role, password, ddl] = rest;
    for (const extension of ['pgcrypto', 'citext']) {
      try {
        await admin.query('CREATE EXTENSION IF NOT EXISTS ' + extension + ' SCHEMA public');
      } catch (error) {
        if ((error as { code?: string }).code !== '23505') throw error;
      }
    }
    await admin.query('CREATE SCHEMA ' + schema);
    await admin.query('CREATE ROLE ' + role + " LOGIN PASSWORD '" + password + "' NOSUPERUSER NOBYPASSRLS");
    await admin.query('SET search_path TO ' + schema + ', public');
    await admin.query(readFileSync(ddl!, 'utf8'));
    await admin.query('GRANT USAGE ON SCHEMA public, ' + schema + ' TO ' + role);
    await admin.query('GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA ' + schema + ' TO ' + role);
    await admin.query('GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA ' + schema + ' TO ' + role);
    await admin.query('GRANT EXECUTE ON ALL FUNCTIONS IN SCHEMA ' + schema + ' TO ' + role);
    await admin.query('ALTER ROLE ' + role + ' SET search_path TO ' + schema + ', public');
  } else if (command === 'drop') {
    const [role] = rest;
    await admin.query('SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE usename = $1 AND pid <> pg_backend_pid()', [role]);
    await admin.query('DROP SCHEMA IF EXISTS ' + schema + ' CASCADE');
    if ((await admin.query('SELECT 1 FROM pg_roles WHERE rolname = $1', [role])).rows.length > 0) {
      await admin.query('DROP OWNED BY ' + role);
      await admin.query('DROP ROLE ' + role);
    }
  } else {
    await admin.query('SET search_path TO ' + schema + ', public');
    if (command === 'workspaces') {
      for (const workspace of JSON.parse(rest[0]!) as { id: string; hostname: string }[]) {
        await admin.query('INSERT INTO workspace (id, hostname, "name") VALUES ($1, $2, $2)', [workspace.id, workspace.hostname]);
      }
    } else if (command === 'members') {
      const scoped = new URL(base!);
      scoped.searchParams.set('options', '-c search_path=' + schema + ',public');
      const pool = new pg.Pool({ connectionString: scoped.toString(), max: 1 });
      try {
        const store = postgresIdentityStore(pool, identityDescriptor);
        const role = await store.createRole('runner', ['reports.run']);
        for (const member of JSON.parse(rest[0]!) as { email: string; workspace: string }[]) {
          const found = await admin.query('SELECT id FROM account WHERE email = $1', [member.email]);
          const user = String(found.rows[0].id);
          await admin.query('INSERT INTO workspace_member (tenant_id, user_id) VALUES ($1, $2)', [member.workspace, user]);
          await withTenant(createTestTenantContext(member.workspace), () => store.grantRole(user, role.id, new Date()));
        }
      } finally {
        await pool.end();
      }
    } else if (command === 'query') {
      console.log(JSON.stringify((await admin.query(rest[0]!)).rows));
    } else {
      throw new Error('unknown command ' + command);
    }
  }
} finally {
  await admin.end();
}
`

// The fixture's two workspaces, each named by its host.
const (
	tenantTasksAlpha     = "00000000-0000-4000-8000-0000000000a1"
	tenantTasksBeta      = "00000000-0000-4000-8000-0000000000b2"
	tenantTasksAlphaHost = "alpha.example.test"
	tenantTasksBetaHost  = "beta.example.test"
)

// TestTypeScriptTenantMCPTasksServe: tenant-tasks-api's server and its
// worker on Postgres, connected as a role row-level security holds, run a
// task tool on tenant-scoped @mcpTasks tables (#1269). Two workspaces;
// ada is a member of alpha, bob of beta, carol of both, and dave of alpha
// until he is taken out of it. Each calls run_report at a workspace's
// host with a client that takes tasks: the call answers a working task,
// whose row and work message hold the workspace. A task is read at its
// own workspace's host alone: carol's task of alpha is an unknown task at
// beta's, to read or to cancel. The worker runs each task in its
// workspace as its caller, so each completes with a report written there
// and lists that workspace's reports alone. dave's task, whose caller
// left alpha before the worker took it, fails with that reason and writes
// nothing.
func TestTypeScriptTenantMCPTasksServe(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}
	bun, err := exec.LookPath("bun")
	if err != nil {
		testpaths.RequireOrSkipTS(t, fmt.Sprintf("bun not available: %v", err))
	}
	postgres := os.Getenv(identityDatabaseEnv)
	if postgres == "" {
		t.Skipf("set %s to run a TypeScript server and its task worker against a tenant-scoped Postgres", identityDatabaseEnv)
	}
	paths := testpaths.Local(t)
	installTypeScriptRuntime(t, bun, paths)
	repoRoot, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	f := loadTenantTasksFixture(t)
	f.build(t, repoRoot, paths, tenantTasksOrder...)
	out := filepath.Join(repoRoot, "schemas", "dist")
	install := exec.Command(bun, "install")
	install.Dir = out
	if output, err := install.CombinedOutput(); err != nil {
		testpaths.RequireOrSkipTS(t, fmt.Sprintf("bun install failed at the output root (likely offline): %v\n%s", err, output))
	}
	impl := naming.Default().TypeScriptImplementationDir(repoRoot, tenantTasksAPI)
	if err := os.WriteFile(filepath.Join(impl, tsrestgen.ImplementationFile), []byte(tenantTasksImplementation), 0o644); err != nil {
		t.Fatal(err)
	}
	serverDir := servergen.ServerDir(out, tenantTasksStack, tenantTasksAPI)
	workerDir := servergen.ServerDir(out, tenantTasksStack, tenantTasksWorker)
	tsc := filepath.Join(paths.HTTPRuntimeTypeScript, "node_modules", ".bin", "tsc")
	for _, dir := range []string{impl, serverDir, workerDir} {
		cmd := exec.Command(tsc, "--noEmit", "-p", "tsconfig.json")
		cmd.Dir = dir
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("tsc in %s: %v\n%s", dir, err, output)
		}
	}

	if err := os.WriteFile(filepath.Join(serverDir, "tenant-tasks-tool.ts"), []byte(tenantTasksTool), 0o644); err != nil {
		t.Fatal(err)
	}
	schema := fmt.Sprintf("tenant_tasks_ts_%d", time.Now().UnixNano())
	role := schema + "_app"
	// A password, which a server off loopback asks of a role.
	const password = "tenant_tasks_pw"
	tool := func(command string, args ...string) string {
		t.Helper()
		cmd := exec.Command(bun, append([]string{"run", "tenant-tasks-tool.ts", command, postgres, schema}, args...)...)
		cmd.Dir = serverDir
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("tenant-tasks-tool.ts %s: %v\n%s", command, err, output)
		}
		return strings.TrimSpace(string(output))
	}
	rows := func(sql string) []map[string]any {
		t.Helper()
		var found []map[string]any
		if text := tool("query", sql); json.Unmarshal([]byte(text), &found) != nil {
			t.Fatalf("%s printed %q", sql, text)
		}
		return found
	}
	t.Cleanup(func() { tool("drop", role) })
	tool("create", role, password, filepath.Join(generator.SQLDir(out, tenantTasksDB), "create.sql"))
	asRole, err := url.Parse(postgres)
	if err != nil {
		t.Fatal(err)
	}
	asRole.User = url.UserPassword(role, password)
	env := []string{
		"TENANT_TASKS_DB_DATABASE_URL=" + asRole.String(),
		ir.IdentityConfigField(tenantTasksAPI) + `={"cookie": {"secure": false}, "password": {"argon2": {"memoryKiB": 64, "iterations": 1, "parallelism": 1}}}`,
	}
	tool("workspaces", fmt.Sprintf(`[{"id": %q, "hostname": %q}, {"id": %q, "hostname": %q}]`, tenantTasksAlpha, tenantTasksAlphaHost, tenantTasksBeta, tenantTasksBetaHost))

	server := bunServer(t, bun, serverDir, env...)
	// send posts body to path at host, a workspace's, with token when it
	// is set, and returns the status and the answer.
	send := func(host, token, path, body string, headers map[string]string) (int, string) {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, server.base+path, strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Host = host
		req.Header.Set("Content-Type", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		for k, v := range headers {
			req.Header.Set(k, v)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		answer, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(answer)
	}
	// mcp sends a modern MCP message at host as token's user and returns
	// its result, or the error it answered.
	mcp := func(host, token, method string, params map[string]any, tasks bool) (map[string]any, string) {
		t.Helper()
		status, text := send(host, token, "/api/mcp", modernBody(method, params, tasks), map[string]string{
			"Accept": "application/json, text/event-stream", "Mcp-Protocol-Version": "2026-07-28", "Mcp-Method": method,
		})
		var message struct {
			Result map[string]any `json:"result"`
			Error  map[string]any `json:"error"`
		}
		if err := json.Unmarshal([]byte(text), &message); err != nil {
			t.Fatalf("%s at %s answered %d %s: %v", method, host, status, text, err)
		}
		if message.Error != nil {
			return nil, text
		}
		return message.Result, ""
	}
	people := []string{"ada", "bob", "carol", "dave"}
	for _, name := range people {
		body := fmt.Sprintf(`{"login": "%s@example.test", "name": "%s of the test", "password": "%s's own password"}`, name, name, name)
		if status, answer := send(tenantTasksAlphaHost, "", "/api/auth/register", body, nil); status != http.StatusOK {
			t.Fatalf("register %s answered %d: %s", name, status, answer)
		}
	}
	member := func(name, workspace string) string {
		return fmt.Sprintf(`{"email": "%s@example.test", "workspace": %q}`, name, workspace)
	}
	tool("members", "["+strings.Join([]string{
		member("ada", tenantTasksAlpha), member("bob", tenantTasksBeta),
		member("carol", tenantTasksAlpha), member("carol", tenantTasksBeta), member("dave", tenantTasksAlpha),
	}, ", ")+"]")
	login := func(name, host string) string {
		t.Helper()
		status, answer := send(host, "", "/api/auth/login", fmt.Sprintf(`{"login": "%s@example.test", "password": "%s's own password", "session": "bearer"}`, name, name), nil)
		var body struct {
			Data struct {
				Token string `json:"token"`
			} `json:"data"`
		}
		if err := json.Unmarshal([]byte(answer), &body); err != nil || status != http.StatusOK || body.Data.Token == "" {
			t.Fatalf("login of %s at %s answered %d: %s", name, host, status, answer)
		}
		return body.Data.Token
	}
	// run calls run_report at host as token's user from a client that
	// takes tasks, and returns the working task it answers.
	run := func(host, token, name string) string {
		t.Helper()
		result, refused := mcp(host, token, "tools/call", map[string]any{"name": "run_report", "arguments": map[string]any{"name": name}}, true)
		id, _ := result["taskId"].(string)
		if refused != "" || result["resultType"] != "task" || !strings.HasPrefix(id, "tsk_") || result["status"] != "working" {
			t.Fatalf("run_report of %s at %s answered %v %s, want a working task", name, host, result, refused)
		}
		return id
	}
	unknown := func(what, host, token, method, task string) {
		t.Helper()
		if result, refused := mcp(host, token, method, map[string]any{"taskId": task}, false); !strings.Contains(refused, "Unknown task") {
			t.Errorf("%s: %s at %s answered %v %s, want an unknown task", what, method, host, result, refused)
		}
	}

	ada, bob, dave := login("ada", tenantTasksAlphaHost), login("bob", tenantTasksBetaHost), login("dave", tenantTasksAlphaHost)
	carolAlpha, carolBeta := login("carol", tenantTasksAlphaHost), login("carol", tenantTasksBetaHost)
	adaTask := run(tenantTasksAlphaHost, ada, "alpha-ada")
	bobTask := run(tenantTasksBetaHost, bob, "beta-bob")
	carolAlphaTask := run(tenantTasksAlphaHost, carolAlpha, "alpha-carol")
	carolBetaTask := run(tenantTasksBetaHost, carolBeta, "beta-carol")
	daveTask := run(tenantTasksAlphaHost, dave, "alpha-dave")

	// Each task's row, and its work message, hold the workspace of the
	// host the call came to.
	const tasksByWorkspace = `SELECT w.hostname, t.arguments_json->>'name' AS report, t.status, coalesce(t.error_json->>'message', '') AS error FROM agent_task t JOIN workspace w ON w.id = t.tenant_id ORDER BY 2`
	if got, want := fmt.Sprint(rows(tasksByWorkspace)), fmt.Sprint([]map[string]any{
		{"hostname": tenantTasksAlphaHost, "report": "alpha-ada", "status": "working", "error": ""},
		{"hostname": tenantTasksAlphaHost, "report": "alpha-carol", "status": "working", "error": ""},
		{"hostname": tenantTasksAlphaHost, "report": "alpha-dave", "status": "working", "error": ""},
		{"hostname": tenantTasksBetaHost, "report": "beta-bob", "status": "working", "error": ""},
		{"hostname": tenantTasksBetaHost, "report": "beta-carol", "status": "working", "error": ""},
	}); got != want {
		t.Errorf("the tasks table holds %s, want %s", got, want)
	}
	if got, want := fmt.Sprint(rows(`SELECT w.hostname, count(*)::int AS messages FROM agent_task_work_queue q JOIN workspace w ON w.id = q.tenant_id AND q."action" = 'start' GROUP BY 1 ORDER BY 1`)), fmt.Sprint([]map[string]any{
		{"hostname": tenantTasksAlphaHost, "messages": 3},
		{"hostname": tenantTasksBetaHost, "messages": 2},
	}); got != want {
		t.Errorf("the work queue holds %s, want %s", got, want)
	}

	// A task is its workspace's: its own caller reads it at its host, and
	// finds no such task at another workspace's host she is a member of.
	if result, refused := mcp(tenantTasksAlphaHost, carolAlpha, "tasks/get", map[string]any{"taskId": carolAlphaTask}, false); result["status"] != "working" {
		t.Errorf("tasks/get of carol's task of alpha at alpha answered %v %s", result, refused)
	}
	unknown("carol's task of alpha", tenantTasksBetaHost, carolBeta, "tasks/get", carolAlphaTask)
	unknown("carol's task of alpha", tenantTasksBetaHost, carolBeta, "tasks/cancel", carolAlphaTask)
	unknown("carol's task of beta", tenantTasksAlphaHost, carolAlpha, "tasks/get", carolBetaTask)
	unknown("ada's task of alpha, as bob", tenantTasksBetaHost, bob, "tasks/get", adaTask)

	// dave leaves alpha before a worker takes his task.
	tool("query", `UPDATE workspace_member SET revoked_at = now() WHERE user_id = (SELECT id FROM account WHERE email = 'dave@example.test')`)

	runTaskWorker(t, bun, workerDir, env, func() bool {
		return len(rows(`SELECT 1 AS working FROM agent_task WHERE status = 'working'`)) == 0
	})

	// Each task ran in its own workspace: it wrote its report there, and
	// lists that workspace's reports alone.
	reportsOf := func(host, token, task string) []string {
		t.Helper()
		done, refused := mcp(host, token, "tasks/get", map[string]any{"taskId": task}, false)
		result, _ := done["result"].(map[string]any)
		structured, _ := result["structuredContent"].(map[string]any)
		listed, _ := structured["reports"].([]any)
		if done["status"] != "completed" || len(listed) == 0 {
			t.Fatalf("tasks/get of %s at %s answered %v %s, want a completed task with its reports", task, host, done, refused)
		}
		var names []string
		for _, name := range listed {
			names = append(names, fmt.Sprint(name))
		}
		return names
	}
	for _, c := range []struct{ host, token, task, report, workspace string }{
		{tenantTasksAlphaHost, ada, adaTask, "alpha-ada", "alpha-"},
		{tenantTasksBetaHost, bob, bobTask, "beta-bob", "beta-"},
		{tenantTasksAlphaHost, carolAlpha, carolAlphaTask, "alpha-carol", "alpha-"},
		{tenantTasksBetaHost, carolBeta, carolBetaTask, "beta-carol", "beta-"},
	} {
		names := reportsOf(c.host, c.token, c.task)
		if !slices.Contains(names, c.report) || slices.ContainsFunc(names, func(name string) bool { return !strings.HasPrefix(name, c.workspace) }) {
			t.Errorf("the task of %s at %s listed %v, want it and its workspace's reports alone", c.report, c.host, names)
		}
	}
	unknown("carol's finished task of alpha", tenantTasksBetaHost, carolBeta, "tasks/get", carolAlphaTask)
	if got, want := fmt.Sprint(rows(`SELECT w.hostname, r."name" AS report FROM report r JOIN workspace w ON w.id = r.tenant_id ORDER BY 2`)), fmt.Sprint([]map[string]any{
		{"hostname": tenantTasksAlphaHost, "report": "alpha-ada"},
		{"hostname": tenantTasksAlphaHost, "report": "alpha-carol"},
		{"hostname": tenantTasksBetaHost, "report": "beta-bob"},
		{"hostname": tenantTasksBetaHost, "report": "beta-carol"},
	}); got != want {
		t.Errorf("the reports are %s, want %s", got, want)
	}
	// dave's task failed with the reason, which names him by his subject,
	// and ran nothing; every row kept its workspace.
	left := fmt.Sprintf("the task's caller could not be established: user dave is no longer a member of tenant %s, which the task was made in", tenantTasksAlpha)
	settled := rows(tasksByWorkspace)
	for _, row := range settled {
		row["error"] = regexp.MustCompile(`user \S+ is`).ReplaceAllString(fmt.Sprint(row["error"]), "user dave is")
	}
	if got, want := fmt.Sprint(settled), fmt.Sprint([]map[string]any{
		{"hostname": tenantTasksAlphaHost, "report": "alpha-ada", "status": "completed", "error": ""},
		{"hostname": tenantTasksAlphaHost, "report": "alpha-carol", "status": "completed", "error": ""},
		{"hostname": tenantTasksAlphaHost, "report": "alpha-dave", "status": "failed", "error": left},
		{"hostname": tenantTasksBetaHost, "report": "beta-bob", "status": "completed", "error": ""},
		{"hostname": tenantTasksBetaHost, "report": "beta-carol", "status": "completed", "error": ""},
	}); got != want {
		t.Errorf("the tasks table holds %s, want %s (task %s)", got, want, daveTask)
	}
	server.stop(t)
}
