package apigen_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	ir "github.com/parable-work/superschematic/ir"
)

// TestTableOperationsOverInputBodiesCompile builds fixture-tracker-api with
// every body of its table operations an APIInput, as a JSON-declared schema
// may declare one, not a view. typegen declares each optional member of an
// input InputField[T], so tables.go reads the member's Value, with no
// pointer for text, a number or a scalar and a pointer for an enum, and
// whether it is present or null from the body's own JSON, as it does from
// a view. The generator package's TestTableOperationsGoServerServesInputBodies
// runs the module against Postgres.
func TestTableOperationsOverInputBodiesCompile(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping compile check in -short mode")
	}
	api, db := loadFixturePair(t, trackerFixtures)
	for name, def := range api.Types {
		if def.Source != nil && strings.HasSuffix(name, "Input") {
			def.Role = ir.RoleAPIInput
		}
	}
	apiDir, _ := writeFixtureModulesWith(t, trackerFixtures, api, db, nil)
	buildGoModule(t, apiDir)
	data, err := os.ReadFile(filepath.Join(apiDir, "tables.go"))
	if err != nil {
		t.Fatal(err)
	}
	tables := string(data)
	for _, want := range []string{
		// An update: text, a scalar and an enum, each read from its Value,
		// and a null clearing a column that may be null.
		`if members.set("title") && input.Title.Value == "" {`,
		"value := input.Title.Value",
		"value := input.Priority.Value",
		"if input.Status.Value != nil {",
		"value := fixturetrackerdb.IssueStatus(*input.Status.Value)",
		`case members.null("dueOn"):`,
		"update.DueOnSetNull = true",
		"value := input.DueOn.Value",
		// A create sets an optional member the body holds.
		`if members.set("body") {`,
		"row.Body = input.Body.Value",
	} {
		if !strings.Contains(tables, want) {
			t.Errorf("tables.go holds no %q", want)
		}
	}
}
