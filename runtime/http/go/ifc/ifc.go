// Package ifc implements the information-flow control (IFC) confidentiality
// lattice, ordered classification policies, FlowState persistence snapshots,
// egress checking, and sandbox boundary rules for @agents runs (#924).
//
// Its decisions and canonical JSON snapshots are held byte-for-byte to
// runtime/http/testdata/ifc_parity.json alongside superschematic-ifc (Rust),
// @superschematic/rules (WASM), runtime/rules/go (cgo), and
// @superschematic/http-runtime (TypeScript).
package ifc

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
)

// SnapshotVersion is the persisted FlowState JSON snapshot version.
const SnapshotVersion = 1

// DefaultUniverse is the default universe identifier for single-tenant runs.
const DefaultUniverse = "default"

// Enforcement modes configured on @agents("definitions").
const (
	ModeEnforce       = "enforce"
	ModeAskDeclassify = "ask-declassify"
	ModeAuditOnly     = "audit-only"
)

// Error codes matching superschematic-ifc and HTTP RFC 9457 responses.
const (
	CodeCrossUniverse           = "cross_universe"
	CodeEgressWidensReaders     = "egress_widens_readers"
	CodeClassificationDowngrade = "classification_downgrade"
)

// ReaderSetKind discriminates Everyone vs Only.
const (
	ReadersEveryone = "everyone"
	ReadersOnly     = "only"
)

// ReaderSet is a confidentiality lattice element over principals.
type ReaderSet struct {
	Kind       string   `json:"kind"`
	Principals []string `json:"principals,omitempty"`
}

// MarshalJSON ensures Only always serializes "principals": [...] (including []).
func (r ReaderSet) MarshalJSON() ([]byte, error) {
	n := r.Normalize()
	if n.Kind == ReadersEveryone {
		return json.Marshal(struct {
			Kind string `json:"kind"`
		}{Kind: ReadersEveryone})
	}
	principals := n.Principals
	if principals == nil {
		principals = []string{}
	}
	return json.Marshal(struct {
		Kind       string   `json:"kind"`
		Principals []string `json:"principals"`
	}{Kind: ReadersOnly, Principals: principals})
}

// Everyone returns the bottom reader set (readable by all principals in universe).
func Everyone() ReaderSet {
	return ReaderSet{Kind: ReadersEveryone}
}

// Only returns a restricted reader set over the sorted, deduplicated principals.
func Only(principals ...string) ReaderSet {
	return ReaderSet{Kind: ReadersOnly, Principals: sortedUnique(principals)}
}

// Empty returns the top reader set Only({}) (empty intersection).
func Empty() ReaderSet {
	return ReaderSet{Kind: ReadersOnly, Principals: []string{}}
}

// Normalize returns a canonical ReaderSet.
func (r ReaderSet) Normalize() ReaderSet {
	if r.Kind == "" || r.Kind == ReadersEveryone {
		return Everyone()
	}
	return Only(r.Principals...)
}

// IsEveryone reports whether r is Everyone.
func (r ReaderSet) IsEveryone() bool {
	return r.Kind == "" || r.Kind == ReadersEveryone
}

// IsEmpty reports whether r is Only({}).
func (r ReaderSet) IsEmpty() bool {
	return r.Kind == ReadersOnly && len(r.Principals) == 0
}

// Contains reports whether principal is admitted by r.
func (r ReaderSet) Contains(principal string) bool {
	if r.IsEveryone() {
		return true
	}
	return slices.Contains(r.Principals, principal)
}

// Join computes the lattice least upper bound: Everyone is identity;
// Only(L) join Only(R) = Only(L intersection R).
func (r ReaderSet) Join(other ReaderSet) ReaderSet {
	a := r.Normalize()
	b := other.Normalize()
	if a.IsEveryone() {
		return b
	}
	if b.IsEveryone() {
		return a
	}
	right := make(map[string]bool, len(b.Principals))
	for _, p := range b.Principals {
		right[p] = true
	}
	out := make([]string, 0)
	for _, p := range a.Principals {
		if right[p] {
			out = append(out, p)
		}
	}
	return ReaderSet{Kind: ReadersOnly, Principals: out}
}

// Meet computes the lattice greatest lower bound: Everyone absorbs;
// Only(L) meet Only(R) = Only(L union R).
func (r ReaderSet) Meet(other ReaderSet) ReaderSet {
	a := r.Normalize()
	b := other.Normalize()
	if a.IsEveryone() || b.IsEveryone() {
		return Everyone()
	}
	combined := make([]string, 0, len(a.Principals)+len(b.Principals))
	combined = append(combined, a.Principals...)
	combined = append(combined, b.Principals...)
	return Only(combined...)
}

// CanFlowTo reports whether r may flow to dest without adding unauthorized readers.
func (r ReaderSet) CanFlowTo(dest ReaderSet) bool {
	a := r.Normalize()
	b := dest.Normalize()
	if a.IsEveryone() {
		return true
	}
	if b.IsEveryone() {
		return false
	}
	allowed := make(map[string]bool, len(a.Principals))
	for _, p := range a.Principals {
		allowed[p] = true
	}
	for _, p := range b.Principals {
		if !allowed[p] {
			return false
		}
	}
	return true
}

// ClassificationPolicy defines strictly ordered confidentiality levels.
type ClassificationPolicy struct {
	Name   string   `json:"name"`
	Levels []string `json:"levels"`
}

// TableClassification binds a table to a policy via a dynamic field or static level.
type TableClassification struct {
	Policy             string `json:"policy"`
	Field              string `json:"field,omitempty"`
	Level              string `json:"level,omitempty"`
	Monotonic          bool   `json:"monotonic,omitempty"`
	OverridePermission string `json:"overridePermission,omitempty"`
}

// PolicyRegistry resolves classification policy level names to indices.
type PolicyRegistry struct {
	policies map[string]ClassificationPolicy
}

// NewPolicyRegistry validates and indexes a slice of policies.
func NewPolicyRegistry(policies ...ClassificationPolicy) (*PolicyRegistry, error) {
	reg := &PolicyRegistry{policies: map[string]ClassificationPolicy{}}
	for _, p := range policies {
		if err := reg.Register(p); err != nil {
			return nil, err
		}
	}
	return reg, nil
}

// Register adds a validated policy to the registry.
func (r *PolicyRegistry) Register(p ClassificationPolicy) error {
	if strings.TrimSpace(p.Name) == "" {
		return errors.New("ifc: classification policy name must not be empty")
	}
	if len(p.Levels) == 0 {
		return fmt.Errorf("ifc: classification policy %q must declare at least one level", p.Name)
	}
	if _, exists := r.policies[p.Name]; exists {
		return fmt.Errorf("ifc: duplicate classification policy %q", p.Name)
	}
	seen := map[string]bool{}
	levels := make([]string, len(p.Levels))
	for i, lvl := range p.Levels {
		if strings.TrimSpace(lvl) == "" {
			return fmt.Errorf("ifc: classification policy %q contains an empty level", p.Name)
		}
		if seen[lvl] {
			return fmt.Errorf("ifc: classification policy %q lists level %q more than once", p.Name, lvl)
		}
		seen[lvl] = true
		levels[i] = lvl
	}
	r.policies[p.Name] = ClassificationPolicy{Name: p.Name, Levels: levels}
	return nil
}

// Get looks up a policy by name.
func (r *PolicyRegistry) Get(name string) (ClassificationPolicy, bool) {
	if r == nil {
		return ClassificationPolicy{}, false
	}
	p, ok := r.policies[name]
	return p, ok
}

// ResolveLevel maps (policy, levelName) to its zero-based rank.
func (r *PolicyRegistry) ResolveLevel(policy, level string) (int, error) {
	if r == nil {
		return 0, fmt.Errorf("ifc: unknown classification policy %q", policy)
	}
	p, ok := r.policies[policy]
	if !ok {
		return 0, fmt.Errorf("ifc: unknown classification policy %q", policy)
	}
	idx := slices.Index(p.Levels, level)
	if idx < 0 {
		return 0, fmt.Errorf("ifc: unknown level %q in classification policy %q", level, policy)
	}
	return idx, nil
}

// LevelName resolves a (policy, index) back to its level name, if known.
func (r *PolicyRegistry) LevelName(policy string, index int) (string, bool) {
	if r == nil {
		return "", false
	}
	p, ok := r.policies[policy]
	if !ok || index < 0 || index >= len(p.Levels) {
		return "", false
	}
	return p.Levels[index], true
}

// Label is a confidentiality label over a universe, reader set, and clearances.
type Label struct {
	Universe        string            `json:"universe"`
	Readers         ReaderSet         `json:"readers"`
	Clearances      map[string]int    `json:"clearances"`
	ClearanceLevels map[string]string `json:"clearanceLevels,omitempty"`
}

// PublicLabel returns a public label within universe.
func PublicLabel(universe string) Label {
	if universe == "" {
		universe = DefaultUniverse
	}
	return Label{Universe: universe, Readers: Everyone(), Clearances: map[string]int{}}
}

// RestrictedLabel returns a label restricted to explicit principals.
func RestrictedLabel(universe string, principals []string, clearances map[string]int) Label {
	if universe == "" {
		universe = DefaultUniverse
	}
	return Label{
		Universe:   universe,
		Readers:    Only(principals...),
		Clearances: normalizeClearances(clearances),
	}
}

// Resolve resolves any named ClearanceLevels using reg and returns a canonical Label.
func (l Label) Resolve(reg *PolicyRegistry) (Label, error) {
	clearances := normalizeClearances(l.Clearances)
	for _, policy := range sortedKeys(l.ClearanceLevels) {
		idx, err := reg.ResolveLevel(policy, l.ClearanceLevels[policy])
		if err != nil {
			return Label{}, err
		}
		if idx > clearances[policy] {
			clearances[policy] = idx
		}
	}
	return Label{
		Universe:   l.Universe,
		Readers:    l.Readers.Normalize(),
		Clearances: normalizeClearances(clearances),
	}, nil
}

// Join combines two labels, failing with CrossUniverse if universes differ.
func (l Label) Join(other Label) (Label, *EgressError) {
	if l.Universe != other.Universe {
		return Label{}, &EgressError{
			Code:        CodeCrossUniverse,
			Observed:    l.Universe,
			Destination: other.Universe,
		}
	}
	return Label{
		Universe:   l.Universe,
		Readers:    l.Readers.Join(other.Readers),
		Clearances: joinClearances(l.Clearances, other.Clearances),
	}, nil
}

// CheckFlowTo verifies l may flow to dest.
func (l Label) CheckFlowTo(dest Label, reg *PolicyRegistry) *EgressError {
	if l.Universe != dest.Universe {
		return &EgressError{
			Code:        CodeCrossUniverse,
			Observed:    l.Universe,
			Destination: dest.Universe,
		}
	}
	srcReaders := l.Readers.Normalize()
	dstReaders := dest.Readers.Normalize()
	if !srcReaders.CanFlowTo(dstReaders) {
		if dstReaders.IsEveryone() {
			return &EgressError{
				Code:                  CodeEgressWidensReaders,
				AddedReaders:          []string{},
				DestinationIsEveryone: true,
				EmptyReaderSet:        srcReaders.IsEmpty(),
			}
		}
		allowed := make(map[string]bool, len(srcReaders.Principals))
		for _, p := range srcReaders.Principals {
			allowed[p] = true
		}
		added := []string{}
		for _, p := range dstReaders.Principals {
			if !allowed[p] {
				added = append(added, p)
			}
		}
		return &EgressError{
			Code:                  CodeEgressWidensReaders,
			AddedReaders:          added,
			DestinationIsEveryone: false,
			EmptyReaderSet:        srcReaders.IsEmpty(),
		}
	}
	srcClear := normalizeClearances(l.Clearances)
	dstClear := normalizeClearances(dest.Clearances)
	for _, policy := range sortedIntKeys(srcClear) {
		reqIdx := srcClear[policy]
		dstIdx := dstClear[policy]
		if dstIdx < reqIdx {
			reqName, _ := reg.LevelName(policy, reqIdx)
			dstName, _ := reg.LevelName(policy, dstIdx)
			return &EgressError{
				Code:             CodeClassificationDowngrade,
				Policy:           policy,
				RequiredIndex:    reqIdx,
				DestinationIndex: dstIdx,
				RequiredLevel:    reqName,
				DestinationLevel: dstName,
			}
		}
	}
	return nil
}

// EgressError is the structured wire error for IFC flow violations.
type EgressError struct {
	Code                  string   `json:"code"`
	Observed              string   `json:"observed,omitempty"`
	Destination           string   `json:"destination,omitempty"`
	AddedReaders          []string `json:"addedReaders,omitempty"`
	DestinationIsEveryone bool     `json:"destinationIsEveryone,omitempty"`
	EmptyReaderSet        bool     `json:"emptyReaderSet,omitempty"`
	Policy                string   `json:"policy,omitempty"`
	RequiredIndex         int      `json:"requiredIndex,omitempty"`
	DestinationIndex      int      `json:"destinationIndex,omitempty"`
	RequiredLevel         string   `json:"requiredLevel,omitempty"`
	DestinationLevel      string   `json:"destinationLevel,omitempty"`
}

// MarshalJSON emits exact variant-specific fields matching superschematic-ifc.
func (e EgressError) MarshalJSON() ([]byte, error) {
	switch e.Code {
	case CodeCrossUniverse:
		return json.Marshal(struct {
			Code        string `json:"code"`
			Observed    string `json:"observed"`
			Destination string `json:"destination"`
		}{
			Code:        e.Code,
			Observed:    e.Observed,
			Destination: e.Destination,
		})
	case CodeEgressWidensReaders:
		added := e.AddedReaders
		if added == nil {
			added = []string{}
		}
		return json.Marshal(struct {
			Code                  string   `json:"code"`
			AddedReaders          []string `json:"addedReaders"`
			DestinationIsEveryone bool     `json:"destinationIsEveryone"`
			EmptyReaderSet        bool     `json:"emptyReaderSet"`
		}{
			Code:                  e.Code,
			AddedReaders:          added,
			DestinationIsEveryone: e.DestinationIsEveryone,
			EmptyReaderSet:        e.EmptyReaderSet,
		})
	case CodeClassificationDowngrade:
		return json.Marshal(struct {
			Code             string `json:"code"`
			Policy           string `json:"policy"`
			RequiredIndex    int    `json:"requiredIndex"`
			DestinationIndex int    `json:"destinationIndex"`
			RequiredLevel    string `json:"requiredLevel,omitempty"`
			DestinationLevel string `json:"destinationLevel,omitempty"`
		}{
			Code:             e.Code,
			Policy:           e.Policy,
			RequiredIndex:    e.RequiredIndex,
			DestinationIndex: e.DestinationIndex,
			RequiredLevel:    e.RequiredLevel,
			DestinationLevel: e.DestinationLevel,
		})
	default:
		return json.Marshal(struct {
			Code string `json:"code"`
		}{Code: e.Code})
	}
}

func (e *EgressError) Error() string {
	if e == nil {
		return ""
	}
	switch e.Code {
	case CodeCrossUniverse:
		return fmt.Sprintf("cross-universe egress denied: observed universe %q cannot flow to %q", e.Observed, e.Destination)
	case CodeEgressWidensReaders:
		if e.EmptyReaderSet {
			return "egress denied: observed inputs have an empty reader-set intersection; explicit declassification is required"
		}
		if e.DestinationIsEveryone {
			return "egress denied: destination is readable by everyone, widening restricted readers"
		}
		return fmt.Sprintf("egress denied: destination widens readers with %s", strings.Join(e.AddedReaders, ", "))
	case CodeClassificationDowngrade:
		req := fmt.Sprintf("%d", e.RequiredIndex)
		if e.RequiredLevel != "" {
			req = fmt.Sprintf("%s (%d)", e.RequiredLevel, e.RequiredIndex)
		}
		dst := fmt.Sprintf("%d", e.DestinationIndex)
		if e.DestinationLevel != "" {
			dst = fmt.Sprintf("%s (%d)", e.DestinationLevel, e.DestinationIndex)
		}
		return fmt.Sprintf("egress denied: classification downgrade on policy %q (required %s, destination %s)", e.Policy, req, dst)
	default:
		return "egress denied: " + e.Code
	}
}

// SourceRef identifies a row, reveal, attachment, or search hit observed by a run.
type SourceRef struct {
	Table string `json:"table"`
	Key   string `json:"key"`
	Field string `json:"field,omitempty"`
	Kind  string `json:"kind,omitempty"`
}

// ApproverCandidate is a human principal considered for declassification routing.
type ApproverCandidate struct {
	Principal  string         `json:"principal"`
	Clearances map[string]int `json:"clearances,omitempty"`
}

// DeclassificationMetadata is stored on AgentApproval.ifcDeclassification.
type DeclassificationMetadata struct {
	ObservedSources    []SourceRef    `json:"observedSources"`
	RequiredReaders    ReaderSet      `json:"requiredReaders"`
	RequiredClearances map[string]int `json:"requiredClearances"`
	EligibleApprovers  []string       `json:"eligibleApprovers"`
	Error              EgressError    `json:"error"`
}

// FlowStateSnapshot is the canonical JSON persisted on AgentRun.ifcFlowState.
type FlowStateSnapshot struct {
	Version    int            `json:"version"`
	Universe   string         `json:"universe,omitempty"`
	Readers    ReaderSet      `json:"readers"`
	Clearances map[string]int `json:"clearances"`
	Sources    []SourceRef    `json:"sources"`
}

// FlowState tracks monotonic confidentiality across an agent run.
type FlowState struct {
	Universe   string
	Readers    ReaderSet
	Clearances map[string]int
	Sources    []SourceRef
}

// NewFlowState returns an untainted FlowState.
func NewFlowState(universe string) *FlowState {
	return &FlowState{
		Universe:   universe,
		Readers:    Everyone(),
		Clearances: map[string]int{},
		Sources:    []SourceRef{},
	}
}

// FromSnapshot restores a FlowState from a persisted JSON snapshot (or nil -> clean).
func FromSnapshot(snap *FlowStateSnapshot) (*FlowState, error) {
	if snap == nil {
		return NewFlowState(""), nil
	}
	if snap.Version != SnapshotVersion {
		return nil, fmt.Errorf("ifc: unsupported snapshot version %d, expected %d", snap.Version, SnapshotVersion)
	}
	if snap.Readers.Kind != ReadersEveryone && snap.Readers.Kind != ReadersOnly {
		return nil, fmt.Errorf("ifc: invalid reader set kind %q", snap.Readers.Kind)
	}
	sources := make([]SourceRef, 0, len(snap.Sources))
	for _, s := range snap.Sources {
		if !slices.Contains(sources, s) {
			sources = append(sources, s)
		}
	}
	return &FlowState{
		Universe:   snap.Universe,
		Readers:    snap.Readers.Normalize(),
		Clearances: normalizeClearances(snap.Clearances),
		Sources:    sources,
	}, nil
}

// ParseSnapshot decodes a raw JSON/map/string AgentRun.ifcFlowState value into a FlowState.
func ParseSnapshot(raw any) (*FlowState, error) {
	if raw == nil {
		return NewFlowState(""), nil
	}
	var data []byte
	switch v := raw.(type) {
	case []byte:
		if len(v) == 0 {
			return NewFlowState(""), nil
		}
		data = v
	case string:
		if strings.TrimSpace(v) == "" || v == "null" {
			return NewFlowState(""), nil
		}
		data = []byte(v)
	default:
		b, err := json.Marshal(v)
		if err != nil {
			return nil, fmt.Errorf("ifc: encode snapshot: %w", err)
		}
		if string(b) == "null" {
			return NewFlowState(""), nil
		}
		data = b
	}
	var snap FlowStateSnapshot
	if err := json.Unmarshal(data, &snap); err != nil {
		return nil, fmt.Errorf("ifc: decode snapshot: %w", err)
	}
	return FromSnapshot(&snap)
}

// IsTainted reports whether any restricted reader set or clearance has been observed.
func (f *FlowState) IsTainted() bool {
	return !f.Readers.IsEveryone() || len(f.Clearances) > 0
}

// Observe monotonically combines label and optional source into f.
func (f *FlowState) Observe(label Label, source *SourceRef) *EgressError {
	if f.Universe != "" && f.Universe != label.Universe {
		return &EgressError{
			Code:        CodeCrossUniverse,
			Observed:    f.Universe,
			Destination: label.Universe,
		}
	}
	if f.Universe == "" {
		f.Universe = label.Universe
	}
	f.Readers = f.Readers.Join(label.Readers)
	f.Clearances = joinClearances(f.Clearances, label.Clearances)
	if source != nil && !slices.Contains(f.Sources, *source) {
		f.Sources = append(f.Sources, *source)
	}
	return nil
}

// CheckEgress checks whether f may flow to destination.
func (f *FlowState) CheckEgress(destination Label, reg *PolicyRegistry) *EgressError {
	if f.Universe != "" && f.Universe != destination.Universe {
		return &EgressError{
			Code:        CodeCrossUniverse,
			Observed:    f.Universe,
			Destination: destination.Universe,
		}
	}
	observed := Label{
		Universe:   destination.Universe,
		Readers:    f.Readers,
		Clearances: f.Clearances,
	}
	return observed.CheckFlowTo(destination, reg)
}

// EligibleApprovers filters candidates to principals strictly inside f.Readers
// AND holding all required clearances.
func (f *FlowState) EligibleApprovers(candidates []ApproverCandidate) []string {
	out := make([]string, 0)
	for _, c := range candidates {
		if !f.Readers.Contains(c.Principal) {
			continue
		}
		ok := true
		for policy, reqIdx := range f.Clearances {
			if c.Clearances[policy] < reqIdx {
				ok = false
				break
			}
		}
		if ok {
			out = append(out, c.Principal)
		}
	}
	return sortedUnique(out)
}

// ToSnapshot returns the canonical JSON snapshot.
func (f *FlowState) ToSnapshot() FlowStateSnapshot {
	sources := f.Sources
	if sources == nil {
		sources = []SourceRef{}
	}
	return FlowStateSnapshot{
		Version:    SnapshotVersion,
		Universe:   f.Universe,
		Readers:    f.Readers.Normalize(),
		Clearances: normalizeClearances(f.Clearances),
		Sources:    sources,
	}
}

// SandboxBoundaryResult reports whether SandboxSpec enableInternet is permitted.
type SandboxBoundaryResult struct {
	Allowed      bool
	AuditedOptIn bool
	Reason       string
}

// CheckSandboxBoundary enforces the IFC sandbox boundary rule: refuses
// enableInternet: true when maxClearance > none or confidential reads are
// permitted unless allowUntrustedInternetWithConfidentialReads is true.
func CheckSandboxBoundary(
	maxClearance map[string]any,
	permitsConfidentialReads bool,
	enableInternet bool,
	allowUntrustedOptIn bool,
	reg *PolicyRegistry,
) SandboxBoundaryResult {
	if !enableInternet {
		return SandboxBoundaryResult{Allowed: true}
	}
	hasClearance := false
	for policy, raw := range maxClearance {
		switch v := raw.(type) {
		case float64:
			if int(v) > 0 {
				hasClearance = true
			}
		case int:
			if v > 0 {
				hasClearance = true
			}
		case int64:
			if v > 0 {
				hasClearance = true
			}
		case string:
			trimmed := strings.TrimSpace(v)
			if trimmed == "" {
				continue
			}
			if _, ok := reg.Get(policy); ok {
				if idx, err := reg.ResolveLevel(policy, trimmed); err == nil && idx > 0 {
					hasClearance = true
				}
			} else if !strings.EqualFold(trimmed, "none") && !strings.EqualFold(trimmed, "public") {
				hasClearance = true
			}
		}
	}
	if !permitsConfidentialReads && !hasClearance {
		return SandboxBoundaryResult{Allowed: true}
	}
	if allowUntrustedOptIn {
		return SandboxBoundaryResult{
			Allowed:      true,
			AuditedOptIn: true,
			Reason:       "enableInternet allowed via explicit allowUntrustedInternetWithConfidentialReads opt-in",
		}
	}
	return SandboxBoundaryResult{
		Allowed: false,
		Reason:  "SandboxSpec refused enableInternet: true because this agent permits confidential reads or maxClearance > none; set allowUntrustedInternetWithConfidentialReads: true to explicitly opt in (audited)",
	}
}

// EvaluateCommandJSON evaluates a JSON IFC command matching superschematic-ifc.
func EvaluateCommandJSON(input []byte) ([]byte, error) {
	var raw struct {
		Op          string                 `json:"op"`
		State       *FlowStateSnapshot     `json:"state"`
		Label       *Label                 `json:"label"`
		Destination *Label                 `json:"destination"`
		Left        *Label                 `json:"left"`
		Right       *Label                 `json:"right"`
		Source      *SourceRef             `json:"source"`
		Policies    []ClassificationPolicy `json:"policies"`
		Candidates  []ApproverCandidate    `json:"candidates"`
	}
	if err := json.Unmarshal(input, &raw); err != nil {
		return nil, fmt.Errorf("ifc: invalid json: %w", err)
	}
	var reg *PolicyRegistry
	if len(raw.Policies) > 0 {
		var err error
		reg, err = NewPolicyRegistry(raw.Policies...)
		if err != nil {
			return nil, err
		}
	}
	switch raw.Op {
	case "observe":
		flow, err := FromSnapshot(raw.State)
		if err != nil {
			return nil, err
		}
		if raw.Label == nil {
			return nil, errors.New("ifc: observe requires label")
		}
		resolved, err := raw.Label.Resolve(reg)
		if err != nil {
			return nil, err
		}
		if egressErr := flow.Observe(resolved, raw.Source); egressErr != nil {
			return json.Marshal(map[string]any{"ok": false, "error": egressErr})
		}
		return json.Marshal(map[string]any{"ok": true, "state": flow.ToSnapshot()})
	case "check_egress":
		flow, err := FromSnapshot(raw.State)
		if err != nil {
			return nil, err
		}
		if raw.Destination == nil {
			return nil, errors.New("ifc: check_egress requires destination")
		}
		dest, err := raw.Destination.Resolve(reg)
		if err != nil {
			return nil, err
		}
		if egressErr := flow.CheckEgress(dest, reg); egressErr != nil {
			return json.Marshal(map[string]any{"ok": false, "error": egressErr})
		}
		return json.Marshal(map[string]any{"ok": true})
	case "eligible_approvers":
		flow, err := FromSnapshot(raw.State)
		if err != nil {
			return nil, err
		}
		approvers := flow.EligibleApprovers(raw.Candidates)
		return json.Marshal(map[string]any{"ok": true, "approvers": approvers})
	case "join":
		if raw.Left == nil || raw.Right == nil {
			return nil, errors.New("ifc: join requires left and right")
		}
		left, err := raw.Left.Resolve(reg)
		if err != nil {
			return nil, err
		}
		right, err := raw.Right.Resolve(reg)
		if err != nil {
			return nil, err
		}
		joined, egressErr := left.Join(right)
		if egressErr != nil {
			return json.Marshal(map[string]any{"ok": false, "error": egressErr})
		}
		return json.Marshal(map[string]any{"ok": true, "label": joined})
	default:
		return nil, fmt.Errorf("ifc: unknown op %q", raw.Op)
	}
}

func sortedUnique(items []string) []string {
	if len(items) == 0 {
		return []string{}
	}
	seen := make(map[string]bool, len(items))
	out := make([]string, 0, len(items))
	for _, item := range items {
		if !seen[item] {
			seen[item] = true
			out = append(out, item)
		}
	}
	sort.Strings(out)
	return out
}

func normalizeClearances(in map[string]int) map[string]int {
	out := map[string]int{}
	for k, v := range in {
		if v > 0 {
			out[k] = v
		}
	}
	return out
}

func joinClearances(a, b map[string]int) map[string]int {
	out := normalizeClearances(a)
	for k, v := range b {
		if v > out[k] {
			out[k] = v
		}
	}
	return out
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func sortedIntKeys(m map[string]int) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}
