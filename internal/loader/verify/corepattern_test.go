package verify

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"testing"

	scalars "github.com/parable-work/superscalar/go"
)

// The cases the core's matcher is held to (#1168): this copy of its subset
// takes the patterns the core runs and refuses the others.
func TestCorePatternRunsTheCoresSubset(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "runtime", "engine", "rust", "rules-behaviors", "tests", "patterns.json"))
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Cases []struct {
			Pattern string `json:"pattern"`
			Runs    bool   `json:"runs"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(raw, &file); err != nil {
		t.Fatal(err)
	}
	if len(file.Cases) == 0 {
		t.Fatal("patterns.json has no cases")
	}
	for _, c := range file.Cases {
		if got := corePatternRuns(c.Pattern); got != c.Runs {
			t.Errorf("corePatternRuns(%q) = %t, want %t", c.Pattern, got, c.Runs)
		}
	}
}

// Every built-in scalar's pattern reaches a Collaborative field's schema, so
// the core runs each one, and check refuses none.
func TestCorePatternRunsEveryBuiltinScalarsPattern(t *testing.T) {
	names := make([]string, 0, len(scalars.ScalarMetadataByCanonical))
	for name := range scalars.ScalarMetadataByCanonical {
		names = append(names, name)
	}
	sort.Strings(names)
	patterns := 0
	for _, name := range names {
		pattern := scalars.ScalarMetadataByCanonical[name].Pattern
		if pattern == "" {
			continue
		}
		patterns++
		if !corePatternRuns(pattern) {
			t.Errorf("%s: the core does not run %q", name, pattern)
		}
	}
	if patterns < 30 {
		t.Errorf("%d built-in patterns, want at least 30", patterns)
	}
}
