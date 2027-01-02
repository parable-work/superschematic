package generator

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/loader/mcpevents"
	"github.com/parable-work/superschematic/internal/loader/mcptasks"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
)

func TestSQLGenHandlesMCPTasksAndEventsDBParts(t *testing.T) {
	schema := ir.NewSchema("mcp-extensions-db", ir.SchemaKindDB)
	schema.Types["McpTask"] = &ir.TypeDef{
		Name:     "McpTask",
		Kind:     ir.TypeKindObject,
		Role:     ir.RoleDBTable,
		MCPTasks: &ir.MCPTasksDef{Part: ir.MCPTasksPartTasks},
	}
	schema.Types["McpTaskWork"] = &ir.TypeDef{
		Name:     "McpTaskWork",
		Kind:     ir.TypeKindObject,
		Role:     ir.RoleDBTable,
		Queue:    &ir.QueueDef{},
		MCPTasks: &ir.MCPTasksDef{Part: ir.MCPTasksPartWork},
	}
	schema.Types["McpEventLog"] = &ir.TypeDef{
		Name:      "McpEventLog",
		Kind:      ir.TypeKindObject,
		Role:      ir.RoleDBTable,
		MCPEvents: &ir.MCPEventsDef{Part: ir.MCPEventsPartLog},
	}
	schema.Types["McpEventSubscription"] = &ir.TypeDef{
		Name:      "McpEventSubscription",
		Kind:      ir.TypeKindObject,
		Role:      ir.RoleDBTable,
		MCPEvents: &ir.MCPEventsDef{Part: ir.MCPEventsPartSubscriptions},
	}
	schema.Types["McpEventDelivery"] = &ir.TypeDef{
		Name:      "McpEventDelivery",
		Kind:      ir.TypeKindObject,
		Role:      ir.RoleDBTable,
		Queue:     &ir.QueueDef{},
		MCPEvents: &ir.MCPEventsDef{Part: ir.MCPEventsPartDeliveries},
	}

	mcptasks.Expand(schema)
	mcpevents.Expand(schema)
	// Expansion registers names only. Supply the mappings the loader
	// normally hydrates before invoking the SQL generator.
	for name, sql := range map[string]string{
		"Generic.JSON": "JSONB", "Generic.Int64": "BIGINT",
		"Identity.UUID": "UUID", "Temporal.DateTime": "TIMESTAMPTZ",
	} {
		schema.Scalars[name].TypeMappings = map[string]string{"sql": sql}
	}

	// A webhook's signing secret is Encrypted<string>, sealed at rest with
	// the database's field keys (D85), not a request envelope (D20).
	for _, fd := range schema.Types["McpEventSubscription"].Fields {
		if fd.Name == "secret" && (!fd.EncryptedAtRest || !fd.Secret || fd.Encrypted) {
			t.Errorf("subscription secret: EncryptedAtRest %t, Secret %t, Encrypted %t; want true, true, false", fd.EncryptedAtRest, fd.Secret, fd.Encrypted)
		}
	}

	fixedClock := codegen.FixedClock(time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC))

	pgOut, err := sqlgen.Generate(schema, sqlgen.Options{SchemaName: "mcp-extensions-db", Clock: fixedClock})
	if err != nil {
		t.Fatalf("sqlgen.Generate: %v", err)
	}
	if pgOut == nil {
		t.Fatalf("sqlgen.Generate returned nil")
	}
	pgDir := testpaths.TempDir(t)
	if err := sqlgen.WriteDDL(pgOut, pgDir); err != nil {
		t.Fatalf("sqlgen.WriteDDL: %v", err)
	}
	pgSQLBytes, err := os.ReadFile(filepath.Join(pgDir, "create.sql"))
	if err != nil {
		t.Fatalf("read create.sql: %v", err)
	}
	pgSQL := string(pgSQLBytes)
	for _, want := range []string{
		"mcp_task",
		"mcp_task_work_queue",
		"mcp_event_log",
		"mcp_event_subscription",
		"mcp_event_delivery_queue",
		"poll_interval_ms",
		"caller_json JSONB",
		"input_requests_json",
		"event_name",
		"callback_url",
		"secret TEXT NOT NULL",
		"idx_mcp_task_caller_id",
		"idx_mcp_event_log_name_seq",
		"idx_mcp_event_subscription_event_expires",
	} {
		if !strings.Contains(pgSQL, want) {
			t.Errorf("create.sql missing %q:\n%s", want, pgSQL)
		}
	}
}

func TestMCPTasksAndEventsGenerateAcrossGoTypeScriptAndRust(t *testing.T) {
	pollMs := 1500
	ttlSec := 3600
	cancellable := true

	prepareFixture := func(typesLang, apiLang string) (string, string) {
		schema, cfg := goMCPFixture(t, func(op *ir.FieldDef) {
			if op.MCP != nil && op.MCP.Handle == "open_return" {
				op.MCP.Task = &ir.MCPTaskConfig{
					Mode:           ir.MCPTaskModeRequired,
					PollIntervalMs: &pollMs,
					TTLSeconds:     &ttlSec,
					Cancellable:    &cancellable,
				}
			}
		})
		// Add a filter type and an @mcpEvents set that must NOT emit REST routes.
		schema.Types["OrderEventFilter"] = &ir.TypeDef{
			Name: "OrderEventFilter",
			Kind: ir.TypeKindInput,
			Role: ir.RoleAPIInput,
			Fields: []*ir.FieldDef{
				{Name: "status", TypeRef: ir.TypeRef{Name: "string"}, Required: false},
			},
		}
		schema.Types["OrderEventView"] = &ir.TypeDef{
			Name: "OrderEventView",
			Kind: ir.TypeKindObject,
			Role: ir.RoleAPIView,
			Fields: []*ir.FieldDef{
				{Name: "orderId", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
				{Name: "status", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
			},
		}
		schema.OperationSets = append(schema.OperationSets, &ir.OperationSet{
			Name:      "OrderEvents",
			MCPEvents: &ir.MCPEventsSetConfig{Table: "Order"},
			Operations: []*ir.FieldDef{
				{
					Name:    "orderUpdated",
					Auth:    true,
					TypeRef: ir.TypeRef{Name: "OrderEventView"},
					Arguments: []*ir.ArgumentDef{
						{Name: "filter", TypeRef: ir.TypeRef{Name: "OrderEventFilter"}, Required: false},
					},
					MCPEvent: &ir.MCPEventConfig{
						Name:        "order.updated",
						Event:       "order.updated",
						Description: "Emitted when an order status changes",
						Modes:       []string{ir.MCPEventModePoll, ir.MCPEventModePush, ir.MCPEventModeWebhook},
					},
				},
			},
		})

		cfg.Outputs["types"] = map[string]any{typesLang: map[string]any{"enabled": true}}
		cfg.Outputs["api"] = map[string]any{
			"enabled":            true,
			"language":           apiLang,
			"mcp":                true,
			"mcpConfirmationKey": "McpKeys.MCP_CONFIRMATION_KEY",
		}
		outRoot := testpaths.TempDir(t)
		if _, err := Run(schema, cfg, Options{
			OutputRoot: outRoot,
			Paths:      testpaths.Local(t),
			Naming:     naming.Default(),
			Clock:      codegen.FixedClock(time.Date(2026, 7, 28, 0, 0, 0, 0, time.UTC)),
		}); err != nil {
			t.Fatalf("Run(%s): %v", apiLang, err)
		}
		return outRoot, APIDir(outRoot, "fixture-mcp")
	}

	// 1. Go
	_, goAPIDir := prepareFixture("go", APILanguageGo)
	goMCPBytes, err := os.ReadFile(filepath.Join(goAPIDir, "mcp.go"))
	if err != nil {
		t.Fatalf("read Go mcp.go: %v", err)
	}
	goMCP := string(goMCPBytes)
	if !strings.Contains(goMCP, `"mode": "required"`) || !strings.Contains(goMCP, `"pollIntervalMs": 1500`) {
		t.Fatalf("Go mcp.go missing task config:\n%s", goMCP)
	}
	if !strings.Contains(goMCP, "const mcpEvents = ") || !strings.Contains(goMCP, `"name": "order.updated"`) {
		t.Fatalf("Go mcp.go missing mcpEvents:\n%s", goMCP)
	}
	// Ensure @mcpEvents did NOT generate a REST route handler in Go routes.go
	goRoutesBytes, err := os.ReadFile(filepath.Join(goAPIDir, "routes.go"))
	if err != nil {
		t.Fatalf("read Go routes.go: %v", err)
	}
	if strings.Contains(string(goRoutesBytes), "orderUpdated") || strings.Contains(string(goRoutesBytes), "OrderEvents") {
		t.Fatalf("Go routes.go unexpectedly emitted REST route for @mcpEvents set")
	}

	// 2. TypeScript
	_, tsAPIDir := prepareFixture("typescript", APILanguageTypeScript)
	tsMCPBytes, err := os.ReadFile(filepath.Join(tsAPIDir, "mcp.ts"))
	if err != nil {
		t.Fatalf("read TS mcp.ts: %v", err)
	}
	tsMCP := string(tsMCPBytes)
	if !strings.Contains(tsMCP, `"mode": "required"`) || !strings.Contains(tsMCP, `"pollIntervalMs": 1500`) {
		t.Fatalf("TS mcp.ts missing task config:\n%s", tsMCP)
	}
	if !strings.Contains(tsMCP, "export const mcpEvents: readonly McpEventDefinition[] = ") || !strings.Contains(tsMCP, `"name": "order.updated"`) {
		t.Fatalf("TS mcp.ts missing mcpEvents:\n%s", tsMCP)
	}

	// 3. Rust
	_, rustAPIDir := prepareFixture("rust", APILanguageRust)
	rustMCPBytes, err := os.ReadFile(filepath.Join(rustAPIDir, "src", "router", "mcp.rs"))
	if err != nil {
		t.Fatalf("read Rust mcp.rs: %v", err)
	}
	rustMCP := string(rustMCPBytes)
	if !strings.Contains(rustMCP, `"mode": "required"`) || !strings.Contains(rustMCP, `"pollIntervalMs": 1500`) {
		t.Fatalf("Rust mcp.rs missing task config:\n%s", rustMCP)
	}
	if !strings.Contains(rustMCP, "pub const EVENTS: &str = ") || !strings.Contains(rustMCP, `"name": "order.updated"`) {
		t.Fatalf("Rust mcp.rs missing EVENTS:\n%s", rustMCP)
	}

	// Verify JSON structure of Go's mcpEvents matches the runtime EventDefinition wire contract.
	idx := strings.Index(goMCP, "const mcpEvents = `")
	if idx < 0 {
		t.Fatalf("could not locate mcpEvents backtick literal")
	}
	rest := goMCP[idx+len("const mcpEvents = `"):]
	end := strings.Index(rest, "`")
	var parsedEvents []struct {
		Name          string         `json:"name"`
		Description   string         `json:"description"`
		DeliveryModes []string       `json:"deliveryModes"`
		InputSchema   map[string]any `json:"inputSchema"`
		PayloadSchema map[string]any `json:"payloadSchema"`
	}
	if err := json.Unmarshal([]byte(rest[:end]), &parsedEvents); err != nil {
		t.Fatalf("unmarshal mcpEvents JSON: %v", err)
	}
	if len(parsedEvents) != 1 || parsedEvents[0].Name != "order.updated" {
		t.Fatalf("unexpected parsedEvents: %+v", parsedEvents)
	}
	if len(parsedEvents[0].DeliveryModes) != 3 {
		t.Fatalf("expected 3 delivery modes, got %v", parsedEvents[0].DeliveryModes)
	}
	if _, ok := parsedEvents[0].InputSchema["properties"].(map[string]any)["status"]; !ok {
		t.Fatalf("expected flattened filter property 'status' in inputSchema: %+v", parsedEvents[0].InputSchema)
	}
	if _, ok := parsedEvents[0].PayloadSchema["properties"].(map[string]any)["orderId"]; !ok {
		t.Fatalf("expected payload property 'orderId' in payloadSchema: %+v", parsedEvents[0].PayloadSchema)
	}
}
