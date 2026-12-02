package agents

import (
	"context"
	"testing"

	"github.com/parable-work/superschematic/runtime/schema/go/access"
	"github.com/parable-work/superschematic/runtime/schema/go/notifications"
	"github.com/parable-work/superschematic/runtime/schema/go/orchestration"
)

func TestInboundChannelFlowsToRunFieldsAndActingContext(t *testing.T) {
	a := &Agents{host: newSQLiteAgentTestHost(t)}

	fields := a.runFields(Request{
		Trigger: TriggerInbound,
		Channel: "sms",
	}, orchestration.Row{"id": "agent-1"}, nil)
	input, ok := fields["input"].(map[string]any)
	if !ok {
		t.Fatalf("runFields input = %T (%v), want map[string]any", fields["input"], fields["input"])
	}
	if got := input["channel"]; got != "sms" {
		t.Fatalf("runFields input[channel] = %v, want sms", got)
	}

	// runChannel reads both map input (Postgres) and JSON-text input (SQLite).
	if got := runChannel(orchestration.Row{"input": map[string]any{"channel": "sms"}}); got != "sms" {
		t.Fatalf("runChannel(map) = %q, want sms", got)
	}
	if got := runChannel(orchestration.Row{"input": `{"channel":"email"}`}); got != "email" {
		t.Fatalf("runChannel(json) = %q, want email", got)
	}
	if got := runChannel(orchestration.Row{}); got != "" {
		t.Fatalf("runChannel(empty) = %q, want empty", got)
	}

	var seenChannel string
	principal := RunPrincipal{
		Principal: orchestration.Principal{
			Principal: access.Principal{Subject: "run-1", Kind: "agent"},
		},
	}
	err := a.acting(context.Background(), principal, orchestration.Row{"input": `{"channel":"sms"}`}, func(ctx context.Context, _ orchestration.Host) error {
		seenChannel = notifications.ChannelOf(ctx)
		return nil
	})
	if err != nil {
		t.Fatalf("acting with channel: %v", err)
	}
	if seenChannel != "sms" {
		t.Fatalf("acting ctx channel = %q, want sms", seenChannel)
	}

	seenChannel = "stale"
	err = a.acting(context.Background(), principal, orchestration.Row{}, func(ctx context.Context, _ orchestration.Host) error {
		seenChannel = notifications.ChannelOf(ctx)
		return nil
	})
	if err != nil {
		t.Fatalf("acting without channel: %v", err)
	}
	if seenChannel != "" {
		t.Fatalf("acting ctx channel without inbound channel = %q, want empty", seenChannel)
	}
}
