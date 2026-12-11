package notify

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"
	_ "modernc.org/sqlite"

	"github.com/parable-work/superschematic/runtime/http/go/identity"
	"github.com/parable-work/superschematic/runtime/http/go/providers"
	"github.com/parable-work/superschematic/runtime/http/go/session"
	"github.com/parable-work/superschematic/runtime/schema/go/access"
	"github.com/parable-work/superschematic/runtime/schema/go/notifications"
)

// sqliteWakeHost backs notifications.Host with a real in-memory SQLite database
// for end-to-end Go blind push wake tests (#932).
type sqliteWakeHost struct {
	db             *sql.DB
	defs           *notifications.Definitions
	enqueued       []enqueuedGoWork
	records        map[string]map[string]map[string]any
	canRead        func(ctx context.Context, typeName, key string) bool
	encryptedToken map[string]string
	seq            int
}

type enqueuedGoWork struct {
	work  notifications.Work
	delay time.Duration
}

type ctxPrincipalKey struct{}

func newSQLiteWakeHost(t *testing.T) *sqliteWakeHost {
	t.Helper()
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = db.Close() })

	ddl := []string{
		`CREATE TABLE notice (
			id TEXT PRIMARY KEY,
			recipient TEXT NOT NULL,
			recipient_kind TEXT NOT NULL DEFAULT 'user',
			reference INTEGER NOT NULL,
			event_id TEXT NOT NULL,
			event_kind TEXT NOT NULL,
			urgency TEXT NOT NULL,
			subject_table TEXT,
			subject_key TEXT,
			title TEXT NOT NULL,
			payload TEXT,
			route TEXT,
			state TEXT NOT NULL,
			escalation INTEGER NOT NULL DEFAULT 0,
			read_at TEXT,
			acknowledged_at TEXT,
			acknowledged_via TEXT,
			digested_at TEXT,
			created_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE TABLE delivery (
			id TEXT PRIMARY KEY,
			purpose TEXT NOT NULL DEFAULT 'notice',
			notice TEXT,
			recipient TEXT,
			channel_kind TEXT NOT NULL,
			slot TEXT,
			address TEXT,
			attempt INTEGER NOT NULL DEFAULT 1,
			state TEXT NOT NULL,
			provider_message_id TEXT,
			detail TEXT,
			due_at TEXT,
			sent_at TEXT,
			delivered_at TEXT,
			read_at TEXT,
			acknowledged_at TEXT,
			failed_at TEXT,
			ended_at TEXT,
			created_at TEXT NOT NULL DEFAULT CURRENT_TIMESTAMP
		)`,
		`CREATE TABLE notice_route (
			id TEXT PRIMARY KEY,
			name TEXT NOT NULL,
			event_kind TEXT NOT NULL,
			subject_table TEXT,
			filter TEXT,
			recipients TEXT NOT NULL,
			urgency TEXT,
			escalation TEXT,
			enabled INTEGER NOT NULL DEFAULT 1
		)`,
		`CREATE TABLE notice_preference (
			id TEXT PRIMARY KEY,
			principal TEXT NOT NULL,
			principal_kind TEXT NOT NULL DEFAULT 'user',
			event_kind TEXT NOT NULL DEFAULT '*',
			urgency TEXT NOT NULL DEFAULT 'normal',
			channels TEXT NOT NULL,
			quiet_start TEXT,
			quiet_end TEXT,
			time_zone TEXT,
			digest_at TEXT
		)`,
		`CREATE TABLE channel_identity (
			id TEXT PRIMARY KEY,
			principal TEXT NOT NULL,
			principal_kind TEXT NOT NULL DEFAULT 'user',
			kind TEXT NOT NULL,
			address TEXT NOT NULL,
			trust TEXT NOT NULL DEFAULT 'verified',
			revoked_at TEXT,
			opted_out_at TEXT
		)`,
		`CREATE TABLE channel_trust (
			id TEXT PRIMARY KEY,
			channel_kind TEXT NOT NULL,
			trust TEXT NOT NULL
		)`,
		`CREATE TABLE push_device (
			id TEXT PRIMARY KEY,
			principal TEXT NOT NULL,
			platform TEXT NOT NULL,
			device_token TEXT,
			device_token_hash TEXT NOT NULL,
			wake_capability_hash TEXT NOT NULL,
			key_attestation TEXT,
			session TEXT,
			last_seen_at TEXT NOT NULL,
			failed_deliveries INTEGER NOT NULL DEFAULT 0,
			revoked_at TEXT,
			revoked_reason TEXT,
			created_at TEXT NOT NULL
		)`,
	}
	for _, stmt := range ddl {
		if _, err := db.Exec(stmt); err != nil {
			t.Fatalf("ddl failed: %v\n%s", err, stmt)
		}
	}

	return &sqliteWakeHost{
		db:             db,
		defs:           wakeTestDefs(),
		records:        map[string]map[string]map[string]any{},
		encryptedToken: map[string]string{},
	}
}

func wakeTestDefs() *notifications.Definitions {
	return &notifications.Definitions{
		Parts: map[string]notifications.Part{
			"inbox": {
				Type:  "Notice",
				Table: "notice",
				Columns: map[string]notifications.Column{
					"id":              {Name: "id"},
					"recipient":       {Name: "recipient"},
					"recipientKind":   {Name: "recipient_kind"},
					"reference":       {Name: "reference"},
					"eventId":         {Name: "event_id"},
					"eventKind":       {Name: "event_kind"},
					"urgency":         {Name: "urgency"},
					"subjectTable":    {Name: "subject_table"},
					"subjectKey":      {Name: "subject_key"},
					"title":           {Name: "title"},
					"payload":         {Name: "payload", SQLite: notifications.SQLiteJSON},
					"route":           {Name: "route"},
					"state":           {Name: "state"},
					"escalation":      {Name: "escalation"},
					"readAt":          {Name: "read_at", SQLite: notifications.SQLiteTime},
					"acknowledgedAt":  {Name: "acknowledged_at", SQLite: notifications.SQLiteTime},
					"acknowledgedVia": {Name: "acknowledged_via"},
					"digestedAt":      {Name: "digested_at", SQLite: notifications.SQLiteTime},
					"createdAt":       {Name: "created_at", SQLite: notifications.SQLiteTime},
				},
			},
			"deliveries": {
				Type:  "Delivery",
				Table: "delivery",
				Columns: map[string]notifications.Column{
					"id":                {Name: "id"},
					"purpose":           {Name: "purpose"},
					"notice":            {Name: "notice"},
					"recipient":         {Name: "recipient"},
					"channelKind":       {Name: "channel_kind"},
					"slot":              {Name: "slot"},
					"address":           {Name: "address"},
					"attempt":           {Name: "attempt"},
					"state":             {Name: "state"},
					"providerMessageId": {Name: "provider_message_id"},
					"detail":            {Name: "detail"},
					"dueAt":             {Name: "due_at", SQLite: notifications.SQLiteTime},
					"sentAt":            {Name: "sent_at", SQLite: notifications.SQLiteTime},
					"deliveredAt":       {Name: "delivered_at", SQLite: notifications.SQLiteTime},
					"readAt":            {Name: "read_at", SQLite: notifications.SQLiteTime},
					"acknowledgedAt":    {Name: "acknowledged_at", SQLite: notifications.SQLiteTime},
					"failedAt":          {Name: "failed_at", SQLite: notifications.SQLiteTime},
					"endedAt":           {Name: "ended_at", SQLite: notifications.SQLiteTime},
					"createdAt":         {Name: "created_at", SQLite: notifications.SQLiteTime},
				},
			},
			"routes": {
				Type:  "NoticeRoute",
				Table: "notice_route",
				Columns: map[string]notifications.Column{
					"id":           {Name: "id"},
					"name":         {Name: "name"},
					"eventKind":    {Name: "event_kind"},
					"subjectTable": {Name: "subject_table"},
					"filter":       {Name: "filter", SQLite: notifications.SQLiteJSON},
					"recipients":   {Name: "recipients", SQLite: notifications.SQLiteJSON},
					"urgency":      {Name: "urgency"},
					"escalation":   {Name: "escalation", SQLite: notifications.SQLiteJSON},
					"enabled":      {Name: "enabled", SQLite: notifications.SQLiteBool},
				},
			},
			"preferences": {
				Type:  "NoticePreference",
				Table: "notice_preference",
				Columns: map[string]notifications.Column{
					"id":            {Name: "id"},
					"principal":     {Name: "principal"},
					"principalKind": {Name: "principal_kind"},
					"eventKind":     {Name: "event_kind"},
					"urgency":       {Name: "urgency"},
					"channels":      {Name: "channels", SQLite: notifications.SQLiteJSON},
					"quietStart":    {Name: "quiet_start"},
					"quietEnd":      {Name: "quiet_end"},
					"timeZone":      {Name: "time_zone"},
					"digestAt":      {Name: "digest_at"},
				},
			},
			"channelIdentities": {
				Type:  "ChannelIdentity",
				Table: "channel_identity",
				Columns: map[string]notifications.Column{
					"id":            {Name: "id"},
					"principal":     {Name: "principal"},
					"principalKind": {Name: "principal_kind"},
					"kind":          {Name: "kind"},
					"address":       {Name: "address"},
					"trust":         {Name: "trust"},
					"revokedAt":     {Name: "revoked_at", SQLite: notifications.SQLiteTime},
					"optedOutAt":    {Name: "opted_out_at", SQLite: notifications.SQLiteTime},
				},
			},
			"channelTrust": {
				Type:  "ChannelTrust",
				Table: "channel_trust",
				Columns: map[string]notifications.Column{
					"id":          {Name: "id"},
					"channelKind": {Name: "channel_kind"},
					"trust":       {Name: "trust"},
				},
			},
			"pushDevices": {
				Type:  "PushDevice",
				Table: "push_device",
				Columns: map[string]notifications.Column{
					"id":                 {Name: "id"},
					"principal":          {Name: "principal"},
					"platform":           {Name: "platform"},
					"deviceToken":        {Name: "device_token"},
					"deviceTokenHash":    {Name: "device_token_hash"},
					"wakeCapabilityHash": {Name: "wake_capability_hash"},
					"keyAttestation":     {Name: "key_attestation", SQLite: notifications.SQLiteJSON},
					"session":            {Name: "session"},
					"lastSeenAt":         {Name: "last_seen_at", SQLite: notifications.SQLiteTime},
					"failedDeliveries":   {Name: "failed_deliveries"},
					"revokedAt":          {Name: "revoked_at", SQLite: notifications.SQLiteTime},
					"revokedReason":      {Name: "revoked_reason"},
					"createdAt":          {Name: "created_at", SQLite: notifications.SQLiteTime},
				},
			},
		},
		Tables: map[string]notifications.Table{
			"Account": {Key: "id"},
			"Ticket": {
				Key: "id",
				Events: []notifications.Event{
					{Kind: "ticket.assigned", Title: "title", Urgency: Normal},
					{Kind: "ticket.urgent", Title: "title", Urgency: Urgent},
				},
				Relations: map[string]notifications.Relation{
					"assignee": {Target: "Account", Member: "assignee"},
				},
			},
		},
	}
}

func (h *sqliteWakeHost) Dialect() string { return notifications.DialectSQLite }

func (h *sqliteWakeHost) rewriteInsert(query string, args []any) (string, []any) {
	// Ensure id and reference defaults are populated when INSERT omits them (SQLite has no DEFAULT uuid()).
	upper := strings.ToUpper(query)
	if !strings.HasPrefix(strings.TrimSpace(upper), "INSERT INTO ") {
		return query, args
	}
	table := ""
	for _, name := range []string{"notice_route", "notice_preference", "channel_identity", "channel_trust", "push_device", "delivery", "notice"} {
		if strings.Contains(query, "INSERT INTO "+name+" ") || strings.Contains(query, "INSERT INTO "+name+"(") {
			table = name
			break
		}
	}
	if table == "" {
		return query, args
	}
	openIdx := strings.Index(query, "(")
	closeIdx := strings.Index(query, ")")
	valIdx := strings.Index(upper, "VALUES")
	if openIdx < 0 || closeIdx < 0 || valIdx < 0 {
		return query, args
	}
	colsPart := query[openIdx+1 : closeIdx]
	hasID := false
	hasRef := false
	for _, c := range strings.Split(colsPart, ",") {
		switch strings.Trim(strings.TrimSpace(c), `"`) {
		case "id":
			hasID = true
		case "reference":
			hasRef = true
		}
	}
	newCols := colsPart
	newArgs := append([]any(nil), args...)
	valOpen := strings.Index(query[valIdx:], "(") + valIdx
	valClose := strings.Index(query[valOpen:], ")") + valOpen
	valsPart := query[valOpen+1 : valClose]
	if !hasID {
		h.seq++
		newArgs = append(newArgs, uuid.NewString())
		newCols += ", id"
		valsPart += ", ?"
	}
	if table == "notice" && !hasRef {
		h.seq++
		newArgs = append(newArgs, int64(h.seq))
		newCols += ", reference"
		valsPart += ", ?"
	}
	rewritten := query[:openIdx+1] + newCols + query[closeIdx:valOpen+1] + valsPart + query[valClose:]
	return rewritten, newArgs
}

func (h *sqliteWakeHost) normalizeArgs(args []any) []any {
	out := make([]any, len(args))
	for i, a := range args {
		switch v := a.(type) {
		case time.Time:
			out[i] = v.UTC().Format(time.RFC3339Nano)
		case *time.Time:
			if v == nil {
				out[i] = nil
			} else {
				out[i] = v.UTC().Format(time.RFC3339Nano)
			}
		case []byte:
			out[i] = string(v)
		case json.RawMessage:
			out[i] = string(v)
		default:
			out[i] = a
		}
	}
	return out
}

func (h *sqliteWakeHost) Query(ctx context.Context, query string, args ...any) ([]notifications.Row, error) {
	q, a := h.rewriteInsert(query, h.normalizeArgs(args))
	rows, err := h.db.QueryContext(ctx, q, a...)
	if err != nil {
		return nil, fmt.Errorf("query %q: %w", q, err)
	}
	defer rows.Close()
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	// Map SQL column names back to camelCase keys via part definitions if present.
	var out []notifications.Row
	for rows.Next() {
		dest := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range dest {
			ptrs[i] = &dest[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		row := make(notifications.Row, len(cols))
		for i, c := range cols {
			val := dest[i]
			if b, ok := val.([]byte); ok {
				val = string(b)
			}
			row[c] = val
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

func (h *sqliteWakeHost) Exec(ctx context.Context, query string, args ...any) (int64, error) {
	res, err := h.db.ExecContext(ctx, query, h.normalizeArgs(args)...)
	if err != nil {
		return 0, fmt.Errorf("exec %q: %w", query, err)
	}
	return res.RowsAffected()
}

func (h *sqliteWakeHost) Transaction(_ context.Context, fn func(notifications.Host) error) error {
	return fn(h)
}
func (h *sqliteWakeHost) In(_ any) (notifications.Host, error) { return h, nil }
func (h *sqliteWakeHost) Tx() any                              { return nil }
func (h *sqliteWakeHost) System(ctx context.Context) context.Context {
	return context.WithValue(ctx, ctxPrincipalKey{}, access.Principal{Subject: "system", Kind: "system"})
}
func (h *sqliteWakeHost) As(ctx context.Context, p access.Principal) context.Context {
	return context.WithValue(ctx, ctxPrincipalKey{}, p)
}
func (h *sqliteWakeHost) Acting(ctx context.Context, p access.Principal, _ []string) context.Context {
	return context.WithValue(ctx, ctxPrincipalKey{}, p)
}
func (h *sqliteWakeHost) Definitions() *notifications.Definitions { return h.defs }

func (h *sqliteWakeHost) Record(ctx context.Context, typeName, key string) (map[string]any, bool, error) {
	if typeName == "PushDevice" {
		if tok, ok := h.encryptedToken[key]; ok {
			return map[string]any{"id": key, "deviceToken": tok}, true, nil
		}
		return nil, false, nil
	}
	if h.canRead != nil {
		if p, ok := ctx.Value(ctxPrincipalKey{}).(access.Principal); ok && p.Kind != "system" {
			if !h.canRead(ctx, typeName, key) {
				return nil, false, nil
			}
		}
	}
	rec, ok := h.records[typeName][key]
	return rec, ok, nil
}

func (h *sqliteWakeHost) Find(_ context.Context, _ string, _ json.RawMessage, _ int) ([]map[string]any, error) {
	return nil, nil
}

func (h *sqliteWakeHost) Update(_ context.Context, typeName, key string, patch json.RawMessage) error {
	if typeName == "PushDevice" {
		var m map[string]any
		if err := json.Unmarshal(patch, &m); err != nil {
			return err
		}
		if tok, ok := m["deviceToken"].(string); ok {
			h.encryptedToken[key] = tok
		}
	}
	return nil
}

func (h *sqliteWakeHost) Permissions(_ context.Context, _ string) ([]string, error) { return nil, nil }
func (h *sqliteWakeHost) RoleHolders(_ context.Context, _ string) ([]string, error) { return nil, nil }
func (h *sqliteWakeHost) Seated(_ context.Context, _, _, _ string) ([]string, bool, error) {
	return nil, false, nil
}
func (h *sqliteWakeHost) ActiveGrants(_ context.Context, _ string, _ time.Time) ([]access.GrantReach, error) {
	return nil, nil
}
func (h *sqliteWakeHost) Enqueue(_ context.Context, work notifications.Work, delay time.Duration) error {
	h.enqueued = append(h.enqueued, enqueuedGoWork{work: work, delay: delay})
	return nil
}
func (h *sqliteWakeHost) Dispatch() notifications.Queue { return nil }

// testWakeAdapter implements providers.ChannelWakeAdapter (zero Send method!).
type testWakeAdapter struct {
	wakes  []providers.OutboundWake
	sendFn func(providers.OutboundWake) (providers.WakeSendResult, error)
}

func (a *testWakeAdapter) Kind() string { return "push" }
func (a *testWakeAdapter) DeliveryMode() providers.ChannelDeliveryMode {
	return providers.DeliveryModeWake
}
func (a *testWakeAdapter) SendWake(_ context.Context, wake providers.OutboundWake) (providers.WakeSendResult, error) {
	a.wakes = append(a.wakes, wake)
	if a.sendFn != nil {
		return a.sendFn(wake)
	}
	return providers.WakeSendResult{ProviderMessageID: "gw-1", State: providers.DeliverySent}, nil
}
func (a *testWakeAdapter) Health(_ context.Context) (providers.ChannelHealth, error) {
	return providers.ChannelHealth{OK: true}, nil
}

type testSMSAdapter struct {
	sent []providers.OutboundMessage
}

func (a *testSMSAdapter) Kind() string { return "sms" }
func (a *testSMSAdapter) Send(_ context.Context, msg providers.OutboundMessage) (providers.SendResult, error) {
	a.sent = append(a.sent, msg)
	return providers.SendResult{ProviderMessageID: "sms-1", State: providers.DeliverySent}, nil
}
func (a *testSMSAdapter) Health(_ context.Context) (providers.ChannelHealth, error) {
	return providers.ChannelHealth{OK: true}, nil
}

func buildTestProviders(t *testing.T, wake *testWakeAdapter, sms *testSMSAdapter) *providers.Providers {
	t.Helper()
	slots := map[string]providers.Interface{}
	cfg := map[string]providers.ConfigValue{}
	var defs []providers.Definition
	if wake != nil {
		slots["PUSH"] = providers.Channel
		cfg["PUSH"] = providers.Text("test-push")
		defs = append(defs, providers.MustDefine(providers.Definition{
			Name:        "test-push",
			Implements:  providers.Channel,
			ChannelKind: "push",
			Create:      func(context.Context, providers.Settings, providers.Context) (any, error) { return wake, nil },
		}))
	}
	if sms != nil {
		slots["SMS"] = providers.Channel
		cfg["SMS"] = providers.Text("test-sms")
		defs = append(defs, providers.MustDefine(providers.Definition{
			Name:        "test-sms",
			Implements:  providers.Channel,
			ChannelKind: "sms",
			Create:      func(context.Context, providers.Settings, providers.Context) (any, error) { return sms, nil },
		}))
	}
	p, err := providers.From(providers.Options{Slots: slots, Config: cfg, Definitions: defs, Logger: zap.NewNop()})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

func TestWakeZeroPlaintextSentinelCanaries(t *testing.T) {
	const (
		canaryTitle     = "CANARY-GO-TITLE-932-MERGER"
		canaryBody      = "CANARY-GO-BODY-932-SALARY"
		canaryEncrypted = "CANARY-GO-ENC-932-SSN"
		canaryPayload   = "CANARY-GO-PAYLOAD-932-SECRET"
	)
	ctx := context.Background()
	h := newSQLiteWakeHost(t)
	h.records["Account"] = map[string]map[string]any{"u-ada": {"id": "u-ada"}}
	h.records["Ticket"] = map[string]map[string]any{
		"t-1": {"id": "t-1", "title": canaryTitle, "body": canaryBody, "secret": canaryEncrypted, "assignee": "u-ada"},
	}
	_, err := h.Exec(ctx, `INSERT INTO notice_route (id, name, event_kind, subject_table, recipients, enabled) VALUES (?, 'Assigned', 'ticket.assigned', 'Ticket', '[{"path":"assignee"}]', 1)`, uuid.NewString())
	if err != nil {
		t.Fatal(err)
	}
	_, err = h.Exec(ctx, `INSERT INTO notice_preference (id, principal, principal_kind, event_kind, urgency, channels) VALUES (?, 'u-ada', 'user', '*', 'normal', '["push"]')`, uuid.NewString())
	if err != nil {
		t.Fatal(err)
	}

	wakeAdapter := &testWakeAdapter{}
	provs := buildTestProviders(t, wakeAdapter, nil)
	n, err := New(h, Options{
		Providers: provs,
		Render: func(Notice, string) Rendered {
			return Rendered{Subject: canaryTitle, Body: canaryBody}
		},
		Logger: zap.NewNop(),
	})
	if err != nil {
		t.Fatal(err)
	}

	if _, err := n.RegisterPushDevice(ctx, RecipientRef{Kind: "user", ID: "u-ada"}, RegisterPushDeviceInput{
		Platform:    providers.PushPlatformAPNs,
		DeviceToken: "apns-go-tok-1",
	}); err != nil {
		t.Fatal(err)
	}

	if _, err := n.Raise(ctx, nil, RaiseInput{
		Kind:    "ticket.assigned",
		Table:   "Ticket",
		Key:     "t-1",
		Payload: map[string]any{"note": canaryPayload, "secret": canaryEncrypted},
	}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < len(h.enqueued); i++ {
		if err := n.Handle(ctx, h.enqueued[i].work); err != nil {
			t.Fatalf("handle step %d (%s): %v", i, h.enqueued[i].work.Step, err)
		}
	}

	if len(wakeAdapter.wakes) != 1 {
		t.Fatalf("expected 1 wake, got %d", len(wakeAdapter.wakes))
	}
	raw, _ := json.Marshal(wakeAdapter.wakes)
	serialized := string(raw)
	for _, canary := range []string{canaryTitle, canaryBody, canaryEncrypted, canaryPayload, "Ticket", "ticket.assigned", "t-1"} {
		if strings.Contains(serialized, canary) {
			t.Fatalf("canary %q leaked into OutboundWake JSON: %s", canary, serialized)
		}
	}
	if wakeAdapter.wakes[0].DeviceHandle != "apns-go-tok-1" || wakeAdapter.wakes[0].Platform != providers.PushPlatformAPNs {
		t.Fatalf("unexpected wake payload: %+v", wakeAdapter.wakes[0])
	}
}

func TestWakeQuietHoursAndTokenInvalidFallthrough(t *testing.T) {
	ctx := context.Background()
	quietTime := time.Date(2027, 3, 10, 23, 30, 0, 0, time.UTC)
	h := newSQLiteWakeHost(t)
	nNormID := uuid.NewString()
	nUrgID := uuid.NewString()
	dNormID := uuid.NewString()
	dUrgID := uuid.NewString()
	_, _ = h.Exec(ctx, `INSERT INTO notice_preference (id, principal, principal_kind, event_kind, urgency, channels, quiet_start, quiet_end, time_zone) VALUES (?, 'u-ada', 'user', '*', 'normal', '["push","sms"]', '22:00', '07:00', 'UTC')`, uuid.NewString())
	_, _ = h.Exec(ctx, `INSERT INTO notice_preference (id, principal, principal_kind, event_kind, urgency, channels, quiet_start, quiet_end, time_zone) VALUES (?, 'u-ada', 'user', '*', 'urgent', '["push","sms"]', '22:00', '07:00', 'UTC')`, uuid.NewString())
	_, _ = h.Exec(ctx, `INSERT INTO channel_identity (id, principal, principal_kind, kind, address, trust) VALUES (?, 'u-ada', 'user', 'phone', '+15550100', 'verified')`, uuid.NewString())
	_, _ = h.Exec(ctx, `INSERT INTO notice (id, recipient, recipient_kind, reference, event_id, event_kind, urgency, title, state) VALUES (?, 'u-ada', 'user', 1, 'e1', 'ticket.assigned', 'normal', 'Normal', 'unread')`, nNormID)
	_, _ = h.Exec(ctx, `INSERT INTO notice (id, recipient, recipient_kind, reference, event_id, event_kind, urgency, title, state) VALUES (?, 'u-ada', 'user', 2, 'e2', 'ticket.urgent', 'urgent', 'Urgent', 'unread')`, nUrgID)
	_, _ = h.Exec(ctx, `INSERT INTO delivery (id, purpose, notice, channel_kind, attempt, state) VALUES (?, 'notice', ?, 'push', 1, 'queued')`, dNormID, nNormID)
	_, _ = h.Exec(ctx, `INSERT INTO delivery (id, purpose, notice, channel_kind, attempt, state) VALUES (?, 'notice', ?, 'push', 1, 'queued')`, dUrgID, nUrgID)

	wakeAdapter := &testWakeAdapter{
		sendFn: func(w providers.OutboundWake) (providers.WakeSendResult, error) {
			if w.DeviceHandle == "dead-tok" {
				return providers.WakeSendResult{State: providers.DeliveryFailed, TokenInvalid: true}, nil
			}
			return providers.WakeSendResult{ProviderMessageID: "w-1", State: providers.DeliverySent}, nil
		},
	}
	smsAdapter := &testSMSAdapter{}
	provs := buildTestProviders(t, wakeAdapter, smsAdapter)
	n, err := New(h, Options{
		Providers: provs,
		Now:       func() time.Time { return quietTime },
		Logger:    zap.NewNop(),
	})
	if err != nil {
		t.Fatal(err)
	}
	reg, err := n.RegisterPushDevice(ctx, RecipientRef{Kind: "user", ID: "u-ada"}, RegisterPushDeviceInput{
		Platform:    providers.PushPlatformAPNs,
		DeviceToken: "dead-tok",
	})
	if err != nil {
		t.Fatal(err)
	}

	// Normal wake during quiet hours must be deferred.
	if err := n.Handle(ctx, notifications.Work{Step: "deliver", Delivery: dNormID}); err != nil {
		t.Fatal(err)
	}
	if len(wakeAdapter.wakes) != 0 {
		t.Fatalf("expected 0 wakes during quiet hours for normal notice, got %d", len(wakeAdapter.wakes))
	}
	if len(h.enqueued) != 1 || h.enqueued[0].delay != 7*time.Hour+30*time.Minute {
		t.Fatalf("expected 7.5h quiet delay, got %+v", h.enqueued)
	}

	// Urgent wake bypasses quiet hours, hits dead token -> revokes device + falls through to SMS!
	h.enqueued = nil
	if err := n.Handle(ctx, notifications.Work{Step: "deliver", Delivery: dUrgID}); err != nil {
		t.Fatal(err)
	}
	if len(wakeAdapter.wakes) != 1 || wakeAdapter.wakes[0].Priority != providers.WakePriorityUrgent {
		t.Fatalf("expected 1 urgent wake, got %+v", wakeAdapter.wakes)
	}
	var reason sql.NullString
	if err := h.db.QueryRow(`SELECT revoked_reason FROM push_device WHERE id = ?`, reg.ID).Scan(&reason); err != nil {
		t.Fatal(err)
	}
	if reason.String != "tokenInvalid" {
		t.Fatalf("expected revoked_reason=tokenInvalid, got %q", reason.String)
	}
	// Drain SMS fallthrough!
	for i := 0; i < len(h.enqueued); i++ {
		if err := n.Handle(ctx, h.enqueued[i].work); err != nil {
			t.Fatal(err)
		}
	}
	if len(smsAdapter.sent) != 1 || smsAdapter.sent[0].To != "+15550100" {
		t.Fatalf("expected fallthrough to SMS, got %+v", smsAdapter.sent)
	}
}

func TestWakeRevokedVisibilityEscalationDeviceCapAndRoutes(t *testing.T) {
	ctx := context.Background()
	adaCanRead := true
	tick := time.Date(2027, 3, 10, 12, 0, 0, 0, time.UTC)
	now := func() time.Time {
		tick = tick.Add(time.Second)
		return tick
	}

	h := newSQLiteWakeHost(t)
	h.records["Account"] = map[string]map[string]any{"u-ada": {"id": "u-ada"}}
	h.records["Ticket"] = map[string]map[string]any{"t-1": {"id": "t-1", "title": "Confidential Outage", "assignee": "u-ada"}}
	h.canRead = func(_ context.Context, typeName, key string) bool {
		return typeName == "Ticket" && key == "t-1" && adaCanRead
	}
	_, _ = h.Exec(ctx, `INSERT INTO notice_route (id, name, event_kind, subject_table, recipients, urgency, escalation, enabled) VALUES (?, 'Urgent', 'ticket.urgent', 'Ticket', '[{"path":"assignee"}]', 'urgent', '[{"afterSeconds":300,"channels":["sms"]}]', 1)`, uuid.NewString())
	_, _ = h.Exec(ctx, `INSERT INTO notice_preference (id, principal, principal_kind, event_kind, urgency, channels) VALUES (?, 'u-ada', 'user', '*', 'urgent', '["push"]')`, uuid.NewString())
	_, _ = h.Exec(ctx, `INSERT INTO channel_identity (id, principal, principal_kind, kind, address, trust) VALUES (?, 'u-ada', 'user', 'phone', '+15550199', 'verified')`, uuid.NewString())

	wakeAdapter := &testWakeAdapter{}
	smsAdapter := &testSMSAdapter{}
	provs := buildTestProviders(t, wakeAdapter, smsAdapter)
	n, err := New(h, Options{
		Providers:     provs,
		PushDeviceCap: 2,
		Now:           now,
		Logger:        zap.NewNop(),
	})
	if err != nil {
		t.Fatal(err)
	}

	// Device cap (2) + LRU eviction.
	d1, err := n.RegisterPushDevice(ctx, RecipientRef{Kind: "user", ID: "u-ada"}, RegisterPushDeviceInput{Platform: providers.PushPlatformAPNs, DeviceToken: "tok-1", Session: "sess-1"})
	if err != nil {
		t.Fatal(err)
	}
	d2, err := n.RegisterPushDevice(ctx, RecipientRef{Kind: "user", ID: "u-ada"}, RegisterPushDeviceInput{Platform: providers.PushPlatformFCM, DeviceToken: "tok-2", Session: "sess-2"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = n.RegisterPushDevice(ctx, RecipientRef{Kind: "user", ID: "u-ada"}, RegisterPushDeviceInput{Platform: providers.PushPlatformWebPush, DeviceToken: "tok-3", Session: "sess-3"})
	if err != nil {
		t.Fatal(err)
	}
	var evictedReason sql.NullString
	_ = h.db.QueryRow(`SELECT revoked_reason FROM push_device WHERE id = ?`, d1.ID).Scan(&evictedReason)
	if evictedReason.String != "evicted" {
		t.Fatalf("expected oldest device evicted, got %q", evictedReason.String)
	}

	// Raise urgent notice -> wake delivered -> notice NOT acknowledged -> escalation fires to SMS!
	if _, err := n.Raise(ctx, nil, RaiseInput{Kind: "ticket.urgent", Table: "Ticket", Key: "t-1"}); err != nil {
		t.Fatal(err)
	}
	if err := n.Handle(ctx, h.enqueued[0].work); err != nil { // route
		t.Fatal(err)
	}
	var deliverWork, escalateWork notifications.Work
	for _, item := range h.enqueued[1:] {
		if item.work.Step == "deliver" {
			deliverWork = item.work
		}
		if item.work.Step == "escalate" {
			escalateWork = item.work
		}
	}
	if err := n.Handle(ctx, deliverWork); err != nil {
		t.Fatal(err)
	}
	if len(wakeAdapter.wakes) != 2 {
		t.Fatalf("expected 2 active devices woken, got %d", len(wakeAdapter.wakes))
	}

	// Pull inbox BEFORE access revocation -> sees notice.
	beforePull, err := n.PullInboxSince(ctx, RecipientRef{Kind: "user", ID: "u-ada"}, PullInboxSinceOptions{})
	if err != nil || len(beforePull.Notices) != 1 {
		t.Fatalf("expected 1 notice before revocation, got %+v err=%v", beforePull, err)
	}
	// Revoke audience visibility between wake and pull -> returns ZERO notices!
	adaCanRead = false
	afterPull, err := n.PullInboxSince(ctx, RecipientRef{Kind: "user", ID: "u-ada"}, PullInboxSinceOptions{})
	if err != nil || len(afterPull.Notices) != 0 {
		t.Fatalf("expected 0 notices after audience revocation, got %+v err=%v", afterPull, err)
	}
	if afterPull.Cursor != beforePull.Cursor {
		t.Fatalf("expected cursor to advance past filtered notice (%s vs %s)", afterPull.Cursor, beforePull.Cursor)
	}

	// Escalate before ack (with read access restored) -> SMS fires!
	adaCanRead = true
	beforeEsc := len(h.enqueued)
	if err := n.Handle(ctx, escalateWork); err != nil {
		t.Fatal(err)
	}
	for i := beforeEsc; i < len(h.enqueued); i++ {
		if err := n.Handle(ctx, h.enqueued[i].work); err != nil {
			t.Fatal(err)
		}
	}
	if len(smsAdapter.sent) != 1 {
		t.Fatalf("expected escalation SMS before ack, got %d", len(smsAdapter.sent))
	}
	// Acknowledge -> escalation stops.
	if err := n.Acknowledge(ctx, RecipientRef{Kind: "user", ID: "u-ada"}, beforePull.Notices[0].ID, InApp); err != nil {
		t.Fatal(err)
	}
	afterAck := len(h.enqueued)
	if err := n.Handle(ctx, escalateWork); err != nil {
		t.Fatal(err)
	}
	if len(h.enqueued) != afterAck {
		t.Fatalf("escalation must stop after explicit Acknowledge")
	}

	// Session revocation via PushDeviceRevoker interface.
	var revoker identity.PushDeviceRevoker = n
	if _, err := revoker.RevokeSessionPushDevices(ctx, "sess-2"); err != nil {
		t.Fatal(err)
	}
	var s2Reason sql.NullString
	_ = h.db.QueryRow(`SELECT revoked_reason FROM push_device WHERE id = ?`, d2.ID).Scan(&s2Reason)
	if s2Reason.String != "signout" {
		t.Fatalf("expected sess-2 revoked with signout, got %q", s2Reason.String)
	}

	// HTTP routes check.
	adaCanRead = true
	handler := n.Routes(RoutesOptions{})
	withAda := func(req *http.Request) *http.Request {
		return req.WithContext(session.ContextWithCaller(req.Context(), session.Caller{Subject: "u-ada", Kind: access.KindUser}))
	}
	req := withAda(httptest.NewRequest(http.MethodPost, "/api/notifications/devices", bytes.NewBufferString(`{"platform":"apns","deviceToken":"http-tok-1"}`)))
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/notifications/devices status=%d body=%s", rec.Code, rec.Body.String())
	}
	// A body over the route's 1 MiB is refused, not read as its first MiB
	// (which here would be a whole device registration).
	oversized := `{"platform":"apns","deviceToken":"http-tok-big"}` + strings.Repeat(" ", 1<<20)
	bigReq := withAda(httptest.NewRequest(http.MethodPost, "/api/notifications/devices", strings.NewReader(oversized)))
	bigReq.ContentLength = -1
	bigRec := httptest.NewRecorder()
	handler.ServeHTTP(bigRec, bigReq)
	if bigRec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("POST /api/notifications/devices over 1 MiB status=%d body=%s", bigRec.Code, bigRec.Body.String())
	}
	var regEnv struct {
		Data struct {
			ID             string `json:"id"`
			WakeCapability string `json:"wakeCapability"`
		} `json:"data"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &regEnv); err != nil || regEnv.Data.ID == "" || regEnv.Data.WakeCapability == "" {
		t.Fatalf("unexpected register response: %s", rec.Body.String())
	}

	pullReq := withAda(httptest.NewRequest(http.MethodGet, "/api/notifications/inbox/since?limit=10", nil))
	pullRec := httptest.NewRecorder()
	handler.ServeHTTP(pullRec, pullReq)
	if pullRec.Code != http.StatusOK {
		t.Fatalf("GET /api/notifications/inbox/since status=%d body=%s", pullRec.Code, pullRec.Body.String())
	}
	var pullEnv struct {
		Data struct {
			Notices []map[string]any `json:"notices"`
			Cursor  string           `json:"cursor"`
		} `json:"data"`
	}
	if err := json.Unmarshal(pullRec.Body.Bytes(), &pullEnv); err != nil || len(pullEnv.Data.Notices) != 1 {
		t.Fatalf("unexpected pull response: %s", pullRec.Body.String())
	}

	delReq := withAda(httptest.NewRequest(http.MethodDelete, "/api/notifications/devices/"+regEnv.Data.ID, nil))
	delRec := httptest.NewRecorder()
	handler.ServeHTTP(delRec, delReq)
	if delRec.Code != http.StatusNoContent {
		t.Fatalf("DELETE /api/notifications/devices/{id} status=%d body=%s", delRec.Code, delRec.Body.String())
	}
}

func TestWakeChannelTrustRefusal(t *testing.T) {
	ctx := context.Background()
	h := newSQLiteWakeHost(t)
	nID := uuid.NewString()
	dID := uuid.NewString()
	_, _ = h.Exec(ctx, `INSERT INTO channel_trust (id, channel_kind, trust) VALUES (?, 'push', 'high')`, uuid.NewString())
	_, _ = h.Exec(ctx, `INSERT INTO notice (id, recipient, recipient_kind, reference, event_id, event_kind, urgency, title, state) VALUES (?, 'u-ada', 'user', 1, 'e1', 'ticket.assigned', 'normal', 'Trust', 'unread')`, nID)
	_, _ = h.Exec(ctx, `INSERT INTO delivery (id, purpose, notice, channel_kind, attempt, state) VALUES (?, 'notice', ?, 'push', 1, 'queued')`, dID, nID)

	wakeAdapter := &testWakeAdapter{}
	provs := buildTestProviders(t, wakeAdapter, nil)
	n, err := New(h, Options{Providers: provs, Logger: zap.NewNop()})
	if err != nil {
		t.Fatal(err)
	}
	if err := n.Handle(ctx, notifications.Work{Step: "deliver", Delivery: dID}); err == nil {
		t.Fatal("expected ChannelTrust refusal for wake channel")
	}
	if _, err := n.SendDirect(ctx, SendDirectInput{Channel: "push", To: "tok", Body: "hi"}); err == nil {
		t.Fatal("expected SendDirect refusal for wake channel")
	}
}
