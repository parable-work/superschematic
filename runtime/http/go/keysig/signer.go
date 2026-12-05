package keysig

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// SignerOptions configures request signing for WithKeypairSigner and SignHeaders.
type SignerOptions struct {
	// VoucherProvider optionally supplies a fresh X-Identity-Voucher compact JWS.
	VoucherProvider func(ctx context.Context) (string, error)
	// OwnerAttestation optionally attaches a static X-Agent-Owner-Attestation header.
	OwnerAttestation string
	// OwnerAttestationProvider optionally builds an X-Agent-Owner-Attestation header per host.
	OwnerAttestationProvider func(ctx context.Context, host string) (string, error)
	// Clock replaces time.Now.
	Clock func() time.Time
	// NonceGenerator replaces the default random UUID-v4 nonce generator.
	NonceGenerator func() (string, error)
	// AuxRand optionally supplies 32 bytes of BIP-340 aux randomness (for tests).
	AuxRand []byte
}

// WithKeypairSigner returns a request signer callback compatible with every
// generated Go SDK's AuthConfig.SignRequest hook (#929).
func WithKeypairSigner(key PrivateKey, opts SignerOptions) func(ctx context.Context, method, rawURL string, body []byte) (http.Header, error) {
	return func(ctx context.Context, method, rawURL string, body []byte) (http.Header, error) {
		return SignHeaders(ctx, key, method, rawURL, body, opts)
	}
}

// SignHeaders computes body_sha256 and returns the Authorization: KeySig header
// (plus optional X-Identity-Voucher and X-Agent-Owner-Attestation headers) for
// an outgoing HTTP request.
func SignHeaders(ctx context.Context, key PrivateKey, method, rawURL string, body []byte, opts SignerOptions) (http.Header, error) {
	parsed, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("keysig: parse url %q: %w", rawURL, err)
	}
	host := strings.ToLower(strings.TrimSpace(parsed.Host))
	if host == "" {
		return nil, fmt.Errorf("keysig: url %q has no host", rawURL)
	}
	pathAndQuery := parsed.RequestURI()
	if pathAndQuery == "" {
		pathAndQuery = "/"
	}
	nowFn := opts.Clock
	if nowFn == nil {
		nowFn = time.Now
	}
	ts := nowFn().Unix()
	nonceFn := opts.NonceGenerator
	if nonceFn == nil {
		nonceFn = randomUUIDv4
	}
	nonce, err := nonceFn()
	if err != nil {
		return nil, fmt.Errorf("keysig: generate nonce: %w", err)
	}
	bodyHex := BodySHA256(body)
	canonical := Canonical(method, host, pathAndQuery, bodyHex, ts, nonce)
	var sig []byte
	if len(opts.AuxRand) > 0 {
		sig, err = key.SignWithAux(canonical, opts.AuxRand)
	} else {
		sig, err = key.Sign(canonical)
	}
	if err != nil {
		return nil, err
	}

	headers := make(http.Header)
	headers.Set(HeaderAuthorization, FormatHeader(key.Alg, key.PublicHex(), ts, nonce, bodyHex, hex.EncodeToString(sig)))

	if opts.VoucherProvider != nil {
		voucher, err := opts.VoucherProvider(ctx)
		if err != nil {
			return nil, fmt.Errorf("keysig: voucher provider: %w", err)
		}
		if voucher = strings.TrimSpace(voucher); voucher != "" {
			headers.Set(HeaderVoucher, voucher)
		}
	}
	if opts.OwnerAttestationProvider != nil {
		att, err := opts.OwnerAttestationProvider(ctx, host)
		if err != nil {
			return nil, fmt.Errorf("keysig: owner attestation provider: %w", err)
		}
		if att = strings.TrimSpace(att); att != "" {
			headers.Set(HeaderOwnerAttestation, att)
		}
	} else if att := strings.TrimSpace(opts.OwnerAttestation); att != "" {
		headers.Set(HeaderOwnerAttestation, att)
	}
	return headers, nil
}

// SignOwnerAttestation signs an X-Agent-Owner-Attestation header using ownerKey.
func SignOwnerAttestation(ownerKey PrivateKey, agentPubHex, scopeHost string, issuedAt int64, aux ...[]byte) (string, error) {
	canonical := OwnerCanonical(strings.ToLower(agentPubHex), scopeHost, issuedAt)
	var (
		sig []byte
		err error
	)
	if len(aux) > 0 && len(aux[0]) > 0 {
		sig, err = ownerKey.SignWithAux(canonical, aux[0])
	} else {
		sig, err = ownerKey.Sign(canonical)
	}
	if err != nil {
		return "", err
	}
	return FormatOwnerAttestation(ownerKey.Alg, ownerKey.PublicHex(), strings.ToLower(scopeHost), issuedAt, hex.EncodeToString(sig)), nil
}

func randomUUIDv4() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}
