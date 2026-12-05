// Package auditverify implements offline, zero-dependency verification of
// hash-chained audit exports and signed decision receipts (#925). It matches
// runtime/schema/go/audit, runtime/engine/rust/audit, and
// runtime/http/typescript/src/audit byte-for-byte against
// testdata/audit_vectors.json.
package auditverify

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math"
	"os"
	"sort"
	"strconv"
	"strings"
)

const (
	HashVersion            uint8 = 2
	GenesisHash                  = "0000000000000000000000000000000000000000000000000000000000000000"
	GlobalScopeID                = "global"
	ReceiptDomainPrefix          = "superschematic-decision-receipt-v1\n"
	CheckpointDomainPrefix       = "superschematic-audit-checkpoint-v1\n"
)

// ChainEntry matches the wire format of an audit chain export entry.
type ChainEntry struct {
	ScopeID         string          `json:"scopeId"`
	Seq             int64           `json:"seq"`
	PrevHash        string          `json:"prevHash"`
	EntryHash       string          `json:"entryHash"`
	CreatedAtMicros int64           `json:"createdAtMicros"`
	Payload         json.RawMessage `json:"payload"`
}

// ChainCheckpointBody is the canonical unsigned body of a chain export head checkpoint.
type ChainCheckpointBody struct {
	Table            string `json:"table"`
	ScopeID          string `json:"scopeId"`
	HeadSeq          int64  `json:"headSeq"`
	HeadHash         string `json:"headHash"`
	EntryCount       uint64 `json:"entryCount"`
	ExportedAtMicros int64  `json:"exportedAtMicros"`
}

// SignedChainCheckpoint is the signed head checkpoint in a ChainExportBundle.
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

// ChainExportBundle is an offline-verifiable audit chain export JSON document.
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

// DecisionReceipt is a signed, offline-verifiable governance decision receipt.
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

// Body extracts the canonical unsigned body from a DecisionReceipt.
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

// ChainVerificationResult summarizes a verified chain.
type ChainVerificationResult struct {
	ScopeID    string `json:"scopeId"`
	EntryCount uint64 `json:"entryCount"`
	HeadSeq    int64  `json:"headSeq"`
	HeadHash   string `json:"headHash"`
}

// VerifyChainOptions customizes chain verification.
type VerifyChainOptions struct {
	ExpectedScopeID string
	StartSeq        int64
	AnchorPrevHash  string
}

// CanonicalJSON serializes a JSON value with lexicographically sorted keys and
// no HTML escaping, matching runtime/schema/go/audit byte-for-byte.
func CanonicalJSON(v any) (string, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return CanonicalJSONBytes(raw)
}

// CanonicalJSONBytes canonicalizes an arbitrary JSON byte slice.
func CanonicalJSONBytes(raw []byte) (string, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var parsed any
	if err := dec.Decode(&parsed); err != nil {
		return "", err
	}
	var buf bytes.Buffer
	if err := writeCanonicalValue(&buf, parsed); err != nil {
		return "", err
	}
	return buf.String(), nil
}

func writeCanonicalValue(buf *bytes.Buffer, v any) error {
	switch val := v.(type) {
	case nil:
		buf.WriteString("null")
	case bool:
		if val {
			buf.WriteString("true")
		} else {
			buf.WriteString("false")
		}
	case json.Number:
		return writeCanonicalNumber(buf, val.String())
	case float64:
		if math.IsNaN(val) || math.IsInf(val, 0) {
			return errors.New("audit: non-finite number cannot be canonicalized")
		}
		if val == 0 {
			buf.WriteByte('0')
			return nil
		}
		if math.Trunc(val) == val && math.Abs(val) < 9007199254740992 {
			buf.WriteString(strconv.FormatInt(int64(val), 10))
			return nil
		}
		buf.WriteString(strconv.FormatFloat(val, 'g', -1, 64))
	case string:
		writeCanonicalString(buf, val)
	case []any:
		buf.WriteByte('[')
		for i, item := range val {
			if i > 0 {
				buf.WriteByte(',')
			}
			if err := writeCanonicalValue(buf, item); err != nil {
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
			if err := writeCanonicalValue(buf, val[k]); err != nil {
				return err
			}
		}
		buf.WriteByte('}')
	default:
		return fmt.Errorf("audit: unsupported JSON value type %T", v)
	}
	return nil
}

func writeCanonicalNumber(buf *bytes.Buffer, raw string) error {
	if !strings.ContainsAny(raw, ".eE") {
		if i, err := strconv.ParseInt(raw, 10, 64); err == nil {
			buf.WriteString(strconv.FormatInt(i, 10))
			return nil
		}
		if u, err := strconv.ParseUint(raw, 10, 64); err == nil {
			buf.WriteString(strconv.FormatUint(u, 10))
			return nil
		}
	}
	f, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
		return errors.New("audit: non-finite number cannot be canonicalized")
	}
	if f == 0 {
		buf.WriteByte('0')
		return nil
	}
	if math.Trunc(f) == f && math.Abs(f) < 9007199254740992 {
		buf.WriteString(strconv.FormatInt(int64(f), 10))
		return nil
	}
	buf.WriteString(strconv.FormatFloat(f, 'g', -1, 64))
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
			if r >= 0 && r < 0x20 {
				fmt.Fprintf(buf, `\u%04x`, r)
			} else {
				buf.WriteRune(r)
			}
		}
	}
	buf.WriteByte('"')
}

func writeTLV(h interface{ Write([]byte) (int, error) }, tag byte, data []byte) {
	var hdr [5]byte
	hdr[0] = tag
	binary.BigEndian.PutUint32(hdr[1:], uint32(len(data)))
	_, _ = h.Write(hdr[:])
	_, _ = h.Write(data)
}

// ComputeEntryHash computes the deterministic TLV SHA-256 hash of an entry.
func ComputeEntryHash(scopeID string, seq int64, prevHash string, createdAtMicros int64, canonicalPayload string) string {
	h := sha256.New()
	_, _ = h.Write([]byte{HashVersion})
	writeTLV(h, 0x01, []byte(scopeID))
	var seqBuf [8]byte
	binary.BigEndian.PutUint64(seqBuf[:], uint64(seq))
	writeTLV(h, 0x02, seqBuf[:])
	writeTLV(h, 0x03, []byte(prevHash))
	var tsBuf [8]byte
	binary.BigEndian.PutUint64(tsBuf[:], uint64(createdAtMicros))
	writeTLV(h, 0x04, tsBuf[:])
	writeTLV(h, 0x05, []byte(canonicalPayload))
	return hex.EncodeToString(h.Sum(nil))
}

// ComputeEntryHashRaw canonicalizes raw JSON payload bytes and computes the entry hash.
func ComputeEntryHashRaw(scopeID string, seq int64, prevHash string, createdAtMicros int64, payload json.RawMessage) (string, error) {
	canon, err := CanonicalJSONBytes(payload)
	if err != nil {
		return "", err
	}
	return ComputeEntryHash(scopeID, seq, prevHash, createdAtMicros, canon), nil
}

// ComputeReceiptDigest computes the domain-separated SHA-256 digest of a DecisionReceiptBody.
func ComputeReceiptDigest(body DecisionReceiptBody) (string, error) {
	canon, err := CanonicalJSON(body)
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
	canon, err := CanonicalJSON(body)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	_, _ = h.Write([]byte(CheckpointDomainPrefix))
	_, _ = h.Write([]byte(canon))
	return hex.EncodeToString(h.Sum(nil)), nil
}

// Ed25519KeyID returns the RFC 7638 JWK thumbprint for a 32-byte Ed25519 public key.
func Ed25519KeyID(pub ed25519.PublicKey) string {
	x := base64.RawURLEncoding.EncodeToString(pub)
	jwk := fmt.Sprintf(`{"crv":"Ed25519","kty":"OKP","x":"%s"}`, x)
	sum := sha256.Sum256([]byte(jwk))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// LoadPublicKey loads an Ed25519 public key from a file path or raw PEM/hex/base64 string.
func LoadPublicKey(spec string) (ed25519.PublicKey, error) {
	trimmed := strings.TrimSpace(spec)
	if data, err := os.ReadFile(trimmed); err == nil {
		return ParseEd25519PublicKey(string(data))
	}
	return ParseEd25519PublicKey(trimmed)
}

// ParseEd25519PublicKey parses an Ed25519 public key from SPKI PEM, 64-char hex,
// or 32-byte raw base64/base64url.
func ParseEd25519PublicKey(input string) (ed25519.PublicKey, error) {
	trimmed := strings.TrimSpace(input)
	if strings.Contains(trimmed, "-----BEGIN") {
		block, _ := pem.Decode([]byte(trimmed))
		if block == nil {
			return nil, errors.New("invalid PEM block for Ed25519 public key")
		}
		parsed, err := x509.ParsePKIXPublicKey(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("parse Ed25519 public key PEM: %w", err)
		}
		pub, ok := parsed.(ed25519.PublicKey)
		if !ok {
			return nil, fmt.Errorf("expected Ed25519 public key, got %T", parsed)
		}
		return pub, nil
	}
	if raw, err := hex.DecodeString(trimmed); err == nil && len(raw) == ed25519.PublicKeySize {
		return ed25519.PublicKey(raw), nil
	}
	for _, enc := range []*base64.Encoding{base64.RawURLEncoding, base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding} {
		if raw, err := enc.DecodeString(trimmed); err == nil {
			if len(raw) == ed25519.PublicKeySize {
				return ed25519.PublicKey(raw), nil
			}
			if parsed, perr := x509.ParsePKIXPublicKey(raw); perr == nil {
				if pub, ok := parsed.(ed25519.PublicKey); ok {
					return pub, nil
				}
			}
		}
	}
	return nil, errors.New("expected Ed25519 SPKI PEM, 64-char hex, or 32-byte base64 public key")
}

// VerifyDigestSignature verifies an unpadded base64url Ed25519 signature over a hex digest
// against one or more trusted public keys (supporting key rotation via keyId).
func VerifyDigestSignature(hexDigest, signature, keyID string, pubkeys []ed25519.PublicKey) (string, error) {
	if len(pubkeys) == 0 {
		return "", nil
	}
	if signature == "" {
		return "", errors.New("missing Ed25519 signature")
	}
	sigBytes, err := base64.RawURLEncoding.DecodeString(signature)
	if err != nil {
		sigBytes, err = base64.StdEncoding.DecodeString(signature)
		if err != nil {
			return "", fmt.Errorf("decode signature: %w", err)
		}
	}
	if len(sigBytes) != ed25519.SignatureSize {
		return "", fmt.Errorf("invalid Ed25519 signature length %d", len(sigBytes))
	}
	if keyID != "" {
		for _, pk := range pubkeys {
			if Ed25519KeyID(pk) == keyID {
				if ed25519.Verify(pk, []byte(hexDigest), sigBytes) {
					return keyID, nil
				}
				return "", fmt.Errorf("invalid Ed25519 signature for keyId=%s", keyID)
			}
		}
		return "", fmt.Errorf("no provided public key matches keyId=%s", keyID)
	}
	for _, pk := range pubkeys {
		if ed25519.Verify(pk, []byte(hexDigest), sigBytes) {
			return Ed25519KeyID(pk), nil
		}
	}
	return "", errors.New("invalid Ed25519 signature against all provided public keys")
}

// VerifyChain validates a slice of ChainEntry records, returning the verified
// head or an error pinpointing the exact (scope_id, seq) where tampering occurred.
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
	for _, e := range entries {
		if e.ScopeID != scopeID {
			return ChainVerificationResult{}, fmt.Errorf(
				"tamper detected at (scope_id=%s, seq=%d): expected scope_id=%s",
				e.ScopeID, e.Seq, scopeID,
			)
		}
		if e.Seq != expectedSeq {
			return ChainVerificationResult{}, fmt.Errorf(
				"tamper detected at (scope_id=%s, seq=%d): expected seq=%d",
				scopeID, e.Seq, expectedSeq,
			)
		}
		if e.PrevHash != expectedPrev {
			return ChainVerificationResult{}, fmt.Errorf(
				"tamper detected at (scope_id=%s, seq=%d): prev_hash mismatch (expected %s, got %s)",
				scopeID, e.Seq, expectedPrev, e.PrevHash,
			)
		}
		recomputed, err := ComputeEntryHashRaw(e.ScopeID, e.Seq, e.PrevHash, e.CreatedAtMicros, e.Payload)
		if err != nil {
			return ChainVerificationResult{}, fmt.Errorf(
				"tamper detected at (scope_id=%s, seq=%d): invalid payload: %w",
				scopeID, e.Seq, err,
			)
		}
		if e.EntryHash != recomputed {
			return ChainVerificationResult{}, fmt.Errorf(
				"tamper detected at (scope_id=%s, seq=%d): entry_hash mismatch (expected %s, got %s)",
				scopeID, e.Seq, recomputed, e.EntryHash,
			)
		}
		headSeq = e.Seq
		headHash = e.EntryHash
		expectedPrev = e.EntryHash
		expectedSeq++
	}
	return ChainVerificationResult{
		ScopeID:    scopeID,
		EntryCount: uint64(len(entries)),
		HeadSeq:    headSeq,
		HeadHash:   headHash,
	}, nil
}

// VerifyExport verifies an entire ChainExportBundle (entries, checkpoint metadata,
// checkpoint digest, and Ed25519 signature when pubkeys are provided).
func VerifyExport(bundle ChainExportBundle, pubkeys []ed25519.PublicKey) (ChainVerificationResult, string, error) {
	opts := VerifyChainOptions{
		ExpectedScopeID: bundle.ScopeID,
		AnchorPrevHash:  bundle.AnchorPrevHash,
	}
	if len(bundle.Entries) > 0 && bundle.AnchorPrevHash != "" {
		opts.StartSeq = bundle.Entries[0].Seq
	}
	res, err := VerifyChain(bundle.Entries, opts)
	if err != nil {
		return ChainVerificationResult{}, "", err
	}
	cp := bundle.Checkpoint
	if cp.Table != bundle.Table {
		return ChainVerificationResult{}, "", fmt.Errorf("checkpoint mismatch for scope_id=%s: table %q != %q", bundle.ScopeID, cp.Table, bundle.Table)
	}
	if cp.ScopeID != res.ScopeID {
		return ChainVerificationResult{}, "", fmt.Errorf("checkpoint mismatch for scope_id=%s: checkpoint scope_id %q != %q", bundle.ScopeID, cp.ScopeID, res.ScopeID)
	}
	if cp.HeadSeq != res.HeadSeq || cp.HeadHash != res.HeadHash || cp.EntryCount != res.EntryCount {
		return ChainVerificationResult{}, "", fmt.Errorf(
			"checkpoint mismatch for scope_id=%s: checkpoint head (%d, %s, count=%d) != verified chain (%d, %s, count=%d)",
			res.ScopeID, cp.HeadSeq, cp.HeadHash, cp.EntryCount, res.HeadSeq, res.HeadHash, res.EntryCount,
		)
	}
	recomputed, err := ComputeCheckpointDigest(cp.Body())
	if err != nil {
		return ChainVerificationResult{}, "", err
	}
	if cp.CheckpointDigest != recomputed {
		return ChainVerificationResult{}, "", fmt.Errorf("checkpoint digest mismatch (expected %s, got %s)", recomputed, cp.CheckpointDigest)
	}
	verifiedKeyID, err := VerifyDigestSignature(cp.CheckpointDigest, cp.Signature, cp.KeyID, pubkeys)
	if err != nil {
		return ChainVerificationResult{}, "", err
	}
	return res, verifiedKeyID, nil
}

// VerifyReceipt verifies a DecisionReceipt's canonical digest and Ed25519 signature.
func VerifyReceipt(receipt DecisionReceipt, pubkeys []ed25519.PublicKey) (string, error) {
	recomputed, err := ComputeReceiptDigest(receipt.Body())
	if err != nil {
		return "", err
	}
	if receipt.ReceiptDigest != recomputed {
		return "", fmt.Errorf("receipt %s digest mismatch (expected %s, got %s)", receipt.ID, recomputed, receipt.ReceiptDigest)
	}
	return VerifyDigestSignature(receipt.ReceiptDigest, receipt.Signature, receipt.KeyID, pubkeys)
}
