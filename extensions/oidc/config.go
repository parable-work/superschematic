package oidc

import (
	"fmt"
	"net/url"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/registry"
)

const (
	// DefaultLeewaySeconds is the default allowed clock skew on exp/nbf/iat.
	DefaultLeewaySeconds = 60

	// DefaultSessionCookieName is the encrypted HTTP-only BFF session cookie name.
	DefaultSessionCookieName = "oidc_session"

	// DefaultAuthRoutePrefix is the default BFF mount prefix (/auth/login, etc.).
	DefaultAuthRoutePrefix = "/auth"

	// AlgorithmES256 and AlgorithmRS256 are the algorithms the runtimes
	// verify a token with.
	AlgorithmES256 = "ES256"
	AlgorithmRS256 = "RS256"

	// UsersNone is the default of users: a caller is the token's own
	// subject, and no row of the project's stands for them.
	UsersNone = "none"

	// UsersLogin signs a caller in as a row of the User table of the API's
	// authDb (#1323): their first sign-in creates it and later ones keep
	// its login and name as the token has them, and the caller's subject is
	// the row's id.
	UsersLogin = "login"

	// UsersDirectory signs a caller in as UsersLogin does, and only the
	// issuer's directory creates the row (#1323): the SCIM routes and the
	// syncDirectory job write the users, and a sign-in that finds none is
	// refused.
	UsersDirectory = "directory"
)

// DefaultScopes are the default OIDC scopes requested during login.
var DefaultScopes = []string{"openid", "profile", "email"}

// DefaultAlgorithms are the algorithms accepted on access and ID tokens
// unless algorithms names others.
var DefaultAlgorithms = []string{AlgorithmES256}

// Config is the strictly decoded [extension.oidc] table from
// superschematic.toml.
type Config struct {
	IssuerURL string
	JWKSURL   string
	ClientID  string
	// Algorithms are the algorithms accepted on access and ID tokens; empty
	// is DefaultAlgorithms.
	Algorithms []string
	// Discovery reads the issuer's endpoints from its
	// /.well-known/openid-configuration in place of the fixed paths under
	// IssuerURL.
	Discovery                 bool
	Scopes                    []string
	LeewaySeconds             int
	AllowedWorkspaces         []string
	IncludeRolesInPermissions bool
	RolePermissionPrefix      string
	SessionCookieName         string
	AuthRoutePrefix           string
	// Users is UsersNone, UsersLogin or UsersDirectory; empty is UsersNone.
	Users string
	// LinkByEmail lets a first sign-in take over the user who already has
	// the token's email address as their login, when the token says the
	// issuer verified it. With UsersDirectory it is the sync that links the
	// user, by the directory's userName, and no sign-in does. Only with
	// UsersLogin or UsersDirectory.
	LinkByEmail bool
}

// DefaultConfig returns the default oidc configuration.
func DefaultConfig() Config {
	return Config{
		Algorithms:                slices.Clone(DefaultAlgorithms),
		Scopes:                    slices.Clone(DefaultScopes),
		LeewaySeconds:             DefaultLeewaySeconds,
		IncludeRolesInPermissions: true,
		SessionCookieName:         DefaultSessionCookieName,
		AuthRoutePrefix:           DefaultAuthRoutePrefix,
		Users:                     UsersNone,
	}
}

// DecodeConfig strictly decodes [extension.oidc] from superschematic.toml,
// rejecting unknown keys and invalid values early.
func DecodeConfig(table map[string]any) (Config, error) {
	cfg := DefaultConfig()
	d := registry.ExtensionTable{Name: Name}
	d.TrimmedString("issuer_url", &cfg.IssuerURL, httpURL("issuer_url"))
	d.TrimmedString("jwks_url", &cfg.JWKSURL, httpURL("jwks_url"))
	d.TrimmedString("client_id", &cfg.ClientID)
	d.Strings("algorithms", &cfg.Algorithms, checkAlgorithms)
	d.Bool("discovery", &cfg.Discovery)
	d.Strings("scopes", &cfg.Scopes, func(scopes []string) error {
		if len(scopes) == 0 {
			return fmt.Errorf("[extension.%s] scopes must not be empty", Name)
		}
		seen := map[string]bool{}
		for _, sc := range scopes {
			if strings.TrimSpace(sc) == "" {
				return fmt.Errorf("[extension.%s] scopes must not contain empty values", Name)
			}
			if seen[sc] {
				return fmt.Errorf("[extension.%s] duplicate scope %q", Name, sc)
			}
			seen[sc] = true
		}
		return nil
	})
	d.NonNegativeInt("leeway_seconds", &cfg.LeewaySeconds)
	d.Strings("allowed_workspaces", &cfg.AllowedWorkspaces)
	d.Bool("include_roles_in_permissions", &cfg.IncludeRolesInPermissions)
	d.String("role_permission_prefix", &cfg.RolePermissionPrefix)
	d.TrimmedString("session_cookie_name", &cfg.SessionCookieName, func(s string) error {
		if s == "" {
			return fmt.Errorf("[extension.%s] session_cookie_name must not be empty", Name)
		}
		return nil
	})
	d.TrimmedString("auth_route_prefix", &cfg.AuthRoutePrefix, func(s string) error {
		if !strings.HasPrefix(s, "/") {
			return fmt.Errorf("[extension.%s] auth_route_prefix must start with '/'", Name)
		}
		return nil
	})
	d.String("users", &cfg.Users, func(s string) error {
		switch s {
		case UsersNone, UsersLogin, UsersDirectory:
			return nil
		default:
			return fmt.Errorf("[extension.%s] users must be %q, %q or %q, got %q", Name, UsersNone, UsersLogin, UsersDirectory, s)
		}
	})
	d.Bool("link_by_email", &cfg.LinkByEmail)
	if err := d.Decode(table); err != nil {
		return Config{}, err
	}
	cfg.IssuerURL = strings.TrimRight(cfg.IssuerURL, "/")
	cfg.AuthRoutePrefix = strings.TrimRight(cfg.AuthRoutePrefix, "/")
	if cfg.AuthRoutePrefix == "" {
		cfg.AuthRoutePrefix = "/"
	}
	if cfg.LinkByEmail && cfg.Users != UsersLogin && cfg.Users != UsersDirectory {
		return Config{}, fmt.Errorf("[extension.%s] link_by_email links a first sign-in to a user of the project's User table, which needs users = %q or %q", Name, UsersLogin, UsersDirectory)
	}
	if cfg.Discovery && cfg.IssuerURL != "" && !secureURL(cfg.IssuerURL) {
		return Config{}, fmt.Errorf("[extension.%s] discovery needs an https issuer_url, or http on localhost, 127.0.0.1 or [::1]", Name)
	}
	return cfg, nil
}

// checkAlgorithms requires at least one algorithm the runtimes verify, each once.
func checkAlgorithms(algorithms []string) error {
	if len(algorithms) == 0 {
		return fmt.Errorf("[extension.%s] algorithms must not be empty", Name)
	}
	for i, algorithm := range algorithms {
		if algorithm != AlgorithmES256 && algorithm != AlgorithmRS256 {
			return fmt.Errorf("[extension.%s] algorithms must name %q or %q, got %q", Name, AlgorithmES256, AlgorithmRS256, algorithm)
		}
		if slices.Contains(algorithms[:i], algorithm) {
			return fmt.Errorf("[extension.%s] duplicate algorithm %q", Name, algorithm)
		}
	}
	return nil
}

// secureURL reports whether the URL is https, or http on a loopback host, as
// the runtimes require of an issuer whose discovery document they read.
func secureURL(s string) bool {
	u, err := url.Parse(s)
	if err != nil {
		return false
	}
	return u.Scheme == "https" || u.Scheme == "http" && slices.Contains([]string{"localhost", "127.0.0.1", "::1"}, u.Hostname())
}

func httpURL(key string) func(string) error {
	return func(s string) error {
		if !strings.HasPrefix(s, "https://") && !strings.HasPrefix(s, "http://") {
			return fmt.Errorf("[extension.%s] %s must be an http(s) URL", Name, key)
		}
		return nil
	}
}
