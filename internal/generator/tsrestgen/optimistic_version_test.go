package tsrestgen

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/generator/naming"
	"github.com/parable-work/superschematic/internal/generator/sdkgen"
	"github.com/parable-work/superschematic/internal/generator/sqlgen"
	"github.com/parable-work/superschematic/internal/generator/tsgen"
	"github.com/parable-work/superschematic/internal/pgtest"
	"github.com/parable-work/superschematic/internal/sqlmigrate"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
)

const (
	// optimisticAPI is the API whose views of Shelf list _version, the
	// row's version (#1054).
	optimisticAPI = "fixture-optimistic-api"
	// optimisticDB is its database, whose Shelf is @optimistic.
	optimisticDB = "fixture-optimistic-db"
)

// optimisticFixture is fixture-optimistic-api over fixture-optimistic-db,
// with apigen's endpoints for it, on dialect.
func optimisticFixture(t *testing.T, dialect string) apiFixture {
	t.Helper()
	reg := registry.New(naming.Default())
	db, err := loader.LoadService(filepath.Join(fixturesDir, optimisticDB), loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load %s: %v", optimisticDB, err)
	}
	schema, err := loader.LoadService(filepath.Join(fixturesDir, optimisticAPI), loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load %s: %v", optimisticAPI, err)
	}
	deps := map[string]*ir.Schema{optimisticDB: db}
	endpoints, err := apigen.Generate(schema, apigen.Options{
		Provider:       sessionauth.Provider{},
		SchemaName:     optimisticAPI,
		Dependencies:   deps,
		Clock:          fixedClock,
		ToolInvocation: reg.ToolInvocationPolicy(),
	})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}
	return apiFixture{
		name: optimisticAPI, schema: schema, deps: deps, endpoints: endpoints, registry: reg, sqlite: dialect == "sqlite",
		depsInfo: DepsInfo{
			Database:             optimisticDB,
			Dialect:              dialect,
			ORM:                  "FixtureOptimisticDbOrm",
			DatabaseTypesPackage: "@schemas/fixture-optimistic-db-types",
		},
	}
}

// TestTableOperationsViewListsTheRowsVersion (#1054): the router's table
// of a table operation whose view lists _version names the member among
// the view's, so the runtime's handler copies it from the row as any
// other, and the body of a write names none.
func TestTableOperationsViewListsTheRowsVersion(t *testing.T) {
	output := generateTracker(t, optimisticFixture(t, "postgres"))
	views := map[string][]string{}
	for _, ep := range output.Endpoints {
		if ep.Table == nil {
			continue
		}
		views[ep.Name] = ep.Table.View
		if slices.Contains(ep.Table.Body, "_version") {
			t.Errorf("%s's body sets _version: %v", ep.Name, ep.Table.Body)
		}
	}
	want := []string{"id", "label", "_version"}
	for _, name := range []string{"listShelves", "getShelf", "createShelf", "updateShelf", "deleteShelf"} {
		if !slices.Equal(views[name], want) {
			t.Errorf("%s's view = %v, want %v", name, views[name], want)
		}
	}
	if _, table := views["shelfLabel"]; table {
		t.Error("shelfLabel, written by hand, is a table operation")
	}
}

// TestGeneratedOptimisticVersionEndToEnd (#1054) serves
// fixture-optimistic-api's generated router under bun over
// fixture-optimistic-db's generated repositories, on SQLite always and on
// Postgres when SUPERSCHEMATIC_RULES_TEST_DATABASE_URL names one, and
// drives it through the generated TypeScript SDK
// (testdata/optimistic_version_runtime.test.ts): a client reads a shelf,
// whose view carries the row's version, and sends that version with its
// write as RequestOptions.ifMatch. A write that sends the current version
// succeeds and answers the next, and one that sends a stale version is a
// 409 that changes nothing. It skips in -short mode, and without bun
// unless SUPERSCHEMATIC_REQUIRE_TS_CHECKS says the gate must run.
func TestGeneratedOptimisticVersionEndToEnd(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping the generated TypeScript server's row version in -short mode")
	}
	for _, dialect := range []string{"sqlite", "postgres"} {
		t.Run(dialect, func(t *testing.T) {
			dsn := os.Getenv("SUPERSCHEMATIC_RULES_TEST_DATABASE_URL")
			if dialect == "postgres" && dsn == "" {
				t.Skip("set SUPERSCHEMATIC_RULES_TEST_DATABASE_URL to run the generated TypeScript server's row version against Postgres")
			}
			fixture := optimisticFixture(t, dialect)
			tree := materializeAPI(t, fixture)
			tree.typeCheck(t)

			tsOutput, err := tsgen.Generate(fixture.schema, tsgen.Options{
				SchemaName:         optimisticAPI,
				Dependencies:       fixture.deps,
				DependencyPackages: map[string]string{optimisticDB: naming.Default().NpmTypesPackage(optimisticDB)},
				Registry:           fixture.registry,
				Clock:              fixedClock,
			})
			if err != nil {
				t.Fatalf("tsgen.Generate: %v", err)
			}
			sdkOutput, err := sdkgen.Generate(fixture.endpoints, tsgen.ParseableTypeNames(tsOutput), fixedClock)
			if err != nil {
				t.Fatalf("sdkgen.Generate: %v", err)
			}
			sdkDir := filepath.Join(tree.root, "sdk", "typescript", optimisticAPI)
			if err := sdkgen.WriteSDKWithTools(sdkOutput, fixture.endpoints, sdkDir, fixedClock); err != nil {
				t.Fatalf("write the SDK: %v", err)
			}
			typesPackage := naming.Default().NpmTypesPackage(optimisticAPI)
			link(t, tree.typesDirs[typesPackage], filepath.Join(sdkDir, "node_modules", filepath.FromSlash(typesPackage)))

			db := fixture.deps[optimisticDB]
			ddlDir := filepath.Join(tree.root, "sql", optimisticDB)
			var createSQL string
			if dialect == "sqlite" {
				model, err := sqlmigrate.BuildModel(db, sqlgen.Options{SchemaName: optimisticDB}, sqlmigrate.SQLite)
				if err != nil {
					t.Fatalf("sqlmigrate.BuildModel: %v", err)
				}
				script, err := sqlmigrate.CreateSQL(model)
				if err != nil {
					t.Fatalf("sqlmigrate.CreateSQL: %v", err)
				}
				createSQL = filepath.Join(ddlDir, "sqlite", "create.sql")
				if err := os.MkdirAll(filepath.Dir(createSQL), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(createSQL, []byte(script), 0o644); err != nil {
					t.Fatal(err)
				}
			} else {
				ddl, err := sqlgen.Generate(db, sqlgen.Options{SchemaName: optimisticDB})
				if err != nil {
					t.Fatalf("sqlgen.Generate: %v", err)
				}
				if err := sqlgen.WriteDDL(ddl, ddlDir); err != nil {
					t.Fatalf("sqlgen.WriteDDL: %v", err)
				}
				createSQL = filepath.Join(ddlDir, "test-create.sql")
				pgtest.WriteCreateSQL(t, filepath.Join(ddlDir, "create.sql"), createSQL)
			}

			testFile := tree.stage(t, "optimistic_version_runtime.test.ts")
			run := exec.Command(tree.bun, "test", testFile, "--timeout=120000")
			run.Dir = tree.apiDir
			run.Env = append(os.Environ(), "API_DIR="+tree.apiDir, "SDK_DIR="+sdkDir, "CREATE_SQL="+createSQL, "DIALECT="+dialect, "SUPERSCHEMATIC_RULES_TEST_DATABASE_URL="+dsn)
			out, err := run.CombinedOutput()
			if err != nil {
				t.Fatalf("optimistic_version_runtime.test.ts (%s) failed: %v\n%s", dialect, err, out)
			}
			if !strings.Contains(string(out), " 0 fail") {
				t.Fatalf("unexpected bun test summary (%s):\n%s", dialect, out)
			}
			if testing.Verbose() {
				t.Logf("optimistic_version_runtime.test.ts (%s):\n%s", dialect, out)
			}
		})
	}
}
