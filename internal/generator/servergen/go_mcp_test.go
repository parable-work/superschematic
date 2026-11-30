package servergen_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/envgen"
	"github.com/parable-work/superschematic/internal/generator/servergen"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
)

// goMCPGoldenRoot holds the entrypoint of a Go server whose API serves its
// MCP endpoint over a database with the runtime's wiring (#660).
const goMCPGoldenRoot = "testdata/golden/wiring/go-mcp"

// TestGoServerBuildsItsMCPEndpointGolden: the server of an API with
// outputs.api.mcp on builds its router with Config.MCP: the confirmation
// key its config holds (D93), the dispatcher's MCPCallGate, which holds an
// agent run's call to its autonomy by the tool's @autonomy (#621), and the
// calendar's and search's tools the API package's MCPTools serves (#616);
// its worker builds none of it, since a worker serves no request.
// Regenerate with:
//
//	go test ./internal/generator/servergen -run TestGoServerBuildsItsMCPEndpointGolden -update
func TestGoServerBuildsItsMCPEndpointGolden(t *testing.T) {
	repoRoot := testpaths.TempDir(t)
	withMCP := func(in servergen.Input) servergen.Input {
		in.APIs[0].Output.MCP = &apigen.GoMCP{RequiresAuth: true, Confirming: []string{"close_duty"}, ConfirmationKey: "McpConfirmationKey"}
		return in
	}
	in := withMCP(goWiringInput(repoRoot))
	s, err := servergen.Plan(in)
	if err != nil {
		t.Fatal(err)
	}
	if err := servergen.Write(s, in.Dir); err != nil {
		t.Fatal(err)
	}
	compareGoldens(t, goMCPGoldenRoot, map[string]string{
		"server/" + servergen.MainFile: filepath.Join(in.Dir, servergen.MainFile),
	})

	worker := withMCP(goWiringInput(repoRoot))
	worker.Server = "workflow-notify"
	worker.Dir = filepath.Join(filepath.Dir(in.Dir), worker.Server)
	worker.Worker = &servergen.WorkerInput{Name: "Notify"}
	w, err := servergen.Plan(worker)
	if err != nil {
		t.Fatal(err)
	}
	if err := servergen.Write(w, worker.Dir); err != nil {
		t.Fatal(err)
	}
	main, err := os.ReadFile(filepath.Join(worker.Dir, servergen.MainFile))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(main), "MCPOptions") {
		t.Errorf("the worker builds an MCP endpoint:\n%s", main)
	}
}

// TestGoServerWiresSharedMCPConfirmationStore verifies that a Go server with
// MCP confirming tools wires MemoryStoreConfirmationStore into Config.MCP when
// the API has a memory store configured (#668), preferring rateLimitStore, and
// omits ConfirmationStore when no memory store is configured.
func TestGoServerWiresSharedMCPConfirmationStore(t *testing.T) {
	repoRoot := testpaths.TempDir(t)
	in := goWiringInput(repoRoot)
	o := in.APIs[0].Output
	o.MCP = &apigen.GoMCP{RequiresAuth: true, Confirming: []string{"close_duty"}, ConfirmationKey: "McpConfirmationKey"}
	o.Deps.MemoryStores = []apigen.DepsMemoryStore{{Service: "shop-cache", Field: "ShopCache"}}
	o.Deps.RateLimitStore = "shop-cache"
	o.EnvConfig.Derived = append(o.EnvConfig.Derived, envgen.DerivedField{
		Key:     "SHOP_CACHE_MEMORY_STORE",
		GoName:  "ShopCacheMemoryStore",
		Kind:    ir.EdgeMemoryStore,
		Service: "shop-cache",
	})

	s, err := servergen.Plan(in)
	if err != nil {
		t.Fatal(err)
	}
	if err := servergen.Write(s, in.Dir); err != nil {
		t.Fatal(err)
	}
	mainBytes, err := os.ReadFile(filepath.Join(in.Dir, servergen.MainFile))
	if err != nil {
		t.Fatal(err)
	}
	main := string(mainBytes)
	for _, want := range []string{
		`runtimemcp "github.com/parable-work/superschematic/runtime/http/go/mcp"`,
		`ConfirmationKey:   []byte(fixtureWorkflowApiConfig.McpConfirmationKey),`,
		`ConfirmationStore: runtimemcp.NewMemoryStoreConfirmationStore(shopCacheStore, "fixture-workflow-api"),`,
	} {
		if !strings.Contains(main, want) {
			t.Errorf("main.go missing %q:\n%s", want, main)
		}
	}
}

// TestGoServerBuildsItsMCPEndpointOnSQLite verifies that a Go server over a
// sqlite-first database with MCP enabled opens its SQLite file via
// sqlitefile.Open and wires MCPTools (calendar + search) into Config.MCP
// (#616).
func TestGoServerBuildsItsMCPEndpointOnSQLite(t *testing.T) {
	repoRoot := testpaths.TempDir(t)
	in := goSQLiteWiringInput(repoRoot)
	in.APIs[0].Output.MCP = &apigen.GoMCP{RequiresAuth: true, Confirming: []string{"close_duty"}, ConfirmationKey: "McpConfirmationKey"}

	s, err := servergen.Plan(in)
	if err != nil {
		t.Fatal(err)
	}
	if err := servergen.Write(s, in.Dir); err != nil {
		t.Fatal(err)
	}
	mainBytes, err := os.ReadFile(filepath.Join(in.Dir, servergen.MainFile))
	if err != nil {
		t.Fatal(err)
	}
	main := string(mainBytes)
	if strings.Contains(main, "pgxpool") {
		t.Errorf("sqlite-first main.go unexpectedly references pgxpool:\n%s", main)
	}
	words := strings.Join(strings.Fields(main), " ")
	for _, want := range []string{
		"sqlitefile.Open(",
		"fixtureWorkflowDb, err := fixtureworkflowdborm.OpenSQLite(ctx, fixtureWorkflowDbSQL)",
		"MCP: fixtureworkflowapi.MCPOptions{",
		"ConfirmationKey: []byte(fixtureWorkflowApiConfig.McpConfirmationKey),",
		"CallGate: fixtureWorkflowApiDeps.Agents.MCPCallGate(),",
		"Tools: fixtureworkflowapi.MCPTools(fixtureWorkflowDb.CrossTables(), fixtureWorkflowApiWiring),",
	} {
		if !strings.Contains(words, want) {
			t.Errorf("main.go missing %q:\n%s", want, main)
		}
	}
}
