package behaviorlayout_test

import (
	"slices"
	"testing"
)

const (
	// pvCoreFixture is the DB service whose Memo composes Revisions with a
	// fold, a keep and a review, under an audience with levels (#1360).
	pvCoreFixture = "../../loader/tsreader/testdata/services/fixture-pv-core-db"
	// pvCorePlainFixture is one whose tables compose Revisions with neither.
	pvCorePlainFixture = "../../loader/tsreader/testdata/services/fixture-revisions-db"
)

// The layout document of a table whose history a person can use (#1360): the
// fields a restore leaves as they are, and those that take no null, are
// marked, and its keep arms the deadline queue. The key and the audit fields
// are none of the core's, so a restore writes none of them.
func TestPvCoreRevisionsLayout(t *testing.T) {
	memo := layoutOfFixture(t, pvCoreFixture, "fixture-pv-core-db").Types["Memo"]
	if memo == nil {
		t.Fatal("the layout has no Memo")
	}
	var unrestored, required []string
	for _, field := range memo.Spec.Fields {
		if field.Unrestored {
			unrestored = append(unrestored, field.Name)
		}
		if field.Required {
			required = append(required, field.Name)
		}
	}
	slices.Sort(unrestored)
	if want := []string{"agentAccess", "audience", "audienceComment", "audienceEdit", "audienceEveryone", "audienceNamed",
		"effectiveAgents", "effectiveAudience", "effectiveComment", "effectiveEdit"}; !slices.Equal(unrestored, want) {
		t.Errorf("a restore of a memo leaves %q as they are, want %q", unrestored, want)
	}
	if want := []string{"title"}; !slices.Equal(required, want) {
		t.Errorf("a restore of a memo clears none of %q, want %q", required, want)
	}
	if memo.Deadlines == nil {
		t.Error("a table with keep has no deadline queue")
	}
}

// A table whose Revisions keeps every revision arms no deadline, so it needs
// no queue and no worker (#1360).
func TestPvCoreRevisionsWithNoKeep(t *testing.T) {
	for name, table := range layoutOfFixture(t, pvCorePlainFixture, "fixture-revisions-db").Types {
		if table.Deadlines != nil {
			t.Errorf("%s has a deadline queue and keeps every revision", name)
		}
	}
}
