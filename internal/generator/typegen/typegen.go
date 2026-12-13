// Package typegen generates the Go type library for a schema: scalar
// aliases onto superscalar, enums, structs with validators and JSON/YAML
// codecs, and discriminated-union wrappers.
//
// This is the v2 port of the v1 typegen generator onto the refactored Schema
// IR: types are selected by TypeDef.Role instead of the Object/Input split,
// inherited fields arrive pre-flattened, imported definitions come from the
// schema's named imports plus the loaded dependency schemas, and node
// comments become doc comments.
package typegen

import (
	"embed"
	"encoding/json"
	"fmt"
	"maps"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/behaviortypes"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/goutil"
	"github.com/parable-work/superschematic/internal/generator/graphdesc"
	"github.com/parable-work/superschematic/internal/generator/identitydesc"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

//go:embed templates/*.tmpl
var templatesFS embed.FS

// localObjectRoles are the type roles emitted as plain (non-input) structs.
var localObjectRoles = []ir.Role{ir.RoleDBTable, ir.RoleAPIView, ir.RoleEmbeddedStruct}

// ScalarInfo holds information about a scalar type (Go-specific wrapper):
// the scalar as codegen extracts it, and what the Go generator reads off
// it.
type ScalarInfo struct {
	codegen.ScalarInfo

	// GoType is the scalar's Go type: its TargetType, except that a
	// UUID-like scalar of uuid.UUID whose symbol is not UUID is this
	// module's UUID.
	GoType string

	// Doc is the scalar's description and its comment, as a doc comment
	// gives them (codegen.DocText).
	Doc string

	// ParseTarget is the superscalar function the generated Parse alias binds
	// to (e.g. "ParseIdentityUUID", "ParseUUID"). Empty means no Parse alias
	// is emitted for this scalar.
	ParseTarget string

	// ParseAsInt64 means the superscalar parse target returns a canonical string
	// that must be parsed into this module's int64-backed scalar alias.
	ParseAsInt64 bool

	// ParseAsFloat64 means the superscalar parse target returns a
	// canonical string that must be parsed into this module's
	// float64-backed scalar alias, such as Generic.Probability.
	ParseAsFloat64 bool

	// ParseCanonical means the parse target reads the scalar core's
	// canonical text of the input, not the input: superscalar's
	// ParseDuration reads the text with Go's duration parser, which refuses
	// text the core trims and rounds a fraction of a nanosecond down where
	// the core rounds it to the nearest.
	ParseCanonical bool

	// ParseAsJSON means the superscalar parse target returns canonical JSON
	// text that must be decoded into this module's scalar alias (a map or
	// other JSON-like Go type): a JSON-shaped custom-parse scalar, and every
	// JSON object or array scalar (Embedding.Vector's []float32).
	ParseAsJSON bool
}

// FieldInfo holds information about a struct field (Go-specific wrapper).
// The schema field name is the JSON name; there are no custom JSON tags.
type FieldInfo struct {
	Name     string
	GoName   string
	Type     string
	GoType   string
	Required bool
	// RequiredNull marks a field present with null and nothing else (D130):
	// its GoType is RequiredNull, and the decoder refuses its absence.
	RequiredNull     bool
	InternalMetadata bool
	IsInput          bool
	UsesWrapper      bool
	Secret           bool
	IsArray          bool
	IsMap            bool
	IsScalar         bool
	IsUnion          bool
	Doc              string
	ScalarInfo       *ScalarInfo
	Validations      []codegen.ValidationRule

	// Digits are the field's digit rules (D84), which Validate checks on
	// each value after the field's other checks; nil without any.
	Digits *codegen.DigitRules

	// ScalarRules are the rules copied from the field's scalar type (its
	// lengths, pattern and range) when Validate hands the field's values to
	// the scalar. validate<Symbol>Value checks them there and reports a
	// failure by their name, so they are not in Validations as well.
	ScalarRules []codegen.ValidationRule

	// IsArrayOfArrays marks T[][]; IsArray is then true too. GoType is
	// [][]T, or InputField[[][]T] for an optional input field. An inner list
	// is never null, so Validate rejects a nil inner slice, and list bounds
	// apply to the outer list.
	IsArrayOfArrays bool

	// HasDefault is true when a @default was declared on the field and a Go
	// literal could be produced for it.
	HasDefault bool

	// DefaultLiteral is the Go expression used to initialize the field with
	// its declared default value. Only populated when HasDefault is true.
	DefaultLiteral string

	// KeepsZeroValue drops omitempty from an optional bool whose default is
	// true: an omitted false would decode back as true.
	KeepsZeroValue bool

	// OmitsUnsetEnum gives a required enum field omitzero (D202): a value
	// that was never set, the Go zero value "", is left out of the JSON, as
	// no reader takes "" for a member. It decodes back as "", and Validate
	// reports the field as required. go.required_enum_omitzero = "off"
	// leaves it false: the tag has no option, "" is written as "", and the
	// enum's UnmarshalJSON reads "" as the unset value.
	OmitsUnsetEnum bool

	// WriteNull writes the optional field's no-value as null (@writeNull):
	// its tag has neither omitempty nor omitzero, its Go type has a nil
	// under either go.optional_zero, and MarshalJSON keeps a nil list nil.
	WriteNull bool

	// OmitEmpty leaves the required list or map out when it is empty
	// (@omitEmpty): its tag has omitempty.
	OmitEmpty bool

	// LimitConsts are the constants of the limits the field declares with
	// Validate<>, written with go.limit_constants = "on" (D160).
	LimitConsts []LimitConst

	// Variant is set on a field of a variant union (D149): UnmarshalJSON
	// decodes its value as the member its sibling names, and Validate
	// reports "variant" when the value is not that member.
	Variant *GoVariant

	// UncheckedJSONScalar is set on a field of a JSON-like scalar under
	// go.validate_json_scalars = "off" (applyGoKeys): no validator of the
	// scalar checks its values, at decode or in Validate.
	UncheckedJSONScalar bool

	// NoDecodeState is go.decode_state_fields = "off" (applyGoKeys): the
	// field's type records nothing at decode for Validate.
	NoDecodeState bool

	// ScalarErrors is set on a field with scalar rules under
	// go.scalar_errors = "core" or "both" (applyGoKeys), to that value: its
	// validate<Symbol>Value reports the scalar library's errors whenever the
	// library refuses the value, alone ("core") or followed by every rule
	// error ("both"). It is empty under "rule".
	ScalarErrors string

	// KeepsNullJSONElements is set on a list of a scalar that holds any JSON
	// value under go.json_list_null_elements = "keep" (applyGoKeys):
	// UnmarshalJSON decodes a null element as the JSON null token.
	KeepsNullJSONElements bool

	// ZeroesNullElements is set on a list under go.list_null_elements =
	// "zero" (applyGoKeys): UnmarshalJSON leaves a null element to
	// encoding/json, which decodes it as the element type's zero value.
	ZeroesNullElements bool

	// ReadsJSONNullAsAbsent is set on an optional single Generic.JSON
	// pointer under go.optional_json_null = "absent" (applyGoKeys):
	// UnmarshalJSON leaves it nil for JSON null.
	ReadsJSONNullAsAbsent bool
}

// GoVariant is a variant field as UnmarshalJSON and Validate read it
// (codegen.VariantField): its sibling's JSON key, and Go expressions over
// t, the type's receiver, for whether the sibling holds a value and for
// that value as a string.
type GoVariant struct {
	ByKey     string
	ByPresent string
	ByValue   string
}

// ArrayDepth is 0 for T, 1 for T[] and 2 for T[][].
func (f FieldInfo) ArrayDepth() int {
	return ir.TypeRef{IsArray: f.IsArray, IsArrayOfArrays: f.IsArrayOfArrays}.ArrayDepth()
}

// TypeInfo holds information about a complex type.
type TypeInfo struct {
	Name        string
	Owner       string
	Role        ir.Role
	Doc         string
	Fields      []FieldInfo
	IsInput     bool
	IsJsonField bool
	StrictJSON  bool
	// AllowUnknownFields is @allowUnknownFields (D87): UnmarshalJSON drops
	// each key the type does not declare, as spelled, before it decodes.
	AllowUnknownFields bool
	// OpenAPISchemaJSON is the quoted standalone OpenAPI schema of a
	// @strictJSON type in a General schema; the template emits a
	// <Type>OpenAPISchema() accessor for it. Empty emits none.
	OpenAPISchemaJSON string

	// HasDefaults is true when at least one field on this type has a usable
	// DefaultLiteral. Templates use this flag to decide whether to emit a
	// New<Type>() constructor and a defaults-aware UnmarshalJSON.
	HasDefaults bool

	// NoDecodeState is go.decode_state_fields = "off" (applyGoKeys): the
	// struct has exported fields only, and UnmarshalJSON records nothing
	// for Validate.
	NoDecodeState bool

	// RequiredKeys are the JSON keys of the fields the schema requires and
	// gives no @default, in field order: what the method
	// go.required_keys_method names returns. Nil when the key is empty.
	RequiredKeys []string
}

// HasVariantFields reports whether any field on t has a variant union type
// (D149).
func (t TypeInfo) HasVariantFields() bool {
	for _, f := range t.Fields {
		if f.Variant != nil {
			return true
		}
	}
	return false
}

// VariantFieldList returns t's variant fields in field order (D149).
func (t TypeInfo) VariantFieldList() []FieldInfo {
	var out []FieldInfo
	for _, f := range t.Fields {
		if f.Variant != nil {
			out = append(out, f)
		}
	}
	return out
}

// UnionInfo holds information about a union type.
type UnionInfo struct {
	Name          string
	Doc           string
	Types         []string
	Discriminator string
	Members       []UnionMemberInfo

	// DispatchByDiscriminator is true when the wrapper unmarshaler can pick
	// the correct member type by looking up Discriminator in the payload and
	// matching its value against each member's DiscriminatorValue. Requires
	// a non-empty Discriminator and a non-empty DiscriminatorValue on every
	// member. Otherwise the generated wrapper falls back to shape-based
	// dispatch over each member's Fields and Tags.
	DispatchByDiscriminator bool

	// By and Arms make the union a variant union (D149): its wrapper's
	// UnmarshalVariantJSON decodes the member a sibling's value names, and
	// HoldsArm reports whether it holds that member.
	By   string
	Arms []codegen.UnionArmIndex
}

// StrayType is the unexported member type a variant union's wrapper decodes
// a payload into while its sibling names no member (D149).
func (u UnionInfo) StrayType() string { return "stray" + u.Name }

// ArmCondition is the Go condition, over a string named by, that by names
// member: by == "verify" || by == "check".
func (u UnionInfo) ArmCondition(member string) string {
	var terms []string
	for _, arm := range u.Arms {
		if arm.Type == member {
			terms = append(terms, "by == "+strconv.Quote(arm.Value))
		}
	}
	if len(terms) == 0 {
		return "false"
	}
	return strings.Join(terms, " || ")
}

// UnionMemberInfo carries per-member metadata used by the unions template.
type UnionMemberInfo struct {
	Name               string
	DiscriminatorValue string

	// Fields and Tags are set only for shape-dispatched unions; see
	// annotateShapeDispatch. Fields lists the member's JSON field names.
	Fields []string
	Tags   []codegen.UnionTag
}

// TypePairField describes how to convert one field from input to output type.
type TypePairField struct {
	GoName          string
	InputGoType     string
	GoType          string
	Required        bool
	UsesWrapper     bool
	IsArray         bool
	IsArrayOfArrays bool
	IsMap           bool
	IsScalar        bool
	IsPaired        bool
	PairedTypeName  string

	// TakesAddress is set when the output field is a pointer to the input
	// wrapper's value type, such as InputField[bool] to *bool.
	TakesAddress bool

	// KeepsZeroValue and DefaultLiteral come from the output field: an unset
	// or null input converts to the declared default, since the output field
	// serializes its zero value.
	KeepsZeroValue bool
	DefaultLiteral string

	// KeepsJSONNull is set when the output field is an optional
	// Generic.JSON pointer (KeptNullJSONFields): a null input converts to
	// the JSON null token, apart from an unset one.
	KeepsJSONNull bool
}

// TypePair describes a matched input/output type pair for ToType() generation.
type TypePair struct {
	InputName  string
	OutputName string
	Fields     []TypePairField
}

// ImportedEnumInfo holds alias metadata for enums owned by a dependency module.
type ImportedEnumInfo struct {
	Name        string
	Doc         string
	ImportAlias string
	Values      []codegen.EnumValueInfo
}

// ImportedTypeInfo holds alias metadata for object/input types owned by a
// dependency module.
type ImportedTypeInfo struct {
	Name        string
	Doc         string
	ImportAlias string
	IsInput     bool
	// LimitConsts name the dependency's limit constants of the type, which
	// the module aliases beside it (go.limit_constants = "on", D160).
	LimitConsts []string
}

// ImportedUnionInfo holds alias metadata for unions owned by a dependency module.
type ImportedUnionInfo struct {
	Name        string
	Doc         string
	ImportAlias string
}

// ModuleImport describes a Go import required by dependency aliases.
type ModuleImport struct {
	Alias string
	Path  string
}

// ModuleDependencyReplace holds a go.mod replace directive for a sibling type module.
type ModuleDependencyReplace struct {
	Module  string
	RelPath string
}

// EnumInfo is the enum data consumed by the enums template, with doc text
// resolved from description-or-comment.
type EnumInfo struct {
	Name   string
	Doc    string
	Values []codegen.EnumValueInfo
	// TextMethods writes Title() and Action(), the `title:` and `action:`
	// lines of each member's comment: go.enum_text_methods = "on" and a
	// member with such a line (D165).
	TextMethods bool
}

// ModuleOutput contains all generated code for a types module.
type ModuleOutput struct {
	// UnionReads is the structural predicate the unions pick their members
	// by (D31, amended), nil without a union.
	UnionReads *UnionReads

	PackageName              string
	SchemaName               string
	ModulePath               string
	Scalars                  []ScalarInfo
	Types                    []TypeInfo
	Unions                   []UnionInfo
	Enums                    []EnumInfo
	ImportedEnums            []ImportedEnumInfo
	ImportedTypes            []ImportedTypeInfo
	ImportedUnions           []ImportedUnionInfo
	Imports                  []ModuleImport
	ModuleDependencies       []string
	ModuleDependencyReplaces []ModuleDependencyReplace
	TypePairs                []TypePair
	CompositeDefaults        []CompositeDefaultInfo
	HasInputFieldWrappers    bool
	// HasRequiredNull declares the RequiredNull type (D130).
	HasRequiredNull          bool
	HasVersionedTypes        bool
	HasShapeDispatchedUnions bool
	HasInt64ScalarParsers    bool
	HasFloat64ScalarParsers  bool
	HasJSONScalarParsers     bool

	// IndirectModuleDependencies are the Go types modules this module
	// reaches only through the modules it imports (Options.ModuleClosure
	// without ModuleDependencies), required as indirect.
	IndirectModuleDependencies []string

	// Naming supplies the scalar and schema-ir module paths the templates
	// import and require.
	Naming               naming.Naming
	Timestamp            string
	ScalarLibReplacePath string
	SchemaIRReplacePath  string

	// Pins are the runtime modules go.mod takes from the module proxy, at
	// the release that generates it (SetReleasePins).
	Pins naming.Pins

	// VersionGraphs are the descriptors of the schema's version graphs
	// (D17), written as versiongraph/<name>.json beside the types.
	VersionGraphs []DescriptorFile

	// Identity is the schema's identity descriptor (D50), written as
	// identity/<schema>.json beside the types and as the constant
	// IdentityDescriptor in identity.go. Nil when the schema has no User
	// table.
	Identity *DescriptorFile

	// Behaviors are the types that compose behaviors, each with its
	// <T>Behaviors and the structs and enums its behaviors' fields hold
	// (D58), written as behaviors.go. Nil when no type composes one.
	Behaviors []behaviortypes.Type

	// StateEnums are the enums of the owned fields of DB tables that their
	// behaviors narrow to states (D104): a field-anchored Workflow's, a
	// Reconcile's observed state, a Pool member's availability. behaviors.go
	// writes them when there are any.
	StateEnums []behaviortypes.Enum

	// StateMachines are the schema's @stateMachine declarations (D118),
	// each with the terminal states and the moves its helpers in
	// state_machines.go answer by. Nil when no type declares one.
	StateMachines []StateMachineInfo

	// ProjectionCapture is what projection_capture.go writes (D168), nil
	// when the naming file's [go.projection_capture] table is off or
	// selects no view.
	ProjectionCapture *ProjectionCaptureInfo

	// ArgumentLimits are the limit constants of the schema's own operation
	// arguments, which argument_limits.go writes with go.limit_constants =
	// "on" (D160). Nil with the option off.
	ArgumentLimits []ArgumentLimitInfo
}

// DescriptorFile is one descriptor document written beside the types.
type DescriptorFile struct {
	// FileName is the file's stem: a version graph's snake_case name, or
	// the schema's name for the identity descriptor.
	FileName string
	// JSON is the descriptor document.
	JSON []byte
}

// Text is the descriptor as a Go constant holds it: the document without
// its trailing newline.
func (d *DescriptorFile) Text() string {
	return strings.TrimSuffix(string(d.JSON), "\n")
}

// GoLiteral is Text as a Go string literal: a raw string, with each
// backquote the text holds, which a raw string cannot, spliced in as an
// interpreted string.
func (d *DescriptorFile) GoLiteral() string {
	return goutil.RawString(d.Text())
}

// CompositeDefaultInfo is one generated fresh-value accessor.
type CompositeDefaultInfo struct {
	AccessorName string
	Type         string
	JSONLiteral  string
}

// Options configures Go type generation.
type Options struct {
	// SchemaName is the service name (e.g. "web-db").
	SchemaName string

	// ModulePath is the Go module path for the generated module.
	ModulePath string

	// PackageName is the Go package name (defaults to "types").
	PackageName string

	// Dependencies maps dependency service names to their loaded schemas,
	// used to classify imported symbols (enum vs type vs union vs scalar).
	Dependencies map[string]*ir.Schema

	// DependencyModules maps dependency service names to their generated Go
	// module paths.
	DependencyModules map[string]string

	// ModuleClosure lists the Go types modules this module imports,
	// directly or through one another (the dispatch layer walks the
	// dependency schemas for it). go.mod requires and replaces each: Go
	// takes neither from a dependency's go.mod.
	ModuleClosure []string

	// Naming supplies the scalar and schema-ir module paths go.mod requires.
	// Empty fields fall back to naming.Default().
	Naming naming.Naming

	// Registry declares the behaviors the schema's types compose, whose
	// fields behaviors.go types; a schema that composes none needs none.
	Registry *registry.Registry

	// Projections are the schema's @projection views as its create.sql
	// renders them (sqlgen.Generate with the build's SQL options, so each
	// reads the tables it does). The naming file's [go.projection_capture]
	// table selects among them (D168); it is off by default, and nil
	// selects none.
	Projections []sqlgen.ProjectionView

	// Clock stamps the generated output.
	Clock codegen.Clock
}

// Generate generates Go types from a v2 IR schema.
func Generate(schema *ir.Schema, opts Options) (*ModuleOutput, error) {
	if opts.Clock == nil {
		opts.Clock = codegen.DefaultClock()
	}
	opts.Naming = opts.Naming.OrDefault()

	output := &ModuleOutput{
		PackageName: "types",
		SchemaName:  opts.SchemaName,
		ModulePath:  opts.ModulePath,
		Naming:      opts.Naming,
		Timestamp:   opts.Clock.RFC3339(),
	}
	if opts.PackageName != "" {
		output.PackageName = opts.PackageName
	}

	extraction := codegen.ExtractionConfig{
		Language:        "go",
		PrimitiveMapper: inferGoType,
		FieldTypeMapper: fieldTypeMapperGo,
		FieldNameMapper: codegen.ToPascalCase,
	}

	codegenScalars := codegen.ExtractScalars(schema, extraction)
	output.Scalars = convertScalars(codegenScalars)
	for _, scalar := range output.Scalars {
		if scalar.ParseAsInt64 {
			output.HasInt64ScalarParsers = true
		}
		if scalar.ParseAsFloat64 {
			output.HasFloat64ScalarParsers = true
		}
		// A JSON scalar without a Parse function (no ParseTarget) calls no
		// json function, so it needs no encoding/json import.
		if scalar.ParseAsJSON && scalar.ParseTarget != "" {
			output.HasJSONScalarParsers = true
		}
	}

	imported, err := resolveImports(schema, opts)
	if err != nil {
		return nil, err
	}
	output.ImportedEnums = imported.enums
	output.ImportedTypes = imported.types
	output.ImportedUnions = imported.unions
	output.Imports = imported.imports
	output.ModuleDependencies = imported.moduleDependencies(opts.ModulePath)
	output.IndirectModuleDependencies = goutil.UniqueModules(append([]string{opts.ModulePath}, output.ModuleDependencies...), opts.ModuleClosure)
	// Go does not inherit replace directives from a dependency's go.mod.
	// Replace every declared schema dependency and every module this one
	// reaches through another generated types module.
	output.ModuleDependencyReplaces = moduleDependencyReplaces(
		allDependencyModulePaths(opts.ModulePath, slices.Concat(output.ModuleDependencies, output.IndirectModuleDependencies), opts.DependencyModules),
	)

	output.Enums = convertEnums(codegen.ExtractEnums(schema), opts.Naming.Go.WritesEnumTextMethods())

	output.Unions = convertUnions(codegen.ExtractUnions(schema))
	for _, def := range codegen.ExtractCompositeDefaults(schema) {
		output.CompositeDefaults = append(output.CompositeDefaults, CompositeDefaultInfo{
			AccessorName: "Default" + codegen.ToPascalCase(def.Name),
			Type:         def.Type,
			JSONLiteral:  strconv.Quote(def.CanonicalJSON),
		})
	}

	enumLookup := buildEnumLookup(output.Enums, output.ImportedEnums)

	objectTypes := codegen.ExtractTypes(schema, codegenScalars, extraction, localObjectRoles...)
	objectTypes = codegen.AddVersionFields(objectTypes, extraction)
	inputTypes := codegen.ExtractTypes(schema, codegenScalars, extraction, ir.RoleAPIInput)

	importAliases := importAliasReplacements(output.Imports)
	unionNames := knownUnionNames(output.Unions, output.ImportedUnions)
	shapes := codegen.GoOptionalShapes{KeepZero: opts.Naming.Go.KeepsOptionalZero()}
	omitUnsetEnums := opts.Naming.Go.OmitsUnsetRequiredEnums()
	output.Types = convertTypes(objectTypes, output.Scalars, false, enumLookup, importAliases, unionNames, shapes, omitUnsetEnums)
	output.Types = append(output.Types, convertTypes(inputTypes, output.Scalars, true, enumLookup, importAliases, unionNames, shapes, omitUnsetEnums)...)
	applyGoKeys(output.Types, opts.Naming.Go)
	if output.Behaviors, err = behaviortypes.Build(schema, opts.Registry); err != nil {
		return nil, err
	}
	stateFields, err := buildStateEnums(schema, opts.Registry, output)
	if err != nil {
		return nil, err
	}
	for i := range output.Types {
		fields := stateFields[output.Types[i].Name]
		if len(fields) == 0 {
			continue
		}
		for j := range output.Types[i].Fields {
			enumName := fields[output.Types[i].Fields[j].Name]
			if enumName == "" {
				continue
			}
			// An optional field is a pointer to its enum, as an optional
			// field of any enum is, which the ORM scans it as.
			if !output.Types[i].Fields[j].Required || strings.HasPrefix(output.Types[i].Fields[j].GoType, "*") {
				enumName = "*" + enumName
			}
			output.Types[i].Fields[j].GoType = enumName
		}
	}
	if err := annotateVariantFields(output.Types, schema, opts.Dependencies); err != nil {
		return nil, err
	}
	if opts.Naming.Go.WritesLimitConstants() {
		setLimitConsts(output.Types[:len(objectTypes)], objectTypes)
		setLimitConsts(output.Types[len(objectTypes):], inputTypes)
		output.ArgumentLimits = argumentLimitInfos(codegen.ExtractArgumentLimits(schema))
		if err := checkLimitConstNames(output); err != nil {
			return nil, err
		}
	}
	// A strict General type is a closed payload contract; give it its
	// standalone OpenAPI schema so a Go program can hand the contract to a
	// consumer that validates or documents it.
	if schema.Kind == ir.SchemaKindGeneral {
		for i := range output.Types {
			if !output.Types[i].StrictJSON {
				continue
			}
			openAPISchema, err := apigen.TypeOpenAPISchema(output.Types[i].Name, schema, opts.Dependencies)
			if err != nil {
				return nil, err
			}
			encoded, err := json.Marshal(openAPISchema)
			if err != nil {
				return nil, fmt.Errorf("encode OpenAPI schema for %s: %w", output.Types[i].Name, err)
			}
			output.Types[i].OpenAPISchemaJSON = strconv.Quote(string(encoded))
		}
	}
	output.TypePairs = buildTypePairs(output.Types, output.ImportedTypes)
	if opts.Naming.Go.WritesRequiredKeysMethod() {
		setRequiredKeys(output.Types[:len(objectTypes)], objectTypes)
		setRequiredKeys(output.Types[len(objectTypes):], inputTypes)
		if err := checkRequiredKeysMethod(output, opts.Naming.Go.RequiredKeysMethod); err != nil {
			return nil, err
		}
	}
	output.HasShapeDispatchedUnions, err = annotateShapeDispatch(output.Unions, append(append([]codegen.TypeInfo{}, objectTypes...), inputTypes...), enumLookup)
	if err != nil {
		return nil, err
	}
	if len(output.Unions) > 0 {
		model, err := codegen.BuildReadModel(schema, opts.Dependencies)
		if err != nil {
			return nil, err
		}
		output.UnionReads = buildUnionReads(model, output)
	}

	graphs, err := graphdesc.Graphs(schema)
	if err != nil {
		return nil, err
	}
	for _, graph := range graphs {
		descriptor, err := graph.Descriptor.JSON()
		if err != nil {
			return nil, err
		}
		output.VersionGraphs = append(output.VersionGraphs, DescriptorFile{FileName: graph.FileName, JSON: descriptor})
	}
	identity, ok, err := identitydesc.Describe(schema)
	if err != nil {
		return nil, err
	}
	if ok {
		descriptor, err := identity.JSON()
		if err != nil {
			return nil, err
		}
		name := opts.SchemaName
		if name == "" {
			name = schema.Name
		}
		output.Identity = &DescriptorFile{FileName: name, JSON: descriptor}
	}

	output.HasVersionedTypes = codegen.HasHistoryTypes(objectTypes)
	for _, typeInfo := range output.Types {
		for _, field := range typeInfo.Fields {
			if field.UsesWrapper {
				output.HasInputFieldWrappers = true
			}
			if field.RequiredNull {
				output.HasRequiredNull = true
			}
		}
	}

	if output.StateMachines, err = buildStateMachines(schema, opts.Dependencies, output); err != nil {
		return nil, err
	}
	output.ProjectionCapture = buildProjectionCapture(opts.Naming.Go.ProjectionCapture, opts.Projections)
	if err := checkProjectionCaptureNames(output); err != nil {
		return nil, err
	}

	return output, nil
}

// IsEmpty reports whether the module has nothing to emit.
func (o *ModuleOutput) IsEmpty() bool {
	return len(o.Scalars) == 0 && len(o.Types) == 0 && len(o.Unions) == 0 &&
		len(o.Enums) == 0 && len(o.ImportedEnums) == 0 && len(o.ImportedTypes) == 0 &&
		len(o.ImportedUnions) == 0
}

// SetReplacePaths sets the go.mod replace directive paths for the scalar
// library and the schema IR relative to the output directory where the
// generated module will live. An unset path emits no directive.
func SetReplacePaths(output *ModuleOutput, paths naming.LocalPaths, outputDir string) error {
	var err error
	if output.ScalarLibReplacePath, err = naming.RelPath(outputDir, paths.ScalarGo); err != nil {
		return fmt.Errorf("scalar library replace path: %w", err)
	}
	if output.SchemaIRReplacePath, err = naming.RelPath(outputDir, paths.SchemaIR); err != nil {
		return fmt.Errorf("schema-ir replace path: %w", err)
	}
	return nil
}

// SetReleasePins keeps the pins (naming.Naming.ReleasePins) of the runtime
// modules the types module reaches: the scalar library and the schema IR.
// go.mod requires each pinned module at its pin and replaces every version
// of it with that pin.
func SetReleasePins(output *ModuleOutput, pins naming.Pins) {
	output.Pins = pins.Of(output.Naming.ScalarGoModule, output.Naming.SchemaIRGoModule)
}

// fieldTypeMapperGo maps IR type references to Go types.
func fieldTypeMapperGo(typeName string, arrayDepth int, isMap bool, isRequired bool, scalarMap codegen.ScalarMap) string {
	valueType := fieldValueTypeMapperGo(typeName, arrayDepth, isMap, isRequired, scalarMap)
	if !isMap {
		return valueType
	}
	return "map[string]" + valueType
}

func fieldValueTypeMapperGo(typeName string, arrayDepth int, inMap bool, isRequired bool, scalarMap codegen.ScalarMap) string {
	if arrayDepth > 0 {
		elemRequired := true
		if inMap {
			elemRequired = isRequired
		}
		elemType := fieldValueTypeMapperGo(typeName, 0, inMap, elemRequired, scalarMap)
		return codegen.WrapArray(elemType, arrayDepth, func(elem string) string { return "[]" + elem })
	}

	if scalar, ok := scalarMap[typeName]; ok {
		scalarType := strings.TrimSpace(scalar.Tokens.Symbol)
		if scalarType == "" {
			scalarType = typeName
		}
		if !isRequired {
			return "*" + scalarType
		}
		return scalarType
	}

	var goType string
	isPrimitive := true
	switch typeName {
	case codegen.PrimitiveString:
		goType = "string"
	case codegen.PrimitiveNumber:
		goType = "float64"
	case codegen.PrimitiveBoolean:
		goType = "bool"
	default:
		goType = typeName
		isPrimitive = false
	}

	if inMap && !isRequired {
		return "*" + goType
	}

	if !isRequired && !isPrimitive {
		return "*" + goType
	}

	return goType
}

// inferGoType infers a Go type from the host-language primitive when the
// scalar has no Go TypeMappings entry.
func inferGoType(primitive ir.LanguagePrimitive, scalarName string) string {
	traits := codegen.GuessScalarTraits(scalarName)
	switch primitive {
	case ir.LanguageString:
		if traits.IsUUIDLike {
			return "UUID"
		}
		if traits.IsDateTimeLike {
			return "time.Time"
		}
		if traits.IsJSONLike || traits.IsObjectLike || traits.IsLocationLike {
			return "interface{}"
		}
		return "string"
	case ir.LanguageNumber:
		return "float64"
	case ir.LanguageBoolean:
		return "bool"
	case ir.LanguageObject:
		return "interface{}"
	}
	return "string"
}

// convertScalars converts codegen.ScalarInfo to typegen.ScalarInfo.
func convertScalars(codegenScalars []codegen.ScalarInfo) []ScalarInfo {
	scalars := make([]ScalarInfo, len(codegenScalars))
	for i, cs := range codegenScalars {
		goType := cs.TargetType
		if cs.Traits.IsUUIDLike && goType == "uuid.UUID" && cs.Tokens.Symbol != "UUID" {
			goType = "UUID"
		}

		scalar := ScalarInfo{
			ScalarInfo: cs,
			GoType:     goType,
			Doc:        codegen.DocText(cs.Description, cs.Comment),
		}
		scalar.ParseTarget = scalarLibParseTarget(scalar)
		scalar.ParseAsInt64 = scalar.ParseTarget != "" && scalar.Traits.IsIntegerLike
		scalar.ParseAsFloat64 = scalar.ParseTarget != "" && !scalar.ParseAsInt64 && !scalar.HasCustomParse && isGoFloatScalar(scalar)
		scalar.ParseCanonical = scalar.ParseTarget == "ParseDuration"
		scalar.ParseAsJSON = (scalar.HasCustomParse && scalar.Traits.IsJSONLike) || scalar.Traits.StructuredJSON != ""
		scalars[i] = scalar
	}
	return scalars
}

// scalarLibParseTarget returns the superscalar function name the generated
// Parse<Symbol> alias binds to, or "" when no Parse alias applies.
//
// A custom-parse scalar binds to a function the superscalar Go binding
// exports for it. The binding generates Parse<Symbol> for every non-object
// scalar and returns the canonical string, which the template converts:
// strconv for an integer, json for a JSON shape, a plain conversion
// otherwise. A Go type with its own typed parser (UUID, DateTime,
// Duration) binds to that parser instead. The binding exports no parser
// named after the last identity segment (ParseSeconds, ParseUserID), so the
// name must never be built from it.
func scalarLibParseTarget(scalar ScalarInfo) string {
	if scalar.HasCustomParse {
		switch {
		case scalar.Traits.IsJSONLike, scalar.Traits.IsIntegerLike:
			return "Parse" + scalar.Tokens.Symbol
		case scalar.Traits.IsUUIDLike:
			return "ParseUUID"
		case scalar.Traits.IsDateTimeLike:
			return "ParseDateTime"
		case scalar.Traits.IsDurationLike:
			return "ParseDuration"
		}
		return "Parse" + scalar.Tokens.Symbol
	}
	if scalar.Primitive == ir.LanguageString && !scalar.Traits.IsObjectLike {
		return "Parse" + scalar.Tokens.Symbol
	}
	if scalar.GoType == "int64" && scalar.Primitive == ir.LanguageNumber {
		return "Parse" + scalar.Tokens.Symbol
	}
	if isGoFloatScalar(scalar) {
		return "Parse" + scalar.Tokens.Symbol
	}
	if scalar.Traits.IsUUIDLike {
		return "ParseUUID"
	}
	if scalar.Traits.IsDateTimeLike {
		return "ParseDateTime"
	}
	if scalar.Traits.IsDurationLike {
		return "ParseDuration"
	}
	return ""
}

func convertEnums(enums []codegen.EnumInfo, textMethods bool) []EnumInfo {
	converted := make([]EnumInfo, len(enums))
	for i, e := range enums {
		converted[i] = EnumInfo{
			Name:        e.Name,
			Doc:         e.Doc(),
			Values:      e.Values,
			TextMethods: textMethods && codegen.EnumValuesHaveText(e.Values),
		}
	}
	return converted
}

// convertUnions converts codegen.UnionInfo to typegen.UnionInfo.
func convertUnions(codegenUnions []codegen.UnionInfo) []UnionInfo {
	unions := make([]UnionInfo, len(codegenUnions))
	for i, cu := range codegenUnions {
		members := make([]UnionMemberInfo, len(cu.Members))
		dispatchByDiscriminator := cu.Discriminator != "" && len(cu.Members) > 0
		for j, m := range cu.Members {
			members[j] = UnionMemberInfo{
				Name:               m.Name,
				DiscriminatorValue: m.DiscriminatorValue,
			}
			if m.DiscriminatorValue == "" {
				dispatchByDiscriminator = false
			}
		}
		unions[i] = UnionInfo{
			Name:                    cu.Name,
			Doc:                     cu.Doc(),
			Types:                   cu.Types,
			Discriminator:           cu.Discriminator,
			Members:                 members,
			DispatchByDiscriminator: dispatchByDiscriminator,
			By:                      cu.By,
			Arms:                    cu.ArmIndexes(),
		}
	}
	return unions
}

// annotateVariantFields marks each field of a variant union (D149) in types
// with its sibling, read from the schema's type or input of the same name.
// A field whose sibling breaks the rules, which only a dependency's union
// can reach past the loader, fails the build.
func annotateVariantFields(types []TypeInfo, schema *ir.Schema, dependencies map[string]*ir.Schema) error {
	for i := range types {
		t := &types[i]
		td := schema.Types[t.Name]
		if t.IsInput || td == nil {
			if input := schema.Inputs[t.Name]; input != nil {
				td = input
			}
		}
		variants, err := codegen.VariantFieldsOf(td, schema, dependencies)
		if err != nil {
			return fmt.Errorf("typegen: %w", err)
		}
		for _, v := range variants {
			var by *FieldInfo
			for j := range t.Fields {
				if t.Fields[j].Name == v.By.Name {
					by = &t.Fields[j]
				}
			}
			if by == nil {
				return fmt.Errorf("typegen: %s.%s: the field %s that names its member is not generated", t.Name, v.Field.Name, v.By.Name)
			}
			variant := &GoVariant{ByKey: v.ByKey()}
			ref := "t." + by.GoName
			switch {
			case by.UsesWrapper:
				variant.ByPresent = ref + ".IsSet() && !" + ref + ".IsNull()"
				variant.ByValue = "string(" + ref + ".Value)"
			case strings.HasPrefix(by.GoType, "*"):
				variant.ByPresent = ref + " != nil"
				variant.ByValue = "string(*" + ref + ")"
			default:
				variant.ByPresent = "true"
				variant.ByValue = "string(" + ref + ")"
			}
			for j := range t.Fields {
				if t.Fields[j].Name == v.Field.Name {
					t.Fields[j].Variant = variant
				}
			}
		}
	}
	return nil
}

// convertTypes converts codegen.TypeInfo to typegen.TypeInfo.
// knownUnionNames returns the local and imported union names. A field typed
// with an imported union is a union field too, though codegen, which sees
// only this schema, does not mark it.
func knownUnionNames(local []UnionInfo, imported []ImportedUnionInfo) map[string]bool {
	names := make(map[string]bool, len(local)+len(imported))
	for _, union := range local {
		names[union.Name] = true
	}
	for _, union := range imported {
		names[union.Name] = true
	}
	return names
}

func convertTypes(codegenTypes []codegen.TypeInfo, scalars []ScalarInfo, isInput bool, enumLookup codegen.EnumLookup, importAliases map[string]string, unionNames map[string]bool, shapes codegen.GoOptionalShapes, omitUnsetEnums bool) []TypeInfo {
	scalarMap := buildScalarMap(scalars)
	types := make([]TypeInfo, len(codegenTypes))
	for i, ct := range codegenTypes {
		fields := convertFields(ct.Fields, scalarMap, isInput, ct.EnvVars, enumLookup, importAliases, unionNames, shapes, omitUnsetEnums)
		hasDefaults := false
		for _, f := range fields {
			if f.HasDefault && f.DefaultLiteral != "" {
				hasDefaults = true
				break
			}
		}
		types[i] = TypeInfo{
			Name:               ct.Name,
			Owner:              ct.Owner,
			Role:               ct.Role,
			Doc:                ct.Doc(),
			Fields:             fields,
			IsInput:            isInput,
			IsJsonField:        ct.JsonField,
			StrictJSON:         ct.StrictJSON,
			AllowUnknownFields: ct.AllowUnknownFields,
			HasDefaults:        hasDefaults,
		}
	}
	return types
}

// annotateShapeDispatch fills Fields and Tags on every member of a union
// without a member-keyed discriminator, from codegen.UnionShapes over the
// member types this module generates, and reports whether any union needs
// them.
func annotateShapeDispatch(unions []UnionInfo, types []codegen.TypeInfo, enumLookup codegen.EnumLookup) (bool, error) {
	fieldsByType := make(map[string][]codegen.FieldInfo, len(types))
	for _, typeInfo := range types {
		fieldsByType[typeInfo.Name] = typeInfo.Fields
	}
	shapeDispatched := false
	for u := range unions {
		union := &unions[u]
		if union.DispatchByDiscriminator {
			continue
		}
		shapeDispatched = true
		members := make([][]codegen.FieldInfo, len(union.Members))
		for i, member := range union.Members {
			fields, ok := fieldsByType[member.Name]
			if !ok {
				return false, fmt.Errorf("union %s member %s is not a generated type of this module", union.Name, member.Name)
			}
			members[i] = fields
		}
		for i, shape := range codegen.UnionShapes(members, enumLookup) {
			union.Members[i].Fields = shape.Fields
			union.Members[i].Tags = shape.Tags
		}
	}
	return shapeDispatched, nil
}

// buildEnumLookup returns a closure that reports whether a type name refers
// to an enum declared locally or imported from a dependency module.
func buildEnumLookup(localEnums []EnumInfo, importedEnums []ImportedEnumInfo) codegen.EnumLookup {
	known := make(map[string]struct{}, len(localEnums)+len(importedEnums))
	for _, e := range localEnums {
		known[e.Name] = struct{}{}
	}
	for _, e := range importedEnums {
		known[e.Name] = struct{}{}
	}
	return func(typeName string) bool {
		_, ok := known[typeName]
		return ok
	}
}

// convertFields converts codegen.FieldInfo to typegen.FieldInfo.
func convertFields(codegenFields []codegen.FieldInfo, scalarMap map[string]*ScalarInfo, isInput, envVars bool, enumLookup codegen.EnumLookup, importAliases map[string]string, unionNames map[string]bool, shapes codegen.GoOptionalShapes, omitUnsetEnums bool) []FieldInfo {
	fields := make([]FieldInfo, len(codegenFields))
	for i, cf := range codegenFields {
		isUnion := cf.IsUnion || unionNames[cf.Type]
		var scalarInfo *ScalarInfo
		if cf.IsScalar && cf.ScalarInfo != nil {
			scalarInfo = scalarMap[cf.ScalarInfo.Name]
		}
		usesWrapper := isInput && !cf.Required
		// The pointer edits below never apply to a list: the elements of
		// T[] and T[][] are value types, so [][]*T cannot arise.
		goType := normalizeImportedGoType(cf.TargetType, importAliases)
		// An optional integer-like scalar keeps its pointer unless it declares
		// a default; see codegen.GoOptionalShapes.IntegerScalarIsPointer.
		if !isInput && cf.IsScalar && !cf.Required && cf.ScalarInfo != nil && cf.ScalarInfo.Traits.IsIntegerLike &&
			!shapes.IntegerScalarIsPointer(cf.Required, cf.IsArray, cf.IsMap, cf.Default, cf.DistinctNull) {
			goType = strings.TrimPrefix(goType, "*")
		}
		// A Go union is an interface and already nilable. A pointer to it is
		// not idiomatic and cannot hold the union wrapper's Value.
		if !isInput && isUnion && !cf.Required && !cf.IsArray && !cf.IsMap {
			goType = strings.TrimPrefix(goType, "*")
		}
		// A map of union values stores the interface values directly, input
		// or not; the optional nested-type path would add a pointer per value.
		if isUnion && cf.IsMap && !cf.Required {
			goType = strings.Replace(goType, "]*", "]", 1)
		}
		// omitempty drops a false bool. An optional boolean without a declared
		// default is therefore *bool, so an explicit false reaches the JSON
		// and a reader that treats absence as unset (Python None, a layered
		// merge) still sees it. With a default of true the field stays bool
		// and always serializes; see KeepsZeroValue.
		// With go.optional_zero = "keep" an optional number or string is a
		// pointer by the same reasoning; see codegen.GoOptionalShapes.
		if !isInput && shapes.PrimitiveIsPointer(cf.Type, cf.Required, cf.IsArray, cf.IsMap, cf.Default, envVars) {
			goType = "*" + goType
		}
		// A @writeNull field writes null for no value, so its Go type needs
		// a nil that is not a value. A list, a map, a union and every
		// pointer have one. Text is a plain string under either
		// go.optional_zero, and a number is one under "omit": both become
		// pointers here, so "" and 0 are written as themselves.
		writeNull := cf.WriteNull && !cf.Required && !cf.RequiredNull && !usesWrapper
		if writeNull && codegen.WriteNullNeedsPointer(cf.Type, cf.IsArray, cf.IsMap) && !strings.HasPrefix(goType, "*") {
			goType = "*" + goType
		}
		if usesWrapper {
			innerType := goType
			if cf.IsScalar || (isUnion && !cf.IsArray && !cf.IsMap) {
				innerType = strings.TrimPrefix(innerType, "*")
			}
			goType = fmt.Sprintf("InputField[%s]", innerType)
		}

		if cf.RequiredNull {
			goType = "RequiredNull"
		}
		field := FieldInfo{
			Name:             cf.Name,
			GoName:           cf.TargetName,
			Type:             cf.Type,
			GoType:           goType,
			Required:         cf.Required,
			RequiredNull:     cf.RequiredNull,
			InternalMetadata: cf.InternalMetadata,
			IsInput:          isInput,
			UsesWrapper:      usesWrapper,
			Secret:           cf.Secret,
			IsArray:          cf.IsArray,
			IsArrayOfArrays:  cf.IsArrayOfArrays,
			IsMap:            cf.IsMap,
			IsScalar:         cf.IsScalar,
			IsUnion:          isUnion,
			Doc:              cf.Doc(),
			ScalarInfo:       scalarInfo,
			Validations:      cf.Validations,
			Digits:           cf.Digits,
			WriteNull:        writeNull,
			OmitEmpty:        cf.OmitEmpty && cf.Required && (cf.IsArray || cf.IsMap),
		}

		if cf.Default != nil {
			kind := codegen.ClassifyDefault(cf, enumLookup)
			format := formatGoDefaultLiteral
			if shapes.KeepZero && strings.HasPrefix(goType, "*") {
				format = formatGoPointerDefaultLiteral
			}
			if kind != codegen.DefaultLiteralUnknown {
				if literal, ok := format(*cf.Default, kind, field); ok && literal != "" {
					field.HasDefault = true
					field.DefaultLiteral = literal
				}
			}
		}
		if scalarValidates(field) {
			field.ScalarRules = scalarRules(field.Validations)
			field.Validations = withoutScalarRules(field.Validations)
		}
		field.KeepsZeroValue = !isInput && goType == "bool" && !cf.Required && field.DefaultLiteral == "true"
		if shapes.KeepZero {
			field.KeepsZeroValue = !isInput && !cf.Required && field.HasDefault && defaultHidesZero(goType, field.DefaultLiteral)
		}

		field.OmitsUnsetEnum = omitUnsetEnums && cf.Required && !cf.RequiredNull && !cf.IsArray && !cf.IsMap && !usesWrapper &&
			!strings.HasPrefix(goType, "*") && enumLookup != nil && enumLookup(cf.Type)

		fields[i] = field
	}
	return fields
}

func importAliasReplacements(imports []ModuleImport) map[string]string {
	replacements := make(map[string]string, len(imports))
	for _, imp := range imports {
		serviceName := path.Base(imp.Path)
		if serviceName != "." && serviceName != "/" && imp.Alias != "" {
			replacements[serviceName] = imp.Alias
		}
	}
	return replacements
}

// normalizeImportedGoType rewrites each service qualifier of goType,
// `<service>.`, to the service's import alias. A qualifier matches only
// where a name begins, the longest service name first, so `db.` never
// rewrites the tail of `shop-db.`, whatever order the aliases are walked
// in (D94).
func normalizeImportedGoType(goType string, importAliases map[string]string) string {
	if len(importAliases) == 0 {
		return goType
	}
	services := slices.SortedFunc(maps.Keys(importAliases), func(a, b string) int {
		if len(a) != len(b) {
			return len(b) - len(a)
		}
		return strings.Compare(a, b)
	})
	var b strings.Builder
	for i := 0; i < len(goType); {
		if i == 0 || !isQualifierByte(goType[i-1]) {
			if svc := matchQualifier(goType[i:], services); svc != "" {
				b.WriteString(importAliases[svc] + ".")
				i += len(svc) + 1
				continue
			}
		}
		b.WriteByte(goType[i])
		i++
	}
	return b.String()
}

// matchQualifier returns the first of services that rest begins with as a
// qualifier, `<service>.`, or "".
func matchQualifier(rest string, services []string) string {
	for _, svc := range services {
		if strings.HasPrefix(rest, svc+".") {
			return svc
		}
	}
	return ""
}

// isQualifierByte reports whether c can be part of a service qualifier or
// a selector before one: a letter, a digit, '_', '-' or '.'.
func isQualifierByte(c byte) bool {
	return c == '_' || c == '-' || c == '.' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

func buildScalarMap(scalars []ScalarInfo) map[string]*ScalarInfo {
	m := make(map[string]*ScalarInfo, len(scalars))
	for i := range scalars {
		m[scalars[i].Name] = &scalars[i]
	}
	return m
}

// allDependencyModulePaths returns the sorted, de-duplicated module paths of
// the dependencies this module imports and of every declared dependency,
// without the module itself.
func allDependencyModulePaths(selfModulePath string, used []string, declared map[string]string) []string {
	unique := make(map[string]struct{}, len(used)+len(declared))
	for _, modulePath := range used {
		if modulePath != "" && modulePath != selfModulePath {
			unique[modulePath] = struct{}{}
		}
	}
	for _, modulePath := range declared {
		if modulePath != "" && modulePath != selfModulePath {
			unique[modulePath] = struct{}{}
		}
	}
	modules := make([]string, 0, len(unique))
	for modulePath := range unique {
		modules = append(modules, modulePath)
	}
	sort.Strings(modules)
	return modules
}

// moduleDependencyReplaces builds go.mod replace directives for sibling type
// modules. All generated type packages live under <root>/types/go/<name>/,
// so the relative path is always ../<last-path-segment>.
func moduleDependencyReplaces(deps []string) []ModuleDependencyReplace {
	if len(deps) == 0 {
		return nil
	}

	replaces := make([]ModuleDependencyReplace, 0, len(deps))
	for _, dep := range deps {
		replaces = append(replaces, ModuleDependencyReplace{
			Module:  dep,
			RelPath: "../" + filepath.Base(dep),
		})
	}
	return replaces
}

// buildTypePairs discovers matching input/output type pairs and builds
// conversion metadata for ToType() generation.
func buildTypePairs(types []TypeInfo, importedTypes []ImportedTypeInfo) []TypePair {
	objectMap := make(map[string]*TypeInfo)
	inputMap := make(map[string]*TypeInfo)
	for i := range types {
		t := &types[i]
		if t.IsInput {
			inputMap[t.Name] = t
		} else {
			objectMap[t.Name] = t
		}
	}
	for _, imp := range importedTypes {
		if imp.IsInput {
			inputMap[imp.Name] = nil
		} else {
			objectMap[imp.Name] = nil
		}
	}

	pairedInputNames := make(map[string]bool)
	for inputName := range inputMap {
		objectName := strings.TrimSuffix(inputName, "Input")
		if objectName != inputName {
			if _, exists := objectMap[objectName]; exists {
				pairedInputNames[inputName] = true
			}
		}
	}

	var pairs []TypePair
	for inputName := range pairedInputNames {
		inputType := inputMap[inputName]
		objectName := strings.TrimSuffix(inputName, "Input")
		objectType := objectMap[objectName]
		if inputType == nil || objectType == nil {
			continue
		}
		if !objectType.IsJsonField {
			continue
		}

		objectFieldMap := make(map[string]*FieldInfo)
		for i := range objectType.Fields {
			objectFieldMap[objectType.Fields[i].Name] = &objectType.Fields[i]
		}

		var fields []TypePairField
		for _, inputField := range inputType.Fields {
			objectField, ok := objectFieldMap[inputField.Name]
			if !ok {
				continue
			}

			pf := TypePairField{
				GoName:          inputField.GoName,
				InputGoType:     inputField.GoType,
				GoType:          objectField.GoType,
				Required:        inputField.Required,
				UsesWrapper:     inputField.UsesWrapper,
				IsArray:         inputField.IsArray,
				IsArrayOfArrays: inputField.IsArrayOfArrays,
				IsMap:           inputField.IsMap,
				IsScalar:        inputField.IsScalar,
			}
			if inputField.UsesWrapper {
				inner := strings.TrimSuffix(strings.TrimPrefix(inputField.GoType, "InputField["), "]")
				pf.TakesAddress = objectField.GoType == "*"+inner
				pf.KeepsZeroValue = objectField.KeepsZeroValue
				pf.DefaultLiteral = objectField.DefaultLiteral
				pf.KeepsJSONNull = pf.TakesAddress && keepsJSONNull(*objectField)
			}

			innerInputType := unwrapGoType(inputField.GoType)
			innerObjectType := unwrapGoType(objectField.GoType)
			if innerInputType != innerObjectType {
				pairedObjName := strings.TrimSuffix(innerInputType, "Input")
				if pairedObjName != innerInputType && pairedObjName == innerObjectType {
					pf.IsPaired = true
					pf.PairedTypeName = innerObjectType
				}
			}

			fields = append(fields, pf)
		}

		pairs = append(pairs, TypePair{
			InputName:  inputName,
			OutputName: objectName,
			Fields:     fields,
		})
	}

	sort.Slice(pairs, func(i, j int) bool {
		return pairs[i].InputName < pairs[j].InputName
	})

	return pairs
}

// unwrapGoType strips pointer, slice, map, and InputField wrappers from a Go
// type string.
func unwrapGoType(goType string) string {
	s := goType
	if strings.HasPrefix(s, "InputField[") {
		s = strings.TrimPrefix(s, "InputField[")
		s = strings.TrimSuffix(s, "]")
	}
	for {
		prev := s
		s = strings.TrimPrefix(s, "map[string]")
		s = strings.TrimPrefix(s, "[]")
		s = strings.TrimPrefix(s, "*")
		if s == prev {
			break
		}
	}
	return s
}

// isGoFloatScalar reports whether scalar is a number scalar whose catalog
// primitive is a float, such as Generic.Float64 or Generic.Probability.
// The binding's Parse<Symbol> returns its canonical text, which
// Parse<Symbol> here reads with strconv.ParseFloat, so the env loader's
// Parse call (D162 "parse") has a function to call for it, as it has for
// an int64 scalar.
func isGoFloatScalar(scalar ScalarInfo) bool {
	return scalar.Primitive == ir.LanguageNumber && scalar.Traits.IsFloatLike && !scalar.Traits.IsIntegerLike &&
		!scalar.Traits.IsObjectLike && !scalar.Traits.IsJSONLike && scalar.Traits.StructuredJSON == ""
}
