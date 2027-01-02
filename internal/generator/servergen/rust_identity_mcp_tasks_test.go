package servergen_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/servergen"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

// withIdentityMcpTasks gives the identity fixture on a SQLite file durable
// MCP tasks (#1106): users-db the @mcpTasks("tasks") table and the
// @mcpTasks("work") queue, and users-api an MCP endpoint whose greet tool,
// which needs greetings.read, runs as a task, and Accounts serves
// users-api alone. users-api declares no
// @worker of the queue, so its server runs the tasks. users-api depends
// on users-db besides authenticating over it.
func withIdentityMcpTasks(t *testing.T, f fixture) {
	t.Helper()
	// The tables and their scalars as the loader reads them from
	// fixture-mcp-durable-db's @mcpTasks classes.
	durable, err := loader.LoadService(filepath.Join(tsBehaviorsServicesRoot, "fixture-mcp-durable-db"), loader.WithRegistry(f.reg))
	if err != nil {
		t.Fatal(err)
	}
	db := f.schemas["users-db"]
	for _, name := range []string{"McpTask", "McpTaskWork"} {
		db.Types[name] = durable.Types[name]
	}
	for name, scalar := range durable.Scalars {
		if db.Scalars[name] == nil {
			db.Scalars[name] = scalar
		}
	}
	api := f.configs["users-api"]
	api.Outputs["api"] = map[string]any{"enabled": true, "language": "RUST", "mcp": true}
	// Its Deps hold the database, whose runtime parts its Wired builds.
	api.Dependencies = append(api.Dependencies, schemaconfig.ServiceDependency{Name: "users-db", Kind: ir.SchemaKindDB})
	// Accounts serves users-api alone: a server of two APIs hands
	// /api/mcp to the first, users-admin.
	stack := f.schemas[identityStack]
	without := func(refs []ir.ServiceRef) []ir.ServiceRef {
		return slices.DeleteFunc(refs, func(ref ir.ServiceRef) bool { return ref.Name == "users-admin" })
	}
	stack.Types["Users"].Stack.Deploy = without(stack.Types["Users"].Stack.Deploy)
	stack.Types["Accounts"].Server.Serves = without(stack.Types["Accounts"].Server.Serves)
	ttl, poll := 600, 50
	for _, set := range f.schemas["users-api"].OperationSets {
		for _, op := range set.Operations {
			if op.Name == "greet" {
				op.Permissions = []string{"greetings.read"}
				op.Docs = &ir.OperationDocs{Title: "Greet", Description: "Greets the caller.", Capability: "greetings.greet", Lifecycle: ir.DocsLifecycleActive, Visibility: ir.DocsVisibilityPublic, MappingStatus: ir.DocsMappingStatusMapped, ReplayMode: ir.DocsReplayModeReadOnly}
				op.MCP = &ir.OperationMCP{Handle: "greet", Task: &ir.MCPTaskConfig{Mode: ir.MCPTaskModeOptional, TTLSeconds: &ttl, PollIntervalMs: &poll}}
			}
		}
	}
}

// TestRustIdentityServerNarrowsMcpTasksGolden: the server of an API that
// keeps MCP tasks and signs its users in with the identity runtime mounts
// the generated task runner on its endpoint, narrows each task to the
// roles its user holds in the identity store now, and runs the tasks in
// its process until it stops (#1106).
func TestRustIdentityServerNarrowsMcpTasksGolden(t *testing.T) {
	repoRoot := t.TempDir()
	f := loadRustIdentityOnSQLite(t)
	withIdentityMcpTasks(t, f)
	f.build(t, repoRoot, rustFakePaths(repoRoot), identityOrder...)
	source := filepath.Join(servergen.ServerDir(filepath.Join(repoRoot, "schemas", "dist"), identityStack, identityServer), filepath.FromSlash(servergen.RustMainFile))
	data, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	main := string(data)
	for _, want := range []string{
		"use superschematic_http_runtime::mcp::{EndpointOptions, IdentityTaskPermissions};",
		"use superschematic_http_runtime::worker;",
		"let mcp_tasks_shutdown = Shutdown::new();",
		"let users_api_wired = users_api_wired.with_mcp_task_permissions(Arc::new(\n        IdentityTaskPermissions::new(Arc::clone(&users_db_identity_store)),\n    ));",
		".with_task_runner(users_api_wired.mcp_route_runner())",
		".run_mcp_tasks(worker::Options::default(), shutdown)",
		"entrypoint::with_cleanup(run)",
		"cleanup.after(async move {\n        mcp_tasks_shutdown.cancel();",
	} {
		if !strings.Contains(main, want) {
			t.Errorf("main.rs does not contain %q:\n%s", want, main)
		}
	}
	if rustfmt, err := exec.LookPath("rustfmt"); err == nil {
		if diff, err := exec.Command(rustfmt, "--edition", "2021", "--check", source).CombinedOutput(); err != nil {
			t.Errorf("rustfmt lays out %s otherwise: %v\n%s", source, err, diff)
		}
	}
}

// TestRustIdentityServerRunsMcpTasksOnSQLite builds that server, passes
// clippy, and serves it over a SQLite file: a task-backed call of greet
// by a user whose role grants greetings.read runs in the server's process,
// through greet's route as its caller narrowed by the identity store's
// roles, to the scaffold's 501; a user who never held the role, and the
// same user once the store revokes it, are offered no task of the tool.
// A role revoked between a task's call and its run is the API crate's
// test's (internal/generator/rust_mcp_durable_test.go): here the worker
// takes a task too soon to revoke it between. Outside -short, with cargo
// and sqlite3.
func TestRustIdentityServerRunsMcpTasksOnSQLite(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping cargo build in -short mode")
	}
	cargo, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not available; skipping the Rust build")
	}
	sqlite3, err := exec.LookPath("sqlite3")
	if err != nil {
		t.Skip("sqlite3 not available; skipping the Rust server over a SQLite file")
	}
	repoRoot := testpaths.TempDir(t)
	f := loadRustIdentityOnSQLite(t)
	withIdentityMcpTasks(t, f)
	f.build(t, repoRoot, testpaths.Local(t), identityOrder...)
	out := filepath.Join(repoRoot, "schemas", "dist")
	target := rustTargetDir(t)
	cargoCommand(t, cargo, out, target, "clippy", "--workspace", "--quiet", "--", "-D", "warnings")
	cargoCommand(t, cargo, out, target, "build", "--quiet", "-p", naming.Default().RustServerCrate(identityStack, identityServer))
	binary := filepath.Join(target, "debug", identityServer)

	file := filepath.Join(testpaths.TempDir(t), "users.sqlite")
	sql := func(statement string) string {
		t.Helper()
		output, err := exec.Command(sqlite3, "-cmd", ".timeout 5000", file, statement).CombinedOutput()
		if err != nil {
			t.Fatalf("sqlite3 %s: %v\n%s", statement, err, output)
		}
		return strings.TrimSpace(string(output))
	}
	sql(".read " + filepath.Join(generator.SQLDir(out, "users-db"), generator.SQLiteSubdir, "create.sql"))
	identityConfig := `{"trustedOrigins": ["https://app.example.com"], "cookie": {"secure": false}, "password": {"argon2": {"memoryKiB": 64, "iterations": 1, "parallelism": 1}}}`
	server := start(t, binary,
		"USERS_DB_DATABASE_URL=sqlite:"+file,
		"USERS_API_IDENTITY="+identityConfig,
		"USERS_API_CORS_ORIGINS=https://users-web.example.com",
	)
	server.send(t, http.MethodPost, "/api/auth/register", `{"login": "ada@example.com", "name": "Ada", "password": "ada's password"}`, http.StatusOK)
	server.send(t, http.MethodPost, "/api/auth/register", `{"login": "bob@example.com", "name": "Bob", "password": "bob's password"}`, http.StatusOK)

	// Ada holds greetings.read by a role the store grants her.
	grants := sql(`SELECT name FROM sqlite_master WHERE type = 'table' AND sql LIKE '%REFERENCES "role"%'`)
	if grants == "" || strings.Contains(grants, "\n") {
		t.Fatalf("no one table of role grants: %q", grants)
	}
	columns := sql(fmt.Sprintf(`SELECT group_concat(name, ',') FROM pragma_table_info('%s')`, grants))
	sql(`INSERT INTO role (id, name, permissions) VALUES ('6f1d2c3b-4a5e-4f60-8172-93a4b5c6d7e8', 'greeter', '["greetings.read"]')`)
	userColumn, roleColumn := "", ""
	for _, column := range strings.Split(columns, ",") {
		switch {
		case strings.Contains(column, "role"):
			roleColumn = column
		case strings.Contains(column, "user") || strings.Contains(column, "account"):
			userColumn = column
		}
	}
	if userColumn == "" || roleColumn == "" {
		t.Fatalf("the grants table %s has columns %s", grants, columns)
	}
	sql(fmt.Sprintf(`INSERT INTO "%s" ("%s", "%s") SELECT id, '6f1d2c3b-4a5e-4f60-8172-93a4b5c6d7e8' FROM account WHERE email = 'ada@example.com'`, grants, userColumn, roleColumn))
	ada := server.login(t, "ada@example.com", "ada's password")
	bob := server.login(t, "bob@example.com", "bob's password")

	// Her route admits her; Bob's refuses him.
	server.authorized(t, ada, http.MethodGet, "/api/greeting", http.StatusNotImplemented)
	server.authorized(t, bob, http.MethodGet, "/api/greeting", http.StatusForbidden)

	// Her task runs in the server's process, through greet's route as
	// her, narrowed to the roles the store says she holds: the scaffold's
	// answer, not a refusal.
	held := server.mcpTask(t, ada)
	if !strings.Contains(held, `"status":"completed"`) || !strings.Contains(held, "not_implemented") || strings.Contains(held, "forbidden") {
		t.Errorf("ada's task did not reach greet's handler: %s", held)
	}
	// A caller without the permission is offered no task of the tool:
	// Bob, and Ada once the store no longer grants her the role.
	if never := server.mcpTask(t, bob); !strings.Contains(never, `has no tool \"greet\"`) {
		t.Errorf("bob, who holds no role, made a task of greet: %s", never)
	}
	sql(fmt.Sprintf(`DELETE FROM "%s"`, grants))
	if revoked := server.mcpTask(t, ada); !strings.Contains(revoked, `has no tool \"greet\"`) {
		t.Errorf("ada, whose role is revoked, made a task of greet: %s", revoked)
	}
	server.stop(t)
}

// mcpTask calls greet as a task with token, waits for the task to settle
// and returns the task as tasks/get answers it, or the call's answer when
// it made no task.
func (s *started) mcpTask(t *testing.T, token string) string {
	t.Helper()
	call := func(method string, params map[string]any) map[string]any {
		t.Helper()
		params["_meta"] = map[string]any{
			"io.modelcontextprotocol/protocolVersion":    "2026-07-28",
			"io.modelcontextprotocol/clientInfo":         map[string]any{"name": "e2e", "version": "1.0.0"},
			"io.modelcontextprotocol/clientCapabilities": map[string]any{"extensions": map[string]any{"io.modelcontextprotocol/tasks": map[string]any{}}},
		}
		body, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequest(http.MethodPost, s.base+"/api/mcp", strings.NewReader(string(body)))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		req.Header.Set("Mcp-Protocol-Version", "2026-07-28")
		req.Header.Set("Mcp-Method", method)
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		data, _ := io.ReadAll(resp.Body)
		var answer map[string]any
		if err := json.Unmarshal(data, &answer); err != nil {
			t.Fatalf("%s answered %d: %s", method, resp.StatusCode, data)
		}
		return answer
	}
	created := call("tools/call", map[string]any{"name": "greet", "arguments": map[string]any{}})
	result, _ := created["result"].(map[string]any)
	id, _ := result["taskId"].(string)
	if id == "" {
		data, _ := json.Marshal(created)
		return string(data)
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		got := call("tasks/get", map[string]any{"taskId": id})
		result, _ := got["result"].(map[string]any)
		if status, _ := result["status"].(string); status != "working" && status != "submitted" {
			data, _ := json.Marshal(got)
			return string(data)
		}
		if time.Now().After(deadline) {
			t.Fatalf("the task did not settle: %v\n%s", got, s.out.String())
		}
		time.Sleep(50 * time.Millisecond)
	}
}
