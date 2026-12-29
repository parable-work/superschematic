package registry

import (
	"errors"
	"fmt"
	"net"
	"net/url"
	"regexp"
	"slices"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
)

// externalCallerName is the shape of an external caller's name: words of
// lower-case letters and digits joined by hyphens, as a service's.
var externalCallerName = regexp.MustCompile(`^[a-z][a-z0-9]*(-[a-z0-9]+)*$`)

// CheckExternalCallers checks the callers from outside the stack a settings
// element declares (ir.ExternalCaller, #1409): each on its own
// (CheckExternalCaller), and no two of one name.
func CheckExternalCallers(callers []*ir.ExternalCaller) error {
	seen := map[string]bool{}
	for i, c := range callers {
		if c == nil {
			return fmt.Errorf("externalCallers[%d] is empty", i)
		}
		if err := CheckExternalCaller(c); err != nil {
			return fmt.Errorf("externalCallers[%d]: %w", i, err)
		}
		if seen[c.Name] {
			return fmt.Errorf("externalCallers[%d]: name %s is another caller's", i, c.Name)
		}
		seen[c.Name] = true
	}
	return nil
}

// CheckExternalCaller checks one caller from outside the stack: a name, an
// issuer and a subject; APIs in to and serves; and, for an issuer other
// than Google, where its keys are. Whether the server serves an API the
// caller may call is resolution's to check.
func CheckExternalCaller(c *ir.ExternalCaller) error {
	if !externalCallerName.MatchString(c.Name) {
		return fmt.Errorf("name %q is not lower-case words joined by hyphens, such as \"billing-sync\"", c.Name)
	}
	if c.Issuer == "" {
		return fmt.Errorf("%s names no issuer; for a Google service account it is %q", c.Name, ir.GoogleIssuer)
	}
	if c.Subject == "" {
		return fmt.Errorf("%s names no subject, the identity its credential carries", c.Name)
	}
	if c.To != nil && c.To.Kind != "" && c.To.Kind != ir.SchemaKindAPI {
		return fmt.Errorf("%s: to names %s, which is no API service", c.Name, c.To.Name)
	}
	for _, ref := range c.Serves {
		if ref.Kind != "" && ref.Kind != ir.SchemaKindAPI {
			return fmt.Errorf("%s: serves names %s, which is no API service", c.Name, ref.Name)
		}
	}
	if c.Issuer == ir.GoogleIssuer {
		if c.JWKSURL != "" || len(c.Algorithms) > 0 || c.SubjectClaim != "" {
			return fmt.Errorf("%s: Google's keys, algorithm and subject claim are known; leave out jwksUrl, algorithms and subjectClaim", c.Name)
		}
		if name, domain, ok := strings.Cut(c.Subject, "@"); !ok || name == "" || !strings.Contains(domain, ".") || strings.ContainsAny(c.Subject, " \t\r\n:/") {
			return fmt.Errorf("%s: subject %q is no service account's email, which is what names a caller with Google's issuer", c.Name, c.Subject)
		}
		return nil
	}
	if c.JWKSURL == "" {
		return fmt.Errorf("%s: the issuer %s needs a jwksUrl, where it publishes its keys", c.Name, c.Issuer)
	}
	if err := checkKeysURL(c.JWKSURL); err != nil {
		return fmt.Errorf("%s: jwksUrl %q %w", c.Name, c.JWKSURL, err)
	}
	for _, alg := range c.Algorithms {
		if known := []string{ir.AlgorithmRS256, ir.AlgorithmES256, ir.AlgorithmEdDSA}; !slices.Contains(known, alg) {
			return fmt.Errorf("%s: algorithm %q is not one of %s", c.Name, alg, strings.Join(known, ", "))
		}
	}
	return nil
}

// checkKeysURL checks where an issuer's keys are fetched from: an https URL,
// or an http one of the machine itself, for an issuer a test runs.
func checkKeysURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil || u.Fragment != "" {
		return errors.New("is not an https URL")
	}
	ip := net.ParseIP(u.Hostname())
	loopback := u.Hostname() == "localhost" || (ip != nil && ip.IsLoopback())
	if u.Scheme != "https" && (u.Scheme != "http" || !loopback) {
		return errors.New("is not an https URL")
	}
	return nil
}
