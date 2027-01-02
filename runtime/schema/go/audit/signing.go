package audit

import (
	"crypto/ed25519"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"strings"

	"github.com/parable-work/superschematic/ir/auditchain"
)

// Ed25519KeyID computes the RFC 7638 JWK thumbprint for a 32-byte Ed25519 public key.
func Ed25519KeyID(pub ed25519.PublicKey) string {
	return auditchain.Ed25519KeyID(pub)
}

// Signer signs audit checkpoints and decision receipts with an Ed25519 private key.
type Signer struct {
	priv  ed25519.PrivateKey
	pub   ed25519.PublicKey
	keyID string
}

// NewSignerFromSeed constructs a Signer from a 32-byte Ed25519 seed.
func NewSignerFromSeed(seed []byte) (*Signer, error) {
	if len(seed) != ed25519.SeedSize {
		return nil, fmt.Errorf("invalid Ed25519 seed length %d (expected %d)", len(seed), ed25519.SeedSize)
	}
	priv := ed25519.NewKeyFromSeed(seed)
	pub := priv.Public().(ed25519.PublicKey)
	return &Signer{priv: priv, pub: pub, keyID: Ed25519KeyID(pub)}, nil
}

// ParseSigner parses an Ed25519 private key from PKCS#8 PEM, 64-char hex seed, or base64/base64url 32-byte seed.
func ParseSigner(input string) (*Signer, error) {
	trimmed := strings.TrimSpace(input)
	if trimmed == "" {
		return nil, errors.New("empty Ed25519 private key")
	}
	if strings.Contains(trimmed, "-----BEGIN") {
		block, _ := pem.Decode([]byte(trimmed))
		if block == nil {
			return nil, errors.New("invalid PEM block for Ed25519 private key")
		}
		key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("parse Ed25519 PKCS#8 private key: %w", err)
		}
		priv, ok := key.(ed25519.PrivateKey)
		if !ok {
			return nil, errors.New("PEM key is not an Ed25519 private key")
		}
		pub := priv.Public().(ed25519.PublicKey)
		return &Signer{priv: priv, pub: pub, keyID: Ed25519KeyID(pub)}, nil
	}
	if raw, err := hex.DecodeString(trimmed); err == nil && len(raw) == ed25519.SeedSize {
		return NewSignerFromSeed(raw)
	}
	if raw, err := auditchain.DecodeBase64(trimmed); err == nil {
		if len(raw) == ed25519.SeedSize {
			return NewSignerFromSeed(raw)
		}
		if key, err := x509.ParsePKCS8PrivateKey(raw); err == nil {
			if priv, ok := key.(ed25519.PrivateKey); ok {
				pub := priv.Public().(ed25519.PublicKey)
				return &Signer{priv: priv, pub: pub, keyID: Ed25519KeyID(pub)}, nil
			}
		}
	}
	return nil, errors.New("expected Ed25519 PKCS#8 PEM, 64-char hex seed, or 32-byte base64 seed")
}

// WithKeyID overrides the default RFC 7638 thumbprint keyId.
func (s *Signer) WithKeyID(keyID string) *Signer {
	cp := *s
	cp.keyID = keyID
	return &cp
}

// KeyID returns the key identifier embedded in signatures.
func (s *Signer) KeyID() string { return s.keyID }

// PublicKey returns the 32-byte Ed25519 public key.
func (s *Signer) PublicKey() ed25519.PublicKey { return s.pub }

// PublicKeyPEM encodes the public key as SPKI PEM.
func (s *Signer) PublicKeyPEM() (string, error) {
	der, err := x509.MarshalPKIXPublicKey(s.pub)
	if err != nil {
		return "", err
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der})), nil
}

// SignDigest signs a 64-char hex digest and returns unpadded base64url.
func (s *Signer) SignDigest(hexDigest string) string {
	sig := ed25519.Sign(s.priv, []byte(hexDigest))
	return base64.RawURLEncoding.EncodeToString(sig)
}

// SignReceipt computes the receipt digest and signs it.
func (s *Signer) SignReceipt(body DecisionReceiptBody) (DecisionReceipt, error) {
	digest, err := ComputeReceiptDigest(body)
	if err != nil {
		return DecisionReceipt{}, err
	}
	return DecisionReceipt{
		Kind:             "decisionReceipt",
		ID:               body.ID,
		ScopeID:          body.ScopeID,
		TargetType:       body.TargetType,
		TargetID:         body.TargetID,
		Operation:        body.Operation,
		Outcome:          body.Outcome,
		RuleSnapshot:     body.RuleSnapshot,
		EvidenceSnapshot: body.EvidenceSnapshot,
		ActorID:          body.ActorID,
		ActingForID:      body.ActingForID,
		CreatedAtMicros:  body.CreatedAtMicros,
		ReceiptDigest:    digest,
		Signature:        s.SignDigest(digest),
		KeyID:            s.keyID,
	}, nil
}

// SignCheckpoint computes the checkpoint digest and signs it.
func (s *Signer) SignCheckpoint(body ChainCheckpointBody) (SignedChainCheckpoint, error) {
	digest, err := ComputeCheckpointDigest(body)
	if err != nil {
		return SignedChainCheckpoint{}, err
	}
	return SignedChainCheckpoint{
		Table:            body.Table,
		ScopeID:          body.ScopeID,
		HeadSeq:          body.HeadSeq,
		HeadHash:         body.HeadHash,
		EntryCount:       body.EntryCount,
		ExportedAtMicros: body.ExportedAtMicros,
		CheckpointDigest: digest,
		Signature:        s.SignDigest(digest),
		KeyID:            s.keyID,
	}, nil
}

// ParsePublicKey parses an Ed25519 public key from SPKI PEM, 64-char hex, or base64/base64url raw 32-byte key.
func ParsePublicKey(input string) (ed25519.PublicKey, error) {
	return auditchain.ParsePublicKey(input)
}

// VerifyDigestSignature verifies the Ed25519 signature over a hex digest.
func VerifyDigestSignature(pub ed25519.PublicKey, hexDigest, signatureB64 string) error {
	_, err := auditchain.VerifyDigestSignature(hexDigest, signatureB64, "", []ed25519.PublicKey{pub})
	return err
}

// VerifyReceipt checks a DecisionReceipt's canonical digest and, when
// pubKeys is non-empty, verifies its Ed25519 signature.
func VerifyReceipt(receipt DecisionReceipt, pubKeys ...ed25519.PublicKey) error {
	_, err := auditchain.VerifyReceipt(receipt, pubKeys)
	return err
}

// VerifyExport checks a ChainExportBundle's hash chain, checkpoint consistency,
// checkpoint digest, and (when pubKeys is non-empty) checkpoint Ed25519 signature.
func VerifyExport(bundle ChainExportBundle, pubKeys ...ed25519.PublicKey) (ChainVerificationResult, error) {
	verified, _, err := auditchain.VerifyExport(bundle, pubKeys)
	return verified, err
}
