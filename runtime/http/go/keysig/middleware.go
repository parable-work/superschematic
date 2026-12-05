package keysig

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/parable-work/superschematic/runtime/http/go/memorystore"
	"github.com/parable-work/superschematic/runtime/http/go/response"
	"github.com/parable-work/superschematic/runtime/http/go/session"
	"github.com/parable-work/superschematic/runtime/schema/go/access"
)

const (
	// DefaultMaxClockSkew is the default allowed timestamp drift (60s).
	DefaultMaxClockSkew = 60 * time.Second
	// DefaultMaxBodyBytes is the default cap when reading a body to compute its SHA-256.
	DefaultMaxBodyBytes int64 = 10 << 20
	// CodeOwnerMismatch is the RFC 9457 error code returned (HTTP 403) when a
	// second owner attestation tries to rebind an already-pinned agent key.
	CodeOwnerMismatch = "owner_mismatch"
)

var (
	// ErrBindingNotFound is returned by BindingStore.FindByPubkey when no row matches.
	ErrBindingNotFound = errors.New("keysig: public key binding not found")
	// ErrOwnerMismatch is returned by BindingStore.PinOwner when a key is already
	// pinned to a different owner public key.
	ErrOwnerMismatch = errors.New("keysig: agent key already pinned to a different owner")
)

// Binding is a PublicKeyBinding record associating a public key with a
// principal and (for agent keys) an immutable first-seen owner public key (#929).
type Binding struct {
	ID                     string
	Pubkey                 string
	Algorithm              string
	PrincipalID            string
	PrincipalKind          string
	PinnedOwnerPubkey      string
	PinnedOwnerPrincipalID string
	RevokedAt              *time.Time
	Disabled               bool
}

// BindingStore loads PublicKeyBinding rows and immutably pins an agent key's
// first verified owner.
type BindingStore interface {
	FindByPubkey(ctx context.Context, pubkey string) (*Binding, error)
	PinOwner(ctx context.Context, pubkey, ownerPubkey string) error
}

// MemoryBindingStore is an in-memory BindingStore for tests and simple deployments.
type MemoryBindingStore struct {
	mu       sync.RWMutex
	bindings map[string]*Binding
}

// NewMemoryBindingStore returns a MemoryBindingStore seeded with bindings.
func NewMemoryBindingStore(bindings ...Binding) *MemoryBindingStore {
	s := &MemoryBindingStore{bindings: map[string]*Binding{}}
	for _, b := range bindings {
		s.Put(b)
	}
	return s
}

// Put inserts or replaces a binding by its lowercased public key hex.
func (s *MemoryBindingStore) Put(b Binding) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := b
	cp.Pubkey = strings.ToLower(b.Pubkey)
	cp.PinnedOwnerPubkey = strings.ToLower(b.PinnedOwnerPubkey)
	s.bindings[cp.Pubkey] = &cp
}

// FindByPubkey implements BindingStore.
func (s *MemoryBindingStore) FindByPubkey(_ context.Context, pubkey string) (*Binding, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	b, ok := s.bindings[strings.ToLower(pubkey)]
	if !ok {
		return nil, ErrBindingNotFound
	}
	cp := *b
	return &cp, nil
}

// PinOwner implements BindingStore: sets PinnedOwnerPubkey once and refuses
// any subsequent attempt to pin a different owner.
func (s *MemoryBindingStore) PinOwner(_ context.Context, pubkey, ownerPubkey string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	k := strings.ToLower(pubkey)
	owner := strings.ToLower(ownerPubkey)
	b, ok := s.bindings[k]
	if !ok {
		return ErrBindingNotFound
	}
	if b.PinnedOwnerPubkey != "" && b.PinnedOwnerPubkey != owner {
		return ErrOwnerMismatch
	}
	b.PinnedOwnerPubkey = owner
	return nil
}

// VerifiedAuth holds the KeySig verification metadata placed on request context.
type VerifiedAuth struct {
	Pubkey            string
	Algorithm         string
	ActorKind         string
	PinnedOwnerPubkey string
	Voucher           *VoucherClaims
}

type verifiedAuthKey struct{}

// ContextWithAuth attaches auth to ctx.
func ContextWithAuth(ctx context.Context, auth VerifiedAuth) context.Context {
	return context.WithValue(ctx, verifiedAuthKey{}, auth)
}

// AuthFromContext returns the verified KeySig metadata from ctx, if present.
func AuthFromContext(ctx context.Context) (VerifiedAuth, bool) {
	a, ok := ctx.Value(verifiedAuthKey{}).(VerifiedAuth)
	return a, ok
}

// Config configures the KeySig verification middleware.
type Config struct {
	// Algorithms lists allowed signing algorithms; defaults to Ed25519 + BIP-340 Schnorr.
	Algorithms []string
	// MaxClockSkew is the maximum allowed |now - ts| drift; defaults to 60s.
	MaxClockSkew time.Duration
	// NonceTTL is the TTL for claimed nonces; defaults to max(2*MaxClockSkew, 120s).
	NonceTTL time.Duration
	// NonceStore is an optional MemoryStore for single-use nonce replay defense.
	NonceStore memorystore.Store
	// ReplayFailClosed rejects requests with 503 when NonceStore is unavailable.
	ReplayFailClosed bool
	// RequireOwnerAttestationForAgents requires an owner attestation to pin
	// an agent key's owner before accepting agent requests.
	RequireOwnerAttestationForAgents bool
	// MaxBodyBytes bounds body reads before SHA-256 hashing (respecting @bodyLimit).
	MaxBodyBytes int64
	// Bindings resolves public keys to principals and pins agent owners.
	Bindings BindingStore
	// Principals optionally resolves display names.
	Principals session.PrincipalStore
	// Roles optionally loads roles for the authenticated principal (and for
	// an agent's pinned owner so agent permissions narrow to the intersection).
	Roles session.RoleStore
	// FederatedIssuer configures stateless X-Identity-Voucher verification.
	FederatedIssuer FederatedIssuerConfig
	// VoucherVerifier overrides the auto-constructed VoucherVerifier.
	VoucherVerifier *VoucherVerifier
	// Clock replaces time.Now.
	Clock func() time.Time
}

// Verifier verifies incoming KeySig requests.
type Verifier struct {
	cfg     Config
	voucher *VoucherVerifier
}

// NewVerifier validates cfg and constructs a Verifier.
func NewVerifier(cfg Config) (*Verifier, error) {
	if len(cfg.Algorithms) == 0 {
		cfg.Algorithms = []string{AlgEd25519, AlgSchnorr}
	}
	for _, alg := range cfg.Algorithms {
		if !KnownAlg(alg) {
			return nil, errors.New("keysig: unsupported algorithm in config: " + alg)
		}
	}
	if cfg.MaxClockSkew <= 0 {
		cfg.MaxClockSkew = DefaultMaxClockSkew
	}
	if cfg.NonceTTL <= 0 {
		cfg.NonceTTL = max(2*cfg.MaxClockSkew, 120*time.Second)
	}
	if cfg.MaxBodyBytes <= 0 {
		cfg.MaxBodyBytes = DefaultMaxBodyBytes
	}
	if cfg.Clock == nil {
		cfg.Clock = time.Now
	}
	voucher := cfg.VoucherVerifier
	if voucher == nil && cfg.FederatedIssuer.Enabled {
		fiCfg := cfg.FederatedIssuer
		if fiCfg.MaxClockSkew == 0 {
			fiCfg.MaxClockSkew = cfg.MaxClockSkew
		}
		var err error
		voucher, err = NewVoucherVerifier(fiCfg, WithVoucherClock(cfg.Clock))
		if err != nil {
			return nil, err
		}
	}
	return &Verifier{cfg: cfg, voucher: voucher}, nil
}

// Middleware returns an http.Handler middleware that authenticates KeySig
// requests. Requests without an Authorization: KeySig header pass through
// unauthenticated so public routes stay reachable; any request that presents
// a KeySig header must verify completely or is rejected immediately.
func (v *Verifier) Middleware() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !HasKeySigHeader(r.Header) {
				next.ServeHTTP(w, r)
				return
			}
			req, status, code, msg := v.authenticate(r)
			if status != 0 {
				response.RequestError(w, r, status, msg, code)
				return
			}
			next.ServeHTTP(w, req)
		})
	}
}

// RequireMiddleware returns an http.Handler middleware for protected route
// groups: every request must present a valid Authorization: KeySig header or
// is rejected with 401 Unauthorized.
func (v *Verifier) RequireMiddleware() func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !HasKeySigHeader(r.Header) {
				response.RequestError(w, r, http.StatusUnauthorized, "Missing KeySig Authorization header", "unauthorized")
				return
			}
			req, status, code, msg := v.authenticate(r)
			if status != 0 {
				response.RequestError(w, r, status, msg, code)
				return
			}
			next.ServeHTTP(w, req)
		})
	}
}

func (v *Verifier) authenticate(r *http.Request) (*http.Request, int, string, string) {
	hdr, err := ParseHeader(r.Header.Get(HeaderAuthorization))
	if err != nil {
		return nil, http.StatusUnauthorized, "unauthorized", "Malformed KeySig Authorization header"
	}
	if !slices.Contains(v.cfg.Algorithms, hdr.Alg) {
		return nil, http.StatusUnauthorized, "unauthorized", "Disallowed KeySig algorithm"
	}

	now := v.cfg.Clock()
	skewSec := int64(v.cfg.MaxClockSkew / time.Second)
	diff := now.Unix() - hdr.TS
	if diff < 0 {
		diff = -diff
	}
	if diff > skewSec {
		return nil, http.StatusUnauthorized, "unauthorized", "KeySig timestamp outside allowed clock skew"
	}

	host, err := ResolveHost(r)
	if err != nil {
		return nil, http.StatusUnauthorized, "unauthorized", "Invalid or conflicting Host header"
	}

	// Read and hash the raw request body respecting MaxBodyBytes, then restore
	// r.Body so downstream handlers read the exact same bytes.
	var bodyBytes []byte
	if r.Body != nil {
		limited := io.LimitReader(r.Body, v.cfg.MaxBodyBytes+1)
		bodyBytes, err = io.ReadAll(limited)
		_ = r.Body.Close()
		if err != nil {
			return nil, http.StatusUnauthorized, "unauthorized", "Failed to read request body"
		}
		if int64(len(bodyBytes)) > v.cfg.MaxBodyBytes {
			return nil, http.StatusRequestEntityTooLarge, "payload_too_large", "Request body exceeds maximum allowed size"
		}
		r.Body = io.NopCloser(bytes.NewReader(bodyBytes))
	}
	if BodySHA256(bodyBytes) != hdr.BodySHA256 {
		return nil, http.StatusUnauthorized, "unauthorized", "Request body digest mismatch"
	}

	canonical := Canonical(r.Method, host, RequestPathAndQuery(r), hdr.BodySHA256, hdr.TS, hdr.Nonce)
	if !VerifySignature(hdr.Alg, hdr.Pub, hdr.Sig, canonical) {
		return nil, http.StatusUnauthorized, "unauthorized", "Invalid KeySig signature"
	}

	if v.cfg.NonceStore != nil {
		ref := memorystore.Ref{
			Declaration: "keysig-nonce",
			Name:        "keysig-nonce:" + hdr.PubHex + ":" + hdr.Nonce,
		}
		claimed, claimErr := v.cfg.NonceStore.Claim(r.Context(), ref, v.cfg.NonceTTL)
		if claimErr != nil {
			if v.cfg.ReplayFailClosed || !errors.Is(claimErr, memorystore.ErrUnavailable) {
				return nil, http.StatusServiceUnavailable, "service_unavailable", "Nonce replay store unavailable"
			}
		} else if !claimed {
			return nil, http.StatusUnauthorized, "unauthorized", "Replayed KeySig nonce"
		}
	}

	// Verify optional or required federated voucher.
	var voucherClaims *VoucherClaims
	rawVoucher := strings.TrimSpace(r.Header.Get(HeaderVoucher))
	if v.cfg.FederatedIssuer.Enabled {
		if rawVoucher == "" {
			return nil, http.StatusUnauthorized, "unauthorized", "Missing X-Identity-Voucher header"
		}
		vc, verr := v.voucher.Verify(r.Context(), rawVoucher, hdr.PubHex)
		if verr != nil {
			var ve *VoucherError
			if errors.As(verr, &ve) && ve.Unavailable {
				return nil, http.StatusServiceUnavailable, "service_unavailable", "Federated voucher JWKS unavailable"
			}
			return nil, http.StatusUnauthorized, "unauthorized", "Invalid X-Identity-Voucher"
		}
		voucherClaims = vc
	}

	// Look up PublicKeyBinding.
	var binding *Binding
	if v.cfg.Bindings != nil {
		b, berr := v.cfg.Bindings.FindByPubkey(r.Context(), hdr.PubHex)
		if berr != nil {
			if !errors.Is(berr, ErrBindingNotFound) {
				return nil, http.StatusInternalServerError, "internal_error", "Failed to load public key binding"
			}
			if voucherClaims == nil {
				return nil, http.StatusUnauthorized, "unauthorized", "Unknown public key"
			}
		} else {
			if b.Disabled || (b.RevokedAt != nil && !b.RevokedAt.After(now)) {
				return nil, http.StatusUnauthorized, "unauthorized", "Public key has been revoked"
			}
			if b.Algorithm != "" && b.Algorithm != hdr.Alg {
				return nil, http.StatusUnauthorized, "unauthorized", "Public key algorithm mismatch"
			}
			binding = b
		}
	} else if voucherClaims == nil {
		return nil, http.StatusUnauthorized, "unauthorized", "No public key binding store configured"
	}

	principalID := ""
	principalKind := access.KindUser
	actorKind := ActorKindPerson
	if binding != nil {
		principalID = binding.PrincipalID
		principalKind = mapPrincipalKind(binding.PrincipalKind)
		if principalKind == access.KindAgent {
			actorKind = ActorKindAgent
		} else if principalKind == access.KindExtension {
			actorKind = ActorKindWorkload
		}
	}
	if voucherClaims != nil {
		if principalID == "" {
			principalID = voucherClaims.Sub
		}
		actorKind = voucherClaims.ActorKind
		switch voucherClaims.ActorKind {
		case ActorKindPerson:
			if binding == nil {
				principalKind = access.KindUser
			}
		case ActorKindAgent:
			principalKind = access.KindAgent
		case ActorKindWorkload:
			// A workload voucher never counts as a person (D200).
			principalKind = access.KindExtension
		}
	}

	// Agent owner attestation & immutable first-owner pinning (#929).
	var pinnedOwnerPub string
	var ownerPrincipalID string
	var ownerDisabled bool
	if binding != nil {
		pinnedOwnerPub = strings.ToLower(binding.PinnedOwnerPubkey)
		ownerPrincipalID = binding.PinnedOwnerPrincipalID
	}

	rawAttestation := strings.TrimSpace(r.Header.Get(HeaderOwnerAttestation))
	if principalKind == access.KindAgent {
		if rawAttestation != "" {
			att, aerr := ParseOwnerAttestation(rawAttestation)
			if aerr != nil {
				return nil, http.StatusUnauthorized, "unauthorized", "Malformed X-Agent-Owner-Attestation header"
			}
			if !slices.Contains(v.cfg.Algorithms, att.Alg) {
				return nil, http.StatusUnauthorized, "unauthorized", "Disallowed owner attestation algorithm"
			}
			if att.ScopeHost != host {
				return nil, http.StatusUnauthorized, "unauthorized", "Owner attestation scope_host mismatch"
			}
			ownerCanon := OwnerCanonical(hdr.PubHex, att.ScopeHost, att.IssuedAt)
			if !VerifySignature(att.Alg, att.OwnerPub, att.Sig, ownerCanon) {
				return nil, http.StatusUnauthorized, "unauthorized", "Invalid owner attestation signature"
			}
			if pinnedOwnerPub != "" && pinnedOwnerPub != att.OwnerPubHex {
				return nil, http.StatusForbidden, CodeOwnerMismatch, "Agent key is already pinned to a different owner"
			}
			if pinnedOwnerPub == "" {
				if v.cfg.Bindings != nil {
					if pinErr := v.cfg.Bindings.PinOwner(r.Context(), hdr.PubHex, att.OwnerPubHex); pinErr != nil {
						if errors.Is(pinErr, ErrOwnerMismatch) {
							return nil, http.StatusForbidden, CodeOwnerMismatch, "Agent key is already pinned to a different owner"
						}
						return nil, http.StatusInternalServerError, "internal_error", "Failed to pin agent owner"
					}
				}
				pinnedOwnerPub = att.OwnerPubHex
			}
		} else if pinnedOwnerPub == "" && v.cfg.RequireOwnerAttestationForAgents {
			return nil, http.StatusUnauthorized, "unauthorized", "Agent key requires owner attestation"
		}

		// Resolve owner principal & standing if we have a pinned owner pubkey.
		if pinnedOwnerPub != "" && v.cfg.Bindings != nil {
			ownerBinding, oerr := v.cfg.Bindings.FindByPubkey(r.Context(), pinnedOwnerPub)
			if oerr == nil {
				if ownerPrincipalID == "" {
					ownerPrincipalID = ownerBinding.PrincipalID
				}
				if ownerBinding.Disabled || (ownerBinding.RevokedAt != nil && !ownerBinding.RevokedAt.After(now)) {
					ownerDisabled = true
				}
			}
		}
	}

	caller := access.Principal{
		Subject: principalID,
		Kind:    principalKind,
		Credential: &access.Credential{
			Kind: "keysig",
			ID:   hdr.PubHex,
		},
	}
	if principalKind == access.KindAgent && ownerPrincipalID != "" {
		caller.ActingFor = &access.ActingFor{
			Kind:    access.KindUser,
			Subject: ownerPrincipalID,
		}
	}

	ctx := session.ContextWithCaller(r.Context(), caller)
	ctx = ContextWithAuth(ctx, VerifiedAuth{
		Pubkey:            hdr.PubHex,
		Algorithm:         hdr.Alg,
		ActorKind:         actorKind,
		PinnedOwnerPubkey: pinnedOwnerPub,
		Voucher:           voucherClaims,
	})

	if v.cfg.Principals != nil && principalID != "" {
		if p, perr := v.cfg.Principals.GetByID(ctx, principalID); perr == nil && p.Name != "" {
			ctx = session.ContextWithPrincipalName(ctx, p.Name)
		}
	}

	if v.cfg.Roles != nil && principalID != "" {
		roles, rerr := v.cfg.Roles.ListRolesForPrincipal(ctx, principalID)
		if rerr != nil {
			return nil, http.StatusInternalServerError, "internal_error", "Failed to load principal roles"
		}
		if principalKind == access.KindAgent && (ownerPrincipalID != "" || ownerDisabled) {
			if ownerDisabled {
				roles = nil
			} else {
				ownerRoles, oerr := v.cfg.Roles.ListRolesForPrincipal(ctx, ownerPrincipalID)
				if oerr != nil {
					return nil, http.StatusInternalServerError, "internal_error", "Failed to load owner roles"
				}
				roles = intersectRoles(roles, ownerRoles)
			}
		}
		ctx = session.ContextWithRoles(ctx, roles)
	}

	return r.WithContext(ctx), 0, "", ""
}

func mapPrincipalKind(kind string) access.Kind {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "", "user", "person":
		return access.KindUser
	case "agent":
		return access.KindAgent
	case "party":
		return access.KindParty
	case "workload", "extension":
		return access.KindExtension
	default:
		return access.KindExtension
	}
}

// intersectRoles narrows agent roles to the intersection with the owner's
// current permissions (D158): if the owner loses a role, the agent immediately
// loses that permission too.
func intersectRoles(agentRoles, ownerRoles []session.Role) []session.Role {
	ownerPerms := flattenRolePerms(ownerRoles)
	if len(ownerPerms) == 0 {
		return nil
	}
	agentPerms := flattenRolePerms(agentRoles)
	if len(agentPerms) == 0 {
		return nil
	}
	var effective []string
	seen := map[string]bool{}
	add := func(p string) {
		if !seen[p] {
			seen[p] = true
			effective = append(effective, p)
		}
	}
	for _, ap := range agentPerms {
		for _, op := range ownerPerms {
			if session.Covers(op, ap) {
				add(ap)
			} else if session.Covers(ap, op) {
				add(op)
			}
		}
	}
	if len(effective) == 0 {
		return nil
	}
	return []session.Role{{Name: "effective", Permissions: effective}}
}

func flattenRolePerms(roles []session.Role) []string {
	var out []string
	for _, r := range roles {
		out = append(out, r.Permissions...)
	}
	return out
}
