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
	"github.com/parable-work/superschematic/internal/generator/rustrestgen"
	"github.com/parable-work/superschematic/internal/generator/servergen"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
)

func subscribableRustAPIFixture(t *testing.T, sqlite bool) (*apigen.APIOutput, *rustrestgen.APIOutput, *envgen.ConfigOutput) {
	t.Helper()
	schema := ir.NewSchema("shop-api", ir.SchemaKindAPI)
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

	routes, err := apigen.Generate(schema, apigen.Options{SchemaName: "shop-api", Provider: sessionauth.Provider{}})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}
	rustAPI, err := rustrestgen.Generate(schema, routes, rustrestgen.Options{SchemaName: "shop-api"})
	if err != nil {
		t.Fatalf("rustrestgen.Generate: %v", err)
	}
	rustAPI.Deps = &rustrestgen.DepsInfo{
		Database: "shop-db",
		SQLite:   sqlite,
	}
	rustAPI.HasEnvConfig = true

	cfg := &envgen.ConfigOutput{
		SchemaName: "shop-api",
		Derived: []envgen.DerivedField{
			{Kind: ir.EdgeSQL, Service: "shop-db", Key: "shopDb"},
		},
	}
	return routes, rustAPI, cfg
}

func TestRustServerWiresPostgresSubscriptions(t *testing.T) {
	routes, rustAPI, cfg := subscribableRustAPIFixture(t, false)
	dir := t.TempDir()
	srv, err := servergen.PlanRust(servergen.RustInput{
		Stack:      "shop-stack",
		Server:     "ShopServer",
		Dir:        filepath.Join(dir, "server", "shop-stack", "shop-server"),
		OutputRoot: dir,
		Naming:     naming.Default(),
		Paths:      testpaths.Local(t),
		APIs: []servergen.RustAPIInput{
			{
				Output: rustAPI,
				Routes: routes,
				Config: cfg,
				Dir:    filepath.Join(dir, "api", "shop-api"),
				Implementation: servergen.RustImplementation{
					Dir:   filepath.Join(dir, "services", "shop-api", "rust"),
					Crate: "shop-api-impl",
					Lib:   "shop_api_impl",
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("PlanRust: %v", err)
	}
	if !srv.HasPostgresSubscriptions() {
		t.Fatal("expected HasPostgresSubscriptions() == true")
	}
	outDir := filepath.Join(dir, "server", "shop-stack", "shop-server")
	if err := servergen.WriteRust(srv, outDir); err != nil {
		t.Fatalf("WriteRust: %v", err)
	}
	mainBytes, err := os.ReadFile(filepath.Join(outDir, servergen.RustMainFile))
	if err != nil {
		t.Fatal(err)
	}
	mainRS := string(mainBytes)
	for _, want := range []string{
		"spawn_postgres_subscription_listener",
		"SubscriptionHub",
		"let shop_db_subscriptions = SubscriptionHub::new();",
		"let shop_db_subscription_listener = spawn_postgres_subscription_listener(",
		"subscriptions: shop_db_subscriptions.clone(),",
		"shop_db_subscription_listener.close().await;",
		"hub.close();",
	} {
		if !strings.Contains(mainRS, want) {
			t.Errorf("Postgres main.rs missing %q:\n%s", want, mainRS)
		}
	}
}

func TestRustServerWiresSQLiteSubscriptions(t *testing.T) {
	routes, rustAPI, cfg := subscribableRustAPIFixture(t, true)
	dir := t.TempDir()
	srv, err := servergen.PlanRust(servergen.RustInput{
		Stack:      "shop-stack",
		Server:     "ShopServer",
		Dir:        filepath.Join(dir, "server", "shop-stack", "shop-server"),
		OutputRoot: dir,
		Naming:     naming.Default(),
		Paths:      testpaths.Local(t),
		APIs: []servergen.RustAPIInput{
			{
				Output: rustAPI,
				Routes: routes,
				Config: cfg,
				Dir:    filepath.Join(dir, "api", "shop-api"),
				Implementation: servergen.RustImplementation{
					Dir:   filepath.Join(dir, "services", "shop-api", "rust"),
					Crate: "shop-api-impl",
					Lib:   "shop_api_impl",
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("PlanRust (sqlite): %v", err)
	}
	if !srv.HasSQLiteSubscriptions() {
		t.Fatal("expected HasSQLiteSubscriptions() == true")
	}
	outDir := filepath.Join(dir, "server", "shop-stack", "shop-server")
	if err := servergen.WriteRust(srv, outDir); err != nil {
		t.Fatalf("WriteRust (sqlite): %v", err)
	}
	mainBytes, err := os.ReadFile(filepath.Join(outDir, servergen.RustMainFile))
	if err != nil {
		t.Fatal(err)
	}
	mainRS := string(mainBytes)
	for _, want := range []string{
		"spawn_sqlite_subscription_bridge",
		"SubscriptionHub",
		"let shop_db_subscriptions = SubscriptionHub::new();",
		"let shop_db_subscription_listener = spawn_sqlite_subscription_bridge(",
		"Arc::clone(shop_db_pool.wake())",
		"subscriptions: shop_db_subscriptions.clone(),",
		"shop_db_subscription_listener.close().await;",
	} {
		if !strings.Contains(mainRS, want) {
			t.Errorf("SQLite main.rs missing %q:\n%s", want, mainRS)
		}
	}
	if strings.Contains(mainRS, "spawn_postgres_subscription_listener") {
		t.Errorf("SQLite main.rs should not spawn Postgres listener:\n%s", mainRS)
	}
}

func TestEmbeddedWiresSQLiteSubscriptions(t *testing.T) {
	routes, rustAPI, cfg := subscribableRustAPIFixture(t, true)
	dir := t.TempDir()
	outDir := filepath.Join(dir, "embedded", "shop-stack", "desktop")
	emb, err := servergen.PlanEmbedded(servergen.EmbeddedInput{
		Stack:       "shop-stack",
		Environment: "desktop",
		Dir:         outDir,
		OutputRoot:  dir,
		Port:        8080,
		Naming:      naming.Default(),
		Paths:       testpaths.Local(t),
		Servers: []servergen.EmbeddedServerInput{
			{
				Name: "ShopServer",
				APIs: []servergen.RustAPIInput{
					{
						Output: rustAPI,
						Routes: routes,
						Config: cfg,
						Dir:    filepath.Join(dir, "api", "shop-api"),
						Implementation: servergen.RustImplementation{
							Dir:   filepath.Join(dir, "services", "shop-api", "rust"),
							Crate: "shop-api-impl",
							Lib:   "shop_api_impl",
						},
					},
				},
			},
		},
		Databases: []servergen.EmbeddedDatabaseInput{
			{Service: "shop-db", File: "databases/shop_db.sqlite"},
		},
		Bound: []servergen.EmbeddedVariable{
			{Server: "ShopServer", Name: "SHOP_DB_DATABASE_URL", Value: "sqlite:databases/shop_db.sqlite"},
		},
	})
	if err != nil {
		t.Fatalf("PlanEmbedded: %v", err)
	}
	if err := servergen.WriteEmbedded(emb, outDir); err != nil {
		t.Fatalf("WriteEmbedded: %v", err)
	}
	libBytes, err := os.ReadFile(filepath.Join(outDir, servergen.EmbeddedLibFile))
	if err != nil {
		t.Fatal(err)
	}
	libRS := string(libBytes)
	for _, want := range []string{
		"spawn_sqlite_subscription_bridge",
		"SubscriptionHub",
		"pub async fn handle_stream(",
		"pub fn close_subscriptions(",
		"build_router_with(",
		"subscriptions: shop_db_subscriptions.clone(),",
	} {
		if !strings.Contains(libRS, want) {
			t.Errorf("embedded lib.rs missing %q:\n%s", want, libRS)
		}
	}
	mainBytes, err := os.ReadFile(filepath.Join(outDir, servergen.RustMainFile))
	if err != nil {
		t.Fatal(err)
	}
	mainRS := string(mainBytes)
	for _, want := range []string{
		"accepts_event_stream",
		"embedded.handle_stream(request).await",
		"embedded.close_subscriptions();",
	} {
		if !strings.Contains(mainRS, want) {
			t.Errorf("embedded main.rs missing %q:\n%s", want, mainRS)
		}
	}
	cargoBytes, err := os.ReadFile(filepath.Join(outDir, servergen.RustManifestFile))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(cargoBytes), "tower = ") {
		t.Errorf("embedded Cargo.toml missing tower dependency:\n%s", string(cargoBytes))
	}
}

// An API that lists a memory store shares its database's subscription hub
// with the server's other replicas through it (#696): main.rs attaches the
// hub to the store's subscription-changes channel of the database once
// both are open, and closes the bridge before the stores close. With two
// stores it takes the rateLimitStore, as the MCP confirmations do; with
// none it attaches nothing.
func TestRustServerSharesSubscriptionsThroughAMemoryStore(t *testing.T) {
	for _, sqlite := range []bool{false, true} {
		routes, rustAPI, cfg := subscribableRustAPIFixture(t, sqlite)
		rustAPI.Deps.MemoryStores = []rustrestgen.DepsMemoryStore{{Service: "shop-sessions", Field: "shop_sessions"}, {Service: "shop-cache", Field: "shop_cache"}}
		rustAPI.Deps.RateLimitStore = "shop-cache"
		cfg.Derived = append(cfg.Derived,
			envgen.DerivedField{Kind: ir.EdgeMemoryStore, Service: "shop-sessions", Key: "shop_sessions_memory_store"},
			envgen.DerivedField{Kind: ir.EdgeMemoryStore, Service: "shop-cache", Key: "shop_cache_memory_store"})
		mainRS := planSubscribableRustMain(t, routes, rustAPI, cfg)
		for _, want := range []string{
			"use superschematic_http_runtime::subscribe::{",
			"attach_memory_store_subscriptions",
			"subscription_changes_ref",
			"let shop_db_subscriptions_bridge = attach_memory_store_subscriptions(",
			"Arc::clone(&shop_cache_store),",
			`subscription_changes_ref("shop-db")`,
			"shop_db_subscriptions.clone(),",
			"shop_db_subscriptions_bridge.close().await;",
		} {
			if !strings.Contains(mainRS, want) {
				t.Errorf("main.rs (sqlite %v) missing %q:\n%s", sqlite, want, mainRS)
			}
		}
		if open, attach := strings.Index(mainRS, "let shop_cache_store ="), strings.Index(mainRS, "= attach_memory_store_subscriptions("); open < 0 || attach < open {
			t.Errorf("main.rs attaches the hub before it opens the store:\n%s", mainRS)
		}
		for _, want := range []string{
			"entrypoint::with_cleanup(run)",
			"cleanup.store(&shop_cache_store);",
			"cleanup.store(&shop_sessions_store);",
			"cleanup.after(async move {\n        shop_db_subscriptions_bridge.close().await;",
		} {
			if !strings.Contains(mainRS, want) {
				t.Errorf("main.rs (sqlite %v) missing cleanup %q:\n%s", sqlite, want, mainRS)
			}
		}
	}
	routes, rustAPI, cfg := subscribableRustAPIFixture(t, false)
	if mainRS := planSubscribableRustMain(t, routes, rustAPI, cfg); strings.Contains(mainRS, "attach_memory_store_subscriptions") {
		t.Errorf("a server with no memory store attaches its hub to one:\n%s", mainRS)
	}
}

// planSubscribableRustMain plans and writes ShopServer over the fixture's
// API and returns its main.rs.
func planSubscribableRustMain(t *testing.T, routes *apigen.APIOutput, rustAPI *rustrestgen.APIOutput, cfg *envgen.ConfigOutput) string {
	t.Helper()
	dir := t.TempDir()
	outDir := filepath.Join(dir, "server", "shop-stack", "shop-server")
	srv, err := servergen.PlanRust(servergen.RustInput{
		Stack:      "shop-stack",
		Server:     "ShopServer",
		Dir:        outDir,
		OutputRoot: dir,
		Naming:     naming.Default(),
		Paths:      testpaths.Local(t),
		APIs: []servergen.RustAPIInput{
			{
				Output: rustAPI,
				Routes: routes,
				Config: cfg,
				Dir:    filepath.Join(dir, "api", "shop-api"),
				Implementation: servergen.RustImplementation{
					Dir:   filepath.Join(dir, "services", "shop-api", "rust"),
					Crate: "shop-api-impl",
					Lib:   "shop_api_impl",
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("PlanRust: %v", err)
	}
	if err := servergen.WriteRust(srv, outDir); err != nil {
		t.Fatalf("WriteRust: %v", err)
	}
	mainBytes, err := os.ReadFile(filepath.Join(outDir, servergen.RustMainFile))
	if err != nil {
		t.Fatal(err)
	}
	return string(mainBytes)
}
