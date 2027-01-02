package rustrestgen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/generator/naming"
	ir "github.com/parable-work/superschematic/ir"
)

// TestRustRouterEmitsOperationAutonomy verifies that rustrestgen carries
// @autonomy class and mode into RouteAutonomy and check_route_gate on
// authenticated routes (#622).
func TestRustRouterEmitsOperationAutonomy(t *testing.T) {
	schema := ir.NewSchema("billing-api", ir.SchemaKindAPI)
	schema.Scalars["Identity.UUID"] = &ir.ScalarDef{Name: "Identity.UUID", LanguagePrimitive: ir.LanguageString}
	schema.Types["PayInput"] = &ir.TypeDef{
		Name: "PayInput",
		Role: ir.RoleAPIInput,
		Fields: []*ir.FieldDef{
			{Name: "amount", TypeRef: ir.TypeRef{Name: "number"}, Required: true},
		},
	}
	schema.OperationSets = []*ir.OperationSet{
		{
			Name: "InvoicesMutations",
			Operations: []*ir.FieldDef{
				{
					Name:        "payInvoice",
					HTTPMethod:  "POST",
					RestPath:    "invoices/{id}/pay",
					Permissions: []string{"invoices.pay"},
					Autonomy: &ir.OperationAutonomy{
						Class: ir.AgentClassMoneyMovement,
						Mode:  ir.AutonomyAsk,
					},
					Arguments: []*ir.ArgumentDef{
						{Name: "id", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
						{Name: "input", TypeRef: ir.TypeRef{Name: "PayInput"}, Required: true},
					},
					TypeRef: ir.TypeRef{Name: "string"},
				},
			},
		},
	}

	apiOut, err := apigen.Generate(schema, apigen.Options{
		Provider:    sessionauth.Provider{},
		SchemaName:  "billing-api",
		ModulePath:  "example.com/api/billing-api",
		TypesModule: "example.com/types/billing-api",
		Naming:      naming.Default(),
	})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}
	rustOut, err := Generate(schema, apiOut, Options{SchemaName: "billing-api"})
	if err != nil {
		t.Fatalf("rustrestgen.Generate: %v", err)
	}
	dir := t.TempDir()
	if err := WriteAPI(rustOut, dir); err != nil {
		t.Fatalf("WriteAPI: %v", err)
	}
	src, err := os.ReadFile(filepath.Join(dir, "src", "router.rs"))
	if err != nil {
		t.Fatalf("read router.rs: %v", err)
	}
	router := string(src)
	for _, want := range []string{
		`pub route_gate: Option<Arc<dyn RouteGate>>,`,
		`mcp_gated: Option<Extension<McpGated>>,`,
		`let gate_body = if state.route_gate.is_some() {`,
		`if let Some(response) = check_route_gate_bytes(`,
		`operation: "invoices.payInvoice",`,
		`method: "POST",`,
		`class: Some("moneyMovement"),`,
		`mode: Some("ask"),`,
		`gate_body.as_ref(),`,
	} {
		if !strings.Contains(router, want) {
			t.Errorf("router.rs missing %q:\n%s", want, router)
		}
	}
}
