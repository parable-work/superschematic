package main

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/parable-work/superschematic/internal/testpaths"
	"github.com/parable-work/superschematic/registry"
)

// TestCommittedFileIsCurrent holds the committed file to what the command
// writes, as -check does in CI.
func TestCommittedFileIsCurrent(t *testing.T) {
	want, err := render()
	if err != nil {
		t.Fatal(err)
	}
	have, err := os.ReadFile(filepath.Join(testpaths.RepoRoot(t), outputPath))
	if err != nil {
		t.Fatal(err)
	}
	if string(have) != string(want) {
		t.Errorf("%s is out of date; run: go run ./internal/tools/behaviorconfigtypes", outputPath)
	}
}

// TestConfigBehaviors includes both authoring surfaces and excludes
// behaviors folded into schema features by D103.
func TestConfigBehaviors(t *testing.T) {
	general, tableOnly := map[string]bool{}, map[string]bool{}
	for _, b := range configBehaviors() {
		if registry.GeneralSchemaComposes(b) {
			general[b.Name] = true
		} else {
			tableOnly[b.Name] = true
		}
	}
	for _, name := range []string{"Workflow", "Comments", "Lease", "Payments"} {
		if !general[name] {
			t.Errorf("%s is missing from General schemas", name)
		}
	}
	for _, name := range []string{"Seats", "Schedules", "Recurrence", "Tree"} {
		if !tableOnly[name] {
			t.Errorf("%s is missing from table-only behaviors", name)
		}
	}
	for name := range registry.FoldedBehaviors {
		if general[name] || tableOnly[name] {
			t.Errorf("folded behavior %s is listed", name)
		}
	}
	if len(general) != 25 || len(tableOnly) != 15 {
		t.Errorf("got %d General and %d table-only behaviors, want 25 and 15", len(general), len(tableOnly))
	}
}
