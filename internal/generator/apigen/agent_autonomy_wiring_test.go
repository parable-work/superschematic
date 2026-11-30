package apigen_test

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

// TestAgentRouteAutonomyWiringMapper verifies that apigen maps routed endpoints
// and their @autonomy declarations into a default AuthenticatorOptions.OperationOf
// mapper in wiring.go (#612).
func TestAgentRouteAutonomyWiringMapper(t *testing.T) {
	schema := ir.NewSchema("billing-api", ir.SchemaKindAPI)
	schema.Scalars["Identity.UUID"] = &ir.ScalarDef{Name: "Identity.UUID", LanguagePrimitive: ir.LanguageString}
	schema.OperationSets = []*ir.OperationSet{
		{
			Name: "InvoicesMutations",
			Operations: []*ir.FieldDef{
				{
					Name:       "getInvoice",
					HTTPMethod: "GET",
					RestPath:   "invoices/{id}",
					Arguments: []*ir.ArgumentDef{
						{Name: "id", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
					},
					TypeRef: ir.TypeRef{Name: "string"},
				},
				{
					Name:       "payInvoice",
					HTTPMethod: "POST",
					RestPath:   "invoices/{id}/pay",
					Autonomy: &ir.OperationAutonomy{
						Class: ir.AgentClassMoneyMovement,
						Mode:  ir.AutonomyAsk,
					},
					Arguments: []*ir.ArgumentDef{
						{Name: "id", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
					},
					TypeRef: ir.TypeRef{Name: "string"},
				},
				{
					Name:       "noteInvoice",
					HTTPMethod: "POST",
					RestPath:   "invoices/{id}/note",
					Arguments: []*ir.ArgumentDef{
						{Name: "id", TypeRef: ir.TypeRef{Name: "string"}, Required: true},
					},
					TypeRef: ir.TypeRef{Name: "string"},
				},
			},
		},
	}

	output, err := apigen.Generate(schema, apigen.Options{
		Provider:    sessionauth.Provider{},
		SchemaName:  "billing-api",
		ModulePath:  "example.com/api/billing-api",
		TypesModule: "example.com/types/billing-api",
		Naming:      naming.Default(),
	})
	if err != nil {
		t.Fatalf("Generate: %v", err)
	}
	output.Deps = apigen.DepsInfo{
		Database:  "billing-db",
		ORMModule: "example.com/orm/billing-db",
		Wiring: &apigen.DepsWiring{
			Notifier: "NoticeWork",
			Agents:   "AgentRunRequest",
			Grants:   true,
		},
	}

	got := output.AgentRouteAutonomies()
	if len(got) != 3 {
		t.Fatalf("AgentRouteAutonomies len = %d, want 3", len(got))
	}
	byOp := map[string]apigen.AgentRouteAutonomy{}
	for _, entry := range got {
		byOp[entry.Operation] = entry
	}
	if e := byOp["invoices.getInvoice"]; e.Method != "GET" || e.Path != "/api/invoices/{id}" || e.ClassExpr != "agents.Read" || e.ModeExpr != "" {
		t.Errorf("getInvoice = %+v", e)
	}
	if e := byOp["invoices.payInvoice"]; e.Method != "POST" || e.Path != "/api/invoices/{id}/pay" || e.ClassExpr != "agents.MoneyMovement" || e.ModeExpr != "agents.Ask" {
		t.Errorf("payInvoice = %+v", e)
	}
	if e := byOp["invoices.noteInvoice"]; e.Method != "POST" || e.Path != "/api/invoices/{id}/note" || e.ClassExpr != "agents.InternalWrite" || e.ModeExpr != "" {
		t.Errorf("noteInvoice = %+v", e)
	}

	dir := t.TempDir()
	if err := apigen.WriteAPI(output, dir); err != nil {
		t.Fatalf("WriteAPI: %v", err)
	}
	src, err := os.ReadFile(filepath.Join(dir, "wiring.go"))
	if err != nil {
		t.Fatalf("read wiring.go: %v", err)
	}
	wiring := string(src)
	for _, want := range []string{
		"if opts.OperationOf == nil {",
		"opts.OperationOf = agentRouteOperation",
		`{method: "GET", pattern: "/api/invoices/{id}", operation: "invoices.getInvoice", gate: agents.GateOptions{Class: agents.Read}}`,
		`{method: "POST", pattern: "/api/invoices/{id}/pay", operation: "invoices.payInvoice", gate: agents.GateOptions{Class: agents.MoneyMovement, Mode: agents.Ask}}`,
		`{method: "POST", pattern: "/api/invoices/{id}/note", operation: "invoices.noteInvoice", gate: agents.GateOptions{Class: agents.InternalWrite}}`,
		"chi.RouteContext(r.Context())",
		"func matchAgentRoutePattern(",
	} {
		if !strings.Contains(wiring, want) {
			t.Errorf("wiring.go missing %q:\n%s", want, wiring)
		}
	}
}
