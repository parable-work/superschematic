package importplan

import (
	"flag"
	"os"
	"path/filepath"
	"testing"

	"github.com/parable-work/superschematic/loader"
)

var update = flag.Bool("update", false, "write the golden plan")

// TestPlanGolden pins the plan of the fixture's importers, whose document
// every runtime reads and whose statements the servers' tests run.
func TestPlanGolden(t *testing.T) {
	services := filepath.Join("..", "..", "loader", "tsreader", "testdata", "services")
	api, err := loader.LoadService(filepath.Join(services, "fixture-importer-api"))
	if err != nil {
		t.Fatal(err)
	}
	db, err := loader.LoadService(filepath.Join(services, "fixture-importer-db"))
	if err != nil {
		t.Fatal(err)
	}
	plan, err := Of(api, db, []string{"postgres", "sqlite"})
	if err != nil {
		t.Fatal(err)
	}
	got, err := plan.JSON()
	if err != nil {
		t.Fatal(err)
	}
	golden := filepath.Join("testdata", "plan.json")
	if *update {
		if err := os.WriteFile(golden, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Errorf("the plan changed; run with -update and review the diff:\n%s", got)
	}
}
