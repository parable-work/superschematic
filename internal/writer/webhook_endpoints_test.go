package writer

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

// TestWebhookEndpointsRoundTrip: a database whose subscriptions take
// endpoints, and an API's routes over them (#821), written in each format
// and read back, are the same expanded IR, and no format writes what the
// loader adds.
func TestWebhookEndpointsRoundTrip(t *testing.T) {
	db, err := loader.LoadService(tsFixtures + "/fixture-webhook-endpoints-db")
	if err != nil {
		t.Fatal(err)
	}
	dependency := loader.WithDependencyLoader(func(name string) (*ir.Schema, error) {
		if name != db.Name {
			return nil, fmt.Errorf("no service %s", name)
		}
		return db, nil
	})
	for _, tc := range []struct {
		fixture, config string
		written         map[Format][]string
		added           []string
	}{
		{
			"fixture-webhook-endpoints-db",
			`{"name": "fixture-webhook-endpoints-db", "kind": "DB", "outputs": {"sql": {"dialects": ["postgres", "sqlite"], "encryption": {"key": "WebhookEndpointsKeys.WEBHOOK_ENDPOINTS_FIELD_KEYS"}}}}`,
			map[Format][]string{
				FormatTS:   {`@mcpEvents("subscriptions", { endpoints: true })`, `@mcpEvents("log")`, `@mcpEvents("deliveries")`},
				FormatJSON: {`"endpoints": true`},
				FormatYAML: {"endpoints: true"},
			},
			[]string{"previousSecret", "disabledReason", "owner_created", "subscription_created", "callerSubject"},
		},
		{
			"fixture-webhook-endpoints-api",
			`{"name": "fixture-webhook-endpoints-api", "kind": "API", "dependencies": [{"name": "fixture-webhook-endpoints-db", "kind": "DB"}], "outputs": {}}`,
			map[Format][]string{
				FormatTS:   {"@webhookEndpointOperations(McpEventSubscription, { managePermission: \"webhooks.manage\" })\n@requirePermission([\"webhooks.use\"])\nexport abstract class Webhooks {}"},
				FormatJSON: {`"webhookEndpointOperations": {`, `"managePermission": "webhooks.manage"`},
				FormatYAML: {"webhookEndpointOperations:", "managePermission: webhooks.manage"},
			},
			[]string{"createWebhookEndpoint", "WebhookDelivery", "WebhookEndpointSecret", "overlapSeconds", "webhookEndpoints"},
		},
	} {
		schema, err := loader.LoadService(tsFixtures+"/"+tc.fixture, dependency)
		if err != nil {
			t.Fatal(err)
		}
		want := normalizeIR(t, schema)
		for _, format := range []Format{FormatTS, FormatJSON, FormatYAML} {
			t.Run(tc.fixture+"/"+string(format), func(t *testing.T) {
				dir := t.TempDir()
				if _, err := WriteService(schema, format, dir); err != nil {
					t.Fatalf("WriteService: %v", err)
				}
				if err := os.WriteFile(filepath.Join(dir, "schema.config.json"), []byte(tc.config+"\n"), 0o644); err != nil {
					t.Fatal(err)
				}
				source := writtenSource(t, schema, format)
				if format == FormatTS {
					writeTSProject(t, dir, schema)
				}
				for _, want := range tc.written[format] {
					if !strings.Contains(source, want) {
						t.Errorf("written %s lacks %q:\n%s", format, want, source)
					}
				}
				for _, added := range tc.added {
					if strings.Contains(source, added) {
						t.Errorf("written %s carries the loader's %s", format, added)
					}
				}
				reloaded, err := loader.LoadService(dir, dependency)
				if err != nil {
					dumpService(t, dir)
					t.Fatalf("reloading %s output: %v", format, err)
				}
				if got := normalizeIR(t, reloaded); got != want {
					t.Errorf("IR mismatch after writing %s: %s", format, plBuildFirstDifference(want, got))
				}
			})
		}
	}
}
