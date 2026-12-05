// Package keysig verifies and signs request-bound keypair signatures, the
// KeySig v1 wire format of #929: an Authorization header whose Ed25519 or
// BIP-340 Schnorr signature covers the request's method, the host the
// server resolves, the raw path and query, the SHA-256 of the raw body, a
// timestamp and a nonce. A leaked header cannot be replayed against another
// URL, method, host or body, nor after the skew window, nor twice when a
// nonce store is configured.
//
// The package is provider-neutral: the keyauth extension's auth provider
// (extensions/keyauth) renders the generated server's wiring over it, and
// any other provider may reuse it. Beside the signature it verifies an
// agent key's owner attestation, pinned on first sight in a
// PublicKeyBinding row, and a federated identity voucher, a short-lived JWS
// an external issuer signs over the key (D200: a workload or agent voucher
// never counts as a person).
//
// The golden vectors every language's implementation is held to live in
// runtime/http/testdata/keysig/vectors.json.
package keysig
