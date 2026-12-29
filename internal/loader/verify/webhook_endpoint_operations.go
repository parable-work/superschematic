package verify

import (
	"fmt"

	"github.com/parable-work/superschematic/internal/loader/webhookops"
	ir "github.com/parable-work/superschematic/ir"
)

// webhookEndpointDecorator is the decorator its refusals name.
const webhookEndpointDecorator = "@webhookEndpointOperations"

// WebhookEndpointOperationsProblem is a refusal of a
// @webhookEndpointOperations set's own form (#821) that the TypeScript reader
// reports at its node and the pass for every form.
type WebhookEndpointOperationsProblem int

const (
	// WebhookEndpointOperationsMember is a member of the class, or an
	// authored operation in the set: the loader adds the set's operations.
	WebhookEndpointOperationsMember WebhookEndpointOperationsProblem = iota
	// WebhookEndpointOperationsAuthenticated is an Authenticated base, which
	// the IR keeps only on the operations, so only the TypeScript reader
	// sees it.
	WebhookEndpointOperationsAuthenticated
	// WebhookEndpointOperationsEncrypted is an Encrypted base.
	WebhookEndpointOperationsEncrypted
)

// WebhookEndpointOperationsMessage words a refusal of set's own form.
func WebhookEndpointOperationsMessage(set *ir.OperationSet, problem WebhookEndpointOperationsProblem) string {
	switch problem {
	case WebhookEndpointOperationsMember:
		return fmt.Sprintf("%s: a @webhookEndpointOperations class has no members: the loader adds the routes of the webhook endpoints, and the generated server runs them; move an operation of the project's own to another class", set.Name)
	case WebhookEndpointOperationsAuthenticated:
		return fmt.Sprintf("%s: a @webhookEndpointOperations class does not extend Authenticated: its routes need a caller already, and @auth on the class says the same", set.Name)
	case WebhookEndpointOperationsEncrypted:
		return fmt.Sprintf("%s: a @webhookEndpointOperations class is not Encrypted: another system calls its routes, and the generated handlers read their bodies as plain JSON", set.Name)
	}
	return ""
}

// CheckWebhookEndpointOperations runs the checks of the API's
// @webhookEndpointOperations set alone, which Run runs among the rest. The
// loader runs it before it fills the set (webhookops.Expand), so the
// operations it adds meet every check an authored operation meets.
func CheckWebhookEndpointOperations(schema *ir.Schema, in Input) *Result {
	r := &Result{}
	checkWebhookEndpointOperations(schema, in, r)
	return r
}

// checkWebhookEndpointOperations validates the API's
// @webhookEndpointOperations set (#821): the set's own form and options, one
// set per API, an event for an endpoint to receive, the table that keeps the
// endpoints, which the API's database (in.Database) declares, and the names
// and routes the expansion adds. Run runs it again after the expansion, which
// it does not refuse: what the expansion added is the set's own.
func checkWebhookEndpointOperations(schema *ir.Schema, in Input, r *Result) {
	var sets []*ir.OperationSet
	for _, set := range schema.OperationSets {
		if set.IsWebhookEndpointOperations() {
			sets = append(sets, set)
		}
	}
	if len(sets) == 0 {
		return
	}
	if schema.Kind != ir.SchemaKindAPI {
		for _, set := range sets {
			r.errorf("", "%s: %s is only allowed in an API schema (this schema has kind %s)", set.Name, webhookEndpointDecorator, schema.Kind)
		}
		return
	}
	failed := len(r.Errors)
	set := sets[0]
	for _, other := range sets[1:] {
		r.errorf("", "%s: %s appears on %s too: an API serves its webhook endpoints from one set, at /api/%s; remove one", other.Name, webhookEndpointDecorator, set.Name, ir.WebhookEndpointsPath)
	}
	checkWebhookEndpointForm(set, r)
	checkWebhookEndpointEvents(schema, set, r)
	if len(r.Errors) > failed {
		return
	}
	table := set.WebhookEndpointOperations.Table
	db, _, ok := schema.Database()
	if !ok {
		r.errorf("", "%s: %s(%s) keeps the endpoints in the API's database, and %s connects to none, or to several and names no authDb: set its authDb to the DB service that declares %s", set.Name, webhookEndpointDecorator, table, schema.Name, table)
		return
	}
	if !shareTableImportedFrom(schema, set, webhookEndpointDecorator, table, db, r) || in.Database == nil {
		// Without the database, which the loader reads for an API with such
		// a set, the table cannot be checked.
		return
	}
	declaration := fmt.Sprintf("@mcpEvents(%q, { endpoints: true })", ir.MCPEventsPartSubscriptions)
	switch td := in.Database.Types[table]; {
	case td == nil:
		r.errorf("", "%s: %s names %s, which %s does not declare; name its %s class", set.Name, webhookEndpointDecorator, table, in.Database.Name, declaration)
		return
	case td.MCPEvents == nil || td.MCPEvents.Part != ir.MCPEventsPartSubscriptions:
		r.errorf("", "%s: %s names %s, which keeps no webhook subscriptions; name the %s class of %s", set.Name, webhookEndpointDecorator, table, declaration, in.Database.Name)
		return
	case !td.KeepsWebhookEndpoints():
		r.errorf("", "%s: %s names %s, whose table has no column for an endpoint: declare it %s in %s", set.Name, webhookEndpointDecorator, table, declaration, in.Database.Name)
		return
	}
	checkWebhookEndpointNames(schema, set, webhookops.PlanSet(set, in.Database), r)
}

// checkWebhookEndpointForm refuses what the class itself cannot say.
func checkWebhookEndpointForm(set *ir.OperationSet, r *Result) {
	if set.Encrypted {
		r.errorf("", "%s", WebhookEndpointOperationsMessage(set, WebhookEndpointOperationsEncrypted))
	}
	for _, op := range set.Operations {
		if op.WebhookEndpointOperation == nil {
			r.errorf("", "%s", WebhookEndpointOperationsMessage(set, WebhookEndpointOperationsMember))
			break
		}
	}
	if set.Public {
		r.errorf("", "%s: @publicRoute on a %s class would register an endpoint for no one: an endpoint is its caller's, and receives what the caller may read; write @auth or @requirePermission", set.Name, webhookEndpointDecorator)
	}
	if permission := set.WebhookEndpointOperations.ManagePermission; permission != "" && !identityPermission.MatchString(permission) {
		r.errorf("", "%s: %s names the managePermission %q, which is no permission name: dotted words of letters, digits, _ and -, as webhooks.manage is", set.Name, webhookEndpointDecorator, permission)
	}
}

// checkWebhookEndpointEvents refuses an API none of whose events an endpoint
// could receive, and an event that takes the name a test delivery has.
func checkWebhookEndpointEvents(schema *ir.Schema, set *ir.OperationSet, r *Result) {
	if !schema.HasMCPEventWebhookOperations() {
		r.errorf("", "%s: %s serves endpoints for the API's events, and %s declares none an endpoint can receive: list %q in the modes of an @mcpEvent", set.Name, webhookEndpointDecorator, schema.Name, ir.MCPEventModeWebhook)
	}
	for _, other := range schema.OperationSets {
		if other == nil {
			continue
		}
		for _, op := range other.Operations {
			if op != nil && op.MCPEvent != nil && op.MCPEvent.Name == ir.WebhookTestEvent {
				r.errorf("", "%s.%s: @mcpEvent takes the name %q, which is the event %s sends to test an endpoint; rename it", other.Name, op.Name, ir.WebhookTestEvent, set.Name)
			}
		}
	}
}

// checkWebhookEndpointNames refuses a type, an operation and a route the
// expansion adds that the API already has. What the expansion added is its
// own.
func checkWebhookEndpointNames(schema *ir.Schema, set *ir.OperationSet, plan *webhookops.Plan, r *Result) {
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
			return td.Origin != ir.OriginWebhookEndpoints
		}
		if ed := schema.Enums[name]; ed != nil {
			return ed.Origin != ir.OriginWebhookEndpoints
		}
		return schema.Unions[name] != nil || schema.Scalars[name] != nil || schema.Inputs[name] != nil
	}
	for _, added := range plan.Added {
		if declared(added.Name) {
			r.errorf("", "%s: %s adds the %s %s, and %s already declares or imports one of that name; rename it", set.Name, webhookEndpointDecorator, added.Kind, added.Name, schema.Name)
		}
	}
	namespace := setNamespace(set.Name)
	for _, other := range schema.OperationSets {
		if other == nil || other.IsWebhookEndpointOperations() {
			continue
		}
		otherNamespace := setNamespace(other.Name)
		for _, authored := range other.Operations {
			if authored == nil {
				continue
			}
			owner := other.Name + "." + authored.Name
			method, path, routed := "", "", false
			if !other.IsMCPEvents() {
				// An @mcpEvent method is an event and no route.
				method, path, routed = operationRoute(schema, otherNamespace, authored)
			}
			for _, op := range plan.Operations {
				if otherNamespace == namespace && authored.Name == op.Name {
					r.errorf("", "%s: %s adds the operation %s to the namespace %s, where %s takes that name; rename that operation, or name the set for another namespace", set.Name, webhookEndpointDecorator, op.Name, namespace, owner)
				}
				if added := "/api/" + op.RestPath; routed && method == op.HTTPMethod && routesMatch(added, path) {
					r.errorf("", "%s: the operation %s it adds is routed at %s %s, which %s's %s %s also matches: move that route (#821)", set.Name, op.Name, op.HTTPMethod, added, owner, method, path)
				}
			}
		}
	}
}
