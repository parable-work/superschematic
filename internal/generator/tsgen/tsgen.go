// Package tsgen generates the TypeScript type package for a schema: pure
// type declarations (types/), per-scalar and per-type validators
// (validators/), and secret-masking helpers (mask/), plus the package.json /
// tsconfig.json scaffolding to compile it.
//
// This is the v2 port of the v1 tsgen generator onto the refactored Schema
// IR: types are selected by TypeDef.Role, inherited fields arrive
// pre-flattened, imported definitions come from the schema's named imports
// plus loaded dependency schemas (no wildcard-import heuristics), scalar
// custom-implementation flags come from the IR rather than filesystem
// detection, and node comments become doc comments.
package tsgen

import (
	"embed"
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/behaviortypes"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

//go:embed templates/*.tmpl
var templatesFS embed.FS

// localObjectRoles are the type roles emitted as TypeScript interfaces.
var localObjectRoles = []ir.Role{ir.RoleDBTable, ir.RoleAPIView, ir.RoleEmbeddedStruct}

// ScalarInfo holds information about a scalar type for TypeScript
// generation: the scalar as codegen extracts it, its TargetType its
// TypeScript type, and what the TypeScript generator reads off it.
type ScalarInfo struct {
	codegen.ScalarInfo

	// Doc is the scalar's description and its comment, as a doc comment
	// gives them (codegen.DocText).
	Doc string

	// HasJSONParse marks a custom-parse scalar with a JSON shape (a map such
	// as Generic.StringMap): superscalar's parser takes a value or its JSON
	// text and returns the decoded value, so the validator runs it instead of
	// string checks.
	HasJSONParse bool

	// IsIntegerLike marks number scalars with integer semantics; validators
	// emit a Number.isInteger check for them.
	IsIntegerLike bool

	// HasParseFromJSON marks DateTime-like scalars with a superscalar parse
	// implementation; parseFromJSON helpers convert their wire strings into
	// runtime Date values.
	HasParseFromJSON bool

	// IsAnyJSON marks a scalar whose value is any JSON value (its json_schema
	// type mapping is "any"; Generic.JSON): the validator skips string checks,
	// and null is a missing value like undefined, except as a map value.
	IsAnyJSON bool

	// StructuredJSON is "object" or "array" for a scalar whose value is a JSON
	// object or a JSON array (its json_schema type mapping; Generic.StringMap,
	// Embedding.Vector): the validator takes that object or array, or its JSON
	// text, refuses any other JSON type with "type", and hands the value to
	// superscalar's validator for what it holds.
	StructuredJSON string

	// UsesLibValidate marks a scalar whose validator calls superscalar's
	// validate<Symbol>: one with a custom validator, and every JSON object or
	// array scalar.
	UsesLibValidate bool
}

// Symbol is the scalar's TypeScript name, as superscalar exports it.
func (s ScalarInfo) Symbol() string { return s.Tokens.Symbol }

// Module is the scalar's module, the file of its validator.
func (s ScalarInfo) Module() string { return s.Tokens.Module }

// TSType is the scalar's TypeScript type.
func (s ScalarInfo) TSType() string { return s.TargetType }

// FieldInfo holds information about a struct field for TypeScript generation.
// The schema field name is the JSON name; TypeScript keeps it as-is.
type FieldInfo struct {
	Name     string
	TSName   string
	Type     string
	TSType   string
	Required bool
	// RequiredNull marks a field present with null and nothing else (D130):
	// its TSType is null, and the validator refuses any other value.
	RequiredNull     bool
	InternalMetadata bool
	Secret           bool
	IsArray          bool
	IsMap            bool
	IsScalar         bool
	Doc              string
	ScalarInfo       *ScalarInfo
	Validations      []codegen.ValidationRule

	// Digits are the field's digit rules (D84), which its validator checks
	// on each value after the field's other checks; nil without any.
	Digits *codegen.DigitRules

	// IsArrayOfArrays marks T[][]: IsArray is also set, TSType is T[][] and
	// Type is the innermost element type. Validators check every innermost
	// element, list bounds apply to the outer list, and an inner list must
	// be an array, never null.
	IsArrayOfArrays bool

	// HasDefault is true when @default was declared on the field and a
	// TypeScript literal could be produced for it.
	HasDefault bool

	// OmitEmpty is a required list or map with the empty default that a
	// Go or Rust writer leaves out when it is empty (@omitEmpty). The
	// TypeScript type does not change; parse<Type>FromJSON reads its
	// absent key as empty.
	OmitEmpty bool

	// DefaultLiteral is the TypeScript expression for the field's @default.
	DefaultLiteral string

	// DefaultScalarCast is the scalar symbol DefaultLiteral is cast to when
	// the field is a scalar (`"UTC" as TemporalTimeZone`), else "".
	DefaultScalarCast string

	// KeepsNullJSONElements marks a list (or list of lists) of an any-JSON
	// scalar (Generic.JSON) under typescript.json_list_null_elements = "keep":
	// generated validators accept null elements in the list while still
	// refusing undefined and still validating non-null elements.
	KeepsNullJSONElements bool

	// IsUnion marks a field whose type is a union, local or imported:
	// parse<Type>FromJSON reads each of its values with parse<Union>FromJSON.
	IsUnion bool

	// Variant is set on a field of a variant union (D149): validate<Type>
	// checks its value as the member its sibling names, and
	// parse<Type>FromJSON reads it as that member.
	Variant *VariantInfo

	// Limits are the limits the field declares with Validate<>, at their
	// effective values: the field's entry of <Type>Limits, written with
	// typescript.limit_constants = "on" (D160).
	Limits []codegen.FieldLimit
}

// VariantInfo is a variant field as validate<Type> and parse<Type>FromJSON
// read it (codegen.VariantField).
type VariantInfo struct {
	// ByKey is the sibling's JSON key, which names the member.
	ByKey string
}

// TypeInfo holds information about a complex type for TypeScript generation.
type TypeInfo struct {
	Name   string
	Owner  string
	Role   ir.Role
	Doc    string
	Fields []FieldInfo

	// StrictJSON is set by @strictJSON: the validator rejects an undeclared
	// key and validates nested object fields, and parse<Type>FromJSON runs
	// the strict JSON parser.
	StrictJSON bool

	// AllowUnknownFields is set by @allowUnknownFields (D87): every parser
	// of the type drops the keys it does not declare, where parse<Type>Json
	// would refuse them.
	AllowUnknownFields bool

	// HasDefaults is true when at least one field has a usable
	// DefaultLiteral. Templates use this flag to decide whether to emit a
	// make<Type>() factory and merge defaults during JSON parsing.
	HasDefaults bool
}

// UnionInfo holds information about a union type for TypeScript generation.
type UnionInfo struct {
	Name  string
	Doc   string
	Types []string

	// Discriminator is the @internalMetadata field every member declares
	// (codegen.UnionInfo.Discriminator), or "".
	Discriminator string

	// DispatchByDiscriminator is true when every member also gives the
	// discriminator a @default: parse<Union>FromJSON then reads the member
	// that value names, as the Go wrapper does. Otherwise it picks a member
	// by its Fields and Tags.
	DispatchByDiscriminator bool

	// Members are the member types in declaration order, index-aligned with
	// Types.
	Members []UnionMemberInfo

	// By and Arms make the union a variant union (D149): validators/unions.ts
	// writes its validate<Union>By and parse<Union>FromJSONBy, which read a
	// value as the member a sibling's value names.
	By   string
	Arms []codegen.UnionArmIndex
}

// DiscriminatorValueList returns the members' discriminator values, each
// quoted and comma-separated, for the error that names them.
func (u UnionInfo) DiscriminatorValueList() string {
	values := make([]string, len(u.Members))
	for i, m := range u.Members {
		values[i] = strconv.Quote(m.DiscriminatorValue)
	}
	return strings.Join(values, ", ")
}

// UnionMemberInfo is one member of a union as parse<Union>FromJSON reads
// it.
type UnionMemberInfo struct {
	Name string

	// DiscriminatorValue is the member's @default of the union's
	// discriminator, or "".
	DiscriminatorValue string

	// Fields and Tags are the member's shape (codegen.UnionShapes), set for
	// a union without discriminator dispatch: its JSON field names, and the
	// values it fixes for fields it shares with other members.
	Fields []string
	Tags   []codegen.UnionTag

	// Module is where the member's parse<Member>FromJSON and
	// parse<Member>JsonNonStrict are imported from,
	// relative to validators/unions.ts: its own file in this package, or a
	// dependency package's validators.
	Module string
}

// ImportedTypeInfo holds alias metadata for definitions owned by a
// dependency package.
type ImportedTypeInfo struct {
	Name          string
	Doc           string
	ImportAlias   string
	ImportPackage string
	IsEnum        bool
	IsObject      bool
	// IsUnion reports whether the symbol is a union the dependency package
	// declares, which writes its parse<Union>FromJSON.
	IsUnion bool
	// HasValidators reports whether the dependency package generates the
	// object type with its validators (a table, a view, an embedded struct
	// or an input), which a nested field of it is validated with.
	HasValidators bool
	// HasLimits reports whether the dependency package writes <Name>Limits
	// for the type, which the module aliases beside it
	// (typescript.limit_constants = "on", D160).
	HasLimits bool
}

// TypeImport describes a type-only import required by imported aliases.
type TypeImport struct {
	Alias          string
	Path           string
	DependencyName string
}

// PackageDependency describes an imported types package that package.json
// must install before tsc can resolve package subpath imports.
type PackageDependency struct {
	Name string
	Spec string
}

// ModuleOutput contains all generated code for a types module.
type ModuleOutput struct {
	PackageName         string
	SchemaName          string
	Scalars             []ScalarInfo
	Types               []TypeInfo
	ImportedTypes       []ImportedTypeInfo
	TypeImports         []TypeImport
	PackageDependencies []PackageDependency
	Unions              []UnionInfo
	// UnionReads is the predicate the unions pick their members by, nil
	// without a union.
	UnionReads        *UnionReads
	Enums             []codegen.EnumInfo
	CompositeDefaults []CompositeDefaultInfo
	Timestamp         string
	HasVersionedTypes bool

	// HasEnvConfig is true when the schema declares an @envVars class. envgen
	// then writes the env loader, config.ts, into the package, and
	// package.json exports it as "./config".
	HasEnvConfig bool

	// ScalarLibSpec is the package.json dependency spec for the TypeScript
	// superscalar runtime package, computed relative to the output directory
	// via SetScalarLibSpec.
	ScalarLibSpec string

	// VersionGraphs are the version graphs the schema declares, each written
	// as a typed facade in versiongraph/<name>.ts (D19). With any, the
	// package depends on Naming.VersionGraphNpmPackage and exports
	// "./versiongraph".
	VersionGraphs []VersionGraphInfo

	// VersionGraphLibSpec is the package.json dependency spec for the
	// version-graph runtime package, computed relative to the output
	// directory via SetVersionGraphLibSpec.
	VersionGraphLibSpec string

	// IdentityDescriptor is the schema's identity descriptor (D50), the
	// object literal identity.ts exports as identityDescriptor, which
	// index.ts re-exports and package.json exports as "./identity". Empty
	// when the schema has no User table.
	IdentityDescriptor string

	// Queues are the schema's queues (D53), which queues.ts writes as data
	// the HTTP runtime's queue client reads, and package.json exports as
	// "./queues". A queue whose message the client cannot hold yet is
	// left out, with why.
	Queues []QueueInfo

	// ORM is the schema's repositories (D79), which orm.ts writes and
	// package.json exports as "./orm", nil for a schema with no table or a
	// database that lists no postgres dialect. With one, the package
	// depends on the HTTP runtime, whose ormOf runs them.
	ORM *ORMInfo

	// StateMachines are the schema's @stateMachine declarations (D118),
	// which state-machines.ts writes as each one's transitions, terminal
	// states and helper, index.ts re-exports and package.json exports as
	// "./state-machines". Nil writes no state-machines.ts.
	StateMachines []StateMachineInfo

	// Naming supplies the scalar package name the templates import from
	// and the scalar JSDoc tag types.ts writes above scalar fields.
	Naming naming.Naming

	// Behaviors are the types that compose behaviors (D58), and
	// BehaviorsSource the declarations types/behaviors.ts holds for them:
	// each <T>Behaviors and the aliases its fields refer to. Nil and ""
	// when no type composes one.
	Behaviors       []behaviortypes.Type
	BehaviorsSource string

	// ArgumentLimits are the limits of the schema's own operation
	// arguments, one <Stem>ArgumentLimits constant per operation in
	// types/types.ts, written with typescript.limit_constants = "on"
	// (D160).
	ArgumentLimits []OperationArgumentLimits

	// EnumText is whether an enum whose members' comments carry a `title:`
	// or an `action:` line also gets its <Enum>Text constant in
	// types/enums.ts (typescript.enum_text_constants = "on", D165).
	EnumText bool

	// UnionModules is whether each union also gets a module of its own,
	// validators/types/<union>.ts, which exports its functions from
	// validators/unions.ts (typescript.union_validator_modules = "on").
	UnionModules bool
}

// CompositeDefaultInfo is one generated fresh-value accessor.
type CompositeDefaultInfo struct {
	FunctionName string
	Type         string
	JSONLiteral  string
}

// UnionMemberTypeNames returns the sorted unique member type names across all
// unions, for the type-only import at the top of unions.ts. Members resolve
// against types.ts, which exports both local types and imported aliases.
func (o *ModuleOutput) UnionMemberTypeNames() []string {
	seen := map[string]bool{}
	var names []string
	for _, u := range o.Unions {
		for _, member := range u.Types {
			if seen[member] {
				continue
			}
			seen[member] = true
			names = append(names, member)
		}
	}
	sort.Strings(names)
	return names
}

// UnionNames returns the names of the module's unions, for the type-only
// import at the top of validators/unions.ts.
func (o *ModuleOutput) UnionNames() []string {
	names := make([]string, len(o.Unions))
	for i, u := range o.Unions {
		names[i] = u.Name
	}
	return names
}

// UnionMemberImports returns the union members' parser imports for
// validators/unions.ts, one statement per module.
func (o *ModuleOutput) UnionMemberImports() []ModuleImport {
	var imports []NestedImport
	for _, u := range o.Unions {
		for _, member := range u.Members {
			imports = append(imports, NestedImport{Name: member.Name, Module: member.Module})
		}
	}
	return groupImports(imports)
}

// HasShapeDispatchedUnions reports whether a union picks its member by
// shape, which needs the shape helpers of validators/unions.ts.
func (o *ModuleOutput) HasShapeDispatchedUnions() bool {
	for _, u := range o.Unions {
		if !u.DispatchByDiscriminator {
			return true
		}
	}
	return false
}

// ParseableTypeNames returns the set of type names the generated TypeScript
// package can parse from JSON: every type and every union gets a
// parse<Name>FromJSON helper, and index.ts re-exports the dependency
// package's helper for every imported object type and union. The SDK
// generator uses it to read each response with its parser, so a response
// typed by a dependency schema reaches the caller with its dates as Date
// values, as a local one does.
func ParseableTypeNames(output *ModuleOutput) map[string]bool {
	names := make(map[string]bool, len(output.Types)+len(output.Unions)+len(output.ImportedTypes))
	for _, t := range output.Types {
		names[t.Name] = true
	}
	for _, u := range output.Unions {
		names[u.Name] = true
	}
	for _, imported := range output.ImportedTypes {
		if imported.IsObject || imported.IsUnion {
			names[imported.Name] = true
		}
	}
	return names
}

// SetScalarLibSpec computes the package.json dependency spec for the
// scalar library's npm package as a file: path relative to outputDir. An
// unset path leaves the spec empty so package.json names the published
// version instead.
func SetScalarLibSpec(output *ModuleOutput, paths naming.LocalPaths, outputDir string) error {
	rel, err := naming.PhysicalRelPath(outputDir, paths.ScalarTypeScript)
	if err != nil {
		return fmt.Errorf("scalar library package path: %w", err)
	}
	if rel == "" {
		output.ScalarLibSpec = ""
		return nil
	}
	output.ScalarLibSpec = "file:" + rel
	return nil
}

// Options configures TypeScript type generation.
type Options struct {
	// SchemaName is the service name (e.g. "web-db").
	SchemaName string

	// Dependencies maps dependency service names to their loaded schemas,
	// used to classify imported symbols.
	Dependencies map[string]*ir.Schema

	// DependencyPackages maps dependency service names to their generated
	// npm package names. Defaults to Naming.NpmTypesPackage(name).
	DependencyPackages map[string]string

	// Naming supplies the npm scope and scalar package name. Empty fields
	// fall back to naming.Default().
	Naming naming.Naming

	// Registry declares the behaviors the schema's types compose, whose
	// fields types/behaviors.ts types; a schema that composes none needs
	// none.
	Registry *registry.Registry

	// SQLite is whether the DB service lists the sqlite dialect, whose
	// statements each queue in queues.ts then carries beside Postgres's
	// (D53, amended), and whose repositories orm-sqlite.ts holds (D182).
	SQLite bool

	// NoPostgres is whether the DB service lists no postgres dialect: its
	// orm.ts then holds the repositories' types alone, and orm-sqlite.ts,
	// for a service that lists sqlite, their definitions (D182); a service
	// that lists neither writes no orm.ts.
	NoPostgres bool

	// Actor is the DB service's system actor and whether an update needs
	// an acting user (D87), which orm.ts's definition carries, and its
	// import permission (#1043, #1044), which the definition and each
	// version graph's facade carry when it names one.
	Actor sqlutil.Actor

	// Clock stamps the generated output.
	Clock codegen.Clock

	// ConformanceTrace arms ORM conformance metadata such as @stateMachine
	// field names in TableDefinition (#928).
	ConformanceTrace bool
}

// Generate generates TypeScript types from a v2 IR schema.
func Generate(schema *ir.Schema, opts Options) (*ModuleOutput, error) {
	if opts.Clock == nil {
		opts.Clock = codegen.DefaultClock()
	}
	opts.Naming = opts.Naming.OrDefault()

	output := &ModuleOutput{
		PackageName: opts.Naming.NpmTypesPackage(opts.SchemaName),
		SchemaName:  opts.SchemaName,
		Naming:      opts.Naming,
		Timestamp:   opts.Clock.RFC3339(),
	}
	for _, typeDef := range schema.Types {
		if typeDef.EnvVars {
			output.HasEnvConfig = true
		}
	}

	extraction := codegen.ExtractionConfig{
		Language:        "typescript",
		PrimitiveMapper: inferTSType,
		FieldTypeMapper: fieldTypeMapperTS,
		FieldNameMapper: func(name string) string { return name },
		ScalarPostProcessor: func(scalar *codegen.ScalarInfo, _ *ir.ScalarDef) {
			if scalar.Traits.IsDateTimeLike {
				scalar.TargetType = "JSDate"
			}
		},
	}

	codegenScalars := codegen.ExtractScalars(schema, extraction)
	output.Scalars = convertScalars(codegenScalars)

	imported, err := resolveImports(schema, opts)
	if err != nil {
		return nil, err
	}
	output.ImportedTypes = imported.types
	output.TypeImports = imported.imports
	output.PackageDependencies = imported.packageDependencies

	output.Enums = codegen.ExtractEnums(schema)
	output.Unions = convertUnions(codegen.ExtractUnions(schema))
	for _, def := range codegen.ExtractCompositeDefaults(schema) {
		output.CompositeDefaults = append(output.CompositeDefaults, CompositeDefaultInfo{
			FunctionName: "default" + codegen.ToPascalCase(def.Name),
			Type:         def.Type,
			JSONLiteral:  strconv.Quote(def.CanonicalJSON),
		})
	}

	enumLookup := buildEnumLookup(output.Enums, imported.enumNames)

	objectTypes := codegen.ExtractTypes(schema, codegenScalars, extraction, localObjectRoles...)
	objectTypes = codegen.AddVersionFields(objectTypes, extraction)
	inputTypes := codegen.ExtractTypes(schema, codegenScalars, extraction, ir.RoleAPIInput)

	unionNames := make(map[string]bool, len(output.Unions))
	for _, u := range output.Unions {
		unionNames[u.Name] = true
	}
	for _, imported := range output.ImportedTypes {
		if imported.IsUnion {
			unionNames[imported.Name] = true
		}
	}
	keepNullJSONList := opts.Naming.TypeScript.KeepsNullJSONListElements()
	output.Types = convertTypes(objectTypes, output.Scalars, enumLookup, unionNames, keepNullJSONList)
	output.Types = append(output.Types, convertTypes(inputTypes, output.Scalars, enumLookup, unionNames, keepNullJSONList)...)
	if opts.Naming.TypeScript.WritesLimitConstants() {
		setFieldLimits(output.Types[:len(objectTypes)], objectTypes)
		setFieldLimits(output.Types[len(objectTypes):], inputTypes)
		output.ArgumentLimits = operationArgumentLimits(codegen.ExtractArgumentLimits(schema))
		if err := checkLimitNames(output); err != nil {
			return nil, err
		}
	}
	if opts.Naming.TypeScript.WritesEnumTextConstants() {
		output.EnumText = true
		if err := checkEnumTextNames(output); err != nil {
			return nil, err
		}
	}
	if opts.Naming.TypeScript.WritesUnionValidatorModules() && len(output.Unions) > 0 {
		output.UnionModules = true
		if err := checkUnionModuleNames(output); err != nil {
			return nil, err
		}
	}
	if err := annotateVariantFields(output.Types, schema, opts.Dependencies); err != nil {
		return nil, err
	}
	output.HasVersionedTypes = codegen.HasHistoryTypes(objectTypes)
	if err := annotateUnionMembers(output.Unions, append(append([]codegen.TypeInfo{}, objectTypes...), inputTypes...), output.ImportedTypes, opts.Dependencies, enumLookup); err != nil {
		return nil, err
	}
	if len(output.Unions) > 0 {
		model, err := codegen.BuildReadModel(schema, opts.Dependencies)
		if err != nil {
			return nil, err
		}
		output.UnionReads = buildUnionReads(model, output.Scalars)
	}

	if output.VersionGraphs, err = versionGraphs(schema, opts.Actor.ImportPermission); err != nil {
		return nil, err
	}
	if output.IdentityDescriptor, err = identityDescriptor(schema); err != nil {
		return nil, err
	}
	if output.StateMachines, err = stateMachines(schema, imported.enumDefs); err != nil {
		return nil, err
	}
	if output.Behaviors, err = behaviortypes.Build(schema, opts.Registry); err != nil {
		return nil, err
	}
	if len(output.Behaviors) > 0 {
		output.BehaviorsSource = renderBehaviors(output.Behaviors)
	}
	if output.Queues, err = TypeScriptQueues(schema, opts.SQLite); err != nil {
		return nil, err
	}
	if !opts.NoPostgres || opts.SQLite {
		// A projection's row is the ORM's type alone (D90): its fields'
		// types are written as a table's are, and no ./types entry holds it.
		projections := convertTypes(codegen.ExtractTypes(schema, codegenScalars, extraction, ir.RoleProjection), output.Scalars, enumLookup, unionNames, keepNullJSONList)
		if output.ORM, err = typeScriptORM(schema, opts, output, projections); err != nil {
			return nil, err
		}
	}

	return output, nil
}

// buildEnumLookup reports whether a type name refers to a local or imported enum.
func buildEnumLookup(localEnums []codegen.EnumInfo, importedEnumNames map[string]bool) codegen.EnumLookup {
	known := make(map[string]struct{}, len(localEnums)+len(importedEnumNames))
	for _, e := range localEnums {
		known[e.Name] = struct{}{}
	}
	for name := range importedEnumNames {
		known[name] = struct{}{}
	}
	return func(typeName string) bool {
		_, ok := known[typeName]
		return ok
	}
}

// convertScalars converts codegen.ScalarInfo to tsgen.ScalarInfo.
func convertScalars(codegenScalars []codegen.ScalarInfo) []ScalarInfo {
	scalars := make([]ScalarInfo, len(codegenScalars))
	for i, s := range codegenScalars {
		scalars[i] = ScalarInfo{
			ScalarInfo:       s,
			Doc:              codegen.DocText(s.Description, s.Comment),
			HasJSONParse:     s.HasCustomParse && s.Traits.IsJSONLike,
			IsIntegerLike:    s.Traits.IsIntegerLike,
			HasParseFromJSON: s.HasCustomParse && s.TargetType == "JSDate",
			IsAnyJSON:        s.Traits.IsAnyJSON,
			StructuredJSON:   s.Traits.StructuredJSON,
			UsesLibValidate:  s.HasCustomValidate || s.Traits.StructuredJSON != "",
		}
	}
	return scalars
}

// convertUnions converts codegen.UnionInfo to tsgen.UnionInfo. A union
// dispatches by its discriminator when it has one and every member gives it
// a @default, the rule of typegen's Go wrapper.
func convertUnions(codegenUnions []codegen.UnionInfo) []UnionInfo {
	unions := make([]UnionInfo, len(codegenUnions))
	for i, u := range codegenUnions {
		members := make([]UnionMemberInfo, len(u.Members))
		byDiscriminator := u.Discriminator != "" && len(u.Members) > 0
		for j, m := range u.Members {
			members[j] = UnionMemberInfo{Name: m.Name, DiscriminatorValue: m.DiscriminatorValue}
			if m.DiscriminatorValue == "" {
				byDiscriminator = false
			}
		}
		unions[i] = UnionInfo{
			Name:                    u.Name,
			Doc:                     u.Doc(),
			Types:                   u.Types,
			Discriminator:           u.Discriminator,
			DispatchByDiscriminator: byDiscriminator,
			Members:                 members,
			By:                      u.By,
			Arms:                    u.ArmIndexes(),
		}
	}
	return unions
}

// annotateVariantFields marks each field of a variant union (D149) in
// types with its sibling, read from the schema's own type of that name or
// input. A field whose sibling breaks the rules, which only a dependency's
// union can reach past the loader, fails the build.
func annotateVariantFields(types []TypeInfo, schema *ir.Schema, dependencies map[string]*ir.Schema) error {
	for i := range types {
		t := &types[i]
		td := schema.Types[t.Name]
		if td == nil {
			td = schema.Inputs[t.Name]
		}
		variants, err := codegen.VariantFieldsOf(td, schema, dependencies)
		if err != nil {
			return fmt.Errorf("tsgen: %w", err)
		}
		for _, v := range variants {
			for j := range t.Fields {
				if t.Fields[j].Name == v.Field.Name {
					t.Fields[j].Variant = &VariantInfo{ByKey: v.ByKey()}
				}
			}
		}
	}
	return nil
}

// annotateUnionMembers sets where each union member's parser is imported
// from and, for a union without discriminator dispatch, the member's shape
// from codegen.UnionShapes, as typegen and rustgen set it for the Go and Rust
// decoders. A member this package generates (types) reads its fields there;
// a member imported from a dependency reads them from the schema that
// declares it, and its parser comes from that package's validators.
func annotateUnionMembers(unions []UnionInfo, types []codegen.TypeInfo, imported []ImportedTypeInfo, dependencies map[string]*ir.Schema, enumLookup codegen.EnumLookup) error {
	fieldsByType := make(map[string][]codegen.FieldInfo, len(types))
	for _, typeInfo := range types {
		fieldsByType[typeInfo.Name] = typeInfo.Fields
	}
	importedByName := make(map[string]ImportedTypeInfo, len(imported))
	for _, info := range imported {
		importedByName[info.Name] = info
	}
	for u := range unions {
		union := &unions[u]
		members := make([][]codegen.FieldInfo, len(union.Members))
		for i := range union.Members {
			member := &union.Members[i]
			if fields, ok := fieldsByType[member.Name]; ok {
				member.Module = "./types/" + typeFileName(member.Name)
				members[i] = fields
				continue
			}
			info, ok := importedByName[member.Name]
			if !ok || !info.IsObject || !info.HasValidators {
				return fmt.Errorf("tsgen: union %s member %s is not an object type this package generates or imports", union.Name, member.Name)
			}
			member.Module = info.ImportPackage + "/validators"
			members[i] = dependencyTypeFields(member.Name, dependencies)
		}
		if union.DispatchByDiscriminator {
			continue
		}
		for i, shape := range codegen.UnionShapes(members, enumLookup) {
			union.Members[i].Fields = shape.Fields
			union.Members[i].Tags = shape.Tags
		}
	}
	return nil
}

// dependencyTypeFields returns the fields of the type a dependency schema
// declares by name, as codegen.UnionShapes reads them, or nil when none
// declares it.
func dependencyTypeFields(name string, dependencies map[string]*ir.Schema) []codegen.FieldInfo {
	for _, depName := range sortedSchemaNames(dependencies) {
		def := dependencies[depName].Types[name]
		if def == nil {
			continue
		}
		var fields []codegen.FieldInfo
		for _, field := range def.Fields {
			if field == nil {
				continue
			}
			fields = append(fields, codegen.FieldInfo{
				Name:    field.Name,
				Type:    field.TypeRef.Name,
				IsArray: field.TypeRef.IsArray,
				IsMap:   field.TypeRef.IsMap,
				Default: field.Default,
			})
		}
		return fields
	}
	return nil
}

// sortedSchemaNames returns the keys of schemas in order.
func sortedSchemaNames(schemas map[string]*ir.Schema) []string {
	names := make([]string, 0, len(schemas))
	for name, schema := range schemas {
		if schema != nil {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

// convertTypes converts codegen.TypeInfo to tsgen.TypeInfo. unionNames are
// the local and imported unions, whose fields are union fields.
func convertTypes(codegenTypes []codegen.TypeInfo, scalars []ScalarInfo, enumLookup codegen.EnumLookup, unionNames map[string]bool, keepNullJSONList bool) []TypeInfo {
	scalarMap := make(map[string]*ScalarInfo, len(scalars))
	for i := range scalars {
		scalarMap[scalars[i].Name] = &scalars[i]
	}

	types := make([]TypeInfo, len(codegenTypes))
	for i, t := range codegenTypes {
		fields := convertFields(t.Fields, scalarMap, enumLookup, unionNames, keepNullJSONList)
		hasDefaults := false
		for _, f := range fields {
			if f.HasDefault && f.DefaultLiteral != "" {
				hasDefaults = true
				break
			}
		}
		types[i] = TypeInfo{
			Name:               t.Name,
			Owner:              t.Owner,
			Role:               t.Role,
			Doc:                t.Doc(),
			Fields:             fields,
			StrictJSON:         t.StrictJSON,
			AllowUnknownFields: t.AllowUnknownFields,
			HasDefaults:        hasDefaults,
		}
	}
	return types
}

// convertFields converts codegen.FieldInfo to tsgen.FieldInfo.
func convertFields(codegenFields []codegen.FieldInfo, scalarMap map[string]*ScalarInfo, enumLookup codegen.EnumLookup, unionNames map[string]bool, keepNullJSONList bool) []FieldInfo {
	fields := make([]FieldInfo, len(codegenFields))
	for i, f := range codegenFields {
		var scalarInfo *ScalarInfo
		if f.IsScalar {
			scalarInfo = scalarMap[f.Type]
		}

		field := FieldInfo{
			Name:                  f.Name,
			TSName:                f.TargetName,
			Type:                  f.Type,
			TSType:                f.TargetType,
			Required:              f.Required,
			RequiredNull:          f.RequiredNull,
			InternalMetadata:      f.InternalMetadata,
			Secret:                f.Secret,
			IsArray:               f.IsArray,
			IsArrayOfArrays:       f.IsArrayOfArrays,
			IsMap:                 f.IsMap,
			IsScalar:              f.IsScalar,
			Doc:                   f.Doc(),
			ScalarInfo:            scalarInfo,
			Validations:           f.Validations,
			Digits:                f.Digits,
			KeepsNullJSONElements: keepNullJSONList && f.IsArray && !f.IsMap && f.IsScalar && scalarInfo != nil && scalarInfo.IsAnyJSON,
			IsUnion:               !f.IsScalar && (f.IsUnion || unionNames[f.Type]),
		}

		if f.Default != nil {
			kind := codegen.ClassifyDefault(f, enumLookup)
			if kind != codegen.DefaultLiteralUnknown {
				if literal, ok := formatTSDefaultLiteral(*f.Default, kind, field); ok && literal != "" {
					if field.IsScalar && kind != codegen.DefaultLiteralEmptyArray && kind != codegen.DefaultLiteralEmptyMap {
						// A literal does not assign to a branded scalar, so
						// it is cast the way an enum default is.
						literal += " as " + field.TSType
						field.DefaultScalarCast = field.TSType
					}
					field.HasDefault = true
					field.DefaultLiteral = literal
					field.OmitEmpty = f.OmitEmpty && f.Required && (kind == codegen.DefaultLiteralEmptyArray || kind == codegen.DefaultLiteralEmptyMap)
				}
			}
		}

		fields[i] = field
	}
	return fields
}

// inferTSType infers a TypeScript type from the host-language primitive when
// the scalar has no TypeScript TypeMappings entry.
func inferTSType(primitive ir.LanguagePrimitive, scalarName string) string {
	traits := codegen.GuessScalarTraits(scalarName)
	switch primitive {
	case ir.LanguageString:
		if traits.IsDateTimeLike {
			return "JSDate"
		}
		if traits.IsJSONLike || traits.IsObjectLike {
			return "Record<string, any>"
		}
		if traits.IsLocationLike {
			return "{ lat: number; lon: number }"
		}
		return "string"
	case ir.LanguageNumber:
		return "number"
	case ir.LanguageBoolean:
		return "boolean"
	case ir.LanguageObject:
		return "Record<string, any>"
	}
	return "string"
}

// fieldTypeMapperTS maps IR type references to TypeScript types.
func fieldTypeMapperTS(typeName string, arrayDepth int, isMap bool, isRequired bool, scalarMap codegen.ScalarMap) string {
	valueType := fieldValueTypeMapperTS(typeName, arrayDepth, isMap, isRequired, scalarMap)
	if !isMap {
		return valueType
	}
	return "Record<string, " + valueType + ">"
}

func fieldValueTypeMapperTS(typeName string, arrayDepth int, inMap bool, isRequired bool, scalarMap codegen.ScalarMap) string {
	if arrayDepth > 0 {
		elemType := fieldValueTypeMapperTS(typeName, 0, false, true, scalarMap)
		if inMap && !isRequired {
			elemType = "(" + elemType + " | null)"
		}
		return codegen.WrapArray(elemType, arrayDepth, func(elem string) string { return elem + "[]" })
	}

	var resolvedType string
	if scalar, ok := scalarMap[typeName]; ok {
		// A scalar field is typed by the scalar's symbol (ContactEmail,
		// IdentityUUID, GenericJSON), which types/scalars.ts re-exports, not
		// by its base type, so a plain string does not assign to a brand.
		resolvedType = scalar.Tokens.Symbol
	} else {
		switch typeName {
		case codegen.PrimitiveString:
			resolvedType = "string"
		case codegen.PrimitiveNumber:
			resolvedType = "number"
		case codegen.PrimitiveBoolean:
			resolvedType = "boolean"
		default:
			resolvedType = typeName
		}
	}

	if inMap && !isRequired {
		return resolvedType + " | null"
	}

	return resolvedType
}

// builtinTSTypeNames are TypeScript type names not exported from the types package.
var builtinTSTypeNames = map[string]bool{
	"string": true, "number": true, "boolean": true,
	"Date": true, "Object": true,
}

// isImportableType returns true if the type name can be imported (not a
// primitive, generic, array, or composite type expression).
func isImportableType(typeName string) bool {
	if builtinTSTypeNames[typeName] {
		return false
	}
	if strings.Contains(typeName, "<") || strings.Contains(typeName, ">") {
		return false
	}
	if strings.HasSuffix(typeName, "[]") {
		return false
	}
	if strings.Contains(typeName, "|") || strings.Contains(typeName, "&") || strings.Contains(typeName, "{") {
		return false
	}
	return true
}
