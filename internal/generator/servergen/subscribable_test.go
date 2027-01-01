package servergen_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/generator/envgen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/servergen"
	"github.com/parable-work/superschematic/internal/generator/tsrestgen"
	ir "github.com/parable-work/superschematic/ir"
)

func TestTypeScriptServerWiresPostgresSubscriptions(t *testing.T) {
	srv, mainTS := planSubscribableTypeScriptServer(t, "")
	if !srv.HasPostgresSubscriptions() {
		t.Fatal("expected HasPostgresSubscriptions() == true")
	}
	for _, want := range []string{
		"createSubscriptionHub",
		"createPostgresSubscriptionListener",
		"type PostgresSubscriptionListener",
		"const shopDbSubscriptions = createSubscriptionHub();",
		"const shopDbSubscriptionListener = createPostgresSubscriptionListener(",
		"await shopDbSubscriptionListener.start();",
		"subscriptions: shopDbSubscriptions",
		"subscriptionListeners.map(listener => listener.close())",
	} {
		if !strings.Contains(mainTS, want) {
			t.Errorf("main.ts missing %q:\n%s", want, mainTS)
		}
	}
}

// A database that lists sqlite first wakes its subscriptions in the process:
// main.ts gives the file a hub, attaches the file's commits to it, passes it
// to the router, and drains it on shutdown (#891). It opens no LISTEN.
func TestTypeScriptServerWiresSQLiteSubscriptions(t *testing.T) {
	srv, mainTS := planSubscribableTypeScriptServer(t, tsrestgen.SQLiteDialect)
	if srv.HasPostgresSubscriptions() {
		t.Fatal("a SQLite database opens no LISTEN listener")
	}
	for _, want := range []string{
		"createSubscriptionHub,",
		"attachSqliteSubscriptions,",
		"const shopDbSubscriptions = createSubscriptionHub();",
		"attachSqliteSubscriptions(shopDbDatabase, shopDbSubscriptions);",
		"subscriptions: shopDbSubscriptions",
		"shopDbSubscriptions.drain(),",
	} {
		if !strings.Contains(mainTS, want) {
			t.Errorf("main.ts missing %q:\n%s", want, mainTS)
		}
	}
	for _, unwanted := range []string{"createPostgresSubscriptionListener", "subscriptionListeners"} {
		if strings.Contains(mainTS, unwanted) {
			t.Errorf("main.ts holds %q:\n%s", unwanted, mainTS)
		}
	}
}

// An API with a multiplexed socket: main.ts mounts the runtime's
// multiplexWebSockets, which upgrades its path, gives each connection a
// session whose base context is the upgrade request's, with the peer's
// address, and ends the session when the socket closes (#927, #696).
func TestTypeScriptServerMountsTheMultiplexedSocket(t *testing.T) {
	srv, mainTS := planSubscribableTypeScriptServer(t, "", &apigen.SubscriptionsConfig{SSE: true, MultiplexWebSocket: "/api/subscriptions"})
	if strings.Contains(mainTS, ".agents.attachMcp(") {
		t.Fatal("a router for a multiplexed socket alone must not attach an MCP bridge")
	}
	if !srv.HasMultiplexWebSocket() {
		t.Fatal("expected HasMultiplexWebSocket() == true")
	}
	for _, want := range []string{
		"multiplexWebSockets, type MultiplexServerSocket, type MultiplexSocketData",
		"const multiplex = multiplexWebSockets([",
		"path: shopApiApi.multiplexWebSocketPath,",
		"operations: shopApiApi.createMultiplexOperations(",
		"const upgraded = multiplex.upgrade(request, srv);",
		"websocket: multiplex.websocket,",
		"requestIP?(request: Request): { readonly address: string } | null;",
	} {
		if !strings.Contains(mainTS, want) {
			t.Errorf("main.ts missing %q:\n%s", want, mainTS)
		}
	}
	if strings.Contains(mainTS, "handleClose()") {
		t.Errorf("main.ts calls the session's handleClose, which it does not have:\n%s", mainTS)
	}
	if strings.Contains(mainTS, "multiplexTenantResolver") {
		t.Errorf("main.ts resolves a tenant for an API without tenancy:\n%s", mainTS)
	}
}

// An API whose config sets the slow-consumer bounds (#927): main.ts gives
// them to its router, which bounds each route's stream, and to its
// multiplexed socket. An API that sets none leaves the runtime's defaults.
func TestTypeScriptServerBoundsTheSubscriptionQueues(t *testing.T) {
	_, mainTS := planSubscribableTypeScriptServer(t, "", &apigen.SubscriptionsConfig{SSE: true, MultiplexWebSocket: "/api/subscriptions", MaxQueueFrames: 32, MaxQueueBytes: 65536})
	for _, want := range []string{
		"subscriptionsMaxQueueFrames: 32",
		"subscriptionsMaxQueueBytes: 65536",
		"maxQueueFrames: 32,",
		"maxQueueBytes: 65536,",
	} {
		if !strings.Contains(mainTS, want) {
			t.Errorf("main.ts missing %q:\n%s", want, mainTS)
		}
	}
	_, unset := planSubscribableTypeScriptServer(t, "", &apigen.SubscriptionsConfig{SSE: true, MultiplexWebSocket: "/api/subscriptions"})
	if strings.Contains(unset, "MaxQueue") || strings.Contains(unset, "maxQueue") {
		t.Errorf("main.ts sets a queue bound the config does not:\n%s", unset)
	}
}

// An API that lists a memory store shares its database's subscription hub
// with the server's other replicas through it (#696): main.ts attaches the
// hub to the store's subscription-changes channel of the database once
// both are open, and detaches it on shutdown before the stores close. With
// two stores it takes the rateLimitStore, as the MCP confirmations do;
// with none it attaches nothing.
func TestTypeScriptServerSharesSubscriptionsThroughAMemoryStore(t *testing.T) {
	for _, dialect := range []string{"", tsrestgen.SQLiteDialect} {
		_, mainTS := planSubscribableTypeScriptServerTweaked(t, dialect, nil, nil, func(o *tsrestgen.APIOutput, cfg *envgen.ConfigOutput) {
			o.Deps.MemoryStores = []tsrestgen.DepsMemoryStore{{Service: "shop-sessions", Field: "shopSessions"}, {Service: "shop-cache", Field: "shopCache"}}
			o.Deps.RateLimitStore = "shop-cache"
			cfg.Derived = append(cfg.Derived,
				envgen.DerivedField{Kind: ir.EdgeMemoryStore, Service: "shop-sessions", Key: "shopSessionsMemoryStore"},
				envgen.DerivedField{Kind: ir.EdgeMemoryStore, Service: "shop-cache", Key: "shopCacheMemoryStore"})
		})
		for _, want := range []string{
			"attachMemoryStoreSubscriptions,",
			"subscriptionChangesRef,",
			"const detachShopDbSubscriptions = await attachMemoryStoreSubscriptions(shopCacheStore, subscriptionChangesRef('shop-db'), shopDbSubscriptions);",
			"const subscriptionBridges: readonly (() => Promise<void>)[] = [detachShopDbSubscriptions];",
			".finally(() => Promise.allSettled(subscriptionBridges.map(detach => detach())))",
		} {
			if !strings.Contains(mainTS, want) {
				t.Errorf("main.ts (dialect %q) missing %q:\n%s", dialect, want, mainTS)
			}
		}
		if open, attach := strings.Index(mainTS, "const shopCacheStore = "), strings.Index(mainTS, "await attachMemoryStoreSubscriptions("); open < 0 || attach < open {
			t.Errorf("main.ts attaches the hub before it opens the store:\n%s", mainTS)
		}
		if detach, closeStores := strings.Index(mainTS, "subscriptionBridges.map(detach"), strings.Index(mainTS, "memoryStores.map(store => store.close())"); detach < 0 || closeStores < detach {
			t.Errorf("main.ts closes the stores before it detaches the hubs:\n%s", mainTS)
		}
	}
	_, none := planSubscribableTypeScriptServer(t, "")
	if strings.Contains(none, "attachMemoryStoreSubscriptions") {
		t.Errorf("a server with no memory store attaches its hub to one:\n%s", none)
	}
}

// An API with tenancy and a multiplexed socket: the socket is upgraded
// before the router's tenant middleware runs, so its route resolves the
// tenant with the router's tenant options (#923), and fetch may answer the
// upgrade's promise.
func TestTypeScriptServerResolvesTheMultiplexedSocketsTenant(t *testing.T) {
	failClosed := true
	srv, mainTS := planSubscribableTypeScriptServerWith(t, "", &apigen.SubscriptionsConfig{SSE: true, MultiplexWebSocket: "/api/subscriptions"},
		&ir.TenancyConfig{Resolve: ir.TenancyResolveHost, FailClosedOnUnknownHost: &failClosed})
	if !srv.HasMultiplexWebSocket() {
		t.Fatal("expected HasMultiplexWebSocket() == true")
	}
	for _, want := range []string{
		"resolveTenant: shopApiApi.multiplexTenantResolver(",
		"Promise<Response | undefined> | undefined;",
		"const upgraded = multiplex.upgrade(request, srv);",
	} {
		if !strings.Contains(mainTS, want) {
			t.Errorf("main.ts missing %q:\n%s", want, mainTS)
		}
	}
}

// planSubscribableTypeScriptServer plans and writes a Bun server of an API
// with a @subscribable list over shop-db, whose first dialect is dialect
// (Postgres when empty), and returns the plan and its main.ts.
func planSubscribableTypeScriptServer(t *testing.T, dialect string, subscriptions ...*apigen.SubscriptionsConfig) (*servergen.TypeScriptServer, string) {
	t.Helper()
	var subs *apigen.SubscriptionsConfig
	if len(subscriptions) > 0 {
		subs = subscriptions[0]
	}
	return planSubscribableTypeScriptServerWith(t, dialect, subs, nil)
}

// planSubscribableTypeScriptServerWith is planSubscribableTypeScriptServer
// with the API's tenancy block, nil for none.
func planSubscribableTypeScriptServerWith(t *testing.T, dialect string, subs *apigen.SubscriptionsConfig, tenancy *ir.TenancyConfig) (*servergen.TypeScriptServer, string) {
	t.Helper()
	return planSubscribableTypeScriptServerTweaked(t, dialect, subs, tenancy, nil)
}

// planSubscribableTypeScriptServerTweaked is planSubscribableTypeScriptServerWith
// with tweak run on the API's output and config before the plan, when not nil.
func planSubscribableTypeScriptServerTweaked(t *testing.T, dialect string, subs *apigen.SubscriptionsConfig, tenancy *ir.TenancyConfig, tweak func(*tsrestgen.APIOutput, *envgen.ConfigOutput)) (*servergen.TypeScriptServer, string) {
	t.Helper()
	input := subscribableInput(t, dialect, subs, tenancy, tweak)
	dir := input.Dir
	srv, err := servergen.PlanTypeScript(input)
	if err != nil {
		t.Fatalf("PlanTypeScript: %v", err)
	}
	if err := servergen.WriteTypeScript(srv, dir); err != nil {
		t.Fatalf("WriteTypeScript: %v", err)
	}
	mainBytes, err := os.ReadFile(filepath.Join(dir, servergen.TypeScriptMainFile))
	if err != nil {
		t.Fatal(err)
	}
	return srv, string(mainBytes)
}

func subscribableInput(t *testing.T, dialect string, subs *apigen.SubscriptionsConfig, tenancy *ir.TenancyConfig, tweak func(*tsrestgen.APIOutput, *envgen.ConfigOutput)) servergen.TypeScriptInput {
	t.Helper()
	schema := ir.NewSchema("shop-api", ir.SchemaKindAPI)
	schema.Tenancy = tenancy
	schema.Dependencies = []ir.ServiceRef{{Name: "shop-db", Kind: ir.SchemaKindDB}}
	schema.Types["OrderView"] = &ir.TypeDef{
		Name: "OrderView",
		Role: ir.RoleEmbeddedStruct,
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
		},
	}
	schema.OperationSets = []*ir.OperationSet{
		{
			Name: "Orders",
			Operations: []*ir.FieldDef{
				{
					Name:       "listOrders",
					HTTPMethod: "GET",
					RestPath:   "orders",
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

	routes, err := apigen.Generate(schema, apigen.Options{SchemaName: "shop-api", Provider: sessionauth.Provider{}, Subscriptions: subs})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}
	tsAPI, err := tsrestgen.Generate(schema, routes, tsrestgen.Options{SchemaName: "shop-api", Subscriptions: subs})
	if err != nil {
		t.Fatalf("tsrestgen.Generate: %v", err)
	}
	tsAPI.Deps.Database = "shop-db"
	if dialect != "" {
		tsAPI.Deps.Dialect = dialect
	}
	tsAPI.HasEnvConfig = true

	cfg := &envgen.ConfigOutput{
		SchemaName: "shop-api",
		Derived: []envgen.DerivedField{
			{Kind: ir.EdgeSQL, Service: "shop-db", Key: "shopDb"},
		},
	}
	if tweak != nil {
		tweak(tsAPI, cfg)
	}

	dir := t.TempDir()
	return servergen.TypeScriptInput{
		Stack:      "shop-stack",
		Server:     "ShopServer",
		Dir:        dir,
		OutputRoot: dir,
		Naming:     naming.Default(),
		APIs: []servergen.TypeScriptAPIInput{
			{
				Output: tsAPI,
				Routes: routes,
				Config: cfg,
				Implementation: servergen.TypeScriptImplementation{
					Dir:     filepath.Join(dir, "impl"),
					Package: "@test/shop-api-impl",
				},
			},
		},
	}
}

func TestWorkersRefuseMultiplexedSubscriptions(t *testing.T) {
	input := subscribableInput(t, "", &apigen.SubscriptionsConfig{
		SSE: true, MultiplexWebSocket: "/api/subscriptions",
	}, nil, nil)
	input.Workers = true
	_, err := servergen.PlanTypeScript(input)
	if err == nil || !strings.Contains(err.Error(), "multiplexWebSocket") || !strings.Contains(err.Error(), "Cloudflare Workers") {
		t.Fatalf("expected a Workers multiplex configuration error, got %v", err)
	}
}
