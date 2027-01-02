package verify

import (
	"fmt"

	"github.com/parable-work/superschematic/internal/loader/shareops"
	ir "github.com/parable-work/superschematic/ir"
)

// shareDecorator is the decorator that marks set.
func shareDecorator(set *ir.OperationSet) string {
	if set.IsShareLinkOperations() {
		return "@" + ir.OriginShareLinkOperations
	}
	return "@" + ir.OriginInvitationOperations
}

// ShareOperationsMessage words a refusal of set's own form.
func ShareOperationsMessage(set *ir.OperationSet, problem OperationsProblem) string {
	decorator := shareDecorator(set)
	switch problem {
	case OperationsMember:
		return fmt.Sprintf("%s: a %s class has no members: the loader adds its operations, and the generated server runs them", set.Name, decorator)
	case OperationsAuthenticated:
		return fmt.Sprintf("%s: a %s class does not extend Authenticated: write @auth on the class", set.Name, decorator)
	case OperationsEncrypted:
		return fmt.Sprintf("%s: a %s class is not Encrypted: the generated handlers read its routes' bodies as plain JSON", set.Name, decorator)
	}
	return ""
}

// CheckShareOperations runs the checks of the API's @shareLinkOperations
// and @invitationOperations sets alone, which Run runs among the rest. The
// loader runs it before it fills the sets (shareops.Expand), so the
// operations it adds meet every check an authored operation meets.
func CheckShareOperations(schema *ir.Schema, in Input) *Result {
	r := newResult(in)
	checkShareOperations(schema, in, r)
	return r
}

func checkShareOperations(schema *ir.Schema, in Input, r *Result) {
	var planned []operationPlan
	served := map[string]string{}
	for _, set := range schema.OperationSets {
		if !shareops.Is(set) {
			continue
		}
		decorator, typeName := shareDecorator(set), shareops.TypeOf(set)
		if schema.Kind != ir.SchemaKindAPI {
			r.errorOn(set.Name, "", "%s: %s is only allowed in an API schema (this schema has kind %s)", set.Name, decorator, schema.Kind)
			continue
		}
		if !checkShareForm(set, decorator, r) {
			continue
		}
		if other := served[decorator+typeName]; other != "" {
			r.errorOn(set.Name, "", "%s: %s names %s, which %s names too: an API serves them from one set", set.Name, decorator, typeName, other)
			continue
		}
		served[decorator+typeName] = set.Name
		db, _, ok := schema.Database()
		if !ok {
			r.errorOn(set.Name, "", "%s: %s(%s) reads the API's database, and %s connects to none, or to several and names no authDb: set its authDb to the DB service that declares %s", set.Name, decorator, typeName, schema.Name, typeName)
			continue
		}
		if !importedFromDatabase(schema, db, set.Name, decorator, typeName, shareImport, r) || in.Database == nil {
			// Without the database, which the loader reads for an API with
			// such a set, the table cannot be checked.
			continue
		}
		if !checkShareTable(set, decorator, typeName, in.Database, r) {
			continue
		}
		plan, err := shareops.PlanSet(set, in.Database, in.registry())
		if err != nil {
			r.errorOn(set.Name, "", "%s: %s: %v", set.Name, decorator, err)
			continue
		}
		planned = append(planned, operationPlan{
			set: set, decorator: decorator, Plan: plan.Expansion(),
		})
	}
	checkAddedOperations(schema, planned, "move that route, or give the set another path (#1360)", r)
}

// checkShareForm refuses what the class itself cannot say. Its routes
// decide who may see a row, so each needs a caller who is a person: no
// clause, a public one and one for calling services alone are refused.
func checkShareForm(set *ir.OperationSet, decorator string, r *Result) bool {
	failed := len(r.Errors)
	checkOperationClass(set, ShareOperationsMessage, func(op *ir.FieldDef) bool {
		return op.ShareLinkOperation != nil || op.InvitationOperation != nil
	}, r)
	switch {
	case set.Public:
		r.errorOn(set.Name, "", "%s: @publicRoute on a %s class would let anyone decide who may see a row: its routes need a caller; write @auth", set.Name, decorator)
	case !set.Auth && len(set.Permissions) == 0:
		r.errorOn(set.Name, "", "%s: a %s class needs @auth or @requirePermission: whoever may change whom a row is shared with runs its operations", set.Name, decorator)
	}
	if set.ServiceCallers != nil && set.ServiceCallers.Mode == ir.ServiceCallersRequire {
		r.errorOn(set.Name, "", "%s: @requireService on a %s class would admit no person, and a person decides whom a row is shared with; write @allowService to admit services beside people", set.Name, decorator)
	}
	return len(r.Errors) == failed
}

// checkShareTable refuses a table the set cannot share the rows of.
func checkShareTable(set *ir.OperationSet, decorator, typeName string, db *ir.Schema, r *Result) bool {
	td := db.Types[typeName]
	switch {
	case td == nil:
		r.errorOn(set.Name, "", "%s: %s names %s, which %s does not declare", set.Name, decorator, typeName, db.Name)
		return false
	case td.Audience == nil || len(td.Audience.Levels) == 0:
		r.errorOn(set.Name, "", "%s: %s names %s, whose rows are shared at no level: give its @audience levels", set.Name, decorator, typeName)
		return false
	case td.OneKey() == nil || td.OneKey().TypeRef.Name != "Identity.UUID":
		r.errorOn(set.Name, "", "%s: %s names %s, whose key is not one Identity.UUID, by which a link and an invitation name their row", set.Name, decorator, typeName)
		return false
	}
	if set.IsShareLinkOperations() {
		if td.Audience.Links == "" || db.ShareLinksTable() == nil {
			r.errorOn(set.Name, "", "%s: %s names %s, which no link opens: give its @audience links, the @shareLinks class of %s", set.Name, decorator, typeName, db.Name)
			return false
		}
		return true
	}
	if db.InvitationsTable() == nil {
		r.errorOn(set.Name, "", "%s: %s names %s, and %s declares no @invitations class to keep them in: mark an empty class @invitations()", set.Name, decorator, typeName, db.Name)
		return false
	}
	if !td.Audience.Members() {
		// There a row that is everyone's keeps no list, and a guest is not
		// among everyone, so whom the invitation names would see nothing.
		r.errorOn(set.Name, "", "%s: %s names %s, whose rows that are for everyone keep no list of whom they name, so a guest invited to one would see nothing: give its @audience links, or public: true (#1360)", set.Name, decorator, typeName)
		return false
	}
	if td.Audience.InheritFrom != "" && td.Audience.Links == "" {
		// Without links a row that inherits ignores its own lists, so an
		// invitation to it would open nothing and say it did.
		r.errorOn(set.Name, "", "%s: %s names %s, a row of which that inherits its audience ignores its own lists, so an invitation to one would open nothing: give its @audience links, with which it adds them to its parent's (#1360)", set.Name, decorator, typeName)
		return false
	}
	return true
}

// checkLinkAccess holds @linkAccess() to a hand-written operation a link
// alone can pass (#1360): a link holds no permission and is no service, and
// a public route admits it already. The build decides a generated
// operation's itself.
func checkLinkAccess(schema *ir.Schema, r *Result) {
	for _, set := range schema.OperationSets {
		if set == nil {
			continue
		}
		for _, op := range set.Operations {
			if op == nil || !op.LinkAccess {
				continue
			}
			callers := ir.EffectiveServiceCallers(set, op)
			switch {
			case op.Public:
				r.errorOn(set.Name+"."+op.Name, "", "%s.%s: @linkAccess contradicts @publicRoute: a public route admits a request with a link, as one with no caller", set.Name, op.Name)
			case len(op.Permissions) > 0:
				r.errorOn(set.Name+"."+op.Name, "", "%s.%s: @linkAccess contradicts @requirePermission: a link holds no permission, so it could not reach the operation", set.Name, op.Name)
			case callers != nil && callers.Mode == ir.ServiceCallersRequire:
				r.errorOn(set.Name+"."+op.Name, "", "%s.%s: @linkAccess contradicts @requireService: a link is no service, so it could not reach the operation", set.Name, op.Name)
			case op.TableOperation != nil:
				r.errorOn(set.Name+"."+op.Name, "", "%s.%s: @linkAccess is for a hand-written operation: a @tableOperation is open to a link when its table's @audience has links and it reads", set.Name, op.Name)
			}
		}
	}
}
