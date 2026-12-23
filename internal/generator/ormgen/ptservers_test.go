package ormgen

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const ptServersFixture = "fixture-pt-servers-db"

// TestPtServersRequiredNullableParams: a required parameter that takes null
// tells one left out from null, so the core refuses a move that names no
// parent and does not take it for one to the top; a result's member stays a
// pointer (#1360).
func TestPtServersRequiredNullableParams(t *testing.T) {
	dir := t.TempDir()
	if err := WriteORM(generateFixture(t, ptServersFixture), dir); err != nil {
		t.Fatal(err)
	}
	repository, err := os.ReadFile(filepath.Join(dir, "repository_section.go"))
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{
		"SectionTreeMoveToParams": "rules.Optional[string] `json:\"parent,omitzero\"`",
		"SectionTreeMoveToResult": "*string `json:\"parent\"`",
	} {
		_, body, found := strings.Cut(string(repository), "type "+name+" struct {")
		body, _, _ = strings.Cut(body, "\n}")
		if !found || !strings.Contains(strings.Join(strings.Fields(body), " "), "Parent "+want) {
			t.Errorf("%s lacks Parent %s:\n%s", name, want, body)
		}
	}
}
