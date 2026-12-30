package rustrestgen

import (
	"fmt"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	ir "github.com/parable-work/superschematic/ir"
)

// The webhook endpoints' routes (#821): the operations the loader adds to a
// @webhookEndpointOperations set are run by the router through
// RouterOptions.webhook_endpoints, the runtime's WebhookEndpoints, with no
// method in the set's trait. src/wiring.rs builds that service from what it
// builds the MCP endpoint's event set from (Wired::webhook_endpoints).

// WebhookEndpointInfo is one @webhookEndpointOperations route (#821) as the
// router runs it.
type WebhookEndpointInfo struct {
	// Operation is the runtime's name of it, one of
	// ir.WebhookEndpointOperationNames.
	Operation string
	// Call is the call of the runtime's WebhookEndpointOperations that runs
	// it, over the route's Args: `get(&args.endpoint_id)`.
	Call string
}

// webhookEndpointMethods are the methods of the runtime's
// WebhookEndpointOperations, by the operation each runs.
var webhookEndpointMethods = map[string]string{
	ir.WebhookEndpointOpListEvents:     "list_events",
	ir.WebhookEndpointOpCreate:         "create",
	ir.WebhookEndpointOpList:           "list",
	ir.WebhookEndpointOpGet:            "get",
	ir.WebhookEndpointOpUpdate:         "update",
	ir.WebhookEndpointOpDelete:         "delete",
	ir.WebhookEndpointOpRotateSecret:   "rotate_secret",
	ir.WebhookEndpointOpEnable:         "enable",
	ir.WebhookEndpointOpDisable:        "disable",
	ir.WebhookEndpointOpTest:           "test",
	ir.WebhookEndpointOpListDeliveries: "deliveries",
	ir.WebhookEndpointOpGetDelivery:    "delivery",
	ir.WebhookEndpointOpRedeliver:      "redeliver",
}

// webhookEndpointInfo is the webhook endpoint operation the endpoint is
// (#821), nil for every other.
func webhookEndpointInfo(endpoint apigen.EndpointInfo, info EndpointInfo) (*WebhookEndpointInfo, error) {
	if endpoint.Operation == nil || endpoint.Operation.WebhookEndpointOperation == nil {
		return nil, nil
	}
	op := endpoint.Operation.WebhookEndpointOperation
	owner := endpoint.Namespace + "." + endpoint.Name
	method, ok := webhookEndpointMethods[op.Op]
	if !ok || op.Database == "" || op.Table == "" {
		return nil, fmt.Errorf("rustrestgen: %s serves webhook endpoints (#821) and its marker is not whole (database %q, table %q, operation %q); load the schema before generating", owner, op.Database, op.Table, op.Op)
	}
	// The path's arguments come first, in the path's order, as each method
	// takes them: the endpoint, and the delivery of it.
	var args []string
	for _, arg := range info.PathArgs {
		args = append(args, "&args."+arg.Field)
	}
	query := func(name string) error {
		i := slices.IndexFunc(info.QueryArgs, func(arg ParamInfo) bool { return arg.Name == name })
		if i < 0 || info.Page == nil {
			return fmt.Errorf("rustrestgen: %s lists webhook endpoints or their deliveries (#821) and is not a page by %s; load the schema before generating", owner, name)
		}
		field := "args." + info.QueryArgs[i].Field
		if op.Op == ir.WebhookEndpointOpListDeliveries {
			// The state is the API's own enum, which the method reads by
			// its JSON.
			field = "&" + field
		}
		args = append(args, field, "args.page")
		return nil
	}
	var err error
	switch op.Op {
	case ir.WebhookEndpointOpList:
		err = query(ir.WebhookEndpointAllArgument)
	case ir.WebhookEndpointOpListDeliveries:
		err = query(ir.WebhookDeliveryStateArgument)
	case ir.WebhookEndpointOpCreate, ir.WebhookEndpointOpRotateSecret:
		args = append(args, "&args.input")
	case ir.WebhookEndpointOpUpdate:
		// The body as it was sent: a null filter or description clears
		// it, and one left out keeps it.
		args = append(args, "raw.as_ref()")
	}
	if err != nil {
		return nil, err
	}
	return &WebhookEndpointInfo{Operation: op.Op, Call: method + "(" + strings.Join(args, ", ") + ")"}, nil
}

// HasWebhookEndpoints reports whether the router serves a
// @webhookEndpointOperations set (#821).
func (o *APIOutput) HasWebhookEndpoints() bool {
	return slices.ContainsFunc(o.Endpoints, func(e EndpointInfo) bool { return e.WebhookEndpoint != nil })
}

// HasWebhookEndpointService reports whether src/wiring.rs builds the service
// those operations run through, Wired::webhook_endpoints, which a server
// gives the router: over the event set, whose events its worker delivers.
func (o *APIOutput) HasWebhookEndpointService() bool {
	return o.HasWebhookEndpoints() && o.DeliversMcpWebhooks()
}

// WebhookEndpointManagePermission is the permission whose holder sees and
// stops another's endpoint (#821), empty when the set names none.
func (o *APIOutput) WebhookEndpointManagePermission() string { return o.webhookEndpointManage }

// checkWebhookEndpointService refuses a crate that serves webhook endpoints
// (#821) and whose wiring would send them nothing, which leaves their routes
// without a service.
func (o *APIOutput) checkWebhookEndpointService(deps *DepsInfo) error {
	if !o.HasWebhookEndpoints() || deps.Database == "" {
		return nil
	}
	switch w := deps.Wiring; {
	case w == nil || w.McpEventLog == "" || w.McpDeliveries == "":
		return fmt.Errorf("rustrestgen: %s serves webhook endpoints (#821), which %s keeps with its MCP events, and it has no @mcpEvents(\"log\"), @mcpEvents(\"subscriptions\") and @queue() @mcpEvents(\"deliveries\") class to keep and send them with", o.SchemaName, deps.Database)
	case !w.Notifier():
		return fmt.Errorf("rustrestgen: %s serves webhook endpoints (#821), which are sent the events %s's notifier routes, and it has no @queue() @notifier(\"dispatch\") class, so none would be sent; declare the notifier's classes", o.SchemaName, deps.Database)
	case o.MCP == nil:
		return fmt.Errorf("rustrestgen: %s serves webhook endpoints (#821), which are sent the events of its MCP endpoint, and it has none", o.SchemaName)
	}
	return nil
}
