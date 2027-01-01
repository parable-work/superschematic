package typegen

import (
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	ir "github.com/parable-work/superschematic/ir"
)

// formatGoDefaultLiteral renders the raw @default value as a Go literal for
// the supplied field. Returns ok=false when the value cannot be parsed for
// the declared kind, when the field uses the InputField tri-state wrapper
// (defaults are not emitted for input types), or when the field's GoType is
// a pointer (the current pipeline only emits literals for primitive built-ins
// and enums where the Go type is the value type itself).
func formatGoDefaultLiteral(raw string, kind codegen.DefaultLiteralKind, field FieldInfo) (string, bool) {
	if field.UsesWrapper {
		return "", false
	}
	if strings.HasPrefix(field.GoType, "*") {
		return "", false
	}

	switch kind {
	case codegen.DefaultLiteralBool, codegen.DefaultLiteralInt, codegen.DefaultLiteralFloat:
		return codegen.PrimitiveDefault(raw, kind)
	case codegen.DefaultLiteralString:
		if isDurationTextField(field) {
			return durationDefaultLiteral(raw, field)
		}
		return strconv.Quote(raw), true
	case codegen.DefaultLiteralEnum:
		return fmt.Sprintf("%s(%q)", field.GoType, raw), true
	case codegen.DefaultLiteralEmptyArray:
		if strings.HasPrefix(field.GoType, "[]") {
			return field.GoType + "{}", true
		}
		return "", false
	case codegen.DefaultLiteralEmptyMap:
		if strings.HasPrefix(field.GoType, "map[") {
			return field.GoType + "{}", true
		}
		return "", false
	case codegen.DefaultLiteralJSON:
		// The scalar's Go value is the value's JSON, compact as its
		// decoder keeps it.
		compact, ok := codegen.JSONDefault(raw)
		if !ok {
			return "", false
		}
		return fmt.Sprintf("%s(%s)", field.GoType, strconv.Quote(compact)), true
	}
	return "", false
}

// durationDefaultLiteral renders the text default of a duration scalar,
// such as Default<Temporal.Duration, '30s'>. The scalar's Go value is a
// time.Duration, so a quoted text does not compile: the text is parsed as
// the scalar's ParseDuration parses a text its rules accept, and written
// as a typed count of nanoseconds, TemporalDuration(30000000000). A text
// Go's parser refuses gets no literal.
func durationDefaultLiteral(raw string, field FieldInfo) (string, bool) {
	parsed, err := time.ParseDuration(strings.TrimSpace(raw))
	if err != nil {
		return "", false
	}
	return fmt.Sprintf("%s(%d)", field.GoType, int64(parsed)), true
}

// formatGoPointerDefaultLiteral renders the default of a field whose Go
// type is a pointer, for go.optional_zero = "keep" (D161): a pointer to
// the value's literal, new(TemporalDuration(30000000000)) or
// new(Stage("draft")). applyDefaults sets it before the decode, so an
// absent key keeps the default and an explicit null decodes to nil. A
// scalar whose Go value has no literal of its text, such as a UUID or a
// time, gets none, as under the core's rule.
func formatGoPointerDefaultLiteral(raw string, kind codegen.DefaultLiteralKind, field FieldInfo) (string, bool) {
	valueType, isPointer := strings.CutPrefix(field.GoType, "*")
	if !isPointer || field.UsesWrapper {
		return "", false
	}
	if kind == codegen.DefaultLiteralString && field.IsScalar && field.ScalarInfo != nil &&
		!isDurationTextField(field) && !scalarHoldsText(field.ScalarInfo) {
		return "", false
	}
	valueField := field
	valueField.GoType = valueType
	literal, ok := formatGoDefaultLiteral(raw, kind, valueField)
	if !ok {
		return "", false
	}
	if !strings.HasPrefix(literal, valueType+"(") {
		literal = valueType + "(" + literal + ")"
	}
	return "new(" + literal + ")", true
}

// formatGoInputFieldDefaultLiteral renders the default of a member of an
// update's body, InputField[string]{Set: true, Value: string("b")}. applyDefaults
// sets it before the decode, so an absent key keeps the default and an
// explicit null decodes to null. A value Go has no literal of gets none
// (formatGoPointerDefaultLiteral).
func formatGoInputFieldDefaultLiteral(raw string, kind codegen.DefaultLiteralKind, field FieldInfo) (string, bool) {
	valueType := strings.TrimSuffix(strings.TrimPrefix(field.GoType, "InputField["), "]")
	valueField := field
	valueField.UsesWrapper = false
	valueField.GoType = "*" + strings.TrimPrefix(valueType, "*")
	literal, ok := formatGoPointerDefaultLiteral(raw, kind, valueField)
	if !ok {
		return "", false
	}
	if !strings.HasPrefix(valueType, "*") {
		literal = strings.TrimSuffix(strings.TrimPrefix(literal, "new("), ")")
	}
	return fmt.Sprintf("%s{Set: true, Value: %s}", field.GoType, literal), true
}

// scalarHoldsText reports whether a scalar's Go value is text, so a quoted
// default converts to it.
func scalarHoldsText(scalar *ScalarInfo) bool {
	traits := scalar.Traits
	return scalar.Primitive == ir.LanguageString && !traits.IsUUIDLike && !traits.IsDateTimeLike &&
		!traits.IsDurationLike && !traits.IsJSONLike && !traits.IsObjectLike && traits.StructuredJSON == ""
}

// defaultHidesZero reports whether an optional bool, float64 or string
// field's default differs from its Go zero value: omitempty would then
// drop an explicit false, 0 or "", and the decode would restore the
// default instead.
func defaultHidesZero(goType, literal string) bool {
	switch goType {
	case "bool":
		return literal == "true"
	case "float64":
		value, err := strconv.ParseFloat(literal, 64)
		return err == nil && value != 0
	case "string":
		return literal != `""`
	}
	return false
}
