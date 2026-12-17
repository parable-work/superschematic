package goutil

import (
	"go/token"
	"slices"
	"testing"
)

func TestPatternVarFollowsThePattern(t *testing.T) {
	patterns := []string{"", "@", "^[a-z]+$", "^[a-z]+$ ", "\"\\\n"}
	seen := map[string]string{}
	for _, pattern := range patterns {
		name := PatternVar(pattern)
		if !token.IsIdentifier(name) || token.IsExported(name) {
			t.Errorf("PatternVar(%q) = %s, want an unexported identifier", pattern, name)
		}
		if other, taken := seen[name]; taken {
			t.Errorf("PatternVar gives %q and %q the name %s", other, pattern, name)
		}
		seen[name] = pattern
		if again := PatternVar(pattern); again != name {
			t.Errorf("PatternVar(%q) = %s, then %s", pattern, name, again)
		}
	}
}

func TestDistinctPatterns(t *testing.T) {
	patterns := []string{"b", "", "a", "b"}
	if got := DistinctPatterns(patterns); !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("DistinctPatterns = %q", got)
	}
	if !slices.Equal(patterns, []string{"b", "", "a", "b"}) {
		t.Errorf("DistinctPatterns changed its argument to %q", patterns)
	}
}
