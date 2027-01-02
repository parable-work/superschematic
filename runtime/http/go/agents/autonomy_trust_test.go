package agents

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	_ "modernc.org/sqlite"

	"github.com/parable-work/superschematic/runtime/http/go/mcp"
	"github.com/parable-work/superschematic/runtime/http/go/providers"
	"github.com/parable-work/superschematic/runtime/schema/go/access"
	"github.com/parable-work/superschematic/runtime/schema/go/crosstable"
	"github.com/parable-work/superschematic/runtime/schema/go/notifications"
	"github.com/parable-work/superschematic/runtime/schema/go/orchestration"
	"github.com/parable-work/superschematic/runtime/schema/go/rowrefs"
)

type sqliteAgentTestHost struct {
	db      *sql.DB
	ndefs   *notifications.Definitions
	odefs   *orchestration.Definitions
	mu      sync.Mutex
	seq     int
	records map[string]map[string]map[string]any
	grants  map[string]access.Grant
	tokens  map[string]string
	roles   map[string]orchestration.Role
}

func newSQLiteAgentTestHost(t *testing.T) *sqliteAgentTestHost {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	ddl := `
CREATE TABLE agent (
	id TEXT PRIMARY KEY, name TEXT NOT NULL, purpose TEXT, instructions TEXT, task TEXT,
	role TEXT NOT NULL, tools TEXT, credentials TEXT, model TEXT, model_slot TEXT,
	sandbox_slot TEXT, image TEXT, command TEXT, limits TEXT, inbound INTEGER NOT NULL DEFAULT 0,
	_version INTEGER NOT NULL DEFAULT 1
);
CREATE TABLE agent_run (
	id TEXT PRIMARY KEY, agent TEXT NOT NULL, agent_name TEXT NOT NULL, definition_version INTEGER NOT NULL DEFAULT 1,
	trigger TEXT NOT NULL, trigger_table TEXT, trigger_key TEXT, event TEXT, input TEXT,
	requested_by TEXT, requested_by_kind TEXT, acting_for_kind TEXT, acting_for TEXT, acting_for_table TEXT,
	trust TEXT, targets TEXT, grants TEXT, instance TEXT, sandbox_slot TEXT, model_slot TEXT,
	status TEXT NOT NULL DEFAULT 'queued', outcome TEXT, detail TEXT, attempts INTEGER NOT NULL DEFAULT 0,
	turns INTEGER NOT NULL DEFAULT 0, reads INTEGER NOT NULL DEFAULT 0, writes INTEGER NOT NULL DEFAULT 0,
	messages_sent INTEGER NOT NULL DEFAULT 0, approvals INTEGER NOT NULL DEFAULT 0, untrusted INTEGER NOT NULL DEFAULT 0,
	input_tokens INTEGER NOT NULL DEFAULT 0, output_tokens INTEGER NOT NULL DEFAULT 0, cost INTEGER NOT NULL DEFAULT 0,
	credential_uses TEXT, untrusted_calls TEXT, transcript TEXT, transcript_object TEXT, transcript_pruned_at TEXT,
	created_at TEXT NOT NULL DEFAULT '2026-11-30T12:00:00.000Z', started_at TEXT, ended_at TEXT
);
CREATE TABLE agent_policy (
	id TEXT PRIMARY KEY, agent TEXT, operation TEXT, operation_class TEXT, mode TEXT NOT NULL, permission TEXT
);
CREATE TABLE agent_approval (
	id TEXT PRIMARY KEY DEFAULT (lower(hex(randomblob(16)))), summary TEXT NOT NULL, agent TEXT NOT NULL, run TEXT, operation TEXT NOT NULL,
	operation_class TEXT NOT NULL, params TEXT NOT NULL, params_hash TEXT NOT NULL, permission TEXT NOT NULL,
	state TEXT NOT NULL DEFAULT 'pending', requested_at TEXT NOT NULL DEFAULT '2026-11-30T12:00:00.000Z',
	decided_by TEXT, decided_at TEXT, decided_via TEXT, used_at TEXT, expires_at TEXT
);
CREATE TABLE agent_control (
	id TEXT PRIMARY KEY, agent TEXT, paused INTEGER NOT NULL DEFAULT 0, paused_reason TEXT,
	paused_at TEXT, paused_by TEXT, budget_limit INTEGER, warn_at INTEGER
);
CREATE TABLE channel_trust (
	id TEXT PRIMARY KEY, channel_kind TEXT NOT NULL, level TEXT NOT NULL, permissions TEXT
);
`
	if _, err := db.Exec(ddl); err != nil {
		t.Fatal(err)
	}
	col := func(name string, sqliteType ...string) notifications.Column {
		st := ""
		if len(sqliteType) > 0 {
			st = sqliteType[0]
		}
		return notifications.Column{Name: name, SQLite: st}
	}
	ndefs := &notifications.Definitions{
		Parts: map[string]notifications.Part{
			"channelTrust": {
				Type:  "ChannelTrust",
				Table: "channel_trust",
				Columns: map[string]notifications.Column{
					"id":          col("id"),
					"channelKind": col("channel_kind"),
					"level":       col("level"),
					"permissions": col("permissions", notifications.SQLiteJSON),
				},
			},
		},
		Tables: map[string]notifications.Table{
			"CustomInbound": {Key: "id"},
			"Task":          {Key: "id"},
			"Invoice":       {Key: "id"},
			"Customer":      {Key: "id"},
		},
	}
	odefs := &orchestration.Definitions{
		Requests: "AgentRunRequest",
		Parts: map[string]notifications.Part{
			"definitions": {
				Type:  "Agent",
				Table: "agent",
				Columns: map[string]notifications.Column{
					"id": col("id"), "name": col("name"), "purpose": col("purpose"),
					"instructions": col("instructions"), "task": col("task"), "role": col("role"),
					"tools": col("tools", notifications.SQLiteJSON), "credentials": col("credentials", notifications.SQLiteJSON),
					"model": col("model"), "modelSlot": col("model_slot"), "sandboxSlot": col("sandbox_slot"),
					"image": col("image"), "command": col("command", notifications.SQLiteJSON),
					"limits": col("limits", notifications.SQLiteJSON), "inbound": col("inbound", notifications.SQLiteBool),
					"_version": col("_version"),
				},
			},
			"runs": {
				Type:  "AgentRun",
				Table: "agent_run",
				Columns: map[string]notifications.Column{
					"id": col("id"), "agent": col("agent"), "agentName": col("agent_name"),
					"definitionVersion": col("definition_version"), "trigger": col("trigger"),
					"triggerTable": col("trigger_table"), "triggerKey": col("trigger_key"),
					"event": col("event", notifications.SQLiteJSON), "input": col("input", notifications.SQLiteJSON),
					"requestedBy": col("requested_by"), "requestedByKind": col("requested_by_kind"),
					"actingForKind": col("acting_for_kind"), "actingFor": col("acting_for"),
					"actingForTable": col("acting_for_table"), "trust": col("trust"),
					"targets": col("targets", notifications.SQLiteJSON), "grants": col("grants", notifications.SQLiteJSON),
					"instance": col("instance"), "sandboxSlot": col("sandbox_slot"), "modelSlot": col("model_slot"),
					"status": col("status"), "outcome": col("outcome"), "detail": col("detail"),
					"attempts": col("attempts"), "turns": col("turns"), "reads": col("reads"),
					"writes": col("writes"), "messagesSent": col("messages_sent"), "approvals": col("approvals"),
					"untrusted": col("untrusted"), "inputTokens": col("input_tokens"), "outputTokens": col("output_tokens"),
					"cost": col("cost"), "credentialUses": col("credential_uses", notifications.SQLiteJSON),
					"untrustedCalls": col("untrusted_calls", notifications.SQLiteJSON),
					"transcript":     col("transcript", notifications.SQLiteJSON), "transcriptObject": col("transcript_object"),
					"transcriptPrunedAt": col("transcript_pruned_at", notifications.SQLiteTime),
					"createdAt":          col("created_at", notifications.SQLiteTime),
					"startedAt":          col("started_at", notifications.SQLiteTime),
					"endedAt":            col("ended_at", notifications.SQLiteTime),
				},
			},
			"policies": {
				Type:  "AgentPolicy",
				Table: "agent_policy",
				Columns: map[string]notifications.Column{
					"id": col("id"), "agent": col("agent"), "operation": col("operation"),
					"operationClass": col("operation_class"), "mode": col("mode"), "permission": col("permission"),
				},
			},
			"approvals": {
				Type:  "AgentApproval",
				Table: "agent_approval",
				Columns: map[string]notifications.Column{
					"id": col("id"), "summary": col("summary"), "agent": col("agent"), "run": col("run"),
					"operation": col("operation"), "operationClass": col("operation_class"),
					"params": col("params", notifications.SQLiteJSON), "paramsHash": col("params_hash"),
					"permission": col("permission"), "state": col("state"),
					"requestedAt": col("requested_at", notifications.SQLiteTime),
					"decidedBy":   col("decided_by"), "decidedAt": col("decided_at", notifications.SQLiteTime),
					"decidedVia": col("decided_via"), "usedAt": col("used_at", notifications.SQLiteTime),
					"expiresAt": col("expires_at", notifications.SQLiteTime),
				},
			},
			"controls": {
				Type:  "AgentControl",
				Table: "agent_control",
				Columns: map[string]notifications.Column{
					"id": col("id"), "agent": col("agent"), "paused": col("paused", notifications.SQLiteBool),
					"pausedReason": col("paused_reason"), "pausedAt": col("paused_at", notifications.SQLiteTime),
					"pausedBy": col("paused_by"), "budgetLimit": col("budget_limit"), "warnAt": col("warn_at"),
				},
			},
		},
		Tables: map[string]orchestration.TableDef{
			"Agent":         {Part: "definitions"},
			"AgentRun":      {Part: "runs"},
			"AgentPolicy":   {Part: "policies"},
			"AgentApproval": {Part: "approvals"},
			"AgentControl":  {Part: "controls"},
			"CustomInbound": {},
			"Task":          {},
			"Invoice":       {},
			"Customer":      {},
		},
	}
	return &sqliteAgentTestHost{
		db:      db,
		ndefs:   ndefs,
		odefs:   odefs,
		records: map[string]map[string]map[string]any{},
		grants:  map[string]access.Grant{},
		tokens:  map[string]string{},
		roles:   map[string]orchestration.Role{},
	}
}

func (h *sqliteAgentTestHost) Dialect() string { return notifications.DialectSQLite }

func (h *sqliteAgentTestHost) Query(ctx context.Context, query string, args ...any) ([]notifications.Row, error) {
	rows, err := h.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, err
	}
	return agentRows(rows)
}

func agentRows(rows *sql.Rows) ([]notifications.Row, error) {
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	var out []notifications.Row
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		row := notifications.Row{}
		for i, c := range cols {
			row[c] = vals[i]
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

func (h *sqliteAgentTestHost) Exec(ctx context.Context, query string, args ...any) (int64, error) {
	res, err := h.db.ExecContext(ctx, query, args...)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func (h *sqliteAgentTestHost) Transaction(_ context.Context, fn func(notifications.Host) error) error {
	return fn(h)
}
func (h *sqliteAgentTestHost) In(_ any) (notifications.Host, error) { return h, nil }
func (h *sqliteAgentTestHost) Tx() any                              { return nil }
func (h *sqliteAgentTestHost) As(ctx context.Context, _ access.Principal) context.Context {
	return ctx
}
func (h *sqliteAgentTestHost) System(ctx context.Context) context.Context { return ctx }
func (h *sqliteAgentTestHost) Acting(ctx context.Context, _ access.Principal, _ []string) context.Context {
	return ctx
}
func (h *sqliteAgentTestHost) Definitions() *notifications.Definitions { return h.ndefs }
func (h *sqliteAgentTestHost) Orchestration() *orchestration.Definitions {
	return h.odefs
}
func (h *sqliteAgentTestHost) Enqueue(_ context.Context, _ notifications.Work, _ time.Duration) error {
	return nil
}
func (h *sqliteAgentTestHost) Dispatch() notifications.Queue { return nil }
func (h *sqliteAgentTestHost) Record(_ context.Context, typeName, key string) (map[string]any, bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	byKey := h.records[typeName]
	if byKey == nil {
		return nil, false, nil
	}
	row, ok := byKey[key]
	return row, ok, nil
}
func (h *sqliteAgentTestHost) Find(_ context.Context, _ string, _ json.RawMessage, _ int) ([]map[string]any, error) {
	return nil, nil
}
func (h *sqliteAgentTestHost) Update(ctx context.Context, typeName string, key string, update json.RawMessage) error {
	var fields map[string]any
	if err := json.Unmarshal(update, &fields); err != nil {
		return err
	}
	for _, part := range h.odefs.Parts {
		if part.Type == typeName {
			tbl := orchestration.Table{Part: part}
			_, err := orchestration.Update(ctx, h, tbl.Where().Eq("id", key), fields)
			return err
		}
	}
	return nil
}
func (h *sqliteAgentTestHost) Permissions(_ context.Context, _ string) ([]string, error) {
	return nil, nil
}
func (h *sqliteAgentTestHost) RoleHolders(_ context.Context, _ string) ([]string, error) {
	return nil, nil
}
func (h *sqliteAgentTestHost) Seated(_ context.Context, _, _, _ string) ([]string, bool, error) {
	return nil, false, nil
}
func (h *sqliteAgentTestHost) ActiveGrants(_ context.Context, holder string, _ time.Time) ([]access.GrantReach, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []access.GrantReach
	for _, g := range h.grants {
		if g.Holder == holder && g.RevokedAt == nil {
			out = append(out, access.GrantReach{ID: g.ID, TargetType: g.TargetType, TargetID: g.TargetID, Reaches: map[string][]string{}})
		}
	}
	return out, nil
}
func (h *sqliteAgentTestHost) Create(ctx context.Context, typeName string, input json.RawMessage) (map[string]any, error) {
	var fields map[string]any
	if err := json.Unmarshal(input, &fields); err != nil {
		return nil, err
	}
	h.mu.Lock()
	h.seq++
	id := fmt.Sprintf("rec-%d", h.seq)
	h.mu.Unlock()
	if existing, ok := fields["id"].(string); ok && existing != "" {
		id = existing
	} else {
		fields["id"] = id
	}
	for _, part := range h.odefs.Parts {
		if part.Type != typeName {
			continue
		}
		if typeName == "AgentRun" {
			if _, ok := fields["status"]; !ok {
				fields["status"] = "queued"
			}
		}
		if typeName == "AgentApproval" {
			if _, ok := fields["state"]; !ok {
				fields["state"] = "pending"
			}
		}
		if _, err := orchestration.Insert(ctx, h, orchestration.Table{Part: part}, fields); err != nil {
			return nil, err
		}
		return fields, nil
	}
	return fields, nil
}
func (h *sqliteAgentTestHost) Operation(_ context.Context, _, _, _, _ string, _ json.RawMessage) (json.RawMessage, error) {
	return json.RawMessage(`{}`), nil
}
func (h *sqliteAgentTestHost) Behaving(ctx context.Context, _ string, _ []string) context.Context {
	return ctx
}
func (h *sqliteAgentTestHost) Presenting(ctx context.Context, _ map[string]any) context.Context {
	return ctx
}
func (h *sqliteAgentTestHost) ErrorStatus(_ error) int { return 0 }
func (h *sqliteAgentTestHost) IssueGrant(_ context.Context, input access.IssueGrantInput) (access.Grant, string, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.seq++
	id := fmt.Sprintf("g-%d", h.seq)
	token := fmt.Sprintf("%stoken_%d", access.GrantTokenPrefix, h.seq)
	grant := access.Grant{
		ID:         id,
		Holder:     input.Holder,
		HolderKind: input.HolderKind,
		Role:       input.Role,
		TargetType: input.TargetType,
		TargetID:   input.TargetID,
		StartsAt:   input.StartsAt,
		EndsAt:     input.EndsAt,
	}
	h.grants[id] = grant
	h.tokens[token] = id
	return grant, token, nil
}
func (h *sqliteAgentTestHost) RevokeGrant(_ context.Context, id string, at time.Time) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if g, ok := h.grants[id]; ok {
		g.RevokedAt = &at
		h.grants[id] = g
	}
	return nil
}
func (h *sqliteAgentTestHost) Grants(_ context.Context, holder string, active bool, _ time.Time) ([]access.Grant, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	var out []access.Grant
	for _, g := range h.grants {
		if g.Holder != holder {
			continue
		}
		if active && g.RevokedAt != nil {
			continue
		}
		out = append(out, g)
	}
	return out, nil
}
func (h *sqliteAgentTestHost) GrantEnded(_ context.Context, grant access.Grant, _ time.Time) (string, error) {
	if grant.RevokedAt != nil {
		return "revoked", nil
	}
	return "", nil
}
func (h *sqliteAgentTestHost) Role(_ context.Context, name string) (orchestration.Role, bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	r, ok := h.roles[name]
	return r, ok, nil
}
func (h *sqliteAgentTestHost) AuthenticateGrant(_ context.Context, token string, _ time.Time) (access.GrantAuthentication, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	id, ok := h.tokens[token]
	if !ok {
		return access.GrantAuthentication{}, fmt.Errorf("%w: unknown token", access.ErrGrantRefused)
	}
	g := h.grants[id]
	if g.RevokedAt != nil {
		return access.GrantAuthentication{}, fmt.Errorf("%w: revoked", access.ErrGrantRefused)
	}
	role := h.roles[g.Role]
	return access.GrantAuthentication{
		Principal: access.Principal{
			Subject: g.Holder,
			Kind:    access.Kind(g.HolderKind),
			Grants:  []access.GrantReach{{ID: g.ID, TargetType: g.TargetType, TargetID: g.TargetID, Reaches: map[string][]string{}}},
		},
		Role:        g.Role,
		Permissions: role.Permissions,
	}, nil
}
func (h *sqliteAgentTestHost) References() *rowrefs.References { return nil }
func (h *sqliteAgentTestHost) Attachments() *rowrefs.Attachments {
	return nil
}
func (h *sqliteAgentTestHost) CrossTables() crosstable.Host { return nil }
func (h *sqliteAgentTestHost) EnqueueOn(_ context.Context, _ string, _ json.RawMessage, _ time.Duration) error {
	return nil
}

type stubAgentQueue struct{}

func (stubAgentQueue) Name() string         { return "AgentRunRequest" }
func (stubAgentQueue) Lease() time.Duration { return time.Minute }
func (stubAgentQueue) Claim(context.Context, int, time.Duration) ([]orchestration.Claim, error) {
	return nil, nil
}
func (stubAgentQueue) Complete(context.Context, string, string) error              { return nil }
func (stubAgentQueue) Fail(context.Context, string, string, string) (bool, error)  { return false, nil }
func (stubAgentQueue) Extend(context.Context, string, string, time.Duration) error { return nil }
func (stubAgentQueue) Release(context.Context, string, string) error               { return nil }
func (stubAgentQueue) Prune(context.Context, int) (int, error)                     { return 0, nil }
func (stubAgentQueue) Slot(context.Context, int) (func(), bool, error)             { return func() {}, true, nil }
func (stubAgentQueue) NextDue(context.Context) (time.Duration, bool, error)        { return 0, false, nil }

func (h *sqliteAgentTestHost) QueueOf(name string) orchestration.Queue {
	if name == orchestration.Requests {
		return stubAgentQueue{}
	}
	return nil
}

type stubSandboxProvider struct {
	mu    sync.Mutex
	token string
}

func (s *stubSandboxProvider) Start(_ context.Context, spec providers.SandboxSpec) (providers.SandboxInstance, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if secret, ok := spec.Secrets["AGENT_RUN_TOKEN"]; ok {
		s.token = secret.Reveal()
	}
	return providers.SandboxInstance{ID: "sb-1", StartedAt: time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)}, nil
}
func (s *stubSandboxProvider) Status(_ context.Context, _ string) (providers.SandboxStatus, error) {
	return providers.SandboxStatus{State: providers.SandboxRunning}, nil
}
func (s *stubSandboxProvider) Cancel(_ context.Context, _ string) error { return nil }
func (s *stubSandboxProvider) Cost(_ context.Context, _ string) (providers.SandboxCost, error) {
	return providers.SandboxCost{}, nil
}

func newTestProviders(t *testing.T, sb *stubSandboxProvider) *providers.Providers {
	t.Helper()
	p, err := providers.From(providers.Options{
		Slots:  map[string]providers.Interface{"SANDBOX": providers.Interface("sandbox")},
		Config: map[string]providers.ConfigValue{"SANDBOX": providers.Text("stub-sandbox")},
		Definitions: []providers.Definition{{
			Name:       "stub-sandbox",
			Implements: providers.Interface("sandbox"),
			Create: func(_ context.Context, _ providers.Settings, _ providers.Context) (any, error) {
				return sb, nil
			},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestInboundTableKeyMessageAndChannelTrustNarrowing(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	host := newSQLiteAgentTestHost(t)
	host.roles["worker"] = orchestration.Role{Name: "worker", Permissions: []string{"tasks.read", "tasks.write"}}
	host.roles["customer"] = orchestration.Role{Name: "customer", Permissions: []string{"tasks.read", "tasks.write"}}
	host.records["CustomInbound"] = map[string]map[string]any{
		"cmsg-1": {"id": "cmsg-1", "body": "Please update task 1", "trust": "verified", "via": "email"},
	}
	host.grants["party-grant-1"] = access.Grant{
		ID: "party-grant-1", Holder: "party-1", HolderKind: string(access.KindParty),
		Role: "customer", TargetType: "Task", TargetID: "task-1", StartsAt: now.Add(-time.Hour),
	}
	_, err := host.db.Exec(`INSERT INTO agent (id, name, role, inbound, _version) VALUES ('agent-1', 'responder', 'worker', 1, 1)`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = host.db.Exec(`INSERT INTO agent_control (id, agent, paused) VALUES ('ctrl-all', NULL, 0), ('ctrl-1', 'agent-1', 0)`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = host.db.Exec(`INSERT INTO channel_trust (id, channel_kind, level, permissions) VALUES ('ct-email', 'email', 'low', '[]')`)
	if err != nil {
		t.Fatal(err)
	}

	sb := &stubSandboxProvider{}
	a, err := New(host, Options{
		Endpoint:  "http://localhost/api/agents",
		Providers: newTestProviders(t, sb),
		Now:       func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}

	// Verify both map[string]any and rowrefs.RowRef inbound message requests.
	for i, msg := range []any{
		map[string]any{"table": "CustomInbound", "key": "cmsg-1"},
		rowrefs.RowRef{Table: "CustomInbound", Key: "cmsg-1"},
	} {
		sb.token = ""
		if err := a.Handle(ctx, Request{
			Step:    "start",
			Trigger: TriggerInbound,
			Party:   &rowrefs.RowRef{Table: "Customer", Key: "party-1"},
			Grant:   "party-grant-1",
			Message: msg,
		}); err != nil {
			t.Fatalf("case %d: Handle: %v", i, err)
		}
		if sb.token == "" {
			t.Fatalf("case %d: expected run token", i)
		}
	}

	// Inspect latest run row: body, channel, trust, and {table, key} scope.
	run, err := orchestration.FindOne(ctx, host, a.runs.Where().Eq("trigger", TriggerInbound), a.runs.C("id")+" DESC")
	if err != nil || run == nil {
		t.Fatalf("find run: row=%v err=%v", run, err)
	}
	if run.Str("trust") != Verified {
		t.Fatalf("run.trust = %q, want verified", run.Str("trust"))
	}
	input, _ := run["input"].(map[string]any)
	if input["inboundText"] != "Please update task 1" || input["channel"] != "email" {
		t.Fatalf("unexpected run.input: %#v", input)
	}
	targets := targetsOf(run)
	wantTargets := []rowrefs.RowRef{
		{Table: "Task", Key: "task-1"},
		{Table: "Customer", Key: "party-1"},
		{Table: "CustomInbound", Key: "cmsg-1"},
	}
	if len(targets) != len(wantTargets) {
		t.Fatalf("targets = %+v, want %+v", targets, wantTargets)
	}
	for i := range wantTargets {
		if targets[i] != wantTargets[i] {
			t.Fatalf("targets[%d] = %+v, want %+v", i, targets[i], wantTargets[i])
		}
	}

	// ChannelTrust(email) = low -> PrincipalOf narrows verified -> entered and Gate asks 428 on internalWrite.
	lowP, err := a.PrincipalOf(ctx, sb.token)
	if err != nil || lowP == nil {
		t.Fatalf("PrincipalOf(low): p=%+v err=%v", lowP, err)
	}
	if lowP.Trust != Entered {
		t.Fatalf("lowP.Trust = %q, want entered", lowP.Trust)
	}
	gatedLow, err := a.Gate(ctx, *lowP, "tasks.update", map[string]any{"id": "task-1"}, GateOptions{Class: InternalWrite})
	if err != nil || gatedLow.Run || gatedLow.Status != 428 {
		t.Fatalf("Gate(low) = %+v, err=%v; want 428", gatedLow, err)
	}

	// ChannelTrust(email) = standard -> PrincipalOf preserves verified and Gate allows internalWrite.
	if _, err := host.db.Exec(`UPDATE channel_trust SET level = 'standard' WHERE channel_kind = 'email'`); err != nil {
		t.Fatal(err)
	}
	if _, err := host.db.Exec(`UPDATE agent_run SET status = 'running' WHERE id = ?`, run.Str("id")); err != nil {
		t.Fatal(err)
	}
	stdP, err := a.PrincipalOf(ctx, sb.token)
	if err != nil || stdP == nil {
		t.Fatalf("PrincipalOf(standard): p=%+v err=%v", stdP, err)
	}
	if stdP.Trust != Verified {
		t.Fatalf("stdP.Trust = %q, want verified", stdP.Trust)
	}
	gatedStd, err := a.Gate(ctx, *stdP, "tasks.update", map[string]any{"id": "task-1"}, GateOptions{Class: InternalWrite})
	if err != nil || !gatedStd.Run {
		t.Fatalf("Gate(standard) = %+v, err=%v; want Run=true", gatedStd, err)
	}

	// Missing ChannelTrust row -> degrades verified -> entered and asks 428.
	if _, err := host.db.Exec(`DELETE FROM channel_trust`); err != nil {
		t.Fatal(err)
	}
	missingP, err := a.PrincipalOf(ctx, sb.token)
	if err != nil || missingP == nil {
		t.Fatalf("PrincipalOf(missing): p=%+v err=%v", missingP, err)
	}
	if missingP.Trust != Entered {
		t.Fatalf("missingP.Trust = %q, want entered", missingP.Trust)
	}
	gatedMissing, err := a.Gate(ctx, *missingP, "tasks.update", map[string]any{"id": "task-1"}, GateOptions{Class: InternalWrite})
	if err != nil || gatedMissing.Run || gatedMissing.Status != 428 {
		t.Fatalf("Gate(missing) = %+v, err=%v; want 428", gatedMissing, err)
	}
}

func TestDirectRouteAutonomyGatingAndNoDoubleGateOverMCP(t *testing.T) {
	ctx := context.Background()
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)
	host := newSQLiteAgentTestHost(t)
	host.roles["worker"] = orchestration.Role{Name: "worker", Permissions: []string{"invoices.pay", "invoices.read"}}
	_, err := host.db.Exec(`INSERT INTO agent (id, name, role, _version) VALUES ('agent-1', 'payer', 'worker', 1)`)
	if err != nil {
		t.Fatal(err)
	}
	_, err = host.db.Exec(`INSERT INTO agent_control (id, agent, paused) VALUES ('ctrl-all', NULL, 0), ('ctrl-1', 'agent-1', 0)`)
	if err != nil {
		t.Fatal(err)
	}
	sb := &stubSandboxProvider{}
	a, err := New(host, Options{
		Endpoint:  "http://localhost/api/agents",
		Providers: newTestProviders(t, sb),
		Now:       func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Handle(ctx, Request{
		Step:         "start",
		Trigger:      TriggerPrincipal,
		Agent:        "payer",
		SubjectTable: "Invoice",
		SubjectKey:   "inv-1",
	}); err != nil {
		t.Fatal(err)
	}
	token := sb.token
	if token == "" {
		t.Fatal("expected run token")
	}

	opOf := func(r *http.Request) (string, GateOptions) {
		pattern := ""
		if rctx := chi.RouteContext(r.Context()); rctx != nil {
			pattern = rctx.RoutePattern()
		}
		if r.Method == http.MethodPost && (pattern == "/api/invoices/{id}/pay" || strings.HasSuffix(r.URL.Path, "/pay")) {
			return "invoices.pay", GateOptions{Class: MoneyMovement}
		}
		return r.Method + " " + r.URL.Path, GateOptions{Class: Read}
	}

	paidCalls := 0
	auth := a.Authenticator(host, nil, AuthenticatorOptions{OperationOf: opOf, Now: func() time.Time { return now }})

	apiRouter := chi.NewRouter()
	apiRouter.With(auth).Post("/api/invoices/{id}/pay", func(w http.ResponseWriter, r *http.Request) {
		paidCalls++
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		writeJSON(w, 200, map[string]any{"data": map[string]any{"id": chi.URLParam(r, "id"), "amount": body["amount"]}})
	})

	mcpHandler, err := mcp.Mount{
		API:          "billing",
		Version:      "1.0.0",
		RequiresAuth: true,
		Routes:       apiRouter,
		Tools: []mcp.RouteTool{{
			Tool: mcp.Tool{
				Name:        "pay_invoice",
				Description: "Pays an invoice.",
				InputSchema: json.RawMessage(`{"type":"object","properties":{"id":{"type":"string"},"amount":{"type":"number"}}}`),
			},
			Operation: "invoices.pay",
			Method:    http.MethodPost,
			Path:      "/api/invoices/{id}/pay",
			Autonomy:  &mcp.ToolAutonomy{Class: string(MoneyMovement)},
			Arguments: []mcp.ToolArgument{
				{Key: "id", In: "path", Name: "id"},
				{Key: "amount", In: "body", Name: "amount"},
			},
		}},
	}.Handler(mcp.EndpointOptions{
		CallGate: a.MCPCallGate(),
	})
	if err != nil {
		t.Fatal(err)
	}
	root := chi.NewRouter()
	root.Mount("/api/mcp", auth(mcpHandler))
	root.Mount("/", apiRouter)

	callDirect := func(id string, amount int) (int, map[string]any) {
		t.Helper()
		payload := fmt.Sprintf(`{"amount":%d}`, amount)
		req := httptest.NewRequest(http.MethodPost, "/api/invoices/"+id+"/pay", strings.NewReader(payload))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		rr := httptest.NewRecorder()
		root.ServeHTTP(rr, req)
		var out map[string]any
		_ = json.Unmarshal(rr.Body.Bytes(), &out)
		return rr.Code, out
	}

	approveByID := func(id string) {
		t.Helper()
		if _, err := host.db.Exec(`UPDATE agent_approval SET state = 'approved' WHERE id = ?`, id); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Direct route call asks 428 approval_required.
	status, body := callDirect("inv-1", 50)
	if status != 428 || body["code"] != "approval_required" {
		t.Fatalf("first direct call = %d %v, want 428 approval_required", status, body)
	}
	approvalID, _ := body["approval"].(string)
	if approvalID == "" || paidCalls != 0 {
		t.Fatalf("expected approval id and 0 calls, got approval=%q calls=%d", approvalID, paidCalls)
	}

	// 2. Once approved, same route + exact params returns 200.
	approveByID(approvalID)
	status, body = callDirect("inv-1", 50)
	if status != 200 || paidCalls != 1 {
		t.Fatalf("approved direct call = %d %v (paidCalls=%d), want 200 and 1 call", status, body, paidCalls)
	}

	// 3. Changed body param asks 428 again.
	status, body = callDirect("inv-1", 75)
	if status != 428 || body["code"] != "approval_required" {
		t.Fatalf("changed body call = %d %v, want 428 approval_required", status, body)
	}
	// Approve amount=75 for inv-1, then change path param to inv-2 -> must ask 428 again!
	approveByID(body["approval"].(string))
	status, body = callDirect("inv-2", 75)
	if status != 428 || body["code"] != "approval_required" {
		t.Fatalf("changed path param call = %d %v, want 428 approval_required", status, body)
	}

	// 4. Over /api/mcp: MCPCallGate gates once (428); after approving that single approval,
	// /api/mcp runs the inner route without Authenticator double-gating it.
	callMCP := func(id string, amount int) (int, map[string]any) {
		t.Helper()
		reqBody, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params":  map[string]any{"name": "pay_invoice", "arguments": map[string]any{"id": id, "amount": amount}},
		})
		req := httptest.NewRequest(http.MethodPost, mcp.Path, bytes.NewReader(reqBody))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		rr := httptest.NewRecorder()
		root.ServeHTTP(rr, req)
		var out map[string]any
		raw := rr.Body.String()
		if strings.Contains(rr.Header().Get("Content-Type"), "text/event-stream") {
			for _, line := range strings.Split(raw, "\n") {
				if data, ok := strings.CutPrefix(strings.TrimSpace(line), "data:"); ok {
					raw = strings.TrimSpace(data)
					break
				}
			}
		}
		_ = json.Unmarshal([]byte(raw), &out)
		return rr.Code, out
	}

	mcpStatus, mcpBody := callMCP("inv-9", 99)
	if mcpStatus != 200 {
		t.Fatalf("first MCP call HTTP = %d %v", mcpStatus, mcpBody)
	}
	res, _ := mcpBody["result"].(map[string]any)
	structured, _ := res["structuredContent"].(map[string]any)
	if res["isError"] != true || structured["code"] != "approval_required" {
		t.Fatalf("first MCP call result = %v, want isError=true approval_required", res)
	}
	mcpApprovalID, _ := structured["approval"].(string)
	approveByID(mcpApprovalID)

	beforeMCP := paidCalls
	mcpStatus, mcpBody = callMCP("inv-9", 99)
	if mcpStatus != 200 {
		t.Fatalf("approved MCP call HTTP = %d %v", mcpStatus, mcpBody)
	}
	res, _ = mcpBody["result"].(map[string]any)
	if res["isError"] == true || paidCalls != beforeMCP+1 {
		t.Fatalf("approved MCP call was double-gated or failed: res=%v paidCalls=%d (before=%d)", res, paidCalls, beforeMCP)
	}
}
