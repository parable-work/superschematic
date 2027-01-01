package generator

import (
	"fmt"
	"slices"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/envgen"
	"github.com/parable-work/superschematic/internal/generator/mcptools"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	ir "github.com/parable-work/superschematic/ir"
)

// A Go API's MCP endpoint (outputs.api.mcp, D81, D116, #660): the tool
// table the TypeScript and Rust routers hold (mcptools.Build), each tool
// with its route's method and path, which the Go runtime's mcp.Mount sends
// a call to through the API's router, and its operation's @idempotent
// (D140), as the Rust table carries it. apigen writes mcp.go from it.

// goRouteTool is a tool as the Go runtime's mcp.RouteTool reads it.
type goRouteTool struct {
	mcptools.Tool
	Method     string             `json:"method"`
	Path       string             `json:"path"`
	Idempotent *goToolIdempotency `json:"idempotent,omitempty"`
}

type goToolIdempotency struct {
	Required bool `json:"required,omitempty"`
}

// goMCP is the MCP endpoint of output, the Go server's output of the API:
// nil with outputs.api.mcp off.
func (r run) goMCP(output, sharedAPI *apigen.APIOutput) (*apigen.GoMCP, error) {
	if !r.Outputs.APIEnabled() || !r.Outputs.API.MCP {
		return nil, nil
	}
	endpoints := map[string]apigen.EndpointInfo{}
	byOperation := map[string]mcptools.Route{}
	requiresAuth := output.Auth.Identity
	for _, endpoint := range output.Endpoints {
		key := endpoint.Namespace + "." + endpoint.Name
		route := mcptools.Route{Key: key, Method: endpoint.Method, Path: endpoint.Path}
		if endpoint.Filter != nil {
			route.FilterArgument = endpoint.Filter.Argument
		}
		byOperation[endpoint.HandlerName] = route
		endpoints[key] = endpoint
		requiresAuth = requiresAuth || (endpoint.RequiresAuth && !endpoint.PublicRoute)
	}
	routeOf := func(operationID string) (mcptools.Route, bool) {
		route, ok := byOperation[operationID]
		return route, ok
	}
	built, err := mcptools.Build("apigen", r.Config.Name, sharedAPI, routeOf, requiresAuth, r.Options.Clock)
	if err != nil {
		return nil, err
	}
	mcp := &apigen.GoMCP{RequiresAuth: built.RequiresAuth, Confirming: built.Confirming, Left: built.Left, Instructions: r.Outputs.MCPInstructions()}
	tools := make([]goRouteTool, 0, len(built.Tools))
	for _, tool := range built.Tools {
		endpoint := endpoints[tool.Operation]
		routed := goRouteTool{Tool: tool, Method: endpoint.Method, Path: endpoint.Path}
		if endpoint.Idempotent != nil {
			routed.Idempotent = &goToolIdempotency{Required: endpoint.Idempotent.Required}
		}
		tools = append(tools, routed)
		mcp.Tools = append(mcp.Tools, apigen.GoMCPTool{Name: tool.Name, Endpoint: endpoint})
	}
	if mcp.ToolsJSON, err = mcptools.JSONLiteral(tools, true); err != nil {
		return nil, err
	}
	if len(built.Events) > 0 {
		if mcp.EventsJSON, err = mcptools.JSONLiteral(built.Events, true); err != nil {
			return nil, err
		}
	}
	if err := r.goMCPStores(mcp, built, output); err != nil {
		return nil, err
	}
	// The endpoint signs the confirmations of the tools that ask with the
	// secret the API's config names, which its @envVars holds (D93).
	field, err := r.mcpConfirmationKeyField(built)
	if err != nil {
		return nil, err
	}
	if field != nil {
		mcp.ConfirmationKey = envgen.GoFieldName(field.Name)
	}
	return mcp, nil
}

// goMCPStores gives mcp the tables of its durable task and event sets
// (#1106): the API database's @mcpTasks tables when a tool is
// task-enabled, and its @mcpEvents tables when the API declares an event.
// An API with neither has none, and its mcp.go is as before.
func (r run) goMCPStores(mcp *apigen.GoMCP, built *mcptools.Endpoint, output *apigen.APIOutput) error {
	tasks := slices.ContainsFunc(built.Tools, func(t mcptools.Tool) bool { return t.Task != nil })
	if !tasks && len(built.Events) == 0 {
		return nil
	}
	database, _, ok := r.Schema.Database()
	if !ok {
		return nil
	}
	schema, err := r.LoadDependency(database)
	if err != nil {
		return fmt.Errorf("generator: load %s, the database of %s, which keeps its MCP tasks and events (#1106): %w", database, r.Config.Name, err)
	}
	if tasks {
		table, work := schema.MCPTasksPart(ir.MCPTasksPartTasks), schema.MCPTasksPart(ir.MCPTasksPartWork)
		if table != nil && work != nil {
			mcp.Tasks = &apigen.GoMCPTasks{
				Database:    database,
				Tasks:       sqlutil.TableName(table),
				TaskColumns: renamedColumns(table),
				WorkQueue:   work.Name,
				Work:        sqlutil.QueueTableName(work),
				WorkColumns: renamedColumns(work),
				TaskTenant:  tenantColumn(table),
			}
			if schema.HasTenancy() {
				// As ormgen's queue, whose claims then carry the tenant
				// the worker watches the task in (#1269).
				mcp.Tasks.WorkTenant = tenantColumn(work)
			}
		}
	}
	if log := schema.MCPEventsPart(ir.MCPEventsPartLog); len(built.Events) > 0 && log != nil {
		events := &apigen.GoMCPEvents{Database: database, Log: sqlutil.TableName(log), LogColumns: renamedColumns(log), LogTenant: tenantColumn(log)}
		if sub := schema.MCPEventsPart(ir.MCPEventsPartSubscriptions); sub != nil {
			events.Subscriptions, events.SubscriptionType, events.SubscriptionColumns = sqlutil.TableName(sub), sub.Name, renamedColumns(sub)
			events.SubscriptionTenant = tenantColumn(sub)
			events.FieldKeys = output.Deps.FieldKeys
			events.Endpoints = sub.KeepsWebhookEndpoints()
			if set := r.Schema.WebhookEndpointSet(); set != nil {
				events.Registers, events.ManagePermission = true, set.WebhookEndpointOperations.ManagePermission
			}
		}
		if deliveries := schema.MCPEventsPart(ir.MCPEventsPartDeliveries); deliveries != nil && deliveries.Queue != nil {
			events.Deliveries, events.DeliveryQueue, events.DeliveryColumns = sqlutil.QueueTableName(deliveries), deliveries.Name, renamedColumns(deliveries)
			if schema.HasTenancy() {
				// As ormgen's queue, whose claims then carry the tenant.
				events.DeliveryTenant = tenantColumn(deliveries)
			}
		}
		// The notifier's routes bridge the database's @event into the log
		// (#1106): its dispatch queue is the outbox a write raises an
		// event on.
		bridges := output.Deps.Wiring.Builds()
		events.UserRoles = bridges && schema.UserRoleTable() != nil
		for _, ev := range output.MCPEvents {
			events.Events = append(events.Events, apigen.GoMCPEvent{
				Name:                 ev.Name,
				RetentionSeconds:     ev.RetentionSeconds,
				WebhookMaxTTLSeconds: ev.WebhookMaxTTLSeconds,
				RequiresAuth:         ev.RequiresAuth,
				Permissions:          ev.RequiredPerms,
				Webhook:              slices.Contains(ev.DeliveryModes, ir.MCPEventModeWebhook),
			})
			if table := schema.Types[ev.Table]; bridges && !ev.Subscribable && ev.View != "" && table != nil && table.EventOf(ev.Event) != nil {
				events.Bridge = append(events.Bridge, apigen.GoMCPEventSource{Name: ev.Name, Table: ev.Table, Kind: ev.Event, View: ev.View})
			}
		}
		mcp.Events = events
	}
	return nil
}

// tenantColumn is the tenant column of td when tenancy scopes it, as
// sqlgen gives it one (#1166, #1269), the rule of the idempotency keys
// (sqlutil.IdempotencyTableOf); empty for a table of the deployment.
func tenantColumn(td *ir.TypeDef) string {
	if td.TenantScoped && !td.TenantGlobal {
		return ir.TenantIDColumn
	}
	return ""
}

// renamedColumns are the columns of td's fields a field's snake_case does
// not name (@column, D85), by field.
func renamedColumns(td *ir.TypeDef) map[string]string {
	var out map[string]string
	for _, field := range td.Fields {
		if column := sqlutil.ColumnName(field); column != sqlutil.ColumnNameOf(field.Name) {
			if out == nil {
				out = map[string]string{}
			}
			out[field.Name] = column
		}
	}
	return out
}
