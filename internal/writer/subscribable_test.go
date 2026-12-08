package writer

import (
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/loader/schemafile"
	ir "github.com/parable-work/superschematic/ir"
)

func TestSubscribableAndNotifyChangesRoundTrip(t *testing.T) {
	maxStreams := 4
	minInterval := 100
	maxLifetime := 600
	rerun := 30

	dbDoc := &schemafile.Document{
		Name: "shop-db",
		Kind: ir.SchemaKindDB,
		Types: map[string]*ir.TypeDef{
			"Order": {
				Name:          "Order",
				Role:          ir.RoleDBTable,
				NotifyChanges: &ir.NotifyChangesDef{By: []string{"customerId"}},
				Fields: []*ir.FieldDef{
					{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Key: true, Required: true},
					{Name: "customerId", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true},
				},
			},
		},
	}

	tsOut, err := Write(dbDoc, FormatTS)
	if err != nil {
		t.Fatalf("Write DB TS: %v", err)
	}
	if !strings.Contains(string(tsOut), `@notifyChanges<Order>({ by: ["customerId"] })`) {
		t.Fatalf("DB TS missing @notifyChanges:\n%s", tsOut)
	}
	if _, err := Write(dbDoc, FormatJSON); err != nil {
		t.Fatalf("Write DB JSON: %v", err)
	}
	if _, err := Write(dbDoc, FormatYAML); err != nil {
		t.Fatalf("Write DB YAML: %v", err)
	}

	apiDoc := &schemafile.Document{
		Name: "shop-api",
		Kind: ir.SchemaKindAPI,
		Imports: []ir.Import{
			{Package: "@schemas/shop-db", Types: []string{"Order"}},
		},
		Types: map[string]*ir.TypeDef{
			"OrderView": {
				Name: "OrderView",
				Role: ir.RoleEmbeddedStruct,
				Fields: []*ir.FieldDef{
					{Name: "id", TypeRef: ir.TypeRef{Name: "Identity.UUID"}, Required: true},
				},
			},
		},
		OperationSets: []*ir.OperationSet{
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
							Watches:             []string{"Order"},
							MaxStreamsPerCaller: &maxStreams,
							MinIntervalMs:       &minInterval,
							MaxLifetimeSeconds:  &maxLifetime,
						},
					},
					{
						// A watches entry that names a key (#1052) and a
						// rerun interval (#1053).
						Name:       "customerOrders",
						HTTPMethod: "GET",
						RestPath:   "customers/{customer}/orders/{id}",
						Required:   true,
						TypeRef:    ir.TypeRef{Name: "OrderView", IsArray: true},
						Subscribable: &ir.SubscribableConfig{
							Watches: []string{"Order"},
							WatchKeys: []ir.SubscribableWatchKey{{
								Table: "Order",
								Key:   "id",
								By:    []ir.SubscribableWatchKeyMember{{Member: "customerId", Param: "customer"}},
							}},
							RerunIntervalSeconds: &rerun,
						},
					},
				},
			},
		},
	}

	apiTS, err := Write(apiDoc, FormatTS)
	if err != nil {
		t.Fatalf("Write API TS: %v", err)
	}
	for _, want := range []string{
		`import { Order } from "@schemas/shop-db";`,
		`subscribable`,
		`@subscribable({ watches: [Order], maxStreamsPerCaller: 4, minIntervalMs: 100, maxLifetimeSeconds: 600 })`,
		`@subscribable({ watches: [{ table: Order, key: "id", by: { "customerId": "customer" } }], rerunIntervalSeconds: 30 })`,
	} {
		if !strings.Contains(string(apiTS), want) {
			t.Fatalf("API TS missing %q:\n%s", want, apiTS)
		}
	}
	if _, err := Write(apiDoc, FormatJSON); err != nil {
		t.Fatalf("Write API JSON: %v", err)
	}
	if _, err := Write(apiDoc, FormatYAML); err != nil {
		t.Fatalf("Write API YAML: %v", err)
	}
}
