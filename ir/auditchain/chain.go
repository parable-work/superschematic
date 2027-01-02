// Package auditchain implements the audit wire format, digests and offline
// verification shared by the Go runtime and CLI (#925). Signing and storage
// belong to the runtime. The cross-language vectors live in testdata/audit_vectors.json.
package auditchain

import (
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"

	"github.com/parable-work/superschematic/ir/canonicaljson"
)

const (
	// HashVersion is the current TLV hash format version.
	HashVersion byte = 2

	// GenesisHash is the prev_hash for sequence 1 (64 ASCII '0' hex chars).
	GenesisHash = "0000000000000000000000000000000000000000000000000000000000000000"

	// ReceiptDomainPrefix domain-separates decision receipt digests.
	ReceiptDomainPrefix = "superschematic-decision-receipt-v1\n"

	// CheckpointDomainPrefix domain-separates chain export checkpoint digests.
	CheckpointDomainPrefix = "superschematic-audit-checkpoint-v1\n"

	// GlobalScopeID is the default scope identifier for unscoped chains.
	GlobalScopeID = "global"
)

// ChainEntry represents one row in an audit chain.
type ChainEntry struct {
	ScopeID         string          `json:"scopeId"`
	Seq             int64           `json:"seq"`
	PrevHash        string          `json:"prevHash"`
	EntryHash       string          `json:"entryHash"`
	CreatedAtMicros int64           `json:"createdAtMicros"`
	Payload         json.RawMessage `json:"payload"`
}

// ChainCheckpointBody is the canonical unsigned body of an export checkpoint.
type ChainCheckpointBody struct {
	Table            string `json:"table"`
	ScopeID          string `json:"scopeId"`
	HeadSeq          int64  `json:"headSeq"`
	HeadHash         string `json:"headHash"`
	EntryCount       uint64 `json:"entryCount"`
	ExportedAtMicros int64  `json:"exportedAtMicros"`
}

// SignedChainCheckpoint carries a checkpoint body, its canonical digest, and optional Ed25519 signature.
type SignedChainCheckpoint struct {
	Table            string `json:"table"`
	ScopeID          string `json:"scopeId"`
	HeadSeq          int64  `json:"headSeq"`
	HeadHash         string `json:"headHash"`
	EntryCount       uint64 `json:"entryCount"`
	ExportedAtMicros int64  `json:"exportedAtMicros"`
	CheckpointDigest string `json:"checkpointDigest"`
	Signature        string `json:"signature,omitempty"`
	KeyID            string `json:"keyId,omitempty"`
}

// Body extracts the unsigned checkpoint body.
func (c SignedChainCheckpoint) Body() ChainCheckpointBody {
	return ChainCheckpointBody{
		Table:            c.Table,
		ScopeID:          c.ScopeID,
		HeadSeq:          c.HeadSeq,
		HeadHash:         c.HeadHash,
		EntryCount:       c.EntryCount,
		ExportedAtMicros: c.ExportedAtMicros,
	}
}

// ChainExportBundle is the offline-verifiable JSON export of a chain scope.
type ChainExportBundle struct {
	Kind           string                `json:"kind"`
	Version        uint8                 `json:"version"`
	Table          string                `json:"table"`
	ScopeID        string                `json:"scopeId"`
	AnchorPrevHash string                `json:"anchorPrevHash,omitempty"`
	Entries        []ChainEntry          `json:"entries"`
	Checkpoint     SignedChainCheckpoint `json:"checkpoint"`
}

// DecisionReceiptBody is the canonical unsigned body of a decision receipt.
type DecisionReceiptBody struct {
	ID               string          `json:"id"`
	ScopeID          string          `json:"scopeId"`
	TargetType       string          `json:"targetType"`
	TargetID         string          `json:"targetId"`
	Operation        string          `json:"operation"`
	Outcome          string          `json:"outcome"`
	RuleSnapshot     json.RawMessage `json:"ruleSnapshot"`
	EvidenceSnapshot json.RawMessage `json:"evidenceSnapshot"`
	ActorID          string          `json:"actorId"`
	ActingForID      *string         `json:"actingForId"`
	CreatedAtMicros  int64           `json:"createdAtMicros"`
}

// DecisionReceipt is a signed, offline-verifiable decision receipt.
type DecisionReceipt struct {
	Kind             string          `json:"kind"`
	ID               string          `json:"id"`
	ScopeID          string          `json:"scopeId"`
	TargetType       string          `json:"targetType"`
	TargetID         string          `json:"targetId"`
	Operation        string          `json:"operation"`
	Outcome          string          `json:"outcome"`
	RuleSnapshot     json.RawMessage `json:"ruleSnapshot"`
	EvidenceSnapshot json.RawMessage `json:"evidenceSnapshot"`
	ActorID          string          `json:"actorId"`
	ActingForID      *string         `json:"actingForId"`
	CreatedAtMicros  int64           `json:"createdAtMicros"`
	ReceiptDigest    string          `json:"receiptDigest"`
	Signature        string          `json:"signature,omitempty"`
	KeyID            string          `json:"keyId,omitempty"`
}

// Body extracts the unsigned receipt body.
func (r DecisionReceipt) Body() DecisionReceiptBody {
	return DecisionReceiptBody{
		ID:               r.ID,
		ScopeID:          r.ScopeID,
		TargetType:       r.TargetType,
		TargetID:         r.TargetID,
		Operation:        r.Operation,
		Outcome:          r.Outcome,
		RuleSnapshot:     r.RuleSnapshot,
		EvidenceSnapshot: r.EvidenceSnapshot,
		ActorID:          r.ActorID,
		ActingForID:      r.ActingForID,
		CreatedAtMicros:  r.CreatedAtMicros,
	}
}

// ComputeEntryHash computes the deterministic TLV SHA-256 hash (64 lowercase hex chars)
// folding scopeID, seq, prevHash, createdAtUTCMicros, and canonicalPayload.
func ComputeEntryHash(scopeID string, seq int64, prevHash string, createdAtUTCMicros int64, canonicalPayload string) string {
	h := sha256.New()
	_, _ = h.Write([]byte{HashVersion})
	writeTLVBytes(h, 0x01, []byte(scopeID))
	var seqBuf [8]byte
	binary.BigEndian.PutUint64(seqBuf[:], uint64(seq))
	writeTLVBytes(h, 0x02, seqBuf[:])
	writeTLVBytes(h, 0x03, []byte(prevHash))
	var tsBuf [8]byte
	binary.BigEndian.PutUint64(tsBuf[:], uint64(createdAtUTCMicros))
	writeTLVBytes(h, 0x04, tsBuf[:])
	writeTLVBytes(h, 0x05, []byte(canonicalPayload))
	return hex.EncodeToString(h.Sum(nil))
}

// ComputeEntryHashValue canonicalizes payload and calls ComputeEntryHash.
func ComputeEntryHashValue(scopeID string, seq int64, prevHash string, createdAtUTCMicros int64, payload any) (string, error) {
	canon, err := canonicaljson.Audit(payload)
	if err != nil {
		return "", err
	}
	return ComputeEntryHash(scopeID, seq, prevHash, createdAtUTCMicros, canon), nil
}

func writeTLVBytes(w interface{ Write([]byte) (int, error) }, tag byte, data []byte) {
	var hdr [5]byte
	hdr[0] = tag
	binary.BigEndian.PutUint32(hdr[1:], uint32(len(data)))
	_, _ = w.Write(hdr[:])
	_, _ = w.Write(data)
}

// ComputeReceiptDigest covers the unsigned receipt body in the receipt domain.
func ComputeReceiptDigest(body DecisionReceiptBody) (string, error) {
	// Audit treats zero-length raw snapshots as null. Normalize them before
	// encoding the whole struct, since encoding/json rejects a non-nil empty slice.
	if len(body.RuleSnapshot) == 0 {
		body.RuleSnapshot = nil
	}
	if len(body.EvidenceSnapshot) == 0 {
		body.EvidenceSnapshot = nil
	}
	return digest(ReceiptDomainPrefix, body)
}

// ComputeCheckpointDigest covers the unsigned checkpoint body in the checkpoint domain.
func ComputeCheckpointDigest(body ChainCheckpointBody) (string, error) {
	return digest(CheckpointDomainPrefix, body)
}

func digest(prefix string, body any) (string, error) {
	canon, err := canonicaljson.Audit(body)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	_, _ = h.Write([]byte(prefix))
	_, _ = h.Write([]byte(canon))
	return hex.EncodeToString(h.Sum(nil)), nil
}

// VerifyChainOptions configures VerifyChain.
type VerifyChainOptions struct {
	ExpectedScopeID string
	StartSeq        int64
	AnchorPrevHash  string
}

// ChainVerificationResult summarizes a verified chain.
type ChainVerificationResult struct {
	ScopeID    string `json:"scopeId"`
	EntryCount uint64 `json:"entryCount"`
	HeadSeq    int64  `json:"headSeq"`
	HeadHash   string `json:"headHash"`
}

// TamperError pinpoints the exact (scope_id, seq) where chain verification failed.
type TamperError struct {
	Kind     string
	ScopeID  string
	Seq      int64
	Expected string
	Actual   string
}

func (e *TamperError) Error() string {
	if e.Kind == "sequence_mismatch" {
		return fmt.Sprintf("tamper detected at (scope_id=%s, seq=%d): %s (expected seq=%s, got %s)", e.ScopeID, e.Seq, e.Kind, e.Expected, e.Actual)
	}
	return fmt.Sprintf("tamper detected at (scope_id=%s, seq=%d): %s (expected %s, got %s)", e.ScopeID, e.Seq, e.Kind, e.Expected, e.Actual)
}

// VerifyChain verifies a slice of ChainEntry rows in sequence order.
func VerifyChain(entries []ChainEntry, opts VerifyChainOptions) (ChainVerificationResult, error) {
	startSeq := opts.StartSeq
	if startSeq == 0 {
		startSeq = 1
	}
	anchorPrev := opts.AnchorPrevHash
	if anchorPrev == "" {
		anchorPrev = GenesisHash
	}
	if len(entries) == 0 {
		scope := opts.ExpectedScopeID
		if scope == "" {
			scope = GlobalScopeID
		}
		return ChainVerificationResult{
			ScopeID:    scope,
			EntryCount: 0,
			HeadSeq:    0,
			HeadHash:   anchorPrev,
		}, nil
	}
	scopeID := opts.ExpectedScopeID
	if scopeID == "" {
		scopeID = entries[0].ScopeID
	}
	expectedSeq := startSeq
	expectedPrev := anchorPrev
	var headSeq int64
	headHash := anchorPrev

	for _, entry := range entries {
		if entry.ScopeID != scopeID {
			return ChainVerificationResult{}, &TamperError{
				Kind:     "scope_mismatch",
				ScopeID:  entry.ScopeID,
				Seq:      entry.Seq,
				Expected: scopeID,
				Actual:   entry.ScopeID,
			}
		}
		if entry.Seq != expectedSeq {
			return ChainVerificationResult{}, &TamperError{
				Kind:     "sequence_mismatch",
				ScopeID:  scopeID,
				Seq:      entry.Seq,
				Expected: strconv.FormatInt(expectedSeq, 10),
				Actual:   strconv.FormatInt(entry.Seq, 10),
			}
		}
		if entry.PrevHash != expectedPrev {
			return ChainVerificationResult{}, &TamperError{
				Kind:     "prev_hash_mismatch",
				ScopeID:  scopeID,
				Seq:      entry.Seq,
				Expected: expectedPrev,
				Actual:   entry.PrevHash,
			}
		}
		recomputed, err := ComputeEntryHashValue(entry.ScopeID, entry.Seq, entry.PrevHash, entry.CreatedAtMicros, entry.Payload)
		if err != nil {
			return ChainVerificationResult{}, fmt.Errorf("tamper detected at (scope_id=%s, seq=%d): invalid payload: %w", scopeID, entry.Seq, err)
		}
		if entry.EntryHash != recomputed {
			return ChainVerificationResult{}, &TamperError{
				Kind:     "entry_hash_mismatch",
				ScopeID:  scopeID,
				Seq:      entry.Seq,
				Expected: recomputed,
				Actual:   entry.EntryHash,
			}
		}
		headSeq = entry.Seq
		headHash = entry.EntryHash
		expectedPrev = entry.EntryHash
		expectedSeq++
	}
	return ChainVerificationResult{
		ScopeID:    scopeID,
		EntryCount: uint64(len(entries)),
		HeadSeq:    headSeq,
		HeadHash:   headHash,
	}, nil
}
