package generator

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/parable-work/superschematic/internal/pgtest"
	"github.com/parable-work/superschematic/internal/testpaths"
)

const (
	leasedRowsDBConfig = `{
  "name": "leased-rows-db",
  "kind": "DB",
  "outputs": {
    "sql": { "dialects": ["postgres"] },
    "types": { "go": { "enabled": true } }
  }
}`
	leasedRowsDBSchema = `import { Generic, Identity } from "superscalar";
import { jsonField } from "@superschematic/schema";
import { Assignment, AutoGenerate, JsonField, Lease, Retries, Workflow, key } from "@superschematic/db";

// A job's own caps, in place of its config's.
@jsonField
export abstract class JobCaps {
  timeout?: Generic.Int64;
  totalAttempts?: Generic.Int64;
}

// What a job's attempts built, a member at a time.
@jsonField
export abstract class JobOutput {
  image?: string;
  digest?: string;
}

// A build a worker leases and writes with its token. A timeout waits a
// minute in waiting, and then moves it back to queued whoever holds it.
export abstract class Job
  implements
    Lease<Job, { ttlMs: 600000; requireToken: true; exemptCallers: ["Retries"] }>,
    Retries<Job, {
      classes: { timeout: { attempts: 3; backoff: { firstMs: 60000; maxMs: 60000 } } };
      totalAttempts: 5;
      limitsField: "caps";
      resultField: "output";
      exhaustedState: "failed";
      from: ["running"];
      then: { transition: "queued"; from: ["waiting"] };
    }>
{
  @key
  id: AutoGenerate<Identity.UUID>;
  title: string;
  caps?: JsonField<JobCaps>;
  output?: JsonField<JobOutput>;
  status: Workflow<{
    states: ["queued", "running", "waiting", "done", "failed"];
    transitions: [
      { from: "queued"; to: "running" },
      { from: "running"; to: "waiting" },
      { from: "waiting"; to: "queued" },
      { from: "running"; to: "done" },
      { from: "running"; to: "failed" }
    ];
  }>;
}

// A problem whose lease its assignee takes, once it has one.
export abstract class Problem
  implements
    Lease<Problem, {}>,
    Assignment<Problem, { assign: "problems.assign"; acquireOnly: true }>
{
  @key
  id: AutoGenerate<Identity.UUID>;
  title: string;
}
`
	leasedRowsAPIConfig = `{
  "name": "leased-rows-api",
  "kind": "API",
  "dependencies": [
    { "name": "leased-rows-db", "kind": "DB" }
  ],
  "outputs": {
    "api": { "enabled": true, "language": "GO" },
    "types": { "go": { "enabled": true } }
  }
}`
	leasedRowsAPISchema = `import { Identity } from "superscalar";
import { Authenticated, HttpMethod, auth, behaviorOperations, behaviorWorker, rest, source, tableOperation } from "@superschematic/api";
import { Job, Problem } from "@schemas/leased-rows-db";

@source(Job)
export abstract class JobView {
  id: Identity.UUID;
  title: string;
  status: string;
}

@source(Problem)
export abstract class ProblemView {
  id: Identity.UUID;
  title: string;
}

@source(Problem)
export abstract class CreateProblemInput {
  title: string;
}

export class Work extends Authenticated {
  @rest(HttpMethod.GET, "jobs/{id}")
  @tableOperation()
  getJob(id: Identity.UUID): JobView {
    throw new Error("schema declaration only");
  }

  @rest(HttpMethod.POST, "problems")
  @tableOperation()
  createProblem(input: CreateProblemInput): ProblemView {
    throw new Error("schema declaration only");
  }
}

@behaviorOperations(Job)
@auth
export abstract class JobActions {}

@behaviorOperations(Problem)
@auth
export abstract class ProblemActions {}

@behaviorWorker(Job)
export abstract class JobDeadlines {}

@behaviorWorker(Problem)
export abstract class ProblemDeadlines {}
`
)

// TestLeasedRowsGoServerOnPostgres (#1260) builds a database whose Job
// leases its rows and names Retries in exemptCallers, caps its retries with
// a @jsonField class (limitsField) and keeps its result in a field of
// another (resultField), and whose Problem is an Assignment with acquireOnly beside
// Lease; builds an API of both; and runs leasedRowsTest in the generated
// API module: the jobs created through the ORM with caps of the class, the
// behaviors' operations called over HTTP, and the generated worker's queue
// run in process. It skips without the core's static archive
// (scripts/rules-archive.sh), without the database
// behaviorServerDatabaseEnv names, and in -short mode.
func TestLeasedRowsGoServerOnPostgres(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the generated Go server and worker of leased rows in -short mode")
	}
	if os.Getenv(behaviorServerDatabaseEnv) == "" {
		t.Skip("set " + behaviorServerDatabaseEnv + " to run the generated Go server and worker of leased rows against Postgres")
	}
	paths := testpaths.Local(t)
	archive := filepath.Join(paths.RulesGo, "lib", runtime.GOOS+"_"+runtime.GOARCH, "libsuperschematic_rules.a")
	if _, err := os.Stat(archive); err != nil {
		t.Skipf("the behaviors' core's archive is not staged at %s: run scripts/rules-archive.sh (make rules-archive)", archive)
	}
	outputRoot := testpaths.TempDir(t)
	stageSecurityServices(
		t, paths, outputRoot,
		"leased-rows-db", "leased-rows-api",
		leasedRowsDBConfig, leasedRowsDBSchema, leasedRowsAPIConfig, leasedRowsAPISchema,
		APILanguageGo, []any{"postgres"},
	)
	apiDir := APIDir(outputRoot, "leased-rows-api")
	if err := os.MkdirAll(filepath.Join(apiDir, "testdata"), 0o755); err != nil {
		t.Fatal(err)
	}
	pgtest.WriteCreateSQL(t, filepath.Join(SQLDir(outputRoot, "leased-rows-db"), "create.sql"), filepath.Join(apiDir, "testdata", "create.sql"))
	if err := os.WriteFile(filepath.Join(apiDir, "behavior_leased_rows_server_test.go"), []byte(leasedRowsTest), 0o644); err != nil {
		t.Fatal(err)
	}
	env := []string{"CGO_LDFLAGS=" + archiveLDFlags(t)}
	for _, args := range [][]string{{"mod", "tidy"}, {"vet", "./..."}, {"test", "-v", "-count=1", "-run", "TestLeasedRows", "."}} {
		goIn(t, apiDir, env, args...)
	}
}

// leasedRowsTest runs in the generated module of leased-rows-api, on a
// schema of its own in the Postgres behaviorServerDatabaseEnv names, with a
// test authenticator in front of the routes.
const leasedRowsTest = `package leasedrowsapi_test

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/parable-work/superschematic/runtime/http/go/session"
	"github.com/parable-work/superschematic/runtime/http/go/worker"
	"go.uber.org/zap"

	api "example.com/schemas/api/leased-rows-api"
	orm "example.com/schemas/orm/leased-rows-db"
	dbtypes "example.com/schemas/types/go/leased-rows-db"
)

// authenticate puts Authorization: Bearer <subject>[:<permission>] on the
// request as its caller.
func authenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok {
			subject, held, _ := strings.Cut(token, ":")
			var permissions []string
			if held != "" {
				permissions = []string{held}
			}
			ctx := session.ContextWithPrincipalID(r.Context(), subject)
			r = r.WithContext(session.ContextWithRoles(ctx, []session.Role{{Name: "test", Permissions: permissions}}))
		}
		next.ServeHTTP(w, r)
	})
}

func openDatabase(t *testing.T) (*orm.Database, *pgxpool.Pool) {
	t.Helper()
	ctx := context.Background()
	url := os.Getenv("` + behaviorServerDatabaseEnv + `")
	admin, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	schema := fmt.Sprintf("leased_rows_go_%d", time.Now().UnixNano())
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = admin.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE") })
	cfg, err := pgxpool.ParseConfig(url)
	if err != nil {
		t.Fatal(err)
	}
	cfg.ConnConfig.RuntimeParams["search_path"] = schema + ",public"
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	ddl, err := os.ReadFile("testdata/create.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := pool.Exec(ctx, string(ddl)); err != nil {
		pool.Close()
		t.Fatalf("apply create.sql: %v", err)
	}
	db, err := orm.ConnectWithPool(pool)
	if err != nil {
		pool.Close()
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	return db, pool
}

func TestLeasedRows(t *testing.T) {
	ctx := context.Background()
	db, pool := openDatabase(t)
	router := chi.NewRouter()
	router.Use(authenticate)
	if err := api.RegisterRoutes(router, api.Config{DB: db, Logger: zap.NewNop()}); err != nil {
		t.Fatal(err)
	}
	// subject is a UUID in the wire form the identity runtime gives a
	// principal's.
	subject := func(n int) string {
		id, err := dbtypes.ParseIdentityUUID(fmt.Sprintf("%08d-0000-4000-8000-000000000000", n))
		if err != nil {
			t.Fatal(err)
		}
		return id.String()
	}
	lead, ada, bob := subject(1), subject(2), subject(3)
	call := func(t *testing.T, caller, method, path string, body map[string]any) (int, map[string]any) {
		t.Helper()
		payload, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(method, "https://work.test/api"+path, bytes.NewReader(payload))
		req.Header.Set("Authorization", "Bearer "+caller)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)
		var out map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
			t.Fatalf("%s %s answered %d %s", method, path, rec.Code, rec.Body)
		}
		return rec.Code, out
	}
	answered := func(t *testing.T, caller, method, path string, body map[string]any) map[string]any {
		t.Helper()
		status, out := call(t, caller, method, path, body)
		data, _ := out["data"].(map[string]any)
		if status != http.StatusOK || data == nil {
			t.Fatalf("%s %s answered %d %v, want 200", method, path, status, out)
		}
		return data
	}
	vetoed := func(t *testing.T, caller, path string, body map[string]any, vetoCode string) {
		t.Helper()
		status, out := call(t, caller, "POST", path, body)
		details, _ := out["details"].(map[string]any)
		if status != http.StatusConflict || details["vetoCode"] != vetoCode {
			t.Fatalf("POST %s answered %d %v, want 409 %s", path, status, out, vetoCode)
		}
	}
	// column is a row's id as its column holds it.
	column := func(t *testing.T, id string) string {
		t.Helper()
		key, err := dbtypes.ParseIdentityUUID(id)
		if err != nil {
			t.Fatal(err)
		}
		return key.ToUUID().String()
	}
	with := func(token int, body map[string]any) map[string]any {
		body["preconditions"] = map[string]any{"Lease": map[string]any{"token": token}}
		return body
	}
	// running is a job created with caps, which ada leases and starts.
	running := func(t *testing.T, caps *dbtypes.JobCaps) string {
		t.Helper()
		row, err := db.GetJobRepository().CreateOne(ctx, &orm.JobCreate{Title: "Build", Caps: caps})
		if err != nil {
			t.Fatal(err)
		}
		id := row.Id.String()
		answered(t, ada, "POST", "/job/"+id+"/lease/acquire", map[string]any{})
		answered(t, ada, "POST", "/job/"+id+"/status/transition", with(1, map[string]any{"to": "running"}))
		return id
	}

	t.Run("a row's caps, of its @jsonField class, stand in place of the config's", func(t *testing.T) {
		one := dbtypes.GenericInt64(1)
		capped := running(t, &dbtypes.JobCaps{Timeout: &one})
		first := answered(t, ada, "POST", "/job/"+capped+"/retries/record-attempt", with(1, map[string]any{"failure": "timeout"}))
		if first["exhausted"] != true {
			t.Fatalf("the first timeout of a job capped at one answered %v, want exhausted", first)
		}
		if got := answered(t, lead, "GET", "/jobs/"+capped, nil)["status"]; got != "failed" {
			t.Fatalf("the job is %v, want failed", got)
		}
		plain := running(t, nil)
		if second := answered(t, ada, "POST", "/job/"+plain+"/retries/record-attempt", with(1, map[string]any{"failure": "timeout"})); second["exhausted"] != false {
			t.Fatalf("the first timeout of a job with no caps of its own answered %v, want not exhausted", second)
		}
	})

	t.Run("a success writes its result to resultField", func(t *testing.T) {
		id := running(t, nil)
		answered(t, ada, "POST", "/job/"+id+"/retries/record-attempt", with(1, map[string]any{"result": map[string]any{"image": "sha256:1"}}))
		var output string
		if err := pool.QueryRow(ctx, "SELECT output->>'image' FROM job WHERE id = $1", column(t, id)).Scan(&output); err != nil || output != "sha256:1" {
			t.Fatalf("the job's output holds image %q, %v", output, err)
		}
	})

	t.Run("the deadline of a use exemptCallers names moves a row another principal holds, and its lease stays", func(t *testing.T) {
		id := running(t, nil)
		answered(t, ada, "POST", "/job/"+id+"/retries/record-attempt", with(1, map[string]any{"failure": "timeout"}))
		answered(t, ada, "POST", "/job/"+id+"/status/transition", with(1, map[string]any{"to": "waiting"}))
		vetoed(t, bob, "/job/"+id+"/status/transition", with(1, map[string]any{"to": "queued"}), "held_by_another")
		// The backoff is past: its stored end and its deadline both.
		for _, statement := range []string{
			"UPDATE job SET retries_retry_at = now() WHERE id = $1",
			"UPDATE job_deadline_queue SET due_at = now() WHERE row_key = $1 AND name = 'retry' AND state = 'ready'",
		} {
			tag, err := pool.Exec(ctx, statement, column(t, id))
			if err != nil || tag.RowsAffected() != 1 {
				t.Fatalf("%s: %v, %d rows", statement, err, tag.RowsAffected())
			}
		}
		runCtx, stop := context.WithCancel(ctx)
		stopped := make(chan error, 1)
		go func() {
			stopped <- worker.RunAll(runCtx, api.JobDeadlinesQueues(db, zap.NewNop()), worker.Options{Concurrency: 1, Idle: 50 * time.Millisecond})
		}()
		status := any("waiting")
		for end := time.Now().Add(10 * time.Second); status == "waiting" && time.Now().Before(end); time.Sleep(50 * time.Millisecond) {
			status = answered(t, lead, "GET", "/jobs/"+id, nil)["status"]
		}
		stop()
		if err := <-stopped; err != nil {
			t.Fatalf("the worker: %v", err)
		}
		if status != "queued" {
			t.Fatalf("the job is %v after its backoff, want queued", status)
		}
		vetoed(t, bob, "/job/"+id+"/lease/acquire", map[string]any{}, "held_by_another")
		answered(t, ada, "POST", "/job/"+id+"/status/transition", with(1, map[string]any{"to": "running"}))
	})

	t.Run("an Assignment with acquireOnly keeps the lease for its assignee", func(t *testing.T) {
		id := answered(t, lead, "POST", "/problems", map[string]any{"title": "Flaky"})["id"].(string)
		answered(t, lead+":problems.assign", "POST", "/problem/"+id+"/seats/take-seat", map[string]any{"seat": "assignee", "subject": ada})
		vetoed(t, bob, "/problem/"+id+"/lease/acquire", map[string]any{}, "seated_by_another")
		if taken := answered(t, ada, "POST", "/problem/"+id+"/lease/acquire", map[string]any{}); taken["token"] != float64(1) {
			t.Fatalf("the assignee's acquire answered %v", taken)
		}
	})
}
`

// TestLeasedRowsGoORMOnSQLite (#1260) builds the same services with the
// sqlite dialect first and runs leasedRowsSQLiteTest in the generated API
// module, over a file the build's SQLite DDL creates. SQLite keeps a
// @jsonField class as its JSON text, which the adapters give the core as
// they read it: the row's caps and its result count as they do on Postgres.
// It skips without the core's static archive and in -short mode.
func TestLeasedRowsGoORMOnSQLite(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the generated Go ORM of leased rows on SQLite in -short mode")
	}
	paths := testpaths.Local(t)
	archive := filepath.Join(paths.RulesGo, "lib", runtime.GOOS+"_"+runtime.GOARCH, "libsuperschematic_rules.a")
	if _, err := os.Stat(archive); err != nil {
		t.Skipf("the behaviors' core's archive is not staged at %s: run scripts/rules-archive.sh (make rules-archive)", archive)
	}
	outputRoot := testpaths.TempDir(t)
	stageSecurityServices(
		t, paths, outputRoot,
		"leased-rows-db", "leased-rows-api",
		leasedRowsDBConfig, leasedRowsDBSchema, leasedRowsAPIConfig, leasedRowsAPISchema,
		APILanguageGo, []any{"sqlite", "postgres"},
	)
	apiDir := APIDir(outputRoot, "leased-rows-api")
	if err := os.MkdirAll(filepath.Join(apiDir, "testdata"), 0o755); err != nil {
		t.Fatal(err)
	}
	ddl, err := os.ReadFile(filepath.Join(SQLDir(outputRoot, "leased-rows-db"), SQLiteSubdir, "create.sql"))
	if err != nil {
		t.Fatalf("the build wrote no SQLite DDL for leased-rows-db: %v", err)
	}
	if err := os.WriteFile(filepath.Join(apiDir, "testdata", "sqlite.sql"), ddl, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(apiDir, "behavior_leased_rows_sqlite_test.go"), []byte(leasedRowsSQLiteTest), 0o644); err != nil {
		t.Fatal(err)
	}
	env := []string{"CGO_LDFLAGS=" + archiveLDFlags(t)}
	for _, args := range [][]string{
		{"mod", "edit", "-require=modernc.org/sqlite@" + sqliteDriverVersion}, {"mod", "tidy"}, {"vet", "./..."},
		{"test", "-v", "-count=1", "-run", "TestLeasedRowsOnSQLite", "."},
	} {
		goIn(t, apiDir, env, args...)
	}
}

// leasedRowsSQLiteTest runs in the generated module of leased-rows-api, on
// a SQLite file of its own.
const leasedRowsSQLiteTest = `package leasedrowsapi_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/parable-work/superschematic/runtime/http/go/session"
	rules "github.com/parable-work/superschematic/runtime/rules/go"
	_ "modernc.org/sqlite"

	orm "example.com/schemas/orm/leased-rows-db"
	dbtypes "example.com/schemas/types/go/leased-rows-db"
)

func TestLeasedRowsOnSQLite(t *testing.T) {
	ctx := session.ContextWithPrincipalID(context.Background(), "ada")
	raw, err := sql.Open("sqlite", orm.SQLiteDSN(filepath.Join(t.TempDir(), "jobs.sqlite")))
	if err != nil {
		t.Fatal(err)
	}
	ddl, err := os.ReadFile("testdata/sqlite.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.ExecContext(ctx, string(ddl)); err != nil {
		t.Fatalf("apply create.sql: %v", err)
	}
	db, err := orm.OpenSQLite(ctx, raw)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)
	jobs := db.GetJobRepository()
	// created is a job of the caps, and holds whether a column of it keeps an
	// object as its JSON text, encoded once: the text SQLite reads as an
	// object, of these members.
	created := func(t *testing.T, caps *dbtypes.JobCaps) *dbtypes.Job {
		t.Helper()
		row, err := jobs.CreateOne(ctx, &orm.JobCreate{Title: "Build", Caps: caps})
		if err != nil {
			t.Fatal(err)
		}
		return row
	}
	holds := func(t *testing.T, row *dbtypes.Job, column, want string) {
		t.Helper()
		var text, kind string
		if err := raw.QueryRowContext(ctx, "SELECT "+column+", json_type("+column+") FROM job WHERE id = ?", row.Id.ToUUID().String()).Scan(&text, &kind); err != nil {
			t.Fatal(err)
		}
		var got, wanted any
		if err := errors.Join(json.Unmarshal([]byte(text), &got), json.Unmarshal([]byte(want), &wanted)); err != nil {
			t.Fatal(err)
		}
		if kind != "object" || !reflect.DeepEqual(got, wanted) {
			t.Fatalf("the job's %s is %s, a JSON %s, want %s", column, text, kind, want)
		}
	}
	n := func(n int64) *dbtypes.GenericInt64 { v := dbtypes.GenericInt64(n); return &v }

	t.Run("a row's caps, of its @jsonField class, stand in place of the config's", func(t *testing.T) {
		timeout := orm.JobRetriesClassTimeout
		for _, tc := range []struct {
			name      string
			caps      *dbtypes.JobCaps
			exhausted bool
		}{
			{"its class's cap", &dbtypes.JobCaps{Timeout: n(1)}, true},
			{"its total's cap", &dbtypes.JobCaps{TotalAttempts: n(1)}, true},
			{"no caps of its own", nil, false},
		} {
			out, err := jobs.Retries().RecordAttempt(ctx, *created(t, tc.caps).Id, orm.JobRetriesRecordAttemptParams{Failure: &timeout})
			if err != nil || out.Exhausted != tc.exhausted {
				t.Errorf("the first timeout under %s answered %+v, %v, want exhausted %v", tc.name, out, err, tc.exhausted)
			}
		}
	})

	t.Run("an update that leaves the caps as they were passes, and one that changes them is held", func(t *testing.T) {
		row := created(t, &dbtypes.JobCaps{Timeout: n(1), TotalAttempts: n(2)})
		if _, err := jobs.UpdateOne(ctx, *row.Id, &orm.JobUpdate{Caps: &dbtypes.JobCaps{Timeout: n(1), TotalAttempts: n(2)}}); err != nil {
			t.Errorf("an update that writes the same caps: %v", err)
		}
		var refused *rules.Refusal
		if _, err := jobs.UpdateOne(ctx, *row.Id, &orm.JobUpdate{Caps: &dbtypes.JobCaps{Timeout: n(9), TotalAttempts: n(2)}}); !errors.As(err, &refused) || refused.Code != "vetoed" {
			t.Errorf("an update that raises the caps answered %v, want vetoed", err)
		}
		holds(t, row, "caps", "{\"timeout\":1,\"totalAttempts\":2}")
	})

	t.Run("a result's members merge into the object resultField holds, which is kept as JSON text once", func(t *testing.T) {
		row := created(t, nil)
		for _, tc := range []struct{ result, want string }{
			{"{\"image\":\"a\"}", "{\"image\":\"a\"}"},
			{"{\"digest\":\"b\"}", "{\"digest\":\"b\",\"image\":\"a\"}"},
			{"{\"image\":null}", "{\"digest\":\"b\"}"},
		} {
			var params orm.JobRetriesRecordAttemptParams
			if err := json.Unmarshal([]byte("{\"result\":"+tc.result+"}"), &params); err != nil {
				t.Fatal(err)
			}
			if _, err := jobs.Retries().RecordAttempt(ctx, *row.Id, params); err != nil {
				t.Fatal(err)
			}
			holds(t, row, "output", tc.want)
		}
		read, err := jobs.GetOne(ctx, *row.Id, nil)
		if err != nil || read.Output == nil || read.Output.Digest != "b" || read.Output.Image != "" {
			t.Fatalf("the job's output reads as %+v, %v", read, err)
		}
	})
}
`
