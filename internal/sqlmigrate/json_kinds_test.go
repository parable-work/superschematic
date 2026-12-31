package sqlmigrate

import (
	"strings"
	"testing"
)

// TestAJSONNullIsNamedWithItsRepair: the check of a kind of JSON over a column
// with rows says that the generated code wrote JSON's null, with the statement
// that repairs one, for a required column whose kind has an empty value that
// the check takes, and for no other. The convergence tests run the statement.
func TestAJSONNullIsNamedWithItsRepair(t *testing.T) {
	want := map[string]string{
		"json-list-gets-its-kind": "holds anything but a JSON list. The generated code of earlier versions wrote JSON's null for one without a value: run " + jsonNullRepairStatement + " first.",
		"json-map-gets-its-kind":  "holds anything but a JSON object.",
		"json-text-gets-its-kind": "holds anything but a JSON object. The generated code of earlier versions wrote JSON's null for one without a value: run UPDATE order_line SET extras = '{}' WHERE extras::text = 'null' first, with the members that its type requires in place of {}.",
		"json-list-gets-bounds":   "holds anything but a JSON list of 1 to 5 elements. The generated code of earlier versions wrote JSON's null for one without a value: give those rows a list first.",
	}
	seen := 0
	for _, pc := range planCases {
		if want[pc.name] == "" {
			continue
		}
		seen++
		var reasons []string
		for _, step := range pc.plan(t).Steps {
			for _, hazard := range step.Hazards {
				if hazard.Class == HazardDataDependent {
					reasons = append(reasons, hazard.Reason)
				}
			}
		}
		if len(reasons) != 1 || !strings.HasSuffix(reasons[0], want[pc.name]) {
			t.Errorf("%s warns %q, want one that ends with %q", pc.name, reasons, want[pc.name])
		}
	}
	if seen != len(want) {
		t.Errorf("%d of %d cases ran", seen, len(want))
	}
}
