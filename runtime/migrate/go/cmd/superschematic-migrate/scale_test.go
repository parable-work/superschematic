package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	migrate "github.com/parable-work/superschematic/runtime/migrate/go"
	"github.com/parable-work/superschematic/runtime/migrate/go/internal/testdb"
)

// fakeRun is the Cloud Run Admin API's worker pools, holding one pool.
type fakeRun struct {
	mu         sync.Mutex
	name       string
	annotation string
	count      int
	asked      []string
}

func (f *fakeRun) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked = append(f.asked, r.Method+" "+r.URL.RequestURI())
	if r.URL.Path != "/v2/"+f.name {
		http.NotFound(w, r)
		return
	}
	switch r.Method {
	case http.MethodGet:
		pool := map[string]any{"name": f.name, "scaling": map[string]any{"scalingMode": "MANUAL"}}
		if f.count > 0 {
			// Its JSON leaves a zero count out.
			pool["scaling"].(map[string]any)["manualInstanceCount"] = f.count
		}
		if f.annotation != "" {
			pool["annotations"] = map[string]string{migrate.ScaleAnnotation: f.annotation}
		}
		_ = json.NewEncoder(w).Encode(pool)
	case http.MethodPatch:
		if r.URL.Query().Get("updateMask") != "scaling.manualInstanceCount" {
			http.Error(w, "the update mask names more than the count", http.StatusBadRequest)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var p struct {
			Scaling struct {
				ManualInstanceCount int `json:"manualInstanceCount"`
			} `json:"scaling"`
		}
		if err := json.Unmarshal(body, &p); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		f.count = p.Scaling.ManualInstanceCount
		_, _ = w.Write([]byte(`{"name":"operations/1"}`))
	default:
		http.Error(w, "no", http.StatusMethodNotAllowed)
	}
}

// TestScaleOnCloudSQL runs the scaler as a Cloud Scheduler job's execution
// of the migration job does: the worker pool's scale document read from
// its annotation through the Cloud Run Admin API, here a fake one, the
// queue's depth read on its database through the Cloud SQL connector,
// here a dialer of the local server, and the pool's count set with an
// update mask that names the count alone. Run a minute at a time, it
// takes the pool up at once and down a step at a time, five minutes
// apart, keeping each decision in the scaler table.
func TestScaleOnCloudSQL(t *testing.T) {
	dbURL := queueTable(t)
	u, err := url.Parse(dbURL)
	if err != nil {
		t.Fatal(err)
	}
	if password, ok := u.User.Password(); ok {
		t.Setenv("PGPASSWORD", password)
	}
	// queueTable leaves one ready message due in an hour, which needs no
	// instance yet; nine more are due now, one is claimed.
	testdb.Exec(t, dbURL, `INSERT INTO order_placed_queue (id, order_id, placed_at, priority, quantity, ship_to, tags, state, due_at)
SELECT gen_random_uuid(), gen_random_uuid(), now(), 'low', 1, '{"line1":"x","city":"y"}', '{}', CASE WHEN i = 1 THEN 'claimed' ELSE 'ready' END, now() - interval '1 second'
FROM generate_series(1, 10) AS i`)

	const pool = "projects/acme-staging/locations/us-east1/workerPools/shop-orders-fulfil-orders"
	doc, _ := json.Marshal(migrate.ScaleConfig{
		Version: migrate.ScaleVersion, Worker: "shop-orders-fulfil-orders",
		Instances: 1, MaxInstances: 5, Concurrency: 4,
		CloudSQL: migrate.CloudSQLConnection{Instance: "acme-staging:us-east1:shop-db", User: u.User.Username()},
		Database: strings.TrimPrefix(u.Path, "/"), Tables: []string{"order_placed_queue"},
	})
	run := &fakeRun{name: pool, annotation: string(doc), count: 1}
	server := httptest.NewServer(run)
	defer server.Close()
	t0 := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	at := t0
	dialer := &localDialer{addr: u.Host}
	scaleAt := func(t *testing.T, minute int, want string) {
		t.Helper()
		at = t0.Add(time.Duration(minute) * time.Minute)
		var stdout, stderr bytes.Buffer
		o := options{
			stdout: &stdout, stderr: &stderr, getenv: func(string) string { return "" },
			cloudSQL: func(_ context.Context, instance string) (sqlDialer, error) {
				dialer.instance = instance
				return dialer, nil
			},
			run: &runAPI{base: server.URL, client: server.Client(), token: func(context.Context) (string, error) { return "token", nil }},
			now: func() time.Time { return at },
		}
		if code := runWith(context.Background(), []string{"scale", "--worker-pool", pool}, o); code != exitOK {
			t.Fatalf("minute %d: exit %d: %s", minute, code, stderr.String())
		}
		if !strings.Contains(stdout.String(), want) {
			t.Errorf("minute %d: printed %q, want %q", minute, stdout.String(), want)
		}
	}

	scaleAt(t, 0, "worker shop-orders-fulfil-orders: set 1 to 3 instance(s): 10 message(s) need 3 instance(s)")
	if dialer.instance != "acme-staging:us-east1:shop-db" || run.count != 3 {
		t.Errorf("dialed %q, the pool runs %d", dialer.instance, run.count)
	}
	scaleAt(t, 1, "keeps 3 instance(s): 10 message(s) need the 3 instance(s) it runs")
	testdb.Exec(t, dbURL, `UPDATE order_placed_queue SET state = 'done' WHERE state IN ('ready', 'claimed') AND due_at <= now()`)
	scaleAt(t, 2, "keeps 3 instance(s): 0 message(s) need 1 instance(s); it waits 5m0s before it takes one away")
	scaleAt(t, 6, "keeps 3 instance(s): 0 message(s) need 1 instance(s), fewer since 2026-12-05T12:02:00Z")
	scaleAt(t, 7, "set 3 to 2 instance(s)")
	scaleAt(t, 11, "keeps 2 instance(s)")
	scaleAt(t, 12, "set 2 to 1 instance(s)")
	scaleAt(t, 13, "keeps 1 instance(s): 0 message(s) need the 1 instance(s) it runs")
	if got := testdb.Strings(t, dbURL, `SELECT worker_pool || ' ' || instances || ' ' || desired || ' ' || depth || ' [' || below_since || '] ' || changed_at || ' ' || checked_at FROM `+migrate.ScalerTable); len(got) != 1 ||
		got[0] != pool+" 1 1 0 [] 2026-12-05T12:12:00.000Z 2026-12-05T12:13:00.000Z" {
		t.Errorf("the scaler table holds %q", got)
	}
	patches := 0
	for _, asked := range run.asked {
		if strings.HasPrefix(asked, "PATCH ") {
			patches++
			if asked != "PATCH /v2/"+pool+"?updateMask=scaling.manualInstanceCount" {
				t.Errorf("asked %s", asked)
			}
		}
	}
	if patches != 3 {
		t.Errorf("%d updates of the pool, want 3: %q", patches, run.asked)
	}

	// A pool the deploy did not give a range is not scaled.
	run.annotation = ""
	var stderr bytes.Buffer
	o := options{stdout: io.Discard, stderr: &stderr, getenv: func(string) string { return "" },
		run: &runAPI{base: server.URL, client: server.Client()}}
	if code := runWith(context.Background(), []string{"scale", "--worker-pool", pool}, o); code != exitFailed || !strings.Contains(stderr.String(), "has no superschematic.dev/scale annotation, so it is not scaled") {
		t.Errorf("a pool with no range: exit %d, %s", code, stderr.String())
	}
}

// TestScaleUsage refuses a run that names no worker pool by its resource
// name.
func TestScaleUsage(t *testing.T) {
	invoke(t, nil, "scale").expect(t, exitUsage, "scale needs --worker-pool")
	invoke(t, nil, "scale", "--worker-pool", "shop-orders-fulfil-orders").expect(t, exitUsage, "scale needs --worker-pool")
}
