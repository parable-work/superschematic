package kubernetes

import (
	"strings"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// join concatenates strings and references into one value: a string when
// every part is one, else an ir.Concat whose adjacent strings are merged.
func join(parts ...any) any {
	var out ir.Concat
	var buf strings.Builder
	flush := func() {
		if buf.Len() > 0 {
			out = append(out, buf.String())
			buf.Reset()
		}
	}
	var add func(any)
	add = func(part any) {
		switch part := part.(type) {
		case string:
			buf.WriteString(part)
		case ir.Concat:
			for _, inner := range part {
				add(inner)
			}
		default:
			flush()
			out = append(out, part)
		}
	}
	for _, part := range parts {
		add(part)
	}
	if len(out) == 0 {
		return buf.String()
	}
	flush()
	return out
}

// suffixed is base followed, for each of the environment's parameters, by
// sep, the parameter's name and its value: `shop-api-pr` and the pr, so
// each member of a parameterized environment has names of its own.
func suffixed(env registry.StackEnvironment, base, sep string) any {
	parts := []any{base}
	for _, param := range env.Parameters {
		parts = append(parts, sep, param, ir.Parameter(param))
	}
	return join(parts...)
}

// kebab lowercases a name and joins its words with hyphens: Orders is
// orders, ShopAPIServer is shop-api-server, STRIPE_KEY is stripe-key, and
// a dot is a hyphen, so the result is a DNS label's characters.
func kebab(name string) string {
	upper := func(i int) bool { return i >= 0 && i < len(name) && name[i] >= 'A' && name[i] <= 'Z' }
	lower := func(i int) bool {
		return i >= 0 && i < len(name) && (name[i] >= 'a' && name[i] <= 'z' || name[i] >= '0' && name[i] <= '9')
	}
	var b strings.Builder
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case upper(i):
			if lower(i-1) || upper(i-1) && lower(i+1) {
				b.WriteByte('-')
			}
			b.WriteByte(c - 'A' + 'a')
		case c == '_' || c == '.':
			b.WriteByte('-')
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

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

// literalLength is the length of a name's literal parts: all of a string,
// and of an ir.Concat its strings, without the values of its parameters.
func literalLength(name any) int {
	switch name := name.(type) {
	case string:
		return len(name)
	case ir.Concat:
		n := 0
		for _, part := range name {
			n += literalLength(part)
		}
		return n
	}
	return 0
}
