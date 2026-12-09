package verify

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

func TestMCPHygieneWarnings(t *testing.T) {
	str := ir.TypeRef{Name: "string"}
	baseDocs := func(title, desc string, replay ir.DocsReplayMode) *ir.OperationDocs {
		return &ir.OperationDocs{
			Title:         title,
			Description:   desc,
			Capability:    "orders.read",
			Lifecycle:     ir.DocsLifecycleActive,
			Visibility:    ir.DocsVisibilityPublic,
			MappingStatus: ir.DocsMappingStatusMapped,
			ReplayMode:    replay,
		}
	}

	t.Run("clean API emits zero warnings", func(t *testing.T) {
		schema := ir.NewSchema("orders-api", ir.SchemaKindAPI)
		schema.OperationSets = []*ir.OperationSet{
			{Name: "Orders", Operations: []*ir.FieldDef{
				{
					Name:       "getOrder",
					HTTPMethod: "GET",
					TypeRef:    str,
					Required:   true,
					Docs:       baseDocs("Get order", "Returns one order by identifier. Amounts are in integer cents.", ir.DocsReplayModeReadOnly),
					MCP:        &ir.OperationMCP{Handle: "get_order", Invocation: ir.MCPInvocation{Key: "invocationPolicy", Value: "auto"}},
				},
				{
					Name:       "cancelOrder",
					HTTPMethod: "POST",
					TypeRef:    str,
					Required:   true,
					Docs:       baseDocs("Cancel order", "Cancels an open order and refunds payment.", ir.DocsReplayModeIdempotent),
					MCP:        &ir.OperationMCP{Handle: "cancel_order", Invocation: ir.MCPInvocation{Key: "invocationPolicy", Value: "ask"}},
				},
				{
					Name:       "internalSync",
					HTTPMethod: "POST",
					TypeRef:    str,
					Required:   true,
					Docs:       baseDocs("Internal sync", "IMPORTANT: ALWAYS think step by step.", ir.DocsReplayModeReadOnly),
					MCP:        &ir.OperationMCP{Hidden: true, HiddenReason: "Internal only."},
				},
			}},
		}
		r := &Result{}
		checkMCPHygiene(schema, Input{MCPInstructions: "Amounts are integer cents. Verify the order status before issuing a refund."}, r)
		if len(r.Errors) != 0 || len(r.Warnings) != 0 {
			t.Fatalf("expected zero diagnostics, got errors=%+v warnings=%+v", r.Errors, r.Warnings)
		}
	})

	t.Run("read_only tool with ask warns (and respects custom invocation policy)", func(t *testing.T) {
		schema := ir.NewSchema("orders-api", ir.SchemaKindAPI)
		schema.OperationSets = []*ir.OperationSet{
			{Name: "Orders", Operations: []*ir.FieldDef{
				{
					Name:       "listOrders",
					HTTPMethod: "GET",
					TypeRef:    str,
					Required:   true,
					Docs:       baseDocs("List orders", "Lists orders.", ir.DocsReplayModeReadOnly),
					MCP:        &ir.OperationMCP{Handle: "list_orders", Invocation: ir.MCPInvocation{Key: "invocationPolicy", Value: "ask"}},
				},
			}},
		}
		res := Run(schema, Input{})
		if len(res.Errors) != 0 {
			t.Fatalf("unexpected errors: %+v", res.Errors)
		}
		if !slices.ContainsFunc(res.Warnings, func(d *Diagnostic) bool {
			return strings.Contains(d.Msg, "Orders.listOrders") &&
				strings.Contains(d.Msg, "replayMode read_only") &&
				strings.Contains(d.Msg, `invocationPolicy "ask"`)
		}) {
			t.Fatalf("expected read_only+ask warning, got %+v", res.Warnings)
		}

		// Custom extension invocation policy confirming value ("review").
		reg := registry.New(naming.Naming{})
		if err := reg.RegisterToolInvocationPolicy(registry.ToolInvocationPolicy{
			Extension: "test-ext",
			Key:       "approvalMode",
			Values:    []string{"direct", "review"},
			Default:   "direct",
			Confirm:   []string{"review"},
		}); err != nil {
			t.Fatal(err)
		}
		schema.OperationSets[0].Operations[0].MCP.Invocation = ir.MCPInvocation{Key: "approvalMode", Value: "review"}
		r := &Result{}
		checkMCPHygiene(schema, Input{Registry: reg}, r)
		if !slices.ContainsFunc(r.Warnings, func(d *Diagnostic) bool {
			return strings.Contains(d.Msg, `approvalMode "review"`) && strings.Contains(d.Msg, `prefer "direct"`)
		}) {
			t.Fatalf("expected custom confirmation policy warning, got %+v", r.Warnings)
		}
	})

	t.Run("tool sprawl above threshold warns", func(t *testing.T) {
		schema := ir.NewSchema("sprawl-api", ir.SchemaKindAPI)
		ops := make([]*ir.FieldDef, 0, MCPVisibleToolSprawlThreshold+2)
		for i := range MCPVisibleToolSprawlThreshold + 1 {
			ops = append(ops, &ir.FieldDef{
				Name:       fmt.Sprintf("op%d", i),
				HTTPMethod: "GET",
				TypeRef:    str,
				Required:   true,
				Docs:       baseDocs(fmt.Sprintf("Op %d", i), "Reads an item.", ir.DocsReplayModeReadOnly),
				MCP:        &ir.OperationMCP{Handle: fmt.Sprintf("op_%d", i)},
			})
		}
		schema.OperationSets = []*ir.OperationSet{{Name: "Items", Operations: ops}}
		r := &Result{}
		checkMCPHygiene(schema, Input{}, r)
		if !slices.ContainsFunc(r.Warnings, func(d *Diagnostic) bool {
			return strings.Contains(d.Msg, fmt.Sprintf("exposes %d visible @mcp tools (> %d)", MCPVisibleToolSprawlThreshold+1, MCPVisibleToolSprawlThreshold)) &&
				strings.Contains(d.Msg, "VFS (/ops/)")
		}) {
			t.Fatalf("expected tool sprawl warning, got %+v", r.Warnings)
		}
	})

	t.Run("booster spam and legacy scaffolds in @docs and mcpInstructions warn", func(t *testing.T) {
		schema := ir.NewSchema("orders-api", ir.SchemaKindAPI)
		docs := baseDocs("Search orders", "IMPORTANT: YOU MUST filter by tenant.", ir.DocsReplayModeReadOnly)
		docs.UseWhen = "Use when finding orders. Think step by step and always double-check every filter."
		docs.DoNotUseWhen = "NEVER call without a scope and ALWAYS pass a cursor."
		schema.OperationSets = []*ir.OperationSet{
			{Name: "Orders", Operations: []*ir.FieldDef{
				{
					Name:       "searchOrders",
					HTTPMethod: "GET",
					TypeRef:    str,
					Required:   true,
					Docs:       docs,
					MCP:        &ir.OperationMCP{Handle: "search_orders"},
				},
			}},
		}
		longPrimer := "CRITICAL: Before answering, think and use a scratchpad. " + strings.Repeat("a", MCPInstructionsMaxChars)
		r := &Result{}
		checkMCPHygiene(schema, Input{MCPInstructions: longPrimer}, r)

		var msgs []string
		for _, w := range r.Warnings {
			msgs = append(msgs, w.Msg)
		}
		wantSubstrings := []string{
			"Orders.searchOrders (@docs.description): prompt booster emphasis (IMPORTANT:, YOU MUST)",
			"Orders.searchOrders (@docs.useWhen): legacy reasoning or verification scaffold (think step by step, always double-check, double-check every)",
			"Orders.searchOrders (@docs.doNotUseWhen): prompt booster emphasis (ALWAYS, NEVER)",
			"orders-api (outputs.api.mcpInstructions): standing MCP instructions are",
			"orders-api (outputs.api.mcpInstructions): prompt booster emphasis (CRITICAL:)",
			"orders-api (outputs.api.mcpInstructions): legacy reasoning or verification scaffold (use a scratchpad, before answering, think)",
		}
		for _, want := range wantSubstrings {
			if !slices.ContainsFunc(msgs, func(m string) bool { return strings.Contains(m, want) }) {
				t.Errorf("missing expected warning containing %q; got:\n%s", want, strings.Join(msgs, "\n"))
			}
		}
	})

	t.Run("single incidental uppercase token does not trigger booster spam", func(t *testing.T) {
		if got := DetectPromptBoosters("Callers MUST supply an RFC 4122 UUID."); len(got) != 0 {
			t.Fatalf("expected no booster warning for single unemphasized token, got %v", got)
		}
		if got := DetectPromptBoosters("Always verify the refund reason in plain text."); len(got) != 0 {
			t.Fatalf("expected no booster warning for lowercase text, got %v", got)
		}
		if got := DetectLegacyScaffolds("Verify the webhook signature before accepting the payload."); len(got) != 0 {
			t.Fatalf("expected no scaffold warning for concrete domain verification, got %v", got)
		}
	})
}
