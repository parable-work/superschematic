package apigen_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/parable-work/superschematic/internal/generator/apigen"
)

// The description of an API carries each @check of a type: what an input
// asks of its own and what it takes over from its table, by the names of
// its properties. An operation knows the sentences of its input, which its
// tool tells a model.
func TestOpenAPIDescribesChecks(t *testing.T) {
	fixtures := behaviorFixtures{"fixture-checks-api", "fixture-checks-db"}
	api, db := loadFixturePair(t, fixtures)
	output := generatePairAPI(t, fixtures, api, db)
	dir := t.TempDir()
	if err := apigen.WriteAPI(output, dir); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(dir, "openapi.json"))
	if err != nil {
		t.Fatal(err)
	}
	type check struct {
		Name    string `json:"name"`
		Message string `json:"message"`
		When    any    `json:"when"`
		Require any    `json:"require"`
	}
	var document struct {
		Components struct {
			Schemas map[string]struct {
				Description string  `json:"description"`
				Checks      []check `json:"x-superschematic-checks"`
			} `json:"schemas"`
		} `json:"components"`
	}
	if err := json.Unmarshal(raw, &document); err != nil {
		t.Fatal(err)
	}
	input := document.Components.Schemas["CreateGrantInput"]
	byName := map[string]check{}
	var sentences []string
	for _, of := range input.Checks {
		byName[of.Name] = of
		sentences = append(sentences, of.Message)
	}
	want := check{
		Name:    "reason_with_end",
		Message: "Say why it has no end.",
		When:    map[string]any{"endsAt": map[string]any{"isNull": true}},
		Require: map[string]any{"reason": map[string]any{"isNull": false}},
	}
	if got := byName["reason_with_end"]; !reflect.DeepEqual(got, want) {
		t.Errorf("reason_with_end = %+v, want %+v", got, want)
	}
	if _, taken := byName["window"]; !taken || len(input.Checks) < 3 {
		t.Errorf("CreateGrantInput describes %v, want the table's checks about its period and its person too", input.Checks)
	}
	lines := ""
	for i, sentence := range sentences {
		if i > 0 {
			lines += "\n"
		}
		lines += "- " + sentence
	}
	if got := input.Description; got[max(0, len(got)-len(lines)):] != lines {
		t.Errorf("the description ends in\n%s\nwant\n%s", got, lines)
	}
	for _, endpoint := range output.Endpoints {
		if endpoint.InputType == "CreateGrantInput" && !reflect.DeepEqual(endpoint.InputChecks, sentences) {
			t.Errorf("%s knows %q, want %q", endpoint.Name, endpoint.InputChecks, sentences)
		}
	}
}
