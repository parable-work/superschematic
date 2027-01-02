package agents

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/parable-work/superschematic/runtime/http/go/inbound"
	"github.com/parable-work/superschematic/runtime/http/go/notify"
	"github.com/parable-work/superschematic/runtime/http/go/tenancy"
	"github.com/parable-work/superschematic/runtime/http/go/worker"
	"github.com/parable-work/superschematic/runtime/schema/go/access"
	"github.com/parable-work/superschematic/runtime/schema/go/notifications"
	"github.com/parable-work/superschematic/runtime/schema/go/orchestration"
)

type redeliveryQueue struct {
	stubAgentQueue
	id, name string
	message  any
	attempt  int
}

func (q *redeliveryQueue) Name() string { return q.name }

func (q *redeliveryQueue) Claim(context.Context, int, time.Duration) ([]orchestration.Claim, error) {
	raw, err := json.Marshal(q.message)
	if err != nil {
		return nil, err
	}
	q.attempt++
	return []orchestration.Claim{{ID: q.id, Token: fmt.Sprint(q.attempt), Attempt: q.attempt, Message: raw}}, nil
}

type redeliveryHost struct {
	*sqliteAgentTestHost
	tx                                    sync.Mutex
	queue                                 redeliveryQueue
	failGrant, failWatch, loseInstanceAck bool
	backoffs, attempts                    int
	retry                                 Request
	delay                                 time.Duration
	watches                               int
	launches                              atomic.Int32
}

func (h *redeliveryHost) QueueOf(name string) orchestration.Queue {
	h.queue.name = name
	return &h.queue
}

func (h *redeliveryHost) Transaction(_ context.Context, fn func(notifications.Host) error) error {
	h.tx.Lock()
	defer h.tx.Unlock()
	return fn(h)
}

var errDelivery = errors.New("simulated delivery failure")

func (h *redeliveryHost) Update(ctx context.Context, table, id string, data json.RawMessage) error {
	if err := h.sqliteAgentTestHost.Update(ctx, table, id, data); err != nil {
		return err
	}
	var patch map[string]any
	if err := json.Unmarshal(data, &patch); err != nil {
		return err
	}
	if h.loseInstanceAck && patch["instance"] != nil {
		h.loseInstanceAck = false
		return errDelivery
	}
	return nil
}

func (h *redeliveryHost) Operation(ctx context.Context, table, key, use, op string, data json.RawMessage) (json.RawMessage, error) {
	if op == "recordAttempt" {
		h.attempts++
		return json.Marshal(map[string]any{"retryAt": time.Now().Add(30 * time.Second).UnixMilli()})
	}
	return h.sqliteAgentTestHost.Operation(ctx, table, key, use, op, data)
}

func (h *redeliveryHost) EnqueueOn(_ context.Context, _ string, data json.RawMessage, delay time.Duration) error {
	var req Request
	if err := json.Unmarshal(data, &req); err != nil {
		return err
	}
	if req.Step == "start" {
		h.backoffs++
		h.delay = delay
		h.retry = req
		if h.backoffs == 1 {
			return errDelivery
		}
		return nil
	}
	if req.Step != "watch" {
		return fmt.Errorf("unexpected step %s", req.Step)
	}
	if h.failWatch {
		h.failWatch = false
		return errDelivery
	}
	h.watches++
	return nil
}

func (h *redeliveryHost) IssueGrant(ctx context.Context, input access.IssueGrantInput) (access.Grant, string, error) {
	if h.failGrant {
		h.failGrant = false
		return access.Grant{}, "", errDelivery
	}
	return h.sqliteAgentTestHost.IssueGrant(ctx, input)
}

func newRedeliveryHost(t *testing.T) *redeliveryHost {
	t.Helper()
	h := &redeliveryHost{sqliteAgentTestHost: newSQLiteAgentTestHost(t)}
	h.db.SetMaxOpenConns(1)
	_, err := h.db.Exec(`INSERT INTO agent(id,name,role,inbound) VALUES ('id-a','a','worker',1),('id-b','b','worker',0);
	INSERT INTO agent_control(id,agent,paused) VALUES ('all',NULL,0),('a','id-a',0),('b','id-b',0);`)
	if err != nil {
		t.Fatal(err)
	}
	h.queue.id = "request-1"
	h.queue.message = Request{Agent: "a", SubjectTable: "Task", SubjectKey: "task-1"}
	return h
}

func (h *redeliveryHost) dispatcher(t *testing.T) *Agents {
	t.Helper()
	a, err := New(h, Options{
		Endpoint:    "http://localhost/api/agents",
		Providers:   newTestProviders(t, &stubSandboxProvider{}),
		SandboxSpec: func(run, definition orchestration.Row) SandboxExtra { h.launches.Add(1); return SandboxExtra{} },
	})
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func claimStartMessage(t *testing.T, q worker.Queue) worker.Message {
	t.Helper()
	messages, err := q.Claim(t.Context(), 1, q.Lease)
	if err != nil || len(messages) != 1 {
		t.Fatalf("claim %s: %d messages, %v", q.Name, len(messages), err)
	}
	return messages[0]
}

func (h *redeliveryHost) check(t *testing.T, runs, launches, watches, grants int) {
	t.Helper()
	var n int
	if err := h.db.QueryRow("SELECT COUNT(*) FROM agent_run").Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != runs || int(h.launches.Load()) != launches || h.watches != watches || len(h.grants) != grants {
		t.Fatalf("runs, launches, watches, grants = %d,%d,%d,%d, want %d,%d,%d,%d", n, h.launches.Load(), h.watches, len(h.grants), runs, launches, watches, grants)
	}
}

func TestWorkerStartRecoversGrantAndWatchFailuresWithoutRelaunch(t *testing.T) {
	h := newRedeliveryHost(t)
	h.failGrant = true
	h.failWatch = true
	// Rebuild the dispatcher for every claim to simulate a different worker.
	handle := func() error { return claimStartMessage(t, h.dispatcher(t).WorkerQueue()).Handle(t.Context()) }
	if err := handle(); !errors.Is(err, errDelivery) {
		t.Fatalf("grant failure: %v", err)
	}
	h.check(t, 1, 0, 0, 0)
	if err := handle(); !errors.Is(err, errDelivery) {
		t.Fatalf("watch failure: %v", err)
	}
	h.check(t, 1, 1, 0, 1)
	if err := handle(); err != nil {
		t.Fatal(err)
	}
	// Reclaim once more after losing the queue completion response.
	if err := handle(); err != nil {
		t.Fatal(err)
	}
	h.check(t, 1, 1, 1, 1)
	var status string
	var attempts, entries int
	if err := h.db.QueryRow("SELECT status, attempts, json_array_length(transcript) FROM agent_run").Scan(&status, &attempts, &entries); err != nil {
		t.Fatal(err)
	}
	if status != "running" || attempts != 1 || entries != 1 {
		t.Fatalf("status=%s attempts=%d entries=%d", status, attempts, entries)
	}
}

func TestWorkerStartIdentityAndExplicitResume(t *testing.T) {
	h := newRedeliveryHost(t)
	a := h.dispatcher(t)
	q := a.WorkerQueue()
	run := func(tenant string) {
		t.Helper()
		ctx := tenancy.WithContext(t.Context(), tenancy.NewForTest(tenant, ""))
		if err := claimStartMessage(t, q).Handle(ctx); err != nil {
			t.Fatal(err)
		}
	}
	run("alpha")
	var id string
	if err := h.db.QueryRow("SELECT id FROM agent_run").Scan(&id); err != nil {
		t.Fatal(err)
	}
	wait := func() {
		t.Helper()
		if _, err := h.db.Exec("UPDATE agent_run SET status='waiting' WHERE id=?", id); err != nil {
			t.Fatal(err)
		}
	}
	wait()
	run("alpha")
	h.check(t, 1, 1, 1, 1)
	run("beta")
	h.queue.message = Request{Agent: "b", SubjectTable: "Task", SubjectKey: "task-1"}
	run("alpha")
	h.queue.id = "request-2"
	run("alpha")
	h.check(t, 4, 4, 4, 4)
	h.queue.message = Request{Step: "start", Run: id}
	h.queue.id = "approval-1"
	run("alpha")
	wait()
	run("alpha")
	h.check(t, 4, 5, 5, 5)
	h.queue.id = "approval-2"
	run("alpha")
	h.check(t, 4, 6, 6, 6)
}

func TestWorkerStartRefusedOnce(t *testing.T) {
	h := newRedeliveryHost(t)
	if _, err := h.db.Exec("UPDATE agent_control SET paused=1"); err != nil {
		t.Fatal(err)
	}
	q := h.dispatcher(t).WorkerQueue()
	for range 2 {
		if err := claimStartMessage(t, q).Handle(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	h.check(t, 1, 0, 0, 0)
}

func TestInboundWorkerStartReusesItsRun(t *testing.T) {
	h := newRedeliveryHost(t)
	h.odefs.Parts["conversations"] = notifications.Part{}
	h.odefs.Parts["messages"] = notifications.Part{}
	h.ndefs.Parts["channelIdentities"] = notifications.Part{}
	h.grants["party-grant"] = access.Grant{ID: "party-grant", Holder: "customer", HolderKind: "party", Role: "customer", TargetType: "Task", TargetID: "task-1"}
	h.queue.message = inbound.RunRequest{Trigger: TriggerInbound, Party: orchestration.PartyRef{Table: "Customer", Key: "customer"}, Grant: "party-grant"}
	in, err := inbound.New(h, inbound.Options{Notifier: &notify.Notifier{}})
	if err != nil {
		t.Fatal(err)
	}
	q, err := in.RunQueue(h.dispatcher(t).HandleRunRequest)
	if err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := claimStartMessage(t, q).Handle(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	// Original party grant plus the two grants scoped to target and party.
	h.check(t, 1, 1, 1, 3)
}

func TestWorkerStartLostInstanceAcknowledgement(t *testing.T) {
	h := newRedeliveryHost(t)
	h.loseInstanceAck = true
	for range 2 {
		if err := claimStartMessage(t, h.dispatcher(t).WorkerQueue()).Handle(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if h.loseInstanceAck {
		t.Fatal("instance write was not exercised")
	}
	h.check(t, 1, 1, 1, 1)
}

func TestWorkerStartRetriesEnqueueWithoutSkippingBackoff(t *testing.T) {
	h := newRedeliveryHost(t)
	runDef := h.odefs.Tables["AgentRun"]
	runDef.Uses = map[string]string{"retries": "retry-use"}
	h.odefs.Tables["AgentRun"] = runDef
	first := h.dispatcher(t)
	first.opts.Providers = nil // Starting the instance fails.
	if err := claimStartMessage(t, first.WorkerQueue()).Handle(t.Context()); !errors.Is(err, errDelivery) {
		t.Fatalf("retry enqueue failure: %v", err)
	}
	h.check(t, 1, 0, 0, 1)
	for range 2 {
		if err := claimStartMessage(t, h.dispatcher(t).WorkerQueue()).Handle(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	h.check(t, 1, 0, 0, 1)
	if h.attempts != 1 || h.backoffs != 2 || h.delay <= 0 || h.retry.Run == "" {
		t.Fatalf("attempts=%d backoff enqueues=%d delay=%v retry=%+v", h.attempts, h.backoffs, h.delay, h.retry)
	}
	h.queue.id = "retry-1"
	h.queue.message = h.retry
	if err := claimStartMessage(t, h.dispatcher(t).WorkerQueue()).Handle(t.Context()); err != nil {
		t.Fatal(err)
	}
	h.check(t, 1, 1, 1, 2)
}

func TestOverlappingWorkerClaimsLaunchOnce(t *testing.T) {
	h := newRedeliveryHost(t)
	h.failGrant = true
	a, b := h.dispatcher(t), h.dispatcher(t)
	// Leave the durable row queued, then let two workers race to start it.
	if err := claimStartMessage(t, a.WorkerQueue()).Handle(t.Context()); !errors.Is(err, errDelivery) {
		t.Fatalf("prepare queued run: %v", err)
	}
	first, second := claimStartMessage(t, a.WorkerQueue()), claimStartMessage(t, b.WorkerQueue())
	results := make(chan error, 2)
	for _, msg := range []worker.Message{first, second} {
		go func() { results <- msg.Handle(t.Context()) }()
	}
	for range 2 {
		if err := <-results; err != nil {
			t.Error(err)
		}
	}
	h.check(t, 1, 1, 1, 1)
}
