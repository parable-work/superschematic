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
}

// The values of tagged_union_decode.
const (
	PythonTaggedUnionStructural = "structural"
	PythonTaggedUnionTag        = "tag"
)

func defaultPythonConfig() PythonConfig {
	return PythonConfig{
		TaggedUnionDecode: PythonTaggedUnionStructural,
	}
}

// fill gives each empty key its default.
func (c *PythonConfig) fill(d PythonConfig, fill func(dst *string, def string)) {
	fill(&c.TaggedUnionDecode, d.TaggedUnionDecode)
}

// check refuses a value the [python] table does not take.
func (c PythonConfig) check() error {
	if c.TaggedUnionDecode != "" && c.TaggedUnionDecode != PythonTaggedUnionStructural && c.TaggedUnionDecode != PythonTaggedUnionTag {
		return fmt.Errorf("python.tagged_union_decode is %q: use %q or %q", c.TaggedUnionDecode, PythonTaggedUnionStructural, PythonTaggedUnionTag)
	}
	return nil
}

// DecodesTaggedUnionsByTag reports whether tagged_union_decode is "tag".
func (c PythonConfig) DecodesTaggedUnionsByTag() bool {
	return c.TaggedUnionDecode == PythonTaggedUnionTag
}
