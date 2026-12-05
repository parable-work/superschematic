package sdkgen

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/generator/tsgen"
	ir "github.com/parable-work/superschematic/ir"
)

func subscribableSDKSchema() *ir.Schema {
	schema := ir.NewSchema("fixture-sub-api", ir.SchemaKindAPI)
	schema.Types["OrderView"] = &ir.TypeDef{
		Name: "OrderView",
		Role: ir.RoleEmbeddedStruct,
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
			{Name: "status", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
			{Name: "total", TypeRef: ir.TypeRef{Name: "number"}, Required: true},
		},
	}
	schema.OperationSets = []*ir.OperationSet{
		{
			Name: "Orders",
			Operations: []*ir.FieldDef{
				{
					Name:       "getOrder",
					HTTPMethod: "GET",
					RestPath:   "orders/{id}",
					Auth:       true,
					Required:   true,
					TypeRef:    ir.TypeRef{Name: "OrderView"},
					Arguments: []*ir.ArgumentDef{
						{Name: "id", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
					},
					Subscribable: &ir.SubscribableConfig{
						Watches: []string{"Order"},
						ResolvedWatches: []ir.SubscriptionWatch{
							{Table: "Order", SQLTable: "order", Key: "id"},
						},
					},
				},
				{
					Name:       "listOrders",
					HTTPMethod: "GET",
					RestPath:   "orders",
					Auth:       true,
					Required:   true,
					TypeRef:    ir.TypeRef{Name: "OrderView", IsArray: true},
					Subscribable: &ir.SubscribableConfig{
						Watches: []string{"Order"},
						ResolvedWatches: []ir.SubscriptionWatch{
							{Table: "Order", SQLTable: "order"},
						},
					},
				},
			},
		},
	}
	return schema
}

func TestSubscribableSDKGeneration(t *testing.T) {
	schema := subscribableSDKSchema()
	apiOutput, err := apigen.Generate(schema, apigen.Options{Provider: sessionauth.Provider{}, SchemaName: schema.Name, Clock: nestedArraysClock})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}
	tsOutput, err := tsgen.Generate(schema, tsgen.Options{SchemaName: schema.Name, Clock: nestedArraysClock})
	if err != nil {
		t.Fatalf("tsgen.Generate: %v", err)
	}

	sdkDir := t.TempDir()
	writePagedSDK(t, apiOutput, tsgen.ParseableTypeNames(tsOutput), sdkDir)

	typesBytes, err := os.ReadFile(filepath.Join(sdkDir, "types.ts"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(typesBytes), "export interface SubscribeOptions extends RequestOptions") {
		t.Fatalf("types.ts missing SubscribeOptions:\n%s", typesBytes)
	}

	clientBytes, err := os.ReadFile(filepath.Join(sdkDir, "client.ts"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"export function toSubscribeOptions",
		"public async *subscribe<T>",
		"'Last-Event-ID': lastEventId",
		"Accept: 'text/event-stream, application/problem+json'",
	} {
		if !strings.Contains(string(clientBytes), want) {
			t.Fatalf("client.ts missing %q", want)
		}
	}

	nsBytes, err := os.ReadFile(filepath.Join(sdkDir, "namespaces", "orders.ts"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"public async *subscribeGetOrder(",
		"public async *subscribeListOrders(",
		"this.client.subscribe<OrderView>(",
		"this.client.subscribe<OrderView[]>(",
	} {
		if !strings.Contains(string(nsBytes), want) {
			t.Fatalf("namespaces/orders.ts missing %q:\n%s", want, nsBytes)
		}
	}
}

func TestSubscribableSDKLiveLoopback(t *testing.T) {
	bunPath, err := exec.LookPath("bun")
	if err != nil {
		requireOrSkipTSTooling(t, fmt.Sprintf("bun not available: %v", err))
	}
	tempRoot, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatalf("resolve temp dir: %v", err)
	}
	schema := subscribableSDKSchema()
	apiOutput, err := apigen.Generate(schema, apigen.Options{Provider: sessionauth.Provider{}, SchemaName: schema.Name, Clock: nestedArraysClock})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}
	tsOutput, err := tsgen.Generate(schema, tsgen.Options{SchemaName: schema.Name, Clock: nestedArraysClock})
	if err != nil {
		t.Fatalf("tsgen.Generate: %v", err)
	}
	typesDir := writeTypesPackage(t, bunPath, schema, schema.Name, tempRoot)
	sdkDir := filepath.Join(tempRoot, "sdk", "typescript", schema.Name)
	writePagedSDK(t, apiOutput, tsgen.ParseableTypeNames(tsOutput), sdkDir)
	if !testing.Short() {
		if err := CompileSDK(sdkDir, typesDir); err != nil {
			t.Fatalf("generated subscribable SDK does not type-check: %v", err)
		}
	} else {
		scopeDir := filepath.Join(sdkDir, "node_modules", "@schemas")
		if err := os.MkdirAll(scopeDir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(typesDir, filepath.Join(scopeDir, schema.Name+"-types")); err != nil {
			t.Fatal(err)
		}
	}

	_, currentFile, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("resolve current test file path")
	}
	run := exec.Command(bunPath, "test", filepath.Join(filepath.Dir(currentFile), "test_subscribable.js"))
	run.Env = append(os.Environ(), "SDK_DIR="+sdkDir)
	out, err := run.CombinedOutput()
	if err != nil {
		t.Fatalf("test_subscribable.js failed: %v\n%s", err, out)
	}
	t.Logf("test_subscribable.js:\n%s", out)
}

func TestSubscribableSDKMultiplexGeneration(t *testing.T) {
	schema := subscribableSDKSchema()
	apiOutput, err := apigen.Generate(schema, apigen.Options{
		Provider:   sessionauth.Provider{},
		SchemaName: schema.Name,
		Clock:      nestedArraysClock,
		Subscriptions: &apigen.SubscriptionsConfig{
			SSE:                  true,
			MultiplexWebSocket:   "/api/subscriptions",
			MaxSubsPerConnection: 25,
			DrainJitterMs:        2000,
		},
	})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}
	tsOutput, err := tsgen.Generate(schema, tsgen.Options{SchemaName: schema.Name, Clock: nestedArraysClock})
	if err != nil {
		t.Fatalf("tsgen.Generate: %v", err)
	}

	sdkDir := t.TempDir()
	writePagedSDK(t, apiOutput, tsgen.ParseableTypeNames(tsOutput), sdkDir)

	clientBytes, err := os.ReadFile(filepath.Join(sdkDir, "client.ts"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"export class SubscriptionClient",
		"path ?? '/api/subscriptions'",
		"maxConsecutiveFailures",
		"eventType === 'gone'",
		"eventType === 'eose'",
		"eventType === 'reset'",
		"eventType === 'closed'",
	} {
		if !strings.Contains(string(clientBytes), want) {
			t.Fatalf("client.ts missing %q", want)
		}
	}

	sdkBytes, err := os.ReadFile(filepath.Join(sdkDir, "index.ts"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"export { SubscriptionClient };",
		"public subscriptions(options?: SubscriptionClientOptions): SubscriptionClient",
	} {
		if !strings.Contains(string(sdkBytes), want) {
			t.Fatalf("index.ts missing %q", want)
		}
	}
}
