package tsreader

import (
	"strings"
	"testing"
)

// TestMCPEventOperationLoadsWithoutRest verifies that an @mcpEvent method
// inside an @mcpEvents operation set does not require @rest or
// @manualRouteRegistration, while plain operations without any of those
// decorators are still refused.
func TestMCPEventOperationLoadsWithoutRest(t *testing.T) {
	src := `import { mcpEvent, mcpEvents } from "@superschematic/api";

export class Ticket {
  id: string;
}

export class TicketView {
  id: string;
}

@mcpEvents(Ticket)
export class TicketEvents {
  @mcpEvent({ name: "ticket.created", event: "created", modes: ["poll", "push"] })
  created(): TicketView {
    throw new Error("schema declaration only");
  }
}
`
	dir := decoratorTestService(t, "API", map[string]string{"src/events.schema.ts": src})
	schema, _, _, err := LoadServiceWithConfig(dir)
	if err != nil {
		t.Fatalf("LoadServiceWithConfig(@mcpEvents): %v", err)
	}
	op := operationNamed(t, schema, "created")
	if op.MCPEvent == nil || op.MCPEvent.Name != "ticket.created" {
		t.Fatalf("created.MCPEvent = %+v, want name ticket.created", op.MCPEvent)
	}
	if op.HTTPMethod != "" {
		t.Errorf("created.HTTPMethod = %q, want empty", op.HTTPMethod)
	}

	plainSrc := `export class TicketView {
  id: string;
}

export class Tickets {
  broken(): TicketView {
    throw new Error("schema declaration only");
  }
}
`
	plainDir := decoratorTestService(t, "API", map[string]string{"src/plain.schema.ts": plainSrc})
	if _, _, _, err := LoadServiceWithConfig(plainDir); err == nil || !strings.Contains(err.Error(), "needs @rest") {
		t.Fatalf("plain operation without @rest/@mcpEvent: got %v, want error containing %q", err, "needs @rest")
	}
}
