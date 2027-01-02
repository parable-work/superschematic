package auditchain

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
	if raw, err := DecodeBase64(trimmed); err == nil {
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

// DecodeBase64 accepts the standard and URL-safe base64 encodings of
// audit keys and signatures, with or without padding.
func DecodeBase64(s string) ([]byte, error) {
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

// VerifyDigestSignature checks the Ed25519 signature of a hex digest. With
// no trusted keys it skips signature verification and returns an empty ID.
// Otherwise it returns the thumbprint of the key that verified the signature.
func VerifyDigestSignature(hexDigest, signature, keyID string, pubKeys []ed25519.PublicKey) (string, error) {
	if len(pubKeys) == 0 {
		return "", nil
	}
	if signature == "" {
		return "", errors.New("missing Ed25519 signature")
	}
	sig, err := DecodeBase64(strings.TrimSpace(signature))
	if err != nil {
		return "", fmt.Errorf("malformed Ed25519 signature: %w", err)
	}
	if len(sig) != ed25519.SignatureSize {
		return "", fmt.Errorf("invalid Ed25519 signature length %d", len(sig))
	}

	// A recognized thumbprint pins the signer. A custom label or missing
	// keyId gives no such hint, so try all the caller's trusted keys.
	if keyID != "" {
		for i, key := range pubKeys {
			if Ed25519KeyID(key) == keyID {
				pubKeys = pubKeys[i : i+1]
				break
			}
		}
	}
	for _, key := range pubKeys {
		if len(key) == ed25519.PublicKeySize && ed25519.Verify(key, []byte(hexDigest), sig) {
			return Ed25519KeyID(key), nil
		}
	}
	return "", errors.New("invalid Ed25519 signature")
}
