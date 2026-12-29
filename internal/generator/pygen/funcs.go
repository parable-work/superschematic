package pygen

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"text/template"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/patterndialect"
	schemaruntime "github.com/parable-work/superschematic/runtime/schema"
)

// customTemplateFuncs returns the pygen-specific template helpers. The enum
// lookup spans local and imported enums so default-literal classification
// and masking treat dependency-owned enums correctly.
func customTemplateFuncs(output *ModuleOutput) template.FuncMap {
	enumLookup := buildEnumLookup(output)
	holdsModels := buildModelFieldLookup(output)
	return template.FuncMap{
		"snakeCase":             codegen.ToSnakeCase,
		"typeChecks":            typeChecks,
		"checksSource":          func() string { return schemaruntime.ChecksPython },
		"pythonBehaviorField":   pythonBehaviorField,
		"pythonBehaviorType":    pythonBehaviorType,
		"pythonBehaviorDefault": pythonBehaviorDefault,
		"pythonEnumMember":      pythonEnumMember,
		"leavesFirst":           leavesFirst,
		"pythonFieldName":       toPythonFieldName,
		"pythonString":          pythonString,
		"pythonRawString":       pythonRawString,
		"pythonRegex":           pythonRegex,
		"pythonPattern":         pythonPattern,
		"pythonComment":         pythonComment,
		"pythonDocstring":       pythonDocstring,
		"pythonEscape":          pythonEscape,
		"pythonScalarType":      pythonScalarType,
		"pythonScalarSymbol":    pythonScalarSymbol,
		"pythonScalarModule":    pythonScalarModule,
		"pythonParsesJSON":      pythonParsesJSON,
		"isPythonDecimal":       isPythonDecimal,
		"ruleText":              ruleText,
		"pythonScalarLibType":   pythonScalarLibType,
		"pythonExample":         pythonExample,
		"scalarDoc": func(s codegen.ScalarInfo) string {
			return codegen.DocText(s.Description, s.Comment)
		},
		"isEnumType": func(typeName string) bool {
			return enumLookup(typeName)
		},
		"hasNonRequiredValidations": hasNonRequiredValidations,
		"enumPart":                  enumPart,
		"isAnyJSONRoot":             isAnyJSONRoot,
		"richTextConst":             richTextConst,
		"richTextSpec":              richTextSpec,
		// checksFinite reports a field validate_all checks for NaN and
		// infinity (python.finite_bounded_numbers).
		"checksFinite": func(field codegen.FieldInfo) bool {
			return output.checksFiniteBounds && hasNumericBound(field)
		},
		// callsLibraryParse reports a scalar whose wrapper calls the scalar
		// library's parse: one that declares a parse, or a JSON scalar
		// unless python.json_scalar_parse is "declared".
		"callsLibraryParse": func(scalar codegen.ScalarInfo) bool {
			return scalar.HasCustomParse || (pythonParsesJSON(scalar) && !output.parsesDeclaredOnly)
		},
		"anyChecksFinite": func(types []codegen.TypeInfo) bool {
			if !output.checksFiniteBounds {
				return false
			}
			for _, typeInfo := range types {
				for _, field := range typeInfo.Fields {
					if hasNumericBound(field) {
						return true
					}
				}
			}
			return false
		},
		// jsonNullIsValue reports a required any-JSON field whose None is
		// JSON null (python.required_json_null = "value").
		"jsonNullIsValue": func(field codegen.FieldInfo) bool {
			return output.readsJSONNullAsValue && isAnyJSONRoot(field)
		},
		"hasRequiredNullFields": func(fields []codegen.FieldInfo) bool {
			for _, field := range fields {
				if field.RequiredNull {
					return true
				}
			}
			return false
		},
		"keptNullFields": output.keptNullFields,
		"anyKeptNullFields": func(types []codegen.TypeInfo) bool {
			for _, typeInfo := range types {
				if len(output.keptNullFields(typeInfo)) > 0 {
					return true
				}
			}
			return false
		},
		"isStructuredJSONRoot":    isStructuredJSONRoot,
		"structuredJSONListValue": structuredJSONListValue,
		"isList":                  isList,
		"nullEntryCheck":          nullEntryCheck,
		"wireNameRenames":         wireNameRenames,
		"holdsModels":             holdsModels,
		"anyFieldHoldsModels": func(types []codegen.TypeInfo) bool {
			for _, typeInfo := range types {
				for _, field := range typeInfo.Fields {
					if holdsModels(field) {
						return true
					}
				}
			}
			return false
		},
		"pythonFieldDefault": func(field codegen.FieldInfo) string {
			// The store writes _version; a value without it reads as 0,
			// as Go decodes it.
			if isVersionField(field) {
				return "0"
			}
			expr, ok := pythonFieldDefaultExpr(field, enumLookup)
			if !ok {
				return ""
			}
			return expr
		},
		"pythonMaskFieldExpr": func(field codegen.FieldInfo) string {
			return pythonMaskFieldExpr(field, enumLookup)
		},
	}
}

// pythonParsesJSON reports whether a scalar's value is a JSON value its
// generated wrapper parses: a JSON object or array scalar (Generic.StringMap,
// Embedding.Vector), or a custom-parse scalar with a JSON shape. The wrapper
// reads a string as the value's JSON text, hands superscalar the value's
// canonical JSON text when it is installed, and decodes what it returns, so
// the model holds a native value rather than JSON text.
func pythonParsesJSON(scalar codegen.ScalarInfo) bool {
	return scalar.Traits.StructuredJSON != "" || (scalar.HasCustomParse && scalar.Traits.IsJSONLike)
}

// superscalarPythonModule is the module superscalar's catalog names its own
// Python types in, whatever the generated packages import the scalar library
// as (Naming.ScalarPythonModule).
const superscalarPythonModule = "superscalar"

// pythonScalarLibType is the name of the type a scalar's Python mapping
// names in the scalar library (Geo.Location's superscalar.GeoLocation), or
// "" for any other mapping. The generated module imports it from the
// configured scalar Python module, so a renamed module still provides it.
func pythonScalarLibType(scalar codegen.ScalarInfo) string {
	name, ok := strings.CutPrefix(strings.TrimSpace(scalar.TargetType), superscalarPythonModule+".")
	if !ok || name == "" || strings.ContainsAny(name, ".[ ") {
		return ""
	}
	return name
}

// pythonExample is a scalar's example as a Python literal: the decoded
// value for a scalar whose wrapper parses JSON (Geo.Location's {"lat": ...,
// "lon": ...} dict), since that is the value the model holds, and the
// example text as a string otherwise.
func pythonExample(scalar codegen.ScalarInfo) string {
	if pythonParsesJSON(scalar) {
		if literal, err := pythonJSONLiteral(scalar.Example); err == nil {
			return literal
		}
	}
	return `"` + pythonString(scalar.Example) + `"`
}

// typeChecks returns the type's @check declarations as Python literals,
// each field by the key validate_all reports it under.
func typeChecks(t codegen.TypeInfo) ([]string, error) {
	names := codegen.CheckNames(t.CheckReads, func(field codegen.FieldInfo) string { return codegen.ToSnakeCase(field.Name) })
	var checks []string
	for _, check := range t.Checks {
		declaration, err := codegen.CheckJSON(check, names, true)
		if err != nil {
			return nil, err
		}
		literal, err := pythonJSONLiteral(declaration)
		if err != nil {
			return nil, err
		}
		checks = append(checks, literal)
	}
	return checks, nil
}

// pythonJSONLiteral writes JSON text as the Python literal of its value,
// keeping object member order.
func pythonJSONLiteral(text string) (string, error) {
	decoder := json.NewDecoder(strings.NewReader(text))
	decoder.UseNumber()
	var literal strings.Builder
	if err := writePythonJSONValue(decoder, &literal); err != nil {
		return "", err
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		return "", fmt.Errorf("trailing data after the JSON value")
	}
	return literal.String(), nil
}

func writePythonJSONValue(decoder *json.Decoder, literal *strings.Builder) error {
	token, err := decoder.Token()
	if err != nil {
		return err
	}
	switch value := token.(type) {
	case json.Delim:
		closing := "]"
		if value == '{' {
			closing = "}"
		}
		literal.WriteString(value.String())
		for first := true; decoder.More(); first = false {
			if !first {
				literal.WriteString(", ")
			}
			if value == '{' {
				key, err := decoder.Token()
				if err != nil {
					return err
				}
				literal.WriteString(strconv.Quote(key.(string)) + ": ")
			}
			if err := writePythonJSONValue(decoder, literal); err != nil {
				return err
			}
		}
		if _, err := decoder.Token(); err != nil {
			return err
		}
		literal.WriteString(closing)
	case string:
		literal.WriteString(strconv.Quote(value))
	case json.Number:
		literal.WriteString(value.String())
	case bool:
		literal.WriteString(map[bool]string{true: "True", false: "False"}[value])
	case nil:
		literal.WriteString("None")
	}
	return nil
}

// buildEnumLookup reports whether a type name refers to a local or imported enum.
func buildEnumLookup(output *ModuleOutput) codegen.EnumLookup {
	known := make(map[string]struct{}, len(output.Enums)+len(output.ImportedEnumNames))
	for _, e := range output.Enums {
		known[e.Name] = struct{}{}
	}
	for _, name := range output.ImportedEnumNames {
		known[name] = struct{}{}
	}
	return func(typeName string) bool {
		_, ok := known[typeName]
		return ok
	}
}

// buildModelFieldLookup reports whether a field's values are generated
// models: its base type is a local type, an imported type that is not an
// enum, or a union (whose members are models), at any list or map depth.
// validate_all adds the errors of each model such a field holds under the
// field's path, as the Go and TypeScript validators nest theirs.
func buildModelFieldLookup(output *ModuleOutput) func(codegen.FieldInfo) bool {
	models := make(map[string]struct{}, len(output.Types)+len(output.ImportedTypes))
	for _, typeInfo := range output.Types {
		models[typeInfo.Name] = struct{}{}
	}
	importedEnums := make(map[string]struct{}, len(output.ImportedEnumNames))
	for _, name := range output.ImportedEnumNames {
		importedEnums[name] = struct{}{}
	}
	for _, imported := range output.ImportedTypes {
		if _, isEnum := importedEnums[imported.Name]; !isEnum {
			models[imported.Name] = struct{}{}
		}
	}
	return func(field codegen.FieldInfo) bool {
		if field.IsScalar {
			return false
		}
		_, ok := models[field.Type]
		return ok || field.IsUnion
	}
}

// ruleText is the Python that renders value, a value of field, as the text
// a length or pattern rule checks: str(value), but a Generic.Decimal's in
// plain notation, which str writes as 1E-7 (D84).
func ruleText(field codegen.FieldInfo, value string) string {
	if field.ScalarInfo != nil && isPythonDecimal(*field.ScalarInfo) {
		return "_decimal_text(" + value + ")"
	}
	return "str(" + value + ")"
}

// pythonDecimalType is Generic.Decimal's Python type, the catalog's
// mapping (D84).
const pythonDecimalType = "decimal.Decimal"

// isPythonDecimal reports whether scalar maps to decimal.Decimal.
func isPythonDecimal(scalar codegen.ScalarInfo) bool {
	return scalar.TargetType == pythonDecimalType
}

// enumPart renders the members Validate's in allows, as a Python set.
func enumPart(rule codegen.ValidationRule) string {
	members, _ := rule.Value.([]string)
	out := make([]string, len(members))
	for i, member := range members {
		out[i] = `"` + pythonString(member) + `"`
	}
	return "{" + strings.Join(out, ", ") + "}"
}

// hasNonRequiredValidations reports whether the field carries validation
// rules beyond the implicit "required" rule, its digit rules (D84) among
// them.
func hasNonRequiredValidations(field codegen.FieldInfo) bool {
	if field.Digits != nil {
		return true
	}
	for _, rule := range field.Validations {
		if rule.Validator != "required" {
			return true
		}
	}
	return false
}

// wireNameRename maps the snake_case name validate_all keys a field's errors
// by to the field's wire name.
type wireNameRename struct {
	Key  string
	Name string
}

// wireNameRenames lists the fields whose snake_case error key differs from
// their wire name, in field order. validate_all(by_alias=True) renames
// these keys, so its errors are keyed as the Go and TypeScript validators
// key them.
func wireNameRenames(fields []codegen.FieldInfo) []wireNameRename {
	var renames []wireNameRename
	for _, field := range fields {
		if key := codegen.ToSnakeCase(field.Name); key != field.Name {
			renames = append(renames, wireNameRename{Key: key, Name: field.Name})
		}
	}
	return renames
}

// isList reports whether the field is a list (T[] or T[][]) and not a map.
func isList(field codegen.FieldInfo) bool {
	return field.IsArray && !field.IsMap
}

// nullEntryCheck renders the Python condition that is true when a list
// field holds a None element, or for T[][] a None or non-list inner list
// or a None innermost element. validate_all reports each at its own index,
// so the whole-value TypeAdapter check is skipped to avoid repeating it.
func nullEntryCheck(field codegen.FieldInfo) string {
	ref := "self." + field.TargetName
	if field.IsArrayOfArrays {
		return fmt.Sprintf("isinstance(%s, list) and any(row is None or not isinstance(row, list) or None in row for row in %s)", ref, ref)
	}
	return fmt.Sprintf("isinstance(%s, list) and None in %s", ref, ref)
}

// genericJSONScalar is the canonical name of the scalar library's any-JSON
// scalar.
const genericJSONScalar = "Generic.JSON"

// hasNumericBound reports whether a field carries a min or max rule.
func hasNumericBound(field codegen.FieldInfo) bool {
	for _, rule := range field.Validations {
		if rule.Validator == "min" || rule.Validator == "max" {
			return true
		}
	}
	return false
}

// isAnyJSONRoot reports whether the field is a direct value of a scalar that
// holds any JSON value (its json_schema type mapping is "any"; Generic.JSON).
// None is a missing value there, as for every field, but a present value is
// still checked against the scalar's type, since any JSON value but null is
// one. A list or map of it is checked as a whole.
func isAnyJSONRoot(field codegen.FieldInfo) bool {
	// A document's None is no document (#1348), and its check is its own.
	return field.IsScalar && field.ScalarInfo != nil && field.ScalarInfo.Traits.IsAnyJSON &&
		field.RichText == nil && !field.IsArray && !field.IsMap
}

// keptNullFields returns the optional fields of a type whose null is a value,
// apart from absent, in field order: its direct Generic.JSON fields, and the
// parameters of a behavior operation that take null, such as the parent of
// Tree's moveTo, whose null is the top (#1360). The model
// records a field set to None in model_fields_set, and its serializer
// writes it as JSON null even in a dump that leaves out None (the SDK's
// exclude_none), while an unset one stays out.
func (o *ModuleOutput) keptNullFields(typeInfo codegen.TypeInfo) []codegen.FieldInfo {
	var fields []codegen.FieldInfo
	for _, field := range typeInfo.Fields {
		if !field.Required && !field.IsRelation && (isAnyJSONRoot(field) || o.behaviorNulls[typeInfo.Name][field.Name]) {
			fields = append(fields, field)
		}
	}
	return fields
}

// isStructuredJSONRoot reports whether the field is a direct value of a
// scalar that holds a JSON object or array (its json_schema type mapping is
// "object" or "array"; Generic.StringMap, Embedding.Vector). An empty string
// there is no JSON text: a missing value, as for a string scalar.
func isStructuredJSONRoot(field codegen.FieldInfo) bool {
	return field.IsScalar && field.ScalarInfo != nil && field.ScalarInfo.Traits.StructuredJSON != "" &&
		!field.IsArray && !field.IsMap
}

// structuredJSONListValue renders the value validate_all checks a list field
// against its type with. A T[] of a JSON object or array scalar drops its
// empty strings, which are no JSON text and so no value, as the schema
// runtimes skip them; any other list is checked as it is.
func structuredJSONListValue(field codegen.FieldInfo) string {
	ref := "self." + field.TargetName
	if field.IsScalar && field.ScalarInfo != nil && field.ScalarInfo.Traits.StructuredJSON != "" &&
		field.IsArray && !field.IsArrayOfArrays && !field.IsMap {
		return fmt.Sprintf(`[item for item in %s if item != ""]`, ref)
	}
	return ref
}

// pythonString escapes a string for use inside a double-quoted Python string
// literal (pythonEscape) and normalizes arrow glyphs to ASCII.
func pythonString(s string) string {
	return asciiArrows(pythonEscape(s))
}

// pythonEscape escapes s for a double-quoted Python string literal: a
// backslash, a double quote, a newline, a carriage return and a tab are
// escaped as \\, \", \n, \r and \t, any other control character and DEL
// as \xXX.
func pythonEscape(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		switch r {
		case '\\':
			b.WriteString(`\\`)
		case '"':
			b.WriteString(`\"`)
		case '\n':
			b.WriteString(`\n`)
		case '\r':
			b.WriteString(`\r`)
		case '\t':
			b.WriteString(`\t`)
		default:
			if r < 0x20 || r == 0x7f {
				fmt.Fprintf(&b, `\x%02x`, r)
			} else {
				b.WriteRune(r)
			}
		}
	}
	return b.String()
}

// pythonPattern is a schema pattern, RE2's syntax, rewritten so re.compile
// with no flags matches what RE2 matches (patterndialect).
func pythonPattern(pattern any) string {
	return patterndialect.Python(fmt.Sprint(pattern))
}

// pythonRawString escapes only double quotes for use inside a raw r"..."
// Python string literal (regex patterns keep their backslashes).
func pythonRawString(s string) string {
	s = strings.ReplaceAll(s, "\"", "\\\"")
	return asciiArrows(s)
}

// pythonComment formats multi-line doc text for emission as Python comments,
// prefixing continuation lines with "# " and normalizing typography to ASCII
// (pythonDocText). A control character other than a tab, which would end
// the comment or is no source text, is written as its \xNN escape.
func pythonComment(s string) string {
	var b strings.Builder
	for _, r := range pythonDocText(s) {
		if r != '\n' && r != '\t' && (r < 0x20 || r == 0x7f) {
			fmt.Fprintf(&b, `\x%02x`, r)
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// pythonDocstring formats doc text for the inside of a """ docstring: the
// text pythonDocText gives, with a backslash, a quote that would end the
// literal and a control character other than a newline or a tab escaped
// (pyTripleQuotedBody), so the docstring's value is that text and the
// module compiles under python3 -W error whatever the schema wrote.
func pythonDocstring(s string) string {
	return pyTripleQuotedBody(pythonDocText(s))
}

// pythonDocText is doc text as the generated Python writes it: a carriage
// return, alone or before a newline, is a newline, as Python reads one in
// source; typography is normalized to ASCII; and each continuation line
// that is not blank starts with "# ".
func pythonDocText(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "\n")
	s = strings.ReplaceAll(s, "\r", "\n")
	s = asciiArrows(s)
	s = strings.ReplaceAll(s, "\u2026", "...")
	s = strings.ReplaceAll(s, "\u2013", "-")
	s = strings.ReplaceAll(s, "\u2014", "--")
	s = strings.ReplaceAll(s, "\u201c", "\"")
	s = strings.ReplaceAll(s, "\u201d", "\"")
	s = strings.ReplaceAll(s, "\u2018", "'")
	s = strings.ReplaceAll(s, "\u2019", "'")
	lines := strings.Split(s, "\n")
	for i, line := range lines {
		if i > 0 && strings.TrimSpace(line) != "" {
			lines[i] = "# " + strings.TrimSpace(line)
		}
	}
	return strings.Join(lines, "\n")
}

func asciiArrows(s string) string {
	s = strings.ReplaceAll(s, "\u2192", "->")
	s = strings.ReplaceAll(s, "\u2190", "<-")
	s = strings.ReplaceAll(s, "\u2194", "<->")
	return s
}

// pythonMaskFieldExpr returns the masked-value expression for a field in
// the generated mask_secrets() model_copy update, or "" when the field is
// unchanged by masking (non-secret scalars, enums, and their arrays).
// model_copy skips re-validation, so masked values never trip the strict
// constructor (e.g. enum fields stored as raw values under use_enum_values).
func pythonMaskFieldExpr(field codegen.FieldInfo, enumLookup codegen.EnumLookup) string {
	fieldRef := "self." + field.TargetName
	isScalarLike := field.IsScalar || isPythonScalarTargetType(field.TargetType)
	// Relation fields render as Optional regardless of Required: the full
	// object may not be loaded. Masking must null-check them.
	renderedRequired := field.Required && !field.IsRelation

	if field.Secret {
		if !renderedRequired {
			return "None"
		}
		if field.IsArray {
			return "[]"
		}
		if isScalarLike {
			return pythonScalarZeroValue(field.TargetType)
		}
		if enumLookup(field.Type) {
			return fmt.Sprintf("next(iter(%s)).value", field.TargetType)
		}
		return fieldRef + ".__class__.model_construct()"
	}

	if field.IsArrayOfArrays {
		if field.IsScalar || isPythonScalarTargetType(pythonNestedListElemType(field.TargetType)) || enumLookup(field.Type) {
			return ""
		}

		maskedRows := fmt.Sprintf("[[item.mask_secrets() for item in row] for row in %s]", fieldRef)
		if renderedRequired {
			return maskedRows
		}
		return fmt.Sprintf("%s if %s is not None else None", maskedRows, fieldRef)
	}

	if field.IsArray {
		if field.IsScalar || isPythonScalarArrayTargetType(field.TargetType) || enumLookup(field.Type) {
			return ""
		}

		maskedItems := fmt.Sprintf("[item.mask_secrets() for item in %s]", fieldRef)
		if renderedRequired {
			return maskedItems
		}
		return fmt.Sprintf("%s if %s is not None else None", maskedItems, fieldRef)
	}

	if isScalarLike || enumLookup(field.Type) {
		return ""
	}

	maskedNested := fieldRef + ".mask_secrets()"
	if renderedRequired {
		return maskedNested
	}
	return fmt.Sprintf("%s if %s is not None else None", maskedNested, fieldRef)
}

func isPythonScalarTargetType(targetType string) bool {
	switch targetType {
	case "bool", "int", "float", "str", "dict", "Any", "None":
		return true
	}
	return strings.HasPrefix(targetType, "Dict[")
}

func isPythonScalarArrayTargetType(targetType string) bool {
	if !strings.HasPrefix(targetType, "List[") || !strings.HasSuffix(targetType, "]") {
		return false
	}
	elemType := strings.TrimSuffix(strings.TrimPrefix(targetType, "List["), "]")
	return isPythonScalarTargetType(elemType)
}

// pythonNestedListElemType returns T for a List[List[T]] target type, and ""
// for any other shape.
func pythonNestedListElemType(targetType string) string {
	elemType := targetType
	for range 2 {
		if !strings.HasPrefix(elemType, "List[") || !strings.HasSuffix(elemType, "]") {
			return ""
		}
		elemType = strings.TrimSuffix(strings.TrimPrefix(elemType, "List["), "]")
	}
	return elemType
}

func pythonScalarZeroValue(targetType string) string {
	if isPythonScalarArrayTargetType(targetType) {
		return "[]"
	}
	switch targetType {
	case "bool":
		return "False"
	case "int":
		return "0"
	case "float":
		return "0.0"
	case "str":
		return "\"\""
	case "dict", "Any":
		return "{}"
	}
	if strings.HasPrefix(targetType, "Dict[") {
		return "{}"
	}
	return targetType + "()"
}

// pythonScalarType maps a scalar's TargetType to the base type used inside
// the generated Annotated alias.
func pythonScalarType(targetType string) string {
	targetType = strings.TrimSpace(targetType)
	if targetType == "" {
		return "Any"
	}

	switch targetType {
	case "str", "int", "float", "bool", "Any":
		return targetType
	case "dict":
		return "dict"
	case "datetime", "datetime.datetime":
		return "datetime"
	case "uuid.UUID":
		// Keep UUID-compatible values as strings in generated scalar aliases.
		return "str"
	case pythonDecimalType:
		// Generic.Decimal (D84): scalars.py imports the decimal module.
		return pythonDecimalType
	}

	if strings.HasPrefix(targetType, "Dict[") || strings.HasPrefix(targetType, "List[") || strings.HasPrefix(targetType, "Optional[") {
		return targetType
	}
	// Built-in generics (list[float], Embedding.Vector's Python type) name a
	// JSON array or object as the capitalized typing forms do.
	if strings.HasPrefix(targetType, "list[") || strings.HasPrefix(targetType, "dict[") {
		return targetType
	}

	// Custom model type mappings are not importable here without introducing
	// circular dependencies with generated types.py.
	return "Any"
}
