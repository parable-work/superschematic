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
	"github.com/parable-work/superschematic/internal/goldentest"
)

// orderedFixtures are the fixtures of Ordered (#1316): fixture-ordered-api
// lists fixture-ordered-db's rows, tasks and views, whose tables compose
// Ordered, serves their moves from a @behaviorOperations set each, and
// runs no worker.
var orderedFixtures = behaviorFixtures{"fixture-ordered-api", "fixture-ordered-db"}

// TestOrderedAPIGolden generates the Go API module of fixture-ordered-api
// and holds the files the tables' Ordered fields change to their golden
// copies: the routes, whose handlers of each move run it with
// runBehaviorOperation; the table operations, whose lists hand the
// repository's FindPage a sort only when the list declares one, so a list
// with none reads in the table's order; the behaviors' runner; the
// interfaces; and the OpenAPI document. Regenerate with:
// go test ./internal/generator/apigen -run TestOrderedAPIGolden -update
func TestOrderedAPIGolden(t *testing.T) {
	api, db := loadFixturePair(t, orderedFixtures)
	output := generatePairAPI(t, orderedFixtures, api, db)

	var calls []string
	for _, ep := range output.Endpoints {
		if bo := ep.BehaviorOperation(); bo == nil {
			continue
		}
		calls = append(calls, ep.Method+" "+ep.Path)
	}
	slices.Sort(calls)
	var want []string
	for _, table := range []string{"row", "task", "view"} {
		want = append(want,
			"POST /api/"+table+"/rank/arrange",
			"POST /api/"+table+"/{id}/rank/move-after",
			"POST /api/"+table+"/{id}/rank/move-before",
			"POST /api/"+table+"/{id}/rank/move-to-end",
			"POST /api/"+table+"/{id}/rank/move-to-start",
			"POST /api/"+table+"/{id}/rank/place",
		)
	}
	slices.Sort(want)
	if !slices.Equal(calls, want) {
		t.Fatalf("Ordered's endpoints = %q, want %q", calls, want)
	}
	if len(output.Workers) != 0 {
		t.Fatalf("workers = %+v, want none: Ordered keeps nothing for one to run", output.Workers)
	}

	paths := naming.LocalPaths{
		ScalarGo:        "/repo/third_party/superscalar/go",
		SchemaIR:        "/repo/ir",
		SchemaRuntimeGo: "/repo/runtime/schema/go",
		HTTPRuntimeGo:   "/repo/runtime/http/go",
		RulesGo:         "/repo/runtime/rules/go",
	}
	if err := apigen.SetReplacePaths(output, paths, "/repo/schemas/dist/api/"+orderedFixtures.api); err != nil {
		t.Fatalf("set replace paths: %v", err)
	}
	outDir := t.TempDir()
	if err := apigen.WriteAPI(output, outDir); err != nil {
		t.Fatalf("write api: %v", err)
	}
	goldenDir := filepath.Join("testdata", "golden", orderedFixtures.api)
	for _, name := range []string{"go.mod", "routes.go", "tables.go", "interfaces.go", "behaviors.go", "openapi.json"} {
		got, err := os.ReadFile(filepath.Join(outDir, name))
		if err != nil {
			t.Fatalf("read generated %s: %v", name, err)
		}
		if name == "tables.go" {
			orderedLists(t, string(got))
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

// orderedLists holds tables.go to what makes a list read in the table's
// order (#1316): a list that declares no sort hands FindPage none, where
// one that declares a SortBy hands it the caller's or the list's default.
func orderedLists(t *testing.T, tables string) {
	t.Helper()
	for _, want := range []string{
		"options := &orm.RowPageOptions{Fields: orm.RowFields{}.All(), Limit: page.Limit}",
		"options := &orm.TaskPageOptions{Fields: orm.TaskFields{}.All(), Limit: page.Limit}",
		"options := &orm.TaskPageOptions{Fields: orm.TaskFields{}.All(), Limit: page.Limit, Sorts: sorts}",
		"options := &orm.ViewPageOptions{Fields: orm.ViewFields{}.All(), Limit: page.Limit}",
	} {
		if !strings.Contains(tables, want) {
			t.Errorf("tables.go holds no %q", want)
		}
	}
}

// TestOrderedAPICompiles generates fixture-ordered-db's Go types and ORM
// and fixture-ordered-api's Go types and API module into a temporary tree
// shaped as the dist, and builds and vets the API module: its lists call
// the ORM's FindPage, and its handlers of each move the ORM's operation
// under rank, through runBehaviorOperation. Linking needs the core's
// archive, which a build does not; go vet type-checks the cgo package.
func TestOrderedAPICompiles(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}
	api, db := loadFixturePair(t, orderedFixtures)
	apiDir, _ := writeFixtureModulesWith(t, orderedFixtures, api, db, nil)
	for _, args := range [][]string{{"mod", "tidy"}, {"build", "./..."}, {"vet", "./..."}} {
		cmd := exec.Command("go", args...)
		cmd.Dir = apiDir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("go %s in the generated API module: %v\n%s", strings.Join(args, " "), err, out)
		}
	}
	routes, err := os.ReadFile(filepath.Join(apiDir, "routes.go"))
	if err != nil {
		t.Fatal(err)
	}
	tables, err := os.ReadFile(filepath.Join(apiDir, "tables.go"))
	if err != nil {
		t.Fatal(err)
	}
	orderedLists(t, string(tables))
	if want := "db.GetRowRepository().Rank().MoveBefore"; !strings.Contains(string(routes), want) {
		t.Errorf("routes.go holds no %q", want)
	}
}
