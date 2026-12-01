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
	tsAPI, err := tsrestgen.Generate(schema, routes, tsrestgen.Options{SchemaName: "shop-api"})
	if err != nil {
		t.Fatalf("tsrestgen.Generate: %v", err)
	}
	tsAPI.Deps.Database = "shop-db"
	tsAPI.HasEnvConfig = true

	cfg := &envgen.ConfigOutput{
		SchemaName: "shop-api",
		Derived: []envgen.DerivedField{
			{Kind: ir.EdgeSQL, Service: "shop-db", Key: "shopDb"},
		},
	}

	dir := t.TempDir()
	srv, err := servergen.PlanTypeScript(servergen.TypeScriptInput{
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
	})
	if err != nil {
		t.Fatalf("PlanTypeScript: %v", err)
	}
	if !srv.HasPostgresSubscriptions() {
		t.Fatal("expected HasPostgresSubscriptions() == true")
	}
	if err := servergen.WriteTypeScript(srv, dir); err != nil {
		t.Fatalf("WriteTypeScript: %v", err)
	}
	mainBytes, err := os.ReadFile(filepath.Join(dir, servergen.TypeScriptMainFile))
	if err != nil {
		t.Fatal(err)
	}
	mainTS := string(mainBytes)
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
