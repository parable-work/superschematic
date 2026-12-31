package typegen

import (
	"strconv"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	ir "github.com/parable-work/superschematic/ir"
)

// setChecks gives each type its @check declarations and the fields they
// read. types are the module's types converted from from, index-aligned.
func setChecks(types []TypeInfo, from []codegen.TypeInfo, all []TypeInfo) error {
	for i := range types {
		for _, check := range from[i].Checks {
			declaration, err := codegen.CheckJSON(check, nil, false)
			if err != nil {
				return err
			}
			literal := strconv.Quote(declaration)
			if strconv.CanBackquote(declaration) {
				literal = "`" + declaration + "`"
			}
			types[i].Checks = append(types[i].Checks, literal)
		}
		for _, read := range from[i].CheckReads {
			for _, field := range types[i].Fields {
				if field.Name == read.Field.Name {
					types[i].CheckedFields = append(types[i].CheckedFields, checkedField(field, read.RelatedKey, all))
				}
			}
		}
	}
	return nil
}

// checkedField is how checkedValue reads a field: whether it is there, as
// the type would write it (a value omitempty leaves out is not), and its
// value. A to-one relation holds the related row, and its value is the id
// the table keeps, the row's field relatedKey.
func checkedField(field FieldInfo, relatedKey string, all []TypeInfo) CheckedField {
	ref := "t." + field.GoName
	out := CheckedField{Name: field.Name, Value: ref}
	if field.UsesWrapper {
		out.Present, out.Null, out.Value = ref+".IsSet()", ref+".IsNull()", ref+".Value"
		return out
	}
	present, value, pointer := goPresence(field, ref)
	out.Value = value
	if relatedKey != "" {
		for _, related := range all {
			if related.Name != field.Type {
				continue
			}
			for _, key := range related.Fields {
				if key.Name == relatedKey {
					held, id, _ := goPresence(key, ref+"."+key.GoName)
					if held != "" && pointer {
						present += " && " + held
					} else if held != "" {
						present = held
					}
					out.Value = id
				}
			}
		}
	}
	out.Present = present
	return out
}

// goPresence returns the condition under which a Go field holds a value,
// empty when it always does, the value, and whether the field is a pointer.
func goPresence(field FieldInfo, ref string) (present, value string, pointer bool) {
	goType := field.GoType
	switch {
	case strings.HasPrefix(goType, "*"):
		return ref + " != nil", "*" + ref, true
	case strings.HasPrefix(goType, "[]"), strings.HasPrefix(goType, "map["), field.IsUnion, field.IsArray, field.IsMap:
		return ref + " != nil", ref, false
	case field.Required && !field.OmitsUnsetEnum, field.HasDefault && !field.OmitsUnsetEnum:
		// An optional value with a default that is zero reads back as zero.
		return "", ref, false
	}
	// omitempty leaves the zero value out, as does omitzero for an enum.
	switch field.Type {
	case codegen.PrimitiveNumber:
		return ref + " != 0", ref, false
	case codegen.PrimitiveBoolean:
		return ref, ref, false
	case codegen.PrimitiveString:
		return ref + ` != ""`, ref, false
	}
	if field.ScalarInfo == nil || field.ScalarInfo.Primitive == ir.LanguageString {
		return ref + ` != ""`, ref, false
	}
	return "", ref, false
}
