package verify

import (
	"fmt"

	"github.com/parable-work/superschematic/internal/loader/accessgrantsops"
	ir "github.com/parable-work/superschematic/ir"
)

// AccessGrantsOperationsMessage words a refusal of set's own form.
func AccessGrantsOperationsMessage(set *ir.OperationSet, problem OperationsProblem) string {
	switch problem {
	case OperationsMember:
		return fmt.Sprintf("%s: an @accessGrantsOperations class has no members: the loader adds the route of the active grants, and the generated server runs it; an operation that needs code of the project's own is a method of another class, which calls activeGrants", set.Name)
	case OperationsAuthenticated:
		return fmt.Sprintf("%s: an @accessGrantsOperations class does not extend Authenticated: its route needs a caller already, and @auth on the class says the same", set.Name)
	case OperationsEncrypted:
		return fmt.Sprintf("%s: an @accessGrantsOperations class is not Encrypted: its route takes no body", set.Name)
	}
	return ""
}

// CheckAccessGrantsOperations runs the checks of the API's
// @accessGrantsOperations set alone (checkAccessGrantsOperations), which
// Run runs among the rest. The loader runs it before it fills the set
// (accessgrantsops.Expand), which it runs before Run, so the operation it
// adds meets every check an authored operation meets.
func CheckAccessGrantsOperations(schema *ir.Schema, in Input) *Result {
	r := newResult(in)
	checkAccessGrantsOperations(schema, in, r)
	return r
}

// checkAccessGrantsOperations validates the API's @accessGrantsOperations
// set (#735), before the loader fills it: the set's own form and options,
// one set per API, the API's database (in.Database), which declares the
// @accessGrants table, and the names, route and MCP handle the expansion
// adds. Run runs it again after the expansion, which it does not refuse:
// the operation the expansion added is the set's own, and a name whose
// definition it added is its own.
func checkAccessGrantsOperations(schema *ir.Schema, in Input, r *Result) {
	var sets []*ir.OperationSet
	for _, set := range schema.OperationSets {
		if set.IsAccessGrantsOperations() {
			sets = append(sets, set)
		}
	}
	if len(sets) == 0 {
		return
	}
	if schema.Kind != ir.SchemaKindAPI {
		for _, set := range sets {
			r.errorOn(set.Name, "", "%s: @accessGrantsOperations is only allowed in an API schema (this schema has kind %s)", set.Name, schema.Kind)
		}
		return
	}
	for _, set := range sets[1:] {
		r.errorOn(set.Name, "", "%s: @accessGrantsOperations appears on %s too: an API lists its active grants from one set, at /api/%s", set.Name, sets[0].Name, ir.AccessGrantsActivePath)
	}
	set := sets[0]
	failed := len(r.Errors)
	checkOperationClass(set, AccessGrantsOperationsMessage, func(op *ir.FieldDef) bool {
		return op.AccessGrantsOperation != nil
	}, r)
	if set.Public {
		r.errorOn(set.Name, "", "%s: @publicRoute on an @accessGrantsOperations class would list the active grants to anyone: its route needs a caller, the holder of %s, a target's owner or a grant's holder", set.Name, set.AccessGrantsOperations.AdminPermission())
	}
	if permission := set.AccessGrantsOperations.Permission; permission != "" && !identityPermission.MatchString(permission) {
		r.errorOn(set.Name, "", "%s: @accessGrantsOperations names the permission %q, which is no permission name: dotted words of letters, digits, _ and -, as access.admin is", set.Name, permission)
	}
	if len(r.Errors) > failed {
		return
	}
	db, _, ok := schema.Database()
	if !ok {
		r.errorOn(set.Name, "", "%s: @accessGrantsOperations lists the grants of the API's database, and %s connects to none: set its authDb, or give it one DB dependency, the DB service that declares the @accessGrants table", set.Name, schema.Name)
		return
	}
	if in.Database == nil {
		// The loader reads the database for an API with such a set;
		// without it, the table cannot be checked.
		return
	}
	if in.Database.AccessGrantsTable() == nil {
		r.errorOn(set.Name, "", "%s: @accessGrantsOperations lists the grants of %s, which declares no @accessGrants table (D156): mark the class whose rows are the grants @accessGrants()", set.Name, db)
		return
	}
	plan, err := accessgrantsops.PlanSet(set, in.Database, in.registry())
	if err != nil {
		r.errorOn(set.Name, "", "%s: @accessGrantsOperations: %v", set.Name, err)
		return
	}
	planned := []operationPlan{{set: set, decorator: "@accessGrantsOperations", Plan: plan.Expansion()}}
	checkOrderedOperations(schema, planned, ir.OriginAccessGrantsOperations, (*ir.OperationSet).IsAccessGrantsOperations, r)
}
