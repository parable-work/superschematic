package mcp

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"sync"
	"time"

	"github.com/parable-work/superschematic/runtime/http/go/worker"
)

// The deliveries worker of webhook subscriptions (#1106): it claims each
// delivery the bridge enqueued on @queue() @mcpEvents("deliveries"),
// reads its subscription's callback URL and signing secret, which it
// opens with the database's field keys, and POSTs the occurrence, signed
// as Standard Webhooks sign it (webhook-id is the occurrence's event id),
// through NewWebhookHTTPClient under the policy it is given, which checks
// the URL and every address it connects to. A 2xx delivers it. A network
// error, 408, 429 or 5xx fails it, and the queue retries it after its
// backoff, and marks it dead once its retries are spent. Any other answer,
// a refused target or a secret it cannot sign with marks it dead at once.
// A subscription whose deliveries died DisableAfter times since it last
// took one is disabled: it expires now, so nothing more fans out to it.
// A delivery whose subscription is gone or expired is dropped. On tables
// tenancy scopes every statement keeps to the delivery's tenant, which
// the worker restores from the message it claimed (#1166).

// DefaultWebhookTimeout bounds a delivery's POST, connecting included.
const DefaultWebhookTimeout = 10 * time.Second

// DefaultWebhookDisableAfter is how many deliveries of a subscription die
// in a row before it is disabled.
const DefaultWebhookDisableAfter = 3

// WebhookDeliveryOptions configure WebhookDeliveries.
type WebhookDeliveryOptions struct {
	Dialect Dialect
	// Tables are the subscriptions' and the deliveries'.
	Tables EventTables
	// OpenSecret opens a subscription's sealed signing secret, the row
	// whose key, hyphenated, is row.
	OpenSecret func(row, sealed string) (string, error)
	// Policy is what a callback URL and the addresses it resolves to are
	// checked against (LoadWebhookPolicy).
	Policy WebhookPolicy
	// Timeout bounds each POST; DefaultWebhookTimeout unless set.
	Timeout time.Duration
	// DisableAfter is DefaultWebhookDisableAfter unless set.
	DisableAfter int
	// Client sends the POSTs; NewWebhookHTTPClient(Policy, Timeout) unless
	// set.
	Client *http.Client
	// Now is the clock; time.Now unless set.
	Now func() time.Time
}

// WebhookDeliveries deliver the webhook deliveries of a database.
type WebhookDeliveries struct {
	sqlStore
	subs, deliveries sqlTable
	open             func(row, sealed string) (string, error)
	policy           WebhookPolicy
	timeout          time.Duration
	client           *http.Client
	disableAfter     int

	mu      sync.Mutex
	handled map[string]handledDelivery
}

// handledDelivery is a delivery Deliver handled, until its worker records
// the outcome: its subscription, and why it failed for good, if it did.
type handledDelivery struct {
	subscription string
	tenant       string
	permanent    string
}

// WebhookDeliveryError is a delivery's failure. A permanent one is not
// retried.
type WebhookDeliveryError struct {
	Permanent bool
	Status    int
	Message   string
}

func (e *WebhookDeliveryError) Error() string { return e.Message }

// NewWebhookDeliveries is the deliveries worker's handler over db.
func NewWebhookDeliveries(db *sql.DB, opts WebhookDeliveryOptions) (*WebhookDeliveries, error) {
	if db == nil {
		return nil, fmt.Errorf("mcp: the webhook deliveries have no database")
	}
	if opts.Tables.Subscriptions == "" || opts.Tables.Deliveries == "" {
		return nil, fmt.Errorf("mcp: webhook deliveries need the tables of @mcpEvents(\"subscriptions\") and @queue() @mcpEvents(\"deliveries\")")
	}
	if opts.OpenSecret == nil {
		return nil, fmt.Errorf("mcp: webhook deliveries need the database's field keys, which open their signing secrets")
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	d := &WebhookDeliveries{
		sqlStore:     sqlStore{db: db, dialect: opts.Dialect, now: now},
		subs:         opts.Tables.subscriptionTable(),
		deliveries:   opts.Tables.deliveryTable(),
		open:         opts.OpenSecret,
		policy:       opts.Policy,
		timeout:      opts.Timeout,
		client:       opts.Client,
		disableAfter: opts.DisableAfter,
		handled:      map[string]handledDelivery{},
	}
	if d.timeout <= 0 {
		d.timeout = DefaultWebhookTimeout
	}
	if d.client == nil {
		d.client = NewWebhookHTTPClient(d.policy, d.timeout)
	}
	if d.disableAfter <= 0 {
		d.disableAfter = DefaultWebhookDisableAfter
	}
	return d, nil
}

// Deliver POSTs the delivery whose key is id: nil when it was delivered,
// or there is nothing to deliver; a *WebhookDeliveryError when it failed.
func (d *WebhookDeliveries) Deliver(ctx context.Context, id string) error {
	key := rowIDOf(id)
	if key == "" {
		return nil
	}
	q, s := d.deliveries, d.subs
	tenant, err := d.tenantOf(ctx)
	if err != nil {
		return err
	}
	var subscription, eventID, payload, cursor any
	inTenant, tenantArgs := q.where(tenant)
	err = d.within(ctx, q.tenant != "", tenant, func(db querier) error {
		return d.queryRow(ctx, db, "SELECT CAST("+q.c("subscriptionId")+" AS TEXT), CAST("+q.c("eventId")+" AS TEXT), "+q.c("payloadJson")+", "+q.c("cursor")+" FROM "+q.name+" WHERE "+q.c("id")+" = ?"+inTenant, append([]any{key}, tenantArgs...)...).Scan(&subscription, &eventID, &payload, &cursor)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	sub := textOf(subscription)
	d.mu.Lock()
	d.handled[key] = handledDelivery{subscription: sub, tenant: tenant}
	d.mu.Unlock()
	var callback, sealed, expires any
	inTenant, tenantArgs = s.where(tenant)
	err = d.within(ctx, s.tenant != "", tenant, func(db querier) error {
		return d.queryRow(ctx, db, "SELECT "+s.c("callbackUrl")+", "+s.c("secret")+", "+s.c("expiresAt")+" FROM "+s.name+" WHERE "+s.c("id")+" = ?"+inTenant, append([]any{sub}, tenantArgs...)...).Scan(&callback, &sealed, &expires)
	})
	if errors.Is(err, sql.ErrNoRows) || (err == nil && !timeOf(expires).After(d.clock())) {
		// Unsubscribed, expired or disabled: nothing to deliver to.
		return nil
	}
	if err != nil {
		return err
	}
	body, err := deliveryBody(payload)
	if err != nil {
		return d.permanent(key, 0, fmt.Sprintf("the delivery's payload: %v", err))
	}
	if _, err := d.policy.CheckURL(textOf(callback)); err != nil {
		return d.permanent(key, 0, "the callback URL is refused: "+err.Error())
	}
	secret, err := d.open(sub, textOf(sealed))
	if err != nil {
		return fmt.Errorf("mcp: open the webhook's signing secret: %w", err)
	}
	headers, err := SignStandardWebhook(secret, wireIDOf(eventID), d.clock().Unix(), body)
	if err != nil {
		return d.permanent(key, 0, fmt.Sprintf("the webhook's signing secret: %v", err))
	}
	postCtx, cancel := context.WithTimeout(ctx, d.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(postCtx, http.MethodPost, textOf(callback), bytes.NewReader(body))
	if err != nil {
		return d.permanent(key, 0, "the callback URL: "+err.Error())
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("webhook-id", headers.WebhookID)
	req.Header.Set("webhook-timestamp", headers.WebhookTimestamp)
	req.Header.Set("webhook-signature", headers.WebhookSignature)
	resp, err := d.client.Do(req)
	if err != nil {
		var refusal *WebhookRefusal
		if errors.As(err, &refusal) {
			return d.permanent(key, 0, "the callback's address is refused: "+refusal.Error())
		}
		return &WebhookDeliveryError{Message: "the POST to the callback failed: " + err.Error()}
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	_ = resp.Body.Close()
	switch status := resp.StatusCode; {
	case status >= 200 && status < 300:
		return d.delivered(ctx, tenant, sub, int64Of(cursor))
	case status == http.StatusRequestTimeout || status == http.StatusTooManyRequests || status >= 500:
		return &WebhookDeliveryError{Status: status, Message: "the callback answered " + strconv.Itoa(status)}
	default:
		return d.permanent(key, status, "the callback answered "+strconv.Itoa(status))
	}
}

// tenantOf is the tenant of ctx when the subscriptions or the deliveries
// are a tenant's, ErrNoTenant with none; "" when neither is.
func (d *WebhookDeliveries) tenantOf(ctx context.Context) (string, error) {
	for _, t := range []sqlTable{d.deliveries, d.subs} {
		if t.tenant != "" {
			return t.tenantOf(ctx)
		}
	}
	return "", nil
}

// deliveryBody is the JSON a delivery POSTs, from its payloadJson cell.
func deliveryBody(cell any) ([]byte, error) {
	switch v := cell.(type) {
	case string:
		return []byte(v), nil
	case []byte:
		return v, nil
	}
	return json.Marshal(cell)
}

// permanent records that the delivery key failed for good, and is that
// failure.
func (d *WebhookDeliveries) permanent(key string, status int, message string) error {
	d.mu.Lock()
	h := d.handled[key]
	h.permanent = message
	d.handled[key] = h
	d.mu.Unlock()
	return &WebhookDeliveryError{Permanent: true, Status: status, Message: message}
}

// delivered records that the subscription took the occurrence at seq: its
// lastSeq, and its updatedAt, which its dead deliveries count from.
func (d *WebhookDeliveries) delivered(ctx context.Context, tenant, subscription string, seq int64) error {
	s := d.subs
	inTenant, tenantArgs := s.where(tenant)
	return d.within(ctx, s.tenant != "", tenant, func(db querier) error {
		_, err := d.exec(ctx, db, "UPDATE "+s.name+" SET "+s.c("lastSeq")+" = CASE WHEN "+s.c("lastSeq")+" < ? THEN ? ELSE "+s.c("lastSeq")+" END, "+s.c("updatedAt")+" = ? WHERE "+s.c("id")+" = ?"+inTenant,
			append([]any{seq, seq, d.at(d.clock()), subscription}, tenantArgs...)...)
		return err
	})
}

// take is what Deliver recorded of the delivery id, which it forgets.
func (d *WebhookDeliveries) take(id string) handledDelivery {
	key := rowIDOf(id)
	d.mu.Lock()
	defer d.mu.Unlock()
	h := d.handled[key]
	delete(d.handled, key)
	return h
}

// WorkerQueue is q, the deliveries queue as its worker claims it, whose
// handlers call Deliver, with its outcomes recorded as a delivery's are:
// a permanent failure marks the delivery dead at once, and a delivery
// that dies, of that or of its retries, may disable its subscription.
func (d *WebhookDeliveries) WorkerQueue(q worker.Queue) worker.Queue {
	complete, fail, release := q.Complete, q.Fail, q.Release
	q.Complete = func(ctx context.Context, id, token string) error {
		d.take(id)
		return complete(ctx, id, token)
	}
	q.Release = func(ctx context.Context, id, token string) error {
		d.take(id)
		return release(ctx, id, token)
	}
	q.Fail = func(ctx context.Context, id, token, cause string) (bool, error) {
		h := d.take(id)
		dead := false
		if h.permanent != "" {
			if err := d.deadLetter(ctx, h.tenant, id, token, cause); err != nil {
				return false, err
			}
			dead = true
		} else {
			var err error
			if dead, err = fail(ctx, id, token, cause); err != nil {
				return dead, err
			}
		}
		if dead && h.subscription != "" {
			if err := d.disableIfRepeated(ctx, h.tenant, h.subscription); err != nil {
				return dead, err
			}
		}
		return dead, nil
	}
	return q
}

// deadLetter marks the delivery id, which token claims, dead, with
// cause, in tenant, the delivery's, which Deliver recorded.
func (d *WebhookDeliveries) deadLetter(ctx context.Context, tenant, id, token, cause string) error {
	q := d.deliveries
	inTenant, tenantArgs := q.where(tenant)
	if tenant == "" {
		inTenant, tenantArgs = "", nil
	}
	var n int64
	err := d.within(ctx, q.tenant != "", tenant, func(db querier) error {
		var err error
		n, err = d.exec(ctx, db, "UPDATE "+q.name+" SET "+q.c("state")+" = 'dead', "+q.c("lastError")+" = ?, "+q.c("claimToken")+" = NULL, "+q.c("claimExpiresAt")+" = NULL, "+q.c("updatedAt")+" = ? WHERE "+q.c("id")+" = ? AND "+q.c("claimToken")+" = ? AND "+q.c("state")+" = 'claimed'"+inTenant,
			append([]any{cause, d.at(d.clock()), rowIDOf(id), rowIDOf(token)}, tenantArgs...)...)
		return err
	})
	if err != nil {
		return fmt.Errorf("mcp: mark the webhook delivery %s dead: %w", id, err)
	}
	if n == 0 {
		return fmt.Errorf("mcp: mark the webhook delivery %s dead: its claim is lost", id)
	}
	return nil
}

// disableIfRepeated expires the subscription when DisableAfter of its
// deliveries died since it last took one, or since it was made, in
// tenant, the delivery's.
func (d *WebhookDeliveries) disableIfRepeated(ctx context.Context, tenant, subscription string) error {
	q, s := d.deliveries, d.subs
	inDeliveries, deliveryArgs := q.where(tenant)
	inSubscriptions, subscriptionArgs := s.where(tenant)
	if tenant == "" {
		inDeliveries, deliveryArgs, inSubscriptions, subscriptionArgs = "", nil, "", nil
	}
	return d.within(ctx, q.tenant != "" || s.tenant != "", tenant, func(db querier) error {
		var count any
		args := append(append(append([]any{subscription}, deliveryArgs...), subscription), subscriptionArgs...)
		if err := d.queryRow(ctx, db, "SELECT COUNT(*) FROM "+q.name+" WHERE "+q.c("subscriptionId")+" = ? AND "+q.c("state")+" = 'dead'"+inDeliveries+" AND "+q.c("updatedAt")+" >= (SELECT "+s.c("updatedAt")+" FROM "+s.name+" WHERE "+s.c("id")+" = ?"+inSubscriptions+")", args...).Scan(&count); err != nil {
			return fmt.Errorf("mcp: count the webhook subscription's dead deliveries: %w", err)
		}
		if int64Of(count) < int64(d.disableAfter) {
			return nil
		}
		now := d.at(d.clock())
		if _, err := d.exec(ctx, db, "UPDATE "+s.name+" SET "+s.c("expiresAt")+" = ?, "+s.c("updatedAt")+" = ? WHERE "+s.c("id")+" = ? AND "+s.c("expiresAt")+" > ?"+inSubscriptions, append([]any{now, now, subscription, now}, subscriptionArgs...)...); err != nil {
			return fmt.Errorf("mcp: disable the webhook subscription: %w", err)
		}
		return nil
	})
}
