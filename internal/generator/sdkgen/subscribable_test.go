package sdkgen

import (
	"fmt"
	"maps"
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
				{
					// A delta subscription of a list (#927), whose live
					// query applies each row's item and gone (#698).
					Name:       "orderFeed",
					HTTPMethod: "GET",
					RestPath:   "order-feed",
					Auth:       true,
					Required:   true,
					TypeRef:    ir.TypeRef{Name: "OrderView", IsArray: true},
					Arguments: []*ir.ArgumentDef{
						{Name: "status", TypeRef: ir.TypeRef{Name: "string"}, IsQuery: true},
					},
					Subscribable: &ir.SubscribableConfig{
						Watches:     []string{"Order"},
						Mode:        ir.SubscribableModeDelta,
						CursorField: "id",
						ResolvedWatches: []ir.SubscriptionWatch{
							{Table: "Order", SQLTable: "order"},
						},
					},
				},
				{
					// Writes, which React's binding gives a hook each (#698).
					Name:       "updateOrderStatus",
					HTTPMethod: "PATCH",
					RestPath:   "orders/{id}",
					Auth:       true,
					Required:   true,
					TypeRef:    ir.TypeRef{Name: "OrderView"},
					Arguments: []*ir.ArgumentDef{
						{Name: "id", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
						{Name: "status", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
					},
				},
				{
					Name:       "placeOrder",
					HTTPMethod: "POST",
					RestPath:   "orders",
					Auth:       true,
					Required:   true,
					TypeRef:    ir.TypeRef{Name: "OrderView"},
					Arguments: []*ir.ArgumentDef{
						{Name: "total", TypeRef: ir.TypeRef{Name: "number"}, Required: true},
					},
				},
			},
		},
	}
	return schema
}

// loadSubscribableAPI is fixture-sub-api's API output and parseable types.
func loadSubscribableAPI(t *testing.T) (*ir.Schema, *apigen.APIOutput, map[string]bool) {
	t.Helper()
	schema := subscribableSDKSchema()
	apiOutput, err := apigen.Generate(schema, apigen.Options{Provider: sessionauth.Provider{}, SchemaName: schema.Name, Clock: nestedArraysClock})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}
	tsOutput, err := tsgen.Generate(schema, tsgen.Options{SchemaName: schema.Name, Clock: nestedArraysClock})
	if err != nil {
		t.Fatalf("tsgen.Generate: %v", err)
	}
	return schema, apiOutput, tsgen.ParseableTypeNames(tsOutput)
}

// TestWriteSDKGoldenSubscribable pins every file of the TypeScript SDK for
// fixture-sub-api: the subscribe methods (#696, #927) and the live client
// beside them (#698), its store, its client typed from the schema and
// React's hooks. Regenerate with:
// go test ./internal/generator/sdkgen -run TestWriteSDKGoldenSubscribable -update
func TestWriteSDKGoldenSubscribable(t *testing.T) {
	_, apiOutput, parseable := loadSubscribableAPI(t)
	outDir := t.TempDir()
	writePagedSDK(t, apiOutput, parseable, outDir)
	compareGoldenTree(t, outDir, filepath.Join("testdata", "golden", subscribableService))
}

// subscribableService is the name of the subscribable fixture's schema.
const subscribableService = "fixture-sub-api"

// TestLiveClientOnlyWithSubscribableOperations pins that the live client's
// files are written beside an SDK with a @subscribable operation, and
// removed from one without.
func TestLiveClientOnlyWithSubscribableOperations(t *testing.T) {
	_, apiOutput, parseable := loadSubscribableAPI(t)
	dir := t.TempDir()
	output := writePagedSDK(t, apiOutput, parseable, dir)
	if output.Live == nil {
		t.Fatal("an SDK with a @subscribable operation has no live client")
	}
	for _, name := range []string{LiveStoreFile, LiveFile, LiveReactFile} {
		if _, err := os.Stat(filepath.Join(dir, name)); err != nil {
			t.Fatalf("%s not written: %v", name, err)
		}
	}

	_, pagedOutput, pagedParseable := loadPagedAPI(t)
	paged := writePagedSDK(t, pagedOutput, pagedParseable, dir)
	if paged.Live != nil {
		t.Fatal("an SDK with no @subscribable operation has a live client")
	}
	for _, name := range []string{LiveStoreFile, LiveFile, LiveReactFile} {
		if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Fatalf("%s left beside an SDK with no @subscribable operation: %v", name, err)
		}
	}
}

// TestLiveHooksNamedWithNamespaceWhenTaken pins that a hook whose name two
// namespaces' operations would take is named with each one's namespace.
func TestLiveHooksNamedWithNamespaceWhenTaken(t *testing.T) {
	live := buildLive(&SDKOutput{
		SDKClassName:             "ShopSDK",
		HasSubscribableEndpoints: true,
		Namespaces: []NamespaceInfo{
			{Name: "orders", ClassName: "OrdersNamespace", Endpoints: []EndpointInfo{
				{Name: "list", Method: "GET", Subscribable: &ir.SubscribableConfig{}},
				{Name: "liveQuery", Method: "GET", Subscribable: &ir.SubscribableConfig{}},
				{Name: "cancel", Method: "POST"},
			}},
			{Name: "line-items", ClassName: "LineItemsNamespace", Endpoints: []EndpointInfo{
				{Name: "list", Method: "GET", Subscribable: &ir.SubscribableConfig{}},
				{Name: "list", Method: "GET", Page: &apigen.PageInfo{}, Subscribable: &ir.SubscribableConfig{Mode: ir.SubscribableModeDelta}},
			}},
		},
	})
	got := map[string]bool{}
	for _, ns := range live.Namespaces {
		for _, r := range ns.Reads {
			got[r.Hook] = true
		}
		for _, w := range ns.Writes {
			got[w.Hook] = true
		}
	}
	want := map[string]bool{"useOrdersList": true, "useOrdersLiveQuery": true, "useCancel": true, "useLineItemsList": true}
	if !maps.Equal(got, want) {
		t.Fatalf("hooks = %v, want %v", got, want)
	}
	if live.ClassName != "ShopLive" || live.ProviderName != "ShopLiveProvider" || live.HookName != "useShopLive" {
		t.Fatalf("live client names = %s, %s, %s", live.ClassName, live.ProviderName, live.HookName)
	}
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
	// test_subscribable.js reads the subscribe methods; test_live_store.js
	// the live client's store and client over them (#698).
	for _, file := range []string{"test_subscribable.js", "test_live_store.js"} {
		run := exec.Command(bunPath, "test", filepath.Join(filepath.Dir(currentFile), file))
		run.Env = append(os.Environ(), "SDK_DIR="+sdkDir)
		out, err := run.CombinedOutput()
		if err != nil {
			t.Fatalf("%s failed: %v\n%s", file, err, out)
		}
		t.Logf("%s:\n%s", file, out)
	}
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
