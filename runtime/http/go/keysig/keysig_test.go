package keysig

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/parable-work/superschematic/runtime/http/go/memorystore"
	"github.com/parable-work/superschematic/runtime/http/go/session"
	"github.com/parable-work/superschematic/runtime/schema/go/access"
)

var updateVectors = flag.Bool("update", false, "regenerate runtime/http/testdata/keysig/vectors.json")

type goldenVectorsFile struct {
	Version           string                `json:"version"`
	RequestVectors    []requestVector       `json:"request_vectors"`
	OwnerAttestations []ownerAttestVector   `json:"owner_attestation_vectors"`
	InvalidHeaders    []invalidHeaderVector `json:"invalid_headers"`
}

type requestVector struct {
	Name                string `json:"name"`
	Alg                 string `json:"alg"`
	SecretHex           string `json:"secret_hex"`
	PubHex              string `json:"pub_hex"`
	AuxHex              string `json:"aux_hex,omitempty"`
	Method              string `json:"method"`
	Host                string `json:"host"`
	PathAndQuery        string `json:"path_and_query"`
	BodyUTF8            string `json:"body_utf8"`
	BodySHA256          string `json:"body_sha256"`
	TS                  int64  `json:"ts"`
	Nonce               string `json:"nonce"`
	Canonical           string `json:"canonical"`
	SigHex              string `json:"sig_hex"`
	AuthorizationHeader string `json:"authorization_header"`
}

type ownerAttestVector struct {
	Name        string `json:"name"`
	Alg         string `json:"alg"`
	OwnerSecret string `json:"owner_secret_hex"`
	OwnerPubHex string `json:"owner_pub_hex"`
	AuxHex      string `json:"aux_hex,omitempty"`
	AgentPubHex string `json:"agent_pub_hex"`
	ScopeHost   string `json:"scope_host"`
	IssuedAt    int64  `json:"issued_at"`
	Canonical   string `json:"canonical"`
	SigHex      string `json:"sig_hex"`
	HeaderValue string `json:"header_value"`
}

type invalidHeaderVector struct {
	Name   string `json:"name"`
	Header string `json:"header"`
}

func vectorsPath(t *testing.T) string {
	t.Helper()
	return filepath.Join("..", "..", "testdata", "keysig", "vectors.json")
}

func buildGoldenVectors(t *testing.T) goldenVectorsFile {
	t.Helper()
	edSecretHex := "9d61b19deffd5a60ba844af492ec2cc44449c5697b326919703bac031cae7f60"
	edSecret, _ := hex.DecodeString(edSecretHex)
	edKey, err := NewPrivateKey(AlgEd25519, edSecret)
	if err != nil {
		t.Fatal(err)
	}

	schnorrSecretHex := "0000000000000000000000000000000000000000000000000000000000000003"
	schnorrSecret, _ := hex.DecodeString(schnorrSecretHex)
	schnorrKey, err := NewPrivateKey(AlgSchnorr, schnorrSecret)
	if err != nil {
		t.Fatal(err)
	}
	auxHex := "0000000000000000000000000000000000000000000000000000000000000001"
	auxBytes, _ := hex.DecodeString(auxHex)

	makeReq := func(name string, key PrivateKey, secretHex, aux string, method, host, pq, body string, ts int64, nonce string) requestVector {
		var auxB []byte
		if aux != "" {
			auxB, _ = hex.DecodeString(aux)
		}
		bodyHash := BodySHA256([]byte(body))
		canon := Canonical(method, host, pq, bodyHash, ts, nonce)
		sig, err := key.SignWithAux(canon, auxB)
		if err != nil {
			t.Fatal(err)
		}
		sigHex := hex.EncodeToString(sig)
		return requestVector{
			Name:                name,
			Alg:                 key.Alg,
			SecretHex:           secretHex,
			PubHex:              key.PublicHex(),
			AuxHex:              aux,
			Method:              method,
			Host:                host,
			PathAndQuery:        pq,
			BodyUTF8:            body,
			BodySHA256:          bodyHash,
			TS:                  ts,
			Nonce:               nonce,
			Canonical:           canon,
			SigHex:              sigHex,
			AuthorizationHeader: FormatHeader(key.Alg, key.PublicHex(), ts, nonce, bodyHash, sigHex),
		}
	}

	makeOwner := func(name string, key PrivateKey, secretHex, aux, agentPub, host string, issuedAt int64) ownerAttestVector {
		var auxB []byte
		if aux != "" {
			auxB, _ = hex.DecodeString(aux)
		}
		canon := OwnerCanonical(agentPub, host, issuedAt)
		sig, err := key.SignWithAux(canon, auxB)
		if err != nil {
			t.Fatal(err)
		}
		sigHex := hex.EncodeToString(sig)
		return ownerAttestVector{
			Name:        name,
			Alg:         key.Alg,
			OwnerSecret: secretHex,
			OwnerPubHex: key.PublicHex(),
			AuxHex:      aux,
			AgentPubHex: agentPub,
			ScopeHost:   host,
			IssuedAt:    issuedAt,
			Canonical:   canon,
			SigHex:      sigHex,
			HeaderValue: FormatOwnerAttestation(key.Alg, key.PublicHex(), host, issuedAt, sigHex),
		}
	}

	_ = auxBytes
	return goldenVectorsFile{
		Version: Version,
		RequestVectors: []requestVector{
			makeReq("ed25519-get-empty-body", edKey, edSecretHex, "", "GET", "api.example.org", "/v1/items?limit=10&sort=asc", "", 1700000000, "550e8400-e29b-41d4-a716-446655440000"),
			makeReq("ed25519-post-json-body", edKey, edSecretHex, "", "POST", "API.Example.ORG:8443", "/v1/orders", `{"amount":42,"currency":"USD"}`, 1700000123, "7a9c5b20-1111-4222-8333-444455556666"),
			makeReq("schnorr-get-empty-body", schnorrKey, schnorrSecretHex, auxHex, "GET", "api.example.org", "/v1/items?limit=10&sort=asc", "", 1700000000, "550e8400-e29b-41d4-a716-446655440000"),
			makeReq("schnorr-post-json-body", schnorrKey, schnorrSecretHex, auxHex, "POST", "api.example.org", "/v1/orders", `{"amount":42,"currency":"USD"}`, 1700000123, "7a9c5b20-1111-4222-8333-444455556666"),
		},
		OwnerAttestations: []ownerAttestVector{
			makeOwner("ed25519-owner-attestation", edKey, edSecretHex, "", schnorrKey.PublicHex(), "api.example.org", 1700000000),
			makeOwner("schnorr-owner-attestation", schnorrKey, schnorrSecretHex, auxHex, edKey.PublicHex(), "api.example.org", 1700000000),
		},
		InvalidHeaders: []invalidHeaderVector{
			{Name: "missing-scheme", Header: "Bearer abc"},
			{Name: "wrong-version", Header: `KeySig v2, alg="ed25519", pub="` + edKey.PublicHex() + `", ts="1700000000", nonce="n1", body_sha256="` + EmptyBodySHA256 + `", sig="` + hex.EncodeToString(make([]byte, 64)) + `"`},
			{Name: "missing-ts", Header: `KeySig v1, alg="ed25519", pub="` + edKey.PublicHex() + `", nonce="n1", body_sha256="` + EmptyBodySHA256 + `", sig="` + hex.EncodeToString(make([]byte, 64)) + `"`},
			{Name: "unknown-alg", Header: `KeySig v1, alg="rsa", pub="` + edKey.PublicHex() + `", ts="1700000000", nonce="n1", body_sha256="` + EmptyBodySHA256 + `", sig="` + hex.EncodeToString(make([]byte, 64)) + `"`},
			{Name: "uppercase-pub-hex", Header: `KeySig v1, alg="ed25519", pub="D75A980182B10AB7D54BFED3C964073A0EE172F3DAA62325AF021A68F707511A", ts="1700000000", nonce="n1", body_sha256="` + EmptyBodySHA256 + `", sig="` + hex.EncodeToString(make([]byte, 64)) + `"`},
		},
	}
}

func TestBIP340SpecVector0(t *testing.T) {
	// Official BIP-340 test vector 0:
	// secret key = 3, pubkey = F9308A019258C31049344F85F89D5229B531C845836F99B08601F113BCE036F9
	// msg = 00..00, aux = 00..00
	// sig = E907831F80848D1069A5371B402410364BDF1C5F8307B0084C55F1CE2DCA821525F66A4A85EA8B71E482A74F382D2CE5EBEEE8FDB2172F477DF4900D310536C0
	secret, _ := hex.DecodeString("0000000000000000000000000000000000000000000000000000000000000003")
	wantPub := "f9308a019258c31049344f85f89d5229b531c845836f99b08601f113bce036f9"
	msg := make([]byte, 32)
	aux := make([]byte, 32)
	wantSig := "e907831f80848d1069a5371b402410364bdf1c5f8307b0084c55f1ce2dca821525f66a4a85ea8b71e482a74f382d2ce5ebeee8fdb2172f477df4900d310536c0"

	pub, err := schnorrPublicKey(secret)
	if err != nil {
		t.Fatal(err)
	}
	if got := hex.EncodeToString(pub); got != wantPub {
		t.Fatalf("bip340 pub = %s, want %s", got, wantPub)
	}
	sig, err := schnorrSign(secret, msg, aux)
	if err != nil {
		t.Fatal(err)
	}
	if got := hex.EncodeToString(sig); got != wantSig {
		t.Fatalf("bip340 sig = %s, want %s", got, wantSig)
	}
	if !schnorrVerify(pub, msg, sig) {
		t.Fatal("bip340 verify returned false for spec vector 0")
	}
}

func TestGoldenVectors(t *testing.T) {
	path := vectorsPath(t)
	if *updateVectors {
		vf := buildGoldenVectors(t)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		data, err := json.MarshalIndent(vf, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, append(data, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read golden vectors %s: %v", path, err)
	}
	var vf goldenVectorsFile
	if err := json.Unmarshal(raw, &vf); err != nil {
		t.Fatalf("parse golden vectors: %v", err)
	}

	for _, vec := range vf.RequestVectors {
		t.Run(vec.Name, func(t *testing.T) {
			secret, err := hex.DecodeString(vec.SecretHex)
			if err != nil {
				t.Fatal(err)
			}
			key, err := NewPrivateKey(vec.Alg, secret)
			if err != nil {
				t.Fatal(err)
			}
			if key.PublicHex() != vec.PubHex {
				t.Fatalf("pub = %s, want %s", key.PublicHex(), vec.PubHex)
			}
			bodyHash := BodySHA256([]byte(vec.BodyUTF8))
			if bodyHash != vec.BodySHA256 {
				t.Fatalf("body_sha256 = %s, want %s", bodyHash, vec.BodySHA256)
			}
			canon := Canonical(vec.Method, vec.Host, vec.PathAndQuery, bodyHash, vec.TS, vec.Nonce)
			if canon != vec.Canonical {
				t.Fatalf("canonical mismatch:\ngot:  %q\nwant: %q", canon, vec.Canonical)
			}
			var aux []byte
			if vec.AuxHex != "" {
				aux, _ = hex.DecodeString(vec.AuxHex)
			}
			sig, err := key.SignWithAux(canon, aux)
			if err != nil {
				t.Fatal(err)
			}
			if hex.EncodeToString(sig) != vec.SigHex {
				t.Fatalf("sig = %s, want %s", hex.EncodeToString(sig), vec.SigHex)
			}
			hdr := FormatHeader(vec.Alg, key.PublicHex(), vec.TS, vec.Nonce, bodyHash, vec.SigHex)
			if hdr != vec.AuthorizationHeader {
				t.Fatalf("header = %s, want %s", hdr, vec.AuthorizationHeader)
			}
			parsed, err := ParseHeader(hdr)
			if err != nil {
				t.Fatalf("ParseHeader: %v", err)
			}
			if !VerifySignature(parsed.Alg, parsed.Pub, parsed.Sig, canon) {
				t.Fatal("VerifySignature failed on golden vector")
			}
		})
	}

	for _, vec := range vf.OwnerAttestations {
		t.Run(vec.Name, func(t *testing.T) {
			secret, _ := hex.DecodeString(vec.OwnerSecret)
			key, err := NewPrivateKey(vec.Alg, secret)
			if err != nil {
				t.Fatal(err)
			}
			var aux []byte
			if vec.AuxHex != "" {
				aux, _ = hex.DecodeString(vec.AuxHex)
			}
			hdr, err := SignOwnerAttestation(key, vec.AgentPubHex, vec.ScopeHost, vec.IssuedAt, aux)
			if err != nil {
				t.Fatal(err)
			}
			if hdr != vec.HeaderValue {
				t.Fatalf("owner header = %s, want %s", hdr, vec.HeaderValue)
			}
			att, err := ParseOwnerAttestation(hdr)
			if err != nil {
				t.Fatalf("ParseOwnerAttestation: %v", err)
			}
			canon := OwnerCanonical(vec.AgentPubHex, att.ScopeHost, att.IssuedAt)
			if canon != vec.Canonical {
				t.Fatalf("owner canonical mismatch")
			}
			if !VerifySignature(att.Alg, att.OwnerPub, att.Sig, canon) {
				t.Fatal("owner attestation signature verify failed")
			}
		})
	}

	for _, bad := range vf.InvalidHeaders {
		t.Run("invalid-"+bad.Name, func(t *testing.T) {
			if _, err := ParseHeader(bad.Header); err == nil {
				t.Fatalf("expected ParseHeader to reject %q", bad.Header)
			}
		})
	}
}

type mapRoleStore struct {
	mu    sync.RWMutex
	roles map[string][]session.Role
}

func (s *mapRoleStore) ListRolesForPrincipal(_ context.Context, id string) ([]session.Role, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.roles[id], nil
}

func TestMiddlewareSecurityTamperingSkewReplayAndBodyLimit(t *testing.T) {
	now := time.Unix(1700000100, 0)
	key, err := GenerateKey(AlgEd25519)
	if err != nil {
		t.Fatal(err)
	}
	bindings := NewMemoryBindingStore(Binding{
		ID:            "b1",
		Pubkey:        key.PublicHex(),
		Algorithm:     AlgEd25519,
		PrincipalID:   "user-1",
		PrincipalKind: "user",
	})
	nonceStore := memorystore.NewInProcess("cache")
	defer func() { _ = nonceStore.Close() }()

	verifier, err := NewVerifier(Config{
		MaxClockSkew: 60 * time.Second,
		NonceStore:   nonceStore,
		MaxBodyBytes: 64,
		Bindings:     bindings,
		Clock:        func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}

	var gotBody string
	var gotCaller access.Principal
	handler := verifier.Middleware()(session.RequireAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var buf bytes.Buffer
		_, _ = buf.ReadFrom(r.Body)
		gotBody = buf.String()
		gotCaller = session.GetCaller(r.Context())
		w.WriteHeader(http.StatusOK)
	})))

	signReq := func(method, targetURL, body string, ts time.Time, nonce string) *http.Request {
		hdrs, err := SignHeaders(context.Background(), key, method, targetURL, []byte(body), SignerOptions{
			Clock:          func() time.Time { return ts },
			NonceGenerator: func() (string, error) { return nonce, nil },
		})
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(method, targetURL, bytes.NewBufferString(body))
		for k, vals := range hdrs {
			for _, v := range vals {
				req.Header.Add(k, v)
			}
		}
		return req
	}

	// Valid signed request succeeds and preserves body for downstream handler.
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, signReq("POST", "https://api.example.org/v1/items?a=1", `{"ok":true}`, now, "nonce-1"))
	if rec.Code != http.StatusOK {
		t.Fatalf("valid request status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if gotBody != `{"ok":true}` || gotCaller.Subject != "user-1" || gotCaller.Kind != access.KindUser {
		t.Fatalf("got body=%q caller=%+v", gotBody, gotCaller)
	}

	// Replayed nonce -> 401.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, signReq("POST", "https://api.example.org/v1/items?a=1", `{"ok":true}`, now, "nonce-1"))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("replayed nonce status = %d, want 401", rec.Code)
	}

	// Tampered URL path -> 401.
	req := signReq("POST", "https://api.example.org/v1/items?a=1", `{"ok":true}`, now, "nonce-2")
	req.URL.Path = "/v1/other"
	req.RequestURI = "/v1/other?a=1"
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("tampered path status = %d, want 401", rec.Code)
	}

	// Tampered query param -> 401.
	req = signReq("POST", "https://api.example.org/v1/items?a=1", `{"ok":true}`, now, "nonce-3")
	req.URL.RawQuery = "a=2"
	req.RequestURI = "/v1/items?a=2"
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("tampered query status = %d, want 401", rec.Code)
	}

	// Tampered HTTP method -> 401.
	req = signReq("POST", "https://api.example.org/v1/items?a=1", `{"ok":true}`, now, "nonce-4")
	req.Method = "PUT"
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("tampered method status = %d, want 401", rec.Code)
	}

	// Tampered Host header -> 401.
	req = signReq("POST", "https://api.example.org/v1/items?a=1", `{"ok":true}`, now, "nonce-5")
	req.Host = "evil.example.org"
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("tampered host status = %d, want 401", rec.Code)
	}

	// Conflicting X-Forwarded-Host spoofing -> 401.
	req = signReq("POST", "https://api.example.org/v1/items?a=1", `{"ok":true}`, now, "nonce-6")
	req.Header.Set("X-Forwarded-Host", "spoofed.example.org")
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("conflicting X-Forwarded-Host status = %d, want 401", rec.Code)
	}

	// 1-byte body change -> 401.
	req = signReq("POST", "https://api.example.org/v1/items?a=1", `{"ok":true}`, now, "nonce-7")
	req.Body = httptest.NewRequest("POST", "https://api.example.org/v1/items?a=1", bytes.NewBufferString(`{"ok":truf}`)).Body
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("tampered 1-byte body status = %d, want 401", rec.Code)
	}

	// Expired timestamp (> 60s skew) -> 401.
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, signReq("POST", "https://api.example.org/v1/items?a=1", `{"ok":true}`, now.Add(-61*time.Second), "nonce-8"))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expired timestamp status = %d, want 401", rec.Code)
	}

	// Exceeding MaxBodyBytes (64 bytes) -> 413 before hashing.
	bigBody := string(bytes.Repeat([]byte("a"), 100))
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, signReq("POST", "https://api.example.org/v1/items?a=1", bigBody, now, "nonce-9"))
	if rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body status = %d, want 413", rec.Code)
	}

	// Revoked public key -> 401.
	revokedAt := now.Add(-time.Second)
	bindings.Put(Binding{
		ID:            "b1",
		Pubkey:        key.PublicHex(),
		Algorithm:     AlgEd25519,
		PrincipalID:   "user-1",
		PrincipalKind: "user",
		RevokedAt:     &revokedAt,
	})
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, signReq("POST", "https://api.example.org/v1/items?a=1", `{"ok":true}`, now, "nonce-10"))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("revoked key status = %d, want 401", rec.Code)
	}
}

func TestMiddlewareReplayFailClosedVsGracefulDegrade(t *testing.T) {
	now := time.Unix(1700000100, 0)
	key, _ := GenerateKey(AlgEd25519)
	bindings := NewMemoryBindingStore(Binding{
		Pubkey: key.PublicHex(), Algorithm: AlgEd25519, PrincipalID: "u1", PrincipalKind: "user",
	})
	disabledStore := memorystore.Disabled("cache")

	makeHandler := func(failClosed bool) http.Handler {
		v, err := NewVerifier(Config{
			NonceStore:       disabledStore,
			ReplayFailClosed: failClosed,
			Bindings:         bindings,
			Clock:            func() time.Time { return now },
		})
		if err != nil {
			t.Fatal(err)
		}
		return v.Middleware()(session.RequireAuth(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
		})))
	}

	buildReq := func(nonce string) *http.Request {
		hdrs, _ := SignHeaders(context.Background(), key, "GET", "https://api.example.org/ping", nil, SignerOptions{
			Clock:          func() time.Time { return now },
			NonceGenerator: func() (string, error) { return nonce, nil },
		})
		req := httptest.NewRequest("GET", "https://api.example.org/ping", nil)
		req.Header = hdrs
		return req
	}

	rec := httptest.NewRecorder()
	makeHandler(true).ServeHTTP(rec, buildReq("n1"))
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("failClosed=true status = %d, want 503", rec.Code)
	}

	rec = httptest.NewRecorder()
	makeHandler(false).ServeHTTP(rec, buildReq("n2"))
	if rec.Code != http.StatusOK {
		t.Fatalf("failClosed=false status = %d, want 200", rec.Code)
	}
}

func TestAgentFirstOwnerPinningOwnerMismatchAndRoleNarrowing(t *testing.T) {
	now := time.Unix(1700000200, 0)
	owner1, _ := GenerateKey(AlgEd25519)
	owner2, _ := GenerateKey(AlgSchnorr)
	agentKey, _ := GenerateKey(AlgEd25519)

	bindings := NewMemoryBindingStore(
		Binding{Pubkey: owner1.PublicHex(), Algorithm: AlgEd25519, PrincipalID: "owner-1", PrincipalKind: "user"},
		Binding{Pubkey: owner2.PublicHex(), Algorithm: AlgSchnorr, PrincipalID: "owner-2", PrincipalKind: "user"},
		Binding{Pubkey: agentKey.PublicHex(), Algorithm: AlgEd25519, PrincipalID: "agent-1", PrincipalKind: "agent"},
	)
	roles := &mapRoleStore{
		roles: map[string][]session.Role{
			"agent-1": {{Name: "agent", Permissions: []string{"orders.read", "orders.write", "billing.refund"}}},
			"owner-1": {{Name: "owner", Permissions: []string{"orders"}}},
		},
	}

	verifier, err := NewVerifier(Config{
		RequireOwnerAttestationForAgents: true,
		Bindings:                         bindings,
		Roles:                            roles,
		Clock:                            func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}

	var gotCaller access.Principal
	var gotRoles []session.Role
	handler := verifier.Middleware()(session.RequireAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotCaller = session.GetCaller(r.Context())
		gotRoles = session.GetRoles(r.Context())
		w.WriteHeader(http.StatusOK)
	})))

	// Without owner attestation on unpinned agent key -> 401.
	hdrs, _ := SignHeaders(context.Background(), agentKey, "GET", "https://api.example.org/orders", nil, SignerOptions{
		Clock: func() time.Time { return now },
	})
	req := httptest.NewRequest("GET", "https://api.example.org/orders", nil)
	req.Header = hdrs
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("missing owner attestation status = %d, want 401", rec.Code)
	}

	// First verified owner attestation pins owner1 and intersects roles (orders.read, orders.write; billing.refund dropped).
	att1, err := SignOwnerAttestation(owner1, agentKey.PublicHex(), "api.example.org", now.Unix())
	if err != nil {
		t.Fatal(err)
	}
	hdrs, _ = SignHeaders(context.Background(), agentKey, "GET", "https://api.example.org/orders", nil, SignerOptions{
		Clock:            func() time.Time { return now },
		OwnerAttestation: att1,
	})
	req = httptest.NewRequest("GET", "https://api.example.org/orders", nil)
	req.Header = hdrs
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("first owner pin status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if gotCaller.Kind != access.KindAgent || gotCaller.ActingFor == nil || gotCaller.ActingFor.Subject != "owner-1" {
		t.Fatalf("caller = %+v, want agent actingFor owner-1", gotCaller)
	}
	perms := flattenRolePerms(gotRoles)
	if !session.HasAnyPermission(perms, []string{"orders.write"}) || session.HasAnyPermission(perms, []string{"billing.refund"}) {
		t.Fatalf("expected intersected roles to include orders.write and exclude billing.refund, got %+v", gotRoles)
	}

	// Second owner attempting to re-attribute pinned agent key -> 403 owner_mismatch.
	att2, err := SignOwnerAttestation(owner2, agentKey.PublicHex(), "api.example.org", now.Unix())
	if err != nil {
		t.Fatal(err)
	}
	hdrs, _ = SignHeaders(context.Background(), agentKey, "GET", "https://api.example.org/orders", nil, SignerOptions{
		Clock:            func() time.Time { return now },
		OwnerAttestation: att2,
	})
	req = httptest.NewRequest("GET", "https://api.example.org/orders", nil)
	req.Header = hdrs
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusForbidden {
		t.Fatalf("owner mismatch status = %d, want 403 (body=%s)", rec.Code, rec.Body.String())
	}
	if !bytes.Contains(rec.Body.Bytes(), []byte(CodeOwnerMismatch)) {
		t.Fatalf("expected error code %q in body, got %s", CodeOwnerMismatch, rec.Body.String())
	}

	// Owner loses access (role removed) -> agent effective roles immediately narrow to empty.
	roles.mu.Lock()
	roles.roles["owner-1"] = nil
	roles.mu.Unlock()
	hdrs, _ = SignHeaders(context.Background(), agentKey, "GET", "https://api.example.org/orders", nil, SignerOptions{
		Clock: func() time.Time { return now },
	})
	req = httptest.NewRequest("GET", "https://api.example.org/orders", nil)
	req.Header = hdrs
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("post-pin request status = %d", rec.Code)
	}
	if len(gotRoles) != 0 {
		t.Fatalf("expected empty effective roles when owner loses permissions, got %+v", gotRoles)
	}
}

func TestFederatedVoucherVerificationJWKSAndActorKind(t *testing.T) {
	now := time.Unix(1700001000, 0)
	idpPub, idpPriv, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	clientKey, _ := GenerateKey(AlgEd25519)
	otherKey, _ := GenerateKey(AlgEd25519)

	var fetches atomic.Int32
	failFetch := atomic.Bool{}
	jwksJSON, _ := json.Marshal(map[string]any{
		"keys": []any{Ed25519PublicJWK("idp-k1", idpPub)},
	})

	voucherVerifier, err := NewVoucherVerifier(FederatedIssuerConfig{
		Enabled:              true,
		JWKSURL:              "https://idp.example.org/.well-known/jwks.json",
		Issuer:               "https://idp.example.org",
		Audience:             "https://api.example.org",
		MaxVoucherTTL:        time.Hour,
		JWKSMaxAge:           5 * time.Minute,
		StaleWhileRevalidate: 10 * time.Minute,
		RefreshMinInterval:   30 * time.Second,
	}, WithVoucherClock(func() time.Time { return now }), WithVoucherFetcher(func(_ context.Context, _ string) ([]byte, error) {
		fetches.Add(1)
		if failFetch.Load() {
			return nil, errors.New("idp down")
		}
		return jwksJSON, nil
	}))
	if err != nil {
		t.Fatal(err)
	}

	verifier, err := NewVerifier(Config{
		FederatedIssuer: FederatedIssuerConfig{Enabled: true},
		VoucherVerifier: voucherVerifier,
		Clock:           func() time.Time { return now },
	})
	if err != nil {
		t.Fatal(err)
	}

	var gotCaller access.Principal
	var gotAuth VerifiedAuth
	handler := verifier.Middleware()(session.RequireAuth(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotCaller = session.GetCaller(r.Context())
		gotAuth, _ = AuthFromContext(r.Context())
		w.WriteHeader(http.StatusOK)
	})))

	callWithVoucher := func(claims map[string]any, kid string) *httptest.ResponseRecorder {
		tok, err := SignEd25519Voucher(idpPriv, kid, claims)
		if err != nil {
			t.Fatal(err)
		}
		hdrs, _ := SignHeaders(context.Background(), clientKey, "GET", "https://api.example.org/v1/me", nil, SignerOptions{
			Clock: func() time.Time { return now },
			VoucherProvider: func(context.Context) (string, error) {
				return tok, nil
			},
		})
		req := httptest.NewRequest("GET", "https://api.example.org/v1/me", nil)
		req.Header = hdrs
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		return rec
	}

	// Valid person voucher -> KindUser.
	rec := callWithVoucher(map[string]any{
		"iss":        "https://idp.example.org",
		"aud":        "https://api.example.org",
		"sub":        "alice@corp.example",
		"pubkey":     clientKey.PublicHex(),
		"actor_kind": ActorKindPerson,
		"iat":        now.Unix() - 10,
		"exp":        now.Unix() + 600,
	}, "idp-k1")
	if rec.Code != http.StatusOK {
		t.Fatalf("valid person voucher status = %d, body = %s", rec.Code, rec.Body.String())
	}
	if gotCaller.Subject != "alice@corp.example" || gotCaller.Kind != access.KindUser || gotAuth.ActorKind != ActorKindPerson {
		t.Fatalf("unexpected caller=%+v auth=%+v", gotCaller, gotAuth)
	}

	// Valid workload voucher -> KindExtension (cannot satisfy Approvals callers: ["person"]).
	rec = callWithVoucher(map[string]any{
		"iss":        "https://idp.example.org",
		"aud":        "https://api.example.org",
		"sub":        "ci-runner-7",
		"pubkey":     clientKey.PublicHex(),
		"actor_kind": ActorKindWorkload,
		"iat":        now.Unix() - 10,
		"exp":        now.Unix() + 600,
	}, "idp-k1")
	if rec.Code != http.StatusOK {
		t.Fatalf("valid workload voucher status = %d", rec.Code)
	}
	if gotCaller.Kind == access.KindUser || gotAuth.ActorKind != ActorKindWorkload {
		t.Fatalf("workload voucher must not resolve to KindUser; got caller=%+v auth=%+v", gotCaller, gotAuth)
	}

	// Expired voucher -> 401.
	rec = callWithVoucher(map[string]any{
		"iss":        "https://idp.example.org",
		"aud":        "https://api.example.org",
		"sub":        "alice@corp.example",
		"pubkey":     clientKey.PublicHex(),
		"actor_kind": ActorKindPerson,
		"iat":        now.Unix() - 100,
		"exp":        now.Unix() - 1,
	}, "idp-k1")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("expired voucher status = %d, want 401", rec.Code)
	}

	// Mismatched voucher.pubkey -> 401.
	rec = callWithVoucher(map[string]any{
		"iss":        "https://idp.example.org",
		"aud":        "https://api.example.org",
		"sub":        "alice@corp.example",
		"pubkey":     otherKey.PublicHex(),
		"actor_kind": ActorKindPerson,
		"iat":        now.Unix() - 10,
		"exp":        now.Unix() + 600,
	}, "idp-k1")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("mismatched pubkey voucher status = %d, want 401", rec.Code)
	}

	// Unknown kid is rate-limited (no DoS refetch within RefreshMinInterval).
	beforeFetches := fetches.Load()
	rec = callWithVoucher(map[string]any{
		"iss":        "https://idp.example.org",
		"aud":        "https://api.example.org",
		"sub":        "alice@corp.example",
		"pubkey":     clientKey.PublicHex(),
		"actor_kind": ActorKindPerson,
		"iat":        now.Unix() - 10,
		"exp":        now.Unix() + 600,
	}, "unknown-kid")
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("unknown kid status = %d, want 401", rec.Code)
	}
	if fetches.Load() != beforeFetches {
		t.Fatalf("expected unknown kid within RefreshMinInterval not to refetch; fetches %d -> %d", beforeFetches, fetches.Load())
	}

	// Stale-while-revalidate: past JWKSMaxAge (6m) with failing JWKS serves stale key;
	// past JWKSMaxAge+StaleWhileRevalidate (20m) fails closed with 503.
	failFetch.Store(true)
	now = now.Add(6 * time.Minute)
	rec = callWithVoucher(map[string]any{
		"iss":        "https://idp.example.org",
		"aud":        "https://api.example.org",
		"sub":        "alice@corp.example",
		"pubkey":     clientKey.PublicHex(),
		"actor_kind": ActorKindPerson,
		"iat":        now.Unix() - 10,
		"exp":        now.Unix() + 600,
	}, "idp-k1")
	if rec.Code != http.StatusOK {
		t.Fatalf("stale-while-revalidate status = %d, want 200", rec.Code)
	}

	now = now.Add(15 * time.Minute)
	rec = callWithVoucher(map[string]any{
		"iss":        "https://idp.example.org",
		"aud":        "https://api.example.org",
		"sub":        "alice@corp.example",
		"pubkey":     clientKey.PublicHex(),
		"actor_kind": ActorKindPerson,
		"iat":        now.Unix() - 10,
		"exp":        now.Unix() + 600,
	}, "idp-k1")
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expired stale window status = %d, want 503", rec.Code)
	}
}
