package tsreader

import (
	"github.com/parable-work/superschematic/internal/loader/verify"
	ir "github.com/parable-work/superschematic/ir"
)

// Webhook endpoints as routes (#821), @webhookEndpointOperations(Table,
// { ... }) from @superschematic/api on a class with no members:
//
//	@webhookEndpointOperations(McpEventSubscription, { managePermission: "webhooks.manage" })
//	@requirePermission(["webhooks.use"])
//	export abstract class Webhooks {}
//
// The walker reads such a class as an operation set with no operations, and
// the registry's Apply records the table and the options on it
// (OperationSet.WebhookEndpointOperations) and the class's @auth and
// @requirePermission as the set's clause. The loader fills the set once its
// checks pass. The walker refuses, at their nodes, what the class cannot
// carry; the verification pass checks the same for every form, and the rest.

// webhookEndpointOperationsDecorator returns the class's
// @webhookEndpointOperations, or nil.
func webhookEndpointOperationsDecorator(decorators []decoratorRef) *decoratorRef {
	for i := range decorators {
		if decorators[i].id.is("@superschematic/api", "webhookEndpointOperations") {
			return &decorators[i]
		}
	}
	return nil
}

// checkWebhookEndpointOperationsClass refuses what a
// @webhookEndpointOperations class cannot carry.
func (w *walker) checkWebhookEndpointOperationsClass(node *astNode, set *ir.OperationSet, bases identityRoutesBases) {
	if bases.authenticated != nil {
		w.addErr(errorAtNode(bases.authenticated, "%s", verify.WebhookEndpointOperationsMessage(set, verify.WebhookEndpointOperationsAuthenticated)))
	}
	if bases.encrypted != nil {
		w.addErr(errorAtNode(bases.encrypted, "%s", verify.WebhookEndpointOperationsMessage(set, verify.WebhookEndpointOperationsEncrypted)))
	}
	for _, m := range node.AsClassDeclaration().Members.Nodes {
		w.addErr(errorAtNode(m, "%s", verify.WebhookEndpointOperationsMessage(set, verify.WebhookEndpointOperationsMember)))
	}
}
