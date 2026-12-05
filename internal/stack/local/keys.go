package local

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// KeysDir is the directory, in a local environment's state directory, that
// holds each http edge's key slots' key pairs: `<key pair node>.jwk`, the
// private JWK, readable by its owner alone, and `<key pair node>.rotates`,
// when it is next replaced. The output root never holds one.
const KeysDir = "keys"

// JWK is a JSON Web Key (RFC 7517) of an Ed25519 key, as the HTTP runtimes'
// serviceauth package reads it: an OKP key with its RFC 7638 thumbprint as
// kid, and the private member d only in the caller's copy.
type JWK struct {
	Kty string `json:"kty"`
	Crv string `json:"crv"`
	Kid string `json:"kid"`
	Alg string `json:"alg,omitempty"`
	Use string `json:"use,omitempty"`
	X   string `json:"x"`
	D   string `json:"d,omitempty"`
}

// Public returns the key without its private member.
func (k JWK) Public() JWK {
	k.D = ""
	return k
}

// NewKeyPair generates an Ed25519 key pair from random and returns its
// private JWK.
func NewKeyPair(random io.Reader) (JWK, error) {
	public, private, err := ed25519.GenerateKey(random)
	if err != nil {
		return JWK{}, err
	}
	x := base64.RawURLEncoding.EncodeToString(public)
	return JWK{
		Kty: "OKP",
		Crv: KeyAlgorithm,
		Kid: Thumbprint(x),
		Alg: TokenAlgorithm,
		Use: "sig",
		X:   x,
		D:   base64.RawURLEncoding.EncodeToString(private.Seed()),
	}, nil
}

// Thumbprint is the RFC 7638 thumbprint of an Ed25519 public key, given as
// its base64url x: the base64url SHA-256 of {"crv","kty","x"} in that
// order, with no whitespace.
func Thumbprint(x string) string {
	sum := sha256.Sum256([]byte(`{"crv":"` + KeyAlgorithm + `","kty":"OKP","x":"` + x + `"}`))
	return base64.RawURLEncoding.EncodeToString(sum[:])
}

// keyPath is where a key pair's private JWK is kept.
func keyPath(stateDir, id string) string {
	return filepath.Join(stateDir, KeysDir, id+".jwk")
}

// readKey reads a key pair's private JWK, and checks that its public key is
// its private key's.
func readKey(stateDir, id string) (JWK, error) {
	path := keyPath(stateDir, id)
	data, err := os.ReadFile(path)
	if err != nil {
		return JWK{}, err
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var k JWK
	if err := decoder.Decode(&k); err != nil {
		return JWK{}, fmt.Errorf("local: key %s: %w", path, err)
	}
	seed, err := base64.RawURLEncoding.DecodeString(k.D)
	if err != nil || len(seed) != ed25519.SeedSize || k.Kty != "OKP" || k.Crv != KeyAlgorithm {
		return JWK{}, fmt.Errorf("local: key %s is not a private Ed25519 JWK", path)
	}
	public := ed25519.NewKeyFromSeed(seed).Public().(ed25519.PublicKey)
	if k.X != base64.RawURLEncoding.EncodeToString(public) || k.Kid != Thumbprint(k.X) {
		return JWK{}, fmt.Errorf("local: key %s: its x or kid is not its private key's", path)
	}
	return k, nil
}

// rotatesPath is where the time a key slot's key pair rotates is kept,
// `<key pair node>.rotates`, beside its JWK: an RFC 3339 UTC timestamp in
// whole seconds.
func rotatesPath(stateDir, id string) string {
	return filepath.Join(stateDir, KeysDir, id+".rotates")
}

// readSlot reads a key slot's key pair and the time it rotates.
func readSlot(stateDir, id string) (JWK, time.Time, error) {
	k, err := readKey(stateDir, id)
	if err != nil {
		return JWK{}, time.Time{}, err
	}
	data, err := os.ReadFile(rotatesPath(stateDir, id))
	if err != nil {
		return JWK{}, time.Time{}, err
	}
	rotates, err := time.Parse(time.RFC3339, strings.TrimSpace(string(data)))
	if err != nil {
		return JWK{}, time.Time{}, fmt.Errorf("local: key %s: its rotation time: %w", id, err)
	}
	return k, rotates.UTC(), nil
}

// FormatRotates writes the time a key slot rotates as the slot's rotates
// member holds it: RFC 3339 in UTC and whole seconds, as the `time`
// provider's Rotating node writes its rotationRfc3339.
func FormatRotates(t time.Time) string { return t.UTC().Truncate(time.Second).Format(time.RFC3339) }

// The actions ensureKey reports.
const (
	keyKept    = ""
	keyCreated = "create"
	keyRotated = "rotate"
)

// keyAction returns what ensureKey would do to a key slot at now: keep it,
// create it when it is missing or has no rotation time, or rotate it when
// its rotation time has passed.
func keyAction(stateDir string, k *KeyPair, now time.Time) (string, error) {
	_, rotates, err := readSlot(stateDir, k.ID)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return keyCreated, nil
	case err != nil:
		return "", err
	case !now.Before(rotates):
		return keyRotated, nil
	}
	return keyKept, nil
}

// ensureKey reads a key slot's key pair, or generates it and writes it,
// readable by its owner alone, when it is missing or its rotation time has
// passed (section 9.2): a new slot's first key rotates FirstRotationDays
// after now, and each later key RotationDays after it is made, so the two
// slots of an edge rotate half a period apart. It reports what it did,
// keyKept, keyCreated or keyRotated.
func ensureKey(stateDir string, k *KeyPair, now time.Time, random io.Reader) (JWK, time.Time, string, error) {
	action, err := keyAction(stateDir, k, now)
	if err != nil {
		return JWK{}, time.Time{}, "", err
	}
	if action == keyKept {
		key, rotates, err := readSlot(stateDir, k.ID)
		return key, rotates, keyKept, err
	}
	if random == nil {
		random = rand.Reader
	}
	key, err := NewKeyPair(random)
	if err != nil {
		return JWK{}, time.Time{}, "", fmt.Errorf("local: key %s: %w", k.ID, err)
	}
	days := k.RotationDays
	if action == keyCreated && k.FirstRotationDays > 0 {
		days = k.FirstRotationDays
	}
	rotates := now.UTC().Truncate(time.Second).AddDate(0, 0, days)
	data, err := json.Marshal(key)
	if err != nil {
		return JWK{}, time.Time{}, "", err
	}
	path := keyPath(stateDir, k.ID)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return JWK{}, time.Time{}, "", fmt.Errorf("local: key %s: %w", k.ID, err)
	}
	if err := os.WriteFile(path, append(data, '\n'), 0o600); err != nil {
		return JWK{}, time.Time{}, "", fmt.Errorf("local: key %s: %w", k.ID, err)
	}
	if err := os.WriteFile(rotatesPath(stateDir, k.ID), []byte(FormatRotates(rotates)+"\n"), 0o600); err != nil {
		return JWK{}, time.Time{}, "", fmt.Errorf("local: key %s: %w", k.ID, err)
	}
	return key, rotates, action, nil
}
