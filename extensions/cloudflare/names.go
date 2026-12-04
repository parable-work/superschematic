package cloudflare

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// How the target names what it makes in an account (section 18.2): one
// account may hold several stacks, and several environments of each, so
// every name of an environment's Worker, D1 database, R2 bucket and bucket
// token holds the stack, the environment and what it is for, each in
// kebab case, joined by hyphens: `<stack>-<env>-<deployable>`
// (`calls-stack-staging-shop-pricing`). A member of a parameterized
// environment appends each parameter's name and value (section 5.4), so
// each member of a preview gets its own: `calls-stack-preview-shop-pricing-pr7`.
// A derived name past MaxWorkerName (63 characters) is shortened to a prefix
// and seven hex digits of the SHA-256 of the whole name (D97), leaving
// parameterRoom characters for parameter values under a parameterized
// environment; a name that already fits is never shortened so deployed
// resources keep their names. A custom domain's host is not an account's
// name but one under the environment's domain, so it keeps the deployable's
// alone, fit to 63 bytes as one DNS label (hostLabel).

const (
	// MaxWorkerName is the longest name a Worker takes: one DNS label, since
	// workers.dev serves it at `<name>.<subdomain>.workers.dev`.
	MaxWorkerName = 63

	// nameHashDigits is how many hex digits of the whole name's SHA-256
	// end a shortened one (D97).
	nameHashDigits = 7

	// parameterRoom is how many characters a shortened name leaves for
	// the parameters' values in a member of a parameterized environment:
	// a pull request's number, for a long while.
	parameterRoom = 6
)

// rawAccountName joins stack, environment and parts in normalized kebab
// case without shortening.
func rawAccountName(stack, environment string, parts ...string) string {
	var words []string
	for _, word := range append([]string{stack, environment}, parts...) {
		if word = normal(word); word != "" {
			words = append(words, word)
		}
	}
	return strings.Join(words, "-")
}

// AccountName is the name an environment's resource takes in its account
// before any parameter: the stack's name, the environment's and each of
// parts, each in kebab case, joined by hyphens, with nothing but lowercase
// letters, digits and single hyphens, which a Worker, a D1 database and an
// R2 bucket all take: AccountName("calls-stack", "Staging", "shop-pricing")
// is `calls-stack-staging-shop-pricing`. A name past MaxWorkerName is
// shortened to a prefix and a hash of the whole (D97).
func AccountName(stack, environment string, parts ...string) string {
	return shorten(rawAccountName(stack, environment, parts...), MaxWorkerName, "-")
}

// normal is a name in kebab case with nothing but lowercase letters,
// digits and single hyphens between them.
func normal(name string) string {
	var b strings.Builder
	hyphen := false
	for _, c := range kebab(name) {
		switch {
		case c >= 'a' && c <= 'z', c >= '0' && c <= '9':
			if hyphen && b.Len() > 0 {
				b.WriteByte('-')
			}
			hyphen = false
			b.WriteRune(c)
		default:
			hyphen = true
		}
	}
	return b.String()
}

// shorten returns name when it holds at most max characters, else its
// first characters, less any trailing hyphen or underscore, then sep and
// the first nameHashDigits hex digits of the SHA-256 of the whole name,
// within max (D97). The prefix keeps the name's leading alphanumeric
// character and the hash ends the name with a lowercase hex digit.
func shorten(name string, max int, sep string) string {
	if len(name) <= max {
		return name
	}
	sum := sha256.Sum256([]byte(name))
	prefix := strings.TrimRight(name[:max-len(sep)-nameHashDigits], "-_")
	if prefix == "" {
		return hex.EncodeToString(sum[:])[:nameHashDigits]
	}
	return prefix + sep + hex.EncodeToString(sum[:])[:nameHashDigits]
}

// fit returns part, a literal piece of name, shortened so name fits in
// max characters: under a parameter, with parameterRoom characters left
// for the values. A name that already fits keeps its part unchanged, and
// so does one whose parameters leave too little room to shorten, which
// checkWorkerName or checkBucketName then refuses. The second result says
// whether part was shortened.
func fit(name any, part, sep string, max int) (string, bool) {
	n, refs := literalLength(name)
	if !refs && n <= max || refs && n < max {
		return part, false
	}
	keep := max - (n - len(part))
	if refs {
		keep -= parameterRoom
	}
	if keep < len(sep)+nameHashDigits+1 {
		return part, false
	}
	return shorten(part, keep, sep), true
}

// fitted is suffixed's name for base, with base fit to max characters.
func fitted(env registry.StackEnvironment, base, sep string, max int) (any, bool) {
	part, short := fit(suffixed(env, base, sep), base, sep, max)
	return suffixed(env, part, sep), short
}

// accountName is AccountName for env, with each parameter's name and value
// appended under a parameterized environment and shortened within
// MaxWorkerName when longer (D97). The hash is taken over the full
// unshortened name (including parts such as "wake" in wakeRelay) so
// colliding prefixes stay distinct.
func accountName(env registry.StackEnvironment, parts ...string) any {
	name, _ := fitted(env, rawAccountName(env.Stack, env.Name, parts...), "-", MaxWorkerName)
	return name
}

// hostLabel is the label of an exposed Worker's host under the
// environment's domain, `<label>.<domain>`: the deployable's name, with
// each parameter's name and value under a parameterized environment, fit
// to MaxWorkerName (63 bytes, one DNS label). The domain is the
// environment's, so the label needs neither the stack nor the environment,
// as gcp's host under a domain does not.
func hostLabel(env registry.StackEnvironment, deployable string) any {
	name, _ := fitted(env, kebab(deployable), "-", MaxWorkerName)
	return name
}

// subdomainPattern matches the optional `subdomain` setting of an exposed
// Worker, container or site under an environment's domain in JSON Schema:
// empty for the apex `<domain>`, or one or more lowercase DNS labels (`app`
// gives `app.<domain>`, `a.b` gives `a.b.<domain>`).
const subdomainPattern = `^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)*)?$`

// customHostname is the hostname of an exposed Worker, container or site
// under env.Domain (section 18.11): `<label>.<domain>` by default
// (hostLabel). When the deployable's settings set `subdomain`, a non-empty
// value replaces the deployable's kebab name (`app` gives `app.<domain>`,
// or `app-pr123.<domain>` under a parameter), and an empty string serves
// at the apex `<domain>` (or `pr123.<domain>` under a parameter).
func customHostname(env registry.StackEnvironment, d ir.ResolvedDeployable) any {
	sub, ok := d.Settings["subdomain"].(string)
	if !ok {
		return join(hostLabel(env, d.Name), ".", env.Domain)
	}
	if sub == "" {
		if len(env.Parameters) == 0 {
			return env.Domain
		}
		var parts []any
		for i, param := range env.Parameters {
			if i > 0 {
				parts = append(parts, "-")
			}
			parts = append(parts, param, ir.Parameter(param))
		}
		parts = append(parts, ".", env.Domain)
		return join(parts...)
	}
	return join(suffixed(env, sub, "-"), ".", env.Domain)
}

// checkSubdomainSetting refuses a `subdomain` setting on a deployable that
// takes no custom domain: one that is not exposed, or in an environment
// with no domain.
func checkSubdomainSetting(what string, d ir.ResolvedDeployable, env registry.StackEnvironment) error {
	if _, ok := d.Settings["subdomain"]; !ok {
		return nil
	}
	if !d.Exposed {
		return fmt.Errorf("%s %s sets subdomain, but is not exposed", what, d.Name)
	}
	if env.Domain == "" {
		return fmt.Errorf("%s %s sets subdomain, but environment %s sets no domain", what, d.Name, env.Name)
	}
	return nil
}

// suffixed names something of a member of a parameterized environment:
// the base, then for each parameter the separator, the parameter's name and
// its value, so `shop-api` is `shop-api-pr123` when pr is 123.
func suffixed(env registry.StackEnvironment, base, sep string) any {
	parts := []any{base}
	for _, param := range env.Parameters {
		parts = append(parts, sep, param, ir.Parameter(param))
	}
	return join(parts...)
}

// literalLength returns the number of characters a name holds outside its
// references, and whether it holds any.
func literalLength(name any) (n int, refs bool) {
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

// namePart is one part a name joins, as a refusal names it: `the stack`
// and its text in the name.
type namePart struct{ what, text string }

// partsOf are the parts of an account's name for env: the stack, the
// environment, then what (`the deployable`) and each of its texts, and
// each parameter.
func partsOf(env registry.StackEnvironment, what string, texts ...string) []namePart {
	parts := []namePart{{"the stack", normal(env.Stack)}, {"the environment", normal(env.Name)}}
	for _, text := range texts {
		parts = append(parts, namePart{what, normal(text)})
	}
	for _, param := range env.Parameters {
		parts = append(parts, namePart{"parameter " + param, strings.ToLower(param)})
	}
	return parts
}

// shortenHint says which parts a name joins, each with its length, and
// which to shorten: the longest.
func shortenHint(parts []namePart) string {
	var said []string
	longest := 0
	for i, p := range parts {
		said = append(said, fmt.Sprintf("%s's %q (%d)", strings.TrimPrefix(p.what, "the "), p.text, len(p.text)))
		if len(p.text) > len(parts[longest].text) {
			longest = i
		}
	}
	return fmt.Sprintf("it joins %s with hyphens; shorten %s's name, the longest, or another of them", strings.Join(said, ", "), parts[longest].what)
}

// checkWorkerName refuses, as unrealizable, a Worker name longer than
// MaxWorkerName, or under a parameter one that leaves no room for a
// character of the value. A long name accountName derives reaches it
// shortened (fitted, D97), so this refuses a long one only when the
// environment's parameters leave too little of it to shorten. what names
// the Worker (`the Worker of server shop-api`), parts what the name joins.
func checkWorkerName(what string, name any, parts []namePart) error {
	n, refs := literalLength(name)
	switch {
	case !refs && n > MaxWorkerName:
		return registry.Unrealizable("%s would be named %q, %d characters, and a Worker's name is at most %d, one DNS label under workers.dev: %s", what, name, n, MaxWorkerName, shortenHint(parts))
	case refs && n >= MaxWorkerName:
		return registry.Unrealizable("%s would be named with %d characters before its parameter values, and a Worker's name is at most %d, one DNS label under workers.dev: %s", what, n, MaxWorkerName, shortenHint(parts))
	}
	return nil
}
