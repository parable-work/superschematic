package apigen

import (
	"maps"
	"slices"
	"strconv"
	"strings"
)

// The MCP endpoint of a Go API (outputs.api.mcp, D81, D116, #660): mcp.go
// holds the tool table the TypeScript and Rust routers hold (mcptools),
// each tool with its route's method and path, and mounts the HTTP
// runtime's mcp endpoint over it at POST, GET and DELETE /api/mcp. A call
// of a tool is a request to its route through the API's own router, as
// the caller the endpoint's request authenticated; tools/list offers a
// tool whose route's permission check lets the caller through; and a tool
// that asks runs once the person confirms the call (D93), after its
// route's steps and decoding, stopped before the implementation, admit it
// (D98). The generator package builds GoMCP, since mcptools imports this
// package.

// MCPFile is the file of the API package that holds its MCP endpoint.
const MCPFile = "mcp.go"

// GoMCP is what mcp.go is written from.
type GoMCP struct {
	// ToolsJSON is the tool table, as JSON: the runtime's RouteTool.
	ToolsJSON string
	// RequiresAuth is true when a route of the API needs a caller, so the
	// endpoint does too.
	RequiresAuth bool
	// Tools are the tools, in the table's order.
	Tools []GoMCPTool
	// Confirming are the handles of the tools that ask (D93).
	Confirming []string
	// Left are the visible tools left out, by handle, with why.
	Left []string
	// ConfirmationKey is the field of the API's EnvConfig that holds the
	// key the endpoint signs confirmations with: the @envVars secret
	// outputs.api.mcpConfirmationKey names; empty when no tool asks.
	ConfirmationKey string
	// Instructions is outputs.api.mcpInstructions: domain guidance returned
	// to MCP clients on initialize unless Config.MCP.Instructions sets one.
	Instructions string
	// EventsJSON is the SEP-3415 MCP events table as JSON, empty when no
	// @mcpEvents / @subscribable({ mcpEvent }) declarations exist.
	EventsJSON string
	// Tasks are the tables the durable task set keeps the endpoint's tasks
	// in (#1106): nil when no tool is task-enabled.
	Tasks *GoMCPTasks
	// Events are the tables the durable event set keeps the endpoint's
	// events in (#1106): nil when the API declares no event.
	Events *GoMCPEvents
}

// GoMCPTasks are the tables of the API database's @mcpTasks("tasks") and
// @queue() @mcpTasks("work") (#1106), with each column a field's
// snake_case does not name, by field.
type GoMCPTasks struct {
	Database    string
	Tasks       string
	TaskColumns map[string]string
	// WorkQueue is the work class's name, whose ORM queue the server's
	// worker claims (<WorkQueue>Queue, New<WorkQueue>SQLiteQueue), and
	// Work its table.
	WorkQueue   string
	Work        string
	WorkColumns map[string]string
	// TaskTenant and WorkTenant are the tenant column of each table
	// tenancy scopes, empty for a table of the deployment (#1269).
	TaskTenant string
	WorkTenant string
}

// GoMCPEvents are the tables of the API database's @mcpEvents("log") and
// @mcpEvents("subscriptions") (#1106), with each column a field's
// snake_case does not name, by field, and each event's retention, webhook
// TTL and access.
type GoMCPEvents struct {
	Database   string
	Log        string
	LogColumns map[string]string
	// Subscriptions is empty when the database declares no webhook
	// backing; SubscriptionType is its class, whose sealed secret's
	// envelope is bound to it.
	Subscriptions       string
	SubscriptionType    string
	SubscriptionColumns map[string]string
	// Endpoints is true when the subscriptions also hold the webhook
	// endpoints another system registers over REST
	// (@mcpEvents("subscriptions", { endpoints: true }), #821). Registers is
	// true when this API serves their operations, a set of
	// @webhookEndpointOperations, whose managePermission is
	// ManagePermission: mcp.go then has MCPWebhookEndpoints.
	Endpoints        bool
	Registers        bool
	ManagePermission string
	// FieldKeys is the field of the API's EnvConfig that holds the keys a
	// webhook's signing secret is sealed with: Deps.FieldKeys, set when
	// Subscriptions is.
	FieldKeys string
	// Deliveries is the table of @queue() @mcpEvents("deliveries"), and
	// DeliveryQueue its class, whose ORM queue the server's deliveries
	// worker claims (<DeliveryQueue>Queue, New<DeliveryQueue>SQLiteQueue);
	// empty when the database declares none.
	Deliveries      string
	DeliveryQueue   string
	DeliveryColumns map[string]string
	// Bridge are the events the notifier's routes bridge into the log
	// from the database's @event (#1106): each @mcpEvent of an
	// @mcpEvents(Table) set whose payload is an object type and whose
	// Table declares its @event, when the database has the notifier's
	// dispatch queue. UserRoles is true when the database holds its
	// users' roles, which narrow a user's webhook subscription.
	Bridge    []GoMCPEventSource
	UserRoles bool
	Events    []GoMCPEvent
	// LogTenant, SubscriptionTenant and DeliveryTenant are the tenant
	// column of each table tenancy scopes, empty for a table of the
	// deployment (#1166).
	LogTenant          string
	SubscriptionTenant string
	DeliveryTenant     string
}

// GoMCPEvent is an event's retention, webhook TTL and access, and
// whether it offers webhook delivery.
type GoMCPEvent struct {
	Name                 string
	RetentionSeconds     int
	WebhookMaxTTLSeconds int
	RequiresAuth         bool
	Permissions          []string
	Webhook              bool
}

// GoMCPEventSource is an event the bridge appends from a database @event:
// the MCP event's name, the @event's table and kind, and the payload type
// a row is projected into.
type GoMCPEventSource struct {
	Name  string
	Table string
	Kind  string
	View  string
}

// Bridged reports whether the notifier bridges database events into the
// log.
func (e *GoMCPEvents) Bridged() bool { return e != nil && len(e.Bridge) > 0 }

// Webhooks reports whether the server delivers webhooks: an event offers
// them, and the database has the subscriptions and the deliveries queue,
// whose secrets the field keys open.
func (e *GoMCPEvents) Webhooks() bool {
	if !e.Sealed() || e.Deliveries == "" {
		return false
	}
	return slices.ContainsFunc(e.Events, func(ev GoMCPEvent) bool { return ev.Webhook })
}

// PermitEndpoint is the event as the auth provider's routePermissions
// snippet reads a route: what the event's Permits run (#1106).
func (e GoMCPEvent) PermitEndpoint() EndpointInfo {
	return EndpointInfo{Name: e.Name, RequiresAuth: e.RequiresAuth, RequiredPerms: e.Permissions}
}

// ManageEndpoint is the webhook endpoints' managePermission as the auth
// provider's routePermissions snippet reads a route (#821).
func (e *GoMCPEvents) ManageEndpoint() EndpointInfo {
	return EndpointInfo{RequiresAuth: true, RequiredPerms: []string{e.ManagePermission}}
}

// permits reports whether mcp.go runs the auth provider's routePermissions
// snippet for the event set: for an event's Permits, or for who manages the
// webhook endpoints (#821).
func (e *GoMCPEvents) permits() bool {
	if e == nil {
		return false
	}
	return e.ManagePermission != "" || slices.ContainsFunc(e.Events, func(ev GoMCPEvent) bool { return len(ev.Permissions) > 0 })
}

// Sealed reports whether the event set seals webhook secrets: the API's
// MCPEventStore then takes the field keys.
func (e *GoMCPEvents) Sealed() bool { return e != nil && e.Subscriptions != "" && e.FieldKeys != "" }

// HasAccess reports whether an event needs a caller or permissions.
func (e *GoMCPEvents) HasAccess() bool {
	for _, ev := range e.Events {
		if ev.RequiresAuth || len(ev.Permissions) > 0 {
			return true
		}
	}
	return false
}

// Literal is the tables as a runtimemcp.TaskTables literal.
func (t *GoMCPTasks) Literal() string {
	out := "runtimemcp.TaskTables{" + tableMembers("Tasks", t.Tasks, "TaskColumns", t.TaskColumns) + ", " + tableMembers("Work", t.Work, "WorkColumns", t.WorkColumns)
	for _, tenant := range []struct{ member, column string }{{"TaskTenant", t.TaskTenant}, {"WorkTenant", t.WorkTenant}} {
		if tenant.column != "" {
			out += ", " + tenant.member + ": " + strconv.Quote(tenant.column)
		}
	}
	return out + "}"
}

// Literal is the tables as a runtimemcp.EventTables literal.
func (e *GoMCPEvents) Literal() string {
	out := "runtimemcp.EventTables{" + tableMembers("Log", e.Log, "LogColumns", e.LogColumns)
	if e.Subscriptions != "" {
		out += ", " + tableMembers("Subscriptions", e.Subscriptions, "SubscriptionColumns", e.SubscriptionColumns) + ", SubscriptionType: " + strconv.Quote(e.SubscriptionType)
		if e.Endpoints {
			out += ", Endpoints: true"
		}
	}
	if e.Deliveries != "" {
		out += ", " + tableMembers("Deliveries", e.Deliveries, "DeliveryColumns", e.DeliveryColumns)
	}
	for _, tenant := range []struct{ member, column string }{{"LogTenant", e.LogTenant}, {"SubscriptionTenant", e.SubscriptionTenant}, {"DeliveryTenant", e.DeliveryTenant}} {
		if tenant.column != "" {
			out += ", " + tenant.member + ": " + strconv.Quote(tenant.column)
		}
	}
	return out + "}"
}

// tableMembers are a table's members of a runtimemcp tables literal: its
// name, and its columns when a field's snake_case does not name one.
func tableMembers(table, name, columns string, byField map[string]string) string {
	out := table + ": " + strconv.Quote(name)
	if len(byField) == 0 {
		return out
	}
	members := make([]string, 0, len(byField))
	for _, field := range slices.Sorted(maps.Keys(byField)) {
		members = append(members, strconv.Quote(field)+": "+strconv.Quote(byField[field]))
	}
	return out + ", " + columns + ": map[string]string{" + strings.Join(members, ", ") + "}"
}

// EventsSealed reports whether the event set seals webhook secrets.
func (m *GoMCP) EventsSealed() bool { return m.Events.Sealed() }

// EventsBridged reports whether mcp.go holds the bridge of database
// events into the log, which Wire gives the notifier.
func (m *GoMCP) EventsBridged() bool { return m != nil && m.Events.Bridged() }

// EventsWebhooks reports whether mcp.go holds the webhook deliveries'
// handler.
func (m *GoMCP) EventsWebhooks() bool { return m != nil && m.Events != nil && m.Events.Webhooks() }

// EventsRegister reports whether mcp.go holds the service of the webhook
// endpoints' operations (#821).
func (m *GoMCP) EventsRegister() bool { return m != nil && m.Events != nil && m.Events.Registers }

// HasStores reports whether mcp.go builds a durable task or event set.
func (m *GoMCP) HasStores() bool { return m.Tasks != nil || m.Events != nil }

// GoMCPTool is one tool of mcp.go: its handle and its route's endpoint.
type GoMCPTool struct {
	Name     string
	Endpoint EndpointInfo
}

// HasServiceClause reports whether the tool's route declares @requireService
// or @allowService.
func (t GoMCPTool) HasServiceClause() bool { return t.Endpoint.ServiceCallers != nil }

// AllowsService reports whether the tool's route declares @allowService, whose
// serviceauth.AllowOr middleware wraps its end-user permission check so a
// listed service caller stands in for the end user.
func (t GoMCPTool) AllowsService() bool {
	return t.Endpoint.ServiceCallers != nil && t.Endpoint.ServiceCallers.Mode == "allow"
}

// Permitted reports whether tools/list asks the tool's route's standalone
// permission check of the caller: its route has RequiredPerms and is not
// wrapped inside @allowService's ServicePermits entry.
func (t GoMCPTool) Permitted() bool {
	return len(t.Endpoint.RequiredPerms) > 0 && !t.AllowsService()
}

// ProbeChecked reports whether the tool's pre-check (D98) runs its route's
// middleware controls against a probe handler stopping before the manual or
// identity handler, rather than dispatching through the router's CheckContext
// hook.
func (t GoMCPTool) ProbeChecked() bool {
	return t.Endpoint.ManualRouteRegistration || t.Endpoint.IdentityOperation != ""
}

// RouteChecked reports whether the tool's pre-check (D98) dispatches through
// its generated route handler's CheckContext hook.
func (t GoMCPTool) RouteChecked() bool { return !t.ProbeChecked() }

// Checked reports whether the tool has a route pre-check before confirmation
// (D98): true for every tool, either through its generated handler's
// CheckContext hook or, for manual and identity routes, through CheckHandlers.
func (t GoMCPTool) Checked() bool { return true }

// ProviderPermits reports whether any tool emits the auth provider's
// routePermissions snippet (in Permits, ServicePermits, or CheckHandlers,
// an event's Permits, or who manages the webhook endpoints),
// whose imports mcp.go then takes.
func (m *GoMCP) ProviderPermits() bool {
	for _, tool := range m.Tools {
		if len(tool.Endpoint.RequiredPerms) > 0 && tool.Endpoint.IdentityOperation == "" {
			return true
		}
	}
	return m.Events.permits()
}

// WithEventPermits is o as the auth provider's routesImports snippet reads
// it in mcp.go: with HasPermissionEndpoints also when only the event set
// runs the provider's routePermissions (#1106).
func (o *APIOutput) WithEventPermits() *APIOutput {
	if o.HasPermissionEndpoints || o.MCP == nil || !o.MCP.Events.permits() {
		return o
	}
	c := *o
	c.HasPermissionEndpoints = true
	return &c
}

// HasServicePermits reports whether any tool has a service clause checked in
// ServicePermits.
func (m *GoMCP) HasServicePermits() bool {
	for _, tool := range m.Tools {
		if tool.HasServiceClause() {
			return true
		}
	}
	return false
}

// HasProbeChecks reports whether any tool uses CheckHandlers' middleware probe
// (manual or identity routes).
func (m *GoMCP) HasProbeChecks() bool {
	for _, tool := range m.Tools {
		if tool.ProbeChecked() {
			return true
		}
	}
	return false
}

// HasProbeIdempotent reports whether any probe-checked tool is @idempotent and
// therefore imports the idempotency runtime in mcp.go.
func (m *GoMCP) HasProbeIdempotent() bool {
	for _, tool := range m.Tools {
		if tool.ProbeChecked() && tool.Endpoint.Idempotent != nil {
			return true
		}
	}
	return false
}

// IdentityPermits reports whether a tool's permission check is the
// identity runtime's.
func (m *GoMCP) IdentityPermits() bool {
	for _, tool := range m.Tools {
		if tool.Permitted() && tool.Endpoint.IdentityOperation != "" {
			return true
		}
	}
	return false
}

// HasChecked reports whether a tool stops at its route's check.
func (m *GoMCP) HasChecked() bool {
	for _, tool := range m.Tools {
		if tool.Checked() {
			return true
		}
	}
	return false
}

// ToolsLiteral is the tool table as a Go raw string literal, a backtick
// it holds written as a quoted one between two.
func (m *GoMCP) ToolsLiteral() string {
	return "`" + strings.ReplaceAll(m.ToolsJSON, "`", "` + \"`\" + `") + "`"
}

// EventsLiteral is the SEP-3415 event table as a Go raw string literal.
func (m *GoMCP) EventsLiteral() string {
	return "`" + strings.ReplaceAll(m.EventsJSON, "`", "` + \"`\" + `") + "`"
}

// ConfirmingList names the tools that ask, for a doc comment.
func (m *GoMCP) ConfirmingList() string { return strings.Join(m.Confirming, ", ") }

// HasMCP reports whether the API package holds mcp.go.
func (o *APIOutput) HasMCP() bool { return o.MCP != nil }
