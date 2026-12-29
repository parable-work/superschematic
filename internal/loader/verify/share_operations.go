package verify

import (
	"fmt"
	"strings"

	"github.com/parable-work/superschematic/internal/loader/rowfeatureops"
	"github.com/parable-work/superschematic/internal/loader/shareops"
	ir "github.com/parable-work/superschematic/ir"
)

// ShareOperationsProblem is a refusal of a @shareLinkOperations or an
// @invitationOperations set's own form (#1360) that the TypeScript reader
// reports at its node and the pass for every form.
type ShareOperationsProblem int

const (
	// ShareOperationsMember is a member of the class, or an authored
	// operation in the set: the loader adds the set's operations.
	ShareOperationsMember ShareOperationsProblem = iota
	// ShareOperationsAuthenticated is an Authenticated base, which the IR
	// keeps only on the operations, so only the TypeScript reader sees it.
	ShareOperationsAuthenticated
	// ShareOperationsEncrypted is an Encrypted base.
	ShareOperationsEncrypted
)

// shareDecorator is the decorator that marks set.
func shareDecorator(set *ir.OperationSet) string {
	if set.IsShareLinkOperations() {
		return "@" + ir.OriginShareLinkOperations
	}
	return "@" + ir.OriginInvitationOperations
}

// ShareOperationsMessage words a refusal of set's own form.
func ShareOperationsMessage(set *ir.OperationSet, problem ShareOperationsProblem) string {
	decorator := shareDecorator(set)
	switch problem {
	case ShareOperationsMember:
		return fmt.Sprintf("%s: a %s class has no members: the loader adds its operations, and the generated server runs them", set.Name, decorator)
	case ShareOperationsAuthenticated:
		return fmt.Sprintf("%s: a %s class does not extend Authenticated: write @auth on the class", set.Name, decorator)
	case ShareOperationsEncrypted:
		return fmt.Sprintf("%s: a %s class is not Encrypted: the generated handlers read its routes' bodies as plain JSON", set.Name, decorator)
	}
	return ""
}

// CheckShareOperations runs the checks of the API's @shareLinkOperations
// and @invitationOperations sets alone, which Run runs among the rest. The
// loader runs it before it fills the sets (shareops.Expand), so the
// operations it adds meet every check an authored operation meets.
func CheckShareOperations(schema *ir.Schema, in Input) *Result {
	r := &Result{}
	checkShareOperations(schema, in, r)
	return r
}

type plannedShareSet struct {
	set  *ir.OperationSet
	plan *shareops.Plan
}

func checkShareOperations(schema *ir.Schema, in Input, r *Result) {
	var planned []plannedShareSet
	served := map[string]string{}
	for _, set := range schema.OperationSets {
		if !shareops.Is(set) {
			continue
		}
		decorator, typeName := shareDecorator(set), shareops.TypeOf(set)
		if schema.Kind != ir.SchemaKindAPI {
			r.errorf("", "%s: %s is only allowed in an API schema (this schema has kind %s)", set.Name, decorator, schema.Kind)
			continue
		}
		if !checkShareForm(set, decorator, r) {
			continue
		}
		if other := served[decorator+typeName]; other != "" {
			r.errorf("", "%s: %s names %s, which %s names too: an API serves them from one set", set.Name, decorator, typeName, other)
			continue
		}
		served[decorator+typeName] = set.Name
		db, _, ok := schema.Database()
		if !ok {
			r.errorf("", "%s: %s(%s) reads the API's database, and %s connects to none, or to several and names no authDb: set its authDb to the DB service that declares %s", set.Name, decorator, typeName, schema.Name, typeName)
			continue
		}
		if !shareTableImportedFrom(schema, set, decorator, typeName, db, r) || in.Database == nil {
			// Without the database, which the loader reads for an API with
			// such a set, the table cannot be checked.
			continue
		}
		if !checkShareTable(set, decorator, typeName, in.Database, r) {
			continue
		}
		plan, err := shareops.PlanSet(set, in.Database, in.registry())
		if err != nil {
			r.errorf("", "%s: %s: %v", set.Name, decorator, err)
			continue
		}
		planned = append(planned, plannedShareSet{set: set, plan: plan})
	}
	checkShareNames(schema, planned, r)
}

// checkShareForm refuses what the class itself cannot say. Its routes
// decide who may see a row, so each needs a caller who is a person: no
// clause, a public one and one for calling services alone are refused.
func checkShareForm(set *ir.OperationSet, decorator string, r *Result) bool {
	failed := len(r.Errors)
	if set.Encrypted {
		r.errorf("", "%s", ShareOperationsMessage(set, ShareOperationsEncrypted))
	}
	for _, op := range set.Operations {
		if op.ShareLinkOperation == nil && op.InvitationOperation == nil {
			r.errorf("", "%s", ShareOperationsMessage(set, ShareOperationsMember))
			break
		}
	}
	switch {
	case set.Public:
		r.errorf("", "%s: @publicRoute on a %s class would let anyone decide who may see a row: its routes need a caller; write @auth", set.Name, decorator)
	case !set.Auth && len(set.Permissions) == 0:
		r.errorf("", "%s: a %s class needs @auth or @requirePermission: whoever may change whom a row is shared with runs its operations", set.Name, decorator)
	}
	if set.ServiceCallers != nil && set.ServiceCallers.Mode == ir.ServiceCallersRequire {
		r.errorf("", "%s: @requireService on a %s class would admit no person, and a person decides whom a row is shared with; write @allowService to admit services beside people", set.Name, decorator)
	}
	return len(r.Errors) == failed
}

// shareTableImportedFrom reports whether the API imports the set's table
// from db, its database, refusing the set when it does not.
func shareTableImportedFrom(schema *ir.Schema, set *ir.OperationSet, decorator, typeName, db string, r *Result) bool {
	from := ""
	for _, imp := range schema.Imports {
		for _, name := range imp.Types {
			if name != typeName {
				continue
			}
			from = imp.Package[strings.LastIndex(imp.Package, "/")+1:]
			if from == db {
				return true
			}
		}
	}
	if from == "" {
		r.errorf("", "%s: %s names %s, which %s does not import; import it from %s, its database", set.Name, decorator, typeName, schema.Name, db)
	} else {
		r.errorf("", "%s: %s names %s, which %s imports from %s, not from %s, its database", set.Name, decorator, typeName, schema.Name, from, db)
	}
	return false
}

// checkShareTable refuses a table the set cannot share the rows of.
func checkShareTable(set *ir.OperationSet, decorator, typeName string, db *ir.Schema, r *Result) bool {
	td := db.Types[typeName]
	switch {
	case td == nil:
		r.errorf("", "%s: %s names %s, which %s does not declare", set.Name, decorator, typeName, db.Name)
		return false
	case td.Audience == nil || len(td.Audience.Levels) == 0:
		r.errorf("", "%s: %s names %s, whose rows are shared at no level: give its @audience levels", set.Name, decorator, typeName)
		return false
	case oneKey(td) == nil || oneKey(td).TypeRef.Name != "Identity.UUID":
		r.errorf("", "%s: %s names %s, whose key is not one Identity.UUID, by which a link and an invitation name their row", set.Name, decorator, typeName)
		return false
	}
	if set.IsShareLinkOperations() {
		if td.Audience.Links == "" || db.ShareLinksTable() == nil {
			r.errorf("", "%s: %s names %s, which no link opens: give its @audience links, the @shareLinks class of %s", set.Name, decorator, typeName, db.Name)
			return false
		}
		return true
	}
	if db.InvitationsTable() == nil {
		r.errorf("", "%s: %s names %s, and %s declares no @invitations class to keep them in: mark an empty class @invitations()", set.Name, decorator, typeName, db.Name)
		return false
	}
	if !td.Audience.Members() {
		// There a row that is everyone's keeps no list, and a guest is not
		// among everyone, so whom the invitation names would see nothing.
		r.errorf("", "%s: %s names %s, whose rows that are for everyone keep no list of whom they name, so a guest invited to one would see nothing: give its @audience links, or public: true (#1360)", set.Name, decorator, typeName)
		return false
	}
	if td.Audience.InheritFrom != "" && td.Audience.Links == "" {
		// Without links a row that inherits ignores its own lists, so an
		// invitation to it would open nothing and say it did.
		r.errorf("", "%s: %s names %s, a row of which that inherits its audience ignores its own lists, so an invitation to one would open nothing: give its @audience links, with which it adds them to its parent's (#1360)", set.Name, decorator, typeName)
		return false
	}
	return true
}

// checkShareNames refuses a type, an operation, an MCP handle and a route
// the expansion adds that the API already has. What the expansion added is
// its own.
func checkShareNames(schema *ir.Schema, planned []plannedShareSet, r *Result) {
	if len(planned) == 0 {
		return
	}
	type route struct{ owner, method, path string }
	operations, handles := map[string]string{}, map[string]string{}
	var routes []route
	for _, set := range schema.OperationSets {
		if set == nil || shareops.Is(set) {
			continue
		}
		namespace := setNamespace(set.Name)
		for _, op := range set.Operations {
			if op == nil {
				continue
			}
			owner := set.Name + "." + op.Name
			operations[namespace+"."+op.Name] = owner
			if op.MCP != nil && !op.MCP.Hidden && op.MCP.Handle != "" {
				handles[op.MCP.Handle] = owner
			}
			if method, path, ok := operationRoute(schema, namespace, op); ok {
				routes = append(routes, route{owner, method, path})
			}
		}
	}
	imported := map[string]bool{}
	for _, imp := range schema.Imports {
		for _, name := range imp.Types {
			imported[name] = true
		}
	}
	declared := func(name string) bool {
		if imported[name] {
			return true
		}
		if td := schema.Types[name]; td != nil {
			return !shareops.IsOrigin(td.Origin)
		}
		if ed := schema.Enums[name]; ed != nil {
			// The levels are a @rowFeatureOperations set's too (#1400).
			return !shareops.IsOrigin(ed.Origin) && !rowfeatureops.IsShareLevels(ed)
		}
		return schema.Unions[name] != nil || schema.Scalars[name] != nil || schema.Inputs[name] != nil
	}
	reported := map[string]bool{}
	for _, p := range planned {
		decorator, namespace := shareDecorator(p.set), setNamespace(p.set.Name)
		for _, a := range p.plan.Added {
			if declared(a.Name) && !reported[a.Name] {
				reported[a.Name] = true
				r.errorf("", "%s: %s adds the %s %s, and %s already declares or imports one of that name; rename it", p.set.Name, decorator, a.Kind, a.Name, schema.Name)
			}
		}
		for _, op := range p.plan.Operations {
			owner, path := p.set.Name+"."+op.Name, "/api/"+op.RestPath
			if other, taken := operations[namespace+"."+op.Name]; taken {
				r.errorf("", "%s: %s adds the operation %s to the namespace %s, where %s takes that name; rename that operation, or name the set for another namespace", p.set.Name, decorator, op.Name, namespace, other)
			}
			operations[namespace+"."+op.Name] = owner
			if op.MCP != nil && !op.MCP.Hidden {
				if len(op.MCP.Handle) > ir.MCPHandleMaxLength {
					r.errorf("", "%s: the MCP handle of %s, %q, is longer than %d characters (D11)", p.set.Name, op.Name, op.MCP.Handle, ir.MCPHandleMaxLength)
				}
				if other, taken := handles[op.MCP.Handle]; taken {
					r.errorf("", "%s: %s adds the MCP tool %q, and %s's @mcp takes that handle; rename that handle (D11)", p.set.Name, decorator, op.MCP.Handle, other)
				}
				handles[op.MCP.Handle] = owner
			}
			for _, other := range routes {
				if other.method == op.HTTPMethod && routesMatch(path, other.path) {
					r.errorf("", "%s: the operation %s it adds is routed at %s %s, which %s's %s %s also matches: move that route, or give the set another path (#1360)", p.set.Name, op.Name, op.HTTPMethod, path, other.owner, other.method, other.path)
				}
			}
			routes = append(routes, route{owner, op.HTTPMethod, path})
		}
	}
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
				r.errorf("", "%s.%s: @linkAccess contradicts @publicRoute: a public route admits a request with a link, as one with no caller", set.Name, op.Name)
			case len(op.Permissions) > 0:
				r.errorf("", "%s.%s: @linkAccess contradicts @requirePermission: a link holds no permission, so it could not reach the operation", set.Name, op.Name)
			case callers != nil && callers.Mode == ir.ServiceCallersRequire:
				r.errorf("", "%s.%s: @linkAccess contradicts @requireService: a link is no service, so it could not reach the operation", set.Name, op.Name)
			case op.TableOperation != nil:
				r.errorf("", "%s.%s: @linkAccess is for a hand-written operation: a @tableOperation is open to a link when its table's @audience has links and it reads", set.Name, op.Name)
			}
		}
	}
}
