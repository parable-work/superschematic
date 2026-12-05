package keysig

import (
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
)

const (
	// Scheme is the Authorization header scheme for KeySig v1.
	Scheme = "KeySig"
	// HeaderAuthorization is the HTTP header carrying the request signature.
	HeaderAuthorization = "Authorization"
	// HeaderVoucher is the HTTP header carrying a stateless federated identity voucher JWS.
	HeaderVoucher = "X-Identity-Voucher"
	// HeaderOwnerAttestation is the HTTP header carrying an agent owner's signed attestation.
	HeaderOwnerAttestation = "X-Agent-Owner-Attestation"
)

// ParsedHeader is a validated Authorization: KeySig header.
type ParsedHeader struct {
	Version    string
	Alg        string
	PubHex     string
	Pub        []byte
	TS         int64
	Nonce      string
	BodySHA256 string
	SigHex     string
	Sig        []byte
}

// OwnerAttestation is a parsed X-Agent-Owner-Attestation header:
// v1, alg="...", owner_pub="...", scope_host="...", issued_at="...", sig="...".
type OwnerAttestation struct {
	Version     string
	Alg         string
	OwnerPubHex string
	OwnerPub    []byte
	ScopeHost   string
	IssuedAt    int64
	SigHex      string
	Sig         []byte
}

// HasKeySigHeader reports whether headers carry a KeySig Authorization scheme.
func HasKeySigHeader(headers http.Header) bool {
	if headers == nil {
		return false
	}
	v := strings.TrimSpace(headers.Get(HeaderAuthorization))
	if len(v) < len(Scheme) {
		return false
	}
	if !strings.EqualFold(v[:len(Scheme)], Scheme) {
		return false
	}
	return len(v) == len(Scheme) || v[len(Scheme)] == ' ' || v[len(Scheme)] == '\t'
}

// FormatHeader formats an Authorization: KeySig v1 header value.
func FormatHeader(alg, pubHex string, ts int64, nonce, bodySHA256, sigHex string) string {
	return fmt.Sprintf(`%s %s, alg="%s", pub="%s", ts="%d", nonce="%s", body_sha256="%s", sig="%s"`,
		Scheme, Version, alg, strings.ToLower(pubHex), ts, nonce, strings.ToLower(bodySHA256), strings.ToLower(sigHex))
}

// ParseHeader parses and strictly validates an Authorization: KeySig v1 header.
func ParseHeader(raw string) (ParsedHeader, error) {
	s := strings.TrimSpace(raw)
	if len(s) <= len(Scheme) || !strings.EqualFold(s[:len(Scheme)], Scheme) || (s[len(Scheme)] != ' ' && s[len(Scheme)] != '\t') {
		return ParsedHeader{}, errors.New("keysig: Authorization header does not use KeySig scheme")
	}
	rest := strings.TrimSpace(s[len(Scheme):])
	comma := strings.IndexByte(rest, ',')
	if comma < 0 {
		return ParsedHeader{}, errors.New("keysig: missing version or parameters")
	}
	ver := strings.TrimSpace(rest[:comma])
	if ver != Version {
		return ParsedHeader{}, fmt.Errorf("keysig: unsupported version %q", ver)
	}
	params, err := parseQuotedParams(rest[comma+1:])
	if err != nil {
		return ParsedHeader{}, err
	}
	required := []string{"alg", "pub", "ts", "nonce", "body_sha256", "sig"}
	if len(params) != len(required) {
		return ParsedHeader{}, fmt.Errorf("keysig: expected %d parameters, got %d", len(required), len(params))
	}
	for _, k := range required {
		if _, ok := params[k]; !ok {
			return ParsedHeader{}, fmt.Errorf("keysig: missing parameter %q", k)
		}
	}

	alg := params["alg"]
	if !KnownAlg(alg) {
		return ParsedHeader{}, fmt.Errorf("keysig: unknown algorithm %q", alg)
	}
	pubHex, pub, err := decodeFixedLowerHex(params["pub"], 32, "pub")
	if err != nil {
		return ParsedHeader{}, err
	}
	ts, err := strconv.ParseInt(params["ts"], 10, 64)
	if err != nil {
		return ParsedHeader{}, fmt.Errorf("keysig: invalid ts: %w", err)
	}
	nonce := params["nonce"]
	if nonce == "" || len(nonce) > 128 || hasForbiddenTokenChar(nonce) {
		return ParsedHeader{}, errors.New("keysig: invalid nonce")
	}
	bodyHex, _, err := decodeFixedLowerHex(params["body_sha256"], 32, "body_sha256")
	if err != nil {
		return ParsedHeader{}, err
	}
	sigHex, sig, err := decodeFixedLowerHex(params["sig"], 64, "sig")
	if err != nil {
		return ParsedHeader{}, err
	}

	return ParsedHeader{
		Version:    ver,
		Alg:        alg,
		PubHex:     pubHex,
		Pub:        pub,
		TS:         ts,
		Nonce:      nonce,
		BodySHA256: bodyHex,
		SigHex:     sigHex,
		Sig:        sig,
	}, nil
}

// FormatOwnerAttestation formats an X-Agent-Owner-Attestation header value.
func FormatOwnerAttestation(alg, ownerPubHex, scopeHost string, issuedAt int64, sigHex string) string {
	return fmt.Sprintf(`%s, alg="%s", owner_pub="%s", scope_host="%s", issued_at="%d", sig="%s"`,
		Version, alg, strings.ToLower(ownerPubHex), strings.ToLower(scopeHost), issuedAt, strings.ToLower(sigHex))
}

// ParseOwnerAttestation parses and validates an X-Agent-Owner-Attestation header.
func ParseOwnerAttestation(raw string) (OwnerAttestation, error) {
	s := strings.TrimSpace(raw)
	comma := strings.IndexByte(s, ',')
	if comma < 0 {
		return OwnerAttestation{}, errors.New("keysig: malformed owner attestation header")
	}
	ver := strings.TrimSpace(s[:comma])
	if ver != Version {
		return OwnerAttestation{}, fmt.Errorf("keysig: unsupported owner attestation version %q", ver)
	}
	params, err := parseQuotedParams(s[comma+1:])
	if err != nil {
		return OwnerAttestation{}, err
	}
	required := []string{"alg", "owner_pub", "scope_host", "issued_at", "sig"}
	if len(params) != len(required) {
		return OwnerAttestation{}, fmt.Errorf("keysig: owner attestation expected %d parameters, got %d", len(required), len(params))
	}
	for _, k := range required {
		if _, ok := params[k]; !ok {
			return OwnerAttestation{}, fmt.Errorf("keysig: owner attestation missing %q", k)
		}
	}
	alg := params["alg"]
	if !KnownAlg(alg) {
		return OwnerAttestation{}, fmt.Errorf("keysig: owner attestation unknown algorithm %q", alg)
	}
	ownerHex, ownerPub, err := decodeFixedLowerHex(params["owner_pub"], 32, "owner_pub")
	if err != nil {
		return OwnerAttestation{}, err
	}
	scopeHost := strings.ToLower(strings.TrimSpace(params["scope_host"]))
	if scopeHost == "" || hasForbiddenTokenChar(scopeHost) {
		return OwnerAttestation{}, errors.New("keysig: owner attestation invalid scope_host")
	}
	issuedAt, err := strconv.ParseInt(params["issued_at"], 10, 64)
	if err != nil {
		return OwnerAttestation{}, fmt.Errorf("keysig: owner attestation invalid issued_at: %w", err)
	}
	sigHex, sig, err := decodeFixedLowerHex(params["sig"], 64, "sig")
	if err != nil {
		return OwnerAttestation{}, err
	}
	return OwnerAttestation{
		Version:     ver,
		Alg:         alg,
		OwnerPubHex: ownerHex,
		OwnerPub:    ownerPub,
		ScopeHost:   scopeHost,
		IssuedAt:    issuedAt,
		SigHex:      sigHex,
		Sig:         sig,
	}, nil
}

// parseQuotedParams parses comma-separated key="value" parameters without duplicates.
func parseQuotedParams(input string) (map[string]string, error) {
	out := map[string]string{}
	rest := strings.TrimSpace(input)
	if rest == "" {
		return nil, errors.New("keysig: empty parameter list")
	}
	for rest != "" {
		eq := strings.IndexByte(rest, '=')
		if eq <= 0 {
			return nil, errors.New("keysig: malformed parameter")
		}
		key := strings.TrimSpace(rest[:eq])
		if key == "" || hasForbiddenTokenChar(key) {
			return nil, fmt.Errorf("keysig: invalid parameter name %q", key)
		}
		if _, dup := out[key]; dup {
			return nil, fmt.Errorf("keysig: duplicate parameter %q", key)
		}
		valPart := strings.TrimSpace(rest[eq+1:])
		if !strings.HasPrefix(valPart, `"`) {
			return nil, fmt.Errorf("keysig: parameter %q must be double-quoted", key)
		}
		valPart = valPart[1:]
		endQuote := strings.IndexByte(valPart, '"')
		if endQuote < 0 {
			return nil, fmt.Errorf("keysig: unterminated quote for %q", key)
		}
		val := valPart[:endQuote]
		if strings.ContainsAny(val, "\r\n") {
			return nil, fmt.Errorf("keysig: control character in %q", key)
		}
		out[key] = val
		rest = strings.TrimSpace(valPart[endQuote+1:])
		if rest == "" {
			break
		}
		if !strings.HasPrefix(rest, ",") {
			return nil, fmt.Errorf("keysig: expected comma after %q", key)
		}
		rest = strings.TrimSpace(rest[1:])
		if rest == "" {
			return nil, errors.New("keysig: trailing comma in header")
		}
	}
	return out, nil
}

func decodeFixedLowerHex(raw string, wantBytes int, field string) (string, []byte, error) {
	if len(raw) != wantBytes*2 {
		return "", nil, fmt.Errorf("keysig: %s must be %d hex characters, got %d", field, wantBytes*2, len(raw))
	}
	lower := strings.ToLower(raw)
	if lower != raw {
		return "", nil, fmt.Errorf("keysig: %s must be lowercase hex", field)
	}
	b, err := hex.DecodeString(lower)
	if err != nil {
		return "", nil, fmt.Errorf("keysig: invalid hex in %s: %w", field, err)
	}
	return lower, b, nil
}

func hasForbiddenTokenChar(s string) bool {
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c <= 0x20 || c >= 0x7f || c == '"' || c == ',' || c == '\\' {
			return true
		}
	}
	return false
}
