package naming

import "fmt"

// PythonConfig is the [python] table of superschematic.toml: shapes of the
// generated Python types package beyond the core's. Its defaults are the
// core's output. A project whose hand-written Python code another
// compiler's output shaped sets it, so that code runs the same against the
// core's output.
type PythonConfig struct {
	// TaggedUnionDecode is "structural" (default) or "tag": how a model's
	// field that holds a discriminated union picks its member, a union
	// whose members all mark the same field @internalMetadata with
	// distinct values. "structural" reads the field with read_union_field
	// before pydantic does: it takes the member the discriminator names
	// when the payload reads under that member's types, its scalars
	// checked by their validators (D31, amended), as the Go, TypeScript
	// and Rust unions pick it, and builds the member non-strict. "tag"
	// leaves the field to the union's alias, Annotated[Union[...],
	// Field(discriminator=...)]: pydantic takes the member the
	// discriminator names and validates it under the caller's settings,
	// strict, extra and context among them, so the member's own errors
	// are the errors. A union with no discriminator is read by the
	// structural predicate under either value.
	TaggedUnionDecode string `toml:"tagged_union_decode"`

	// VersionField is "on" (default) or "off": whether the model of a
	// @versioned or @optimistic table holds the row version, version_ by
	// the wire name _version, as the Go, TypeScript and Rust types do.
	// "off" leaves the field out, and the typed facade of a version graph
	// then maps no field to the version column. A payload's _version is
	// then an unknown key, which the model's extra='ignore' drops; the
	// model of a @strictJSON table, whose extra='forbid' refuses unknown
	// keys, drops _version before it validates, so the rows the store
	// writes still read. A field the table declares by that name stays.
	VersionField string `toml:"version_field"`
}

// The values of version_field.
const (
	PythonOn  = "on"
	PythonOff = "off"
)

// The values of tagged_union_decode.
const (
	PythonTaggedUnionStructural = "structural"
	PythonTaggedUnionTag        = "tag"
)

func defaultPythonConfig() PythonConfig {
	return PythonConfig{
		TaggedUnionDecode: PythonTaggedUnionStructural,
		VersionField:      PythonOn,
	}
}

// fill gives each empty key its default.
func (c *PythonConfig) fill(d PythonConfig, fill func(dst *string, def string)) {
	fill(&c.TaggedUnionDecode, d.TaggedUnionDecode)
	fill(&c.VersionField, d.VersionField)
}

// check refuses a value the [python] table does not take.
func (c PythonConfig) check() error {
	if c.TaggedUnionDecode != "" && c.TaggedUnionDecode != PythonTaggedUnionStructural && c.TaggedUnionDecode != PythonTaggedUnionTag {
		return fmt.Errorf("python.tagged_union_decode is %q: use %q or %q", c.TaggedUnionDecode, PythonTaggedUnionStructural, PythonTaggedUnionTag)
	}
	if c.VersionField != "" && c.VersionField != PythonOn && c.VersionField != PythonOff {
		return fmt.Errorf("python.version_field is %q: use %q or %q", c.VersionField, PythonOn, PythonOff)
	}
	return nil
}

// WritesVersionField reports whether version_field is "on".
func (c PythonConfig) WritesVersionField() bool { return c.VersionField == PythonOn }

// DecodesTaggedUnionsByTag reports whether tagged_union_decode is "tag".
func (c PythonConfig) DecodesTaggedUnionsByTag() bool {
	return c.TaggedUnionDecode == PythonTaggedUnionTag
}
