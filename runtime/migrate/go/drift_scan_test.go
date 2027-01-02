package migrate

import (
	"slices"
	"strings"
	"testing"
)

func TestDriftTopLevelOperators(t *testing.T) {
	const expr = "a and func('it''s ) and (', b and c) and 'foo and bar'"
	if got := splitTopLevelOp(expr, " and "); !slices.Equal(got, []string{"a", "func('it''s ) and (', b and c)", "'foo and bar'"}) {
		t.Errorf("split = %q", got)
	}
	const casts = "a::text::int + (b::text) + 'it''s ::'"
	if got := lastTopLevelCast(casts); got != strings.Index(casts, "::int") {
		t.Errorf("last cast = %d", got)
	}
	for _, s := range []string{"('unfinished)", "(a) or (b)", "((a)", "(a))"} {
		if got := unwrapParens(s); got != s {
			t.Errorf("unwrapped %q to %q", s, got)
		}
	}
	if got := unwrapParens("(( 'it''s )' ))"); got != "'it''s )'" {
		t.Errorf("unwrapped quoted value to %q", got)
	}
}
