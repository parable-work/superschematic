package tsgen

import (
	"fmt"
	"slices"
	"sort"
	"strings"
	"text/template"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/patterndialect"
	"github.com/parable-work/superschematic/internal/generator/tsutil"
	ir "github.com/parable-work/superschematic/ir"
	schemaruntime "github.com/parable-work/superschematic/runtime/schema"
)

// customTemplateFuncs returns template functions specific to the TypeScript
// type generator, merged on top of codegen.BaseTemplateFuncs by generateFile.
func customTemplateFuncs() template.FuncMap {
	return template.FuncMap{
		"uniqueScalarLibTypeNames": uniqueScalarLibTypeNames,
		"scalarLibTypeName":        scalarLibTypeName,
		"elemType":                 elemType,
		"lowerFirst":               codegen.LowerFirst,
		"tsTemplateLiteral":        tsTemplateLiteral,
		"escapeString":             tsutil.EscapeString,
		"tsUnion":                  tsUnion,
		"ormPGPeerRange":           func() string { return ORMPGPeerRange },
		"ormPGTypesVersion":        func() string { return ORMPGTypesVersion },
		"typescriptVersion":        func() string { return tsutil.TypeScriptVersion },
		"yamlVersion":              func() string { return YAMLVersion },
		"tsDoc":                    tsDoc,
		"enumHasText":              enumHasText,
		"secretMaskValue":          secretMaskValue,
		"hasStringValidator": func(s ScalarInfo) bool {
			return s.TSType() == "string" && s.Primitive == ir.LanguageString
		},
		"isNormalizableScalar":      isNormalizableScalar,
		"isNormalizableScalarField": isNormalizableScalarField,
		"containsString": func(values []string, target string) bool {
			for _, value := range values {
				if value == target {
					return true
				}
			}
			return false
		},
		"jsonString": func(v interface{}) string {
			switch val := v.(type) {
			case string:
				return jsonQuote(val)
			default:
				return fmt.Sprintf("%v", val)
			}
		},
		// A schema pattern is RE2's syntax: the RegExp matches what RE2
		// matches (patterndialect).
		"jsRegExp": func(pattern interface{}) string {
			source, flags := patterndialect.JavaScript(fmt.Sprint(pattern))
			return "new RegExp(" + jsonQuote(source) + ", " + jsonQuote(flags) + ")"
		},
		"hasFieldLevelValidations": func(field FieldInfo) bool {
			return len(fieldRules(field)) > 0
		},
		"fieldRules":         fieldRules,
		"ruleCheck":          newRuleCheck,
		"isAnyJSONField":     isAnyJSONField,
		"richTextConst":      richTextConst,
		"listValidations":    listValidations,
		"digitRulesCheck":    digitRulesCheck,
		"elementValidations": elementValidations,
		"enumPart":           enumPart,
		"primitiveCheck":     primitiveCheck,
		"ruleApplies":        ruleApplies,
		"checksSource":       func() string { return schemaruntime.ChecksTypeScript },
		// A map value of an any-JSON scalar (Generic.JSON) may be null: the
		// rule that null is a missing Generic.JSON value covers a field and a
		// list element, and no validator in the other languages checks map
		// values for null.
		"mapScalarValueRequired": func(field FieldInfo) bool {
			if !field.IsMap || field.IsArray || isAnyJSONField(field) {
				return false
			}
			return !strings.Contains(field.TSType, "| null")
		},
		"mapArrayElementRequired": func(field FieldInfo) bool {
			if !field.IsMap || !field.IsArray || isAnyJSONField(field) {
				return false
			}
			return !strings.Contains(field.TSType, "| null")
		},
	}
}

// isAnyJSONField reports whether field's scalar holds any JSON value.
func isAnyJSONField(field FieldInfo) bool {
	return field.IsScalar && field.ScalarInfo != nil && field.ScalarInfo.IsAnyJSON
}

// isNormalizableScalar reports whether s is a string-backed scalar with a
// custom normalize step that decoders normalize before validation, excluding
// Temporal.Duration whose wire text rules are checked as sent (D31, amended).
func isNormalizableScalar(s ScalarInfo) bool {
	return s.HasCustomNormalize &&
		s.TSType() == "string" &&
		s.Primitive == ir.LanguageString &&
		!s.Traits.IsDurationLike &&
		!s.HasJSONParse &&
		!s.IsAnyJSON &&
		s.StructuredJSON == ""
}

// isNormalizableScalarField reports whether field holds a string-backed scalar
// with a custom normalize step.
func isNormalizableScalarField(field FieldInfo) bool {
	return field.IsScalar && field.ScalarInfo != nil && isNormalizableScalar(*field.ScalarInfo)
}

// typeHasNormalizableScalars reports whether any field on t directly holds a
// normalizable string-backed scalar.
func typeHasNormalizableScalars(t *TypeInfo) bool {
	for _, f := range t.Fields {
		if isNormalizableScalarField(f) {
			return true
		}
	}
	return false
}

// enumPart renders the members Validate's in allows, as strings.
func enumPart(rule codegen.ValidationRule) string {
	members, _ := rule.Value.([]string)
	out := make([]string, len(members))
	for i, member := range members {
		out[i] = tsutil.QuoteDouble(member)
	}
	return strings.Join(out, ", ")
}

// ruleCheck gives a validation rule its TypeScript expressions. Indent
// aligns the error and the closing brace with the caller's generated code.
type ruleCheck struct {
	codegen.ValidationRule
	Expr, Path, Indent string
}

func newRuleCheck(rule codegen.ValidationRule, expr, path string, indent int) ruleCheck {
	return ruleCheck{ValidationRule: rule, Expr: expr, Path: path, Indent: strings.Repeat(" ", indent)}
}

// listValidations returns a field's list-size rules (listMin, listMax). On a
// T[][] field they bound the outer list only.
func listValidations(field FieldInfo) []codegen.ValidationRule {
	var rules []codegen.ValidationRule
	for _, v := range field.Validations {
		if v.Validator == "listMin" || v.Validator == "listMax" {
			rules = append(rules, v)
		}
	}
	return rules
}

// fieldRules returns the rules the field's own block checks: its explicit
// @validate rules that can fail for its type (ruleApplies). Required is
// checked separately. The rules copied from a scalar type (FromScalar) are
// the scalar validator's, which runs first, so a failing value is reported
// once for them; a scalar field's own rules follow it, as in the Go types.
func fieldRules(field FieldInfo) []codegen.ValidationRule {
	var rules []codegen.ValidationRule
	for _, v := range field.Validations {
		if v.Validator == "required" || v.FromScalar || !ruleApplies(field, v.Validator) {
			continue
		}
		rules = append(rules, v)
	}
	return rules
}

// elementValidations returns the explicit @validate rules a field's
// validator checks on each value, which for a T[][] field is each innermost
// element: every field rule except the list-size rules.
func elementValidations(field FieldInfo) []codegen.ValidationRule {
	var rules []codegen.ValidationRule
	for _, v := range fieldRules(field) {
		if v.Validator == "listMin" || v.Validator == "listMax" {
			continue
		}
		rules = append(rules, v)
	}
	return rules
}

// Helpers of the generated validators/primitives.ts module.
const (
	expectStringHelper     = "expectString"
	expectNumberHelper     = "expectNumber"
	expectBooleanHelper    = "expectBoolean"
	expectListHelper       = "expectList"
	finiteNumberHelper     = "isFiniteNumber"
	decimalDigitsHelper    = "checkDecimalDigits"
	vectorDimensionsHelper = "checkVectorDimensions"
)

// primitiveCheck returns the validators/primitives.ts helper that reports
// "type" for a value of the wrong JSON type in a field typed with a builtin
// primitive (string, number, boolean), or "" for any other field.
func primitiveCheck(field FieldInfo) string {
	if field.IsScalar {
		return ""
	}
	switch field.Type {
	case codegen.PrimitiveString:
		return expectStringHelper
	case codegen.PrimitiveNumber:
		return expectNumberHelper
	case codegen.PrimitiveBoolean:
		return expectBooleanHelper
	}
	return ""
}

// ruleApplies reports whether a field's @validate rule can fail for a value
// the validator checks it on. A builtin primitive field's value of the
// wrong JSON type is "type" and no rule checks it, so a string rule
// (minLength, maxLength, pattern) applies only to a string field and a range
// rule (min, max) only to a number field, as in the schema runtimes. Every
// rule applies to any other field.
func ruleApplies(field FieldInfo, validator string) bool {
	stringRule := validator == "minLength" || validator == "maxLength" || validator == "pattern"
	rangeRule := validator == "min" || validator == "max"
	switch primitiveCheck(field) {
	case expectStringHelper:
		return !rangeRule
	case expectNumberHelper:
		return !stringRule
	case expectBooleanHelper:
		return !stringRule && !rangeRule
	}
	return true
}

// typePrimitiveHelpers returns the validators/primitives.ts helpers a
// type's validator calls, sorted: a type check per builtin primitive field,
// expectList for a list field and isFiniteNumber for a range rule.
func typePrimitiveHelpers(t *TypeInfo) []string {
	used := map[string]bool{}
	for _, f := range t.Fields {
		if check := primitiveCheck(f); check != "" {
			used[check] = true
		}
		if f.IsArray && !f.IsMap {
			used[expectListHelper] = true
		}
		for _, v := range fieldRules(f) {
			if v.Validator == "min" || v.Validator == "max" {
				used[finiteNumberHelper] = true
			}
		}
		if f.Digits != nil && f.Digits.Decimal {
			used[decimalDigitsHelper] = true
		}
		if f.Digits != nil && f.Digits.Dimensions > 0 {
			used[vectorDimensionsHelper] = true
		}
	}
	helpers := make([]string, 0, len(used))
	for helper := range used {
		helpers = append(helpers, helper)
	}
	sort.Strings(helpers)
	return helpers
}

// typeChecks returns the type's @check declarations as literals, and the
// expression validate<Type> judges by them: the value, with the id of a
// related row the checks compare in place of the row.
func typeChecks(t *TypeInfo) (checks []string, value string, err error) {
	names := codegen.CheckNames(t.CheckReads, func(field codegen.FieldInfo) string { return field.TargetName })
	for _, check := range t.Checks {
		literal, err := codegen.CheckJSON(check, names, true)
		if err != nil {
			return nil, "", err
		}
		checks = append(checks, literal)
	}
	value = "value"
	var ids []string
	for _, read := range t.CheckReads {
		if read.RelatedKey != "" {
			ids = append(ids, fmt.Sprintf("%s: value.%[1]s?.%s", read.Field.TargetName, read.RelatedKey))
		}
	}
	if len(ids) > 0 {
		value = "{ ...value, " + strings.Join(ids, ", ") + " }"
	}
	return checks, value, nil
}

// digitRulesCheck is the TypeScript that checks field's digit rules (D84)
// in its validator, after the field's other checks, or "" for a field
// without any: checkDecimalDigits on each decimal and checkVectorDimensions
// on each vector, a single value or each element of a list.
func digitRulesCheck(field FieldInfo) string {
	d := field.Digits
	if d == nil {
		return ""
	}
	var calls []string
	if d.Decimal {
		calls = append(calls, fmt.Sprintf("checkDecimalDigits(errors, path, item, %d, %d);", d.IntegerDigits, d.Scale))
	}
	if d.Dimensions > 0 {
		calls = append(calls, fmt.Sprintf("checkVectorDimensions(errors, path, item, %d);", d.Dimensions))
	}
	value := "value." + field.TSName
	var b strings.Builder
	fmt.Fprintf(&b, "  // The digit rules of %s (D84).\n", field.Name)
	fmt.Fprintf(&b, "  const check%s = (item: unknown, path: string): void => {\n    %s\n  };\n", field.TSName, strings.Join(calls, "\n    "))
	if field.IsArray {
		fmt.Fprintf(&b, "  if (Array.isArray(%s)) {\n    %s.forEach((item, index) => check%s(item, `%s[${index}]`));\n  }", value, value, field.TSName, field.Name)
	} else {
		fmt.Fprintf(&b, "  check%s(%s, %s);", field.TSName, value, tsutil.QuoteDouble(field.Name))
	}
	return b.String()
}

// tsDoc writes doc text into a JSDoc comment (codegen.JSDocText): "*/"
// escaped so the text cannot close the comment early, and every line after
// the first starting with linePrefix, the comment's own line prefix.
func tsDoc(doc, linePrefix string) string {
	return codegen.JSDocText(doc, linePrefix)
}

// scalarLibTypeName returns the structured superscalar type name a scalar's
// TypeScript type resolves to, or "" when the scalar maps to a builtin shape
// (string/number/boolean/JSDate/object literals/generics). Structured types
// are declared in superscalar's scalar-validators module and must be imported
// from there.
func scalarLibTypeName(s ScalarInfo) string {
	// JSONValue (Generic.JSON) is declared by superscalar whatever the
	// scalar's primitive, and so is the type of a scalar whose value is a
	// JSON object or array: its primitive is string when the catalog reads
	// it from JSON text, and its validator still names the type.
	if s.Primitive != ir.LanguageObject && s.TSType() != "JSONValue" && s.StructuredJSON == "" {
		return ""
	}
	if s.TSType() == "" || !isImportableType(s.TSType()) {
		return ""
	}
	return s.TSType()
}

// uniqueScalarLibTypeNames returns unique structured superscalar type names
// used by the module's scalars, for re-export from superscalar.
func uniqueScalarLibTypeNames(scalars []ScalarInfo) []string {
	seen := make(map[string]bool)
	var names []string
	for _, s := range scalars {
		name := scalarLibTypeName(s)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		names = append(names, name)
	}
	return names
}

// elemType strips a trailing "[]" from a TypeScript type to get the element type.
func elemType(tsType string) string {
	return strings.TrimSuffix(tsType, "[]")
}

// typeScalarsUsed returns unique scalars used by the given type's fields.
func typeScalarsUsed(t *TypeInfo) []ScalarInfo {
	seen := make(map[string]bool)
	var scalars []ScalarInfo
	for _, f := range t.Fields {
		// A document has a check of its own (validators/richtext.ts).
		if f.RichText != nil {
			continue
		}
		if f.IsScalar && f.ScalarInfo != nil && !seen[f.ScalarInfo.Name] {
			seen[f.ScalarInfo.Name] = true
			scalars = append(scalars, *f.ScalarInfo)
		}
	}
	return scalars
}

// typeEnumNames returns unique enum type names used by the given type's fields.
func typeEnumNames(t *TypeInfo, moduleEnums []codegen.EnumInfo) []string {
	enumSet := make(map[string]struct{}, len(moduleEnums))
	for _, enum := range moduleEnums {
		enumSet[enum.Name] = struct{}{}
	}

	seen := make(map[string]bool)
	var names []string
	for _, f := range t.Fields {
		if _, ok := enumSet[f.Type]; !ok {
			continue
		}
		if seen[f.Type] {
			continue
		}
		seen[f.Type] = true
		names = append(names, f.Type)
	}
	return names
}

// typeImportedEnumsUsed returns the imported enum definitions referenced by
// the given type's fields. Imported enums are not emitted into the local
// enums module, so per-type validators import their validators from the
// owning package's validators/enums subpath.
func typeImportedEnumsUsed(t *TypeInfo, importedTypes []ImportedTypeInfo) []ImportedTypeInfo {
	fieldTypes := make(map[string]struct{}, len(t.Fields))
	for _, field := range t.Fields {
		fieldTypes[field.Type] = struct{}{}
	}

	var enums []ImportedTypeInfo
	for _, imported := range importedTypes {
		if !imported.IsEnum {
			continue
		}
		if _, used := fieldTypes[imported.Name]; !used {
			continue
		}
		enums = append(enums, imported)
	}
	return enums
}

// typeEnumDefaultsUsed returns unique enum type names referenced in @default
// literals on the type's fields. The validator template imports these as
// types so it can emit casts like `"OFF" as Phase` when seeding defaults.
func typeEnumDefaultsUsed(t *TypeInfo, moduleEnums []codegen.EnumInfo) []string {
	enumSet := make(map[string]struct{}, len(moduleEnums))
	for _, enum := range moduleEnums {
		enumSet[enum.Name] = struct{}{}
	}

	seen := make(map[string]bool)
	var names []string
	for _, f := range t.Fields {
		if !f.HasDefault {
			continue
		}
		if _, ok := enumSet[f.Type]; !ok {
			continue
		}
		if seen[f.Type] {
			continue
		}
		seen[f.Type] = true
		names = append(names, f.Type)
	}
	return names
}

// typeScalarDefaultCasts returns the unique scalar symbols that scalar
// @default literals on the type's fields are cast to
// (`"ops@example.com" as ContactEmail`), for the validator's type import.
func typeScalarDefaultCasts(t *TypeInfo) []string {
	seen := make(map[string]bool)
	var names []string
	for _, f := range t.Fields {
		if !f.HasDefault || f.DefaultScalarCast == "" || seen[f.DefaultScalarCast] {
			continue
		}
		seen[f.DefaultScalarCast] = true
		names = append(names, f.DefaultScalarCast)
	}
	return names
}

// secretMaskValue returns the value a mask writes in place of a required,
// single-valued @secret field: the zero value of the field's base type, cast
// to the field's type when a scalar symbol narrows it (an empty string cast
// to AuthPassword), or an empty object cast to the field's type.
func secretMaskValue(f FieldInfo) string {
	base := f.TSType
	if f.ScalarInfo != nil && !f.IsArray && !f.IsMap {
		base = f.ScalarInfo.TSType()
	}
	var zero string
	switch base {
	case "string":
		zero = "''"
	case "number":
		zero = "0"
	case "boolean":
		zero = "false"
	case "JSDate":
		zero = "new Date(0)"
	default:
		return "{} as " + f.TSType
	}
	if base != f.TSType {
		return zero + " as " + f.TSType
	}
	return zero
}

// typeMaskTypesUsed returns unique nested generated type names referenced by
// the given type's fields, for recursive mask helper imports/calls.
func typeMaskTypesUsed(t *TypeInfo, generatedTypeNames map[string]bool) []string {
	seen := make(map[string]bool)
	var names []string
	for _, f := range t.Fields {
		if f.IsScalar || f.Type == "" || f.Type == t.Name || !generatedTypeNames[f.Type] || seen[f.Type] {
			continue
		}
		seen[f.Type] = true
		names = append(names, f.Type)
	}
	return names
}

// typeMaskTypeImports returns unique types that must be type-imported by a
// per-type mask helper: recursively-maskable generated types and custom
// scalar TS types used in secret fallback casts.
func typeMaskTypeImports(t *TypeInfo, generatedTypeNames map[string]bool) []string {
	seen := make(map[string]bool)
	var names []string
	for _, f := range t.Fields {
		if f.Type != "" && f.Type != t.Name && generatedTypeNames[f.Type] && !seen[f.Type] {
			seen[f.Type] = true
			names = append(names, f.Type)
		}

		needsSecretFallbackCast := f.Secret &&
			f.Required &&
			!f.IsArray &&
			f.TSType != "" &&
			f.TSType != "string" &&
			f.TSType != "number" &&
			f.TSType != "boolean" &&
			f.TSType != "JSDate"
		if needsSecretFallbackCast && isImportableType(f.TSType) && !seen[f.TSType] {
			seen[f.TSType] = true
			names = append(names, f.TSType)
		}
	}
	return names
}

// typeParserNestedTypes returns unique nested generated type names referenced
// by fields that need recursive JSON parsing.
func typeParserNestedTypes(t *TypeInfo, generatedTypeNames map[string]bool) []string {
	seen := make(map[string]bool)
	var names []string
	for _, f := range t.Fields {
		if f.IsScalar || f.Type == "" || f.Type == t.Name || !generatedTypeNames[f.Type] || seen[f.Type] {
			continue
		}
		seen[f.Type] = true
		names = append(names, f.Type)
	}
	return names
}

// NestedImport is where a nested type's validator and parser are imported
// from: its own file in this package (./<type>), or a dependency package's
// validators.
type NestedImport struct {
	Name   string
	Module string
}

// nestedImports pairs each nested type with its module: modules names the
// dependency-declared ones, and every other is a local type's file.
func nestedImports(names []string, modules map[string]string) []NestedImport {
	imports := make([]NestedImport, 0, len(names))
	for _, name := range names {
		module, ok := modules[name]
		if !ok {
			module = "./" + typeFileName(name)
		}
		imports = append(imports, NestedImport{Name: name, Module: module})
	}
	return imports
}

// defaultedNames returns the object types and unions whose values
// apply<Name>Defaults can change: a type that declares a @default, or has a
// field of such a type or union, and a union with such a member. A type or
// union a dependency declares (nestedModules, unionModules) counts as one,
// since its fields are not known here. A type's validator calls
// apply<Name>Defaults for these names alone, so a package without a default
// copies nothing.
func defaultedNames(output *ModuleOutput, nestedModules, unionModules map[string]string) map[string]bool {
	defaulted := make(map[string]bool)
	for name := range nestedModules {
		defaulted[name] = true
	}
	for name := range unionModules {
		defaulted[name] = true
	}
	local := make(map[string]bool, len(output.Types))
	for i := range output.Types {
		local[output.Types[i].Name] = true
	}
	// A type reaches a default through any chain of fields and members, and
	// a chain may loop: add names until a pass adds none.
	for changed := true; changed; {
		changed = false
		for i := range output.Types {
			t := &output.Types[i]
			if defaulted[t.Name] {
				continue
			}
			reaches := t.HasDefaults
			for _, f := range t.Fields {
				if !f.IsScalar && defaulted[f.Type] {
					reaches = true
					break
				}
			}
			if reaches {
				defaulted[t.Name] = true
				changed = true
			}
		}
		for i := range output.Unions {
			u := &output.Unions[i]
			if defaulted[u.Name] {
				continue
			}
			for _, member := range u.Members {
				if defaulted[member.Name] || !local[member.Name] {
					defaulted[u.Name] = true
					changed = true
					break
				}
			}
		}
	}
	return defaulted
}

// normalizedNames returns the object types and unions whose values
// normalize<Name>Scalars can change: a type with a normalizable scalar field,
// or with a field of such a type or union, and a union with such a member. A
// type or union a dependency declares counts as one, since its fields are not
// known here.
func normalizedNames(output *ModuleOutput, nestedModules, unionModules map[string]string) map[string]bool {
	normalized := make(map[string]bool)
	for name := range nestedModules {
		normalized[name] = true
	}
	for name := range unionModules {
		normalized[name] = true
	}
	local := make(map[string]bool, len(output.Types))
	for i := range output.Types {
		local[output.Types[i].Name] = true
	}
	for changed := true; changed; {
		changed = false
		for i := range output.Types {
			t := &output.Types[i]
			if normalized[t.Name] {
				continue
			}
			reaches := typeHasNormalizableScalars(t)
			for _, f := range t.Fields {
				if !f.IsScalar && normalized[f.Type] {
					reaches = true
					break
				}
			}
			if reaches {
				normalized[t.Name] = true
				changed = true
			}
		}
		for i := range output.Unions {
			u := &output.Unions[i]
			if normalized[u.Name] {
				continue
			}
			for _, member := range u.Members {
				if normalized[member.Name] || !local[member.Name] {
					normalized[u.Name] = true
					changed = true
					break
				}
			}
		}
	}
	return normalized
}

// typeDefaultNestedTypes returns the unique types of the nested object
// fields whose values apply<Type>Defaults fills: a field of a nested
// generated type (nestedTypeNames), or of the type itself, that holds a
// default (defaulted).
func typeDefaultNestedTypes(t *TypeInfo, nestedTypeNames, defaulted map[string]bool) []string {
	seen := make(map[string]bool)
	var names []string
	for _, f := range t.Fields {
		if f.IsScalar || f.IsUnion || f.Variant != nil || !nestedTypeNames[f.Type] || !defaulted[f.Type] || seen[f.Type] {
			continue
		}
		seen[f.Type] = true
		names = append(names, f.Type)
	}
	return names
}

// typeDefaultUnionTypes returns the unique unions of the type's union
// fields whose values apply<Type>Defaults fills, those that hold a default
// (defaulted): with variant false the unions of its plain union fields,
// filled by apply<Union>Defaults, and with variant true those of its
// variant fields (D149), filled by apply<Union>DefaultsBy.
func typeDefaultUnionTypes(t *TypeInfo, defaulted map[string]bool, variant bool) []string {
	seen := make(map[string]bool)
	var names []string
	for _, f := range t.Fields {
		isVariant := f.Variant != nil
		if f.IsScalar || (!f.IsUnion && !isVariant) || isVariant != variant || !defaulted[f.Type] || seen[f.Type] {
			continue
		}
		seen[f.Type] = true
		names = append(names, f.Type)
	}
	return names
}

// typeValidatesNestedObjects reports whether validate<Type> nests a field's
// errors under its path: a union field's, in any type, and in a type that is
// not @strictJSON a nested object field's, one whose type is a local
// generated type (parserNestedTypes) or the type itself. A @strictJSON type
// validates its nested object fields through validate<Nested>Required
// instead.
func typeValidatesNestedObjects(t *TypeInfo, parserNestedTypes []string) bool {
	for _, f := range t.Fields {
		if f.IsUnion {
			// A union field nests its member's errors, strict or not.
			return true
		}
	}
	if t.StrictJSON {
		return false
	}
	if len(parserNestedTypes) > 0 {
		return true
	}
	for _, f := range t.Fields {
		if !f.IsScalar && f.Type == t.Name {
			return true
		}
	}
	return false
}

// typeParserUnionTypes returns the unique union names of the type's union
// fields, whose values parse<Type>FromJSON reads with parse<Union>FromJSON.
func typeParserUnionTypes(t *TypeInfo) []string {
	seen := make(map[string]bool)
	var names []string
	for _, f := range t.Fields {
		if !f.IsUnion || seen[f.Type] {
			continue
		}
		seen[f.Type] = true
		names = append(names, f.Type)
	}
	return names
}

// typeVariantUnionTypes returns the unique variant unions of the type's
// variant fields (D149), whose values validate<Type> checks with
// validate<Union>By and parse<Type>FromJSON reads with
// parse<Union>FromJSONBy.
func typeVariantUnionTypes(t *TypeInfo) []string {
	seen := make(map[string]bool)
	var names []string
	for _, f := range t.Fields {
		if f.Variant == nil || seen[f.Type] {
			continue
		}
		seen[f.Type] = true
		names = append(names, f.Type)
	}
	return names
}

// ModuleImport is one import statement of parsers: the parse<Name>FromJSON
// of each of Names, from Module.
type ModuleImport struct {
	Module string
	Names  []string
}

// groupImports gathers imports by module into one statement each, modules
// and the names in each sorted.
func groupImports(imports []NestedImport) []ModuleImport {
	byModule := map[string][]string{}
	for _, imp := range imports {
		if !slices.Contains(byModule[imp.Module], imp.Name) {
			byModule[imp.Module] = append(byModule[imp.Module], imp.Name)
		}
	}
	grouped := make([]ModuleImport, 0, len(byModule))
	for module, names := range byModule {
		sort.Strings(names)
		grouped = append(grouped, ModuleImport{Module: module, Names: names})
	}
	sort.Slice(grouped, func(i, j int) bool { return grouped[i].Module < grouped[j].Module })
	return grouped
}

// unionImports groups the parsers of a type's unions by the module they
// come from: modules names the dependency-declared ones, and every other is
// this package's validators/unions.ts.
func unionImports(names []string, modules map[string]string) []ModuleImport {
	imports := make([]NestedImport, 0, len(names))
	for _, name := range names {
		module, ok := modules[name]
		if !ok {
			module = "../unions"
		}
		imports = append(imports, NestedImport{Name: name, Module: module})
	}
	return groupImports(imports)
}

// typeNeedsJSONParse returns true if the type has any fields that need
// runtime transformation when parsing from JSON: DateTime-like scalars that
// must be converted from string to Date, string-backed scalars with custom
// normalization, nested object types that need recursive parsing, unions,
// whose member is read by its own parser, or an @omitEmpty list or map,
// whose absent key reads as empty.
func typeNeedsJSONParse(t *TypeInfo, generatedTypeNames map[string]bool) bool {
	for _, f := range t.Fields {
		if f.OmitEmpty {
			return true
		}
		if f.IsScalar && f.ScalarInfo != nil &&
			f.ScalarInfo.TSType() == "JSDate" && f.ScalarInfo.HasParseFromJSON {
			return true
		}
		if isNormalizableScalarField(f) {
			return true
		}
		if !f.IsScalar && f.Type != "" && f.Type != t.Name && generatedTypeNames[f.Type] {
			return true
		}
		if f.IsUnion {
			return true
		}
	}
	return false
}

// OmittedEmptyFields returns the fields of t a Go or Rust writer leaves out
// when they are empty (@omitEmpty), in field order. parse<Type>FromJSON
// reads the absent key of each as its empty default, as the validating
// parse does for every default.
func (t TypeInfo) OmittedEmptyFields() []FieldInfo {
	var fields []FieldInfo
	for _, f := range t.Fields {
		if f.OmitEmpty {
			fields = append(fields, f)
		}
	}
	return fields
}

// typeParserScalarsUsed returns scalars that need parse-from-library calls in
// parseFromJSON: DateTime-like scalars with a custom parse in superscalar.
func typeParserScalarsUsed(t *TypeInfo) []ScalarInfo {
	seen := make(map[string]bool)
	var scalars []ScalarInfo
	for _, f := range t.Fields {
		if f.IsScalar && f.ScalarInfo != nil &&
			f.ScalarInfo.TSType() == "JSDate" && f.ScalarInfo.HasParseFromJSON &&
			!seen[f.ScalarInfo.Name] {
			seen[f.ScalarInfo.Name] = true
			scalars = append(scalars, *f.ScalarInfo)
		}
	}
	return scalars
}

// DecimalDigits and VectorDimensions report whether a type's validator
// checks a field's digit rules (D84), so validators/primitives.ts holds
// checkDecimalDigits and checkVectorDimensions.
func (o *ModuleOutput) DecimalDigits() bool {
	for i := range o.Types {
		if slices.Contains(typePrimitiveHelpers(&o.Types[i]), decimalDigitsHelper) {
			return true
		}
	}
	return false
}

func (o *ModuleOutput) VectorDimensions() bool {
	for i := range o.Types {
		if slices.Contains(typePrimitiveHelpers(&o.Types[i]), vectorDimensionsHelper) {
			return true
		}
	}
	return false
}
