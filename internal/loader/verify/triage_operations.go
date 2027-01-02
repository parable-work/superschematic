package verify

import (
	"fmt"
	"strings"

	"github.com/parable-work/superschematic/internal/loader/triageops"
	ir "github.com/parable-work/superschematic/ir"
)

// TriageOperationsMessage words a refusal of set's own form.
func TriageOperationsMessage(set *ir.OperationSet, problem OperationsProblem) string {
	switch problem {
	case OperationsMember:
		return fmt.Sprintf("%s: a @triageOperations class has no members: the loader adds the operations of the inbound path's triage, and the generated server runs them; an operation that needs code of the project's own is a method of another class, which calls the inbound path", set.Name)
	case OperationsAuthenticated:
		return fmt.Sprintf("%s: a @triageOperations class does not extend Authenticated: write @auth on the class", set.Name)
	case OperationsEncrypted:
		return fmt.Sprintf("%s: a @triageOperations class is not Encrypted: its routes' bodies are a settle's party and trust, which the generated handlers read as plain JSON", set.Name)
	}
	return ""
}

// CheckTriageOperations runs the checks of the API's @triageOperations
// set alone (checkTriageOperations), which Run runs among the rest. The
// loader runs it before it fills the set (triageops.Expand), which it runs
// before Run, so the operations it adds meet every check an authored
// operation meets.
func CheckTriageOperations(schema *ir.Schema, in Input) *Result {
	r := newResult(in)
	checkTriageOperations(schema, in, r)
	return r
}

// checkTriageOperations validates the API's @triageOperations set (#746),
// before the loader fills it: the set's own form and options, one set per
// API, the API's database (in.Database), which declares the conversations
// and the party table the set names, the type refersTo names, and the
// names, routes and MCP handles the expansion adds. Run runs it again after
// the expansion, which it does not refuse: an operation the expansion added
// is the set's own, and a name whose definition it added is its own.
func checkTriageOperations(schema *ir.Schema, in Input, r *Result) {
	var sets []*ir.OperationSet
	for _, set := range schema.OperationSets {
		if set.IsTriageOperations() {
			sets = append(sets, set)
		}
	}
	if len(sets) == 0 {
		return
	}
	if schema.Kind != ir.SchemaKindAPI {
		for _, set := range sets {
			r.errorOn(set.Name, "", "%s: @triageOperations is only allowed in an API schema (this schema has kind %s)", set.Name, schema.Kind)
		}
		return
	}
	for _, set := range sets[1:] {
		r.errorOn(set.Name, "", "%s: @triageOperations appears on %s too: an API serves its triage from one set, at /api/%s", set.Name, sets[0].Name, ir.TriagePath)
	}
	set := sets[0]
	failed := len(r.Errors)
	checkOperationClass(set, TriageOperationsMessage, func(op *ir.FieldDef) bool {
		return op.TriageOperation != nil
	}, r)
	if set.Public {
		r.errorOn(set.Name, "", "%s: @publicRoute on a @triageOperations class would open the inbound path's triage to anyone: its routes need the triage permission (%s unless the class's @requirePermission names another)", set.Name, ir.TriagePermission)
	}
	if cfg := set.TriageOperations; cfg.RefersTo != "" {
		td := schema.Types[cfg.RefersTo]
		switch {
		case td == nil:
			r.errorOn(set.Name, "", "%s: @triageOperations' refersTo names %s, which is no type of %s: name the API's type one of its operations lists the %s rows as", set.Name, cfg.RefersTo, schema.Name, cfg.Party)
		case td.Origin == ir.OriginTriage:
			r.errorOn(set.Name, "", "%s: @triageOperations' refersTo names %s, a type the set adds: name the API's type one of its operations lists the %s rows as", set.Name, cfg.RefersTo, cfg.Party)
		}
	}
	if len(r.Errors) > failed {
		return
	}
	db, _, ok := schema.Database()
	if !ok {
		r.errorOn(set.Name, "", "%s: @triageOperations(%s) runs the inbound path of the API's database, and %s connects to none: set its authDb, or give it one DB dependency, the DB service that declares %s and the @conversations tables", set.Name, set.TriageOperations.Party, schema.Name, set.TriageOperations.Party)
		return
	}
	if !importedFromDatabase(schema, db, set.Name, "@triageOperations", set.TriageOperations.Party, tableImport, r) || in.Database == nil {
		// The loader reads the database for an API with such a set;
		// without it, the tables cannot be checked.
		return
	}
	if !triageTables(set, in.Database, r) {
		return
	}
	plan, err := triageops.PlanSet(set, in.Database, in.registry())
	if err != nil {
		r.errorOn(set.Name, "", "%s: @triageOperations(%s): %v", set.Name, set.TriageOperations.Party, strings.TrimPrefix(err.Error(), "triageops: "+set.Name+": "))
		return
	}
	planned := []operationPlan{{set: set, decorator: "@triageOperations", Plan: plan.Expansion()}}
	checkOrderedOperations(schema, planned, ir.OriginTriage, (*ir.OperationSet).IsTriageOperations, r)
}

// triageTables reports whether db declares the conversations, whose
// messages the inbound path holds in triage, and the party table set
// names, refusing the set when it does not.
func triageTables(set *ir.OperationSet, db *ir.Schema, r *Result) bool {
	party := set.TriageOperations.Party
	td := db.Types[party]
	switch {
	case td == nil:
		r.errorOn(set.Name, "", "%s: @triageOperations names %s, which %s does not declare", set.Name, party, db.Name)
		return false
	case td.Party == nil:
		r.errorOn(set.Name, "", "%s: @triageOperations names %s, which is no @party table of %s: a held message is settled onto a party row (D157)", set.Name, party, db.Name)
		return false
	case db.ConversationsTable(ir.MessagesPart) == nil:
		r.errorOn(set.Name, "", "%s: @triageOperations(%s) serves the inbound path's triage, and %s declares no @conversations(%q) table, whose messages it holds (D157)", set.Name, party, db.Name, ir.MessagesPart)
		return false
	}
	return true
}
