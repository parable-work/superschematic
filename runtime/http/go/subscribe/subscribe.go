// Package subscribe implements the Server-Sent Events (SSE) subscription engine
// for @subscribable GET read operations (#696).
//
// Wire protocol matches the TypeScript runtime (runtime/http/typescript/src/subscribe.ts):
//   - Callers without `Accept: text/event-stream` receive normal JSON responses.
//   - Callers with `Accept: text/event-stream` open a streaming SSE response:
//     1. Enforces MaxStreamsPerCaller per caller (429 Too Many Requests when full).
//     2. Runs the read handler initially and on each matching change notice.
//     3. Re-checks authentication and permissions on EVERY re-run, emitting a
//     terminal `event: error` frame and closing on failure.
//     4. Emits `id: <seq>:<hash>\nevent: data\ndata: <json>\n\n` ONLY when the
//     canonical JSON result changed, honoring `Last-Event-ID` on reconnect.
//     5. Coalesces bursts to at most one re-run per MinInterval and cleanly
//     closes with `event: reconnect` when MaxLifetime elapses or Hub closes.
package subscribe

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf16"

	"github.com/google/uuid"

	"github.com/parable-work/superschematic/ir/canonicaljson"
	"github.com/parable-work/superschematic/runtime/http/go/apperror"
	"github.com/parable-work/superschematic/runtime/http/go/requestctx"
	"github.com/parable-work/superschematic/runtime/http/go/response"
	"github.com/parable-work/superschematic/runtime/http/go/serviceauth"
	"github.com/parable-work/superschematic/runtime/http/go/session"
	"github.com/parable-work/superschematic/runtime/schema/go/access"
	"github.com/parable-work/superschematic/runtime/schema/go/rowrefs"
)

const (
	// NotifyChannel is the Postgres LISTEN/NOTIFY channel carrying @notifyChanges notices.
	NotifyChannel = "superschematic_changes"

	// DefaultMaxStreamsPerCaller is the default per-caller cap on concurrent SSE streams.
	DefaultMaxStreamsPerCaller = 8

	// DefaultMinInterval is the default minimum interval between re-runs of one stream.
	DefaultMinInterval = 250 * time.Millisecond

	// DefaultMaxLifetime is the default maximum lifetime of one SSE stream before reconnect.
	DefaultMaxLifetime = 300 * time.Second

	// MinRerunInterval is the shortest rerun interval a stream runs on the
	// clock at (#1053), the floor the build holds a schema to.
	MinRerunInterval = time.Second
)

// Notice is one database change notice emitted by a @notifyChanges trigger,
// in-process SQLite commit hook, or MemoryStore bridge (#696, #927).
type Notice struct {
	Table   string             `json:"table"`
	Key     string             `json:"key"`
	By      map[string]*string `json:"by,omitempty"`
	Seq     int64              `json:"seq,omitempty"`
	Origin  string             `json:"origin,omitempty"`
	ScopeID string             `json:"scopeId,omitempty"`
	EventID string             `json:"eventId,omitempty"`
	// Signal is the behavior signal the notice carries (D77's primitive 2,
	// #697): a stream open on its row is sent it as a signal frame, and one
	// that is not Ephemeral runs again as for a change. Nil for a change
	// notice.
	Signal *Signal `json:"signal,omitempty"`
}

// Signal is a behavior signal a notice carries to the streams open on its
// row (D77's primitive 2, #697), in the shape the TypeScript runtime's
// SubscriptionSignal has: the use whose behavior declares it, its name, its
// data, and whether it is ephemeral (presence, typing, viewing), sent to a
// stream with no run of its read.
type Signal struct {
	UseID     string          `json:"useId"`
	Name      string          `json:"name"`
	Data      json.RawMessage `json:"data"`
	Ephemeral bool            `json:"ephemeral,omitempty"`
}

// WatchFilter narrows a subscription watch by a path parameter (Param != "") or
// by the authenticated caller's subject (Param == "").
type WatchFilter struct {
	Column string
	Param  string
}

// Watch is one resolved watched database table of a @subscribable operation.
type Watch struct {
	Table              string
	SQLTable           string
	Key                string
	By                 []WatchFilter
	OverridePermission string
	AudienceScoped     bool
}

// Config configures one @subscribable route's watches, delivery mode, and limits.
type Config struct {
	Watches             []Watch
	Mode                string
	CursorField         string
	MaxBackfillRows     int
	RetentionWindow     time.Duration
	MaxStreamsPerCaller int
	MinInterval         time.Duration
	MaxLifetime         time.Duration
	// RerunInterval runs the operation again on the clock (#1053): a stream
	// whose last run is this old runs once more, through the same gate as a
	// run a notice asks for, so it checks the caller again, keeps
	// MinInterval and sends nothing when the answer did not change. Zero
	// runs a stream only on a notice; a shorter one is held to
	// MinRerunInterval.
	RerunInterval time.Duration
}

// EffectiveRerunInterval is the time a stream waits after a run before it
// runs again on the clock (#1053): RerunInterval, held to MinRerunInterval,
// or zero when the operation declares none.
func (c Config) EffectiveRerunInterval() time.Duration {
	if c.RerunInterval <= 0 {
		return 0
	}
	return max(c.RerunInterval, MinRerunInterval)
}

// rerunClock is the wait for a stream's next run on the clock (#1053). A
// stream with no rerun interval has one that never fires. reset starts the
// wait again after a run, so C fires only on a stream whose last run is a
// whole interval old.
type rerunClock struct {
	interval time.Duration
	timer    *time.Timer
	// C fires when the wait ends; nil, which blocks for ever in a select,
	// when the stream has no rerun interval.
	C <-chan time.Time
}

func newRerunClock(interval time.Duration) *rerunClock {
	c := &rerunClock{interval: interval}
	if interval > 0 {
		c.timer = time.NewTimer(interval)
		c.C = c.timer.C
	}
	return c
}

// reset starts the wait again from now.
func (c *rerunClock) reset() {
	if c.timer == nil {
		return
	}
	if !c.timer.Stop() {
		select {
		case <-c.timer.C:
		default:
		}
	}
	c.timer.Reset(c.interval)
}

func (c *rerunClock) stop() {
	if c.timer != nil {
		c.timer.Stop()
	}
}

// Caller identifies the authenticated or anonymous subscriber on an SSE stream.
type Caller struct {
	// Key is the rate/concurrency bucket key for per-caller stream caps.
	Key string
	// Subject is the authenticated principal's subject, or empty if anonymous.
	Subject string
	// Permissions are the authenticated principal's granted permissions.
	Permissions []string
}

// ErrorEvent is the JSON payload emitted on terminal SSE `event: error` frames.
type ErrorEvent struct {
	Status  int    `json:"status"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// Hub is the fan-out hub and per-caller stream slot registry shared by all
// @subscribable routes on a server.
type Hub interface {
	// Notify dispatches a single database change notice to matching active streams.
	Notify(notice Notice)
	// NotifyAll wakes every active stream (used after a LISTEN reconnect).
	NotifyAll()
	// Subscribe registers a listener invoked on notices (nil notice means broadcast wakeup).
	Subscribe(listener func(notice *Notice)) (unsubscribe func())
	// OnClose registers a callback invoked when the hub shuts down.
	OnClose(listener func()) (unregister func())
	// AcquireSlot reserves one concurrent stream slot for callerKey under maxStreams.
	// Returns ok=false when callerKey is already at or above the cap.
	AcquireSlot(callerKey string, maxStreams int) (release func(), ok bool)
	// OpenStreamCount returns the number of open streams (total when callerKey == "").
	OpenStreamCount(callerKey string) int
	// Close ends all active streams with a reconnect event.
	Close()
}

// InProcessHub is the default thread-safe in-process Hub / SubscriptionRegistry
// implementation used for SQLite, embedded servers, tests, and as the local
// fan-out registry fed by Postgres LISTEN and/or MemoryStore pub/sub (#696, #927).
type InProcessHub struct {
	replicaID        string
	dedupRingSize    int
	mu               sync.Mutex
	nextID           uint64
	listeners        map[uint64]func(*Notice)
	indexedListeners map[string]map[uint64]func(*Notice)
	allRegistered    map[uint64]func(*Notice)
	publishListeners map[uint64]func(Notice)
	closeListeners   map[uint64]func()
	slots            map[string]int
	seenEvents       map[string]struct{}
	seenRing         []string
	closed           bool
}

// HubOption configures NewHubWithOptions.
type HubOption func(*InProcessHub)

// WithReplicaID sets a fixed replica ID used for local-echo deduplication (#927).
func WithReplicaID(id string) HubOption {
	return func(h *InProcessHub) {
		if id != "" {
			h.replicaID = id
		}
	}
}

// NewHub creates a new InProcessHub.
func NewHub() *InProcessHub {
	return NewHubWithOptions()
}

// NewHubWithOptions creates a new InProcessHub with optional settings (#927).
func NewHubWithOptions(opts ...HubOption) *InProcessHub {
	h := &InProcessHub{
		replicaID:        uuid.NewString(),
		dedupRingSize:    4096,
		listeners:        make(map[uint64]func(*Notice)),
		indexedListeners: make(map[string]map[uint64]func(*Notice)),
		allRegistered:    make(map[uint64]func(*Notice)),
		publishListeners: make(map[uint64]func(Notice)),
		closeListeners:   make(map[uint64]func()),
		slots:            make(map[string]int),
		seenEvents:       make(map[string]struct{}),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(h)
		}
	}
	return h
}

// NewInProcessHub is an alias for NewHub.
func NewInProcessHub() *InProcessHub {
	return NewHub()
}

// ReplicaID returns the unique replica identifier used for local-echo dedup (#927).
func (h *InProcessHub) ReplicaID() string {
	return h.replicaID
}

func tableIndexKey(scopeID, table string) string {
	return scopeID + "\x00" + table
}

func (h *InProcessHub) rememberEventLocked(eventID string) bool {
	if eventID == "" {
		return true
	}
	if _, exists := h.seenEvents[eventID]; exists {
		return false
	}
	h.seenEvents[eventID] = struct{}{}
	h.seenRing = append(h.seenRing, eventID)
	if len(h.seenRing) > h.dedupRingSize {
		oldest := h.seenRing[0]
		h.seenRing = h.seenRing[1:]
		delete(h.seenEvents, oldest)
	}
	return true
}

func (h *InProcessHub) collectTargetsLocked(notice Notice) []func(*Notice) {
	seen := make(map[uint64]struct{}, len(h.listeners)+8)
	var snapshot []func(*Notice)
	add := func(id uint64, fn func(*Notice)) {
		if _, ok := seen[id]; ok {
			return
		}
		seen[id] = struct{}{}
		snapshot = append(snapshot, fn)
	}
	for id, fn := range h.listeners {
		add(id, fn)
	}
	if bucket, ok := h.indexedListeners[tableIndexKey(notice.ScopeID, notice.Table)]; ok {
		for id, fn := range bucket {
			add(id, fn)
		}
	}
	if notice.ScopeID != "" {
		if bucket, ok := h.indexedListeners[tableIndexKey("", notice.Table)]; ok {
			for id, fn := range bucket {
				add(id, fn)
			}
		}
	}
	return snapshot
}

// Notify dispatches notice to matching registered stream listeners, dropping
// local echoes whose Origin matches this hub's ReplicaID (#927).
func (h *InProcessHub) Notify(notice Notice) {
	if notice.Origin != "" && notice.Origin == h.replicaID {
		return
	}
	h.mu.Lock()
	if h.closed || !h.rememberEventLocked(notice.EventID) {
		h.mu.Unlock()
		return
	}
	snapshot := h.collectTargetsLocked(notice)
	h.mu.Unlock()

	n := notice
	for _, fn := range snapshot {
		fn(&n)
	}
}

// NotifyLocal dispatches a locally committed notice to matching local listeners
// and invokes attached publishers (e.g., MemoryStore bridge) tagged with
// Origin = h.ReplicaID() (#927).
func (h *InProcessHub) NotifyLocal(notice Notice) {
	notice.Origin = h.replicaID
	h.mu.Lock()
	if h.closed || !h.rememberEventLocked(notice.EventID) {
		h.mu.Unlock()
		return
	}
	snapshot := h.collectTargetsLocked(notice)
	pubs := make([]func(Notice), 0, len(h.publishListeners))
	for _, fn := range h.publishListeners {
		pubs = append(pubs, fn)
	}
	h.mu.Unlock()

	n := notice
	for _, fn := range snapshot {
		fn(&n)
	}
	for _, pub := range pubs {
		pub(n)
	}
}

// OnPublish registers a hook called whenever NotifyLocal runs.
func (h *InProcessHub) OnPublish(listener func(Notice)) func() {
	if listener == nil {
		return func() {}
	}
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return func() {}
	}
	h.nextID++
	id := h.nextID
	h.publishListeners[id] = listener
	h.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			h.mu.Lock()
			delete(h.publishListeners, id)
			h.mu.Unlock()
		})
	}
}

// Register indexes listener by (scopeID, table) for O(matching subscribers)
// fan-out (#927). Empty tables registers as a wildcard listener.
func (h *InProcessHub) Register(tables []string, scopeID string, listener func(notice *Notice)) func() {
	if listener == nil {
		return func() {}
	}
	if len(tables) == 0 {
		return h.Subscribe(listener)
	}
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return func() {}
	}
	h.nextID++
	id := h.nextID
	h.allRegistered[id] = listener
	keys := make([]string, 0, len(tables))
	for _, table := range tables {
		k := tableIndexKey(scopeID, table)
		keys = append(keys, k)
		bucket := h.indexedListeners[k]
		if bucket == nil {
			bucket = make(map[uint64]func(*Notice))
			h.indexedListeners[k] = bucket
		}
		bucket[id] = listener
	}
	h.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			h.mu.Lock()
			delete(h.allRegistered, id)
			for _, k := range keys {
				if bucket := h.indexedListeners[k]; bucket != nil {
					delete(bucket, id)
					if len(bucket) == 0 {
						delete(h.indexedListeners, k)
					}
				}
			}
			h.mu.Unlock()
		})
	}
}

// NotifyTable dispatches a change notice for table and optional row key.
// An empty key acts as a table-level wakeup matching all watches on table.
func (h *InProcessHub) NotifyTable(table, key string) {
	h.Notify(Notice{Table: table, Key: key})
}

// NotifyTableBy dispatches a change notice carrying table, key, and by columns.
func (h *InProcessHub) NotifyTableBy(table, key string, by map[string]*string) {
	h.Notify(Notice{Table: table, Key: key, By: by})
}

// NotifyAll wakes every active stream regardless of watch filters.
func (h *InProcessHub) NotifyAll() {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	snapshot := make([]func(*Notice), 0, len(h.listeners)+len(h.allRegistered))
	for _, fn := range h.listeners {
		snapshot = append(snapshot, fn)
	}
	for _, fn := range h.allRegistered {
		snapshot = append(snapshot, fn)
	}
	h.mu.Unlock()

	for _, fn := range snapshot {
		fn(nil)
	}
}

// Subscribe registers listener and returns an idempotent unsubscribe function.
func (h *InProcessHub) Subscribe(listener func(notice *Notice)) func() {
	if listener == nil {
		return func() {}
	}
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return func() {}
	}
	h.nextID++
	id := h.nextID
	h.listeners[id] = listener
	h.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			h.mu.Lock()
			delete(h.listeners, id)
			h.mu.Unlock()
		})
	}
}

// OnClose registers listener to be called when Close runs. If the hub is
// already closed, listener is invoked immediately.
func (h *InProcessHub) OnClose(listener func()) func() {
	if listener == nil {
		return func() {}
	}
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		listener()
		return func() {}
	}
	h.nextID++
	id := h.nextID
	h.closeListeners[id] = listener
	h.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			h.mu.Lock()
			delete(h.closeListeners, id)
			h.mu.Unlock()
		})
	}
}

// AcquireSlot reserves one concurrent stream slot for callerKey under maxStreams.
func (h *InProcessHub) AcquireSlot(callerKey string, maxStreams int) (func(), bool) {
	capLimit := max(1, maxStreams)
	h.mu.Lock()
	current := h.slots[callerKey]
	if current >= capLimit {
		h.mu.Unlock()
		return nil, false
	}
	h.slots[callerKey] = current + 1
	h.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			h.mu.Lock()
			count := h.slots[callerKey]
			if count <= 1 {
				delete(h.slots, callerKey)
			} else {
				h.slots[callerKey] = count - 1
			}
			h.mu.Unlock()
		})
	}, true
}

// OpenStreamCount returns open stream counts (for callerKey, or total when empty).
func (h *InProcessHub) OpenStreamCount(callerKey string) int {
	h.mu.Lock()
	defer h.mu.Unlock()
	if callerKey != "" {
		return h.slots[callerKey]
	}
	total := 0
	for _, count := range h.slots {
		total += count
	}
	return total
}

// Drain closes the hub while spreading close callbacks uniformly over
// [0, jitter] so fleets do not reconnect in lockstep on SIGTERM (#927).
// When jitter <= 0, Drain closes immediately.
func (h *InProcessHub) Drain(ctx context.Context, jitter time.Duration) {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	h.closed = true
	snapshot := make([]func(), 0, len(h.closeListeners))
	for _, fn := range h.closeListeners {
		snapshot = append(snapshot, fn)
	}
	clear(h.closeListeners)
	clear(h.listeners)
	clear(h.indexedListeners)
	clear(h.allRegistered)
	h.mu.Unlock()

	if len(snapshot) == 0 {
		return
	}
	if jitter <= 0 {
		for _, fn := range snapshot {
			fn()
		}
		return
	}

	var wg sync.WaitGroup
	wg.Add(len(snapshot))
	for _, fn := range snapshot {
		delay := time.Duration(rand.Int64N(int64(jitter) + 1))
		go func(cb func(), d time.Duration) {
			defer wg.Done()
			if d > 0 {
				timer := time.NewTimer(d)
				select {
				case <-timer.C:
				case <-ctx.Done():
					timer.Stop()
				}
			}
			cb()
		}(fn, delay)
	}
	wg.Wait()
}

// Close closes the hub immediately, notifying all registered OnClose listeners once.
func (h *InProcessHub) Close() {
	h.Drain(context.Background(), 0)
}

// AcceptsEventStream reports whether h's Accept header requests text/event-stream
// with a positive quality factor.
func AcceptsEventStream(h http.Header) bool {
	values := h.Values("Accept")
	if len(values) == 0 {
		return false
	}
	for _, accept := range values {
		for _, rawRange := range strings.Split(accept, ",") {
			parts := strings.Split(strings.TrimSpace(rawRange), ";")
			mediaType := strings.ToLower(strings.TrimSpace(parts[0]))
			if mediaType != "text/event-stream" {
				continue
			}
			q := 1.0
			for _, param := range parts[1:] {
				k, v, ok := strings.Cut(param, "=")
				if ok && strings.ToLower(strings.TrimSpace(k)) == "q" {
					if parsed, err := strconv.ParseFloat(strings.TrimSpace(v), 64); err == nil {
						q = parsed
					}
				}
			}
			if q > 0 {
				return true
			}
		}
	}
	return false
}

// SkipOnEventStream wraps middleware mw so it is bypassed for requests asking
// for text/event-stream (e.g., to avoid terminating long-lived SSE streams with
// a short per-request @timeout).
func SkipOnEventStream(mw func(http.Handler) http.Handler) func(http.Handler) http.Handler {
	if mw == nil {
		return func(next http.Handler) http.Handler { return next }
	}
	return func(next http.Handler) http.Handler {
		wrapped := mw(next)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if AcceptsEventStream(r.Header) {
				next.ServeHTTP(w, r)
				return
			}
			wrapped.ServeHTTP(w, r)
		})
	}
}

// ParseNotice parses one JSON payload emitted by a @notifyChanges trigger.
func ParseNotice(payload string) (Notice, bool) {
	dec := json.NewDecoder(strings.NewReader(payload))
	dec.UseNumber()
	var raw any
	if err := dec.Decode(&raw); err != nil {
		return Notice{}, false
	}
	obj, ok := raw.(map[string]any)
	if !ok {
		return Notice{}, false
	}
	table, ok := obj["table"].(string)
	if !ok || table == "" {
		return Notice{}, false
	}
	key, ok := obj["key"].(string)
	if !ok {
		return Notice{}, false
	}
	var by map[string]*string
	if rawBy, exists := obj["by"]; exists && rawBy != nil {
		byObj, ok := rawBy.(map[string]any)
		if !ok {
			return Notice{}, false
		}
		by = make(map[string]*string, len(byObj))
		for k, v := range byObj {
			switch val := v.(type) {
			case nil:
				by[k] = nil
			case string:
				s := val
				by[k] = &s
			case json.Number:
				s := val.String()
				by[k] = &s
			case bool:
				s := strconv.FormatBool(val)
				by[k] = &s
			default:
				return Notice{}, false
			}
		}
	} else if exists && rawBy == nil {
		return Notice{}, false
	}
	var seq int64
	if rawSeq, ok := obj["seq"].(json.Number); ok {
		if parsed, err := rawSeq.Int64(); err == nil {
			seq = parsed
		}
	}
	origin, _ := obj["origin"].(string)
	scopeID, _ := obj["scopeId"].(string)
	eventID, _ := obj["eventId"].(string)
	var signal *Signal
	if rawSignal, exists := obj["signal"]; exists {
		// A signal a memory store carries between replicas (#696, #1169),
		// read as the TypeScript runtime's parseSubscriptionNotice reads it.
		sig, ok := rawSignal.(map[string]any)
		if !ok {
			return Notice{}, false
		}
		useID, okUse := sig["useId"].(string)
		name, okName := sig["name"].(string)
		if !okUse || !okName {
			return Notice{}, false
		}
		data, err := json.Marshal(sig["data"])
		if err != nil {
			return Notice{}, false
		}
		ephemeral, _ := sig["ephemeral"].(bool)
		signal = &Signal{UseID: useID, Name: name, Data: data, Ephemeral: ephemeral}
	}
	return Notice{
		Table:   table,
		Key:     key,
		By:      by,
		Seq:     seq,
		Origin:  origin,
		ScopeID: scopeID,
		EventID: eventID,
		Signal:  signal,
	}, true
}

// sameNoticeValue reports whether a notice's key or by value names what a
// path parameter or caller subject names (#1078): the same text, or, for a
// UUID column, whose notice value is hyphenated (the trigger writes
// <column>::text), the same UUID in the form a client sends, base62 as a
// response writes it, or hyphenated.
func sameNoticeValue(actual, expected string) bool {
	if actual == expected {
		return true
	}
	if len(actual) != 36 {
		return false
	}
	db := rowrefs.UUIDToDB(actual)
	return db != "" && strings.EqualFold(db, rowrefs.UUIDToDB(expected))
}

// MatchesWatch reports whether notice can affect watch for a subscriber with
// pathParams and caller. A notice holds a UUID key or column hyphenated, and
// matches a parameter or subject that names the same UUID in base62.
func MatchesWatch(
	notice Notice,
	watch Watch,
	pathParams map[string]string,
	caller Caller,
	permMatcher func(granted, required []string) bool,
) bool {
	if notice.Table != watch.SQLTable && notice.Table != watch.Table {
		return false
	}
	if watch.Key != "" && notice.Key != "" {
		if expectedKey, ok := pathParams[watch.Key]; ok && !sameNoticeValue(notice.Key, expectedKey) {
			return false
		}
	}
	if len(watch.By) == 0 {
		return true
	}
	if permMatcher == nil {
		permMatcher = session.HasAnyPermission
	}

	var paramFilters, callerFilters []WatchFilter
	for _, f := range watch.By {
		if f.Param != "" {
			paramFilters = append(paramFilters, f)
		} else {
			callerFilters = append(callerFilters, f)
		}
	}

	// Parent path parameter filters are ANDed.
	for _, f := range paramFilters {
		expected, ok := pathParams[f.Param]
		if !ok {
			continue
		}
		if notice.By != nil {
			if actual, present := notice.By[f.Column]; present {
				if actual == nil || !sameNoticeValue(*actual, expected) {
					return false
				}
			}
		}
	}

	// @audience tables must never skip wakeups via caller-only filters because
	// removing a caller from audienceNamed must still trigger a `gone` frame (#927).
	if watch.AudienceScoped {
		return true
	}

	// Caller row-rule filters are ORed, and bypassed when the caller holds OverridePermission.
	if len(callerFilters) > 0 {
		if watch.OverridePermission != "" && caller.Subject != "" && permMatcher(caller.Permissions, []string{watch.OverridePermission}) {
			return true
		}
		if caller.Subject == "" {
			return false
		}
		allPresent := true
		for _, f := range callerFilters {
			if notice.By == nil {
				allPresent = false
				break
			}
			actual, present := notice.By[f.Column]
			if !present {
				allPresent = false
				break
			}
			if actual != nil && sameNoticeValue(*actual, caller.Subject) {
				return true
			}
		}
		if allPresent {
			return false
		}
	}

	return true
}

// CanonicalJSON is v as canonical JSON in the ECMAScript profile
// (canonicaljson.JS), which the TypeScript runtime's canonicalJson and the
// Rust runtime's canonical_json write too, so a result hashes alike in
// every runtime and a client that reconnects to another is not sent a
// result it holds. The error is v's when encoding/json cannot encode it.
func CanonicalJSON(v any) (string, error) {
	text, err := canonicaljson.JSChecked(v)
	if err != nil {
		return "", err
	}
	return text, nil
}

// HashResult computes the deterministic 64-bit FNV-1a hex digest matching the
// TypeScript runtime's hashResult (operating over UTF-16 code units).
func HashResult(canonical string) string {
	var hash uint64 = 0xcbf29ce484222325
	const prime uint64 = 0x100000001b3
	for _, code := range utf16.Encode([]rune(canonical)) {
		hash ^= uint64(code & 0xff)
		hash *= prime
		if code > 0xff {
			hash ^= uint64((code >> 8) & 0xff)
			hash *= prime
		}
	}
	return fmt.Sprintf("%016x", hash)
}

// ParseLastEventID extracts the monotonic sequence counter and result hash from
// a `<seq>:<hash>` Last-Event-ID header value.
func ParseLastEventID(lastEventID string) (int64, string) {
	if lastEventID == "" {
		return 0, ""
	}
	colon := strings.IndexByte(lastEventID, ':')
	var seqStr, hash string
	if colon > 0 {
		seqStr = strings.TrimSpace(lastEventID[:colon])
		hash = strings.TrimSpace(lastEventID[colon+1:])
	} else {
		seqStr = strings.TrimSpace(lastEventID)
	}
	seq, err := strconv.ParseInt(seqStr, 10, 64)
	if err != nil || seq < 0 {
		seq = 0
	}
	return seq, hash
}

// FormatSSEEvent encodes one Server-Sent Events frame.
func FormatSSEEvent(event, data, id string) string {
	var b strings.Builder
	if id != "" {
		b.WriteString("id: ")
		b.WriteString(id)
		b.WriteByte('\n')
	}
	b.WriteString("event: ")
	b.WriteString(event)
	b.WriteByte('\n')
	for _, line := range strings.Split(data, "\n") {
		b.WriteString("data: ")
		b.WriteString(line)
		b.WriteByte('\n')
	}
	b.WriteByte('\n')
	return b.String()
}

// CallerFromRequest extracts the subscriber identity, permissions, and slot key
// from r's context and client IP.
func CallerFromRequest(r *http.Request) Caller {
	ctx := r.Context()
	subject := session.GetPrincipalID(ctx)
	var perms []string
	for _, role := range session.GetRoles(ctx) {
		perms = append(perms, role.Permissions...)
	}
	callerKey := subject
	if session.GetCaller(ctx).Kind == access.KindLink {
		// Everyone who holds a share link is one caller (#1360): their
		// address keeps one of them from taking the others' streams.
		callerKey = "link:" + subject + ":" + requestctx.GetClientIP(r)
	}
	if callerKey == "" {
		if svc, ok := serviceauth.CallerFromContext(ctx); ok && svc != nil && svc.Deployable != "" {
			callerKey = "service:" + svc.Deployable
		}
	}
	if callerKey == "" {
		if ip := requestctx.GetClientIP(r); ip != "" && ip != "unknown" {
			callerKey = ip
		}
	}
	if callerKey == "" {
		callerKey = "anonymous"
	}
	return Caller{
		Key:         callerKey,
		Subject:     subject,
		Permissions: perms,
	}
}

// RecheckMiddlewares re-runs auth, service, and permission middlewares on a
// shallow clone of r with its original headers and base context. On success it
// returns the refreshed request (carrying the fresh caller context) and nil;
// on refusal (e.g. 401/403) it returns nil and an ErrorEvent.
func RecheckMiddlewares(r *http.Request, middlewares ...func(http.Handler) http.Handler) (*http.Request, *ErrorEvent) {
	refreshed, refusal := Recheck(r, middlewares...)
	if refusal != nil {
		return nil, errorEventFromRecorder(refusal)
	}
	return refreshed, nil
}

// Recheck is RecheckMiddlewares with a refusal as the middleware wrote it,
// which an export (#820) ends with.
func Recheck(r *http.Request, middlewares ...func(http.Handler) http.Handler) (*http.Request, *httptest.ResponseRecorder) {
	if len(middlewares) == 0 {
		return r, nil
	}
	// Reset prior principal/session state so middlewares truly re-authenticate
	// against the request's headers/cookies/database rather than reusing stale
	// context values.
	baseCtx := session.ContextWithPrincipalID(r.Context(), "")
	baseCtx = session.ContextWithRoles(baseCtx, nil)
	baseCtx = serviceauth.WithCaller(baseCtx, nil)

	clone := r.Clone(baseCtx)
	var refreshed *http.Request
	var h http.Handler = http.HandlerFunc(func(_ http.ResponseWriter, nextReq *http.Request) {
		refreshed = nextReq
	})
	for i := len(middlewares) - 1; i >= 0; i-- {
		if middlewares[i] != nil {
			h = middlewares[i](h)
		}
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, clone)
	if refreshed != nil {
		return refreshed, nil
	}
	return nil, rec
}

func errorEventFromRecorder(rec *httptest.ResponseRecorder) *ErrorEvent {
	ev := ErrorEventFromResponse(rec.Code, rec.Body.Bytes())
	return &ev
}

// ErrorEventFromResponse parses an RFC 9457 problem response (or plain error
// JSON) written by an HTTP error responder into a client-safe ErrorEvent.
func ErrorEventFromResponse(status int, body []byte) ErrorEvent {
	if status == 0 || status < 400 {
		status = http.StatusUnauthorized
	}
	ev := ErrorEvent{
		Status:  status,
		Code:    defaultErrorCode(status),
		Message: http.StatusText(status),
	}
	var problem struct {
		Code    string `json:"code"`
		Detail  string `json:"detail"`
		Message string `json:"message"`
		Title   string `json:"title"`
		Error   string `json:"error"`
	}
	if err := json.Unmarshal(body, &problem); err == nil {
		if problem.Code != "" {
			ev.Code = problem.Code
		}
		switch {
		case problem.Detail != "":
			ev.Message = problem.Detail
		case problem.Message != "":
			ev.Message = problem.Message
		case problem.Error != "":
			ev.Message = problem.Error
		case problem.Title != "":
			ev.Message = problem.Title
		}
	}
	if ev.Message == "" {
		ev.Message = "Request failed"
	}
	return ev
}

func defaultErrorCode(status int) string {
	switch status {
	case http.StatusBadRequest:
		return "bad_request"
	case http.StatusUnauthorized:
		return "unauthorized"
	case http.StatusForbidden:
		return "forbidden"
	case http.StatusNotFound:
		return "not_found"
	case http.StatusConflict:
		return "conflict"
	case http.StatusUnprocessableEntity:
		return "unprocessable_entity"
	case http.StatusTooManyRequests:
		return "too_many_requests"
	default:
		if status >= 500 {
			return "internal_error"
		}
		return "error"
	}
}

// ErrorEventFromError converts a Go handler error (including *apperror.AppError)
// into a client-safe ErrorEvent matching the TypeScript runtime's shape.
func ErrorEventFromError(err error) ErrorEvent {
	var structuredErr apperror.StructuredBodyError
	if errors.As(err, &structuredErr) {
		status := structuredErr.HTTPStatus()
		return ErrorEvent{
			Status:  status,
			Code:    defaultErrorCode(status),
			Message: structuredErr.Error(),
		}
	}
	var validationErr *apperror.ValidationAppError
	if errors.As(err, &validationErr) {
		return ErrorEvent{
			Status:  http.StatusBadRequest,
			Code:    "validation_error",
			Message: "Validation failed",
		}
	}
	var appErr *apperror.AppError
	if errors.As(err, &appErr) {
		status := appErr.HTTPStatus()
		code := appErr.ErrorCode
		if code == "" {
			code = strings.ToLower(appErr.Code)
		}
		if code == "" {
			code = defaultErrorCode(status)
		}
		return ErrorEvent{
			Status:  status,
			Code:    code,
			Message: appErr.Message,
		}
	}
	return ErrorEvent{
		Status:  http.StatusInternalServerError,
		Code:    "internal_error",
		Message: "An unexpected error occurred",
	}
}

// ServeParams configures one SSE stream handled by Serve.
type ServeParams struct {
	Config            Config
	Hub               Hub
	PathParams        map[string]string
	Caller            Caller
	PermissionMatcher func(granted, required []string) bool
	// RecheckAuth re-runs authentication and permission checks on every tick
	// after the initial execution. Returning a non-nil *ErrorEvent emits
	// `event: error` (snapshot) or `event: closed` (delta) and closes the stream.
	RecheckAuth func(r *http.Request) (*http.Request, *ErrorEvent)
	// Run executes the underlying read handler and returns the view value to
	// serialize into the SSE frame.
	Run func(ctx context.Context, r *http.Request) (any, error)
	// MapError converts errors returned by Run into ErrorEvent. Defaults to
	// ErrorEventFromError when nil.
	MapError func(err error) ErrorEvent
	// Now overrides the clock for tests; defaults to time.Now.
	Now func() time.Time
	// SubID identifies the subscription in delta wire frames (#927).
	SubID string
	// Cursor overrides Last-Event-ID / ?cursor= for delta resume (#927).
	Cursor string
	// ScopeID indexes this subscription in InProcessHub when non-empty (#927).
	ScopeID string
	// MaxQueueFrames caps outbound queued frames before slow_consumer close (#927).
	MaxQueueFrames int
	// MaxQueueBytes caps outbound queued bytes before slow_consumer close (#927).
	MaxQueueBytes int
	// IsCursorExpired overrides timestamp-based retention window checks (#927).
	IsCursorExpired func(cursor string) bool
}

// Serve serves one @subscribable GET request as a Server-Sent Events stream (#696, #927).
// If the caller exceeds Config.MaxStreamsPerCaller, Serve writes a 429 Too Many
// Requests RFC 9457 JSON problem response instead of starting a stream.
func Serve(w http.ResponseWriter, r *http.Request, params ServeParams) {
	cfg := params.Config
	maxStreams := cfg.MaxStreamsPerCaller
	if maxStreams <= 0 {
		maxStreams = DefaultMaxStreamsPerCaller
	}
	minInterval := cfg.MinInterval
	if minInterval < 0 {
		minInterval = 0
	}
	maxLifetime := cfg.MaxLifetime
	if maxLifetime <= 0 {
		maxLifetime = DefaultMaxLifetime
	}
	isDelta := cfg.Mode == ModeDelta
	cursorField := cfg.CursorField
	if cursorField == "" {
		cursorField = "updatedAt"
	}
	maxBackfillRows := cfg.MaxBackfillRows
	if maxBackfillRows <= 0 {
		maxBackfillRows = DefaultMaxBackfillRows
	}
	subID := params.SubID
	if subID == "" {
		subID = "sub-1"
	}
	hub := params.Hub
	if hub == nil {
		hub = NewHub()
	}
	caller := params.Caller
	if caller.Key == "" {
		caller = CallerFromRequest(r)
	}
	permMatcher := params.PermissionMatcher
	if permMatcher == nil {
		permMatcher = session.HasAnyPermission
	}
	mapErr := params.MapError
	if mapErr == nil {
		mapErr = ErrorEventFromError
	}
	now := params.Now
	if now == nil {
		now = time.Now
	}

	releaseSlot, ok := hub.AcquireSlot(caller.Key, maxStreams)
	if !ok {
		response.Error(
			w,
			http.StatusTooManyRequests,
			fmt.Sprintf("Too many concurrent subscription streams (limit %d)", maxStreams),
			"too_many_requests",
		)
		return
	}
	defer releaseSlot()

	resumeCursor := params.Cursor
	if resumeCursor == "" {
		resumeCursor = r.Header.Get("Last-Event-ID")
	}
	if resumeCursor == "" && r.URL != nil {
		resumeCursor = r.URL.Query().Get("cursor")
	}
	seq, lastHash := ParseLastEventID(resumeCursor)
	currentCursor := resumeCursor

	rc := http.NewResponseController(w)
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache, no-transform")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	_ = rc.Flush()

	// Frames go out through a queue bounded by MaxQueueFrames and
	// MaxQueueBytes: a client that reads too slowly gets closed
	// ("slow_consumer") and the stream ends (#927). A stream's last frame
	// (closed, error, reconnect) is queued past the bounds.
	sw := newSSEWriter(w, rc, params.MaxQueueFrames, params.MaxQueueBytes)
	defer sw.finish()
	writeFrame := func(event, data, id string) bool {
		frame := FormatSSEEvent(event, data, id)
		switch event {
		case "closed", "error", "reconnect":
			sw.writeTerminal(frame)
			return true
		}
		return sw.write(frame, subID)
	}

	// Buffered signal channels so hub notifications never block.
	wakeCh := make(chan struct{}, 1)
	closeCh := make(chan struct{}, 1)
	// signalCh tells the loop that behavior signals wait in signals (#697,
	// #1169), which the loop writes, so every frame of a stream is written
	// by the one goroutine.
	signalCh := make(chan struct{}, 1)
	var (
		signalsMu sync.Mutex
		signals   []string
	)

	signalWake := func() {
		select {
		case wakeCh <- struct{}{}:
		default:
		}
	}

	currentCaller := caller
	var callerMu sync.RWMutex

	// Step 2: Register in Hub/Registry in buffering phase BEFORE executing backfill (#927).
	var (
		bufMu           sync.Mutex
		buffering       = true
		bufferedPending = false
	)

	handleNotice := func(notice *Notice) {
		if notice != nil {
			callerMu.RLock()
			c := currentCaller
			callerMu.RUnlock()
			matched := false
			for _, watch := range cfg.Watches {
				if MatchesWatch(*notice, watch, params.PathParams, c, permMatcher) {
					matched = true
					break
				}
			}
			if !matched {
				return
			}
		}
		bufMu.Lock()
		if buffering {
			bufferedPending = true
			bufMu.Unlock()
			return
		}
		bufMu.Unlock()
		if notice != nil && notice.Signal != nil {
			// A behavior signal is sent to the stream as it is, and one
			// that is ephemeral runs no read, as the TypeScript runtime
			// sends it (#697).
			if payload, err := json.Marshal(notice.Signal); err == nil {
				signalsMu.Lock()
				signals = append(signals, string(payload))
				signalsMu.Unlock()
				select {
				case signalCh <- struct{}{}:
				default:
				}
			}
			if notice.Signal.Ephemeral {
				return
			}
		}
		signalWake()
	}

	var unsubscribe func()
	if reg, ok := hub.(*InProcessHub); ok && len(cfg.Watches) > 0 {
		tableSet := make(map[string]struct{}, len(cfg.Watches)*2)
		tables := make([]string, 0, len(cfg.Watches)*2)
		for _, w := range cfg.Watches {
			for _, name := range []string{w.SQLTable, w.Table} {
				if name != "" {
					if _, seen := tableSet[name]; !seen {
						tableSet[name] = struct{}{}
						tables = append(tables, name)
					}
				}
			}
		}
		unsubscribe = reg.Register(tables, params.ScopeID, handleNotice)
	} else {
		unsubscribe = hub.Subscribe(handleNotice)
	}
	defer unsubscribe()

	unregisterClose := hub.OnClose(func() {
		select {
		case closeCh <- struct{}{}:
		default:
		}
	})
	defer unregisterClose()

	lifetimeTimer := time.NewTimer(maxLifetime)
	defer lifetimeTimer.Stop()

	ctx := r.Context()
	activeReq := r
	var lastRunAt time.Time

	visibleRows := make(map[string]string)
	visibleOrder := make([]string, 0, 64)
	maxTracked := max(DefaultMaxTrackedVisibleIDs, maxBackfillRows*4)

	recordVisible := func(id, hash string) {
		if _, exists := visibleRows[id]; !exists {
			if len(visibleRows) >= maxTracked && len(visibleOrder) > 0 {
				oldest := visibleOrder[0]
				visibleOrder = visibleOrder[1:]
				delete(visibleRows, oldest)
			}
			visibleOrder = append(visibleOrder, id)
		}
		visibleRows[id] = hash
	}

	nextDeltaCursor := func(candidate string) string {
		seq++
		if candidate != "" && candidate > currentCursor {
			currentCursor = candidate
			return currentCursor
		}
		if currentCursor == "" {
			currentCursor = fmt.Sprintf("%d|%d", now().UnixMilli(), seq)
		} else if candidate != "" {
			currentCursor = candidate
		}
		return currentCursor
	}

	executeDelta := func(isBackfill bool) bool {
		if ctx.Err() != nil {
			return false
		}
		if !isBackfill && params.RecheckAuth != nil {
			refreshed, errEv := params.RecheckAuth(activeReq)
			if ctx.Err() != nil {
				return false
			}
			if errEv != nil {
				payload := sseFrameJSON(Frame{
					Type:    "closed",
					SubID:   subID,
					Code:    errEv.Code,
					Status:  errEv.Status,
					Message: errEv.Message,
				})
				writeFrame("closed", string(payload), "")
				return false
			}
			if refreshed != nil {
				activeReq = refreshed
				callerMu.Lock()
				currentCaller = CallerFromRequest(refreshed)
				callerMu.Unlock()
			}
		}

		resumeFrom := ""
		if isBackfill {
			resumeFrom = currentCursor
		}
		if isBackfill && resumeFrom != "" {
			expired := false
			if params.IsCursorExpired != nil {
				expired = params.IsCursorExpired(resumeFrom)
			} else if cfg.RetentionWindow > 0 {
				expired = IsDeltaCursorExpired(resumeFrom, cfg.RetentionWindow, now())
			}
			if expired {
				payload := sseFrameJSON(Frame{
					Type:   "reset",
					SubID:  subID,
					Reason: "cursor_expired",
				})
				if !writeFrame("reset", string(payload), "") {
					return false
				}
				clear(visibleRows)
				visibleOrder = visibleOrder[:0]
				currentCursor = ""
				resumeFrom = ""
			}
		}

		res, err := params.Run(activeReq.Context(), activeReq)
		if ctx.Err() != nil {
			return false
		}
		if err != nil {
			ev := mapErr(err)
			// Single-row delta read returning 404 after being visible emits gone (#927).
			if !isBackfill && ev.Status == http.StatusNotFound && len(visibleRows) > 0 {
				for prevID := range visibleRows {
					delete(visibleRows, prevID)
					goneCursor := nextDeltaCursor("")
					payload, _ := json.Marshal(map[string]string{
						"subId":  subID,
						"cursor": goneCursor,
						"id":     prevID,
					})
					if !writeFrame("gone", string(payload), goneCursor) {
						return false
					}
				}
				visibleOrder = visibleOrder[:0]
				lastRunAt = now()
				return true
			}
			payload := sseFrameJSON(Frame{
				Type:    "closed",
				SubID:   subID,
				Code:    ev.Code,
				Status:  ev.Status,
				Message: ev.Message,
			})
			writeFrame("closed", string(payload), "")
			return false
		}

		limit := 0
		if isBackfill {
			limit = maxBackfillRows
		}
		items, err := ExtractDeltaItems(res, cursorField, limit)
		if err != nil {
			payload := sseFrameJSON(Frame{
				Type:    "closed",
				SubID:   subID,
				Code:    "internal_error",
				Status:  http.StatusInternalServerError,
				Message: "An unexpected error occurred",
			})
			writeFrame("closed", string(payload), "")
			return false
		}

		presentIDs := make(map[string]struct{}, len(items))
		watermark := currentCursor
		for _, item := range items {
			presentIDs[item.ID] = struct{}{}
			if item.Cursor > watermark {
				watermark = item.Cursor
			}
			prevHash, existed := visibleRows[item.ID]
			recordVisible(item.ID, item.Hash)
			if isBackfill {
				if resumeFrom != "" && CompareDeltaCursors(item.Cursor, resumeFrom) <= 0 {
					continue
				}
				payload, _ := json.Marshal(map[string]any{
					"subId":  subID,
					"cursor": item.Cursor,
					"data":   item.Data,
				})
				if !writeFrame("item", string(payload), item.Cursor) {
					return false
				}
			} else if !existed || prevHash != item.Hash {
				payload, _ := json.Marshal(map[string]any{
					"subId":  subID,
					"cursor": item.Cursor,
					"data":   item.Data,
				})
				if !writeFrame("item", string(payload), item.Cursor) {
					return false
				}
			}
		}

		if !isBackfill {
			// Emit minimal `gone` frames with ZERO row fields for disappeared/revoked IDs (#927).
			for prevID := range visibleRows {
				if _, stillVisible := presentIDs[prevID]; !stillVisible {
					delete(visibleRows, prevID)
					goneCursor := nextDeltaCursor(watermark)
					payload, _ := json.Marshal(map[string]string{
						"subId":  subID,
						"cursor": goneCursor,
						"id":     prevID,
					})
					if !writeFrame("gone", string(payload), goneCursor) {
						return false
					}
				}
			}
		}

		if watermark != "" {
			currentCursor = watermark
		}
		if isBackfill {
			if currentCursor == "" {
				currentCursor = fmt.Sprintf("%d|0", now().UnixMilli())
			}
			payload, _ := json.Marshal(map[string]string{
				"subId":  subID,
				"cursor": currentCursor,
			})
			if !writeFrame("eose", string(payload), currentCursor) {
				return false
			}
		}
		lastRunAt = now()
		return true
	}

	executeSnapshot := func(isInitial bool) bool {
		if ctx.Err() != nil {
			return false
		}
		if !isInitial && params.RecheckAuth != nil {
			refreshed, errEv := params.RecheckAuth(activeReq)
			if ctx.Err() != nil {
				return false
			}
			if errEv != nil {
				payload, _ := json.Marshal(errEv)
				writeFrame("error", string(payload), "")
				return false
			}
			if refreshed != nil {
				activeReq = refreshed
				callerMu.Lock()
				currentCaller = CallerFromRequest(refreshed)
				callerMu.Unlock()
			}
		}

		res, err := params.Run(activeReq.Context(), activeReq)
		if ctx.Err() != nil {
			return false
		}
		if err != nil {
			ev := mapErr(err)
			payload, _ := json.Marshal(ev)
			writeFrame("error", string(payload), "")
			return false
		}

		canonical, err := CanonicalJSON(res)
		if err != nil {
			ev := ErrorEvent{
				Status:  http.StatusInternalServerError,
				Code:    "internal_error",
				Message: "An unexpected error occurred",
			}
			payload, _ := json.Marshal(ev)
			writeFrame("error", string(payload), "")
			return false
		}
		hash := HashResult(canonical)
		if hash != lastHash {
			lastHash = hash
			seq++
			if !writeFrame("data", canonical, fmt.Sprintf("%d:%s", seq, hash)) {
				return false
			}
		}
		lastRunAt = now()
		return true
	}

	// The run on the clock (#1053): each run that ends starts the wait
	// again, so the clock fires only on a stream whose last run is a whole
	// interval old, and asks for a run as a notice does.
	rerun := newRerunClock(cfg.EffectiveRerunInterval())
	defer rerun.stop()

	execute := func(isInitial bool) bool {
		defer rerun.reset()
		if isDelta {
			return executeDelta(isInitial)
		}
		return executeSnapshot(isInitial)
	}

	// Step 3: Execute backfill AFTER listener registration (#927).
	if !execute(true) {
		return
	}

	// Step 4: Drain notices buffered during backfill before entering live loop (#927).
	bufMu.Lock()
	hadBuffered := bufferedPending
	bufferedPending = false
	buffering = false
	bufMu.Unlock()
	if hadBuffered {
		if !execute(false) {
			return
		}
	}

	var debounceTimer *time.Timer
	var debounceCh <-chan time.Time
	stopDebounce := func() {
		if debounceTimer != nil {
			if !debounceTimer.Stop() {
				select {
				case <-debounceTimer.C:
				default:
				}
			}
			debounceTimer = nil
			debounceCh = nil
		}
	}
	defer stopDebounce()

	writeCloseFrame := func(code string) {
		if isDelta {
			payload, _ := json.Marshal(map[string]string{
				"subId": subID,
				"code":  code,
			})
			writeFrame("closed", string(payload), "")
			return
		}
		writeFrame("reconnect", "{}", "")
	}

	// flushSignals writes the behavior signals the hub handed the stream,
	// in the order it heard them, before the run they may ask for. It
	// reports false when the stream ended.
	flushSignals := func() bool {
		signalsMu.Lock()
		pending := signals
		signals = nil
		signalsMu.Unlock()
		for _, payload := range pending {
			if !writeFrame("signal", payload, "") {
				return false
			}
		}
		return true
	}

	// wake asks for a run, a notice's or the clock's: at once when
	// MinInterval has passed since the last run, and at its end otherwise.
	// It reports false when the stream ended.
	wake := func() bool {
		if !flushSignals() {
			return false
		}
		if minInterval == 0 {
			return execute(false)
		}
		elapsed := now().Sub(lastRunAt)
		remaining := minInterval - elapsed
		// Guard against zero-delay / clock-skew edge cases (#927).
		if remaining <= 0 {
			stopDebounce()
			return execute(false)
		}
		if debounceTimer == nil {
			debounceTimer = time.NewTimer(remaining)
			debounceCh = debounceTimer.C
		}
		return true
	}

	for {
		select {
		case <-ctx.Done():
			return
		case <-closeCh:
			writeCloseFrame("server_draining")
			return
		case <-lifetimeTimer.C:
			writeCloseFrame("max_lifetime")
			return
		case <-signalCh:
			if !flushSignals() {
				return
			}
		case <-wakeCh:
			if !wake() {
				return
			}
		case <-rerun.C:
			if !wake() {
				return
			}
		case <-debounceCh:
			debounceTimer = nil
			debounceCh = nil
			if !execute(false) {
				return
			}
		}
	}
}
