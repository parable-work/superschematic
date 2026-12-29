package registry

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	ir "github.com/parable-work/superschematic/ir"
)

// webhookEndpointOperationsDecorator registers
// @webhookEndpointOperations(Table, { managePermission? }) from
// @superschematic/api (#821): on a class with no members, which the walker
// reads as an operation set, the routes that register and run the webhook
// endpoints Table keeps, the @mcpEvents("subscriptions", { endpoints: true })
// class of the API's database. A class takes it once, and not beside another
// set the loader fills. The rules that read the database are the
// verification pass's, so every form meets them.
func webhookEndpointOperationsDecorator() DecoratorSpec {
	return DecoratorSpec{
		Name: "webhookEndpointOperations", Packages: []string{pkgAPI}, Target: TargetOperationSet,
		Apply: func(n Node, args []any, _ Site) error {
			return applyWebhookEndpointOperations(args, n.OperationSet)
		},
	}
}

// applyWebhookEndpointOperations reads the table and the options of
// @webhookEndpointOperations.
func applyWebhookEndpointOperations(args []any, set *ir.OperationSet) error {
	if set.WebhookEndpointOperations != nil {
		return fmt.Errorf("@webhookEndpointOperations appears twice on the class: an API serves its webhook endpoints from one set")
	}
	other := importerContradicts(set)
	if other == "" && set.Importer != nil {
		other = "importer"
	}
	if other != "" {
		return fmt.Errorf("@webhookEndpointOperations contradicts @%s on the same class: a class takes one of them", other)
	}
	if len(args) != 1 && len(args) != 2 {
		return fmt.Errorf("@webhookEndpointOperations takes the webhook subscriptions class, imported from the API's database, and its options: @webhookEndpointOperations(McpEventSubscription, { managePermission: \"webhooks.manage\" })")
	}
	table, err := DecodeClassRef(args[0])
	if err != nil {
		return ArgErrorf(0, "@webhookEndpointOperations takes the webhook subscriptions as a class, imported from the API's database: %v", err)
	}
	cfg := &ir.WebhookEndpointOperationsConfig{Table: table}
	if len(args) == 2 {
		options, ok := args[1].(map[string]any)
		if !ok {
			return ArgErrorf(1, "@webhookEndpointOperations takes its options as an object, { managePermission? }")
		}
		for _, key := range slices.Sorted(maps.Keys(options)) {
			if key != "managePermission" {
				return ArgErrorf(1, "@webhookEndpointOperations takes managePermission, not %s", key)
			}
			permission, ok := options[key].(string)
			if !ok || permission == "" {
				return ArgErrorf(1, "@webhookEndpointOperations: managePermission names the permission whose holder may list, read, disable and delete every endpoint, as a string: { managePermission: \"webhooks.manage\" }")
			}
			cfg.ManagePermission = permission
		}
	}
	set.WebhookEndpointOperations = cfg
	return nil
}

// mcpEventsOf reads @mcpEvents(part, { endpoints? }) on the DB class named
// typeName.
func mcpEventsOf(typeName string, args []any) (*ir.MCPEventsDef, error) {
	shape := fmt.Sprintf("@mcpEvents(part), part one of %s", strings.Join(ir.AllMCPEventsParts, ", "))
	if len(args) != 1 && len(args) != 2 {
		return nil, fmt.Errorf("@mcpEvents on %s takes a part and, for %q, its options: %s", typeName, ir.MCPEventsPartSubscriptions, shape)
	}
	part, ok := args[0].(string)
	if !ok || !ir.IsMCPEventsPart(part) {
		return nil, ArgErrorf(0, "@mcpEvents on %s: %v is no part of MCP Events: %s", typeName, args[0], shape)
	}
	def := &ir.MCPEventsDef{Part: part}
	if len(args) == 1 {
		return def, nil
	}
	options, ok := args[1].(map[string]any)
	if !ok {
		return nil, ArgErrorf(1, "@mcpEvents on %s takes its options as an object, { endpoints? }", typeName)
	}
	for _, key := range slices.Sorted(maps.Keys(options)) {
		if key != "endpoints" {
			return nil, ArgErrorf(1, "@mcpEvents on %s takes endpoints, not %s", typeName, key)
		}
		endpoints, ok := options[key].(bool)
		if !ok {
			return nil, ArgErrorf(1, "@mcpEvents on %s: endpoints is true or false: whether the table also keeps the webhook endpoints an API registers over REST (#821); got %v", typeName, options[key])
		}
		if part != ir.MCPEventsPartSubscriptions {
			return nil, ArgErrorf(1, "@mcpEvents on %s: endpoints is an option of the %q part, whose table keeps the endpoints; move it from %q", typeName, ir.MCPEventsPartSubscriptions, part)
		}
		def.Endpoints = endpoints
	}
	return def, nil
}
