package codegen

import (
	"cmp"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
)

// TypeSyntax is how a target language spells field types. FieldType,
// InferType and RefineScalarType read it, so each generator states its
// language's spellings once instead of carrying its own copy of the
// mapping logic.
type TypeSyntax struct {
	// Language is the ScalarDef.TypeMappings key for the language ("go",
	// "rust", ...). RefineScalarType keeps a scalar that has a mapping
	// under it as it is.
	Language string

	// String, Number and Boolean spell the three schema primitives.
	String, Number, Boolean string

	// Integer spells an integer scalar. Empty means the language has no
	// separate integer type, so an integer scalar is a Number.
	Integer string
	// UUID and DateTime spell a UUID-like and a date-time-like string scalar
	// that has no mapping. Empty means String.
	UUID, DateTime string
	// JSON spells a JSON- or object-like scalar and the object primitive.
	JSON string
	// Location spells a location-like scalar. Empty means JSON.
	Location string

	// List wraps an element type in one list level.
	List func(elem string) string
	// Map wraps a value type in a string-keyed map.
	Map func(value string) string
	// Optional marks a map value as nullable.
	Optional func(t string) string
	// OptionalElem marks the element of a map's list value as nullable.
	// Nil means Optional.
	OptionalElem func(elem string) string
	// OptionalNamed makes an optional scalar or named type nullable outside
	// a map as well, as Go spells such a field with a pointer.
	OptionalNamed bool

	// Scalar spells a scalar field's type. Nil means ScalarSymbol(typeName).
	Scalar func(scalar *ScalarInfo, typeName string) string
}

// FieldType maps an IR type reference to the language's type. It is a
// FieldTypeMapper.
func (s TypeSyntax) FieldType(typeName string, arrayDepth int, isMap bool, isRequired bool, scalarMap ScalarMap) string {
	valueType := s.valueType(typeName, arrayDepth, isMap, isRequired, scalarMap)
	if !isMap {
		return valueType
	}
	return s.Map(valueType)
}

func (s TypeSyntax) valueType(typeName string, arrayDepth int, inMap bool, isRequired bool, scalarMap ScalarMap) string {
	nullable := inMap && !isRequired
	if arrayDepth > 0 {
		elemType := s.valueType(typeName, 0, false, true, scalarMap)
		if nullable {
			optional := s.OptionalElem
			if optional == nil {
				optional = s.Optional
			}
			elemType = optional(elemType)
		}
		return WrapArray(elemType, arrayDepth, s.List)
	}

	resolved, named := s.resolve(typeName, scalarMap)
	if nullable || (s.OptionalNamed && named && !isRequired) {
		return s.Optional(resolved)
	}
	return resolved
}

// resolve spells a type name with no list or map around it. named reports
// whether it is a scalar or a named type rather than a primitive.
func (s TypeSyntax) resolve(typeName string, scalarMap ScalarMap) (resolved string, named bool) {
	if scalar, ok := scalarMap[typeName]; ok {
		if s.Scalar != nil {
			return s.Scalar(scalar, typeName), true
		}
		return cmp.Or(strings.TrimSpace(scalar.Tokens.Symbol), typeName), true
	}
	switch typeName {
	case PrimitiveString:
		return s.String, false
	case PrimitiveNumber:
		return s.Number, false
	case PrimitiveBoolean:
		return s.Boolean, false
	}
	return typeName, true
}

// InferType spells a scalar that has no mapping for the language from its
// host-language primitive and declared traits. It is a PrimitiveTypeMapper.
func (s TypeSyntax) InferType(primitive ir.LanguagePrimitive, traits ScalarTraits) string {
	switch primitive {
	case ir.LanguageString:
		switch {
		case traits.IsUUIDLike && s.UUID != "":
			return s.UUID
		case traits.IsDateTimeLike && s.DateTime != "":
			return s.DateTime
		case traits.IsJSONLike || traits.IsObjectLike:
			return s.JSON
		case traits.IsLocationLike:
			return cmp.Or(s.Location, s.JSON)
		}
		return s.String
	case ir.LanguageNumber:
		if traits.IsIntegerLike && s.Integer != "" {
			return s.Integer
		}
		return s.Number
	case ir.LanguageBoolean:
		return s.Boolean
	case ir.LanguageObject:
		return s.JSON
	}
	return s.String
}

// RefineScalarType types an integer scalar that has no mapping for the
// language as the language's Integer. The legacy semantic primitive
// refines an otherwise unmapped type only. It is a ScalarPostProcessor.
func (s TypeSyntax) RefineScalarType(scalar *ScalarInfo, scalarDef *ir.ScalarDef) {
	if s.Integer == "" {
		return
	}
	if _, hasMapping := scalarDef.TypeMappings[s.Language]; hasMapping {
		return
	}
	if scalar.Traits.IsIntegerLike {
		scalar.TargetType = s.Integer
		return
	}
	if scalarDef.TypeMappings["sql"] == "" && scalarDef.TypeMappings["json_schema"] == "" {
		switch strings.ToLower(strings.TrimSpace(scalarDef.Primitive)) {
		case "int", "int64", "integer":
			scalar.Traits.IsIntegerLike = true
			scalar.TargetType = s.Integer
		}
	}
}

// ScalarSymbol returns the name a generated types package declares for the
// scalar with the given canonical name ("Identity.UserID" ->
// "IdentityUserID"), or the name itself when it gives no symbol.
func ScalarSymbol(name string) string {
	return cmp.Or(strings.TrimSpace(BuildScalarTokens(name).Symbol), name)
}
