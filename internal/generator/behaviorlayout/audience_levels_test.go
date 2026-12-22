package behaviorlayout_test

import (
	"testing"

	"github.com/parable-work/superschematic/internal/generator/behaviorlayout"
)

// TestLayoutGivesEachOperationItsLevel: on a table whose @audience lists
// levels, each operation of a row carries the level its caller needs: the
// declaration's, the table's operationLevels over it, and the next one the
// table lists for one it does not (#1324). A table with no levels gives
// none.
func TestLayoutGivesEachOperationItsLevel(t *testing.T) {
	layout := layoutOfFixture(t, "../../loader/tsreader/testdata/services/fixture-audience-levels-db", "fixture-audience-levels-db")
	for _, tc := range []struct{ table, behavior, operation, want string }{
		{"Document", "Comments", "post", "comment"},
		{"Document", "Comments", "pin", "edit"},
		{"Document", "Comments", "listMessages", "read"},
		{"Document", "Revisions", "propose", "comment"},
		{"Document", "Revisions", "approve", "edit"},
		// A sheet lists read and edit, so a comment needs edit.
		{"Sheet", "Comments", "post", "edit"},
		{"Sheet", "Comments", "listMessages", "read"},
	} {
		if got := levelIn(t, layout, tc.table, tc.behavior, tc.operation); got != tc.want {
			t.Errorf("%s's %s.%s needs %q, want %q", tc.table, tc.behavior, tc.operation, got, tc.want)
		}
	}
	comments := layoutOfFixture(t, commentsFixture, "fixture-comments-db")
	if got := levelIn(t, comments, "Ticket", "Comments", "post"); got != "" {
		t.Errorf("a table with no levels gives post the level %q", got)
	}
}

// levelIn is the level the layout gives one operation of a table's use.
func levelIn(t *testing.T, layout *behaviorlayout.Layout, table, behavior, operation string) string {
	t.Helper()
	td := layout.Types[table]
	if td == nil {
		t.Fatalf("the layout has no %s", table)
	}
	for _, use := range td.Uses {
		if use.Behavior != behavior {
			continue
		}
		for _, op := range use.Operations {
			if op.Name == operation {
				return op.Level
			}
		}
	}
	t.Fatalf("%s has no %s.%s", table, behavior, operation)
	return ""
}
