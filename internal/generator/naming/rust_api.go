package naming

import (
	"fmt"
	"slices"
	"strings"
)

// RustAPIConfig is the [rust_api] table of superschematic.toml: how the
// generated Rust API routers read a request's input. Every key defaults to
// the core's router. A project whose clients and hand-written handlers
// know the answers of another router sets these keys, so that the
// generated router answers each request as that router did. The Go router
// reads [go_api], and the TypeScript router reads neither table.
type RustAPIConfig struct {
	// UndeclaredInputKeys is "refuse" (default) or "keep". "refuse" refuses
	// an input body with a top-level key its type does not declare, as
	// every generated server does (D42). "keep" parses the input with such
	// keys allowed (schema::UnknownFields::Allow) and passes them on to the
	// type's decoder, serde's, which ignores them. A closed type,
	// @strictJSON or @denyUnknownFields, is refused under either value, and
	// an @allowUnknownFields type's keys are dropped under either value.
	UndeclaredInputKeys string `toml:"undeclared_input_keys"`
}

// The values of rust_api.undeclared_input_keys.
const (
	RustAPIRefuse = "refuse"
	RustAPIKeep   = "keep"
)

// KeepsUndeclaredInputKeys reports whether undeclared_input_keys is
// "keep".
func (c RustAPIConfig) KeepsUndeclaredInputKeys() bool {
	return c.UndeclaredInputKeys == RustAPIKeep
}

// check refuses a value the [rust_api] table does not take.
func (c RustAPIConfig) check() error {
	return checkRustAPIChoice("undeclared_input_keys", c.UndeclaredInputKeys, RustAPIRefuse, RustAPIKeep)
}

// checkRustAPIChoice refuses a value of key other than empty and the
// values it takes.
func checkRustAPIChoice(key, value string, values ...string) error {
	if value == "" || slices.Contains(values, value) {
		return nil
	}
	quoted := make([]string, len(values))
	for i, v := range values {
		quoted[i] = fmt.Sprintf("%q", v)
	}
	return fmt.Errorf("rust_api.%s is %q: use %s", key, value, strings.Join(quoted, " or "))
}
