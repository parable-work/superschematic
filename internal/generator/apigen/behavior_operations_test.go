package apigen_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/generator/behaviortypes"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/ormgen"
	"github.com/parable-work/superschematic/internal/generator/typegen"
	"github.com/parable-work/superschematic/internal/goldentest"
	"github.com/parable-work/superschematic/internal/testpaths"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
)

// The behavior operations fixture (D103): fixture-workflow-api serves the
// operations of fixture-workflow-db's Order and Shipment, whose fields are
// Workflows, from two @behaviorOperations sets, beside one authored
// operation, getOrder.
const (
	behaviorAPI = "fixture-workflow-api"
	behaviorDB  = "fixture-workflow-db"
)

// behaviorFixtures are an API that serves a table's behaviors and its one
// DB dependency (D103): fixture-workflow-api over fixture-workflow-db,
// fixture-timers-api over fixture-timers-db, or fixture-reactions-api over
// fixture-reactions-db.
type behaviorFixtures struct{ api, db string }

var (
	workflowFixtures  = behaviorFixtures{behaviorAPI, behaviorDB}
	timersFixtures    = behaviorFixtures{"fixture-timers-api", "fixture-timers-db"}
	reactionsFixtures = behaviorFixtures{"fixture-reactions-api", "fixture-reactions-db"}
)

// loadBehaviorFixtures loads fixture-workflow-api, with its behavior
// operations added, and fixture-workflow-db, its one DB dependency.
func loadBehaviorFixtures(t *testing.T) (api, db *ir.Schema) {
	t.Helper()
	return loadFixturePair(t, workflowFixtures)
}

// loadFixturePair loads an API, with its behavior operations and workers
// expanded, and its DB dependency.
func loadFixturePair(t *testing.T, f behaviorFixtures) (api, db *ir.Schema) {
	t.Helper()
	api, err := loader.LoadService(filepath.Join(fixturesDir, f.api))
	if err != nil {
		t.Fatalf("load %s: %v", f.api, err)
	}
	db, err = loader.LoadService(filepath.Join(fixturesDir, f.db))
	if err != nil {
		t.Fatalf("load %s: %v", f.db, err)
	}
	return api, db
}

// generateBehaviorAPI is the API output of fixture-workflow-api, which
// names no authDb, over fixture-workflow-db, as the dispatch layer
// generates it before it sets Deps.
func generateBehaviorAPI(t *testing.T, api, db *ir.Schema) *apigen.APIOutput {
	t.Helper()
	return generatePairAPI(t, workflowFixtures, api, db)
}

// generatePairAPI is the API output of f's API over its database, as the
// dispatch layer generates it before it sets Deps.
func generatePairAPI(t *testing.T, f behaviorFixtures, api, db *ir.Schema) *apigen.APIOutput {
	t.Helper()
	output, err := apigen.Generate(api, apigen.Options{
		Provider:     sessionauth.Provider{},
		SchemaName:   f.api,
		ModulePath:   "example.com/schemas/api/" + f.api,
		TypesModule:  "example.com/schemas/types/go/" + f.api,
		Dependencies: map[string]*ir.Schema{f.db: db},
		ModuleDependencies: []string{
			"example.com/schemas/types/go/" + f.db,
		},
		Clock: goModuleClock,
	})
	if err != nil {
		t.Fatalf("generate %s: %v", f.api, err)
	}
	if output == nil {
		t.Fatalf("no API output for %s", f.api)
	}
	if output.Deps.StateEnums, err = behaviortypes.FieldEnumNames(db, registry.New(naming.Default())); err != nil {
		t.Fatalf("the state fields of %s: %v", f.db, err)
	}
	return output
}

// TestWriteAPIGoldenBehaviorOperations generates the Go API module of
// fixture-workflow-api and holds the files the behavior operations change
// to their golden copies: the routes, mounted on handlers that call the
// ORM of fixture-workflow-db; the interfaces, which have no method for
// them and no implementation of shipment, whose every operation is a
// behavior's; behaviors.go; the OpenAPI document; the permission catalog,
// which lists the permissions the Workflows' configs name; and go.mod,
// which requires and replaces the rules module. Regenerate with:
// go test ./internal/generator/apigen -run TestWriteAPIGoldenBehaviorOperations -update
func TestWriteAPIGoldenBehaviorOperations(t *testing.T) {
	api, db := loadBehaviorFixtures(t)
	output := generateBehaviorAPI(t, api, db)

	var behaviors []string
	for _, ep := range output.Endpoints {
		if bo := ep.BehaviorOperation(); bo != nil {
			behaviors = append(behaviors, ep.Method+" "+ep.Path+" "+ep.BehaviorRepositoryCall())
		}
	}
	want := []string{
		"POST /api/order/{id}/status/transition GetOrderRepository().Status().Transition",
		"POST /api/shipment/{id}/payment-status/transition GetShipmentRepository().PaymentStatus().Transition",
		"POST /api/shipment/{id}/status/transition GetShipmentRepository().Status().Transition",
	}
	if !slices.Equal(behaviors, want) {
		t.Fatalf("behavior endpoints = %q, want %q", behaviors, want)
	}
	if output.Deps.Database != behaviorDB || !output.Deps.Rules {
		t.Fatalf("Deps = %+v, want the ORM of %s, which requires the rules module", output.Deps, behaviorDB)
	}

	view, err := apigen.ImplementedOutput(output)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(view.Namespaces, []string{"order"}) || len(view.Endpoints) != 1 || len(view.BehaviorEndpoints) != 3 {
		t.Fatalf("the implemented view has namespaces %v, %d endpoints and %d behavior endpoints, want [order], getOrder alone and 3", view.Namespaces, len(view.Endpoints), len(view.BehaviorEndpoints))
	}
	if !view.HasAuth || !view.HasPermissionEndpoints {
		t.Fatalf("the implemented view's router flags: HasAuth %t, HasPermissionEndpoints %t, want both: the behavior routes need a caller and orders.write", view.HasAuth, view.HasPermissionEndpoints)
	}

	paths := naming.LocalPaths{
		ScalarGo:        "/repo/third_party/superscalar/go",
		SchemaIR:        "/repo/ir",
		SchemaRuntimeGo: "/repo/runtime/schema/go",
		HTTPRuntimeGo:   "/repo/runtime/http/go",
		RulesGo:         "/repo/runtime/rules/go",
	}
	if err := apigen.SetReplacePaths(output, paths, "/repo/schemas/dist/api/"+behaviorAPI); err != nil {
		t.Fatalf("set replace paths: %v", err)
	}
	outDir := t.TempDir()
	if err := apigen.WriteAPI(output, outDir); err != nil {
		t.Fatalf("write api: %v", err)
	}

	goldenDir := filepath.Join("testdata", "golden", behaviorAPI)
	for _, name := range []string{"go.mod", "routes.go", "interfaces.go", "behaviors.go", "deps.go", "openapi.json", "permissions.json"} {
		got, err := os.ReadFile(filepath.Join(outDir, name))
		if err != nil {
			t.Fatalf("read generated %s: %v", name, err)
		}
		goldenPath := filepath.Join(goldenDir, name)
		if goldentest.Updating() {
			if err := os.MkdirAll(goldenDir, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(goldenPath, got, 0o644); err != nil {
				t.Fatal(err)
			}
			continue
		}
		want, err := os.ReadFile(goldenPath)
		if err != nil {
			t.Fatalf("read golden %s: %v", name, err)
		}
		if string(got) != string(want) {
			t.Errorf("%s differs from golden (run with -update to accept)", name)
		}
	}
}

// TestBehaviorOperationsAPICompiles generates fixture-workflow-db's Go
// types and ORM and fixture-workflow-api's Go types and API module into a
// temporary tree shaped as the dist, wired to the checkout's runtime
// modules, the rules module among them, and builds and vets the API
// module: its handlers call the ORM's operations with its types, which
// the generated code converts. Linking it needs the behaviors' core's
// archive, which a build does not; go vet type-checks the cgo package.
//
// An API whose every operation is a behavior's has no implementation
// interface at all, and compiles too.
func TestBehaviorOperationsAPICompiles(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}
	api, db := loadBehaviorFixtures(t)
	apiDir := writeBehaviorModules(t, api, db)
	buildModule := func(t *testing.T, dir string) {
		t.Helper()
		for _, args := range [][]string{{"mod", "tidy"}, {"build", "./..."}, {"vet", "./..."}} {
			cmd := exec.Command("go", args...)
			cmd.Dir = dir
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("go %s in the generated API module: %v\n%s", strings.Join(args, " "), err, out)
			}
		}
	}
	buildModule(t, apiDir)

	behaviorsOnly, db := loadBehaviorFixtures(t)
	behaviorsOnly.OperationSets = slices.DeleteFunc(behaviorsOnly.OperationSets, func(set *ir.OperationSet) bool { return !set.IsBehaviorOperations() })
	buildModule(t, writeBehaviorModules(t, behaviorsOnly, db))

	routes, err := os.ReadFile(filepath.Join(apiDir, "routes.go"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"func createOrderStatusTransitionHandler(db orm.DatabaseInterface) gohttp.HandlerFunc {",
		"runBehaviorOperation(r.Context(), db.GetOrderRepository().Status().Transition, Id, input, &result)",
		"Handler: createShipmentPaymentStatusTransitionHandler(cfg.DB),",
	} {
		if !strings.Contains(string(routes), want) {
			t.Errorf("routes.go holds no %q", want)
		}
	}
}

// writeBehaviorModules writes the modules TestBehaviorOperationsAPICompiles
// builds and returns the API module's directory.
func writeBehaviorModules(t *testing.T, api, db *ir.Schema) string {
	t.Helper()
	return writeFixtureModules(t, workflowFixtures, api, db)
}

// writeFixtureModules writes f's database's Go types and ORM and its API's
// Go types and API module into a temporary tree shaped as the dist, wired
// to the checkout's runtime modules, and returns the API module's
// directory.
func writeFixtureModules(t *testing.T, f behaviorFixtures, api, db *ir.Schema) string {
	t.Helper()
	dir, _ := writeFixtureModulesWith(t, f, api, db, nil)
	return dir
}

// writeFixtureModulesWith is writeFixtureModules with deps, when given,
// setting what the dispatch layer adds to the API's Deps, and returns the
// API's output beside its module's directory.
func writeFixtureModulesWith(t *testing.T, f behaviorFixtures, api, db *ir.Schema, deps func(*apigen.APIOutput)) (string, *apigen.APIOutput) {
	t.Helper()
	behaviorDB, behaviorAPI := f.db, f.api
	paths := testpaths.Local(t)
	root := t.TempDir()
	dbTypesModule := "example.com/schemas/types/go/" + behaviorDB
	apiTypesModule := "example.com/schemas/types/go/" + behaviorAPI
	dbTypesDir := filepath.Join(root, "types", "go", behaviorDB)
	apiTypesDir := filepath.Join(root, "types", "go", behaviorAPI)
	ormDir := filepath.Join(root, "orm", behaviorDB)
	apiDir := filepath.Join(root, "api", behaviorAPI)
	// The core's registry declares Workflow, which the database's types
	// and ORM render.
	reg := registry.New(naming.Default())

	dbTypes, err := typegen.Generate(db, typegen.Options{SchemaName: behaviorDB, ModulePath: dbTypesModule, Registry: reg, Clock: goModuleClock})
	if err != nil {
		t.Fatalf("generate %s types: %v", behaviorDB, err)
	}
	if err := typegen.SetReplacePaths(dbTypes, paths, dbTypesDir); err != nil {
		t.Fatal(err)
	}
	if err := typegen.WriteTypes(dbTypes, dbTypesDir); err != nil {
		t.Fatalf("write %s types: %v", behaviorDB, err)
	}
	apiTypes, err := typegen.Generate(api, typegen.Options{
		SchemaName:        behaviorAPI,
		ModulePath:        apiTypesModule,
		Dependencies:      map[string]*ir.Schema{behaviorDB: db},
		DependencyModules: map[string]string{behaviorDB: dbTypesModule},
		Registry:          reg,
		Clock:             goModuleClock,
	})
	if err != nil {
		t.Fatalf("generate %s types: %v", behaviorAPI, err)
	}
	if err := typegen.SetReplacePaths(apiTypes, paths, apiTypesDir); err != nil {
		t.Fatal(err)
	}
	if err := typegen.WriteTypes(apiTypes, apiTypesDir); err != nil {
		t.Fatalf("write %s types: %v", behaviorAPI, err)
	}
	orm, err := ormgen.Generate(db, ormgen.Options{
		SchemaName:  behaviorDB,
		ModulePath:  "example.com/schemas/orm/" + behaviorDB,
		TypesModule: dbTypesModule,
		Registry:    reg,
		Clock:       goModuleClock,
	})
	if err != nil {
		t.Fatalf("generate %s orm: %v", behaviorDB, err)
	}
	if err := ormgen.SetReplacePaths(orm, paths, ormDir); err != nil {
		t.Fatal(err)
	}
	if err := ormgen.WriteORM(orm, ormDir); err != nil {
		t.Fatalf("write %s orm: %v", behaviorDB, err)
	}

	output := generatePairAPI(t, f, api, db)
	if deps != nil {
		deps(output)
	}
	output.AddIndirectModules([]string{dbTypesModule})
	if err := apigen.SetReplacePaths(output, paths, apiDir); err != nil {
		t.Fatal(err)
	}
	if output.Deps.Rules && output.RulesReplacePath == "" {
		t.Fatal("SetReplacePaths gave the rules module no replace path")
	}
	if err := apigen.WriteAPI(output, apiDir); err != nil {
		t.Fatalf("write api: %v", err)
	}
	return apiDir, output
}
