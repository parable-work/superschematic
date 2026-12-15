package migrateplan

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/parable-work/superschematic/internal/sqlmigrate"
	"github.com/parable-work/superschematic/ir"
)

// General documents must be compared after lowering, just like the table
// form, and a change of duration alone must never alter the sealed plan.
func TestBehaviorImpactRequest(t *testing.T) {
	ticket := func(ms int) json.RawMessage {
		return json.RawMessage(fmt.Sprintf(`{"kind":"General","name":"tickets","types":{"Ticket":{
			"name":"Ticket","role":"EmbeddedStruct",
			"fields":[{"name":"title","typeRef":{"name":"string"},"required":true}],
			"behaviors":[{"name":"Timers","config":{"deadlines":{"respond":{"start":{"create":true},"afterMs":%d}}}}]
		}}}`, ms))
	}
	for _, dialect := range []sqlmigrate.Dialect{sqlmigrate.Postgres, sqlmigrate.SQLite} {
		t.Run(string(dialect), func(t *testing.T) {
			oldDoc := ticket(86400000)
			_, model, err := Documents(sources(string(oldDoc)), dialect, Env{})
			require.NoError(t, err)
			from, err := model.CanonicalJSON()
			require.NoError(t, err)
			req := &Request{Dialect: dialect, From: from, Documents: []json.RawMessage{ticket(14400000)}}
			original, err := Answer(req, Env{})
			require.NoError(t, err)
			output, err := original.JSON()
			require.NoError(t, err)
			assert.NotContains(t, string(output), "behaviorImpact")

			req.BehaviorImpact = true
			_, err = Answer(req, Env{})
			require.ErrorContains(t, err, "give fromDocuments")
			req.FromDocuments = []json.RawMessage{oldDoc}
			response, err := Answer(req, Env{})
			require.NoError(t, err)
			assert.Equal(t, original.Plan, response.Plan)
			require.Len(t, response.BehaviorImpact.Changes, 1)
			c := response.BehaviorImpact.Changes[0]
			assert.Equal(t, "ticket", c.Table)
			assert.Equal(t, "Timers", c.Use)
			assert.Equal(t, "changed", c.Change)
			require.Len(t, c.Deadlines, 1)
			d := c.Deadlines[0]
			assert.Equal(t, int64(86400000), *d.OldAfterMs)
			assert.Equal(t, int64(14400000), *d.NewAfterMs)
			assert.Equal(t, "preserve", d.Policy)
			assert.Contains(t, d.Review, "resetTimer is forbidden")
			assert.Nil(t, d.Pending)
			assert.Nil(t, d.IfRecomputed)

			req.FromDocuments = []json.RawMessage{bytes.Replace(oldDoc, []byte("title"), []byte("subject"), 1)}
			_, err = Answer(req, Env{})
			require.ErrorContains(t, err, "expected the recorded model")
		})
	}
}

func TestBehaviorImpactUsesAndRenames(t *testing.T) {
	workflow := func(field, state string) ir.BehaviorRef {
		return ir.BehaviorRef{Name: "Workflow", Field: field, Config: json.RawMessage(`{"states":["` + state + `"]}`)}
	}
	schema := func(name string, uses ...ir.BehaviorRef) *ir.Schema {
		return &ir.Schema{Name: "test", Types: map[string]*ir.TypeDef{name: {Name: name, Behaviors: uses}}}
	}
	before := schema("Purchase", workflow("status", "waiting"), workflow("payment", "ready"), ir.BehaviorRef{Name: "Comments", Implements: true})
	after := schema("Order", workflow("status", "ready"), workflow("payment", "ready"), ir.BehaviorRef{Name: "Revisions", Implements: true})
	report, err := CompareBehaviors(before, after, []sqlmigrate.Rename{{From: "purchase", To: "order"}}, nil)
	require.NoError(t, err)
	assert.Equal(t, []BehaviorChange{
		{Table: "order", Use: "Comments", Behavior: "Comments", Change: "removed", Before: json.RawMessage("{}")},
		{Table: "order", Use: "Revisions", Behavior: "Revisions", Change: "added", After: json.RawMessage("{}")},
		{Table: "order", Use: "status", Behavior: "Workflow", Change: "changed", Before: workflow("status", "waiting").Config, After: workflow("status", "ready").Config},
	}, report.Changes)
	same, err := CompareBehaviors(after, after, nil, nil)
	require.NoError(t, err)
	data, err := json.Marshal(same)
	require.NoError(t, err)
	assert.JSONEq(t, `{"service":"test","changes":[]}`, string(data))
}

func withTimers(deadlines string) *ir.Schema {
	config := json.RawMessage(`{"deadlines":{` + deadlines + `}}`)
	return &ir.Schema{Name: "tasks", Types: map[string]*ir.TypeDef{"Task": {Name: "Task", Behaviors: []ir.BehaviorRef{{Name: "Timers", Implements: true, Config: config}}}}}
}

func TestDeadlinePolicyAndCounts(t *testing.T) {
	old := withTimers(`"visit":{"start":{"field":"at"},"afterMs":200},"change":{"start":{"write":true}},"gone":{"start":{"create":true}}`)
	next := withTimers(`"visit":{"start":{"field":"at"},"afterMs":-100},"change":{"start":{"create":true}},"added":{"start":{"create":true}}`)
	snapshot := &TimerSnapshot{Service: "tasks", AsOfMs: new(int64(100)), Pending: []PendingTimer{
		{Table: "task", Row: "1", Deadline: "visit", BaseAt: new(int64(200)), DueAt: new(int64(400))},
		{Table: "task", Row: "2", Deadline: "visit", BaseAt: new(int64(100)), DueAt: new(int64(50))},
		{Table: "task", Row: "3", Deadline: "visit", BaseAt: new(int64(500)), DueAt: new(int64(400))},
		{Table: "task", Row: "4", Deadline: "change", BaseAt: new(int64(20)), DueAt: new(int64(20))},
	}}
	report, err := CompareBehaviors(old, next, nil, snapshot)
	require.NoError(t, err)
	changes := report.Changes[0].Deadlines
	require.Len(t, changes, 4)
	assert.Equal(t, "add", changes[0].Policy)
	assert.Equal(t, "review", changes[1].Policy)
	assert.Nil(t, changes[1].IfRecomputed)
	assert.Equal(t, "remove", changes[2].Policy)
	assert.Equal(t, 0, *changes[2].Pending)
	assert.Equal(t, "preserve", changes[3].Policy)
	assert.Equal(t, 3, *changes[3].Pending)
	assert.Equal(t, &TimerProjection{WouldChange: 2, DueImmediately: 2, NewlyDue: 1}, changes[3].IfRecomputed)
}

func TestTimerSnapshotRefusals(t *testing.T) {
	old := withTimers(`"visit":{"start":{"create":true}}`)
	next := withTimers(`"visit":{"start":{"create":true},"afterMs":10}`)
	pending := PendingTimer{Table: "task", Row: "1", Deadline: "visit", BaseAt: new(int64(0)), DueAt: new(int64(20))}
	for _, tc := range []struct {
		setup func(*TimerSnapshot)
		want  string
	}{
		{func(s *TimerSnapshot) { s.Service = "other" }, "service"},
		{func(s *TimerSnapshot) { s.Pending = nil }, "give asOfMs and pending"},
		{func(s *TimerSnapshot) { s.Pending[0].DueAt = nil }, "pending[0] needs"},
		{func(s *TimerSnapshot) { s.Pending = append(s.Pending, pending) }, "duplicate deadline"},
		{func(s *TimerSnapshot) { s.Pending[0].Deadline = "missing" }, "unknown previous deadline"},
		{func(s *TimerSnapshot) { s.Pending[0].BaseAt = new(int64(math.MaxInt64)) }, "overflows"},
	} {
		snapshot := &TimerSnapshot{Service: "tasks", AsOfMs: new(int64(100)), Pending: []PendingTimer{pending}}
		tc.setup(snapshot)
		_, err := CompareBehaviors(old, next, nil, snapshot)
		require.ErrorContains(t, err, tc.want)
	}
}
