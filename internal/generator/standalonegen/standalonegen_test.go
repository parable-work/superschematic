package standalonegen_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/generator/codegen"
	"github.com/parable-work/superschematic/internal/generator/mcptools"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/servergen"
	"github.com/parable-work/superschematic/internal/generator/sqlutil"
	"github.com/parable-work/superschematic/internal/generator/standalonegen"
	"github.com/parable-work/superschematic/internal/generator/tsrestgen"
	"github.com/parable-work/superschematic/internal/goldentest"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
)

const fixturesDir = "../../loader/tsreader/testdata/services"

var fixedClock = codegen.FixedClock(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC))

// mcpPackage is the standalone package of fixture-mcp, the tool documents'
// fixture: visible, hidden and unclassified operations, every replay mode
// and an invocation policy of ask. mcp is outputs.api.mcp; rewrite edits
// the loaded schema first when set, and options the endpoints' extraction.
func mcpPackage(t *testing.T, mcp bool, n naming.Naming, rewrite func(*ir.Schema), options func(*apigen.Options)) (*standalonegen.Package, *tsrestgen.APIOutput) {
	t.Helper()
	schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-mcp"))
	if err != nil {
		t.Fatalf("load fixture-mcp: %v", err)
	}
	if rewrite != nil {
		rewrite(schema)
	}
	opts := apigen.Options{Provider: sessionauth.Provider{}, SchemaName: "fixture-mcp", Clock: fixedClock, Naming: n}
	if options != nil {
		options(&opts)
	}
	routes, err := apigen.Generate(schema, opts)
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}
	api, err := tsrestgen.Generate(schema, routes, tsrestgen.Options{SchemaName: "fixture-mcp", Clock: fixedClock, MCP: mcp, Naming: n})
	if err != nil {
		t.Fatalf("tsrestgen.Generate: %v", err)
	}
	pkg, err := standalonegen.Plan(standalonegen.Input{API: api, Routes: routes, MCP: mcp, Naming: n, Clock: fixedClock})
	if err != nil {
		t.Fatalf("Plan: %v", err)
	}
	return pkg, api
}

func filesOf(t *testing.T, pkg *standalonegen.Package) map[string][]byte {
	t.Helper()
	files, err := pkg.Files()
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func manifestOf(t *testing.T, pkg *standalonegen.Package) mcptools.Manifest {
	t.Helper()
	var manifest mcptools.Manifest
	if err := json.Unmarshal(pkg.Manifest, &manifest); err != nil {
		t.Fatalf("mcp-manifest.json is not a manifest: %v", err)
	}
	return manifest
}

// TestStandalonePackageGolden pins the standalone package of an API with
// outputs.api.standalone and outputs.api.mcp on (#1098): its entry, its
// script, its package.json and its tool manifest. openapi.json is apigen's
// document, pinned by apigen's own golden. Regenerate with:
//
//	go test ./internal/generator/standalonegen -run TestStandalonePackageGolden -update
func TestStandalonePackageGolden(t *testing.T) {
	pkg, _ := mcpPackage(t, true, naming.Default(), nil, nil)
	files := filesOf(t, pkg)
	if len(files) != 5 {
		t.Fatalf("the package has %d files, want entry.ts, bundle.ts, package.json, openapi.json and mcp-manifest.json", len(files))
	}
	for _, name := range []string{standalonegen.EntryFile, standalonegen.BundleScriptFile, standalonegen.PackageFile, standalonegen.ManifestFile} {
		golden := filepath.Join("testdata", "golden", "fixture-mcp", name)
		if goldentest.Updating() {
			if err := os.MkdirAll(filepath.Dir(golden), 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(golden, files[name], 0o644); err != nil {
				t.Fatal(err)
			}
			continue
		}
		want, err := os.ReadFile(golden)
		if err != nil {
			t.Fatalf("%s has no golden (run with -update): %v", name, err)
		}
		if !bytes.Equal(files[name], want) {
			t.Errorf("%s differs from golden (run with -update to accept)", name)
		}
	}
}

// canonical is value as codegen.CanonicalJSON writes it.
func canonical(t *testing.T, value any) string {
	t.Helper()
	out, err := codegen.CanonicalJSON(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

// TestManifestIsTheTableTheRouterServes: the manifest's tools are the
// table mcp.ts declares, tool for tool and member for member, so a host
// that reads the manifest and a client that asks the endpoint are told the
// same. Each tool's operation, as the manifest binds it, is the route the
// table names, and its confirmation is the table's.
func TestManifestIsTheTableTheRouterServes(t *testing.T) {
	pkg, api := mcpPackage(t, true, naming.Default(), nil, nil)
	manifest := manifestOf(t, pkg)
	if manifest.ManifestVersion != mcptools.ManifestVersion || manifest.Service != "fixture-mcp" {
		t.Errorf("the manifest is version %d of %s", manifest.ManifestVersion, manifest.Service)
	}
	if !manifest.Endpoint.Served || manifest.Endpoint.Path != mcptools.Path {
		t.Errorf("the endpoint = %+v, want it served at %s", manifest.Endpoint, mcptools.Path)
	}

	// The table as the package writes it.
	dir := t.TempDir()
	if err := tsrestgen.WriteAPI(api, dir); err != nil {
		t.Fatal(err)
	}
	source, err := os.ReadFile(filepath.Join(dir, tsrestgen.MCPFile))
	if err != nil {
		t.Fatal(err)
	}
	_, literal, ok := strings.Cut(string(source), "export const mcpTools: readonly McpRouteTool[] = ")
	if !ok {
		t.Fatalf("mcp.ts declares no mcpTools:\n%s", source)
	}
	var table []map[string]json.RawMessage
	if err := json.Unmarshal([]byte(strings.TrimSuffix(strings.TrimSpace(literal), ";")), &table); err != nil {
		t.Fatalf("mcp.ts's mcpTools is not JSON: %v", err)
	}
	var listed []map[string]json.RawMessage
	if err := json.Unmarshal(pkg.Manifest, &struct {
		Tools *[]map[string]json.RawMessage `json:"tools"`
	}{&listed}); err != nil {
		t.Fatal(err)
	}
	if len(table) == 0 || len(table) != len(listed) {
		t.Fatalf("mcp.ts has %d tools and the manifest %d", len(table), len(listed))
	}
	for i, tool := range table {
		entry := listed[i]
		// What tools/list answers of the tool, and what an agent run's gate reads.
		for _, key := range []string{"name", "title", "description", "inputSchema", "annotations", "_meta", "autonomy", "task"} {
			if (tool[key] == nil) != (entry[key] == nil) {
				t.Errorf("tool %s: %s is in one of mcp.ts and the manifest alone", tool["name"], key)
				continue
			}
			if tool[key] != nil && canonical(t, tool[key]) != canonical(t, entry[key]) {
				t.Errorf("tool %s: %s differs:\nmcp.ts   %s\nmanifest %s", tool["name"], key, tool[key], entry[key])
			}
		}
		operation := manifest.Tools[i].Operation
		if canonical(t, tool["operation"]) != canonical(t, operation.Key) {
			t.Errorf("tool %s runs through %s in mcp.ts and %q in the manifest", tool["name"], tool["operation"], operation.Key)
		}
		if canonical(t, tool["arguments"]) != canonical(t, operation.Arguments) {
			t.Errorf("tool %s: its arguments go %s in mcp.ts and %+v in the manifest", tool["name"], tool["arguments"], operation.Arguments)
		}
		confirm := string(tool["confirm"]) == "true"
		if confirmation := manifest.Tools[i].Confirmation; confirmation.Required != confirm || (confirmation.Argument == mcptools.ConfirmationArgument) != confirm {
			t.Errorf("tool %s: confirm is %v in mcp.ts and the manifest's confirmation %+v", tool["name"], confirm, confirmation)
		}
	}

	// The route of each tool is the router's.
	routes := map[string]tsrestgen.EndpointInfo{}
	for _, endpoint := range api.Endpoints {
		routes[endpoint.Key] = endpoint
	}
	for _, tool := range manifest.Tools {
		route, ok := routes[tool.Operation.Key]
		if !ok {
			t.Errorf("tool %s names operation %q, which the router does not mount", tool.Name, tool.Operation.Key)
			continue
		}
		if tool.Operation.Method != strings.ToUpper(route.Method) || tool.Operation.Path != route.Path {
			t.Errorf("tool %s is bound to %s %s, and its route is %s %s", tool.Name, tool.Operation.Method, tool.Operation.Path, route.Method, route.Path)
		}
	}
}

// TestManifestDescribesEachTool: beside the table's members, a tool's
// entry states what the runtime and the tool documents hold of it: the
// confirmation of a tool that asks, the replay contract of each mode, the
// full argument schema and the concise one a model is shown, and the
// digest tools/schema.json gives its parameters.
func TestManifestDescribesEachTool(t *testing.T) {
	pkg, _ := mcpPackage(t, true, naming.Default(), nil, nil)
	manifest := manifestOf(t, pkg)
	tools := map[string]mcptools.ManifestTool{}
	for _, tool := range manifest.Tools {
		tools[tool.Name] = tool
	}
	for _, name := range []string{"get_order", "list_orders", "open_return", "update_order"} {
		if _, ok := tools[name]; !ok {
			t.Fatalf("the manifest has no tool %s: %v", name, reflect.ValueOf(tools).MapKeys())
		}
	}

	// update_order asks; the others run.
	ask := tools["update_order"].Confirmation
	if !ask.Required || ask.Argument != "confirmationToken" || ask.Policy != (mcptools.ManifestPolicyValue{Key: "invocationPolicy", Value: "ask"}) {
		t.Errorf("update_order's confirmation = %+v", ask)
	}
	auto := tools["get_order"].Confirmation
	if auto.Required || auto.Argument != "" || auto.Policy != (mcptools.ManifestPolicyValue{Key: "invocationPolicy", Value: "auto"}) {
		t.Errorf("get_order's confirmation = %+v", auto)
	}

	// Each replay mode, with its pointers.
	if got := tools["get_order"].Replay; got.Mode != "read_only" || len(got.IdempotencyKeyPointers) != 0 || len(got.ExpectedRevisionPointers) != 0 {
		t.Errorf("get_order's replay = %+v", got)
	}
	if got := tools["open_return"].Replay; got.Mode != "idempotent" || !reflect.DeepEqual(got.IdempotencyKeyPointers, []string{"/requestId"}) {
		t.Errorf("open_return's replay = %+v", got)
	}
	if got := tools["update_order"].Replay; got.Mode != "compare_and_swap" || len(got.ExpectedRevisionPointers) == 0 {
		t.Errorf("update_order's replay = %+v", got)
	}
	if !tools["open_return"].Annotations.IdempotentHint || tools["open_return"].Annotations.DestructiveHint {
		t.Errorf("open_return's annotations = %+v", tools["open_return"].Annotations)
	}

	for name, tool := range tools {
		var full, concise struct {
			Type       string                     `json:"type"`
			Properties map[string]json.RawMessage `json:"properties"`
		}
		if err := json.Unmarshal(tool.InputSchema, &full); err != nil || full.Type != "object" {
			t.Errorf("%s's inputSchema is no object schema: %v\n%s", name, err, tool.InputSchema)
		}
		if err := json.Unmarshal(tool.ModelInputSchema, &concise); err != nil || concise.Type != "object" {
			t.Errorf("%s's modelInputSchema is no object schema: %v\n%s", name, err, tool.ModelInputSchema)
		}
		// The concise schema names every argument the full one does, and
		// carries no vendor key.
		for property := range full.Properties {
			if _, ok := concise.Properties[property]; !ok {
				t.Errorf("%s's modelInputSchema lacks the argument %s", name, property)
			}
		}
		if strings.Contains(string(tool.ModelInputSchema), `"x-`) {
			t.Errorf("%s's modelInputSchema carries a vendor key: %s", name, tool.ModelInputSchema)
		}
		if len(tool.ModelInputSchemaFull) != 0 {
			t.Errorf("%s's modelInputSchema abbreviates a shape with no budget set: %s", name, tool.ModelInputSchemaFull)
		}
		if !strings.HasPrefix(tool.InputSchemaDigest, "sha256:") || len(tool.InputSchemaDigest) != len("sha256:")+64 {
			t.Errorf("%s's inputSchemaDigest = %q", name, tool.InputSchemaDigest)
		}
		if tool.Idempotency != nil {
			t.Errorf("%s has an @idempotent: %+v", name, tool.Idempotency)
		}
		// The core writes each operation's @docs under its own x- key.
		if len(tool.OpenAPIExtensions) == 0 {
			t.Errorf("%s has none of its operation's x- keys", name)
		}
	}
	// A scalar's name is a vendor key of the full schema alone.
	if !strings.Contains(string(tools["get_order"].InputSchema), apigen.DefaultToolScalarKey) {
		t.Errorf("get_order's inputSchema lacks %s: %s", apigen.DefaultToolScalarKey, tools["get_order"].InputSchema)
	}
}

// TestManifestStatesAnIdempotentOperation: the tool of an @idempotent
// operation (D140) states the header a request carries the key in, the
// argument the endpoint takes it in, whether a call needs one and how long
// its answer is kept. The argument is the endpoint's: the tool's own
// schema does not list it.
func TestManifestStatesAnIdempotentOperation(t *testing.T) {
	db, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-idempotent-db"))
	if err != nil {
		t.Fatal(err)
	}
	table, err := sqlutil.IdempotencyTableOf(db)
	if err != nil {
		t.Fatal(err)
	}
	rewrite := func(schema *ir.Schema) {
		for _, set := range schema.OperationSets {
			for _, op := range set.Operations {
				switch {
				case op.MCP == nil:
				case op.MCP.Handle == "open_return":
					op.Idempotent = &ir.IdempotentConfig{TTLSeconds: 600, Required: true}
				case op.MCP.Handle == "update_order":
					op.Idempotent = &ir.IdempotentConfig{}
				}
			}
		}
	}
	pkg, _ := mcpPackage(t, true, naming.Default(), rewrite, func(o *apigen.Options) { o.IdempotencyTable = table })
	for _, tool := range manifestOf(t, pkg).Tools {
		var want *mcptools.ManifestIdempotency
		switch tool.Name {
		case "open_return":
			want = &mcptools.ManifestIdempotency{Header: "Idempotency-Key", Argument: "idempotencyKey", Required: true, TTLSeconds: 600}
		case "update_order":
			want = &mcptools.ManifestIdempotency{Header: "Idempotency-Key", Argument: "idempotencyKey", TTLSeconds: ir.DefaultIdempotencyTTLSeconds}
		}
		if !reflect.DeepEqual(tool.Idempotency, want) {
			t.Errorf("%s's idempotency = %+v, want %+v", tool.Name, tool.Idempotency, want)
		}
		if strings.Contains(string(tool.InputSchema), `"idempotencyKey"`) || strings.Contains(string(tool.ModelInputSchema), `"idempotencyKey"`) {
			t.Errorf("%s's own schema lists the endpoint's key argument: %s", tool.Name, tool.InputSchema)
		}
	}
}

// TestManifestListsTheToolsWithoutTheEndpoint: with outputs.api.mcp off
// the router serves no endpoint and declares no table, and the manifest
// lists the same tools for a gateway that serves them itself.
func TestManifestListsTheToolsWithoutTheEndpoint(t *testing.T) {
	served, _ := mcpPackage(t, true, naming.Default(), nil, nil)
	unserved, api := mcpPackage(t, false, naming.Default(), nil, nil)
	if api.MCP != nil {
		t.Fatal("outputs.api.mcp is off, and the package has an MCP endpoint")
	}
	manifest := manifestOf(t, unserved)
	if manifest.Endpoint.Served {
		t.Errorf("the endpoint = %+v, want it not served", manifest.Endpoint)
	}
	manifest.Endpoint.Served = true
	if canonical(t, manifest) != canonical(t, manifestOf(t, served)) {
		t.Error("the manifest's tools differ with outputs.api.mcp off")
	}
}

// TestJSONArtifactsAreCanonical: openapi.json and mcp-manifest.json are
// written with every object's keys sorted, two spaces of indentation and
// one trailing newline, so each is the same bytes for the same schema; and
// openapi.json is the document the API's package serves.
func TestJSONArtifactsAreCanonical(t *testing.T) {
	pkg, api := mcpPackage(t, true, naming.Default(), nil, nil)
	for name, data := range map[string][]byte{standalonegen.OpenAPIFile: pkg.OpenAPI, standalonegen.ManifestFile: pkg.Manifest} {
		if !bytes.HasSuffix(data, []byte("}\n")) || bytes.HasSuffix(data, []byte("\n\n")) {
			t.Errorf("%s does not end in one newline", name)
		}
		if again := canonical(t, json.RawMessage(data)); again != string(data) {
			t.Errorf("%s is not canonical JSON", name)
		}
		if !bytes.Contains(data, []byte("\n  \"")) || bytes.Contains(data, []byte("\t")) {
			t.Errorf("%s is not indented by two spaces", name)
		}
		checkSortedKeys(t, name, data)
	}
	var written, served any
	if err := json.Unmarshal(pkg.OpenAPI, &written); err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal([]byte(api.OpenAPISpecRaw), &served); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(written, served) {
		t.Error("openapi.json is not the document the API's package serves")
	}
	// Twice, the same bytes.
	again, _ := mcpPackage(t, true, naming.Default(), nil, nil)
	first, second := filesOf(t, pkg), filesOf(t, again)
	for name := range first {
		if !bytes.Equal(first[name], second[name]) {
			t.Errorf("%s differs between two plans of one schema", name)
		}
	}
}

// checkSortedKeys fails when an object of data lists its keys out of
// order.
func checkSortedKeys(t *testing.T, name string, data []byte) {
	t.Helper()
	decoder := json.NewDecoder(bytes.NewReader(data))
	// Each open object's last key; nil for an array.
	var last []*string
	expectKey := false
	for {
		token, err := decoder.Token()
		if err != nil {
			return
		}
		switch typed := token.(type) {
		case json.Delim:
			switch typed {
			case '{':
				last = append(last, new(string))
				expectKey = true
			case '[':
				last = append(last, nil)
				expectKey = false
			default:
				last = last[:len(last)-1]
				expectKey = len(last) > 0 && last[len(last)-1] != nil
			}
			continue
		case string:
			if expectKey {
				if previous := last[len(last)-1]; *previous != "" && typed <= *previous {
					t.Errorf("%s lists the key %q after %q", name, typed, *previous)
				} else {
					*previous = typed
				}
				expectKey = false
				continue
			}
		}
		expectKey = len(last) > 0 && last[len(last)-1] != nil
	}
}

// TestStandalonePackageFollowsNaming: every package the entry, the script
// and package.json name comes from the naming, so a distribution with its
// own scope and its own runtime packages gets a package that names none of
// the core's.
func TestStandalonePackageFollowsNaming(t *testing.T) {
	n := naming.Default()
	n.NpmScope = "@acme"
	n.ScalarNpmPackage = "acme-scalars"
	n.HTTPRuntimeNpmPackage = "@acme-runtime/http"
	n.RulesNpmPackage = "@acme-runtime/rules"
	n.VersionGraphNpmPackage = "@acme-runtime/graph"
	pkg, _ := mcpPackage(t, true, n, nil, nil)
	files := filesOf(t, pkg)
	for _, name := range []string{standalonegen.EntryFile, standalonegen.BundleScriptFile, standalonegen.PackageFile} {
		for _, core := range []string{"@schemas", "@superschematic", "superscalar'", `superscalar"`} {
			if strings.Contains(string(files[name]), core) {
				t.Errorf("%s names %s under a naming with a scope and runtime packages of its own:\n%s", name, core, files[name])
			}
		}
	}
	for file, want := range map[string][]string{
		standalonegen.EntryFile: {
			"export * from '@acme/fixture-mcp-api';",
			"export * as runtime from '@acme-runtime/http';",
			"export * as hono from '@acme-runtime/http/hono';",
			"export * as worker from '@acme-runtime/http/worker';",
		},
		standalonegen.BundleScriptFile: {
			"const WASM_PACKAGES: readonly string[] = ['acme-scalars', '@acme-runtime/rules', '@acme-runtime/graph'];",
			"const PACKAGE = '@acme/fixture-mcp-standalone';",
			"const BUN_VERSION = '" + servergen.BunVersion + "';",
		},
		standalonegen.PackageFile: {
			`"name": "@acme/fixture-mcp-standalone"`,
			`"@acme/fixture-mcp-api": "workspace:*"`,
			`"@acme-runtime/http": "*"`,
			`"acme-scalars": "*"`,
		},
	} {
		for _, line := range want {
			if !strings.Contains(string(files[file]), line) {
				t.Errorf("%s lacks %q:\n%s", file, line, files[file])
			}
		}
	}
	// An API with no database has no repositories and opens no pool.
	for _, namespace := range []string{"export * as orm ", "export * as postgres "} {
		if strings.Contains(string(files[standalonegen.EntryFile]), namespace) {
			t.Errorf("entry.ts of an API with no database has %q", namespace)
		}
	}
}

// TestStandalonePackageOfAnAPIOverADatabase: an API whose Deps holds its
// database's repositories exports them, and the runtime's Postgres entry
// that opens their pool; one whose database declares a version graph
// exports each graph's facade and the client it is built over, and its
// package depends on the database's types and on the version-graph
// package, which bundle.ts resolves from it; and one whose database gives a
// formula its source exports the evaluator (#1314), which no other
// package has a file or a dependency of.
func TestStandalonePackageOfAnAPIOverADatabase(t *testing.T) {
	schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-mcp"))
	if err != nil {
		t.Fatal(err)
	}
	routes, err := apigen.Generate(schema, apigen.Options{Provider: sessionauth.Provider{}, SchemaName: "fixture-mcp", Clock: fixedClock})
	if err != nil {
		t.Fatal(err)
	}
	plan := func(deps tsrestgen.DepsInfo) map[string][]byte {
		api, err := tsrestgen.Generate(schema, routes, tsrestgen.Options{SchemaName: "fixture-mcp", Clock: fixedClock})
		if err != nil {
			t.Fatal(err)
		}
		if err := api.SetDeps(deps); err != nil {
			t.Fatal(err)
		}
		pkg, err := standalonegen.Plan(standalonegen.Input{API: api, Routes: routes, Clock: fixedClock})
		if err != nil {
			t.Fatal(err)
		}
		return filesOf(t, pkg)
	}
	exports := func(files map[string][]byte) []string {
		var lines []string
		for _, line := range strings.Split(string(files[standalonegen.EntryFile]), "\n") {
			if strings.HasPrefix(line, "export ") {
				lines = append(lines, line)
			}
		}
		return lines
	}

	database := tsrestgen.DepsInfo{Database: "shop-db", DatabaseTypesPackage: "@schemas/shop-db-types", ORM: "ShopDbOrm"}
	files := plan(database)
	if got, want := exports(files), []string{
		"export * from '@schemas/fixture-mcp-api';",
		"export * as orm from '@schemas/shop-db-types/orm';",
		"export * as runtime from '@superschematic/http-runtime';",
		"export * as hono from '@superschematic/http-runtime/hono';",
		"export * as postgres from '@superschematic/http-runtime/postgres';",
		"export * as worker from '@superschematic/http-runtime/worker';",
	}; !reflect.DeepEqual(got, want) {
		t.Errorf("entry.ts over a database exports\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if pkg := string(files[standalonegen.PackageFile]); !strings.Contains(pkg, `"@schemas/shop-db-types": "workspace:*"`) || strings.Contains(pkg, "versiongraph") || strings.Contains(pkg, "rules") {
		t.Errorf("package.json over a database with no graph and no behavior:\n%s", pkg)
	}

	database.Graphs = []tsrestgen.DepsGraph{{Member: "recipe", Facade: "RecipeGraph"}}
	files = plan(database)
	if got, want := exports(files), []string{
		"export * from '@schemas/fixture-mcp-api';",
		"export * as orm from '@schemas/shop-db-types/orm';",
		"export * as graphs from '@schemas/shop-db-types/versiongraph';",
		"export * as runtime from '@superschematic/http-runtime';",
		"export * as hono from '@superschematic/http-runtime/hono';",
		"export * as postgres from '@superschematic/http-runtime/postgres';",
		"export * as versiongraph from '@superschematic/versiongraph/postgres';",
		"export * as worker from '@superschematic/http-runtime/worker';",
	}; !reflect.DeepEqual(got, want) {
		t.Errorf("entry.ts over a database with a version graph exports\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if pkg := string(files[standalonegen.PackageFile]); !strings.Contains(pkg, `"@superschematic/versiongraph": "*"`) {
		t.Errorf("package.json over a database with a version graph does not depend on the version-graph package:\n%s", pkg)
	}
	if _, ok := files[standalonegen.FormulasFile]; ok || strings.Contains(string(files[standalonegen.PackageFile]), "formulas") || strings.Contains(string(files[standalonegen.BundleScriptFile]), "formula") {
		t.Errorf("the package over a database with no formula source knows the evaluator: %v", slices.Sorted(maps.Keys(files)))
	}

	database.Graphs, database.FormulaSource = nil, "Line.subtotal"
	files = plan(database)
	if got, want := exports(files), []string{
		"export * from '@schemas/fixture-mcp-api';",
		"export * as orm from '@schemas/shop-db-types/orm';",
		"export * as formulas from './formulas';",
		"export * as runtime from '@superschematic/http-runtime';",
		"export * as hono from '@superschematic/http-runtime/hono';",
		"export * as postgres from '@superschematic/http-runtime/postgres';",
		"export * as worker from '@superschematic/http-runtime/worker';",
	}; !reflect.DeepEqual(got, want) {
		t.Errorf("entry.ts over a database with a formula source exports\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if pkg := string(files[standalonegen.PackageFile]); !strings.Contains(pkg, `"@superschematic/formulas": "*"`) {
		t.Errorf("package.json over a database with a formula source does not depend on the evaluator's package:\n%s", pkg)
	}
	for _, line := range []string{
		"import { openFormulaEvaluator as open, type FormulaEvaluator } from '@superschematic/formulas/workerd';",
		"import { stripTypeScriptTypes } from '@superschematic/http-runtime/formulas';",
		"formulasCaller: { subject: 'fixture-mcp/Formulas' }",
	} {
		if !strings.Contains(string(files[standalonegen.FormulasFile]), line) {
			t.Errorf("formulas.ts lacks %q:\n%s", line, files[standalonegen.FormulasFile])
		}
	}
}

// TestPlanRefusesADatabaseOnSQLite: the bundle opens a Postgres database,
// so an API whose database lists sqlite first is refused by name.
func TestPlanRefusesADatabaseOnSQLite(t *testing.T) {
	schema, err := loader.LoadService(filepath.Join(fixturesDir, "fixture-mcp"))
	if err != nil {
		t.Fatal(err)
	}
	routes, err := apigen.Generate(schema, apigen.Options{Provider: sessionauth.Provider{}, SchemaName: "fixture-mcp", Clock: fixedClock})
	if err != nil {
		t.Fatal(err)
	}
	api, err := tsrestgen.Generate(schema, routes, tsrestgen.Options{SchemaName: "fixture-mcp", Clock: fixedClock})
	if err != nil {
		t.Fatal(err)
	}
	if err := api.SetDeps(tsrestgen.DepsInfo{Database: "notes-db", Dialect: tsrestgen.SQLiteDialect}); err != nil {
		t.Fatal(err)
	}
	_, err = standalonegen.Plan(standalonegen.Input{API: api, Routes: routes, Clock: fixedClock})
	want := "outputs.api.standalone is set on fixture-mcp, whose database notes-db lists sqlite first: the standalone bundle runs on Node over Postgres; list postgres first in notes-db's outputs.sql.dialects, or remove standalone"
	if err == nil || !strings.Contains(err.Error(), want) {
		t.Fatalf("Plan = %v, want %q", err, want)
	}
}

// TestFormulasWorkersStandaloneRemovesTheEvaluator (#1314): a build of an
// API whose database gives no formula its source any more removes the
// formulas.ts an earlier one wrote, which imports a package the package no
// longer depends on.
func TestFormulasWorkersStandaloneRemovesTheEvaluator(t *testing.T) {
	pkg, _ := mcpPackage(t, true, naming.Default(), nil, nil)
	dir := t.TempDir()
	file := filepath.Join(dir, standalonegen.FormulasFile)
	pkg.Formulas = &standalonegen.Formulas{Package: "@superschematic/formulas", Runtime: "@superschematic/http-runtime/formulas", Source: "Line.subtotal", Database: "shop-db", Subject: "fixture-mcp/Formulas"}
	if err := pkg.Write(dir); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(file); err != nil {
		t.Fatalf("the package over a formula source has no %s: %v", standalonegen.FormulasFile, err)
	}
	pkg.Formulas = nil
	for range 2 {
		if err := pkg.Write(dir); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(file); !errors.Is(err, fs.ErrNotExist) {
			t.Fatalf("a build with no formula source left %s: %v", standalonegen.FormulasFile, err)
		}
	}
}
