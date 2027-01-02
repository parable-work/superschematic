// Package audit implements tamper-evident hash chaining and signed decision
// receipts (#925), matching superschematic-audit (Rust) and
// @superschematic/http-runtime/audit (TypeScript) byte-for-byte.
package audit

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/parable-work/superschematic/ir/auditchain"
	"github.com/parable-work/superschematic/ir/canonicaljson"
)

const (
	HashVersion            = auditchain.HashVersion
	GenesisHash            = auditchain.GenesisHash
	ReceiptDomainPrefix    = auditchain.ReceiptDomainPrefix
	CheckpointDomainPrefix = auditchain.CheckpointDomainPrefix
	GlobalScopeID          = auditchain.GlobalScopeID
)

type (
	ChainEntry              = auditchain.ChainEntry
	ChainCheckpointBody     = auditchain.ChainCheckpointBody
	SignedChainCheckpoint   = auditchain.SignedChainCheckpoint
	ChainExportBundle       = auditchain.ChainExportBundle
	DecisionReceiptBody     = auditchain.DecisionReceiptBody
	DecisionReceipt         = auditchain.DecisionReceipt
	VerifyChainOptions      = auditchain.VerifyChainOptions
	ChainVerificationResult = auditchain.ChainVerificationResult
	TamperError             = auditchain.TamperError
)

// ToStoragePrecision truncates t to Postgres TIMESTAMPTZ microsecond storage
// precision, returning UTC microseconds since the Unix epoch.
func ToStoragePrecision(t time.Time) int64 {
	u := t.UTC()
	return u.Unix()*1_000_000 + int64(u.Nanosecond()/1_000)
}

// TimeFromUTCMicros converts UTC microseconds since Unix epoch to a UTC time.Time.
func TimeFromUTCMicros(micros int64) time.Time {
	secs := micros / 1_000_000
	rem := micros % 1_000_000
	if rem < 0 {
		secs--
		rem += 1_000_000
	}
	return time.Unix(secs, rem*1_000).UTC()
}

// FormatUTCMicros formats UTC microseconds as RFC 3339 UTC with 6 fractional digits.
func FormatUTCMicros(micros int64) string {
	return TimeFromUTCMicros(micros).Format("2006-01-02T15:04:05.000000Z")
}

// ParseUTCMicros parses an RFC 3339 timestamp string and truncates sub-microsecond
// precision to UTC microseconds.
func ParseUTCMicros(s string) (int64, error) {
	trimmed := strings.TrimSpace(s)
	t, err := time.Parse(time.RFC3339Nano, trimmed)
	if err != nil {
		// Accept Postgres space-separated timestamps too.
		t, err = time.Parse("2006-01-02 15:04:05.999999999Z07:00", trimmed)
		if err != nil {
			return 0, fmt.Errorf("invalid RFC 3339 timestamp %q: %w", s, err)
		}
	}
	return ToStoragePrecision(t), nil
}

// CanonicalJSON serializes any JSON-compatible value into the audit chain's
// canonical JSON (canonicaljson.Audit): object keys sorted by UTF-8 byte
// order, no HTML escaping, and numbers never in exponent form.
func CanonicalJSON(v any) (string, error) {
	return canonicaljson.Audit(v)
}

// ComputeEntryHash computes the deterministic TLV SHA-256 hash (64 lowercase hex chars)
// folding scopeID, seq, prevHash, createdAtUTCMicros, and canonicalPayload.
func ComputeEntryHash(scopeID string, seq int64, prevHash string, createdAtUTCMicros int64, canonicalPayload string) string {
	return auditchain.ComputeEntryHash(scopeID, seq, prevHash, createdAtUTCMicros, canonicalPayload)
}

// ComputeEntryHashValue canonicalizes payload and calls ComputeEntryHash.
func ComputeEntryHashValue(scopeID string, seq int64, prevHash string, createdAtUTCMicros int64, payload any) (string, error) {
	return auditchain.ComputeEntryHashValue(scopeID, seq, prevHash, createdAtUTCMicros, payload)
}

// ComputeReceiptDigest computes the domain-separated SHA-256 digest of a DecisionReceiptBody.
func ComputeReceiptDigest(body DecisionReceiptBody) (string, error) {
	return auditchain.ComputeReceiptDigest(body)
}

// ComputeCheckpointDigest computes the domain-separated SHA-256 digest of a ChainCheckpointBody.
func ComputeCheckpointDigest(body ChainCheckpointBody) (string, error) {
	return auditchain.ComputeCheckpointDigest(body)
}

// VerifyChain verifies a slice of ChainEntry rows in sequence order.
func VerifyChain(entries []ChainEntry, opts VerifyChainOptions) (ChainVerificationResult, error) {
	return auditchain.VerifyChain(entries, opts)
}

// VersionGraphReleaseReceiptInput captures the fields required to mint a
// signed decision receipt for a @versionGraph release (D138, #925).
type VersionGraphReleaseReceiptInput struct {
	ID               string
	ScopeID          string
	TargetType       string
	RootID           string
	ReleaseTag       string
	CommitHash       string
	ParentCommitHash string
	Outcome          string
	ActorID          string
	ActingForID      *string
	RuleSnapshot     any
	EvidenceSnapshot any
	CreatedAt        time.Time
}

// BuildVersionGraphReleaseReceipt constructs a canonical DecisionReceiptBody
// for a @versionGraph release operation (#925), pinning the commit hash,
// parent commit, release tag, and actor provenance.
func BuildVersionGraphReleaseReceipt(in VersionGraphReleaseReceiptInput) (DecisionReceiptBody, error) {
	scope := in.ScopeID
	if scope == "" {
		scope = GlobalScopeID
	}
	outcome := in.Outcome
	if outcome == "" {
		outcome = "accepted"
	}
	op := "versionGraph.release"
	if in.ReleaseTag != "" {
		op = "versionGraph.release:" + in.ReleaseTag
	}
	ruleVal := in.RuleSnapshot
	if ruleVal == nil {
		ruleVal = map[string]any{
			"kind":             "versionGraph.release",
			"releaseTag":       in.ReleaseTag,
			"commitHash":       in.CommitHash,
			"parentCommitHash": in.ParentCommitHash,
		}
	}
	evVal := in.EvidenceSnapshot
	if evVal == nil {
		evVal = map[string]any{
			"rootId":     in.RootID,
			"commitHash": in.CommitHash,
		}
	}
	ruleRaw, err := CanonicalJSON(ruleVal)
	if err != nil {
		return DecisionReceiptBody{}, err
	}
	evRaw, err := CanonicalJSON(evVal)
	if err != nil {
		return DecisionReceiptBody{}, err
	}
	ts := in.CreatedAt
	if ts.IsZero() {
		ts = time.Now().UTC()
	}
	return DecisionReceiptBody{
		ID:               in.ID,
		ScopeID:          scope,
		TargetType:       in.TargetType,
		TargetID:         in.RootID,
		Operation:        op,
		Outcome:          outcome,
		RuleSnapshot:     json.RawMessage(ruleRaw),
		EvidenceSnapshot: json.RawMessage(evRaw),
		ActorID:          in.ActorID,
		ActingForID:      in.ActingForID,
		CreatedAtMicros:  ToStoragePrecision(ts),
	}, nil
}
