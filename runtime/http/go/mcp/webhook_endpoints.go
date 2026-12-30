package mcp

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/runtime/http/go/apperror"
	"github.com/parable-work/superschematic/runtime/http/go/bodyargs"
	"github.com/parable-work/superschematic/runtime/http/go/paging"
	"github.com/parable-work/superschematic/runtime/http/go/session"
	"github.com/parable-work/superschematic/runtime/schema/go/access"
	"github.com/parable-work/superschematic/runtime/schema/go/validate"
)

// The webhook endpoints of an API (#821): what the thirteen operations of
// @webhookEndpointOperations do. Another system registers a URL over REST,
// for one of the API's MCP events that offers webhook delivery, and it stays
// until it is disabled or deleted. An endpoint is a row of the table of
// @mcpEvents("subscriptions", { endpoints: true }), marked so, beside the
// subscriptions events/subscribe writes: its callerSubject is written as
// theirs is, so the bridge holds it to the same checks (EventBridge), and its
// deliveries are messages of the same queue, which the same worker signs and
// sends (WebhookDeliveries).
//
// The caller of an operation is the request's (session.GetCaller). An
// endpoint is its owner's, and a caller who holds the manage permission may
// list, read, disable and delete everyone's, seeing neither the path of a URL
// nor what a delivery holds. Anyone else gets the 404 of an endpoint that
// does not exist. Each error is an *apperror.AppError with the code a client
// reads, but a refused body, which is a *WebhookInputError.

// webhookEndpointEnd is an active endpoint's expiresAt, which the bridge's
// one test of a subscription reads: an endpoint does not expire.
var webhookEndpointEnd = time.Date(9999, 12, 31, 0, 0, 0, 0, time.UTC)

// webhookSecretBytes is how many random bytes a signing secret the service
// makes has.
const webhookSecretBytes = 32

// webhookSecretPrefix marks a signing secret that is base64
// (SignStandardWebhook).
const webhookSecretPrefix = "whsec_"

// The fields of a subscription that hold a sealed secret, each sealed under
// its own name: SealSecret's and OpenSecret's field.
const (
	webhookSecretField         = "secret"
	webhookPreviousSecretField = "previousSecret"
)

// WebhookEndpointsOptions configure WebhookEndpoints.
type WebhookEndpointsOptions struct {
	Dialect Dialect
	// Tables are the event store's, whose Endpoints is set.
	Tables      EventTables
	Definitions []EventDefinition
	// WebhookPolicy is what a URL is checked against, as events/subscribe
	// checks a callback URL; the default policy unless set.
	WebhookPolicy *WebhookPolicy
	// AuthorizeEvent is the event store's: an event the caller may not see
	// is listed to none and takes no endpoint. Every event unless set.
	AuthorizeEvent func(ctx context.Context, caller string, def EventDefinition) bool
	// Subscriber is the event store's: who an endpoint's deliveries are
	// authorized as. EventSubscriberOf unless set.
	Subscriber func(ctx context.Context, caller string) EventSubscriber
	// Manage is who manages every endpoint of the tenant: the set's
	// managePermission, as a route checks one. Nobody when nil. Permits read
	// the request in the context (ContextWithRequest).
	Manage *EventAccess
	// SealSecret and OpenSecret seal and open a signing secret for the
	// subscription row whose key, hyphenated, is row, as the Encrypted column
	// of field holds it: "secret", or "previousSecret", which a rotation
	// seals anew.
	SealSecret func(row, field, secret string) (string, error)
	OpenSecret func(row, field, sealed string) (string, error)
	// Now is the clock; time.Now unless set.
	Now func() time.Time
}

// WebhookEndpoints is the service the routes of @webhookEndpointOperations
// call, over the tables of a SQLEventStore. Its methods are the operations.
type WebhookEndpoints struct {
	sqlStore
	subs, deliveries, log sqlTable
	defs                  []EventDefinition
	policy                WebhookPolicy
	authorizeEvent        func(ctx context.Context, caller string, def EventDefinition) bool
	subscriber            func(ctx context.Context, caller string) EventSubscriber
	manage                *EventAccess
	seal                  func(row, field, secret string) (string, error)
	open                  func(row, field, sealed string) (string, error)
}

// NewWebhookEndpoints is the webhook endpoints' service over db.
func NewWebhookEndpoints(db *sql.DB, opts WebhookEndpointsOptions) (*WebhookEndpoints, error) {
	if db == nil {
		return nil, fmt.Errorf("mcp: the webhook endpoints have no database")
	}
	if t := opts.Tables; t.Log == "" || t.Subscriptions == "" || t.Deliveries == "" || !t.Endpoints {
		return nil, fmt.Errorf("mcp: webhook endpoints need the tables of @mcpEvents(\"log\"), @mcpEvents(\"subscriptions\", { endpoints: true }) and @queue() @mcpEvents(\"deliveries\")")
	}
	if opts.SealSecret == nil || opts.OpenSecret == nil {
		return nil, fmt.Errorf("mcp: webhook endpoints need the database's field keys, which seal and open their signing secrets")
	}
	s := &WebhookEndpoints{
		sqlStore:       sqlStore{db: db, dialect: opts.Dialect, now: opts.Now},
		subs:           opts.Tables.subscriptionTable(),
		deliveries:     opts.Tables.deliveryTable(),
		log:            opts.Tables.logTable(),
		defs:           opts.Definitions,
		authorizeEvent: opts.AuthorizeEvent,
		subscriber:     opts.Subscriber,
		manage:         opts.Manage,
		seal:           opts.SealSecret,
		open:           opts.OpenSecret,
	}
	if s.now == nil {
		s.now = time.Now
	}
	if opts.WebhookPolicy != nil {
		s.policy = *opts.WebhookPolicy
	}
	if s.authorizeEvent == nil {
		s.authorizeEvent = func(context.Context, string, EventDefinition) bool { return true }
	}
	if s.subscriber == nil {
		s.subscriber = EventSubscriberOf
	}
	return s, nil
}

// WebhookEvent is an event an endpoint may be registered for.
type WebhookEvent struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	// FilterSchema is the JSON Schema of the filter an endpoint of the event
	// may have; absent for an event that takes none.
	FilterSchema  json.RawMessage `json:"filterSchema,omitempty"`
	PayloadSchema json.RawMessage `json:"payloadSchema"`
}

// WebhookEndpoint is an endpoint as its caller sees it: a manager sees the
// origin of one's URL that is not theirs.
type WebhookEndpoint struct {
	ID             string          `json:"id"`
	Event          string          `json:"event"`
	URL            string          `json:"url"`
	Filter         json.RawMessage `json:"filter,omitempty"`
	Description    string          `json:"description,omitempty"`
	Owner          string          `json:"owner"`
	Mine           bool            `json:"mine"`
	Status         string          `json:"status"`
	DisabledAt     *time.Time      `json:"disabledAt,omitempty"`
	DisabledReason string          `json:"disabledReason,omitempty"`
	// PreviousSecretUntil is when the secret the last rotation replaced signs
	// no more; absent once it does not.
	PreviousSecretUntil *time.Time `json:"previousSecretUntil,omitempty"`
	CreatedAt           time.Time  `json:"createdAt"`
	UpdatedAt           time.Time  `json:"updatedAt"`
}

// WebhookEndpointSecret is an endpoint with its signing secret: the answer of
// CreateWebhookEndpoint and RotateWebhookEndpointSecret, the only two that
// hold one.
type WebhookEndpointSecret struct {
	Endpoint WebhookEndpoint `json:"endpoint"`
	Secret   string          `json:"secret"`
}

// WebhookDelivery is a delivery of an endpoint, one row of its log.
type WebhookDelivery struct {
	ID         string `json:"id"`
	EndpointID string `json:"endpointId"`
	Event      string `json:"event"`
	// EventID is the id the delivery's webhook-id header carries, which one
	// sent again keeps.
	EventID  string `json:"eventId"`
	State    string `json:"state"`
	Attempts int64  `json:"attempts"`
	// NextAttemptAt is when a waiting one is due.
	NextAttemptAt *time.Time `json:"nextAttemptAt,omitempty"`
	LastError     string     `json:"lastError,omitempty"`
	Test          bool       `json:"test"`
	CreatedAt     time.Time  `json:"createdAt"`
	UpdatedAt     time.Time  `json:"updatedAt"`
	// Payload is the body the delivery POSTs, which only GetWebhookDelivery
	// answers, to the owner.
	Payload json.RawMessage `json:"payload,omitempty"`
}

// CreateWebhookEndpointInput is the body of CreateWebhookEndpoint. An empty
// or null Filter and an empty Description are none, and a nil Secret has the
// service make one.
type CreateWebhookEndpointInput struct {
	Event       string          `json:"event"`
	URL         string          `json:"url"`
	Filter      json.RawMessage `json:"filter"`
	Description string          `json:"description"`
	Secret      *string         `json:"secret"`
}

// UpdateWebhookEndpointInput is the body of UpdateWebhookEndpoint: each member
// it has is changed, and a null Filter or Description is cleared.
type UpdateWebhookEndpointInput struct {
	URL         WebhookInputField[string]          `json:"url"`
	Filter      WebhookInputField[json.RawMessage] `json:"filter"`
	Description WebhookInputField[string]          `json:"description"`
}

// WebhookInputField is a member of an update's body, which tells null from
// absent: Set is false for an absent one, and Null true for a null one.
type WebhookInputField[T any] struct {
	Set   bool
	Null  bool
	Value T
}

// UnmarshalJSON reads a member the body has.
func (f *WebhookInputField[T]) UnmarshalJSON(data []byte) error {
	*f = WebhookInputField[T]{Set: true, Null: isJSONNull(data)}
	if f.Null {
		return nil
	}
	return json.Unmarshal(data, &f.Value)
}

// RotateWebhookEndpointSecretInput is the body of
// RotateWebhookEndpointSecret: the new secret, one the service makes when
// nil, and how many seconds the old one still signs beside it, a day when
// nil.
type RotateWebhookEndpointSecretInput struct {
	Secret         *string `json:"secret"`
	OverlapSeconds *int64  `json:"overlapSeconds"`
}

// WebhookInputError refuses a body for what the service alone can tell of
// it. A route answers its Refusal as it answers a body its input type
// refuses.
type WebhookInputError struct {
	Refusal *bodyargs.InputRefusal
}

func (e *WebhookInputError) Error() string {
	return "mcp: the webhook endpoint's input: " + e.Refusal.Detail
}

// refuseInput refuses the member field of a body.
func refuseInput(field, validator, message string) error {
	errs := validate.NewValidationErrors()
	errs.AddFieldError(field, validator, message)
	return &WebhookInputError{Refusal: bodyargs.Mismatch("validation failed", errs)}
}

func webhookForbidden(message string, err error) error {
	return apperror.NewAppError(apperror.ErrCodeForbidden, message, err).WithCode("forbidden")
}

func webhookNotFound(what string) error {
	return apperror.NewAppError(apperror.ErrCodeNotFound, what+" not found", nil).WithCode("not_found")
}

func webhookConflict(message string) error {
	return apperror.NewAppError(apperror.ErrCodeConflict, message, nil).WithCode("conflict")
}

// webhookScope is what one operation runs as: the caller, as the endpoint
// owner it is, whether it manages everyone's endpoints, and the tenant.
type webhookScope struct {
	owner   string
	manages bool
	tenant  string
}

// webhookOwnerKinds are the principals an endpoint can belong to.
var webhookOwnerKinds = []access.Kind{access.KindUser, access.KindParty, access.KindAgent}

// scope is the scope of ctx's caller. One no endpoint can belong to, a share
// link or a caller without a subject, is refused, whatever it manages.
func (s *WebhookEndpoints) scope(ctx context.Context) (webhookScope, error) {
	caller := session.GetCaller(ctx)
	if caller.Subject == "" || !slices.Contains(webhookOwnerKinds, caller.KindOrUser()) {
		return webhookScope{}, webhookForbidden("A webhook endpoint belongs to a user, a party or an agent, and this caller is none", nil)
	}
	tenant, err := s.tenantOf(ctx)
	if err != nil {
		return webhookScope{}, err
	}
	return webhookScope{owner: string(caller.KindOrUser()) + ":" + caller.Subject, manages: s.manages(ctx), tenant: tenant}, nil
}

func (s *WebhookEndpoints) manages(ctx context.Context) bool {
	return s.manage != nil && s.manage.permitted(ctx)
}

// tenantOf is the tenant of ctx when any of the tables is a tenant's.
func (s *WebhookEndpoints) tenantOf(ctx context.Context) (string, error) {
	for _, t := range []sqlTable{s.subs, s.deliveries, s.log} {
		tenant, err := t.tenantOf(ctx)
		if errors.Is(err, ErrNoTenant) {
			return "", webhookForbidden("Tenant context is required", err)
		}
		if err != nil || tenant != "" {
			return tenant, err
		}
	}
	return "", nil
}

// inTransaction runs fn in a transaction, in tenant when there is one.
func (s *WebhookEndpoints) inTransaction(ctx context.Context, tenant string, fn func(q querier) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer rollback(tx)
	if tenant != "" && s.dialect == Postgres {
		if err := setTenant(ctx, tx, tenant); err != nil {
			return err
		}
	}
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// endpointRow is an endpoint as its row holds it.
type endpointRow struct {
	id, event, url         string
	filter                 json.RawMessage
	description, owner     string
	sealed, previousSealed string
	previousUntil          time.Time
	disabledAt             time.Time
	disabledReason         string
	createdAt, updatedAt   time.Time
	// createdText is createdAt as a cursor holds it.
	createdText string
}

func (r endpointRow) disabled() bool { return !r.disabledAt.IsZero() }

// endpointColumns are what scanEndpoint reads, in its order.
func (s *WebhookEndpoints) endpointColumns() string {
	t := s.subs
	columns := []string{"CAST(" + t.c("id") + " AS TEXT)"}
	for _, field := range []string{"eventName", "callbackUrl", "filterJson", "description", "owner", "secret", "previousSecret", "previousSecretUntil", "disabledAt", "disabledReason", "createdAt", "updatedAt"} {
		columns = append(columns, t.c(field))
	}
	return strings.Join(columns, ", ")
}

func scanEndpoint(row interface{ Scan(dest ...any) error }) (endpointRow, error) {
	cells, ptrs := make([]any, 13), make([]any, 13)
	for i := range cells {
		ptrs[i] = &cells[i]
	}
	if err := row.Scan(ptrs...); err != nil {
		return endpointRow{}, err
	}
	return endpointRow{
		id: textOf(cells[0]), event: textOf(cells[1]), url: textOf(cells[2]),
		filter: rawJSONOf(cells[3]), description: textOf(cells[4]), owner: textOf(cells[5]),
		sealed: textOf(cells[6]), previousSealed: textOf(cells[7]), previousUntil: timeOf(cells[8]),
		disabledAt: timeOf(cells[9]), disabledReason: textOf(cells[10]),
		createdAt: timeOf(cells[11]), updatedAt: timeOf(cells[12]), createdText: cursorTime(cells[11]),
	}, nil
}

// endpoint reads the endpoint id names, as in may see it: its own, or anyone's
// to one who manages, unless the operation is the owner's alone. Every other
// is the 404 of one that does not exist, an MCP client's subscription too.
func (s *WebhookEndpoints) endpoint(ctx context.Context, q querier, in webhookScope, id string, ownerOnly, lock bool) (endpointRow, error) {
	key := rowIDOf(id)
	if key == "" {
		return endpointRow{}, webhookNotFound(ir.WebhookEndpointType)
	}
	t := s.subs
	inTenant, tenantArgs := t.where(in.tenant)
	query := "SELECT " + s.endpointColumns() + " FROM " + t.name + " WHERE " + t.c("id") + " = ? AND " + t.c("endpoint") + " = TRUE" + inTenant
	if lock {
		query += s.forUpdate()
	}
	row, err := scanEndpoint(s.queryRow(ctx, q, query, append([]any{key}, tenantArgs...)...))
	if errors.Is(err, sql.ErrNoRows) {
		return endpointRow{}, webhookNotFound(ir.WebhookEndpointType)
	}
	if err != nil {
		return endpointRow{}, fmt.Errorf("mcp: read the webhook endpoint: %w", err)
	}
	switch {
	case row.owner == in.owner:
		return row, nil
	case !in.manages:
		return endpointRow{}, webhookNotFound(ir.WebhookEndpointType)
	case ownerOnly:
		return endpointRow{}, webhookForbidden("Insufficient permissions", nil)
	}
	return row, nil
}

// view is row as in sees it.
func (s *WebhookEndpoints) view(in webhookScope, row endpointRow) WebhookEndpoint {
	out := WebhookEndpoint{
		ID: wireIDOf(row.id), Event: row.event, URL: row.url, Description: row.description,
		Owner: row.owner, Mine: row.owner == in.owner, Status: ir.WebhookEndpointActive,
		CreatedAt: row.createdAt, UpdatedAt: row.updatedAt,
	}
	if !emptyJSONObject(row.filter) {
		out.Filter = row.filter
	}
	if !out.Mine {
		out.URL = originOf(row.url)
	}
	if row.disabled() {
		out.Status, out.DisabledReason = ir.WebhookEndpointDisabled, row.disabledReason
		out.DisabledAt = &row.disabledAt
	}
	if row.previousUntil.After(s.clock()) {
		out.PreviousSecretUntil = &row.previousUntil
	}
	return out
}

// originOf is the scheme, host and port of a URL, which is all a manager sees
// of an endpoint's: its path and its query often hold a token.
func originOf(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return ""
	}
	return strings.ToLower(u.Scheme + "://" + u.Host)
}

// set writes args to the columns, by field, of the endpoint whose key is id.
func (s *WebhookEndpoints) set(ctx context.Context, q querier, in webhookScope, id string, columns []string, args []any) error {
	t := s.subs
	inTenant, tenantArgs := t.where(in.tenant)
	assignments := make([]string, len(columns))
	for i, column := range columns {
		assignments[i] = t.c(column) + " = ?"
	}
	if _, err := s.exec(ctx, q, "UPDATE "+t.name+" SET "+strings.Join(assignments, ", ")+" WHERE "+t.c("id")+" = ?"+inTenant, append(append(args, id), tenantArgs...)...); err != nil {
		return fmt.Errorf("mcp: write the webhook endpoint: %w", err)
	}
	return nil
}

// recorded is the callerSubject of ctx's caller, as events/subscribe writes
// it: the permissions an endpoint's deliveries are authorized with.
func (s *WebhookEndpoints) recorded(ctx context.Context) string {
	return string(marshal(s.subscriber(ctx, CallerOf(ctx))))
}

// newest is the log's newest seq, after which an endpoint begins.
func (s *WebhookEndpoints) newest(ctx context.Context, in webhookScope) (int64, error) {
	_, high, err := s.logBounds(ctx, s.log, in.tenant)
	if err != nil {
		return 0, fmt.Errorf("mcp: read the event log: %w", err)
	}
	return high, nil
}

// offered reports whether ctx's caller may register an endpoint for def's
// event: it has webhook delivery, and the caller may see it.
func (s *WebhookEndpoints) offered(ctx context.Context, def EventDefinition) bool {
	return slices.Contains(def.DeliveryModes, EventDeliveryWebhook) && s.authorizeEvent(ctx, CallerOf(ctx), def)
}

// definition is the API's event name.
func (s *WebhookEndpoints) definition(name string) (EventDefinition, bool) {
	i := slices.IndexFunc(s.defs, func(def EventDefinition) bool { return def.Name == name })
	if i < 0 {
		return EventDefinition{}, false
	}
	return s.defs[i], true
}

// ListWebhookEvents are the API's events with webhook delivery that the
// caller may see.
func (s *WebhookEndpoints) ListWebhookEvents(ctx context.Context) ([]WebhookEvent, error) {
	if _, err := s.scope(ctx); err != nil {
		return nil, err
	}
	out := []WebhookEvent{}
	for _, def := range s.defs {
		if !s.offered(ctx, def) {
			continue
		}
		event := WebhookEvent{Name: def.Name, Description: def.Description, PayloadSchema: def.PayloadSchema}
		if len(filterFields(def)) > 0 {
			event.FilterSchema = def.InputSchema
		}
		out = append(out, event)
	}
	return out, nil
}

// CreateWebhookEndpoint registers a URL for an event, as the caller: its
// deliveries begin with the next occurrence.
func (s *WebhookEndpoints) CreateWebhookEndpoint(ctx context.Context, input CreateWebhookEndpointInput) (WebhookEndpointSecret, error) {
	in, err := s.scope(ctx)
	if err != nil {
		return WebhookEndpointSecret{}, err
	}
	def, ok := s.definition(input.Event)
	if !ok || !s.offered(ctx, def) {
		return WebhookEndpointSecret{}, refuseInput("event", "reference", "names no event the caller may receive")
	}
	if err := s.checkURL(input.URL); err != nil {
		return WebhookEndpointSecret{}, err
	}
	filter, err := checkFilter(def, input.Filter)
	if err != nil {
		return WebhookEndpointSecret{}, err
	}
	secret, err := webhookSecret(input.Secret)
	if err != nil {
		return WebhookEndpointSecret{}, err
	}
	id := newRowID()
	sealed, err := s.seal(id, webhookSecretField, secret)
	if err != nil {
		return WebhookEndpointSecret{}, fmt.Errorf("mcp: seal the webhook secret: %w", err)
	}
	last, err := s.newest(ctx, in)
	if err != nil {
		return WebhookEndpointSecret{}, err
	}
	t, now := s.subs, s.clock()
	fields := []string{"id", "callerSubject", "eventName", "filterJson", "callbackUrl", "secret", "expiresAt", "lastSeq", "createdAt", "updatedAt", "endpoint", "owner", "description"}
	args := []any{id, s.recorded(ctx), def.Name, string(filter), input.URL, sealed, s.at(webhookEndpointEnd), last, s.at(now), s.at(now), true, in.owner, nullText(input.Description)}
	columns := make([]string, len(fields))
	for i, field := range fields {
		columns[i] = t.c(field)
	}
	if t.tenant != "" {
		columns, args = append(columns, t.tenant), append(args, in.tenant)
	}
	err = s.within(ctx, t.tenant != "", in.tenant, func(q querier) error {
		_, err := s.exec(ctx, q, "INSERT INTO "+t.name+" ("+strings.Join(columns, ", ")+") VALUES (?"+strings.Repeat(", ?", len(columns)-1)+")", args...)
		return err
	})
	if err != nil {
		return WebhookEndpointSecret{}, fmt.Errorf("mcp: write the webhook endpoint: %w", err)
	}
	return WebhookEndpointSecret{
		Endpoint: s.view(in, endpointRow{id: id, event: def.Name, url: input.URL, filter: filter, description: input.Description, owner: in.owner, createdAt: now, updatedAt: now}),
		Secret:   secret,
	}, nil
}

// ListWebhookEndpoints is a page of the caller's endpoints, newest first, or
// with all, a manager's, of everyone's.
func (s *WebhookEndpoints) ListWebhookEndpoints(ctx context.Context, all bool, page paging.Request) (paging.Page[WebhookEndpoint], error) {
	none := paging.Page[WebhookEndpoint]{}
	if all && !s.manages(ctx) {
		return none, webhookForbidden("Insufficient permissions", nil)
	}
	in, err := s.scope(ctx)
	if err != nil {
		return none, err
	}
	t := s.subs
	where, args := t.c("endpoint")+" = TRUE", []any{}
	if !all {
		where, args = where+" AND "+t.c("owner")+" = ?", append(args, in.owner)
	}
	var rows []endpointRow
	next, err := s.newestFirst(ctx, t, in, page, "endpoints", s.endpointColumns(), where, args, func(row *sql.Rows) (string, string, error) {
		read, err := scanEndpoint(row)
		rows = append(rows, read)
		return read.createdText, read.id, err
	})
	if err != nil {
		return none, err
	}
	out := paging.Page[WebhookEndpoint]{Items: []WebhookEndpoint{}, Next: next}
	for _, row := range rows[:min(len(rows), pageLimit(page))] {
		out.Items = append(out.Items, s.view(in, row))
	}
	return out, nil
}

// GetWebhookEndpoint is one endpoint, the caller's or, to a manager,
// anyone's.
func (s *WebhookEndpoints) GetWebhookEndpoint(ctx context.Context, endpointID string) (WebhookEndpoint, error) {
	in, err := s.scope(ctx)
	if err != nil {
		return WebhookEndpoint{}, err
	}
	row, err := s.read(ctx, in, endpointID, false)
	if err != nil {
		return WebhookEndpoint{}, err
	}
	return s.view(in, row), nil
}

// read is endpoint, outside a transaction of the operation's.
func (s *WebhookEndpoints) read(ctx context.Context, in webhookScope, id string, ownerOnly bool) (row endpointRow, err error) {
	err = s.within(ctx, s.subs.tenant != "", in.tenant, func(q querier) error {
		row, err = s.endpoint(ctx, q, in, id, ownerOnly, false)
		return err
	})
	return row, err
}

// change reads the endpoint id names, locks it, and has fn change it: the
// columns it returns are written, and the endpoint read again.
func (s *WebhookEndpoints) change(ctx context.Context, in webhookScope, id string, ownerOnly bool, fn func(q querier, row endpointRow) (columns []string, args []any, err error)) (WebhookEndpoint, error) {
	var row endpointRow
	err := s.inTransaction(ctx, in.tenant, func(q querier) error {
		before, err := s.endpoint(ctx, q, in, id, ownerOnly, true)
		if err != nil {
			return err
		}
		columns, args, err := fn(q, before)
		if err != nil {
			return err
		}
		row = before
		if len(columns) == 0 {
			return nil
		}
		if err := s.set(ctx, q, in, before.id, columns, args); err != nil {
			return err
		}
		row, err = s.endpoint(ctx, q, in, id, ownerOnly, false)
		return err
	})
	if err != nil {
		return WebhookEndpoint{}, err
	}
	return s.view(in, row), nil
}

// UpdateWebhookEndpoint changes the caller's endpoint's URL, filter or
// description, and records the caller's permissions again. Its event does not
// change, and a disabled one stays disabled.
func (s *WebhookEndpoints) UpdateWebhookEndpoint(ctx context.Context, endpointID string, input UpdateWebhookEndpointInput) (WebhookEndpoint, error) {
	in, err := s.scope(ctx)
	if err != nil {
		return WebhookEndpoint{}, err
	}
	return s.change(ctx, in, endpointID, true, func(_ querier, row endpointRow) ([]string, []any, error) {
		columns, args := []string{"callerSubject", "updatedAt"}, []any{s.recorded(ctx), s.at(s.clock())}
		if input.URL.Set {
			if input.URL.Null {
				return nil, nil, refuseInput("url", "required", "required field")
			}
			if err := s.checkURL(input.URL.Value); err != nil {
				return nil, nil, err
			}
			columns, args = append(columns, "callbackUrl"), append(args, input.URL.Value)
		}
		if input.Filter.Set {
			// An event the API no longer declares takes no filter.
			def, _ := s.definition(row.event)
			filter, err := checkFilter(def, input.Filter.Value)
			if err != nil {
				return nil, nil, err
			}
			columns, args = append(columns, "filterJson"), append(args, string(filter))
		}
		if input.Description.Set {
			columns, args = append(columns, "description"), append(args, nullText(input.Description.Value))
		}
		return columns, args, nil
	})
}

// DeleteWebhookEndpoint deletes an endpoint, the caller's or, to a manager,
// anyone's. The worker drops the deliveries that wait for it.
func (s *WebhookEndpoints) DeleteWebhookEndpoint(ctx context.Context, endpointID string) (bool, error) {
	in, err := s.scope(ctx)
	if err != nil {
		return false, err
	}
	err = s.inTransaction(ctx, in.tenant, func(q querier) error {
		row, err := s.endpoint(ctx, q, in, endpointID, false, true)
		if err != nil {
			return err
		}
		t := s.subs
		inTenant, tenantArgs := t.where(in.tenant)
		if _, err := s.exec(ctx, q, "DELETE FROM "+t.name+" WHERE "+t.c("id")+" = ?"+inTenant, append([]any{row.id}, tenantArgs...)...); err != nil {
			return fmt.Errorf("mcp: delete the webhook endpoint: %w", err)
		}
		return nil
	})
	return err == nil, err
}

// RotateWebhookEndpointSecret gives the caller's endpoint a new signing
// secret. The old one signs beside it for the overlap, so a receiver that
// knows either verifies a delivery meanwhile; rotating again within it drops
// the oldest.
func (s *WebhookEndpoints) RotateWebhookEndpointSecret(ctx context.Context, endpointID string, input RotateWebhookEndpointSecretInput) (WebhookEndpointSecret, error) {
	in, err := s.scope(ctx)
	if err != nil {
		return WebhookEndpointSecret{}, err
	}
	overlap := int64(ir.WebhookSecretDefaultOverlapSeconds)
	if input.OverlapSeconds != nil {
		overlap = *input.OverlapSeconds
	}
	var secret string
	endpoint, err := s.change(ctx, in, endpointID, true, func(_ querier, row endpointRow) ([]string, []any, error) {
		var err error
		if secret, err = webhookSecret(input.Secret); err != nil {
			return nil, nil, err
		}
		sealed, err := s.seal(row.id, webhookSecretField, secret)
		if err != nil {
			return nil, nil, fmt.Errorf("mcp: seal the webhook secret: %w", err)
		}
		now := s.clock()
		var previous, until any
		if overlap > 0 {
			old, err := s.open(row.id, webhookSecretField, row.sealed)
			if err != nil {
				return nil, nil, fmt.Errorf("mcp: open the webhook's signing secret: %w", err)
			}
			if previous, err = s.seal(row.id, webhookPreviousSecretField, old); err != nil {
				return nil, nil, fmt.Errorf("mcp: seal the webhook's previous secret: %w", err)
			}
			until = s.at(now.Add(time.Duration(overlap) * time.Second))
		}
		return []string{"secret", "previousSecret", "previousSecretUntil", "updatedAt"}, []any{sealed, previous, until, s.at(now)}, nil
	})
	if err != nil {
		return WebhookEndpointSecret{}, err
	}
	return WebhookEndpointSecret{Endpoint: endpoint, Secret: secret}, nil
}

// EnableWebhookEndpoint enables the caller's endpoint again and records the
// caller's permissions. What happened while it was disabled is not sent, and
// its deaths before count no more. Of an active one it records the
// permissions alone.
func (s *WebhookEndpoints) EnableWebhookEndpoint(ctx context.Context, endpointID string) (WebhookEndpoint, error) {
	in, err := s.scope(ctx)
	if err != nil {
		return WebhookEndpoint{}, err
	}
	last, err := s.newest(ctx, in)
	if err != nil {
		return WebhookEndpoint{}, err
	}
	return s.change(ctx, in, endpointID, true, func(_ querier, row endpointRow) ([]string, []any, error) {
		columns, args := []string{"callerSubject"}, []any{s.recorded(ctx)}
		if row.disabled() {
			columns = append(columns, "disabledAt", "disabledReason", "expiresAt", "lastSeq", "updatedAt")
			args = append(args, nil, nil, s.at(webhookEndpointEnd), last, s.at(s.clock()))
		}
		return columns, args, nil
	})
}

// DisableWebhookEndpoint stops an endpoint's deliveries, the caller's or, to a
// manager, anyone's, until its owner enables it. One disabled already keeps
// when and why it was.
func (s *WebhookEndpoints) DisableWebhookEndpoint(ctx context.Context, endpointID string) (WebhookEndpoint, error) {
	in, err := s.scope(ctx)
	if err != nil {
		return WebhookEndpoint{}, err
	}
	return s.change(ctx, in, endpointID, false, func(_ querier, row endpointRow) ([]string, []any, error) {
		if row.disabled() {
			return nil, nil, nil
		}
		reason := ir.WebhookEndpointDisabledByOwner
		if row.owner != in.owner {
			reason = ir.WebhookEndpointDisabledByManager
		}
		now := s.at(s.clock())
		return []string{"disabledAt", "disabledReason", "expiresAt", "updatedAt"}, []any{now, reason, now, now}, nil
	})
}

// TestWebhookEndpoint puts a test delivery on the queue for the caller's
// endpoint. It changes nothing of the endpoint, whatever becomes of it.
func (s *WebhookEndpoints) TestWebhookEndpoint(ctx context.Context, endpointID string) (WebhookDelivery, error) {
	in, err := s.scope(ctx)
	if err != nil {
		return WebhookDelivery{}, err
	}
	return s.enqueue(ctx, in, endpointID, func(_ querier, endpoint endpointRow) (deliveryRow, error) {
		if endpoint.disabled() {
			return deliveryRow{}, errWebhookEndpointDisabled()
		}
		eventID := newRowID()
		body := WebhookBody{SubscriptionID: wireIDOf(endpoint.id), EventOccurrence: EventOccurrence{
			EventID:   wireIDOf(eventID),
			Name:      ir.WebhookTestEvent,
			Timestamp: s.clock().Format(time.RFC3339Nano),
			Data:      map[string]any{},
			Cursor:    "0",
		}}
		return deliveryRow{eventID: eventID, event: ir.WebhookTestEvent, payload: marshal(body), cursor: "0"}, nil
	})
}

// enqueue puts the delivery fn returns on the queue for the caller's
// endpoint, and answers it as the queue holds it. A delivery fn returns with
// an id is on the queue already.
func (s *WebhookEndpoints) enqueue(ctx context.Context, in webhookScope, endpointID string, fn func(q querier, endpoint endpointRow) (deliveryRow, error)) (WebhookDelivery, error) {
	var out WebhookDelivery
	err := s.inTransaction(ctx, in.tenant, func(q querier) error {
		endpoint, err := s.endpoint(ctx, q, in, endpointID, true, false)
		if err != nil {
			return err
		}
		row, err := fn(q, endpoint)
		if err != nil {
			return err
		}
		id := row.id
		if id == "" {
			id = newRowID()
			insert, args := s.deliveries.enqueue(s.dialect, in.tenant, id, endpoint.id, row.eventID, row.event, string(row.payload), row.cursor)
			if _, err := s.exec(ctx, q, insert, args...); err != nil {
				return fmt.Errorf("mcp: enqueue a webhook delivery: %w", err)
			}
		}
		queued, err := s.delivery(ctx, q, in, endpoint.id, id, false)
		if err != nil {
			return err
		}
		out = queued.view()
		return nil
	})
	return out, err
}

func errWebhookEndpointDisabled() error {
	return webhookConflict("The webhook endpoint is disabled")
}

// deliveryRow is a delivery as the queue holds it.
type deliveryRow struct {
	id, endpoint, eventID, event string
	payload                      json.RawMessage
	cursor, state                string
	attempts                     int64
	dueAt, createdAt, updatedAt  time.Time
	lastError                    string
	// createdText is createdAt as a cursor holds it.
	createdText string
}

// webhookDeliveryStates are the states a WebhookDelivery answers, by the
// queue's.
var webhookDeliveryStates = map[string]string{
	ir.QueueStateReady:   ir.WebhookDeliveryWaiting,
	ir.QueueStateClaimed: ir.WebhookDeliverySending,
	ir.QueueStateDone:    ir.WebhookDeliveryDelivered,
	ir.QueueStateDead:    ir.WebhookDeliveryDead,
}

// deliveryColumns are what scanDelivery reads, in its order.
func (s *WebhookEndpoints) deliveryColumns() string {
	t := s.deliveries
	columns := []string{}
	for _, field := range []string{"id", "subscriptionId", "eventId"} {
		columns = append(columns, "CAST("+t.c(field)+" AS TEXT)")
	}
	for _, field := range []string{"eventName", "payloadJson", "cursor", "state", "attempts", "dueAt", "createdAt", "updatedAt", "lastError"} {
		columns = append(columns, t.c(field))
	}
	return strings.Join(columns, ", ")
}

func scanDelivery(row interface{ Scan(dest ...any) error }) (deliveryRow, error) {
	cells, ptrs := make([]any, 12), make([]any, 12)
	for i := range cells {
		ptrs[i] = &cells[i]
	}
	if err := row.Scan(ptrs...); err != nil {
		return deliveryRow{}, err
	}
	return deliveryRow{
		id: textOf(cells[0]), endpoint: textOf(cells[1]), eventID: textOf(cells[2]), event: textOf(cells[3]),
		payload: rawJSONOf(cells[4]), cursor: textOf(cells[5]), state: textOf(cells[6]), attempts: int64Of(cells[7]),
		dueAt: timeOf(cells[8]), createdAt: timeOf(cells[9]), updatedAt: timeOf(cells[10]), lastError: textOf(cells[11]),
		createdText: cursorTime(cells[9]),
	}, nil
}

// view is the delivery without its payload.
func (r deliveryRow) view() WebhookDelivery {
	out := WebhookDelivery{
		ID: wireIDOf(r.id), EndpointID: wireIDOf(r.endpoint), Event: r.event, EventID: wireIDOf(r.eventID),
		State: webhookDeliveryStates[r.state], Attempts: r.attempts, LastError: r.lastError,
		Test: r.event == ir.WebhookTestEvent, CreatedAt: r.createdAt, UpdatedAt: r.updatedAt,
	}
	if r.state == ir.QueueStateReady {
		out.NextAttemptAt = &r.dueAt
	}
	return out
}

// delivery reads the delivery id names of the endpoint, whose key is
// endpoint.
func (s *WebhookEndpoints) delivery(ctx context.Context, q querier, in webhookScope, endpoint, id string, lock bool) (deliveryRow, error) {
	key := rowIDOf(id)
	if key == "" {
		return deliveryRow{}, webhookNotFound(ir.WebhookDeliveryType)
	}
	t := s.deliveries
	inTenant, tenantArgs := t.where(in.tenant)
	query := "SELECT " + s.deliveryColumns() + " FROM " + t.name + " WHERE " + t.c("id") + " = ? AND " + t.c("subscriptionId") + " = ?" + inTenant
	if lock {
		query += s.forUpdate()
	}
	row, err := scanDelivery(s.queryRow(ctx, q, query, append([]any{key, endpoint}, tenantArgs...)...))
	if errors.Is(err, sql.ErrNoRows) {
		return deliveryRow{}, webhookNotFound(ir.WebhookDeliveryType)
	}
	if err != nil {
		return deliveryRow{}, fmt.Errorf("mcp: read the webhook delivery: %w", err)
	}
	return row, nil
}

// ListWebhookDeliveries is a page of an endpoint's deliveries, newest first,
// or with a state, of those in it. A delivered one stays as long as the queue
// retains it.
func (s *WebhookEndpoints) ListWebhookDeliveries(ctx context.Context, endpointID, state string, page paging.Request) (paging.Page[WebhookDelivery], error) {
	none := paging.Page[WebhookDelivery]{}
	in, err := s.scope(ctx)
	if err != nil {
		return none, err
	}
	endpoint, err := s.read(ctx, in, endpointID, false)
	if err != nil {
		return none, err
	}
	t := s.deliveries
	where, args := t.c("subscriptionId")+" = ?", []any{endpoint.id}
	if state != "" {
		queued := ""
		for held, answered := range webhookDeliveryStates {
			if answered == state {
				queued = held
			}
		}
		where, args = where+" AND "+t.c("state")+" = ?", append(args, queued)
	}
	var rows []deliveryRow
	next, err := s.newestFirst(ctx, t, in, page, "deliveries", s.deliveryColumns(), where, args, func(row *sql.Rows) (string, string, error) {
		read, err := scanDelivery(row)
		rows = append(rows, read)
		return read.createdText, read.id, err
	})
	if err != nil {
		return none, err
	}
	out := paging.Page[WebhookDelivery]{Items: []WebhookDelivery{}, Next: next}
	for _, row := range rows[:min(len(rows), pageLimit(page))] {
		out.Items = append(out.Items, row.view())
	}
	return out, nil
}

// GetWebhookDelivery is one delivery of an endpoint, to the endpoint's owner
// with its payload.
func (s *WebhookEndpoints) GetWebhookDelivery(ctx context.Context, endpointID, deliveryID string) (WebhookDelivery, error) {
	in, err := s.scope(ctx)
	if err != nil {
		return WebhookDelivery{}, err
	}
	endpoint, err := s.read(ctx, in, endpointID, false)
	if err != nil {
		return WebhookDelivery{}, err
	}
	var row deliveryRow
	err = s.within(ctx, s.deliveries.tenant != "", in.tenant, func(q querier) error {
		row, err = s.delivery(ctx, q, in, endpoint.id, deliveryID, false)
		return err
	})
	if err != nil {
		return WebhookDelivery{}, err
	}
	out := row.view()
	if endpoint.owner == in.owner {
		out.Payload = row.payload
	}
	return out, nil
}

// RedeliverWebhookDelivery sends a delivery of the caller's endpoint again,
// as it was recorded: a dead one is due at once with its attempts at zero,
// and a delivered one is copied as a new delivery with the same event id, so
// a receiver can tell that it had it.
func (s *WebhookEndpoints) RedeliverWebhookDelivery(ctx context.Context, endpointID, deliveryID string) (WebhookDelivery, error) {
	in, err := s.scope(ctx)
	if err != nil {
		return WebhookDelivery{}, err
	}
	return s.enqueue(ctx, in, endpointID, func(q querier, endpoint endpointRow) (deliveryRow, error) {
		row, err := s.delivery(ctx, q, in, endpoint.id, deliveryID, true)
		switch {
		case err != nil:
			return deliveryRow{}, err
		case endpoint.disabled():
			return deliveryRow{}, errWebhookEndpointDisabled()
		case row.state == ir.QueueStateReady:
			return deliveryRow{}, webhookConflict("The delivery is waiting to be sent")
		case row.state == ir.QueueStateClaimed:
			return deliveryRow{}, webhookConflict("The delivery is being sent")
		case row.state == ir.QueueStateDone:
			return deliveryRow{eventID: row.eventID, event: row.event, payload: row.payload, cursor: row.cursor}, nil
		}
		t, now := s.deliveries, databaseNow(s.dialect)
		inTenant, tenantArgs := t.where(in.tenant)
		if _, err := s.exec(ctx, q, "UPDATE "+t.name+" SET "+t.c("state")+" = ?, "+t.c("attempts")+" = 0, "+t.c("dueAt")+" = "+now+", "+t.c("claimToken")+" = NULL, "+t.c("claimExpiresAt")+" = NULL, "+t.c("updatedAt")+" = "+now+" WHERE "+t.c("id")+" = ?"+inTenant,
			append([]any{ir.QueueStateReady, row.id}, tenantArgs...)...); err != nil {
			return deliveryRow{}, fmt.Errorf("mcp: send the webhook delivery again: %w", err)
		}
		return row, nil
	})
}

// databaseNow is the time of the database's clock, which stamps what a queue
// holds, as its columns' defaults write it.
func databaseNow(d Dialect) string {
	if d == SQLite {
		return "strftime('%Y-%m-%dT%H:%M:%fZ', 'now')"
	}
	return "CURRENT_TIMESTAMP"
}

// webhookCursor is the position of a list's last row: which list, when the
// row was created and its key.
type webhookCursor struct {
	List string `json:"l"`
	At   string `json:"at"`
	ID   string `json:"id"`
}

// pageLimit is how many rows page asks for, within the operations' limits.
func pageLimit(page paging.Request) int {
	if page.Limit < 1 {
		return ir.WebhookEndpointDefaultLimit
	}
	return min(page.Limit, ir.WebhookEndpointMaxLimit)
}

// newestFirst reads the rows of t where holds, newest first by when they were
// created and then by key, after page's cursor: up to one more than the page
// takes, each through scan, which returns when it was created, as cursorTime
// has it, and its key. It returns the next page's cursor, nil after the last.
// list names the operation, whose cursors no other takes.
func (s *WebhookEndpoints) newestFirst(ctx context.Context, t sqlTable, in webhookScope, page paging.Request, list, columns, where string, args []any, scan func(row *sql.Rows) (at, id string, err error)) (*string, error) {
	limit := pageLimit(page)
	inTenant, tenantArgs := t.where(in.tenant)
	where, args = where+inTenant, append(args, tenantArgs...)
	if page.Cursor != "" {
		var after webhookCursor
		if err := paging.DecodeCursor(page.Cursor, &after); err != nil {
			return nil, err
		}
		at := parseTimeText(after.At)
		if after.List != list || at.IsZero() || rowIDOf(after.ID) == "" {
			return nil, paging.RefusedCursor()
		}
		// The time as the column holds it: to the microsecond on Postgres,
		// the text itself on SQLite.
		var bound any = at
		if s.dialect == SQLite {
			bound = after.At
		}
		where += " AND (" + t.c("createdAt") + ", " + t.c("id") + ") < (" + castIn(s.dialect, "?", "TIMESTAMPTZ") + ", " + castIn(s.dialect, "?", "UUID") + ")"
		args = append(args, bound, rowIDOf(after.ID))
	}
	var last webhookCursor
	read := 0
	err := s.within(ctx, t.tenant != "", in.tenant, func(q querier) error {
		rows, err := s.query(ctx, q, "SELECT "+columns+" FROM "+t.name+" WHERE "+where+" ORDER BY "+t.c("createdAt")+" DESC, "+t.c("id")+" DESC LIMIT "+fmt.Sprint(limit+1), args...)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			at, id, err := scan(rows)
			if err != nil {
				return err
			}
			if read++; read == limit {
				last = webhookCursor{List: list, At: at, ID: id}
			}
		}
		return rows.Err()
	})
	if err != nil {
		return nil, fmt.Errorf("mcp: list the webhook %s: %w", list, err)
	}
	if read <= limit {
		return nil, nil
	}
	next, err := paging.EncodeCursor(last)
	if err != nil {
		return nil, err
	}
	return &next, nil
}

// cursorTime is a time cell as a cursor holds it: the text SQLite stores, and
// every digit of Postgres's.
func cursorTime(cell any) string {
	if t, ok := cell.(time.Time); ok {
		return t.UTC().Format(time.RFC3339Nano)
	}
	return textOf(cell)
}

// checkURL holds a URL to the webhook policy, as events/subscribe holds a
// callback URL; a refusal is named as the policy names it.
func (s *WebhookEndpoints) checkURL(raw string) error {
	_, err := s.policy.CheckURL(raw)
	var refusal *WebhookRefusal
	if errors.As(err, &refusal) {
		return refuseInput("url", refusal.Reason, refusal.Message)
	}
	return err
}

// filterFields are the members a filter of def's event may have, which are
// the arguments events/subscribe takes.
func filterFields(def EventDefinition) map[string]json.RawMessage {
	var schema struct {
		Properties map[string]json.RawMessage `json:"properties"`
	}
	if len(def.InputSchema) == 0 || json.Unmarshal(def.InputSchema, &schema) != nil {
		return nil
	}
	return schema.Properties
}

// checkFilter is a filter as its row holds it: an object of members def's
// event takes, the empty one for none.
func checkFilter(def EventDefinition, filter json.RawMessage) (json.RawMessage, error) {
	if len(filter) == 0 || isJSONNull(filter) {
		return json.RawMessage("{}"), nil
	}
	var members map[string]json.RawMessage
	if json.Unmarshal(filter, &members) != nil {
		return nil, refuseInput("filter", "type", "must be an object")
	}
	fields, errs := filterFields(def), validate.NewValidationErrors()
	for member := range members {
		if _, ok := fields[member]; !ok {
			errs.AddFieldError("filter."+member, "unknown", "unknown field")
		}
	}
	if errs.HasErrors() {
		return nil, &WebhookInputError{Refusal: bodyargs.Mismatch("validation failed", errs)}
	}
	return filter, nil
}

// webhookSecret is the signing secret given, checked as events/subscribe
// checks one and as the signer reads it, or a new one.
func webhookSecret(given *string) (string, error) {
	if given == nil {
		key := make([]byte, webhookSecretBytes)
		if _, err := rand.Read(key); err != nil {
			return "", fmt.Errorf("mcp: make a webhook secret: %w", err)
		}
		return webhookSecretPrefix + base64.StdEncoding.EncodeToString(key), nil
	}
	if len(*given) < minWebhookSecret {
		return "", refuseInput("secret", "minLength", fmt.Sprintf("must be at least %d characters", minWebhookSecret))
	}
	if _, err := decodeStandardWebhookSecret(*given); err != nil {
		return "", refuseInput("secret", "format", webhookSecretPrefix+" must be followed by base64")
	}
	return *given, nil
}

// nullText is text as a parameter: null for none.
func nullText(text string) any {
	if text == "" {
		return nil
	}
	return text
}

func isJSONNull(data []byte) bool { return bytes.Equal(bytes.TrimSpace(data), []byte("null")) }

// emptyJSONObject reports whether data is no filter: none, null or {}.
func emptyJSONObject(data []byte) bool {
	var members map[string]json.RawMessage
	return len(data) == 0 || (json.Unmarshal(data, &members) == nil && len(members) == 0)
}

// rawJSONOf is a JSON cell as it is held, so that a number of it keeps its
// digits; nil for null.
func rawJSONOf(cell any) json.RawMessage {
	switch v := cell.(type) {
	case nil:
		return nil
	case []byte:
		return bytes.Clone(v)
	}
	if text := textOf(cell); text != "" {
		return json.RawMessage(text)
	}
	return nil
}
