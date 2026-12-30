package generator

import (
	"fmt"

	ir "github.com/parable-work/superschematic/ir"
)

// checkWebhookEndpointsServed refuses an API server whose MCP endpoint is off
// and whose schema has a @webhookEndpointOperations set (#821). An endpoint is
// sent what the API's event log records, and a server records an @event only
// when it builds the MCP endpoint's event store.
func (r run) checkWebhookEndpointsServed() error {
	if r.Schema.Kind != ir.SchemaKindAPI || !r.Outputs.APIEnabled() {
		return nil
	}
	set := r.Schema.WebhookEndpointSet()
	if set == nil {
		return nil
	}
	if !r.Outputs.API.MCP {
		return fmt.Errorf("schema %s: %s declares @webhookEndpointOperations (#821), whose endpoints are sent the API's MCP events, and outputs.api.mcp is off, so its server records none; set outputs.api.mcp to true, or remove the set", r.Config.Name, set.Name)
	}
	return nil
}
