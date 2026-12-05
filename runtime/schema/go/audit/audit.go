// Package audit implements tamper-evident hash chaining and signed decision
// receipts (#925), matching superschematic-audit (Rust) and
// @superschematic/http-runtime/audit (TypeScript) byte-for-byte.
package audit

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
	"time"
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

// CanonicalJSON serializes any JSON-compatible value into deterministic compact
// JSON with object keys sorted lexicographically by UTF-8 byte order and without
// HTML escaping.
func CanonicalJSON(v any) (string, error) {
	norm, err := normalizeValue(v)
	if err != nil {
		return "", err
	}
	var buf bytes.Buffer
	if err := writeCanonicalJSON(&buf, norm); err != nil {
		return "", err
	}
	return buf.String(), nil
}

func normalizeValue(v any) (any, error) {
	switch val := v.(type) {
	case nil, bool, string, json.Number, int, int8, int16, int32, int64, uint, uint8, uint16, uint32, uint64, float32, float64:
		return val, nil
	case json.RawMessage:
		if len(val) == 0 {
			return nil, nil
		}
		dec := json.NewDecoder(bytes.NewReader(val))
		dec.UseNumber()
		var out any
		if err := dec.Decode(&out); err != nil {
			return nil, err
		}
		return out, nil
	case map[string]any, []any:
		return val, nil
	default:
		// Marshal structs/typed slices/maps to JSON and re-decode with UseNumber.
		raw, err := json.Marshal(val)
		if err != nil {
			return nil, err
		}
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.UseNumber()
		var out any
		if err := dec.Decode(&out); err != nil {
			return nil, err
		}
		return out, nil
	}
}

func writeCanonicalJSON(buf *bytes.Buffer, v any) error {
	switch val := v.(type) {
	case nil:
		buf.WriteString("null")
	case bool:
		if val {
			buf.WriteString("true")
		} else {
			buf.WriteString("false")
		}
	case string:
		writeCanonicalString(buf, val)
	case int:
		buf.WriteString(strconv.FormatInt(int64(val), 10))
	case int8:
		buf.WriteString(strconv.FormatInt(int64(val), 10))
	case int16:
		buf.WriteString(strconv.FormatInt(int64(val), 10))
	case int32:
		buf.WriteString(strconv.FormatInt(int64(val), 10))
	case int64:
		buf.WriteString(strconv.FormatInt(val, 10))
	case uint:
		buf.WriteString(strconv.FormatUint(uint64(val), 10))
	case uint8:
		buf.WriteString(strconv.FormatUint(uint64(val), 10))
	case uint16:
		buf.WriteString(strconv.FormatUint(uint64(val), 10))
	case uint32:
		buf.WriteString(strconv.FormatUint(uint64(val), 10))
	case uint64:
		buf.WriteString(strconv.FormatUint(val, 10))
	case float32:
		return writeCanonicalFloat(buf, float64(val))
	case float64:
		return writeCanonicalFloat(buf, val)
	case json.Number:
		s := val.String()
		if i, err := strconv.ParseInt(s, 10, 64); err == nil {
			buf.WriteString(strconv.FormatInt(i, 10))
			return nil
		}
		if u, err := strconv.ParseUint(s, 10, 64); err == nil {
			buf.WriteString(strconv.FormatUint(u, 10))
			return nil
		}
		f, err := strconv.ParseFloat(s, 64)
		if err != nil {
			return err
		}
		return writeCanonicalFloat(buf, f)
	case []any:
		buf.WriteByte('[')
		for i, item := range val {
			if i > 0 {
				buf.WriteByte(',')
			}
			norm, err := normalizeValue(item)
			if err != nil {
				return err
			}
			if err := writeCanonicalJSON(buf, norm); err != nil {
				return err
			}
		}
		buf.WriteByte(']')
	case map[string]any:
		keys := make([]string, 0, len(val))
		for k := range val {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		buf.WriteByte('{')
		for i, k := range keys {
			if i > 0 {
				buf.WriteByte(',')
			}
			writeCanonicalString(buf, k)
			buf.WriteByte(':')
			norm, err := normalizeValue(val[k])
			if err != nil {
				return err
			}
			if err := writeCanonicalJSON(buf, norm); err != nil {
				return err
			}
		}
		buf.WriteByte('}')
	default:
		norm, err := normalizeValue(val)
		if err != nil {
			return err
		}
		return writeCanonicalJSON(buf, norm)
	}
	return nil
}

func writeCanonicalFloat(buf *bytes.Buffer, f float64) error {
	if math.IsNaN(f) || math.IsInf(f, 0) {
		return errors.New("canonical JSON does not allow NaN or Infinity")
	}
	if f == 0 {
		buf.WriteByte('0')
		return nil
	}
	if math.Trunc(f) == f && math.Abs(f) <= 9_007_199_254_740_991 {
		buf.WriteString(strconv.FormatInt(int64(f), 10))
		return nil
	}
	buf.WriteString(strconv.FormatFloat(f, 'f', -1, 64))
	return nil
}

func writeCanonicalString(buf *bytes.Buffer, s string) {
	buf.WriteByte('"')
	for _, r := range s {
		switch r {
		case '"':
			buf.WriteString(`\"`)
		case '\\':
			buf.WriteString(`\\`)
		case '\b':
			buf.WriteString(`\b`)
		case '\f':
			buf.WriteString(`\f`)
		case '\n':
			buf.WriteString(`\n`)
		case '\r':
			buf.WriteString(`\r`)
		case '\t':
			buf.WriteString(`\t`)
		default:
			if r < 0x20 {
				fmt.Fprintf(buf, `\u%04x`, r)
			} else {
				buf.WriteRune(r)
			}
		}
	}
	buf.WriteByte('"')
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
	canon, err := CanonicalJSON(payload)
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

// ComputeReceiptDigest computes the domain-separated SHA-256 digest of a DecisionReceiptBody.
func ComputeReceiptDigest(body DecisionReceiptBody) (string, error) {
	ruleVal, err := normalizeValue(body.RuleSnapshot)
	if err != nil {
		return "", err
	}
	evVal, err := normalizeValue(body.EvidenceSnapshot)
	if err != nil {
		return "", err
	}
	var actingFor any
	if body.ActingForID != nil {
		actingFor = *body.ActingForID
	}
	m := map[string]any{
		"id":               body.ID,
		"scopeId":          body.ScopeID,
		"targetType":       body.TargetType,
		"targetId":         body.TargetID,
		"operation":        body.Operation,
		"outcome":          body.Outcome,
		"ruleSnapshot":     ruleVal,
		"evidenceSnapshot": evVal,
		"actorId":          body.ActorID,
		"actingForId":      actingFor,
		"createdAtMicros":  body.CreatedAtMicros,
	}
	canon, err := CanonicalJSON(m)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	_, _ = h.Write([]byte(ReceiptDomainPrefix))
	_, _ = h.Write([]byte(canon))
	return hex.EncodeToString(h.Sum(nil)), nil
}

// ComputeCheckpointDigest computes the domain-separated SHA-256 digest of a ChainCheckpointBody.
func ComputeCheckpointDigest(body ChainCheckpointBody) (string, error) {
	m := map[string]any{
		"table":            body.Table,
		"scopeId":          body.ScopeID,
		"headSeq":          body.HeadSeq,
		"headHash":         body.HeadHash,
		"entryCount":       body.EntryCount,
		"exportedAtMicros": body.ExportedAtMicros,
	}
	canon, err := CanonicalJSON(m)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	_, _ = h.Write([]byte(CheckpointDomainPrefix))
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
			return ChainVerificationResult{}, err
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
