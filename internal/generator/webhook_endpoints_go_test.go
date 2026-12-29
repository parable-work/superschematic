package generator

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/servergen"
	ir "github.com/parable-work/superschematic/ir"
)

// webhookGoWithoutTheSet removes the API's @webhookEndpointOperations set.
func webhookGoWithoutTheSet(f *webhookGoFixtures) {
	f.api.OperationSets = slices.DeleteFunc(f.api.OperationSets, func(set *ir.OperationSet) bool { return set.IsWebhookEndpointOperations() })
}

// webhookGoRead reads a generated file, "" for one the build did not write.
func webhookGoRead(t *testing.T, path ...string) string {
	t.Helper()
	text, err := os.ReadFile(filepath.Join(path...))
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	return string(text)
}

// TestWebhookGoServesTheEndpoints builds the fixture's API through the config
// it declares, so that nothing but the build says a Go server serves webhook
// endpoints (#821): each operation has a route that runs the service, and
// mcp.go builds the service and signs with a rotated secret.
func TestWebhookGoServesTheEndpoints(t *testing.T) {
	_, outputRoot, err := webhookGoBuild(t, false, nil)
	if err != nil {
		t.Fatalf("the API as it is written is refused: %v", err)
	}
	api := filepath.Join(outputRoot, "api", webhookEndpointsAPI)
	routes, service, mcp := webhookGoRead(t, api, "routes.go"), webhookGoRead(t, api, "webhook_endpoints.go"), webhookGoRead(t, api, "mcp.go")
	if n := len(ir.WebhookEndpointOperationNames); n != 13 {
		t.Fatalf("there are %d operations", n)
	}
	for _, op := range ir.WebhookEndpointOperationNames {
		method := strings.ToUpper(op[:1]) + op[1:]
		if want := "Handler: createWebhooks" + method + "Handler(&webhookEndpointRoutes{service: cfg.WebhookEndpoints}),"; strings.Count(routes, want) != 1 {
			t.Errorf("routes.go has %d routes of %s", strings.Count(routes, want), op)
		}
		if want := "r.service." + method + "(ctx"; strings.Count(service, want) != 1 {
			t.Errorf("webhook_endpoints.go runs %s %d times", op, strings.Count(service, want))
		}
	}
	for _, want := range []string{"func MCPWebhookEndpoints(", "Endpoints: true", "opts.OpenPreviousSecret = "} {
		if !strings.Contains(mcp, want) {
			t.Errorf("mcp.go has no %s", want)
		}
	}
}

// TestWebhookGoWithoutTheOperations: an API over a database that keeps
// endpoints, and that serves none itself, still leaves them alone and signs
// with their rotated secrets, for another API may take them; and over a
// database that keeps none its server says nothing of them.
func TestWebhookGoWithoutTheOperations(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(f *webhookGoFixtures)
		keeps  bool
	}{
		"the database keeps endpoints": {webhookGoWithoutTheSet, true},
		"the database keeps none": {func(f *webhookGoFixtures) {
			webhookGoWithoutTheSet(f)
			for _, td := range f.db.Types {
				if td.KeepsWebhookEndpoints() {
					td.MCPEvents.Endpoints = false
				}
			}
		}, false},
	} {
		t.Run(name, func(t *testing.T) {
			_, outputRoot, err := webhookGoBuild(t, false, tc.change)
			if err != nil {
				t.Fatal(err)
			}
			api := filepath.Join(outputRoot, "api", webhookEndpointsAPI)
			if webhookGoRead(t, api, "webhook_endpoints.go") != "" {
				t.Error("webhook_endpoints.go is written for an API that serves none")
			}
			mcp := webhookGoRead(t, api, "mcp.go")
			for text, want := range map[string]bool{"MCPWebhookDeliveries(": true, "Endpoints: true": tc.keeps, "opts.OpenPreviousSecret = ": tc.keeps, "MCPWebhookEndpoints": false} {
				if got := strings.Contains(mcp, text); got != want {
					t.Errorf("mcp.go has %s: %v, want %v", text, got, want)
				}
			}
			if strings.Contains(webhookGoRead(t, api, "routes.go"), "WebhookEndpoints") {
				t.Error("routes.go names a service of webhook endpoints")
			}
		})
	}
}

// TestWebhookGoServerAuthenticatesTheOwner: the endpoints are a caller's, so
// the implementation of an API that is not public and has no user model is
// scaffolded with an AuthMiddleware, which the stack's server mounts before
// their routes, as it is for a behavior's operations.
func TestWebhookGoServerAuthenticatesTheOwner(t *testing.T) {
	repoRoot, outputRoot, err := webhookGoBuild(t, true, func(f *webhookGoFixtures) {
		// Tables served to a caller need a public API (D106).
		f.api.OperationSets = slices.DeleteFunc(f.api.OperationSets, func(set *ir.OperationSet) bool { return set.Name == "Tickets" })
	})
	if err != nil {
		t.Fatal(err)
	}
	if text := webhookGoRead(t, naming.Default().GoImplementationDir(repoRoot, webhookEndpointsAPI), "implementation.go"); !strings.Contains(text, "func AuthMiddleware(") {
		t.Errorf("the implementation has no AuthMiddleware:\n%s", text)
	}
	main := webhookGoRead(t, servergen.ServerDir(outputRoot, webhookGoStack, webhookEndpointsAPI), "main.go")
	for _, want := range []string{"impl.AuthMiddleware(", ".MCPWebhookEndpoints(", "WebhookEndpoints: "} {
		if !strings.Contains(main, want) {
			t.Errorf("main.go has no %s", want)
		}
	}
}
