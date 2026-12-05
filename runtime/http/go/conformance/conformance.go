// Package conformance provides zero-cost-when-disabled runtime conformance
// trace emission and SeamGuard coverage-breach detection for Go servers and
// repositories (#928).
//
// When no Sink is installed (SUPERSCHEMATIC_CONFORMANCE_TRACE is unset and no
// in-memory test sink is passed), every helper is a zero-allocation no-op that
// performs no file I/O. Tracing is never configurable from HTTP input.
package conformance

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"
)

// EnvVar names the environment variable that activates file-backed NDJSON
// conformance tracing at server startup. Never read from HTTP inputs.
const EnvVar = "SUPERSCHEMATIC_CONFORMANCE_TRACE"

// SchemaVersion is the emitted NDJSON trace format version.
const SchemaVersion = 1

// RuntimeLang is the runtime language identifier emitted by Go servers/ORMs.
const RuntimeLang = "go"

// Closed verdict and actor kind labels.
const (
	VerdictAllow = "allow"
	VerdictDeny  = "deny"

	AuthVerdictNone  = "none"
	AuthVerdictAllow = "allow"
	AuthVerdictDeny  = "deny"

	ActorKindAnonymous = "anonymous"
	ActorKindUser      = "user"
	ActorKindParty     = "party"
	ActorKindAgent     = "agent"
	ActorKindExtension = "extension"
	ActorKindService   = "service"
	ActorKindSystem    = "system"
)

// TraceStep is one NDJSON line emitted to a Sink.
type TraceStep struct {
	SchemaVersion int           `json:"schema_version"`
	Seq           uint64        `json:"seq"`
	RequestID     string        `json:"request_id"`
	Service       string        `json:"service"`
	RuntimeLang   string        `json:"runtime_lang"`
	AbstractState AbstractState `json:"abstract_state"`
	Action        any           `json:"action"`
}

// AbstractState summarizes the caller's opaque, secret-free security context.
type AbstractState struct {
	ResolvedTenant string `json:"resolved_tenant,omitempty"`
	ActorLabel     string `json:"actor_label"`
	ActorKind      string `json:"actor_kind"`
	ActingFor      string `json:"acting_for,omitempty"`
	AuthVerdict    string `json:"auth_verdict"`
}

// RowLabel is an opaque per-row observation in an AudienceRead action.
type RowLabel struct {
	RowID               string `json:"row_id"`
	TenantLabel         string `json:"tenant_label,omitempty"`
	EffectiveAudienceOK bool   `json:"effective_audience_ok"`
}

// AuthCheckAction records an authentication / permission gate decision.
type AuthCheckAction struct {
	Type                string   `json:"type"`
	Route               string   `json:"route"`
	Operation           string   `json:"operation,omitempty"`
	RequiredPermissions []string `json:"required_permissions"`
	GrantedPermissions  []string `json:"granted_permissions,omitempty"`
	Verdict             string   `json:"verdict"`
}

// TenantResolveAction records a tenant resolution decision.
type TenantResolveAction struct {
	Type           string `json:"type"`
	BoundHostLabel string `json:"bound_host_label"`
	ClaimedTenant  string `json:"claimed_tenant,omitempty"`
	ResolvedTenant string `json:"resolved_tenant"`
	Verdict        string `json:"verdict"`
}

// AudienceReadAction records rows returned from a guarded table read.
type AudienceReadAction struct {
	Type      string     `json:"type"`
	Table     string     `json:"table"`
	RowLabels []RowLabel `json:"row_labels"`
	Count     int        `json:"count"`
}

// WriteRowAction records a create, update, or delete against a table.
type WriteRowAction struct {
	Type             string `json:"type"`
	Table            string `json:"table"`
	RowID            string `json:"row_id"`
	TenantLabel      string `json:"tenant_label,omitempty"`
	ClaimedTenant    string `json:"claimed_tenant,omitempty"`
	CreatedOrUpdated string `json:"created_or_updated"`
}

// StateMachineTransitionAction records a @stateMachine transition attempt.
type StateMachineTransitionAction struct {
	Type      string `json:"type"`
	Table     string `json:"table"`
	RowID     string `json:"row_id"`
	Field     string `json:"field"`
	FromState string `json:"from_state"`
	ToState   string `json:"to_state"`
	Accepted  bool   `json:"accepted"`
}

// FenceAdvanceAction records a @fenced counter update attempt.
type FenceAdvanceAction struct {
	Type      string `json:"type"`
	Table     string `json:"table"`
	RowID     string `json:"row_id"`
	Field     string `json:"field"`
	PrevValue int64  `json:"prev_value"`
	NextValue int64  `json:"next_value"`
	Accepted  bool   `json:"accepted"`
}

// GrantCheckAction records an @accessGrants verification decision.
type GrantCheckAction struct {
	Type          string `json:"type"`
	GrantID       string `json:"grant_id"`
	HolderLabel   string `json:"holder_label"`
	ActiveAtCheck bool   `json:"active_at_check"`
	TargetOK      bool   `json:"target_ok"`
	Verdict       string `json:"verdict"`
}

// ErrorEmitAction records an RFC 9457 error serialized to a caller.
type ErrorEmitAction struct {
	Type                string `json:"type"`
	Status              int    `json:"status"`
	Code                string `json:"code"`
	Reason              string `json:"reason,omitempty"`
	InSanitizedAlphabet bool   `json:"in_sanitized_alphabet"`
}

// ImplBugAction records a coverage breach: a critical seam exited without
// recording a known conformance action.
type ImplBugAction struct {
	Type   string `json:"type"`
	Seam   string `json:"seam"`
	Detail string `json:"detail"`
}

// Sink receives conformance trace steps. A nil Sink is a zero-cost no-op.
type Sink interface {
	Record(step TraceStep)
	Close() error
}

// FileSink appends NDJSON trace steps to a file on disk.
type FileSink struct {
	mu   sync.Mutex
	file *os.File
	seq  atomic.Uint64
}

// NewFileSink opens (or creates) path for appending NDJSON conformance traces.
func NewFileSink(path string) (*FileSink, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return nil, fmt.Errorf("conformance: opening trace file %q: %w", path, err)
	}
	return &FileSink{file: f}, nil
}

// SinkFromEnv returns a FileSink when SUPERSCHEMATIC_CONFORMANCE_TRACE is set
// to a non-empty path, or (nil, nil) when unset (zero allocation, zero I/O).
func SinkFromEnv() (Sink, error) {
	path := strings.TrimSpace(os.Getenv(EnvVar))
	if path == "" {
		return nil, nil
	}
	return NewFileSink(path)
}

// Record assigns the next monotonic sequence number and appends step as one
// NDJSON line.
func (s *FileSink) Record(step TraceStep) {
	if s == nil {
		return
	}
	step.SchemaVersion = SchemaVersion
	if step.RuntimeLang == "" {
		step.RuntimeLang = RuntimeLang
	}
	step.Seq = s.seq.Add(1)
	line, err := json.Marshal(step)
	if err != nil {
		return
	}
	line = append(line, '\n')
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.file != nil {
		_, _ = s.file.Write(line)
	}
}

// Close closes the underlying trace file.
func (s *FileSink) Close() error {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.file == nil {
		return nil
	}
	err := s.file.Close()
	s.file = nil
	return err
}

// MemorySink collects conformance trace steps in memory for tests.
type MemorySink struct {
	mu    sync.Mutex
	steps []TraceStep
	seq   atomic.Uint64
}

// NewMemorySink creates an in-memory trace collector for tests.
func NewMemorySink() *MemorySink {
	return &MemorySink{}
}

// Record stores step with the next monotonic sequence number.
func (s *MemorySink) Record(step TraceStep) {
	if s == nil {
		return
	}
	step.SchemaVersion = SchemaVersion
	if step.RuntimeLang == "" {
		step.RuntimeLang = RuntimeLang
	}
	step.Seq = s.seq.Add(1)
	s.mu.Lock()
	s.steps = append(s.steps, step)
	s.mu.Unlock()
}

// Close satisfies Sink.
func (s *MemorySink) Close() error { return nil }

// Steps returns a snapshot copy of all recorded steps.
func (s *MemorySink) Steps() []TraceStep {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]TraceStep, len(s.steps))
	copy(out, s.steps)
	return out
}

// NDJSON renders all collected steps as NDJSON bytes.
func (s *MemorySink) NDJSON() ([]byte, error) {
	steps := s.Steps()
	var buf bytes.Buffer
	for _, st := range steps {
		line, err := json.Marshal(st)
		if err != nil {
			return nil, err
		}
		buf.Write(line)
		buf.WriteByte('\n')
	}
	return buf.Bytes(), nil
}

// WriteFile writes all collected steps to path as NDJSON.
func (s *MemorySink) WriteFile(path string) error {
	data, err := s.NDJSON()
	if err != nil {
		return err
	}
	return os.WriteFile(path, data, 0o600)
}

// Reset clears collected steps and resets the sequence counter.
func (s *MemorySink) Reset() {
	s.mu.Lock()
	s.steps = nil
	s.mu.Unlock()
	s.seq.Store(0)
}

// HashLabel returns a deterministic, secret-free opaque SHA-256 label
// ("sha256:<32-hex>") for a principal, host, or other identifier. Returns ""
// for an empty string.
func HashLabel(raw string) string {
	if raw == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(raw))
	return "sha256:" + hex.EncodeToString(sum[:16])
}

// RequestState holds mutable per-request conformance metadata attached to
// context.Context only when tracing is active.
type RequestState struct {
	mu             sync.RWMutex
	sink           Sink
	requestID      string
	service        string
	route          string
	operation      string
	resolvedTenant string
	actorLabel     string
	actorKind      string
	actingFor      string
	authVerdict    string
}

type stateContextKey struct{}

// WithRequest attaches an active conformance RequestState to ctx. If sink is
// nil, ctx is returned unchanged with zero allocation.
func WithRequest(ctx context.Context, sink Sink, service, requestID string) context.Context {
	if sink == nil {
		return ctx
	}
	if requestID == "" {
		requestID = newOpaqueRequestID()
	}
	if service == "" {
		service = "service"
	}
	st := &RequestState{
		sink:        sink,
		requestID:   requestID,
		service:     service,
		actorLabel:  ActorKindAnonymous,
		actorKind:   ActorKindAnonymous,
		authVerdict: AuthVerdictNone,
	}
	return context.WithValue(ctx, stateContextKey{}, st)
}

// StateFromContext returns the active RequestState, or nil when tracing is
// disabled.
func StateFromContext(ctx context.Context) *RequestState {
	if ctx == nil {
		return nil
	}
	st, _ := ctx.Value(stateContextKey{}).(*RequestState)
	return st
}

// Active reports whether conformance tracing is active on ctx.
func Active(ctx context.Context) bool {
	st := StateFromContext(ctx)
	return st != nil && st.sink != nil
}

// SetRoute records the canonical route and operation name on the active
// request state. No-op when tracing is disabled.
func SetRoute(ctx context.Context, route, operation string) {
	st := StateFromContext(ctx)
	if st == nil {
		return
	}
	st.mu.Lock()
	st.route = route
	st.operation = operation
	st.mu.Unlock()
}

// RouteOf returns the route and operation recorded on ctx, or ("", "").
func RouteOf(ctx context.Context) (string, string) {
	st := StateFromContext(ctx)
	if st == nil {
		return "", ""
	}
	st.mu.RLock()
	defer st.mu.RUnlock()
	return st.route, st.operation
}

// SetResolvedTenant updates the request's opaque resolved tenant label.
func SetResolvedTenant(ctx context.Context, tenantID string) {
	st := StateFromContext(ctx)
	if st == nil {
		return
	}
	st.mu.Lock()
	st.resolvedTenant = tenantID
	st.mu.Unlock()
}

// SetActor updates the request's opaque hashed actor label, kind, and optional
// acting_for label. Raw subjects are hashed automatically.
func SetActor(ctx context.Context, subject, kind, actingFor string) {
	st := StateFromContext(ctx)
	if st == nil {
		return
	}
	st.mu.Lock()
	if subject == "" {
		st.actorLabel = ActorKindAnonymous
		st.actorKind = ActorKindAnonymous
	} else {
		st.actorLabel = HashLabel(subject)
		if kind == "" {
			kind = ActorKindUser
		}
		st.actorKind = kind
	}
	if actingFor != "" {
		st.actingFor = HashLabel(actingFor)
	}
	st.mu.Unlock()
}

// SetAuthVerdict updates the request's current auth_verdict ("none", "allow", "deny").
func SetAuthVerdict(ctx context.Context, verdict string) {
	st := StateFromContext(ctx)
	if st == nil {
		return
	}
	st.mu.Lock()
	st.authVerdict = verdict
	st.mu.Unlock()
}

func (st *RequestState) snapshot() (sink Sink, requestID, service string, abs AbstractState) {
	st.mu.RLock()
	defer st.mu.RUnlock()
	label := st.actorLabel
	if label == "" {
		label = ActorKindAnonymous
	}
	kind := st.actorKind
	if kind == "" {
		kind = ActorKindAnonymous
	}
	verdict := st.authVerdict
	if verdict == "" {
		verdict = AuthVerdictNone
	}
	return st.sink, st.requestID, st.service, AbstractState{
		ResolvedTenant: st.resolvedTenant,
		ActorLabel:     label,
		ActorKind:      kind,
		ActingFor:      st.actingFor,
		AuthVerdict:    verdict,
	}
}

// Record emits an action step on ctx if conformance tracing is active.
func Record(ctx context.Context, action any) {
	st := StateFromContext(ctx)
	if st == nil || st.sink == nil {
		return
	}
	sink, reqID, service, abs := st.snapshot()
	sink.Record(TraceStep{
		SchemaVersion: SchemaVersion,
		RequestID:     reqID,
		Service:       service,
		RuntimeLang:   RuntimeLang,
		AbstractState: abs,
		Action:        action,
	})
}

// SeamGuard arms a critical security or state-transition seam. Always pair
// with `defer guard.Close()`. If the seam exits (via early return or panic)
// without calling guard.Record(action), Close emits an ImplBug coverage breach.
//
// When tracing is disabled, Arm returns a zero-value SeamGuard with zero heap
// allocations and Close is a single nil check.
type SeamGuard struct {
	state    *RequestState
	seam     string
	recorded bool
}

// Arm returns a SeamGuard for seam on ctx. Zero allocations when tracing is off.
func Arm(ctx context.Context, seam string) SeamGuard {
	st := StateFromContext(ctx)
	if st == nil || st.sink == nil {
		return SeamGuard{}
	}
	return SeamGuard{state: st, seam: seam}
}

// Record records action on the armed seam and disarms the ImplBug guard.
func (g *SeamGuard) Record(action any) {
	if g == nil || g.state == nil {
		return
	}
	g.recorded = true
	sink, reqID, service, abs := g.state.snapshot()
	sink.Record(TraceStep{
		SchemaVersion: SchemaVersion,
		RequestID:     reqID,
		Service:       service,
		RuntimeLang:   RuntimeLang,
		AbstractState: abs,
		Action:        action,
	})
}

// Close finalizes the seam guard. Call via `defer guard.Close()`. If the seam
// was armed and exited without calling Record, Close emits ImplBug.
func (g *SeamGuard) Close() {
	if g == nil || g.state == nil || g.recorded {
		return
	}
	g.recorded = true
	sink, reqID, service, abs := g.state.snapshot()
	sink.Record(TraceStep{
		SchemaVersion: SchemaVersion,
		RequestID:     reqID,
		Service:       service,
		RuntimeLang:   RuntimeLang,
		AbstractState: abs,
		Action: ImplBugAction{
			Type:   "ImplBug",
			Seam:   g.seam,
			Detail: "seam exited without recording action",
		},
	})
}

// ErrorObserver is implemented by the response writer wrapper installed by
// Middleware when tracing is active, allowing response.writeProblemJSON to
// emit ErrorEmit even when callers do not pass context.Context.
type ErrorObserver interface {
	ObserveError(status int, code string)
}

type traceResponseWriter struct {
	http.ResponseWriter
	state *RequestState
}

func (w *traceResponseWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

func (w *traceResponseWriter) ObserveError(status int, code string) {
	if w.state == nil || w.state.sink == nil {
		return
	}
	resolvedCode := code
	if resolvedCode == "" {
		resolvedCode = DefaultCodeForStatus(status)
	}
	inAlphabet := IsSanitizedCode(resolvedCode)
	sink, reqID, service, abs := w.state.snapshot()
	sink.Record(TraceStep{
		SchemaVersion: SchemaVersion,
		RequestID:     reqID,
		Service:       service,
		RuntimeLang:   RuntimeLang,
		AbstractState: abs,
		Action: ErrorEmitAction{
			Type:                "ErrorEmit",
			Status:              status,
			Code:                resolvedCode,
			InSanitizedAlphabet: inAlphabet,
		},
	})
}

// ObserveErrorWriter walks ResponseWriter wrappers via Unwrap() and records an
// ErrorEmit if conformance tracing is active on this response. Zero-cost no-op
// when tracing is disabled.
func ObserveErrorWriter(w http.ResponseWriter, status int, code string) {
	for w != nil {
		if obs, ok := w.(ErrorObserver); ok {
			obs.ObserveError(status, code)
			return
		}
		unwrapper, ok := w.(interface{ Unwrap() http.ResponseWriter })
		if !ok {
			return
		}
		w = unwrapper.Unwrap()
	}
}

// Middleware installs conformance tracing on every HTTP request when sink is
// non-nil. When sink is nil, it returns next directly with zero overhead.
func Middleware(service string, sink Sink) func(http.Handler) http.Handler {
	if sink == nil {
		return func(next http.Handler) http.Handler {
			return next
		}
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			reqID := r.Header.Get("X-Request-Id")
			if reqID == "" {
				reqID = newOpaqueRequestID()
			}
			ctx := WithRequest(r.Context(), sink, service, reqID)
			st := StateFromContext(ctx)
			tw := &traceResponseWriter{ResponseWriter: w, state: st}
			next.ServeHTTP(tw, r.WithContext(ctx))
		})
	}
}

// DefaultCodeForStatus maps an HTTP error status to its closed RFC 9457 code
// when a caller omits an explicit code.
func DefaultCodeForStatus(status int) string {
	switch status {
	case http.StatusBadRequest:
		return "bad_request"
	case http.StatusUnauthorized:
		return "unauthorized"
	case http.StatusForbidden:
		return "forbidden"
	case http.StatusNotFound:
		return "not_found"
	case http.StatusMethodNotAllowed:
		return "method_not_allowed"
	case http.StatusConflict:
		return "conflict"
	case http.StatusGone:
		return "gone"
	case http.StatusPreconditionFailed:
		return "precondition_failed"
	case http.StatusRequestEntityTooLarge:
		return "payload_too_large"
	case http.StatusUnsupportedMediaType:
		return "unsupported_media_type"
	case http.StatusUnprocessableEntity:
		return "unprocessable_entity"
	case http.StatusTooManyRequests:
		return "too_many_requests"
	case http.StatusNotImplemented:
		return "not_implemented"
	case http.StatusServiceUnavailable:
		return "service_unavailable"
	case http.StatusGatewayTimeout:
		return "gateway_timeout"
	default:
		if status >= 500 {
			return "internal_error"
		}
		return "bad_request"
	}
}

var knownSanitizedCodes = map[string]bool{
	"bad_request":              true,
	"invalid_input":            true,
	"unauthorized":             true,
	"forbidden":                true,
	"service_unauthorized":     true,
	"service_forbidden":        true,
	"not_found":                true,
	"method_not_allowed":       true,
	"conflict":                 true,
	"gone":                     true,
	"precondition_failed":      true,
	"payload_too_large":        true,
	"unsupported_media_type":   true,
	"unprocessable_entity":     true,
	"too_many_requests":        true,
	"internal":                 true,
	"internal_error":           true,
	"not_implemented":          true,
	"service_unavailable":      true,
	"gateway_timeout":          true,
	"invalid_signature":        true,
	"client_too_old":           true,
	"idempotency_conflict":     true,
	"idempotency_in_progress":  true,
	"invalid_state_transition": true,
	"fence_conflict":           true,
	"version_conflict":         true,
	"permission_denied":        true,
	"authentication_required":  true,
	"rate_limited":             true,
	"validation_failed":        true,
	"cross_origin":             true,
	"invalid_credentials":      true,
	"pending_approval":         true,
	"invalid_permission":       true,
	"not_pending":              true,
}

// IsSanitizedCode reports whether code belongs to the closed RFC 9457 alphabet.
func IsSanitizedCode(code string) bool {
	return knownSanitizedCodes[code]
}

func newOpaqueRequestID() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return "req_" + hex.EncodeToString(b[:])
}
