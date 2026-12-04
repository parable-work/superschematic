package naming

import "fmt"

// RustConfig is the [rust] table of superschematic.toml: shapes of the
// generated Rust types and env loader beyond the core's. Its defaults are
// the core's output. A project whose hand-written Rust code another compiler's output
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

	// EnvFragmentMacros is "off" (default) or "on". "on" writes, in the
	// Rust env loader (src/config.rs), a macro for each class or trait
	// the @envVars class takes fields from, named impl_ and the base's
	// name in snake case. impl_worker_env!(Config: Trait) implements
	// Trait for Config with one method per field WorkerEnv declares: the
	// method has the field's name in lower case and returns its value. A
	// crate that several services share reads the base's settings through
	// such a trait, which no service implements by hand.
	EnvFragmentMacros string `toml:"env_fragment_macros"`

	// OptionalJSONNull is "value" (default) or "absent": what a generated
	// Rust struct reads JSON null as in an optional single Generic.JSON
	// field, an Option<serde_json::Value>. "value" reads it as
	// Some(Value::Null), apart from an absent key, which is None (D14,
	// amended), and the struct writes it back as null. "absent" reads it
	// as None, as the scalar crate's adapter reads null into an Option,
	// so the struct's writer leaves the key out. The field's type is the
	// same under both, and so is every other shape of Generic.JSON.
	OptionalJSONNull string `toml:"optional_json_null"`

	// TaggedUnionDecode is "structural" (default) or "tag": how a
	// generated discriminated union's Deserialize, and the validators'
	// pick of its member, choose the member. "structural" takes the member
	// the discriminator names when the payload reads under it, its scalars
	// checked by their validators (D31, amended), as the Go, TypeScript and
	// Python unions pick it. "tag" takes the member the discriminator names
	// and decodes it with the member's types, as the member's own
	// Deserialize does; the validators then report the member's errors.
	TaggedUnionDecode string `toml:"tagged_union_decode"`

	// DevCodegenBackend is "llvm" (default) or "cranelift": the default
	// Rust codegen backend for local `superschematic stack dev` builds when
	// neither `--rust-codegen` nor `SUPERSCHEMATIC_RUST_CODEGEN` is set.
	// "cranelift" uses the pinned nightly `rustc_codegen_cranelift` backend
	// in a separate dev target directory; production Dockerfiles and release
	// builds always remain on stable LLVM.
	DevCodegenBackend string `toml:"dev_codegen_backend"`

	// VersionField is "on" (default) or "off": whether the Rust struct of
	// an @versioned or @optimistic table carries the row's version, the
	// field `version` the JSON key `_version` holds, which reads as 0 when
	// absent and is always written. "off" leaves the field out of the
	// struct, its serde, its streaming reader, its validators and the
	// columns a version graph reads into it, so the struct writes no
	// `_version` and reads one as any key it does not declare: it ignores
	// it, and refuses it under @denyUnknownFields or @strictJSON. The
	// repositories' row types (<Type>Row) keep `version`, which the
	// fenced writes read, and HistoryRecord keeps its own `version`.
	VersionField string `toml:"version_field"`
}

// The values of the [rust] keys.
const (
	RustOn  = "on"
	RustOff = "off"
)

// The values of optional_json_null.
const (
	RustOptionalJSONNullValue  = "value"
	RustOptionalJSONNullAbsent = "absent"
)

// The values of tagged_union_decode.
const (
	RustTaggedUnionStructural = "structural"
	RustTaggedUnionTag        = "tag"
)

// The values of dev_codegen_backend.
const (
	RustCodegenLLVM      = "llvm"
	RustCodegenCranelift = "cranelift"
)

func defaultRustConfig() RustConfig {
	return RustConfig{
		LimitConstants:    RustOff,
		ValidateMethods:   RustOff,
		EnvFragmentMacros: RustOff,
		OptionalJSONNull:  RustOptionalJSONNullValue,
		TaggedUnionDecode: RustTaggedUnionStructural,
		DevCodegenBackend: RustCodegenLLVM,
		VersionField:      RustOn,
	}
}

// fill gives each empty key its default.
func (c *RustConfig) fill(d RustConfig, fill func(dst *string, def string)) {
	fill(&c.LimitConstants, d.LimitConstants)
	fill(&c.ValidateMethods, d.ValidateMethods)
	fill(&c.EnvFragmentMacros, d.EnvFragmentMacros)
	fill(&c.OptionalJSONNull, d.OptionalJSONNull)
	fill(&c.TaggedUnionDecode, d.TaggedUnionDecode)
	fill(&c.DevCodegenBackend, d.DevCodegenBackend)
	fill(&c.VersionField, d.VersionField)
}

// check refuses a value the [rust] table does not take.
func (c RustConfig) check() error {
	for _, kv := range [][2]string{{"limit_constants", c.LimitConstants}, {"validate_methods", c.ValidateMethods}, {"env_fragment_macros", c.EnvFragmentMacros}, {"version_field", c.VersionField}} {
		if kv[1] != "" && kv[1] != RustOn && kv[1] != RustOff {
			return fmt.Errorf("rust.%s is %q: use %q or %q", kv[0], kv[1], RustOn, RustOff)
		}
	}
	if c.OptionalJSONNull != "" && c.OptionalJSONNull != RustOptionalJSONNullValue && c.OptionalJSONNull != RustOptionalJSONNullAbsent {
		return fmt.Errorf("rust.optional_json_null is %q: use %q or %q", c.OptionalJSONNull, RustOptionalJSONNullValue, RustOptionalJSONNullAbsent)
	}
	if c.TaggedUnionDecode != "" && c.TaggedUnionDecode != RustTaggedUnionStructural && c.TaggedUnionDecode != RustTaggedUnionTag {
		return fmt.Errorf("rust.tagged_union_decode is %q: use %q or %q", c.TaggedUnionDecode, RustTaggedUnionStructural, RustTaggedUnionTag)
	}
	if c.DevCodegenBackend != "" && c.DevCodegenBackend != RustCodegenLLVM && c.DevCodegenBackend != RustCodegenCranelift {
		return fmt.Errorf("rust.dev_codegen_backend is %q: use %q or %q", c.DevCodegenBackend, RustCodegenLLVM, RustCodegenCranelift)
	}
	return nil
}

// WritesLimitConstants reports whether limit_constants is "on".
func (c RustConfig) WritesLimitConstants() bool { return c.LimitConstants == RustOn }

// WritesValidateMethods reports whether validate_methods is "on".
func (c RustConfig) WritesValidateMethods() bool { return c.ValidateMethods == RustOn }

// WritesEnvFragmentMacros reports whether env_fragment_macros is "on".
func (c RustConfig) WritesEnvFragmentMacros() bool { return c.EnvFragmentMacros == RustOn }

// ReadsOptionalJSONNullAsAbsent reports whether optional_json_null is
// "absent".
func (c RustConfig) ReadsOptionalJSONNullAsAbsent() bool {
	return c.OptionalJSONNull == RustOptionalJSONNullAbsent
}

// WritesVersionField reports whether version_field is "on". A zero
// RustConfig, which no naming file filled, writes the field.
func (c RustConfig) WritesVersionField() bool { return c.VersionField != RustOff }

// UsesCraneliftDevCodegen reports whether dev_codegen_backend is "cranelift".
func (c RustConfig) UsesCraneliftDevCodegen() bool {
	return c.DevCodegenBackend == RustCodegenCranelift
}

// DecodesTaggedUnionsByTag reports whether tagged_union_decode is "tag".
func (c RustConfig) DecodesTaggedUnionsByTag() bool {
	return c.TaggedUnionDecode == RustTaggedUnionTag
}
