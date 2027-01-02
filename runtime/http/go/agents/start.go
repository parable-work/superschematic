package agents

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/parable-work/superschematic/runtime/http/go/providers"
	"github.com/parable-work/superschematic/runtime/schema/go/access"
	"github.com/parable-work/superschematic/runtime/schema/go/notifications"
	"github.com/parable-work/superschematic/runtime/schema/go/orchestration"
)

// Only internal starts (approved resumptions and deliberate sandbox retries)
// reuse a run with a different delivery ID. A redelivery of the first request
// must never skip the backoff or resume a suspended run.
const (
	lastStart   = "_agentStartDelivery"
	pendingStep = "_agentPendingStep"
)

func canStart(run orchestration.Row, request Request, delivery string) bool {
	if run == nil || run.Str("status") != "queued" && run.Str("status") != "waiting" {
		return false
	}
	if request.Run == "" {
		return run.Str("status") == "queued" && run.Int("attempts") == 0
	}
	return delivery == "" || run.Object("input")[lastStart] != delivery
}

// lockedRun is called in a host transaction. A SQLite transaction already
// serializes writers. On Postgres lock the row before rechecking eligibility
// and running its workflow through the same transaction.
func (a *Agents) lockedRun(ctx context.Context, h orchestration.Host, id string) (orchestration.Row, error) {
	if !notifications.OnSQLite(h) {
		sql := fmt.Sprintf("SELECT 1 FROM %s WHERE %s = $1 FOR UPDATE", a.runs.Table, a.runs.C("id"))
		if _, err := h.Query(ctx, sql, a.runs.Value("id", id)); err != nil {
			return nil, err
		}
	}
	return a.run(ctx, h, id)
}

type launch struct {
	token  string
	grants []string
}

// claimStart reserves a single launch, including all target grants and the
// first task. A pre-launch failure rolls back the whole reservation. No
// transaction is held over the external launch.
func (a *Agents) claimStart(ctx context.Context, run, definition orchestration.Row, request Request, delivery string, endsAt time.Time) (*launch, error) {
	runID := run.Str("id")
	var claimed *launch
	err := a.inTransaction(ctx, func(h orchestration.Host) error {
		claimed = nil
		current, err := a.lockedRun(ctx, h, runID)
		if err != nil || !canStart(current, request, delivery) || current.Int("attempts") != run.Int("attempts") || current.Str("status") != run.Str("status") {
			return err
		}
		l := &launch{}
		for _, target := range targetsOf(current) {
			grant, issued, err := h.IssueGrant(h.System(ctx), access.IssueGrantInput{Holder: runID, HolderKind: "agent", Role: definition.Str("role"), TargetType: target.Table, TargetID: target.Key, EndsAt: &endsAt})
			if err != nil {
				return err
			}
			l.grants = append(l.grants, grant.ID)
			if l.token == "" {
				l.token = issued
			}
		}
		update := map[string]any{"grants": l.grants}
		if len(entriesOf(current["transcript"])) == 0 && current.Str("transcriptObject") == "" {
			entry := TranscriptEntry{Kind: "task", Role: providers.RoleUser, Content: taskOf(current, definition), Untrusted: current.Str("trigger") == TriggerInbound}
			update["transcript"] = a.withEntries(nil, entry)
		}
		if delivery != "" && request.Run != "" {
			input := startInput(current)
			input[lastStart] = delivery
			update["input"] = input
		}
		if err := a.startTransition(ctx, h, runID, "running", update); err != nil {
			return err
		}
		claimed = l
		return nil
	})
	return claimed, err
}

// The transition which wins the launch must actually succeed. A stale
// workflow transition cannot serve as permission to launch.
func (a *Agents) startTransition(ctx context.Context, h orchestration.Host, id, to string, values map[string]any) error {
	use, composed := h.Orchestration().UseOf(a.runs.Type, "status")
	if !composed {
		values["status"] = to
	}
	if err := a.write(a.self(ctx), h, a.runs, id, values); err != nil {
		return err
	}
	if composed {
		params, _ := json.Marshal(map[string]string{"to": to})
		_, err := h.Operation(a.self(ctx), a.runs.Type, id, use, "transition", params)
		return err
	}
	return nil
}

func startInput(row orchestration.Row) map[string]any {
	if input := row.Object("input"); input != nil {
		return input
	}
	return map[string]any{}
}

func pendingStepOf(row orchestration.Row) orchestration.Row {
	return orchestration.Row(row.Object("input")).Object(pendingStep)
}

// Record the result of the external launch before scheduling more work.
// The pending marker lets a retry recover a failed first watch or backoff
// enqueue without launching again. Remote bodies take no watch.
func (a *Agents) recordStart(ctx context.Context, id, delivery string, values map[string]any, next Request, delay time.Duration) error {
	if delivery == "" {
		if next.Step == "start" {
			if err := a.moveRun(ctx, id, "queued", nil); err != nil {
				return err
			}
			a.leaseCall(ctx, id, "release")
		} else if err := a.write(a.self(ctx), a.host, a.runs, id, values); err != nil {
			return err
		}
		if next.Step == "" {
			return nil
		}
		return a.enqueue(ctx, a.host, next, delay)
	}

	due := a.now().Add(delay).UnixMilli()
	save := func(h orchestration.Host) error {
		row, err := a.lockedRun(ctx, h, id)
		if err != nil || row == nil || ended(row.Str("status")) {
			return err
		}
		// A write may have succeeded but lost its acknowledgement.
		if pendingStepOf(row).Str("delivery") == delivery {
			return nil
		}
		if next.Step != "start" && row.Int("attempts") >= orchestration.IntOf(values["attempts"]) {
			return nil
		}
		if next.Step != "" {
			input := startInput(row)
			input[pendingStep] = map[string]any{"delivery": delivery, "step": next.Step, "due": due}
			values["input"] = input
		}
		if next.Step == "start" && row.Str("status") != "queued" {
			return a.startTransition(ctx, h, id, "queued", values)
		}
		return a.write(a.self(ctx), h, a.runs, id, values)
	}
	if err := a.inTransaction(ctx, save); err != nil {
		// The instance already exists outside the database. Retry only
		// recording its identity, never the provider call.
		if err := a.inTransaction(ctx, save); err != nil {
			return err
		}
	}
	if next.Step == "" {
		return nil
	}
	if next.Step == "start" {
		a.leaseCall(ctx, id, "release")
	}
	return a.enqueuePending(ctx, id, delivery, next)
}

// Clearing the marker and enqueueing commit together. A queue redelivery
// after either commit can finish the handoff without adding a second job.
func (a *Agents) enqueuePending(ctx context.Context, id, delivery string, next Request) error {
	return a.inTransaction(ctx, func(h orchestration.Host) error {
		row, err := a.lockedRun(ctx, h, id)
		if err != nil || row == nil || ended(row.Str("status")) {
			return err
		}
		pending := pendingStepOf(row)
		if pending.Str("delivery") != delivery {
			return nil
		}
		if pending.Str("step") == "watch" {
			next = Request{Step: "watch", Run: id}
		} else {
			next.Step = "start"
			next.Run = id
		}
		delay := max(0, time.UnixMilli(pending.Int("due")).Sub(a.now()))
		if err := a.enqueue(ctx, h, next, delay); err != nil {
			return err
		}
		input := startInput(row)
		delete(input, pendingStep)
		return a.write(a.self(ctx), h, a.runs, id, map[string]any{"input": input})
	})
}

func (a *Agents) enqueueWatch(ctx context.Context, h orchestration.Host, id string) error {
	return a.enqueue(ctx, h, Request{Step: "watch", Run: id}, time.Duration(a.opts.WatchSeconds)*time.Second)
}
