// Package resname builds the names a stack target gives the resources it
// makes on a platform: names that hold references to a parameterized
// environment's values (ir.Parameter in an ir.Concat), and names derived
// from a service's, a class's or the stack's that are shortened, not
// refused, when the platform takes fewer characters (D97). The gcp,
// cloudflare and kubernetes targets name their resources with it, so one
// name shortens alike on each.
package resname

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

const (
	// HashDigits is how many hex digits of the whole name's SHA-256 end
	// a shortened one.
	HashDigits = 7

	// ParameterRoom is how many characters a shortened name leaves for
	// the parameters' values in a member of a parameterized environment:
	// a pull request's number, for a long while.
	ParameterRoom = 6
)

// Join joins strings and references into one value: a string when every
// part is a string, else an ir.Concat with adjacent strings merged. A
// part that is an ir.Concat is joined part by part.
func Join(parts ...any) any {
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
	flush()
	switch {
	case len(out) == 0:
		return ""
	case len(out) == 1:
		if s, ok := out[0].(string); ok {
			return s
		}
	}
	return out
}

// Suffixed names something of a member of a parameterized environment:
// the base, then for each parameter the separator, the parameter's name and
// its value, so `shop-api` is `shop-api-pr123` and `shop_db` is
// `shop_db_pr123` when pr is 123 (section 5.4). Outside a parameterized
// environment it is base.
func Suffixed(env registry.StackEnvironment, base, sep string) any {
	parts := []any{base}
	for _, param := range env.Parameters {
		parts = append(parts, sep, param, ir.Parameter(param))
	}
	return Join(parts...)
}

// Shorten returns name when it holds at most max characters, else its
// first characters, less a hyphen or underscore they end with, then sep
// and the first HashDigits hex digits of the SHA-256 of the whole name,
// within max: finances-api-sync-all-plaid-items in 30 characters is
// finances-api-sync-all, a hyphen and the hash. The prefix keeps the
// name's first character and the hash ends the name with a lowercase hex
// digit. A name with no prefix left is the hash alone. One name always
// shortens alike and two names shorten apart.
func Shorten(name string, max int, sep string) string {
	if len(name) <= max {
		return name
	}
	whole := sha256.Sum256([]byte(name))
	sum := hex.EncodeToString(whole[:])[:HashDigits]
	prefix := strings.TrimRight(name[:max-len(sep)-HashDigits], "-_")
	if prefix == "" {
		return sum
	}
	return prefix + sep + sum
}

// Fit returns part, a literal piece of name, shortened so name fits in
// max characters: under a parameter, with ParameterRoom characters left
// for the values. A name that fits keeps its part, so what a deploy made
// before keeps its name, and so does one that would keep too little of
// it, which the target's length check then refuses. The second result
// says whether part was shortened.
func Fit(name any, part, sep string, max int) (string, bool) {
	n, refs := LiteralLength(name)
	if !refs && n <= max || refs && n < max {
		return part, false
	}
	keep := max - (n - len(part))
	if refs {
		keep -= ParameterRoom
	}
	if keep < len(sep)+HashDigits+1 {
		return part, false
	}
	return Shorten(part, keep, sep), true
}

// Fitted is Suffixed's name for base, with base fit to max characters.
// The second result says whether base was shortened.
func Fitted(env registry.StackEnvironment, base, sep string, max int) (any, bool) {
	part, short := Fit(Suffixed(env, base, sep), base, sep, max)
	return Suffixed(env, part, sep), short
}

// LiteralLength returns the number of characters a name holds outside its
// references, and whether it holds any. A value that is neither a string
// nor an ir.Concat is a reference.
func LiteralLength(name any) (n int, refs bool) {
	switch name := name.(type) {
	case string:
		return len(name), false
	case ir.Concat:
		for _, part := range name {
			if s, ok := part.(string); ok {
				n += len(s)
			} else {
				refs = true
			}
		}
		return n, refs
	}
	return 0, true
}
