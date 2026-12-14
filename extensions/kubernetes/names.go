package kubernetes

import (
	"strings"

	ir "github.com/parable-work/superschematic/ir"
)

// kebab lowercases a name and joins its words with hyphens: Orders is
// orders, ShopAPIServer is shop-api-server, STRIPE_KEY is stripe-key, and
// a dot is a hyphen, so the result is a DNS label's characters. It is
// ir.Kebab with a dot read as an underscore.
func kebab(name string) string { return ir.Kebab(strings.ReplaceAll(name, ".", "_")) }

// labelMax is the longest a Kubernetes name that is a DNS label may be: a
// Service's, which its DNS name holds, and so every name here.
const labelMax = 63

// dnsLabel reports whether s is a DNS label that begins with a letter
// (RFC 1035), as a Service's name must be.
func dnsLabel(s string) bool {
	if s == "" || len(s) > labelMax || s[0] < 'a' || s[0] > 'z' || s[len(s)-1] == '-' {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' {
			return false
		}
	}
	return true
}
