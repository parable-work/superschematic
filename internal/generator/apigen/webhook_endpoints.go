package apigen

import (
	"fmt"
	"slices"

	ir "github.com/parable-work/superschematic/ir"
)

// The webhook endpoints' routes (#821): the operations the loader adds to a
// @webhookEndpointOperations set are served by generated webhook_endpoints.go
// through Config.WebhookEndpoints (*mcp.WebhookEndpoints), with no
// implementation method. mcp.go's MCPWebhookEndpoints builds that service from
// what it builds the MCP endpoint's event store from.

// WebhookEndpointOperation returns the webhook endpoint operation the
// endpoint serves (#821), or nil.
func (e EndpointInfo) WebhookEndpointOperation() *ir.WebhookEndpointOperation {
	if e.Operation == nil {
		return nil
	}
	return e.Operation.WebhookEndpointOperation
}

// HasWebhookEndpoints reports whether the Go server serves
// @webhookEndpointOperations routes: one of its WebhookEndpoints in
// ImplementedOutput or Endpoints.
func (o *APIOutput) HasWebhookEndpoints() bool {
	return len(o.WebhookEndpoints) > 0 || slices.ContainsFunc(o.Endpoints, func(ep EndpointInfo) bool { return ep.WebhookEndpointOperation() != nil })
}

// checkWebhookEndpoints refuses IR whose webhook endpoint markers were not
// filled by the loader, and an output whose mcp.go would not build the service
// their routes run through.
func (o *APIOutput) checkWebhookEndpoints() error {
	for _, ep := range o.Endpoints {
		op := ep.WebhookEndpointOperation()
		if op == nil {
			continue
		}
		if op.Database == "" || op.Table == "" || !slices.Contains(ir.WebhookEndpointOperationNames, op.Op) {
			return fmt.Errorf("apigen: %s.%s serves webhook endpoints (#821) and its marker is not whole (database %q, table %q, operation %q); load the schema before generating", ep.Namespace, ep.Name, op.Database, op.Table, op.Op)
		}
		if o.MCP == nil || o.MCP.Events == nil || !o.MCP.Events.Registers {
			return fmt.Errorf("apigen: %s.%s serves webhook endpoints (#821), which are sent the events of the API's MCP endpoint, and it has none", ep.Namespace, ep.Name)
		}
	}
	return nil
}
