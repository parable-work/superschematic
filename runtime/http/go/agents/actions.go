package agents

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/parable-work/superschematic/runtime/http/go/providers"
	"github.com/parable-work/superschematic/runtime/http/go/requestctx"
	"github.com/parable-work/superschematic/runtime/http/go/session"
	"github.com/parable-work/superschematic/runtime/schema/go/orchestration"
	"github.com/parable-work/superschematic/runtime/schema/go/rowrefs"
)

// EphemeralCredentialPrefix is the opaque handle prefix for one-shot sealed
// secrets submitted via an ephemeral AgentAction UI link (/a/<id>).
const EphemeralCredentialPrefix = "ephemeral://"

// Lifecycle states of an ephemeral AgentAction.
const (
	ActionOpen      = "open"
	ActionSubmitted = "submitted"
	ActionCancelled = "cancelled"
	ActionExpired   = "expired"
)

// ActionLink is a reference link shown in an action's context header.
type ActionLink struct {
	Label string `json:"label"`
	Table string `json:"table"`
	Key   string `json:"key"`
}

// ActionContext explains why the agent needs user input and which record it belongs to.
type ActionContext struct {
	Reason  string          `json:"reason"`
	Title   string          `json:"title,omitempty"`
	Summary string          `json:"summary,omitempty"`
	Target  *rowrefs.RowRef `json:"target,omitempty"`
	RunID   string          `json:"runId,omitempty"`
	TaskID  string          `json:"taskId,omitempty"`
	Links   []ActionLink    `json:"links,omitempty"`
}

// ActionOption is one selectable option in a select or radio block.
type ActionOption struct {
	Value string `json:"value"`
	Label string `json:"label"`
}

// DiffPreviewCheck is one automated verification check shown inside a diff_preview block.
type DiffPreviewCheck struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	Detail string `json:"detail,omitempty"`
}

// ActionBlock is one typed declarative UI block inside an ActionSpec.
// No raw HTML or JS is permitted.
type ActionBlock struct {
	ID            string             `json:"id"`
	Type          string             `json:"type"`
	Label         string             `json:"label,omitempty"`
	Description   string             `json:"description,omitempty"`
	Permission    string             `json:"permission,omitempty"`
	Required      bool               `json:"required,omitempty"`
	Table         string             `json:"table,omitempty"`
	Key           string             `json:"key,omitempty"`
	Fields        []string           `json:"fields,omitempty"`
	ApprovalID    string             `json:"approvalId,omitempty"`
	Summary       string             `json:"summary,omitempty"`
	Diff          string             `json:"diff,omitempty"`
	MigrationPlan string             `json:"migrationPlan,omitempty"`
	PreviewURL    string             `json:"previewUrl,omitempty"`
	CommitSHA     string             `json:"commitSha,omitempty"`
	MigrationHash string             `json:"migrationHash,omitempty"`
	Checks        []DiffPreviewCheck `json:"checks,omitempty"`
	Site          string             `json:"site,omitempty"`
	Selector      string             `json:"selector,omitempty"`
	Header        string             `json:"header,omitempty"`
	Kind          string             `json:"kind,omitempty"`
	Multiline     bool               `json:"multiline,omitempty"`
	Placeholder   string             `json:"placeholder,omitempty"`
	MaxLength     int                `json:"maxLength,omitempty"`
	Options       []ActionOption     `json:"options,omitempty"`
	Variant       string             `json:"variant,omitempty"`
	Min           string             `json:"min,omitempty"`
	Max           string             `json:"max,omitempty"`
	Accept        []string           `json:"accept,omitempty"`
	MaxBytes      int64              `json:"maxBytes,omitempty"`
}

// ActionSpec is the strictly validated declarative JSON UI spec for /a/<id>.
type ActionSpec struct {
	Context ActionContext `json:"context"`
	Blocks  []ActionBlock `json:"blocks"`
}

// EphemeralRefInfo describes a one-shot sealed secret handle (never the plaintext value).
type EphemeralRefInfo struct {
	Ref       string `json:"ref"`
	BlockID   string `json:"blockId"`
	Kind      string `json:"kind"`
	Site      string `json:"site,omitempty"`
	Selector  string `json:"selector,omitempty"`
	Header    string `json:"header,omitempty"`
	ExpiresAt string `json:"expiresAt"`
}

// ActionRecord is the stored state of an ephemeral AgentAction.
type ActionRecord struct {
	ID                string             `json:"id"`
	RunID             string             `json:"runId"`
	AgentID           string             `json:"agentId"`
	AgentName         string             `json:"agentName"`
	State             string             `json:"state"`
	Spec              ActionSpec         `json:"spec"`
	Target            *rowrefs.RowRef    `json:"target,omitempty"`
	Values            map[string]any     `json:"values,omitempty"`
	EphemeralRefs     []EphemeralRefInfo `json:"ephemeralRefs,omitempty"`
	ApprovalDecisions map[string]string  `json:"approvalDecisions,omitempty"`
	CreatedAt         string             `json:"createdAt"`
	ExpiresAt         string             `json:"expiresAt"`
	SubmittedAt       string             `json:"submittedAt,omitempty"`
	SubmittedBy       string             `json:"submittedBy,omitempty"`
	CancelledAt       string             `json:"cancelledAt,omitempty"`
	CancelledBy       string             `json:"cancelledBy,omitempty"`
	ExpiredAt         string             `json:"expiredAt,omitempty"`
}

// ActionBlockView is a single block rendered for a signed-in principal with RBAC annotations.
type ActionBlockView struct {
	ActionBlock
	Allowed            bool   `json:"allowed"`
	RequiredPermission string `json:"requiredPermission,omitempty"`
}

// ActionView is the JSON payload answered by GET /a/<id> for an authenticated, authorized caller.
type ActionView struct {
	ID        string            `json:"id"`
	RunID     string            `json:"runId"`
	AgentName string            `json:"agentName"`
	State     string            `json:"state"`
	ExpiresAt string            `json:"expiresAt"`
	Context   ActionContext     `json:"context"`
	Blocks    []ActionBlockView `json:"blocks"`
	CanSubmit bool              `json:"canSubmit"`
}

var (
	validBlockTypes = map[string]bool{
		"record_preview":    true,
		"diff_preview":      true,
		"approval":          true,
		"credential_picker": true,
		"account_picker":    true,
		"file_upload":       true,
		"text":              true,
		"select":            true,
		"date":              true,
		"boolean":           true,
		"sealed":            true,
	}
	validSealedKinds = map[string]bool{
		"card":     true,
		"otp":      true,
		"secret":   true,
		"password": true,
		"token":    true,
	}
	blockIDPattern    = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
	unsafeHTMLPattern = regexp.MustCompile(`(?i)<\s*/?\s*(script|iframe|object|embed|svg|style|link|meta|img|form|input|a)\b|javascript:|vbscript:|data\s*:\s*text/html|on[a-z]+\s*=`)
)

func checkSafeActionText(field, value string) error {
	if value == "" {
		return nil
	}
	if unsafeHTMLPattern.MatchString(value) {
		return refuse(400, "invalid_action_spec", "%s must not contain raw HTML, script, or event handlers", field)
	}
	return nil
}

// ValidateActionSpec enforces the typed declarative JSON UI contract, rejecting
// raw HTML/JS, unknown block types, duplicate IDs, and malformed fields.
func ValidateActionSpec(spec ActionSpec) error {
	if strings.TrimSpace(spec.Context.Reason) == "" {
		return refuse(400, "invalid_action_spec", "spec.context.reason is required")
	}
	if err := checkSafeActionText("spec.context.reason", spec.Context.Reason); err != nil {
		return err
	}
	if err := checkSafeActionText("spec.context.title", spec.Context.Title); err != nil {
		return err
	}
	if err := checkSafeActionText("spec.context.summary", spec.Context.Summary); err != nil {
		return err
	}
	for i, link := range spec.Context.Links {
		if err := checkSafeActionText(fmt.Sprintf("spec.context.links[%d].label", i), link.Label); err != nil {
			return err
		}
	}
	if len(spec.Blocks) == 0 {
		return refuse(400, "invalid_action_spec", "spec.blocks must contain at least one block")
	}
	if len(spec.Blocks) > 32 {
		return refuse(400, "invalid_action_spec", "spec.blocks may contain at most 32 blocks")
	}
	seen := map[string]bool{}
	for i, b := range spec.Blocks {
		if !blockIDPattern.MatchString(b.ID) {
			return refuse(400, "invalid_action_spec", "spec.blocks[%d].id is invalid", i)
		}
		if seen[b.ID] {
			return refuse(400, "invalid_action_spec", "duplicate block id %q", b.ID)
		}
		seen[b.ID] = true
		if !validBlockTypes[b.Type] {
			return refuse(400, "invalid_action_spec", "unsupported block type %q", b.Type)
		}
		for _, pair := range [][2]string{
			{"label", b.Label},
			{"description", b.Description},
			{"summary", b.Summary},
			{"placeholder", b.Placeholder},
		} {
			if err := checkSafeActionText(fmt.Sprintf("spec.blocks[%d].%s", i, pair[0]), pair[1]); err != nil {
				return err
			}
		}
		switch b.Type {
		case "record_preview":
			if b.Table == "" || b.Key == "" {
				return refuse(400, "invalid_action_spec", "record_preview block %q requires table and key", b.ID)
			}
		case "diff_preview":
			if len(b.Diff) > 65536 {
				return refuse(400, "invalid_action_spec", "diff_preview block %q diff exceeds 65536 bytes", b.ID)
			}
			if len(b.MigrationPlan) > 65536 {
				return refuse(400, "invalid_action_spec", "diff_preview block %q migrationPlan exceeds 65536 bytes", b.ID)
			}
			if b.PreviewURL != "" {
				u, err := url.Parse(b.PreviewURL)
				if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
					return refuse(400, "invalid_action_spec", "diff_preview block %q has invalid previewUrl", b.ID)
				}
			}
			if err := checkSafeActionText(fmt.Sprintf("spec.blocks[%d].commitSha", i), b.CommitSHA); err != nil {
				return err
			}
			if err := checkSafeActionText(fmt.Sprintf("spec.blocks[%d].migrationHash", i), b.MigrationHash); err != nil {
				return err
			}
			for j, chk := range b.Checks {
				if strings.TrimSpace(chk.Name) == "" {
					return refuse(400, "invalid_action_spec", "diff_preview block %q check %d requires name", b.ID, j)
				}
				if chk.Status != "passed" && chk.Status != "failed" && chk.Status != "warn" {
					return refuse(400, "invalid_action_spec", "diff_preview block %q check %d status must be passed, failed, or warn", b.ID, j)
				}
				if err := checkSafeActionText(fmt.Sprintf("spec.blocks[%d].checks[%d].name", i, j), chk.Name); err != nil {
					return err
				}
				if err := checkSafeActionText(fmt.Sprintf("spec.blocks[%d].checks[%d].detail", i, j), chk.Detail); err != nil {
					return err
				}
			}
		case "approval":
			if b.ApprovalID == "" {
				return refuse(400, "invalid_action_spec", "approval block %q requires approvalId", b.ID)
			}
		case "select":
			if len(b.Options) == 0 {
				return refuse(400, "invalid_action_spec", "select block %q requires at least one option", b.ID)
			}
			for j, opt := range b.Options {
				if opt.Value == "" || opt.Label == "" {
					return refuse(400, "invalid_action_spec", "select block %q option %d requires value and label", b.ID, j)
				}
				if err := checkSafeActionText(fmt.Sprintf("spec.blocks[%d].options[%d].label", i, j), opt.Label); err != nil {
					return err
				}
			}
		case "sealed":
			kind := b.Kind
			if kind == "" {
				kind = "secret"
			}
			if !validSealedKinds[kind] {
				return refuse(400, "invalid_action_spec", "sealed block %q has invalid kind %q", b.ID, kind)
			}
			if b.Site != "" {
				u, err := url.Parse(b.Site)
				if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" {
					return refuse(400, "invalid_action_spec", "sealed block %q has invalid site URL", b.ID)
				}
			}
		}
	}
	return nil
}

func defaultBlockPermission(b ActionBlock) string {
	if b.Permission != "" {
		return b.Permission
	}
	switch b.Type {
	case "approval":
		return PermissionApprove
	case "credential_picker":
		return PermissionCredentials
	default:
		return ""
	}
}

func principalCovers(permissions []string, need string) bool {
	if need == "" {
		return true
	}
	for _, p := range permissions {
		if session.Covers(p, need) {
			return true
		}
	}
	return false
}

// ---- AES-256-GCM one-shot EphemeralSecretStore ----

// SealSecretInput is what EphemeralSecretStore.Seal encrypts at rest.
type SealSecretInput struct {
	RunID     string
	ActionID  string
	BlockID   string
	Kind      string
	Value     string
	Site      string
	Selector  string
	Header    string
	ExpiresAt time.Time
}

// EphemeralSecretStore holds one-shot encrypted sealed secrets submitted via
// /a/<id>, handing them ONLY to the sealed credential broker via providers.Injection
// and wiping them immediately on consumption, expiry, or cancellation.
type EphemeralSecretStore interface {
	Seal(ctx context.Context, input SealSecretInput) (EphemeralRefInfo, error)
	Consume(ctx context.Context, ref, runID string, target providers.InjectionTarget, now time.Time) (*providers.Injection, error)
	HasActiveForRun(ctx context.Context, runID string, now time.Time) (bool, error)
	WipeAction(ctx context.Context, actionID string) error
	WipeRun(ctx context.Context, runID string) error
}

type sealedEnvelope struct {
	ref        string
	runID      string
	actionID   string
	blockID    string
	kind       string
	site       string
	selector   string
	header     string
	expiresAt  time.Time
	nonce      []byte
	ciphertext []byte
}

// MemoryEphemeralSecretStore is an in-process AES-256-GCM one-shot secret store.
type MemoryEphemeralSecretStore struct {
	mu      sync.Mutex
	aead    cipher.AEAD
	entries map[string]*sealedEnvelope
}

// NewMemoryEphemeralSecretStore creates an AES-256-GCM one-shot secret store.
// If key is nil, a fresh random 32-byte key is generated.
func NewMemoryEphemeralSecretStore(key []byte) (*MemoryEphemeralSecretStore, error) {
	if len(key) == 0 {
		key = make([]byte, 32)
		if _, err := io.ReadFull(rand.Reader, key); err != nil {
			return nil, fmt.Errorf("agents: generate ephemeral key: %w", err)
		}
	}
	if len(key) != 32 {
		return nil, fmt.Errorf("agents: AES-256-GCM key must be 32 bytes, got %d", len(key))
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	aead, err := cipher.NewGCM(block)
	if err != nil {
		return nil, err
	}
	return &MemoryEphemeralSecretStore{aead: aead, entries: map[string]*sealedEnvelope{}}, nil
}

// ParseAES256Key decodes a 32-byte key from hex (64 chars) or base64/base64url.
func ParseAES256Key(raw string) ([]byte, error) {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) == 64 {
		if b, err := hex.DecodeString(trimmed); err == nil && len(b) == 32 {
			return b, nil
		}
	}
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if b, err := enc.DecodeString(trimmed); err == nil && len(b) == 32 {
			return b, nil
		}
	}
	return nil, errors.New("agents: AES-256 key must be 32 bytes encoded as hex or base64")
}

func zeroBytes(b []byte) {
	for i := range b {
		b[i] = 0
	}
}

func sameOriginOrHost(pinned, target string) bool {
	if pinned == "" {
		return true
	}
	p, err1 := url.Parse(pinned)
	t, err2 := url.Parse(target)
	if err1 != nil || err2 != nil {
		return strings.EqualFold(strings.TrimRight(pinned, "/"), strings.TrimRight(target, "/"))
	}
	if p.Scheme != "" && t.Scheme != "" {
		return strings.EqualFold(p.Scheme, t.Scheme) && strings.EqualFold(p.Host, t.Host)
	}
	return strings.EqualFold(p.Host, t.Host)
}

func (s *MemoryEphemeralSecretStore) Seal(_ context.Context, input SealSecretInput) (EphemeralRefInfo, error) {
	if input.RunID == "" || input.ActionID == "" || input.BlockID == "" || input.Value == "" {
		return EphemeralRefInfo{}, errors.New("agents: seal requires runId, actionId, blockId, and non-empty value")
	}
	kind := input.Kind
	if kind == "" {
		kind = "secret"
	}
	ref := EphemeralCredentialPrefix + input.ActionID + "/" + input.BlockID
	nonce := make([]byte, s.aead.NonceSize())
	if _, err := io.ReadFull(rand.Reader, nonce); err != nil {
		return EphemeralRefInfo{}, err
	}
	aad := []byte(ref + "|" + input.RunID)
	plain := []byte(input.Value)
	ct := s.aead.Seal(nil, nonce, plain, aad)
	zeroBytes(plain)

	s.mu.Lock()
	s.entries[ref] = &sealedEnvelope{
		ref:        ref,
		runID:      input.RunID,
		actionID:   input.ActionID,
		blockID:    input.BlockID,
		kind:       kind,
		site:       input.Site,
		selector:   input.Selector,
		header:     input.Header,
		expiresAt:  input.ExpiresAt,
		nonce:      nonce,
		ciphertext: ct,
	}
	s.mu.Unlock()
	return EphemeralRefInfo{
		Ref:       ref,
		BlockID:   input.BlockID,
		Kind:      kind,
		Site:      input.Site,
		Selector:  input.Selector,
		Header:    input.Header,
		ExpiresAt: input.ExpiresAt.UTC().Format(time.RFC3339Nano),
	}, nil
}

func (s *MemoryEphemeralSecretStore) Consume(_ context.Context, ref, runID string, target providers.InjectionTarget, now time.Time) (*providers.Injection, error) {
	s.mu.Lock()
	env, ok := s.entries[ref]
	if !ok {
		s.mu.Unlock()
		return nil, &providers.InjectionError{Message: "ephemeral secret not found or already consumed"}
	}
	// Check scope before deleting only if wrong run? No: check expiry first; always wipe on expiry or consumption!
	if !env.expiresAt.After(now) {
		delete(s.entries, ref)
		zeroBytes(env.ciphertext)
		zeroBytes(env.nonce)
		s.mu.Unlock()
		return nil, &providers.InjectionError{Message: "ephemeral secret expired"}
	}
	if env.runID != runID {
		s.mu.Unlock()
		return nil, &providers.InjectionError{Message: "ephemeral secret does not belong to this run"}
	}
	if !sameOriginOrHost(env.site, target.Site) {
		s.mu.Unlock()
		return nil, &providers.InjectionError{Message: fmt.Sprintf("ephemeral secret is pinned to site %q, refused for %q", env.site, target.Site)}
	}
	if target.Kind == providers.TargetFill && env.selector != "" && env.selector != target.Selector {
		s.mu.Unlock()
		return nil, &providers.InjectionError{Message: fmt.Sprintf("ephemeral secret is pinned to selector %q", env.selector)}
	}
	if target.Kind == providers.TargetHeader && env.header != "" && !strings.EqualFold(env.header, target.Name) {
		s.mu.Unlock()
		return nil, &providers.InjectionError{Message: fmt.Sprintf("ephemeral secret is pinned to header %q", env.header)}
	}
	// One-shot atomic remove!
	delete(s.entries, ref)
	nonce := env.nonce
	ct := env.ciphertext
	env.nonce = nil
	env.ciphertext = nil
	s.mu.Unlock()

	defer zeroBytes(ct)
	defer zeroBytes(nonce)
	aad := []byte(ref + "|" + runID)
	plain, err := s.aead.Open(nil, nonce, ct, aad)
	if err != nil {
		return nil, &providers.InjectionError{Message: "ephemeral secret decryption failed"}
	}
	secret := providers.NewSecret(string(plain))
	zeroBytes(plain)
	switch target.Kind {
	case providers.TargetFill:
		return providers.TargetInjection(ref, target, secret), nil
	case providers.TargetHeader:
		return providers.HeaderInjection(ref, target.Site, target.Name, secret), nil
	default:
		return nil, &providers.InjectionError{Message: fmt.Sprintf("unsupported injection target kind %q", target.Kind)}
	}
}

func (s *MemoryEphemeralSecretStore) HasActiveForRun(_ context.Context, runID string, now time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for ref, env := range s.entries {
		if !env.expiresAt.After(now) {
			delete(s.entries, ref)
			zeroBytes(env.ciphertext)
			zeroBytes(env.nonce)
			continue
		}
		if env.runID == runID {
			return true, nil
		}
	}
	return false, nil
}

func (s *MemoryEphemeralSecretStore) WipeAction(_ context.Context, actionID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for ref, env := range s.entries {
		if env.actionID == actionID {
			delete(s.entries, ref)
			zeroBytes(env.ciphertext)
			zeroBytes(env.nonce)
		}
	}
	return nil
}

func (s *MemoryEphemeralSecretStore) WipeRun(_ context.Context, runID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for ref, env := range s.entries {
		if env.runID == runID {
			delete(s.entries, ref)
			zeroBytes(env.ciphertext)
			zeroBytes(env.nonce)
		}
	}
	return nil
}

// CredentialProviderForRun exposes a run's ephemeral secrets as a providers.CredentialProvider
// so isolated browser / credential-broker steps resolve `ephemeral://...` via providers.UseCredential.
type runEphemeralCredentialProvider struct {
	store EphemeralSecretStore
	runID string
	now   func() time.Time
}

func (p runEphemeralCredentialProvider) List(_ context.Context, _ providers.CredentialQuery) ([]providers.CredentialListing, error) {
	return []providers.CredentialListing{}, nil
}

func (p runEphemeralCredentialProvider) Resolve(ctx context.Context, ref string, target providers.InjectionTarget) (*providers.Injection, error) {
	now := time.Now()
	if p.now != nil {
		now = p.now()
	}
	return p.store.Consume(ctx, ref, p.runID, target, now)
}

// EphemeralCredentialProviderForRun returns a CredentialProvider scoped to runID's one-shot secrets.
func (a *Agents) EphemeralCredentialProviderForRun(runID string) providers.CredentialProvider {
	return runEphemeralCredentialProvider{store: a.actionSecrets, runID: runID, now: a.now}
}

// ---- ActionStore (in-memory & ORM-backed via optional @agents("actions")) ----

// ActionStore persists AgentAction records across replicas.
type ActionStore interface {
	Create(ctx context.Context, record ActionRecord) (ActionRecord, error)
	Get(ctx context.Context, id string) (*ActionRecord, error)
	Update(ctx context.Context, id string, patch func(*ActionRecord) error) (*ActionRecord, error)
	ListByRun(ctx context.Context, runID string) ([]ActionRecord, error)
	ExpireDue(ctx context.Context, now time.Time) ([]ActionRecord, error)
}

// MemoryActionStore is a thread-safe in-memory ActionStore.
type MemoryActionStore struct {
	mu      sync.RWMutex
	records map[string]ActionRecord
}

func NewMemoryActionStore() *MemoryActionStore {
	return &MemoryActionStore{records: map[string]ActionRecord{}}
}

func cloneActionRecord(r ActionRecord) ActionRecord {
	data, _ := json.Marshal(r)
	var out ActionRecord
	_ = json.Unmarshal(data, &out)
	return out
}

func (s *MemoryActionStore) Create(_ context.Context, record ActionRecord) (ActionRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := cloneActionRecord(record)
	s.records[cp.ID] = cp
	return cloneActionRecord(cp), nil
}

func (s *MemoryActionStore) Get(_ context.Context, id string) (*ActionRecord, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	r, ok := s.records[id]
	if !ok {
		return nil, nil
	}
	cp := cloneActionRecord(r)
	return &cp, nil
}

func (s *MemoryActionStore) Update(_ context.Context, id string, patch func(*ActionRecord) error) (*ActionRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.records[id]
	if !ok {
		return nil, nil
	}
	cp := cloneActionRecord(r)
	if err := patch(&cp); err != nil {
		return nil, err
	}
	s.records[id] = cloneActionRecord(cp)
	return &cp, nil
}

func (s *MemoryActionStore) ListByRun(_ context.Context, runID string) ([]ActionRecord, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []ActionRecord
	for _, r := range s.records {
		if r.RunID == runID {
			out = append(out, cloneActionRecord(r))
		}
	}
	return out, nil
}

func (s *MemoryActionStore) ExpireDue(_ context.Context, now time.Time) ([]ActionRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var expired []ActionRecord
	for id, r := range s.records {
		if r.State != ActionOpen {
			continue
		}
		if exp, err := time.Parse(time.RFC3339Nano, r.ExpiresAt); err == nil && !exp.After(now) {
			r.State = ActionExpired
			r.ExpiredAt = now.UTC().Format(time.RFC3339Nano)
			s.records[id] = r
			expired = append(expired, cloneActionRecord(r))
		}
	}
	return expired, nil
}

// ORMActionStore persists AgentAction rows in the database's optional @agents("actions") table.
type ORMActionStore struct {
	host  orchestration.Host
	table orchestration.Table
}

func NewORMActionStore(host orchestration.Host, table orchestration.Table) *ORMActionStore {
	return &ORMActionStore{host: host, table: table}
}

func actionRecordFromRow(row orchestration.Row) ActionRecord {
	rec := ActionRecord{
		ID:          row.Str("id"),
		RunID:       row.Str("run"),
		AgentID:     row.Str("agent"),
		AgentName:   row.Str("agentName"),
		State:       row.Str("state"),
		SubmittedBy: row.Str("submittedBy"),
		CancelledBy: row.Str("cancelledBy"),
	}
	if t := row.Time("createdAt"); t != nil {
		rec.CreatedAt = t.UTC().Format(time.RFC3339Nano)
	}
	if t := row.Time("expiresAt"); t != nil {
		rec.ExpiresAt = t.UTC().Format(time.RFC3339Nano)
	}
	if t := row.Time("submittedAt"); t != nil {
		rec.SubmittedAt = t.UTC().Format(time.RFC3339Nano)
	}
	if t := row.Time("cancelledAt"); t != nil {
		rec.CancelledAt = t.UTC().Format(time.RFC3339Nano)
	}
	if t := row.Time("expiredAt"); t != nil {
		rec.ExpiredAt = t.UTC().Format(time.RFC3339Nano)
	}
	if row.Str("targetTable") != "" && row.Str("targetKey") != "" {
		rec.Target = &rowrefs.RowRef{Table: row.Str("targetTable"), Key: row.Str("targetKey")}
	}
	if raw, err := json.Marshal(row["spec"]); err == nil {
		_ = json.Unmarshal(raw, &rec.Spec)
	}
	if v, ok := row["values"].(map[string]any); ok {
		rec.Values = v
	}
	if raw, err := json.Marshal(row["ephemeralRefs"]); err == nil {
		_ = json.Unmarshal(raw, &rec.EphemeralRefs)
	}
	if raw, err := json.Marshal(row["approvalDecisions"]); err == nil {
		_ = json.Unmarshal(raw, &rec.ApprovalDecisions)
	}
	return rec
}

func (s *ORMActionStore) Create(ctx context.Context, record ActionRecord) (ActionRecord, error) {
	fields := map[string]any{
		"id":        record.ID,
		"run":       record.RunID,
		"agent":     record.AgentID,
		"agentName": record.AgentName,
		"state":     record.State,
		"spec":      record.Spec,
		"expiresAt": record.ExpiresAt,
	}
	if record.Target != nil {
		fields["targetTable"] = record.Target.Table
		fields["targetKey"] = record.Target.Key
	}
	row, err := orchestration.Insert(ctx, s.host, s.table, fields)
	if err != nil {
		return ActionRecord{}, err
	}
	return actionRecordFromRow(row), nil
}

func (s *ORMActionStore) Get(ctx context.Context, id string) (*ActionRecord, error) {
	row, err := orchestration.ByID(ctx, s.host, s.table, id)
	if err != nil || row == nil {
		return nil, err
	}
	rec := actionRecordFromRow(row)
	return &rec, nil
}

func (s *ORMActionStore) Update(ctx context.Context, id string, patch func(*ActionRecord) error) (*ActionRecord, error) {
	cur, err := s.Get(ctx, id)
	if err != nil || cur == nil {
		return nil, err
	}
	if err := patch(cur); err != nil {
		return nil, err
	}
	values := map[string]any{
		"state":             cur.State,
		"values":            cur.Values,
		"ephemeralRefs":     cur.EphemeralRefs,
		"approvalDecisions": cur.ApprovalDecisions,
		"submittedAt":       nullable(cur.SubmittedAt),
		"submittedBy":       nullable(cur.SubmittedBy),
		"cancelledAt":       nullable(cur.CancelledAt),
		"cancelledBy":       nullable(cur.CancelledBy),
		"expiredAt":         nullable(cur.ExpiredAt),
	}
	row, err := orchestration.UpdateID(ctx, s.host, s.table, id, values)
	if err != nil {
		return nil, err
	}
	rec := actionRecordFromRow(row)
	return &rec, nil
}

func (s *ORMActionStore) ListByRun(ctx context.Context, runID string) ([]ActionRecord, error) {
	rows, err := orchestration.Find(ctx, s.host, s.table.Where().Eq("run", runID), "", 200)
	if err != nil {
		return nil, err
	}
	out := make([]ActionRecord, 0, len(rows))
	for _, r := range rows {
		out = append(out, actionRecordFromRow(r))
	}
	return out, nil
}

func (s *ORMActionStore) ExpireDue(ctx context.Context, now time.Time) ([]ActionRecord, error) {
	rows, err := orchestration.Find(ctx, s.host, s.table.Where().Eq("state", ActionOpen), "", 200)
	if err != nil {
		return nil, err
	}
	var expired []ActionRecord
	for _, row := range rows {
		rec := actionRecordFromRow(row)
		exp, err := time.Parse(time.RFC3339Nano, rec.ExpiresAt)
		if err != nil || exp.After(now) {
			continue
		}
		updated, err := s.Update(ctx, rec.ID, func(ar *ActionRecord) error {
			if ar.State != ActionOpen {
				return nil
			}
			ar.State = ActionExpired
			ar.ExpiredAt = now.UTC().Format(time.RFC3339Nano)
			return nil
		})
		if err == nil && updated != nil && updated.State == ActionExpired {
			expired = append(expired, *updated)
		}
	}
	return expired, nil
}

// ExpireActions marks overdue open actions expired, wipes their one-shot sealed
// secrets, and wakes any suspended run waiting on an expired action.
func (a *Agents) ExpireActions(ctx context.Context) (int, error) {
	expired, err := a.actionStore.ExpireDue(ctx, a.now())
	if err != nil {
		return 0, err
	}
	for _, rec := range expired {
		_ = a.actionSecrets.WipeAction(ctx, rec.ID)
		_ = a.resumeAfterAction(ctx, rec, ActionExpired, "system")
	}
	return len(expired), nil
}

// ActionOptions configures ephemeral dynamic secure UI links on Agents.
type ActionOptions struct {
	Store             ActionStore
	Secrets           EphemeralSecretStore
	BaseURL           string
	DefaultTTLSeconds int
	LoginURL          string
	// VisibleTarget optionally overrides the default target-row visibility check.
	VisibleTarget func(ctx context.Context, principal orchestration.Principal, target rowrefs.RowRef) (bool, error)
}

// ActionRoutesOptions configures HTTP routes serving /a/{id}.
type ActionRoutesOptions struct {
	Authenticate func(r *http.Request) (*orchestration.Principal, error)
	Prefix       string
	LoginURL     string
}

func generateActionID() string {
	buf := make([]byte, 9)
	_, _ = io.ReadFull(rand.Reader, buf)
	return "act_" + base64.RawURLEncoding.EncodeToString(buf)
}

func (a *Agents) actionURL(id string) string {
	prefix := "/a"
	base := ""
	if a.opts.Actions != nil {
		base = strings.TrimRight(a.opts.Actions.BaseURL, "/")
	}
	if base != "" {
		return base + prefix + "/" + id
	}
	return prefix + "/" + id
}

func (a *Agents) canSeeTarget(ctx context.Context, principal orchestration.Principal, target *rowrefs.RowRef) (bool, error) {
	if target == nil || target.Table == "" || target.Key == "" {
		return true, nil
	}
	if a.opts.Actions != nil && a.opts.Actions.VisibleTarget != nil {
		return a.opts.Actions.VisibleTarget(ctx, principal, *target)
	}
	if a.host == nil {
		return true, nil
	}
	if _, ok := a.host.Definitions().Tables[target.Table]; !ok {
		return true, nil
	}
	_, found, err := a.host.Record(a.host.As(ctx, principal.Principal), target.Table, target.Key)
	return found, err
}

func (a *Agents) evaluateActionView(rec ActionRecord, principal orchestration.Principal) ActionView {
	blocks := make([]ActionBlockView, 0, len(rec.Spec.Blocks))
	canSubmit := false
	for _, b := range rec.Spec.Blocks {
		reqPerm := defaultBlockPermission(b)
		ok := principalCovers(principal.Permissions, reqPerm)
		if b.Type != "record_preview" && b.Type != "diff_preview" && ok {
			canSubmit = true
		}
		blocks = append(blocks, ActionBlockView{
			ActionBlock:        b,
			Allowed:            ok,
			RequiredPermission: reqPerm,
		})
	}
	return ActionView{
		ID:        rec.ID,
		RunID:     rec.RunID,
		AgentName: rec.AgentName,
		State:     rec.State,
		ExpiresAt: rec.ExpiresAt,
		Context:   rec.Spec.Context,
		Blocks:    blocks,
		CanSubmit: canSubmit,
	}
}

func (a *Agents) ensureActionOpen(ctx context.Context, id string) (*ActionRecord, int, string, string) {
	rec, err := a.actionStore.Get(ctx, id)
	if err != nil {
		return nil, 500, "failed", a.redactText(err.Error())
	}
	if rec == nil {
		return nil, 404, "not_found", "no such action"
	}
	if rec.State != ActionOpen {
		return nil, 410, "action_gone", fmt.Sprintf("this ephemeral link is %s and no longer active", rec.State)
	}
	if exp, err := time.Parse(time.RFC3339Nano, rec.ExpiresAt); err == nil && !exp.After(a.now()) {
		_, _ = a.actionStore.Update(ctx, id, func(r *ActionRecord) error {
			r.State = ActionExpired
			r.ExpiredAt = a.now().UTC().Format(time.RFC3339Nano)
			return nil
		})
		_ = a.actionSecrets.WipeAction(ctx, id)
		return nil, 410, "action_expired", "this ephemeral link has expired"
	}
	return rec, 200, "", ""
}

// ActionRoutes mounts the ephemeral mobile-friendly secure UI API at
// GET /a/{id}, POST /a/{id}/submit, and POST /a/{id}/cancel.
// The URL carries zero ambient authority: every request requires session auth,
// checks target visibility (@audience / Grant), evaluates per-block RBAC,
// answers 410 Gone on terminal/expired states, and keeps sealed secrets strictly
// inside the encrypted one-shot EphemeralSecretStore.
func (a *Agents) ActionRoutes(opts ActionRoutesOptions) http.Handler {
	prefix := strings.TrimRight(opts.Prefix, "/")
	if prefix == "" {
		prefix = "/a"
	}
	loginURL := opts.LoginURL
	if loginURL == "" && a.opts.Actions != nil {
		loginURL = a.opts.Actions.LoginURL
	}
	if loginURL == "" {
		loginURL = "/login"
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.URL.Path, prefix+"/") {
			http.NotFound(w, r)
			return
		}
		rest := strings.TrimPrefix(r.URL.Path, prefix+"/")
		parts := strings.Split(rest, "/")
		if len(parts) < 1 || len(parts) > 2 || parts[0] == "" {
			http.NotFound(w, r)
			return
		}
		id, _ := url.PathUnescape(parts[0])
		sub := ""
		if len(parts) == 2 {
			sub = parts[1]
		}
		if sub != "" && sub != "submit" && sub != "cancel" {
			http.NotFound(w, r)
			return
		}
		ctx := context.WithoutCancel(r.Context())
		var who *orchestration.Principal
		if opts.Authenticate != nil {
			var err error
			if who, err = opts.Authenticate(r); err != nil {
				status, body := a.failure(err)
				writeJSON(w, status, body)
				return
			}
		}
		if who == nil {
			redirectTo := loginURL + "?next=" + url.QueryEscape(r.URL.RequestURI())
			writeJSON(w, 401, map[string]any{
				"type":       "about:blank",
				"title":      "unauthorized",
				"status":     401,
				"code":       "unauthorized",
				"detail":     "Sign in to open this ephemeral action link",
				"redirectTo": redirectTo,
			})
			return
		}
		rec, status, code, detail := a.ensureActionOpen(ctx, id)
		if rec == nil {
			refusal(w, status, code, detail)
			return
		}
		visible, err := a.canSeeTarget(ctx, *who, rec.Target)
		if err != nil {
			st, body := a.failure(err)
			writeJSON(w, st, body)
			return
		}
		if !visible {
			refusal(w, 403, "forbidden", "you do not have access to this record")
			return
		}
		switch {
		case sub == "" && r.Method == http.MethodGet:
			writeJSON(w, 200, a.evaluateActionView(*rec, *who))
			return
		case sub == "cancel" && r.Method == http.MethodPost:
			updated, err := a.actionStore.Update(ctx, id, func(ar *ActionRecord) error {
				if ar.State != ActionOpen {
					return refuse(410, "action_gone", "the action is already %s", ar.State)
				}
				ar.State = ActionCancelled
				ar.CancelledAt = a.now().UTC().Format(time.RFC3339Nano)
				ar.CancelledBy = who.Subject
				return nil
			})
			if err != nil {
				st, body := a.failure(err)
				writeJSON(w, st, body)
				return
			}
			_ = a.actionSecrets.WipeAction(ctx, id)
			_ = a.resumeAfterAction(ctx, *updated, "cancelled", who.Subject)
			writeJSON(w, 200, map[string]any{"id": id, "state": ActionCancelled})
			return
		case sub == "submit" && r.Method == http.MethodPost:
			data, err := requestctx.ReadBody(r, 1<<20)
			if errors.Is(err, requestctx.ErrBodyTooLarge) {
				refusal(w, 413, "payload_too_large", err.Error())
				return
			}
			if err != nil {
				refusal(w, 400, "invalid_body", "could not read submission body")
				return
			}
			var body struct {
				Values map[string]any `json:"values"`
			}
			if err := json.Unmarshal(data, &body); err != nil {
				refusal(w, 400, "invalid_body", "submission body must be a JSON object")
				return
			}
			if body.Values == nil {
				body.Values = map[string]any{}
			}
			a.handleActionSubmit(ctx, w, *rec, *who, body.Values)
			return
		default:
			refusal(w, 405, "method_not_allowed", "unsupported method for ephemeral action route")
			return
		}
	})
}

func (a *Agents) handleActionSubmit(ctx context.Context, w http.ResponseWriter, rec ActionRecord, who orchestration.Principal, submitted map[string]any) {
	nonSealed := map[string]any{}
	var sealedRefs []EphemeralRefInfo
	approvals := map[string]string{}
	exp, err := time.Parse(time.RFC3339Nano, rec.ExpiresAt)
	if err != nil || !exp.After(a.now()) {
		exp = a.now().Add(15 * time.Minute)
	}
	for _, b := range rec.Spec.Blocks {
		if b.Type == "record_preview" || b.Type == "diff_preview" {
			continue
		}
		val, present := submitted[b.ID]
		if !present || val == nil || val == "" {
			if b.Required {
				refusal(w, 400, "missing_required_field", fmt.Sprintf("block %q is required", b.ID))
				return
			}
			continue
		}
		reqPerm := defaultBlockPermission(b)
		if !principalCovers(who.Permissions, reqPerm) {
			refusal(w, 403, "forbidden", fmt.Sprintf("block %q requires permission %s", b.ID, reqPerm))
			return
		}
		switch b.Type {
		case "approval":
			decision := strings.ToLower(strings.TrimSpace(fmt.Sprint(val)))
			if decision != "approved" && decision != "approve" && decision != "denied" && decision != "deny" {
				refusal(w, 400, "invalid_approval_decision", fmt.Sprintf("approval block %q must be approved or denied", b.ID))
				return
			}
			if decision == "approve" {
				decision = "approved"
			}
			if decision == "deny" {
				decision = "denied"
			}
			approvals[b.ApprovalID] = decision
			nonSealed[b.ID] = decision
		case "sealed":
			secretStr, ok := val.(string)
			if !ok || strings.TrimSpace(secretStr) == "" {
				refusal(w, 400, "invalid_sealed_value", fmt.Sprintf("sealed block %q must be a non-empty string", b.ID))
				return
			}
			info, err := a.actionSecrets.Seal(ctx, SealSecretInput{
				RunID:     rec.RunID,
				ActionID:  rec.ID,
				BlockID:   b.ID,
				Kind:      b.Kind,
				Value:     secretStr,
				Site:      b.Site,
				Selector:  b.Selector,
				Header:    b.Header,
				ExpiresAt: exp,
			})
			if err != nil {
				st, body := a.failure(err)
				writeJSON(w, st, body)
				return
			}
			sealedRefs = append(sealedRefs, info)
			// Store ONLY the opaque ephemeral:// handle — NEVER the plaintext secret!
			nonSealed[b.ID] = info.Ref
		default:
			nonSealed[b.ID] = val
		}
	}
	// Apply any bundled approvals atomically before marking submitted.
	for approvalID, state := range approvals {
		if err := a.decide(ctx, a.host, who, approvalID, state, "action"); err != nil {
			_ = a.actionSecrets.WipeAction(ctx, rec.ID)
			st, body := a.failure(err)
			writeJSON(w, st, body)
			return
		}
	}
	updated, err := a.actionStore.Update(ctx, rec.ID, func(ar *ActionRecord) error {
		if ar.State != ActionOpen {
			return refuse(410, "action_gone", "this ephemeral link is already %s", ar.State)
		}
		ar.State = ActionSubmitted
		ar.Values = nonSealed
		ar.EphemeralRefs = sealedRefs
		ar.ApprovalDecisions = approvals
		ar.SubmittedAt = a.now().UTC().Format(time.RFC3339Nano)
		ar.SubmittedBy = who.Subject
		return nil
	})
	if err != nil {
		_ = a.actionSecrets.WipeAction(ctx, rec.ID)
		st, body := a.failure(err)
		writeJSON(w, st, body)
		return
	}
	_ = a.resumeAfterAction(ctx, *updated, "submitted", who.Subject)
	writeJSON(w, 200, map[string]any{
		"id":            updated.ID,
		"state":         updated.State,
		"ephemeralRefs": sealedRefs,
		"approvals":     approvals,
	})
}

func (a *Agents) resumeAfterAction(ctx context.Context, rec ActionRecord, outcome, by string) error {
	if a.host == nil || rec.RunID == "" {
		return nil
	}
	payload := map[string]any{
		"actionId":      rec.ID,
		"state":         outcome,
		"by":            by,
		"values":        rec.Values,
		"ephemeralRefs": rec.EphemeralRefs,
		"approvals":     rec.ApprovalDecisions,
	}
	payloadJSON, _ := json.Marshal(payload)
	msg := fmt.Sprintf("Ephemeral action %s %s by %s: %s", rec.ID, outcome, by, string(payloadJSON))
	// Append to run steering queue so both live and freshly resumed runs receive the submission.
	_, _ = a.appendSteering(ctx, rec.RunID, SteeringMessage{
		From:    by,
		Channel: "action",
		Message: msg,
	})
	run, err := a.run(ctx, a.host, rec.RunID)
	if err != nil || run == nil {
		return err
	}
	cp := checkpointOf(run)
	if cp != nil && cp.Suspended && (cp.ActionID == "" || cp.ActionID == rec.ID) {
		return a.enqueue(ctx, a.host, Request{Step: "start", Run: rec.RunID}, 0)
	}
	return nil
}

// RequestAction creates a validated ephemeral action link (/a/<id>) for a run.
func (a *Agents) RequestAction(ctx context.Context, run orchestration.Row, spec ActionSpec, ttlSeconds int) (ActionRecord, string, error) {
	if err := ValidateActionSpec(spec); err != nil {
		return ActionRecord{}, "", err
	}
	if ttlSeconds <= 0 {
		if a.opts.Actions != nil && a.opts.Actions.DefaultTTLSeconds > 0 {
			ttlSeconds = a.opts.Actions.DefaultTTLSeconds
		} else {
			ttlSeconds = 900
		}
	}
	if ttlSeconds > 86400 {
		ttlSeconds = 86400
	}
	now := a.now().UTC()
	target := spec.Context.Target
	if target == nil {
		if targets := targetsOf(run); len(targets) > 0 {
			t := targets[0]
			target = &t
		}
	}
	spec.Context.RunID = run.Str("id")
	rec := ActionRecord{
		ID:        generateActionID(),
		RunID:     run.Str("id"),
		AgentID:   run.Str("agent"),
		AgentName: run.Str("agentName"),
		State:     ActionOpen,
		Spec:      spec,
		Target:    target,
		CreatedAt: now.Format(time.RFC3339Nano),
		ExpiresAt: now.Add(time.Duration(ttlSeconds) * time.Second).Format(time.RFC3339Nano),
	}
	created, err := a.actionStore.Create(ctx, rec)
	if err != nil {
		return ActionRecord{}, "", err
	}
	return created, a.actionURL(created.ID), nil
}
