package tsrestgen

import (
	"fmt"
	"slices"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	ir "github.com/parable-work/superschematic/ir"
)

// WebhookEndpointRoute is an operation of the API's
// @webhookEndpointOperations set (#821) as the router mounts it: run by the
// runtime's webhookEndpointOperation over RouterOptions.webhookEndpoints as
// the request's caller.
type WebhookEndpointRoute struct {
	// Set is the class that serves it, and Operation the runtime's name of
	// it, one of ir.WebhookEndpointOperationNames.
	Set       string
	Operation string
}

// HasWebhookEndpoints reports whether the API serves a
// @webhookEndpointOperations set (#821).
func (o *APIOutput) HasWebhookEndpoints() bool {
	return slices.ContainsFunc(o.Endpoints, func(ep EndpointInfo) bool { return ep.WebhookEndpoint != nil })
}

// HasWebhookEndpointService reports whether mcp.ts exports
// webhookEndpointService, which a server's entrypoint gives the router as
// RouterOptions.webhookEndpoints: the API serves the set, and its MCP
// endpoint's event store fans events out to webhooks, whose tables the service
// reads and writes. The loader and the generator's preflight refuse a set
// without such a store.
func (o *APIOutput) HasWebhookEndpointService() bool {
	return o.HasWebhookEndpoints() && o.WebhookMCPEvents()
}

// WebhookEndpointManagePermission is the permission whose holder sees and
// stops another's endpoint; empty when the set names none.
func (o *APIOutput) WebhookEndpointManagePermission() string { return o.webhookEndpointManage }

// webhookEndpoint is an operation of the @webhookEndpointOperations set (#821)
// as the router mounts it: its route, parameters, input and result as an
// implemented endpoint's, with no method in interfaces.ts.
func (b *builder) webhookEndpoint(ep apigen.EndpointInfo, op *ir.WebhookEndpointOperation) (EndpointInfo, error) {
	own := newBuilder(b.schema, b.opts)
	endpoint, err := own.endpoint(ep)
	if err != nil {
		return endpoint, err
	}
	set := behaviorSet(b.schema, ep.Operation)
	if !slices.Contains(ir.WebhookEndpointOperationNames, op.Op) {
		return endpoint, fmt.Errorf("tsrestgen: %s.%s is a webhook endpoint operation (#821) of no kind the runtime has (%q); load the schema before generating", set, ep.Operation.Name, op.Op)
	}
	endpoint.WebhookEndpoint = &WebhookEndpointRoute{Set: set, Operation: op.Op}
	for pkg, symbols := range own.validatorImports {
		for symbol := range symbols {
			b.addImport(b.validatorImports, pkg, symbol)
		}
	}
	return endpoint, nil
}
