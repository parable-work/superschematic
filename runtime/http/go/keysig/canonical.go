package keysig

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// The algorithms a KeySig header names.
const (
	AlgEd25519 = "ed25519"
	AlgSchnorr = "secp256k1-schnorr"
)

// Version is the wire version every header and canonical string carries.
const Version = "v1"

// EmptyBodySHA256 is the SHA-256 of an empty body, in lowercase hex.
const EmptyBodySHA256 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

// BodySHA256 is the lowercase hex SHA-256 of body.
func BodySHA256(body []byte) string {
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:])
}

// Canonical is the string a KeySig signature covers: v1, the upper-case
// method, the lowercased host, the raw path and query as sent, the body's
// SHA-256, the timestamp and the nonce, one per line.
func Canonical(method, host, pathAndQuery, bodySHA256 string, ts int64, nonce string) string {
	if pathAndQuery == "" {
		pathAndQuery = "/"
	}
	return strings.Join([]string{
		Version,
		strings.ToUpper(method),
		strings.ToLower(host),
		pathAndQuery,
		bodySHA256,
		strconv.FormatInt(ts, 10),
		nonce,
	}, "\n")
}

// OwnerCanonical is the statement an agent's owner signs (#929): the agent's
// public key, the host it is scoped to and when it was issued.
func OwnerCanonical(agentPub, scopeHost string, issuedAt int64) string {
	return strings.Join([]string{
		"v1-owner",
		agentPub,
		strings.ToLower(scopeHost),
		strconv.FormatInt(issuedAt, 10),
	}, "\n")
}

// message is what alg signs for a canonical string: the bytes themselves
// for Ed25519, their SHA-256 for BIP-340, which signs 32-byte messages.
func message(alg, canonical string) []byte {
	if alg == AlgSchnorr {
		sum := sha256.Sum256([]byte(canonical))
		return sum[:]
	}
	return []byte(canonical)
}

// KnownAlg reports whether alg is one KeySig defines.
func KnownAlg(alg string) bool { return alg == AlgEd25519 || alg == AlgSchnorr }

// VerifySignature checks sig over canonical under alg and pub.
func VerifySignature(alg string, pub, sig []byte, canonical string) bool {
	switch alg {
	case AlgEd25519:
		return len(pub) == ed25519.PublicKeySize && len(sig) == ed25519.SignatureSize &&
			ed25519.Verify(ed25519.PublicKey(pub), message(alg, canonical), sig)
	case AlgSchnorr:
		return schnorrVerify(pub, message(alg, canonical), sig)
	}
	return false
}

// PrivateKey is a KeySig signing key: an Ed25519 seed or a secp256k1
// secret, 32 bytes each.
type PrivateKey struct {
	Alg    string
	secret []byte
	public []byte
}

// NewPrivateKey reads a 32-byte secret for alg: an Ed25519 seed, or a
// secp256k1 scalar for BIP-340.
func NewPrivateKey(alg string, secret []byte) (PrivateKey, error) {
	if len(secret) != 32 {
		return PrivateKey{}, fmt.Errorf("keysig: a %s private key is 32 bytes, got %d", alg, len(secret))
	}
	switch alg {
	case AlgEd25519:
		key := ed25519.NewKeyFromSeed(secret)
		return PrivateKey{Alg: alg, secret: append([]byte(nil), secret...), public: []byte(key.Public().(ed25519.PublicKey))}, nil
	case AlgSchnorr:
		pub, err := schnorrPublicKey(secret)
		if err != nil {
			return PrivateKey{}, err
		}
		return PrivateKey{Alg: alg, secret: append([]byte(nil), secret...), public: pub}, nil
	}
	return PrivateKey{}, fmt.Errorf("keysig: unknown algorithm %q", alg)
}

// GenerateKey returns a fresh private key for alg.
func GenerateKey(alg string) (PrivateKey, error) {
	for {
		secret := make([]byte, 32)
		if _, err := rand.Read(secret); err != nil {
			return PrivateKey{}, err
		}
		key, err := NewPrivateKey(alg, secret)
		if err == nil || alg != AlgSchnorr {
			return key, err
		}
	}
}

// PublicHex is the key's public half in lowercase hex.
func (k PrivateKey) PublicHex() string { return hex.EncodeToString(k.public) }

// Sign signs canonical. A BIP-340 signature takes fresh randomness.
func (k PrivateKey) Sign(canonical string) ([]byte, error) {
	if k.Alg == AlgSchnorr {
		aux := make([]byte, 32)
		if _, err := rand.Read(aux); err != nil {
			return nil, err
		}
		return k.SignWithAux(canonical, aux)
	}
	return k.SignWithAux(canonical, nil)
}

// SignWithAux signs canonical with the given BIP-340 aux randomness, for
// reproducible test vectors; Ed25519 ignores aux.
func (k PrivateKey) SignWithAux(canonical string, aux []byte) ([]byte, error) {
	switch k.Alg {
	case AlgEd25519:
		return ed25519.Sign(ed25519.NewKeyFromSeed(k.secret), message(k.Alg, canonical)), nil
	case AlgSchnorr:
		return schnorrSign(k.secret, message(k.Alg, canonical), aux)
	}
	return nil, errors.New("keysig: private key has no algorithm")
}
