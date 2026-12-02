package tsrestgen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/loader"
	ir "github.com/parable-work/superschematic/ir"
)

func TestWriteScaffoldsCreatesPerRouteFilesAndPreservesExisting(t *testing.T) {
	schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-mcp"))
	if err != nil {
		t.Fatalf("load fixture-mcp: %v", err)
	}
	// Mark one operation manual and add an @allowService clause to another so
	// we verify manual routes are omitted and @allowService notes are emitted.
	for _, set := range schema.OperationSets {
		for _, op := range set.Operations {
			switch op.Name {
			case "deleteOrder":
				op.ManualRouteRegistration = true
			case "openReturn":
				op.Permissions = []string{"returns.open"}
				op.ServiceCallers = &ir.ServiceCallers{Mode: ir.ServiceCallersAllow, From: []string{"billing"}}
			}
		}
	}
	apiOutput, err := apigen.Generate(schema, apigen.Options{
		Provider:   sessionauth.Provider{},
		SchemaName: "fixture-mcp",
		Clock:      fixedClock,
	})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}
	tsOutput, err := Generate(schema, apiOutput, Options{
		Clock: fixedClock,
	})
	if err != nil {
		t.Fatalf("tsrestgen.Generate: %v", err)
	}

	scaffoldsDir := t.TempDir()
	first, err := WriteScaffolds(tsOutput, scaffoldsDir)
	if err != nil {
		t.Fatalf("WriteScaffolds (first): %v", err)
	}
	// README.md + order/implementation.ts + 5 non-manual operations
	// (getOrder, listOrders, exportOrders, openReturn, updateOrder; deleteOrder is manual).
	if len(first.Generated) != 7 || len(first.Skipped) != 0 {
		t.Fatalf("first run: generated=%d skipped=%d (%v)", len(first.Generated), len(first.Skipped), first.Generated)
	}

	// Manual operation must not have a scaffold file.
	if _, err := os.Stat(filepath.Join(scaffoldsDir, "order", "delete-order.ts")); !os.IsNotExist(err) {
		t.Errorf("manual operation delete-order.ts should not be scaffolded, err=%v", err)
	}

	// Check README, namespace implementation.ts, and endpoint files.
	readme, err := os.ReadFile(filepath.Join(scaffoldsDir, "README.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"createOrderImplementation",
		"order/implementation",
		"get-order.ts",
		"@manualRouteRegistration",
	} {
		if !strings.Contains(string(readme), want) {
			t.Errorf("README.md missing %q:\n%s", want, readme)
		}
	}

	nsImpl, err := os.ReadFile(filepath.Join(scaffoldsDir, "order", "implementation.ts"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"export function createOrderImplementation(deps: Deps): OrderImplementation",
		"import { getOrder } from './get-order';",
		"getOrder: (args, ctx) => getOrder(deps, args, ctx),",
		"import { openReturn } from './open-return';",
	} {
		if !strings.Contains(string(nsImpl), want) {
			t.Errorf("order/implementation.ts missing %q:\n%s", want, nsImpl)
		}
	}

	openReturnFile, err := os.ReadFile(filepath.Join(scaffoldsDir, "order", "open-return.ts"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"export async function openReturn(",
		"_deps: Deps,",
		"_args: OpenReturnArgs,",
		"_ctx: RequestContext,",
		"ReturnType<OrderImplementation['openReturn']>",
		"@allowService:",
		"throw notImplemented('order.openReturn');",
	} {
		if !strings.Contains(string(openReturnFile), want) {
			t.Errorf("order/open-return.ts missing %q:\n%s", want, openReturnFile)
		}
	}

	// Modify one endpoint file and re-run: existing files must be skipped and
	// preserved untouched.
	custom := "// user-owned implementation\n"
	getOrderPath := filepath.Join(scaffoldsDir, "order", "get-order.ts")
	if err := os.WriteFile(getOrderPath, []byte(custom), 0o644); err != nil {
		t.Fatal(err)
	}
	second, err := WriteScaffolds(tsOutput, scaffoldsDir)
	if err != nil {
		t.Fatalf("WriteScaffolds (second): %v", err)
	}
	if len(second.Generated) != 0 || len(second.Skipped) != 7 {
		t.Fatalf("second run: generated=%d skipped=%d; want 0 generated, 7 skipped", len(second.Generated), len(second.Skipped))
	}
	after, err := os.ReadFile(getOrderPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != custom {
		t.Errorf("existing file overwritten: got %q, want %q", after, custom)
	}
}

func TestScaffoldNamingHelpers(t *testing.T) {
	if got := scaffoldFileStem("getOrder"); got != "get-order" {
		t.Errorf("scaffoldFileStem(getOrder) = %q, want get-order", got)
	}
	if got := scaffoldFileStem("implementation"); got != "implementation-endpoint" {
		t.Errorf("scaffoldFileStem(implementation) = %q, want implementation-endpoint", got)
	}
	if got := scaffoldFunctionName("delete"); got != "deleteHandler" {
		t.Errorf("scaffoldFunctionName(delete) = %q, want deleteHandler", got)
	}
	if got := scaffoldFunctionName("getOrder"); got != "getOrder" {
		t.Errorf("scaffoldFunctionName(getOrder) = %q, want getOrder", got)
	}
}
