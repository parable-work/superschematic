package verify

import (
	"github.com/parable-work/superschematic/internal/generator/codegen"
	ir "github.com/parable-work/superschematic/ir"
)

// checkVariants holds the schema's variant unions (D149), each a
// discriminated-union field type whose member a sibling field names: the
// union's own arms (ir.UnionDef.ValidateVariant), each a member that is
// an object type of the schema; each field of one (codegen.ResolveVariant:
// a single value with no default, beside a string or enum sibling whose
// enum has every arm's value); and no other use of one, as a list or map
// element, an operation's result or an argument, where no sibling names
// the member. Dependency variant unions referenced by a dependent schema
// are read from in.ExternalUnions (and in.Database / in.DependencySchemas)
// so broken dependent fields and operations fail at load time.
func checkVariants(schema *ir.Schema, in Input, r *Result) {
	for _, name := range sortedTypeNames(schema.Unions) {
		u := schema.Unions[name]
		if !u.IsVariant() && len(u.Arms) == 0 {
			continue
		}
		if err := u.ValidateVariant(); err != nil {
			r.errorf("", "%v (D149)", err)
			continue
		}
		for _, member := range u.Types {
			if td := schema.Types[member]; td == nil || isTable(td) {
				r.errorOn(u.Name, "", "union %s's member %s is an object type of this schema stored in its field, not a table (D149)", u.Name, member)
			}
		}
	}
	union := func(name string) *ir.UnionDef {
		if def := schema.Unions[name]; def != nil {
			return def
		}
		if def := in.ExternalUnions[name]; def != nil {
			return def
		}
		if in.Database != nil && in.Database.Unions[name] != nil {
			return in.Database.Unions[name]
		}
		for _, depName := range sortedTypeNames(in.DependencySchemas) {
			if dep := in.DependencySchemas[depName]; dep != nil && dep.Unions[name] != nil {
				return dep.Unions[name]
			}
		}
		return nil
	}
	enum := func(name string) *ir.EnumDef {
		if def := schema.Enums[name]; def != nil {
			return def
		}
		if def := in.ExternalEnums[name]; def != nil {
			return def
		}
		if in.Database != nil && in.Database.Enums[name] != nil {
			return in.Database.Enums[name]
		}
		for _, depName := range sortedTypeNames(in.DependencySchemas) {
			if dep := in.DependencySchemas[depName]; dep != nil && dep.Enums[name] != nil {
				return dep.Enums[name]
			}
		}
		return nil
	}
	for _, defs := range []map[string]*ir.TypeDef{schema.Types, schema.Inputs} {
		for _, name := range sortedTypeNames(defs) {
			td := defs[name]
			for _, field := range td.Fields {
				if _, err := codegen.ResolveVariant(td, field, union, enum); err != nil {
					r.typeError(td, "%v", err)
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
			if u := union(op.TypeRef.Name); u.IsVariant() {
				r.errorOn(set.Name+"."+op.Name, "", "%s.%s: answers the variant union %s, whose member a sibling field names; answer a type that holds it beside %s (D149)", set.Name, op.Name, u.Name, u.By)
			}
			for _, arg := range op.Arguments {
				if arg == nil {
					continue
				}
				if u := union(arg.TypeRef.Name); u.IsVariant() {
					r.errorOn(set.Name+"."+op.Name, "", "%s.%s: argument %s is of the variant union %s, whose member a sibling field names; take an input type that holds it beside %s (D149)", set.Name, op.Name, arg.Name, u.Name, u.By)
				}
			}
		}
	}
}
