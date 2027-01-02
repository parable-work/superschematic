package verify

import (
	"fmt"

	"github.com/parable-work/superschematic/internal/loader/webhookops"
	ir "github.com/parable-work/superschematic/ir"
)

// webhookEndpointDecorator is the decorator its refusals name.
const webhookEndpointDecorator = "@webhookEndpointOperations"

// WebhookEndpointOperationsMessage words a refusal of set's own form.
func WebhookEndpointOperationsMessage(set *ir.OperationSet, problem OperationsProblem) string {
	switch problem {
	case OperationsMember:
		return fmt.Sprintf("%s: a @webhookEndpointOperations class has no members: the loader adds the routes of the webhook endpoints, and the generated server runs them; move an operation of the project's own to another class", set.Name)
	case OperationsAuthenticated:
		return fmt.Sprintf("%s: a @webhookEndpointOperations class does not extend Authenticated: its routes need a caller already, and @auth on the class says the same", set.Name)
	case OperationsEncrypted:
		return fmt.Sprintf("%s: a @webhookEndpointOperations class is not Encrypted: another system calls its routes, and the generated handlers read their bodies as plain JSON", set.Name)
	}
	return ""
}

// CheckWebhookEndpointOperations runs the checks of the API's
// @webhookEndpointOperations set alone, which Run runs among the rest. The
// loader runs it before it fills the set (webhookops.Expand), so the
// operations it adds meet every check an authored operation meets.
func CheckWebhookEndpointOperations(schema *ir.Schema, in Input) *Result {
	r := newResult(in)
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
			r.errorOn(set.Name, "", "%s: %s is only allowed in an API schema (this schema has kind %s)", set.Name, webhookEndpointDecorator, schema.Kind)
		}
		return
	}
	failed := len(r.Errors)
	set := sets[0]
	for _, other := range sets[1:] {
		r.errorOn(set.Name, "", "%s: %s appears on %s too: an API serves its webhook endpoints from one set, at /api/%s; remove one", other.Name, webhookEndpointDecorator, set.Name, ir.WebhookEndpointsPath)
	}
	checkWebhookEndpointForm(set, r)
	checkWebhookEndpointEvents(schema, set, r)
	if len(r.Errors) > failed {
		return
	}
	table := set.WebhookEndpointOperations.Table
	db, _, ok := schema.Database()
	if !ok {
		r.errorOn(set.Name, "", "%s: %s(%s) keeps the endpoints in the API's database, and %s connects to none, or to several and names no authDb: set its authDb to the DB service that declares %s", set.Name, webhookEndpointDecorator, table, schema.Name, table)
		return
	}
	if !importedFromDatabase(schema, db, set.Name, webhookEndpointDecorator, table, shareImport, r) || in.Database == nil {
		// Without the database, which the loader reads for an API with such
		// a set, the table cannot be checked.
		return
	}
	declaration := fmt.Sprintf("@mcpEvents(%q, { endpoints: true })", ir.MCPEventsPartSubscriptions)
	switch td := in.Database.Types[table]; {
	case td == nil:
		r.errorOn(set.Name, "", "%s: %s names %s, which %s does not declare; name its %s class", set.Name, webhookEndpointDecorator, table, in.Database.Name, declaration)
		return
	case td.MCPEvents == nil || td.MCPEvents.Part != ir.MCPEventsPartSubscriptions:
		r.errorOn(set.Name, "", "%s: %s names %s, which keeps no webhook subscriptions; name the %s class of %s", set.Name, webhookEndpointDecorator, table, declaration, in.Database.Name)
		return
	case !td.KeepsWebhookEndpoints():
		r.errorOn(set.Name, "", "%s: %s names %s, whose table has no column for an endpoint: declare it %s in %s", set.Name, webhookEndpointDecorator, table, declaration, in.Database.Name)
		return
	}
	plan := webhookops.PlanSet(set, in.Database)
	checkAddedOperations(schema, []operationPlan{{
		set: set, decorator: webhookEndpointDecorator, Plan: plan.Expansion(),
	}}, "move that route (#821)", r)
}

// checkWebhookEndpointForm refuses what the class itself cannot say.
func checkWebhookEndpointForm(set *ir.OperationSet, r *Result) {
	checkOperationClass(set, WebhookEndpointOperationsMessage, func(op *ir.FieldDef) bool {
		return op.WebhookEndpointOperation != nil
	}, r)
	if set.Public {
		r.errorOn(set.Name, "", "%s: @publicRoute on a %s class would register an endpoint for no one: an endpoint is its caller's, and receives what the caller may read; write @auth or @requirePermission", set.Name, webhookEndpointDecorator)
	}
	if permission := set.WebhookEndpointOperations.ManagePermission; permission != "" && !identityPermission.MatchString(permission) {
		r.errorOn(set.Name, "", "%s: %s names the managePermission %q, which is no permission name: dotted words of letters, digits, _ and -, as webhooks.manage is", set.Name, webhookEndpointDecorator, permission)
	}
}

// checkWebhookEndpointEvents refuses an API none of whose events an endpoint
// could receive, and an event that takes the name a test delivery has.
func checkWebhookEndpointEvents(schema *ir.Schema, set *ir.OperationSet, r *Result) {
	if !schema.HasMCPEventWebhookOperations() {
		r.errorOn(set.Name, "", "%s: %s serves endpoints for the API's events, and %s declares none an endpoint can receive: list %q in the modes of an @mcpEvent", set.Name, webhookEndpointDecorator, schema.Name, ir.MCPEventModeWebhook)
	}
	for _, other := range schema.OperationSets {
		if other == nil {
			continue
		}
		for _, op := range other.Operations {
			if op != nil && op.MCPEvent != nil && op.MCPEvent.Name == ir.WebhookTestEvent {
				r.errorOn(set.Name+"."+op.Name, "", "%s.%s: @mcpEvent takes the name %q, which is the event %s sends to test an endpoint; rename it", other.Name, op.Name, ir.WebhookTestEvent, set.Name)
			}
		}
	}
}
