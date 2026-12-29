package mcp

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/parable-work/superschematic/runtime/http/go/identity"
	"github.com/parable-work/superschematic/runtime/http/go/session"
	"github.com/parable-work/superschematic/runtime/schema/go/access"
	"github.com/parable-work/superschematic/runtime/schema/go/notifications"
)

// The bridge of a database's @event into @mcpEvents("log") (#1106): an
// MCP event an @mcpEvents(Table) set declares with @mcpEvent({ event })
// is an occurrence of the table's @event of that kind. The notifier routes
// every event a write raises from its dispatch queue, the outbox the write
// enqueued it on in its own transaction, and in the route's transaction
// hands it to Bridge (notify.Options.Events): Bridge reads the event's
// row as the system, projects it into each MCP event's data, and appends
// an occurrence of each to the log whose subject is the row, so a reader
// sees it only while it reads the row (SQLEventStoreOptions.
// AuthorizeSubject). A route that runs again, after a failure, appends
// nothing twice: each occurrence's event id is named by the event's id and
// the MCP event's name. On Postgres the append notifies every replica's
// streams (EventsNotifyChannel).
//
// An event that offers webhook delivery fans out in the same transaction:
// each subscription to it that has not expired, whose subscriber may see
// the event and reads its row, and whose filter the data matches, gets a
// delivery on @queue() @mcpEvents("deliveries"), which the deliveries
// worker POSTs (WebhookDeliveries).

// EventSource is a database @event an MCP event bridges: the MCP event's
// name, the event's table (its type's name) and kind, and the projection
// of the table's row into the MCP event's data.
type EventSource struct {
	Name  string
	Table string
	Kind  string
	// Project is the occurrence's data from the row's JSON, as the
	// system reads it; the row's JSON unless set.
	Project func(record map[string]any) (any, error)
}

// BridgedEvent is an event the notifier routes: its id, its row's table
// and key, its kind, and when it was raised.
type BridgedEvent struct {
	ID    string
	Table string
	Key   string
	Kind  string
	At    time.Time
}

// EventBridgeOptions configure an EventBridge.
type EventBridgeOptions struct {
	// Tables are the log's, the subscriptions' and the deliveries'.
	// Without the subscriptions and the deliveries, nothing fans out.
	Tables      EventTables
	Definitions []EventDefinition
	Sources     []EventSource
	// Access is each event's access, by name, as a route's: a caller the
	// endpoint authenticated, whose permissions cover Permissions. A
	// subscription to an event it names is delivered only to a subscriber
	// that passes. Permits are the request's, and do not apply.
	Access map[string]EventAccess
	// UserRoles reports whether the database holds its users' roles
	// (UserRoleGrant and UserRole), which narrow a user's subscription to
	// the permissions the user holds now.
	UserRoles bool
	// Retention and MaxRetainedEvents are the event store's.
	Retention         map[string]time.Duration
	MaxRetainedEvents int
	// MatchFilter is the event store's.
	MatchFilter func(args map[string]any, data any) bool
	// Now is the bridge's clock; time.Now unless set.
	Now func() time.Time
}

// EventBridge appends a database's events to the MCP event log and fans
// them out to their webhook subscriptions.
type EventBridge struct {
	log         eventLog
	subs        *sqlTable
	deliveries  *sqlTable
	defs        map[string]EventDefinition
	sources     map[[2]string][]EventSource
	access      map[string]EventAccess
	userRoles   bool
	matchFilter func(args map[string]any, data any) bool
	now         func() time.Time
}

// NewEventBridge is the bridge opts configure.
func NewEventBridge(opts EventBridgeOptions) (*EventBridge, error) {
	if opts.Tables.Log == "" {
		return nil, fmt.Errorf("mcp: the event bridge needs the table of @mcpEvents(\"log\")")
	}
	b := &EventBridge{
		defs:        map[string]EventDefinition{},
		sources:     map[[2]string][]EventSource{},
		access:      opts.Access,
		userRoles:   opts.UserRoles,
		matchFilter: opts.MatchFilter,
		now:         opts.Now,
	}
	var order []string
	for _, def := range opts.Definitions {
		if _, ok := b.defs[def.Name]; !ok {
			order = append(order, def.Name)
		}
		b.defs[def.Name] = def
	}
	for _, src := range opts.Sources {
		if _, ok := b.defs[src.Name]; !ok {
			return nil, fmt.Errorf("mcp: the event bridge's source %s names no event", src.Name)
		}
		key := [2]string{src.Table, src.Kind}
		b.sources[key] = append(b.sources[key], src)
	}
	b.log = eventLog{
		table:       opts.Tables.logTable(),
		order:       order,
		retention:   opts.Retention,
		maxRetained: opts.MaxRetainedEvents,
	}
	if opts.Tables.Subscriptions != "" && opts.Tables.Deliveries != "" {
		subs, deliveries := opts.Tables.subscriptionTable(), opts.Tables.deliveryTable()
		b.subs, b.deliveries = &subs, &deliveries
	}
	if b.matchFilter == nil {
		b.matchFilter = defaultEventFilterMatch
	}
	if b.now == nil {
		b.now = time.Now
	}
	return b, nil
}

// subscriptionFields and deliveryFields are the fields of
// @mcpEvents("subscriptions") and @queue() @mcpEvents("deliveries") the
// bridge, the deliveries worker and the webhook endpoints read and write,
// and endpointFields those the subscriptions have beside them when they hold
// webhook endpoints (#821).
var (
	subscriptionFields = []string{"id", "callerSubject", "eventName", "filterJson", "callbackUrl", "secret", "expiresAt", "lastSeq", "createdAt", "updatedAt"}
	endpointFields     = []string{"endpoint", "owner", "description", "disabledAt", "disabledReason", "previousSecret", "previousSecretUntil"}
	deliveryFields     = []string{"id", "subscriptionId", "eventId", "eventName", "payloadJson", "cursor", "state", "attempts", "dueAt", "lastError", "claimToken", "claimExpiresAt", "createdAt", "updatedAt"}
)

// Bridges reports whether the bridge takes events of kind on table.
func (b *EventBridge) Bridges(table, kind string) bool {
	return len(b.sources[[2]string{table, kind}]) > 0
}

// Bridge appends event to the log as each MCP event of its table and kind,
// through h, in h's transaction, and fans each out to its webhook
// subscriptions. An event of no MCP event's, or whose row is gone, is
// none. On tables tenancy scopes the occurrence, the subscriptions it
// reaches and its deliveries are the tenant's of ctx, the routing
// transaction's, which the notifier restores from the message it routes
// (#1166); with none the event is refused (ErrNoTenant).
func (b *EventBridge) Bridge(ctx context.Context, h notifications.Host, event BridgedEvent) error {
	sources := b.sources[[2]string{event.Table, event.Kind}]
	if len(sources) == 0 || event.Key == "" {
		return nil
	}
	record, found, err := h.Record(h.System(ctx), event.Table, event.Key)
	if err != nil {
		return fmt.Errorf("mcp: read the row of event %s: %w", event.Kind, err)
	}
	if !found {
		return nil
	}
	now := b.now().UTC().Truncate(time.Millisecond)
	at := event.At
	if at.IsZero() {
		at = now
	}
	tenant, err := b.tenantOf(ctx)
	if err != nil {
		return err
	}
	r := hostRunner{h: h}
	restore, err := b.scope(ctx, r, tenant)
	if err != nil {
		return err
	}
	if err := b.log.lock(ctx, r, tenant); err != nil {
		return err
	}
	for _, src := range sources {
		var data any = record
		if src.Project != nil {
			if data, err = src.Project(record); err != nil {
				return fmt.Errorf("mcp: the data of event %s: %w", src.Name, err)
			}
		}
		// One occurrence of each MCP event per database event, whose id
		// names both.
		eventID := EventRowID(event.ID + "/" + src.Name)
		if err := b.occur(ctx, h, r, tenant, src.Name, event, eventID, data, at, now); err != nil {
			return err
		}
	}
	return restore()
}

// occur appends an occurrence of the MCP event name to the log, of event's
// row, under eventID and with data, and enqueues its webhook deliveries;
// nothing when the log holds eventID under name.
func (b *EventBridge) occur(ctx context.Context, h notifications.Host, r logRunner, tenant, name string, event BridgedEvent, eventID string, data any, at, now time.Time) error {
	seq, appended, err := b.log.append(ctx, r, now, logEntry{tenant: tenant, name: name, eventID: eventID, subjectTable: event.Table, subjectKey: event.Key, data: data, at: at})
	if err != nil || !appended {
		return err
	}
	def := b.defs[name]
	if b.subs == nil || !slices.Contains(def.DeliveryModes, EventDeliveryWebhook) {
		return nil
	}
	occurrence := EventOccurrence{
		EventID:   wireIDOf(eventID),
		Name:      name,
		Timestamp: at.UTC().Truncate(time.Millisecond).Format(time.RFC3339Nano),
		Data:      data,
		Cursor:    strconv.FormatInt(seq, 10),
	}
	return b.fanOut(ctx, h, r, tenant, def, event, occurrence, eventID, now)
}

// tenantOf is the tenant the bridge's statements name: the tenant of ctx
// when any of its tables is a tenant's, ErrNoTenant with none; "" when
// none is.
func (b *EventBridge) tenantOf(ctx context.Context) (string, error) {
	tables := []sqlTable{b.log.table}
	if b.subs != nil {
		tables = append(tables, *b.subs, *b.deliveries)
	}
	for _, t := range tables {
		if t.tenant != "" {
			return t.tenantOf(ctx)
		}
	}
	return "", nil
}

// scope sets tenant for the rest of the routing transaction on Postgres,
// for row-level security, and is the function that sets back what it was;
// nothing on SQLite or with no tenant.
func (b *EventBridge) scope(ctx context.Context, r logRunner, tenant string) (restore func() error, err error) {
	none := func() error { return nil }
	if tenant == "" || r.dialectOf() != Postgres {
		return none, nil
	}
	was, _, err := value(ctx, r, "SELECT COALESCE(current_setting('app.tenant_id', true), '') AS v")
	if err != nil {
		return nil, fmt.Errorf("mcp: read the routing transaction's tenant: %w", err)
	}
	if textOf(was) == tenant {
		return none, nil
	}
	set := func(id string) error {
		if _, err := r.exec(ctx, "SELECT set_config('app.tenant_id', ?, true)", id); err != nil {
			return fmt.Errorf("mcp: set the tenant: %w", err)
		}
		return nil
	}
	if err := set(tenant); err != nil {
		return nil, err
	}
	return func() error { return set(textOf(was)) }, nil
}

// WebhookBody is what a delivery POSTs: the occurrence, as events/poll
// returns one, and the subscription it is delivered to.
type WebhookBody struct {
	SubscriptionID string `json:"subscriptionId"`
	EventOccurrence
}

// fanOut enqueues a delivery of occurrence to each subscription to def's
// event that has not expired, whose subscriber may see it and reads its
// row, and whose filter its data matches.
func (b *EventBridge) fanOut(ctx context.Context, h notifications.Host, r logRunner, tenant string, def EventDefinition, event BridgedEvent, occurrence EventOccurrence, eventID string, now time.Time) error {
	t, d, q := *b.subs, r.dialectOf(), *b.deliveries
	// Only the subscriptions of the occurrence's tenant (#1166).
	inTenant, tenantArgs := t.where(tenant)
	rows, err := r.rows(ctx, "SELECT CAST("+t.c("id")+" AS TEXT) AS id, "+t.c("callerSubject")+" AS caller, "+t.c("filterJson")+" AS filter FROM "+t.name+" WHERE "+t.c("eventName")+" = ? AND "+t.c("expiresAt")+" > ?"+inTenant+" ORDER BY "+t.c("createdAt"),
		append([]any{def.Name, atIn(d, now)}, tenantArgs...)...)
	if err != nil {
		return fmt.Errorf("mcp: read the webhook subscriptions: %w", err)
	}
	for _, row := range rows {
		sub := subscriberOf(textOf(row["caller"]))
		ok, err := b.permits(ctx, h, def, sub)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		reads, err := b.reads(ctx, h, sub, event.Table, event.Key)
		if err != nil {
			return err
		}
		if !reads {
			continue
		}
		filter, err := jsonOf(row["filter"])
		if err != nil {
			continue
		}
		args, _ := filter.(map[string]any)
		if !b.matchFilter(args, occurrence.Data) {
			continue
		}
		subscription := textOf(row["id"])
		body := WebhookBody{SubscriptionID: wireIDOf(subscription), EventOccurrence: occurrence}
		insert, insertArgs := q.enqueue(d, tenant, newRowID(), subscription, eventID, def.Name, jsonArg(body), occurrence.Cursor)
		if _, err := r.exec(ctx, insert, insertArgs...); err != nil {
			return fmt.Errorf("mcp: enqueue a webhook delivery: %w", err)
		}
	}
	return nil
}

// enqueue is the statement, with its arguments, that puts a delivery on the
// deliveries queue q: due now, by the database's clock.
func (q sqlTable) enqueue(d Dialect, tenant, id, subscription, eventID, eventName string, payload any, cursor string) (string, []any) {
	columns, values, args := "", "", []any{}
	if q.tenant != "" {
		columns, values, args = q.tenant+", ", castIn(d, "?", "UUID")+", ", []any{tenant}
	}
	return "INSERT INTO " + q.name + " (" + columns + q.c("id") + ", " + q.c("subscriptionId") + ", " + q.c("eventId") + ", " + q.c("eventName") + ", " + q.c("payloadJson") + ", " + q.c("cursor") + ") VALUES (" + values + castIn(d, "?", "UUID") + ", " + castIn(d, "?", "UUID") + ", " + castIn(d, "?", "UUID") + ", ?, " + castIn(d, "?", "JSONB") + ", ?)",
		append(args, id, subscription, eventID, eventName, payload, cursor)
}

// permits reports whether sub may see def's event: the permissions it
// subscribed with, narrowed to those a user holds now where the database
// holds its roles, cover the event's, as a route's check covers them.
func (b *EventBridge) permits(ctx context.Context, h notifications.Host, def EventDefinition, sub EventSubscriber) (bool, error) {
	rule, ok := b.access[def.Name]
	if !ok {
		return true, nil
	}
	if (rule.RequiresAuth || len(rule.Permissions) > 0) && sub.Subject == "" {
		return false, nil
	}
	if len(rule.Permissions) == 0 {
		return true, nil
	}
	held := sub.Permissions
	if b.userRoles && (sub.Kind == "" || sub.Kind == string(access.KindUser)) {
		current, err := h.Permissions(ctx, sub.Subject)
		if err != nil {
			return false, fmt.Errorf("mcp: the permissions of a webhook subscriber: %w", err)
		}
		narrowed := identity.NarrowPermissions(current, held)
		for _, p := range identity.NarrowPermissions(held, current) {
			if !slices.Contains(narrowed, p) {
				narrowed = append(narrowed, p)
			}
		}
		held = narrowed
	}
	return session.AnyRoleCoversAny([]session.Role{{Name: "subscription", Permissions: held}}, rule.Permissions), nil
}

// reads reports whether sub reads the row key of table, through its
// table's repository as the subscriber: a user by its subject, a party or
// an agent run through the grants it holds now, the anonymous caller as
// one; in the teams it is in now, read as a request's team authenticator
// reads a caller's (session.TeamAuthenticator) at each fan-out, so a
// fan-out reads a row as the same principal a poll does (#1167). The
// teams are read in the routing transaction, through h: the generated
// ORM's host of a database with a @teamMembers table is an
// access.TeamAuthority.
func (b *EventBridge) reads(ctx context.Context, h notifications.Host, sub EventSubscriber, table, key string) (bool, error) {
	principal := access.Principal{Subject: sub.Subject, Kind: access.Kind(sub.Kind)}
	if sub.Subject != "" && principal.KindOrUser() != access.KindUser {
		grants, err := h.ActiveGrants(ctx, sub.Subject, b.now())
		if err != nil {
			return false, nil
		}
		if grants == nil {
			grants = []access.GrantReach{}
		}
		principal.Grants = grants
	}
	if authority, ok := h.(access.TeamAuthority); ok {
		if subjects := access.TeamSubjects(principal); len(subjects) > 0 {
			teams, err := authority.Teams(ctx, subjects)
			if err != nil {
				return false, fmt.Errorf("mcp: the teams of a webhook subscriber: %w", err)
			}
			principal.Teams = teams
		}
	}
	principal, err := access.ActsAs(ctx, h, principal)
	if err != nil {
		return false, fmt.Errorf("mcp: who a webhook subscriber is: %w", err)
	}
	_, found, err := h.Record(h.As(ctx, principal), table, key)
	return err == nil && found, nil
}

// AuthorizeSubjectsIn is SQLEventStoreOptions.AuthorizeSubject over h, the
// database's notifications.Host: the caller of ctx reads the occurrence's
// row through its table's repository, as any read of theirs does (D156).
// An occurrence that names no row every caller the event admits sees.
func AuthorizeSubjectsIn(h notifications.Host) func(ctx context.Context, caller, subjectTable, subjectKey string) bool {
	return func(ctx context.Context, _ string, subjectTable, subjectKey string) bool {
		if subjectTable == "" {
			return true
		}
		if subjectKey == "" {
			return false
		}
		_, found, err := h.Record(h.As(ctx, session.GetCaller(ctx)), subjectTable, subjectKey)
		return err == nil && found
	}
}
