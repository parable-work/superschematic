package tsrestgen

import (
	"fmt"
	"slices"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	"github.com/parable-work/superschematic/internal/generator/tsgen"
)

// The durable MCP task and event sets of an API's MCP endpoint (SEP-2663,
// SEP-3415, #1106): when the API's database declares @mcpTasks("tasks")
// and @queue() @mcpTasks("work"), and the endpoint serves a tool of an
// @mcp({ task }) operation, mcp.ts exports mcpTaskStore, the runtime's
// SqlMcpTaskStore over the expanded task table, which writes each step of
// a task to the work queue; a @worker of that queue runs the tasks
// (WorkerMCPTasks). When the database declares @mcpEvents("log") and the
// endpoint serves an event, mcp.ts exports mcpEventStore, the runtime's
// SqlMcpEventStore over the expanded log, and the subscriptions table
// when the database declares one. The server passes both as
// options.mcp.tasks and options.mcp.events. An API with neither writes
// mcp.ts as before.
//
// When the database also declares @queue() @mcpEvents("deliveries") and an
// event takes webhook delivery, the event set fans each occurrence out
// into the deliveries queue, and mcp.ts exports mcpEventDeliverer, which a
// @worker of that queue hands each delivery to (WorkerMCPDeliveries): it
// signs the occurrence and POSTs it under the webhook target policy. When
// an @mcpEvents(Table) set's @mcpEvent is a DB @event, its payload an
// object type, and the database has a notifier, mcp.ts exports
// mcpEventSources, and withRuntime writes each such event the notifier
// routes into the log, in the routing transaction, its row projected into
// the payload with its secrets masked (mcpEventBridge), as the Go server's
// bridge does.

// WorkerMCPTasks is a worker of the @mcpTasks("work") queue, whose
// handler runs the endpoint's durable tasks (mcpTaskRunner).
const WorkerMCPTasks = sqlutil.RuntimeMCPTasks

// WorkerMCPDeliveries is a worker of the @mcpEvents("deliveries") queue,
// whose handler POSTs each webhook delivery (mcpWebhookDeliverer).
const WorkerMCPDeliveries = sqlutil.RuntimeMCPDeliveries

// DepsMCPTasks are the @mcpTasks tables of the API's database: the task
// table's names and the work queue's class.
type DepsMCPTasks struct {
	Tasks MCPTable
	Work  string
}

// DepsMCPEvents are the @mcpEvents tables of the API's database: the log's
// names, the subscriptions' names, nil for none, and the deliveries
// queue's class, empty for none.
type DepsMCPEvents struct {
	Log           MCPTable
	Subscriptions *MCPTable
	Deliveries    string
}

// MCPTable is an expanded table's names: its class, its SQL table, and
// each column by the member the runtime's table interface names it.
// Tenant is the tenant column of a tenant-scoped @mcpEvents table (#1166)
// or @mcpTasks table (#1269), empty for one of the deployment.
type MCPTable struct {
	Type    string
	Table   string
	Tenant  string
	Columns []MCPColumn
}

// MCPColumn is one column: the runtime's member and the SQL name.
type MCPColumn struct {
	Member string
	Column string
}

// literal is the table as the runtime's McpTaskTable, McpEventLogTable or
// McpEventSubscriptionTable, with its type when withType is set.
func (t MCPTable) literal(withType bool) string {
	cols := make([]string, 0, len(t.Columns))
	for _, c := range t.Columns {
		cols = append(cols, c.Member+": "+tsString(c.Column))
	}
	var b strings.Builder
	b.WriteString("{ ")
	if withType {
		b.WriteString("type: " + tsString(t.Type) + ", ")
	}
	b.WriteString("table: " + tsString(t.Table) + ", ")
	if t.Tenant != "" {
		b.WriteString("tenant: " + tsString(t.Tenant) + ", ")
	}
	b.WriteString("columns: { " + strings.Join(cols, ", ") + " } }")
	return b.String()
}

// WebhookMCPEvents reports whether the event set fans occurrences out to
// webhook subscriptions: it is durable, the database declares the
// subscriptions and the deliveries queue, and an event takes webhook
// delivery.
func (o *APIOutput) WebhookMCPEvents() bool {
	if !o.DurableMCPEvents() || o.Deps.MCPEvents.Subscriptions == nil || o.Deps.MCPEvents.Deliveries == "" {
		return false
	}
	for _, ev := range o.MCP.Events {
		if slices.Contains(ev.DeliveryModes, "webhook") {
			return true
		}
	}
	return false
}

// MCPEventBridgeSubscribers reports whether the notifier's bridge fans
// webhooks out, and so takes RuntimeOptions.mcpEvents, whose
// subscriberPrincipal narrows each subscriber to what it holds now.
func (o *APIOutput) MCPEventBridgeSubscribers() bool {
	return o.WebhookMCPEvents() && len(o.MCPEventSources()) > 0
}

// MCPEventIdentitySubscribers reports whether runtime.ts narrows the
// bridge's webhook subscribers by the identity store over Deps.db, by
// default: the API signs its users in with the identity runtime over its
// own database.
func (o *APIOutput) MCPEventIdentitySubscribers() bool {
	return o.MCPEventBridgeSubscribers() && o.Identity != nil && o.Identity.AuthDB == o.Deps.Database && (o.DepsPool() || o.DepsSQLite())
}

// MCPEventDeliveriesConst is the name the database's types export the
// deliveries queue's definition as.
func (o *APIOutput) MCPEventDeliveriesConst() string {
	return tsgen.QueueConst(o.Deps.MCPEvents.Deliveries)
}

// MCPEventSource is an event the notifier bridges into the log from a
// database @event (#1106): the MCP event's name, the @event's table and
// kind, and View, the payload's object type, which the row is projected
// into with its secrets masked (maskSecrets<View>).
type MCPEventSource struct {
	Name  string
	Table string
	Kind  string
	View  string
}

// MCPEventSources are the events the notifier bridges, as the Go
// server's: each @mcpEvent of an @mcpEvents(Table) set whose payload is
// an object type, when the endpoint keeps its events durably and the
// database has a notifier; none otherwise.
func (o *APIOutput) MCPEventSources() []MCPEventSource {
	if !o.DurableMCPEvents() || !o.HasNotifier() {
		return nil
	}
	var out []MCPEventSource
	for _, ev := range o.MCPEventSettings {
		if ev.Subscribable || ev.Table == "" || ev.Event == "" || ev.View == "" {
			continue
		}
		out = append(out, MCPEventSource{Name: ev.Name, Table: ev.Table, Kind: ev.Event, View: ev.View})
	}
	return out
}

// MCPEventSourceViews are the payload types of MCPEventSources, each once,
// sorted.
func (o *APIOutput) MCPEventSourceViews() []string {
	var views []string
	for _, src := range o.MCPEventSources() {
		if !slices.Contains(views, src.View) {
			views = append(views, src.View)
		}
	}
	slices.Sort(views)
	return views
}

// MCPEventSetting is what the store keeps of an event beside its
// definition: how long its occurrences are kept, a webhook subscription
// lasts at most, and what its reader must be: signed in, and holding one
// of its operation's permissions, as the operation's route asks.
type MCPEventSetting struct {
	Name                 string
	RetentionSeconds     int
	WebhookMaxTTLSeconds int
	RequiresAuth         bool
	RequiredPerms        []string
	// Table, Event and View: an event of an @mcpEvents(Table) set (not
	// Subscribable) is the DB @event Event of Table, its row projected
	// into View, the payload's object type.
	Subscribable bool
	Table        string
	Event        string
	View         string
}

// mcpEventSettings are the settings of api's events.
func mcpEventSettings(api *apigen.APIOutput) []MCPEventSetting {
	var out []MCPEventSetting
	for _, ev := range api.MCPEvents {
		out = append(out, MCPEventSetting{
			Name:                 ev.Name,
			RetentionSeconds:     ev.RetentionSeconds,
			WebhookMaxTTLSeconds: ev.WebhookMaxTTLSeconds,
			RequiresAuth:         ev.RequiresAuth,
			RequiredPerms:        ev.RequiredPerms,
			Subscribable:         ev.Subscribable,
			Table:                ev.Table,
			Event:                ev.Event,
			View:                 ev.View,
		})
	}
	return out
}

// HasMCPTaskTools reports whether the endpoint serves a tool of an
// @mcp({ task }) operation.
func (o *APIOutput) HasMCPTaskTools() bool {
	if o.MCP == nil {
		return false
	}
	for _, tool := range o.MCP.Tools {
		if tool.Task != nil {
			return true
		}
	}
	return false
}

// DurableMCPTasks reports whether mcp.ts exports mcpTaskStore: the
// endpoint serves a task tool and the database declares both @mcpTasks
// parts.
func (o *APIOutput) DurableMCPTasks() bool {
	return o.Deps.MCPTasks != nil && o.HasMCPTaskTools()
}

// DurableMCPEvents reports whether mcp.ts exports mcpEventStore: the
// endpoint serves an event and the database declares @mcpEvents("log").
func (o *APIOutput) DurableMCPEvents() bool {
	return o.MCP != nil && len(o.MCP.Events) > 0 && o.Deps.MCPEvents != nil
}

// MCPTaskTableLiteral is the task table's names, the runtime's McpTaskTable.
func (o *APIOutput) MCPTaskTableLiteral() string { return o.Deps.MCPTasks.Tasks.literal(false) }

// MCPTaskWorkConst is the name the database's types export the work
// queue's definition as.
func (o *APIOutput) MCPTaskWorkConst() string { return tsgen.QueueConst(o.Deps.MCPTasks.Work) }

// MCPEventLogLiteral is the log's names, the runtime's McpEventLogTable.
func (o *APIOutput) MCPEventLogLiteral() string { return o.Deps.MCPEvents.Log.literal(false) }

// MCPEventSubscriptionsLiteral is the subscriptions' names, the runtime's
// McpEventSubscriptionTable; empty for a database without the table.
func (o *APIOutput) MCPEventSubscriptionsLiteral() string {
	if o.Deps.MCPEvents.Subscriptions == nil {
		return ""
	}
	return o.Deps.MCPEvents.Subscriptions.literal(true)
}

// MCPEventRetentionLiteral is each event's retention in seconds, and
// MCPEventWebhookMaxTTLLiteral each one's longest webhook subscription.
func (o *APIOutput) MCPEventRetentionLiteral() string {
	return o.mcpEventSecondsLiteral(func(s MCPEventSetting) int { return s.RetentionSeconds })
}

func (o *APIOutput) MCPEventWebhookMaxTTLLiteral() string {
	return o.mcpEventSecondsLiteral(func(s MCPEventSetting) int { return s.WebhookMaxTTLSeconds })
}

func (o *APIOutput) mcpEventSecondsLiteral(of func(MCPEventSetting) int) string {
	var parts []string
	for _, s := range o.MCPEventSettings {
		if v := of(s); v > 0 {
			parts = append(parts, fmt.Sprintf("%s: %d", tsString(s.Name), v))
		}
	}
	if len(parts) == 0 {
		return "{}"
	}
	return "{ " + strings.Join(parts, ", ") + " }"
}

// MCPEventRequirementsLiteral is what each event that asks anything of
// its reader asks, the runtime's McpEventRequirement by event name, which
// mcpEventAuthorizer checks a reader's principal against as a route's
// authorize does (#1106).
func (o *APIOutput) MCPEventRequirementsLiteral() string {
	var parts []string
	for _, s := range o.MCPEventSettings {
		if !s.RequiresAuth && len(s.RequiredPerms) == 0 {
			continue
		}
		parts = append(parts, fmt.Sprintf("%s: { required: true, permissions: %s }", tsString(s.Name), tsStringList(s.RequiredPerms)))
	}
	if len(parts) == 0 {
		return "{}"
	}
	return "{ " + strings.Join(parts, ", ") + " }"
}

// MCPDurableImports are what mcp.ts imports of the runtime's ./mcp beside
// its tools' types.
func (o *APIOutput) MCPDurableImports() []string {
	var out []string
	if o.DurableMCPEvents() {
		out = append(out, "SqlMcpEventStore", "type McpEventLogTable")
		if o.Deps.MCPEvents.Subscriptions != nil {
			out = append(out, "type McpEventSubscriptionTable", "loadWebhookPolicy")
		}
		out = append(out, "mcpEventAuthorizer", "type McpEventRequirement", "type PermissionMatcher", "type SqlMcpEventStoreOptions")
		if o.WebhookMCPEvents() {
			out = append(out, "mcpWebhookDeliverer", "type McpWebhookDeliverer", "type McpWebhookDelivererOptions", "mcpEventSubscriberPrincipalOf", "type McpEventSubscriberLookup")
		}
		if o.HasWebhookEndpointService() {
			out = append(out, "WebhookEndpoints", "type WebhookEndpointsOptions")
		}
		if len(o.MCPEventSources()) > 0 {
			out = append(out, "type McpEventSource")
		}
	}
	if o.DurableMCPTasks() {
		out = append(out, "SqlMcpTaskStore", "type McpTaskTable")
	}
	if len(out) > 0 {
		out = append(out, "type McpStoreDatabase")
	}
	return out
}
