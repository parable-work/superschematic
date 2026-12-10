package sdkgen

import (
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/tsgen"
	ir "github.com/parable-work/superschematic/ir"
)

// TestLiveReadSignaturesMatchTheLiveClient: the reads LiveReadSignatures
// names from a schema are the live client's, by the namespace's member
// and the operation as a site's code calls them, and a read takes no
// argument exactly when each parameter of its live method is optional
// (#698), so a site's scaffold can call it. A delta subscription of a page,
// which the live client does not read, is not named.
func TestLiveReadSignaturesMatchTheLiveClient(t *testing.T) {
	schema := subscribableSDKSchema()
	orders := schema.OperationSets[0]
	orders.Operations = append(orders.Operations, &ir.FieldDef{
		Name:       "deltaPagedOrders",
		HTTPMethod: "GET",
		RestPath:   "orders-delta-paged",
		Auth:       true,
		Required:   true,
		TypeRef:    ir.TypeRef{Name: "OrderView", IsArray: true},
		Page:       &ir.OperationPage{DefaultLimit: 2, MaxLimit: 5},
		Subscribable: &ir.SubscribableConfig{
			Watches:         []string{"Order"},
			Mode:            ir.SubscribableModeDelta,
			CursorField:     "id",
			ResolvedWatches: []ir.SubscriptionWatch{{Table: "Order", SQLTable: "order"}},
		},
	})
	apiOutput, err := apigen.Generate(schema, subscribableAPIOptions())
	if err != nil {
		t.Fatal(err)
	}
	tsOutput, err := tsgen.Generate(schema, tsgen.Options{SchemaName: schema.Name, Clock: nestedArraysClock})
	if err != nil {
		t.Fatal(err)
	}
	output, err := Generate(apiOutput, tsgen.ParseableTypeNames(tsOutput), nestedArraysClock)
	if err != nil {
		t.Fatal(err)
	}
	var want []LiveReadSignature
	for _, ns := range output.Live.Namespaces {
		for _, read := range ns.Reads {
			bare := ns.ScopeParamName == ""
			for _, p := range read.Params {
				bare = bare && p.Optional
			}
			var tool string
			for _, e := range output.Namespaces {
				for _, ep := range e.Endpoints {
					if e.Name == ns.Name && ep.Name == read.Name {
						tool = ep.ToolName
					}
				}
			}
			want = append(want, LiveReadSignature{Operation: ns.Property + "." + read.Name, Tool: tool, NoArguments: bare})
		}
	}
	slices.SortFunc(want, func(a, b LiveReadSignature) int { return strings.Compare(a.Operation, b.Operation) })

	got := LiveReadSignatures(schema)
	if !slices.Equal(got, want) {
		t.Fatalf("LiveReadSignatures = %+v, the live client's = %+v", got, want)
	}
	for _, sig := range got {
		if sig.Operation == "orders.getOrder" && sig.NoArguments {
			t.Errorf("getOrder takes its id, yet is named as taking none")
		}
		if sig.Operation == "orders.orderFeed" && !sig.NoArguments {
			t.Errorf("orderFeed takes its optional params alone, yet is named as taking an argument")
		}
	}
}
