// Package conformance implements the independent schema-derived runtime
// conformance trace checker and TLA+ exporter (#928).
//
// Independence rule: this package imports only the Go standard library and
// github.com/parable-work/superschematic/ir. It never imports generated code,
// runtime/http, runtime/schema, or any generator helper so a defect in a
// shared helper cannot mask itself during trace replay.
package conformance

import (
	"bufio"
	"bytes"
	_ "embed"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
)

// TraceSchemaJSON is the committed JSON Schema for one NDJSON TraceStep line.
//
//go:embed trace.schema.json
var TraceSchemaJSON []byte

// SchemaVersion is the current NDJSON conformance trace format version.
const SchemaVersion = 1

// Closed runtime language identifiers.
const (
	RuntimeLangGo   = "go"
	RuntimeLangTS   = "ts"
	RuntimeLangRust = "rust"
)

// Closed verdict values.
const (
	VerdictAllow = "allow"
	VerdictDeny  = "deny"
)

// Closed auth verdict values for AbstractState.
const (
	AuthVerdictNone  = "none"
	AuthVerdictAllow = "allow"
	AuthVerdictDeny  = "deny"
)

// Closed actor kind values.
const (
	ActorKindAnonymous = "anonymous"
	ActorKindUser      = "user"
	ActorKindParty     = "party"
	ActorKindAgent     = "agent"
	ActorKindExtension = "extension"
	ActorKindService   = "service"
	ActorKindSystem    = "system"
)

// Closed action type tags.
const (
	ActionAuthCheck              = "AuthCheck"
	ActionTenantResolve          = "TenantResolve"
	ActionAudienceRead           = "AudienceRead"
	ActionWriteRow               = "WriteRow"
	ActionStateMachineTransition = "StateMachineTransition"
	ActionFenceAdvance           = "FenceAdvance"
	ActionGrantCheck             = "GrantCheck"
	ActionErrorEmit              = "ErrorEmit"
	ActionImplBug                = "ImplBug"
)

// AllActionTypes lists every valid action tag in the closed trace union.
var AllActionTypes = []string{
	ActionAuthCheck,
	ActionTenantResolve,
	ActionAudienceRead,
	ActionWriteRow,
	ActionStateMachineTransition,
	ActionFenceAdvance,
	ActionGrantCheck,
	ActionErrorEmit,
	ActionImplBug,
}

// ValidActionType reports whether name is one of the closed trace action tags.
func ValidActionType(name string) bool {
	for _, a := range AllActionTypes {
		if a == name {
			return true
		}
	}
	return false
}

// TraceStep is one line of an NDJSON conformance trace.
type TraceStep struct {
	SchemaVersion int           `json:"schema_version"`
	Seq           uint64        `json:"seq"`
	RequestID     string        `json:"request_id"`
	Service       string        `json:"service"`
	RuntimeLang   string        `json:"runtime_lang"`
	AbstractState AbstractState `json:"abstract_state"`
	Action        TraceAction   `json:"action"`
}

// AbstractState summarizes the request's security context at the time an
// action was recorded, using opaque secret-free labels.
type AbstractState struct {
	ResolvedTenant string `json:"resolved_tenant,omitempty"`
	ActorLabel     string `json:"actor_label"`
	ActorKind      string `json:"actor_kind"`
	ActingFor      string `json:"acting_for,omitempty"`
	AuthVerdict    string `json:"auth_verdict"`
}

// RowLabel is an opaque per-row observation inside an AudienceRead action.
type RowLabel struct {
	RowID               string `json:"row_id"`
	TenantLabel         string `json:"tenant_label,omitempty"`
	EffectiveAudienceOK bool   `json:"effective_audience_ok"`
}

// TraceAction is the closed tagged union of conformance trace actions.
// Exactly one payload pointer is non-nil matching Type.
type TraceAction struct {
	Type                   string                        `json:"type"`
	AuthCheck              *AuthCheckAction              `json:"-"`
	TenantResolve          *TenantResolveAction          `json:"-"`
	AudienceRead           *AudienceReadAction           `json:"-"`
	WriteRow               *WriteRowAction               `json:"-"`
	StateMachineTransition *StateMachineTransitionAction `json:"-"`
	FenceAdvance           *FenceAdvanceAction           `json:"-"`
	GrantCheck             *GrantCheckAction             `json:"-"`
	ErrorEmit              *ErrorEmitAction              `json:"-"`
	ImplBug                *ImplBugAction                `json:"-"`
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

// TenantResolveAction records a tenant resolution decision at the transport seam.
type TenantResolveAction struct {
	Type           string `json:"type"`
	BoundHostLabel string `json:"bound_host_label"`
	ClaimedTenant  string `json:"claimed_tenant,omitempty"`
	ResolvedTenant string `json:"resolved_tenant"`
	Verdict        string `json:"verdict"`
}

// AudienceReadAction records rows returned from an @audience or @tenantScoped read.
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

// GrantCheckAction records verification of an @accessGrants grant.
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

// MarshalJSON encodes the active variant of the TraceAction tagged union.
func (a TraceAction) MarshalJSON() ([]byte, error) {
	switch a.Type {
	case ActionAuthCheck:
		v := *a.AuthCheck
		v.Type = ActionAuthCheck
		return json.Marshal(v)
	case ActionTenantResolve:
		v := *a.TenantResolve
		v.Type = ActionTenantResolve
		return json.Marshal(v)
	case ActionAudienceRead:
		v := *a.AudienceRead
		v.Type = ActionAudienceRead
		return json.Marshal(v)
	case ActionWriteRow:
		v := *a.WriteRow
		v.Type = ActionWriteRow
		return json.Marshal(v)
	case ActionStateMachineTransition:
		v := *a.StateMachineTransition
		v.Type = ActionStateMachineTransition
		return json.Marshal(v)
	case ActionFenceAdvance:
		v := *a.FenceAdvance
		v.Type = ActionFenceAdvance
		return json.Marshal(v)
	case ActionGrantCheck:
		v := *a.GrantCheck
		v.Type = ActionGrantCheck
		return json.Marshal(v)
	case ActionErrorEmit:
		v := *a.ErrorEmit
		v.Type = ActionErrorEmit
		return json.Marshal(v)
	case ActionImplBug:
		v := *a.ImplBug
		v.Type = ActionImplBug
		return json.Marshal(v)
	default:
		return nil, fmt.Errorf("unknown trace action type %q", a.Type)
	}
}

// UnmarshalJSON strictly decodes one variant of the TraceAction closed union.
func (a *TraceAction) UnmarshalJSON(data []byte) error {
	var disc struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(data, &disc); err != nil {
		return fmt.Errorf("decoding action discriminator: %w", err)
	}
	if disc.Type == "" {
		return fmt.Errorf("action missing required \"type\" field")
	}
	decodeStrict := func(dst any) error {
		dec := json.NewDecoder(bytes.NewReader(data))
		dec.DisallowUnknownFields()
		return dec.Decode(dst)
	}
	*a = TraceAction{Type: disc.Type}
	switch disc.Type {
	case ActionAuthCheck:
		var v AuthCheckAction
		if err := decodeStrict(&v); err != nil {
			return err
		}
		if v.Route == "" {
			return fmt.Errorf("AuthCheck missing required \"route\"")
		}
		if v.Verdict != VerdictAllow && v.Verdict != VerdictDeny {
			return fmt.Errorf("AuthCheck invalid verdict %q", v.Verdict)
		}
		if v.RequiredPermissions == nil {
			v.RequiredPermissions = []string{}
		}
		a.AuthCheck = &v
	case ActionTenantResolve:
		var v TenantResolveAction
		if err := decodeStrict(&v); err != nil {
			return err
		}
		if v.Verdict != VerdictAllow && v.Verdict != VerdictDeny {
			return fmt.Errorf("TenantResolve invalid verdict %q", v.Verdict)
		}
		a.TenantResolve = &v
	case ActionAudienceRead:
		var v AudienceReadAction
		if err := decodeStrict(&v); err != nil {
			return err
		}
		if v.Table == "" {
			return fmt.Errorf("AudienceRead missing required \"table\"")
		}
		if v.Count < 0 {
			return fmt.Errorf("AudienceRead count %d must be >= 0", v.Count)
		}
		if v.RowLabels == nil {
			v.RowLabels = []RowLabel{}
		}
		a.AudienceRead = &v
	case ActionWriteRow:
		var v WriteRowAction
		if err := decodeStrict(&v); err != nil {
			return err
		}
		if v.Table == "" || v.RowID == "" {
			return fmt.Errorf("WriteRow missing required \"table\" or \"row_id\"")
		}
		switch v.CreatedOrUpdated {
		case "created", "updated", "deleted":
		default:
			return fmt.Errorf("WriteRow invalid created_or_updated %q", v.CreatedOrUpdated)
		}
		a.WriteRow = &v
	case ActionStateMachineTransition:
		var v StateMachineTransitionAction
		if err := decodeStrict(&v); err != nil {
			return err
		}
		if v.Table == "" || v.RowID == "" || v.Field == "" {
			return fmt.Errorf("StateMachineTransition missing required \"table\", \"row_id\", or \"field\"")
		}
		a.StateMachineTransition = &v
	case ActionFenceAdvance:
		var v FenceAdvanceAction
		if err := decodeStrict(&v); err != nil {
			return err
		}
		if v.Table == "" || v.RowID == "" || v.Field == "" {
			return fmt.Errorf("FenceAdvance missing required \"table\", \"row_id\", or \"field\"")
		}
		a.FenceAdvance = &v
	case ActionGrantCheck:
		var v GrantCheckAction
		if err := decodeStrict(&v); err != nil {
			return err
		}
		if v.GrantID == "" || v.HolderLabel == "" {
			return fmt.Errorf("GrantCheck missing required \"grant_id\" or \"holder_label\"")
		}
		if v.Verdict != VerdictAllow && v.Verdict != VerdictDeny {
			return fmt.Errorf("GrantCheck invalid verdict %q", v.Verdict)
		}
		a.GrantCheck = &v
	case ActionErrorEmit:
		var v ErrorEmitAction
		if err := decodeStrict(&v); err != nil {
			return err
		}
		if v.Status < 400 || v.Status > 599 {
			return fmt.Errorf("ErrorEmit status %d outside 400..599", v.Status)
		}
		a.ErrorEmit = &v
	case ActionImplBug:
		var v ImplBugAction
		if err := decodeStrict(&v); err != nil {
			return err
		}
		if v.Seam == "" {
			return fmt.Errorf("ImplBug missing required \"seam\"")
		}
		a.ImplBug = &v
	default:
		return fmt.Errorf("unknown trace action type %q", disc.Type)
	}
	return nil
}

// ParseTrace reads NDJSON trace steps from r and validates every line's
// schema version, required fields, closed enums, and tagged action union.
func ParseTrace(r io.Reader) ([]TraceStep, error) {
	scanner := bufio.NewScanner(r)
	// Allow lines up to 16 MiB (e.g. large AudienceRead row_labels arrays).
	scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)

	var steps []TraceStep
	lineNum := 0
	for scanner.Scan() {
		lineNum++
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		var step TraceStep
		dec := json.NewDecoder(strings.NewReader(line))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&step); err != nil {
			return nil, fmt.Errorf("trace line %d: %w", lineNum, err)
		}
		if err := validateStep(&step); err != nil {
			return nil, fmt.Errorf("trace line %d: %w", lineNum, err)
		}
		steps = append(steps, step)
	}
	if err := scanner.Err(); err != nil {
		return nil, fmt.Errorf("reading trace: %w", err)
	}
	return steps, nil
}

// ParseTraceFile opens path and parses it as an NDJSON conformance trace.
func ParseTraceFile(path string) ([]TraceStep, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return ParseTrace(f)
}

func validateStep(step *TraceStep) error {
	if step.SchemaVersion != SchemaVersion {
		return fmt.Errorf("unsupported schema_version %d (expected %d)", step.SchemaVersion, SchemaVersion)
	}
	if step.Seq == 0 {
		return fmt.Errorf("seq must be >= 1")
	}
	if step.RequestID == "" {
		return fmt.Errorf("request_id must not be empty")
	}
	if step.Service == "" {
		return fmt.Errorf("service must not be empty")
	}
	switch step.RuntimeLang {
	case RuntimeLangGo, RuntimeLangTS, RuntimeLangRust:
	default:
		return fmt.Errorf("invalid runtime_lang %q (expected go, ts, or rust)", step.RuntimeLang)
	}
	if step.AbstractState.ActorLabel == "" {
		return fmt.Errorf("abstract_state.actor_label must not be empty")
	}
	switch step.AbstractState.ActorKind {
	case ActorKindAnonymous, ActorKindUser, ActorKindParty, ActorKindAgent, ActorKindExtension, ActorKindService, ActorKindSystem:
	default:
		return fmt.Errorf("invalid abstract_state.actor_kind %q", step.AbstractState.ActorKind)
	}
	switch step.AbstractState.AuthVerdict {
	case AuthVerdictNone, AuthVerdictAllow, AuthVerdictDeny:
	default:
		return fmt.Errorf("invalid abstract_state.auth_verdict %q", step.AbstractState.AuthVerdict)
	}
	if step.Action.Type == "" {
		return fmt.Errorf("action is required")
	}
	return nil
}
