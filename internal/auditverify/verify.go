// Package auditverify loads trusted public keys for offline verification
// by the CLI. The Go runtime and CLI share the wire format and verifier
// through ir/auditchain, including the verified key's thumbprint.
package auditverify

import (
	"crypto/ed25519"
	"encoding/json"
	"os"
	"strings"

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

// CanonicalJSON serializes a JSON value in the audit chain's canonical JSON
// (canonicaljson.Audit), which runtime/schema/go/audit writes, byte for
// byte.
func CanonicalJSON(v any) (string, error) {
	raw, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return CanonicalJSONBytes(raw)
}

// CanonicalJSONBytes canonicalizes an arbitrary JSON byte slice.
func CanonicalJSONBytes(raw []byte) (string, error) {
	return canonicaljson.AuditBytes(raw)
}

// ComputeEntryHash computes the deterministic TLV SHA-256 hash of an entry.
func ComputeEntryHash(scopeID string, seq int64, prevHash string, createdAtMicros int64, canonicalPayload string) string {
	return auditchain.ComputeEntryHash(scopeID, seq, prevHash, createdAtMicros, canonicalPayload)
}

// ComputeEntryHashRaw canonicalizes raw JSON payload bytes and computes the entry hash.
func ComputeEntryHashRaw(scopeID string, seq int64, prevHash string, createdAtMicros int64, payload json.RawMessage) (string, error) {
	return auditchain.ComputeEntryHashValue(scopeID, seq, prevHash, createdAtMicros, payload)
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

// Ed25519KeyID returns the RFC 7638 JWK thumbprint for a 32-byte Ed25519 public key.
func Ed25519KeyID(pub ed25519.PublicKey) string {
	return auditchain.Ed25519KeyID(pub)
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
	return auditchain.ParsePublicKey(input)
}

// VerifyDigestSignature verifies an unpadded base64url Ed25519 signature over a hex digest
// against one or more trusted public keys (supporting key rotation via keyId).
func VerifyDigestSignature(hexDigest, signature, keyID string, pubkeys []ed25519.PublicKey) (string, error) {
	return auditchain.VerifyDigestSignature(hexDigest, signature, keyID, pubkeys)
}

// VerifyExport verifies an entire ChainExportBundle (entries, checkpoint metadata,
// checkpoint digest, and Ed25519 signature when pubkeys are provided).
func VerifyExport(bundle ChainExportBundle, pubkeys []ed25519.PublicKey) (ChainVerificationResult, string, error) {
	return auditchain.VerifyExport(bundle, pubkeys)
}

// VerifyReceipt verifies a DecisionReceipt's canonical digest and Ed25519 signature.
func VerifyReceipt(receipt DecisionReceipt, pubkeys []ed25519.PublicKey) (string, error) {
	return auditchain.VerifyReceipt(receipt, pubkeys)
}
