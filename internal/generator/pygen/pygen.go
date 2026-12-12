// Package pygen generates the Python type package for a schema: pydantic v2
// models (types.py), scalar aliases with validation (scalars.py), enums
// (enums.py), union aliases (unions.py), and the pyproject/setup packaging
// scaffolding.
//
// This is the v2 port of the v1 pygen generator onto the refactored Schema
// IR: types are selected by TypeDef.Role, inherited fields arrive
// pre-flattened, imported definitions come from the schema's named imports
// plus loaded dependency schemas (no wildcard-import or owner-path
// heuristics), scalar custom-implementation flags come from the IR rather
// than filesystem detection, and node comments become doc comments.
package pygen

import (
	"embed"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/parable-work/superschematic/internal/generator/behaviortypes"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

//go:embed templates/*.tmpl
var templatesFS embed.FS

// localObjectRoles are the type roles emitted as pydantic models.
var localObjectRoles = []ir.Role{ir.RoleDBTable, ir.RoleAPIView, ir.RoleEmbeddedStruct}

var pythonKeywords = map[string]struct{}{
	"False": {}, "None": {}, "True": {}, "and": {}, "as": {}, "assert": {},
	"async": {}, "await": {}, "break": {}, "class": {}, "continue": {}, "def": {},
	"del": {}, "elif": {}, "else": {}, "except": {}, "finally": {}, "for": {},
	"from": {}, "global": {}, "if": {}, "import": {}, "in": {}, "is": {},
	"lambda": {}, "nonlocal": {}, "not": {}, "or": {}, "pass": {}, "raise": {},
	"return": {}, "try": {}, "while": {}, "with": {}, "yield": {}, "match": {},
	"case": {},
}

// ImportedTypeInfo describes a definition owned by a dependency package that
// this module re-binds by name (object type, enum, or union).
type ImportedTypeInfo struct {
	Name       string
	ModuleName string
}

// TypeImport groups the imported symbol names per dependency Python module.
type TypeImport struct {
	ModuleName string
	TypeNames  []string

	// Required is set when a state machine of a model names the members
	// of an enum the module owns (D118). types.py then imports the module
	// with no fallback: bound to Any, the enum would have no members, and
	// a missing dependency is the clearer error.
	Required bool
}

// ModuleOutput contains all generated code for a Python types module.
type ModuleOutput struct {
	SchemaName        string
	PythonModuleName  string
	Scalars           []codegen.ScalarInfo
	Types             []codegen.TypeInfo
	ImportedTypes     []ImportedTypeInfo
	TypeImports       []TypeImport
	DependencyModules []string
	Unions            []codegen.UnionInfo
	// UnionReads is the structural predicate the unions pick their members
	// by (D31, amended), nil without a union.
	UnionReads        *UnionReads
	Enums             []codegen.EnumInfo
	CompositeDefaults []CompositeDefaultInfo
	Timestamp         string

	// readUnions are the unions UnionReads picks the members of.
	readUnions map[string]bool

	// tagUnions are the discriminated unions whose model fields pydantic
	// reads by the discriminator, with no read_union_field before it
	// (python.tagged_union_decode = "tag"); empty under "structural".
	tagUnions map[string]bool

	// DecodesTaggedUnionsByTag is python.tagged_union_decode = "tag":
	// unions.py's read_union_value then takes a discriminated union's
	// member by its discriminator and validates it under the caller's
	// settings.
	DecodesTaggedUnionsByTag bool

	// omitsVersionField is python.version_field = "off": the model of a
	// @versioned or @optimistic table holds no row version, version_.
	omitsVersionField bool

	// checksFiniteBounds is python.finite_bounded_numbers = "on": validate_all
	// refuses NaN and infinity in a field with a min or max rule.
	checksFiniteBounds bool

	// readsJSONNullAsValue is python.required_json_null = "value": None in a
	// required any-JSON field is JSON null, not a missing value.
	readsJSONNullAsValue bool

	// parsesDeclaredOnly is python.json_scalar_parse = "declared": a JSON
	// scalar's wrapper calls the library's parse only when the scalar
	// declares one.
	parsesDeclaredOnly bool

	// variants are the types' variant fields (D149), by type and field
	// name.
	variants map[string]map[string]*PyVariant

	// stateMachines are the @stateMachine declarations each model carries
	// (D118), by type name; StateMachinesOf reads them.
	stateMachines map[string][]StateMachineInfo

	// ImportedEnumNames lists imported enum names so templates and default
	// classification can distinguish dependency-owned enums from models.
	ImportedEnumNames []string

	// HasDateTime is true when a scalar maps to Python datetime; scalars.py
	// imports the datetime module for it.
	HasDateTime bool

	// HasGenericJSON is true when the module uses Generic.JSON; scalars.py
	// imports json and math for its host-value validator.
	HasGenericJSON bool

	// HasDecimal is true when a scalar maps to decimal.Decimal
	// (Generic.Decimal, D84); scalars.py imports the decimal module for it.
	HasDecimal bool

	// HasDecimalDigits and HasVectorDimensions are true when a type's
	// validate_all checks a field's digit rules (D84), with the helpers
	// types.py then holds.
	HasDecimalDigits    bool
	HasVectorDimensions bool

	// HasJSONParse is true when a scalar's wrapper takes and returns JSON
	// values (pythonParsesJSON); scalars.py imports json, and superscalar
	// when it is installed, for it.
	HasJSONParse bool
	// HasJSONLibraryParse is true when a scalar's JSON wrapper calls the
	// scalar library's parse: HasJSONParse, less the scalars
	// python.json_scalar_parse = "declared" keeps as they are.
	HasJSONLibraryParse bool

	// Custom superscalar implementation flags (any scalar).
	HasCustomNormalize bool
	HasCustomValidate  bool
	HasCustomParse     bool

	// HasVersionedTypes is true when a DB table is @versioned;
	// types.py then declares the generic HistoryRecord model.
	HasVersionedTypes bool

	// NeedsLiteralImport is true when generated types use typing.Literal for
	// discriminated-union member discriminator fields.
	NeedsLiteralImport bool

	// ModelRebuildTypes lists locally-defined pydantic models that must call
	// model_rebuild() after unions and dependency packages are imported.
	ModelRebuildTypes []string

	// UnionDependencyModules lists imported packages whose types must be
	// merged into the model_rebuild namespace.
	UnionDependencyModules []string

	// Naming supplies the scalar library's PyPI and import names.
	Naming naming.Naming

	// VersionGraphs are the typed facades of the graphs the schema
	// declares, each written as <module>/versiongraph_<name>.py. The
	// package then depends on the version graph's Python runtime
	// (Naming.VersionGraphPyPIDist).
	VersionGraphs []VersionGraphInfo

	// VersionGraphDepPath is the uv path source of the version graph's
	// Python runtime, relative to the output directory, set by
	// SetVersionGraphPath. Empty names the dependency without a source.
	VersionGraphDepPath string

	// Behaviors are the types that compose behaviors, each with its
	// <T>Behaviors and the models and enums its behaviors' fields hold
	// (D58), written as behaviors.py. Nil when no type composes one.
	Behaviors []behaviortypes.Type
}

// CompositeDefaultInfo is one generated fresh-value accessor.
type CompositeDefaultInfo struct {
	FunctionName string
	Type         string
	JSONLiteral  string
}

// PyVariant is a variant field (D149) as its model reads and validates it:
// the union, the module whose unions.py holds its arms, and the field and
// its sibling by wire and attribute name.
type PyVariant struct {
	Union  string
	Module string
	Key    string
	Attr   string
	ByKey  string
	ByAttr string
	Snake  string
}

// Variant is typeName's variant field named field, or nil.
func (o *ModuleOutput) Variant(typeName, field string) *PyVariant {
	return o.variants[typeName][field]
}

// VariantsOf are typeName's variant fields in field order.
func (o *ModuleOutput) VariantsOf(t codegen.TypeInfo) []*PyVariant {
	var out []*PyVariant
	for _, f := range t.Fields {
		if v := o.variants[t.Name][f.Name]; v != nil {
			out = append(out, v)
		}
	}
	return out
}

// HasVariants reports whether a model holds a variant field, which types.py
// then imports model_validator for.
func (o *ModuleOutput) HasVariants() bool {
	return len(o.variants) > 0
}

// buildVariants records each type's variant fields (D149), each with the
// module of the unions.py that holds its union's arms: this package's, or
// the dependency's that declares the union. A field whose sibling breaks
// the rules, which only a dependency's union can reach past the loader,
// fails the build.
func buildVariants(schema *ir.Schema, opts Options, output *ModuleOutput) error {
	for _, t := range output.Types {
		td := schema.Types[t.Name]
		if td == nil {
			td = schema.Inputs[t.Name]
		}
		variants, err := codegen.VariantFieldsOf(td, schema, opts.Dependencies)
		if err != nil {
			return fmt.Errorf("pygen: %w", err)
		}
		attrs := map[string]string{}
		for _, f := range t.Fields {
			attrs[f.Name] = f.TargetName
		}
		for _, v := range variants {
			module := ".unions"
			if schema.Unions[v.Union.Name] == nil {
				for _, name := range sortedDependencyNames(opts.Dependencies) {
					if opts.Dependencies[name].Unions[v.Union.Name] != nil {
						module = opts.Naming.PythonTypesModule(moduleStem(name)) + ".unions"
						break
					}
				}
			}
			if output.variants == nil {
				output.variants = map[string]map[string]*PyVariant{}
			}
			if output.variants[t.Name] == nil {
				output.variants[t.Name] = map[string]*PyVariant{}
			}
			output.variants[t.Name][v.Field.Name] = &PyVariant{
				Union:  v.Union.Name,
				Module: module,
				Key:    v.FieldKey(),
				Attr:   attrs[v.Field.Name],
				ByKey:  v.ByKey(),
				ByAttr: attrs[v.By.Name],
				Snake:  codegen.ToSnakeCase(v.Field.Name),
			}
		}
	}
	return nil
}

// sortedDependencyNames returns the names of the loaded dependencies in
// order.
func sortedDependencyNames(dependencies map[string]*ir.Schema) []string {
	names := make([]string, 0, len(dependencies))
	for name, dep := range dependencies {
		if dep != nil {
			names = append(names, name)
		}
	}
	sort.Strings(names)
	return names
}

// ReadsUnion reports whether field holds a union unions.py picks the
// member of, which its model reads with read_union_field. A discriminated
// union under python.tagged_union_decode = "tag" is not one: pydantic
// reads it by its alias's discriminator.
func (o *ModuleOutput) ReadsUnion(field codegen.FieldInfo) bool {
	return field.IsUnion && o.readUnions[field.Type] && !o.tagUnions[field.Type]
}

// DropsVersionKey reports whether t's model drops a payload's _version
// before it validates: the model of a @versioned or @optimistic table
// under python.version_field = "off", which holds no row version, when
// @strictJSON makes its extra='forbid' refuse the key the store writes
// into every row. A table that declares a _version field holds it.
func (o *ModuleOutput) DropsVersionKey(t codegen.TypeInfo) bool {
	if !o.omitsVersionField || t.Role != ir.RoleDBTable || (!t.Versioned && !t.Optimistic) || !t.StrictJSON {
		return false
	}
	for _, f := range t.Fields {
		if f.Name == "_version" {
			return false
		}
	}
	return true
}

// HasVersionKeyDrops reports whether a model drops _version
// (DropsVersionKey), which types.py then imports model_validator for.
func (o *ModuleOutput) HasVersionKeyDrops() bool {
	for _, t := range o.Types {
		if o.DropsVersionKey(t) {
			return true
		}
	}
	return false
}

// HasUnionFieldReads reports whether a model reads a union field with
// read_union_field, which types.py then imports field_validator for.
func (o *ModuleOutput) HasUnionFieldReads() bool {
	for _, typeInfo := range o.Types {
		for _, field := range typeInfo.Fields {
			if o.ReadsUnion(field) {
				return true
			}
		}
	}
	return false
}

// VariantUnions are the package's variant unions (D149), whose arms
// unions.py holds for read_variant_field and check_variant_field.
func (o *ModuleOutput) VariantUnions() []codegen.UnionInfo {
	var out []codegen.UnionInfo
	for _, u := range o.Unions {
		if u.IsVariant() {
			out = append(out, u)
		}
	}
	return out
}

// UnionMemberTypeNames returns the sorted unique member type names across
// all unions, for the import at the top of unions.py. Members resolve
// against types.py, which binds both local models and imported names.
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

// ExportedTypeNames returns the sorted names re-exported from types.py:
// locally generated models plus imported bindings.
func (o *ModuleOutput) ExportedTypeNames() []string {
	names := make([]string, 0, len(o.Types)+len(o.ImportedTypes))
	for _, t := range o.Types {
		names = append(names, t.Name)
	}
	for _, t := range o.ImportedTypes {
		names = append(names, t.Name)
	}
	if o.HasVersionedTypes {
		names = append(names, "HistoryRecord")
	}
	sort.Strings(names)
	return names
}

// Options configures Python type generation.
type Options struct {
	// SchemaName is the service name (e.g. "web-db").
	SchemaName string

	// Dependencies maps dependency service names to their loaded schemas,
	// used to classify imported symbols.
	Dependencies map[string]*ir.Schema

	// Naming supplies the module prefix and scalar library coordinates.
	// Empty fields fall back to naming.Default().
	Naming naming.Naming

	// Registry declares the behaviors the schema's types compose, whose
	// fields behaviors.py types; a schema that composes none needs none.
	Registry *registry.Registry

	// ImportPermission is the DB service's outputs.sql.importPermission
	// (#1043), which each version graph's facade hands its engine: the
	// permission a save, a commit or a merge that names its time needs.
	// Empty for none.
	ImportPermission string

	// Clock stamps the generated output.
	Clock codegen.Clock
}

// moduleStem folds a schema name to Python identifier characters: letters
// and digits lower-cased, everything else '_', runs and edges trimmed.
func moduleStem(schemaName string) string {
	var b strings.Builder
	for _, r := range schemaName {
		switch {
		case unicode.IsLetter(r), unicode.IsDigit(r):
			b.WriteRune(unicode.ToLower(r))
		default:
			b.WriteRune('_')
		}
	}
	stem := strings.Trim(b.String(), "_")
	return strings.ReplaceAll(stem, "__", "_")
}

// ModuleNameFor is the name of the module WriteTypes writes schemaName's
// types into, the directory of that name inside the package directory:
// n's prefix before the schema name folded to Python identifier
// characters. An empty n is naming.Default().
func ModuleNameFor(schemaName string, n naming.Naming) string {
	return n.OrDefault().PythonTypesModule(moduleStem(schemaName))
}

// Generate generates Python types from a v2 IR schema.
func Generate(schema *ir.Schema, opts Options) (*ModuleOutput, error) {
	if opts.Clock == nil {
		opts.Clock = codegen.DefaultClock()
	}
	opts.Naming = opts.Naming.OrDefault()

	output := &ModuleOutput{
		SchemaName:       opts.SchemaName,
		PythonModuleName: ModuleNameFor(opts.SchemaName, opts.Naming),
		Naming:           opts.Naming,
		Timestamp:        opts.Clock.RFC3339(),
	}

	extraction := codegen.ExtractionConfig{
		Language:            "python",
		PrimitiveMapper:     inferPythonType,
		FieldTypeMapper:     fieldTypeMapperPython,
		FieldNameMapper:     toPythonFieldName,
		ScalarPostProcessor: refinePythonScalarType,
	}

	output.Scalars = codegen.ExtractScalars(schema, extraction)
	for _, scalar := range output.Scalars {
		if scalar.Name == genericJSONScalar {
			output.HasGenericJSON = true
		}
		if scalar.Traits.IsDateTimeLike {
			output.HasDateTime = true
		}
		if scalar.HasCustomNormalize {
			output.HasCustomNormalize = true
		}
		if scalar.HasCustomValidate {
			output.HasCustomValidate = true
		}
		if scalar.HasCustomParse {
			output.HasCustomParse = true
		}
		if pythonParsesJSON(scalar) {
			output.HasJSONParse = true
			if scalar.HasCustomParse || !opts.Naming.Python.ParsesDeclaredJSONScalarsOnly() {
				output.HasJSONLibraryParse = true
			}
		}
		if isPythonDecimal(scalar) {
			output.HasDecimal = true
		}
	}

	imported, err := resolveImports(schema, opts)
	if err != nil {
		return nil, err
	}
	output.ImportedTypes = imported.types
	output.TypeImports = imported.imports
	for _, typeImport := range imported.imports {
		output.DependencyModules = append(output.DependencyModules, typeImport.ModuleName)
	}
	for name := range imported.enumNames {
		output.ImportedEnumNames = append(output.ImportedEnumNames, name)
	}
	sort.Strings(output.ImportedEnumNames)

	output.Enums = codegen.ExtractEnums(schema)
	output.Unions = codegen.ExtractUnions(schema)
	for _, def := range codegen.ExtractCompositeDefaults(schema) {
		output.CompositeDefaults = append(output.CompositeDefaults, CompositeDefaultInfo{
			FunctionName: "default_" + codegen.ToSnakeCase(def.Name),
			Type:         def.Type,
			JSONLiteral:  strconv.Quote(def.CanonicalJSON),
		})
	}

	objectTypes := codegen.ExtractTypes(schema, output.Scalars, extraction, localObjectRoles...)
	output.omitsVersionField = !opts.Naming.Python.WritesVersionField()
	output.checksFiniteBounds = opts.Naming.Python.ChecksFiniteBoundedNumbers()
	output.readsJSONNullAsValue = opts.Naming.Python.ReadsRequiredJSONNullAsValue()
	output.parsesDeclaredOnly = opts.Naming.Python.ParsesDeclaredJSONScalarsOnly()
	if !output.omitsVersionField {
		objectTypes = codegen.AddVersionFields(objectTypes, extraction)
	}
	inputTypes := codegen.ExtractTypes(schema, output.Scalars, extraction, ir.RoleAPIInput)
	output.Types = append(objectTypes, inputTypes...)
	output.HasVersionedTypes = codegen.HasHistoryTypes(objectTypes)
	for _, t := range output.Types {
		for _, f := range t.Fields {
			if f.Digits != nil && f.Digits.Decimal {
				output.HasDecimalDigits = true
			}
			if f.Digits != nil && f.Digits.Dimensions > 0 {
				output.HasVectorDimensions = true
			}
		}
	}

	if len(output.Unions) > 0 {
		model, err := codegen.BuildReadModel(schema, opts.Dependencies)
		if err != nil {
			return nil, err
		}
		output.UnionReads = buildUnionReads(model, output.Scalars)
		output.readUnions = map[string]bool{}
		output.tagUnions = map[string]bool{}
		output.DecodesTaggedUnionsByTag = opts.Naming.Python.DecodesTaggedUnionsByTag()
		for _, union := range model.Unions {
			output.readUnions[union.Name] = true
			if output.DecodesTaggedUnionsByTag && union.IsDiscriminated() {
				output.tagUnions[union.Name] = true
			}
		}
	}
	applyUnionDiscriminatorLiterals(output)
	if err := buildVariants(schema, opts, output); err != nil {
		return nil, err
	}
	collectModelRebuildTypes(output, imported.enumNames)
	if err := buildStateMachines(schema, opts, output); err != nil {
		return nil, err
	}

	if output.VersionGraphs, err = versionGraphs(schema, !output.omitsVersionField, opts.ImportPermission); err != nil {
		return nil, err
	}
	if output.Behaviors, err = behaviortypes.Build(schema, opts.Registry); err != nil {
		return nil, err
	}
	if err := checkBehaviorNames(output.Behaviors); err != nil {
		return nil, err
	}

	return output, nil
}

// isVersionField reports whether field is the _version metadata field
// codegen.AddVersionFields gives a versioned table.
func isVersionField(field codegen.FieldInfo) bool {
	return field.Name == "_version" && field.InternalMetadata
}

// applyUnionDiscriminatorLiterals rewrites each discriminated-union member's
// discriminator field type to typing.Literal["<value>"] so pydantic v2 can
// dispatch by discriminator during validation.
func applyUnionDiscriminatorLiterals(output *ModuleOutput) {
	type memberDiscriminator struct {
		field string
		value string
	}
	discriminators := map[string]memberDiscriminator{}
	for _, union := range output.Unions {
		if union.Discriminator == "" {
			continue
		}
		for _, member := range union.Members {
			if member.DiscriminatorValue == "" {
				continue
			}
			discriminators[member.Name] = memberDiscriminator{
				field: union.Discriminator,
				value: member.DiscriminatorValue,
			}
		}
	}
	if len(discriminators) == 0 {
		return
	}

	for i := range output.Types {
		disc, ok := discriminators[output.Types[i].Name]
		if !ok {
			continue
		}
		for j := range output.Types[i].Fields {
			field := &output.Types[i].Fields[j]
			if field.Name != disc.field {
				continue
			}
			field.TargetType = "Literal[" + pythonQuote(disc.value) + "]"
			output.NeedsLiteralImport = true
		}
	}
}

// collectModelRebuildTypes finds local models that need model_rebuild() after
// import: models with union-typed fields (the union alias is defined in
// unions.py, after types.py) and models with fields typed by imported models
// (bound to Any shims until the dependency package is importable).
func collectModelRebuildTypes(output *ModuleOutput, importedEnumNames map[string]bool) {
	importedByName := make(map[string]ImportedTypeInfo, len(output.ImportedTypes))
	for _, imported := range output.ImportedTypes {
		importedByName[imported.Name] = imported
	}
	localEnums := make(map[string]bool, len(output.Enums))
	for _, e := range output.Enums {
		localEnums[e.Name] = true
	}

	depModules := map[string]struct{}{}
	var rebuildTypes []string

	for _, typeInfo := range output.Types {
		needsRebuild := false
		for _, field := range typeInfo.Fields {
			if field.IsUnion {
				needsRebuild = true
				continue
			}
			imported, ok := importedByName[field.Type]
			if !ok || field.IsScalar || localEnums[field.Type] || importedEnumNames[field.Type] {
				continue
			}
			needsRebuild = true
			depModules[imported.ModuleName] = struct{}{}
		}
		if needsRebuild {
			rebuildTypes = append(rebuildTypes, typeInfo.Name)
		}
	}

	sort.Strings(rebuildTypes)
	output.ModelRebuildTypes = rebuildTypes

	if len(depModules) == 0 {
		return
	}
	modules := make([]string, 0, len(depModules))
	for moduleName := range depModules {
		modules = append(modules, moduleName)
	}
	sort.Strings(modules)
	output.UnionDependencyModules = modules
}

// toPythonFieldName converts a schema field name to snake_case. Pydantic
// reserves leading underscores for private attributes, so wire names that
// begin with an underscore use a legal model attribute and retain their
// original spelling through the generated Field alias.
func toPythonFieldName(name string) string {
	snakeName := codegen.ToSnakeCase(name)
	if strings.HasPrefix(snakeName, "_") {
		snakeName = strings.TrimLeft(snakeName, "_") + "_"
	}
	if _, isKeyword := pythonKeywords[snakeName]; isKeyword {
		return snakeName + "_"
	}
	return snakeName
}

// inferPythonType infers a Python type from the host-language primitive when
// the scalar has no Python TypeMappings entry.
func inferPythonType(primitive ir.LanguagePrimitive, scalarName string) string {
	traits := codegen.GuessScalarTraits(scalarName)
	switch primitive {
	case ir.LanguageString:
		if traits.IsDateTimeLike {
			return "datetime.datetime"
		}
		if traits.IsJSONLike || traits.IsLocationLike || traits.IsObjectLike {
			return "dict"
		}
		return "str"
	case ir.LanguageNumber:
		if traits.IsIntegerLike {
			return "int"
		}
		return "float"
	case ir.LanguageBoolean:
		return "bool"
	case ir.LanguageObject:
		return "dict"
	}
	return "str"
}

func refinePythonScalarType(scalar *codegen.ScalarInfo, scalarDef *ir.ScalarDef) {
	if _, hasMapping := scalarDef.TypeMappings["python"]; hasMapping {
		return
	}
	semanticPrimitive := strings.ToLower(strings.TrimSpace(scalarDef.Primitive))
	if scalar.Traits.IsIntegerLike ||
		semanticPrimitive == "int" ||
		semanticPrimitive == "int64" ||
		semanticPrimitive == "integer" {
		scalar.TargetType = "int"
	}
}

// fieldTypeMapperPython maps IR type references to Python type strings.
func fieldTypeMapperPython(typeName string, arrayDepth int, isMap bool, isRequired bool, scalarMap codegen.ScalarMap) string {
	valueType := fieldValueTypeMapperPython(typeName, arrayDepth, isMap, isRequired, scalarMap)
	if !isMap {
		return valueType
	}
	return "Dict[str, " + valueType + "]"
}

func fieldValueTypeMapperPython(typeName string, arrayDepth int, inMap bool, isRequired bool, scalarMap codegen.ScalarMap) string {
	if arrayDepth > 0 {
		elemType := fieldValueTypeMapperPython(typeName, 0, false, true, scalarMap)
		if inMap && !isRequired {
			elemType = elemType + " | None"
		}
		return codegen.WrapArray(elemType, arrayDepth, func(elem string) string { return "List[" + elem + "]" })
	}

	var resolvedType string
	if scalar, ok := scalarMap[typeName]; ok {
		if symbol := pythonScalarSymbol(*scalar); symbol != "" {
			resolvedType = symbol
		} else {
			resolvedType = scalar.Name
		}
	} else {
		switch typeName {
		case codegen.PrimitiveString:
			resolvedType = "str"
		case codegen.PrimitiveNumber:
			resolvedType = "float"
		case codegen.PrimitiveBoolean:
			resolvedType = "bool"
		default:
			resolvedType = typeName
		}
	}

	if inMap && !isRequired {
		return resolvedType + " | None"
	}

	return resolvedType
}

// pythonScalarSymbol returns the identifier-safe Python symbol for a scalar
// (e.g. "Identity.UUID" -> "IdentityUUID").
func pythonScalarSymbol(s codegen.ScalarInfo) string {
	if symbol := strings.TrimSpace(s.Tokens.Symbol); symbol != "" {
		return symbol
	}

	name := strings.TrimSpace(s.Name)
	if name == "" {
		return ""
	}

	var b strings.Builder
	for _, r := range name {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
		}
	}
	symbol := b.String()
	if symbol == "" {
		return ""
	}
	firstRune, _ := utf8.DecodeRuneInString(symbol)
	if firstRune != utf8.RuneError && unicode.IsDigit(firstRune) {
		return "Scalar" + symbol
	}
	return symbol
}

// ScalarSymbols maps each scalar's schema name, such as "Network.Uri", to the
// symbol the generated package exports for it, such as "NetworkUri".
func ScalarSymbols(output *ModuleOutput) map[string]string {
	symbols := make(map[string]string, len(output.Scalars))
	for _, scalar := range output.Scalars {
		if symbol := pythonScalarSymbol(scalar); symbol != "" {
			symbols[scalar.Name] = symbol
		}
	}
	return symbols
}

// pythonScalarModule returns the snake_case module stem for a scalar (e.g.
// "Identity.UUID" -> "identity_uuid"), used to name superscalar functions.
func pythonScalarModule(s codegen.ScalarInfo) string {
	if module := strings.TrimSpace(s.Tokens.Module); module != "" {
		return module
	}
	return codegen.ToSnakeCase(pythonScalarSymbol(s))
}
