package mcp

import (
	"context"
	"database/sql"
	"encoding/json"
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
	WebhookMaxTTL          map[string]time.Duration
	AllowInsecureLocalhost bool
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

// eventPage is how many occurrences a read takes at a time.
const eventPage = 200

// SQLEventStore is a durable EventSet over a Postgres or SQLite database.
type SQLEventStore struct {
	sqlStore
	log              sqlTable
	subscriptions    *sqlTable
	subscriptionType string
	order            []string
	defs             map[string]EventDefinition
	retention        map[string]time.Duration
	maxRetained      int
	webhookMaxTTL    map[string]time.Duration
	allowInsecure    bool
	authorizeEvent   func(ctx context.Context, caller string, def EventDefinition) bool
	authorizeSubject func(ctx context.Context, caller, subjectTable, subjectKey string) bool
	matchFilter      func(args map[string]any, data any) bool
	sealSecret       func(row, secret string) (string, error)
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
		log:              newSQLTable(opts.Tables.Log, opts.Tables.LogColumns, "id", "seq", "eventId", "name", "subjectTable", "subjectKey", "payloadJson", "createdAt"),
		subscriptionType: opts.Tables.SubscriptionType,
		defs:             map[string]EventDefinition{},
		retention:        opts.Retention,
		maxRetained:      opts.MaxRetainedEvents,
		webhookMaxTTL:    opts.WebhookMaxTTL,
		allowInsecure:    opts.AllowInsecureLocalhost,
		authorizeEvent:   opts.AuthorizeEvent,
		authorizeSubject: opts.AuthorizeSubject,
		matchFilter:      opts.MatchFilter,
		sealSecret:       opts.SealSecret,
		streamPoll:       opts.StreamPoll,
		listeners:        map[int]chan struct{}{},
	}
	if opts.Tables.Subscriptions != "" {
		t := newSQLTable(opts.Tables.Subscriptions, opts.Tables.SubscriptionColumns, "id", "callerSubject", "eventName", "filterJson", "callbackUrl", "secret", "expiresAt", "lastSeq", "createdAt", "updatedAt")
		s.subscriptions = &t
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
// every stream, on every replica.
func (s *SQLEventStore) Publish(ctx context.Context, req PublishRequest) (EventOccurrence, error) {
	now := s.clock()
	at := now
	if req.Timestamp != "" {
		if parsed := parseTimeText(req.Timestamp); !parsed.IsZero() {
			at = parsed.Truncate(time.Millisecond)
		}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return EventOccurrence{}, err
	}
	defer rollback(tx)
	if s.dialect == Postgres {
		if _, err := tx.ExecContext(ctx, "SELECT pg_advisory_xact_lock(hashtextextended($1, 0))", EventsNotifyChannel+":"+s.log.name); err != nil {
			return EventOccurrence{}, fmt.Errorf("mcp: lock the event log: %w", err)
		}
	}
	t := s.log
	eventID := EventRowID(req.EventID)
	var seq any
	err = s.queryRow(ctx, tx, "INSERT INTO "+t.name+" ("+t.c("id")+", "+t.c("seq")+", "+t.c("eventId")+", "+t.c("name")+", "+t.c("subjectTable")+", "+t.c("subjectKey")+", "+t.c("payloadJson")+", "+t.c("createdAt")+") SELECT "+s.cast("?", "UUID")+", COALESCE(MAX("+t.c("seq")+"), 0) + 1, "+s.cast("?", "UUID")+", "+s.cast("?", "TEXT")+", "+s.cast("?", "TEXT")+", "+s.cast("?", "TEXT")+", "+s.cast("?", "JSONB")+", "+s.cast("?", "TIMESTAMPTZ")+" FROM "+t.name+" RETURNING "+t.c("seq"),
		newRowID(), eventID, req.Name, req.SubjectTable, req.SubjectKey, jsonArg(req.Data), s.at(at)).Scan(&seq)
	if err != nil {
		return EventOccurrence{}, fmt.Errorf("mcp: append to the event log: %w", err)
	}
	n := int64Of(seq)
	if err := s.retain(ctx, tx, now, n); err != nil {
		return EventOccurrence{}, err
	}
	if s.dialect == Postgres {
		if _, err := tx.ExecContext(ctx, "SELECT pg_notify($1, $2)", EventsNotifyChannel, strconv.FormatInt(n, 10)); err != nil {
			return EventOccurrence{}, err
		}
	}
	if err := tx.Commit(); err != nil {
		return EventOccurrence{}, err
	}
	s.wakeAll()
	return EventOccurrence{
		EventID:   wireIDOf(eventID),
		Name:      req.Name,
		Timestamp: at.Format(time.RFC3339Nano),
		Data:      req.Data,
		Cursor:    strconv.FormatInt(n, 10),
	}, nil
}

// retain deletes the occurrences past their event's retention and past
// MaxRetainedEvents, keeping last, the seq just appended, always.
func (s *SQLEventStore) retain(ctx context.Context, tx *sql.Tx, now time.Time, last int64) error {
	t := s.log
	for _, name := range s.order {
		keep := s.retention[name]
		if keep <= 0 {
			keep = DefaultEventRetention
		}
		if _, err := s.exec(ctx, tx, "DELETE FROM "+t.name+" WHERE "+t.c("name")+" = ? AND "+t.c("createdAt")+" < ? AND "+t.c("seq")+" < ?", name, s.at(now.Add(-keep)), last); err != nil {
			return fmt.Errorf("mcp: retain the event log: %w", err)
		}
	}
	if s.maxRetained > 0 {
		if _, err := s.exec(ctx, tx, "DELETE FROM "+t.name+" WHERE "+t.c("seq")+" <= ?", last-int64(s.maxRetained)); err != nil {
			return fmt.Errorf("mcp: retain the event log: %w", err)
		}
	}
	return nil
}

// bounds are the log's lowest and highest seq; 0, 0 for an empty log.
func (s *SQLEventStore) bounds(ctx context.Context) (low, high int64, err error) {
	t := s.log
	var lo, hi any
	if err := s.queryRow(ctx, s.db, "SELECT MIN("+t.c("seq")+"), MAX("+t.c("seq")+") FROM "+t.name).Scan(&lo, &hi); err != nil {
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

// page reads up to eventPage occurrences of name past after, to through.
func (s *SQLEventStore) page(ctx context.Context, name string, after, through int64) ([]storedOccurrence, error) {
	t := s.log
	rows, err := s.query(ctx, s.db, "SELECT "+t.c("seq")+", "+t.c("eventId")+", "+t.c("name")+", "+t.c("subjectTable")+", "+t.c("subjectKey")+", "+t.c("payloadJson")+", "+t.c("createdAt")+" FROM "+t.name+" WHERE "+t.c("name")+" = ? AND "+t.c("seq")+" > ? AND "+t.c("seq")+" <= ? ORDER BY "+t.c("seq")+" LIMIT "+strconv.Itoa(eventPage),
		name, after, through)
	if err != nil {
		return nil, fmt.Errorf("mcp: read the event log: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []storedOccurrence
	for rows.Next() {
		var seq, eventID, evName, table, key, payload, created any
		if err := rows.Scan(&seq, &eventID, &evName, &table, &key, &payload, &created); err != nil {
			return nil, err
		}
		data, err := jsonOf(payload)
		if err != nil {
			return nil, err
		}
		out = append(out, storedOccurrence{seq: int64Of(seq), eventID: textOf(eventID), name: textOf(evName), subjectTable: textOf(table), subjectKey: textOf(key), data: data, createdAt: timeOf(created)})
	}
	return out, rows.Err()
}

// visible reports whether caller may read o with args.
func (s *SQLEventStore) visible(ctx context.Context, caller string, args map[string]any, o storedOccurrence) bool {
	switch {
	case s.authorizeSubject != nil:
		if !s.authorizeSubject(ctx, caller, o.subjectTable, o.subjectKey) {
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
	low, high, err := s.bounds(ctx)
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
	limit := req.Limit
	if limit <= 0 {
		limit = 100
	}
	matched := []EventOccurrence{}
	for from := after; len(matched) < limit; {
		page, err := s.page(ctx, req.Name, from, high)
		if err != nil {
			return EventPollResult{}, err
		}
		for _, o := range page {
			from = o.seq
			if !s.visible(ctx, caller, req.Arguments, o) {
				continue
			}
			occ := o.occurrence()
			occ.Truncated = truncated && len(matched) == 0
			matched = append(matched, occ)
			if len(matched) >= limit {
				break
			}
		}
		if len(page) < eventPage {
			break
		}
	}
	cursor := strconv.FormatInt(max(after, high), 10)
	if len(matched) > 0 {
		cursor = matched[len(matched)-1].Cursor
	}
	return EventPollResult{Events: matched, Cursor: cursor, Truncated: truncated}, nil
}

// Stream implements EventSet: the occurrences past req.Cursor, then each
// new one as it is appended, until ctx ends or emit fails.
func (s *SQLEventStore) Stream(ctx context.Context, caller string, req EventStreamRequest, emit func(EventOccurrence) error) (string, error) {
	if _, err := s.require(ctx, caller, req.Name, EventDeliveryPush); err != nil {
		return "", err
	}
	woken, stop := s.listen()
	defer stop()
	_, high, err := s.bounds(ctx)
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
		_, high, err := s.bounds(ctx)
		if err != nil {
			if ctx.Err() != nil {
				return strconv.FormatInt(last, 10), nil
			}
			return strconv.FormatInt(last, 10), err
		}
		for last < high {
			page, err := s.page(ctx, req.Name, last, high)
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
				if !s.visible(ctx, caller, req.Arguments, o) {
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
// callback URL checked against SSRF and its secret sealed, for the TTL
// asked, capped at the event's maximum.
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
	if _, err := ValidateWebhookCallbackURL(req.CallbackURL, s.allowInsecure); err != nil {
		return EventSubscribeResult{}, err
	}
	if len(req.Secret) < 16 {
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
	t := *s.subscriptions
	if _, err := s.exec(ctx, s.db, "DELETE FROM "+t.name+" WHERE "+t.c("expiresAt")+" <= ?", s.at(now)); err != nil {
		return EventSubscribeResult{}, err
	}
	_, high, err := s.bounds(ctx)
	if err != nil {
		return EventSubscribeResult{}, err
	}
	var filter any
	if len(req.Arguments) > 0 {
		filter = jsonArg(req.Arguments)
	}
	if _, err := s.exec(ctx, s.db, "INSERT INTO "+t.name+" ("+t.c("id")+", "+t.c("callerSubject")+", "+t.c("eventName")+", "+t.c("filterJson")+", "+t.c("callbackUrl")+", "+t.c("secret")+", "+t.c("expiresAt")+", "+t.c("lastSeq")+", "+t.c("createdAt")+", "+t.c("updatedAt")+") VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
		id, caller, req.Name, filter, req.CallbackURL, sealed, s.at(expires), high, s.at(now), s.at(now)); err != nil {
		return EventSubscribeResult{}, fmt.Errorf("mcp: write the webhook subscription: %w", err)
	}
	return EventSubscribeResult{
		SubscriptionID: wireIDOf(id),
		ExpiresAt:      expires.Format(time.RFC3339Nano),
		Cursor:         strconv.FormatInt(high, 10),
	}, nil
}

// Unsubscribe implements EventSet: the caller's own subscription only.
func (s *SQLEventStore) Unsubscribe(ctx context.Context, caller, subscriptionID string) (EventUnsubscribeResult, error) {
	id := rowIDOf(subscriptionID)
	if s.subscriptions == nil || id == "" {
		return EventUnsubscribeResult{Unsubscribed: false}, nil
	}
	t := *s.subscriptions
	n, err := s.exec(ctx, s.db, "DELETE FROM "+t.name+" WHERE "+t.c("id")+" = ? AND "+t.c("callerSubject")+" = ?", id, caller)
	if err != nil {
		return EventUnsubscribeResult{}, err
	}
	return EventUnsubscribeResult{Unsubscribed: n > 0}, nil
}

var _ EventSet = (*SQLEventStore)(nil)
