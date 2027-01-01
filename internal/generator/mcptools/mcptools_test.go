package mcptools

import (
	"encoding/json"
	"slices"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/codegen"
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

func TestBuildAndManifestSurfaceLimitsAndBoundaries(t *testing.T) {
	rpm := 30
	timeout := 15
	bodyLimit := 65536
	taskTTL := 300
	taskPoll := 1000
	payOp := &ir.FieldDef{
		Name:       "payInvoice",
		Idempotent: &ir.IdempotentConfig{Required: true},
		Autonomy: &ir.OperationAutonomy{
			Class: ir.AgentClassMoneyMovement,
			Mode:  ir.AutonomyAsk,
		},
		MCP: &ir.OperationMCP{
			Handle:     "pay_invoice",
			Name:       "Pay invoice",
			Invocation: ir.MCPInvocation{Key: "invocationPolicy", Value: "ask"},
			Task: &ir.MCPTaskConfig{
				Mode:           "optional",
				TTLSeconds:     &taskTTL,
				PollIntervalMs: &taskPoll,
			},
		},
	}
	plainOp := &ir.FieldDef{
		Name: "ping",
		MCP: &ir.OperationMCP{
			Handle:     "ping",
			Name:       "Ping",
			Invocation: ir.MCPInvocation{Key: "invocationPolicy", Value: "auto"},
		},
	}
	api := &apigen.APIOutput{
		Endpoints: []apigen.EndpointInfo{
			{
				HandlerName:      "BillingPayInvoiceHandler",
				Namespace:        "billing",
				Name:             "payInvoice",
				Method:           "POST",
				Path:             "/api/invoices/{id}/pay",
				Operation:        payOp,
				MCP:              payOp.MCP,
				Docs:             &ir.OperationDocs{Title: "Pay invoice", Description: "Pays an invoice.", Capability: "billing.pay"},
				RequiresAuth:     true,
				RequiredPerms:    []string{"invoices.pay"},
				RequireOwnership: true,
				RateLimit:        &rpm,
				RateLimitKey:     "principal",
				Timeout:          &timeout,
				BodyLimit:        &bodyLimit,
			},
			{
				HandlerName: "BillingPingHandler",
				Namespace:   "billing",
				Name:        "ping",
				Method:      "GET",
				Path:        "/api/ping",
				Operation:   plainOp,
				MCP:         plainOp.MCP,
				Docs:        &ir.OperationDocs{Title: "Ping", Description: "Health check.", Capability: "billing.ping", ReplayMode: "read_only"},
			},
		},
	}
	routes := map[string]Route{
		"BillingPayInvoiceHandler": {Key: "billing.payInvoice", Method: "POST", Path: "/api/invoices/{id}/pay"},
		"BillingPingHandler":       {Key: "billing.ping", Method: "GET", Path: "/api/ping"},
	}

	ep, err := Build("test", "billing", api, func(id string) (Route, bool) { r, ok := routes[id]; return r, ok }, true, codegen.FixedClock(time.Time{}))
	if err != nil {
		t.Fatalf("Build: %v", err)
	}
	if len(ep.Tools) != 2 {
		t.Fatalf("len(ep.Tools) = %d, want 2", len(ep.Tools))
	}

	payTool := ep.Tools[0]
	if payTool.Autonomy == payOp.Autonomy || payTool.Task == payOp.MCP.Task || payTool.source.idempotent == payOp.Idempotent {
		t.Fatal("routed tools must own their operation metadata")
	}
	if payTool.Autonomy == nil || payTool.Task == nil || payTool.source.idempotent == nil || !payTool.source.idempotent.Required {
		t.Fatal("routed payment tool lost its operation metadata")
	}
	if payTool.Meta[MetaLimitsKey] == nil {
		t.Fatalf("expected %s on pay_invoice _meta, got %+v", MetaLimitsKey, payTool.Meta)
	}
	if payTool.Meta[MetaBoundariesKey] == nil {
		t.Fatalf("expected %s on pay_invoice _meta, got %+v", MetaBoundariesKey, payTool.Meta)
	}
	pingTool := ep.Tools[1]
	if _, ok := pingTool.Meta[MetaLimitsKey]; ok {
		t.Fatalf("unexpected %s on plain ping tool: %+v", MetaLimitsKey, pingTool.Meta)
	}
	if _, ok := pingTool.Meta[MetaBoundariesKey]; ok {
		t.Fatalf("unexpected %s on plain ping tool: %+v", MetaBoundariesKey, pingTool.Meta)
	}

	manifest, err := ep.Manifest("billing", true, "")
	if err != nil {
		t.Fatalf("Manifest: %v", err)
	}
	mPay := manifest.Tools[0]
	if mPay.Limits == nil || mPay.Limits.RateLimitPerMinute != 30 || mPay.Limits.RateLimitKey != "principal" || mPay.Limits.TimeoutSeconds != 15 || mPay.Limits.MaxBodyBytes != 65536 || mPay.Limits.TaskTTLSeconds != 300 || mPay.Limits.TaskPollIntervalMs != 1000 {
		t.Fatalf("unexpected manifest limits: %+v", mPay.Limits)
	}
	if mPay.Boundaries == nil || mPay.Boundaries.AutonomyClass != ir.AgentClassMoneyMovement || !mPay.Boundaries.ConfirmationRequired || !mPay.Boundaries.RequireOwnership || !slices.Equal(mPay.Boundaries.RequiredPermissions, []string{"invoices.pay"}) {
		t.Fatalf("unexpected manifest boundaries: %+v", mPay.Boundaries)
	}
	mPing := manifest.Tools[1]
	if mPing.Limits != nil || mPing.Boundaries != nil {
		t.Fatalf("expected nil limits/boundaries on plain tool, got limits=%+v boundaries=%+v", mPing.Limits, mPing.Boundaries)
	}
}
