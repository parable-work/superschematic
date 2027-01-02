package verify

import (
	"maps"
	"slices"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
)

// checkEnumRules checks the Validate rules of each field and argument whose
// type is an enum, and each in, in every form: in names members of the
// value's enum, the field's default is one of them, and an enum takes no
// other rule. A length or a pattern on an enum would hold in the validators
// and not in the database, whose check is the enum's members.
func checkEnumRules(schema *ir.Schema, in Input, r *Result) {
	check := func(file, path, subject string, ref ir.TypeRef, rules ir.ValueRules, def *string, inJSON bool) {
		enum := schema.Enums[ref.Name]
		if enum == nil {
			enum = in.ExternalEnums[ref.Name]
		}
		if enum != nil {
			if others := slices.DeleteFunc(rules.Names(), func(name string) bool {
				return name == "in" || name == "listMin" || name == "listMax"
			}); len(others) > 0 {
				r.errorOn(path, file, "%s: Validate's %s does not bound an enum; name the members the value may hold: Validate<%s, { in: [...] }>", subject, strings.Join(others, " and "), enum.Name)
			}
		}
		if !rules.HasIn() {
			return
		}
		switch {
		case inJSON:
			r.errorOn(path, file, "%s: Validate's in names members of an enum, and the value is JSON (JsonField), which no check of the column holds to them; drop JsonField", subject)
			return
		case enum == nil && importsSymbol(schema, ref.Name):
			r.errorOn(path, file, "%s: Validate's in names members of %s, which %s imports and the build does not read as an enum; a dependency's enum is read from a TypeScript schema alone, so in a JSON or YAML schema file type the value by an enum of %s", subject, ref.Name, schema.Name, schema.Name)
			return
		case enum == nil:
			r.errorOn(path, file, "%s: Validate's in names members of an enum, and the value is %s; a fixed set of words is an enum, and a set of numbers is a @check with in", subject, typeLabel(ref))
			return
		}
		for _, value := range rules.ValidateIn {
			if enum.MemberSerializedAs(value) == nil {
				r.errorOn(path, file, "%s: Validate's in names %q, which is no member of %s; a member is one of %s", subject, value, enum.Name, memberValues(enum))
			}
		}
		if def != nil && enum.MemberSerializedAs(*def) != nil && !slices.Contains(rules.ValidateIn, *def) {
			r.errorOn(path, file, "%s: its default is %q, which its in leaves out; the default is one of %s", subject, *def, strings.Join(quotedValues(rules.ValidateIn), ", "))
		}
	}
	argument := func(file, owner string, arg *ir.ArgumentDef) {
		if arg != nil {
			check(file, owner+"."+arg.Name, owner+" argument "+arg.Name, arg.TypeRef, arg.ValueRules, arg.Default, false)
		}
	}
	for _, types := range []map[string]*ir.TypeDef{schema.Types, schema.Inputs} {
		for _, name := range slices.Sorted(maps.Keys(types)) {
			td := types[name]
			if td == nil {
				continue
			}
			for _, fd := range td.Fields {
				if fd == nil || fd.InheritedFrom != "" && fd.InheritedFrom != td.Name && types[fd.InheritedFrom] != nil {
					continue
				}
				check(td.Owner, td.Name+"."+fd.Name, td.Name+"."+fd.Name, fd.TypeRef, fd.ValueRules, fd.Default, fd.JsonField)
				for _, arg := range fd.Arguments {
					argument(td.Owner, td.Name+"."+fd.Name, arg)
				}
			}
		}
	}
	for _, set := range schema.OperationSets {
		if set == nil {
			continue
		}
		for _, op := range set.Operations {
			if op == nil {
				continue
			}
			for _, arg := range op.Arguments {
				argument("", set.Name+"."+op.Name, arg)
			}
		}
	}
}

// quotedValues are values in double quotes.
func quotedValues(values []string) []string {
	out := make([]string, len(values))
	for i, value := range values {
		out[i] = `"` + value + `"`
	}
	return out
}
