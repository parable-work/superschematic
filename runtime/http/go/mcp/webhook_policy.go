package mcp

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"syscall"
	"time"
)

/*
The targets an outbound webhook may reach (SSRF policy).

A callback URL is checked twice: when a client subscribes (CheckURL, on the
URL's text) and when the delivery worker connects (CheckAddress, on each
address the name resolves to). The second check catches DNS rebinding: a
name that passed the first but now resolves to a refused address.

By default a target must use https and must not be, or resolve to, a
private, loopback, link-local, CGNAT, multicast, unspecified, reserved or
cloud metadata address, nor be a local name (localhost, *.localhost,
*.local, *.internal or a name without a dot). An operator opts in to
internal targets with AllowHosts (exact names, or ".suffix" for any name
under suffix) and AllowCIDRs, and to plain http for those targets alone
with AllowHTTP. Cloud metadata (169.254.169.254, fd00:ec2::254,
metadata.google.internal), link-local (169.254.0.0/16, fe80::/10, where
metadata services answer), multicast and unspecified addresses are refused
whatever the allowlist says.

The TypeScript (mcp-webhook-policy.ts) and Rust (webhook_policy.rs)
runtimes decide alike: runtime/http/testdata/mcp_webhook_policy_parity.json.
*/

// The reasons a webhook target is refused, the same in every runtime.
const (
	WebhookRefusedInvalidURL    = "invalid_url"
	WebhookRefusedCredentials   = "credentials"
	WebhookRefusedHTTPSRequired = "https_required"
	WebhookRefusedMetadata      = "metadata"
	WebhookRefusedLinkLocal     = "link_local"
	WebhookRefusedLoopback      = "loopback"
	WebhookRefusedPrivate       = "private"
	WebhookRefusedCGNAT         = "cgnat"
	WebhookRefusedMulticast     = "multicast"
	WebhookRefusedUnspecified   = "unspecified"
	WebhookRefusedReserved      = "reserved"
	WebhookRefusedLocalName     = "local_name"
	WebhookRefusedUnresolved    = "unresolved"
)

// The environment variables LoadWebhookPolicy reads.
const (
	WebhookAllowHostsSetting = "MCP_WEBHOOK_ALLOW_HOSTS"
	WebhookAllowCIDRsSetting = "MCP_WEBHOOK_ALLOW_CIDRS"
	WebhookAllowHTTPSetting  = "MCP_WEBHOOK_ALLOW_HTTP"
)

// WebhookPolicy says which targets an outbound webhook may reach. The zero
// value is the default: https to public addresses only.
type WebhookPolicy struct {
	// AllowHosts lists host names a target may have though they are local
	// names or resolve to private addresses: an exact name, or ".suffix"
	// for every name under suffix (not suffix itself).
	AllowHosts []string
	// AllowCIDRs lists ranges a target's address may be in though they are
	// private, loopback, CGNAT or reserved. An IPv4 address mapped into
	// IPv6 or translated by NAT64 is matched as the IPv4 address.
	AllowCIDRs []netip.Prefix
	// AllowHTTP permits plain http to an allowlisted target (a host in
	// AllowHosts, or an address literal in AllowCIDRs), never to others.
	AllowHTTP bool
	// AllowInsecureLocalhost permits http and https to localhost,
	// 127.0.0.1 and ::1, for local tests.
	AllowInsecureLocalhost bool
}

// WebhookRefusal is why a webhook target is refused. Reason is one of the
// WebhookRefused constants.
type WebhookRefusal struct {
	Reason  string
	Message string
}

func (r *WebhookRefusal) Error() string { return r.Message }

func refuse(reason, format string, args ...any) *WebhookRefusal {
	return &WebhookRefusal{Reason: reason, Message: fmt.Sprintf(format, args...)}
}

// addressClass is the reason an address is refused, or "" for a public one.
type addressClass = string

// unconditional reports whether no allowlist opens a class.
func unconditional(class addressClass) bool {
	switch class {
	case WebhookRefusedMetadata, WebhookRefusedLinkLocal, WebhookRefusedMulticast, WebhookRefusedUnspecified:
		return true
	}
	return false
}

type classRange struct {
	prefix netip.Prefix
	class  addressClass
}

// The ranges in the order they are matched: the first that holds an
// address names its class.
var webhookRanges = []classRange{
	{netip.MustParsePrefix("169.254.169.254/32"), WebhookRefusedMetadata},
	{netip.MustParsePrefix("0.0.0.0/8"), WebhookRefusedUnspecified},
	{netip.MustParsePrefix("127.0.0.0/8"), WebhookRefusedLoopback},
	{netip.MustParsePrefix("10.0.0.0/8"), WebhookRefusedPrivate},
	{netip.MustParsePrefix("172.16.0.0/12"), WebhookRefusedPrivate},
	{netip.MustParsePrefix("192.168.0.0/16"), WebhookRefusedPrivate},
	{netip.MustParsePrefix("100.64.0.0/10"), WebhookRefusedCGNAT},
	{netip.MustParsePrefix("169.254.0.0/16"), WebhookRefusedLinkLocal},
	{netip.MustParsePrefix("192.0.0.0/24"), WebhookRefusedReserved},
	{netip.MustParsePrefix("192.0.2.0/24"), WebhookRefusedReserved},
	{netip.MustParsePrefix("198.18.0.0/15"), WebhookRefusedReserved},
	{netip.MustParsePrefix("198.51.100.0/24"), WebhookRefusedReserved},
	{netip.MustParsePrefix("203.0.113.0/24"), WebhookRefusedReserved},
	{netip.MustParsePrefix("224.0.0.0/4"), WebhookRefusedMulticast},
	{netip.MustParsePrefix("240.0.0.0/4"), WebhookRefusedReserved},
	{netip.MustParsePrefix("fd00:ec2::254/128"), WebhookRefusedMetadata},
	{netip.MustParsePrefix("::/128"), WebhookRefusedUnspecified},
	{netip.MustParsePrefix("::1/128"), WebhookRefusedLoopback},
	{netip.MustParsePrefix("fe80::/10"), WebhookRefusedLinkLocal},
	{netip.MustParsePrefix("fc00::/7"), WebhookRefusedPrivate},
	{netip.MustParsePrefix("fec0::/10"), WebhookRefusedPrivate},
	{netip.MustParsePrefix("ff00::/8"), WebhookRefusedMulticast},
	{netip.MustParsePrefix("::/8"), WebhookRefusedReserved},
	{netip.MustParsePrefix("100::/64"), WebhookRefusedReserved},
	{netip.MustParsePrefix("2001:db8::/32"), WebhookRefusedReserved},
}

var nat64 = netip.MustParsePrefix("64:ff9b::/96")

// webhookAddress returns an address as it is classified: without a zone,
// and an IPv4 address mapped into IPv6 (::ffff:0:0/96) or translated by
// NAT64 (64:ff9b::/96) as that IPv4 address.
func webhookAddress(addr netip.Addr) netip.Addr {
	addr = addr.WithZone("").Unmap()
	if addr.Is6() && nat64.Contains(addr) {
		b := addr.As16()
		return netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]})
	}
	return addr
}

func classifyAddress(addr netip.Addr) addressClass {
	for _, r := range webhookRanges {
		if r.prefix.Contains(addr) {
			return r.class
		}
	}
	return ""
}

var (
	localhostV4 = netip.MustParseAddr("127.0.0.1")
	localhostV6 = netip.MustParseAddr("::1")
)

func isLocalhostName(host string) bool {
	return host == "localhost" || host == "127.0.0.1" || host == "::1"
}

func normalizeWebhookHost(host string) string {
	host = strings.ToLower(strings.TrimSuffix(strings.TrimPrefix(host, "["), "]"))
	return strings.TrimSuffix(host, ".")
}

func (p WebhookPolicy) hostAllowed(host string) bool {
	for _, entry := range p.AllowHosts {
		entry = normalizeWebhookHost(entry)
		if entry == "" {
			continue
		}
		if strings.HasPrefix(entry, ".") {
			if strings.HasSuffix(host, entry) && len(host) > len(entry) {
				return true
			}
		} else if host == entry {
			return true
		}
	}
	return false
}

func (p WebhookPolicy) cidrAllowed(addr netip.Addr) bool {
	for _, prefix := range p.AllowCIDRs {
		if prefix.Masked().Contains(addr) {
			return true
		}
	}
	return false
}

// CheckAddress decides an address a target's host resolved to, or the
// address the host names, when the delivery worker connects: a public
// address passes; a private, loopback, CGNAT or reserved one passes when
// it is in AllowCIDRs or host is in AllowHosts; a metadata, link-local,
// multicast or unspecified one never does.
func (p WebhookPolicy) CheckAddress(host string, addr netip.Addr) error {
	return p.checkAddress(host, addr, false)
}

func (p WebhookPolicy) checkAddress(host string, addr netip.Addr, literal bool) error {
	host = normalizeWebhookHost(host)
	ip := webhookAddress(addr)
	class := classifyAddress(ip)
	if class == "" {
		return nil
	}
	if !unconditional(class) {
		if p.cidrAllowed(ip) || p.hostAllowed(host) {
			return nil
		}
		if p.AllowInsecureLocalhost && isLocalhostName(host) && (ip == localhostV4 || ip == localhostV6) {
			return nil
		}
	}
	if literal {
		return refuse(class, "webhook target %s is a %s address", host, strings.ReplaceAll(class, "_", "-"))
	}
	return refuse(class, "webhook target %s resolves to %s, a %s address", host, ip, strings.ReplaceAll(class, "_", "-"))
}

// isLocalName reports whether a host name is one only a local resolver
// answers: localhost, *.localhost, *.local, *.internal, or a name without
// a dot.
func isLocalName(host string) bool {
	return host == "localhost" ||
		strings.HasSuffix(host, ".localhost") ||
		strings.HasSuffix(host, ".local") ||
		strings.HasSuffix(host, ".internal") ||
		!strings.Contains(host, ".")
}

func isMetadataName(host string) bool {
	return host == "metadata.google.internal"
}

func validHostName(host string) bool {
	if host == "" || len(host) > 253 {
		return false
	}
	for _, c := range []byte(host) {
		letter := c >= 'a' && c <= 'z'
		digit := c >= '0' && c <= '9'
		if !letter && !digit && c != '-' && c != '.' && c != '_' {
			return false
		}
	}
	return true
}

// whatwgIPv4 reads a host the way the URL standard does when its last
// label is a number: as an IPv4 address in one to four parts, each
// decimal, 0x hexadecimal or 0-prefixed octal. ok is false when the host
// does not end in a number; err is set when it does but is no address.
func whatwgIPv4(host string) (netip.Addr, bool, error) {
	parts := strings.Split(host, ".")
	if len(parts) > 1 && parts[len(parts)-1] == "" {
		parts = parts[:len(parts)-1]
	}
	last := parts[len(parts)-1]
	if !endsInNumber(last) {
		return netip.Addr{}, false, nil
	}
	if len(parts) > 4 {
		return netip.Addr{}, true, errors.New("too many parts")
	}
	numbers := make([]uint64, len(parts))
	for i, part := range parts {
		n, ok := whatwgNumber(part)
		if !ok {
			return netip.Addr{}, true, fmt.Errorf("%q is no number", part)
		}
		numbers[i] = n
	}
	for _, n := range numbers[:len(numbers)-1] {
		if n > 255 {
			return netip.Addr{}, true, errors.New("a part is over 255")
		}
	}
	if numbers[len(numbers)-1] >= uint64(1)<<(8*(5-len(numbers))) {
		return netip.Addr{}, true, errors.New("the last part is too large")
	}
	value := numbers[len(numbers)-1]
	for i, n := range numbers[:len(numbers)-1] {
		value += n << (8 * (3 - i))
	}
	return netip.AddrFrom4([4]byte{byte(value >> 24), byte(value >> 16), byte(value >> 8), byte(value)}), true, nil
}

func endsInNumber(label string) bool {
	if label == "" {
		return false
	}
	if allDigits(label, 10) {
		return true
	}
	if strings.HasPrefix(label, "0x") || strings.HasPrefix(label, "0X") {
		return allDigits(label[2:], 16)
	}
	return false
}

func allDigits(text string, base int) bool {
	for _, c := range []byte(text) {
		switch {
		case c >= '0' && c <= '9':
			if base == 8 && c > '7' {
				return false
			}
		case base == 16 && (c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F'):
		default:
			return false
		}
	}
	return true
}

func whatwgNumber(part string) (uint64, bool) {
	if part == "" {
		return 0, false
	}
	base := 10
	digits := part
	if strings.HasPrefix(part, "0x") || strings.HasPrefix(part, "0X") {
		base, digits = 16, part[2:]
	} else if len(part) > 1 && part[0] == '0' {
		base, digits = 8, part[1:]
	}
	if digits == "" {
		return 0, true
	}
	if !allDigits(digits, base) {
		return 0, false
	}
	n, err := strconv.ParseUint(digits, base, 64)
	if err != nil {
		// Past 64 bits: too large for any part.
		return 1 << 40, true
	}
	return n, true
}

// CheckURL decides a callback URL's text: it must parse, carry no
// credentials, use https (or http to an allowlisted target when AllowHTTP
// is set), and name no refused address or local name unless the
// allowlist opens it.
func (p WebhookPolicy) CheckURL(rawURL string) (*url.URL, error) {
	if strings.Contains(rawURL, `\`) {
		return nil, refuse(WebhookRefusedInvalidURL, "invalid callback URL %q", rawURL)
	}
	parsed, err := url.Parse(rawURL)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" || parsed.Opaque != "" {
		return nil, refuse(WebhookRefusedInvalidURL, "invalid callback URL %q", rawURL)
	}
	if parsed.User != nil {
		return nil, refuse(WebhookRefusedCredentials, "callback URL must not contain credentials")
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "https" && scheme != "http" {
		return nil, refuse(WebhookRefusedHTTPSRequired, "callback URL must use https://")
	}
	if port := parsed.Port(); port != "" {
		if n, err := strconv.Atoi(port); err != nil || n > 65535 {
			return nil, refuse(WebhookRefusedInvalidURL, "invalid callback URL port %q", port)
		}
	}
	host := normalizeWebhookHost(parsed.Hostname())
	allowlisted := false
	if addr, err := netip.ParseAddr(host); err == nil && strings.Contains(host, ":") {
		if addr.Zone() != "" {
			return nil, refuse(WebhookRefusedInvalidURL, "invalid callback URL host %q", host)
		}
		if err := p.checkAddress(host, addr, true); err != nil {
			return nil, err
		}
		allowlisted = p.cidrAllowed(webhookAddress(addr))
	} else {
		if !validHostName(host) {
			return nil, refuse(WebhookRefusedInvalidURL, "invalid callback URL host %q", host)
		}
		if addr, isNumber, err := whatwgIPv4(host); isNumber {
			if err != nil {
				return nil, refuse(WebhookRefusedInvalidURL, "invalid callback URL host %q", host)
			}
			if err := p.checkAddress(addr.String(), addr, true); err != nil {
				return nil, err
			}
			host = addr.String()
			allowlisted = p.cidrAllowed(addr)
		} else {
			if isMetadataName(host) {
				return nil, refuse(WebhookRefusedMetadata, "webhook target %s is a cloud metadata service", host)
			}
			allowlisted = p.hostAllowed(host)
			localhost := p.AllowInsecureLocalhost && host == "localhost"
			if isLocalName(host) && !allowlisted && !localhost {
				return nil, refuse(WebhookRefusedLocalName, "webhook target %s is a local name", host)
			}
		}
	}
	httpAllowed := (p.AllowHTTP && allowlisted) || (p.AllowInsecureLocalhost && isLocalhostName(host))
	if scheme == "http" && !httpAllowed {
		return nil, refuse(WebhookRefusedHTTPSRequired, "callback URL must use https://")
	}
	return parsed, nil
}

// Control returns a net.Dialer Control func that checks the address each
// connection to host is about to reach, after resolution: the check that
// catches DNS rebinding. DialContext sets it per dial; a caller that dials
// one host can set it on its own dialer.
func (p WebhookPolicy) Control(host string) func(network, address string, c syscall.RawConn) error {
	return func(network, address string, _ syscall.RawConn) error {
		addrPort, err := netip.ParseAddrPort(address)
		if err != nil {
			return refuse(WebhookRefusedInvalidURL, "webhook target %s: cannot read the address %q", host, address)
		}
		return p.CheckAddress(host, addrPort.Addr())
	}
}

// DialContext returns an http.Transport DialContext that dials as base
// does (a zero Dialer when nil) with Control checking each address the
// target's host resolved to, right before it connects. Nothing reaches an
// address the policy refuses, whatever the name resolved to when the URL
// was checked.
func (p WebhookPolicy) DialContext(base *net.Dialer) func(ctx context.Context, network, address string) (net.Conn, error) {
	if base == nil {
		base = &net.Dialer{}
	}
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			return nil, err
		}
		dialer := *base
		dialer.Control = p.Control(host)
		dialer.ControlContext = nil
		return dialer.DialContext(ctx, network, address)
	}
}

// NewWebhookHTTPClient returns the client the delivery worker posts with:
// every connection checked by DialContext, no proxy from the environment
// (a proxy would connect in its place), and no redirect followed (a
// redirect could name any target). timeout bounds each request; zero means
// 30 seconds.
func NewWebhookHTTPClient(p WebhookPolicy, timeout time.Duration) *http.Client {
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	transport := &http.Transport{
		Proxy:                 nil,
		DialContext:           p.DialContext(&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}),
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          100,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ExpectContinueTimeout: time.Second,
	}
	return &http.Client{
		Transport: transport,
		Timeout:   timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// ParseWebhookPolicy reads a policy from settings looked up by name:
// MCP_WEBHOOK_ALLOW_HOSTS, host names or ".suffix" entries separated by
// commas; MCP_WEBHOOK_ALLOW_CIDRS, ranges such as 10.0.0.0/8 separated by
// commas; and MCP_WEBHOOK_ALLOW_HTTP, true or false. Unset or empty
// settings allow nothing. A value it cannot read is an error that names
// its variable: a server does not start on a policy it cannot enforce.
func ParseWebhookPolicy(lookup func(name string) (string, bool)) (WebhookPolicy, error) {
	var policy WebhookPolicy
	if text, ok := lookup(WebhookAllowHostsSetting); ok {
		for _, raw := range strings.Split(text, ",") {
			entry := strings.ToLower(strings.TrimSpace(raw))
			if entry == "" {
				continue
			}
			name := strings.TrimSuffix(strings.TrimPrefix(entry, "."), ".")
			if _, err := netip.ParseAddr(strings.Trim(name, "[]")); err == nil {
				return WebhookPolicy{}, fmt.Errorf("%s: %q is an address; list it in %s as a range such as %s/32", WebhookAllowHostsSetting, raw, WebhookAllowCIDRsSetting, name)
			}
			if !validHostName(name) || strings.Contains(name, "..") || strings.HasPrefix(name, ".") {
				return WebhookPolicy{}, fmt.Errorf("%s: %q is not a host name or a .suffix such as .svc.cluster.local", WebhookAllowHostsSetting, strings.TrimSpace(raw))
			}
			if strings.HasPrefix(entry, ".") {
				name = "." + name
			}
			policy.AllowHosts = append(policy.AllowHosts, name)
		}
	}
	if text, ok := lookup(WebhookAllowCIDRsSetting); ok {
		for _, raw := range strings.Split(text, ",") {
			entry := strings.TrimSpace(raw)
			if entry == "" {
				continue
			}
			prefix, err := netip.ParsePrefix(entry)
			if err != nil || prefix.Addr().Zone() != "" {
				return WebhookPolicy{}, fmt.Errorf("%s: %q is not a range such as 10.0.0.0/8 or fd00::/8", WebhookAllowCIDRsSetting, entry)
			}
			policy.AllowCIDRs = append(policy.AllowCIDRs, prefix.Masked())
		}
	}
	if text, ok := lookup(WebhookAllowHTTPSetting); ok {
		switch strings.ToLower(strings.TrimSpace(text)) {
		case "", "false":
		case "true":
			policy.AllowHTTP = true
		default:
			return WebhookPolicy{}, fmt.Errorf("%s: %q is not true or false", WebhookAllowHTTPSetting, text)
		}
	}
	return policy, nil
}

// LoadWebhookPolicy reads the policy from the environment, as a generated
// server does at start.
func LoadWebhookPolicy() (WebhookPolicy, error) {
	return ParseWebhookPolicy(os.LookupEnv)
}
