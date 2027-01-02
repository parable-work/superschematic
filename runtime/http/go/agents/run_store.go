package agents

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"

	"github.com/parable-work/superschematic/runtime/schema/go/orchestration"
)

// The generated host opts in only for a plain run table, inside the
// dispatcher's transaction. Custom hosts and tables with repository hooks
// (e.g. Workflow, Lease or Retries), access checks, stamps or wakeups must
// observe the normal repository write, including any refusal it returns.
type directRunHost interface {
	DirectRunUpdates(context.Context) bool
}

// applyRunDelta modifies counters and lists together in the caller's
// transaction. Lock before reading the affected fields on the repository
// path: an ordinary READ COMMITTED transaction does not prevent lost updates.
func (a *Agents) applyRunDelta(ctx context.Context, h orchestration.Host, id string, delta orchestration.Delta) error {
	if len(delta.Increment)+len(delta.Append)+len(delta.AddUnique) == 0 {
		return nil
	}
	as := a.self(ctx)
	def := h.Orchestration().Tables[a.runs.Type]
	if direct, ok := h.(directRunHost); ok && !def.Versioned && len(def.Uses) == 0 && direct.DirectRunUpdates(as) {
		_, err := orchestration.ApplyDelta(as, h, a.runs, id, delta)
		return err
	}

	fields := slices.Collect(maps.Keys(delta.Increment))
	fields = slices.AppendSeq(fields, maps.Keys(delta.Append))
	fields = slices.AppendSeq(fields, maps.Keys(delta.AddUnique))
	slices.Sort(fields)
	current, err := orchestration.ByIDForUpdate(ctx, h, a.runs, id, fields...)
	if err != nil || current == nil {
		return err
	}
	patch := make(map[string]any, len(fields))
	for field, by := range delta.Increment {
		patch[field] = current.Int(field) + by
	}
	for field, values := range delta.Append {
		existing, err := runArray(current[field])
		if err != nil {
			return fmt.Errorf("agents: read run %s: %w", field, err)
		}
		patch[field] = append(existing, values...)
	}
	for field, id := range delta.AddUnique {
		ids := current.Strings(field)
		if !slices.Contains(ids, id) {
			patch[field] = append(ids, id)
		}
	}
	if len(patch) == 0 {
		return nil
	}
	return a.write(as, h, a.runs, id, patch)
}

// The statement drivers decode arrays to []any. A custom host may return
// a typed slice or raw JSON. Preserve those entries too, and never replace
// a malformed nonempty value with just the new items.
func runArray(value any) ([]any, error) {
	var data []byte
	switch v := value.(type) {
	case nil:
		return nil, nil
	case []any:
		return v, nil
	case []byte:
		data = v
	case json.RawMessage:
		data = v
	case string:
		data = []byte(v)
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return nil, err
		}
		data = b
	}
	var entries []json.RawMessage
	if err := json.Unmarshal(data, &entries); err != nil {
		return nil, err
	}
	out := make([]any, len(entries))
	for i, entry := range entries {
		out[i] = entry
	}
	return out, nil
}

// appendRun keeps the event and its counters in the same statement. Only
// polling for an outstanding approval needs to inspect the previous entry.
func (a *Agents) appendRun(ctx context.Context, runID string, delta orchestration.Delta, entries ...TranscriptEntry) error {
	return a.inTransaction(ctx, func(h orchestration.Host) error {
		if len(entries) == 1 && entries[0].Outcome == "approval_required" {
			tail, err := orchestration.LastArrayItemForUpdate(ctx, h, a.runs, runID, "transcript")
			if err != nil {
				return err
			}
			var last TranscriptEntry
			if json.Unmarshal(tail, &last) == nil && last.Kind == "call" && last.Tool == entries[0].Tool && last.Outcome == "approval_required" && CanonicalJSON(last.Args) == CanonicalJSON(entries[0].Args) {
				entries = nil
			}
		}
		if len(entries) > 0 {
			next := make([]any, 0, len(entries))
			for _, entry := range a.withEntries(nil, entries...) {
				next = append(next, entry)
			}
			if delta.Append == nil {
				delta.Append = map[string][]any{}
			}
			delta.Append["transcript"] = next
		}
		return a.applyRunDelta(ctx, h, runID, delta)
	})
}
