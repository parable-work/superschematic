package rustrestgen

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

const (
	webhookRustAPI = "fixture-webhook-endpoints-api"
	webhookRustDB  = "fixture-webhook-endpoints-db"
)

// webhookRustDeps is the crate of the webhook endpoints' fixture (#821), with
// the API and its database changed by mutate, when set, and SetDeps' error.
func webhookRustDeps(t *testing.T, sqlite bool, mutate func(api, db *ir.Schema)) (*APIOutput, error) {
	t.Helper()
	db, err := loader.LoadService(filepath.Join(fixturesDir, webhookRustDB))
	if err != nil {
		t.Fatalf("load %s: %v", webhookRustDB, err)
	}
	api, err := loader.LoadService(filepath.Join(fixturesDir, webhookRustAPI))
	if err != nil {
		t.Fatalf("load %s: %v", webhookRustAPI, err)
	}
	if mutate != nil {
		mutate(api, db)
	}
	outDir := t.TempDir()
	output, err := generateFrom(api, apiSource{upstream: webhookRustDB, upstreamIR: db}, Options{
		SchemaName:   webhookRustAPI,
		Dependencies: map[string]*ir.Schema{webhookRustDB: db},
		TypesCrate:   "schemas-" + webhookRustAPI + "-types",
		TypesDir:     filepath.Join(outDir, "types", "rust", webhookRustAPI),
		OutputDir:    filepath.Join(outDir, "api", webhookRustAPI),
		Clock:        codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)),
		MCP:          true,
	})
	if err != nil {
		return nil, err
	}
	return output, output.SetDeps(DepsInfo{
		Database:           webhookRustDB,
		SQLite:             sqlite,
		DatabaseTypesCrate: naming.Default().RustTypesCrate(webhookRustDB),
		DatabaseTypesPath:  "../../types/rust/" + webhookRustDB,
		FieldKeys:          "webhook_endpoints_field_keys",
	})
}

// webhookRustFiles writes output and returns its router, wiring and
// interfaces.
func webhookRustFiles(t *testing.T, output *APIOutput) (router, wiring, interfaces string) {
	t.Helper()
	dir := t.TempDir()
	if err := WriteAPI(output, dir); err != nil {
		t.Fatal(err)
	}
	read := func(name string) string {
		text, err := os.ReadFile(filepath.Join(dir, "src", name))
		if err != nil {
			t.Fatal(err)
		}
		return string(text)
	}
	return read("router.rs"), read(WiringFile), read("interfaces.rs")
}

// webhookRustWithoutSet takes the @webhookEndpointOperations set out of the
// API.
func webhookRustWithoutSet(api *ir.Schema) {
	api.OperationSets = slices.DeleteFunc(api.OperationSets, func(set *ir.OperationSet) bool { return set.IsWebhookEndpointOperations() })
}

// TestWebhookEndpointsAreRouterServed: the router runs each operation of a
// @webhookEndpointOperations set (#821) through
// RouterOptions.webhook_endpoints as the request's caller, the set has no
// trait to implement, and src/wiring.rs builds the service from the event set
// it has, on Postgres and on SQLite.
func TestWebhookEndpointsAreRouterServed(t *testing.T) {
	for _, sqlite := range []bool{false, true} {
		output, err := webhookRustDeps(t, sqlite, nil)
		if err != nil {
			t.Fatal(err)
		}
		if !output.HasWebhookEndpoints() || !output.HasWebhookEndpointService() {
			t.Fatalf("endpoints %v, service %v", output.HasWebhookEndpoints(), output.HasWebhookEndpointService())
		}
		router, wiring, interfaces := webhookRustFiles(t, output)
		answers := map[string]string{
			"listWebhookEvents":           "Vec<types::WebhookEvent>",
			"createWebhookEndpoint":       "types::WebhookEndpointSecret",
			"listWebhookEndpoints":        "runtime::page::Page<types::WebhookEndpoint>",
			"getWebhookEndpoint":          "types::WebhookEndpoint",
			"updateWebhookEndpoint":       "types::WebhookEndpoint",
			"deleteWebhookEndpoint":       "bool",
			"rotateWebhookEndpointSecret": "types::WebhookEndpointSecret",
			"enableWebhookEndpoint":       "types::WebhookEndpoint",
			"disableWebhookEndpoint":      "types::WebhookEndpoint",
			"testWebhookEndpoint":         "types::WebhookDelivery",
			"listWebhookDeliveries":       "runtime::page::Page<types::WebhookDelivery>",
			"getWebhookDelivery":          "types::WebhookDelivery",
			"redeliverWebhookDelivery":    "types::WebhookDelivery",
		}
		for operation, call := range map[string]string{
			"listWebhookEvents":           ".list_events()",
			"createWebhookEndpoint":       ".create(&args.input)",
			"listWebhookEndpoints":        ".list(args.all, args.page)",
			"getWebhookEndpoint":          ".get(&args.endpoint_id)",
			"updateWebhookEndpoint":       ".update(&args.endpoint_id, raw.as_ref())",
			"deleteWebhookEndpoint":       ".delete(&args.endpoint_id)",
			"rotateWebhookEndpointSecret": ".rotate_secret(&args.endpoint_id, &args.input)",
			"enableWebhookEndpoint":       ".enable(&args.endpoint_id)",
			"disableWebhookEndpoint":      ".disable(&args.endpoint_id)",
			"testWebhookEndpoint":         ".test(&args.endpoint_id)",
			"listWebhookDeliveries":       ".deliveries(&args.endpoint_id, &args.state, args.page)",
			"getWebhookDelivery":          ".delivery(&args.endpoint_id, &args.delivery_id)",
			"redeliverWebhookDelivery":    ".redeliver(&args.endpoint_id, &args.delivery_id)",
		} {
			want := "    // webhooks." + operation + " (#821): run through RouterOptions.webhook_endpoints.\n    let result: Result<" + answers[operation] + ", ApiError> = webhook_endpoints(state, &ctx)\n        " + call + "\n        .await;\n"
			if !strings.Contains(router, want) {
				t.Errorf("src/router.rs lacks\n%s", want)
			}
		}
		if n := strings.Count(router, "webhook_endpoints: options.webhook_endpoints.clone(),"); n != 2 {
			t.Errorf("%d routers take RouterOptions.webhook_endpoints, want build_router's and Api's", n)
		}
		if strings.Contains(interfaces, "WebhooksImplementation") {
			t.Error("src/interfaces.rs asks for an implementation of the webhook endpoints")
		}
		for _, want := range []string{
			"endpoints: Some(McpWebhookEndpointColumns::DEFAULT),",
			"let webhook_endpoints = mcp_events.webhook_endpoints(&deliveries)?;",
			"let webhook_endpoints = webhook_endpoints.with_manage_permission(\"webhooks.manage\");",
			"pub fn webhook_endpoints(&self) -> Arc<dyn WebhookEndpointHandler> {",
		} {
			if !strings.Contains(wiring, want) {
				t.Errorf("src/wiring.rs lacks %q", want)
			}
		}
	}

	// A set that names no managePermission has no one but each owner.
	output, err := webhookRustDeps(t, false, func(api, _ *ir.Schema) {
		api.WebhookEndpointSet().WebhookEndpointOperations.ManagePermission = ""
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, wiring, _ := webhookRustFiles(t, output); strings.Contains(wiring, "with_manage_permission") {
		t.Error("src/wiring.rs names a manage permission the set has none of")
	}
}

// TestWebhookEndpointsKeptByAnotherAPI: an API with no such set, over a
// database whose subscriptions take endpoints (#821), serves none and still
// knows them from its MCP clients' subscriptions: its deliverer signs for one
// with a rotated secret, and its events/unsubscribe leaves it.
func TestWebhookEndpointsKeptByAnotherAPI(t *testing.T) {
	output, err := webhookRustDeps(t, false, func(api, _ *ir.Schema) { webhookRustWithoutSet(api) })
	if err != nil {
		t.Fatal(err)
	}
	router, wiring, _ := webhookRustFiles(t, output)
	if !strings.Contains(wiring, "endpoints: Some(McpWebhookEndpointColumns::DEFAULT),") {
		t.Error("src/wiring.rs does not say that the subscriptions keep endpoints")
	}
	if strings.Contains(router, "webhook_endpoints") || strings.Contains(wiring, "webhook_endpoints") {
		t.Error("the crate has a service of webhook endpoints, and the API serves none")
	}
}

// TestWebhookEndpointsRefused: a crate that would route the operations (#821)
// to nothing is not generated.
func TestWebhookEndpointsRefused(t *testing.T) {
	for name, tc := range map[string]struct {
		mutate func(api, db *ir.Schema)
		want   string
	}{
		"a marker the loader did not fill": {func(api, _ *ir.Schema) {
			api.WebhookEndpointSet().Operations[0].WebhookEndpointOperation.Table = ""
		}, "its marker is not whole"},
		"no notifier to route the events": {func(_, db *ir.Schema) {
			for _, td := range db.Types {
				td.Notifier = nil
			}
		}, "sent the events fixture-webhook-endpoints-db's notifier routes"},
		"no deliveries": {func(_, db *ir.Schema) {
			db.MCPEventsPart(ir.MCPEventsPartDeliveries).MCPEvents = nil
		}, "@queue() @mcpEvents(\"deliveries\") class to keep and send them with"},
	} {
		if _, err := webhookRustDeps(t, false, tc.mutate); err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: %v, want %q", name, err, tc.want)
		}
	}
}
