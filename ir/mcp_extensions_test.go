package ir

import (
	"encoding/json"
	"testing"
)

func TestOperationMCPTaskJSONRoundTrip(t *testing.T) {
	poll := 1500
	ttl := 3600
	cancellable := false
	in := OperationMCP{
		Handle:     "generate_report",
		Invocation: MCPInvocation{Key: "invocationPolicy", Value: "auto"},
		Task: &MCPTaskConfig{
			Mode:           MCPTaskModeRequired,
			PollIntervalMs: &poll,
			TTLSeconds:     &ttl,
			Cancellable:    &cancellable,
		},
	}
	if err := ValidateOperationMCP(&in); err != nil {
		t.Fatalf("ValidateOperationMCP failed: %v", err)
	}
	data, err := json.Marshal(in)
	if err != nil {
		t.Fatalf("MarshalJSON failed: %v", err)
	}
	var got OperationMCP
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatalf("UnmarshalJSON failed: %v", err)
	}
	if got.Task == nil || got.Task.Mode != MCPTaskModeRequired || got.Task.EffectivePollIntervalMs() != 1500 || got.Task.EffectiveTTLSeconds() != 3600 || got.Task.EffectiveCancellable() {
		t.Fatalf("unexpected task round-trip: %+v", got.Task)
	}
}

func TestValidateOperationMCPRejectsTaskOnHidden(t *testing.T) {
	hidden := OperationMCP{
		Hidden:       true,
		HiddenReason: "internal only",
		Task:         &MCPTaskConfig{Mode: MCPTaskModeOptional},
	}
	if err := ValidateOperationMCP(&hidden); err == nil {
		t.Fatal("expected error for task on hidden @mcp operation")
	}
}

func TestValidateMCPEventConfig(t *testing.T) {
	valid := &MCPEventConfig{
		Name:  "ticket.assigned",
		Event: "ticket.assigned",
	}
	if err := ValidateMCPEventConfig(valid); err != nil {
		t.Fatalf("expected valid default config, got %v", err)
	}
	modes := valid.EffectiveModes()
	if len(modes) != 2 || modes[0] != MCPEventModePoll || modes[1] != MCPEventModePush {
		t.Fatalf("expected default modes [poll push], got %v", modes)
	}

	ttl := 3600
	badWebhookTTL := &MCPEventConfig{
		Name:                 "ticket.assigned",
		Event:                "ticket.assigned",
		Modes:                []string{MCPEventModePoll},
		WebhookMaxTTLSeconds: &ttl,
	}
	if err := ValidateMCPEventConfig(badWebhookTTL); err == nil {
		t.Fatal("expected error for webhookMaxTtlSeconds without webhook mode")
	}

	okWebhook := &MCPEventConfig{
		Name:                 "ticket.assigned",
		Event:                "ticket.assigned",
		Modes:                []string{MCPEventModePoll, MCPEventModePush, MCPEventModeWebhook},
		WebhookMaxTTLSeconds: &ttl,
	}
	if err := ValidateMCPEventConfig(okWebhook); err != nil {
		t.Fatalf("expected valid webhook config, got %v", err)
	}
}

func TestValidateSubscribableMCPEvent(t *testing.T) {
	snap := &SubscribableConfig{
		Mode:     SubscribableModeSnapshot,
		MCPEvent: &SubscribableMCPEventConfig{Name: "orders.changed"},
	}
	if errs := ValidateSubscribableConfig("Orders.list", snap); len(errs) == 0 {
		t.Fatal("expected error for mcpEvent on snapshot @subscribable")
	}

	delta := &SubscribableConfig{
		Mode:        SubscribableModeDelta,
		CursorField: "updatedAt",
		MCPEvent:    &SubscribableMCPEventConfig{Name: "orders.changed"},
	}
	if errs := ValidateSubscribableConfig("Orders.list", delta); len(errs) != 0 {
		t.Fatalf("expected valid delta mcpEvent, got %v", errs)
	}
}
