package generator

import (
	"fmt"

	ir "github.com/parable-work/superschematic/ir"
)

// webhookEndpointServers are the languages whose generated server and runtime
// run the operations of @webhookEndpointOperations (#821): the routes, the
// deliverer that signs with a rotated secret too, and events/unsubscribe,
// which leaves an endpoint alone. A language joins once all of it is built.
var webhookEndpointServers = map[string]bool{
	APILanguageGo:         true,
	APILanguageRust:       true,
	APILanguageTypeScript: true,
}

// checkWebhookEndpointsServed refuses an API server that would route the
// operations of a @webhookEndpointOperations set (#821) to nothing: one of a
// language that is not among webhookEndpointServers, and one whose MCP
// endpoint is off. An endpoint is sent what the API's event log records, and a
// server records an @event only when it builds the MCP endpoint's event
// store.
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
	if language := r.Outputs.API.Language; !webhookEndpointServers[language] {
		return fmt.Errorf("schema %s: %s declares @webhookEndpointOperations (#821), and a %s server does not serve webhook endpoints yet; remove the set, or turn outputs.api off to build the types and the SDKs alone", r.Config.Name, set.Name, language)
	}
	return nil
}
