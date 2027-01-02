package mcp_test

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"

	"github.com/parable-work/superschematic/runtime/http/go/identity"
	"github.com/parable-work/superschematic/runtime/http/go/mcp"
	"github.com/parable-work/superschematic/runtime/http/go/session"
	"github.com/parable-work/superschematic/runtime/http/go/sqlitefile"
	"github.com/parable-work/superschematic/runtime/http/go/subscribe"
	"github.com/parable-work/superschematic/runtime/schema/go/rowrefs"
)

// The durable task and event sets (#1106) over the tables sqlgen writes
// for @mcpTasks("tasks"), @queue() @mcpTasks("work"), @mcpEvents("log")
// and @mcpEvents("subscriptions"), on SQLite and on the Postgres
// SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL names, each in a schema of its
// own: the shared corpora, a call run and recorded, a cancel that stops
// it, a task whose replica stopped failed as interrupted, a task read
// again after a restart, and two stores over one Postgres database seeing
// each other's tasks and waking for each other's events.

// The tables as sqlgen writes them for Postgres (the build's create.sql).
const postgresMCPDDL = `
CREATE TABLE mcp_event_log (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  seq BIGINT NOT NULL,
  event_id UUID NOT NULL,
  "name" TEXT NOT NULL,
  subject_table TEXT NOT NULL,
  subject_key TEXT NOT NULL,
  payload_json JSONB NOT NULL,
  created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL
);
CREATE TABLE mcp_event_subscription (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  caller_subject TEXT NOT NULL,
  event_name TEXT NOT NULL,
  filter_json JSONB,
  callback_url TEXT NOT NULL,
  secret TEXT NOT NULL,
  expires_at TIMESTAMPTZ NOT NULL,
  last_seq BIGINT DEFAULT 0 NOT NULL,
  created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  updated_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL
);
CREATE TABLE mcp_task (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  caller_subject TEXT NOT NULL,
  tool_name TEXT NOT NULL,
  operation_key TEXT NOT NULL,
  idempotency_key TEXT,
  arguments_json JSONB NOT NULL,
  status TEXT NOT NULL,
  status_message TEXT,
  input_requests_json JSONB,
  input_responses_json JSONB,
  result_json JSONB,
  error_json JSONB,
  poll_interval_ms BIGINT DEFAULT 2000 NOT NULL,
  expires_at TIMESTAMPTZ NOT NULL,
  traceparent TEXT,
  caller_json JSONB,
  created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  updated_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  CONSTRAINT ck_mcp_task_status CHECK (status ~ '^(working|input_required|completed|failed|cancelled)$')
);
CREATE TABLE mcp_task_work_queue (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  task_id UUID NOT NULL,
  "action" TEXT NOT NULL,
  state TEXT DEFAULT 'ready' NOT NULL,
  attempts INTEGER DEFAULT 0 NOT NULL,
  due_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  claim_expires_at TIMESTAMPTZ,
  claim_token UUID,
  last_error TEXT,
  traceparent TEXT,
  created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  updated_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  CONSTRAINT ck_mcp_task_work_queue_action CHECK ("action" ~ '^(start|resume|cancel|prune)$')
);
CREATE TABLE mcp_event_delivery_queue (
  id UUID DEFAULT gen_random_uuid() NOT NULL PRIMARY KEY,
  subscription_id UUID NOT NULL,
  event_id UUID NOT NULL,
  event_name TEXT NOT NULL,
  payload_json JSONB NOT NULL,
  "cursor" TEXT NOT NULL,
  state TEXT DEFAULT 'ready' NOT NULL,
  attempts INTEGER DEFAULT 0 NOT NULL,
  due_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  claim_expires_at TIMESTAMPTZ,
  claim_token UUID,
  last_error TEXT,
  traceparent TEXT,
  created_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL,
  updated_at TIMESTAMPTZ DEFAULT CURRENT_TIMESTAMP NOT NULL
);
CREATE INDEX idx_mcp_event_log_name_seq ON mcp_event_log USING BTREE ("name", seq);
CREATE INDEX idx_mcp_event_log_seq ON mcp_event_log USING BTREE (seq);
CREATE INDEX idx_mcp_event_log_event_id_name ON mcp_event_log USING BTREE (event_id, "name");
CREATE INDEX idx_mcp_task_caller_id ON mcp_task USING BTREE (caller_subject, id);
`

// The tables as sqlgen writes them for SQLite (the build's sqlite/create.sql).
const sqliteMCPDDL = `
CREATE TABLE "mcp_event_log" (
  "id" TEXT NOT NULL,
  "seq" INTEGER NOT NULL,
  "event_id" TEXT NOT NULL,
  "name" TEXT NOT NULL,
  "subject_table" TEXT NOT NULL,
  "subject_key" TEXT NOT NULL,
  "payload_json" TEXT NOT NULL,
  "created_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL,
  PRIMARY KEY ("id")
);
CREATE TABLE "mcp_event_subscription" (
  "id" TEXT NOT NULL,
  "caller_subject" TEXT NOT NULL,
  "event_name" TEXT NOT NULL,
  "filter_json" TEXT,
  "callback_url" TEXT NOT NULL,
  "secret" TEXT NOT NULL,
  "expires_at" TEXT NOT NULL,
  "last_seq" INTEGER DEFAULT 0 NOT NULL,
  "created_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL,
  "updated_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL,
  PRIMARY KEY ("id")
);
CREATE TABLE "mcp_task" (
  "id" TEXT NOT NULL,
  "caller_subject" TEXT NOT NULL,
  "tool_name" TEXT NOT NULL,
  "operation_key" TEXT NOT NULL,
  "idempotency_key" TEXT,
  "arguments_json" TEXT NOT NULL,
  "status" TEXT NOT NULL,
  "status_message" TEXT,
  "input_requests_json" TEXT,
  "input_responses_json" TEXT,
  "result_json" TEXT,
  "error_json" TEXT,
  "poll_interval_ms" INTEGER DEFAULT 2000 NOT NULL,
  "expires_at" TEXT NOT NULL,
  "traceparent" TEXT,
  "caller_json" TEXT,
  "created_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL,
  "updated_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL,
  PRIMARY KEY ("id")
);
CREATE TABLE "mcp_task_work_queue" (
  "id" TEXT DEFAULT (lower(hex(randomblob(16)))) NOT NULL,
  "task_id" TEXT NOT NULL,
  "action" TEXT NOT NULL,
  "state" TEXT DEFAULT 'ready' NOT NULL,
  "attempts" INTEGER DEFAULT 0 NOT NULL,
  "due_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL,
  "claim_expires_at" TEXT,
  "claim_token" TEXT,
  "last_error" TEXT,
  "traceparent" TEXT,
  "created_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL,
  "updated_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL,
  PRIMARY KEY ("id")
);
CREATE TABLE "mcp_event_delivery_queue" (
  "id" TEXT NOT NULL,
  "subscription_id" TEXT NOT NULL,
  "event_id" TEXT NOT NULL,
  "event_name" TEXT NOT NULL,
  "payload_json" TEXT NOT NULL,
  "cursor" TEXT NOT NULL,
  "state" TEXT DEFAULT 'ready' NOT NULL,
  "attempts" INTEGER DEFAULT 0 NOT NULL,
  "due_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL,
  "claim_expires_at" TEXT,
  "claim_token" TEXT,
  "last_error" TEXT,
  "traceparent" TEXT,
  "created_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL,
  "updated_at" TEXT DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')) NOT NULL,
  PRIMARY KEY ("id")
);
CREATE INDEX "idx_mcp_event_log_name_seq" ON "mcp_event_log" ("name", "seq");
CREATE INDEX "idx_mcp_event_log_seq" ON "mcp_event_log" ("seq");
CREATE INDEX "idx_mcp_event_log_event_id_name" ON "mcp_event_log" ("event_id", "name");
`

var (
	testTaskTables  = mcp.TaskTables{Tasks: "mcp_task", Work: "mcp_task_work_queue"}
	testEventTables = mcp.EventTables{Log: "mcp_event_log", Subscriptions: "mcp_event_subscription", SubscriptionType: "McpEventSubscription"}
)

// sqlDatabase is a database the stores run on: its dialect, and open,
// which opens another handle on it, as another replica would.
type sqlDatabase struct {
	name    string
	dialect mcp.Dialect
	open    func(t *testing.T) *sql.DB
	// connConfig is the Postgres connection a LISTEN opens; nil on SQLite.
	connConfig *pgx.ConnConfig
}

func sqliteDatabase(t *testing.T) sqlDatabase {
	t.Helper()
	path := filepath.Join(t.TempDir(), "mcp.sqlite")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	open := func(t *testing.T) *sql.DB {
		t.Helper()
		db, err := sqlitefile.OpenFile(path)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = db.Close() })
		return db
	}
	if _, err := open(t).Exec(sqliteMCPDDL); err != nil {
		t.Fatal(err)
	}
	return sqlDatabase{name: "sqlite", dialect: mcp.SQLite, open: open}
}

var schemaSeq atomic.Int64

func postgresDatabase(t *testing.T) (sqlDatabase, bool) {
	t.Helper()
	dsn := os.Getenv("SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL")
	if dsn == "" {
		return sqlDatabase{}, false
	}
	admin, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close() })
	schema := fmt.Sprintf("mcp_sql_%d_%d", time.Now().UnixNano(), schemaSeq.Add(1))
	if _, err := admin.Exec("CREATE SCHEMA " + schema); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = admin.Exec("DROP SCHEMA " + schema + " CASCADE") })
	cfg, err := pgx.ParseConfig(dsn)
	if err != nil {
		t.Fatal(err)
	}
	cfg.RuntimeParams["search_path"] = schema
	open := func(t *testing.T) *sql.DB {
		t.Helper()
		db := stdlib.OpenDB(*cfg.Copy())
		t.Cleanup(func() { _ = db.Close() })
		return db
	}
	if _, err := open(t).Exec(postgresMCPDDL); err != nil {
		t.Fatal(err)
	}
	return sqlDatabase{name: "postgres", dialect: mcp.Postgres, open: open, connConfig: cfg}, true
}

// eachDatabase runs fn on SQLite, and on Postgres when the environment
// names one.
func eachDatabase(t *testing.T, fn func(t *testing.T, d sqlDatabase)) {
	t.Run("sqlite", func(t *testing.T) { fn(t, sqliteDatabase(t)) })
	t.Run("postgres", func(t *testing.T) {
		d, ok := postgresDatabase(t)
		if !ok {
			t.Skip("set SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL to run the durable MCP stores on Postgres")
		}
		fn(t, d)
	})
}

// clock is a store's clock a test moves.
type clock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *clock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	c.now = c.now.Add(d)
	c.mu.Unlock()
}

func taskStore(t *testing.T, d sqlDatabase, db *sql.DB, opts mcp.SQLTaskStoreOptions) *mcp.SQLTaskStore {
	t.Helper()
	opts.Dialect, opts.Tables = d.dialect, testTaskTables
	store, err := mcp.NewSQLTaskStore(db, opts)
	if err != nil {
		t.Fatal(err)
	}
	return store
}

func TestSQLTaskStorePassesTheTasksCorpus(t *testing.T) {
	eachDatabase(t, func(t *testing.T, d sqlDatabase) {
		ctx := context.Background()
		c := &clock{now: time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC)}
		tools := map[string]*mcp.TaskToolConfig{}
		for _, tool := range loadTasksCorpus(t).Tools {
			tools[tool.Name] = tool.Task
		}
		store := taskStore(t, d, d.open(t), mcp.SQLTaskStoreOptions{Tools: tools, Now: c.Now, Log: func(err error) { t.Log(err) }})
		runTasksParity(t, parityTaskStore{
			set:     store,
			advance: c.advance,
			setInputRequired: func(id string, requests map[string]map[string]any, message string) error {
				_, err := store.SetInputRequired(ctx, id, requests, message)
				return err
			},
			complete: func(id string, result map[string]any, message string) error {
				_, err := store.Complete(ctx, id, result, message)
				return err
			},
		})
	})
}

func eventStore(t *testing.T, d sqlDatabase, db *sql.DB, opts mcp.SQLEventStoreOptions) *mcp.SQLEventStore {
	t.Helper()
	opts.Dialect, opts.Tables = d.dialect, testEventTables
	if opts.SealSecret == nil {
		opts.SealSecret = func(row, secret string) (string, error) { return "sealed:" + row + ":" + secret, nil }
	}
	store, err := mcp.NewSQLEventStore(db, opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	return store
}

func TestSQLEventStorePassesTheEventsCorpus(t *testing.T) {
	eachDatabase(t, func(t *testing.T, d sqlDatabase) {
		corpus := loadEventsCorpus(t)
		now := time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC)
		var mu sync.Mutex
		allowed := map[string][]string{}
		store := eventStore(t, d, d.open(t), mcp.SQLEventStoreOptions{
			Definitions:       corpus.Definitions,
			MaxRetainedEvents: 2,
			WebhookMaxTTL:     map[string]time.Duration{"order.shipped": time.Hour},
			Now:               func() time.Time { return now },
			AuthorizeEvent: func(_ context.Context, caller string, def mcp.EventDefinition) bool {
				return caller == "user:alice" || def.Name == "ticket.changed"
			},
			AuthorizeSubject: func(_ context.Context, caller, table, key string) bool {
				mu.Lock()
				defer mu.Unlock()
				callers, ok := allowed[table+"/"+key]
				if !ok || len(callers) == 0 {
					return true
				}
				for _, c := range callers {
					if c == caller {
						return true
					}
				}
				return false
			},
		})
		runEventsParity(t, parityEventStore{
			set: store,
			publish: func(eventID, name, timestamp string, data map[string]any, allowedCallers []string) {
				mu.Lock()
				allowed["ticket/"+eventID] = allowedCallers
				mu.Unlock()
				if _, err := store.Publish(context.Background(), mcp.PublishRequest{Name: name, Data: data, EventID: eventID, Timestamp: timestamp, SubjectTable: "ticket", SubjectKey: eventID}); err != nil {
					t.Fatalf("publish %s: %v", eventID, err)
				}
			},
			eventID: func(raw string) string { return rowrefs.UUIDFromDB(mcp.EventRowID(raw)) },
			subscriptionID: func(t *testing.T, id string) {
				if rowrefs.UUIDToDB(id) == "" {
					t.Fatalf("subscriptionId %q is no UUID", id)
				}
			},
		})
	})
}

// TestSQLEventStoreSealsSecretsAndKeepsRetention: a subscription's secret
// is stored sealed for its row, an expired subscription is deleted, and
// the log keeps an event's occurrences for its retention but its last
// occurrence always, so a cursor never goes back.
func TestSQLEventStoreSealsSecretsAndKeepsRetention(t *testing.T) {
	eachDatabase(t, func(t *testing.T, d sqlDatabase) {
		ctx := context.Background()
		c := &clock{now: time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC)}
		db := d.open(t)
		defs := loadEventsCorpus(t).Definitions
		store := eventStore(t, d, db, mcp.SQLEventStoreOptions{Definitions: defs, Now: c.Now, Retention: map[string]time.Duration{"ticket.changed": time.Hour}})
		sub, err := store.Subscribe(ctx, "user:alice", mcp.EventSubscribeRequest{Name: "order.shipped", CallbackURL: "https://hooks.example.com/e", Secret: "a-secret-of-sixteen-plus", TTLSeconds: 120})
		if err != nil {
			t.Fatal(err)
		}
		var secret string
		if err := db.QueryRow(`SELECT secret FROM mcp_event_subscription`).Scan(&secret); err != nil {
			t.Fatal(err)
		}
		if want := "sealed:" + rowrefs.UUIDToDB(sub.SubscriptionID) + ":a-secret-of-sixteen-plus"; secret != want {
			t.Errorf("stored secret = %q, want %q", secret, want)
		}
		c.advance(3 * time.Minute)
		if _, err := store.Subscribe(ctx, "user:bob", mcp.EventSubscribeRequest{Name: "order.shipped", CallbackURL: "https://hooks.example.com/b", Secret: "another-secret-of-16"}); err != nil {
			t.Fatal(err)
		}
		var n int
		if err := db.QueryRow(`SELECT COUNT(*) FROM mcp_event_subscription`).Scan(&n); err != nil || n != 1 {
			t.Errorf("subscriptions = %d (%v), want the expired one deleted", n, err)
		}

		for i := range 3 {
			if _, err := store.Publish(ctx, mcp.PublishRequest{Name: "ticket.changed", Data: map[string]any{"id": fmt.Sprint(i), "status": "open"}}); err != nil {
				t.Fatal(err)
			}
		}
		c.advance(2 * time.Hour)
		last, err := store.Publish(ctx, mcp.PublishRequest{Name: "order.shipped", Data: map[string]any{"orderId": "o", "region": "eu"}})
		if err != nil {
			t.Fatal(err)
		}
		c.advance(48 * time.Hour)
		next, err := store.Publish(ctx, mcp.PublishRequest{Name: "ticket.changed", Data: map[string]any{"id": "x", "status": "open"}})
		if err != nil {
			t.Fatal(err)
		}
		if last.Cursor != "4" || next.Cursor != "5" {
			t.Errorf("cursors = %s, %s, want 4 and 5: seq never goes back", last.Cursor, next.Cursor)
		}
		cursor := "1"
		poll, err := store.Poll(ctx, "user:alice", mcp.EventPollRequest{Name: "ticket.changed", Cursor: &cursor})
		if err != nil {
			t.Fatal(err)
		}
		if len(poll.Events) != 1 || poll.Events[0].Cursor != "5" || !poll.Truncated {
			t.Errorf("poll = %+v, want the one ticket.changed kept, truncated", poll)
		}
	})
}

// releasingCall is a task's call a test ends.
type releasingCall struct {
	started chan context.Context
	release chan mcp.CallOutcome
}

func newReleasingCall() *releasingCall {
	return &releasingCall{started: make(chan context.Context, 1), release: make(chan mcp.CallOutcome, 1)}
}

func (c *releasingCall) call(ctx context.Context) (mcp.CallOutcome, error) {
	c.started <- ctx
	select {
	case outcome := <-c.release:
		return outcome, nil
	case <-ctx.Done():
		return mcp.CallOutcome{}, ctx.Err()
	}
}

func waitTask(t *testing.T, store mcp.TaskSet, caller, id string, done func(*mcp.TaskRecord) bool) *mcp.TaskRecord {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		rec, err := store.Get(context.Background(), caller, id)
		if err != nil {
			t.Fatal(err)
		}
		if done(rec) {
			return rec
		}
		if time.Now().After(deadline) {
			t.Fatalf("task %s is %+v after 10s", id, rec)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestSQLTaskStoreRunsAndRecordsACall: a task's call runs on the replica
// that created it, reports progress through TaskOf, and its result is the
// task's; a cancel stops a running call and stays; a work message for a
// running task waits for it; and another store over the same database,
// as after a restart, reads the result.
func TestSQLTaskStoreRunsAndRecordsACall(t *testing.T) {
	eachDatabase(t, func(t *testing.T, d sqlDatabase) {
		ctx := context.Background()
		enqueued := atomic.Int64{}
		store := taskStore(t, d, d.open(t), mcp.SQLTaskStoreOptions{Heartbeat: 20 * time.Millisecond, OnEnqueue: func() { enqueued.Add(1) }})
		call := newReleasingCall()
		created, err := store.CreateAndRun(ctx, mcp.TaskCreateRequest{Caller: "user:ada", Tool: "export.run", Args: map[string]any{"format": "csv"}, TTLMs: 60_000}, call.call)
		if err != nil {
			t.Fatal(err)
		}
		if created.Status != mcp.TaskStatusWorking || enqueued.Load() != 1 {
			t.Fatalf("created %+v with %d enqueued", created, enqueued.Load())
		}
		runCtx := <-call.started
		if task := mcp.TaskOf(runCtx); task == nil || task.ID() != created.TaskID {
			t.Fatalf("the call's context runs as %v, want task %s", task, created.TaskID)
		} else if err := task.Progress(runCtx, "half way"); err != nil {
			t.Fatal(err)
		}
		if rec, _ := store.Get(ctx, "user:ada", created.TaskID); rec == nil || rec.StatusMessage != "half way" {
			t.Errorf("progress = %+v", rec)
		}
		if rec, _ := store.Get(ctx, "user:bob", created.TaskID); rec != nil {
			t.Errorf("another caller reads %+v", rec)
		}
		watched := make(chan error, 1)
		go func() { watched <- store.HandleWork(ctx, created.TaskID, "start") }()
		time.Sleep(100 * time.Millisecond)
		select {
		case err := <-watched:
			t.Fatalf("the work message for a running task returned %v before the call ended", err)
		default:
		}
		call.release <- mcp.CallOutcome{Result: json.RawMessage(`{"rows":42}`)}
		rec := waitTask(t, store, "user:ada", created.TaskID, func(r *mcp.TaskRecord) bool { return r != nil && r.Status == mcp.TaskStatusCompleted })
		if sc, _ := rec.Result["structuredContent"].(map[string]any); sc["rows"] != float64(42) {
			t.Errorf("result = %v", rec.Result)
		}
		if err := <-watched; err != nil {
			t.Errorf("the work message = %v", err)
		}

		// A cancel stops the running call, and the call's end leaves the
		// task cancelled.
		cancelled := newReleasingCall()
		second, err := store.CreateAndRun(ctx, mcp.TaskCreateRequest{Caller: "user:ada", Tool: "export.run", Args: map[string]any{"format": "json"}}, cancelled.call)
		if err != nil {
			t.Fatal(err)
		}
		callCtx := <-cancelled.started
		if _, err := store.Cancel(ctx, "user:ada", second.TaskID); err != nil {
			t.Fatal(err)
		}
		select {
		case <-callCtx.Done():
		case <-time.After(5 * time.Second):
			t.Fatal("the cancel did not stop the call")
		}
		if err := store.Wait(ctx); err != nil {
			t.Fatal(err)
		}
		if rec, _ := store.Get(ctx, "user:ada", second.TaskID); rec == nil || rec.Status != mcp.TaskStatusCancelled {
			t.Errorf("cancelled task = %+v", rec)
		}

		// After a restart: a new store over the same database reads both.
		restarted := taskStore(t, d, d.open(t), mcp.SQLTaskStoreOptions{})
		if rec, _ := restarted.Get(ctx, "user:ada", created.TaskID); rec == nil || rec.Status != mcp.TaskStatusCompleted || rec.Result == nil {
			t.Errorf("after a restart the task reads %+v", rec)
		}
	})
}

// TestSQLTaskStoreInterruptsATaskWhoseReplicaStopped: a working task no
// call stamps, because the replica that ran it stopped, is failed as
// interrupted by the worker of its start message on another replica,
// which waits while the task is stamped.
func TestSQLTaskStoreInterruptsATaskWhoseReplicaStopped(t *testing.T) {
	eachDatabase(t, func(t *testing.T, d sqlDatabase) {
		ctx := context.Background()
		heartbeat := 100 * time.Millisecond
		stopped := taskStore(t, d, d.open(t), mcp.SQLTaskStoreOptions{Heartbeat: heartbeat})
		other := taskStore(t, d, d.open(t), mcp.SQLTaskStoreOptions{Heartbeat: heartbeat})
		call := newReleasingCall()
		created, err := stopped.CreateAndRun(ctx, mcp.TaskCreateRequest{Caller: "user:ada", Tool: "export.run", Args: map[string]any{}}, call.call)
		if err != nil {
			t.Fatal(err)
		}
		<-call.started
		watched := make(chan error, 1)
		go func() { watched <- other.HandleWork(ctx, created.TaskID, "start") }()
		time.Sleep(5 * heartbeat)
		select {
		case err := <-watched:
			t.Fatalf("the worker returned %v while the call ran and stamped the task", err)
		default:
		}
		// The replica stops: its call ends without a word, and nothing
		// stamps the task again.
		if rec, _ := stopped.Get(ctx, "user:ada", created.TaskID); rec == nil || rec.Status != mcp.TaskStatusWorking {
			t.Fatalf("task = %+v", rec)
		}
		stopped.Close()
		select {
		case err := <-watched:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("the worker did not interrupt the task")
		}
		rec, _ := other.Get(ctx, "user:ada", created.TaskID)
		if rec == nil || rec.Status != mcp.TaskStatusFailed || rec.Error == nil || rec.Error.Code != mcp.TaskInterruptedCode {
			t.Errorf("interrupted task = %+v", rec)
		}
	})
}

// TestSQLStoresAcrossReplicas: two stores over one Postgres database, as
// two replicas: a task one creates the other reads and cancels, as its
// caller only, and an event one publishes wakes the other's stream
// through the LISTEN on EventsNotifyChannel, with no poll.
func TestSQLStoresAcrossReplicas(t *testing.T) {
	d, ok := postgresDatabase(t)
	if !ok {
		t.Skip("set SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL to run the durable MCP stores across replicas")
	}
	ctx := context.Background()
	a := taskStore(t, d, d.open(t), mcp.SQLTaskStoreOptions{})
	b := taskStore(t, d, d.open(t), mcp.SQLTaskStoreOptions{})
	created, err := a.Create(ctx, mcp.TaskCreateRequest{Caller: "user:ada", Tool: "export.run", Args: map[string]any{"format": "csv"}, IdempotencyKey: "k1"})
	if err != nil {
		t.Fatal(err)
	}
	again, err := b.Create(ctx, mcp.TaskCreateRequest{Caller: "user:ada", Tool: "export.run", Args: map[string]any{"format": "csv"}, IdempotencyKey: "k1"})
	if err != nil || again.TaskID != created.TaskID {
		t.Errorf("the other replica's retry = %+v, %v, want task %s", again, err, created.TaskID)
	}
	if rec, _ := b.Get(ctx, "user:ada", created.TaskID); rec == nil || rec.Status != mcp.TaskStatusWorking {
		t.Errorf("the other replica reads %+v", rec)
	}
	if _, err := b.Cancel(ctx, "user:bob", created.TaskID); err == nil {
		t.Error("another caller cancelled the task")
	}
	if _, err := b.Cancel(ctx, "user:ada", created.TaskID); err != nil {
		t.Fatal(err)
	}
	if rec, _ := a.Get(ctx, "user:ada", created.TaskID); rec == nil || rec.Status != mcp.TaskStatusCancelled {
		t.Errorf("the first replica reads %+v after the other's cancel", rec)
	}

	defs := loadEventsCorpus(t).Definitions
	hub := subscribe.NewHub()
	defer hub.Close()
	listenCtx, stopListening := context.WithCancel(ctx)
	defer stopListening()
	listener, err := subscribe.ListenPostgresConfig(listenCtx, d.connConfig, hub, subscribe.WithChannel(mcp.EventsNotifyChannel), subscribe.WithRawPayloads())
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	writer := eventStore(t, d, d.open(t), mcp.SQLEventStoreOptions{Definitions: defs})
	reader := eventStore(t, d, d.open(t), mcp.SQLEventStoreOptions{Definitions: defs, Wake: mcp.EventWake(hub, "mcp_event_log"), StreamPoll: time.Hour})
	got := make(chan mcp.EventOccurrence, 4)
	streamCtx, stopStream := context.WithCancel(ctx)
	defer stopStream()
	streamed := make(chan error, 1)
	go func() {
		_, err := reader.Stream(streamCtx, "user:ada", mcp.EventStreamRequest{Name: "ticket.changed"}, func(o mcp.EventOccurrence) error {
			got <- o
			return nil
		})
		streamed <- err
	}()
	// The LISTEN connects in the background: publish until the stream
	// hears one.
	deadline := time.After(10 * time.Second)
	for i := 0; ; i++ {
		occ, err := writer.Publish(ctx, mcp.PublishRequest{Name: "ticket.changed", Data: map[string]any{"id": fmt.Sprint(i), "status": "open"}})
		if err != nil {
			t.Fatal(err)
		}
		select {
		case o := <-got:
			if o.Name != "ticket.changed" || o.Cursor == "" {
				t.Errorf("streamed %+v after %+v", o, occ)
			}
			stopStream()
			if err := <-streamed; err != nil {
				t.Errorf("stream = %v", err)
			}
			return
		case <-time.After(200 * time.Millisecond):
		case <-deadline:
			t.Fatal("the other replica's stream never woke for a published event")
		}
	}
}

// TestSQLTaskStoreThroughTheMount: an endpoint whose task set is the
// durable store runs a task's call through the tool's route as the
// endpoint request's caller, after the request answered, and records the
// route's answer as the task's result.
func TestSQLTaskStoreThroughTheMount(t *testing.T) {
	eachDatabase(t, func(t *testing.T, d sqlDatabase) {
		tools, err := mcp.ParseRouteTools(`[{"name":"export_run","title":"Export","description":"Exports.","inputSchema":{"type":"object","properties":{"format":{"type":"string"}}},"annotations":{},"_meta":{},"operation":"reports.export","method":"POST","path":"/api/export","arguments":[{"key":"format","name":"format","in":"body"}],"task":{"mode":"optional","pollIntervalMs":500,"ttlSeconds":600}}]`)
		if err != nil {
			t.Fatal(err)
		}
		store := taskStore(t, d, d.open(t), mcp.SQLTaskStoreOptions{Tools: mcp.TaskConfigsOf(tools)})
		auth := func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "Bearer ada" {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				next.ServeHTTP(w, r.WithContext(session.ContextWithPrincipalID(r.Context(), "ada")))
			})
		}
		routes := auth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			progress := "no task"
			if task := mcp.TaskOf(r.Context()); task != nil {
				progress = "as task " + task.ID()
				_ = task.Progress(r.Context(), "exporting")
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"principal": session.GetPrincipalID(r.Context()), "format": body["format"], "progress": progress})
		}))
		handler, err := mcp.Mount{API: "reports", Version: "1.0.0", RequiresAuth: true, Tools: tools, Routes: routes}.Handler(mcp.EndpointOptions{Tasks: store})
		if err != nil {
			t.Fatal(err)
		}
		served := auth(handler)
		req := modernMCPRequest(t, 1, "tools/call", map[string]any{"name": "export_run", "arguments": map[string]any{"format": "csv"}}, true)
		req.Header.Set("Authorization", "Bearer ada")
		rec := httptest.NewRecorder()
		served.ServeHTTP(rec, req)
		var body map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
			t.Fatalf("tools/call answered %d %s", rec.Code, rec.Body.String())
		}
		result, _ := body["result"].(map[string]any)
		if result["resultType"] != "task" || result["pollIntervalMs"] != float64(500) || result["ttlMs"] != float64(600_000) {
			t.Fatalf("tools/call = %v", body)
		}
		id := result["taskId"].(string)
		caller := `["ada",null]`
		task := waitTask(t, store, caller, id, func(r *mcp.TaskRecord) bool { return r != nil && r.Status == mcp.TaskStatusCompleted })
		sc, _ := task.Result["structuredContent"].(map[string]any)
		if sc["principal"] != "ada" || sc["format"] != "csv" || !strings.HasPrefix(fmt.Sprint(sc["progress"]), "as task ") || task.StatusMessage != "exporting" {
			t.Errorf("the task's result = %+v (%q)", task.Result, task.StatusMessage)
		}
	})
}

// TestSQLEventStoreKeepsOccurrencesToTheirCallers: with no
// AuthorizeSubject, an occurrence of a row is no caller's and one of none
// is every admitted caller's; AuthorizeEventsBy admits a caller the
// endpoint authenticated, holding the event's permissions through its
// roles.
func TestSQLEventStoreKeepsOccurrencesToTheirCallers(t *testing.T) {
	d := sqliteDatabase(t)
	ctx := context.Background()
	defs := loadEventsCorpus(t).Definitions
	store := eventStore(t, d, d.open(t), mcp.SQLEventStoreOptions{
		Definitions:    defs,
		AuthorizeEvent: mcp.AuthorizeEventsBy(map[string]mcp.EventAccess{"order.shipped": {RequiresAuth: true, Permissions: []string{"orders.read"}}}),
	})
	if _, err := store.Publish(ctx, mcp.PublishRequest{Name: "ticket.changed", Data: map[string]any{"id": "a", "status": "open"}, SubjectTable: "ticket", SubjectKey: "a"}); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Publish(ctx, mcp.PublishRequest{Name: "ticket.changed", Data: map[string]any{"id": "b", "status": "open"}}); err != nil {
		t.Fatal(err)
	}
	cursor := "0"
	poll, err := store.Poll(ctx, "user:ada", mcp.EventPollRequest{Name: "ticket.changed", Cursor: &cursor})
	if err != nil {
		t.Fatal(err)
	}
	if len(poll.Events) != 1 || poll.Events[0].Data.(map[string]any)["id"] != "b" || poll.Cursor != "2" {
		t.Errorf("poll = %+v, want only the occurrence of no row", poll)
	}

	names := func(ctx context.Context) []string {
		listed, err := store.List(ctx, "")
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, def := range listed {
			out = append(out, def.Name)
		}
		return out
	}
	if got := strings.Join(names(ctx), ","); strings.Contains(got, "order.shipped") {
		t.Errorf("an anonymous caller is offered %s", got)
	}
	signedIn := session.ContextWithPrincipalID(ctx, "ada")
	if got := strings.Join(names(signedIn), ","); strings.Contains(got, "order.shipped") {
		t.Errorf("a caller without orders.read is offered %s", got)
	}
	permitted := session.ContextWithRoles(signedIn, []session.Role{{Name: "clerk", Permissions: []string{"orders.read"}}})
	if got := strings.Join(names(permitted), ","); !strings.Contains(got, "order.shipped") {
		t.Errorf("a caller with orders.read is offered %s", got)
	}
}

// TestSQLTaskStoreRunsATaskAsItsCaller: a task's call runs with the
// permissions its caller had when it was created, which its row's
// callerJson records, and with those of them the subject still holds: an
// API key's narrowing stays though the subject holds more, a role revoked
// since is gone, and a row that records no caller fails without running.
func TestSQLTaskStoreRunsATaskAsItsCaller(t *testing.T) {
	eachDatabase(t, func(t *testing.T, d sqlDatabase) {
		db := d.open(t)
		current := map[string][]string{"ada": {"reports.read", "reports.export"}}
		store := taskStore(t, d, db, mcp.SQLTaskStoreOptions{CurrentPermissions: func(_ context.Context, subject string) ([]string, error) {
			return current[subject], nil
		}})
		as := func(roles ...session.Role) context.Context {
			return session.ContextWithRoles(session.ContextWithPrincipalID(context.Background(), "ada"), roles)
		}
		run := func(t *testing.T, ctx context.Context) ([]string, *mcp.TaskRecord) {
			t.Helper()
			held := make(chan []string, 1)
			created, err := store.CreateAndRun(ctx, mcp.TaskCreateRequest{Caller: "user:ada", Tool: "export.run", Args: map[string]any{}}, func(ctx context.Context) (mcp.CallOutcome, error) {
				held <- identity.EffectivePermissions(session.GetRoles(ctx))
				return mcp.CallOutcome{Result: json.RawMessage(`{}`)}, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			rec := waitTask(t, store, "user:ada", created.TaskID, func(r *mcp.TaskRecord) bool { return r != nil && r.Status != mcp.TaskStatusWorking })
			select {
			case got := <-held:
				return got, rec
			default:
				return nil, rec
			}
		}

		// An API key narrowed to reports.read, of a subject who holds
		// reports.export too, runs with reports.read alone.
		narrowed, rec := run(t, as(session.Role{Name: "analyst", Permissions: []string{"reports.read"}}))
		if strings.Join(narrowed, ",") != "reports.read" || rec.Status != mcp.TaskStatusCompleted {
			t.Errorf("a narrowed key's task ran with %v (%s)", narrowed, rec.Status)
		}
		var stored string
		if err := db.QueryRow(`SELECT CAST(caller_json AS TEXT) FROM mcp_task WHERE id = '` + rowrefs.UUIDToDB(rec.TaskID) + `'`).Scan(&stored); err != nil {
			t.Fatal(err)
		}
		var caller mcp.TaskCaller
		if err := json.Unmarshal([]byte(stored), &caller); err != nil || caller.Subject != "ada" || strings.Join(caller.Permissions, ",") != "reports.read" {
			t.Errorf("callerJson = %s (%v)", stored, err)
		}

		// A subject who holds reports now keeps the reports.read its key
		// was narrowed to, and no more.
		current["ada"] = []string{"reports"}
		broader, _ := run(t, as(session.Role{Name: "analyst", Permissions: []string{"reports.read"}}))
		if strings.Join(broader, ",") != "reports.read" {
			t.Errorf("a narrowed key's task, its subject holding reports, ran with %v", broader)
		}

		// A role revoked since the task was created is gone from its call.
		current["ada"] = []string{"reports.read"}
		revoked, _ := run(t, as(session.Role{Name: "analyst", Permissions: []string{"reports.read", "reports.export"}}))
		if strings.Join(revoked, ",") != "reports.read" {
			t.Errorf("a task whose caller lost reports.export ran with %v", revoked)
		}

		// A row that records no caller fails, and its call never runs.
		created, err := store.Create(as(), mcp.TaskCreateRequest{Caller: "user:ada", Tool: "export.run", Args: map[string]any{"n": 1}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`UPDATE mcp_task SET caller_json = NULL`); err != nil {
			t.Fatal(err)
		}
		ran := false
		store.RunTask(context.Background(), created.TaskID, func(context.Context) (mcp.CallOutcome, error) {
			ran = true
			return mcp.CallOutcome{}, nil
		})
		failed := waitTask(t, store, "user:ada", created.TaskID, func(r *mcp.TaskRecord) bool { return r != nil && r.Status != mcp.TaskStatusWorking })
		if ran || failed.Status != mcp.TaskStatusFailed || failed.Error == nil || !strings.Contains(failed.Error.Message, "records no caller") {
			t.Errorf("a task with no recorded caller ran %v and reads %+v", ran, failed.Error)
		}
	})
}

// TestSQLEventStoreAdmitsOnlyCallersWithAnEventsPermissions: an event
// whose definition needs a permission is hidden from events/list and
// refused by poll, stream and subscribe for a caller without it, whether
// the roles' matcher checks it or the route's permission step (Permit)
// does, against the endpoint's request.
func TestSQLEventStoreAdmitsOnlyCallersWithAnEventsPermissions(t *testing.T) {
	d := sqliteDatabase(t)
	defs := loadEventsCorpus(t).Definitions
	for _, check := range []struct {
		name   string
		access mcp.EventAccess
	}{
		{"matcher", mcp.EventAccess{RequiresAuth: true, Permissions: []string{"orders.read"}}},
		{"permit", mcp.EventAccess{RequiresAuth: true, Permissions: []string{"orders.read"}, Permits: []func(http.Handler) http.Handler{session.RequirePermissions("orders.read")}}},
	} {
		t.Run(check.name, func(t *testing.T) {
			store := eventStore(t, d, d.open(t), mcp.SQLEventStoreOptions{
				Definitions:    defs,
				AuthorizeEvent: mcp.AuthorizeEventsBy(map[string]mcp.EventAccess{"order.shipped": check.access}),
			})
			as := func(roles ...session.Role) context.Context {
				ctx := session.ContextWithRoles(session.ContextWithPrincipalID(context.Background(), "ada"), roles)
				return mcp.ContextWithRequest(ctx, httptest.NewRequest(http.MethodPost, "/mcp", nil).WithContext(ctx))
			}
			admits := func(ctx context.Context) []bool {
				listed, err := store.List(ctx, "user:ada")
				if err != nil {
					t.Fatal(err)
				}
				cursor := "0"
				_, pollErr := store.Poll(ctx, "user:ada", mcp.EventPollRequest{Name: "order.shipped", Cursor: &cursor})
				streamCtx, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
				defer cancel()
				_, streamErr := store.Stream(streamCtx, "user:ada", mcp.EventStreamRequest{Name: "order.shipped", Cursor: &cursor}, func(mcp.EventOccurrence) error { return nil })
				_, subscribeErr := store.Subscribe(ctx, "user:ada", mcp.EventSubscribeRequest{Name: "order.shipped", CallbackURL: "https://hooks.example.com/a", Secret: "0123456789abcdef0123", TTLSeconds: 600})
				return []bool{
					slices.ContainsFunc(listed, func(def mcp.EventDefinition) bool { return def.Name == "order.shipped" }),
					pollErr == nil,
					streamErr == nil || errors.Is(streamErr, context.DeadlineExceeded),
					subscribeErr == nil,
				}
			}
			if got := admits(as(session.Role{Name: "clerk", Permissions: []string{"tickets.read"}})); slices.Contains(got, true) {
				t.Errorf("a caller without orders.read is admitted (list, poll, stream, subscribe) %v", got)
			}
			if got := admits(as(session.Role{Name: "clerk", Permissions: []string{"orders"}})); slices.Contains(got, false) {
				t.Errorf("a caller holding orders is refused (list, poll, stream, subscribe) %v", got)
			}
		})
	}
}
