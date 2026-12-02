package identity

import (
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// ProtectedResourceMetadataPath is the RFC 9728 well-known path advertised in
// the MCP endpoint's 401 WWW-Authenticate header (#695).
const ProtectedResourceMetadataPath = "/.well-known/oauth-protected-resource"

// HasOAuth reports whether the service's store holds OAuth tables (#695).
func (s *Service) HasOAuth() bool {
	return s != nil && s.store.HasOAuth()
}

// PublicBaseOf derives the API's external base URL: configured when non-empty,
// otherwise the scheme from requestURL, host, and a valid X-Forwarded-Prefix,
// with no trailing slash.
func PublicBaseOf(configured, requestURL, host, forwardedPrefix string) string {
	if configured != "" {
		return configured
	}
	scheme := "http"
	if parsed, err := url.Parse(requestURL); err == nil && parsed.Scheme != "" {
		scheme = strings.ToLower(parsed.Scheme)
	}
	return scheme + "://" + host + cleanForwardedPrefix(forwardedPrefix)
}

// BearerChallenge formats the RFC 9728 section 5.1 WWW-Authenticate header
// value for an MCP endpoint's 401 response, appending error="invalid_token"
// when the request carried an Authorization header.
func BearerChallenge(base string, invalidToken bool) string {
	parsed, err := url.Parse(base)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return ""
	}
	scheme := strings.ToLower(parsed.Scheme)
	host := parsed.Host
	switch scheme {
	case "https":
		host = strings.TrimSuffix(host, ":443")
	case "http":
		host = strings.TrimSuffix(host, ":80")
	}
	origin := scheme + "://" + host
	path := strings.TrimRight(parsed.Path, "/")
	if path == "/" {
		path = ""
	}
	metadata := origin + ProtectedResourceMetadataPath + path + oauthResourcePath
	if invalidToken {
		return fmt.Sprintf("Bearer resource_metadata=%q, error=\"invalid_token\"", metadata)
	}
	return fmt.Sprintf("Bearer resource_metadata=%q", metadata)
}

// OAuthChallenge returns the WWW-Authenticate challenge callback for an MCP
// endpoint's 401 responses when s has OAuth tables (#695), or nil otherwise.
func OAuthChallenge(s *Service) func(*http.Request) string {
	if !s.HasOAuth() {
		return nil
	}
	return func(r *http.Request) string {
		base := oauthBaseOf(s, r)
		if base == "" {
			return ""
		}
		return BearerChallenge(base, len(r.Header.Values("Authorization")) > 0)
	}
}

func oauthBaseOf(s *Service, r *http.Request) string {
	if configured := s.cfg.OAuth.PublicBaseURL; configured != "" {
		return configured
	}
	if r == nil {
		return ""
	}
	host := strings.TrimSpace(r.Host)
	if host == "" && r.URL != nil {
		host = strings.TrimSpace(r.URL.Host)
	}
	if host == "" {
		return ""
	}
	scheme := requestScheme(r)
	return PublicBaseOf("", scheme+"://x/", host, r.Header.Get("X-Forwarded-Prefix"))
}

func requestScheme(r *http.Request) string {
	if r.URL != nil {
		switch strings.ToLower(r.URL.Scheme) {
		case "https":
			return "https"
		case "http":
			return "http"
		}
	}
	if r.TLS != nil {
		return "https"
	}
	if proto := r.Header.Get("X-Forwarded-Proto"); proto != "" {
		first, _, _ := strings.Cut(proto, ",")
		switch strings.ToLower(strings.TrimSpace(first)) {
		case "https":
			return "https"
		case "http":
			return "http"
		}
	}
	return "http"
}
