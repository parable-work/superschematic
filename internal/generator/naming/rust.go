package naming

import "fmt"

// RustConfig is the [rust] table of superschematic.toml: shapes of the
// generated Rust types beyond the core's. Its defaults are the core's
// output. A project whose hand-written Rust code another compiler's output
// shaped sets it, so that code compiles and behaves the same against the
// core's output.
type RustConfig struct {
	// LimitConstants is "off" (default) or "on". "on" gives each Rust
	// struct an associated constant for each limit a field declares with
	// Validate<T, {...}>, such as Order::NOTES_MAX_LENGTH, at the field's
	// limit merged with its scalar's (D160). A length or a list bound is a
	// usize; a number's bound has the field's integer type when it is a
	// whole number, and is an f64 otherwise. It also writes
	// src/argument_limits.rs: a constant for each limit an operation
	// argument declares, at the bound the router checks, named
	// <NAMESPACE>_<OPERATION>_<ARGUMENT>_<KIND>.
	LimitConstants string `toml:"limit_constants"`

	// ValidateMethods is "off" (default) or "on". "on" gives each Rust
	// struct and union validate(), which checks the rules its fields
	// declare with Validate<T, {...}> on the typed value, also on nested
	// values, and returns the broken ones by field path. It writes
	// src/validation.rs, which holds the map validate() returns. The
	// validators of the JSON form in src/validators.rs stay as they are.
	ValidateMethods string `toml:"validate_methods"`
}

// The values of the [rust] keys.
const (
	RustOn  = "on"
	RustOff = "off"
)

func defaultRustConfig() RustConfig {
	return RustConfig{LimitConstants: RustOff, ValidateMethods: RustOff}
}

// fill gives each empty key its default.
func (c *RustConfig) fill(d RustConfig, fill func(dst *string, def string)) {
	fill(&c.LimitConstants, d.LimitConstants)
	fill(&c.ValidateMethods, d.ValidateMethods)
}

// check refuses a value the [rust] table does not take.
func (c RustConfig) check() error {
	for _, kv := range [][2]string{{"limit_constants", c.LimitConstants}, {"validate_methods", c.ValidateMethods}} {
		if kv[1] != "" && kv[1] != RustOn && kv[1] != RustOff {
			return fmt.Errorf("rust.%s is %q: use %q or %q", kv[0], kv[1], RustOn, RustOff)
		}
	}
	return nil
}

// WritesLimitConstants reports whether limit_constants is "on".
func (c RustConfig) WritesLimitConstants() bool { return c.LimitConstants == RustOn }

// WritesValidateMethods reports whether validate_methods is "on".
func (c RustConfig) WritesValidateMethods() bool { return c.ValidateMethods == RustOn }
