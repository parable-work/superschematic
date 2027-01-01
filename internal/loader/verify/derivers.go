package verify

import (
	"strings"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/tsutil"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// checkDerivers checks an API service's derivers (D74, D146) in every form:
// only an API declares one, each has a name no other deriver, worker, job,
// type or operation set of the schema takes and whose member of the generated
// Derivers no other deriver's takes, each deriver's arguments are what
// @deriver takes (registry.CheckDeriver), the API connects to one database
// (its authDb or its one DB dependency), and when in.Database is loaded,
// each deriver names tables of that database implementing Derived (or, with
// no explicit schemas list, that database has at least one Derived table).
func checkDerivers(schema *ir.Schema, in Input, r *Result) {
	if len(schema.Derivers) == 0 {
		return
	}
	if schema.Kind != ir.SchemaKindAPI {
		r.errorf("", "schema %s is a %s service and declares derivers; only an API service declares one", schema.Name, schema.Kind)
		return
	}
	sets := map[string]bool{}
	for _, set := range schema.OperationSets {
		if set != nil {
			sets[set.Name] = true
		}
	}
	seen := map[string]bool{}
	members := map[string]string{}
	var formed []*ir.Deriver
	for _, deriver := range schema.Derivers {
		if deriver == nil {
			continue
		}
		if err := registry.CheckDeriver(deriver); err != nil {
			r.errorOn(deriver.Name, "", "deriver %s: %v", deriver.Name, err)
			continue
		}
		switch {
		case seen[deriver.Name]:
			r.errorOn(deriver.Name, "", "deriver %s is declared twice", deriver.Name)
			continue
		case schema.Types[deriver.Name] != nil:
			r.errorOn(deriver.Name, "", "deriver %s takes the name of a type of the schema; a deriver's class is no type, so give one of them another name", deriver.Name)
		case sets[deriver.Name]:
			r.errorOn(deriver.Name, "", "deriver %s takes the name of an operation set of the schema; give one of them another name", deriver.Name)
		case schema.Job(deriver.Name) != nil:
			r.errorOn(deriver.Name, "", "deriver %s takes the name of a job of the schema, and both would be the deployable %s; give one of them another name", deriver.Name, ir.DeriverDeployableName(schema.Name, deriver.Name))
		case schema.Worker(deriver.Name) != nil:
			r.errorOn(deriver.Name, "", "deriver %s takes the name of a worker of the schema, and both would be the deployable %s; give one of them another name", deriver.Name, ir.DeriverDeployableName(schema.Name, deriver.Name))
		}
		seen[deriver.Name] = true
		formed = append(formed, deriver)
		member := tsutil.ToCamelCase(deriver.Name)
		if other, clash := members[member]; clash {
			r.errorOn(deriver.Name, "", "derivers %s and %s are both the member %s of the API's Derivers; give one of them another name", other, deriver.Name, member)
			continue
		}
		members[member] = deriver.Name
	}
	if len(formed) == 0 {
		return
	}
	db, _, ok := schema.Database()
	if !ok {
		deps := 0
		for _, dep := range schema.Dependencies {
			if dep.Kind == ir.SchemaKindDB {
				deps++
			}
		}
		for _, deriver := range formed {
			if deps > 1 {
				r.errorOn(deriver.Name, "", "deriver %s of %s fills the Derived fields of tables of its database, and %s names %d DB dependencies and no authDb: set its authDb to the DB service whose tables implement Derived (D146)", deriver.Name, schema.Name, schema.Name, deps)
				continue
			}
			r.errorOn(deriver.Name, "", "deriver %s of %s fills the Derived fields of tables of its database, and %s connects to no database: set its authDb, or give it one DB dependency, the DB service whose tables implement Derived (D146)", deriver.Name, schema.Name, schema.Name)
		}
		return
	}
	if in.Database == nil {
		return
	}
	derivedTypes := codegen.DerivedTableTypes(in.Database)
	byName := make(map[string]*ir.TypeDef, len(derivedTypes))
	derived := make([]string, len(derivedTypes))
	for i, td := range derivedTypes {
		byName[td.Name] = td
		derived[i] = td.Name
	}
	declared := "none"
	if len(derived) > 0 {
		declared = strings.Join(derived, ", ")
	}
	for _, deriver := range formed {
		if len(deriver.Schemas) == 0 {
			if len(derived) == 0 {
				r.errorOn(deriver.Name, "", "deriver %s of %s fills the derived fields of %s, and no table of %s implements Derived; implement Derived on a table, or remove the deriver (D146)", deriver.Name, schema.Name, db, db)
			}
			continue
		}
		for _, name := range deriver.Schemas {
			if byName[name] == nil {
				r.errorOn(deriver.Name, "", "deriver %s of %s fills the derived fields of %s, which is no table of %s that implements Derived (its tables that do: %s) (D146)", deriver.Name, schema.Name, name, db, declared)
			}
		}
	}
}
