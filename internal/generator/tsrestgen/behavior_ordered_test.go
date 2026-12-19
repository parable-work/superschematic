package tsrestgen

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
	"github.com/parable-work/superschematic/internal/generator/apigen/sessionauth"
	"github.com/parable-work/superschematic/internal/generator/naming"
	ir "github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/loader"
	"github.com/parable-work/superschematic/registry"
)

// orderedAPI is the API that lists fixture-ordered-db's rows, tasks and
// views (#1316), whose tables compose Ordered, and serves their moves for
// any signed-in caller: each a route of the row under rank, and arrange on
// the table. The router serves its MCP tools.
const orderedAPI = "fixture-ordered-api"

// orderedDB is fixture-ordered-api's database, its one DB dependency.
const orderedDB = "fixture-ordered-db"

// orderedFixture is fixture-ordered-api with its database and apigen's
// endpoints for it, read with one registry, which declares the behaviors.
func orderedFixture(t *testing.T) apiFixture {
	t.Helper()
	reg := registry.New(naming.Default())
	db, err := loader.LoadService(filepath.Join(fixturesDir, orderedDB), loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load %s: %v", orderedDB, err)
	}
	schema, err := loader.LoadService(filepath.Join(fixturesDir, orderedAPI), loader.WithRegistry(reg))
	if err != nil {
		t.Fatalf("load %s: %v", orderedAPI, err)
	}
	deps := map[string]*ir.Schema{orderedDB: db}
	endpoints, err := apigen.Generate(schema, apigen.Options{
		Provider:       sessionauth.Provider{},
		SchemaName:     orderedAPI,
		Dependencies:   deps,
		Clock:          fixedClock,
		ToolInvocation: reg.ToolInvocationPolicy(),
	})
	if err != nil {
		t.Fatalf("apigen.Generate: %v", err)
	}
	return apiFixture{name: orderedAPI, schema: schema, deps: deps, endpoints: endpoints, registry: reg, mcp: true, depsInfo: orderedDeps}
}

// orderedDeps is fixture-ordered-api's Deps as the dispatch layer sets it:
// a pool of its database, which lists postgres first, and the repositories
// its TypeScript types export.
var orderedDeps = DepsInfo{
	Database:             orderedDB,
	Dialect:              "postgres",
	ORM:                  "FixtureOrderedDbOrm",
	DatabaseTypesPackage: "@schemas/fixture-ordered-db-types",
}

// TestOrderedAPIGolden pins the package for fixture-ordered-api: its
// router mounts each table's moves under rank and arrange on the table,
// and its lists, which the runtime's tableList serves, declare a sort only
// where the schema does, so a list with none hands the repository's
// findPage no sort and reads in the table's order (#1316). Regenerate with
// go test ./internal/generator/tsrestgen -run TestOrderedAPIGolden -update
func TestOrderedAPIGolden(t *testing.T) {
	fixture := orderedFixture(t)
	output := generateBehavior(t, fixture)
	if err := output.SetDeps(orderedDeps); err != nil {
		t.Fatalf("SetDeps: %v", err)
	}
	var paths, sorted []string
	for _, ep := range fixture.endpoints.Endpoints {
		if ep.BehaviorOperation() != nil {
			paths = append(paths, ep.Method+" "+ep.Path)
		}
		if ep.Page != nil && ep.Page.Sort != nil {
			sorted = append(sorted, ep.Method+" "+ep.Path)
		}
	}
	slices.Sort(paths)
	var want []string
	for _, table := range []string{"row", "task", "view"} {
		for _, route := range []string{"rank/arrange", "{id}/rank/move-after", "{id}/rank/move-before", "{id}/rank/move-to-end", "{id}/rank/move-to-start", "{id}/rank/place"} {
			want = append(want, "POST /api/"+table+"/"+route)
		}
	}
	slices.Sort(want)
	if !slices.Equal(paths, want) {
		t.Errorf("the behavior routes = %q, want %q", paths, want)
	}
	// One list declares a sort; the rest read in the table's order.
	if want := []string{"GET /api/tasks"}; !slices.Equal(sorted, want) {
		t.Errorf("the lists that declare a sort = %q, want %q", sorted, want)
	}
	for _, list := range []string{"listRows", "listAllRows", "listBoard", "listViews"} {
		found := false
		for _, ep := range fixture.endpoints.Endpoints {
			if strings.EqualFold(ep.Name, list) {
				found = ep.Page != nil && ep.Page.Sort == nil
			}
		}
		if !found {
			t.Errorf("%s is not a paged list with no sort", list)
		}
	}
	checkGolden(t, output, orderedAPI)
}
