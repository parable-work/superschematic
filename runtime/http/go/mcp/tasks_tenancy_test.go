package mcp_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/parable-work/superschematic/runtime/http/go/mcp"
	"github.com/parable-work/superschematic/runtime/http/go/session"
	"github.com/parable-work/superschematic/runtime/http/go/tenancy"
)

// The durable task set on task tables tenancy scopes (#1269): the tasks
// table and its work queue each have the tenant column
// tenancy.defaultScoped gives them, and on Postgres the row-level security
// sqlgen writes, forced, read and written as a role that is no superuser
// (tenantPostgres), so a statement that names no tenant is refused as it
// is on a deployed database. Two tenants' tasks and work messages stay
// apart.

// tenantTaskTables are the task tables with their tenant columns.
var tenantTaskTables = mcp.TaskTables{Tasks: "mcp_task", Work: "mcp_task_work_queue", TaskTenant: "tenant_id", WorkTenant: "tenant_id"}

func tenantTaskStore(t *testing.T, d tenantDatabase, opts mcp.SQLTaskStoreOptions) *mcp.SQLTaskStore {
	t.Helper()
	opts.Dialect, opts.Tables = d.dialect, tenantTaskTables
	if opts.Log == nil {
		opts.Log = func(err error) { t.Log(err) }
	}
	store, err := mcp.NewSQLTaskStore(d.open(t), opts)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(store.Close)
	return store
}

// waitTaskIn is waitTask with the request's context, which carries its
// tenant.
func waitTaskIn(t *testing.T, ctx context.Context, store mcp.TaskSet, caller, id string, done func(*mcp.TaskRecord) bool) *mcp.TaskRecord {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		rec, err := store.Get(ctx, caller, id)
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

func isUnknownTask(err error) bool {
	var failure *mcp.TaskError
	return errors.As(err, &failure) && strings.HasPrefix(failure.Message, "Unknown task")
}

// TestSQLTaskStoreKeepsEachTenantsTasks: a task is kept in the tenant of
// the call that made it, with its work message, and its call runs and is
// recorded there, though the implementation reports progress with a
// context that carries no tenant; an idempotency key names a task of its
// tenant alone; tasks/get, tasks/update and tasks/cancel read the
// caller's tenant alone, so the same caller at another tenant's host is
// answered Unknown task; and a call with no tenant is refused.
func TestSQLTaskStoreKeepsEachTenantsTasks(t *testing.T) {
	eachTenantDatabase(t, func(t *testing.T, d tenantDatabase) {
		store := tenantTaskStore(t, d, mcp.SQLTaskStoreOptions{Heartbeat: 20 * time.Millisecond})
		ada := session.ContextWithRoles(session.ContextWithPrincipalID(context.Background(), "ada"), []session.Role{{Name: "analyst", Permissions: []string{"reports.read"}}})
		alpha, beta := inTenant(ada, alphaTenant), inTenant(ada, betaTenant)
		request := mcp.TaskCreateRequest{Caller: "user:ada", Tool: "export.run", Args: map[string]any{"format": "csv"}, IdempotencyKey: "k1", TTLMs: 60_000}
		run := func(ctx context.Context) string {
			t.Helper()
			created, err := store.CreateAndRun(ctx, request, func(ctx context.Context) (mcp.CallOutcome, error) {
				tc, _ := tenancy.FromContext(ctx)
				if err := mcp.TaskOf(ctx).Progress(context.Background(), "exporting in "+tc.TenantID()); err != nil {
					return mcp.CallOutcome{}, err
				}
				return mcp.CallOutcome{Result: json.RawMessage(`{"tenant":"` + tc.TenantID() + `"}`)}, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			return created.TaskID
		}
		inAlpha, inBeta := run(alpha), run(beta)
		if inAlpha == inBeta {
			t.Fatalf("one idempotency key in two tenants named one task, %s", inAlpha)
		}
		if again, err := store.Create(alpha, request); err != nil || again.TaskID != inAlpha {
			t.Errorf("alpha's retry of its key = %+v, %v, want its task %s", again, err, inAlpha)
		}
		for _, c := range []struct {
			ctx        context.Context
			id, tenant string
		}{{alpha, inAlpha, alphaTenant}, {beta, inBeta, betaTenant}} {
			rec := waitTaskIn(t, c.ctx, store, "user:ada", c.id, func(r *mcp.TaskRecord) bool { return r != nil && r.Status != mcp.TaskStatusWorking })
			sc, _ := rec.Result["structuredContent"].(map[string]any)
			if rec.Status != mcp.TaskStatusCompleted || sc["tenant"] != c.tenant || rec.StatusMessage != "exporting in "+c.tenant {
				t.Errorf("the task of %s = %+v, want it completed in its tenant", c.tenant, rec)
			}
		}
		if got, want := tenantsOf(t, d, "mcp_task", "tenant_id"), []string{alphaTenant, betaTenant}; !slices.Equal(got, want) {
			t.Errorf("the tasks' tenants = %v, want %v", got, want)
		}
		if got, want := tenantsOf(t, d, "mcp_task_work_queue", "tenant_id"), []string{alphaTenant, betaTenant}; !slices.Equal(got, want) {
			t.Errorf("the work messages' tenants = %v, want %v", got, want)
		}

		// The same caller at the other tenant's host.
		if rec, err := store.Get(beta, "user:ada", inAlpha); err != nil || rec != nil {
			t.Errorf("beta reads alpha's task: %+v, %v", rec, err)
		}
		if _, err := store.Update(beta, "user:ada", inAlpha, map[string]any{}); !isUnknownTask(err) {
			t.Errorf("beta's update of alpha's task = %v, want Unknown task", err)
		}
		if _, err := store.Cancel(beta, "user:ada", inAlpha); !isUnknownTask(err) {
			t.Errorf("beta's cancel of alpha's task = %v, want Unknown task", err)
		}
		if _, err := store.Complete(beta, inAlpha, map[string]any{}, ""); !errors.Is(err, mcp.ErrTaskFinished) {
			t.Errorf("beta's write to alpha's task = %v, want ErrTaskFinished", err)
		}

		// With no tenant.
		if _, err := store.Create(ada, request); !errors.Is(err, mcp.ErrNoTenant) {
			t.Errorf("a create with no tenant = %v, want ErrNoTenant", err)
		}
		if _, err := store.Get(ada, "user:ada", inAlpha); !errors.Is(err, mcp.ErrNoTenant) {
			t.Errorf("a get with no tenant = %v, want ErrNoTenant", err)
		}
		if _, err := store.Update(ada, "user:ada", inAlpha, map[string]any{}); !errors.Is(err, mcp.ErrNoTenant) {
			t.Errorf("an update with no tenant = %v, want ErrNoTenant", err)
		}
		if _, err := store.Cancel(ada, "user:ada", inAlpha); !errors.Is(err, mcp.ErrNoTenant) {
			t.Errorf("a cancel with no tenant = %v, want ErrNoTenant", err)
		}
		if err := store.HandleWork(ada, inAlpha, "start"); !errors.Is(err, mcp.ErrNoTenant) {
			t.Errorf("a start message with no tenant = %v, want ErrNoTenant", err)
		}

		// An input the task waits for is answered in its tenant alone, and
		// a cancel there stays.
		asked := make(chan struct{})
		waiting, err := store.CreateAndRun(alpha, mcp.TaskCreateRequest{Caller: "user:ada", Tool: "export.run", Args: map[string]any{"format": "json"}}, func(ctx context.Context) (mcp.CallOutcome, error) {
			go func() {
				waitTaskIn(t, alpha, store, "user:ada", mcp.TaskOf(ctx).ID(), func(r *mcp.TaskRecord) bool { return r != nil && r.Status == mcp.TaskStatusInputRequired })
				close(asked)
			}()
			answers, err := mcp.TaskOf(ctx).Input(context.Background(), map[string]map[string]any{"confirm": {"method": "elicitation/create"}}, "")
			if err != nil {
				return mcp.CallOutcome{}, err
			}
			return mcp.CallOutcome{Result: json.RawMessage(mustJSON(t, answers))}, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		<-asked
		if _, err := store.Update(beta, "user:ada", waiting.TaskID, map[string]any{"confirm": true}); !isUnknownTask(err) {
			t.Errorf("beta's answer to alpha's task = %v, want Unknown task", err)
		}
		if _, err := store.Update(alpha, "user:ada", waiting.TaskID, map[string]any{"confirm": true}); err != nil {
			t.Fatal(err)
		}
		answered := waitTaskIn(t, alpha, store, "user:ada", waiting.TaskID, func(r *mcp.TaskRecord) bool { return r != nil && r.Status == mcp.TaskStatusCompleted })
		if sc, _ := answered.Result["structuredContent"].(map[string]any); sc["confirm"] != true {
			t.Errorf("the answered task = %+v", answered.Result)
		}
		held := newReleasingCall()
		running, err := store.CreateAndRun(beta, mcp.TaskCreateRequest{Caller: "user:ada", Tool: "export.run", Args: map[string]any{}}, held.call)
		if err != nil {
			t.Fatal(err)
		}
		callCtx := <-held.started
		if cancelled, err := store.Cancel(beta, "user:ada", running.TaskID); err != nil || cancelled.Status != mcp.TaskStatusCancelled {
			t.Fatalf("beta's cancel of its task = %+v, %v", cancelled, err)
		}
		select {
		case <-callCtx.Done():
		case <-time.After(5 * time.Second):
			t.Fatal("the cancel did not stop the call")
		}
		if err := store.Wait(context.Background()); err != nil {
			t.Fatal(err)
		}
		if rec, _ := store.Get(beta, "user:ada", running.TaskID); rec == nil || rec.Status != mcp.TaskStatusCancelled {
			t.Errorf("the cancelled task = %+v", rec)
		}
	})
}

func mustJSON(t *testing.T, v any) []byte {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// TestSQLTaskStoreWatchesATaskInItsTenant: the worker of a start message
// watches its task in the tenant it restored from the message's claim: in
// another tenant the task is not there, and in its own a task whose
// replica stopped is failed as interrupted. A prune sweeps the expired
// tasks of every tenant.
func TestSQLTaskStoreWatchesATaskInItsTenant(t *testing.T) {
	eachTenantDatabase(t, func(t *testing.T, d tenantDatabase) {
		heartbeat := 50 * time.Millisecond
		stopped := tenantTaskStore(t, d, mcp.SQLTaskStoreOptions{Heartbeat: heartbeat})
		other := tenantTaskStore(t, d, mcp.SQLTaskStoreOptions{Heartbeat: heartbeat})
		ada := session.ContextWithPrincipalID(context.Background(), "ada")
		alpha, beta := inTenant(ada, alphaTenant), inTenant(ada, betaTenant)
		call := newReleasingCall()
		created, err := stopped.CreateAndRun(alpha, mcp.TaskCreateRequest{Caller: "user:ada", Tool: "export.run", Args: map[string]any{}}, call.call)
		if err != nil {
			t.Fatal(err)
		}
		<-call.started
		stopped.Close()
		// The worker's context is the tenant of the claim, with no caller.
		if err := other.HandleWork(inTenant(context.Background(), betaTenant), created.TaskID, "start"); err != nil {
			t.Fatal(err)
		}
		if rec, _ := other.Get(alpha, "user:ada", created.TaskID); rec == nil || rec.Status != mcp.TaskStatusWorking {
			t.Fatalf("a start message in another tenant left the task %+v, want it working", rec)
		}
		watched := make(chan error, 1)
		go func() {
			watched <- other.HandleWork(inTenant(context.Background(), alphaTenant), created.TaskID, "start")
		}()
		select {
		case err := <-watched:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("the worker did not interrupt the task")
		}
		if rec, _ := other.Get(alpha, "user:ada", created.TaskID); rec == nil || rec.Status != mcp.TaskStatusFailed || rec.Error == nil || rec.Error.Code != mcp.TaskInterruptedCode {
			t.Errorf("the interrupted task = %+v", rec)
		}

		// Each tenant's expired tasks are swept, by a prune with no tenant.
		c := &clock{now: time.Now()}
		timed := tenantTaskStore(t, d, mcp.SQLTaskStoreOptions{Now: c.Now})
		for _, ctx := range []context.Context{alpha, beta} {
			if _, err := timed.Create(ctx, mcp.TaskCreateRequest{Caller: "user:ada", Tool: "export.run", Args: map[string]any{}, TTLMs: 1000}); err != nil {
				t.Fatal(err)
			}
		}
		if got := tenantsOf(t, d, "mcp_task", "tenant_id"); !slices.Equal(got, []string{alphaTenant, alphaTenant, betaTenant}) {
			t.Fatalf("the tasks' tenants = %v, want alpha's two and beta's one", got)
		}
		c.advance(48 * time.Hour)
		if err := timed.HandleWork(context.Background(), "", "prune"); err != nil {
			t.Fatal(err)
		}
		if got := tenantsOf(t, d, "mcp_task", "tenant_id"); len(got) != 0 {
			t.Errorf("after the prune the tasks' tenants = %v, want none", got)
		}
	})
}

// TestSQLTaskStoreFailsATaskWhoseCallerLeftItsTenant: a task's call runs
// while its caller is a member of the tenant the task is kept in; one
// whose caller is no longer its member, or whose tenant is gone, fails
// with that reason and its call does not run.
func TestSQLTaskStoreFailsATaskWhoseCallerLeftItsTenant(t *testing.T) {
	eachTenantDatabase(t, func(t *testing.T, d tenantDatabase) {
		var mu sync.Mutex
		members := map[string]bool{alphaTenant + "/ada": true}
		store := tenantTaskStore(t, d, mcp.SQLTaskStoreOptions{TenantMember: func(ctx context.Context, tenant, subject string) (bool, error) {
			mu.Lock()
			defer mu.Unlock()
			// The check runs in the task's tenant.
			if tc, ok := tenancy.FromContext(ctx); !ok || tc.TenantID() != tenant {
				return false, errors.New("the membership check ran outside the task's tenant")
			}
			return members[tenant+"/"+subject], nil
		}})
		alpha := inTenant(session.ContextWithPrincipalID(context.Background(), "ada"), alphaTenant)
		run := func() (bool, *mcp.TaskRecord) {
			t.Helper()
			ran := make(chan struct{}, 1)
			created, err := store.CreateAndRun(alpha, mcp.TaskCreateRequest{Caller: "user:ada", Tool: "export.run", Args: map[string]any{}}, func(context.Context) (mcp.CallOutcome, error) {
				ran <- struct{}{}
				return mcp.CallOutcome{Result: json.RawMessage(`{}`)}, nil
			})
			if err != nil {
				t.Fatal(err)
			}
			rec := waitTaskIn(t, alpha, store, "user:ada", created.TaskID, func(r *mcp.TaskRecord) bool { return r != nil && r.Status != mcp.TaskStatusWorking })
			return len(ran) == 1, rec
		}
		if ran, rec := run(); !ran || rec.Status != mcp.TaskStatusCompleted {
			t.Errorf("a member's task ran %v and reads %+v", ran, rec)
		}
		mu.Lock()
		delete(members, alphaTenant+"/ada")
		mu.Unlock()
		ran, rec := run()
		if ran || rec.Status != mcp.TaskStatusFailed || rec.Error == nil || !strings.Contains(rec.Error.Message, "no longer a member of the task's tenant") {
			t.Errorf("the task of a caller who left its tenant ran %v and reads %+v (%+v)", ran, rec, rec.Error)
		}
	})
}
