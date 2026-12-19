package generator

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/servergen"
	loaderaccess "github.com/parable-work/superschematic/internal/loader/access"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/pgtest"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
)

// The generated Go server's durable MCP tasks on a tenant-scoped database
// (#1269): a database with tenancy.defaultScoped, whose two @mcpTasks
// tables the loader scopes like any other, and an API that resolves its
// tenant by host, with the identity runtime and a tool that runs as a
// task.

const (
	mcpTasksTenancyDBConfig = `{
  "name": "labels-db",
  "kind": "DB",
  "tenancy": {
    "table": "Workspace",
    "defaultScoped": true
  },
  "outputs": {
    "sql": { "dialects": ["postgres"] },
    "types": { "go": { "enabled": true } }
  }
}`
	mcpTasksTenancyDBSchema = `import { Contact, Identity } from "superscalar";
import {
  AutoGenerate,
  User,
  UserRole,
  key,
  mcpTasks,
  queue,
  tenant,
  tenantGlobal,
  tenantMembers,
  unique,
} from "@superschematic/db";

@tenant({ hostField: "hostname" })
export abstract class Workspace {
  @key
  id: AutoGenerate<Identity.UUID>;
  @unique
  hostname: string;
  name: string;
}

@tenantMembers()
export abstract class WorkspaceMember {}

export abstract class Account implements User<{ login: "email"; name: "name" }> {
  @key
  id: AutoGenerate<Identity.UUID>;
  @unique
  email: Contact.Email;
  name: string;
}

@tenantGlobal()
export abstract class Role implements UserRole {
  @key
  id: AutoGenerate<Identity.UUID>;
  @unique
  name: string;
  permissions: string[];
}

// The MCP endpoint's tasks and the queue of their work: a tenant's, like
// every other table here.
@mcpTasks("tasks")
export abstract class AgentTask {}

@queue()
@mcpTasks("work")
export abstract class AgentTaskWork {}

export abstract class Label {
  @key
  id: AutoGenerate<Identity.UUID>;
  name: string;
}
`
	mcpTasksTenancyAPIConfig = `{
  "name": "labels-api",
  "kind": "API",
  "authDb": "labels-db",
  "dependencies": [
    { "name": "labels-db", "kind": "DB" }
  ],
  "tenancy": {
    "resolve": "host",
    "failClosedOnUnknownHost": true
  },
  "outputs": {
    "api": { "enabled": true, "language": "GO", "mcp": true },
    "types": { "go": { "enabled": true } }
  }
}`
	mcpTasksTenancyAPISchema = `import { Identity } from "superscalar";
import {
  Authenticated,
  HttpMethod,
  mcp,
  paginated,
  requirePermission,
  rest,
  source,
  tableOperation,
  userSessions,
} from "@superschematic/api";
import { Label } from "@schemas/labels-db";

@source(Label)
export abstract class LabelView {
  id: Identity.UUID;
  name: string;
}

@source(Label)
export abstract class CreateLabelInput {
  name: string;
}

@userSessions({ register: true })
export abstract class Auth {}

export class Labels extends Authenticated {
  @rest(HttpMethod.POST, "labels")
  @requirePermission(["labels.write"])
  @tableOperation()
  createLabel(input: CreateLabelInput): LabelView {
    throw new Error("schema declaration only");
  }

  // The tenant's labels. Its tool runs as a task when the client asks.
  @requirePermission(["labels.read"])
  @mcp({ handle: "list_labels", task: { mode: "optional", pollIntervalMs: 500, ttlSeconds: 600 } })
  @rest(HttpMethod.GET, "labels")
  @paginated()
  @tableOperation()
  listLabels(): LabelView[] {
    throw new Error("schema declaration only");
  }
}
`
)

// TestGoServerKeepsMCPTasksInTheirTenantEndToEnd builds the two services
// and runs the generated API, its durable task set and the worker of the
// work queue, wired as the generated entrypoint wires them, on the
// Postgres the environment names, as a role that is no superuser and does
// not bypass row-level security. The build hands the task set both
// tables' tenant column. Over the endpoint: a member of each of two
// tenants calls the task tool at its own host, and each task completes
// with its own tenant's rows; tasks/get and tasks/cancel of one tenant's
// task at the other's host answer Unknown task, to the other tenant's
// member and to the task's own caller, a member of both; each task's row
// and work message hold its tenant; and the worker handles each work
// message in the tenant its claim carries. It skips without the database
// and in -short mode.
func TestGoServerKeepsMCPTasksInTheirTenantEndToEnd(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the Go server's tenant-scoped MCP tasks end to end in -short mode")
	}
	adminDSN := securityPostgresDSN()
	if adminDSN == "" {
		t.Skip("set SUPERSCHEMATIC_POSTGRES_TEST_DATABASE_URL to run the Go server's tenant-scoped MCP tasks against Postgres")
	}
	paths := testpaths.Local(t)
	archive := filepath.Join(paths.RulesGo, "lib", runtime.GOOS+"_"+runtime.GOARCH, "libsuperschematic_rules.a")
	if _, err := os.Stat(archive); err != nil {
		t.Skipf("the behaviors' core archive is not staged at %s", archive)
	}
	outputRoot := testpaths.TempDir(t)
	stageServices(t, paths, outputRoot, "labels-db", "labels-api",
		mcpTasksTenancyDBConfig, mcpTasksTenancyDBSchema, mcpTasksTenancyAPIConfig, mcpTasksTenancyAPISchema,
		func(service string, cfg *schemaconfig.SchemaConfig) {
			switch service {
			case "labels-db":
				cfg.Outputs = map[string]any{
					"types": map[string]any{"go": map[string]any{"enabled": true}},
					"sql":   map[string]any{"dialects": []any{"postgres"}},
				}
			case "labels-api":
				cfg.Outputs = map[string]any{
					"types": map[string]any{"go": map[string]any{"enabled": true}},
					"api":   map[string]any{"enabled": true, "language": APILanguageGo, "mcp": true},
				}
			}
		})
	apiDir := APIDir(outputRoot, "labels-api")
	mcpGo, err := os.ReadFile(filepath.Join(apiDir, "mcp.go"))
	if err != nil {
		t.Fatal(err)
	}
	if want := `var MCPTaskTables = runtimemcp.TaskTables{Tasks: "agent_task", Work: "agent_task_work_queue", TaskTenant: "tenant_id", WorkTenant: "tenant_id"}`; !strings.Contains(string(mcpGo), want) {
		t.Fatalf("mcp.go lacks %s:\n%s", want, mcpGo)
	}
	if err := os.MkdirAll(filepath.Join(apiDir, "testdata"), 0o755); err != nil {
		t.Fatal(err)
	}
	pgtest.WriteCreateSQL(t, filepath.Join(SQLDir(outputRoot, "labels-db"), "create.sql"), filepath.Join(apiDir, "testdata", "create.sql"))
	if err := os.WriteFile(filepath.Join(apiDir, "mcp_tasks_tenancy_test.go"), []byte(mcpTasksTenancyGoTest), 0o644); err != nil {
		t.Fatal(err)
	}
	env := []string{
		"CGO_LDFLAGS=" + archiveLDFlags(t),
		"MT_PG_ADMIN_DSN=" + adminDSN,
		"MT_PG_SCHEMA=mcp_tasks_tenancy_go_" + securityRandomHex(t),
		"MT_PG_ROLE=mcp_tasks_tenancy_go_app_" + securityRandomHex(t),
	}
	for _, args := range [][]string{{"mod", "tidy"}, {"vet", "."}, {"test", "-v", "-count=1", "-run", "TestMCPTasksTenancy", "."}} {
		goIn(t, apiDir, env, args...)
	}
}

// TestGoServerNamesTheTenantOfItsMCPTaskTables (#1269): on a database
// whose @mcpTasks tables tenancy scopes, and nothing else of the MCP
// endpoint's, the generated API hands the task set both tables' tenant
// column, and the server's worker of the work queue handles a message in
// the tenant its claim was enqueued in. The server builds, on Postgres
// and SQLite. It skips in -short mode.
func TestGoServerNamesTheTenantOfItsMCPTaskTables(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the build of a Go server with tenant-scoped MCP task tables in -short mode")
	}
	repoRoot := testpaths.TempDir(t)
	outputRoot := buildMCPWiringStackWith(t, repoRoot, func(schemas map[string]*ir.Schema, configs map[string]*schemaconfig.SchemaConfig) {
		withDurableMCP(schemas, configs)
		db := schemas[wiringDB]
		db.Tenancy = &ir.TenancyConfig{}
		for _, part := range []string{ir.MCPTasksPartTasks, ir.MCPTasksPartWork} {
			db.MCPTasksPart(part).TenantScoped = true
		}
		loaderaccess.Expand(db)
	}, "postgres", "sqlite")
	mcpGo, err := os.ReadFile(filepath.Join(APIDir(outputRoot, wiringAPI), "mcp.go"))
	if err != nil {
		t.Fatal(err)
	}
	if want := `TaskTenant: "tenant_id", WorkTenant: "tenant_id"}`; !strings.Contains(string(mcpGo), want) {
		t.Errorf("mcp.go lacks %s:\n%s", want, mcpGo)
	}
	if strings.Contains(string(mcpGo), "LogTenant") {
		t.Errorf("mcp.go names a tenant of the event tables, which are the deployment's:\n%s", mcpGo)
	}
	serverDir := servergen.ServerDir(outputRoot, wiringStack, wiringServer)
	main, err := os.ReadFile(filepath.Join(serverDir, servergen.MainFile))
	if err != nil {
		t.Fatal(err)
	}
	words := strings.Join(strings.Fields(string(main)), " ")
	if want := "tc, err := tenancy.RestoreForWorker(claim.TenantID) if err != nil { return err } ctx = tenancy.WithContext(ctx, tc) return fixtureAgentRunsGoApiMCPTasks.HandleWork(ctx, claim.Message.TaskId.String(), claim.Message.Action)"; !strings.Contains(words, want) {
		t.Errorf("main.go lacks %s:\n%s", want, main)
	}
	env := []string{"CGO_LDFLAGS=" + archiveLDFlags(t)}
	goIn(t, serverDir, env, "mod", "tidy")
	goIn(t, serverDir, env, "vet", ".")
}

// mcpTasksTenancyGoTest is the generated API's side of
// TestGoServerKeepsMCPTasksInTheirTenantEndToEnd, a test of its package.
const mcpTasksTenancyGoTest = `package labelsapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/jackc/pgx/v5/stdlib"
	"github.com/parable-work/superschematic/runtime/http/go/identity"
	runtimemcp "github.com/parable-work/superschematic/runtime/http/go/mcp"
	"github.com/parable-work/superschematic/runtime/http/go/tenancy"
	"github.com/parable-work/superschematic/runtime/http/go/worker"
	"go.uber.org/zap"

	api "example.com/schemas/api/labels-api"
	orm "example.com/schemas/orm/labels-db"
	dbtypes "example.com/schemas/types/go/labels-db"
)

const (
	alphaTenant = "55555555-5555-4555-8555-555555555555"
	betaTenant  = "66666666-6666-4666-8666-666666666666"
	alphaHost   = "alpha.labels.test"
	betaHost    = "beta.labels.test"
)

func TestMCPTasksTenancy(t *testing.T) {
	ctx := context.Background()
	adminDSN := os.Getenv("MT_PG_ADMIN_DSN")
	pgSchema := os.Getenv("MT_PG_SCHEMA")
	pgRole := os.Getenv("MT_PG_ROLE")
	// CI's Postgres takes a password off loopback.
	const pgPass = "testpass"
	ddl, err := os.ReadFile("testdata/create.sql")
	if err != nil {
		t.Fatal(err)
	}
	adminPool, err := pgxpool.New(ctx, adminDSN)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(adminPool.Close)
	if _, err := adminPool.Exec(ctx, "CREATE SCHEMA "+pgSchema); err != nil {
		t.Fatal(err)
	}
	if _, err := adminPool.Exec(ctx, "CREATE ROLE "+pgRole+" LOGIN PASSWORD '"+pgPass+"' NOSUPERUSER NOBYPASSRLS NOCREATEDB NOCREATEROLE"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		bg := context.Background()
		_, _ = adminPool.Exec(bg, "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE usename = $1", pgRole)
		_, _ = adminPool.Exec(bg, "DROP SCHEMA IF EXISTS "+pgSchema+" CASCADE")
		_, _ = adminPool.Exec(bg, "DROP OWNED BY "+pgRole)
		_, _ = adminPool.Exec(bg, "DROP ROLE IF EXISTS "+pgRole)
	})
	schemaCfg, err := pgxpool.ParseConfig(adminDSN)
	if err != nil {
		t.Fatal(err)
	}
	schemaCfg.ConnConfig.RuntimeParams["search_path"] = pgSchema + ",public"
	admin, err := pgxpool.NewWithConfig(ctx, schemaCfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	if _, err := admin.Exec(ctx, string(ddl)); err != nil {
		t.Fatalf("apply create.sql: %v", err)
	}
	for _, stmt := range []string{
		"GRANT USAGE ON SCHEMA " + pgSchema + " TO " + pgRole,
		"GRANT SELECT, INSERT, UPDATE, DELETE ON ALL TABLES IN SCHEMA " + pgSchema + " TO " + pgRole,
		"GRANT USAGE, SELECT ON ALL SEQUENCES IN SCHEMA " + pgSchema + " TO " + pgRole,
		"GRANT EXECUTE ON ALL FUNCTIONS IN SCHEMA " + pgSchema + " TO " + pgRole,
		"ALTER ROLE " + pgRole + " SET search_path TO " + pgSchema + ", public",
	} {
		if _, err := adminPool.Exec(ctx, stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	for _, ws := range [][2]string{{alphaTenant, alphaHost}, {betaTenant, betaHost}} {
		if _, err := admin.Exec(ctx, "INSERT INTO workspace (id, hostname, name) VALUES ($1::uuid, $2, $2)", ws[0], ws[1]); err != nil {
			t.Fatal(err)
		}
	}

	// The server's own connection: a role row-level security binds.
	u, err := url.Parse(adminDSN)
	if err != nil {
		t.Fatal(err)
	}
	u.User = url.UserPassword(pgRole, pgPass)
	cfg, err := pgxpool.ParseConfig(u.String())
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = pgSchema + ",public"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	var isSuper, bypasses bool
	if err := pool.QueryRow(ctx, "SELECT rolsuper, rolbypassrls FROM pg_roles WHERE rolname = current_user").Scan(&isSuper, &bypasses); err != nil || isSuper || bypasses {
		t.Fatalf("the server's role: rolsuper=%v rolbypassrls=%v (%v)", isSuper, bypasses, err)
	}
	db, err := orm.ConnectWithPool(pool)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	sqlDB := stdlib.OpenDBFromPool(pool)
	t.Cleanup(func() { _ = sqlDB.Close() })
	idStore, err := identity.NewSQLStore(sqlDB, identity.Postgres, []byte(dbtypes.IdentityDescriptor))
	if err != nil {
		t.Fatal(err)
	}
	idSvc, err := api.NewIdentity(idStore, identity.Config{})
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	role, err := idStore.CreateRole(ctx, "librarian", []string{"labels.read", "labels.write"})
	if err != nil {
		t.Fatal(err)
	}
	pwHash, err := identity.HashPassword("correct-horse-battery-staple", idSvc.Config().Argon2Params())
	if err != nil {
		t.Fatal(err)
	}
	// signUp is a user, a member of each of tenants with the role there:
	// their key and a bearer token.
	signUp := func(name string, tenants ...[2]string) (string, string) {
		t.Helper()
		email := name + "@labels.test"
		user, err := idStore.CreateUser(ctx, identity.NewUser{Login: email, Name: name, PasswordHash: pwHash, At: now})
		if err != nil {
			t.Fatal(err)
		}
		userUUID, _ := dbtypes.ParseIdentityUUID(user.ID)
		for _, tenant := range tenants {
			ws, _ := dbtypes.ParseIdentityUUID(tenant[0])
			if _, err := db.WorkspaceMember.CreateOne(ctx, &dbtypes.WorkspaceMember{Tenant: dbtypes.Workspace{Id: &ws}, User: dbtypes.Account{Id: &userUUID}}); err != nil {
				t.Fatal(err)
			}
			if err := idStore.GrantRole(orm.WithTenant(ctx, tenancy.NewForTest(tenant[0], tenant[1])), user.ID, role.ID, now); err != nil {
				t.Fatal(err)
			}
		}
		issued, err := idSvc.Login(ctx, identity.LoginInput{Login: email, Password: "correct-horse-battery-staple", Session: identity.TransportBearer})
		if err != nil || issued.Result.Token == nil {
			t.Fatalf("login of %s: %v", name, err)
		}
		return user.ID, *issued.Result.Token
	}
	alpha, beta := [2]string{alphaTenant, alphaHost}, [2]string{betaTenant, betaHost}
	annID, ann := signUp("ann", alpha)
	benID, ben := signUp("ben", beta)
	catID, cat := signUp("cat", alpha, beta)

	// The durable task set and the worker of its work queue, as the
	// generated entrypoint wires them.
	tasks, err := api.MCPTaskStore(sqlDB, runtimemcp.Postgres, runtimemcp.SQLTaskStoreOptions{
		Log:                func(err error) { t.Logf("MCP task: %v", err) },
		CurrentPermissions: runtimemcp.IdentityPermissions(idStore.UserRoles),
		TenantMember:       runtimemcp.IdentityTenantMember(idStore),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(tasks.Close)
	var mu sync.Mutex
	handled := map[string]int{}
	var failures []string
	work := db.AgentTaskWorkQueue()
	workerCtx, stopWorker := context.WithCancel(ctx)
	stopped := make(chan struct{})
	t.Cleanup(func() { stopWorker(); <-stopped })
	go func() {
		defer close(stopped)
		_ = worker.Run(workerCtx, worker.Queue{
			Name:  "AgentTaskWork",
			Lease: orm.AgentTaskWorkLease,
			Claim: func(ctx context.Context, n int, lease time.Duration) ([]worker.Message, error) {
				claims, err := work.Claim(ctx, n, lease)
				if err != nil {
					return nil, err
				}
				messages := make([]worker.Message, len(claims))
				for i, claim := range claims {
					messages[i] = worker.Message{
						ID:          claim.ID,
						Token:       claim.Token,
						Attempt:     claim.Attempt,
						Traceparent: claim.Traceparent,
						Handle: func(ctx context.Context) error {
							tc, err := tenancy.RestoreForWorker(claim.TenantID)
							if err != nil {
								return err
							}
							ctx = tenancy.WithContext(ctx, tc)
							err = tasks.HandleWork(ctx, claim.Message.TaskId.String(), claim.Message.Action)
							mu.Lock()
							defer mu.Unlock()
							handled[claim.TenantID+" "+claim.Message.Action]++
							if err != nil {
								failures = append(failures, err.Error())
							}
							return err
						},
					}
				}
				return messages, nil
			},
			Extend:   work.Extend,
			Complete: work.Complete,
			Fail:     work.Fail,
			Release:  work.Release,
			Prune:    work.Prune,
		}, worker.Options{Concurrency: runtimemcp.DefaultTaskWorkers, Logger: zap.NewNop()})
	}()

	router := chi.NewRouter()
	if err := api.RegisterRoutes(router, api.Config{DB: db, Identity: idSvc, Logger: zap.NewNop(), MCP: api.MCPOptions{Tasks: tasks}}); err != nil {
		t.Fatal(err)
	}
	serve := func(host, token, method, path string, body any, headers map[string]string) (int, map[string]any) {
		t.Helper()
		payload, _ := json.Marshal(body)
		req := httptest.NewRequest(method, "https://"+host+"/api"+path, bytes.NewReader(payload))
		req.Host = host
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		for key, value := range headers {
			req.Header.Set(key, value)
		}
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		var out map[string]any
		_ = json.Unmarshal(rec.Body.Bytes(), &out)
		if out == nil {
			out = map[string]any{"body": rec.Body.String()}
		}
		return rec.Code, out
	}
	// rpc is a request of the 2026-07-28 era, from a client with the
	// tasks extension, at a tenant's host: its result and its error.
	rpc := func(host, token, method string, params map[string]any) (map[string]any, map[string]any) {
		t.Helper()
		merged := map[string]any{"_meta": map[string]any{
			"io.modelcontextprotocol/protocolVersion":    "2026-07-28",
			"io.modelcontextprotocol/clientInfo":         map[string]any{"name": "tenancy-e2e", "version": "1.0.0"},
			"io.modelcontextprotocol/clientCapabilities": map[string]any{"extensions": map[string]any{"io.modelcontextprotocol/tasks": map[string]any{}}},
		}}
		for key, value := range params {
			merged[key] = value
		}
		status, answer := serve(host, token, http.MethodPost, "/mcp", map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": merged},
			map[string]string{"Accept": "application/json, text/event-stream", "Mcp-Protocol-Version": "2026-07-28", "Mcp-Method": method})
		result, _ := answer["result"].(map[string]any)
		failure, _ := answer["error"].(map[string]any)
		if result == nil && failure == nil {
			t.Fatalf("%s at %s answered %d %v", method, host, status, answer)
		}
		return result, failure
	}

	// A label in each tenant.
	for _, l := range [][3]string{{alphaHost, ann, "alpha's label"}, {betaHost, ben, "beta's label"}} {
		if status, body := serve(l[0], l[1], http.MethodPost, "/labels", map[string]any{"name": l[2]}, nil); status != http.StatusOK {
			t.Fatalf("create a label at %s: %d %v", l[0], status, body)
		}
	}

	// Each member calls the task tool at its own host: a task, which
	// completes with its own tenant's rows.
	runTask := func(host, token, own, others string) string {
		t.Helper()
		created, failure := rpc(host, token, "tools/call", map[string]any{"name": "list_labels", "arguments": map[string]any{}})
		id, _ := created["taskId"].(string)
		if created["resultType"] != "task" || id == "" {
			t.Fatalf("list_labels at %s answered %v %v", host, created, failure)
		}
		for deadline := time.Now().Add(20 * time.Second); ; {
			got, failure := rpc(host, token, "tasks/get", map[string]any{"taskId": id})
			if got["status"] == "completed" {
				result, _ := json.Marshal(got["result"])
				if got["result"].(map[string]any)["isError"] == true || !strings.Contains(string(result), own) || strings.Contains(string(result), others) {
					t.Fatalf("the task at %s completed with %s, want %q alone", host, result, own)
				}
				return id
			}
			if got["status"] != "working" || time.Now().After(deadline) {
				t.Fatalf("the task at %s is %v %v, want it completed", host, got, failure)
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	annTask := runTask(alphaHost, ann, "alpha's label", "beta's label")
	benTask := runTask(betaHost, ben, "beta's label", "alpha's label")
	catTask := runTask(alphaHost, cat, "alpha's label", "beta's label")

	// One tenant's task at the other's host is unknown: to the other
	// tenant's member, and to its own caller, a member of both.
	unknown := func(host, token, method, id string) {
		t.Helper()
		result, failure := rpc(host, token, method, map[string]any{"taskId": id, "inputResponses": map[string]any{}})
		if message, _ := failure["message"].(string); failure["code"] != float64(-32602) || !strings.HasPrefix(message, "Unknown task") {
			t.Errorf("%s of another tenant's task at %s answered %v %v, want Unknown task", method, host, result, failure)
		}
	}
	unknown(betaHost, ben, "tasks/get", annTask)
	unknown(alphaHost, ann, "tasks/get", benTask)
	unknown(betaHost, cat, "tasks/get", catTask)
	unknown(betaHost, cat, "tasks/cancel", catTask)
	unknown(betaHost, cat, "tasks/update", catTask)
	if got, failure := rpc(alphaHost, cat, "tasks/get", map[string]any{"taskId": catTask}); got["status"] != "completed" {
		t.Errorf("the task at its own host reads %v %v", got, failure)
	}

	// Each task's row and work message hold its tenant.
	pairs := func(query string) []string {
		t.Helper()
		rows, err := admin.Query(ctx, query)
		if err != nil {
			t.Fatal(err)
		}
		defer rows.Close()
		var out []string
		for rows.Next() {
			var a, b string
			if err := rows.Scan(&a, &b); err != nil {
				t.Fatal(err)
			}
			out = append(out, a+" "+b)
		}
		sort.Strings(out)
		return out
	}
	wantTasks := []string{alphaTenant + " " + annID, alphaTenant + " " + catID, betaTenant + " " + benID}
	sort.Strings(wantTasks)
	if got := pairs("SELECT tenant_id::text, caller_json->>'subject' FROM agent_task"); !reflect.DeepEqual(got, wantTasks) {
		t.Errorf("the tasks' tenants and callers = %v, want %v", got, wantTasks)
	}
	wantWork := []string{alphaTenant + " start", alphaTenant + " start", betaTenant + " start"}
	if got := pairs("SELECT tenant_id::text, action FROM agent_task_work_queue"); !reflect.DeepEqual(got, wantWork) {
		t.Errorf("the work messages' tenants = %v, want %v", got, wantWork)
	}

	// The worker handled each start message in its claim's tenant.
	wantHandled := map[string]int{alphaTenant + " start": 2, betaTenant + " start": 1}
	for deadline := time.Now().Add(20 * time.Second); ; {
		mu.Lock()
		got, failed := fmt.Sprint(handled), append([]string(nil), failures...)
		mu.Unlock()
		if len(failed) > 0 {
			t.Fatalf("the worker's handler failed: %v", failed)
		}
		if got == fmt.Sprint(wantHandled) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the worker handled %s, want %v", got, wantHandled)
		}
		time.Sleep(50 * time.Millisecond)
	}
}
`
