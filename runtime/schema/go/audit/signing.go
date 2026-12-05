package audit

import (
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/hex"
	"encoding/pem"
	"errors"
	"fmt"
	"strings"
)

// Ed25519KeyID computes the RFC 7638 JWK thumbprint for a 32-byte Ed25519 public key.
func Ed25519KeyID(pub ed25519.PublicKey) string {
	x := base64.RawURLEncoding.EncodeToString(pub)
	jwk := fmt.Sprintf(`{"crv":"Ed25519","kty":"OKP","x":"%s"}`, x)
	sum := sha256.Sum256([]byte(jwk))
	return base64.RawURLEncoding.EncodeToString(sum[:])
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
	if raw, err := decodeBase64Any(trimmed); err == nil {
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
	trimmed := strings.TrimSpace(input)
	if trimmed == "" {
		return nil, errors.New("empty Ed25519 public key")
	}
	if strings.Contains(trimmed, "-----BEGIN") {
		block, _ := pem.Decode([]byte(trimmed))
		if block == nil {
			return nil, errors.New("invalid PEM block for Ed25519 public key")
		}
		pubAny, err := x509.ParsePKIXPublicKey(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("parse Ed25519 SPKI public key: %w", err)
		}
		pub, ok := pubAny.(ed25519.PublicKey)
		if !ok {
			return nil, errors.New("PEM key is not an Ed25519 public key")
		}
		return pub, nil
	}
	if raw, err := hex.DecodeString(trimmed); err == nil && len(raw) == ed25519.PublicKeySize {
		return ed25519.PublicKey(raw), nil
	}
	if raw, err := decodeBase64Any(trimmed); err == nil {
		if len(raw) == ed25519.PublicKeySize {
			return ed25519.PublicKey(raw), nil
		}
		if pubAny, err := x509.ParsePKIXPublicKey(raw); err == nil {
			if pub, ok := pubAny.(ed25519.PublicKey); ok {
				return pub, nil
			}
		}
	}
	return nil, errors.New("expected Ed25519 SPKI PEM, 64-char hex, or 32-byte base64 public key")
}

// VerifyDigestSignature verifies an unpadded base64url Ed25519 signature over a hex digest.
func VerifyDigestSignature(pub ed25519.PublicKey, hexDigest, signatureB64 string) error {
	sig, err := decodeBase64Any(strings.TrimSpace(signatureB64))
	if err != nil {
		return fmt.Errorf("malformed Ed25519 signature: %w", err)
	}
	if len(sig) != ed25519.SignatureSize || !ed25519.Verify(pub, []byte(hexDigest), sig) {
		return errors.New("invalid Ed25519 signature")
	}
	return nil
}

// VerifyReceipt checks a DecisionReceipt's canonical digest and (when pubKeys is non-empty)
// verifies its Ed25519 signature against the matching key (supporting rotation by keyId).
func VerifyReceipt(receipt DecisionReceipt, pubKeys ...ed25519.PublicKey) error {
	expected, err := ComputeReceiptDigest(receipt.Body())
	if err != nil {
		return err
	}
	if receipt.ReceiptDigest != expected {
		return fmt.Errorf("receipt digest mismatch (expected %s, got %s)", expected, receipt.ReceiptDigest)
	}
	if len(pubKeys) > 0 {
		if receipt.Signature == "" {
			return errors.New("missing Ed25519 signature on decision receipt")
		}
		return verifyWithKeySet(pubKeys, receipt.KeyID, receipt.ReceiptDigest, receipt.Signature)
	}
	return nil
}

// VerifyExport checks a ChainExportBundle's hash chain, checkpoint consistency,
// checkpoint digest, and (when pubKeys is non-empty) checkpoint Ed25519 signature.
func VerifyExport(bundle ChainExportBundle, pubKeys ...ed25519.PublicKey) (ChainVerificationResult, error) {
	var startSeq int64 = 1
	if len(bundle.Entries) > 0 {
		startSeq = bundle.Entries[0].Seq
	}
	verified, err := VerifyChain(bundle.Entries, VerifyChainOptions{
		ExpectedScopeID: bundle.ScopeID,
		StartSeq:        startSeq,
		AnchorPrevHash:  bundle.AnchorPrevHash,
	})
	if err != nil {
		return ChainVerificationResult{}, err
	}
	cp := bundle.Checkpoint
	if cp.Table != bundle.Table {
		return ChainVerificationResult{}, fmt.Errorf("checkpoint table mismatch (%s != %s)", cp.Table, bundle.Table)
	}
	if cp.ScopeID != bundle.ScopeID {
		return ChainVerificationResult{}, fmt.Errorf("checkpoint scopeId mismatch (%s != %s)", cp.ScopeID, bundle.ScopeID)
	}
	if cp.EntryCount != verified.EntryCount {
		return ChainVerificationResult{}, fmt.Errorf("checkpoint entryCount mismatch (%d != %d)", cp.EntryCount, verified.EntryCount)
	}
	if cp.HeadSeq != verified.HeadSeq || cp.HeadHash != verified.HeadHash {
		return ChainVerificationResult{}, fmt.Errorf("checkpoint head mismatch (checkpoint seq=%d hash=%s, chain seq=%d hash=%s)", cp.HeadSeq, cp.HeadHash, verified.HeadSeq, verified.HeadHash)
	}
	expectedDigest, err := ComputeCheckpointDigest(cp.Body())
	if err != nil {
		return ChainVerificationResult{}, err
	}
	if cp.CheckpointDigest != expectedDigest {
		return ChainVerificationResult{}, fmt.Errorf("checkpoint digest mismatch (expected %s, got %s)", expectedDigest, cp.CheckpointDigest)
	}
	if len(pubKeys) > 0 {
		if cp.Signature == "" {
			return ChainVerificationResult{}, errors.New("missing Ed25519 signature on chain export checkpoint")
		}
		if err := verifyWithKeySet(pubKeys, cp.KeyID, cp.CheckpointDigest, cp.Signature); err != nil {
			return ChainVerificationResult{}, err
		}
	}
	return verified, nil
}

func verifyWithKeySet(pubKeys []ed25519.PublicKey, keyID, digest, sig string) error {
	// Prefer a key matching keyID if present, then fall back to trying every provided key.
	if keyID != "" {
		for _, pk := range pubKeys {
			if Ed25519KeyID(pk) == keyID {
				return VerifyDigestSignature(pk, digest, sig)
			}
		}
	}
	for _, pk := range pubKeys {
		if err := VerifyDigestSignature(pk, digest, sig); err == nil {
			return nil
		}
	}
	return fmt.Errorf("Ed25519 signature did not verify against any provided public key (keyId=%q)", keyID)
}

func decodeBase64Any(s string) ([]byte, error) {
	if b, err := base64.RawURLEncoding.DecodeString(s); err == nil {
		return b, nil
	}
	if b, err := base64.URLEncoding.DecodeString(s); err == nil {
		return b, nil
	}
	if b, err := base64.StdEncoding.DecodeString(s); err == nil {
		return b, nil
	}
	return base64.RawStdEncoding.DecodeString(s)
}
