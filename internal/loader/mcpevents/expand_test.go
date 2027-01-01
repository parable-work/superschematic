package mcpevents

import (
	"slices"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

func TestWebhookIndexes(t *testing.T) {
	for _, tc := range []struct {
		name                string
		endpoints, external bool
	}{
		{"local", true, false},
		{"external", true, true},
		{"disabled", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			subscriptions := &ir.TypeDef{MCPEvents: &ir.MCPEventsDef{Part: ir.MCPEventsPartSubscriptions, Endpoints: tc.endpoints}}
			deliveries := &ir.TypeDef{MCPEvents: &ir.MCPEventsDef{Part: ir.MCPEventsPartDeliveries}}
			schema := &ir.Schema{Types: map[string]*ir.TypeDef{"Subscriptions": subscriptions, "Deliveries": deliveries}}
			for range 2 {
				if tc.external {
					ExpandExternal(schema.Types)
				} else if got := Expand(schema); !slices.Equal(got, []string{uuidScalar, dateTimeScalar, int64Scalar, jsonScalar}) {
					t.Fatalf("unexpected scalars: %v", got)
				}
			}
			owner := slices.ContainsFunc(subscriptions.Indexes, func(idx ir.IndexDef) bool { return idx.Name == OwnerIndexName })
			if owner != tc.endpoints || len(deliveries.Fields) == 0 {
				t.Fatal("subscription or delivery fields not expanded as expected")
			}
			// Only a local schema can request a delivery log index from its
			// subscriptions table. An external map may span multiple services.
			if tc.endpoints && !tc.external {
				if len(deliveries.Indexes) != 1 || deliveries.Indexes[0].Name != DeliveryLogIndexName || deliveries.Indexes[0].Origin != ir.OriginMCPEvents {
					t.Fatalf("unexpected delivery log indexes: %+v", deliveries.Indexes)
				}
			} else if len(deliveries.Indexes) != 0 {
				t.Fatalf("unexpected delivery log indexes: %+v", deliveries.Indexes)
			}
		})
	}
}
