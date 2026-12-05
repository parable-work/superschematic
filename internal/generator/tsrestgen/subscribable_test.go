package tsrestgen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	ir "github.com/parable-work/superschematic/ir"
)

func TestGenerateSubscribableRouterSpec(t *testing.T) {
	maxStreams := 6
	minInterval := 150
	maxLifetime := 450

	schema := ir.NewSchema("shop-api", ir.SchemaKindAPI)
	schema.Types["OrderView"] = &ir.TypeDef{
		Name: "OrderView",
		Role: ir.RoleEmbeddedStruct,
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
			{Name: "status", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
		},
	}
	schema.OperationSets = []*ir.OperationSet{
		{
			Name: "Orders",
			Operations: []*ir.FieldDef{
				{
					Name:       "getOrder",
					HTTPMethod: "GET",
					RestPath:   "teams/{teamId}/orders/{id}",
					Auth:       true,
					Required:   true,
					TypeRef:    ir.TypeRef{Name: "OrderView"},
					Arguments: []*ir.ArgumentDef{
						{Name: "teamId", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
						{Name: "id", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
					},
					Subscribable: &ir.SubscribableConfig{
						MaxStreamsPerCaller: &maxStreams,
						MinIntervalMs:       &minInterval,
						MaxLifetimeSeconds:  &maxLifetime,
						ResolvedWatches: []ir.SubscriptionWatch{
							{
								Table:    "Order",
								SQLTable: "order",
								Key:      "id",
								By: []ir.SubscriptionWatchFilter{
									{Column: "team_id", Param: "teamId"},
									{Column: "customer_id"},
								},
								OverridePermission: "orders.admin",
							},
						},
					},
				},
			},
		},
	}

	apiOut, err := apigen.Generate(schema, apigen.Options{SchemaName: "shop-api", Provider: sessionauth.Provider{}})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}
	out, err := Generate(schema, apiOut, Options{SchemaName: "shop-api"})
	if err != nil {
		t.Fatalf("tsrestgen.Generate: %v", err)
	}
	if !out.HasSubscribable() {
		t.Fatal("expected HasSubscribable() == true")
	}

	dir := t.TempDir()
	if err := WriteAPI(out, dir); err != nil {
		t.Fatalf("tsrestgen.WriteAPI: %v", err)
	}
	routerBytes, err := os.ReadFile(filepath.Join(dir, "router.ts"))
	if err != nil {
		t.Fatal(err)
	}
	routerTS := string(routerBytes)
	want := `subscribable: { watches: [{ table: 'Order', sqlTable: 'order', key: 'id', by: [{ column: 'team_id', param: 'teamId' }, { column: 'customer_id' }], overridePermission: 'orders.admin' }], maxStreamsPerCaller: 6, minIntervalMs: 150, maxLifetimeSeconds: 450 },`
	if !strings.Contains(routerTS, want) {
		t.Fatalf("router.ts missing subscribable spec:\nwant:\n%s\ngot:\n%s", want, routerTS)
	}
}

func TestGenerateSubscribableDeltaAndMultiplexRouter(t *testing.T) {
	maxBackfill := 250
	retention := 3600
	schema := ir.NewSchema("shop-api", ir.SchemaKindAPI)
	schema.Types["OrderView"] = &ir.TypeDef{
		Name: "OrderView",
		Role: ir.RoleEmbeddedStruct,
		Fields: []*ir.FieldDef{
			{Name: "id", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
			{Name: "updatedAt", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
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
					Auth:       true,
					Required:   true,
					TypeRef:    ir.TypeRef{Name: "OrderView", IsArray: true},
					Subscribable: &ir.SubscribableConfig{
						Mode:                   ir.SubscribableModeDelta,
						CursorField:            "updatedAt",
						MaxBackfillRows:        &maxBackfill,
						RetentionWindowSeconds: &retention,
						ResolvedWatches: []ir.SubscriptionWatch{
							{Table: "Order", SQLTable: "order", AudienceScoped: true},
						},
					},
				},
			},
		},
	}

	subsCfg := &apigen.SubscriptionsConfig{
		SSE:                  true,
		MultiplexWebSocket:   "/api/subscriptions",
		MaxSubsPerConnection: 24,
		DrainJitterMs:        5000,
	}
	apiOut, err := apigen.Generate(schema, apigen.Options{SchemaName: "shop-api", Provider: sessionauth.Provider{}, Subscriptions: subsCfg})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}
	out, err := Generate(schema, apiOut, Options{SchemaName: "shop-api", Subscriptions: subsCfg})
	if err != nil {
		t.Fatalf("tsrestgen.Generate: %v", err)
	}
	dir := t.TempDir()
	if err := WriteAPI(out, dir); err != nil {
		t.Fatalf("tsrestgen.WriteAPI: %v", err)
	}
	routerBytes, err := os.ReadFile(filepath.Join(dir, "router.ts"))
	if err != nil {
		t.Fatal(err)
	}
	routerTS := string(routerBytes)
	for _, want := range []string{
		`audienceScoped: true`,
		`mode: 'delta'`,
		`cursorField: 'updatedAt'`,
		`maxBackfillRows: 250`,
		`retentionWindowSeconds: 3600`,
		`export const multiplexWebSocketPath = '/api/subscriptions';`,
		`export const multiplexMaxSubsPerConnection = 24;`,
		`export function createMultiplexOperations`,
	} {
		if !strings.Contains(routerTS, want) {
			t.Errorf("router.ts missing %q", want)
		}
	}
}
