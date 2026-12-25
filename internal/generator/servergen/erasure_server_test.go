package servergen_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/rustrestgen"
	"github.com/parable-work/superschematic/internal/generator/servergen"
	"github.com/parable-work/superschematic/internal/generator/tsrestgen"
	"github.com/parable-work/superschematic/internal/loader/schemaconfig"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
	"github.com/parable-work/superschematic/stack/stacktest"
)

// erasureFixture is a stack that serves an API with @erasureOperations
// (#926) from its default server on the local target, in the language a
// test builds it in.
type erasureFixture struct {
	database, api, stack string
	// services is the folder of the database and the API.
	services string
}

// erasedWorkspace is fixture-erasure-api: an operator erases a workspace
// once another approves it, and a person at once.
var erasedWorkspace = erasureFixture{"fixture-erasure-db", "fixture-erasure-api", "erasure-stack", tsBehaviorsServicesRoot}

const erasureStackRoot = "testdata/erasure/services"

// order is the order a build-all builds the fixture in.
func (e erasureFixture) order() []string { return []string{e.database, e.api, e.stack} }

// databaseEnv is the variable that names the fixture's database to its
// server.
func (e erasureFixture) databaseEnv() string {
	return strings.ToUpper(strings.ReplaceAll(e.database, "-", "_")) + "_DATABASE_URL"
}

// load loads the fixture with the core registry and stacktest's fake
// target, the API generated in language, as outputs.api names it, and its
// database's DB service listing dialects in order.
func (e erasureFixture) load(t *testing.T, language string, dialects ...any) fixture {
	t.Helper()
	reg, err := generator.Assemble(registry.DefaultNaming(), &stacktest.Extension{})
	if err != nil {
		t.Fatal(err)
	}
	f := fixture{reg: reg, schemas: map[string]*ir.Schema{}, configs: map[string]*schemaconfig.SchemaConfig{}}
	for _, name := range e.order() {
		root := e.services
		if name == e.stack {
			root = erasureStackRoot
		}
		schema, cfg, err := loader.LoadServiceWithConfig(filepath.Join(root, name), loader.WithRegistry(reg))
		if err != nil {
			t.Fatalf("load %s: %v", name, err)
		}
		f.schemas[name], f.configs[name] = schema, cfg
	}
	enabled := map[string]any{"enabled": true}
	types := map[string]any{"go": enabled}
	switch language {
	case "TYPESCRIPT":
		types["typescript"] = enabled
	case "RUST":
		types["rust"] = enabled
	}
	f.configs[e.database].Outputs = map[string]any{
		"types": types,
		"sql":   map[string]any{"dialects": dialects},
	}
	f.configs[e.api].Outputs = map[string]any{
		"types": types,
		"api":   map[string]any{"enabled": true, "language": language},
	}
	// A public Go API's implementation brings its own end-user
	// authentication; the other languages' always do.
	f.configs[e.api].Public = true
	return f
}

// createSQL is the DDL of the fixture's database under repoRoot.
func (e erasureFixture) createSQL(repoRoot string) string {
	return filepath.Join(generator.SQLDir(filepath.Join(repoRoot, "schemas", "dist"), e.database), "create.sql")
}

// postgresSQL runs a statement on the Postgres at url with the pg package
// of dir, and returns a SELECT's rows as JSON.
func postgresSQL(t *testing.T, bun, dir, url string) func(sql string) string {
	t.Helper()
	script := filepath.Join(t.TempDir(), "postgres.ts")
	if err := os.WriteFile(script, []byte(`import { createRequire } from 'node:module';
import { join } from 'node:path';
const pg = createRequire(join(process.cwd(), 'package.json'))('pg');
const [url, sql] = process.argv.slice(2);
const client = new pg.Client({ connectionString: url });
await client.connect();
try {
  const result = await client.query(sql);
  if (sql.startsWith('SELECT')) console.log(JSON.stringify(result.rows));
} finally {
  await client.end();
}
`), 0o644); err != nil {
		t.Fatal(err)
	}
	return func(sql string) string {
		t.Helper()
		cmd := exec.Command(bun, "run", script, url, sql)
		cmd.Dir = dir
		output, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("postgres.ts %q: %v\n%s", sql, err, output)
		}
		return strings.TrimSpace(string(output))
	}
}

// goServer builds the fixture's Go server under repoRoot and returns its
// binary.
func (e erasureFixture) goServer(t *testing.T, repoRoot string) string {
	t.Helper()
	f := e.load(t, "GO", "postgres")
	f.build(t, repoRoot, testpaths.Local(t), e.order()...)
	moderationImplementation(t, filepath.Join(naming.Default().GoImplementationDir(repoRoot, e.api), "implementation.go"),
		"\t\"net/http\"\n", "\t\"net/http\"\n\t\"strings\"\n",
		"\tapi \"example.com/schemas/api/fixture-erasure-api\"\n",
		"\tapi \"example.com/schemas/api/fixture-erasure-api\"\n\t\"github.com/parable-work/superschematic/runtime/http/go/session\"\n\t\"github.com/parable-work/superschematic/runtime/schema/go/access\"\n",
		"\t\t\tapi.RespondError(w, r, http.StatusUnauthorized, \"Authentication required\")\n", `			token, sent := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer ")
			if !sent {
				api.RespondError(w, r, http.StatusUnauthorized, "Authentication required")
				return
			}
			held := strings.Split(token, "~")
			ctx := session.ContextWithCaller(r.Context(), session.Caller{Subject: held[0], Kind: access.KindUser})
			ctx = session.ContextWithRoles(ctx, []session.Role{{Name: "test", Permissions: held[1:]}})
			next.ServeHTTP(w, r.WithContext(ctx))
`)
	dir := servergen.ServerDir(filepath.Join(repoRoot, "schemas", "dist"), e.stack, e.api)
	goCommand(t, dir, "mod", "tidy")
	goCommand(t, dir, "vet", ".")
	binary := filepath.Join(t.TempDir(), "erasure-server")
	goCommand(t, dir, "build", "-o", binary, ".")
	return binary
}

// typeScriptServer builds the fixture's TypeScript server under repoRoot,
// type-checks it and its implementation, and returns its directory.
func (e erasureFixture) typeScriptServer(t *testing.T, bun, repoRoot string) string {
	t.Helper()
	paths := testpaths.Local(t)
	installTypeScriptRuntime(t, bun, paths)
	f := e.load(t, "TYPESCRIPT", "postgres")
	f.build(t, repoRoot, paths, e.order()...)
	out := filepath.Join(repoRoot, "schemas", "dist")
	install := exec.Command(bun, "install")
	install.Dir = out
	if output, err := install.CombinedOutput(); err != nil {
		testpaths.RequireOrSkipTS(t, fmt.Sprintf("bun install failed at the output root (likely offline): %v\n%s", err, output))
	}
	impl := naming.Default().TypeScriptImplementationDir(repoRoot, e.api)
	moderationImplementation(t, filepath.Join(impl, tsrestgen.ImplementationFile),
		"= () => async () => null;", `= () => async ctx => {
  if (ctx.bearerToken === undefined) return null;
  const [subject = '', ...permissions] = ctx.bearerToken.split('~');
  return { subject, permissions };
};`)
	dir := servergen.ServerDir(out, e.stack, e.api)
	tsc := filepath.Join(paths.HTTPRuntimeTypeScript, "node_modules", ".bin", "tsc")
	for _, checked := range []string{impl, dir} {
		cmd := exec.Command(tsc, "--noEmit", "-p", "tsconfig.json")
		cmd.Dir = checked
		if output, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("tsc in %s: %v\n%s", checked, err, output)
		}
	}
	return dir
}

// rustServer builds the fixture's Rust server under repoRoot and returns
// its binary.
func (e erasureFixture) rustServer(t *testing.T, cargo, repoRoot string) string {
	t.Helper()
	paths := testpaths.Local(t)
	f := e.load(t, "RUST", "postgres")
	f.build(t, repoRoot, paths, e.order()...)
	moderationImplementation(t, filepath.Join(naming.Default().RustImplementationDir(repoRoot, e.api), rustrestgen.ImplementationLib),
		"use superschematic_http_runtime::{ApiError, Authenticator, Principal};", "use superschematic_http_runtime::{bearer_token, ApiError, Authenticator, Principal};",
		"async fn authenticate(&self, _request: &Parts)", "async fn authenticate(&self, request: &Parts)",
		"        Ok(None)\n", `        Ok(bearer_token(&request.headers).map(|token| {
            let mut held = token.split('~');
            Principal::new(held.next().unwrap_or_default(), held)
        }))
`)
	// The entrypoint builds a mirror of the implementation.
	f.build(t, repoRoot, paths, e.stack)
	out, target := filepath.Join(repoRoot, "schemas", "dist"), rustTargetDir(t)
	cargoCommand(t, cargo, out, target, "clippy", "--locked", "--workspace", "--quiet", "--", "-D", "warnings")
	cargoCommand(t, cargo, out, target, "build", "--locked", "--workspace", "--quiet")
	return filepath.Join(target, "debug", e.api)
}

// TestGoServerErases builds the Go server of an API with
// @erasureOperations (#926) and erases a workspace over HTTP, on Postgres.
func TestGoServerErases(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}
	postgres := moderationPostgres(t)
	t.Parallel()
	e, bun, repoRoot := erasedWorkspace, moderationBun(t), testpaths.TempDir(t)
	runtime := testpaths.Local(t).HTTPRuntimeTypeScript
	binary := e.goServer(t, repoRoot)
	database := identitySchemaTS(t, bun, runtime, postgres, e.createSQL(repoRoot))
	erases(t, start(t, binary, e.databaseEnv()+"="+plainSpaces(database)), postgresSQL(t, bun, runtime, database))
}

// TestTypeScriptServerErases is TestGoServerErases for the TypeScript
// server, which Bun runs.
func TestTypeScriptServerErases(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}
	postgres := moderationPostgres(t)
	t.Parallel()
	e, bun, repoRoot := erasedWorkspace, moderationBun(t), testpaths.TempDir(t)
	runtime := testpaths.Local(t).HTTPRuntimeTypeScript
	dir := e.typeScriptServer(t, bun, repoRoot)
	database := identitySchemaTS(t, bun, runtime, postgres, e.createSQL(repoRoot))
	erases(t, bunServer(t, bun, dir, e.databaseEnv()+"="+database), postgresSQL(t, bun, runtime, database))
}

// TestRustServerErases is TestGoServerErases for the Rust server.
func TestRustServerErases(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping cargo build in -short mode")
	}
	cargo, err := exec.LookPath("cargo")
	if err != nil {
		t.Skip("cargo not available; skipping the Rust build")
	}
	postgres := moderationPostgres(t)
	e, bun, repoRoot := erasedWorkspace, moderationBun(t), testpaths.TempDir(t)
	runtime := testpaths.Local(t).HTTPRuntimeTypeScript
	binary := e.rustServer(t, cargo, repoRoot)
	database := identitySchemaTS(t, bun, runtime, postgres, e.createSQL(repoRoot))
	erases(t, start(t, binary, e.databaseEnv()+"="+plainSpaces(database)), postgresSQL(t, bun, runtime, database))
}

// TestErasureRefusesSQLite refuses, in each language, the server of an API
// that erases rows of a database that lists sqlite first, for which no
// runtime has an erasure store: in a build, and in a check that writes
// nothing.
func TestErasureRefusesSQLite(t *testing.T) {
	const want = "schema fixture-erasure-api: WorkspaceErasure declares @erasureOperations (#926), and fixture-erasure-db lists sqlite first in its outputs.sql.dialects: a server's erasure service runs on Postgres alone"
	for _, language := range []string{"GO", "TYPESCRIPT", "RUST"} {
		t.Run(language, func(t *testing.T) {
			t.Parallel()
			e, repoRoot, paths := erasedWorkspace, testpaths.TempDir(t), testpaths.Local(t)
			check := func(dialects ...any) (error, error) {
				f := e.load(t, language, dialects...)
				f.build(t, repoRoot, paths, e.database)
				opts := f.options(repoRoot, paths)
				_, err := generator.Run(f.schemas[e.api], f.configs[e.api], opts)
				return generator.CheckPreflight(f.schemas[e.api], f.configs[e.api], opts), err
			}
			preflight, build := check("sqlite", "postgres")
			for step, err := range map[string]error{"check": preflight, "build": build} {
				if err == nil || !strings.Contains(err.Error(), want) {
					t.Errorf("the %s = %v, want %q", step, err, want)
				}
			}
			if preflight, build := check("postgres", "sqlite"); preflight != nil || build != nil {
				t.Errorf("over a database that lists postgres first the check = %v and the build = %v", preflight, build)
			}
		})
	}
}

// TestErasureOfFilesNeedsTheirPurger builds each language's server of an
// API whose workspace reaches the files of its projects. The server refuses
// to start until its implementation says how their objects are deleted,
// which the schema does not.
func TestErasureOfFilesNeedsTheirPurger(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}
	postgres := moderationPostgres(t)
	e, bun := erasedWorkspace, moderationBun(t)
	runtime := testpaths.Local(t).HTTPRuntimeTypeScript
	// A copy of the fixture, whose tsconfig.base.json finds the packages at
	// the repository's.
	testdata, copied := filepath.Dir(tsBehaviorsServicesRoot), t.TempDir()
	repository, err := filepath.Abs(filepath.Join("..", "..", ".."))
	if err != nil {
		t.Fatal(err)
	}
	config, err := os.ReadFile(filepath.Join(testdata, "tsconfig.base.json"))
	if err != nil {
		t.Fatal(err)
	}
	absolute := strings.ReplaceAll(string(config), `"../../../../`, `"`+filepath.ToSlash(repository)+"/")
	if err := os.WriteFile(filepath.Join(copied, "tsconfig.base.json"), []byte(absolute), 0o644); err != nil {
		t.Fatal(err)
	}
	e.services = filepath.Join(copied, "services")
	for _, name := range []string{e.database, e.api} {
		if err := os.CopyFS(filepath.Join(e.services, name), os.DirFS(filepath.Join(tsBehaviorsServicesRoot, name))); err != nil {
			t.Fatal(err)
		}
	}
	moderationImplementation(t, filepath.Join(e.services, e.database, "src", "workspace.schema.ts"),
		"import { AutoGenerate,", "import { attachments, AutoGenerate,",
		"@versioned\n", "@versioned\n@attachments<Project>({ released: FileReleased })\n",
		"// A project,", "@queue()\nexport abstract class FileReleased {}\n\n// A project,")
	refuses := func(t *testing.T, repoRoot, dir, name string, args ...string) {
		t.Helper()
		database := identitySchemaTS(t, bun, runtime, postgres, e.createSQL(repoRoot))
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, name, args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), e.databaseEnv()+"="+plainSpaces(database), "PORT="+freePort(t))
		output, err := cmd.CombinedOutput()
		if err == nil || ctx.Err() != nil || !strings.Contains(string(output), "the erasure of fixture-erasure-api reaches files (#926), whose objects no one deletes") {
			t.Errorf("the server with no purger of objects: %v\n%s", err, output)
		}
	}
	t.Run("GO", func(t *testing.T) {
		t.Parallel()
		repoRoot := testpaths.TempDir(t)
		refuses(t, repoRoot, repoRoot, e.goServer(t, repoRoot))
	})
	t.Run("TYPESCRIPT", func(t *testing.T) {
		t.Parallel()
		repoRoot := testpaths.TempDir(t)
		refuses(t, repoRoot, e.typeScriptServer(t, bun, repoRoot), bun, servergen.TypeScriptMainFile)
	})
	t.Run("RUST", func(t *testing.T) {
		cargo, err := exec.LookPath("cargo")
		if err != nil {
			t.Skip("cargo not available; skipping the Rust build")
		}
		repoRoot := testpaths.TempDir(t)
		refuses(t, repoRoot, repoRoot, e.rustServer(t, cargo, repoRoot))
	})
}

// plainSpaces is the database URL with its spaces as pgx and tokio-postgres
// read them, which take a + as it is.
func plainSpaces(url string) string { return strings.ReplaceAll(url, "+", "%20") }

// erases submits, reviews, approves and drains erasures over the routes of
// s, the server of erasedWorkspace, whose tokens name a caller and its
// permissions, and whose database sql runs a statement on.
func erases(t *testing.T, s *started, sql func(string) string) {
	t.Helper()
	const (
		erased, kept   = "0190a1b2-0000-7000-8000-000000000001", "0190a1b2-0000-7000-8000-000000000002"
		person, friend = "0190a1b2-0000-7000-8000-000000000003", "0190a1b2-0000-7000-8000-000000000004"
		operator       = "0190a1b2-0000-7000-8000-0000000000a1"
		approver       = "0190a1b2-0000-7000-8000-0000000000b1"
		request        = "0190a1b2-0000-7000-8000-0000000000c1"
		second         = "0190a1b2-0000-7000-8000-0000000000c2"
		third          = "0190a1b2-0000-7000-8000-0000000000c3"
		fourth         = "0190a1b2-0000-7000-8000-0000000000c4"
	)
	b62 := func(id string) string { return base62UUID(t, id) }
	sql(fmt.Sprintf(`INSERT INTO workspace (id, name) VALUES ('%[1]s', 'erased'), ('%[2]s', 'kept');
INSERT INTO project (id, workspace_id, name) VALUES ('%[1]s', '%[1]s', 'one'), ('%[2]s', '%[2]s', 'two');
UPDATE project SET name = name || ' renamed';
INSERT INTO task (task_id, project_id, title) VALUES ('%[1]s', '%[1]s', 'one'), ('%[2]s', '%[2]s', 'two');
INSERT INTO receipt (id, workspace_id, total, payer) VALUES ('%[1]s', '%[1]s', 1, 'Ada'), ('%[2]s', '%[2]s', 2, 'Bo');
INSERT INTO person (id, name) VALUES ('%[3]s', 'Cy'), ('%[4]s', 'Di')`, erased, kept, person, friend))

	requester, admin := b62(operator)+"~erasure.admin", b62(approver)+"~erasure.admin"
	expect := func(as, method, path, body string, wantStatus int, wantCode string) map[string]any {
		t.Helper()
		return moderationExpect(t, s, as, method, path, body, wantStatus, wantCode)
	}
	submit := func(request, root string) string {
		return fmt.Sprintf(`{"requestId":%q,"rootId":%q}`, b62(request), b62(root))
	}
	const workspaces = "/api/erasure/workspace"
	path := workspaces + "/" + b62(request)

	if status, _, _ := moderationCall(t, s, b62(operator), http.MethodPost, workspaces, submit(request, erased)); status != http.StatusForbidden {
		t.Errorf("a submission without the permission = %d, want 403", status)
	}
	if status, _, _ := moderationCall(t, s, requester, http.MethodGet, path, ""); status != http.StatusNotFound {
		t.Errorf("the status of no request = %d, want 404", status)
	}
	submitted := expect(requester, http.MethodPost, workspaces, submit(request, erased), http.StatusOK, "")
	for field, want := range map[string]any{"id": b62(request), "rootType": "Workspace", "rootId": b62(erased), "stage": "submitted", "requestedBy": b62(operator)} {
		if submitted[field] != want {
			t.Errorf("the submission's %s is %v, want %v", field, submitted[field], want)
		}
	}
	if created, _ := submitted["createdAt"].(string); !strings.HasPrefix(created, "20") {
		t.Errorf("the submission's createdAt is %v, want a time", submitted["createdAt"])
	}
	// The same request again is the one it made; another for its root is
	// refused.
	expect(requester, http.MethodPost, workspaces, submit(request, erased), http.StatusOK, "")
	expect(requester, http.MethodPost, workspaces, submit(second, erased), http.StatusConflict, "conflict")

	if status := expect(requester, http.MethodGet, path, "", http.StatusOK, ""); status["stage"] != "submitted" {
		t.Errorf("the status is %v", status)
	}
	// Another root's routes know nothing of the request, whose callers hold
	// another permission.
	if status, _, _ := moderationCall(t, s, b62(operator)+"~people.erase", http.MethodGet, "/api/erasure/person/"+b62(request), ""); status != http.StatusNotFound {
		t.Errorf("a workspace's request on the person's routes = %d, want 404", status)
	}

	inventoried := expect(requester, http.MethodPost, path+"/drain", "", http.StatusOK, "")
	digest, _ := inventoried["inventoryDigest"].(string)
	if inventoried["stage"] != "inventoried" || digest == "" {
		t.Fatalf("the drain of the submission is %v, want it inventoried", inventoried)
	}
	inventory := expect(requester, http.MethodGet, path+"/inventory", "", http.StatusOK, "")
	if inventory["requestId"] != b62(request) || inventory["inventoryDigest"] != digest {
		t.Errorf("the inventory is %v", inventory)
	}
	var tables []string
	chunks, _ := inventory["chunks"].([]any)
	for _, chunk := range chunks {
		chunk, _ := chunk.(map[string]any)
		payload, _ := chunk["payload"].(map[string]any)
		keys, _ := json.Marshal(payload["keys"])
		tables = append(tables, fmt.Sprintf("%v %v%s", chunk["storeKind"], payload["typeName"], keys))
	}
	listed := strings.Join(tables, "\n")
	for _, table := range []string{"Receipt", "Task", "Project", "Workspace"} {
		if !strings.Contains(listed, fmt.Sprintf("db %s[%q]", table, erased)) {
			t.Errorf("the inventory lacks the %s of the workspace:\n%s", table, listed)
		}
	}
	if len(chunks) != 4 || strings.Contains(listed, kept) {
		t.Errorf("the inventory is\n%s\nwant one row of each of four tables", listed)
	}

	expect(admin, http.MethodPost, path+"/approve", `{"inventoryDigest":"another"}`, http.StatusConflict, "digest_mismatch")
	approved := expect(admin, http.MethodPost, path+"/approve", fmt.Sprintf(`{"inventoryDigest":%q}`, digest), http.StatusOK, "")
	if approved["stage"] != "approved" || approved["approvedBy"] != b62(approver) || approved["approvedAt"] == nil {
		t.Errorf("the approval is %v", approved)
	}
	deleted := expect(admin, http.MethodPost, path+"/drain", "", http.StatusOK, "")
	if deleted["stage"] != "deleted" || deleted["completedAt"] == nil {
		t.Fatalf("the drain of the approved request is %v, want it deleted", deleted)
	}
	expect(admin, http.MethodPost, path+"/abort", "", http.StatusConflict, "erasure_irreversible")

	// The workspace's rows and their history are gone, and the other's stay.
	for query, want := range map[string]string{
		`SELECT id FROM workspace`:                                      fmt.Sprintf(`[{"id":"%s"}]`, kept),
		`SELECT id, name FROM project`:                                  fmt.Sprintf(`[{"id":"%s","name":"two renamed"}]`, kept),
		`SELECT DISTINCT id FROM project_history`:                       fmt.Sprintf(`[{"id":"%s"}]`, kept),
		`SELECT task_id FROM task`:                                      fmt.Sprintf(`[{"task_id":"%s"}]`, kept),
		`SELECT id, workspace_id, payer FROM receipt ORDER BY id`:       fmt.Sprintf(`[{"id":"%[1]s","workspace_id":null,"payer":null},{"id":"%[2]s","workspace_id":"%[2]s","payer":"Bo"}]`, erased, kept),
		`SELECT requested_by, approved_by FROM erasure_request`:         fmt.Sprintf(`[{"requested_by":"%s","approved_by":"%s"}]`, operator, approver),
		`SELECT count(*)::int AS n FROM person`:                         `[{"n":2}]`,
		`SELECT count(*)::int AS n FROM erasure_manifest_chunk`:         `[{"n":4}]`,
		`SELECT id FROM erasure_manifest_chunk WHERE purged_at IS NULL`: `[]`,
	} {
		if got := sql(query); got != want {
			t.Errorf("%s = %s, want %s", query, got, want)
		}
	}

	// An abort before the purge leaves the workspace.
	expect(requester, http.MethodPost, workspaces, submit(third, kept), http.StatusOK, "")
	if aborted := expect(admin, http.MethodPost, workspaces+"/"+b62(third)+"/abort", "", http.StatusOK, ""); aborted["stage"] != "aborted" || aborted["abortedAt"] == nil {
		t.Errorf("the abort is %v", aborted)
	}

	// A person's erasure needs no approval, and its requester may be no
	// user of the database.
	const people = "/api/erasure/person"
	expect("a-service~people.erase", http.MethodPost, people, submit(fourth, person), http.StatusOK, "")
	gone := expect("a-service~people.erase", http.MethodPost, people+"/"+b62(fourth)+"/drain", "", http.StatusOK, "")
	if gone["stage"] == "approved" {
		gone = expect("a-service~people.erase", http.MethodPost, people+"/"+b62(fourth)+"/drain", "", http.StatusOK, "")
	}
	if gone["stage"] != "deleted" || gone["requestedBy"] != nil {
		t.Errorf("the person's drain is %v, want it deleted and requested by no user", gone)
	}
	if got, want := sql(`SELECT id FROM person`), fmt.Sprintf(`[{"id":"%s"}]`, friend); got != want {
		t.Errorf("the people left are %s, want %s", got, want)
	}
}
