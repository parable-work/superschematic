package apigen_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/naming"
)

// triageFixtures are fixture-triage-api, whose @triageOperations set serves
// fixture-parties-db's inbound path (#746), and its database.
var triageFixtures = behaviorFixtures{"fixture-triage-api", "fixture-parties-db"}

func generateTriageAPI(t *testing.T) *apigen.APIOutput {
	t.Helper()
	api, db := loadFixturePair(t, triageFixtures)
	return generatePairAPI(t, triageFixtures, api, db)
}

// TestTriageOnAGoServer checks that fixture-triage-api's @triageOperations
// routes are served by generated triage.go handlers through Config.Inbound
// rather than namespace implementation methods (#746).
func TestTriageOnAGoServer(t *testing.T) {
	output := generateTriageAPI(t)
	if !output.HasTriageOperations() || !output.HasTriageEndpoints() {
		t.Fatal("the output has no triage operations")
	}
	view, err := apigen.ImplementedOutput(output)
	if err != nil {
		t.Fatal(err)
	}
	var implemented, served []string
	for _, ep := range view.Endpoints {
		implemented = append(implemented, ep.Name)
	}
	for _, ep := range view.TriageEndpoints {
		served = append(served, ep.TriageOperation().Operation)
	}
	if !slices.Equal(implemented, []string{"listContacts"}) {
		t.Errorf("the implementation's interface holds %v, want listContacts alone", implemented)
	}
	wantServed := []string{"triage", "triageMessage", "settleOnto", "dismiss"}
	for _, op := range wantServed {
		if !slices.Contains(served, op) {
			t.Errorf("triage.go serves %v, missing %q", served, op)
		}
	}
	if len(served) != len(wantServed) {
		t.Errorf("triage.go serves %d operations (%v), want %d", len(served), served, len(wantServed))
	}

	paths := naming.LocalPaths{
		ScalarGo:        "/repo/third_party/superscalar/go",
		SchemaIR:        "/repo/ir",
		SchemaRuntimeGo: "/repo/runtime/schema/go",
		HTTPRuntimeGo:   "/repo/runtime/http/go",
		RulesGo:         "/repo/runtime/rules/go",
	}
	if err := apigen.SetReplacePaths(output, paths, "/repo/schemas/dist/api/"+triageFixtures.api); err != nil {
		t.Fatalf("set replace paths: %v", err)
	}
	outDir := t.TempDir()
	if err := apigen.WriteAPI(output, outDir); err != nil {
		t.Fatalf("write api: %v", err)
	}

	triageGo, err := os.ReadFile(filepath.Join(outDir, "triage.go"))
	if err != nil {
		t.Fatalf("read triage.go: %v", err)
	}
	for _, want := range []string{
		"type triageRoutes struct",
		"r.inbound.TriagePage(",
		"r.inbound.TriageMessageByID(",
		"r.inbound.TriageSettleOnto(",
		"r.inbound.TriageDismiss(",
	} {
		if !strings.Contains(string(triageGo), want) {
			t.Errorf("triage.go missing %q:\n%s", want, string(triageGo))
		}
	}

	routesGo, err := os.ReadFile(filepath.Join(outDir, "routes.go"))
	if err != nil {
		t.Fatalf("read routes.go: %v", err)
	}
	for _, want := range []string{
		"Inbound *inbound.Inbound",
		"Config.Inbound is required",
		"&triageRoutes{inbound: cfg.Inbound}",
		"func createTriageTriageHandler(impl *triageRoutes)",
		"func createTriageTriageMessageHandler(impl *triageRoutes)",
		"func createTriageSettleOntoHandler(impl *triageRoutes)",
		"func createTriageDismissHandler(impl *triageRoutes)",
	} {
		if !strings.Contains(string(routesGo), want) {
			t.Errorf("routes.go missing %q", want)
		}
	}

	interfacesGo, err := os.ReadFile(filepath.Join(outDir, "interfaces.go"))
	if err != nil {
		t.Fatalf("read interfaces.go: %v", err)
	}
	if strings.Contains(string(interfacesGo), "TriageImplementation") {
		t.Errorf("interfaces.go should omit TriageImplementation:\n%s", string(interfacesGo))
	}
}

// TestTriageAPIWithoutInbound verifies that a Go server with triage operations
// refuses generation when Deps.Wiring has no inbound path.
func TestTriageAPIWithoutInbound(t *testing.T) {
	output := generateTriageAPI(t)
	output.Deps.Wiring = nil
	if _, err := apigen.ImplementedOutput(output); err == nil || !strings.Contains(err.Error(), "Deps.Wiring holds no inbound path") {
		t.Errorf("ImplementedOutput without inbound wiring = %v", err)
	}
}

// TestTriageAPICompiles generates fixture-parties-db's Go types and ORM and
// fixture-triage-api's Go types and API module, then builds and vets the API.
func TestTriageAPICompiles(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}
	api, db := loadFixturePair(t, triageFixtures)
	apiDir, _ := writeFixtureModulesWith(t, triageFixtures, api, db, nil)
	for _, args := range [][]string{{"mod", "tidy"}, {"build", "./..."}, {"vet", "./..."}} {
		cmd := exec.Command("go", args...)
		cmd.Dir = apiDir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("go %s in the generated triage API module: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
}
