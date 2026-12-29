package mcp_test

import (
	"context"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/runtime/http/go/apperror"
	"github.com/parable-work/superschematic/runtime/http/go/mcp"
	"github.com/parable-work/superschematic/runtime/http/go/paging"
	"github.com/parable-work/superschematic/runtime/http/go/response"
	"github.com/parable-work/superschematic/runtime/schema/go/access"
	"github.com/parable-work/superschematic/runtime/schema/go/notifications"
	"github.com/parable-work/superschematic/runtime/schema/go/rowrefs"
)

// The webhook endpoints' service and what the deliverer does for its rows
// (#821), held to runtime/http/testdata/webhook_endpoints_parity.json, which
// the TypeScript and the Rust runtimes run too, on SQLite and on Postgres.
// The file's comment says what each value and each kind of step is.
//
// The file writes an event's id as the TypeScript runtime does, evt_ and 32
// hex digits. Go's wire form of the same UUID is base62, which running
// projects see already, so this runner maps the one to the other exactly
// (webhookGoEventID): a wrong id, or one that changed, still fails.

const webhookGoParityFile = "../../testdata/webhook_endpoints_parity.json"

type webhookGoPrincipal struct {
	Subject     string   `json:"subject"`
	Kind        string   `json:"kind"`
	Permissions []string `json:"permissions"`
}

type webhookGoStep struct {
	Name   string         `json:"name"`
	At     string         `json:"at"`
	As     *string        `json:"as"`
	Tenant string         `json:"tenant"`
	Op     string         `json:"op"`
	Input  map[string]any `json:"input"`
	// Want is absent, null, or a value; Refused is the problem instead.
	Want    json.RawMessage `json:"want"`
	Refused map[string]any  `json:"refused"`

	Publish string           `json:"publish"`
	Data    any              `json:"data"`
	EventID string           `json:"eventId"`
	To      []string         `json:"to"`
	Sub     string           `json:"subscribe"`
	Unsub   string           `json:"unsubscribe"`
	Rows    []map[string]any `json:"rows"`
	Row     string           `json:"row"`
}

type webhookGoDelivery struct {
	Name     string           `json:"name"`
	At       string           `json:"at"`
	Endpoint map[string]any   `json:"endpoint"`
	Others   []map[string]any `json:"others"`
	Delivery map[string]any   `json:"delivery"`
	Answer   struct {
		Status  int  `json:"status"`
		Refuses bool `json:"refuses"`
	} `json:"answer"`
	SignedWith []string `json:"signedWith"`
	Want       struct {
		Delivery map[string]any `json:"delivery"`
		Endpoint map[string]any `json:"endpoint"`
	} `json:"want"`
}

type webhookGoParity struct {
	Patterns   map[string]string             `json:"patterns"`
	Requires   []string                      `json:"requires"`
	Manage     string                        `json:"managePermission"`
	Retries    int                           `json:"retries"`
	Disable    int                           `json:"disableAfter"`
	Principals map[string]webhookGoPrincipal `json:"principals"`
	Events     []struct {
		mcp.EventDefinition
		Permissions []string `json:"permissions"`
	} `json:"events"`
	Scenarios []struct {
		Name         string          `json:"name"`
		TenantScoped bool            `json:"tenantScoped"`
		Steps        []webhookGoStep `json:"steps"`
	} `json:"scenarios"`
	Signatures []struct {
		Name      string   `json:"name"`
		Secrets   []string `json:"secrets"`
		WebhookID string   `json:"webhookId"`
		Timestamp int64    `json:"timestamp"`
		Body      string   `json:"body"`
		Want      string   `json:"want"`
	} `json:"signatures"`
	Deliveries []webhookGoDelivery `json:"deliveries"`
}

func webhookGoLoadParity(t *testing.T) webhookGoParity {
	t.Helper()
	raw, err := os.ReadFile(filepath.FromSlash(webhookGoParityFile))
	if err != nil {
		t.Fatal(err)
	}
	var file webhookGoParity
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatal(err)
	}
	if len(file.Scenarios) == 0 || len(file.Signatures) == 0 || len(file.Deliveries) == 0 {
		t.Fatalf("the parity file holds %d scenarios, %d signatures and %d deliveries", len(file.Scenarios), len(file.Signatures), len(file.Deliveries))
	}
	return file
}

// webhookGoTables are the event tables, whose subscriptions hold endpoints.
func webhookGoTables(tenantScoped bool) mcp.EventTables {
	tables := bridgeTables
	if tenantScoped {
		tables = tenantEventTables
	}
	tables.Endpoints = true
	return tables
}

// webhookGoDatabase is an empty database whose subscriptions have the columns
// an endpoint has, as the migration of a project that adds endpoints makes
// them, and a handle that reads every tenant's rows.
type webhookGoDatabase struct {
	sqlDatabase
	tables    mcp.EventTables
	db, admin *sql.DB
}

func webhookGoOpen(t *testing.T, dialect mcp.Dialect, tenantScoped bool) webhookGoDatabase {
	t.Helper()
	missing := "set SUPERSCHEMATIC_ORMGEN_TEST_DATABASE_URL to run the webhook endpoints on Postgres"
	out := webhookGoDatabase{tables: webhookGoTables(tenantScoped)}
	switch {
	case tenantScoped:
		d, ok := tenantDatabase{}, true
		if dialect == mcp.SQLite {
			d = tenantSQLite(t)
		} else if d, ok = tenantPostgres(t); !ok {
			t.Skip(missing)
		}
		out.sqlDatabase, out.admin = d.sqlDatabase, d.admin
	default:
		d, ok := sqlDatabase{}, true
		if dialect == mcp.SQLite {
			d = sqliteDatabase(t)
		} else if d, ok = postgresDatabase(t); !ok {
			t.Skip(missing)
		}
		out.sqlDatabase, out.admin = d, d.open(t)
	}
	out.db = out.open(t)
	at, flag := "TIMESTAMPTZ", "BOOLEAN DEFAULT false NOT NULL"
	if dialect == mcp.SQLite {
		at, flag = "TEXT", "INTEGER DEFAULT 0 NOT NULL"
	}
	for _, column := range []string{"endpoint " + flag, `"owner" TEXT`, "description TEXT", "disabled_at " + at, "disabled_reason TEXT", "previous_secret TEXT", "previous_secret_until " + at} {
		if _, err := out.admin.Exec("ALTER TABLE mcp_event_subscription ADD COLUMN " + column); err != nil {
			t.Fatal(err)
		}
	}
	return out
}

// webhookGoEach runs fn on SQLite, and on Postgres when the environment names
// one.
func webhookGoEach(t *testing.T, fn func(t *testing.T, dialect mcp.Dialect)) {
	t.Run("sqlite", func(t *testing.T) { fn(t, mcp.SQLite) })
	t.Run("postgres", func(t *testing.T) { fn(t, mcp.Postgres) })
}

func (d webhookGoDatabase) bind(query string) string {
	return testQueue{d: d.sqlDatabase}.bind(query)
}

// at is an instant as the database's column holds it: to the microsecond on
// Postgres, and on SQLite the text its schema's defaults write.
func (d webhookGoDatabase) at(t *testing.T, value any) any {
	t.Helper()
	text, _ := value.(string)
	if text == "" {
		return nil
	}
	at, err := time.Parse(time.RFC3339Nano, text)
	if err != nil {
		t.Fatal(err)
	}
	if d.dialect == mcp.SQLite {
		return at.UTC().Format("2006-01-02T15:04:05.000Z")
	}
	return at
}

// insert puts a row in table, by column.
func (d webhookGoDatabase) insert(t *testing.T, table string, row map[string]any) {
	t.Helper()
	columns := slices.Sorted(maps.Keys(row))
	args := make([]any, len(columns))
	for i, column := range columns {
		args[i] = row[column]
	}
	if _, err := d.admin.Exec(d.bind("INSERT INTO "+table+" ("+strings.Join(columns, ", ")+") VALUES (?"+strings.Repeat(", ?", len(columns)-1)+")"), args...); err != nil {
		t.Fatal(err)
	}
}

// row is table's row id, by column; nil for none.
func (d webhookGoDatabase) row(t *testing.T, table, id string) map[string]any {
	t.Helper()
	rows, err := d.admin.Query(d.bind("SELECT * FROM "+table+" WHERE CAST(id AS TEXT) = ?"), id)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	columns, err := rows.Columns()
	if err != nil {
		t.Fatal(err)
	}
	if !rows.Next() {
		return nil
	}
	cells, ptrs := make([]any, len(columns)), make([]any, len(columns))
	for i := range cells {
		ptrs[i] = &cells[i]
	}
	if err := rows.Scan(ptrs...); err != nil {
		t.Fatal(err)
	}
	out := map[string]any{}
	for i, column := range columns {
		out[column] = cells[i]
	}
	return out
}

// The sealing of a test names the row and the field, so a secret opened as
// another's, or as the row's other secret, is refused.
func webhookGoSeal(row, field, secret string) (string, error) {
	return "sealed:" + row + ":" + field + ":" + secret, nil
}

func webhookGoUnseal(row, field, sealed string) (string, error) {
	secret, ok := strings.CutPrefix(sealed, "sealed:"+row+":"+field+":")
	if !ok {
		return "", errors.New("sealed for another row or field")
	}
	return secret, nil
}

// webhookGoOpener is webhookGoUnseal of one field.
func webhookGoOpener(field string) func(row, sealed string) (string, error) {
	return func(row, sealed string) (string, error) { return webhookGoUnseal(row, field, sealed) }
}

// webhookGoHost is a bridge's host over a row every subscriber reads, so a
// subscription's recorded permissions and its filter decide.
type webhookGoHost struct{ *bridgeHost }

func (webhookGoHost) Record(context.Context, string, string) (map[string]any, bool, error) {
	return map[string]any{}, true, nil
}

// webhookGoEventID is the file's text of an event's id, evt_ and 32 hex
// digits, as Go's wire has it: base62 of the same UUID.
func webhookGoEventID(text string) (string, bool) {
	digits, ok := strings.CutPrefix(text, "evt_")
	raw, err := hex.DecodeString(digits)
	if !ok || err != nil || len(raw) != 16 || digits != strings.ToLower(digits) {
		return "", false
	}
	return rowrefs.UUIDFromDB(uuid.UUID(raw).String()), true
}

// webhookGoFileEventID is the reverse of webhookGoEventID; false for text that
// is not the one base62 form of a UUID.
func webhookGoFileEventID(wire string) (string, bool) {
	id := rowrefs.UUIDToDB(wire)
	if id == "" || rowrefs.UUIDFromDB(id) != wire {
		return "", false
	}
	return "evt_" + strings.ReplaceAll(id, "-", ""), true
}

// webhookGoValues are the values a scenario's steps keep, by "kind:name".
type webhookGoValues struct {
	patterns map[string]*regexp.Regexp
	kept     map[string]string
	// payloads are those the file put on the queue itself, which are
	// answered verbatim.
	payloads []any
}

func newWebhookGoValues(t *testing.T, patterns map[string]string) *webhookGoValues {
	t.Helper()
	out := &webhookGoValues{patterns: map[string]*regexp.Regexp{}, kept: map[string]string{}}
	for kind, pattern := range patterns {
		// Go's regexp repeats at most 1000 times; the cursors here are far
		// shorter.
		out.patterns[kind] = regexp.MustCompile(strings.ReplaceAll(pattern, "{1,1024}", "{1,1000}"))
	}
	return out
}

// named is the text a "$kind:name" of an earlier step stands for.
func (v *webhookGoValues) named(ref string) (string, bool) {
	kind, name, ok := strings.Cut(strings.TrimPrefix(ref, "$"), ":")
	if kind == "sub" {
		// A subscription's id has one form on Go's wire.
		kind = "id"
	}
	text, known := v.kept[kind+":"+name]
	return text, ok && known
}

// input is a value of an input, with the texts earlier steps kept.
func (v *webhookGoValues) input(t *testing.T, value any) any {
	t.Helper()
	switch value := value.(type) {
	case map[string]any:
		out := map[string]any{}
		for key, member := range value {
			out[key] = v.input(t, member)
		}
		return out
	case []any:
		out := make([]any, len(value))
		for i, item := range value {
			out[i] = v.input(t, item)
		}
		return out
	case string:
		if !strings.HasPrefix(value, "$") {
			return value
		}
		text, ok := v.named(value)
		if !ok {
			t.Fatalf("no step kept %s", value)
		}
		return text
	}
	return value
}

// differ is how got differs from want, "" when it does not.
func (v *webhookGoValues) differ(want, got any, at string) string {
	switch want := want.(type) {
	case map[string]any:
		object, ok := got.(map[string]any)
		if !ok {
			return fmt.Sprintf("%s is %v, want an object", at, got)
		}
		for _, key := range slices.Sorted(maps.Keys(object)) {
			if _, ok := want[key]; !ok {
				return fmt.Sprintf("%s.%s is %v, want no such member", at, key, object[key])
			}
		}
		for _, key := range slices.Sorted(maps.Keys(want)) {
			value, ok := object[key]
			if !ok {
				return fmt.Sprintf("%s.%s is absent, want %v", at, key, want[key])
			}
			if key == "payload" && slices.ContainsFunc(v.payloads, func(p any) bool { return reflect.DeepEqual(p, want[key]) }) {
				if !reflect.DeepEqual(value, want[key]) {
					return fmt.Sprintf("%s.payload is %v, want %v as it was recorded", at, value, want[key])
				}
				continue
			}
			if problem := v.differ(want[key], value, at+"."+key); problem != "" {
				return problem
			}
		}
		return ""
	case []any:
		list, ok := got.([]any)
		if !ok || len(list) != len(want) {
			return fmt.Sprintf("%s is %v, want %d items", at, got, len(want))
		}
		for i := range want {
			if problem := v.differ(want[i], list[i], fmt.Sprintf("%s[%d]", at, i)); problem != "" {
				return problem
			}
		}
		return ""
	case string:
		text, ok := got.(string)
		if !ok {
			return fmt.Sprintf("%s is %v, want %q", at, got, want)
		}
		if strings.HasPrefix(want, "$") {
			return v.matches(want, text, at)
		}
		if id, ok := webhookGoEventID(want); ok {
			want = id
		}
		if text == want {
			return ""
		}
		wantAt, wantErr := time.Parse(time.RFC3339Nano, want)
		gotAt, gotErr := time.Parse(time.RFC3339Nano, text)
		if wantErr == nil && gotErr == nil && wantAt.Equal(gotAt) {
			return ""
		}
		return fmt.Sprintf("%s is %q, want %q", at, text, want)
	}
	if !reflect.DeepEqual(want, got) {
		return fmt.Sprintf("%s is %v, want %v", at, got, want)
	}
	return ""
}

// matches is how text differs from the reference want, which it keeps when it
// is the first of its name.
func (v *webhookGoValues) matches(want, text, at string) string {
	if kept, ok := v.named(want); ok {
		if kept != text {
			return fmt.Sprintf("%s is %q, want %s, %q", at, text, want, kept)
		}
		return ""
	}
	kind, name, named := strings.Cut(strings.TrimPrefix(want, "$"), ":")
	held := text
	if kind == "event" {
		var ok bool
		if held, ok = webhookGoFileEventID(text); !ok {
			return fmt.Sprintf("%s is %q, which is no event id of Go's wire", at, text)
		}
	}
	pattern := v.patterns[kind]
	if pattern == nil {
		return fmt.Sprintf("%s wants %s, which no step kept and no pattern matches", at, want)
	}
	if !pattern.MatchString(held) {
		return fmt.Sprintf("%s is %q, want %s", at, text, want)
	}
	if named {
		v.kept[kind+":"+name] = text
	}
	return ""
}

// webhookGoJSON is v as JSON holds it.
func webhookGoJSON(t *testing.T, v any) any {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var out any
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// webhookGoProblem is the problem a generated route answers for err, as the
// file has one: its status, code, detail and errors.
func webhookGoProblem(t *testing.T, err error) map[string]any {
	t.Helper()
	w := httptest.NewRecorder()
	r := httptest.NewRequest(http.MethodPost, "/api/webhook-endpoints", nil)
	var refused *mcp.WebhookInputError
	if errors.As(err, &refused) {
		response.LoggedInputRefusal(w, r, refused.Refusal)
	} else {
		apperror.Respond(w, zap.NewNop(), err)
	}
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("the problem of %v: %v", err, err)
	}
	out := map[string]any{"status": float64(w.Code), "code": body["code"], "detail": body["detail"]}
	if errs, ok := body["errors"]; ok {
		out["errors"] = errs
	}
	return out
}

// webhookGoOp runs the operation op with input, as a generated route calls
// the service.
func webhookGoOp(ctx context.Context, s *mcp.WebhookEndpoints, op string, input map[string]any) (any, error) {
	text := func(name string) string { value, _ := input[name].(string); return value }
	page := func() paging.Request {
		limit, _ := input["limit"].(float64)
		return paging.Request{Cursor: text("cursor"), Limit: int(limit)}
	}
	body := func(into any) error {
		data, err := json.Marshal(input)
		if err != nil {
			return err
		}
		return json.Unmarshal(data, into)
	}
	endpoint, delivery := text(ir.WebhookEndpointParam), text(ir.WebhookDeliveryParam)
	switch op {
	case ir.WebhookEndpointOpListEvents:
		return s.ListWebhookEvents(ctx)
	case ir.WebhookEndpointOpCreate:
		var in mcp.CreateWebhookEndpointInput
		if err := body(&in); err != nil {
			return nil, err
		}
		return s.CreateWebhookEndpoint(ctx, in)
	case ir.WebhookEndpointOpList:
		all, _ := input[ir.WebhookEndpointAllArgument].(bool)
		return s.ListWebhookEndpoints(ctx, all, page())
	case ir.WebhookEndpointOpGet:
		return s.GetWebhookEndpoint(ctx, endpoint)
	case ir.WebhookEndpointOpUpdate:
		var in mcp.UpdateWebhookEndpointInput
		if err := body(&in); err != nil {
			return nil, err
		}
		return s.UpdateWebhookEndpoint(ctx, endpoint, in)
	case ir.WebhookEndpointOpDelete:
		return s.DeleteWebhookEndpoint(ctx, endpoint)
	case ir.WebhookEndpointOpRotateSecret:
		var in mcp.RotateWebhookEndpointSecretInput
		if err := body(&in); err != nil {
			return nil, err
		}
		return s.RotateWebhookEndpointSecret(ctx, endpoint, in)
	case ir.WebhookEndpointOpEnable:
		return s.EnableWebhookEndpoint(ctx, endpoint)
	case ir.WebhookEndpointOpDisable:
		return s.DisableWebhookEndpoint(ctx, endpoint)
	case ir.WebhookEndpointOpTest:
		return s.TestWebhookEndpoint(ctx, endpoint)
	case ir.WebhookEndpointOpListDeliveries:
		return s.ListWebhookDeliveries(ctx, endpoint, text(ir.WebhookDeliveryStateArgument), page())
	case ir.WebhookEndpointOpGetDelivery:
		return s.GetWebhookDelivery(ctx, endpoint, delivery)
	case ir.WebhookEndpointOpRedeliver:
		return s.RedeliverWebhookDelivery(ctx, endpoint, delivery)
	}
	return nil, fmt.Errorf("the service has no operation %q", op)
}

// webhookGoScenario is what a scenario's steps run over.
type webhookGoScenario struct {
	file   webhookGoParity
	d      webhookGoDatabase
	now    time.Time
	values *webhookGoValues
	host   webhookGoHost
	bridge *mcp.EventBridge
	store  *mcp.SQLEventStore
	served *mcp.WebhookEndpoints
}

func newWebhookGoScenario(t *testing.T, file webhookGoParity, d webhookGoDatabase) *webhookGoScenario {
	t.Helper()
	s := &webhookGoScenario{file: file, d: d, values: newWebhookGoValues(t, file.Patterns)}
	defs, access := []mcp.EventDefinition{}, map[string]mcp.EventAccess{}
	for _, event := range file.Events {
		defs = append(defs, event.EventDefinition)
		access[event.Name] = mcp.EventAccess{RequiresAuth: true, Permissions: event.Permissions}
	}
	now := func() time.Time { return s.now }
	s.host = webhookGoHost{&bridgeHost{db: d.db, sqlite: d.dialect == mcp.SQLite}}
	var err error
	if s.bridge, err = mcp.NewEventBridge(mcp.EventBridgeOptions{Tables: d.tables, Definitions: defs, Access: access, Now: now}); err != nil {
		t.Fatal(err)
	}
	authorize := mcp.AuthorizeEventsBy(access)
	if s.store, err = mcp.NewSQLEventStore(d.db, mcp.SQLEventStoreOptions{
		Dialect: d.dialect, Tables: d.tables, Definitions: defs, AuthorizeEvent: authorize, Now: now,
		SealSecret: func(row, secret string) (string, error) { return webhookGoSeal(row, "secret", secret) },
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.store.Close)
	if s.served, err = mcp.NewWebhookEndpoints(d.db, mcp.WebhookEndpointsOptions{
		Dialect: d.dialect, Tables: d.tables, Definitions: defs, AuthorizeEvent: authorize, Now: now,
		Manage:     &mcp.EventAccess{Permissions: []string{file.Manage}},
		SealSecret: webhookGoSeal, OpenSecret: webhookGoUnseal,
	}); err != nil {
		t.Fatal(err)
	}
	return s
}

// context is the step's request: its principal and its tenant.
func (s *webhookGoScenario) context(step webhookGoStep) context.Context {
	ctx := context.Background()
	if step.As != nil {
		p := s.file.Principals[*step.As]
		ctx = caller(p.Subject, access.Kind(p.Kind), p.Permissions...)
	}
	if step.Tenant != "" {
		ctx = inTenant(ctx, step.Tenant)
	}
	return ctx
}

// run runs one step: how it differs from what the file wants.
func (s *webhookGoScenario) run(t *testing.T, step webhookGoStep) string {
	t.Helper()
	if step.At != "" {
		at, err := time.Parse(time.RFC3339Nano, step.At)
		if err != nil {
			t.Fatal(err)
		}
		s.now = at
	}
	ctx := s.context(step)
	var want any
	if len(step.Want) > 0 {
		if err := json.Unmarshal(step.Want, &want); err != nil {
			t.Fatal(err)
		}
	}
	switch {
	case step.Op != "":
		answer, problem := s.op(t, ctx, step)
		if step.Refused != nil {
			if problem == nil {
				return fmt.Sprintf("answered %v, want it refused with %v", answer, step.Refused)
			}
			return s.values.differ(webhookGoJSON(t, step.Refused), problem, "refused")
		}
		if problem != nil {
			return fmt.Sprintf("refused with %v, want %s", problem, step.Want)
		}
		return s.values.differ(want, answer, "answer")
	case step.Publish != "":
		return s.publish(t, ctx, step)
	case step.Sub != "":
		input := s.values.input(t, step.Input).(map[string]any)
		ttl, _ := input["ttlSeconds"].(float64)
		text := func(name string) string { value, _ := input[name].(string); return value }
		got, err := s.store.Subscribe(ctx, mcp.CallerOf(ctx), mcp.EventSubscribeRequest{Name: text("name"), CallbackURL: text("callbackUrl"), Secret: text("secret"), TTLSeconds: int(ttl)})
		if err != nil {
			return err.Error()
		}
		return s.values.matches("$id:"+step.Sub, got.SubscriptionID, "subscriptionId")
	case step.Unsub != "":
		got, err := s.store.Unsubscribe(ctx, mcp.CallerOf(ctx), s.values.input(t, step.Unsub).(string))
		if err != nil {
			return err.Error()
		}
		return s.values.differ(want, webhookGoJSON(t, got), "answer")
	case step.Rows != nil:
		for _, given := range step.Rows {
			s.put(t, step.Tenant, given)
		}
		return ""
	case step.Row != "":
		return s.row(t, rowID(s.values.input(t, step.Row).(string)), want)
	}
	return "the runner knows no such step"
}

// op runs an operation as its route does: the checks before the service, then
// the service. It is the answer, or the problem, as JSON.
func (s *webhookGoScenario) op(t *testing.T, ctx context.Context, step webhookGoStep) (answer, problem any) {
	t.Helper()
	if step.As == nil {
		return nil, map[string]any{"status": 401.0, "code": "unauthorized", "detail": "Authentication required"}
	}
	for _, permission := range s.file.Requires {
		if !slices.Contains(s.file.Principals[*step.As].Permissions, permission) {
			return nil, map[string]any{"status": 403.0, "code": "forbidden", "detail": "Insufficient permissions"}
		}
	}
	got, err := webhookGoOp(ctx, s.served, step.Op, s.values.input(t, step.Input).(map[string]any))
	if err != nil {
		return nil, webhookGoProblem(t, err)
	}
	return webhookGoJSON(t, got), nil
}

// publish raises the step's event and holds its messages to the
// subscriptions the step names.
func (s *webhookGoScenario) publish(t *testing.T, ctx context.Context, step webhookGoStep) string {
	t.Helper()
	before := s.messages(t)
	eventID := uuid.NewString()
	if step.EventID != "" {
		wire, ok := webhookGoEventID(step.EventID)
		if !ok {
			t.Fatalf("eventId %q is not the file's form", step.EventID)
		}
		eventID = rowID(wire)
	}
	if err := s.host.Transaction(ctx, func(h notifications.Host) error {
		return s.bridge.Occur(ctx, webhookGoHost{h.(*bridgeHost)}, step.Publish, mcp.BridgedEvent{Table: "Ticket", Key: "t1"}, eventID, step.Data)
	}); err != nil {
		return err.Error()
	}
	want := []string{}
	for _, ref := range step.To {
		want = append(want, rowID(s.values.input(t, ref).(string)))
	}
	got := []string{}
	for id, message := range s.messages(t) {
		if _, ok := before[id]; ok {
			continue
		}
		got = append(got, message.subscription)
		if message.event != eventID {
			return fmt.Sprintf("a message is of event %s, want %s", message.event, eventID)
		}
	}
	slices.Sort(want)
	slices.Sort(got)
	if !slices.Equal(want, got) {
		return fmt.Sprintf("sent to %v, want %v", got, want)
	}
	return ""
}

type webhookGoMessage struct{ subscription, event string }

func (s *webhookGoScenario) messages(t *testing.T) map[string]webhookGoMessage {
	t.Helper()
	rows, err := s.d.admin.Query("SELECT CAST(id AS TEXT), CAST(subscription_id AS TEXT), CAST(event_id AS TEXT) FROM mcp_event_delivery_queue")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	out := map[string]webhookGoMessage{}
	for rows.Next() {
		var id string
		var message webhookGoMessage
		if err := rows.Scan(&id, &message.subscription, &message.event); err != nil {
			t.Fatal(err)
		}
		out[id] = message
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

// put puts a message the file gives on the queue, its payload as it is.
func (s *webhookGoScenario) put(t *testing.T, tenant string, given map[string]any) {
	t.Helper()
	s.values.payloads = append(s.values.payloads, given["payload"])
	payload, err := json.Marshal(given["payload"])
	if err != nil {
		t.Fatal(err)
	}
	wire, ok := webhookGoEventID(given["eventId"].(string))
	if !ok {
		t.Fatalf("eventId %v is not the file's form", given["eventId"])
	}
	row := map[string]any{
		"id":              rowID(given["id"].(string)),
		"subscription_id": rowID(s.values.input(t, given["endpointId"]).(string)),
		"event_id":        rowID(wire),
		"event_name":      given["eventName"],
		"payload_json":    string(payload),
		"cursor":          given["cursor"],
		"state":           given["state"],
		"attempts":        int64(given["attempts"].(float64)),
		"last_error":      given["lastError"],
		"due_at":          s.d.at(t, given["dueAt"]),
		"created_at":      s.d.at(t, given["createdAt"]),
		"updated_at":      s.d.at(t, given["updatedAt"]),
	}
	if tenant != "" {
		row["tenant_id"] = tenant
	}
	s.d.insert(t, "mcp_event_delivery_queue", row)
}

// row holds the subscription id to the columns want names.
func (s *webhookGoScenario) row(t *testing.T, id string, want any) string {
	t.Helper()
	got := s.d.row(t, "mcp_event_subscription", id)
	if want == nil || got == nil {
		if want != nil || got != nil {
			return fmt.Sprintf("the row is %v, want %v", got, want)
		}
		return ""
	}
	for _, field := range slices.Sorted(maps.Keys(want.(map[string]any))) {
		value := webhookGoCell(t, id, field, got[webhookGoColumn(field)])
		if problem := s.values.differ(want.(map[string]any)[field], value, "row."+field); problem != "" {
			return problem
		}
	}
	return ""
}

// webhookGoColumn is a field's column.
func webhookGoColumn(field string) string {
	return strings.ToLower(regexp.MustCompile(`[A-Z]`).ReplaceAllString(field, "_$0"))
}

// webhookGoCell is a subscription's cell as the file writes it: a secret as
// it opens under its own field, JSON parsed, an instant as text.
func webhookGoCell(t *testing.T, id, field string, cell any) any {
	t.Helper()
	switch v := cell.(type) {
	case nil:
		return nil
	case []byte:
		cell = string(v)
	case time.Time:
		return v.UTC().Format(time.RFC3339Nano)
	case int64:
		if field == "endpoint" {
			return v != 0
		}
		return float64(v)
	}
	text, ok := cell.(string)
	if !ok {
		return cell
	}
	switch field {
	case "secret", "previousSecret":
		secret, err := webhookGoUnseal(id, field, text)
		if err != nil {
			t.Fatalf("%s of %s: %v", field, id, err)
		}
		return secret
	case "callerSubject", "filterJson":
		var parsed any
		if err := json.Unmarshal([]byte(text), &parsed); err != nil {
			t.Fatal(err)
		}
		return parsed
	}
	return text
}

// TestWebhookEndpointsParity runs every scenario of the parity file.
func TestWebhookEndpointsParity(t *testing.T) {
	file := webhookGoLoadParity(t)
	webhookGoEach(t, func(t *testing.T, dialect mcp.Dialect) {
		for _, scenario := range file.Scenarios {
			t.Run(scenario.Name, func(t *testing.T) {
				s := newWebhookGoScenario(t, file, webhookGoOpen(t, dialect, scenario.TenantScoped))
				for i, step := range scenario.Steps {
					if problem := s.run(t, step); problem != "" {
						t.Fatalf("step %d, %s: %s", i+1, strings.TrimSpace(step.Name+" "+step.Op+step.Publish+step.Row), problem)
					}
				}
			})
		}
	})
}

// TestWebhookSignaturesParity holds the signer to the file's signatures.
func TestWebhookSignaturesParity(t *testing.T) {
	for _, tc := range webhookGoLoadParity(t).Signatures {
		t.Run(tc.Name, func(t *testing.T) {
			headers, err := mcp.SignStandardWebhookAll(tc.Secrets, tc.WebhookID, tc.Timestamp, []byte(tc.Body))
			if err != nil {
				t.Fatal(err)
			}
			if headers.WebhookSignature != tc.Want || headers.WebhookID != tc.WebhookID || headers.WebhookTimestamp != fmt.Sprint(tc.Timestamp) {
				t.Errorf("signed %+v, want the signature %s", headers, tc.Want)
			}
			for _, secret := range tc.Secrets {
				if !mcp.VerifyStandardWebhook(secret, map[string]string{"webhook-id": headers.WebhookID, "webhook-timestamp": headers.WebhookTimestamp, "webhook-signature": headers.WebhookSignature}, []byte(tc.Body), tc.Timestamp, 0) {
					t.Errorf("a receiver that knows the secret %d does not verify it", slices.Index(tc.Secrets, secret))
				}
			}
		})
	}
}

// TestWebhookDeliveriesParity runs every delivery of the parity file: a
// worker takes the message once.
func TestWebhookDeliveriesParity(t *testing.T) {
	file := webhookGoLoadParity(t)
	webhookGoEach(t, func(t *testing.T, dialect mcp.Dialect) {
		for _, tc := range file.Deliveries {
			t.Run(tc.Name, func(t *testing.T) { webhookGoRunDelivery(t, file, tc, webhookGoOpen(t, dialect, false)) })
		}
	})
}

func webhookGoRunDelivery(t *testing.T, file webhookGoParity, tc webhookGoDelivery, d webhookGoDatabase) {
	at, err := time.Parse(time.RFC3339Nano, tc.At)
	if err != nil {
		t.Fatal(err)
	}
	receiver := newReceiver(t, max(tc.Answer.Status, http.StatusNoContent))
	base := receiver.server.URL
	if tc.Answer.Refuses {
		// A port nothing listens on: the one a listener just gave back.
		listener, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		base = "http://" + listener.Addr().String()
		_ = listener.Close()
	}
	id := uuid.NewString()
	if e := tc.Endpoint; e != nil {
		path, _ := e["callbackPath"].(string)
		row := map[string]any{
			"id": id, "caller_subject": `{"caller":"[\"ada\",null]","subject":"ada","kind":"user","permissions":[]}`,
			"event_name": "ticket.changed", "callback_url": base + path, "endpoint": e["endpoint"],
			"expires_at": d.at(t, e["expiresAt"]), "last_seq": int64(e["lastSeq"].(float64)),
			"created_at": d.at(t, "2026-08-01T09:00:00Z"), "updated_at": d.at(t, "2026-08-01T09:00:00Z"),
			"disabled_at": d.at(t, e["disabledAt"]), "disabled_reason": e["disabledReason"],
			"previous_secret_until": d.at(t, e["previousSecretUntil"]),
		}
		for _, field := range []string{"secret", "previousSecret"} {
			if secret, ok := e[field].(string); ok {
				if row[webhookGoColumn(field)], err = webhookGoSeal(id, field, secret); err != nil {
					t.Fatal(err)
				}
			}
		}
		d.insert(t, "mcp_event_subscription", row)
	}
	message := func(given map[string]any) string {
		key := uuid.NewString()
		eventID := uuid.NewString()
		body := fmt.Sprintf(`{"subscriptionId":%q,"eventId":%q,"name":%q,"timestamp":%q,"data":{},"cursor":%q}`, rowrefs.UUIDFromDB(id), rowrefs.UUIDFromDB(eventID), given["eventName"], tc.At, given["cursor"])
		d.insert(t, "mcp_event_delivery_queue", map[string]any{
			"id": key, "subscription_id": id, "event_id": eventID, "event_name": given["eventName"], "payload_json": body,
			"cursor": given["cursor"], "state": given["state"], "attempts": int64(given["attempts"].(float64)),
			"due_at": d.at(t, "2026-08-01T10:00:00Z"), "created_at": d.at(t, "2026-08-01T10:00:00Z"), "updated_at": d.at(t, "2026-08-01T10:00:00Z"),
		})
		return key
	}
	for _, other := range tc.Others {
		message(other)
	}
	key := message(tc.Delivery)
	policy := mcp.WebhookPolicy{AllowCIDRs: []netip.Prefix{netip.MustParsePrefix("127.0.0.1/32")}, AllowHTTP: true}
	deliveries, err := mcp.NewWebhookDeliveries(d.db, mcp.WebhookDeliveryOptions{
		Dialect: d.dialect, Tables: d.tables, Policy: policy, Timeout: 5 * time.Second, DisableAfter: file.Disable,
		OpenSecret: webhookGoOpener("secret"), OpenPreviousSecret: webhookGoOpener("previousSecret"),
		Now: func() time.Time { return at },
	})
	if err != nil {
		t.Fatal(err)
	}
	_ = testQueue{t: t, db: d.db, d: d.sqlDatabase, retries: file.Retries}.handle(deliveries, key)

	// The POST: signed with each secret, in order, for the id the header and
	// the body both have.
	if posts := len(receiver.got); posts != min(len(tc.SignedWith), 1) {
		t.Fatalf("%d POSTs, want one for the secrets %d", posts, len(tc.SignedWith))
	}
	if len(receiver.got) == 1 {
		hook := receiver.got[0]
		signed, err := mcp.SignStandardWebhookAll(tc.SignedWith, hook.headers["webhook-id"], at.Unix(), hook.body)
		if err != nil {
			t.Fatal(err)
		}
		if hook.headers["webhook-signature"] != signed.WebhookSignature {
			t.Errorf("webhook-signature is %q, want one signature for each of %d secrets, in order", hook.headers["webhook-signature"], len(tc.SignedWith))
		}
		var body struct {
			EventID string `json:"eventId"`
		}
		if err := json.Unmarshal(hook.body, &body); err != nil || body.EventID != hook.headers["webhook-id"] {
			t.Errorf("the body's eventId is %q and the header's %q", body.EventID, hook.headers["webhook-id"])
		}
	}

	values := newWebhookGoValues(t, file.Patterns)
	got := d.row(t, "mcp_event_delivery_queue", key)
	omits, _ := tc.Want.Delivery["lastErrorOmits"].([]any)
	delete(tc.Want.Delivery, "lastErrorOmits")
	for field, want := range tc.Want.Delivery {
		if problem := values.differ(want, webhookGoCell(t, id, field, got[webhookGoColumn(field)]), "delivery."+field); problem != "" {
			t.Error(problem)
		}
	}
	lastError := fmt.Sprint(got["last_error"])
	for _, omitted := range omits {
		if strings.Contains(lastError, omitted.(string)) {
			t.Errorf("lastError holds %q: %s", omitted, lastError)
		}
	}
	row := d.row(t, "mcp_event_subscription", id)
	if (row == nil) != (tc.Want.Endpoint == nil) {
		t.Fatalf("the endpoint's row is %v, want %v", row, tc.Want.Endpoint)
	}
	for field, want := range tc.Want.Endpoint {
		if problem := values.differ(want, webhookGoCell(t, id, field, row[webhookGoColumn(field)]), "endpoint."+field); problem != "" {
			t.Error(problem)
		}
	}
}
