package codegen

import (
	"fmt"
	"sort"

	ir "github.com/parable-work/superschematic/ir"
)

// FieldTypeMapper maps an IR type reference to a target language type string.
// Parameters:
//   - typeName: the base type name (scalar, enum, object, primitive, etc.)
//   - arrayDepth: how many list levels wrap the base type, as
//     ir.TypeRef.ArrayDepth reports it: 0 for T, 1 for T[], 2 for T[][]
//   - isMap: whether this is a string-keyed map type; the map value is the
//     base type wrapped arrayDepth times. A map value is never T[][], so
//     isMap implies arrayDepth <= 1.
//   - isRequired: whether the field is non-null (affects pointer types in Go)
//   - scalarMap: lookup table for resolved scalar types
//
// A mapper renders the element type once and wraps it arrayDepth times with
// WrapArray.
type FieldTypeMapper func(typeName string, arrayDepth int, isMap bool, isRequired bool, scalarMap ScalarMap) string

// WrapArray applies wrap to elem depth times, innermost first, so depth 2
// returns wrap(wrap(elem)). Depth 0 (or less) returns elem unchanged.
//
// Type mappers pass the target language's list constructor, for example
// func(e string) string { return "[]" + e } for Go. JSON Schema builders
// with their own schema type pass a function that returns an array schema
// whose items are its argument.
func WrapArray[T any](elem T, depth int, wrap func(T) T) T {
	for i := 0; i < depth; i++ {
		elem = wrap(elem)
	}
	return elem
}

// FieldNameMapper converts a schema field name to the target naming convention.
type FieldNameMapper func(name string) string

// PrimitiveTypeMapper maps a host-language primitive (and the scalar name,
// for context) to a target language type. Used as the fallback when a scalar
// has no TypeMappings entry for the target language.
type PrimitiveTypeMapper func(primitive ir.LanguagePrimitive, scalarName string) string

// ScalarPostProcessor allows language-specific post-processing of scalar info.
type ScalarPostProcessor func(scalar *ScalarInfo, scalarDef *ir.ScalarDef)

// ExtractionConfig configures the shared IR extraction layer.
type ExtractionConfig struct {
	// Language is the TypeMappings key for the target language:
	// "go", "typescript", "python", "rust", "sql", "json_schema".
	Language string

	// PrimitiveMapper maps host-language primitives to target language types
	// when no TypeMappings entry exists for the target language.
	PrimitiveMapper PrimitiveTypeMapper

	// FieldTypeMapper maps IR type references to target language types.
	FieldTypeMapper FieldTypeMapper

	// FieldNameMapper converts field names to the target naming convention.
	FieldNameMapper FieldNameMapper

	// RichTextType names the language's type of a RichText field's document
	// (#1348). Nil keeps a Generic.JSON field's.
	RichTextType func(*RichTextInfo) string

	// ScalarPostProcessor allows language-specific scalar post-processing.
	ScalarPostProcessor ScalarPostProcessor
}

// ExtractScalars extracts scalar information from the Schema IR. It reads
// type mappings from ScalarDef.TypeMappings and falls back to
// PrimitiveMapper when no mapping exists for the target language.
//
// Custom superscalar implementation flags (normalize/validate/parse) come from
// the IR itself; there is no filesystem detection in v2.
func ExtractScalars(schema *ir.Schema, config ExtractionConfig) []ScalarInfo {
	var scalars []ScalarInfo

	for _, scalarDef := range schema.Scalars {
		tokens := BuildScalarTokens(scalarDef.Name)
		scalar := ScalarInfo{
			Name:                         scalarDef.Name,
			Description:                  scalarDef.Description,
			Comment:                      scalarDef.Comment,
			Primitive:                    scalarDef.LanguagePrimitive,
			MaxLength:                    scalarDef.MaxLength,
			MinLength:                    scalarDef.MinLength,
			Pattern:                      scalarDef.Pattern,
			Format:                       scalarDef.Format,
			CaseInsensitive:              scalarDef.CaseInsensitive,
			ReservedWords:                scalarDef.ReservedWords,
			ReservedWordsCaseInsensitive: scalarDef.ReservedWordsCaseInsensitive,
			ReservedWordsMatchPartial:    scalarDef.ReservedWordsMatchPartial,
			Minimum:                      scalarDef.Minimum,
			Maximum:                      scalarDef.Maximum,
			Example:                      scalarDef.Example,
			HasCustomNormalize:           scalarDef.HasCustomNormalize,
			HasCustomValidate:            scalarDef.HasCustomValidate,
			HasCustomParse:               scalarDef.HasCustomParse,
			Tokens:                       tokens,
		}

		if mapping, ok := scalarDef.TypeMappings[config.Language]; ok {
			scalar.TargetType = mapping
		}

		if scalar.TargetType == "" && config.PrimitiveMapper != nil {
			scalar.TargetType = config.PrimitiveMapper(scalarDef.LanguagePrimitive, scalarDef.Name)
		}

		scalar.Traits = BuildScalarTraits(scalarDef, tokens, scalar.TargetType)
		if config.ScalarPostProcessor != nil {
			config.ScalarPostProcessor(&scalar, scalarDef)
		}

		scalars = append(scalars, scalar)
	}

	sort.Slice(scalars, func(i, j int) bool {
		return scalars[i].Name < scalars[j].Name
	})

	return scalars
}

// ExtractTypes extracts object type information from the Schema IR for the
// given roles. All roles share the IR's Types map; generators key off Role
// to select what they consume.
func ExtractTypes(schema *ir.Schema, scalars []ScalarInfo, config ExtractionConfig, roles ...ir.Role) []TypeInfo {
	roleSet := make(map[ir.Role]bool, len(roles))
	for _, role := range roles {
		roleSet[role] = true
	}

	var types []TypeInfo
	scalarMap := BuildScalarMap(scalars)

	for _, typeDef := range schema.Types {
		if !roleSet[typeDef.Role] {
			continue
		}

		typeInfo := TypeInfo{
			Name:               typeDef.Name,
			Owner:              typeDef.Owner,
			Role:               typeDef.Role,
			Description:        typeDef.Description,
			Comment:            typeDef.Comment,
			Extends:            typeDef.Extends,
			Fields:             make([]FieldInfo, 0, len(typeDef.Fields)),
			JsonField:          typeDef.JsonField,
			DenyUnknownFields:  typeDef.DenyUnknownFields,
			StrictJSON:         typeDef.StrictJSON,
			AllowUnknownFields: typeDef.AllowUnknownFields,
			EnvVars:            typeDef.EnvVars,
			Versioned:          typeDef.Versioned,
			VersionedConfig:    typeDef.VersionedConfig,
			Optimistic:         typeDef.Optimistic,
			Checks:             typeDef.Checks,
		}

		for _, field := range typeDef.Fields {
			typeInfo.Fields = append(typeInfo.Fields, ExtractFieldInfo(field, scalarMap, schema, config))
		}
		typeInfo.CheckReads = checkReads(typeDef, typeInfo.Fields, schema)

		types = append(types, typeInfo)
	}

	sort.Slice(types, func(i, j int) bool {
		return types[i].Name < types[j].Name
	})

	return types
}

// ExtractEnums extracts enum type information from the Schema IR.
func ExtractEnums(schema *ir.Schema) []EnumInfo {
	var enums []EnumInfo

	for _, enumDef := range schema.Enums {
		enumInfo := EnumInfo{
			Name:        enumDef.Name,
			Owner:       enumDef.Owner,
			Description: enumDef.Description,
			Comment:     enumDef.Comment,
			Values:      make([]EnumValueInfo, 0, len(enumDef.Values)),
		}

		for _, val := range enumDef.Values {
			valueInfo := EnumValueInfo{
				Name:        val.Name,
				Value:       val.Name,
				Description: val.Description,
				Comment:     val.Comment,
			}
			if val.SerializedAs != "" {
				valueInfo.Value = val.SerializedAs
			}
			enumInfo.Values = append(enumInfo.Values, valueInfo)
		}

		enums = append(enums, enumInfo)
	}

	sort.Slice(enums, func(i, j int) bool {
		return enums[i].Name < enums[j].Name
	})

	return enums
}

// ExtractUnions extracts union type information from the Schema IR.
func ExtractUnions(schema *ir.Schema) []UnionInfo {
	var unions []UnionInfo

	for _, unionDef := range schema.Unions {
		discriminator := detectUnionDiscriminator(unionDef.Types, schema)
		members := buildUnionMembers(unionDef.Types, discriminator, schema)
		unions = append(unions, UnionInfo{
			Name:          unionDef.Name,
			Description:   unionDef.Description,
			Comment:       unionDef.Comment,
			Types:         append([]string{}, unionDef.Types...),
			Discriminator: discriminator,
			Members:       members,
			By:            unionDef.By,
			Arms:          unionDef.ArmList(),
		})
	}

	sort.Slice(unions, func(i, j int) bool {
		return unions[i].Name < unions[j].Name
	})

	return unions
}

// BaseTypeNames returns the set of type names other types extend. Base
// classes are flattened into their subclasses at load time; generators that
// materialize storage (tables, repositories) skip these.
func BaseTypeNames(schema *ir.Schema) map[string]bool {
	bases := make(map[string]bool)
	for _, typeDef := range schema.Types {
		if typeDef.Extends != "" {
			bases[typeDef.Extends] = true
		}
	}
	return bases
}

// ExtractFieldInfo extracts field information from an IR FieldDef.
func ExtractFieldInfo(field *ir.FieldDef, scalarMap ScalarMap, schema *ir.Schema, config ExtractionConfig) FieldInfo {
	required := field.Required && !field.AutoGenerated

	targetName := field.Name
	if config.FieldNameMapper != nil {
		targetName = config.FieldNameMapper(field.Name)
	}

	var targetType string
	if config.FieldTypeMapper != nil {
		targetType = config.FieldTypeMapper(
			field.TypeRef.Name,
			field.TypeRef.ArrayDepth(),
			field.TypeRef.IsMap,
			required,
			scalarMap,
		)
	}

	fieldInfo := FieldInfo{
		Name:             field.Name,
		TargetName:       targetName,
		Type:             field.TypeRef.Name,
		TargetType:       targetType,
		Required:         required,
		RequiredNull:     field.RequiredNull,
		DistinctNull:     field.DistinctNull,
		TakesNull:        field.TakesNull,
		WriteNull:        field.WriteNull,
		OmitEmpty:        field.OmitEmpty,
		OrderedKeys:      field.OrderedKeys,
		InternalMetadata: field.InternalMetadata,
		Secret:           field.Secret,
		IsArray:          field.TypeRef.IsArray,
		IsArrayOfArrays:  field.TypeRef.IsArrayOfArrays,
		IsMap:            field.TypeRef.IsMap,
		IsPrimitive:      IsLanguagePrimitive(field.TypeRef.Name),
		InheritedFrom:    field.InheritedFrom,
		Description:      field.Description,
		Comment:          field.Comment,
		Validations:      []ValidationRule{},
		Default:          field.Default,
	}

	if scalarInfo, ok := scalarMap[field.TypeRef.Name]; ok {
		fieldInfo.IsScalar = true
		fieldInfo.ScalarInfo = scalarInfo
	}

	if schema != nil {
		if _, ok := schema.Unions[field.TypeRef.Name]; ok {
			fieldInfo.IsUnion = true
		}
	}

	if field.IsRelation() || field.HasMany || field.ManyToMany {
		fieldInfo.IsRelation = true
	}

	fieldInfo.Validations = buildValidations(fieldInfo.ScalarInfo, field, fieldInfo.Required)
	fieldInfo.Limits = EffectiveLimits(fieldInfo.ScalarInfo, field)
	fieldInfo.Digits = DigitRulesOf(field)

	// A document is a JSON value with a type of its own (#1348).
	if fieldInfo.RichText = NewRichTextInfo(field); fieldInfo.RichText != nil && config.RichTextType != nil {
		fieldInfo.TargetType = RichTextTargetType(fieldInfo.TargetType, config.RichTextType(fieldInfo.RichText))
	}

	// A required-null field has no value type: each language holds it in
	// its null-only type (D130).
	if field.RequiredNull {
		fieldInfo.IsPrimitive = false
		fieldInfo.Validations = []ValidationRule{}
		switch config.Language {
		case "go":
			fieldInfo.TargetType = "RequiredNull"
		case "typescript":
			fieldInfo.TargetType = "null"
		case "python":
			fieldInfo.TargetType = "None"
		case "rust":
			fieldInfo.TargetType = "()"
		}
	}

	return fieldInfo
}

// AddVersionFields appends superschematic's readable _version metadata field to
// versioned and optimistic DB table type models. Generators opt in
// explicitly, so a language gets the field only once its generator supports
// it (Go, TypeScript, Rust and Python today).
func AddVersionFields(types []TypeInfo, config ExtractionConfig) []TypeInfo {
	for i := range types {
		if types[i].Role != ir.RoleDBTable || (!types[i].Versioned && !types[i].Optimistic) {
			continue
		}
		if hasFieldNamed(types[i].Fields, "_version") {
			continue
		}
		types[i].Fields = append(types[i].Fields, versionFieldInfo(config))
	}
	return types
}

// HasHistoryTypes reports whether a DB table type is @versioned: its
// history readers return HistoryRecord, which the types module then
// declares. An @optimistic table has _version and no history.
func HasHistoryTypes(types []TypeInfo) bool {
	for _, t := range types {
		if t.Role == ir.RoleDBTable && t.Versioned {
			return true
		}
	}
	return false
}

func hasFieldNamed(fields []FieldInfo, name string) bool {
	for _, field := range fields {
		if field.Name == name {
			return true
		}
	}
	return false
}

func versionFieldInfo(config ExtractionConfig) FieldInfo {
	targetName := "_version"
	if config.FieldNameMapper != nil {
		targetName = config.FieldNameMapper(targetName)
	}

	targetType := "number"
	switch config.Language {
	case "go":
		targetType = "int64"
	case "typescript":
		targetType = "number"
	case "rust":
		targetType = "i64"
	case "python":
		targetType = "int"
	}

	return FieldInfo{
		Name:             "_version",
		TargetName:       targetName,
		Type:             PrimitiveNumber,
		TargetType:       targetType,
		Required:         true,
		InternalMetadata: true,
		IsPrimitive:      true,
		Validations:      []ValidationRule{},
	}
}

// buildUnionMembers constructs the per-member metadata for a union, including
// each member's discriminator literal value when one is present. The returned
// slice is index-aligned with memberTypeNames.
func buildUnionMembers(memberTypeNames []string, discriminator string, schema *ir.Schema) []UnionMemberInfo {
	members := make([]UnionMemberInfo, 0, len(memberTypeNames))
	for _, typeName := range memberTypeNames {
		member := UnionMemberInfo{Name: typeName}
		if discriminator != "" && schema != nil {
			if typeDef, ok := schema.Types[typeName]; ok && typeDef != nil {
				for _, field := range typeDef.Fields {
					if field == nil || !field.InternalMetadata {
						continue
					}
					if field.Name != discriminator {
						continue
					}
					if field.Default != nil {
						member.DiscriminatorValue = *field.Default
					}
					break
				}
			}
		}
		members = append(members, member)
	}
	return members
}

// detectUnionDiscriminator returns the name of a field present on every union
// member that is marked @internalMetadata. When members do not share such a
// field, it returns the empty string.
func detectUnionDiscriminator(memberTypeNames []string, schema *ir.Schema) string {
	if len(memberTypeNames) == 0 || schema == nil {
		return ""
	}

	candidate := ""
	for i, typeName := range memberTypeNames {
		typeDef, ok := schema.Types[typeName]
		if !ok || typeDef == nil {
			return ""
		}

		memberCandidate := ""
		for _, field := range typeDef.Fields {
			if field == nil || !field.InternalMetadata {
				continue
			}
			memberCandidate = field.Name
			break
		}

		if memberCandidate == "" {
			return ""
		}
		if i == 0 {
			candidate = memberCandidate
			continue
		}
		if memberCandidate != candidate {
			return ""
		}
	}

	return candidate
}

// buildValidations creates validation rules from required/scalar/field
// constraints. Rule ordering is stable and deterministic: required,
// scalar-derived rules (FromScalar), then field-derived rules.
func buildValidations(scalar *ScalarInfo, field *ir.FieldDef, required bool) []ValidationRule {
	var rules []ValidationRule

	if required {
		rules = append(rules, ValidationRule{
			Validator: "required",
			Message:   "required field",
		})
	}

	if scalar != nil {
		if scalar.MaxLength > 0 {
			rules = append(rules, ValidationRule{
				Validator:  "maxLength",
				Message:    fmt.Sprintf("must be at most %d characters", scalar.MaxLength),
				Value:      scalar.MaxLength,
				FromScalar: true,
			})
		}

		if scalar.MinLength > 0 {
			rules = append(rules, ValidationRule{
				Validator:  "minLength",
				Message:    fmt.Sprintf("must be at least %d characters", scalar.MinLength),
				Value:      scalar.MinLength,
				FromScalar: true,
			})
		}

		if scalar.Pattern != "" {
			rules = append(rules, ValidationRule{
				Validator:  "pattern",
				Message:    "invalid format",
				Value:      scalar.Pattern,
				FromScalar: true,
			})
		}

		if scalar.Primitive == ir.LanguageString && len(scalar.ReservedWords) > 0 {
			rules = append(rules, ValidationRule{
				Validator:  "reservedWord",
				Message:    "contains reserved word",
				Value:      scalar.ReservedWords,
				FromScalar: true,
			})
		}

		if scalar.Minimum != nil {
			rules = append(rules, ValidationRule{
				Validator:  "min",
				Message:    fmt.Sprintf("must be at least %d", *scalar.Minimum),
				Value:      *scalar.Minimum,
				FromScalar: true,
			})
		}

		if scalar.Maximum != nil {
			rules = append(rules, ValidationRule{
				Validator:  "max",
				Message:    fmt.Sprintf("must be at most %d", *scalar.Maximum),
				Value:      *scalar.Maximum,
				FromScalar: true,
			})
		}
	}

	if field != nil {
		if field.ValidateMaxLength != nil {
			rules = append(rules, ValidationRule{
				Validator: "maxLength",
				Message:   fmt.Sprintf("must be at most %d characters", *field.ValidateMaxLength),
				Value:     *field.ValidateMaxLength,
			})
		}

		if field.ValidateMinLength != nil {
			rules = append(rules, ValidationRule{
				Validator: "minLength",
				Message:   fmt.Sprintf("must be at least %d characters", *field.ValidateMinLength),
				Value:     *field.ValidateMinLength,
			})
		}

		if field.ValidateListMax != nil {
			rules = append(rules, ValidationRule{
				Validator: "listMax",
				Message:   fmt.Sprintf("must contain at most %d items", *field.ValidateListMax),
				Value:     *field.ValidateListMax,
			})
		}

		if field.ValidateListMin != nil {
			rules = append(rules, ValidationRule{
				Validator: "listMin",
				Message:   fmt.Sprintf("must contain at least %d items", *field.ValidateListMin),
				Value:     *field.ValidateListMin,
			})
		}

		if field.ValidatePattern != "" {
			rules = append(rules, ValidationRule{
				Validator: "pattern",
				Message:   "invalid format",
				Value:     field.ValidatePattern,
			})
		}

		if field.ValidateMin != nil {
			rules = append(rules, ValidationRule{
				Validator: "min",
				Message:   fmt.Sprintf("must be at least %g", *field.ValidateMin),
				Value:     *field.ValidateMin,
			})
		}

		if field.ValidateMax != nil {
			rules = append(rules, ValidationRule{
				Validator: "max",
				Message:   fmt.Sprintf("must be at most %g", *field.ValidateMax),
				Value:     *field.ValidateMax,
			})
		}

		if field.HasIn() {
			rules = append(rules, ValidationRule{
				Validator: "in",
				Message:   field.InMessage(),
				Value:     field.ValidateIn,
			})
		}
	}

	return rules
}

// BuildScalarSQLMapping builds a map of scalar names to SQL types from IR
// scalars. Bare language primitives are included alongside declared scalars.
func BuildScalarSQLMapping(schema *ir.Schema) map[string]string {
	mapping := map[string]string{
		PrimitiveString:  "TEXT",
		PrimitiveNumber:  "DOUBLE PRECISION",
		PrimitiveBoolean: "BOOLEAN",
	}

	for _, scalarDef := range schema.Scalars {
		if sqlType, ok := scalarDef.TypeMappings["sql"]; ok {
			mapping[scalarDef.Name] = sqlType
			continue
		}
		if inferred := primitiveToSQLType(scalarDef.LanguagePrimitive); inferred != "" {
			mapping[scalarDef.Name] = inferred
		}
	}

	return mapping
}

func primitiveToSQLType(primitive ir.LanguagePrimitive) string {
	switch primitive {
	case ir.LanguageString:
		return "TEXT"
	case ir.LanguageNumber:
		return "DOUBLE PRECISION"
	case ir.LanguageBoolean:
		return "BOOLEAN"
	case ir.LanguageObject:
		return "JSONB"
	default:
		return ""
	}
}

// BuildScalarJSONSchemaMapping builds a map of scalar names to JSON Schema types.
func BuildScalarJSONSchemaMapping(schema *ir.Schema) map[string]string {
	mapping := map[string]string{
		PrimitiveString:  "string",
		PrimitiveNumber:  "number",
		PrimitiveBoolean: "boolean",
	}

	for _, scalarDef := range schema.Scalars {
		if jsonSchemaType, ok := scalarDef.TypeMappings["json_schema"]; ok && jsonSchemaType != "" {
			mapping[scalarDef.Name] = jsonSchemaType
			continue
		}
		if inferred := primitiveToJSONSchemaType(scalarDef.LanguagePrimitive); inferred != "" {
			mapping[scalarDef.Name] = inferred
		}
	}

	return mapping
}

func primitiveToJSONSchemaType(primitive ir.LanguagePrimitive) string {
	switch primitive {
	case ir.LanguageString:
		return "string"
	case ir.LanguageNumber:
		return "number"
	case ir.LanguageBoolean:
		return "boolean"
	case ir.LanguageObject:
		return "object"
	default:
		return ""
	}
}

// WrapJSONSchemaArray wraps a JSON Schema item schema in depth levels of
// {"type": "array", "items": ...}, innermost first. Depth 1 (T[]) returns
// {"type":"array","items":item}; depth 2 (T[][]) returns
// {"type":"array","items":{"type":"array","items":item}}. Depth 0 returns item
// unchanged. item is referenced, not copied.
//
// List bounds (minItems, maxItems) belong on the returned outer schema;
// constraints on T stay on item.
func WrapJSONSchemaArray(item map[string]interface{}, depth int) map[string]interface{} {
	return WrapArray(item, depth, func(items map[string]interface{}) map[string]interface{} {
		return map[string]interface{}{
			"type":  "array",
			"items": items,
		}
	})
}
