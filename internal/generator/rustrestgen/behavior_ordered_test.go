package rustrestgen

import (
	"slices"
	"strings"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/naming"
)

// The ordered fixture (#1316): fixture-ordered-api lists
// fixture-ordered-db's rows, tasks and views, whose tables compose Ordered,
// and serves RowActions, TaskActions and ViewActions, @behaviorOperations
// of each for any signed-in caller. A list that declares no sort hands the
// repositories' find_page none, and so reads in the table's order; each
// move is a route of the row under rank, run through the behaviors' core
// with run_operation, and arrange one of the table. The API runs no worker.
var orderedFixture = behaviorFixture{api: "fixture-ordered-api", db: "fixture-ordered-db"}

// TestOrderedRustAPIGolden pins the crate of fixture-ordered-api: the
// router mounts each table's moves under rank, each run through the
// behaviors' core, and its lists, of which the tasks' alone declares a
// sort. Regenerate with:
// go test ./internal/generator/rustrestgen -run TestOrderedRustAPIGolden -update
func TestOrderedRustAPIGolden(t *testing.T) {
	_, db, reg := orderedFixture.load(t)
	output := orderedFixture.generate(t, db)
	deps := behaviorDeps(behaviorLayout(t, db, reg))
	deps.Database = orderedFixture.db
	deps.DatabaseTypesCrate = naming.Default().RustTypesCrate(orderedFixture.db)
	deps.DatabaseTypesPath = "../../types/rust/" + orderedFixture.db
	if err := output.SetDeps(deps); err != nil {
		t.Fatalf("set deps: %v", err)
	}
	var behaviors []string
	for _, endpoint := range output.Endpoints {
		if b := endpoint.Behavior; b != nil {
			behaviors = append(behaviors, strings.ToUpper(endpoint.Method)+" "+endpoint.Path+" "+b.Type+"."+b.Use+"."+b.Operation)
		}
	}
	slices.Sort(behaviors)
	var want []string
	for _, table := range []string{"Row", "Task", "View"} {
		path := "/api/" + strings.ToLower(table)
		want = append(want,
			"POST "+path+"/rank/arrange "+table+".rank.arrange",
			"POST "+path+"/{id}/rank/move-after "+table+".rank.moveAfter",
			"POST "+path+"/{id}/rank/move-before "+table+".rank.moveBefore",
			"POST "+path+"/{id}/rank/move-to-end "+table+".rank.moveToEnd",
			"POST "+path+"/{id}/rank/move-to-start "+table+".rank.moveToStart",
			"POST "+path+"/{id}/rank/place "+table+".rank.place",
		)
	}
	slices.Sort(want)
	if !slices.Equal(behaviors, want) {
		t.Errorf("behavior operations\n%q, want\n%q", behaviors, want)
	}
	if len(output.Workers) != 0 || len(output.BehaviorWorkers) != 0 {
		t.Errorf("workers %+v and behavior workers %+v, want none", output.Workers, output.BehaviorWorkers)
	}
	generated := writeGoldenAPI(t, orderedFixture.api, output)
	for file, want := range map[string][]string{
		"src/router.rs": {
			"behaviors::run_operation(\n        &state.implementations.behaviors,\n        &ctx,\n        \"Row\",\n        &args.id,\n        \"rank\",\n        \"moveBefore\",",
		},
		"src/behaviors.rs": {
			`pub const RULES_LAYOUT: &str = r#"{`,
		},
	} {
		for _, text := range want {
			if !strings.Contains(generated[file], text) {
				t.Errorf("%s does not contain %q", file, text)
			}
		}
	}
}
