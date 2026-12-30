package sdkgen

import (
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/generator/tsgen"
	"github.com/parable-work/superschematic/internal/goldentest"
	"github.com/parable-work/superschematic/internal/testpaths"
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
					// A snapshot subscription of a page (D60), which the
					// live client also reads a page at a time (#698).
					Name:       "pagedOrders",
					HTTPMethod: "GET",
					RestPath:   "orders-paged",
					Auth:       true,
					Required:   true,
					TypeRef:    ir.TypeRef{Name: "OrderView", IsArray: true},
					Page:       &ir.OperationPage{DefaultLimit: 2, MaxLimit: 5},
					Subscribable: &ir.SubscribableConfig{
						Watches:       []string{"Order"},
						MinIntervalMs: new(0),
						ResolvedWatches: []ir.SubscriptionWatch{
							{Table: "Order", SQLTable: "order"},
						},
					},
				},
				{
					// Writes, which React's binding gives a hook each (#698).
					// updateOrderStatus is a table's update, which marks the
					// results that watch Order stale.
					Name:           "updateOrderStatus",
					HTTPMethod:     "PATCH",
					RestPath:       "orders/{id}",
					Auth:           true,
					Required:       true,
					TypeRef:        ir.TypeRef{Name: "OrderView"},
					TableOperation: &ir.TableOperation{Kind: ir.TableOperationUpdate, Type: "Order", Key: "id"},
					Arguments: []*ir.ArgumentDef{
						{Name: "id", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
						{Name: "status", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
					},
				},
				{
					// An @idempotent write (D140), whose retry sends its
					// first send's key.
					Name:       "placeOrder",
					HTTPMethod: "POST",
					RestPath:   "orders",
					Auth:       true,
					Required:   true,
					TypeRef:    ir.TypeRef{Name: "OrderView"},
					Idempotent: &ir.IdempotentConfig{},
					Arguments: []*ir.ArgumentDef{
						{Name: "total", TypeRef: ir.TypeRef{Name: "number"}, Required: true},
					},
				},
			},
		},
	}
	return schema
}

// subscribableAPIOptions are the api generator's options for
// fixture-sub-api: placeOrder is @idempotent, whose keys a table of the
// API's database keeps (D140), named here as the loader would read it; and
// the API serves one socket for many subscriptions beside each route's
// stream (#927), which the live client's reads share (#698).
func subscribableAPIOptions() apigen.Options {
	return apigen.Options{
		Provider:      sessionauth.Provider{},
		SchemaName:    subscribableService,
		Clock:         nestedArraysClock,
		Subscriptions: &apigen.SubscriptionsConfig{SSE: true, MultiplexWebSocket: subscribableSocketPath},
		IdempotencyTable: &ir.IdempotencyTable{
			Table: "idempotency_key", Lookup: "lookup", Operation: "operation", Principal: "principal",
			Key: "key", RequestHash: "request_hash", State: "state", Status: "status", Body: "body",
			StartedAt: "started_at", ExpiresAt: "expires_at",
		},
	}
}

// loadSubscribableAPI is fixture-sub-api's API output and parseable types.
func loadSubscribableAPI(t *testing.T) (*ir.Schema, *apigen.APIOutput, map[string]bool) {
	t.Helper()
	schema := subscribableSDKSchema()
	apiOutput, err := apigen.Generate(schema, subscribableAPIOptions())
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
	goldentest.Tree(t, outDir, filepath.Join("testdata", "golden", subscribableService))
}

// subscribableService is the name of the subscribable fixture's schema.
const subscribableService = "fixture-sub-api"

// subscribableSocketPath is the path of fixture-sub-api's socket for many
// subscriptions.
const subscribableSocketPath = "/api/subscriptions"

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

// TestLiveReadsShareTheSocketOnlyWithItsRoute pins that the live client
// sends its reads over one socket only for an API that serves one
// (outputs.api.subscriptions.multiplexWebSocket, #698): without the route,
// each read is a stream of its own and nothing names the socket.
func TestLiveReadsShareTheSocketOnlyWithItsRoute(t *testing.T) {
	schema := subscribableSDKSchema()
	tsOutput, err := tsgen.Generate(schema, tsgen.Options{SchemaName: schema.Name, Clock: nestedArraysClock})
	if err != nil {
		t.Fatalf("tsgen.Generate: %v", err)
	}
	parseable := tsgen.ParseableTypeNames(tsOutput)
	read := func(dir, file string) string {
		t.Helper()
		data, err := os.ReadFile(filepath.Join(dir, file))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	socketWords := map[string][]string{
		LiveFile: {
			"subscriptions?: SubscriptionClient | 'sse';",
			"sdk.subscriptions()",
			"{ ...options, multiplex: this.subscriptionClient }",
		},
		filepath.Join("namespaces", "orders.ts"): {
			"subscribeOptions.multiplex.stream<OrderView>(\n          'orders.getOrder',\n          {\n            'id': id,\n          },",
			"if (!(error instanceof MultiplexUnavailableError)) {",
			"...toMultiplexParams(params),",
		},
		"types.ts":  {"multiplex?: MultiplexTransport;"},
		"client.ts": {"export class SubscriptionClient implements MultiplexTransport", "private closeIfIdle(): void", "export class MultiplexUnavailableError"},
	}

	for _, withRoute := range []bool{true, false} {
		options := subscribableAPIOptions()
		if !withRoute {
			options.Subscriptions = nil
		}
		apiOutput, err := apigen.Generate(schema, options)
		if err != nil {
			t.Fatalf("apigen.Generate: %v", err)
		}
		dir := t.TempDir()
		writePagedSDK(t, apiOutput, parseable, dir)
		for file, words := range socketWords {
			text := read(dir, file)
			for _, word := range words {
				if strings.Contains(text, word) != withRoute {
					t.Errorf("with the route %v, %s holds %q: %v", withRoute, file, word, !withRoute)
				}
			}
		}
		// Each read takes its subscribe method's options from streamOptions,
		// which names the socket only with the route.
		live := read(dir, LiveFile)
		for _, word := range []string{
			"public streamOptions(options: SubscribeOptions): SubscribeOptions",
			"this.live.sdk.orders.subscribeGetOrder(id, this.live.streamOptions(options))",
		} {
			if !strings.Contains(live, word) {
				t.Errorf("with the route %v, live.ts does not hold %q", withRoute, word)
			}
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

// TestLiveWritesTouchTheReadsThatWatchTheirTable pins what the live client
// knows of each write from the schema (#698): the table it changes, a
// @tableOperation's but a projection's or a read's, or a behavior
// operation's that writes; the reads its optimistic change may edit, those
// that watch the table, or every read for a write that names none; and an
// @idempotent write's options argument, after the scope a scoped
// namespace's method leaves out. A @paginated read gets a hook of its pages.
func TestLiveWritesTouchTheReadsThatWatchTheirTable(t *testing.T) {
	watching := func(tables ...string) *ir.SubscribableConfig {
		cfg := &ir.SubscribableConfig{}
		for _, table := range tables {
			cfg.ResolvedWatches = append(cfg.ResolvedWatches, ir.SubscriptionWatch{Table: table}, ir.SubscriptionWatch{Table: table, Key: "id"})
		}
		return cfg
	}
	table := func(kind, name string, projection bool) *ir.FieldDef {
		return &ir.FieldDef{TableOperation: &ir.TableOperation{Kind: kind, Type: name, Projection: projection}}
	}
	ep := func(name, method string, op *ir.FieldDef) EndpointInfo {
		return EndpointInfo{Name: name, Method: method, WriteTable: writeTable(op)}
	}
	cancel := ep("cancel", "POST", table(ir.TableOperationUpdate, "Order", false))
	cancel.Idempotent = &ir.IdempotentConfig{}
	cancel.PathParams = []PathParam{{TSName: "shopId"}, {TSName: "id"}}
	cancel.HasInput = true
	live := buildLive(&SDKOutput{
		SDKClassName:             "ShopSDK",
		HasSubscribableEndpoints: true,
		Namespaces: []NamespaceInfo{
			{Name: "orders", ClassName: "OrdersNamespace", IsScopedNS: true, ScopeParamName: "shopId", Endpoints: []EndpointInfo{
				{Name: "list", Method: "GET", Subscribable: watching("Order", "LineItem"), Page: &apigen.PageInfo{}, QueryParams: []QueryParam{{Name: "limit"}}},
				{Name: "products", Method: "GET", Subscribable: watching("Product")},
				cancel,
				ep("archive", "DELETE", table(ir.TableOperationDelete, "OrderSummary", true)),
				ep("note", "POST", nil),
			}, Members: []BehaviorMemberInfo{{Name: "status", Endpoints: []EndpointInfo{
				{Name: "transition", Member: "status", Method: "POST", WriteTable: writeTable(&ir.FieldDef{BehaviorOperation: &ir.BehaviorOperation{Type: "LineItem", Writes: true}})},
				{Name: "peek", Member: "status", Method: "POST", ReadsByPost: readsByPost(&ir.FieldDef{BehaviorOperation: &ir.BehaviorOperation{Type: "LineItem"}})},
			}}}},
		},
	})
	writes := map[string]LiveWrite{}
	for _, w := range live.Namespaces[0].Writes {
		writes[w.Operation] = w
	}
	for op, want := range map[string]struct {
		table   string
		touches []string
	}{
		"orders.cancel":            {"Order", []string{"orders.list"}},
		"orders.archive":           {"", []string{"orders.list", "orders.products"}},
		"orders.note":              {"", []string{"orders.list", "orders.products"}},
		"orders.status.transition": {"LineItem", []string{"orders.list"}},
	} {
		w, ok := writes[op]
		if !ok {
			t.Fatalf("no write %s in %v", op, writes)
		}
		if w.Table != want.table || !slices.Equal(w.Touches, want.touches) {
			t.Errorf("%s: table %q, touches %v; want %q, %v", op, w.Table, w.Touches, want.table, want.touches)
		}
	}
	// A read that is a POST is no write, and has no hook (#1360).
	if w, ok := writes["orders.status.peek"]; ok {
		t.Errorf("orders.status.peek is the write %+v", w)
	}
	if w := writes["orders.cancel"]; !w.Idempotent || w.OptionsIndex != 2 {
		t.Errorf("orders.cancel: idempotent %v at %d, want true at 2 (id, input)", w.Idempotent, w.OptionsIndex)
	}
	if got := writes["orders.archive"].TouchesType(); got != "'orders.list' | 'orders.products'" {
		t.Errorf("TouchesType = %s", got)
	}
	list := live.Namespaces[0].Reads[0]
	if !slices.Equal(list.Tables, []string{"Order", "LineItem"}) || list.MinIntervalMs != ir.DefaultSubscribableMinIntervalMs {
		t.Errorf("orders.list watches %v every %d ms", list.Tables, list.MinIntervalMs)
	}
	if !list.Paged || list.PagesHook != "useListPages" || live.Namespaces[0].Reads[1].Paged {
		t.Errorf("paged: list %v (%s), products %v", list.Paged, list.PagesHook, live.Namespaces[0].Reads[1].Paged)
	}
}

func TestSubscribableSDKGeneration(t *testing.T) {
	schema := subscribableSDKSchema()
	apiOutput, err := apigen.Generate(schema, subscribableAPIOptions())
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
	apiOutput, err := apigen.Generate(schema, subscribableAPIOptions())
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
	// the live client's store and client over them (#698); and
	// test_live_multiplex.js the live client's reads over one socket, a fake
	// one and then the HTTP runtime's multiplexed socket, which needs the
	// runtime built and reads its orders from Postgres when
	// SUPERSCHEMATIC_HTTP_RUNTIME_TEST_DATABASE_URL names a database. A run
	// that names one asks for that half, so it builds the runtime; one that
	// does not uses what an earlier build left, if any.
	databaseURL := os.Getenv("SUPERSCHEMATIC_HTTP_RUNTIME_TEST_DATABASE_URL")
	runtimeDir := filepath.Join(filepath.Dir(currentFile), "..", "..", "..", "runtime", "http", "typescript")
	if databaseURL != "" {
		testpaths.BuildHTTPRuntime(t, bunPath, testpaths.Local(t))
	} else if _, err := os.Stat(filepath.Join(runtimeDir, "dist", "multiplex.js")); err != nil {
		t.Logf("test_live_multiplex.js skips the server's socket: the HTTP runtime is not built (%v)", err)
	}
	for _, file := range []string{"test_subscribable.js", "test_live_store.js", "test_live_multiplex.js"} {
		run := exec.Command(bunPath, "test", filepath.Join(filepath.Dir(currentFile), file))
		run.Env = append(os.Environ(), "SDK_DIR="+sdkDir, "HTTP_RUNTIME_DIR="+runtimeDir,
			"DATABASE_URL="+databaseURL)
		out, err := run.CombinedOutput()
		if err != nil {
			t.Fatalf("%s failed: %v\n%s", file, err, out)
		}
		t.Logf("%s:\n%s", file, out)
	}

	// test_live_react.js runs React's hooks under a renderer (#698): react
	// and react-test-renderer are installed in a directory of their own,
	// and react is linked into the SDK's node_modules, so the hooks and
	// the renderer share one React.
	reactDir := installReactHost(t, bunPath)
	link := filepath.Join(sdkDir, "node_modules", "react")
	if err := os.RemoveAll(link); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(reactDir, "node_modules", "react"), link); err != nil {
		t.Fatal(err)
	}
	run := exec.Command(bunPath, "test", filepath.Join(filepath.Dir(currentFile), "test_live_react.js"))
	run.Env = append(os.Environ(), "SDK_DIR="+sdkDir, "REACT_DIR="+reactDir)
	out, err := run.CombinedOutput()
	if err != nil {
		t.Fatalf("test_live_react.js failed: %v\n%s", err, out)
	}
	t.Logf("test_live_react.js:\n%s", out)
}

// reactTestVersion is the react and react-test-renderer the hooks run
// under in TestSubscribableSDKLiveLoopback.
const reactTestVersion = "19.2.9"

// installReactHost installs react and react-test-renderer, at
// reactTestVersion, in a directory of their own, and returns it.
func installReactHost(t *testing.T, bunPath string) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	manifest := fmt.Sprintf(`{"name": "react-host", "private": true, "dependencies": {"react": %q, "react-test-renderer": %q}}`, reactTestVersion, reactTestVersion)
	if err := os.WriteFile(filepath.Join(dir, "package.json"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	install := exec.Command(bunPath, "install")
	install.Dir = dir
	if out, err := install.CombinedOutput(); err != nil {
		requireOrSkipTSTooling(t, fmt.Sprintf("bun install of react failed (likely offline): %v\n%s", err, out))
	}
	return dir
}

func TestSubscribableSDKMultiplexGeneration(t *testing.T) {
	schema := subscribableSDKSchema()
	options := subscribableAPIOptions()
	options.Subscriptions = &apigen.SubscriptionsConfig{
		SSE:                  true,
		MultiplexWebSocket:   "/api/subscriptions",
		MaxSubsPerConnection: 25,
		DrainJitterMs:        2000,
	}
	apiOutput, err := apigen.Generate(schema, options)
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
