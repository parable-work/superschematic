package mcp

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/netip"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Extension identifiers and defaults for MCP Events (SEP-3415).
const (
	EventsExtension                 = "io.modelcontextprotocol/events"
	EventDeliveryPoll               = "poll"
	EventDeliveryPush               = "push"
	EventDeliveryWebhook            = "webhook"
	DefaultEventWebhookMaxTTL       = 24 * time.Hour
	DefaultStandardWebhookTolerance = 5 * time.Minute
)

// EventDefinition is one event descriptor returned by events/list (SEP-3415).
type EventDefinition struct {
	Name          string          `json:"name"`
	Description   string          `json:"description,omitempty"`
	InputSchema   json.RawMessage `json:"inputSchema"`
	PayloadSchema json.RawMessage `json:"payloadSchema"`
	DeliveryModes []string        `json:"deliveryModes"`
}

// EventOccurrence is a single event delivered by events/poll, events/stream,
// or an outbound Standard Webhooks POST.
type EventOccurrence struct {
	EventID   string `json:"eventId"`
	Name      string `json:"name"`
	Timestamp string `json:"timestamp"`
	Data      any    `json:"data"`
	Cursor    string `json:"cursor"`
	Truncated bool   `json:"truncated,omitempty"`
}

// EventPollRequest carries parameters for events/poll.
type EventPollRequest struct {
	Name      string
	Arguments map[string]any
	Cursor    *string
	Limit     int
}

// EventPollResult is the response payload of events/poll.
type EventPollResult struct {
	Events    []EventOccurrence `json:"events"`
	Cursor    string            `json:"cursor"`
	Truncated bool              `json:"truncated,omitempty"`
}

// EventStreamRequest carries parameters for events/stream.
type EventStreamRequest struct {
	Name      string
	Arguments map[string]any
	Cursor    *string
}

// EventSubscribeRequest carries parameters for events/subscribe.
type EventSubscribeRequest struct {
	Name        string
	Arguments   map[string]any
	CallbackURL string
	Secret      string
	TTLSeconds  int
}

// EventSubscribeResult is the response payload of events/subscribe.
type EventSubscribeResult struct {
	SubscriptionID string `json:"subscriptionId"`
	ExpiresAt      string `json:"expiresAt"`
	Cursor         string `json:"cursor"`
}

// EventUnsubscribeResult is the response payload of events/unsubscribe.
type EventUnsubscribeResult struct {
	Unsubscribed bool `json:"unsubscribed"`
}

// EventError maps directly to a JSON-RPC error code on the wire.
type EventError struct {
	Code    int
	Message string
	Data    any
}

func (e *EventError) Error() string { return e.Message }

// EventSet is the backend wired into Options.Events / EndpointOptions.Events
// for SEP-3415 (io.modelcontextprotocol/events).
type EventSet interface {
	DeliveryModes() []string
	List(ctx context.Context, caller string) ([]EventDefinition, error)
	Poll(ctx context.Context, caller string, req EventPollRequest) (EventPollResult, error)
	Stream(ctx context.Context, caller string, req EventStreamRequest, emit func(EventOccurrence) error) (string, error)
	Subscribe(ctx context.Context, caller string, req EventSubscribeRequest) (EventSubscribeResult, error)
	Unsubscribe(ctx context.Context, caller, subscriptionID string) (EventUnsubscribeResult, error)
}

// StandardWebhookHeaders holds the three Standard Webhooks headers.
type StandardWebhookHeaders struct {
	WebhookID        string
	WebhookTimestamp string
	WebhookSignature string
}

// SignStandardWebhook signs rawBody according to Standard Webhooks:
//
//	webhook-signature = v1,<base64(HMAC-SHA256(key, webhookId + "." + timestamp + "." + rawBody))>
func SignStandardWebhook(secret, webhookID string, timestampSeconds int64, rawBody []byte) (StandardWebhookHeaders, error) {
	key, err := decodeStandardWebhookSecret(secret)
	if err != nil {
		return StandardWebhookHeaders{}, err
	}
	tsStr := strconv.FormatInt(timestampSeconds, 10)
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(webhookID))
	mac.Write([]byte("."))
	mac.Write([]byte(tsStr))
	mac.Write([]byte("."))
	mac.Write(rawBody)
	sig := "v1," + base64.StdEncoding.EncodeToString(mac.Sum(nil))
	return StandardWebhookHeaders{
		WebhookID:        webhookID,
		WebhookTimestamp: tsStr,
		WebhookSignature: sig,
	}, nil
}

// VerifyStandardWebhook checks Standard Webhooks headers against rawBody and a
// replay tolerance window around nowSeconds.
func VerifyStandardWebhook(secret string, headers map[string]string, rawBody []byte, nowSeconds int64, tolerance time.Duration) bool {
	id := headers["webhook-id"]
	tsRaw := headers["webhook-timestamp"]
	sigHeader := headers["webhook-signature"]
	if id == "" || tsRaw == "" || sigHeader == "" {
		return false
	}
	ts, err := strconv.ParseInt(tsRaw, 10, 64)
	if err != nil {
		return false
	}
	tolSec := int64(tolerance / time.Second)
	if tolSec <= 0 {
		tolSec = int64(DefaultStandardWebhookTolerance / time.Second)
	}
	diff := nowSeconds - ts
	if diff < 0 {
		diff = -diff
	}
	if diff > tolSec {
		return false
	}
	expected, err := SignStandardWebhook(secret, id, ts, rawBody)
	if err != nil {
		return false
	}
	for _, part := range strings.Fields(sigHeader) {
		if hmac.Equal([]byte(expected.WebhookSignature), []byte(part)) {
			return true
		}
	}
	return false
}

func decodeStandardWebhookSecret(secret string) ([]byte, error) {
	if strings.HasPrefix(secret, "whsec_") {
		return base64.StdEncoding.DecodeString(strings.TrimPrefix(secret, "whsec_"))
	}
	return []byte(secret), nil
}

// ValidateWebhookCallbackURL validates an outbound webhook callback URL against
// SSRF rules (HTTPS required, no embedded credentials, no localhost / private /
// link-local / CGNAT / metadata IP ranges).
func ValidateWebhookCallbackURL(rawURL string, allowInsecureLocalhost bool) (*url.URL, error) {
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return nil, &EventError{Code: invalidParams, Message: fmt.Sprintf("Invalid callbackUrl: %q", rawURL)}
	}
	if parsed.User != nil {
		return nil, &EventError{Code: invalidParams, Message: "callbackUrl must not contain credentials"}
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "https" {
		if !(allowInsecureLocalhost && scheme == "http") {
			return nil, &EventError{Code: invalidParams, Message: "callbackUrl must use https://"}
		}
	}
	host := strings.ToLower(parsed.Hostname())
	if host == "" {
		return nil, &EventError{Code: invalidParams, Message: "callbackUrl must include a hostname"}
	}
	if allowInsecureLocalhost && (host == "localhost" || host == "127.0.0.1" || host == "::1") {
		return parsed, nil
	}
	if isBlockedWebhookHost(host) {
		return nil, &EventError{Code: invalidParams, Message: fmt.Sprintf("callbackUrl host %q is not permitted (SSRF protection)", host)}
	}
	return parsed, nil
}

func isBlockedWebhookHost(host string) bool {
	if host == "localhost" ||
		strings.HasSuffix(host, ".localhost") ||
		strings.HasSuffix(host, ".local") ||
		strings.HasSuffix(host, ".internal") ||
		host == "metadata.google.internal" {
		return true
	}
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	addr = addr.Unmap()
	if addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() || addr.IsMulticast() || addr.IsUnspecified() {
		return true
	}
	if addr.Is4() {
		b := addr.As4()
		if b[0] == 0 || (b[0] == 100 && b[1] >= 64 && b[1] <= 127) || b[0] >= 224 {
			return true
		}
	}
	return false
}

type storedEvent struct {
	seq            int64
	eventID        string
	name           string
	timestamp      string
	data           any
	allowedCallers []string
}

type storedSubscription struct {
	subscriptionID string
	caller         string
	name           string
	args           map[string]any
	callbackURL    string
	secret         string
	expiresAt      time.Time
}

// MemoryEventStoreOptions configures a MemoryEventStore.
type MemoryEventStoreOptions struct {
	Definitions            []EventDefinition
	MaxRetainedEvents      int
	WebhookMaxTTL          time.Duration
	AllowInsecureLocalhost bool
	Now                    func() time.Time
	AuthorizeEvent         func(caller string, def EventDefinition) bool
	MatchFilter            func(args map[string]any, data any) bool
}

// MemoryEventStore is an in-memory implementation of EventSet supporting
// events/list, events/poll, events/stream, events/subscribe, and
// events/unsubscribe with cursor resumption, retention truncation, caller
// authorization, and SSRF protection.
type MemoryEventStore struct {
	mu                     sync.Mutex
	order                  []string
	defs                   map[string]EventDefinition
	log                    []storedEvent
	subscriptions          map[string]*storedSubscription
	listeners              map[int]chan storedEvent
	nextListenerID         int
	nextSeq                int64
	minSeq                 int64
	maxRetained            int
	webhookMaxTTL          time.Duration
	allowInsecureLocalhost bool
	now                    func() time.Time
	authorizeEvent         func(caller string, def EventDefinition) bool
	matchFilter            func(args map[string]any, data any) bool
}

// NewMemoryEventStore creates a new MemoryEventStore.
func NewMemoryEventStore(opts MemoryEventStoreOptions) *MemoryEventStore {
	maxRet := opts.MaxRetainedEvents
	if maxRet <= 0 {
		maxRet = 1000
	}
	maxTTL := opts.WebhookMaxTTL
	if maxTTL <= 0 {
		maxTTL = DefaultEventWebhookMaxTTL
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	authFn := opts.AuthorizeEvent
	if authFn == nil {
		authFn = func(string, EventDefinition) bool { return true }
	}
	matchFn := opts.MatchFilter
	if matchFn == nil {
		matchFn = defaultEventFilterMatch
	}
	defs := make(map[string]EventDefinition, len(opts.Definitions))
	order := make([]string, 0, len(opts.Definitions))
	for _, d := range opts.Definitions {
		defs[d.Name] = d
		order = append(order, d.Name)
	}
	return &MemoryEventStore{
		order:                  order,
		defs:                   defs,
		subscriptions:          map[string]*storedSubscription{},
		listeners:              map[int]chan storedEvent{},
		nextSeq:                1,
		minSeq:                 1,
		maxRetained:            maxRet,
		webhookMaxTTL:          maxTTL,
		allowInsecureLocalhost: opts.AllowInsecureLocalhost,
		now:                    nowFn,
		authorizeEvent:         authFn,
		matchFilter:            matchFn,
	}
}

// DeliveryModes returns the canonical ordered union of delivery modes across
// all registered event definitions.
func (s *MemoryEventStore) DeliveryModes() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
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

// Publish appends an event occurrence and notifies live stream listeners.
func (s *MemoryEventStore) Publish(name string, data any, eventID, timestamp string, allowedCallers []string) EventOccurrence {
	s.mu.Lock()
	seq := s.nextSeq
	s.nextSeq++
	if eventID == "" {
		eventID = fmt.Sprintf("evt_%d", seq)
	}
	if timestamp == "" {
		timestamp = s.now().UTC().Format(time.RFC3339Nano)
	}
	ev := storedEvent{
		seq:            seq,
		eventID:        eventID,
		name:           name,
		timestamp:      timestamp,
		data:           data,
		allowedCallers: slices.Clone(allowedCallers),
	}
	s.log = append(s.log, ev)
	for len(s.log) > s.maxRetained {
		s.log = s.log[1:]
		if len(s.log) > 0 {
			s.minSeq = s.log[0].seq
		} else {
			s.minSeq = s.nextSeq
		}
	}
	for _, ch := range s.listeners {
		select {
		case ch <- ev:
		default:
		}
	}
	s.mu.Unlock()
	return EventOccurrence{
		EventID:   ev.eventID,
		Name:      ev.name,
		Timestamp: ev.timestamp,
		Data:      ev.data,
		Cursor:    strconv.FormatInt(ev.seq, 10),
	}
}

// List returns caller-authorized event definitions.
func (s *MemoryEventStore) List(_ context.Context, caller string) ([]EventDefinition, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]EventDefinition, 0, len(s.order))
	for _, name := range s.order {
		def := s.defs[name]
		if s.authorizeEvent(caller, def) {
			out = append(out, def)
		}
	}
	return out, nil
}

// Poll returns buffered events past req.Cursor or bootstraps when Cursor is nil.
func (s *MemoryEventStore) Poll(_ context.Context, caller string, req EventPollRequest) (EventPollResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.requireEventLocked(caller, req.Name, EventDeliveryPoll); err != nil {
		return EventPollResult{}, err
	}
	watermark := strconv.FormatInt(s.nextSeq-1, 10)
	if req.Cursor == nil {
		return EventPollResult{Events: []EventOccurrence{}, Cursor: watermark}, nil
	}
	afterSeq, err := parseEventCursor(*req.Cursor)
	if err != nil {
		return EventPollResult{}, err
	}
	truncated := len(s.log) > 0 && afterSeq > 0 && afterSeq < s.minSeq-1
	limit := req.Limit
	if limit <= 0 {
		limit = 100
	}
	matched := []EventOccurrence{}
	for _, entry := range s.log {
		if entry.seq <= afterSeq {
			continue
		}
		if entry.name != req.Name {
			continue
		}
		if len(entry.allowedCallers) > 0 && !slices.Contains(entry.allowedCallers, caller) {
			continue
		}
		if !s.matchFilter(req.Arguments, entry.data) {
			continue
		}
		occ := EventOccurrence{
			EventID:   entry.eventID,
			Name:      entry.name,
			Timestamp: entry.timestamp,
			Data:      entry.data,
			Cursor:    strconv.FormatInt(entry.seq, 10),
			Truncated: truncated && len(matched) == 0,
		}
		matched = append(matched, occ)
		if len(matched) >= limit {
			break
		}
	}
	outCursor := strconv.FormatInt(max(afterSeq, s.nextSeq-1), 10)
	if len(matched) > 0 {
		outCursor = matched[len(matched)-1].Cursor
	}
	return EventPollResult{
		Events:    matched,
		Cursor:    outCursor,
		Truncated: truncated,
	}, nil
}

// Stream emits matching buffered events past req.Cursor, then live events until
// ctx is cancelled or emit returns an error.
func (s *MemoryEventStore) Stream(ctx context.Context, caller string, req EventStreamRequest, emit func(EventOccurrence) error) (string, error) {
	s.mu.Lock()
	if _, err := s.requireEventLocked(caller, req.Name, EventDeliveryPush); err != nil {
		s.mu.Unlock()
		return "", err
	}
	lastSeq := s.nextSeq - 1
	if req.Cursor != nil {
		parsed, err := parseEventCursor(*req.Cursor)
		if err != nil {
			s.mu.Unlock()
			return "", err
		}
		lastSeq = parsed
	}
	var backfill []storedEvent
	for _, entry := range s.log {
		if entry.seq > lastSeq {
			backfill = append(backfill, entry)
		}
	}
	lid := s.nextListenerID
	s.nextListenerID++
	ch := make(chan storedEvent, 64)
	s.listeners[lid] = ch
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		delete(s.listeners, lid)
		s.mu.Unlock()
	}()

	deliver := func(entry storedEvent) error {
		if entry.seq <= lastSeq {
			return nil
		}
		lastSeq = entry.seq
		if entry.name != req.Name {
			return nil
		}
		if len(entry.allowedCallers) > 0 && !slices.Contains(entry.allowedCallers, caller) {
			return nil
		}
		if !s.matchFilter(req.Arguments, entry.data) {
			return nil
		}
		return emit(EventOccurrence{
			EventID:   entry.eventID,
			Name:      entry.name,
			Timestamp: entry.timestamp,
			Data:      entry.data,
			Cursor:    strconv.FormatInt(entry.seq, 10),
		})
	}

	for _, entry := range backfill {
		if ctx.Err() != nil {
			return strconv.FormatInt(lastSeq, 10), nil
		}
		if err := deliver(entry); err != nil {
			return strconv.FormatInt(lastSeq, 10), err
		}
	}

	for {
		select {
		case <-ctx.Done():
			return strconv.FormatInt(lastSeq, 10), nil
		case entry := <-ch:
			if err := deliver(entry); err != nil {
				return strconv.FormatInt(lastSeq, 10), err
			}
		}
	}
}

// Subscribe registers an opt-in webhook callback URL with SSRF validation and TTL.
func (s *MemoryEventStore) Subscribe(_ context.Context, caller string, req EventSubscribeRequest) (EventSubscribeResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.requireEventLocked(caller, req.Name, EventDeliveryWebhook); err != nil {
		return EventSubscribeResult{}, err
	}
	if _, err := ValidateWebhookCallbackURL(req.CallbackURL, s.allowInsecureLocalhost); err != nil {
		return EventSubscribeResult{}, err
	}
	if len(req.Secret) < 16 {
		return EventSubscribeResult{}, &EventError{Code: invalidParams, Message: "Webhook signing secret must be at least 16 characters"}
	}
	maxTTLSec := int(s.webhookMaxTTL / time.Second)
	ttlSec := req.TTLSeconds
	if ttlSec == 0 {
		ttlSec = maxTTLSec
	}
	if ttlSec < 60 {
		return EventSubscribeResult{}, &EventError{Code: invalidParams, Message: "ttlSeconds must be an integer >= 60"}
	}
	if ttlSec > maxTTLSec {
		ttlSec = maxTTLSec
	}
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	subID := "sub_" + hex.EncodeToString(b)
	exp := s.now().UTC().Add(time.Duration(ttlSec) * time.Second)
	s.subscriptions[subID] = &storedSubscription{
		subscriptionID: subID,
		caller:         caller,
		name:           req.Name,
		args:           req.Arguments,
		callbackURL:    req.CallbackURL,
		secret:         req.Secret,
		expiresAt:      exp,
	}
	return EventSubscribeResult{
		SubscriptionID: subID,
		ExpiresAt:      exp.Format(time.RFC3339Nano),
		Cursor:         strconv.FormatInt(s.nextSeq-1, 10),
	}, nil
}

// Unsubscribe removes a caller's webhook subscription.
func (s *MemoryEventStore) Unsubscribe(_ context.Context, caller, subscriptionID string) (EventUnsubscribeResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	sub, ok := s.subscriptions[subscriptionID]
	if !ok || sub.caller != caller {
		return EventUnsubscribeResult{Unsubscribed: false}, nil
	}
	delete(s.subscriptions, subscriptionID)
	return EventUnsubscribeResult{Unsubscribed: true}, nil
}

func (s *MemoryEventStore) requireEventLocked(caller, name, mode string) (EventDefinition, error) {
	def, ok := s.defs[name]
	if !ok || !s.authorizeEvent(caller, def) {
		return EventDefinition{}, &EventError{Code: invalidParams, Message: fmt.Sprintf("Unknown event: %q", name)}
	}
	if !slices.Contains(def.DeliveryModes, mode) {
		return EventDefinition{}, &EventError{Code: invalidParams, Message: fmt.Sprintf("Event %q does not support delivery mode %q", name, mode)}
	}
	return def, nil
}

func parseEventCursor(cursor string) (int64, error) {
	if cursor == "" {
		return 0, &EventError{Code: invalidParams, Message: fmt.Sprintf("Invalid event cursor: %q", cursor)}
	}
	for _, r := range cursor {
		if r < '0' || r > '9' {
			return 0, &EventError{Code: invalidParams, Message: fmt.Sprintf("Invalid event cursor: %q", cursor)}
		}
	}
	n, err := strconv.ParseInt(cursor, 10, 64)
	if err != nil {
		return 0, &EventError{Code: invalidParams, Message: fmt.Sprintf("Invalid event cursor: %q", cursor)}
	}
	return n, nil
}

func defaultEventFilterMatch(args map[string]any, data any) bool {
	if len(args) == 0 {
		return true
	}
	obj, ok := data.(map[string]any)
	if !ok {
		return false
	}
	for k, v := range args {
		if v == nil {
			continue
		}
		if fmt.Sprint(obj[k]) != fmt.Sprint(v) {
			return false
		}
	}
	return true
}
