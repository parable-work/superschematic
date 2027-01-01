package sdkmodel_test

import (
	"reflect"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/gosdkgen"
	"github.com/parable-work/superschematic/internal/generator/pysdkgen"
	"github.com/parable-work/superschematic/internal/generator/rustsdkgen"
	"github.com/parable-work/superschematic/internal/generator/sdkgen"
	"github.com/parable-work/superschematic/internal/generator/sdkmodel"
	ir "github.com/parable-work/superschematic/ir"
)

func TestSDKsShareScopeOrderAndDocs(t *testing.T) {
	const published = "Shown in the API docs."
	api := &apigen.APIOutput{SchemaName: "catalog", Endpoints: []apigen.EndpointInfo{
		{Name: "zulu", HandlerName: "Zulu", Method: "GET", Path: "/z", Description: "From the comment."},
		{Name: "hidden", Namespace: "incoming", IsWebhook: true, RequiresAuth: true},
		{Name: "alpha", HandlerName: "Alpha", Method: "POST", Path: "/a/{team}", Description: "Comment.", Docs: &ir.OperationDocs{Description: published},
			IsScopedEndpoint: true, ScopeParamName: "team", PathParams: []apigen.PathParam{{Name: "team", Type: "string", IsString: true}}},
	}}
	clock := codegen.DefaultClock()
	ts, err := sdkgen.Generate(api, nil, clock)
	if err != nil {
		t.Fatal(err)
	}
	goSDK, err := gosdkgen.Generate(api, "", "", clock)
	if err != nil {
		t.Fatal(err)
	}
	py, err := pysdkgen.Generate(api, "", "", clock)
	if err != nil {
		t.Fatal(err)
	}
	rs, err := rustsdkgen.Generate(api, "", "", clock)
	if err != nil {
		t.Fatal(err)
	}
	check := func(lang string, count int, name string, scoped bool, param, first, last, description, fallback string) {
		t.Helper()
		if count != 1 || name != "root" || !scoped || param != "team" || strings.ToLower(first) != "alpha" || strings.ToLower(last) != "zulu" || description != published || fallback != "From the comment." {
			t.Errorf("%s got %d namespaces, %s scope %t %q, methods %s %s, descriptions %q %q", lang, count, name, scoped, param, first, last, description, fallback)
		}
	}
	a := ts.Namespaces[0]
	check("TS", len(ts.Namespaces), a.Name, a.IsScopedNS, a.ScopeParamName, a.Endpoints[0].Name, a.Endpoints[1].Name, a.Endpoints[0].Description, a.Endpoints[1].Description)
	b := goSDK.Namespaces[0]
	check("Go", len(goSDK.Namespaces), b.Name, b.IsScopedNS, b.ScopeParamName, b.Endpoints[0].MethodName, b.Endpoints[1].MethodName, b.Endpoints[0].Description, b.Endpoints[1].Description)
	c := py.Namespaces[0]
	check("Python", len(py.Namespaces), c.Name, c.IsScopedNS, c.ScopeParamName, c.Endpoints[0].MethodName, c.Endpoints[1].MethodName, c.Endpoints[0].Description, c.Endpoints[1].Description)
	d := rs.Namespaces[0]
	check("Rust", len(rs.Namespaces), d.Name, d.IsScopedNS, d.ScopeParamName, d.Endpoints[0].MethodName, d.Endpoints[1].MethodName, d.Endpoints[0].Description, d.Endpoints[1].Description)
	if api.Endpoints[0].Name != "zulu" || api.Endpoints[2].Name != "alpha" {
		t.Error("SDK generation reordered the API")
	}
}

func TestSDKToolContracts(t *testing.T) {
	api := &apigen.APIOutput{SchemaName: "catalog", Endpoints: []apigen.EndpointInfo{
		{Namespace: "inventory", Name: "list_items", HandlerName: "InventoryListItems",
			Method: "GET", Path: "/items/{site}", RequiresAuth: true, OutputType: "string", OutputIsArray: true,
			Docs:        &ir.OperationDocs{Description: "Look up items."},
			PathParams:  []apigen.PathParam{{Name: "site", Type: "string", IsString: true}},
			QueryParams: []apigen.Param{{Name: "labels", Type: "string", IsString: true, IsArray: true, Required: true}},
		},
		{Name: "hidden", Namespace: "incoming", IsWebhook: true},
	}}
	clock := codegen.DefaultClock()
	ts, err := sdkgen.Generate(api, nil, clock)
	if err != nil {
		t.Fatal(err)
	}
	rs, err := rustsdkgen.Generate(api, "", "", clock)
	if err != nil {
		t.Fatal(err)
	}
	client, err := sdkgen.GenerateTools(ts, api, clock)
	if err != nil {
		t.Fatal(err)
	}
	crate, err := rustsdkgen.GenerateTools(rs, api, clock)
	if err != nil {
		t.Fatal(err)
	}
	if len(client.Tools) != 1 || len(crate.Tools) != 1 {
		t.Fatalf("expected one tool in each SDK, got %d and %d", len(client.Tools), len(crate.Tools))
	}
	a, b := client.Tools[0], crate.Tools[0]
	if a.Name != "inventory.listItems" || a.Name != b.Name || !strings.Contains(a.Description, "Look up items.") || a.Description != b.Description {
		t.Errorf("tool docs: %s %q versus %s %q", a.Name, a.Description, b.Name, b.Description)
	}
	if len(a.Parameters.Properties) != 2 || !reflect.DeepEqual(a.Parameters, b.Parameters) || !reflect.DeepEqual(a.Returns, b.Returns) {
		t.Errorf("tool schemas: %+v → %+v versus %+v → %+v", a.Parameters, a.Returns, b.Parameters, b.Returns)
	}
}

func TestMemberFeaturesAndCollisions(t *testing.T) {
	op := &ir.FieldDef{BehaviorOperation: &ir.BehaviorOperation{Type: "Order", Use: "status", Behavior: "Workflow", Operation: "transition"}}
	api := &apigen.APIOutput{Endpoints: []apigen.EndpointInfo{
		{Namespace: "orders", Name: "transition", Method: "patch", Encrypted: true, RequiresAuth: true, Operation: op, Page: &apigen.PageInfo{}},
		{Namespace: "incoming", IsWebhook: true, HasFileUpload: true},
		{Namespace: "account", Name: "read", Method: "GET", Encrypted: true},
	}}
	plan, err := sdkmodel.Group(api)
	if err != nil {
		t.Fatal(err)
	}
	if len(plan.Namespaces) != 2 || plan.Namespaces[0].Name != "account" || plan.Namespaces[0].EncryptedBody || !plan.Auth || plan.Upload || !plan.Page || !plan.EncryptedBody {
		t.Fatalf("unexpected SDK plan %+v", plan)
	}
	ns := plan.Namespaces[1]
	if !ns.Page || !ns.Auth || !ns.EncryptedBody || len(ns.Methods) != 0 || len(ns.Members) != 1 || ns.Members[0].Use != "status" {
		t.Fatalf("member %+v", ns)
	}
	api.Endpoints = append(api.Endpoints, apigen.EndpointInfo{Namespace: "orders", Name: "status"})
	if _, err := sdkmodel.Group(api); err == nil || !strings.Contains(err.Error(), "status") {
		t.Fatalf("expected behavior member collision, got %v", err)
	}
}
