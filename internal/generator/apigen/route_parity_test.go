package apigen_test

import (
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/loader/verify"
	ir "github.com/parable-work/superschematic/ir"
)

// Feed the same operations into both entry points. Raw IR bypasses the
// loader, so generation still has to guard the routes it registers.
func TestOperationRouteParity(t *testing.T) {
	opts := apigen.Options{Provider: sessionauth.Provider{}, SchemaName: "routes", Clock: goModuleClock}
	for _, tc := range []struct {
		set, method, rest   string
		verb, path, handler string
	}{
		{"OrderActions", "", "", "POST", "/api/order/get-order/{id}", "OrderGetOrderHandler"},
		{"OrderMutations", "", "", "POST", "/api/order/get-order/{id}", "OrderGetOrderHandler"},
		{"OrderQueries", "", "", "GET", "/api/order/get-order/{id}", "OrderGetOrderHandler"},
		{"Query", "", "", "GET", "/api/get-order/{id}", "RootGetOrderHandler"},
		{"Mutation", "", "", "GET", "/api/get-order/{id}", "RootGetOrderHandler"},
		{"OrderOperations", "put", "/orders/{id}/", "PUT", "/api/orders/{id}", "OrderGetOrderHandler"},
	} {
		t.Run(tc.set, func(t *testing.T) {
			schema := ir.NewSchema("routes", ir.SchemaKindAPI)
			schema.Scalars["Identity.UUID"] = &ir.ScalarDef{Name: "Identity.UUID", LanguagePrimitive: ir.LanguageString}
			op := &ir.FieldDef{Name: "getOrder", HTTPMethod: tc.method, RestPath: tc.rest, TypeRef: ir.TypeRef{Name: "string"}, Required: true, Arguments: []*ir.ArgumentDef{
				{Name: "filter", IsQuery: true, TypeRef: ir.TypeRef{Name: "string"}},
				{Name: "id", Required: true, TypeRef: ir.TypeRef{Name: "Identity.UUID"}},
			}}
			schema.OperationSets = []*ir.OperationSet{{Name: tc.set, Operations: []*ir.FieldDef{op}}}
			output, err := apigen.Generate(schema, opts)
			if err != nil {
				t.Fatal(err)
			}
			ep := endpointNamed(t, output, "getOrder")
			if ep.Method != tc.verb || ep.Path != tc.path || ep.HandlerName != tc.handler || len(ep.PathParams) != 1 || ep.PathParams[0].Name != "id" || len(ep.QueryParams) != 1 {
				t.Fatalf("got %s %s %s, path %v query %v", ep.Method, ep.Path, ep.HandlerName, ep.PathParams, ep.QueryParams)
			}

			other := &ir.FieldDef{Name: "latestOrder", HTTPMethod: tc.verb, TypeRef: ir.TypeRef{Name: "string"}, Required: true}
			schema.OperationSets = append(schema.OperationSets, &ir.OperationSet{Name: "OtherQueries", Operations: []*ir.FieldDef{other}})
			// A literal can overlap an authored parameter. Generated operations
			// have separate, stricter overlap checks in verify.
			path := strings.TrimPrefix(ep.Path, "/api/")
			other.RestPath = strings.ReplaceAll(path, "{id}", "latest")
			if err := verify.Run(schema, verify.Input{}).Err(); err != nil {
				t.Fatal(err)
			}
			if _, err := apigen.Generate(schema, opts); err != nil {
				t.Fatal(err)
			}

			other.RestPath = strings.ReplaceAll(path, "{id}", "{other}")
			other.Arguments = []*ir.ArgumentDef{{Name: "other", Required: true, TypeRef: ir.TypeRef{Name: "string"}}}
			wantCollision(t, schema, "is routed at "+tc.verb+" "+tc.path, "route collision")
			// Even equal operation names in different namespaces compete for
			// the same path. They produce distinct handler names.
			other.Name = op.Name
			other.RestPath = path
			other.Arguments[0].Name = "id"
			wantCollision(t, schema, "is routed at "+tc.verb+" "+tc.path, "other.getOrder")
		})
	}
}

func wantCollision(t *testing.T, schema *ir.Schema, check, generate string) {
	t.Helper()
	if err := verify.Run(schema, verify.Input{}).Err(); err == nil || !strings.Contains(err.Error(), check) {
		t.Errorf("verify returned %v, want %q", err, check)
	}
	_, err := apigen.Generate(schema, apigen.Options{Provider: sessionauth.Provider{}, SchemaName: schema.Name, Clock: goModuleClock})
	if err == nil || !strings.Contains(err.Error(), generate) {
		t.Errorf("Generate returned %v, want %q", err, generate)
	}
}

func TestOperationNameCollisionParity(t *testing.T) {
	schema := ir.NewSchema("routes", ir.SchemaKindAPI)
	for _, name := range []string{"OrderQueries", "OrderActions"} {
		schema.OperationSets = append(schema.OperationSets, &ir.OperationSet{Name: name, Operations: []*ir.FieldDef{{Name: "getOrder", TypeRef: ir.TypeRef{Name: "string"}, Required: true}}})
	}
	wantCollision(t, schema, "handler name collision", "handler name collision")

	schema = loadMCPFixture(t)
	list, get := operationIn(schema, "listOrders"), operationIn(schema, "getOrder")
	list.Docs.Title = strings.ToUpper(get.Docs.Title)
	wantCollision(t, schema, "MCP display name collision", "MCP display name collision")
	list.MCP.Handle = get.MCP.Handle
	wantCollision(t, schema, "MCP handle collision", "MCP handle collision")
}

func TestInferredRouteMapArgument(t *testing.T) {
	schema := ir.NewSchema("routes", ir.SchemaKindAPI)
	op := &ir.FieldDef{Name: "store", TypeRef: ir.TypeRef{Name: "string"}, Required: true, Arguments: []*ir.ArgumentDef{
		{Name: "labels", TypeRef: ir.TypeRef{Name: "string", IsMap: true}, Required: true},
	}}
	schema.OperationSets = []*ir.OperationSet{{Name: "ItemMutations", Operations: []*ir.FieldDef{op}}}
	opts := apigen.Options{Provider: sessionauth.Provider{}, SchemaName: "routes", Clock: goModuleClock}
	if err := verify.Run(schema, verify.Input{}).Err(); err != nil {
		t.Fatal(err)
	}
	output, err := apigen.Generate(schema, opts)
	if err != nil {
		t.Fatal(err)
	}
	ep := endpointNamed(t, output, "store")
	if ep.Method != "POST" || ep.Path != "/api/item/store" || len(ep.PathParams) != 0 || len(ep.BodyArgs) != 1 || ep.BodyArgs[0].GoListType() != "map[string]string" {
		t.Fatalf("got %s %s, path %v body %v", ep.Method, ep.Path, ep.PathParams, ep.BodyArgs)
	}
	op.HTTPMethod = "GET"
	if _, err := apigen.Generate(schema, opts); err == nil || !strings.Contains(err.Error(), "a GET operation sends its arguments in the query string, which cannot carry a map") {
		t.Fatalf("expected GET map refusal, got %v", err)
	}
}
