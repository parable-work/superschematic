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

	// FiniteBoundedNumbers is "off" (default) or "on": whether a model's
	// validate_all refuses NaN and infinity in a field with a min or max
	// rule. Python's json module reads NaN and Infinity, which the Go and
	// TypeScript decoders refuse, and NaN compares false against either
	// bound. "on" adds the error code "finite", message "must be a finite
	// number", at the field, or at each list entry ([i]) that is not
	// finite, before the field's own rules run.
	FiniteBoundedNumbers string `toml:"finite_bounded_numbers"`

	// RequiredJSONNull is "missing" (default) or "value": what None means in
	// a required field of a Generic.JSON-like scalar that holds any JSON
	// value, not a list or a map of them. "missing" reads None as an absent
	// value, and validate_all reports "required field". "value" reads it as
	// JSON null, a value like any other: validate_all checks it as the
	// scalar's type and reports no required error, and the field's rules
	// run only on a value that is not None.
	RequiredJSONNull string `toml:"required_json_null"`

	// SDKResponseErrors is "sdk" (default) or "reader": what the Python SDK
	// raises when a response value does not read as its output type. "sdk"
	// raises SDKError, "SDK contract error: response <path> is not a valid
	// <type>: <error>", chained from the reader's error. "reader" raises the
	// reader's own error unchanged, pydantic's ValidationError from a
	// model's from_dict_non_strict among them, so a caller can read its
	// error types (extra_forbidden). A response that is not the list the
	// operation answers still raises SDKError.
	SDKResponseErrors string `toml:"sdk_response_errors"`

	// JSONScalarParse is "always" (default) or "declared": which JSON object
	// and array scalars' values (Generic.StringMap, Embedding.Vector, a
	// project's JSON object scalar) the generated wrapper hands the scalar
	// library's parse. "always" hands it every such value as JSON text and
	// decodes the canonical text it returns. "declared" hands it only the
	// value of a scalar whose catalog row declares a parse: another's wrapper
	// reads a string as JSON text and keeps the value as it is, its object
	// keys in their order, and the module does not import that scalar's
	// parse.
	JSONScalarParse string `toml:"json_scalar_parse"`
}

// The values of version_field.
const (
	PythonOn  = "on"
	PythonOff = "off"
)

// The values of required_json_null.
const (
	PythonJSONNullMissing = "missing"
	PythonJSONNullValue   = "value"
)

// The values of json_scalar_parse.
const (
	PythonJSONScalarParseAlways   = "always"
	PythonJSONScalarParseDeclared = "declared"
)

// The values of sdk_response_errors.
const (
	PythonSDKResponseErrorsSDK    = "sdk"
	PythonSDKResponseErrorsReader = "reader"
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

		FiniteBoundedNumbers: PythonOff,
		RequiredJSONNull:     PythonJSONNullMissing,
		SDKResponseErrors:    PythonSDKResponseErrorsSDK,
		JSONScalarParse:      PythonJSONScalarParseAlways,
	}
}

// fill gives each empty key its default.
func (c *PythonConfig) fill(d PythonConfig, fill func(dst *string, def string)) {
	fill(&c.TaggedUnionDecode, d.TaggedUnionDecode)
	fill(&c.VersionField, d.VersionField)
	fill(&c.FiniteBoundedNumbers, d.FiniteBoundedNumbers)
	fill(&c.RequiredJSONNull, d.RequiredJSONNull)
	fill(&c.SDKResponseErrors, d.SDKResponseErrors)
	fill(&c.JSONScalarParse, d.JSONScalarParse)
}

// check refuses a value the [python] table does not take.
func (c PythonConfig) check() error {
	if c.TaggedUnionDecode != "" && c.TaggedUnionDecode != PythonTaggedUnionStructural && c.TaggedUnionDecode != PythonTaggedUnionTag {
		return fmt.Errorf("python.tagged_union_decode is %q: use %q or %q", c.TaggedUnionDecode, PythonTaggedUnionStructural, PythonTaggedUnionTag)
	}
	if c.VersionField != "" && c.VersionField != PythonOn && c.VersionField != PythonOff {
		return fmt.Errorf("python.version_field is %q: use %q or %q", c.VersionField, PythonOn, PythonOff)
	}
	if c.FiniteBoundedNumbers != "" && c.FiniteBoundedNumbers != PythonOn && c.FiniteBoundedNumbers != PythonOff {
		return fmt.Errorf("python.finite_bounded_numbers is %q: use %q or %q", c.FiniteBoundedNumbers, PythonOn, PythonOff)
	}
	if c.RequiredJSONNull != "" && c.RequiredJSONNull != PythonJSONNullMissing && c.RequiredJSONNull != PythonJSONNullValue {
		return fmt.Errorf("python.required_json_null is %q: use %q or %q", c.RequiredJSONNull, PythonJSONNullMissing, PythonJSONNullValue)
	}
	if c.SDKResponseErrors != "" && c.SDKResponseErrors != PythonSDKResponseErrorsSDK && c.SDKResponseErrors != PythonSDKResponseErrorsReader {
		return fmt.Errorf("python.sdk_response_errors is %q: use %q or %q", c.SDKResponseErrors, PythonSDKResponseErrorsSDK, PythonSDKResponseErrorsReader)
	}
	if c.JSONScalarParse != "" && c.JSONScalarParse != PythonJSONScalarParseAlways && c.JSONScalarParse != PythonJSONScalarParseDeclared {
		return fmt.Errorf("python.json_scalar_parse is %q: use %q or %q", c.JSONScalarParse, PythonJSONScalarParseAlways, PythonJSONScalarParseDeclared)
	}
	return nil
}

// WritesVersionField reports whether version_field is "on".
func (c PythonConfig) WritesVersionField() bool { return c.VersionField == PythonOn }

// DecodesTaggedUnionsByTag reports whether tagged_union_decode is "tag".
func (c PythonConfig) DecodesTaggedUnionsByTag() bool {
	return c.TaggedUnionDecode == PythonTaggedUnionTag
}

// ChecksFiniteBoundedNumbers reports whether finite_bounded_numbers is "on".
func (c PythonConfig) ChecksFiniteBoundedNumbers() bool { return c.FiniteBoundedNumbers == PythonOn }

// ReadsRequiredJSONNullAsValue reports whether required_json_null is "value".
func (c PythonConfig) ReadsRequiredJSONNullAsValue() bool {
	return c.RequiredJSONNull == PythonJSONNullValue
}

// RaisesSDKReaderErrors reports whether sdk_response_errors is "reader".
func (c PythonConfig) RaisesSDKReaderErrors() bool {
	return c.SDKResponseErrors == PythonSDKResponseErrorsReader
}

// ParsesDeclaredJSONScalarsOnly reports whether json_scalar_parse is
// "declared".
func (c PythonConfig) ParsesDeclaredJSONScalarsOnly() bool {
	return c.JSONScalarParse == PythonJSONScalarParseDeclared
}
