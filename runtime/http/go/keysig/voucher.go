package keysig

import (
	"context"
	"crypto"
	"crypto/ecdsa"
	"crypto/ed25519"
	"crypto/elliptic"
	"crypto/rsa"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Actor kinds a federated identity voucher may assert (#929, D200).
const (
	ActorKindPerson   = "person"
	ActorKindAgent    = "agent"
	ActorKindWorkload = "workload"
)

const (
	defaultMaxVoucherTTL      = time.Hour
	defaultJWKSMaxAge         = time.Hour
	defaultJWKSStaleWindow    = 15 * time.Minute
	defaultJWKSRefreshMinInt  = 60 * time.Second
	defaultJWKSFetchTimeout   = 10 * time.Second
	maxVoucherJWKSResponseLen = 1 << 20
	minVoucherRSABits         = 2048
)

// FederatedIssuerConfig configures stateless federated identity voucher
// verification against an external OIDC/corporate IdP JWKS endpoint (#929).
type FederatedIssuerConfig struct {
	Enabled              bool
	JWKSURL              string
	Issuer               string
	Audience             string
	MaxVoucherTTL        time.Duration
	MaxClockSkew         time.Duration
	JWKSMaxAge           time.Duration
	StaleWhileRevalidate time.Duration
	RefreshMinInterval   time.Duration
}

// VoucherClaims are the verified claims extracted from an X-Identity-Voucher JWS.
type VoucherClaims struct {
	Sub       string
	Issuer    string
	Audience  string
	ActorKind string
	Pubkey    string
	IssuedAt  int64
	ExpiresAt int64
	Raw       map[string]any
}

// JWKSFetcher fetches raw JWKS JSON bytes from url.
type JWKSFetcher func(ctx context.Context, url string) ([]byte, error)

// VoucherError classifies a federated voucher failure so middleware returns
// 401 for invalid vouchers and 503 when JWKS is unavailable with no valid cache.
type VoucherError struct {
	Unavailable bool
	Err         error
}

func (e *VoucherError) Error() string { return e.Err.Error() }
func (e *VoucherError) Unwrap() error { return e.Err }

// VoucherVerifier verifies compact JWS X-Identity-Voucher tokens against a
// cached JWKS endpoint with singleflight refresh, rate limiting, and bounded
// stale-while-revalidate (#929).
type VoucherVerifier struct {
	cfg   FederatedIssuerConfig
	fetch JWKSFetcher
	now   func() time.Time

	mu        sync.Mutex
	keys      map[string]jwsPublicKey
	fetchedAt time.Time
	attempted time.Time
	inflight  chan struct{}
}

// VoucherOption customizes a VoucherVerifier.
type VoucherOption func(*VoucherVerifier)

// WithVoucherClock overrides the verifier's clock.
func WithVoucherClock(now func() time.Time) VoucherOption {
	return func(v *VoucherVerifier) { v.now = now }
}

// WithVoucherFetcher overrides the HTTP JWKS fetcher.
func WithVoucherFetcher(fetch JWKSFetcher) VoucherOption {
	return func(v *VoucherVerifier) { v.fetch = fetch }
}

// WithVoucherHTTPClient sets the HTTP client used by the default JWKS fetcher.
func WithVoucherHTTPClient(client *http.Client) VoucherOption {
	return func(v *VoucherVerifier) { v.fetch = defaultJWKSFetcher(client) }
}

// NewVoucherVerifier builds a VoucherVerifier for cfg.
func NewVoucherVerifier(cfg FederatedIssuerConfig, opts ...VoucherOption) (*VoucherVerifier, error) {
	if cfg.JWKSURL == "" {
		return nil, errors.New("keysig: federated_issuer.jwks_url is required")
	}
	if cfg.Issuer == "" {
		return nil, errors.New("keysig: federated_issuer.issuer is required")
	}
	if cfg.Audience == "" {
		return nil, errors.New("keysig: federated_issuer.audience is required")
	}
	if cfg.MaxVoucherTTL <= 0 {
		cfg.MaxVoucherTTL = defaultMaxVoucherTTL
	}
	if cfg.JWKSMaxAge <= 0 {
		cfg.JWKSMaxAge = defaultJWKSMaxAge
	}
	if cfg.StaleWhileRevalidate < 0 {
		cfg.StaleWhileRevalidate = 0
	} else if cfg.StaleWhileRevalidate == 0 {
		cfg.StaleWhileRevalidate = defaultJWKSStaleWindow
	}
	if cfg.RefreshMinInterval <= 0 {
		cfg.RefreshMinInterval = defaultJWKSRefreshMinInt
	}
	v := &VoucherVerifier{
		cfg:   cfg,
		now:   time.Now,
		fetch: defaultJWKSFetcher(&http.Client{Timeout: defaultJWKSFetchTimeout}),
	}
	for _, opt := range opts {
		if opt != nil {
			opt(v)
		}
	}
	return v, nil
}

// Verify checks compact JWS token and asserts it vouches for requestPubHex.
func (v *VoucherVerifier) Verify(ctx context.Context, token, requestPubHex string) (*VoucherClaims, error) {
	parts := strings.Split(strings.TrimSpace(token), ".")
	if len(parts) != 3 || parts[0] == "" || parts[1] == "" || parts[2] == "" {
		return nil, &VoucherError{Err: errors.New("keysig: malformed voucher JWS")}
	}
	headerBytes, err := base64.RawURLEncoding.DecodeString(parts[0])
	if err != nil {
		return nil, &VoucherError{Err: fmt.Errorf("keysig: voucher header base64: %w", err)}
	}
	payloadBytes, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return nil, &VoucherError{Err: fmt.Errorf("keysig: voucher payload base64: %w", err)}
	}
	sigBytes, err := base64.RawURLEncoding.DecodeString(parts[2])
	if err != nil {
		return nil, &VoucherError{Err: fmt.Errorf("keysig: voucher signature base64: %w", err)}
	}

	var hdr struct {
		Alg string `json:"alg"`
		Kid string `json:"kid"`
	}
	if err := json.Unmarshal(headerBytes, &hdr); err != nil {
		return nil, &VoucherError{Err: fmt.Errorf("keysig: voucher header JSON: %w", err)}
	}
	alg := normalizeJWSAlg(hdr.Alg)
	if alg == "" {
		return nil, &VoucherError{Err: fmt.Errorf("keysig: unsupported voucher JWS alg %q", hdr.Alg)}
	}
	if hdr.Kid == "" {
		return nil, &VoucherError{Err: errors.New("keysig: voucher header missing kid")}
	}

	key, err := v.lookupKey(ctx, hdr.Kid)
	if err != nil {
		return nil, err
	}
	if !key.fits(alg) {
		return nil, &VoucherError{Err: fmt.Errorf("keysig: voucher kid %q key type does not match alg %s", hdr.Kid, alg)}
	}
	signingInput := []byte(parts[0] + "." + parts[1])
	if !key.verify(alg, signingInput, sigBytes) {
		return nil, &VoucherError{Err: errors.New("keysig: voucher signature verification failed")}
	}

	var raw map[string]any
	if err := json.Unmarshal(payloadBytes, &raw); err != nil {
		return nil, &VoucherError{Err: fmt.Errorf("keysig: voucher payload JSON: %w", err)}
	}

	nowUnix := v.now().Unix()
	skew := int64(v.cfg.MaxClockSkew / time.Second)

	iss, _ := raw["iss"].(string)
	if iss != v.cfg.Issuer {
		return nil, &VoucherError{Err: fmt.Errorf("keysig: voucher issuer %q does not match %q", iss, v.cfg.Issuer)}
	}
	if !audienceMatches(raw["aud"], v.cfg.Audience) {
		return nil, &VoucherError{Err: errors.New("keysig: voucher audience mismatch")}
	}
	sub, _ := raw["sub"].(string)
	if strings.TrimSpace(sub) == "" {
		return nil, &VoucherError{Err: errors.New("keysig: voucher missing sub")}
	}
	exp, ok := jsonInt64(raw["exp"])
	if !ok {
		return nil, &VoucherError{Err: errors.New("keysig: voucher missing exp")}
	}
	iat, ok := jsonInt64(raw["iat"])
	if !ok {
		return nil, &VoucherError{Err: errors.New("keysig: voucher missing iat")}
	}
	if exp <= nowUnix {
		return nil, &VoucherError{Err: errors.New("keysig: voucher expired")}
	}
	if iat > nowUnix+skew {
		return nil, &VoucherError{Err: errors.New("keysig: voucher issued in the future")}
	}
	if nbf, ok := jsonInt64(raw["nbf"]); ok && nbf > nowUnix+skew {
		return nil, &VoucherError{Err: errors.New("keysig: voucher not yet valid")}
	}
	maxTTLSec := int64(v.cfg.MaxVoucherTTL / time.Second)
	if exp <= iat || (exp-iat) > maxTTLSec {
		return nil, &VoucherError{Err: fmt.Errorf("keysig: voucher ttl %ds exceeds max %ds", exp-iat, maxTTLSec)}
	}

	voucherPub, err := extractVoucherPubkey(raw)
	if err != nil {
		return nil, &VoucherError{Err: err}
	}
	if voucherPub != strings.ToLower(requestPubHex) {
		return nil, &VoucherError{Err: errors.New("keysig: voucher pubkey does not match request signing key")}
	}

	actorKind, _ := raw["actor_kind"].(string)
	switch actorKind {
	case ActorKindPerson, ActorKindAgent, ActorKindWorkload:
	default:
		return nil, &VoucherError{Err: fmt.Errorf("keysig: voucher actor_kind %q must be person, agent, or workload", actorKind)}
	}

	return &VoucherClaims{
		Sub:       sub,
		Issuer:    iss,
		Audience:  v.cfg.Audience,
		ActorKind: actorKind,
		Pubkey:    voucherPub,
		IssuedAt:  iat,
		ExpiresAt: exp,
		Raw:       raw,
	}, nil
}

func (v *VoucherVerifier) lookupKey(ctx context.Context, kid string) (jwsPublicKey, error) {
	for {
		v.mu.Lock()
		now := v.now()
		key, known := v.keys[kid]
		age := now.Sub(v.fetchedAt)
		fresh := v.keys != nil && age < v.cfg.JWKSMaxAge
		withinStale := v.keys != nil && age < (v.cfg.JWKSMaxAge+v.cfg.StaleWhileRevalidate)

		if known && fresh {
			v.mu.Unlock()
			return key, nil
		}
		if wait := v.inflight; wait != nil {
			v.mu.Unlock()
			if known && withinStale {
				return key, nil
			}
			select {
			case <-wait:
				continue
			case <-ctx.Done():
				return jwsPublicKey{}, &VoucherError{Unavailable: true, Err: ctx.Err()}
			}
		}
		if !v.attempted.IsZero() && now.Sub(v.attempted) < v.cfg.RefreshMinInterval {
			hasKeys := v.keys != nil
			v.mu.Unlock()
			switch {
			case known && withinStale:
				return key, nil
			case !hasKeys:
				return jwsPublicKey{}, &VoucherError{Unavailable: true, Err: fmt.Errorf("keysig: no cached JWKS from %s", v.cfg.JWKSURL)}
			default:
				return jwsPublicKey{}, &VoucherError{Err: fmt.Errorf("keysig: unknown voucher kid %q", kid)}
			}
		}

		done := make(chan struct{})
		v.attempted = now
		v.inflight = done
		v.mu.Unlock()

		fetchCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), defaultJWKSFetchTimeout)
		keys, err := fetchJWKSKeys(fetchCtx, v.fetch, v.cfg.JWKSURL)
		cancel()

		v.mu.Lock()
		if err == nil {
			v.keys = keys
			v.fetchedAt = now
		}
		v.inflight = nil
		close(done)
		// If fetch failed, allow serving a known key within stale-while-revalidate,
		// otherwise fail closed.
		staleKey, hasStale := v.keys[kid]
		stillWithinStale := v.keys != nil && now.Sub(v.fetchedAt) < (v.cfg.JWKSMaxAge+v.cfg.StaleWhileRevalidate)
		noKeys := v.keys == nil
		v.mu.Unlock()

		if err != nil {
			if hasStale && stillWithinStale {
				return staleKey, nil
			}
			if noKeys || !stillWithinStale {
				return jwsPublicKey{}, &VoucherError{Unavailable: true, Err: err}
			}
			return jwsPublicKey{}, &VoucherError{Err: fmt.Errorf("keysig: unknown voucher kid %q", kid)}
		}
	}
}

func defaultJWKSFetcher(client *http.Client) JWKSFetcher {
	if client == nil {
		client = &http.Client{Timeout: defaultJWKSFetchTimeout}
	}
	return func(ctx context.Context, url string) ([]byte, error) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
		if err != nil {
			return nil, err
		}
		req.Header.Set("Accept", "application/json")
		resp, err := client.Do(req)
		if err != nil {
			return nil, err
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("keysig: JWKS %s returned HTTP %d", url, resp.StatusCode)
		}
		data, err := io.ReadAll(io.LimitReader(resp.Body, maxVoucherJWKSResponseLen+1))
		if err != nil {
			return nil, err
		}
		if len(data) > maxVoucherJWKSResponseLen {
			return nil, fmt.Errorf("keysig: JWKS %s exceeds %d bytes", url, maxVoucherJWKSResponseLen)
		}
		return data, nil
	}
}

type jwkEntry struct {
	Kty string `json:"kty"`
	Kid string `json:"kid"`
	Use string `json:"use"`
	Crv string `json:"crv"`
	N   string `json:"n"`
	E   string `json:"e"`
	X   string `json:"x"`
	Y   string `json:"y"`
	D   string `json:"d"`
}

type jwsPublicKey struct {
	rsa *rsa.PublicKey
	ec  *ecdsa.PublicKey
	ed  ed25519.PublicKey
}

func normalizeJWSAlg(alg string) string {
	switch alg {
	case "RS256", "ES256", "EdDSA":
		return alg
	case "Ed25519":
		return "EdDSA"
	default:
		return ""
	}
}

func (k jwsPublicKey) fits(alg string) bool {
	switch alg {
	case "RS256":
		return k.rsa != nil
	case "ES256":
		return k.ec != nil
	case "EdDSA":
		return k.ed != nil
	default:
		return false
	}
}

func (k jwsPublicKey) verify(alg string, input, sig []byte) bool {
	switch alg {
	case "RS256":
		sum := sha256.Sum256(input)
		return rsa.VerifyPKCS1v15(k.rsa, crypto.SHA256, sum[:], sig) == nil
	case "ES256":
		if len(sig) != 64 {
			return false
		}
		sum := sha256.Sum256(input)
		r := new(big.Int).SetBytes(sig[:32])
		s := new(big.Int).SetBytes(sig[32:])
		return ecdsa.Verify(k.ec, sum[:], r, s)
	case "EdDSA":
		return len(sig) == ed25519.SignatureSize && ed25519.Verify(k.ed, input, sig)
	default:
		return false
	}
}

func fetchJWKSKeys(ctx context.Context, fetch JWKSFetcher, url string) (map[string]jwsPublicKey, error) {
	data, err := fetch(ctx, url)
	if err != nil {
		return nil, err
	}
	var set struct {
		Keys *[]jwkEntry `json:"keys"`
	}
	if err := json.Unmarshal(data, &set); err != nil {
		return nil, fmt.Errorf("keysig: parse JWKS from %s: %w", url, err)
	}
	if set.Keys == nil {
		return nil, fmt.Errorf("keysig: JWKS from %s missing keys array", url)
	}
	out := map[string]jwsPublicKey{}
	for _, j := range *set.Keys {
		if j.Kid == "" || (j.Use != "" && j.Use != "sig") {
			continue
		}
		if _, dup := out[j.Kid]; dup {
			continue
		}
		pk, err := parseJWSKey(j)
		if err != nil {
			continue
		}
		out[j.Kid] = pk
	}
	return out, nil
}

func parseJWSKey(j jwkEntry) (jwsPublicKey, error) {
	if j.D != "" {
		return jwsPublicKey{}, errors.New("keysig: JWK must not contain private field d")
	}
	switch j.Kty {
	case "RSA":
		nBytes, err := base64.RawURLEncoding.DecodeString(j.N)
		if err != nil || len(nBytes) == 0 {
			return jwsPublicKey{}, errors.New("keysig: invalid RSA n")
		}
		eBytes, err := base64.RawURLEncoding.DecodeString(j.E)
		if err != nil || len(eBytes) == 0 {
			return jwsPublicKey{}, errors.New("keysig: invalid RSA e")
		}
		n := new(big.Int).SetBytes(nBytes)
		if n.BitLen() < minVoucherRSABits {
			return jwsPublicKey{}, errors.New("keysig: RSA modulus too small")
		}
		e := new(big.Int).SetBytes(eBytes)
		if !e.IsInt64() || e.Int64() < 3 || e.Bit(0) == 0 {
			return jwsPublicKey{}, errors.New("keysig: invalid RSA exponent")
		}
		return jwsPublicKey{rsa: &rsa.PublicKey{N: n, E: int(e.Int64())}}, nil
	case "EC":
		if j.Crv != "P-256" {
			return jwsPublicKey{}, errors.New("keysig: unsupported EC curve")
		}
		x, err := base64.RawURLEncoding.DecodeString(j.X)
		if err != nil || len(x) != 32 {
			return jwsPublicKey{}, errors.New("keysig: invalid EC x")
		}
		y, err := base64.RawURLEncoding.DecodeString(j.Y)
		if err != nil || len(y) != 32 {
			return jwsPublicKey{}, errors.New("keysig: invalid EC y")
		}
		uncompressed := append(append([]byte{4}, x...), y...)
		pub, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), uncompressed)
		if err != nil {
			return jwsPublicKey{}, err
		}
		return jwsPublicKey{ec: pub}, nil
	case "OKP":
		if j.Crv != "Ed25519" {
			return jwsPublicKey{}, errors.New("keysig: unsupported OKP curve")
		}
		x, err := base64.RawURLEncoding.DecodeString(j.X)
		if err != nil || len(x) != ed25519.PublicKeySize {
			return jwsPublicKey{}, errors.New("keysig: invalid Ed25519 x")
		}
		return jwsPublicKey{ed: ed25519.PublicKey(x)}, nil
	default:
		return jwsPublicKey{}, fmt.Errorf("keysig: unsupported JWK kty %q", j.Kty)
	}
}

func audienceMatches(aud any, want string) bool {
	switch v := aud.(type) {
	case string:
		return v == want
	case []any:
		for _, item := range v {
			if s, ok := item.(string); ok && s == want {
				return true
			}
		}
	}
	return false
}

func jsonInt64(v any) (int64, bool) {
	f, ok := v.(float64)
	if !ok {
		return 0, false
	}
	i := int64(f)
	if float64(i) != f {
		return 0, false
	}
	return i, true
}

func extractVoucherPubkey(claims map[string]any) (string, error) {
	if p, ok := claims["pubkey"].(string); ok && p != "" {
		lower, _, err := decodeFixedLowerHex(strings.ToLower(p), 32, "voucher.pubkey")
		if err != nil {
			return "", err
		}
		return lower, nil
	}
	if cnf, ok := claims["cnf"].(map[string]any); ok {
		if p, ok := cnf["pubkey"].(string); ok && p != "" {
			lower, _, err := decodeFixedLowerHex(strings.ToLower(p), 32, "voucher.cnf.pubkey")
			if err != nil {
				return "", err
			}
			return lower, nil
		}
		if jwk, ok := cnf["jwk"].(map[string]any); ok {
			x, _ := jwk["x"].(string)
			raw, err := base64.RawURLEncoding.DecodeString(x)
			if err != nil || len(raw) != 32 {
				return "", errors.New("keysig: voucher cnf.jwk.x must be 32-byte base64url key")
			}
			return hex.EncodeToString(raw), nil
		}
	}
	return "", errors.New("keysig: voucher missing pubkey or cnf.jwk binding")
}

// SignEd25519Voucher signs a compact EdDSA JWS voucher with key and kid.
func SignEd25519Voucher(key ed25519.PrivateKey, kid string, claims map[string]any) (string, error) {
	hdrJSON, err := json.Marshal(map[string]string{
		"alg": "EdDSA",
		"typ": "JWT",
		"kid": kid,
	})
	if err != nil {
		return "", err
	}
	payloadJSON, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	h := base64.RawURLEncoding.EncodeToString(hdrJSON)
	p := base64.RawURLEncoding.EncodeToString(payloadJSON)
	signingInput := h + "." + p
	sig := ed25519.Sign(key, []byte(signingInput))
	return signingInput + "." + base64.RawURLEncoding.EncodeToString(sig), nil
}

// Ed25519PublicJWK builds a JWKS entry map for an Ed25519 public key.
func Ed25519PublicJWK(kid string, pub ed25519.PublicKey) map[string]string {
	return map[string]string{
		"kty": "OKP",
		"crv": "Ed25519",
		"use": "sig",
		"kid": kid,
		"x":   base64.RawURLEncoding.EncodeToString(pub),
	}
}
