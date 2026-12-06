// fixture-blueprint-api over fixture-blueprint-db's SQLite file in Go (D149),
// written into the generated API module by TestBlueprintGoAPIOnSQLite: creates
// batches through the SQLite ORM (stamping Job children via Blueprint) and
// drives the generated BatchActions and JobActions HTTP endpoints, the view
// of Batch's blueprint and of Job's dependencies among them (#1008).
package fixtureblueprintapi_test

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	chimiddleware "github.com/go-chi/chi/v5/middleware"
	"github.com/parable-work/superschematic/runtime/http/go/session"
	"go.uber.org/zap"
	_ "modernc.org/sqlite"

	api "example.com/schemas/api/fixture-blueprint-api"
	orm "example.com/schemas/orm/fixture-blueprint-db"
	dbtypes "example.com/schemas/types/go/fixture-blueprint-db"
)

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

func TestBlueprintAPIOnSQLite(t *testing.T) {
	ctx := context.Background()
	raw, err := sql.Open("sqlite", orm.SQLiteDSN(filepath.Join(t.TempDir(), "blueprint.sqlite")))
	if err != nil {
		t.Fatal(err)
	}
	ddl, err := os.ReadFile("testdata/sqlite.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := raw.ExecContext(ctx, string(ddl)); err != nil {
		t.Fatalf("apply sqlite DDL: %v", err)
	}
	db, err := orm.OpenSQLite(ctx, raw)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(db.Close)

	router := chi.NewRouter()
	router.Use(chimiddleware.RequestID)
	router.Use(authenticate)
	if err := api.RegisterRoutes(router, api.Config{
		DB:     db,
		Logger: zap.NewNop(),
	}); err != nil {
		t.Fatalf("RegisterRoutes: %v", err)
	}
	srv := httptest.NewServer(router)
	t.Cleanup(srv.Close)

	post := func(t *testing.T, path string, body any) (int, map[string]any) {
		t.Helper()
		payload, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+path, bytes.NewReader(payload))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer alice")
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatalf("POST %s: %v", path, err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}

	// get reads a route as alice.
	get := func(t *testing.T, path string) (int, map[string]any) {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer alice")
		resp, err := srv.Client().Do(req)
		if err != nil {
			t.Fatalf("GET %s: %v", path, err)
		}
		defer resp.Body.Close()
		var out map[string]any
		_ = json.NewDecoder(resp.Body).Decode(&out)
		return resp.StatusCode, out
	}

	t.Run("blueprint stamps jobs whose dependencies and workflow transitions serve over HTTP", func(t *testing.T) {
		batch, err := db.GetBatchRepository().CreateOne(ctx, &orm.BatchCreate{
			Title: "Nightly",
			Topic: "billing",
		})
		if err != nil {
			t.Fatalf("create batch: %v", err)
		}
		jobs, _, err := db.GetJobRepository().FindMany(ctx, &orm.JobFilter{
			BatchID: &orm.UUIDFilter{Eq: batch.Id},
		}, &orm.JobFindOptions{Fields: orm.JobFields{Id: true, Title: true, Step: true, Topic: true}})
		if err != nil {
			t.Fatalf("list jobs: %v", err)
		}
		byStep := map[string]*dbtypes.Job{}
		for _, job := range jobs {
			byStep[job.Step] = job
		}
		if len(byStep) != 3 {
			t.Fatalf("got %d jobs, want 3", len(byStep))
		}

		// Blocked transition on index returns 409 vetoed.
		status, _ := post(t, "/api/job/"+byStep["index"].Id.String()+"/status/transition", map[string]any{"to": "running"})
		if status != http.StatusConflict {
			t.Fatalf("blocked index transition status = %d, want 409", status)
		}

		// The view of a use that computes a value at a read (#1008): a
		// batch's blueprint answers its children, each step's key and its
		// job's id, and a job's dependencies whether a blocker holds it up.
		status, view := get(t, "/api/batch/"+batch.Id.String()+"/blueprint/view")
		viewed, _ := view["data"].(map[string]any)
		children, _ := viewed["children"].([]any)
		if status != http.StatusOK || len(children) != 3 {
			t.Fatalf("the batch's blueprint view = %d %v, want its three children", status, view)
		}
		for _, each := range children {
			child, _ := each.(map[string]any)
			key, _ := child["key"].(string)
			if job := byStep[key]; job == nil || child["id"] != job.Id.String() {
				t.Fatalf("the blueprint view's child %v names no job of the batch", child)
			}
		}
		for step, blocked := range map[string]bool{"fetch": false, "index": true} {
			status, view := get(t, "/api/job/"+byStep[step].Id.String()+"/dependencies/view")
			if viewed, _ := view["data"].(map[string]any); status != http.StatusOK || viewed["blocked"] != blocked {
				t.Fatalf("the dependencies view of %s = %d %v, want blocked %v", step, status, view, blocked)
			}
		}

		// List blockers of report over HTTP shows index (audit skipped).
		status, resp := post(t, "/api/job/"+byStep["report"].Id.String()+"/dependencies/list-blockers", map[string]any{})
		if status != http.StatusOK {
			t.Fatalf("list blockers status = %d (%v), want 200", status, resp)
		}
		data, _ := resp["data"].(map[string]any)
		items, _ := data["items"].([]any)
		if len(items) != 1 {
			t.Fatalf("report blockers = %v, want 1", resp)
		}
		first, _ := items[0].(map[string]any)
		if first["id"] != byStep["index"].Id.String() {
			t.Fatalf("report blocker id = %v, want %s", first["id"], byStep["index"].Id.String())
		}

		// Complete fetch -> index -> report, then batch -> done over HTTP.
		for _, step := range []string{"fetch", "index", "report"} {
			id := byStep[step].Id.String()
			if s, body := post(t, "/api/job/"+id+"/status/transition", map[string]any{"to": "running"}); s != http.StatusOK {
				t.Fatalf("%s -> running: status %d (%v)", step, s, body)
			}
			if s, body := post(t, "/api/job/"+id+"/status/transition", map[string]any{"to": "done"}); s != http.StatusOK {
				t.Fatalf("%s -> done: status %d (%v)", step, s, body)
			}
		}
		if s, body := post(t, "/api/batch/"+batch.Id.String()+"/status/transition", map[string]any{"to": "done"}); s != http.StatusOK {
			t.Fatalf("batch -> done: status %d (%v)", s, body)
		}
	})

	t.Run("audit flag stamps four jobs with report blocked by audit over HTTP", func(t *testing.T) {
		batch, err := db.GetBatchRepository().CreateOne(ctx, &orm.BatchCreate{
			Title: "Audited",
			Topic: "security",
			Flags: []string{"audit"},
		})
		if err != nil {
			t.Fatalf("create audited batch: %v", err)
		}
		jobs, _, err := db.GetJobRepository().FindMany(ctx, &orm.JobFilter{
			BatchID: &orm.UUIDFilter{Eq: batch.Id},
		}, &orm.JobFindOptions{Fields: orm.JobFields{Id: true, Title: true, Step: true, Topic: true}})
		if err != nil {
			t.Fatalf("list jobs: %v", err)
		}
		byStep := map[string]*dbtypes.Job{}
		for _, job := range jobs {
			byStep[job.Step] = job
		}
		if len(byStep) != 4 {
			t.Fatalf("got %d jobs, want 4", len(byStep))
		}
		status, resp := post(t, "/api/job/"+byStep["report"].Id.String()+"/dependencies/list-blockers", map[string]any{})
		if status != http.StatusOK {
			t.Fatalf("list blockers status = %d (%v), want 200", status, resp)
		}
		data, _ := resp["data"].(map[string]any)
		items, _ := data["items"].([]any)
		if len(items) != 1 {
			t.Fatalf("audited report blockers = %v, want 1", resp)
		}
		first, _ := items[0].(map[string]any)
		if first["id"] != byStep["audit"].Id.String() {
			t.Fatalf("audited report blocker id = %v, want %s", first["id"], byStep["audit"].Id.String())
		}
	})
}
