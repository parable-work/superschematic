package keysig

import (
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// ResolveHost returns the lowercased external host the server sees for r,
// rejecting conflicting or multi-valued X-Forwarded-Host headers to prevent
// cross-host replay and proxy spoofing (#929).
func ResolveHost(r *http.Request) (string, error) {
	if r == nil {
		return "", errors.New("keysig: nil request")
	}
	host := strings.ToLower(strings.TrimSpace(r.Host))
	if host == "" && r.URL != nil {
		host = strings.ToLower(strings.TrimSpace(r.URL.Host))
	}
	if host == "" || hasForbiddenTokenChar(host) {
		return "", errors.New("keysig: missing or invalid Host header")
	}

	xfhValues := r.Header.Values("X-Forwarded-Host")
	for _, raw := range xfhValues {
		parts := strings.Split(raw, ",")
		if len(parts) > 1 {
			return "", errors.New("keysig: conflicting multi-valued X-Forwarded-Host header")
		}
		forwarded := strings.ToLower(strings.TrimSpace(parts[0]))
		if forwarded == "" {
			return "", errors.New("keysig: empty X-Forwarded-Host header")
		}
		if forwarded != host {
			return "", fmt.Errorf("keysig: X-Forwarded-Host %q conflicts with Host %q", forwarded, host)
		}
	}
	return host, nil
}

// RequestPathAndQuery returns the raw path and query string as transmitted on
// the wire, matching what Canonical signs.
func RequestPathAndQuery(r *http.Request) string {
	if r == nil || r.URL == nil {
		return "/"
	}
	uri := r.URL.RequestURI()
	if uri == "" {
		return "/"
	}
	return uri
}
