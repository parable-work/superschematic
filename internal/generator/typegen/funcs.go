package typegen

import (
	"fmt"
	"strings"
	"text/template"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/goutil"
	ir "github.com/parable-work/superschematic/ir"
)

// isEnumType reports whether typeName refers to a local or imported enum.
func isEnumType(localEnums []EnumInfo, importedEnums []ImportedEnumInfo, typeName string) bool {
	name := strings.TrimSpace(typeName)
	if name == "" {
		return false
	}

	for _, enumInfo := range localEnums {
		if enumInfo.Name == name {
			return true
		}
	}

	for _, enumInfo := range importedEnums {
		if enumInfo.Name == name {
			return true
		}
	}

	return false
}

// hasEmittableValidations reports whether any rule produces inline Go checks.
func hasEmittableValidations(validations []codegen.ValidationRule) bool {
	for _, validation := range validations {
		if isZeroListMinimum(validation) {
			continue
		}
		switch validation.Validator {
		case "minLength", "maxLength", "listMin", "listMax", "pattern", "min", "max", "in":
			return true
		}
	}
	return false
}

// outsidePart is the Go condition that is true for a member of field's enum
// that its Validate's in leaves out. A value that is no member at all is the
// enum's own error.
func outsidePart(field FieldInfo, value string, rule codegen.ValidationRule) string {
	if strings.HasPrefix(field.GoType, "InputField[*") {
		value = "(*" + value + ")"
	}
	terms := []string{value + ".IsValid()"}
	members, _ := rule.Value.([]string)
	for _, member := range members {
		terms = append(terms, fmt.Sprintf("string(%s) != %q", value, member))
	}
	return strings.Join(terms, " && ")
}

func isZeroListMinimum(validation codegen.ValidationRule) bool {
	if validation.Validator != "listMin" {
		return false
	}
	minimum, ok := validation.Value.(int)
	return ok && minimum == 0
}

// validationStringExpr returns the Go expression that yields the string form
// of a field value for length/pattern validation. A UUID or duration scalar
// is not string-backed (Temporal.Duration is an int64 time.Duration), so a
// string conversion would yield a single rune; it formats through String.
func validationStringExpr(field FieldInfo, valueVar string) string {
	if field.IsScalar && field.ScalarInfo != nil &&
		(field.ScalarInfo.Traits.IsUUIDLike || field.ScalarInfo.Traits.IsDurationLike) {
		return valueVar + ".String()"
	}
	return "string(" + valueVar + ")"
}

// ruleCheck gives a validation rule its Go expressions. A scalar check
// collects errors without a path. A list item binds its path to fieldKey.
type ruleCheck struct {
	codegen.ValidationRule
	Expr, Text, Path, PathVar string
}

func newRuleCheck(rule codegen.ValidationRule, expr, text, path string, pathVar ...string) ruleCheck {
	check := ruleCheck{ValidationRule: rule, Expr: expr, Text: text, Path: path}
	if len(pathVar) > 0 {
		check.PathVar = pathVar[0]
	}
	return check
}

// isValidatableScalarField reports whether field's Go type is a scalar with
// its own Validate and ValidateRequired methods.
func isValidatableScalarField(field FieldInfo) bool {
	if !field.IsScalar || field.ScalarInfo == nil || field.UncheckedJSONScalar {
		return false
	}
	// JSON-like scalars map to generic Go values (for example
	// interface{}) and do not provide scalar Validate /
	// ValidateRequired methods. A JSON-object scalar (Generic.StringMap,
	// Geo.Location) is the scalar package's own type, which has both, so
	// superscalar checks what each of its values holds wherever it appears.
	if field.ScalarInfo.Traits.IsJSONLike && !isJSONObjectField(field) {
		return false
	}
	return true
}

// isJSONObjectField reports whether field holds values of a JSON-object
// scalar: its json_schema type mapping is "object" and it has no string
// rule (ir.ScalarDef.StructuredJSONType; Generic.StringMap, Geo.Location).
// Its type's UnmarshalJSON checks each value's JSON with superscalar
// (TypeInfo.JSONObjectFields), because encoding/json drops what the Go
// type cannot hold.
func isJSONObjectField(field FieldInfo) bool {
	return field.IsScalar && !field.IsUnion && field.ScalarInfo != nil &&
		field.ScalarInfo.Traits.StructuredJSON == ir.JSONSchemaObjectType
}

// isDurationTextField reports whether field holds a duration scalar whose
// JSON is text and whose Go value is a time.Duration (Temporal.Duration).
// The Go value cannot show the text the scalar's rules check, so
// UnmarshalJSON checks each text itself (decodeDurationField).
func isDurationTextField(field FieldInfo) bool {
	return field.IsScalar && !field.IsUnion && field.ScalarInfo != nil &&
		field.ScalarInfo.Traits.IsDurationLike && field.ScalarInfo.Primitive == ir.LanguageString
}

// isNormalizableScalarField reports whether field holds a string-backed scalar
// with a custom normalize step (HasCustomNormalize), excluding Temporal.Duration
// whose Go type is time.Duration and whose text decodeDurationField handles.
func isNormalizableScalarField(field FieldInfo) bool {
	return field.IsScalar && !field.IsUnion && field.ScalarInfo != nil &&
		field.ScalarInfo.HasCustomNormalize &&
		field.ScalarInfo.Primitive == ir.LanguageString &&
		!field.ScalarInfo.Traits.IsDurationLike &&
		!field.ScalarInfo.Traits.IsDateTimeLike &&
		!field.ScalarInfo.Traits.IsUUIDLike &&
		!field.ScalarInfo.Traits.IsLocationLike &&
		!field.ScalarInfo.Traits.IsJSONLike &&
		!field.ScalarInfo.Traits.IsAnyJSON &&
		field.ScalarInfo.Traits.StructuredJSON == ""
}

// jsonObjectFieldLiteral is the jsonObjectField literal a type's
// UnmarshalJSON hands decodeJSONObjects for field.
func jsonObjectFieldLiteral(field FieldInfo) string {
	literal := fmt.Sprintf("jsonObjectField{name: %q, scalar: %q, value: &t.%s", field.Name, field.ScalarInfo.Name, field.GoName)
	if requiredSingleValue(field) {
		literal += ", required: true"
	}
	switch {
	case field.IsArrayOfArrays:
		literal += ", depth: 2"
	case field.IsArray:
		literal += ", depth: 1"
	}
	if field.IsMap {
		literal += ", isMap: true"
	}
	if field.UsesWrapper {
		literal += ", wrapped: true"
	}
	return literal + "}"
}

// requiredAnyJSONField reports whether field is a required single value of a
// scalar that holds any JSON value (its json_schema type mapping is "any";
// Generic.JSON). Such a scalar has no Validate method of its own in the Go
// types (isValidatableScalarField), so Validate checks its presence: an
// absent value and the JSON null token are "required", every other JSON
// value passes. A list of it is checked by its decoder, a map not at all.
func requiredAnyJSONField(field FieldInfo) bool {
	if field.RichText != nil || !field.IsScalar || field.ScalarInfo == nil || !field.ScalarInfo.Traits.IsAnyJSON {
		return false
	}
	return requiredSingleValue(field)
}

// jsonDefaultField reports whether field is a single value of a scalar that
// holds any JSON value and declares a default (#1055). Its Go value is the
// value's JSON, a byte slice: it is unset when empty, where == compares no
// slice, and a decoded null, which the scalar keeps as the token, is left
// out as a null of every other defaulted field is.
func jsonDefaultField(field FieldInfo) bool {
	return field.HasDefault && field.IsScalar && field.ScalarInfo != nil && field.ScalarInfo.Traits.IsAnyJSON &&
		!field.IsArray && !field.IsMap && !field.UsesWrapper && !strings.HasPrefix(field.GoType, "*")
}

// requiredStructuredJSONField reports whether field is a required single
// value of a scalar that holds a JSON array (its json_schema type mapping is
// "array") and whose Go type Validate cannot call: a JSON-like array scalar
// held as a generic JSON value. No core scalar is one: Embedding.Vector is a
// []float32 with Validate methods, and a JSON-object scalar is validatable
// (isValidatableScalarField). Validate checks its presence: an absent value
// and JSON null decode to the zero value, which is "required"; an empty
// array is a value. A list of it is checked by its decoder, a map not at
// all.
func requiredStructuredJSONField(field FieldInfo) bool {
	if !field.IsScalar || field.ScalarInfo == nil || field.ScalarInfo.Traits.StructuredJSON == "" ||
		isValidatableScalarField(field) {
		return false
	}
	return requiredSingleValue(field)
}

// requiredSingleValue reports whether field is a required single value that
// Validate checks for presence: not a list or map, not defaulted or wrapped,
// and not one the store fills.
func requiredSingleValue(field FieldInfo) bool {
	if !field.Required || field.HasDefault || field.IsArray || field.IsMap || field.UsesWrapper {
		return false
	}
	return !autoFilledField(field)
}

// isRequiredStringField reports whether field is a required single builtin
// string that Validate checks for presence: not a scalar, union, RequiredNull,
// list, map, wrapper, defaulted, or auto-filled field, in a type that records
// its decode (not go.decode_state_fields = "off").
func isRequiredStringField(field FieldInfo) bool {
	return !field.IsScalar && !field.IsUnion && !field.RequiredNull && !field.NoDecodeState &&
		field.Type == codegen.PrimitiveString && field.GoType == "string" &&
		requiredSingleValue(field)
}

// autoFilledField reports whether Validate leaves a required field alone
// because the store fills it: internal metadata and the audit fields.
func autoFilledField(field FieldInfo) bool {
	if !field.Required || field.HasDefault {
		return false
	}
	if field.InternalMetadata {
		return true
	}
	switch field.Name {
	case "id", "createdAt", "createdBy", "updatedAt", "updatedBy":
		return true
	}
	return false
}

// scalarValidates reports whether Validate hands field's values to the
// scalar type's own Validate or ValidateRequired. The scalar core checks the
// scalar's pattern, lengths and range there too, so the rules copied from
// the scalar (FromScalar) move into validate<Symbol>Value, which reports a
// failing value once.
func scalarValidates(field FieldInfo) bool {
	if !isValidatableScalarField(field) {
		return false
	}
	if field.IsMap || field.IsArrayOfArrays {
		return true
	}
	return !autoFilledField(field)
}

// scalarRules returns the rules copied from the scalar type.
func scalarRules(rules []codegen.ValidationRule) []codegen.ValidationRule {
	var kept []codegen.ValidationRule
	for _, rule := range rules {
		if rule.FromScalar {
			kept = append(kept, rule)
		}
	}
	return kept
}

// scalarValidateCall returns the Go call that validates one value of
// field's scalar or enum type. value is the Go expression for it, pointer
// says the expression is a pointer to the value, and required picks the
// required check. A scalar with rules of its own goes through
// validate<Symbol>Value (see ScalarValueChecks); anything else calls the
// type's Validate or ValidateRequired.
func scalarValidateCall(field FieldInfo, value string, pointer, required bool) string {
	if len(field.ScalarRules) > 0 && field.ScalarInfo != nil {
		if pointer {
			value = "*" + value
		}
		return fmt.Sprintf("validate%sValue(%s, %t)", scalarSymbol(field), value, required)
	}
	if required {
		return value + ".ValidateRequired()"
	}
	return value + ".Validate()"
}

// scalarSymbol is the Go type name of field's scalar in this module.
func scalarSymbol(field FieldInfo) string {
	if symbol := strings.TrimSpace(field.ScalarInfo.Tokens.Symbol); symbol != "" {
		return symbol
	}
	return field.Type
}

// withoutScalarRules drops the rules copied from the scalar type.
func withoutScalarRules(rules []codegen.ValidationRule) []codegen.ValidationRule {
	kept := make([]codegen.ValidationRule, 0, len(rules))
	for _, rule := range rules {
		if !rule.FromScalar {
			kept = append(kept, rule)
		}
	}
	return kept
}

// isGeneratedType reports whether typeName is an object or input type this
// module declares or aliases, which has Validate and MaskSecrets methods.
func isGeneratedType(types []TypeInfo, importedTypes []ImportedTypeInfo, typeName string) bool {
	for _, typeInfo := range types {
		if typeInfo.Name == typeName {
			return true
		}
	}
	for _, typeInfo := range importedTypes {
		if typeInfo.Name == typeName {
			return true
		}
	}
	return false
}

// nestedList is what the nested-list template blocks render a T[][] field
// from.
type nestedList struct {
	Field FieldInfo

	// ListGoType is the field's Go type without an InputField wrapper,
	// [][]T, and InnerGoType the type of one inner list, []T.
	ListGoType  string
	InnerGoType string

	// ElemValidate names the method each innermost scalar or enum element
	// validates with, ValidateRequired or Validate as for T[]. It is empty
	// for other element types.
	ElemValidate string

	// ElemNested is true when each innermost element is a generated type
	// that validates and masks its own fields.
	ElemNested bool

	// ElemUnion is the <Union>Wrapper that validates each innermost element
	// when the element type is a union. It is empty for other element types.
	ElemUnion string

	// ListBounds are the listMin and listMax rules, checked against the
	// outer list. ElemRules are the length, pattern and range rules, checked
	// against every innermost element.
	ListBounds []codegen.ValidationRule
	ElemRules  []codegen.ValidationRule
}

// ChecksElements reports whether Validate visits each innermost element.
func (n nestedList) ChecksElements() bool {
	return n.ElemValidate != "" || n.ElemNested || n.ElemUnion != "" || len(n.ElemRules) > 0
}

// newNestedList describes the T[][] field to the template, resolving its
// element kind against the module's types and enums.
func newNestedList(module *ModuleOutput, field FieldInfo) nestedList {
	listType := field.GoType
	if field.UsesWrapper {
		listType = inputFieldValueType(listType)
	}
	list := nestedList{
		Field:       field,
		ListGoType:  listType,
		InnerGoType: strings.TrimPrefix(listType, "[]"),
	}
	switch {
	case isValidatableScalarField(field) || isEnumType(module.Enums, module.ImportedEnums, field.Type):
		list.ElemValidate = "Validate"
		if field.Required && !field.HasDefault {
			list.ElemValidate = "ValidateRequired"
		}
	case field.IsUnion:
		list.ElemUnion = unionWrapperType(field.Type, module.ImportedUnions)
	case !field.IsScalar && isGeneratedType(module.Types, module.ImportedTypes, field.Type):
		list.ElemNested = true
	}
	for _, rule := range field.Validations {
		switch rule.Validator {
		case "listMin":
			if !isZeroListMinimum(rule) {
				list.ListBounds = append(list.ListBounds, rule)
			}
		case "listMax":
			list.ListBounds = append(list.ListBounds, rule)
		case "minLength", "maxLength", "pattern", "min", "max":
			list.ElemRules = append(list.ElemRules, rule)
		}
	}
	return list
}

// unionWrapperType returns the <Union>Wrapper that decodes and validates a
// value of the named union, qualified when the union is imported.
func unionWrapperType(typeName string, importedUnions []ImportedUnionInfo) string {
	for _, iu := range importedUnions {
		if iu.Name == typeName {
			return iu.ImportAlias + "." + typeName + "Wrapper"
		}
	}
	return typeName + "Wrapper"
}

// inputFieldValueType returns T for the Go type InputField[T], the type an
// optional input field's wrapper holds.
func inputFieldValueType(goType string) string {
	return strings.TrimSuffix(strings.TrimPrefix(goType, "InputField["), "]")
}

// digitRulesCheck is the Go that checks field's digit rules (D84) in
// Validate, after the field's other checks, or "" for a field without any:
// checkDecimalDigits on each decimal, checkVectorDimensions on each vector,
// a single value or each element of a list, set or not as the field's Go
// type says. A missing value is the required rule's, and a null element
// the list's, so neither is counted.
func digitRulesCheck(field FieldInfo) string {
	d := field.Digits
	if d == nil {
		return ""
	}
	var check []string
	if d.Decimal {
		check = append(check, fmt.Sprintf("checkDecimalDigits(errors, key, string(value), %d, %d)", d.IntegerDigits, d.Scale))
	}
	if d.Dimensions > 0 {
		check = append(check, fmt.Sprintf("if value != nil {\n\t\t\tcheckVectorDimensions(errors, key, len(value), %d)\n\t\t}", d.Dimensions))
	}
	goType := field.GoType
	access := "t." + field.GoName
	var b strings.Builder
	fmt.Fprintf(&b, "\t// The digit rules of %s (D84).\n\t{\n", field.Name)
	if field.UsesWrapper {
		goType = inputFieldValueType(goType)
		fmt.Fprintf(&b, "\tif %s.IsSet() && !%s.IsNull() {\n", access, access)
		access += ".Value"
	}
	element := strings.TrimPrefix(goType, "[]")
	list := element != goType
	pointer := strings.HasPrefix(element, "*")
	valueType := strings.TrimPrefix(element, "*")
	fmt.Fprintf(&b, "\t\tcheck := func(key string, value %s) {\n\t\t\t%s\n\t\t}\n", valueType, strings.Join(check, "\n\t\t\t"))
	deref := "item"
	if pointer {
		deref = "*item"
	}
	switch {
	case list:
		fmt.Fprintf(&b, "\t\tfor i, item := range %s {\n", access)
		if pointer {
			b.WriteString("\t\t\tif item == nil {\n\t\t\t\tcontinue\n\t\t\t}\n")
		}
		fmt.Fprintf(&b, "\t\t\tcheck(fmt.Sprintf(\"%s[%%d]\", i), %s)\n\t\t}\n", field.Name, deref)
	case pointer:
		fmt.Fprintf(&b, "\t\tif %s != nil {\n\t\t\tcheck(%q, *%s)\n\t\t}\n", access, field.Name, access)
	default:
		fmt.Fprintf(&b, "\t\tcheck(%q, %s)\n", field.Name, access)
	}
	if field.UsesWrapper {
		b.WriteString("\t}\n")
	}
	b.WriteString("\t}")
	return b.String()
}

// templateFuncs returns the typegen-specific template functions.
func templateFuncs() template.FuncMap {
	return template.FuncMap{
		"richTextVar": func(typeName string, field FieldInfo) string {
			return codegen.GoRichTextVar(typeName, field.Name)
		},
		"hasEmittableValidations":     hasEmittableValidations,
		"outsidePart":                 outsidePart,
		"isZeroListMinimum":           isZeroListMinimum,
		"validationStringExpr":        validationStringExpr,
		"ruleCheck":                   newRuleCheck,
		"isEnumType":                  isEnumType,
		"isValidatableScalarField":    isValidatableScalarField,
		"requiredAnyJSONField":        requiredAnyJSONField,
		"jsonDefaultField":            jsonDefaultField,
		"requiredStructuredJSONField": requiredStructuredJSONField,
		"uncheckedJSONObjectField":    uncheckedJSONObjectField,
		"isRequiredStringField":       isRequiredStringField,
		"jsonObjectFieldLiteral":      jsonObjectFieldLiteral,
		"scalarSymbol":                scalarSymbol,
		"isGeneratedType":             isGeneratedType,
		"nestedList":                  newNestedList,
		"autoFilledField":             autoFilledField,
		"scalarValidateCall":          scalarValidateCall,
		"inputFieldValueType":         inputFieldValueType,
		"digitRulesCheck":             digitRulesCheck,
		"hasRequiredNullFields": func(fields []FieldInfo) bool {
			for _, field := range fields {
				if field.RequiredNull {
					return true
				}
			}
			return false
		},
		"hasUnionFields": func(fields []FieldInfo) bool {
			for _, f := range fields {
				if f.IsUnion {
					return true
				}
			}
			return false
		},
		"unionWrapperType": unionWrapperType,
		"behaviorGoType":   behaviorGoType,
		"behaviorGoTag":    behaviorGoTag,
		"goComment":        goComment,
		"formatComment": func(name, doc string) string {
			return codegen.FormatComment("// ", name, goutil.CommentSource(doc))
		},
		// Text inside a Go double-quoted string literal (#1223).
		"escapeString": goutil.EscapeString,
		"commentText":  goutil.CommentText,
		// patternVar names the variable that compiles a pattern rule's
		// value once (ModuleOutput.ValidationPatterns).
		"patternVar": func(value any) string { return goutil.PatternVar(fmt.Sprint(value)) },
	}
}
