package registry

import (
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	ir "github.com/parable-work/superschematic/ir"
)

func TestMCPTaskDecoratorOptions(t *testing.T) {
	reg := New(naming.Naming{})
	spec, ok := reg.Decorator("mcp", TargetOperation)
	if !ok {
		t.Fatal("@mcp decorator not registered")
	}
	op := &ir.FieldDef{Name: "generateReport"}
	err := spec.Apply(Node{Field: op}, []any{map[string]any{
		"handle": "generate_report",
		"task": map[string]any{
			"mode":           "required",
			"pollIntervalMs": 1500,
			"ttl":            "12h",
			"cancellable":    true,
		},
	}}, Site{})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if op.MCP == nil || op.MCP.Task == nil {
		t.Fatalf("expected MCP.Task populated, got %+v", op.MCP)
	}
	if op.MCP.Task.Mode != ir.MCPTaskModeRequired || op.MCP.Task.EffectivePollIntervalMs() != 1500 || op.MCP.Task.EffectiveTTLSeconds() != 43200 || !op.MCP.Task.EffectiveCancellable() {
		t.Fatalf("unexpected MCP.Task: %+v", op.MCP.Task)
	}

	hidden := &ir.FieldDef{Name: "internalOp"}
	if err := spec.Apply(Node{Field: hidden}, []any{map[string]any{
		"hidden": true,
		"reason": "internal",
		"task":   map[string]any{"mode": "optional"},
	}}, Site{}); err == nil {
		t.Fatal("expected error for task on hidden @mcp operation")
	}
}

func TestMCPTasksAndEventsDBDecorators(t *testing.T) {
	reg := New(naming.Naming{})

	tasksSpec, ok := reg.Decorator("mcpTasks", TargetType)
	if !ok {
		t.Fatal("@mcpTasks decorator not registered")
	}
	td := &ir.TypeDef{Name: "McpTask"}
	if err := tasksSpec.Apply(Node{Type: td}, []any{"tasks"}, Site{}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if td.MCPTasks == nil || td.MCPTasks.Part != ir.MCPTasksPartTasks {
		t.Fatalf("unexpected MCPTasks: %+v", td.MCPTasks)
	}
	if err := tasksSpec.Apply(Node{Type: &ir.TypeDef{Name: "Bad"}}, []any{"bogus"}, Site{}); err == nil {
		t.Fatal("expected error for invalid @mcpTasks part")
	}

	eventsDBSpec, ok := reg.Decorator("mcpEvents", TargetType)
	if !ok {
		t.Fatal("@mcpEvents DB decorator not registered")
	}
	evTD := &ir.TypeDef{Name: "McpEventLog"}
	if err := eventsDBSpec.Apply(Node{Type: evTD}, []any{"log"}, Site{}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if evTD.MCPEvents == nil || evTD.MCPEvents.Part != ir.MCPEventsPartLog {
		t.Fatalf("unexpected MCPEvents: %+v", evTD.MCPEvents)
	}
}

func TestMCPEventsAPIDecorators(t *testing.T) {
	reg := New(naming.Naming{})
	setSpec, ok := reg.Decorator("mcpEvents", TargetOperationSet)
	if !ok {
		t.Fatal("@mcpEvents API decorator not registered")
	}
	set := &ir.OperationSet{Name: "TicketEvents"}
	if err := setSpec.Apply(Node{OperationSet: set}, []any{map[string]any{"class": "Ticket"}}, Site{}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !set.IsMCPEvents() || set.MCPEvents.Table != "Ticket" {
		t.Fatalf("unexpected OperationSet.MCPEvents: %+v", set.MCPEvents)
	}

	evSpec, ok := reg.Decorator("mcpEvent", TargetOperation)
	if !ok {
		t.Fatal("@mcpEvent API decorator not registered")
	}
	op := &ir.FieldDef{Name: "ticketAssigned"}
	if err := evSpec.Apply(Node{Field: op}, []any{map[string]any{
		"name":          "ticket.assigned",
		"event":         "ticket.assigned",
		"modes":         []any{"poll", "push", "webhook"},
		"retention":     "48h",
		"webhookMaxTtl": "12h",
	}}, Site{}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if op.MCPEvent == nil || op.MCPEvent.Name != "ticket.assigned" || op.MCPEvent.EffectiveRetentionSeconds() != 48*3600 || op.MCPEvent.EffectiveWebhookMaxTTLSeconds() != 12*3600 {
		t.Fatalf("unexpected op.MCPEvent: %+v", op.MCPEvent)
	}
}
