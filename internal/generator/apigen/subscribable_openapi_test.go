package apigen_test

import (
	"encoding/json"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	ir "github.com/parable-work/superschematic/ir"
)

func TestOpenAPISubscribableOperation(t *testing.T) {
	maxStreams := 4
	minInterval := 100
	maxLifetime := 600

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
					RestPath:   "orders/{id}",
					Required:   true,
					TypeRef:    ir.TypeRef{Name: "OrderView"},
					Arguments: []*ir.ArgumentDef{
						{Name: "id", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
					},
					Subscribable: &ir.SubscribableConfig{
						Watches:             []string{"Order"},
						MaxStreamsPerCaller: &maxStreams,
						MinIntervalMs:       &minInterval,
						MaxLifetimeSeconds:  &maxLifetime,
						ResolvedWatches: []ir.SubscriptionWatch{
							{Table: "Order", SQLTable: "order", Key: "id"},
						},
					},
				},
			},
		},
	}

	output, err := apigen.Generate(schema, apigen.Options{SchemaName: "shop-api", Provider: sessionauth.Provider{}})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}

	var doc map[string]any
	if err := json.Unmarshal([]byte(output.OpenAPISpecRaw), &doc); err != nil {
		t.Fatalf("unmarshal OpenAPI: %v", err)
	}
	paths := doc["paths"].(map[string]any)
	pathItem := paths["/api/orders/{id}"].(map[string]any)
	op := pathItem["get"].(map[string]any)

	// 200 response carries both application/json and text/event-stream.
	responses := op["responses"].(map[string]any)
	okResp := responses["200"].(map[string]any)
	content := okResp["content"].(map[string]any)
	if _, ok := content["application/json"]; !ok {
		t.Fatalf("missing application/json in 200 content: %+v", content)
	}
	sse, ok := content["text/event-stream"].(map[string]any)
	if !ok {
		t.Fatalf("missing text/event-stream in 200 content: %+v", content)
	}
	sseSchema := sse["schema"].(map[string]any)
	if sseSchema["$ref"] != "#/components/schemas/OrderView" {
		t.Fatalf("text/event-stream schema = %+v, want $ref OrderView", sseSchema)
	}

	// Extension metadata carries effective limits.
	ext, ok := op["x-superschematic-subscribable"].(map[string]any)
	if !ok || ext["maxStreamsPerCaller"] != float64(4) || ext["minIntervalMs"] != float64(100) || ext["maxLifetimeSeconds"] != float64(600) {
		t.Fatalf("x-superschematic-subscribable = %+v", ext)
	}

	// Optional Last-Event-ID header parameter is declared.
	foundLastEventID := false
	for _, p := range op["parameters"].([]any) {
		pm := p.(map[string]any)
		if pm["name"] == "Last-Event-ID" && pm["in"] == "header" && pm["required"] == false {
			foundLastEventID = true
		}
	}
	if !foundLastEventID {
		t.Fatalf("Last-Event-ID header parameter not found in %+v", op["parameters"])
	}
}
