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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf16"

	"github.com/parable-work/superschematic/runtime/http/go/apperror"
	"github.com/parable-work/superschematic/runtime/http/go/requestctx"
	"github.com/parable-work/superschematic/runtime/http/go/response"
	"github.com/parable-work/superschematic/runtime/http/go/serviceauth"
	"github.com/parable-work/superschematic/runtime/http/go/session"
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
)

// Notice is one database change notice emitted by a @notifyChanges trigger or
// in-process SQLite commit hook.
type Notice struct {
	Table string             `json:"table"`
	Key   string             `json:"key"`
	By    map[string]*string `json:"by,omitempty"`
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
}

// Config configures one @subscribable route's watches and limits.
type Config struct {
	Watches             []Watch
	MaxStreamsPerCaller int
	MinInterval         time.Duration
	MaxLifetime         time.Duration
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

// InProcessHub is the default thread-safe in-process Hub implementation used for
// SQLite, embedded servers, tests, and as the local fan-out hub fed by Postgres LISTEN.
type InProcessHub struct {
	mu             sync.Mutex
	nextID         uint64
	listeners      map[uint64]func(*Notice)
	closeListeners map[uint64]func()
	slots          map[string]int
	closed         bool
}

// NewHub creates a new InProcessHub.
func NewHub() *InProcessHub {
	return &InProcessHub{
		listeners:      make(map[uint64]func(*Notice)),
		closeListeners: make(map[uint64]func()),
		slots:          make(map[string]int),
	}
}

// NewInProcessHub is an alias for NewHub.
func NewInProcessHub() *InProcessHub {
	return NewHub()
}

// Notify dispatches notice to all registered stream listeners.
func (h *InProcessHub) Notify(notice Notice) {
	h.mu.Lock()
	if h.closed {
		h.mu.Unlock()
		return
	}
	snapshot := make([]func(*Notice), 0, len(h.listeners))
	for _, fn := range h.listeners {
		snapshot = append(snapshot, fn)
	}
	h.mu.Unlock()

	n := notice
	for _, fn := range snapshot {
		fn(&n)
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
	snapshot := make([]func(*Notice), 0, len(h.listeners))
	for _, fn := range h.listeners {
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

// Close closes the hub, notifying all registered OnClose listeners once.
func (h *InProcessHub) Close() {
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
	h.mu.Unlock()

	for _, fn := range snapshot {
		fn()
	}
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
	return Notice{Table: table, Key: key, By: by}, true
}

// MatchesWatch reports whether notice can affect watch for a subscriber with
// pathParams and caller.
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
		if expectedKey, ok := pathParams[watch.Key]; ok && notice.Key != expectedKey {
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
				if actual == nil || *actual != expected {
					return false
				}
			}
		}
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
			if actual != nil && *actual == caller.Subject {
				return true
			}
		}
		if allPresent {
			return false
		}
	}

	return true
}

// CanonicalJSON encodes v as deterministic JSON with lexicographically sorted
// object keys and unescaped HTML characters (matching TypeScript canonicalJson).
func CanonicalJSON(v any) (string, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var generic any
	if err := dec.Decode(&generic); err != nil {
		return "", err
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(generic); err != nil {
		return "", err
	}
	return strings.TrimSuffix(buf.String(), "\n"), nil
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
	return nil, errorEventFromRecorder(rec)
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
	// `event: error` and closes the stream.
	RecheckAuth func(r *http.Request) (*http.Request, *ErrorEvent)
	// Run executes the underlying read handler and returns the view value to
	// serialize into the SSE `data` frame.
	Run func(ctx context.Context, r *http.Request) (any, error)
	// MapError converts errors returned by Run into ErrorEvent. Defaults to
	// ErrorEventFromError when nil.
	MapError func(err error) ErrorEvent
	// Now overrides the clock for tests; defaults to time.Now.
	Now func() time.Time
}

// Serve serves one @subscribable GET request as a Server-Sent Events stream.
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

	seq, lastHash := ParseLastEventID(r.Header.Get("Last-Event-ID"))

	rc := http.NewResponseController(w)
	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache, no-transform")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)
	_ = rc.Flush()

	writeFrame := func(event, data, id string) bool {
		if _, err := w.Write([]byte(FormatSSEEvent(event, data, id))); err != nil {
			return false
		}
		_ = rc.Flush()
		return true
	}

	// Buffered signal channels so hub notifications never block.
	wakeCh := make(chan struct{}, 1)
	closeCh := make(chan struct{}, 1)

	signalWake := func() {
		select {
		case wakeCh <- struct{}{}:
		default:
		}
	}

	currentCaller := caller
	var callerMu sync.RWMutex

	unsubscribe := hub.Subscribe(func(notice *Notice) {
		if notice == nil {
			signalWake()
			return
		}
		callerMu.RLock()
		c := currentCaller
		callerMu.RUnlock()
		for _, watch := range cfg.Watches {
			if MatchesWatch(*notice, watch, params.PathParams, c, permMatcher) {
				signalWake()
				return
			}
		}
	})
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

	execute := func(isInitial bool) bool {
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

	if !execute(true) {
		return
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

	for {
		select {
		case <-ctx.Done():
			return
		case <-closeCh:
			writeFrame("reconnect", "{}", "")
			return
		case <-lifetimeTimer.C:
			writeFrame("reconnect", "{}", "")
			return
		case <-wakeCh:
			if minInterval == 0 {
				if !execute(false) {
					return
				}
				continue
			}
			elapsed := now().Sub(lastRunAt)
			if elapsed >= minInterval {
				stopDebounce()
				if !execute(false) {
					return
				}
				continue
			}
			if debounceTimer == nil {
				debounceTimer = time.NewTimer(minInterval - elapsed)
				debounceCh = debounceTimer.C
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
