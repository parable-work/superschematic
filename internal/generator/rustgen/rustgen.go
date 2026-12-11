// Package rustgen generates the Rust type crate for a schema: scalar
// aliases (scalars.rs), enums (enums.rs), serde structs (types.rs), union
// enums (unions.rs), and the Cargo.toml / lib.rs crate scaffolding.
//
// This is the v2 port of the v1 rustgen generator onto the refactored Schema
// IR: types are selected by TypeDef.Role, inherited fields arrive
// pre-flattened, imported definitions come from the schema's named imports
// plus loaded dependency schemas (no wildcard-import or owner-path
// heuristics), union serde tagging derives from the IR's discriminator
// detection instead of GraphQL's __typename, and node comments become doc
// comments.
package rustgen

import (
	"embed"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"unicode"

	"github.com/parable-work/superschematic/internal/generator/behaviortypes"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/rustutil"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	"github.com/parable-work/superschematic/internal/loader/verify"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

//go:embed templates/*.tmpl
var templatesFS embed.FS

// localObjectRoles are the type roles emitted as Rust structs.
var localObjectRoles = []ir.Role{ir.RoleDBTable, ir.RoleAPIView, ir.RoleEmbeddedStruct}

// ScalarInfo holds information about a scalar type for Rust generation.
type ScalarInfo struct {
	// Name is the identifier-safe Rust alias symbol (e.g. "IdentityUUID").
	Name string

	// CanonicalName is the schema's scalar identity (e.g. "Identity.UUID").
	CanonicalName string

	// RustType is the aliased Rust type expression.
	RustType string

	Doc                string
	HasCustomNormalize bool
	HasCustomValidate  bool
	HasCustomParse     bool
}

// FieldInfo holds information about a struct field for Rust generation.
type FieldInfo struct {
	Name        string
	RustName    string
	Type        string
	RustType    string
	SerdeRename string
	Required    bool
	Secret      bool
	IsArray     bool
	IsMap       bool
	IsScalar    bool
	IsUnion     bool
	Doc         string

	// PreserveJSON is true for a Generic.JSON field: it decodes through the
	// scalar crate's lossless JSON adapter (JSONFieldAdapter), which keeps
	// every number exactly as written.
	PreserveJSON bool

	// KeepsJSONNull is true for an optional single Generic.JSON field, whose
	// null is a value apart from absent: it decodes through
	// OptionalJSONFieldAdapter, so a present null is Some(Value::Null) and
	// only an absent key is None. It is false for every field under
	// rust.optional_json_null = "absent", where such a field decodes
	// through JSONFieldAdapter and a null is None.
	KeepsJSONNull bool

	// IsVersion marks the _version metadata field of a versioned table. It
	// is always written and reads as 0 when absent, as Go decodes it.
	IsVersion bool

	// SkipSerializing is true for union discriminator fields with a
	// renderable default. The enum wrapper writes the tag key, and the
	// default reconstructs the member field during deserialization.
	SkipSerializing bool

	// WriteNull writes the optional field's None as null (@writeNull): the
	// field has no skip_serializing_if.
	WriteNull bool

	// SkipIfEmpty is the is_empty function that leaves the required list or
	// map out of the JSON when it is empty (@omitEmpty), such as
	// "Vec::is_empty". Empty for every other field.
	SkipIfEmpty string

	// OrderedKeys holds the map in a BTreeMap (@orderedKeys), whose keys
	// serde writes in order.
	OrderedKeys bool

	// HasDefault is true when @default was declared on the field and a
	// Rust literal could be produced for it.
	HasDefault bool

	// DefaultLiteral is the Rust expression returned by the per-field
	// default helper, e.g. "8080_i64", "\"hello\".to_string()".
	DefaultLiteral string

	// DefaultFnName is the snake_case name of the generated free function
	// used by serde via #[serde(default = "...")].
	DefaultFnName string

	// ScalarRustType is the Rust type the alias of a scalar-typed field
	// stands for: i64 for GenericInt64, String for TemporalDuration. A
	// default literal is typed by it (rustValueType).
	ScalarRustType string

	// Rules are the rules the field declares with Validate<>, which the
	// type's validate() checks (validateRules).
	Rules []codegen.ValidationRule

	// Limits are the limits the field declares with Validate<>, each
	// merged with its scalar's (codegen.EffectiveLimits): the bounds
	// validate() checks and the limit constants hold.
	Limits []codegen.FieldLimit
}

// TypeInfo holds information about a complex type for Rust generation.
type TypeInfo struct {
	Name   string
	Owner  string
	Role   ir.Role
	Doc    string
	Fields []FieldInfo

	// HasDefaults is true when at least one field on this type has a
	// usable DefaultLiteral and every remaining required field has a Rust
	// type known to implement Default. The template uses this to decide
	// whether to emit a Default impl alongside the struct.
	HasDefaults bool

	// DenyUnknownFields emits #[serde(deny_unknown_fields)] on the struct,
	// for @denyUnknownFields and for @strictJSON.
	DenyUnknownFields bool

	// Variants are the type's variant fields (D149). With any, the struct
	// deserializes through WireName, the same struct with each variant field
	// held as JSON (WireFields), which TryFrom decodes as the member its
	// sibling names.
	Variants   []RustVariant
	WireName   string
	WireFields []FieldInfo

	// LimitConsts are the associated constants of the limits the type's
	// fields declare (D160), written under rust.limit_constants = "on".
	LimitConsts []LimitConst

	// ValidateBody is the statements of the type's validate(), written
	// under rust.validate_methods = "on". Empty for a type with no rule to
	// check, whose validate() returns an empty map.
	ValidateBody string
}

// RustVariant is a variant field (codegen.VariantField) as the type's
// TryFrom of its wire struct reads it: the field and its sibling by their
// Rust names, the union, and whether the field is required.
type RustVariant struct {
	Field    string
	By       string
	Union    string
	Required bool
	// KeepsNull is whether the wire field reads through the lossless JSON
	// adapter, as a union that reaches a Generic.JSON field does. An
	// optional one then reads a present null as Some(Value::Null), or as
	// None under rust.optional_json_null = "absent"; TryFrom reads both as
	// no member.
	KeepsNull bool
}

// IsVariant reports whether field is one of the type's variant fields.
func (t TypeInfo) IsVariant(field string) bool {
	for _, v := range t.Variants {
		if v.Field == field {
			return true
		}
	}
	return false
}

// HasSecret reports whether any field on the type carries Secret<T>.
func (t TypeInfo) HasSecret() bool {
	for _, f := range t.Fields {
		if f.Secret {
			return true
		}
	}
	return false
}

// DebugName returns the field label printed by a generated fmt::Debug impl
// (without any raw-identifier `r#` prefix).
func (f FieldInfo) DebugName() string {
	return strings.TrimPrefix(f.RustName, "r#")
}

// UnionInfo holds information about a union type for Rust generation.
type UnionInfo struct {
	Name  string
	Doc   string
	Types []string

	// Discriminator is the shared member field used for serde's internal
	// tagging. Unions without a discriminator are emitted as untagged and
	// decoded by member shape (annotateShapeDispatch).
	Discriminator string

	// Members pairs each member type with its serde tag value. TagValue is
	// the member's discriminator literal from @default.
	Members []UnionMemberInfo

	// PreserveJSON is true when a member reaches a Generic.JSON field. A
	// union buffers its input before it picks a member, so it reads that
	// buffer through the lossless JSON adapter too.
	PreserveJSON bool

	// By and Arms make the union a variant union (D149): from_variant decodes
	// the member a sibling's value names, and validate_<union>_by validates
	// it.
	By   string
	Arms []codegen.UnionArmIndex
}

// UnionMemberInfo holds per-member serde tagging metadata.
type UnionMemberInfo struct {
	Name     string
	TagValue string

	// Fields and Tags are set only for untagged unions; see
	// annotateShapeDispatch. Fields lists the member's JSON field names.
	Fields []string
	Tags   []codegen.UnionTag
}

// ImportedTypeInfo holds alias metadata for definitions owned by a
// dependency crate. Object types, enums, and unions all become `pub type`
// aliases.
type ImportedTypeInfo struct {
	Name        string
	Doc         string
	ImportAlias string
}

// TypeImport describes a crate import required by imported aliases.
type TypeImport struct {
	Alias          string
	CrateName      string
	CrateModule    string
	DependencyName string
}

// CargoDependency describes a path dependency entry in Cargo.toml.
type CargoDependency struct {
	Name         string
	RelativePath string
}

// ExternalCrateDep describes a third-party crate dependency required by
// generated types.
type ExternalCrateDep struct {
	Name     string
	Version  string
	Features []string
}

// ModuleOutput contains all generated code for a Rust types crate.
type ModuleOutput struct {
	// RuntimeSchemas holds, per @jsonField payload type, the IR document
	// with that type as root and every definition it reaches, written as
	// schemas/<Type>.json next to the crate's sources.
	RuntimeSchemas    map[string][]byte
	CrateName         string
	SchemaName        string
	Scalars           []ScalarInfo
	Types             []TypeInfo
	ImportedTypes     []ImportedTypeInfo
	TypeImports       []TypeImport
	CargoDependencies []CargoDependency
	ExternalCrateDeps []ExternalCrateDep
	Unions            []UnionInfo
	Enums             []codegen.EnumInfo
	CompositeDefaults []CompositeDefaultInfo
	Timestamp         string

	HasCustomNormalize bool
	HasCustomValidate  bool
	HasCustomParse     bool

	// UsesScalarLib is true when any generated type references the scalar
	// runtime crate (Naming.ScalarRustCrate).
	UsesScalarLib bool

	// HasVariants is true when a type has a variant field (D149), whose
	// TryFrom reads its sibling through variant_by.
	HasVariants bool

	// HasOptionalJSONFields is true when a field keeps JSON null
	// (FieldInfo.KeepsJSONNull); types.rs then defines its adapter.
	HasOptionalJSONFields bool

	// ScalarLibDepPath is the Cargo.toml path entry for the scalar runtime
	// crate (an extension crate), computed relative to the output
	// directory via SetScalarLibPath.
	ScalarLibDepPath string

	// Naming supplies the crate prefix and the scalar crate coordinates.
	Naming naming.Naming

	// UsesHashMap is true when any field is a map type; types.rs imports
	// std::collections::HashMap for it. A crate whose maps are all
	// @orderedKeys names no HashMap, unless one holds Generic.JSON values.
	UsesHashMap bool

	// UsesBTreeMap is true when any field is an @orderedKeys map; types.rs
	// imports std::collections::BTreeMap for it.
	UsesBTreeMap bool

	// UsesOrderedJSONMap is true when an @orderedKeys map holds Generic.JSON
	// values; types.rs then defines OrderedJSONMapAdapter.
	UsesOrderedJSONMap bool

	// UsesUnions is true when any struct field references a union type;
	// types.rs imports crate::unions only in that case to avoid an
	// unused-import warning.
	UsesUnions bool

	// HasVersionedTypes is true when a DB table is @versioned;
	// types.rs then declares HistoryRecord, whose recorded_at is the scalar
	// crate's DateTime.
	HasVersionedTypes bool

	// VersionGraphs are the typed facades of the graphs the schema
	// declares, each written as src/versiongraph_<name>.rs.
	VersionGraphs []VersionGraphInfo

	// IdentityDescriptor is the schema's identity descriptor (D50) as a
	// Rust raw string literal, the IDENTITY_DESCRIPTOR constant of
	// src/identity.rs. Empty when the schema has no User table.
	IdentityDescriptor string

	// Queues are the schema's @queue classes, sorted by name, each with
	// the descriptor src/queues.rs holds or why it leaves the queue out
	// (D65). Nil writes no src/queues.rs.
	Queues []QueueInfo

	// VersionGraphDepPath is the Cargo.toml path entry for the version
	// graph's Rust engine crate (Naming.VersionGraphRustCrate), relative to
	// the output directory, set by SetVersionGraphPath. Empty names the
	// crate's version instead.
	VersionGraphDepPath string

	// Validators is src/validators.rs: a validator for every scalar the
	// schema uses, every enum a field holds and every type, and a parse for
	// every type. Nil when the crate has none of them.
	Validators *ValidatorsInfo

	// SchemaRuntimeDepPath is the Cargo.toml path entry for the schema
	// runtime crate (Naming.SchemaRuntimeRustCrate) the validators call,
	// relative to the output directory, set by SetSchemaRuntimePath. Empty
	// names the crate's version instead.
	SchemaRuntimeDepPath string

	// ORM is the schema's tables as src/orm.rs types and describes them
	// (D79, D116); nil for a schema with no table.
	ORM *ORMInfo

	// HTTPRuntimeDepPath is the Cargo.toml path entry for the HTTP runtime
	// crate (Naming.HTTPRuntimeRustCrate), whose orm module src/orm.rs
	// runs its tables through, relative to the output directory, set by
	// SetHTTPRuntimePath. Empty names the crate's version instead.
	HTTPRuntimeDepPath string

	// RulesAdapterDepPath and RulesBehaviorsDepPath are the Cargo.toml path
	// entries for the behaviors' adapter and the behaviors' own crate
	// (superschematic-rules-adapter and superschematic-rules-behaviors),
	// through which src/orm.rs writes a table that composes behaviors
	// (D103, D116), relative to the output directory, set by
	// SetRulesPaths. Both crates are unpublished, so a crate with either
	// unset binds no core, and says so (BindsRules).
	RulesAdapterDepPath   string
	RulesBehaviorsDepPath string

	// Behaviors are the types that compose behaviors, each with its
	// <T>Behaviors and the structs and enums its behaviors' fields hold
	// (D58), written as src/behaviors.rs. Nil when no type composes one.
	Behaviors []behaviortypes.Type

	// StateMachines are the schema's @stateMachine declarations (D118),
	// which src/state_machines.rs writes as each one's terminal states and
	// helper. Nil writes no src/state_machines.rs.
	StateMachines []StateMachineInfo

	// HasValidation is true under rust.validate_methods = "on" for a crate
	// with a struct or a union: each has validate(), and
	// src/validation.rs holds what it returns.
	HasValidation bool

	// ArgumentLimits are the limit constants of the schema's own operation
	// arguments, written as src/argument_limits.rs under
	// rust.limit_constants = "on". Nil writes no file.
	ArgumentLimits []ArgumentLimitInfo

	// HasTenancy is true when the schema enables multi-tenancy or declares any
	// @tenantScoped table, projection, query mark, or queue (#923).
	HasTenancy bool
}

// NeedsSchemaRuntime reports whether the crate depends on the schema
// runtime crate: the validators call it, and src/validation.rs takes its
// error and its pattern from it.
func (o *ModuleOutput) NeedsSchemaRuntime() bool {
	return o.Validators != nil || o.HasValidation
}

// CompositeDefaultInfo is one generated fresh-value accessor.
type CompositeDefaultInfo struct {
	FunctionName string
	Type         string
	JSONLiteral  string
}

// Options configures Rust type generation.
type Options struct {
	// SchemaName is the service name (e.g. "web-db").
	SchemaName string

	// Dependencies maps dependency service names to their loaded schemas,
	// used to classify imported symbols.
	Dependencies map[string]*ir.Schema

	// DependencyCrates maps dependency service names to their generated
	// crate names. Defaults to Naming.RustTypesCrate(name).
	DependencyCrates map[string]string

	// Naming supplies the crate prefix and the scalar crate coordinates.
	// Empty fields fall back to naming.Default().
	Naming naming.Naming

	// Registry declares the behaviors the schema's types compose, whose
	// fields src/behaviors.rs types; a schema that composes none needs
	// none.
	Registry *registry.Registry

	// SQLite is whether the DB service lists the sqlite dialect, whose
	// statements each queue's descriptor in queues.rs then carries beside
	// Postgres's (D53, amended), and each table's definition in orm.rs
	// (D116).
	SQLite bool

	// Actor is the DB service's system actor and whether an update needs
	// an acting user (D87), which orm.rs's definitions carry, and its
	// import permission (#1043), which each version graph's facade makes
	// its engine with. The repositories have no import path of their own
	// (#1044).
	Actor sqlutil.Actor

	// Clock stamps the generated output.
	Clock codegen.Clock

	// ConformanceTrace arms ORM conformance metadata such as @stateMachine
	// field names in Table definitions (#928).
	ConformanceTrace bool
}

// Generate generates Rust types from a v2 IR schema.
func Generate(schema *ir.Schema, opts Options) (*ModuleOutput, error) {
	// A table feature of D152 to D159 the Rust types do not carry yet is
	// refused, not dropped (D181).
	if err := verify.RefuseRustTypes(schema, opts.SQLite); err != nil {
		return nil, fmt.Errorf("rustgen: %w", err)
	}
	if opts.Clock == nil {
		opts.Clock = codegen.DefaultClock()
	}
	opts.Naming = opts.Naming.OrDefault()

	output := &ModuleOutput{
		CrateName:  opts.Naming.RustTypesCrate(opts.SchemaName),
		SchemaName: opts.SchemaName,
		Naming:     opts.Naming,
		Timestamp:  opts.Clock.RFC3339(),
	}

	extraction := codegen.ExtractionConfig{
		Language:            "rust",
		PrimitiveMapper:     inferRustType,
		FieldTypeMapper:     fieldTypeMapperRust,
		FieldNameMapper:     toRustFieldName,
		ScalarPostProcessor: refineRustScalarType,
	}

	codegenScalars := codegen.ExtractScalars(schema, extraction)
	output.Scalars = convertScalars(codegenScalars, opts.Naming.ScalarRustCrateIdent())
	for _, scalar := range output.Scalars {
		if scalar.HasCustomNormalize {
			output.HasCustomNormalize = true
		}
		if scalar.HasCustomValidate {
			output.HasCustomValidate = true
		}
		if scalar.HasCustomParse {
			output.HasCustomParse = true
		}
	}

	imported, err := resolveImports(schema, opts)
	if err != nil {
		return nil, err
	}
	output.ImportedTypes = imported.types
	output.TypeImports = imported.imports
	output.CargoDependencies = imported.cargoDependencies

	codegenUnions := codegen.ExtractUnions(schema)
	if err := validateUnionDiscriminatorDefaults(schema, codegenUnions); err != nil {
		return nil, err
	}
	output.Enums = codegen.ExtractEnums(schema)
	output.Unions = convertUnions(codegenUnions)
	for _, def := range codegen.ExtractCompositeDefaults(schema) {
		output.CompositeDefaults = append(output.CompositeDefaults, CompositeDefaultInfo{
			FunctionName: "default_" + codegen.ToSnakeCase(def.Name),
			Type:         def.Type,
			JSONLiteral:  strconv.Quote(def.CanonicalJSON),
		})
	}

	enumLookup := buildEnumLookup(output.Enums, imported.enumNames)
	// Imported enums participate in @default rendering (variant lookup needs
	// their values) but stay out of output.Enums so they are not re-emitted.
	defaultEnums := append(append([]codegen.EnumInfo{}, output.Enums...), imported.enums...)

	// Union member structs must not serialize their discriminator field:
	// the internally-tagged enum wrapper already writes the tag, and a
	// second copy of the key breaks serde round-tripping.
	discriminators := map[string]string{}
	for _, u := range output.Unions {
		if u.Discriminator == "" {
			continue
		}
		for _, member := range u.Types {
			discriminators[member] = u.Discriminator
		}
	}

	objectTypes := codegen.ExtractTypes(schema, codegenScalars, extraction, localObjectRoles...)
	// rust.version_field = "off" leaves the row's version out of the
	// structs; everything that reads it from them follows output.Types.
	if opts.Naming.Rust.WritesVersionField() {
		objectTypes = codegen.AddVersionFields(objectTypes, extraction)
	}
	inputTypes := codegen.ExtractTypes(schema, codegenScalars, extraction, ir.RoleAPIInput)

	scalarTypes := make(map[string]string, len(output.Scalars))
	for _, scalar := range output.Scalars {
		scalarTypes[scalar.CanonicalName] = scalar.RustType
	}
	output.Types = convertTypes(objectTypes, defaultEnums, enumLookup, discriminators, scalarTypes)
	output.Types = append(output.Types, convertTypes(inputTypes, defaultEnums, enumLookup, discriminators, scalarTypes)...)
	if err := annotateVariantTypes(output.Types, schema, opts.Dependencies); err != nil {
		return nil, err
	}
	if opts.Naming.Rust.ReadsOptionalJSONNullAsAbsent() {
		readOptionalJSONNullAsAbsent(output.Types)
	}
	validation, err := annotateValidation(output, imported.enumNames, opts.Naming.Rust)
	if err != nil {
		return nil, err
	}
	if opts.Naming.Rust.WritesLimitConstants() {
		output.ArgumentLimits, err = argumentLimitInfos(codegen.ExtractArgumentLimits(schema), codegen.BuildScalarMap(codegenScalars), validation)
		if err != nil {
			return nil, err
		}
	}
	if err := validateRenderedUnionDiscriminatorDefaults(output.Types, output.Unions); err != nil {
		return nil, err
	}
	if err := annotateShapeDispatch(schema, output.Unions, opts.Dependencies); err != nil {
		return nil, err
	}
	for i := range output.Unions {
		output.Unions[i].PreserveJSON = containsGenericJSON(schema, output.Unions[i].Name, opts.Dependencies, map[string]bool{})
	}

	var readModel *codegen.ReadModel
	if len(output.Unions) > 0 {
		if readModel, err = codegen.BuildReadModel(schema, opts.Dependencies); err != nil {
			return nil, err
		}
	}
	validatedTypes := append(append([]codegen.TypeInfo{}, objectTypes...), inputTypes...)
	if len(codegenScalars) > 0 || len(validatedTypes) > 0 || len(output.Enums) > 0 || len(output.Unions) > 0 {
		output.Validators = buildValidators(validatorInputs{
			schema:          schema,
			scalars:         codegenScalars,
			rustScalars:     output.Scalars,
			types:           validatedTypes,
			rustTypes:       output.Types,
			localEnums:      output.Enums,
			importedEnums:   imported.enums,
			importedObjects: imported.objectValidators,
			unions:          output.Unions,
			importedUnions:  imported.unionValidators,
			dependencies:    opts.Dependencies,
			readModel:       readModel,
			enumLookup:      enumLookup,
			naming:          opts.Naming,
		})
	}

	output.HasVersionedTypes = codegen.HasHistoryTypes(objectTypes)
	if output.VersionGraphs, err = versionGraphs(schema, output.Types, opts.Actor.ImportPermission); err != nil {
		return nil, err
	}
	if output.IdentityDescriptor, err = identityDescriptor(schema); err != nil {
		return nil, err
	}
	if output.StateMachines, err = stateMachines(schema, defaultEnums); err != nil {
		return nil, err
	}
	// A projection's row is the ORM's type alone (D90): its fields' types are
	// written as a table's are, and types.rs does not emit it.
	projectionTypes := codegen.ExtractTypes(schema, codegenScalars, extraction, ir.RoleProjection)
	projections := convertTypes(projectionTypes, defaultEnums, enumLookup, discriminators, scalarTypes)
	if output.ORM, err = rustORM(schema, opts, output, projections); err != nil {
		return nil, err
	}
	if output.Queues, err = RustQueues(schema, opts.SQLite); err != nil {
		return nil, err
	}
	attachQueueEnqueueFields(output.Queues, output.Types)
	output.HasTenancy = schema.HasTenancy()
	if !output.HasTenancy {
		for _, q := range output.Queues {
			if q.Descriptor.TenantScoped {
				output.HasTenancy = true
				break
			}
		}
	}
	if output.ORM != nil {
		if output.ORM.HasTenancy {
			output.HasTenancy = true
		} else if output.HasTenancy {
			output.ORM.HasTenancy = true
		}
	}
	if output.Behaviors, err = behaviortypes.Build(schema, opts.Registry); err != nil {
		return nil, err
	}
	if err := checkBehaviorNames(output.Behaviors); err != nil {
		return nil, err
	}
	if err := checkOperationNames(output); err != nil {
		return nil, err
	}
	output.UsesHashMap, output.UsesBTreeMap, output.UsesOrderedJSONMap = mapUse(output.Types)
	output.UsesUnions = hasUnionFields(output.Types) || (output.ORM != nil && output.ORM.HasVariants)
	output.HasOptionalJSONFields = hasOptionalJSONFields(output.Types)
	for _, t := range output.Types {
		output.HasVariants = output.HasVariants || len(t.Variants) > 0
	}
	output.ExternalCrateDeps = collectExternalCrateDeps(output)
	output.UsesScalarLib = usesScalarLib(output)
	output.RuntimeSchemas, err = runtimeSchemas(schema, opts.Dependencies)
	if err != nil {
		return nil, err
	}

	return output, nil
}

// SetScalarLibPath computes the Cargo.toml path entry for the scalar
// library's crate relative to outputDir. An unset path emits no path entry.
func SetScalarLibPath(output *ModuleOutput, paths naming.LocalPaths, outputDir string) error {
	rel, err := naming.RelPath(outputDir, paths.ScalarRust)
	if err != nil {
		return fmt.Errorf("scalar library crate path: %w", err)
	}
	output.ScalarLibDepPath = rel
	return nil
}

// SetSchemaRuntimePath computes the Cargo.toml path entry for the schema
// runtime crate relative to outputDir. An unset path emits no path entry.
func SetSchemaRuntimePath(output *ModuleOutput, paths naming.LocalPaths, outputDir string) error {
	rel, err := naming.RelPath(outputDir, paths.SchemaRuntimeRust)
	if err != nil {
		return fmt.Errorf("schema runtime crate path: %w", err)
	}
	output.SchemaRuntimeDepPath = rel
	return nil
}

// SetHTTPRuntimePath points the HTTP runtime crate the repositories run
// through at its directory under paths, relative to outputDir.
func SetHTTPRuntimePath(output *ModuleOutput, paths naming.LocalPaths, outputDir string) error {
	rel, err := naming.RelPath(outputDir, paths.HTTPRuntimeRust)
	if err != nil {
		return fmt.Errorf("http runtime crate path: %w", err)
	}
	output.HTTPRuntimeDepPath = rel
	return nil
}

// SetRulesPaths points the behaviors' adapter and the behaviors' crate,
// through which the repositories write a table that composes behaviors
// (D103, D116), at their directories under paths, relative to outputDir.
// Either left unset in paths leaves the crate binding no core.
func SetRulesPaths(output *ModuleOutput, paths naming.LocalPaths, outputDir string) error {
	adapter, err := naming.RelPath(outputDir, paths.RulesAdapterRust)
	if err != nil {
		return fmt.Errorf("behaviors' adapter crate path: %w", err)
	}
	behaviors, err := naming.RelPath(outputDir, paths.RulesBehaviorsRust)
	if err != nil {
		return fmt.Errorf("behaviors' crate path: %w", err)
	}
	output.RulesAdapterDepPath, output.RulesBehaviorsDepPath = adapter, behaviors
	return nil
}

// RulesAdapterCrate and RulesBehaviorsCrate are the unpublished crates the
// repositories of a database with a table that composes behaviors run its
// writes through (D103, D116): the adapter, the pure core's host loop in
// the caller's transaction, and the behaviors, which build the core.
const (
	RulesAdapterCrate   = "superschematic-rules-adapter"
	RulesBehaviorsCrate = "superschematic-rules-behaviors"
)

// BindsRules reports whether src/orm.rs binds the behaviors' core to its
// repositories (D103, D116): the schema has a table that composes
// behaviors, and the build names both unpublished crates the binding
// depends on by path.
func (o *ModuleOutput) BindsRules() bool {
	return o.ORM != nil && o.ORM.Rules && o.RulesAdapterDepPath != "" && o.RulesBehaviorsDepPath != ""
}

// HTTPRuntimeIdent is the HTTP runtime crate as a Rust path names it.
func (o *ModuleOutput) HTTPRuntimeIdent() string {
	return strings.ReplaceAll(o.Naming.HTTPRuntimeRustCrate, "-", "_")
}

// SetLocalPaths points every runtime crate the types crate depends on at
// its directory under paths: the scalar library, the version graph's
// engine, the schema runtime, the HTTP runtime and the behaviors' two
// crates. An unset path names the crate's version instead, but the
// behaviors' crates', which have none: a crate without them binds no core.
func SetLocalPaths(output *ModuleOutput, paths naming.LocalPaths, outputDir string) error {
	if err := SetScalarLibPath(output, paths, outputDir); err != nil {
		return err
	}
	if err := SetVersionGraphPath(output, paths, outputDir); err != nil {
		return err
	}
	if err := SetHTTPRuntimePath(output, paths, outputDir); err != nil {
		return err
	}
	if err := SetRulesPaths(output, paths, outputDir); err != nil {
		return err
	}
	return SetSchemaRuntimePath(output, paths, outputDir)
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

// convertScalars converts codegen.ScalarInfo to rustgen.ScalarInfo.
func convertScalars(codegenScalars []codegen.ScalarInfo, scalarCrate string) []ScalarInfo {
	scalars := make([]ScalarInfo, len(codegenScalars))
	for i, s := range codegenScalars {
		name := strings.TrimSpace(s.Tokens.Symbol)
		if name == "" {
			name = s.Name
		}
		scalars[i] = ScalarInfo{
			Name:               name,
			CanonicalName:      s.Name,
			RustType:           remapScalarLibType(s.TargetType, s, scalarCrate),
			Doc:                codegen.DocText(s.Description, s.Comment),
			HasCustomNormalize: s.HasCustomNormalize,
			HasCustomValidate:  s.HasCustomValidate,
			HasCustomParse:     s.HasCustomParse,
		}
	}
	return scalars
}

// convertUnions converts codegen.UnionInfo to rustgen.UnionInfo.
func convertUnions(codegenUnions []codegen.UnionInfo) []UnionInfo {
	unions := make([]UnionInfo, len(codegenUnions))
	for i, u := range codegenUnions {
		members := make([]UnionMemberInfo, len(u.Types))
		for j, typeName := range u.Types {
			tagValue := ""
			if u.Discriminator != "" && j < len(u.Members) {
				tagValue = u.Members[j].DiscriminatorValue
			}
			members[j] = UnionMemberInfo{Name: typeName, TagValue: tagValue}
		}
		unions[i] = UnionInfo{
			Name:          u.Name,
			Doc:           u.Doc(),
			Types:         u.Types,
			Discriminator: u.Discriminator,
			Members:       members,
			By:            u.By,
			Arms:          u.ArmIndexes(),
		}
	}
	return unions
}

// annotateVariantTypes gives each type with a variant field (D149) its wire
// struct: the same fields, each variant field held as JSON, which the
// type's TryFrom decodes as the member its sibling names. A field whose
// sibling breaks the rules, which only a dependency's union can reach past
// the loader, fails the build.
func annotateVariantTypes(types []TypeInfo, schema *ir.Schema, dependencies map[string]*ir.Schema) error {
	for i := range types {
		t := &types[i]
		td := schema.Types[t.Name]
		if td == nil {
			td = schema.Inputs[t.Name]
		}
		variants, err := codegen.VariantFieldsOf(td, schema, dependencies)
		if err != nil {
			return fmt.Errorf("rustgen: %w", err)
		}
		if len(variants) == 0 {
			continue
		}
		rustName := map[string]string{}
		for _, f := range t.Fields {
			rustName[f.Name] = f.RustName
		}
		preserve := func(union string) bool {
			return containsGenericJSON(schema, union, dependencies, map[string]bool{})
		}
		byField := map[string]RustVariant{}
		for _, v := range variants {
			rv := RustVariant{
				Field:     rustName[v.Field.Name],
				By:        rustName[v.By.Name],
				Union:     v.Union.Name,
				Required:  v.Field.Required,
				KeepsNull: preserve(v.Union.Name),
			}
			t.Variants = append(t.Variants, rv)
			byField[v.Field.Name] = rv
		}
		t.WireName = t.Name + "Wire"
		for _, f := range t.Fields {
			if rv, ok := byField[f.Name]; ok {
				f.RustType = "Option<serde_json::Value>"
				if rv.Required {
					f.RustType = "serde_json::Value"
				}
				f.PreserveJSON = rv.KeepsNull && rv.Required
				f.KeepsJSONNull = rv.KeepsNull && !rv.Required
			}
			t.WireFields = append(t.WireFields, f)
		}
	}
	return nil
}

// annotateShapeDispatch fills Fields and Tags on every member of an untagged
// union from codegen.UnionShapes. serde's untagged derive tries each member
// in turn, and a member's derived Deserialize ignores keys it does not
// declare, so the first member whose required fields are present took every
// payload: two members with the same fields, told apart only by a
// defaulted kind, always decoded as the first. A member may be imported from
// a dependency, so its fields are read from the schema that declares it.
func annotateShapeDispatch(schema *ir.Schema, unions []UnionInfo, dependencies map[string]*ir.Schema) error {
	for u := range unions {
		union := &unions[u]
		if union.Discriminator != "" {
			continue
		}
		// A member field's type is resolved where the member is declared,
		// which for an imported member is its dependency.
		enums := map[string]bool{}
		members := make([][]codegen.FieldInfo, len(union.Members))
		for i, member := range union.Members {
			owner := runtimeSymbolOwner(schema, member.Name, dependencies, map[string]bool{})
			var def *ir.TypeDef
			if owner != nil {
				def = owner.Types[member.Name]
			}
			if def == nil {
				return fmt.Errorf("union %s member %s is not a type this crate declares or imports", union.Name, member.Name)
			}
			for _, field := range def.Fields {
				if field == nil {
					continue
				}
				if typeOwner := runtimeSymbolOwner(owner, field.TypeRef.Name, dependencies, map[string]bool{}); typeOwner != nil && typeOwner.Enums[field.TypeRef.Name] != nil {
					enums[field.TypeRef.Name] = true
				}
				members[i] = append(members[i], codegen.FieldInfo{
					Name:    field.Name,
					Type:    field.TypeRef.Name,
					IsArray: field.TypeRef.IsArray,
					IsMap:   field.TypeRef.IsMap,
					Default: field.Default,
				})
			}
		}
		for i, shape := range codegen.UnionShapes(members, func(typeName string) bool { return enums[typeName] }) {
			union.Members[i].Fields = shape.Fields
			union.Members[i].Tags = shape.Tags
		}
	}
	return nil
}

func validateUnionDiscriminatorDefaults(schema *ir.Schema, unions []codegen.UnionInfo) error {
	for _, union := range unions {
		if union.Discriminator == "" {
			continue
		}
		for _, memberName := range union.Types {
			member := schema.Types[memberName]
			for _, field := range member.Fields {
				if field.Name == union.Discriminator && field.InternalMetadata {
					if field.Default == nil {
						return fmt.Errorf(
							"union %q member %q discriminator %q must declare @default",
							union.Name,
							memberName,
							union.Discriminator,
						)
					}
					break
				}
			}
		}
	}
	return nil
}

func validateRenderedUnionDiscriminatorDefaults(types []TypeInfo, unions []UnionInfo) error {
	typesByName := make(map[string]TypeInfo, len(types))
	for _, typeInfo := range types {
		typesByName[typeInfo.Name] = typeInfo
	}

	for _, union := range unions {
		if union.Discriminator == "" {
			continue
		}
		for i, memberName := range union.Types {
			member, ok := typesByName[memberName]
			if !ok {
				continue
			}
			for _, field := range member.Fields {
				if field.Name != union.Discriminator || field.HasDefault {
					continue
				}
				defaultValue := ""
				if i < len(union.Members) {
					defaultValue = union.Members[i].TagValue
				}
				return fmt.Errorf(
					"union %q member %q discriminator %q @default %q cannot be rendered as Rust",
					union.Name,
					memberName,
					union.Discriminator,
					defaultValue,
				)
			}
		}
	}
	return nil
}

// convertTypes converts codegen.TypeInfo to rustgen.TypeInfo. scalarTypes
// maps each scalar's schema name to the Rust type its alias stands for.
func convertTypes(codegenTypes []codegen.TypeInfo, enums []codegen.EnumInfo, enumLookup codegen.EnumLookup, discriminators map[string]string, scalarTypes map[string]string) []TypeInfo {
	types := make([]TypeInfo, len(codegenTypes))
	contains := inlineContainment(codegenTypes)
	for i, t := range codegenTypes {
		types[i] = TypeInfo{
			Name:   t.Name,
			Owner:  t.Owner,
			Role:   t.Role,
			Doc:    t.Doc(),
			Fields: make([]FieldInfo, len(t.Fields)),
			// @strictJSON rejects undeclared keys in every language; in Rust
			// that is the attribute @denyUnknownFields sets.
			DenyUnknownFields: t.DenyUnknownFields || t.StrictJSON,
		}

		hasDefaults := false
		for j, f := range t.Fields {
			// Relation fields are optional in serialization types because
			// the related object may not be loaded.
			required := f.Required && !f.IsRelation

			// A struct that holds itself inline, directly or through
			// another struct that holds it back, has no finite size.
			rustType := f.TargetType
			if f.OrderedKeys && f.IsMap {
				rustType = orderedMapType(rustType)
			}
			if rustType == t.Name || reachesInline(contains, rustType, t.Name) {
				rustType = "Box<" + rustType + ">"
			}
			if !required {
				rustType = rustutil.WrapOptionalType(rustType)
			}

			serdeRename := ""
			normalizedFieldName := strings.TrimPrefix(f.TargetName, "r#")
			if normalizedFieldName != f.Name {
				serdeRename = f.Name
			}

			field := FieldInfo{
				Name:        f.Name,
				RustName:    f.TargetName,
				Type:        f.Type,
				RustType:    rustType,
				SerdeRename: serdeRename,
				Required:    required,
				Secret:      f.Secret,
				IsArray:     f.IsArray,
				IsMap:       f.IsMap,
				IsScalar:    f.IsScalar,
				IsUnion:     f.IsUnion,
				Doc:         f.Doc(),
				// The core's any-JSON scalar, as pygen's genericJSONScalar.
				PreserveJSON: f.IsScalar && f.Type == "Generic.JSON",
				IsVersion:    f.Name == "_version" && f.InternalMetadata,
				Rules:        validateRules(f),
				Limits:       f.DeclaredLimits(),
				WriteNull:    f.WriteNull && !required,
				OrderedKeys:  f.OrderedKeys && f.IsMap,
			}
			field.KeepsJSONNull = field.PreserveJSON && !required && !f.IsArray && !f.IsMap
			if f.IsScalar {
				field.ScalarRustType = strings.TrimSpace(scalarTypes[f.Type])
			}

			if f.Default != nil {
				kind := codegen.ClassifyDefault(f, enumLookup)
				if kind != codegen.DefaultLiteralUnknown {
					if literal, ok := formatRustDefaultLiteral(*f.Default, kind, field, enums); ok && literal != "" {
						field.HasDefault = true
						field.DefaultLiteral = literal
						field.DefaultFnName = rustDefaultFnName(t.Name, field)
						hasDefaults = true
					}
				}
			}

			// Only suppress serialization when the default resolved:
			// skipping without a default would make the field impossible
			// to populate on deserialize.
			if field.HasDefault && discriminators[t.Name] == f.Name {
				field.SkipSerializing = true
			}
			// @omitEmpty skips only a field whose default resolved: the
			// default is what reads the absent key back as empty.
			if f.OmitEmpty && required && field.HasDefault {
				field.SkipIfEmpty = emptyCheckPath(rustType)
			}

			types[i].Fields[j] = field
		}

		// Only emit `impl Default for {Name}` when every required field
		// without an @default uses a Rust type known to implement Default.
		// Generated structs / enums in this module are not guaranteed to
		// derive Default, so we conservatively skip the impl rather than
		// produce code that fails to compile downstream.
		canImplDefault := true
		for _, field := range types[i].Fields {
			if field.HasDefault {
				continue
			}
			if !rustTypeHasDefault(field.RustType) {
				canImplDefault = false
				break
			}
		}
		types[i].HasDefaults = hasDefaults && canImplDefault
	}
	return types
}

// inlineContainment maps each generated struct to the structs its fields
// hold inline: a field whose Rust type is another struct's name, not a Vec
// or a map of it.
func inlineContainment(codegenTypes []codegen.TypeInfo) map[string][]string {
	structs := make(map[string]bool, len(codegenTypes))
	for _, t := range codegenTypes {
		structs[t.Name] = true
	}
	contains := make(map[string][]string, len(codegenTypes))
	for _, t := range codegenTypes {
		for _, f := range t.Fields {
			if structs[f.TargetType] {
				contains[t.Name] = append(contains[t.Name], f.TargetType)
			}
		}
	}
	return contains
}

// reachesInline reports whether struct from holds struct to inline, through
// any chain of inline fields.
func reachesInline(contains map[string][]string, from, to string) bool {
	seen := map[string]bool{}
	stack := []string{from}
	for len(stack) > 0 {
		name := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if seen[name] {
			continue
		}
		seen[name] = true
		for _, next := range contains[name] {
			if next == to {
				return true
			}
			stack = append(stack, next)
		}
	}
	return false
}

// rustTypeHasDefault reports whether the given Rust type expression is known
// to implement Default. Only Rust primitives, String, Option<T>, Vec<T>,
// HashMap<K,V>, BTreeMap<K,V> and Box<T> are considered safe; generated struct / enum types
// are excluded because the codegen pipeline does not derive Default on them.
func rustTypeHasDefault(rustType string) bool {
	rustType = strings.TrimSpace(rustType)
	if rustType == "" {
		return false
	}
	if strings.HasPrefix(rustType, "Option<") {
		return true
	}
	if strings.HasPrefix(rustType, "Vec<") {
		return true
	}
	if strings.HasPrefix(rustType, "HashMap<") || strings.HasPrefix(rustType, "BTreeMap<") {
		return true
	}
	if strings.HasPrefix(rustType, "Box<") {
		return true
	}
	switch rustType {
	case "bool",
		"i8", "i16", "i32", "i64", "i128", "isize",
		"u8", "u16", "u32", "u64", "u128", "usize",
		"f32", "f64",
		"char", "String":
		return true
	}
	return false
}

// inferRustType infers a Rust type from the host-language primitive when the
// scalar has no Rust TypeMappings entry.
func inferRustType(primitive ir.LanguagePrimitive, scalarName string) string {
	traits := codegen.GuessScalarTraits(scalarName)
	switch primitive {
	case ir.LanguageString:
		if traits.IsJSONLike || traits.IsLocationLike || traits.IsObjectLike {
			return "serde_json::Value"
		}
		return "String"
	case ir.LanguageNumber:
		if traits.IsIntegerLike {
			return "i64"
		}
		return "f64"
	case ir.LanguageBoolean:
		return "bool"
	case ir.LanguageObject:
		return "serde_json::Value"
	}
	return "String"
}

func refineRustScalarType(scalar *codegen.ScalarInfo, scalarDef *ir.ScalarDef) {
	if _, hasMapping := scalarDef.TypeMappings["rust"]; hasMapping {
		return
	}
	semanticPrimitive := strings.ToLower(strings.TrimSpace(scalarDef.Primitive))
	if scalar.Traits.IsIntegerLike ||
		semanticPrimitive == "int" ||
		semanticPrimitive == "int64" ||
		semanticPrimitive == "integer" {
		scalar.TargetType = "i64"
	}
}

// remapScalarLibType keeps scalars with a rich superscalar Rust representation
// on the shared type so generated crates agree with each other and with the
// other languages' superscalar bindings. scalarCrate is the scalar runtime
// crate as Rust spells it (Naming.ScalarRustCrateIdent):
//   - UUID-like scalars -> <scalarCrate>::Uuid (canonical base62 serde)
//   - Temporal.DateTime -> <scalarCrate>::DateTime (chrono<Utc> newtype
//     with canonical Go-RFC3339Nano serde; the analog of Go's `time.Time`)
//   - a catalog type in the superscalar crate itself
//     (Geo.Location's superscalar::metadata::geo_location::Location) ->
//     the same path under <scalarCrate>, so a renamed scalar crate still
//     names it
func remapScalarLibType(targetType string, scalar codegen.ScalarInfo, scalarCrate string) string {
	if scalar.Traits.IsUUIDLike || strings.TrimSpace(targetType) == "uuid::Uuid" {
		return scalarCrate + "::Uuid"
	}
	if scalar.Name == "Temporal.DateTime" {
		return scalarCrate + "::DateTime"
	}
	if path, ok := strings.CutPrefix(strings.TrimSpace(targetType), superscalarRustCrate+"::"); ok {
		return scalarCrate + "::" + path
	}
	return targetType
}

// superscalarRustCrate is the crate superscalar's catalog names its own
// Rust types under, whatever the generated crates call the scalar crate.
const superscalarRustCrate = "superscalar"

// fieldTypeMapperRust maps IR type references to Rust types.
func fieldTypeMapperRust(typeName string, arrayDepth int, isMap bool, isRequired bool, scalarMap codegen.ScalarMap) string {
	valueType := fieldValueTypeMapperRust(typeName, arrayDepth, isMap, isRequired, scalarMap)
	if !isMap {
		return valueType
	}
	return "HashMap<String, " + valueType + ">"
}

func fieldValueTypeMapperRust(typeName string, arrayDepth int, inMap bool, isRequired bool, scalarMap codegen.ScalarMap) string {
	if arrayDepth > 0 {
		elemType := fieldValueTypeMapperRust(typeName, 0, false, true, scalarMap)
		if inMap && !isRequired {
			elemType = rustutil.WrapOptionalType(elemType)
		}
		return codegen.WrapArray(elemType, arrayDepth, func(elem string) string { return "Vec<" + elem + ">" })
	}

	var resolvedType string
	if scalar, ok := scalarMap[typeName]; ok {
		if symbol := strings.TrimSpace(scalar.Tokens.Symbol); symbol != "" {
			resolvedType = symbol
		} else {
			resolvedType = typeName
		}
	} else {
		switch typeName {
		case codegen.PrimitiveString:
			resolvedType = "String"
		case codegen.PrimitiveNumber:
			resolvedType = "f64"
		case codegen.PrimitiveBoolean:
			resolvedType = "bool"
		default:
			resolvedType = typeName
		}
	}

	if inMap && !isRequired {
		return rustutil.WrapOptionalType(resolvedType)
	}

	return resolvedType
}

// toRustFieldName converts a schema field name to a snake_case Rust field
// name, prefixing keywords with r#.
func toRustFieldName(name string) string {
	base := codegen.ToSnakeCase(name)
	if base == "" {
		base = "value"
	}

	var b strings.Builder
	for _, r := range base {
		switch {
		case r == '_':
			b.WriteRune(r)
		case unicode.IsLetter(r), unicode.IsDigit(r):
			b.WriteRune(r)
		}
	}

	fieldName := rustutil.CollapseUnderscores(strings.Trim(b.String(), "_"))
	if fieldName == "" {
		fieldName = "value"
	}
	if fieldName[0] >= '0' && fieldName[0] <= '9' {
		fieldName = "_" + fieldName
	}
	return rustutil.EscapeKeyword(fieldName)
}

// HasUntaggedUnions reports whether unions.rs decodes a union by member
// shape, and so needs the shape-dispatch helpers.
func (o ModuleOutput) HasUntaggedUnions() bool {
	for _, union := range o.Unions {
		if union.Discriminator == "" {
			return true
		}
	}
	return false
}

func hasUnionFields(types []TypeInfo) bool {
	for _, typ := range types {
		for _, field := range typ.Fields {
			if field.IsUnion {
				return true
			}
		}
	}
	return false
}

var knownExternalCrates = map[string]ExternalCrateDep{
	"uuid":       {Name: "uuid", Version: "1", Features: []string{"serde", "v4"}},
	"chrono":     {Name: "chrono", Version: "0.4", Features: []string{"serde"}},
	"serde_json": {Name: "serde_json", Version: "1.0"},
}

// hardcodedCrates lists crate names already present in the Cargo.toml
// template; the scalar runtime crate joins them per output.
var hardcodedCrates = map[string]struct{}{
	"serde": {},
}

func usesScalarLib(output *ModuleOutput) bool {
	if output.HasVersionedTypes {
		return true
	}
	if v := output.Validators; v != nil && (v.CallsCore || v.ParsesCore || v.ValidatesJSON || v.NormalizesCore) {
		return true
	}
	for _, union := range output.Unions {
		if union.PreserveJSON {
			return true
		}
	}
	marker := output.Naming.ScalarRustCrateIdent() + "::"
	for _, scalar := range output.Scalars {
		if strings.Contains(scalar.RustType, marker) {
			return true
		}
	}
	for _, typ := range output.Types {
		for _, field := range typ.Fields {
			if field.PreserveJSON || strings.Contains(field.RustType, marker) {
				return true
			}
		}
	}
	if output.ORM != nil {
		for _, table := range output.ORM.Tables {
			for _, member := range table.Row {
				if strings.Contains(member.Type, marker) {
					return true
				}
			}
		}
	}
	return false
}

func collectExternalCrateDeps(output *ModuleOutput) []ExternalCrateDep {
	crateNames := make(map[string]struct{})
	if len(output.CompositeDefaults) > 0 {
		crateNames["serde_json"] = struct{}{}
	}
	// Every union decodes through serde_json::Value (unions.tmpl): a
	// discriminated one reads its tag from it, an untagged one its keys.
	if len(output.Unions) > 0 {
		crateNames["serde_json"] = struct{}{}
	}
	// A version graph's facade reads and writes canonical rows as
	// serde_json values.
	if len(output.VersionGraphs) > 0 {
		crateNames["serde_json"] = struct{}{}
	}
	// The optional Generic.JSON adapter returns a serde_json::Value.
	if output.HasOptionalJSONFields {
		crateNames["serde_json"] = struct{}{}
	}
	// The validators read and parse serde_json values.
	if output.Validators != nil {
		crateNames["serde_json"] = struct{}{}
	}
	// A behavior's field of any JSON is a serde_json::Value.
	if behaviortypes.UsesKind(output.Behaviors, behaviortypes.KindJSON) {
		crateNames["serde_json"] = struct{}{}
	}

	for _, scalar := range output.Scalars {
		extractCrateNames(scalar.RustType, crateNames)
	}
	for _, typ := range output.Types {
		for _, field := range typ.Fields {
			extractCrateNames(field.RustType, crateNames)
		}
	}
	if output.ORM != nil {
		for _, table := range output.ORM.Tables {
			for _, member := range table.Row {
				extractCrateNames(member.Type, crateNames)
			}
		}
	}

	var deps []ExternalCrateDep
	scalarCrate := output.Naming.ScalarRustCrateIdent()
	for name := range crateNames {
		if _, hardcoded := hardcodedCrates[name]; hardcoded || name == scalarCrate {
			continue
		}
		if dep, ok := knownExternalCrates[name]; ok {
			deps = append(deps, dep)
		}
	}

	sort.Slice(deps, func(i, j int) bool { return deps[i].Name < deps[j].Name })
	return deps
}

// extractCrateNames finds external crate references (identifiers preceding
// `::`) in a Rust type string. It only considers identifiers at
// type-expression boundaries (after `<`, `,`, `(`, whitespace, or at the
// start of the string). Local path prefixes like `crate::`, `self::`, and
// `super::` are skipped.
func extractCrateNames(typeStr string, crateNames map[string]struct{}) {
	for i := 0; i < len(typeStr); {
		idx := strings.Index(typeStr[i:], "::")
		if idx < 0 {
			break
		}
		absIdx := i + idx

		start := absIdx
		for start > 0 && isCrateNameChar(typeStr[start-1]) {
			start--
		}

		if start < absIdx {
			if start == 0 || isTypeBoundary(typeStr[start-1]) {
				name := typeStr[start:absIdx]
				if name != "crate" && name != "self" && name != "super" {
					crateNames[name] = struct{}{}
				}
			}
		}
		i = absIdx + 2
	}
}

func isTypeBoundary(c byte) bool {
	return c == '<' || c == ',' || c == '(' || c == ' ' || c == '\t'
}

func isCrateNameChar(c byte) bool {
	return (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') || c == '_'
}
