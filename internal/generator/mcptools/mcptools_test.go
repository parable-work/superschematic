package mcptools

import (
	"encoding/json"
	"slices"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/sdkgen"
	"github.com/parable-work/superschematic/internal/generator/toolsutil"
	ir "github.com/parable-work/superschematic/ir"
)

func TestRouteToolHandlesIdempotencyKeyOptionWithoutDuplication(t *testing.T) {
	minLen, maxLen := 1, 255
	tool := sdkgen.ToolDefinition{
		ToolOperation: toolsutil.ToolOperation{
			MCP: &ir.OperationMCP{
				Handle:     "cancel_order",
				Name:       "Cancel order",
				Invocation: ir.MCPInvocation{Key: "invocationPolicy", Value: "ask"},
			},
		},
		Name: "orders.cancelOrder",
		Parameters: toolsutil.JSONSchemaObject{
			Type: "object",
			Properties: map[string]toolsutil.JSONSchemaProperty{
				"number": {Type: "string"},
				"idempotencyKey": {
					Type:      "string",
					MinLength: &minLen,
					MaxLength: &maxLen,
				},
			},
			Required: []string{"idempotencyKey", "number"},
		},
		MCPBinding: sdkgen.MCPToolBinding{
			Arguments: []sdkgen.MCPToolArgumentBinding{
				{ToolParameter: "number", Required: true, Kind: "path", Target: "path.number"},
				{ToolParameter: "idempotencyKey", Required: true, Kind: "option", Target: "options.idempotencyKey"},
			},
		},
	}

	routed, err := RouteTool(tool, Route{Key: "orders.cancelOrder", Method: "DELETE", Path: "/api/orders/{number}"})
	if err != nil {
		t.Fatalf("RouteTool returned error: %v", err)
	}
	if len(routed.Arguments) != 1 || routed.Arguments[0].Key != "number" {
		t.Fatalf("routed.Arguments = %+v, want only number", routed.Arguments)
	}

	var schema struct {
		Properties map[string]any `json:"properties"`
		Required   []string       `json:"required"`
	}
	if err := json.Unmarshal(routed.InputSchema, &schema); err != nil {
		t.Fatalf("unmarshal InputSchema: %v", err)
	}
	if _, exists := schema.Properties["idempotencyKey"]; exists {
		t.Fatalf("routed InputSchema should strip options.idempotencyKey to avoid duplication: %s", routed.InputSchema)
	}
	if slices.Contains(schema.Required, "idempotencyKey") {
		t.Fatalf("routed InputSchema required should not include options.idempotencyKey: %v", schema.Required)
	}
	if !slices.Equal(schema.Required, []string{"number"}) {
		t.Fatalf("routed InputSchema required = %v, want [number]", schema.Required)
	}
}
