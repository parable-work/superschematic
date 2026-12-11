// Package envgen generates typed environment-variable loaders from schema
// config classes marked @envVars. It discovers the @envVars type in the IR
// and emits config.go (or src/config.rs for Rust services) plus a
// machine-readable values-schema.json env var manifest.
package envgen

import (
	"embed"
	"fmt"
	"math"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"text/template"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/ir"
)

//go:embed templates/*.tmpl
var templatesFS embed.FS

// ConfigOutput contains all generated configuration code.
type ConfigOutput struct {
	// PackageName is the Go package name (derived from schema name).
	PackageName string
	// SchemaName is the name of the schema being processed.
	SchemaName string
	// TypeName is the name of the @envVars type found in the schema.
	TypeName string
	// ModulePath is the Go module path for the generated config.
	ModulePath string
	// TypesModule is the Go module path for the types package.
	TypesModule string
	// IndirectModules are the Go types modules TypesModule imports,
	// directly or through one another, sorted; the dispatch layer sets them
	// before WriteConfigModule, whose go.mod requires them as indirect and
	// replaces them.
	IndirectModules []string
	// Naming supplies the scalar library and schema IR module paths the
	// standalone module's go.mod replaces.
	Naming naming.Naming
	// ScalarLibReplacePath and SchemaIRReplacePath are the go.mod replace
	// targets computed by SetReplacePaths. Empty values omit the directive.
	ScalarLibReplacePath string
	SchemaIRReplacePath  string
	// Pins are the runtime modules the standalone module's go.mod takes
	// from the module proxy, at the release that generates it
	// (SetReleasePins).
	Pins naming.Pins
	// Fields are the environment variable fields to generate.
	Fields []ConfigField
	// Enums are enum types used by the config fields.
	Enums []codegen.EnumInfo
	// HasEnums indicates if any field uses an enum type.
	HasEnums bool
	// HasScalars indicates if any field uses a custom scalar type.
	HasScalars bool
	// ParsesIntScalars and ParsesFloatScalars declare the loader's own
	// parseIntScalar and parseFloatScalar (go.env_number_scalars =
	// "strconv", D162).
	ParsesIntScalars   bool
	ParsesFloatScalars bool
	// ChecksRanges declares the loader's checkRange: a field declares a
	// Validate<> min or max (ConfigField.RangeChecked). RangeUsesInf is
	// true when such a field is bounded on one side only, so its check
	// names math.Inf for the other.
	ChecksRanges bool
	RangeUsesInf bool
	// HasNamed indicates if any field uses a named generated type that is not
	// available in the local enum map, usually an imported enum.
	HasNamed bool
	// NeedsTypes indicates if the types module needs to be imported.
	NeedsTypes bool
	// HasDefaults indicates whether the config class declares at least one
	// default value.
	HasDefaults bool
	// HasRuntime indicates whether any field is Runtime<T>: the loaders then
	// write the Live handle (D129).
	HasRuntime bool
	// EnvConfig writes EnvConfig, the API's settings and derived fields
	// together, and LoadEnvConfig: the config the Go API's Deps holds. Set
	// by Options.Derived.
	EnvConfig bool
	// Derived are the config fields the API's edges derive in a stack
	// (docs/stack-model.md, section 3.4): its database's, then one per
	// calls entry, then one per buckets entry, then one per memory store
	// (D75). Set by Options.Derived.
	Derived []DerivedField
	// CallersField is the name of the API's callers field
	// (ir.CallersField) when an operation of the API has a service clause
	// and Options.Callers asks for it: the TypeScript and Rust EnvConfigs
	// hold it (D51, D57), while Go's entrypoint reads it itself.
	CallersField string
	// ListedCallersField is the API's callers field that
	// values-schema.json lists, whatever the server's language, when an
	// operation of the API has a service clause and the output is the
	// API's own (Options.Derived): in a stack the http edges to the API
	// derive it, and outside one a deployment sets its variables from its
	// own values, so the schema gives their names and shapes
	// (callersVariables).
	ListedCallersField string
	// CORSField is the name of the API's CORS field (ir.CORSField) when
	// Options.CORS asks for it: the Rust EnvConfig holds it (D57), empty
	// in an environment where no site calls the API. values-schema.json
	// does not list it.
	CORSField string
	// IdentityField is the name of the API's identity config field
	// (ir.IdentityConfigField) when Options.Identity asks for it: the Rust
	// EnvConfig holds the identity runtime's config parsed from it (D57),
	// and values-schema.json never lists it.
	IdentityField string
	// ClientVersions is true for an API whose config says clientVersions
	// (D143), when Options.Derived asks for EnvConfig: EnvConfig holds the
	// minimums read from ir.MinClientVersionsSetting, an optional setting
	// that lists none when unset, and values-schema.json lists it.
	ClientVersions bool
	// Background is true for an API that declares a job, a worker or a
	// deriver, whose entrypoint loads the API's EnvConfig too (D52, D53,
	// D74). A stack sets no callers field for a job, a worker or a
	// deriver, which serves no
	// request, so the Rust config.rs of such an API with a callers field
	// writes load_background_env_config beside load_env_config, and the
	// TypeScript config.ts loadBackgroundEnvConfig beside loadEnvConfig,
	// either of which leaves the field without issuers (D65).
	Background bool
}

// EnvConfigTypeName is the Go type that holds an API's settings and the
// fields its edges derive.
const EnvConfigTypeName = "EnvConfig"

// DerivedField is a config field an edge derives: a database connection,
// a service endpoint, a bucket connection (D54) or a memory store
// connection (D75), which the platform sets
// and the loader reads from one environment variable per member of the
// value.
type DerivedField struct {
	// Key is the field's name, which prefixes its variables
	// (SHOP_DB_DATABASE).
	Key string
	// GoName is the EnvConfig field's name (ShopDbDatabase).
	GoName string
	// Kind is the edge's kind: sql for the database, http for a call,
	// bucket for a bucket the API lists, memoryStore for a memory store it
	// uses.
	Kind ir.EdgeKind
	// Service is the DB service, the called API service, the Bucket
	// service or the MemoryStore service.
	Service string
	// From is the config key the edge comes from: authDb, dependencies,
	// calls, buckets, memoryStores or rateLimitStore.
	From string
	// Variables are the environment variables the field may be read from,
	// one per member of its value.
	Variables []string
	// Dialect is a database field's DB service's first dialect, empty for
	// postgres (Options.DatabaseDialect).
	Dialect string
}

// SQLite reports whether the field is a database field whose DB service
// lists sqlite first (D64): the TypeScript EnvConfig types it as a
// DatabaseConnection, a sqlite: URL under stack dev and a D1 binding on
// Workers.
func (f DerivedField) SQLite() bool {
	return f.Kind == ir.EdgeSQL && f.Dialect == "sqlite"
}

// RuntimeType is the field's type in the Go HTTP runtime's stackconfig
// package, whose Load<RuntimeType> reads it.
func (f DerivedField) RuntimeType() string {
	if f.Kind == ir.EdgeSQL {
		return "Database"
	}
	if f.Kind == ir.EdgeBucket {
		return "Bucket"
	}
	if f.Kind == ir.EdgeMemoryStore {
		return "MemoryStore"
	}
	return "Service"
}

// ContractType names the ir type of the value the field holds.
func (f DerivedField) ContractType() string {
	if f.Kind == ir.EdgeSQL {
		return "DatabaseConnection"
	}
	if f.Kind == ir.EdgeBucket {
		return "BucketConnection"
	}
	if f.Kind == ir.EdgeMemoryStore {
		return "MemoryStoreConnection"
	}
	return "ServiceEndpoint"
}

// ConfigField represents a single environment variable configuration field.
type ConfigField struct {
	// Key is the environment variable name (e.g., "DATABASE_URL").
	Key string
	// GoName is the Go struct field name (e.g., "DatabaseUrl").
	GoName string
	// VarName is the local variable name (e.g., "databaseUrl").
	VarName string
	// GoType is the Go type for the field (e.g., "string", "int", "Duration").
	GoType string
	// IRType is the original schema type name.
	IRType string
	// Required indicates if the field is required (non-optional in the schema).
	Required bool
	// DefaultValue is the default value from @default directive.
	DefaultValue string
	// HasDefault indicates if a default value was specified.
	HasDefault bool
	// IsEnum indicates if the field type is an enum.
	IsEnum bool
	// IsScalar indicates if the field type is a custom scalar.
	IsScalar bool
	// ScalarPrimitive is the IR language primitive for custom scalars (e.g., "string", "number").
	ScalarPrimitive string
	// ScalarKind distinguishes integral, floating-point, and other numeric scalars.
	ScalarKind string
	// ScalarIntegerLike marks a scalar whose Go type is an integer, such as
	// Temporal.Seconds or Network.Port. The types module declares an optional
	// field of such a scalar as a pointer only when it has no default (see
	// codegen.GoOptionalShapes.IntegerScalarIsPointer); with a default it is
	// a value and the loader assigns the parsed value.
	ScalarIntegerLike bool
	// ScalarValue marks an optional scalar the types module declares as a
	// value: an integer-like one with a default, unless go.optional_zero is
	// "keep".
	ScalarValue bool
	// ScalarNumberParse is "int" or "float" for a number scalar the loader
	// parses itself with strconv (go.env_number_scalars = "strconv",
	// D162), and "" for a scalar it hands to the types package's Parse
	// function.
	ScalarNumberParse string
	// EnumValues are the valid values for enum types.
	EnumValues []string
	// Description is the field doc text from the schema.
	Description string
	// Secret indicates the field carries @secret in the IR. Deploy values
	// must bind such fields with a secretRef, never a literal.
	Secret bool
	// Runtime marks a Runtime<T> field: the Live handle of each loader
	// changes it while the process runs (D129).
	Runtime bool
	// OptionalBool marks an optional boolean without a default, which the
	// types module declares as *bool, and with go.optional_zero = "keep" an
	// optional number without a default too, *float64
	// (codegen.GoOptionalShapes); the loader leaves it nil when unset.
	OptionalBool bool
	// Minimum and Maximum are the range of a number field: its scalar's
	// own range, narrowed by the field's Validate<> min and max. Nil is no
	// bound, and an integer field's bounds are whole numbers. The Rust
	// loader refuses a value outside the range. The Go loader checks the
	// scalar's part through the scalar's Validate, and the whole range with
	// checkRange when the field declares a Validate<> min or max
	// (RangeChecked). The TypeScript loader checks both through the type's
	// validator.
	Minimum *float64
	Maximum *float64
	// RangeChecked marks a number field whose Go loader checks Minimum and
	// Maximum with checkRange: a plain number, or an integer or float
	// scalar, that declares a Validate<> min or max.
	RangeChecked bool
	// MinLength, MaxLength and Patterns are the string rules of a string
	// field: its scalar's own bounds and pattern, narrowed by the field's
	// Validate<> minLength, maxLength and pattern. The Rust loader refuses
	// a value that breaks any of them (patterns when inside a generated API
	// crate where crate::runtime::schema::Pattern is linked).
	MinLength *int
	MaxLength *int
	Patterns  []string
	// InheritedFrom names the class or trait that declares the field, when
	// the @envVars class takes it from one it extends or implements; it is
	// empty for the class's own fields. Under rust.env_fragment_macros the
	// Rust loader writes an accessor macro per such base.
	InheritedFrom string
}

// Options configures env-config generation.
type Options struct {
	// SchemaName is the service name (e.g. "web-api").
	SchemaName string

	// Dependencies maps dependency service names to their loaded schemas,
	// used to resolve imported enum fields.
	Dependencies map[string]*ir.Schema

	// Naming supplies the Go module root the config and types modules live
	// under, and the names of the derived fields. Empty fields fall back to
	// naming.Default().
	Naming naming.Naming

	// Derived adds the config fields an API's edges derive, and EnvConfig,
	// which joins them to the @envVars settings: what the Go, TypeScript
	// and Rust APIs' Deps hold (D51, D57). The output then exists for an
	// API with derived fields and no @envVars type. It also names the
	// API's callers field for values-schema.json (ListedCallersField).
	Derived bool

	// Callers adds the API's callers field, when an operation has a
	// service clause, to the TypeScript and Rust EnvConfigs
	// (CallersField). The output then exists for an API with a service
	// clause alone.
	Callers bool

	// CORS adds the API's CORS field to the Rust EnvConfig (CORSField,
	// D57). The output then exists for every API.
	CORS bool

	// Identity adds the API's identity config field to the Rust EnvConfig
	// (IdentityField, D57), for an API whose server authenticates with the
	// identity runtime. The output then exists for such an API.
	Identity bool

	// DatabaseDialect is the first dialect the DB service of the API's
	// database lists, which the database field's Dialect records: a
	// sqlite-first database's TypeScript field is a DatabaseConnection,
	// which a Worker reads as a D1 binding (D64). Empty is postgres.
	DatabaseDialect string

	// SearchDatabase is the stack's search database (@stack({ search }),
	// #740) when Derived is true: derivedFields adds its EdgeSQL config
	// field (Postgres) when it is not already the API's own database.
	SearchDatabase string
}

// Generate generates configuration code from an IR schema with @envVars directive.
// Returns nil if no @envVars type is found in the schema.
func Generate(schema *ir.Schema, schemaName string) (*ConfigOutput, error) {
	return GenerateWithDependencies(schema, schemaName, nil)
}

// GenerateWithDependencies generates configuration code, resolving imported
// enum fields against loaded dependency schemas when available, under the
// default naming.
func GenerateWithDependencies(schema *ir.Schema, schemaName string, dependencies map[string]*ir.Schema) (*ConfigOutput, error) {
	return GenerateWithOptions(schema, Options{SchemaName: schemaName, Dependencies: dependencies})
}

// GenerateWithOptions generates configuration code with explicit naming.
func GenerateWithOptions(schema *ir.Schema, opts Options) (*ConfigOutput, error) {
	schemaName := opts.SchemaName
	dependencies := opts.Dependencies
	names := opts.Naming.OrDefault()
	// The config is the @envVars class no other extends, which the stack,
	// the handle and every loader read alike (D94).
	envVarsType, err := schema.EnvVarsType()
	if err != nil {
		return nil, fmt.Errorf("envgen: %w", err)
	}
	var derived []DerivedField
	if opts.Derived {
		if derived, err = derivedFields(schema, envVarsType, names, opts.SearchDatabase); err != nil {
			return nil, err
		}
		for i := range derived {
			if derived[i].Kind == ir.EdgeSQL && derived[i].From != "search" {
				derived[i].Dialect = opts.DatabaseDialect
			}
		}
	}
	// The fields of the API's own that a stack sets, beside the edges'.
	collides := func(field, what string) error {
		if envVarsType == nil {
			return nil
		}
		for _, setting := range envVarsType.Fields {
			if ir.DerivedFieldClaims(field, setting.Name) {
				return fmt.Errorf("envgen: %s: @envVars field %s of %s collides with %s, the API's %s", schemaName, setting.Name, envVarsType.Name, field, what)
			}
		}
		return nil
	}
	api := schema.Kind == ir.SchemaKindAPI
	background := api && (len(schema.Jobs) > 0 || len(schema.Workers) > 0 || len(schema.Derivers) > 0)
	callers, cors, identity, listed := "", "", "", ""
	if opts.Derived && api && schema.HasServiceCallers() {
		listed = ir.CallersField(schemaName)
	}
	if opts.Callers && api && schema.HasServiceCallers() {
		callers = ir.CallersField(schemaName)
		if err := collides(callers, "callers field"); err != nil {
			return nil, err
		}
	}
	if opts.CORS && api {
		cors = ir.CORSField(schemaName)
		if err := collides(cors, "CORS field"); err != nil {
			return nil, err
		}
	}
	if opts.Identity && api {
		identity = ir.IdentityConfigField(schemaName)
		if err := collides(identity, "identity config field"); err != nil {
			return nil, err
		}
	}
	clientVersions := opts.Derived && api && schema.ClientVersions
	if clientVersions {
		if err := collides(ir.MinClientVersionsSetting, "client versions setting"); err != nil {
			return nil, err
		}
	}
	if envVarsType == nil {
		if len(derived) == 0 && callers == "" && cors == "" && identity == "" && !clientVersions {
			return nil, nil
		}
		return &ConfigOutput{
			PackageName:        toPackageName(schemaName),
			SchemaName:         schemaName,
			ModulePath:         names.GoAPIModule(schemaName),
			TypesModule:        names.GoTypesModule(schemaName),
			Naming:             names,
			Fields:             []ConfigField{},
			Enums:              []codegen.EnumInfo{},
			EnvConfig:          true,
			Derived:            derived,
			CallersField:       callers,
			ListedCallersField: listed,
			CORSField:          cors,
			IdentityField:      identity,
			ClientVersions:     clientVersions,
			Background:         background,
		}, nil
	}
	if opts.Derived && envVarsType.Name == EnvConfigTypeName {
		return nil, fmt.Errorf("envgen: the @envVars type of %s is named %s, the name of the generated config that embeds it; rename it", schemaName, EnvConfigTypeName)
	}

	allEnums := codegen.ExtractEnums(schema)
	enumMap := buildEnumMapIR(allEnums)
	importedEnumMap, err := buildImportedEnumMapIR(schema, dependencies)
	if err != nil {
		return nil, err
	}
	for name, enumConfig := range importedEnumMap {
		enumMap[name] = enumConfig
	}

	scalarMap := buildScalarMapIR(schema)

	output := &ConfigOutput{
		PackageName:        toPackageName(schemaName),
		SchemaName:         schemaName,
		TypeName:           envVarsType.Name,
		ModulePath:         names.GoAPIModule(schemaName),
		TypesModule:        names.GoTypesModule(schemaName),
		Naming:             names,
		Fields:             []ConfigField{},
		Enums:              []codegen.EnumInfo{},
		EnvConfig:          opts.Derived,
		Derived:            derived,
		CallersField:       callers,
		ListedCallersField: listed,
		CORSField:          cors,
		IdentityField:      identity,
		ClientVersions:     clientVersions,
		Background:         background,
	}

	usedEnums := make(map[string]bool)

	for _, field := range envVarsType.Fields {
		configField, err := extractConfigFieldIR(field, schema, enumMap, scalarMap, codegen.GoOptionalShapes{KeepZero: names.Go.KeepsOptionalZero()}, names.Go.ParsesEnvNumbersWithStrconv())
		if err != nil {
			return nil, fmt.Errorf("failed to process field %s: %w", field.Name, err)
		}

		output.Fields = append(output.Fields, configField)

		if configField.IsEnum {
			usedEnums[configField.IRType] = true
			output.HasEnums = true
		}

		if configField.IsScalar {
			output.HasScalars = true
		}
		if configField.RangeChecked {
			output.ChecksRanges = true
			if configField.Minimum == nil || configField.Maximum == nil {
				output.RangeUsesInf = true
			}
		}
		switch configField.ScalarNumberParse {
		case scalarParseInt:
			output.ParsesIntScalars = true
		case scalarParseFloat:
			output.ParsesFloatScalars = true
		}

		if isNamedConfigField(configField) {
			output.HasNamed = true
		}

		if configField.HasDefault {
			output.HasDefaults = true
		}
		if configField.Runtime {
			output.HasRuntime = true
		}
	}

	output.NeedsTypes = true

	for _, enum := range allEnums {
		if usedEnums[enum.Name] {
			output.Enums = append(output.Enums, enum)
		}
	}

	sort.Slice(output.Enums, func(i, j int) bool {
		return output.Enums[i].Name < output.Enums[j].Name
	})

	return output, nil
}

// derivedFields lists the config fields an API's edges derive, named by
// the naming file's [derived_fields], and refuses an @envVars field that
// collides with one: its name, or one of its variables'. The loader
// refuses the collision first; this guards a schema built as IR. When
// searchDatabase names the stack's search database (#740) and no SQL edge
// already reaches it, its derived SQL field is appended too.
func derivedFields(schema *ir.Schema, envVarsType *ir.TypeDef, names naming.Naming, searchDatabase string) ([]DerivedField, error) {
	var out []DerivedField
	fieldNames := names.DerivedFields.FieldNames()
	fields := schema.DerivedConfigFields(fieldNames)
	if searchDatabase != "" && schema.Kind == ir.SchemaKindAPI {
		present := false
		for _, f := range fields {
			if f.Kind == ir.EdgeSQL && f.Service == searchDatabase {
				present = true
				break
			}
		}
		if !present {
			fields = append(fields, ir.DerivedConfigField{
				Name:    fieldNames.Field(ir.EdgeSQL, searchDatabase),
				Kind:    ir.EdgeSQL,
				Service: searchDatabase,
				From:    "search",
			})
		}
	}
	for _, f := range fields {
		field := DerivedField{
			Key:     f.Name,
			GoName:  toEnvGoName(f.Name),
			Kind:    f.Kind,
			Service: f.Service,
			From:    f.From,
		}
		for _, path := range ir.DerivedMembers(f.Kind) {
			field.Variables = append(field.Variables, ir.DerivedVariableName(f.Name, path))
		}
		if envVarsType != nil {
			for _, setting := range envVarsType.Fields {
				if ir.DerivedFieldClaims(f.Name, setting.Name) {
					return nil, fmt.Errorf("envgen: %s: @envVars field %s of %s collides with %s, the config field its %s %s derives", schema.Name, setting.Name, envVarsType.Name, f.Name, f.From, f.Service)
				}
			}
		}
		out = append(out, field)
	}
	return out, nil
}

// extractConfigFieldIR extracts configuration field information from an IR FieldDef.
func extractConfigFieldIR(field *ir.FieldDef, schema *ir.Schema, enumMap map[string]enumMapping, scalarMap map[string]scalarInfo, shapes codegen.GoOptionalShapes, strconvNumbers bool) (ConfigField, error) {
	typeName := field.TypeRef.Name
	enumConfig, isEnum := enumMap[typeName]
	scalarConfig, isScalar := scalarMap[typeName]

	configField := ConfigField{
		Key:         field.Name,
		GoName:      toEnvGoName(field.Name),
		VarName:     toLowerGoName(toEnvGoName(field.Name)),
		IRType:      typeName,
		Required:    field.Required,
		IsEnum:      isEnum,
		IsScalar:    isScalar,
		Description: codegen.DocText(field.Description, field.Comment),
		Secret:      field.Secret,
		Runtime:     field.Runtime,
		OptionalBool: shapes.PrimitiveIsPointer(
			typeName, field.Required, field.TypeRef.IsArray, field.TypeRef.IsMap, field.Default, true),
		InheritedFrom: field.InheritedFrom,
	}

	if isEnum {
		configField.EnumValues = enumConfig.Values
	}

	if isScalar {
		configField.ScalarPrimitive = scalarConfig.LanguagePrimitive
		configField.ScalarKind = scalarConfig.Primitive
		configField.ScalarIntegerLike = scalarConfig.IntegerLike
		configField.ScalarValue = scalarConfig.IntegerLike &&
			!shapes.IntegerScalarIsPointer(field.Required, field.TypeRef.IsArray, field.TypeRef.IsMap, field.Default, false)
		if strconvNumbers {
			configField.ScalarNumberParse = scalarNumberParse(scalarConfig)
		}
	}

	goType, err := mapConfigGoType(typeName, isEnum, isScalar, scalarConfig)
	if err != nil {
		return ConfigField{}, err
	}
	configField.GoType = goType

	defaultValue, hasDefault := extractDefaultValueIR(field, enumConfig)
	configField.DefaultValue = defaultValue
	configField.HasDefault = hasDefault

	if !isEnum && !isNamedConfigField(configField) {
		setNumberRange(&configField, field, scalarConfig, isScalar)
		setStringBounds(&configField, field, scalarConfig, isScalar)
	}

	return configField, nil
}

// setNumberRange sets the range of a field a loader reads as an integer or
// a float: the scalar's Minimum and Maximum, narrowed by the field's
// Validate<> min and max. An integer field's bounds round inward to whole
// numbers. The Go loader checks the range of a field that declares a
// Validate<> bound (RangeChecked): a plain number, which it reads as an
// integer, or a scalar whose Go type is an integer or a float.
func setNumberRange(configField *ConfigField, field *ir.FieldDef, scalar scalarInfo, isScalar bool) {
	primitive := loaderPrimitive(*configField)
	if primitive != "Int" && primitive != "Float" {
		return
	}
	minimum, maximum := field.ValidateMin, field.ValidateMax
	configField.RangeChecked = (minimum != nil || maximum != nil) &&
		(!isScalar || scalar.Primitive == "Int" || scalar.Primitive == "Float")
	if isScalar && scalar.Minimum != nil {
		if bound := float64(*scalar.Minimum); minimum == nil || bound > *minimum {
			minimum = &bound
		}
	}
	if isScalar && scalar.Maximum != nil {
		if bound := float64(*scalar.Maximum); maximum == nil || bound < *maximum {
			maximum = &bound
		}
	}
	if primitive == "Int" {
		if minimum != nil {
			minimum = new(math.Ceil(*minimum))
		}
		if maximum != nil {
			maximum = new(math.Floor(*maximum))
		}
	}
	configField.Minimum, configField.Maximum = minimum, maximum
}

// setStringBounds sets the length bounds and patterns of a string field: the
// scalar's MinLength, MaxLength and Pattern narrowed by the field's Validate<>
// minLength, maxLength and pattern.
func setStringBounds(configField *ConfigField, field *ir.FieldDef, scalar scalarInfo, isScalar bool) {
	if loaderPrimitive(*configField) != "String" {
		return
	}
	minLen, maxLen := field.ValidateMinLength, field.ValidateMaxLength
	if isScalar && scalar.MinLength > 0 {
		if minLen == nil || scalar.MinLength > *minLen {
			v := scalar.MinLength
			minLen = &v
		}
	}
	if isScalar && scalar.MaxLength > 0 {
		if maxLen == nil || scalar.MaxLength < *maxLen {
			v := scalar.MaxLength
			maxLen = &v
		}
	}
	var patterns []string
	if isScalar && scalar.Pattern != "" {
		patterns = append(patterns, scalar.Pattern)
	}
	if field.ValidatePattern != "" && (len(patterns) == 0 || patterns[0] != field.ValidatePattern) {
		patterns = append(patterns, field.ValidatePattern)
	}
	configField.MinLength = minLen
	configField.MaxLength = maxLen
	configField.Patterns = patterns
}

// enumMapping holds enum value information.
type enumMapping struct {
	Values      []string
	ValueByName map[string]string
}

// scalarInfo holds scalar type information for env var fields.
type scalarInfo struct {
	Name              string
	LanguagePrimitive string
	GoType            string
	Primitive         string
	IntegerLike       bool
	// Minimum and Maximum are the scalar's own number range, from the
	// scalar library. Nil is no bound.
	Minimum *int64
	Maximum *int64
	// MinLength, MaxLength and Pattern are the scalar's own string rules.
	MinLength int
	MaxLength int
	Pattern   string
}

// buildEnumMapIR creates a map of enum types to their values from codegen.EnumInfo.
func buildEnumMapIR(enums []codegen.EnumInfo) map[string]enumMapping {
	result := make(map[string]enumMapping)

	for _, e := range enums {
		values := make([]string, len(e.Values))
		valueByName := make(map[string]string, len(e.Values))

		for i, v := range e.Values {
			cleanValue := trimQuotes(v.Value)
			values[i] = cleanValue
			valueByName[v.Name] = cleanValue
		}

		result[e.Name] = enumMapping{
			Values:      values,
			ValueByName: valueByName,
		}
	}

	return result
}

func buildImportedEnumMapIR(schema *ir.Schema, dependencies map[string]*ir.Schema) (map[string]enumMapping, error) {
	result := make(map[string]enumMapping)
	if len(schema.Imports) == 0 {
		return result, nil
	}
	if len(dependencies) == 0 {
		return result, nil
	}

	imports := append([]ir.Import{}, schema.Imports...)
	sort.Slice(imports, func(i, j int) bool {
		return imports[i].Package < imports[j].Package
	})

	for _, imp := range imports {
		depName := codegen.DependencyServiceName(imp.Package)
		depSchema := dependencies[depName]
		if depSchema == nil {
			return nil, fmt.Errorf("envgen: dependency schema %q (package %q) not loaded", depName, imp.Package)
		}

		for _, symbol := range imp.Types {
			enumDef := depSchema.Enums[symbol]
			if enumDef == nil {
				continue
			}
			enumInfo := codegen.EnumInfo{
				Name:        enumDef.Name,
				Owner:       enumDef.Owner,
				Description: enumDef.Description,
				Comment:     enumDef.Comment,
				Values:      make([]codegen.EnumValueInfo, 0, len(enumDef.Values)),
			}
			for _, val := range enumDef.Values {
				value := val.Name
				if val.SerializedAs != "" {
					value = val.SerializedAs
				}
				enumInfo.Values = append(enumInfo.Values, codegen.EnumValueInfo{
					Name:        val.Name,
					Value:       value,
					Description: val.Description,
					Comment:     val.Comment,
				})
			}
			result[symbol] = buildEnumMapIR([]codegen.EnumInfo{enumInfo})[symbol]
		}
	}

	return result, nil
}

// buildScalarMapIR creates a map of scalar types to their info from IR.
func buildScalarMapIR(schema *ir.Schema) map[string]scalarInfo {
	result := make(map[string]scalarInfo)

	for name, scalarDef := range schema.Scalars {
		info := scalarInfo{
			Name:              name,
			LanguagePrimitive: string(scalarDef.LanguagePrimitive),
			GoType:            "string",
			Primitive:         scalarDef.Primitive,
			IntegerLike:       codegen.BuildScalarTraits(scalarDef, codegen.BuildScalarTokens(name), "").IsIntegerLike,
			Minimum:           scalarDef.Minimum,
			Maximum:           scalarDef.Maximum,
			MinLength:         scalarDef.MinLength,
			MaxLength:         scalarDef.MaxLength,
			Pattern:           scalarDef.Pattern,
		}

		if info.LanguagePrimitive == "" {
			info.LanguagePrimitive = "string"
		}

		if goType, ok := scalarDef.TypeMappings["go"]; ok && goType != "" {
			info.GoType = goType
		}
		result[name] = info
	}

	return result
}

// extractDefaultValueIR extracts the default value from an IR FieldDef.
func extractDefaultValueIR(field *ir.FieldDef, enumConfig enumMapping) (string, bool) {
	if field.Default == nil {
		return "", false
	}

	raw := trimQuotes(*field.Default)
	if raw == "" {
		return raw, true
	}

	if mapped, ok := enumConfig.ValueByName[raw]; ok {
		return mapped, true
	}

	return raw, true
}

// mapConfigGoType maps an IR type to a Go type for configuration.
func mapConfigGoType(typeName string, isEnum bool, isScalar bool, scalarConfig scalarInfo) (string, error) {
	if isEnum {
		return normalizeGoTypeIdentifier(typeName), nil
	}

	// Handle custom scalars - use the scalar type from the types package
	// This enables validation using the scalar's Validate() method
	if isScalar {
		// Return the scalar type name (will be prefixed with types. in template)
		return normalizeGoTypeIdentifier(typeName), nil
	}

	switch typeName {
	case codegen.PrimitiveString:
		return "string", nil
	case codegen.PrimitiveNumber:
		// Env-var numbers load through the integer parser: every production
		// numeric env var (ports, limits, timeouts) is integral, and the
		// loader rejects fractional input loudly rather than truncating.
		return "int", nil
	case codegen.PrimitiveBoolean:
		return "bool", nil
	default:
		return normalizeGoTypeIdentifier(typeName), nil
	}
}

func normalizeGoTypeIdentifier(typeName string) string {
	typeName = strings.TrimSpace(typeName)
	if typeName == "" {
		return typeName
	}
	if !strings.Contains(typeName, ".") {
		return typeName
	}

	tokens := codegen.BuildScalarTokens(typeName)
	if strings.TrimSpace(tokens.Symbol) != "" {
		return tokens.Symbol
	}

	return strings.ReplaceAll(typeName, ".", "")
}

// GoFieldName is the EnvConfig field's name of the @envVars field key, as
// the Go config writes it.
func GoFieldName(key string) string { return toEnvGoName(key) }

// toEnvGoName converts an environment variable key to a Go field name.
// Example: "DATABASE_URL" -> "DatabaseUrl"
func toEnvGoName(key string) string {
	parts := strings.Split(strings.ToLower(key), "_")
	for i, part := range parts {
		if part == "" {
			continue
		}
		parts[i] = strings.ToUpper(part[:1]) + part[1:]
	}
	return strings.Join(parts, "")
}

// toLowerGoName converts a Go field name to a local variable name.
// Example: "DatabaseUrl" -> "databaseUrl"
func toLowerGoName(name string) string {
	if name == "" {
		return ""
	}
	return strings.ToLower(name[:1]) + name[1:]
}

// toPackageName converts a schema name to a valid Go package name.
// Example: "web-api" -> "webapi"
func toPackageName(s string) string {
	s = strings.ReplaceAll(s, "-", "")
	s = strings.ReplaceAll(s, "_", "")
	return strings.ToLower(s)
}

// trimQuotes removes surrounding quotes from a string value.
func trimQuotes(value string) string {
	value = strings.TrimSpace(value)
	value = strings.Trim(value, `"`)
	return value
}

// WriteConfig writes the generated configuration code to files.
func WriteConfig(output *ConfigOutput, outputDir string) error {
	if err := os.MkdirAll(outputDir, 0o755); err != nil {
		return fmt.Errorf("failed to create output directory %s: %w", outputDir, err)
	}

	if err := generateFile("config.tmpl", filepath.Join(outputDir, "config.go"), output); err != nil {
		return fmt.Errorf("failed to generate config.go: %w", err)
	}

	if err := WriteValuesSchema(output, outputDir); err != nil {
		return fmt.Errorf("failed to generate values schema: %w", err)
	}

	return nil
}

// SetReplacePaths sets the go.mod replace directive paths for the scalar
// library and the schema IR, which the types module requires, relative to
// the output directory of the standalone module. Go reads replace directives
// only from the main module, so the types module's own do not apply here.
// An unset path emits no directive.
func SetReplacePaths(output *ConfigOutput, paths naming.LocalPaths, outputDir string) error {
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
// modules the standalone module reaches through its types module: the
// scalar library and the schema IR. go.mod replaces every version of each
// pinned module with its pin.
func SetReleasePins(output *ConfigOutput, pins naming.Pins) {
	output.Pins = pins.Of(output.Naming.ScalarGoModule, output.Naming.SchemaIRGoModule)
}

// WriteConfigModule writes a standalone generated environment config module.
func WriteConfigModule(output *ConfigOutput, outputDir string) error {
	if err := WriteConfig(output, outputDir); err != nil {
		return err
	}

	if err := generateFile("module.tmpl", filepath.Join(outputDir, "go.mod"), output); err != nil {
		return fmt.Errorf("failed to generate go.mod: %w", err)
	}

	return nil
}

func generateFile(templateName, outputPath string, data any) error {
	return codegen.GenerateFile(
		codegen.NewGoFileConfig(templatesFS, templateName, outputPath, data, templateFuncs()),
	)
}

// templateFuncs returns template functions.
func templateFuncs() template.FuncMap {
	return template.FuncMap{
		"base":              path.Base,
		"title":             codegen.TitleCase,
		"toSnakeCase":       codegen.ToSnakeCase,
		"toEnvGoName":       toEnvGoName,
		"formatStringSlice": formatStringSlice,
		"loaderExpr":        buildLoaderExpr,
		"defaultExpr":       buildDefaultExpr,
		"assignsPointer":    assignsPointer,
		"isNamed":           isNamedConfigField,
		"primitiveAssign":   primitiveAssignExpr,
		"scalarParse":       scalarParseExpr,
		"rangeCheck":        goRangeCheck,
		"loaderFails":       loaderFails,
		"envConfigType":     func() string { return EnvConfigTypeName },
	}
}

// assignsPointer reports whether the types module declares the field as a
// pointer, so the loader assigns the address of the parsed value. An optional
// integer-like scalar with a default is a value type there, as typegen
// declares it.
func assignsPointer(field ConfigField) bool {
	if field.Required {
		return false
	}
	if field.IsScalar {
		return !field.ScalarValue
	}
	return field.IsEnum || isNamedConfigField(field)
}

// The ways the loader parses a number scalar itself (ScalarNumberParse).
const (
	scalarParseInt   = "int"
	scalarParseFloat = "float"
)

// scalarNumberParse is how the loader parses a scalar with strconv: "int"
// for an integer-like scalar or one whose catalog primitive is an
// integer, "float" for one whose catalog primitive is a float, and "" for
// any other, which keeps the types package's Parse function.
func scalarNumberParse(scalar scalarInfo) string {
	switch strings.ToLower(strings.TrimSpace(scalar.Primitive)) {
	case "int", "int32", "int64", "integer":
		return scalarParseInt
	case "float", "float32", "float64", "number":
		if !scalar.IntegerLike {
			return scalarParseFloat
		}
		return scalarParseInt
	}
	if scalar.IntegerLike {
		return scalarParseInt
	}
	return ""
}

// scalarParseExpr is the Go expression that parses a scalar field's text,
// valueExpr, into the field's type and an error: the loader's own
// parseIntScalar or parseFloatScalar for a number scalar under
// go.env_number_scalars = "strconv", the types package's Parse function
// otherwise.
func scalarParseExpr(field ConfigField, valueExpr string) string {
	switch field.ScalarNumberParse {
	case scalarParseInt:
		return fmt.Sprintf("parseIntScalar[types.%s](%s)", field.GoType, valueExpr)
	case scalarParseFloat:
		return fmt.Sprintf("parseFloatScalar[types.%s](%s)", field.GoType, valueExpr)
	}
	return fmt.Sprintf("types.Parse%s(%s)", field.GoType, valueExpr)
}

// goRangeCheck is the Go expression that checks a number field's parsed
// value, valueExpr, against Minimum and Maximum and returns an error, or ""
// when the field declares no Validate<> bound (RangeChecked). A side with
// no bound is math.Inf.
func goRangeCheck(field ConfigField, valueExpr string) string {
	if !field.RangeChecked {
		return ""
	}
	bound := func(value *float64, sign int) string {
		if value == nil {
			return fmt.Sprintf("math.Inf(%d)", sign)
		}
		return strconv.FormatFloat(*value, 'f', -1, 64)
	}
	return fmt.Sprintf("checkRange(%q, float64(%s), %s, %s)",
		field.Key, valueExpr, bound(field.Minimum, -1), bound(field.Maximum, 1))
}

// loaderFails reports whether a primitive field's loader expression returns
// a value and an error: an integer, whose text may not parse. Enum, scalar
// and named fields have their own branches in the template.
func loaderFails(field ConfigField) bool {
	if field.IsEnum || field.IsScalar || isNamedConfigField(field) {
		return false
	}
	return languagePrimitiveLoaderName(field.IRType) == "Int"
}

func isNamedConfigField(field ConfigField) bool {
	return !field.IsEnum && !field.IsScalar && !codegen.IsLanguagePrimitive(field.IRType)
}

func primitiveAssignExpr(field ConfigField, valueExpr string) string {
	switch field.IRType {
	case codegen.PrimitiveNumber:
		return "float64(" + valueExpr + ")"
	default:
		return valueExpr
	}
}

// formatStringSlice formats a string slice as a Go literal.
func formatStringSlice(values []string) string {
	if len(values) == 0 {
		return "nil"
	}

	escaped := make([]string, len(values))
	for i, value := range values {
		escaped[i] = fmt.Sprintf("%q", value)
	}

	return fmt.Sprintf("[]string{%s}", strings.Join(escaped, ", "))
}

// languagePrimitiveLoaderName maps an IR primitive name to the loader
// dispatch key used by buildPrimitiveLoaderExpr. Numbers use the integer
// loader (see mapConfigGoType).
func languagePrimitiveLoaderName(name string) string {
	switch name {
	case codegen.PrimitiveNumber:
		return "Int"
	case codegen.PrimitiveBoolean:
		return "Boolean"
	default:
		return "String"
	}
}

// buildLoaderExpr builds the loader expression for a config field.
func buildLoaderExpr(field ConfigField) string {
	keyLiteral := fmt.Sprintf("%q", field.Key)

	// Handle enum fields
	if field.IsEnum {
		allowedLiteral := formatStringSlice(field.EnumValues)
		if field.Required && !field.HasDefault {
			return fmt.Sprintf("requireEnum(lookup, %s, %s)", keyLiteral, allowedLiteral)
		}
		defaultLiteral := `""`
		if field.HasDefault {
			defaultLiteral = fmt.Sprintf("%q", field.DefaultValue)
		}
		return fmt.Sprintf("enumOrDefault(lookup, %s, %s, %s)", keyLiteral, allowedLiteral, defaultLiteral)
	}

	// A scalar field reads the raw string, which the loader passes to the
	// scalar's own Parse function, a number scalar included.
	if field.IsScalar {
		return buildPrimitiveLoaderExpr("String", field)
	}

	// Handle basic types.
	return buildPrimitiveLoaderExpr(languagePrimitiveLoaderName(field.IRType), field)
}

// buildPrimitiveLoaderExpr builds the loader expression for a primitive type.
func buildPrimitiveLoaderExpr(primitiveType string, field ConfigField) string {
	keyLiteral := fmt.Sprintf("%q", field.Key)

	switch primitiveType {
	case "String", "string":
		if field.Required && !field.HasDefault {
			return fmt.Sprintf("requireString(lookup, %s)", keyLiteral)
		}
		defaultLiteral := `""`
		if field.HasDefault {
			defaultLiteral = fmt.Sprintf("%q", field.DefaultValue)
		}
		return fmt.Sprintf("stringOrDefault(lookup, %s, %s)", keyLiteral, defaultLiteral)

	case "Int", "int":
		if field.Required && !field.HasDefault {
			return fmt.Sprintf("requireInt(lookup, %s)", keyLiteral)
		}
		defaultInt := 0
		if field.HasDefault {
			parsed, _ := strconv.Atoi(field.DefaultValue)
			defaultInt = parsed
		}
		return fmt.Sprintf("intOrDefault(lookup, %s, %d)", keyLiteral, defaultInt)

	case "Boolean", "bool":
		if field.Required && !field.HasDefault {
			return fmt.Sprintf("requireBool(lookup, %s)", keyLiteral)
		}
		defaultBool := false
		if field.HasDefault {
			parsed, _ := strconv.ParseBool(field.DefaultValue)
			defaultBool = parsed
		}
		return fmt.Sprintf("boolOrDefault(lookup, %s, %t)", keyLiteral, defaultBool)
	}

	// Default to string for unknown types
	if field.Required && !field.HasDefault {
		return fmt.Sprintf("requireString(lookup, %s)", keyLiteral)
	}
	defaultLiteral := `""`
	if field.HasDefault {
		defaultLiteral = fmt.Sprintf("%q", field.DefaultValue)
	}
	return fmt.Sprintf("stringOrDefault(lookup, %s, %s)", keyLiteral, defaultLiteral)
}

// buildDefaultExpr builds the default value expression for a config field.
func buildDefaultExpr(field ConfigField) string {
	if !field.HasDefault {
		return ""
	}

	switch field.GoType {
	case "string":
		return fmt.Sprintf("%q", field.DefaultValue)
	case "int":
		return field.DefaultValue
	case "bool":
		return field.DefaultValue
	default:
		if field.IsEnum {
			return fmt.Sprintf("%q", field.DefaultValue)
		}
		return fmt.Sprintf("%q", field.DefaultValue)
	}
}
