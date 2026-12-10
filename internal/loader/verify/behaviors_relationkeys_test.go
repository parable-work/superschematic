package verify_test

import (
	"bytes"
	"testing"
)

// TestARelationByItsNameIsItsKey (#1129): a config member that reads a
// value of a field takes a to-one relation by its name as well as by the
// field that holds its key, and both load to the same IR, which names the
// key: Seats' fromField, Constants' fields and oneWay, StateRules'
// required, frozen and by, and Approvals' resetOn. An own field, an
// audit field and a seat keep their names.
func TestARelationByItsNameIsItsKey(t *testing.T) {
	sponsor := func(name string) func(doc, task map[string]any) {
		return edits(func(doc, task map[string]any) {
			person(doc)
			addField(task, taskField("sponsor", "Person", map[string]any{"relation": map[string]any{"type": "Person"}}))
			constants := config(task, "Constants")
			constants["fields"] = []any{"owner", name}
			constants["oneWay"] = map[string]any{"urgent": "up", "attempts": "up"}
			states := config(task, "StateRules")["states"].(map[string]any)
			states["proving"] = map[string]any{"required": []any{"proof", name}}
			states["planned"] = map[string]any{"frozen": []any{"plan", name}, "by": []any{"createdBy", name, "seat:lead"}}
			gates := config(task, "Approvals")["gates"].(map[string]any)
			gates["done"].(map[string]any)["resetOn"] = []any{"proof", name}
		}, seats(map[string]any{"lead": map[string]any{"fromField": name, "take": "tasks.lead"}}))
	}
	byName, err := loadTasks(t, sponsor("sponsor"))
	if err != nil {
		t.Fatalf("a relation by its name: %v", err)
	}
	byKey, err := loadTasks(t, sponsor("sponsorId"))
	if err != nil {
		t.Fatalf("a relation by its key: %v", err)
	}
	named, keyed := byName.Types["Task"], byKey.Types["Task"]
	if len(named.Behaviors) != len(keyed.Behaviors) {
		t.Fatalf("Task has %d uses by name and %d by key", len(named.Behaviors), len(keyed.Behaviors))
	}
	for i := range named.Behaviors {
		if a, b := named.Behaviors[i], keyed.Behaviors[i]; a.Name != b.Name || !bytes.Equal(a.Config, b.Config) {
			t.Errorf("use %d: by name %s %s, by key %s %s", i, a.Name, a.Config, b.Name, b.Config)
		}
		if bytes.Contains(named.Behaviors[i].Config, []byte(`"sponsor"`)) {
			t.Errorf("%s's config names the relation: %s", named.Behaviors[i].Name, named.Behaviors[i].Config)
		}
	}
	for _, want := range []string{`"createdBy"`, `"seat:lead"`, `"owner"`} {
		found := false
		for _, use := range named.Behaviors {
			found = found || bytes.Contains(use.Config, []byte(want))
		}
		if !found {
			t.Errorf("no config keeps %s", want)
		}
	}

	// A oneWay member by the relation's name is its key too.
	oneWay := func(name string) func(doc, task map[string]any) {
		return func(doc, task map[string]any) {
			person(doc)
			addField(task, taskField("level", "Person", map[string]any{"relation": map[string]any{"type": "Person"}}))
			config(task, "Constants")["oneWay"] = map[string]any{"urgent": "up", name: "up"}
		}
	}
	_, nameErr := loadTasks(t, oneWay("level"))
	_, keyErr := loadTasks(t, oneWay("levelId"))
	if nameErr == nil || keyErr == nil || nameErr.Error() != keyErr.Error() {
		t.Errorf("oneWay by name answered %v, by key %v: want the same refusal of levelId, which is no boolean, number or date-time", nameErr, keyErr)
	}
}
