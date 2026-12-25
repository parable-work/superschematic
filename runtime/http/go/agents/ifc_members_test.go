package agents

import (
	"context"
	"testing"

	"github.com/parable-work/superschematic/runtime/schema/go/share"
)

// TestResolveRowLabelReadsTheMembersAsEveryone: a row whose resolved
// audience holds the members' id is everyone's to a flow, as a public one
// is, and the id is never expanded as a team (#1360).
func TestResolveRowLabelReadsTheMembersAsEveryone(t *testing.T) {
	const someone = "00000000-0000-4000-8000-0000000000a1"
	a := &Agents{opts: Options{IFC: &IFCOptions{ExpandTeams: func(_ context.Context, ids []string) ([]string, error) {
		for _, id := range ids {
			if id == share.MembersPrincipal {
				t.Error("the members' id is expanded as a team")
			}
		}
		return ids, nil
	}}}}
	for _, c := range []struct {
		row      map[string]any
		everyone bool
	}{
		{map[string]any{"audience": "everyone", "effectiveAudience": []any{share.MembersPrincipal, someone}}, true},
		{map[string]any{"audience": "public", "effectiveAudience": nil}, true},
		{map[string]any{"audience": "public"}, true},
		{map[string]any{"audience": "named", "effectiveAudience": []any{someone}}, false},
	} {
		label, err := a.resolveRowLabel(context.Background(), "u", "Page", c.row, "", nil)
		if err != nil || label.Readers.IsEveryone() != c.everyone {
			t.Errorf("%v: %+v, %v", c.row, label.Readers, err)
		}
	}
}
