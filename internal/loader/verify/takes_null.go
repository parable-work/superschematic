package verify

import (
	"slices"

	ir "github.com/parable-work/superschematic/ir"
)

// markNulls sets [ir.FieldDef.TakesNull] on the members of each update's
// and each restore's body whose column may be null: null clears the column,
// and a member left out leaves it as it is. A member whose column may not
// be null is not marked, since a null there is refused.
//
// A class that an operation also answers is not marked, at any depth of the
// answer: its type would hold an answer's member as three states, which
// every reader of the answer would have to take apart. An update whose SDKs
// are to clear a column has a class of its own. A create's body may be the
// same class as an update's, since a create reads a null as it reads a
// member left out.
func markNulls(schema *ir.Schema, db *tableDatabase, ops []*ir.FieldDef) {
	answered := answeredTypes(schema)
	for _, op := range ops {
		to := op.TableOperation
		if !to.TakesPatch() {
			continue
		}
		for _, arg := range op.Arguments {
			if arg.Name != to.Input || answered[arg.TypeRef.Name] {
				continue
			}
			body := schema.Types[arg.TypeRef.Name]
			if body == nil {
				body = schema.Inputs[arg.TypeRef.Name]
			}
			table := db.tables[to.Type]
			if body == nil || table == nil {
				continue
			}
			view := &tableView{view: body, model: table}
			// A class shares the fields of one it extends, which may be
			// another operation's.
			body.Fields = slices.Clone(body.Fields)
			for i, f := range body.Fields {
				if column := view.column(f.Name); column != nil && !column.Required && !f.Required && !f.TakesNull {
					marked := *f
					marked.TakesNull = true
					body.Fields[i] = &marked
				}
			}
		}
	}
}

// answeredTypes are the types the schema's operations answer, with each one
// a field or a union of those holds.
func answeredTypes(schema *ir.Schema) map[string]bool {
	out := map[string]bool{}
	var reach func(name string)
	reach = func(name string) {
		if name == "" || out[name] {
			return
		}
		out[name] = true
		td := schema.Types[name]
		if td == nil {
			td = schema.Inputs[name]
		}
		if td != nil {
			for _, f := range td.Fields {
				reach(f.TypeRef.Name)
			}
		}
		if union := schema.Unions[name]; union != nil {
			for _, member := range union.Types {
				reach(member)
			}
		}
	}
	for _, set := range schema.OperationSets {
		if set == nil {
			continue
		}
		for _, op := range set.Operations {
			if op != nil {
				reach(op.TypeRef.Name)
			}
		}
	}
	return out
}
