package console_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/console"
)

// fakeLive answers each service's migration status from statuses, or
// fails with errs.
type fakeLive struct {
	statuses map[string]string
	errs     map[string]error
	asked    []string
}

func (f *fakeLive) MigrationStatus(_ context.Context, service string) ([]byte, error) {
	f.asked = append(f.asked, service)
	if err := f.errs[service]; err != nil {
		return nil, err
	}
	status, ok := f.statuses[service]
	if !ok {
		return nil, fmt.Errorf("no status of %s", service)
	}
	return []byte(status), nil
}

// get serves one request to h at the host given and returns the answer's
// code and body.
func get(t *testing.T, h http.Handler, method, host, path string) (int, string) {
	t.Helper()
	req := httptest.NewRequest(method, path, nil)
	req.Host = host
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	body, err := io.ReadAll(rec.Body)
	if err != nil {
		t.Fatal(err)
	}
	if ct := rec.Header().Get("Content-Type"); method != http.MethodHead && ct != "application/json; charset=utf-8" {
		t.Errorf("%s %s answered %s", method, path, ct)
	}
	return rec.Code, string(body)
}

// TestHandler serves the shop's Dev environment: the whole of it, each
// list, one deployable and one database by name, and a 404 that says
// what is missing.
func TestHandler(t *testing.T) {
	env := describeShop(t)
	h := console.Handler(env, &fakeLive{})
	whole, err := json.MarshalIndent(env, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if code, body := get(t, h, http.MethodGet, "127.0.0.1:7400", "/api/environment"); code != http.StatusOK || body != string(whole)+"\n" {
		t.Fatalf("GET /api/environment: %d %s", code, body)
	}
	for path, want := range map[string]any{
		"/api/deployables":             env.Deployables,
		"/api/deployables/shop-api":    env.Deployables[1],
		"/api/databases":               env.Databases,
		"/api/databases/shop-db":       env.Databases[0],
		"/api/queues":                  env.Queues,
		"/api/jobs":                    env.Jobs,
		"/api/deployables/shop-orders": nil,
	} {
		code, body := get(t, h, http.MethodGet, "localhost:7400", path)
		if want == nil {
			if code != http.StatusNotFound || body != `{"error":"environment Dev has no deployable shop-orders"}`+"\n" {
				t.Errorf("GET %s: %d %s", path, code, body)
			}
			continue
		}
		data, err := json.MarshalIndent(want, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if code != http.StatusOK || body != string(data)+"\n" {
			t.Errorf("GET %s: %d %s; want %s", path, code, body, data)
		}
	}
	for path, want := range map[string]string{
		"/api/databases/orders-db":                                   "environment Dev has no database orders-db",
		"/api/databases/orders-db/migrations":                        "environment Dev has no database orders-db",
		"/api/tables":                                                "the console's API has no /api/tables",
		"/api/queues/shop-db/OrderShipped":                           "environment Dev has no queue shop-db.OrderShipped",
		"/api/jobs/shop-orders-expire-carts/runs":                    "environment Dev has no job shop-orders-expire-carts",
		"/api/databases/shop-db/services/shop-db/tables/cart/rows":   "shop-db has no table cart",
		"/api/databases/shop-db/services/other-db/tables/order/rows": "database shop-db hosts no DB service other-db",
		"/index.php": "the console has no page /index.php",
	} {
		if code, body := get(t, h, http.MethodGet, "[::1]:7400", path); code != http.StatusNotFound || !strings.Contains(body, want) {
			t.Errorf("GET %s: %d %s; want a 404 that says %q", path, code, body, want)
		}
	}
}

// TestHandlerOnlyReads refuses every request that is neither a read nor
// one of the console's writes, before it reaches a route.
func TestHandlerOnlyReads(t *testing.T) {
	h := console.Handler(describeShop(t), &fakeLive{})
	for _, method := range []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete} {
		for _, path := range []string{"/api/queues", "/api/environment", "/"} {
			code, body := get(t, h, method, "127.0.0.1", path)
			if code != http.StatusMethodNotAllowed || !strings.Contains(body, "the console's API reads, and writes only a queue's retry and drop and a job's run: "+method+" "+path) {
				t.Errorf("%s %s: %d %s", method, path, code, body)
			}
		}
	}
	for _, path := range []string{"/api/queues/shop-db/OrderPlaced/retry", "/api/jobs/shop-orders-ship-orders/run"} {
		if code, body := get(t, h, http.MethodPut, "127.0.0.1", path); code != http.StatusMethodNotAllowed {
			t.Errorf("PUT %s: %d %s", path, code, body)
		}
	}
	if code, _ := get(t, h, http.MethodHead, "127.0.0.1", "/api/queues"); code != http.StatusOK {
		t.Errorf("HEAD /api/queues: %d", code)
	}
}

// TestHandlerLoopbackOnly answers a request addressed to a loopback host
// alone, so a page that rebinds a name of its own to 127.0.0.1 reads
// nothing.
func TestHandlerLoopbackOnly(t *testing.T) {
	h := console.Handler(describeShop(t), &fakeLive{})
	for _, host := range []string{"127.0.0.1", "127.0.0.1:7400", "localhost", "localhost:7400", "console.localhost:7400", "[::1]:7400", "127.1.2.3:80"} {
		if code, body := get(t, h, http.MethodGet, host, "/api/jobs"); code != http.StatusOK {
			t.Errorf("GET /api/jobs at %s: %d %s", host, code, body)
		}
	}
	for _, host := range []string{"evil.example:7400", "10.0.0.2:7400", "localhost.example", "", "[::2]:7400"} {
		if code, body := get(t, h, http.MethodGet, host, "/api/jobs"); code != http.StatusForbidden || !strings.Contains(body, "the console answers a request to a loopback host") {
			t.Errorf("GET /api/jobs at %q: %d %s", host, code, body)
		}
	}
}

// TestMigrations reads each DB service's migration status from the
// running database: current when the applied model is the build's and no
// plan is in progress, not current while a plan is in progress or the
// database holds another model, and an error in the status's place when
// the runner cannot read it, or prints what this console does not read.
func TestMigrations(t *testing.T) {
	env := describeShop(t)
	model := env.Databases[0].Services[0].Model
	for _, c := range []struct {
		name    string
		status  string
		err     error
		current bool
		want    string
	}{
		{name: "current", current: true,
			status: `{"version":1,"service":"shop-db","recorded":true,"dialect":"postgres","modelHash":"` + model + `","updatedAt":"2026-12-05T10:00:00Z"}`},
		{name: "plan in progress",
			status: `{"version":1,"service":"shop-db","recorded":true,"dialect":"postgres","modelHash":"` + model + `","planHash":"p1","planPhase":"expanded","updatedAt":"2026-12-05T10:00:00Z",` +
				`"steps":[{"step":1,"phase":"expand","subject":"table/order","startedAt":"2026-12-05T10:00:00Z","finishedAt":"2026-12-05T10:00:01Z"}]}`},
		{name: "another model",
			status: `{"version":1,"service":"shop-db","recorded":true,"dialect":"postgres","modelHash":"m0","updatedAt":"2026-12-05T10:00:00Z"}`},
		{name: "no state", status: `{"version":1,"service":"shop-db","recorded":false}`},
		{name: "runner fails", err: errors.New("local: the database of shop-db at postgres://x does not answer"),
			want: "local: the database of shop-db at postgres://x does not answer"},
		{name: "older runner", status: "service:          shop-db\n",
			want: "the migration runner's status of shop-db: invalid character"},
		{name: "other version", status: `{"version":2,"service":"shop-db","recorded":false}`,
			want: "the migration runner's status of shop-db is version 2; this console reads version 1"},
		{name: "other service", status: `{"version":1,"service":"other-db","recorded":false}`,
			want: "the migration runner's status is of other-db, not of shop-db"},
	} {
		t.Run(c.name, func(t *testing.T) {
			live := &fakeLive{statuses: map[string]string{"shop-db": c.status}, errs: map[string]error{"shop-db": c.err}}
			code, body := get(t, console.Handler(env, live), http.MethodGet, "127.0.0.1", "/api/databases/shop-db/migrations")
			if code != http.StatusOK {
				t.Fatalf("%d %s", code, body)
			}
			var got console.Migrations
			if err := json.Unmarshal([]byte(body), &got); err != nil {
				t.Fatal(err)
			}
			if got.Version != 1 || got.Database != "shop-db" || len(got.Services) != 1 || strings.Join(live.asked, ",") != "shop-db" {
				t.Fatalf("%s (asked %v)", body, live.asked)
			}
			m := got.Services[0]
			if m.Service != "shop-db" || m.Model != model || m.Current != c.current {
				t.Errorf("%s; want current %t", body, c.current)
			}
			if c.want != "" {
				if m.Status != nil || !strings.Contains(m.Error, c.want) {
					t.Errorf("%s; want the error %q", body, c.want)
				}
				return
			}
			if m.Error != "" || m.Status == nil {
				t.Fatalf("%s", body)
			}
			var want console.MigrationStatus
			if err := json.Unmarshal([]byte(c.status), &want); err != nil {
				t.Fatal(err)
			}
			if fmt.Sprint(*m.Status) != fmt.Sprint(want) {
				t.Errorf("status %+v; want %+v", *m.Status, want)
			}
		})
	}
}

// TestMigrationsWithoutALiveSource says a console with nothing to read
// the databases with reads no status.
func TestMigrationsWithoutALiveSource(t *testing.T) {
	code, body := get(t, console.Handler(describeShop(t), nil), http.MethodGet, "127.0.0.1", "/api/databases/shop-db/migrations")
	if code != http.StatusOK || !strings.Contains(body, `"error": "this console reads no running database"`) {
		t.Errorf("%d %s", code, body)
	}
}
