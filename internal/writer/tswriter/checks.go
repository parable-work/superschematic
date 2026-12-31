package tswriter

import (
	"encoding/json"
	"fmt"
	"strconv"

	ir "github.com/parable-work/superschematic/ir"
)

// checkArgs renders @check's options: the name, the conditions, each field
// by its tests, and the message. The IR holds a member of an enum as the
// value it serializes to; TypeScript names the member, as a field's Default
// does. A decimal is the text of its digits, which is its type there.
func (e *emitter) checkArgs(def *ir.TypeDef, check *ir.CheckDef) string {
	owner := fmt.Sprintf("type %s: @check %s", def.Name, check.Name)
	fields := map[string]*ir.FieldDef{}
	for _, field := range def.Fields {
		fields[field.Name] = field
	}
	literal := func(field string, value any) string {
		switch value := value.(type) {
		case bool:
			return strconv.FormatBool(value)
		case json.Number:
			if fd := fields[field]; fd != nil && check.Kinds[field] == ir.CheckDecimal {
				return quote(value.String())
			}
			return value.String()
		case string:
			fd := fields[field]
			if fd == nil {
				return quote(value)
			}
			if enum := e.lookupEnum(fd.TypeRef.Name); enum != nil {
				if member := enum.MemberSerializedAs(value); member != nil {
					return e.renderTypeName(fd.TypeRef.Name, owner) + "." + member.Name
				}
				e.failf("%s: %q is not a member of enum %s", owner, value, enum.Name)
			}
			return quote(value)
		}
		e.failf("%s: compares %s with %v, which is no literal", owner, field, value)
		return "null"
	}
	operand := func(field string, o *ir.CheckOperand) string {
		if o.Field != "" {
			return objectLiteral([]string{"field: " + quote(o.Field)})
		}
		return literal(field, o.Literal)
	}
	test := func(field string, t *ir.CheckTest) string {
		var parts []string
		for _, one := range []struct {
			word string
			with *ir.CheckOperand
		}{{"eq", t.Eq}, {"ne", t.Ne}, {"gt", t.Gt}, {"gte", t.Gte}, {"lt", t.Lt}, {"lte", t.Lte}} {
			if one.with != nil {
				parts = append(parts, one.word+": "+operand(field, one.with))
			}
		}
		if len(t.Between) == 2 {
			parts = append(parts, "between: ["+operand(field, t.Between[0])+", "+operand(field, t.Between[1])+"]")
		}
		for _, list := range []struct {
			word   string
			values []any
		}{{"in", t.In}, {"notIn", t.NotIn}} {
			if len(list.values) == 0 {
				continue
			}
			parts = append(parts, list.word+": [")
			for i, value := range list.values {
				if i > 0 {
					parts[len(parts)-1] += ", "
				}
				parts[len(parts)-1] += literal(field, value)
			}
			parts[len(parts)-1] += "]"
		}
		if t.IsNull != nil {
			parts = append(parts, "isNull: "+strconv.FormatBool(*t.IsNull))
		}
		return objectLiteral(parts)
	}
	var condition func(c *ir.CheckCondition) string
	condition = func(c *ir.CheckCondition) string {
		var parts []string
		for _, field := range c.CheckFieldNames() {
			parts = append(parts, propertyName(field)+": "+test(field, c.Fields[field]))
		}
		for _, group := range []struct {
			word       string
			conditions []*ir.CheckCondition
		}{{ir.CheckAllOf, c.AllOf}, {ir.CheckAnyOf, c.AnyOf}} {
			if len(group.conditions) == 0 {
				continue
			}
			list := ""
			for i, part := range group.conditions {
				if i > 0 {
					list += ", "
				}
				list += condition(part)
			}
			parts = append(parts, group.word+": ["+list+"]")
		}
		if lists := c.HasValue.Lists(); len(lists) > 0 {
			words := make([]string, len(lists))
			for i, list := range lists {
				words[i] = list.Word + ": " + stringListLiteral(list.Fields)
			}
			parts = append(parts, ir.CheckHasValue+": "+objectLiteral(words))
		}
		return objectLiteral(parts)
	}
	parts := []string{"name: " + quote(check.Name)}
	if check.When != nil {
		parts = append(parts, "when: "+condition(check.When))
	}
	return objectLiteral(append(parts, "require: "+condition(check.Require), "message: "+quote(check.Message)))
}
