package tsrestgen

import (
	"fmt"
	"strings"

	"github.com/parable-work/superschematic/internal/generator/apigen"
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

// WorkerMCPTasks is a worker of the @mcpTasks("work") queue, whose
// handler runs the endpoint's durable tasks (mcpTaskRunner).
const WorkerMCPTasks = "mcpTasks"

// DepsMCPTasks are the @mcpTasks tables of the API's database: the task
// table's names and the work queue's class.
type DepsMCPTasks struct {
	Tasks MCPTable
	Work  string
}

// DepsMCPEvents are the @mcpEvents tables of the API's database: the log's
// names, and the subscriptions' names, nil for none.
type DepsMCPEvents struct {
	Log           MCPTable
	Subscriptions *MCPTable
}

// MCPTable is an expanded table's names: its class, its SQL table, and
// each column by the member the runtime's table interface names it.
type MCPTable struct {
	Type    string
	Table   string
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
	b.WriteString("table: " + tsString(t.Table) + ", columns: { " + strings.Join(cols, ", ") + " } }")
	return b.String()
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
			out = append(out, "type McpEventSubscriptionTable")
		}
		out = append(out, "mcpEventAuthorizer", "type McpEventRequirement", "type PermissionMatcher", "type SqlMcpEventStoreOptions")
	}
	if o.DurableMCPTasks() {
		out = append(out, "SqlMcpTaskStore", "type McpTaskTable")
	}
	if len(out) > 0 {
		out = append(out, "type McpStoreDatabase")
	}
	return out
}
