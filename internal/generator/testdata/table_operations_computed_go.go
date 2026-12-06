// The generated Go server of fixture-steps-view-api (#812, #1008), written
// into the generated API module by
// TestTableOperationsGoServerFillsComputedMembers: its routes over the ORM
// of fixture-steps-db, serving views whose members hold values the
// behaviors of the database's tables compute at a read. BatchView's
// progress is @computed("rollups.values"), the values of the Rollups Batch
// implements, counted at each read from the steps that point at the batch;
// StepView's blocked is @computed("dependencies.blocked"). A read, a list,
// a create and a delete fill each from its use's view, read through the
// behaviors' core as the caller. The cases are the TypeScript server's
// (computed_view_runtime.test.ts) and the Rust server's
// (table_operations_computed.rs), on a SQLite file when
// COMPUTED_VIEW_DIALECT is sqlite and on Postgres otherwise.
package fixturestepsviewapi_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	chimiddleware "github.com/go-chi/chi/v5/middleware"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/parable-work/superschematic/runtime/http/go/session"
	rules "github.com/parable-work/superschematic/runtime/rules/go"
	"go.uber.org/zap"
	_ "modernc.org/sqlite"

	api "example.com/schemas/api/fixture-steps-view-api"
	orm "example.com/schemas/orm/fixture-steps-db"
	dbtypes "example.com/schemas/types/go/fixture-steps-db"
)

// authenticate puts the bearer token's subject on the request, as an
// identity middleware puts its principal; no header, no caller.
func authenticate(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if token, ok := strings.CutPrefix(r.Header.Get("Authorization"), "Bearer "); ok && token != "" {
			ctx := session.ContextWithPrincipalID(r.Context(), token)
			ctx = session.ContextWithRoles(ctx, []session.Role{{Name: "test"}})
			r = r.WithContext(ctx)
		}
		next.ServeHTTP(w, r)
	})
}

// openDatabase is the ORM of fixture-steps-db over the build's DDL
// (testdata/create.sql): a SQLite file of the test's own, or a schema of
// its own in the Postgres SUPERSCHEMATIC_RULES_TEST_DATABASE_URL names,
// which it drops when the test ends.
func openDatabase(t *testing.T) orm.DatabaseInterface {
	t.Helper()
	ctx := context.Background()
	ddl, err := os.ReadFile("testdata/create.sql")
	if err != nil {
		t.Fatal(err)
	}
	if os.Getenv("COMPUTED_VIEW_DIALECT") == "sqlite" {
		raw, err := sql.Open("sqlite", orm.SQLiteDSN(filepath.Join(t.TempDir(), "steps.sqlite")))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := raw.ExecContext(ctx, string(ddl)); err != nil {
			t.Fatalf("apply the SQLite DDL: %v", err)
		}
		db, err := orm.OpenSQLite(ctx, raw)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(db.Close)
		return db
	}
	url := os.Getenv("SUPERSCHEMATIC_RULES_TEST_DATABASE_URL")
	if url == "" {
		t.Skip("set SUPERSCHEMATIC_RULES_TEST_DATABASE_URL to run the generated Go server's computed members against Postgres")
	}
	admin, err := pgxpool.New(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(admin.Close)
	schema := fmt.Sprintf("computed_view_go_%d", time.Now().UnixNano())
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
	return db
}

// reply is a response of the server: its status and its body's JSON.
type reply struct {
	status int
	body   map[string]any
}

// data is the reply's data, an object.
func (r reply) data(t *testing.T) map[string]any {
	t.Helper()
	data, ok := r.body["data"].(map[string]any)
	if !ok {
		t.Fatalf("the reply holds no data: %d %v", r.status, r.body)
	}
	return data
}

// sorted is a value's JSON, its objects' keys sorted, as two values are
// compared.
func sorted(t *testing.T, value any) string {
	t.Helper()
	out, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

func TestComputedView(t *testing.T) {
	ctx := context.Background()
	db := openDatabase(t)
	router := chi.NewRouter()
	router.Use(chimiddleware.RequestID)
	router.Use(authenticate)
	if err := api.RegisterRoutes(router, api.Config{DB: db, Logger: zap.NewNop()}); err != nil {
		t.Fatalf("RegisterRoutes: %v", err)
	}
	server := httptest.NewServer(router)
	t.Cleanup(server.Close)

	// call sends a request as sam.
	call := func(t *testing.T, method, path string, body any) reply {
		t.Helper()
		var payload []byte
		if body != nil {
			var err error
			if payload, err = json.Marshal(body); err != nil {
				t.Fatal(err)
			}
		}
		request, err := http.NewRequestWithContext(ctx, method, server.URL+"/api"+path, bytes.NewReader(payload))
		if err != nil {
			t.Fatal(err)
		}
		request.Header.Set("Authorization", "Bearer sam")
		if body != nil {
			request.Header.Set("Content-Type", "application/json")
		}
		response, err := server.Client().Do(request)
		if err != nil {
			t.Fatalf("%s %s: %v", method, path, err)
		}
		defer response.Body.Close()
		out := reply{status: response.StatusCode}
		_ = json.NewDecoder(response.Body).Decode(&out.body)
		return out
	}
	// batch is a new batch of a title, as the API answers it.
	batch := func(t *testing.T, title string) map[string]any {
		t.Helper()
		created := call(t, http.MethodPost, "/batches", map[string]any{"title": title})
		if created.status != http.StatusOK {
			t.Fatalf("create a batch: %d %v", created.status, created.body)
		}
		return created.data(t)
	}
	// step is a new step of the batch, as the API answers it.
	step := func(t *testing.T, of map[string]any, title string, estimate any) map[string]any {
		t.Helper()
		created := call(t, http.MethodPost, "/batches/"+of["id"].(string)+"/steps", map[string]any{"title": title, "estimate": estimate})
		if created.status != http.StatusOK {
			t.Fatalf("create a step: %d %v", created.status, created.body)
		}
		return created.data(t)
	}
	// As sam, who moves a step and adds its blockers through the ORM.
	sam := orm.WithBehaviorCaller(ctx, rules.Caller{Subject: "sam"})
	key := func(t *testing.T, row map[string]any) dbtypes.IdentityUUID {
		t.Helper()
		id, err := dbtypes.ParseIdentityUUID(row["id"].(string))
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	move := func(t *testing.T, row map[string]any, to ...orm.StepStatusState) {
		t.Helper()
		for _, state := range to {
			if _, err := db.GetStepRepository().Status().Transition(sam, key(t, row), orm.StepStatusTransitionParams{To: state}); err != nil {
				t.Fatalf("move the step to %s: %v", state, err)
			}
		}
	}

	t.Run("a read fills a batch's progress from its rollups, counted at the read", func(t *testing.T) {
		made := batch(t, "Read")
		a := step(t, made, "a", 3)
		step(t, made, "b", 5)
		move(t, a, "doing", "done")
		read := call(t, http.MethodGet, "/batches/"+made["id"].(string), nil)
		if read.status != http.StatusOK {
			t.Fatalf("read the batch: %d %v", read.status, read.body)
		}
		data := read.data(t)
		var members []string
		for member := range data {
			members = append(members, member)
		}
		sort.Strings(members)
		if want := []string{"id", "progress", "status", "title"}; !reflect.DeepEqual(members, want) {
			t.Fatalf("the view's members = %v, want %v", members, want)
		}
		if data["status"] != "running" || data["title"] != "Read" {
			t.Fatalf("the view = %v", data)
		}
		if got, want := sorted(t, data["progress"]), `{"anyFailed":false,"byStatus":{"done":1,"todo":1},"done":false,"estimate":8,"steps":2}`; got != want {
			t.Fatalf("the batch's progress = %s, want %s", got, want)
		}
		// The repository's view answers the same values, as a read's caller.
		held, err := db.GetBatchRepository().Rollups().View(sam, key(t, made))
		if err != nil {
			t.Fatalf("the repository's view: %v", err)
		}
		var values any
		if err := json.Unmarshal(held["values"], &values); err != nil {
			t.Fatal(err)
		}
		if got, want := sorted(t, values), sorted(t, data["progress"]); got != want {
			t.Fatalf("the repository's view = %s, and the read's progress %s", got, want)
		}
		// A key that holds no batch is the read's 404, as any read's.
		if missing := call(t, http.MethodGet, "/batches/00000000-0000-4000-8000-000000000000", nil); missing.status != http.StatusNotFound {
			t.Fatalf("a read of no batch: %d %v, want 404", missing.status, missing.body)
		}
	})

	t.Run("a list reads each row's progress", func(t *testing.T) {
		first := batch(t, "Listed one")
		second := batch(t, "Listed two")
		step(t, second, "only", nil)
		listed := call(t, http.MethodGet, "/batches?limit=100", nil)
		if listed.status != http.StatusOK {
			t.Fatalf("list the batches: %d %v", listed.status, listed.body)
		}
		items, _ := listed.data(t)["items"].([]any)
		progress := func(of map[string]any) map[string]any {
			for _, item := range items {
				if row, _ := item.(map[string]any); row["id"] == of["id"] {
					values, _ := row["progress"].(map[string]any)
					return values
				}
			}
			t.Fatalf("the page holds no batch %v: %v", of["id"], listed.body)
			return nil
		}
		if got := sorted(t, progress(first)); got != `{"anyFailed":false,"byStatus":{},"done":true,"estimate":0,"steps":0}` {
			t.Fatalf("the progress of a batch with no step = %s", got)
		}
		if got := progress(second); got["steps"] != float64(1) || sorted(t, got["byStatus"]) != `{"todo":1}` {
			t.Fatalf("the progress of a batch of one step = %v", got)
		}
	})

	t.Run("a create and a delete answer the progress of the row as it is and as it was", func(t *testing.T) {
		made := batch(t, "Short-lived")
		if got := sorted(t, made["progress"]); got != `{"anyFailed":false,"byStatus":{},"done":true,"estimate":0,"steps":0}` {
			t.Fatalf("a create's progress = %s", got)
		}
		deleted := call(t, http.MethodDelete, "/batches/"+made["id"].(string), nil)
		if deleted.status != http.StatusOK {
			t.Fatalf("delete the batch: %d %v", deleted.status, deleted.body)
		}
		if data := deleted.data(t); data["id"] != made["id"] || sorted(t, data["progress"]) != sorted(t, made["progress"]) {
			t.Fatalf("a delete's view = %v, want the batch as it was, its progress among it", data)
		}
		if gone := call(t, http.MethodGet, "/batches/"+made["id"].(string), nil); gone.status != http.StatusNotFound {
			t.Fatalf("a read of the deleted batch: %d, want 404", gone.status)
		}
	})

	t.Run("a step's blocked is its Dependencies' view", func(t *testing.T) {
		made := batch(t, "Blocked")
		first := step(t, made, "first", nil)
		second := step(t, made, "second", nil)
		if second["blocked"] != false {
			t.Fatalf("a new step = %v, want one that is not blocked", second)
		}
		if _, err := db.GetStepRepository().Dependencies().AddBlocker(sam, key(t, second), orm.StepDependenciesAddBlockerParams{Id: first["id"].(string)}); err != nil {
			t.Fatalf("add the blocker: %v", err)
		}
		read := call(t, http.MethodGet, "/steps/"+second["id"].(string), nil)
		if data := read.data(t); read.status != http.StatusOK || data["blocked"] != true || data["batchId"] != made["id"] || data["id"] != second["id"] {
			t.Fatalf("the step behind its blocker: %d %v", read.status, read.body)
		}
		move(t, first, "doing", "done")
		if data := call(t, http.MethodGet, "/steps/"+second["id"].(string), nil).data(t); data["blocked"] != false {
			t.Fatalf("the step once its blocker is done = %v", data)
		}
	})

	t.Run("a step deleted leaves the count", func(t *testing.T) {
		// The core counts the steps the host reads at the read, so a step
		// deleted since the last read is gone from the next.
		made := batch(t, "Fewer")
		step(t, made, "kept", nil)
		gone := step(t, made, "gone", nil)
		if err := db.GetStepRepository().DeleteOne(sam, key(t, gone)); err != nil {
			t.Fatalf("delete the step: %v", err)
		}
		progress, _ := call(t, http.MethodGet, "/batches/"+made["id"].(string), nil).data(t)["progress"].(map[string]any)
		if progress["steps"] != float64(1) || sorted(t, progress["byStatus"]) != `{"todo":1}` {
			t.Fatalf("the progress after a step's delete = %v", progress)
		}
	})

	t.Run("a batch's rollups view answers the values its progress holds", func(t *testing.T) {
		// The view a @behaviorOperations set serves for a use that
		// computes a value at a read (#1008).
		made := batch(t, "Viewed")
		a := step(t, made, "a", 2)
		step(t, made, "b", nil)
		move(t, a, "doing", "failed")
		view := call(t, http.MethodGet, "/batch/"+made["id"].(string)+"/rollups/view", nil)
		if view.status != http.StatusOK {
			t.Fatalf("the batch's rollups view: %d %v", view.status, view.body)
		}
		values := view.data(t)["values"]
		if got, want := sorted(t, values), `{"anyFailed":true,"byStatus":{"failed":1,"todo":1},"done":false,"estimate":2,"steps":2}`; got != want {
			t.Fatalf("the view's values = %s, want %s", got, want)
		}
		read := call(t, http.MethodGet, "/batches/"+made["id"].(string), nil)
		if got, want := sorted(t, read.data(t)["progress"]), sorted(t, values); got != want {
			t.Fatalf("the read's progress = %s, and the view's values %s", got, want)
		}
		if missing := call(t, http.MethodGet, "/batch/00000000-0000-4000-8000-000000000000/rollups/view", nil); missing.status != http.StatusNotFound {
			t.Fatalf("a view of no batch: %d %v, want 404", missing.status, missing.body)
		}
	})
}
