package identity

import (
	"fmt"
	"net/netip"
	"slices"
	"strings"
)

const (
	// APIKeyMaxAllowedOrigins is the most origins an API key may bind to.
	APIKeyMaxAllowedOrigins = 100
	// APIKeyMaxAllowedAddresses is the most IP addresses or CIDRs an API key may bind to.
	APIKeyMaxAllowedAddresses = 100
)

// checkAllowedOrigins validates an optional allowedOrigins list on createApiKey,
// recording field errors into f and returning a deduplicated slice preserving order.
func checkAllowedOrigins(f *fieldErrors, origins []string) []string {
	if origins == nil {
		return nil
	}
	switch n := len(origins); {
	case n == 0:
		f.add("allowedOrigins", "listMin", "allowedOrigins must contain at least 1 items")
		return nil
	case n > APIKeyMaxAllowedOrigins:
		f.add("allowedOrigins", "listMax", fmt.Sprintf("allowedOrigins must contain at most %d items", APIKeyMaxAllowedOrigins))
		return nil
	}
	out := make([]string, 0, len(origins))
	seen := make(map[string]bool, len(origins))
	for _, origin := range origins {
		if err := checkOrigin(origin); err != nil {
			f.add("allowedOrigins", "origin", fmt.Sprintf("allowedOrigins contains an invalid origin: %v", err))
			return nil
		}
		if !seen[origin] {
			seen[origin] = true
			out = append(out, origin)
		}
	}
	return out
}

// checkAllowedAddresses validates an optional allowedAddresses list of IPv4/IPv6
// addresses or CIDRs on createApiKey, recording field errors into f and
// returning a deduplicated slice preserving order.
func checkAllowedAddresses(f *fieldErrors, addresses []string) []string {
	if addresses == nil {
		return nil
	}
	switch n := len(addresses); {
	case n == 0:
		f.add("allowedAddresses", "listMin", "allowedAddresses must contain at least 1 items")
		return nil
	case n > APIKeyMaxAllowedAddresses:
		f.add("allowedAddresses", "listMax", fmt.Sprintf("allowedAddresses must contain at most %d items", APIKeyMaxAllowedAddresses))
		return nil
	}
	out := make([]string, 0, len(addresses))
	seen := make(map[string]bool, len(addresses))
	for _, entry := range addresses {
		if err := checkAllowedAddress(entry); err != nil {
			f.add("allowedAddresses", "address", fmt.Sprintf("allowedAddresses contains an invalid address: %v", err))
			return nil
		}
		if !seen[entry] {
			seen[entry] = true
			out = append(out, entry)
		}
	}
	return out
}

// checkAllowedAddress validates a single IPv4/IPv6 address or CIDR prefix.
func checkAllowedAddress(raw string) error {
	if raw == "" || strings.TrimSpace(raw) != raw {
		return fmt.Errorf("%q is not an IP address or CIDR", raw)
	}
	if strings.Contains(raw, "/") {
		prefix, err := netip.ParsePrefix(raw)
		if err != nil || prefix.Addr().Zone() != "" {
			return fmt.Errorf("%q is not a valid CIDR", raw)
		}
		return nil
	}
	addr, err := netip.ParseAddr(raw)
	if err != nil || addr.Zone() != "" {
		return fmt.Errorf("%q is not a valid IP address", raw)
	}
	return nil
}

// originMatches reports whether requestOrigin matches one of allowed.
func originMatches(requestOrigin string, allowed []string) bool {
	if len(allowed) == 0 {
		return true
	}
	if requestOrigin == "" {
		return false
	}
	return slices.Contains(allowed, requestOrigin)
}

// addressMatches reports whether clientIP matches one of the allowed IP
// addresses or CIDR prefixes, unmapping IPv4-mapped IPv6 addresses consistently.
func addressMatches(clientIP string, allowed []string) bool {
	if len(allowed) == 0 {
		return true
	}
	raw := strings.TrimSpace(clientIP)
	if raw == "" {
		return false
	}
	addr, err := netip.ParseAddr(raw)
	if err != nil || addr.Zone() != "" {
		return false
	}
	unmapped := addr.Unmap()
	for _, entry := range allowed {
		if strings.Contains(entry, "/") {
			prefix, err := netip.ParsePrefix(entry)
			if err != nil || prefix.Addr().Zone() != "" {
				continue
			}
			if prefix.Contains(addr) || prefix.Contains(unmapped) {
				return true
			}
			if addr.Is4() && prefix.Addr().Is4In6() && prefix.Bits() >= 96 {
				if prefix.Contains(netip.AddrFrom16(addr.As16())) {
					return true
				}
			}
			continue
		}
		rule, err := netip.ParseAddr(entry)
		if err != nil || rule.Zone() != "" {
			continue
		}
		if rule == addr || rule.Unmap() == unmapped {
			return true
		}
	}
	return false
}
