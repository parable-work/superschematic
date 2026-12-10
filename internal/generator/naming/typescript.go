package naming

import (
	"fmt"
	"regexp"
)

// honoVersionRE is the form of a release version: three numbers joined by
// dots.
var honoVersionRE = regexp.MustCompile(`^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$`)

// TypeScriptConfig is the [typescript] table of superschematic.toml: shapes
// of the generated TypeScript packages beyond the core's. Its defaults are
// the core's output. A project whose hand-written TypeScript code another
// compiler's output shaped sets it, so that code compiles against the
// core's output.
type TypeScriptConfig struct {
	// LimitConstants is "off" (default) or "on". "on" writes, after each
	// type in types/types.ts, the constant <Type>Limits: an object with an
	// entry for each field that declares a limit with Validate<T, {...}>,
	// which holds each declared limit at the bound the validator checks:
	// the field's limit merged with its scalar's (D160). It writes the
	// FieldLimits interface the entries satisfy, and a module that aliases
	// a dependency's type aliases its <Type>Limits too. It also writes
	// <Namespace><Operation>ArgumentLimits for each operation whose
	// arguments declare limits, at the bounds the router checks.
	LimitConstants string `toml:"limit_constants"`

	// UnionValidatorModules is "off" (default) or "on". The core writes
	// every union's parser and validators in validators/unions.ts. "on"
	// also writes validators/types/<union>.ts for each union, the union's
	// name in lower case as a type's module is named, which exports the
	// union's functions from validators/unions.ts, and lists it in
	// validators/types/index.ts. An import of a union's functions by the
	// path of a module of its own then resolves.
	UnionValidatorModules string `toml:"union_validator_modules"`

	// EnumTextConstants is "off" (default) or "on" (D165). "on" writes,
	// after a TypeScript enum whose members' comments carry a `title:` or
	// an `action:` line, the constant <Enum>Text: each member's two lines,
	// "" for a line a member lacks. The comments keep the lines. It is the
	// text go.enum_text_methods gives a Go enum as Title() and Action().
	EnumTextConstants string `toml:"enum_text_constants"`

	// SDKOperationPermissions is "off" (default) or "on". "on" writes
	// permissions.ts in a TypeScript SDK, which the package exports as
	// ./permissions: operationPermissions, the permissions each
	// operation's route requires, keyed by its namespace and method, and
	// the OperationName type of its keys. A client reads it to offer a
	// control only when the route would admit the call.
	SDKOperationPermissions string `toml:"sdk_operation_permissions"`

	// SDKDecodeInPlace is "off" (default) or "on": what a TypeScript SDK
	// method returns for a response its types package parses. "off"
	// returns the object parse<Type>FromJSON builds. "on" copies that
	// object's fields onto the payload the client's response interceptor
	// saw (the envelope's data) and returns the payload itself; a list,
	// a map, a list of lists or a page has each element decoded in place
	// in the same way. A consumer that files data under the payload
	// object, such as a WeakMap of each response's Server-Timing, then
	// finds it under the object the method returns.
	SDKDecodeInPlace string `toml:"sdk_decode_in_place"`

	// HonoVersion is the version of Hono the generated TypeScript API
	// package and server name in their package.json, and the API
	// package's README states. Empty (default) is the version the core is
	// checked against. A project whose workspace pins another release
	// names it, so the workspace installs one Hono: two versions of it in
	// one program do not share their types. It is a release version,
	// three numbers joined by dots.
	HonoVersion string `toml:"hono_version"`

	// YAMLPackage is the npm package the parse<Type>Yaml functions of a
	// generated types package read YAML with: "js-yaml" (default) or
	// "yaml". With "js-yaml" each type's validator module imports js-yaml's
	// load, and the package depends on js-yaml. With "yaml" the package
	// writes validators/yaml.ts, a reader over the yaml package whose
	// options give the values js-yaml 4's load gives, each validator
	// module imports that reader, and the package depends on yaml in
	// place of js-yaml and its types. A project whose programs already
	// carry yaml names it, so they install and bundle one YAML library.
	YAMLPackage string `toml:"yaml_package"`

	// TaggedUnionDecode is "structural" (default) or "tag": how a
	// generated discriminated union's parse<Union>FromJSON, validate<Union>
	// and apply<Union>Defaults pick its member. "structural" takes the
	// member the discriminator names when the payload reads under it, its
	// scalars checked by their validators (D31, amended), as the Go, Rust
	// and Python unions pick it. "tag" takes the member the discriminator
	// names and reads it with the member's parse<Member>FromJSON;
	// validate<Union> then reports the member's errors.
	TaggedUnionDecode string `toml:"tagged_union_decode"`

	// UnknownUnionMember is "throw" (default) or "pass_through": what a
	// generated parse<Union>FromJSON does with a value no member reads.
	// "throw" throws ParseError, as the Go and Rust decoders refuse it.
	// "pass_through" returns the value as it is, typed as the union, so a
	// payload holding a member a newer writer added reads; validate<Union>,
	// and the parse<Type>Json that runs it, then refuse the value.
	UnknownUnionMember string `toml:"unknown_union_member"`

	// JSONListNullElements is "refuse" (default) or "keep": what generated
	// TypeScript validators do with a JSON null element in a list of a scalar
	// that holds any JSON value (Generic.JSON[] or Generic.JSON[][]). "refuse"
	// reports null elements as "required", matching every other list. "keep"
	// accepts explicit null elements while still refusing undefined elements,
	// outer null on a required list field, and null elements in any other list.
	JSONListNullElements string `toml:"json_list_null_elements"`
}

// The values of the [typescript] keys.
const (
	TypeScriptOn  = "on"
	TypeScriptOff = "off"

	TypeScriptYAMLPackageJSYAML = "js-yaml"
	TypeScriptYAMLPackageYAML   = "yaml"

	TypeScriptTaggedUnionStructural = "structural"
	TypeScriptTaggedUnionTag        = "tag"

	TypeScriptUnknownUnionMemberThrow       = "throw"
	TypeScriptUnknownUnionMemberPassThrough = "pass_through"

	TypeScriptJSONListNullRefuse = "refuse"
	TypeScriptJSONListNullKeep   = "keep"
)

func defaultTypeScriptConfig() TypeScriptConfig {
	return TypeScriptConfig{
		LimitConstants:          TypeScriptOff,
		UnionValidatorModules:   TypeScriptOff,
		EnumTextConstants:       TypeScriptOff,
		SDKOperationPermissions: TypeScriptOff,
		SDKDecodeInPlace:        TypeScriptOff,
		YAMLPackage:             TypeScriptYAMLPackageJSYAML,
		TaggedUnionDecode:       TypeScriptTaggedUnionStructural,
		UnknownUnionMember:      TypeScriptUnknownUnionMemberThrow,
		JSONListNullElements:    TypeScriptJSONListNullRefuse,
	}
}

// fill gives each empty key its default.
func (c *TypeScriptConfig) fill(d TypeScriptConfig, fill func(dst *string, def string)) {
	fill(&c.LimitConstants, d.LimitConstants)
	fill(&c.UnionValidatorModules, d.UnionValidatorModules)
	fill(&c.EnumTextConstants, d.EnumTextConstants)
	fill(&c.SDKOperationPermissions, d.SDKOperationPermissions)
	fill(&c.SDKDecodeInPlace, d.SDKDecodeInPlace)
	fill(&c.YAMLPackage, d.YAMLPackage)
	fill(&c.TaggedUnionDecode, d.TaggedUnionDecode)
	fill(&c.UnknownUnionMember, d.UnknownUnionMember)
	fill(&c.JSONListNullElements, d.JSONListNullElements)
}

// check refuses a value the [typescript] table does not take.
func (c TypeScriptConfig) check() error {
	for _, kv := range [][2]string{
		{"limit_constants", c.LimitConstants},
		{"union_validator_modules", c.UnionValidatorModules},
		{"enum_text_constants", c.EnumTextConstants},
		{"sdk_operation_permissions", c.SDKOperationPermissions},
		{"sdk_decode_in_place", c.SDKDecodeInPlace},
	} {
		if kv[1] != "" && kv[1] != TypeScriptOn && kv[1] != TypeScriptOff {
			return fmt.Errorf("typescript.%s is %q: use %q or %q", kv[0], kv[1], TypeScriptOn, TypeScriptOff)
		}
	}
	if c.HonoVersion != "" && !honoVersionRE.MatchString(c.HonoVersion) {
		return fmt.Errorf("typescript.hono_version is %q: use a release version, three numbers joined by dots such as 4.13.8, or leave it out", c.HonoVersion)
	}
	if c.YAMLPackage != "" && c.YAMLPackage != TypeScriptYAMLPackageJSYAML && c.YAMLPackage != TypeScriptYAMLPackageYAML {
		return fmt.Errorf("typescript.yaml_package is %q: use %q or %q", c.YAMLPackage, TypeScriptYAMLPackageJSYAML, TypeScriptYAMLPackageYAML)
	}
	if c.TaggedUnionDecode != "" && c.TaggedUnionDecode != TypeScriptTaggedUnionStructural && c.TaggedUnionDecode != TypeScriptTaggedUnionTag {
		return fmt.Errorf("typescript.tagged_union_decode is %q: use %q or %q", c.TaggedUnionDecode, TypeScriptTaggedUnionStructural, TypeScriptTaggedUnionTag)
	}
	if c.UnknownUnionMember != "" && c.UnknownUnionMember != TypeScriptUnknownUnionMemberThrow && c.UnknownUnionMember != TypeScriptUnknownUnionMemberPassThrough {
		return fmt.Errorf("typescript.unknown_union_member is %q: use %q or %q", c.UnknownUnionMember, TypeScriptUnknownUnionMemberThrow, TypeScriptUnknownUnionMemberPassThrough)
	}
	if c.JSONListNullElements != "" && c.JSONListNullElements != TypeScriptJSONListNullRefuse && c.JSONListNullElements != TypeScriptJSONListNullKeep {
		return fmt.Errorf("typescript.json_list_null_elements is %q: use %q or %q", c.JSONListNullElements, TypeScriptJSONListNullRefuse, TypeScriptJSONListNullKeep)
	}
	return nil
}

// WritesLimitConstants reports whether limit_constants is "on".
func (c TypeScriptConfig) WritesLimitConstants() bool { return c.LimitConstants == TypeScriptOn }

// WritesUnionValidatorModules reports whether union_validator_modules is
// "on".
func (c TypeScriptConfig) WritesUnionValidatorModules() bool {
	return c.UnionValidatorModules == TypeScriptOn
}

// WritesEnumTextConstants reports whether enum_text_constants is "on".
func (c TypeScriptConfig) WritesEnumTextConstants() bool { return c.EnumTextConstants == TypeScriptOn }

// WritesSDKOperationPermissions reports whether sdk_operation_permissions
// is "on".
func (c TypeScriptConfig) WritesSDKOperationPermissions() bool {
	return c.SDKOperationPermissions == TypeScriptOn
}

// DecodesSDKResponsesInPlace reports whether sdk_decode_in_place is "on".
func (c TypeScriptConfig) DecodesSDKResponsesInPlace() bool {
	return c.SDKDecodeInPlace == TypeScriptOn
}

// HonoVersionOr returns hono_version, or pinned, the version the core is
// checked against, when the key is empty.
func (c TypeScriptConfig) HonoVersionOr(pinned string) string {
	if c.HonoVersion != "" {
		return c.HonoVersion
	}
	return pinned
}

// WritesYAMLModule reports whether yaml_package is "yaml": the types
// package then writes validators/yaml.ts and reads YAML through it.
func (c TypeScriptConfig) WritesYAMLModule() bool {
	return c.YAMLPackage == TypeScriptYAMLPackageYAML
}

// DecodesTaggedUnionsByTag reports whether tagged_union_decode is "tag".
func (c TypeScriptConfig) DecodesTaggedUnionsByTag() bool {
	return c.TaggedUnionDecode == TypeScriptTaggedUnionTag
}

// PassesUnknownUnionMembersThrough reports whether unknown_union_member is
// "pass_through".
func (c TypeScriptConfig) PassesUnknownUnionMembersThrough() bool {
	return c.UnknownUnionMember == TypeScriptUnknownUnionMemberPassThrough
}

// KeepsNullJSONListElements reports whether json_list_null_elements is "keep".
func (c TypeScriptConfig) KeepsNullJSONListElements() bool {
	return c.JSONListNullElements == TypeScriptJSONListNullKeep
}
