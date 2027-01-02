package mcp

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/parable-work/superschematic/runtime/http/go/session"
)

// A durable event set (SEP-3415) over the tables of @mcpEvents("log") and,
// for webhook delivery, @mcpEvents("subscriptions") (#1106). Publish
// appends an occurrence to the log under the next seq, which is the
// occurrence's cursor: on Postgres under a transaction-scoped advisory
// lock, so occurrences commit in seq order and a reader that saw seq n saw
// every seq below it, and with a NOTIFY on EventsNotifyChannel, whose
// payload is the seq's text, so every replica's events/stream wakes. A
// poll or a stream reads the log past its cursor, keeping to the
// occurrences the caller may see (AuthorizeSubject, by the row the
// occurrence is of) and its filter arguments. The log keeps an event's
// occurrences for its retention, and the last occurrence always, so seq
// never goes back; a cursor older than the oldest occurrence kept is
// reported truncated. events/subscribe writes the caller's webhook
// subscription, its signing secret sealed (SealSecret).

// DefaultEventRetention is how long the log keeps an occurrence when the
// event names no retention.
const DefaultEventRetention = 24 * time.Hour

// EventTables names the tables of @mcpEvents("log") and
// @mcpEvents("subscriptions") and their columns, by field; a field the
// maps do not name is its snake_case. Subscriptions is empty when the
// database declares no webhook backing. The build writes them in the API
// package (MCPEventTables).
type EventTables struct {
	Log                 string
	LogColumns          map[string]string
	Subscriptions       string
	SubscriptionColumns map[string]string
	// SubscriptionType is the subscriptions class's name, which a sealed
	// secret's envelope is bound to.
	SubscriptionType string
	// Deliveries is the table of @queue() @mcpEvents("deliveries"), which
	// the bridge enqueues a webhook's deliveries on (EventBridge); empty
	// when the database declares none.
	Deliveries      string
	DeliveryColumns map[string]string
	// LogTenant, SubscriptionTenant and DeliveryTenant are the tenant
	// column of each table tenancy scopes, empty for a table of the
	// deployment (#1166). Every statement on a tenant's table names the
	// tenant: a write writes it and a read, an update or a delete keeps
	// to it.
	LogTenant          string
	SubscriptionTenant string
	DeliveryTenant     string
	// Endpoints reports that the subscriptions table also holds the webhook
	// endpoints another system registers over REST
	// (@mcpEvents("subscriptions", { endpoints: true }), #821), in the
	// columns that says it has. Without it no statement names one.
	Endpoints bool
}

// logTable, subscriptionTable and deliveryTable are the tables as the
// stores and the bridge write their statements over.
func (t EventTables) logTable() sqlTable {
	return newSQLTable(t.Log, t.LogColumns, "id", "seq", "eventId", "name", "subjectTable", "subjectKey", "payloadJson", "createdAt").scopedBy(t.LogTenant)
}

func (t EventTables) subscriptionTable() sqlTable {
	fields := subscriptionFields
	if t.Endpoints {
		fields = slices.Concat(subscriptionFields, endpointFields)
	}
	return newSQLTable(t.Subscriptions, t.SubscriptionColumns, fields...).scopedBy(t.SubscriptionTenant)
}

// clientsOnly is the condition that keeps a statement on the subscriptions
// table s to an MCP client's subscriptions, leading " AND "; none for a
// table that holds nothing else. events/subscribe and events/unsubscribe
// leave a webhook endpoint alone (#821): a disabled one, whose expiresAt has
// passed, stays its owner's to enable.
func (t EventTables) clientsOnly(s sqlTable) string {
	if !t.Endpoints {
		return ""
	}
	return " AND " + s.c("endpoint") + " = FALSE"
}

func (t EventTables) deliveryTable() sqlTable {
	return newSQLTable(t.Deliveries, t.DeliveryColumns, deliveryFields...).scopedBy(t.DeliveryTenant)
}

// SQLEventStoreOptions configure a SQLEventStore.
type SQLEventStoreOptions struct {
	Dialect     Dialect
	Tables      EventTables
	Definitions []EventDefinition
	// Retention is how long the log keeps each event's occurrences, by
	// name; DefaultEventRetention for one it does not name.
	Retention map[string]time.Duration
	// MaxRetainedEvents caps the occurrences the log keeps; 0 caps none.
	MaxRetainedEvents int
	// WebhookMaxTTL caps an events/subscribe TTL, by event name;
	// DefaultEventWebhookMaxTTL for one it does not name.
	WebhookMaxTTL map[string]time.Duration
	// WebhookPolicy is what events/subscribe checks a callback URL
	// against (LoadWebhookPolicy reads it from the environment); the
	// default policy unless set. AllowInsecureLocalhost adds to it.
	WebhookPolicy          *WebhookPolicy
	AllowInsecureLocalhost bool
	// Subscriber is who a webhook subscription is for, which its row
	// records (callerSubject) and the bridge authorizes each delivery
	// against (EventBridge); EventSubscriberOf unless set.
	Subscriber func(ctx context.Context, caller string) EventSubscriber
	// Now is the store's clock; time.Now unless set.
	Now func() time.Time
	// AuthorizeEvent reports whether the caller may see the event at all:
	// events/list offers it, and the other methods refuse it as unknown
	// otherwise. Every event unless set.
	AuthorizeEvent func(ctx context.Context, caller string, def EventDefinition) bool
	// AuthorizeSubject reports whether the caller may see an occurrence of
	// the row subjectKey of subjectTable, checked again on every read.
	// Unless it is set, every caller the event admits sees an occurrence
	// that names no row (subjectTable empty), and none sees one that does.
	AuthorizeSubject func(ctx context.Context, caller, subjectTable, subjectKey string) bool
	// MatchFilter reports whether an occurrence's data matches a read's
	// arguments; each argument equals the data's member of its name unless
	// set.
	MatchFilter func(args map[string]any, data any) bool
	// SealSecret seals a webhook signing secret for the subscription row
	// whose key, hyphenated, is row, as its Encrypted column holds it.
	// events/subscribe refuses without it.
	SealSecret func(row, secret string) (string, error)
	// Wake registers listener to be called when another replica, or a
	// writer other than Publish, appends to the log: a Postgres LISTEN on
	// EventsNotifyChannel, or SQLite's commit hook. It returns the
	// function that unregisters it. Publish wakes this replica's streams
	// itself.
	Wake func(listener func()) (stop func())
	// StreamPoll is how often a stream reads the log again with no wake;
	// DefaultEventStreamPoll unless set.
	StreamPoll time.Duration
}

// EventAccess is who may see an event: a caller the endpoint
// authenticated when RequiresAuth, whose permissions satisfy Permissions as
// a route's do.
type EventAccess struct {
	RequiresAuth bool
	Permissions  []string
	// Permits are the permission steps the event's route would run, the
	// auth provider's (as Mount.Permits holds a tool's): the caller sees
	// the event when each lets the endpoint's request through. With none,
	// the caller's roles must cover Permissions by the request's matcher
	// (session.RequirePermissions).
	Permits []func(http.Handler) http.Handler
}

// AuthorizeEventsBy is SQLEventStoreOptions.AuthorizeEvent over each
// event's access, by name, as the endpoint's request (RequestOf) shows the
// caller: an event it does not name every caller sees. Off a Mount, with no
// request, an event that needs permissions is refused.
func AuthorizeEventsBy(access map[string]EventAccess) func(ctx context.Context, caller string, def EventDefinition) bool {
	return func(ctx context.Context, _ string, def EventDefinition) bool {
		rule, ok := access[def.Name]
		if !ok {
			return true
		}
		if (rule.RequiresAuth || len(rule.Permissions) > 0) && session.GetPrincipalID(ctx) == "" {
			return false
		}
		return rule.permitted(ctx)
	}
}

// permitted reports whether the caller of ctx holds what rule asks for,
// whoever it is: each of Permits lets the request (RequestOf) through, or,
// with none, the caller's roles cover Permissions.
func (rule EventAccess) permitted(ctx context.Context) bool {
	if len(rule.Permits) > 0 {
		r := RequestOf(ctx)
		if r == nil {
			return false
		}
		for _, permit := range rule.Permits {
			reached := false
			permit(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { reached = true })).ServeHTTP(discard{}, r.WithContext(ctx))
			if !reached {
				return false
			}
		}
		return true
	}
	if len(rule.Permissions) == 0 {
		return true
	}
	matcher := session.GetMatcher(ctx)
	if matcher == nil {
		matcher = session.AnyRoleCoversAny
	}
	return matcher(session.GetRoles(ctx), rule.Permissions)
}

type requestKey struct{}

// ContextWithRequest is ctx carrying r, the request an endpoint serves,
// which Mount's handler gives the task and event sets it calls.
func ContextWithRequest(ctx context.Context, r *http.Request) context.Context {
	return context.WithValue(ctx, requestKey{}, r)
}

// RequestOf is the endpoint request ctx carries (ContextWithRequest), or
// nil.
func RequestOf(ctx context.Context) *http.Request {
	r, _ := ctx.Value(requestKey{}).(*http.Request)
	return r
}

// ParseEventDefinitions reads the event table the build writes in the API
// package (mcpEvents).
func ParseEventDefinitions(table string) ([]EventDefinition, error) {
	var defs []EventDefinition
	if err := json.Unmarshal([]byte(table), &defs); err != nil {
		return nil, fmt.Errorf("mcp: the event table: %w", err)
	}
	return defs, nil
}

// DefaultEventStreamPoll is how often an events/stream reads the log when
// nothing woke it.
const DefaultEventStreamPoll = 15 * time.Second

// minWebhookSecret is how long a webhook's signing secret is at least.
const minWebhookSecret = 16

// eventPage is how many occurrences a read takes at a time.
const eventPage = 200

// SQLEventStore is a durable EventSet over a Postgres or SQLite database.
type SQLEventStore struct {
	sqlStore
	log              sqlTable
	appender         eventLog
	subscriptions    *sqlTable
	clientsOnly      string
	subscriptionType string
	order            []string
	defs             map[string]EventDefinition
	retention        map[string]time.Duration
	maxRetained      int
	webhookMaxTTL    map[string]time.Duration
	webhookPolicy    WebhookPolicy
	authorizeEvent   func(ctx context.Context, caller string, def EventDefinition) bool
	authorizeSubject func(ctx context.Context, caller, subjectTable, subjectKey string) bool
	matchFilter      func(args map[string]any, data any) bool
	sealSecret       func(row, secret string) (string, error)
	subscriber       func(ctx context.Context, caller string) EventSubscriber
	streamPoll       time.Duration
	stopWake         func()

	mu        sync.Mutex
	listeners map[int]chan struct{}
	nextID    int
}

// NewSQLEventStore is the durable event set over db.
func NewSQLEventStore(db *sql.DB, opts SQLEventStoreOptions) (*SQLEventStore, error) {
	if db == nil {
		return nil, fmt.Errorf("mcp: the event store has no database")
	}
	if opts.Tables.Log == "" {
		return nil, fmt.Errorf("mcp: the event store needs the table of @mcpEvents(\"log\")")
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	s := &SQLEventStore{
		sqlStore:         sqlStore{db: db, dialect: opts.Dialect, now: now},
		log:              opts.Tables.logTable(),
		subscriptionType: opts.Tables.SubscriptionType,
		defs:             map[string]EventDefinition{},
		retention:        opts.Retention,
		maxRetained:      opts.MaxRetainedEvents,
		webhookMaxTTL:    opts.WebhookMaxTTL,
		authorizeEvent:   opts.AuthorizeEvent,
		authorizeSubject: opts.AuthorizeSubject,
		matchFilter:      opts.MatchFilter,
		sealSecret:       opts.SealSecret,
		subscriber:       opts.Subscriber,
		streamPoll:       opts.StreamPoll,
		listeners:        map[int]chan struct{}{},
	}
	if opts.Tables.Subscriptions != "" {
		t := opts.Tables.subscriptionTable()
		s.subscriptions, s.clientsOnly = &t, opts.Tables.clientsOnly(t)
	}
	if s.authorizeEvent == nil {
		s.authorizeEvent = func(context.Context, string, EventDefinition) bool { return true }
	}
	if s.matchFilter == nil {
		s.matchFilter = defaultEventFilterMatch
	}
	if s.streamPoll <= 0 {
		s.streamPoll = DefaultEventStreamPoll
	}
	for _, def := range opts.Definitions {
		if _, ok := s.defs[def.Name]; !ok {
			s.order = append(s.order, def.Name)
		}
		s.defs[def.Name] = def
	}
	if opts.WebhookPolicy != nil {
		s.webhookPolicy = *opts.WebhookPolicy
	}
	s.webhookPolicy.AllowInsecureLocalhost = s.webhookPolicy.AllowInsecureLocalhost || opts.AllowInsecureLocalhost
	if s.subscriber == nil {
		s.subscriber = EventSubscriberOf
	}
	s.appender = eventLog{table: s.log, order: s.order, retention: s.retention, maxRetained: s.maxRetained}
	if opts.Wake != nil {
		s.stopWake = opts.Wake(s.wakeAll)
	}
	return s, nil
}

// Close stops listening for other writers' appends.
func (s *SQLEventStore) Close() {
	if s.stopWake != nil {
		s.stopWake()
	}
}

// DeliveryModes implements EventSet.
func (s *SQLEventStore) DeliveryModes() []string {
	present := map[string]bool{}
	for _, def := range s.defs {
		for _, m := range def.DeliveryModes {
			present[m] = true
		}
	}
	var out []string
	for _, m := range []string{EventDeliveryPoll, EventDeliveryPush, EventDeliveryWebhook} {
		if present[m] {
			out = append(out, m)
		}
	}
	return out
}

// List implements EventSet.
func (s *SQLEventStore) List(ctx context.Context, caller string) ([]EventDefinition, error) {
	out := make([]EventDefinition, 0, len(s.order))
	for _, name := range s.order {
		if def := s.defs[name]; s.authorizeEvent(ctx, caller, def) {
			out = append(out, def)
		}
	}
	return out, nil
}

func (s *SQLEventStore) require(ctx context.Context, caller, name, mode string) (EventDefinition, error) {
	def, ok := s.defs[name]
	if !ok || !s.authorizeEvent(ctx, caller, def) {
		return EventDefinition{}, &EventError{Code: invalidParams, Message: fmt.Sprintf("Unknown event: %q", name)}
	}
	if !slices.Contains(def.DeliveryModes, mode) {
		return EventDefinition{}, &EventError{Code: invalidParams, Message: fmt.Sprintf("Event %q does not support delivery mode %q", name, mode)}
	}
	return def, nil
}

// PublishRequest is an occurrence Publish appends.
type PublishRequest struct {
	Name string
	Data any
	// EventID is the upstream event's id, a UUID, or text that names one
	// (EventRowID); a new one when empty.
	EventID string
	// Timestamp is when the event occurred, RFC 3339; now when empty.
	Timestamp string
	// SubjectTable and SubjectKey are the row the occurrence is of, which
	// AuthorizeSubject checks each reader against.
	SubjectTable string
	SubjectKey   string
}

// Publish appends an occurrence to the log under the next seq and wakes
// every stream, on every replica: on a log tenancy scopes, in the tenant
// of ctx, and refused with none (ErrNoTenant). An occurrence whose event id the log
// already holds under its name is not appended again: Publish returns the
// one there, its cursor the seq it was appended under.
func (s *SQLEventStore) Publish(ctx context.Context, req PublishRequest) (EventOccurrence, error) {
	now := s.clock()
	at := now
	if req.Timestamp != "" {
		if parsed := parseTimeText(req.Timestamp); !parsed.IsZero() {
			at = parsed.Truncate(time.Millisecond)
		}
	}
	tenant, err := s.log.tenantOf(ctx)
	if err != nil {
		return EventOccurrence{}, err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return EventOccurrence{}, err
	}
	defer rollback(tx)
	if s.log.tenant != "" && s.dialect == Postgres {
		if err := setTenant(ctx, tx, tenant); err != nil {
			return EventOccurrence{}, err
		}
	}
	eventID := req.EventID
	if eventID == "" {
		eventID = newRowID()
	}
	r := txRunner{s: s.sqlStore, tx: tx}
	if err := s.appender.lock(ctx, r, tenant); err != nil {
		return EventOccurrence{}, err
	}
	n, appended, err := s.appender.append(ctx, r, now, logEntry{tenant: tenant, name: req.Name, eventID: eventID, subjectTable: req.SubjectTable, subjectKey: req.SubjectKey, data: req.Data, at: at})
	if err != nil {
		return EventOccurrence{}, err
	}
	if err := tx.Commit(); err != nil {
		return EventOccurrence{}, err
	}
	if appended {
		s.wakeAll()
	}
	return EventOccurrence{
		EventID:   wireIDOf(EventRowID(eventID)),
		Name:      req.Name,
		Timestamp: at.Format(time.RFC3339Nano),
		Data:      req.Data,
		Cursor:    strconv.FormatInt(n, 10),
	}, nil
}

// bounds are the log's lowest and highest seq, of tenant's occurrences
// on a log tenancy scopes; 0, 0 for an empty log.
func (s *SQLEventStore) bounds(ctx context.Context, tenant string) (low, high int64, err error) {
	return s.logBounds(ctx, s.log, tenant)
}

// logBounds are the lowest and highest seq of the log t, as bounds reads
// them.
func (s sqlStore) logBounds(ctx context.Context, t sqlTable, tenant string) (low, high int64, err error) {
	var lo, hi any
	where, args := "", []any(nil)
	if t.tenant != "" {
		where, args = " WHERE "+t.tenant+" = ?", []any{tenant}
	}
	err = s.within(ctx, t.tenant != "", tenant, func(q querier) error {
		return s.queryRow(ctx, q, "SELECT MIN("+t.c("seq")+"), MAX("+t.c("seq")+") FROM "+t.name+where, args...).Scan(&lo, &hi)
	})
	if err != nil {
		return 0, 0, err
	}
	return int64Of(lo), int64Of(hi), nil
}

// storedOccurrence is a log row a read took.
type storedOccurrence struct {
	seq                      int64
	eventID, name            string
	subjectTable, subjectKey string
	data                     any
	createdAt                time.Time
}

// page reads up to eventPage occurrences of name past after, to through,
// of tenant's on a log tenancy scopes.
func (s *SQLEventStore) page(ctx context.Context, tenant, name string, after, through int64) ([]storedOccurrence, error) {
	t := s.log
	inTenant, tenantArgs := t.where(tenant)
	var out []storedOccurrence
	err := s.within(ctx, t.tenant != "", tenant, func(q querier) error {
		out = nil
		rows, err := s.query(ctx, q, "SELECT "+t.c("seq")+", "+t.c("eventId")+", "+t.c("name")+", "+t.c("subjectTable")+", "+t.c("subjectKey")+", "+t.c("payloadJson")+", "+t.c("createdAt")+" FROM "+t.name+" WHERE "+t.c("name")+" = ? AND "+t.c("seq")+" > ? AND "+t.c("seq")+" <= ?"+inTenant+" ORDER BY "+t.c("seq")+" LIMIT "+strconv.Itoa(eventPage),
			append([]any{name, after, through}, tenantArgs...)...)
		if err != nil {
			return fmt.Errorf("mcp: read the event log: %w", err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var seq, eventID, evName, table, key, payload, created any
			if err := rows.Scan(&seq, &eventID, &evName, &table, &key, &payload, &created); err != nil {
				return err
			}
			data, err := jsonOf(payload)
			if err != nil {
				return err
			}
			out = append(out, storedOccurrence{seq: int64Of(seq), eventID: textOf(eventID), name: textOf(evName), subjectTable: textOf(table), subjectKey: textOf(key), data: data, createdAt: timeOf(created)})
		}
		return rows.Err()
	})
	return out, err
}

type eventSubject struct{ table, key string }

// visible reports whether caller may read o with args. A poll can reuse
// one decision per subject across SQL pages. Streams pass nil to recheck
// permissions for every delivery.
func (s *SQLEventStore) visible(ctx context.Context, caller string, args map[string]any, o storedOccurrence, decisions map[eventSubject]bool) bool {
	switch {
	case s.authorizeSubject != nil:
		subject := eventSubject{o.subjectTable, o.subjectKey}
		allowed, checked := decisions[subject]
		if !checked {
			allowed = s.authorizeSubject(ctx, caller, o.subjectTable, o.subjectKey)
			if decisions != nil {
				decisions[subject] = allowed
			}
		}
		if !allowed {
			return false
		}
	case o.subjectTable != "":
		return false
	}
	return s.matchFilter(args, o.data)
}

func (o storedOccurrence) occurrence() EventOccurrence {
	return EventOccurrence{
		EventID:   wireIDOf(o.eventID),
		Name:      o.name,
		Timestamp: o.createdAt.Format(time.RFC3339Nano),
		Data:      o.data,
		Cursor:    strconv.FormatInt(o.seq, 10),
	}
}

// Poll implements EventSet.
func (s *SQLEventStore) Poll(ctx context.Context, caller string, req EventPollRequest) (EventPollResult, error) {
	if _, err := s.require(ctx, caller, req.Name, EventDeliveryPoll); err != nil {
		return EventPollResult{}, err
	}
	tenant, err := s.log.tenantOf(ctx)
	if err != nil {
		return EventPollResult{}, err
	}
	low, high, err := s.bounds(ctx, tenant)
	if err != nil {
		return EventPollResult{}, err
	}
	if req.Cursor == nil {
		return EventPollResult{Events: []EventOccurrence{}, Cursor: strconv.FormatInt(high, 10)}, nil
	}
	after, err := parseEventCursor(*req.Cursor)
	if err != nil {
		return EventPollResult{}, err
	}
	truncated := high > 0 && after > 0 && after < low-1
	limit := eventPollLimit(req.Limit)
	// Bound the work and the decision map even if every row is hidden.
	// Never advance over the unexamined tail of a partially consumed page.
	decisions := make(map[eventSubject]bool)
	result := EventPollResult{Events: []EventOccurrence{}, Truncated: truncated}
	for scanned := 0; after < high; {
		page, err := s.page(ctx, tenant, req.Name, after, high)
		if err != nil {
			return EventPollResult{}, err
		}
		for _, o := range page {
			after = o.seq
			scanned++
			if s.visible(ctx, caller, req.Arguments, o, decisions) {
				occ := o.occurrence()
				occ.Truncated = truncated && len(result.Events) == 0
				result.Events = append(result.Events, occ)
			}
			if len(result.Events) >= limit || scanned >= maxEventPollLimit {
				result.Cursor = strconv.FormatInt(after, 10)
				return result, nil
			}
		}
		if len(page) < eventPage {
			break
		}
	}
	result.Cursor = strconv.FormatInt(max(after, high), 10)
	return result, nil
}

// Stream implements EventSet: the occurrences past req.Cursor, then each
// new one as it is appended, until ctx ends or emit fails.
func (s *SQLEventStore) Stream(ctx context.Context, caller string, req EventStreamRequest, emit func(EventOccurrence) error) (string, error) {
	if _, err := s.require(ctx, caller, req.Name, EventDeliveryPush); err != nil {
		return "", err
	}
	// A stream keeps to the tenant its request resolved (#1166).
	tenant, err := s.log.tenantOf(ctx)
	if err != nil {
		return "", err
	}
	woken, stop := s.listen()
	defer stop()
	_, high, err := s.bounds(ctx, tenant)
	if err != nil {
		return "", err
	}
	last := high
	if req.Cursor != nil {
		if last, err = parseEventCursor(*req.Cursor); err != nil {
			return "", err
		}
	}
	timer := time.NewTimer(s.streamPoll)
	defer timer.Stop()
	for {
		_, high, err := s.bounds(ctx, tenant)
		if err != nil {
			if ctx.Err() != nil {
				return strconv.FormatInt(last, 10), nil
			}
			return strconv.FormatInt(last, 10), err
		}
		for last < high {
			page, err := s.page(ctx, tenant, req.Name, last, high)
			if err != nil {
				if ctx.Err() != nil {
					return strconv.FormatInt(last, 10), nil
				}
				return strconv.FormatInt(last, 10), err
			}
			for _, o := range page {
				if ctx.Err() != nil {
					return strconv.FormatInt(last, 10), nil
				}
				last = o.seq
				if !s.visible(ctx, caller, req.Arguments, o, nil) {
					continue
				}
				if err := emit(o.occurrence()); err != nil {
					return strconv.FormatInt(last, 10), err
				}
			}
			if len(page) < eventPage {
				last = max(last, high)
			}
		}
		if !timer.Stop() {
			select {
			case <-timer.C:
			default:
			}
		}
		timer.Reset(s.streamPoll)
		select {
		case <-ctx.Done():
			return strconv.FormatInt(last, 10), nil
		case <-woken:
		case <-timer.C:
		}
	}
}

// listen is a channel a wake signals, and the function that closes it.
func (s *SQLEventStore) listen() (<-chan struct{}, func()) {
	ch := make(chan struct{}, 1)
	s.mu.Lock()
	id := s.nextID
	s.nextID++
	s.listeners[id] = ch
	s.mu.Unlock()
	return ch, func() {
		s.mu.Lock()
		delete(s.listeners, id)
		s.mu.Unlock()
	}
}

// wakeAll signals every stream of this replica to read the log again.
func (s *SQLEventStore) wakeAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, ch := range s.listeners {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

// Subscribe implements EventSet: the caller's webhook subscription, its
// callback URL checked against the webhook policy and its secret sealed,
// for the TTL asked, capped at the event's maximum. Its callerSubject
// records the subscriber (EventSubscriber), whom the bridge authorizes
// each delivery against.
func (s *SQLEventStore) Subscribe(ctx context.Context, caller string, req EventSubscribeRequest) (EventSubscribeResult, error) {
	if _, err := s.require(ctx, caller, req.Name, EventDeliveryWebhook); err != nil {
		return EventSubscribeResult{}, err
	}
	if s.subscriptions == nil {
		return EventSubscribeResult{}, &EventError{Code: internalError, Message: "Webhook subscriptions need a table that declares @mcpEvents(\"subscriptions\")"}
	}
	if s.sealSecret == nil {
		return EventSubscribeResult{}, &EventError{Code: internalError, Message: "Webhook subscriptions need the database's field keys, which seal their signing secrets"}
	}
	if _, err := ValidateWebhookCallbackURLWithPolicy(req.CallbackURL, s.webhookPolicy); err != nil {
		return EventSubscribeResult{}, err
	}
	if len(req.Secret) < minWebhookSecret {
		return EventSubscribeResult{}, &EventError{Code: invalidParams, Message: "Webhook signing secret must be at least 16 characters"}
	}
	maxTTL := s.webhookMaxTTL[req.Name]
	if maxTTL <= 0 {
		maxTTL = DefaultEventWebhookMaxTTL
	}
	maxSec := int(maxTTL / time.Second)
	ttl := req.TTLSeconds
	if ttl == 0 {
		ttl = maxSec
	}
	if ttl < 60 {
		return EventSubscribeResult{}, &EventError{Code: invalidParams, Message: "ttlSeconds must be an integer >= 60"}
	}
	ttl = min(ttl, maxSec)
	now := s.clock()
	expires := now.Add(time.Duration(ttl) * time.Second)
	id := newRowID()
	sealed, err := s.sealSecret(id, req.Secret)
	if err != nil {
		return EventSubscribeResult{}, fmt.Errorf("mcp: seal the webhook secret: %w", err)
	}
	// A subscription is the subscriber's tenant's, the request's (#1166).
	t := *s.subscriptions
	tenant, err := t.tenantOf(ctx)
	if err != nil {
		return EventSubscribeResult{}, err
	}
	logTenant, err := s.log.tenantOf(ctx)
	if err != nil {
		return EventSubscribeResult{}, err
	}
	_, high, err := s.bounds(ctx, logTenant)
	if err != nil {
		return EventSubscribeResult{}, err
	}
	var filter any
	if len(req.Arguments) > 0 {
		filter = jsonArg(req.Arguments)
	}
	inTenant, tenantArgs := t.where(tenant)
	columns, values, args := "", "", []any{}
	if t.tenant != "" {
		columns, values, args = t.tenant+", ", "?, ", []any{tenant}
	}
	args = append(args, id, string(marshal(s.subscriber(ctx, caller))), req.Name, filter, req.CallbackURL, sealed, s.at(expires), high, s.at(now), s.at(now))
	err = s.within(ctx, t.tenant != "", tenant, func(q querier) error {
		if _, err := s.exec(ctx, q, "DELETE FROM "+t.name+" WHERE "+t.c("expiresAt")+" <= ?"+s.clientsOnly+inTenant, append([]any{s.at(now)}, tenantArgs...)...); err != nil {
			return err
		}
		if _, err := s.exec(ctx, q, "INSERT INTO "+t.name+" ("+columns+t.c("id")+", "+t.c("callerSubject")+", "+t.c("eventName")+", "+t.c("filterJson")+", "+t.c("callbackUrl")+", "+t.c("secret")+", "+t.c("expiresAt")+", "+t.c("lastSeq")+", "+t.c("createdAt")+", "+t.c("updatedAt")+") VALUES ("+values+"?, ?, ?, ?, ?, ?, ?, ?, ?, ?)", args...); err != nil {
			return fmt.Errorf("mcp: write the webhook subscription: %w", err)
		}
		return nil
	})
	if err != nil {
		return EventSubscribeResult{}, err
	}
	return EventSubscribeResult{
		SubscriptionID: wireIDOf(id),
		ExpiresAt:      expires.Format(time.RFC3339Nano),
		Cursor:         strconv.FormatInt(high, 10),
	}, nil
}

// Unsubscribe implements EventSet: the caller's own subscription only, of
// the request's tenant on a table tenancy scopes. A webhook endpoint
// registered over REST is none, its owner's own included (#821).
func (s *SQLEventStore) Unsubscribe(ctx context.Context, caller, subscriptionID string) (EventUnsubscribeResult, error) {
	id := rowIDOf(subscriptionID)
	if s.subscriptions == nil || id == "" {
		return EventUnsubscribeResult{Unsubscribed: false}, nil
	}
	t := *s.subscriptions
	tenant, err := t.tenantOf(ctx)
	if err != nil {
		return EventUnsubscribeResult{}, err
	}
	inTenant, tenantArgs := t.where(tenant)
	var n int64
	err = s.within(ctx, t.tenant != "", tenant, func(q querier) error {
		var recorded any
		err := s.queryRow(ctx, q, "SELECT "+t.c("callerSubject")+" FROM "+t.name+" WHERE "+t.c("id")+" = ?"+s.clientsOnly+inTenant, append([]any{id}, tenantArgs...)...).Scan(&recorded)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		if subscriberOf(textOf(recorded)).Caller != caller {
			return nil
		}
		n, err = s.exec(ctx, q, "DELETE FROM "+t.name+" WHERE "+t.c("id")+" = ?"+inTenant, append([]any{id}, tenantArgs...)...)
		return err
	})
	if err != nil {
		return EventUnsubscribeResult{}, err
	}
	return EventUnsubscribeResult{Unsubscribed: n > 0}, nil
}

var _ EventSet = (*SQLEventStore)(nil)
