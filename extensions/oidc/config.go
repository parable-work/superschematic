package oidc

import (
	"fmt"
	"slices"
	"strings"
)

const (
	// DefaultLeewaySeconds is the default allowed clock skew on exp/nbf/iat.
	DefaultLeewaySeconds = 60

	// DefaultSessionCookieName is the encrypted HTTP-only BFF session cookie name.
	DefaultSessionCookieName = "oidc_session"

	// DefaultAuthRoutePrefix is the default BFF mount prefix (/auth/login, etc.).
	DefaultAuthRoutePrefix = "/auth"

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

// Config is the strictly decoded [extension.oidc] table from
// superschematic.toml.
type Config struct {
	IssuerURL                 string
	JWKSURL                   string
	ClientID                  string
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
	if len(table) == 0 {
		return cfg, nil
	}
	for key, val := range table {
		switch key {
		case "issuer_url":
			s, err := decodeHTTPURL(val, "issuer_url")
			if err != nil {
				return Config{}, err
			}
			cfg.IssuerURL = strings.TrimRight(s, "/")
		case "jwks_url":
			s, err := decodeHTTPURL(val, "jwks_url")
			if err != nil {
				return Config{}, err
			}
			cfg.JWKSURL = s
		case "client_id":
			s, ok := val.(string)
			if !ok {
				return Config{}, fmt.Errorf("[extension.%s] client_id must be a string, got %T", Name, val)
			}
			cfg.ClientID = strings.TrimSpace(s)
		case "scopes":
			scopes, err := decodeStringSlice(val, "scopes")
			if err != nil {
				return Config{}, err
			}
			if len(scopes) == 0 {
				return Config{}, fmt.Errorf("[extension.%s] scopes must not be empty", Name)
			}
			seen := map[string]bool{}
			for _, sc := range scopes {
				if strings.TrimSpace(sc) == "" {
					return Config{}, fmt.Errorf("[extension.%s] scopes must not contain empty values", Name)
				}
				if seen[sc] {
					return Config{}, fmt.Errorf("[extension.%s] duplicate scope %q", Name, sc)
				}
				seen[sc] = true
			}
			cfg.Scopes = scopes
		case "leeway_seconds":
			n, err := decodeNonNegativeInt(val, "leeway_seconds")
			if err != nil {
				return Config{}, err
			}
			cfg.LeewaySeconds = n
		case "allowed_workspaces":
			ws, err := decodeStringSlice(val, "allowed_workspaces")
			if err != nil {
				return Config{}, err
			}
			cfg.AllowedWorkspaces = ws
		case "include_roles_in_permissions":
			b, ok := val.(bool)
			if !ok {
				return Config{}, fmt.Errorf("[extension.%s] include_roles_in_permissions must be a boolean, got %T", Name, val)
			}
			cfg.IncludeRolesInPermissions = b
		case "role_permission_prefix":
			s, ok := val.(string)
			if !ok {
				return Config{}, fmt.Errorf("[extension.%s] role_permission_prefix must be a string, got %T", Name, val)
			}
			cfg.RolePermissionPrefix = s
		case "session_cookie_name":
			s, ok := val.(string)
			if !ok {
				return Config{}, fmt.Errorf("[extension.%s] session_cookie_name must be a string, got %T", Name, val)
			}
			s = strings.TrimSpace(s)
			if s == "" {
				return Config{}, fmt.Errorf("[extension.%s] session_cookie_name must not be empty", Name)
			}
			cfg.SessionCookieName = s
		case "auth_route_prefix":
			s, ok := val.(string)
			if !ok {
				return Config{}, fmt.Errorf("[extension.%s] auth_route_prefix must be a string, got %T", Name, val)
			}
			s = strings.TrimSpace(s)
			if s == "" || !strings.HasPrefix(s, "/") {
				return Config{}, fmt.Errorf("[extension.%s] auth_route_prefix must start with '/'", Name)
			}
			cfg.AuthRoutePrefix = strings.TrimRight(s, "/")
			if cfg.AuthRoutePrefix == "" {
				cfg.AuthRoutePrefix = "/"
			}
		case "users":
			s, ok := val.(string)
			if !ok {
				return Config{}, fmt.Errorf("[extension.%s] users must be a string, got %T", Name, val)
			}
			switch s {
			case UsersNone, UsersLogin, UsersDirectory:
				cfg.Users = s
			default:
				return Config{}, fmt.Errorf("[extension.%s] users must be %q, %q or %q, got %q", Name, UsersNone, UsersLogin, UsersDirectory, s)
			}
		case "link_by_email":
			b, ok := val.(bool)
			if !ok {
				return Config{}, fmt.Errorf("[extension.%s] link_by_email must be a boolean, got %T", Name, val)
			}
			cfg.LinkByEmail = b
		default:
			return Config{}, fmt.Errorf(
				"[extension.%s] unknown key %q (known: issuer_url, jwks_url, client_id, scopes, leeway_seconds, allowed_workspaces, include_roles_in_permissions, role_permission_prefix, session_cookie_name, auth_route_prefix, users, link_by_email)",
				Name,
				key,
			)
		}
	}
	if cfg.LinkByEmail && cfg.Users != UsersLogin && cfg.Users != UsersDirectory {
		return Config{}, fmt.Errorf("[extension.%s] link_by_email links a first sign-in to a user of the project's User table, which needs users = %q or %q", Name, UsersLogin, UsersDirectory)
	}
	return cfg, nil
}

func decodeHTTPURL(val any, key string) (string, error) {
	s, ok := val.(string)
	if !ok {
		return "", fmt.Errorf("[extension.%s] %s must be a string, got %T", Name, key, val)
	}
	s = strings.TrimSpace(s)
	if !strings.HasPrefix(s, "https://") && !strings.HasPrefix(s, "http://") {
		return "", fmt.Errorf("[extension.%s] %s must be an http(s) URL", Name, key)
	}
	return s, nil
}

func decodeStringSlice(val any, key string) ([]string, error) {
	switch list := val.(type) {
	case []string:
		return slices.Clone(list), nil
	case []any:
		out := make([]string, 0, len(list))
		for i, item := range list {
			s, ok := item.(string)
			if !ok {
				return nil, fmt.Errorf("[extension.%s] %s[%d] must be a string, got %T", Name, key, i, item)
			}
			out = append(out, s)
		}
		return out, nil
	default:
		return nil, fmt.Errorf("[extension.%s] %s must be an array of strings, got %T", Name, key, val)
	}
}

func decodeNonNegativeInt(val any, key string) (int, error) {
	var n int64
	switch v := val.(type) {
	case int:
		n = int64(v)
	case int64:
		n = v
	case float64:
		if float64(int64(v)) != v {
			return 0, fmt.Errorf("[extension.%s] %s must be an integer, got %v", Name, key, v)
		}
		n = int64(v)
	default:
		return 0, fmt.Errorf("[extension.%s] %s must be an integer, got %T", Name, key, val)
	}
	if n < 0 {
		return 0, fmt.Errorf("[extension.%s] %s must be non-negative, got %d", Name, key, n)
	}
	return int(n), nil
}
