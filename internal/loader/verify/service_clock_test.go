package verify_test

import (
	"encoding/json"
	"maps"
	"strings"
	"testing"
)

func serviceClock(overrides map[string]any) func(doc, task map[string]any) {
	return func(_, task map[string]any) {
		config := map[string]any{
			"active":          []string{"planned", "working", "proving"},
			"stopped":         []string{"done", "cancelled"},
			"targetMs":        7200000,
			"calendarVersion": "v1",
			"timeZone":        "America/New_York",
			"hours":           map[string]any{"mon": [][]string{{"09:00", "17:00"}}},
		}
		maps.Copy(config, overrides)
		task["behaviors"] = []any{
			use(task, "Workflow"),
			map[string]any{"name": "ServiceClock", "implements": true, "config": config},
		}
	}
}

func TestServiceClockCalendarAndPhases(t *testing.T) {
	const prefix = "type Task: behavior ServiceClock config: "
	withHours := func(ranges ...[]string) func(doc, task map[string]any) {
		return serviceClock(map[string]any{"hours": map[string]any{"wed": ranges}})
	}
	addReview := func(_, task map[string]any) { review(task) }
	holdRefusals(t, "ServiceClock", []refusalCase{
		{"overlap between phases", serviceClock(map[string]any{"paused": []string{"proving"}}),
			prefix + `state "proving" belongs to more than one clock phase`},
		{"state omitted", serviceClock(map[string]any{"stopped": []string{"done"}}),
			prefix + `state "cancelled" must be active, paused or stopped`},
		{"unknown state", serviceClock(map[string]any{"paused": []string{"waiting"}}),
			`"waiting" is not a state of the type's Workflow`},
		{"ambiguous Workflow", edits(serviceClock(nil), addReview),
			"the type has several (status, review)"},
		{"warning at target", serviceClock(map[string]any{"warningMs": json.Number("7.2e6")}),
			prefix + "warningMs must be less than targetMs"},
		{"unknown zone", serviceClock(map[string]any{"timeZone": "Mars/Olympus"}),
			prefix + `timeZone "Mars/Olympus" is not a bundled IANA time zone`},
		{"local zone", serviceClock(map[string]any{"timeZone": "Local"}),
			prefix + `timeZone "Local" is not a bundled IANA time zone`},
		{"closed week", serviceClock(map[string]any{"hours": map[string]any{"mon": []any{}}}),
			prefix + "hours must include at least one staffed interval"},
		{"overnight interval", withHours([]string{"22:00", "07:00"}),
			prefix + "hours/wed/0: must close after it opens"},
		{"zero duration", withHours([]string{"10:00", "10:00"}),
			prefix + "hours/wed/0: must close after it opens"},
		{"overlap out of order", withHours([]string{"12:00", "14:00"}, []string{"09:00", "13:00"}),
			prefix + "hours/wed/0: overlaps the range 09:00-13:00 of the same day"},
		{"invalid leap day", serviceClock(map[string]any{"holidays": []string{"2025-02-29"}}),
			prefix + `invalid holiday "2025-02-29"`},
	})
	holdAccepted(t, map[string]func(doc, task map[string]any){
		"touching intervals out of order": withHours([]string{"12:00", "24:00"}, []string{"00:00", "12:00"}),
		"all phases and a holiday": serviceClock(map[string]any{
			"active": []string{"planned", "working"}, "paused": []string{"proving"},
			"warningMs": 1, "timeZone": "UTC", "holidays": []string{"2028-02-29"},
		}),
		"a named Workflow": edits(serviceClock(map[string]any{
			"active": []string{"pending"}, "stopped": []string{"reviewed"}, "status": "review",
		}), addReview),
	})
}

func TestServiceClockConfigShape(t *testing.T) {
	for name, overrides := range map[string]map[string]any{
		"empty version":        {"calendarVersion": ""},
		"invalid day":          {"hours": map[string]any{"monday": [][]string{{"09:00", "17:00"}}}},
		"invalid time":         {"hours": map[string]any{"fri": [][]string{{"09:00", "24:01"}}}},
		"duplicate holiday":    {"holidays": []string{"2028-02-29", "2028-02-29"}},
		"zero target":          {"targetMs": 0},
		"target beyond a year": {"targetMs": 31_536_000_001},
		"negative warning":     {"warningMs": -1},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := loadTasks(t, serviceClock(overrides))
			if err == nil || !strings.Contains(err.Error(), `behavior ServiceClock config: jsonschema validation failed`) {
				t.Fatalf("LoadService = %v, want ServiceClock's config refused", err)
			}
		})
	}
}
