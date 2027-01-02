package mcp

import (
	"context"
	"strings"
	"testing"
	"time"
)

// An existing occurrence with the same ID models a retried publish. Fresh
// local IDs should go straight to the indexed INSERT without a read.
type traceLogRunner struct {
	queries []string
}

func (*traceLogRunner) dialectOf() Dialect                                  { return SQLite }
func (*traceLogRunner) exec(context.Context, string, ...any) (int64, error) { return 0, nil }
func (r *traceLogRunner) rows(_ context.Context, query string, _ ...any) ([]map[string]any, error) {
	r.queries = append(r.queries, query)
	return []map[string]any{{"v": int64(4)}}, nil
}

func TestEventLogChecksOnlyReusableIDs(t *testing.T) {
	log := eventLog{table: EventTables{Log: "events", LogTenant: "tenant_id"}.logTable()}
	for _, generated := range []bool{true, false} {
		var r traceLogRunner
		n, added, err := log.append(t.Context(), &r, time.Now(), logEntry{
			name: "published", tenant: "one", eventID: newRowID(), generated: generated,
		})
		if err != nil || n != 4 || added != generated || len(r.queries) != 1 {
			t.Fatalf("generated %v, seq %d, added %v, err %v, queries %q", generated, n, added, err, r.queries)
		}
		q := r.queries[0]
		if !strings.Contains(q, "tenant_id") {
			t.Errorf("missing tenant condition in %s", q)
		}
		if generated {
			if !strings.HasPrefix(q, "INSERT") || !strings.Contains(q, " DESC LIMIT 1") {
				t.Errorf("expected a single insert using the log head, got %s", q)
			}
		} else if !strings.HasPrefix(q, "SELECT") || !strings.Contains(q, "event_id") {
			t.Errorf("expected a retry lookup, got %s", q)
		}
	}
}
