package servergen

import (
	"strings"
	"testing"
)

// TestRustMcpOptionsWireTheDurableStores: an API whose database keeps MCP
// tasks and events (#1106) passes Wired's task set and event set to its
// endpoint, the event set on the database's SubscriptionHub on Postgres,
// and one that keeps neither passes no options of them.
func TestRustMcpOptionsWireTheDurableStores(t *testing.T) {
	for _, c := range []struct {
		name   string
		wiring RustWiring
		want   []string
	}{
		{"postgres", RustWiring{Wired: "api_wired", McpTasks: true, McpEvents: true, McpEventsHub: "db_subscriptions"}, []string{
			".with_tasks(api_wired.mcp_tasks())",
			".with_events(api_wired.mcp_events_on(&db_subscriptions))",
		}},
		{"sqlite", RustWiring{Wired: "api_wired", McpTasks: true, McpEvents: true}, []string{
			".with_tasks(api_wired.mcp_tasks())",
			".with_events(api_wired.mcp_events())",
		}},
		{"events alone", RustWiring{Wired: "api_wired", McpEvents: true}, []string{
			".with_events(api_wired.mcp_events())",
		}},
	} {
		api := &RustAPI{Wiring: &c.wiring}
		if !api.WiresMcp() {
			t.Errorf("%s: WiresMcp is false", c.name)
		}
		got := api.McpOptions("        ")
		for _, want := range c.want {
			if !strings.Contains(got, want) {
				t.Errorf("%s: McpOptions lacks %s:\n%s", c.name, want, got)
			}
		}
		if !c.wiring.McpTasks && strings.Contains(got, "with_tasks") {
			t.Errorf("%s: McpOptions passes a task set:\n%s", c.name, got)
		}
	}
	if api := (&RustAPI{Wiring: &RustWiring{Wired: "api_wired"}}); api.WiresMcp() {
		t.Errorf("no MCP store: WiresMcp is true")
	}
}
