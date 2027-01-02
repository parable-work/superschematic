// Shared helpers for parsing @default values into language-typed literals.
package codegen

import (
	"bytes"
	"encoding/json"
	"iter"
	"strconv"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
)

// EnumLookup reports whether a type name refers to an enum visible from the
// current module (either declared locally or imported from a dependency).
// Per-language generators construct an EnumLookup from their list of local +
// imported enums and pass it into ClassifyDefault.
type EnumLookup func(typeName string) bool

// BuildEnumLookup records the local and imported enum names visible to
// one module. An imported name may also be present among the local names.
func BuildEnumLookup(local []EnumInfo, imported iter.Seq[string]) EnumLookup {
	known := make(map[string]bool, len(local))
	for _, enum := range local {
		known[enum.Name] = true
	}
	for name := range imported {
		known[name] = true
	}
	return func(name string) bool { return known[name] }
}

// DefaultLiteralKind classifies how the raw @default value string should be
// parsed and rendered as a typed literal.
type DefaultLiteralKind int

const (
	// DefaultLiteralUnknown means the field type cannot carry a default
	// literal in the current pipeline (array, map, union, object reference,
	// or a scalar without a recognised primitive). Generators skip emission.
	DefaultLiteralUnknown DefaultLiteralKind = iota
	DefaultLiteralBool
	DefaultLiteralInt
	DefaultLiteralFloat
	DefaultLiteralString
	DefaultLiteralEnum
	DefaultLiteralEmptyArray
	// DefaultLiteralEmptyMap is `{}` on a map field: an absent key reads
	// as an empty map in every language.
	DefaultLiteralEmptyMap
	// DefaultLiteralJSON is the text of a JSON value on a single field of
	// a scalar that holds any JSON value (Generic.JSON): the default is
	// the value the text parses to, JSONDefault, not the text (#1055).
	DefaultLiteralJSON
)

// PrimitiveDefault checks the spelling of a boolean or numeric default.
// Keep the numeric text for each generator to add its own type suffix.
func PrimitiveDefault(raw string, kind DefaultLiteralKind) (string, bool) {
	text := strings.TrimSpace(raw)
	switch kind {
	case DefaultLiteralBool:
		text = strings.ToLower(text)
		if text == "true" || text == "false" {
			return text, true
		}
	case DefaultLiteralInt:
		if _, err := strconv.ParseInt(text, 10, 64); err == nil {
			return text, true
		}
	case DefaultLiteralFloat:
		if _, err := strconv.ParseFloat(text, 64); err == nil {
			return text, true
		}
	}
	return "", false
}

// JSONDefault is the default of a field that holds any JSON value, as the
// compact JSON of the value the schema's text parses to. ok is false for a
// text that is not one JSON value, and for null, which is a missing value
// there and no default.
func JSONDefault(raw string) (string, bool) {
	var compact bytes.Buffer
	if err := json.Compact(&compact, []byte(raw)); err != nil {
		return "", false
	}
	if compact.String() == "null" {
		return "", false
	}
	return compact.String(), true
}

// HoldsAnyJSON reports whether field is a single value of a scalar that
// holds any JSON value, not a list or a map of it.
func HoldsAnyJSON(field FieldInfo) bool {
	return field.IsScalar && !field.IsArray && !field.IsMap && field.ScalarInfo != nil && field.ScalarInfo.Traits.IsAnyJSON
}

// DefaultNow is the V of Default<T, V> that makes a required date, time or
// timestamp field of a DB table take the time of the insert (D88): its
// column's DEFAULT is CURRENT_TIMESTAMP, CURRENT_DATE or CURRENT_TIME. The
// database fills it in, so it is no decoder's default.
const DefaultNow = "now"

// IsDefaultNow reports whether value, the default of a single field of the
// named type, is DefaultNow on a date, time or timestamp scalar.
func IsDefaultNow(typeName string, value *string, def *ir.ScalarDef) bool {
	return value != nil && *value == DefaultNow && ScalarTraitsFor(typeName, def).IsNowType()
}

// IsNowType reports whether "now" means the time of an insert. A local
// date-time is a wall time and never names that instant.
func (t ScalarTraits) IsNowType() bool {
	return t.IsDateTimeLike || t.IsDateLike || t.IsTimeLike
}

func (field FieldInfo) defaultsToNow() bool {
	if field.IsArray || field.IsMap || field.Default == nil || *field.Default != DefaultNow {
		return false
	}
	if field.ScalarInfo != nil {
		return field.ScalarInfo.Traits.IsNowType()
	}
	return GuessScalarTraits(field.Type).IsNowType()
}

// ClassifyDefault determines the literal kind for a field's default value.
// Fields with no default, or whose shape cannot be expressed as a single
// scalar literal (arrays, maps, unions, relations, object refs, or scalars
// without a recognised primitive), return DefaultLiteralUnknown, as does
// DefaultNow, which the database fills in. A single value of a scalar that
// holds any JSON value is DefaultLiteralJSON when its text is JSON and has
// no literal otherwise: the catalog gives such a scalar the string
// primitive, but its default is the value, not the text.
func ClassifyDefault(field FieldInfo, enumLookup EnumLookup) DefaultLiteralKind {
	if field.Default == nil || field.defaultsToNow() {
		return DefaultLiteralUnknown
	}
	if field.IsMap && *field.Default == "{}" {
		return DefaultLiteralEmptyMap
	}
	if field.IsArray {
		if *field.Default == "[]" {
			return DefaultLiteralEmptyArray
		}
		return DefaultLiteralUnknown
	}
	if field.IsMap || field.IsUnion || field.IsRelation {
		return DefaultLiteralUnknown
	}
	if HoldsAnyJSON(field) {
		if _, ok := JSONDefault(*field.Default); ok {
			return DefaultLiteralJSON
		}
		return DefaultLiteralUnknown
	}

	if enumLookup != nil && enumLookup(field.Type) {
		return DefaultLiteralEnum
	}

	switch fieldPrimitive(field) {
	case ir.LanguageBoolean:
		return DefaultLiteralBool
	case ir.LanguageNumber:
		// The schema's number primitive carries no int/float split; classify
		// by the literal itself so generators can render integers cleanly.
		if _, err := strconv.ParseInt(*field.Default, 10, 64); err == nil {
			return DefaultLiteralInt
		}
		return DefaultLiteralFloat
	case ir.LanguageString:
		return DefaultLiteralString
	}

	return DefaultLiteralUnknown
}

// fieldPrimitive returns the host-language primitive for the field, or ""
// if the field's type is an object, union, or scalar without a primitive.
func fieldPrimitive(field FieldInfo) ir.LanguagePrimitive {
	if field.IsScalar && field.ScalarInfo != nil && field.ScalarInfo.Primitive != "" {
		return field.ScalarInfo.Primitive
	}
	return PrimitiveOf(field.Type)
}
