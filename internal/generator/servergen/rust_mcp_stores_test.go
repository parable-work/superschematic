package servergen

import (
	"strings"
	"testing"
)

// TestRustMcpOptionsWireTheDurableStores: an API whose database keeps MCP
// tasks and events (#1106) passes Wired's task set and event set to its
// endpoint, with the generated runner its tasks' calls run through, the
// event set on the database's SubscriptionHub on Postgres, and one that
// keeps neither passes no options of them.
func TestRustMcpOptionsWireTheDurableStores(t *testing.T) {
	for _, c := range []struct {
		name   string
		wiring RustWiring
		want   []string
	}{
		{"postgres", RustWiring{Wired: "api_wired", McpTasks: true, McpEvents: true, McpEventsHub: "db_subscriptions"}, []string{
			".with_tasks(api_wired.mcp_tasks())",
			".with_task_runner(api_wired.mcp_route_runner())",
			".with_events(api_wired.mcp_events_on(&db_subscriptions))",
		}},
		{"sqlite", RustWiring{Wired: "api_wired", McpTasks: true, McpEvents: true}, []string{
			".with_tasks(api_wired.mcp_tasks())",
			".with_task_runner(api_wired.mcp_route_runner())",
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
		if !c.wiring.McpTasks && (strings.Contains(got, "with_tasks") || strings.Contains(got, "with_task_runner")) {
			t.Errorf("%s: McpOptions passes a task set:\n%s", c.name, got)
		}
	}
	if api := (&RustAPI{Wiring: &RustWiring{Wired: "api_wired"}}); api.WiresMcp() {
		t.Errorf("no MCP store: WiresMcp is true")
	}
}

// TestRustRouterOptionsWireTheWebhookEndpoints: a server passes its router
// what Wired built for the API's webhook endpoints (#821), on lines rustfmt
// leaves, and an API that serves none passes nothing of them.
func TestRustRouterOptionsWireTheWebhookEndpoints(t *testing.T) {
	long := "a_service_with_a_name_of_many_words_that_goes_on"
	for wired, want := range map[string]string{
		"api_wired":     "        webhook_endpoints: Some(api_wired.webhook_endpoints()),\n",
		long + "_wired": "        webhook_endpoints: Some(\n            " + long + "_wired.webhook_endpoints(),\n        ),\n",
	} {
		api := &RustAPI{RouterOptions: "options", Alias: "api", Wiring: &RustWiring{Wired: wired, WebhookEndpoints: true}}
		if got := api.RouterOptionsLet(); !strings.Contains(got, want) {
			t.Errorf("RouterOptionsLet lacks %s:\n%s", want, got)
		}
	}
	api := &RustAPI{RouterOptions: "options", Alias: "api", Wiring: &RustWiring{Wired: "api_wired", McpEvents: true}}
	if got := api.RouterOptionsLet(); strings.Contains(got, "webhook_endpoints") {
		t.Errorf("an API with no webhook endpoints passes a service of them:\n%s", got)
	}
}

// TestRustServerNarrowsMcpTasksByIdentity: a server whose API keeps MCP
// tasks and signs its users in with the identity runtime narrows each
// task to the roles its user holds in the identity store now (#1106), and
// one without the identity runtime keeps the permissions each task
// recorded. A server whose API declares no @worker of the work queue runs
// the tasks itself.
func TestRustServerNarrowsMcpTasksByIdentity(t *testing.T) {
	database := &RustDatabase{Store: "users_db_identity_store"}
	identity := &RustAPI{Identity: "users_api_identity", Database: database, Wiring: &RustWiring{Wired: "users_api_wired", McpTasks: true, McpTasksRun: "users_api_mcp_tasks"}}
	want := "let users_api_wired = users_api_wired.with_mcp_task_permissions(Arc::new(\n" +
		"        IdentityTaskPermissions::new(Arc::clone(&users_db_identity_store)),\n    ));"
	if got := identity.McpTaskPermissionsLet(); !strings.Contains(got, want) {
		t.Errorf("McpTaskPermissionsLet:\n%s\nwant it to hold:\n%s", got, want)
	}
	server := &RustServer{APIs: []*RustAPI{identity}}
	if !server.McpTaskPermissions() || !server.RunsMcpTasks() || !server.Closes() {
		t.Errorf("the server neither narrows nor runs its API's tasks")
	}
	for name, api := range map[string]*RustAPI{
		"no identity":  {Database: database, Wiring: &RustWiring{Wired: "api_wired", McpTasks: true}},
		"no tasks":     {Identity: "api_identity", Database: database, Wiring: &RustWiring{Wired: "api_wired", McpEvents: true}},
		"no Wired":     {Identity: "api_identity", Database: database},
		"no tasks run": {Identity: "api_identity", Database: database, Wiring: &RustWiring{Wired: "api_wired", McpTasks: true}},
	} {
		got := api.McpTaskPermissionsLet()
		if (got != "") != (name == "no tasks run") {
			t.Errorf("%s: McpTaskPermissionsLet is %q", name, got)
		}
		if (&RustServer{APIs: []*RustAPI{api}}).RunsMcpTasks() {
			t.Errorf("%s: the server runs MCP tasks", name)
		}
	}
}
