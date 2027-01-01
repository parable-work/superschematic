package verify

import (
	ir "github.com/parable-work/superschematic/ir"
)

// nameRule is how checkNames says what a name may be.
const nameRule = "a name is ASCII letters, digits and underscores, not starting with a digit, which every language the generators write holds as an identifier"

// checkNames holds the names a schema declares, which the generators write
// as identifiers of every target language (a Go type and its fields, a
// TypeScript enum member, a Rust variant, a Python class, an operation's
// method and its parameters), to fieldName's grammar (#1223): letters,
// digits and underscores, not starting with a digit. No escaping keeps a
// quote or a space in an identifier, and the TypeScript reader takes a
// quoted property or enum member name ("we\"ird") as the JSON and YAML
// forms take any string, so the rule is held here, where every form
// passes. The names checked are those of the types and inputs and their
// fields, the enums and their members, the unions, the operation sets,
// their operations and the operations' arguments, the jobs, the workers,
// the derivers and the apps. A scalar's name is the catalog's, qualified
// with its namespace, and is not checked here.
func checkNames(schema *ir.Schema, r *Result) {
	check := func(owner, path, what, name string) {
		if !fieldName.MatchString(name) {
			r.errorOn(path, owner, "%s %q: %s", what, name, nameRule)
		}
	}
	types := func(defs map[string]*ir.TypeDef, what string) {
		for _, key := range sortedTypeNames(defs) {
			td := defs[key]
			if td == nil {
				continue
			}
			check(td.Owner, td.Name, what, td.Name)
			if key != td.Name {
				check(td.Owner, td.Name, what, key)
			}
			for _, fd := range td.Fields {
				if fd != nil {
					check(td.Owner, td.Name+"."+fd.Name, what+" "+td.Name+": field", fd.Name)
				}
			}
		}
	}
	types(schema.Types, "type")
	types(schema.Inputs, "input")
	for _, key := range sortedTypeNames(schema.Enums) {
		e := schema.Enums[key]
		if e == nil {
			continue
		}
		check(e.Owner, e.Name, "enum", e.Name)
		for _, v := range e.Values {
			check(e.Owner, e.Name+"."+v.Name, "enum "+e.Name+": member", v.Name)
		}
	}
	for _, key := range sortedTypeNames(schema.Unions) {
		if u := schema.Unions[key]; u != nil {
			check("", u.Name, "union", u.Name)
		}
	}
	for _, set := range schema.OperationSets {
		if set == nil {
			continue
		}
		check("", set.Name, "operation set", set.Name)
		for _, op := range set.Operations {
			if op == nil {
				continue
			}
			check("", set.Name+"."+op.Name, "operation set "+set.Name+": operation", op.Name)
			for _, arg := range op.Arguments {
				if arg != nil {
					check("", set.Name+"."+op.Name+"."+arg.Name, "operation "+set.Name+"."+op.Name+": argument", arg.Name)
				}
			}
		}
	}
	for _, job := range schema.Jobs {
		if job != nil {
			check("", job.Name, "job", job.Name)
		}
	}
	for _, worker := range schema.Workers {
		if worker != nil {
			check("", worker.Name, "worker", worker.Name)
		}
	}
	for _, deriver := range schema.Derivers {
		if deriver != nil {
			check("", deriver.Name, "deriver", deriver.Name)
		}
	}
	for _, app := range schema.Apps {
		if app != nil {
			check("", app.Name, "app", app.Name)
		}
	}
}
