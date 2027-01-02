package verify

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/loader/graphops"
	ir "github.com/parable-work/superschematic/ir"
)

// GraphOperationsMessage words a refusal of set's own form.
func GraphOperationsMessage(set *ir.OperationSet, problem OperationsProblem) string {
	switch problem {
	case OperationsMember:
		typeName := ""
		if set.GraphOperations != nil {
			typeName = set.GraphOperations.Type
		}
		return fmt.Sprintf("%s: a @graphOperations class has no members: the loader adds one operation for each operation of %s's version graph the set serves, and the generated server runs it; an operation that needs code of the project's own is a method of another class, which calls the graph's facade", set.Name, typeName)
	case OperationsAuthenticated:
		return fmt.Sprintf("%s: a @graphOperations class does not extend Authenticated: write @auth on the class", set.Name)
	case OperationsEncrypted:
		return fmt.Sprintf("%s: a @graphOperations class is not Encrypted: its routes' bodies are the graph's edits, which the generated handlers read as plain JSON", set.Name)
	}
	return ""
}

// CheckGraphOperations runs the checks of the API's @graphOperations sets
// alone (checkGraphOperations), which Run runs among the rest. The loader
// runs it before it fills the sets (graphops.Expand), which it runs before
// Run, so the operations it adds meet every check an authored operation
// meets; when it fails, the pass runs over the sets as written and
// reports its findings among the rest.
func CheckGraphOperations(schema *ir.Schema, in Input) *Result {
	r := newResult(in)
	checkGraphOperations(schema, in, r)
	return r
}

// checkGraphOperations validates the API's @graphOperations sets (D138),
// before the loader fills them: each set's own form and options; the
// API's database (in.Database) and the root the set names; one set per
// root; and the names, routes and MCP handles the expansion adds.
// Everything the expansion relies on is checked here. Run runs it again
// after the expansion, which it does not refuse: an operation the
// expansion added is the set's own, and a name whose definition it added
// is its own.
func checkGraphOperations(schema *ir.Schema, in Input, r *Result) {
	var sets []*ir.OperationSet
	for _, set := range schema.OperationSets {
		if set.IsGraphOperations() {
			sets = append(sets, set)
		}
	}
	if len(sets) == 0 {
		return
	}
	if schema.Kind != ir.SchemaKindAPI {
		for _, set := range sets {
			r.errorOn(set.Name, "", "%s: @graphOperations is only allowed in an API schema (this schema has kind %s)", set.Name, schema.Kind)
		}
		return
	}
	var formed []*ir.OperationSet
	for _, set := range sets {
		failed := len(r.Errors)
		checkOperationClass(set, GraphOperationsMessage, func(op *ir.FieldDef) bool {
			return op.GraphOperation != nil
		}, r)
		checkPublicOperationSet(set, r)
		checkGraphOperationsOptions(set, r)
		if len(r.Errors) == failed {
			formed = append(formed, set)
		}
	}
	if len(formed) == 0 {
		return
	}
	db, ok := apiDatabase(schema, formed, "@graphOperations", "version graph", func(set *ir.OperationSet) (string, string) {
		return set.Name, set.GraphOperations.Type
	}, r)
	if !ok {
		return
	}
	reg := in.registry()
	served := map[string]*ir.OperationSet{}
	var planned []operationPlan
	for _, set := range formed {
		typeName := set.GraphOperations.Type
		if !importedFromDatabase(schema, db, set.Name, "@graphOperations", typeName, tableImport, r) {
			continue
		}
		if in.Database == nil {
			// The loader reads the database for an API with such a set;
			// without it, the root cannot be checked.
			continue
		}
		if !graphOperationsRoot(set, in.Database, r) {
			continue
		}
		if other := served[typeName]; other != nil {
			r.errorOn(set.Name, "", "%s: @graphOperations names %s, which %s names too: an API serves a root's graph from one set", set.Name, typeName, other.Name)
			continue
		}
		served[typeName] = set
		plan, err := graphops.PlanSet(set, in.Database, reg)
		if err != nil {
			r.errorOn(set.Name, "", "%s: @graphOperations(%s): %v", set.Name, typeName, strings.TrimPrefix(err.Error(), "graphops: "+set.Name+": "))
			continue
		}
		if slices.Contains(set.GraphOperations.Operations, ir.GraphOpArrange) && !graphops.Offers(plan.Members, ir.GraphOpArrange) {
			r.errorOn(set.Name, "", "%s: @graphOperations(%s) lists arrange, which places the rows of a kind whose order is a string key, and no member of %s's graph has one: take arrange off the list, or order a member by a string field (D137)", set.Name, typeName, typeName)
			continue
		}
		planned = append(planned, operationPlan{set: set, decorator: "@graphOperations(" + typeName + ")", Plan: plan.Expansion()})
	}
	checkOrderedOperations(schema, planned, ir.OriginGraphOperations, (*ir.OperationSet).IsGraphOperations, r)
}

// checkGraphOperationsOptions refuses what a set's options cannot say: an
// operation that is none of a graph's, one listed twice, a permission
// list for an operation the set does not serve or an empty one, a row
// rule that names a member other than createdBy, and an override
// permission with no row rule to lift.
func checkGraphOperationsOptions(set *ir.OperationSet, r *Result) {
	cfg := set.GraphOperations
	known := strings.Join(ir.GraphOperationNames, ", ")
	seen := map[string]bool{}
	for _, name := range cfg.Operations {
		switch {
		case !slices.Contains(ir.GraphOperationNames, name):
			r.errorOn(set.Name, "", "%s: @graphOperations lists the operation %q, which is none of a version graph's: its operations are %s", set.Name, name, known)
		case seen[name]:
			r.errorOn(set.Name, "", "%s: @graphOperations lists the operation %s twice", set.Name, name)
		}
		seen[name] = true
	}
	operations := slices.Sorted(maps.Keys(cfg.Permissions))
	for _, name := range operations {
		switch {
		case !slices.Contains(ir.GraphOperationNames, name):
			r.errorOn(set.Name, "", "%s: @graphOperations names permissions for %q, which is none of a version graph's operations: they are %s", set.Name, name, known)
		case !cfg.Serves(name):
			r.errorOn(set.Name, "", "%s: @graphOperations names permissions for %s, which the set does not serve: its operations lists %s", set.Name, name, strings.Join(cfg.Operations, ", "))
		case len(cfg.Permissions[name]) == 0 || slices.Contains(cfg.Permissions[name], ""):
			r.errorOn(set.Name, "", "%s: @graphOperations names no permission for %s: permissions.%s lists the permissions the operation needs, at least one", set.Name, name, name)
		case set.Public:
			r.errorOn(set.Name, "", "%s: @graphOperations names permissions for %s, and @publicRoute on the class opens every route it serves: a public route needs no caller", set.Name, name)
		}
	}
	if len(cfg.By) > 1 || (len(cfg.By) == 1 && cfg.By[0] != ir.GraphOperationsByCreatedBy) {
		r.errorOn(set.Name, "", "%s: @graphOperations by is [%q] for now, the ref's creator, and this names %s: the operations that write a change set are kept to the caller who branched it", set.Name, ir.GraphOperationsByCreatedBy, strings.Join(cfg.By, ", "))
	}
	if cfg.OverridePermission != "" && len(cfg.By) == 0 {
		r.errorOn(set.Name, "", "%s: @graphOperations overridePermission lifts a row rule, and the set has none: name the ref's creator in by, by: [%q]", set.Name, ir.GraphOperationsByCreatedBy)
	}
	if len(cfg.By) > 0 && set.Public {
		r.errorOn(set.Name, "", "%s: @graphOperations by keeps a change set to the caller who branched it, and @publicRoute on the class admits a request with no caller", set.Name)
	}
}

// graphOperationsRoot reports whether the type set names is the root of a
// version graph of db whose routes can address it: a table marked
// @versionGraph, keyed by one field that no route's other path parameter
// is named as, none of whose members' rows a tree holds under a member of
// its own. It refuses the set when it is not.
func graphOperationsRoot(set *ir.OperationSet, db *ir.Schema, r *Result) bool {
	typeName := set.GraphOperations.Type
	td := db.Types[typeName]
	switch {
	case td == nil:
		r.errorOn(set.Name, "", "%s: @graphOperations names %s, which %s does not declare", set.Name, typeName, db.Name)
		return false
	case td.Role != ir.RoleDBTable || td.JsonField:
		r.errorOn(set.Name, "", "%s: @graphOperations names %s, which is not a table of %s: a set serves the root of a version graph, a table marked @versionGraph (D138)", set.Name, typeName, db.Name)
		return false
	case td.VersionGraph == nil && td.GraphMember != nil:
		r.errorOn(set.Name, "", "%s: @graphOperations names %s, a member of %s's version graph, not its root: name %s, the table marked @versionGraph (D138)", set.Name, typeName, td.GraphMember.Graph, td.GraphMember.Graph)
		return false
	case td.VersionGraph == nil:
		r.errorOn(set.Name, "", "%s: @graphOperations names %s, a table of %s that is no version graph's root; a set serves a table marked @versionGraph (D138)", set.Name, typeName, db.Name)
		return false
	}
	var keys []string
	for _, fd := range td.Fields {
		if fd.Key {
			keys = append(keys, fd.Name)
		}
	}
	switch {
	case len(keys) == 0:
		r.errorOn(set.Name, "", "%s: @graphOperations names %s, which has no @key field: its operations' routes address a root by its key", set.Name, typeName)
		return false
	case len(keys) > 1:
		r.errorOn(set.Name, "", "%s: @graphOperations names %s, whose key is %d fields (%s): its operations' routes address a root by one", set.Name, typeName, len(keys), strings.Join(keys, ", "))
		return false
	case slices.Contains(graphops.PathParams, keys[0]):
		r.errorOn(set.Name, "", "%s: @graphOperations names %s, whose key field is named %s, as a path parameter of its routes is (%s): serve the graph from code of the project's own, or rename the key", set.Name, typeName, keys[0], strings.Join(graphops.PathParams, ", "))
		return false
	}
	ok := true
	for _, member := range db.Types {
		if member.GraphMember == nil || member.GraphMember.Graph != typeName {
			continue
		}
		if tree := graphops.TreeMember(member.Name); slices.Contains(graphops.TreeMembers, tree) {
			r.errorOn(set.Name, "", "%s: @graphOperations names %s, whose member %s a tree would hold under %s, the member that holds a tree's %s: rename the member type, or serve the graph from code of the project's own", set.Name, typeName, member.Name, tree, tree)
			ok = false
		}
	}
	return ok
}
