package tenancy

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/parable-work/superschematic/runtime/http/go/conformance"
	"github.com/parable-work/superschematic/runtime/http/go/requestctx"
	"github.com/parable-work/superschematic/runtime/http/go/response"
	"go.uber.org/zap"
)

// Mode selects how Middleware resolves the active tenant for an HTTP request.
type Mode string

const (
	ModeHost        Mode = "host"
	ModePathPrefix  Mode = "path-prefix"
	ModeIssuerClaim Mode = "issuer-claim"
)

// HostLookup resolves a normalized request hostname to a tenant ID.
type HostLookup func(ctx context.Context, host string) (tenantID string, found bool, err error)

// KeyLookup resolves a tenant key (e.g. path segment or claim value) to a tenant ID.
type KeyLookup func(ctx context.Context, key string) (tenantID string, found bool, err error)

// ClaimExtractor reads the named tenant claim from the incoming HTTP request.
type ClaimExtractor func(r *http.Request, claim string) (tenantID string, ok bool, err error)

// MiddlewareConfig configures the tenant-resolution HTTP middleware.
type MiddlewareConfig struct {
	// Mode chooses how requests map to a tenant: ModeHost, ModePathPrefix, or
	// ModeIssuerClaim.
	Mode Mode

	// FailClosedOnUnknownHost controls whether ModeHost responds 404 when a
	// host is not registered. Nil defaults to true.
	FailClosedOnUnknownHost *bool

	// PathPrefixBase is the leading path prefix stripped before the tenant key
	// segment in ModePathPrefix. Defaults to "/t/". Set to "/" to read the
	// first path segment directly.
	PathPrefixBase string

	// IssuerClaim is the claim name passed to ExtractClaim in ModeIssuerClaim.
	// Defaults to "tenant_id".
	IssuerClaim string

	// LookupHost resolves normalized hosts in ModeHost. Positive answers
	// are shared for up to two seconds within this middleware. Wait for
	// them to expire after removing a host before assigning it again.
	LookupHost HostLookup

	// LookupKey resolves tenant keys in ModePathPrefix and optionally verifies
	// extracted claims in ModeIssuerClaim when non-nil.
	LookupKey KeyLookup

	// ExtractClaim reads the tenant claim in ModeIssuerClaim.
	ExtractClaim ClaimExtractor

	// SkipPaths lists exact URL paths that bypass tenant resolution (for
	// example, "/healthz" and "/readyz").
	SkipPaths []string
}

func (c MiddlewareConfig) failClosedOnUnknownHost() bool {
	if c.FailClosedOnUnknownHost == nil {
		return true
	}
	return *c.FailClosedOnUnknownHost
}

func (c MiddlewareConfig) pathPrefixBase() string {
	base := c.PathPrefixBase
	if base == "" {
		return "/t/"
	}
	if !strings.HasPrefix(base, "/") {
		base = "/" + base
	}
	if !strings.HasSuffix(base, "/") {
		base += "/"
	}
	return base
}

func (c MiddlewareConfig) issuerClaim() string {
	if c.IssuerClaim == "" {
		return "tenant_id"
	}
	return c.IssuerClaim
}

// ErrInvalidHost is returned by NormalizeHost when a Host header is empty or
// syntactically malformed.
var ErrInvalidHost = errors.New("tenancy: invalid host")

// NormalizeHost lowercases raw, strips any valid :port suffix, and rejects
// empty or malformed host values.
func NormalizeHost(raw string) (string, error) {
	if raw == "" {
		return "", ErrInvalidHost
	}
	for i := 0; i < len(raw); i++ {
		b := raw[i]
		if b <= 0x20 || b >= 0x7f {
			return "", ErrInvalidHost
		}
		switch b {
		case '/', '\\', '@', '?', '#', ',', ';', '"', '\'':
			return "", ErrInvalidHost
		}
	}

	var host string
	if strings.HasPrefix(raw, "[") {
		if strings.HasSuffix(raw, "]") {
			host = raw[1 : len(raw)-1]
		} else {
			h, port, err := net.SplitHostPort(raw)
			if err != nil || !validPort(port) {
				return "", ErrInvalidHost
			}
			host = h
		}
		if net.ParseIP(host) == nil {
			return "", ErrInvalidHost
		}
		return strings.ToLower(host), nil
	}

	if strings.Contains(raw, ":") {
		h, port, err := net.SplitHostPort(raw)
		if err != nil || !validPort(port) {
			return "", ErrInvalidHost
		}
		host = h
	} else {
		host = raw
	}

	host = strings.ToLower(host)
	if len(host) > 1 && strings.HasSuffix(host, ".") {
		host = strings.TrimSuffix(host, ".")
	}
	if host == "" || len(host) > 253 {
		return "", ErrInvalidHost
	}
	if strings.HasPrefix(host, ".") || strings.Contains(host, "..") {
		return "", ErrInvalidHost
	}
	for _, label := range strings.Split(host, ".") {
		if label == "" || len(label) > 63 {
			return "", ErrInvalidHost
		}
		if label[0] == '-' || label[len(label)-1] == '-' {
			return "", ErrInvalidHost
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
				return "", ErrInvalidHost
			}
		}
	}
	return host, nil
}

func validPort(port string) bool {
	if port == "" || len(port) > 5 {
		return false
	}
	for i := 0; i < len(port); i++ {
		if port[i] < '0' || port[i] > '9' {
			return false
		}
	}
	n, err := strconv.Atoi(port)
	return err == nil && n >= 1 && n <= 65535
}

func writeNotFound(w http.ResponseWriter) {
	response.Error(w, http.StatusNotFound, "Not found", "not_found")
}

func writeInternalError(w http.ResponseWriter, r *http.Request, msg string, err error) {
	logger := requestctx.LoggerFromContext(r.Context())
	if err != nil {
		logger.Error(msg, zap.Error(err))
	} else {
		logger.Error(msg)
	}
	response.Error(w, http.StatusInternalServerError, "An unexpected error occurred", "internal")
}

// Middleware resolves the active tenant for each incoming request according to
// cfg and attaches an opaque Context via WithContext before delegating to next.
func Middleware(cfg MiddlewareConfig) func(http.Handler) http.Handler {
	skip := make(map[string]bool, len(cfg.SkipPaths))
	for _, p := range cfg.SkipPaths {
		if p != "" {
			skip[p] = true
		}
	}
	if cfg.Mode == ModeHost && cfg.LookupHost != nil {
		cfg.LookupHost = cacheHosts(cfg.LookupHost, time.Now)
	}
	failClosedHost := cfg.failClosedOnUnknownHost()
	prefixBase := cfg.pathPrefixBase()
	claimName := cfg.issuerClaim()

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if skip[r.URL.Path] {
				next.ServeHTTP(w, r)
				return
			}

			seam := conformance.Arm(r.Context(), "tenant_resolve")
			defer seam.Close()
			recordTenant := func(hostLabel, claimed, resolved, verdict string) {
				if verdict == conformance.VerdictAllow && resolved != "" {
					conformance.SetResolvedTenant(r.Context(), resolved)
				}
				seam.Record(conformance.TenantResolveAction{
					Type:           "TenantResolve",
					BoundHostLabel: conformance.HashLabel(hostLabel),
					ClaimedTenant:  claimed,
					ResolvedTenant: resolved,
					Verdict:        verdict,
				})
			}

			var host string
			if r.Host != "" {
				normalized, err := NormalizeHost(r.Host)
				if err != nil {
					recordTenant(r.Host, "", "", conformance.VerdictDeny)
					response.Error(w, http.StatusBadRequest, "Invalid host", "bad_request")
					return
				}
				host = normalized
			}

			switch cfg.Mode {
			case ModeHost:
				if host == "" {
					recordTenant("", "", "", conformance.VerdictDeny)
					response.Error(w, http.StatusBadRequest, "Invalid host", "bad_request")
					return
				}
				if cfg.LookupHost == nil {
					recordTenant(host, "", "", conformance.VerdictDeny)
					writeInternalError(w, r, "tenancy middleware missing LookupHost", nil)
					return
				}
				tenantID, found, err := cfg.LookupHost(WithSystemBypass(r.Context()), host)
				if err != nil {
					recordTenant(host, "", "", conformance.VerdictDeny)
					writeInternalError(w, r, "tenancy host lookup failed", err)
					return
				}
				if !found {
					if failClosedHost {
						recordTenant(host, "", "", conformance.VerdictDeny)
						writeNotFound(w)
						return
					}
					recordTenant(host, "", "", conformance.VerdictDeny)
					next.ServeHTTP(w, r)
					return
				}
				if err := CheckTenantID(tenantID); err != nil {
					recordTenant(host, "", "", conformance.VerdictDeny)
					writeInternalError(w, r, "tenancy host lookup returned invalid tenant id", err)
					return
				}
				recordTenant(host, "", tenantID, conformance.VerdictAllow)
				tc := Context{
					tenantID:     tenantID,
					resolvedFrom: ResolvedHost,
					host:         host,
				}
				next.ServeHTTP(w, r.WithContext(WithContext(r.Context(), tc)))

			case ModePathPrefix:
				if cfg.LookupKey == nil {
					recordTenant(host, "", "", conformance.VerdictDeny)
					writeInternalError(w, r, "tenancy middleware missing LookupKey", nil)
					return
				}
				if !strings.HasPrefix(r.URL.Path, prefixBase) {
					recordTenant(host, "", "", conformance.VerdictDeny)
					writeNotFound(w)
					return
				}
				rest := strings.TrimPrefix(r.URL.Path, prefixBase)
				key, remainder, hasSlash := strings.Cut(rest, "/")
				if key == "" || key == "." || key == ".." || strings.ContainsAny(key, "\\\x00") {
					recordTenant(host, "", "", conformance.VerdictDeny)
					writeNotFound(w)
					return
				}
				tenantID, found, err := cfg.LookupKey(WithSystemBypass(r.Context()), key)
				if err != nil {
					recordTenant(host, "", "", conformance.VerdictDeny)
					writeInternalError(w, r, "tenancy key lookup failed", err)
					return
				}
				if !found {
					recordTenant(host, "", "", conformance.VerdictDeny)
					writeNotFound(w)
					return
				}
				if err := CheckTenantID(tenantID); err != nil {
					recordTenant(host, "", "", conformance.VerdictDeny)
					writeInternalError(w, r, "tenancy key lookup returned invalid tenant id", err)
					return
				}
				recordTenant(host, "", tenantID, conformance.VerdictAllow)
				tc := Context{
					tenantID:     tenantID,
					resolvedFrom: ResolvedPathPrefix,
					host:         host,
				}
				cloned := r.Clone(WithContext(r.Context(), tc))
				if hasSlash {
					cloned.URL.Path = "/" + remainder
				} else {
					cloned.URL.Path = "/"
				}
				cloned.URL.RawPath = ""
				next.ServeHTTP(w, cloned)

			case ModeIssuerClaim:
				if cfg.ExtractClaim == nil {
					recordTenant(host, "", "", conformance.VerdictDeny)
					writeInternalError(w, r, "tenancy middleware missing ExtractClaim", nil)
					return
				}
				tenantID, ok, err := cfg.ExtractClaim(r, claimName)
				if err != nil {
					recordTenant(host, "", "", conformance.VerdictDeny)
					response.Error(w, http.StatusForbidden, "Access denied", "forbidden")
					return
				}
				if !ok || tenantID == "" {
					recordTenant(host, "", "", conformance.VerdictDeny)
					response.Error(w, http.StatusUnauthorized, "Authentication required", "unauthorized")
					return
				}
				if err := CheckTenantID(tenantID); err != nil {
					recordTenant(host, "", "", conformance.VerdictDeny)
					response.Error(w, http.StatusForbidden, "Access denied", "forbidden")
					return
				}
				claimed := tenantID
				if cfg.LookupKey != nil {
					resolvedID, found, err := cfg.LookupKey(WithSystemBypass(r.Context()), tenantID)
					if err != nil {
						recordTenant(host, claimed, "", conformance.VerdictDeny)
						writeInternalError(w, r, "tenancy claim verification failed", err)
						return
					}
					if !found {
						recordTenant(host, claimed, "", conformance.VerdictDeny)
						response.Error(w, http.StatusForbidden, "Access denied", "forbidden")
						return
					}
					if err := CheckTenantID(resolvedID); err != nil {
						recordTenant(host, claimed, "", conformance.VerdictDeny)
						writeInternalError(w, r, "tenancy claim verification returned invalid tenant id", err)
						return
					}
					tenantID = resolvedID
				}
				recordTenant(host, claimed, tenantID, conformance.VerdictAllow)
				tc := Context{
					tenantID:     tenantID,
					resolvedFrom: ResolvedIssuerClaim,
					host:         host,
				}
				next.ServeHTTP(w, r.WithContext(WithContext(r.Context(), tc)))

			default:
				recordTenant(host, "", "", conformance.VerdictDeny)
				writeInternalError(w, r, "tenancy middleware invalid mode", nil)
			}
		})
	}
}
