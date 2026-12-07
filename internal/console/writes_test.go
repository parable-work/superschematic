package console_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/console"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	"github.com/parable-work/superschematic/internal/queueops"
	"github.com/parable-work/superschematic/internal/sqlmigrate"
)

// fakeWriter is a Live that runs queue documents and jobs: each queue
// document answers out or fails with err, and each job's run waits on
// release, then ends with jobErr.
type fakeWriter struct {
	fakeLive
	out string
	err error

	mu      sync.Mutex
	docs    []string
	runs    map[string][]console.JobRun
	started chan string
	release chan struct{}
	jobErr  error
}

func (f *fakeWriter) Queue(_ context.Context, service string, document []byte) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.docs = append(f.docs, service+"\n"+string(document))
	return []byte(f.out), f.err
}

func (f *fakeWriter) RunJob(ctx context.Context, job string) error {
	f.mu.Lock()
	f.runs[job] = append([]console.JobRun{{Job: job, Trigger: "demand", Outcome: console.JobRunning}}, f.runs[job]...)
	f.mu.Unlock()
	f.started <- job
	select {
	case <-f.release:
	case <-ctx.Done():
		return ctx.Err()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.runs[job][0].Outcome = "succeeded"
	return f.jobErr
}

func (f *fakeWriter) JobRuns(job string) []console.JobRun {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]console.JobRun(nil), f.runs[job]...)
}

func newFakeWriter() *fakeWriter {
	return &fakeWriter{runs: map[string][]console.JobRun{}, started: make(chan string, 4), release: make(chan struct{})}
}

// shopConsole serves the shop's Dev environment with live and shop-db's
// schema.
func shopConsole(t *testing.T, live console.Live, production bool) http.Handler {
	t.Helper()
	env := describeShop(t)
	if production {
		env.Production, env.Writes = true, false
	}
	return console.Serve(console.Config{Environment: env, Services: shopServices(t, sqlmigrate.Postgres), Live: live})
}

// TestQueueWrites retries and drops dead messages with the queue document
// stack queue writes, and answers what the runner did.
func TestQueueWrites(t *testing.T) {
	live := newFakeWriter()
	h := shopConsole(t, live, false)
	id := "3F2C8A10-5B1E-4C7A-9D2E-8F6B4A1C0E93"
	lower := strings.ToLower(id)

	live.out = `{"version":1,"service":"shop-db","queue":"OrderPlaced","operation":"retry","ids":["` + lower + `"]}`
	code, body := post(t, h, "/api/queues/shop-db/OrderPlaced/retry", `{"ids":["`+id+`","`+lower+`"]}`, nil)
	if code != http.StatusOK || !strings.Contains(body, `"ids": [`) || !strings.Contains(body, lower) {
		t.Fatalf("retry: %d %s", code, body)
	}
	want, err := queueops.Document(queueops.Request{Service: "shop-db", Queue: "OrderPlaced", Operation: queueops.Retry, IDs: []string{lower},
		Table: "order_placed_queue", Keys: sqlutil.QueueKeyColumns(shopDB().Types["OrderPlaced"])})
	if err != nil {
		t.Fatal(err)
	}
	if len(live.docs) != 1 || live.docs[0] != "shop-db\n"+string(want) {
		t.Errorf("the retry ran\n%s\nwant stack queue's document\n%s", live.docs, want)
	}

	live.out = `{"version":1,"service":"shop-db","queue":"OrderPlaced","operation":"drop","ids":[]}`
	if code, body := post(t, h, "/api/queues/shop-db/OrderPlaced/drop", `{"all":true}`, nil); code != http.StatusOK {
		t.Fatalf("drop all: %d %s", code, body)
	}
	var doc struct {
		Operation string `json:"operation"`
		All       bool   `json:"all"`
	}
	if err := json.Unmarshal([]byte(strings.SplitN(live.docs[1], "\n", 2)[1]), &doc); err != nil || doc.Operation != "drop" || !doc.All {
		t.Errorf("the drop ran %s (%v)", live.docs[1], err)
	}

	n := len(live.docs)
	for _, c := range []struct {
		name    string
		path    string
		body    string
		headers map[string]string
		code    int
		want    string
	}{
		{"no header", "/api/queues/shop-db/OrderPlaced/retry", `{"all":true}`, map[string]string{console.WriteHeader: ""}, http.StatusForbidden, "carries the header X-Superschematic-Console: write"},
		{"another origin", "/api/queues/shop-db/OrderPlaced/retry", `{"all":true}`, map[string]string{"Origin": "https://evil.example"}, http.StatusForbidden, "comes from its own pages, not from https://evil.example"},
		{"neither IDs nor all", "/api/queues/shop-db/OrderPlaced/retry", `{}`, nil, http.StatusBadRequest, "retry takes the IDs of dead messages, or all of them"},
		{"an ID that is no UUID", "/api/queues/shop-db/OrderPlaced/drop", `{"ids":["7"]}`, nil, http.StatusBadRequest, "is not a message's ID, a UUID"},
		{"another member", "/api/queues/shop-db/OrderPlaced/drop", `{"every":true}`, nil, http.StatusBadRequest, "unknown field"},
		{"another queue", "/api/queues/shop-db/OrderShipped/drop", `{"all":true}`, nil, http.StatusNotFound, "has no queue shop-db.OrderShipped"},
	} {
		code, body := post(t, h, c.path, c.body, c.headers)
		if code != c.code || !strings.Contains(body, c.want) {
			t.Errorf("%s: %d %s; want %d %q", c.name, code, body, c.code, c.want)
		}
	}
	// The console's own origin may send a write.
	live.out = `{"version":1,"service":"shop-db","queue":"OrderPlaced","operation":"retry","ids":[]}`
	if code, body := post(t, h, "/api/queues/shop-db/OrderPlaced/retry", `{"all":true}`, map[string]string{"Origin": "http://127.0.0.1:7400"}); code != http.StatusOK {
		t.Errorf("a write from the console's origin: %d %s", code, body)
	}
	if len(live.docs) != n+1 {
		t.Errorf("a refused write ran: %q", live.docs[n:])
	}

	live.err = errors.New("queue OrderPlaced of shop-db: 1 of the 1 message(s) named are not dead, so none was retried: " + lower + " is ready")
	if code, body := post(t, h, "/api/queues/shop-db/OrderPlaced/retry", `{"ids":["`+lower+`"]}`, nil); code != http.StatusConflict || !strings.Contains(body, "is ready") {
		t.Errorf("a refused retry: %d %s", code, body)
	}
	live.err, live.out = nil, `{"version":1,"service":"shop-db","queue":"OrderPlaced","operation":"drop","ids":[]}`
	if code, body := post(t, h, "/api/queues/shop-db/OrderPlaced/retry", `{"all":true}`, nil); code != http.StatusBadGateway || !strings.Contains(body, "not of retry") {
		t.Errorf("a result of another operation: %d %s", code, body)
	}

	if code, body := post(t, console.Handler(describeShop(t), &fakeLive{}), "/api/queues/shop-db/OrderPlaced/retry", `{"all":true}`, nil); code != http.StatusServiceUnavailable {
		t.Errorf("a console that runs no queue operation: %d %s", code, body)
	}
}

// TestProductionChangesNothing refuses every write in a production
// environment, before it reaches the runner.
func TestProductionChangesNothing(t *testing.T) {
	live := newFakeWriter()
	h := shopConsole(t, live, true)
	for _, path := range []string{"/api/queues/shop-db/OrderPlaced/retry", "/api/queues/shop-db/OrderPlaced/drop", "/api/jobs/shop-orders-ship-orders/run"} {
		if code, body := post(t, h, path, `{"all":true}`, nil); code != http.StatusForbidden || !strings.Contains(body, "environment Dev is production: the console changes nothing in it") {
			t.Errorf("%s: %d %s", path, code, body)
		}
	}
	if len(live.docs) != 0 || len(live.runs) != 0 {
		t.Errorf("production ran %q %v", live.docs, live.runs)
	}
	if code, _ := get(t, h, http.MethodGet, "127.0.0.1", "/api/jobs/shop-orders-ship-orders/runs"); code != http.StatusOK {
		t.Errorf("a read in production: %d", code)
	}
}

// TestProductionFromValues marks an environment whose values set
// production, and none other, and writes in no production environment.
func TestProductionFromValues(t *testing.T) {
	env := shopEnvironment(t)
	described, err := console.Describe(env, shopServices(t, sqlmigrate.Postgres))
	if err != nil || described.Production || !described.Writes {
		t.Fatalf("Dev: %+v %v", described, err)
	}
	env.Values = map[string]any{"production": true}
	described, err = console.Describe(env, shopServices(t, sqlmigrate.Postgres))
	if err != nil || !described.Production || described.Writes {
		t.Fatalf("production: %+v %v", described, err)
	}
}

// TestRunJob starts a job's run and answers once it begins, refuses a
// second while it goes on, lists its runs, and refuses a job the
// environment lacks.
func TestRunJob(t *testing.T) {
	live := newFakeWriter()
	h := shopConsole(t, live, false)
	job := "shop-orders-ship-orders"
	code, body := post(t, h, "/api/jobs/"+job+"/run", "", nil)
	if code != http.StatusAccepted || !strings.Contains(body, `"started": true`) {
		t.Fatalf("run: %d %s", code, body)
	}
	select {
	case got := <-live.started:
		if got != job {
			t.Fatalf("ran %s", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the run did not start")
	}
	if code, body := post(t, h, "/api/jobs/"+job+"/run", "", nil); code != http.StatusConflict || !strings.Contains(body, "a run of job "+job+" goes on") {
		t.Errorf("a second run: %d %s", code, body)
	}
	code, body = get(t, h, http.MethodGet, "127.0.0.1", "/api/jobs/"+job+"/runs")
	var runs console.JobRuns
	if err := json.Unmarshal([]byte(body), &runs); err != nil || code != http.StatusOK || !runs.Running || len(runs.Runs) != 1 ||
		runs.Runs[0].Outcome != console.JobRunning || runs.Schedule != "*/15 * * * *" {
		t.Fatalf("runs: %d %s (%v)", code, body, err)
	}
	close(live.release)
	deadline := time.Now().Add(5 * time.Second)
	for {
		_, body = get(t, h, http.MethodGet, "127.0.0.1", "/api/jobs/"+job+"/runs")
		if strings.Contains(body, `"running": false`) && strings.Contains(body, `"outcome": "succeeded"`) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the run did not end: %s", body)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if code, body := post(t, h, "/api/jobs/shop-orders-expire-carts/run", "", nil); code != http.StatusNotFound {
		t.Errorf("a job the environment lacks: %d %s", code, body)
	}
	if code, body := post(t, console.Handler(describeShop(t), &fakeLive{}), "/api/jobs/"+job+"/run", "", nil); code != http.StatusServiceUnavailable {
		t.Errorf("a console that runs no job: %d %s", code, body)
	}
}
