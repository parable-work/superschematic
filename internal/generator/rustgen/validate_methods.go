package rustgen

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/rustutil"
)

// validate() on the generated Rust types: under rust.validate_methods =
// "on" every struct and union has validate(), which returns the rules the
// typed value breaks by field path, in the map src/validation.rs declares.
//
// It checks the rules a field declares with Validate<T, {...}>, also when T
// is a scalar: min, max, minLength, maxLength, pattern, listMin and listMax,
// and the type's @check declarations.
// A limit is checked at its effective bound, the field's merged with its
// scalar's, which is the bound a limit constant holds (D160). A scalar's
// own rules of another kind, and its type, stay with the validators of the
// JSON form, and serde already refuses an absent or null required field on
// decode, so neither is checked here. A nested generated value is checked
// too, and its broken rules are reported under `field.child`.
//
// A path names a value as the JSON validators name it (D14): `field`,
// `field[i]` for a list's item and `field.key` for a map's entry.

// validateRuleKinds are the validators validate() checks.
var validateRuleKinds = map[string]bool{
	"min": true, "max": true,
	"minLength": true, "maxLength": true, "pattern": true,
	"listMin": true, "listMax": true,
	"in": true,
}

// validateRules returns the rules validate() checks for a field: the ones
// the field declares itself that can fail for its type (fieldRules). A
// limit whose scalar's bound is the tighter one carries the scalar's bound
// and message, so the rule is the one a value breaks first.
func validateRules(f codegen.FieldInfo) []codegen.ValidationRule {
	var rules []codegen.ValidationRule
	for _, rule := range fieldRules(f) {
		if !validateRuleKinds[rule.Validator] {
			continue
		}
		for _, limit := range f.Limits {
			if string(limit.Kind) != rule.Validator || !limit.Declared || !limit.FromScalar {
				continue
			}
			for _, scalarRule := range f.Validations {
				if scalarRule.FromScalar && scalarRule.Validator == rule.Validator {
					rule.Value, rule.Message = scalarRule.Value, scalarRule.Message
				}
			}
		}
		// A list of no item or more always holds.
		if rule.Validator == "listMin" && intValue(rule.Value) <= 0 {
			continue
		}
		rules = append(rules, rule)
	}
	return rules
}

// validateContext resolves what a field's values are, for the limit
// constants and the validate() bodies.
type validateContext struct {
	// scalarTypes maps a scalar's alias, such as GenericInt64, to the Rust
	// type it stands for.
	scalarTypes map[string]string
	// validatable names the types that have validate(): the crate's
	// structs and unions, and the dependency's ones it aliases (an enum
	// has none).
	validatable map[string]bool
	// consts are the limit constants of the type whose body is rendering.
	// A limit without one is compared with its literal.
	consts []LimitConst
}

// reservedValidationNames are what src/validation.rs exports from the
// crate's root, beside the schema's own types.
var reservedValidationNames = []string{"ValidationError", "ValidationErrors"}

// annotateValidation gives each type its limit constants and the body of
// its validate(), as the [rust] table asks for them, and records whether
// the crate writes src/validation.rs.
func annotateValidation(output *ModuleOutput, importedEnums map[string]bool, cfg naming.RustConfig) (*validateContext, error) {
	ctx := &validateContext{
		scalarTypes: map[string]string{},
		validatable: map[string]bool{},
	}
	for _, scalar := range output.Scalars {
		ctx.scalarTypes[scalar.Name] = scalar.RustType
	}
	for _, typ := range output.Types {
		ctx.validatable[typ.Name] = true
	}
	for _, union := range output.Unions {
		ctx.validatable[union.Name] = true
	}
	for _, imported := range output.ImportedTypes {
		if !importedEnums[imported.Name] {
			ctx.validatable[imported.Name] = true
		}
	}
	for i := range output.Types {
		typ := &output.Types[i]
		if cfg.WritesLimitConstants() {
			consts, err := ctx.limitConsts(*typ)
			if err != nil {
				return nil, err
			}
			typ.LimitConsts = consts
		}
		if cfg.WritesValidateMethods() {
			ctx.consts = typ.LimitConsts
			typ.ValidateBody = ctx.typeBody(*typ)
		}
	}
	ctx.consts = nil
	if !cfg.WritesValidateMethods() || (len(output.Types) == 0 && len(output.Unions) == 0) {
		return ctx, nil
	}
	output.HasValidation = true
	for _, reserved := range reservedValidationNames {
		if owner := declaredName(output, reserved); owner != "" {
			return nil, fmt.Errorf("rustgen: %s is named %s, which src/validation.rs exports from the crate under rust.validate_methods = \"on\"; rename it", owner, reserved)
		}
	}
	return ctx, nil
}

// declaredName is what the crate's root already exports under name: a
// type, an import, an enum, a union or a scalar's alias. Empty when
// nothing does.
func declaredName(output *ModuleOutput, name string) string {
	for _, t := range output.Types {
		if t.Name == name {
			return "the schema's type"
		}
	}
	for _, t := range output.ImportedTypes {
		if t.Name == name {
			return "the import"
		}
	}
	for _, e := range output.Enums {
		if e.Name == name {
			return "the schema's enum"
		}
	}
	for _, u := range output.Unions {
		if u.Name == name {
			return "the schema's union"
		}
	}
	for _, s := range output.Scalars {
		if s.Name == name {
			return "the scalar's alias"
		}
	}
	return ""
}

// leafBase returns the Rust type of a field's values, after Option, Box,
// Vec and a map, with a scalar's alias resolved: i64 for
// Option<Vec<GenericInt64>>.
func (ctx *validateContext) leafBase(rustType string) string {
	for {
		unwrapped := false
		for _, prefix := range append([]string{"Option<", "Box<", "Vec<"}, rustMapPrefixes...) {
			if inner, ok := unwrapRustType(rustType, prefix); ok {
				rustType, unwrapped = inner, true
				break
			}
		}
		if !unwrapped {
			break
		}
	}
	return ctx.resolveScalar(strings.TrimSpace(rustType))
}

// resolveScalar is the Rust type a scalar's alias stands for, or the type
// itself.
func (ctx *validateContext) resolveScalar(rustType string) string {
	if resolved, ok := ctx.scalarTypes[rustType]; ok {
		return strings.TrimSpace(resolved)
	}
	return rustType
}

// bound is the expression a rule of the field compares with: the field's
// limit constant of that kind, or the literal.
func (ctx *validateContext) bound(field FieldInfo, validator, literal string) string {
	for _, limitConst := range ctx.consts {
		if limitConst.Field == field.Name && string(limitConst.Kind) == validator {
			return "Self::" + limitConst.Name
		}
	}
	return literal
}

// typeBody renders the statements of one type's validate(), indented for
// the method body. An empty string means the type has nothing to check.
func (ctx *validateContext) typeBody(typ TypeInfo) string {
	var b strings.Builder
	for _, field := range typ.Fields {
		// Each field's checks read it through one reference, `field`, so a
		// method call never binds tighter than the borrow.
		var checks strings.Builder
		path := rustutil.Quote(field.Name)
		ctx.sizeChecks(&checks, field, path)
		ctx.leafChecks(&checks, field, field.RustType, "field", path, 3, 0)
		if checks.Len() == 0 {
			continue
		}
		writeLine(&b, 2, "{")
		writeLine(&b, 3, "let field = &self."+field.RustName+";")
		b.WriteString(checks.String())
		writeLine(&b, 2, "}")
	}
	if typ.ChecksID != "" {
		// A @check judges the value as JSON, the form the type writes.
		writeLine(&b, 2, "if let Ok(value) = serde_json::to_value(self) {")
		writeLine(&b, 3, "let paths: Vec<String> = errors.keys().cloned().collect();")
		writeLine(&b, 3, "for refusal in crate::validators::"+typ.ChecksID+".refused(&value, paths.iter().map(String::as_str)) {")
		writeLine(&b, 4, "crate::validation::add(&mut errors, refusal.field, refusal.validator, refusal.message);")
		writeLine(&b, 3, "}")
		writeLine(&b, 2, "}")
	}
	return b.String()
}

// sizeChecks emits listMin and listMax on the field's list or map, after
// any Option: the count of a list's items, of a map's entries, and of the
// outer list of a list of lists, as the JSON validators count them.
func (ctx *validateContext) sizeChecks(b *strings.Builder, field FieldInfo, path string) {
	rustType, expr, indent := field.RustType, "field", 3
	inner, optional := unwrapRustType(rustType, "Option<")
	some := "Some(sized)"
	if held, ok := unwrapRustType(inner, "Option<"); ok {
		inner, some = held, "Some(Some(sized))"
	}
	if optional {
		rustType, expr, indent = inner, "sized", indent+1
	}
	_, isList := unwrapRustType(rustType, "Vec<")
	_, isMap := unwrapRustMap(rustType)
	if !isList && !isMap {
		return
	}
	var checks strings.Builder
	for _, rule := range field.Rules {
		if rule.Validator != "listMin" && rule.Validator != "listMax" {
			continue
		}
		count := intValue(rule.Value)
		bound := ctx.bound(field, rule.Validator, strconv.FormatInt(count, 10))
		var condition string
		switch {
		// clippy refuses `len() < 1`, so a minimum of 1 is is_empty().
		case rule.Validator == "listMin" && count == 1:
			condition = expr + ".is_empty()"
		case rule.Validator == "listMin":
			condition = fmt.Sprintf("%s.len() < %s", expr, bound)
		default:
			condition = fmt.Sprintf("%s.len() > %s", expr, bound)
		}
		writeLine(&checks, indent, "if "+condition+" {")
		writeLine(&checks, indent+1, addCall(path, rule))
		writeLine(&checks, indent, "}")
	}
	if checks.Len() == 0 {
		return
	}
	if optional {
		writeLine(b, indent-1, "if let "+some+" = field {")
	}
	b.WriteString(checks.String())
	if optional {
		writeLine(b, indent-1, "}")
	}
}

// leafChecks walks Option, Box, Vec and a map down to the field's values
// and emits the value rules and the nested validate() call there. expr is a
// reference to a value of rustType; path is a &str expression for its key.
func (ctx *validateContext) leafChecks(b *strings.Builder, field FieldInfo, rustType, expr, path string, indent, depth int) {
	if inner, ok := unwrapRustType(rustType, "Option<"); ok {
		value := fmt.Sprintf("value%d", depth)
		some := "Some(" + value + ")"
		// One pattern for both, which clippy asks for.
		if held, ok := unwrapRustType(inner, "Option<"); ok {
			inner, some = held, "Some("+some+")"
		}
		var body strings.Builder
		ctx.leafChecks(&body, field, inner, value, path, indent+1, depth+1)
		if body.Len() == 0 {
			return
		}
		writeLine(b, indent, fmt.Sprintf("if let %s = %s {", some, expr))
		b.WriteString(body.String())
		writeLine(b, indent, "}")
		return
	}
	if inner, ok := unwrapRustType(rustType, "Box<"); ok {
		ctx.leafChecks(b, field, inner, expr, path, indent, depth)
		return
	}
	if inner, ok := unwrapRustType(rustType, "Vec<"); ok {
		item, index, itemPath := fmt.Sprintf("item%d", depth), fmt.Sprintf("index%d", depth), fmt.Sprintf("path%d", depth)
		var body strings.Builder
		ctx.leafChecks(&body, field, inner, item, "&"+itemPath, indent+1, depth+1)
		if body.Len() == 0 {
			return
		}
		writeLine(b, indent, fmt.Sprintf("for (%s, %s) in %s.iter().enumerate() {", index, item, expr))
		writeLine(b, indent+1, fmt.Sprintf("let %s = %s;", itemPath, itemPathFormat(path, "[{"+index+"}]")))
		b.WriteString(body.String())
		writeLine(b, indent, "}")
		return
	}
	if inner, ok := unwrapRustMap(rustType); ok {
		key, item, itemPath := fmt.Sprintf("key%d", depth), fmt.Sprintf("item%d", depth), fmt.Sprintf("path%d", depth)
		var body strings.Builder
		ctx.leafChecks(&body, field, inner, item, "&"+itemPath, indent+1, depth+1)
		if body.Len() == 0 {
			return
		}
		writeLine(b, indent, fmt.Sprintf("for (%s, %s) in %s {", key, item, expr))
		writeLine(b, indent+1, fmt.Sprintf("let %s = %s;", itemPath, itemPathFormat(path, ".{"+key+"}")))
		b.WriteString(body.String())
		writeLine(b, indent, "}")
		return
	}
	ctx.valueChecks(b, field, strings.TrimSpace(rustType), expr, path, indent)
}

// valueChecks emits the checks on one value: the nested validate() call
// when it is a generated struct or union, and the value rules when it is
// text or a number.
func (ctx *validateContext) valueChecks(b *strings.Builder, field FieldInfo, leaf, expr, path string, indent int) {
	if ctx.validatable[leaf] {
		writeLine(b, indent, fmt.Sprintf("crate::validation::nest(&mut errors, %s, %s.validate());", path, expr))
		return
	}
	base := ctx.resolveScalar(leaf)
	for _, rule := range field.Rules {
		var condition string
		switch rule.Validator {
		case "minLength", "maxLength":
			if base != "String" {
				continue
			}
			limit := intValue(rule.Value)
			// A text of no code point or more always holds.
			if rule.Validator == "minLength" && limit <= 0 {
				continue
			}
			op := "<"
			if rule.Validator == "maxLength" {
				op = ">"
			}
			// A length counts code points in every language (D14).
			condition = fmt.Sprintf("%s.chars().count() %s %s", expr, op, ctx.bound(field, rule.Validator, strconv.FormatInt(limit, 10)))
		case "pattern":
			if base != "String" {
				continue
			}
			writeLine(b, indent, "{")
			writeLine(b, indent+1, fmt.Sprintf("static PATTERN: crate::validation::Pattern = crate::validation::Pattern::new(%s);", rustutil.Quote(fmt.Sprint(rule.Value))))
			writeLine(b, indent+1, fmt.Sprintf("if !PATTERN.is_match(%s) {", expr))
			writeLine(b, indent+2, addCall(path, rule))
			writeLine(b, indent+1, "}")
			writeLine(b, indent, "}")
			continue
		case "min", "max":
			if !numericRustTypes[base] {
				continue
			}
			op := "<"
			if rule.Validator == "max" {
				op = ">"
			}
			// The bound has the value's own type, or is an f64.
			boundType, literal := limitBound(base, codegen.LimitKind(rule.Validator), floatValue(rule.Value))
			value := "*" + expr
			if boundType != base {
				value = fmt.Sprintf("(*%s as f64)", expr)
			}
			condition = fmt.Sprintf("%s %s %s", value, op, ctx.bound(field, rule.Validator, literal))
		case "in":
			condition = fmt.Sprintf("!matches!(%s.as_str(), %s)", expr, quotedMembers(rule, " | "))
		default:
			continue
		}
		writeLine(b, indent, "if "+condition+" {")
		writeLine(b, indent+1, addCall(path, rule))
		writeLine(b, indent, "}")
	}
}

// itemPathFormat renders the format! call for the path of an item or an
// entry: path is a Rust string literal for a field, or "&pathN" inside an
// outer loop, and suffix is the item's part with its placeholder, such as
// "[{index0}]" or ".{key0}".
func itemPathFormat(path, suffix string) string {
	if outer, ok := strings.CutPrefix(path, "&"); ok {
		return fmt.Sprintf("format!(\"{%s}%s\")", outer, suffix)
	}
	literal := strings.TrimSuffix(strings.TrimPrefix(path, `"`), `"`)
	literal = strings.NewReplacer("{", "{{", "}", "}}").Replace(literal)
	return fmt.Sprintf("format!(\"%s%s\")", literal, suffix)
}

// addCall records the rule as broken at path.
func addCall(path string, rule codegen.ValidationRule) string {
	return fmt.Sprintf("crate::validation::add(&mut errors, %s, %s, %s);", path, rustutil.Quote(rule.Validator), rustutil.Quote(rule.Message))
}

// unwrapRustType returns T when rustType is prefix + T + ">".
func unwrapRustType(rustType, prefix string) (string, bool) {
	rustType = strings.TrimSpace(rustType)
	if !strings.HasPrefix(rustType, prefix) || !strings.HasSuffix(rustType, ">") {
		return "", false
	}
	return strings.TrimSpace(rustType[len(prefix) : len(rustType)-1]), true
}

// rustMapPrefixes open the two types a map field has: a HashMap, and the
// BTreeMap of an @orderedKeys map. validate() walks both alike.
var rustMapPrefixes = []string{"HashMap<String, ", "BTreeMap<String, "}

// unwrapRustMap returns T when rustType is a map of String to T.
func unwrapRustMap(rustType string) (string, bool) {
	for _, prefix := range rustMapPrefixes {
		if inner, ok := unwrapRustType(rustType, prefix); ok {
			return inner, true
		}
	}
	return "", false
}

func writeLine(b *strings.Builder, indent int, line string) {
	b.WriteString(strings.Repeat("    ", indent))
	b.WriteString(line)
	b.WriteByte('\n')
}
