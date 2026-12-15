package verify

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/parable-work/superschematic/ir"
	"github.com/parable-work/superschematic/registry"
)

// checkServiceClock runs after configSchema and configReferencesHold. They
// check the shape of each interval and the individual Workflow references.
// Here the phases must partition the Workflow and the calendar must open.
func checkServiceClock(td *ir.TypeDef, config json.RawMessage, r *Result) {
	var clock struct {
		Status  *string  `json:"status"`
		Active  []string `json:"active"`
		Paused  []string `json:"paused"`
		Stopped []string `json:"stopped"`
		// The schema bounds these integers to a year, well within float64's
		// exact range. Accept the exponent notation JSON Schema allows.
		TargetMs  float64                `json:"targetMs"`
		WarningMs *float64               `json:"warningMs"`
		TimeZone  string                 `json:"timeZone"`
		Hours     map[string][][2]string `json:"hours"`
		Holidays  []string               `json:"holidays"`
	}
	if json.Unmarshal(config, &clock) != nil {
		return
	}
	fail := func(reason string) {
		r.errorf(td.Owner, "type %s: behavior ServiceClock config: %s", td.Name, reason)
	}
	workflow, why := flowOf(td, clock.Status)
	if why != "" {
		fail(why)
		return
	}
	seen := map[string]bool{}
	for _, phase := range [][]string{clock.Active, clock.Paused, clock.Stopped} {
		for _, state := range phase {
			if seen[state] {
				fail(fmt.Sprintf("state %q belongs to more than one clock phase", state))
				return
			}
			seen[state] = true
		}
	}
	for _, state := range workflow.states {
		if !seen[state] {
			fail(fmt.Sprintf("state %q must be active, paused or stopped", state))
			return
		}
	}
	if clock.WarningMs != nil && *clock.WarningMs >= clock.TargetMs {
		fail("warningMs must be less than targetMs")
		return
	}
	if registry.CheckTimeZone(clock.TimeZone) != nil {
		fail(fmt.Sprintf("timeZone %q is not a bundled IANA time zone", clock.TimeZone))
		return
	}
	if why := serviceHoursProblem(clock.Hours); why != "" {
		fail(why)
		return
	}
	for _, day := range clock.Holidays {
		if _, err := time.Parse(time.DateOnly, day); err != nil {
			fail(fmt.Sprintf("invalid holiday %q", day))
			return
		}
	}
}

// The declared HH:MM format sorts in wall-clock order, including 24:00.
// Keep the original indices for errors even when the day is out of order.
func serviceHoursProblem(hours map[string][][2]string) string {
	type interval struct {
		index       int
		open, close string
	}
	staffed := false
	for _, day := range []string{"mon", "tue", "wed", "thu", "fri", "sat", "sun"} {
		var spans []interval
		for i, pair := range hours[day] {
			if pair[1] <= pair[0] {
				return fmt.Sprintf("hours/%s/%d: must close after it opens", day, i)
			}
			spans = append(spans, interval{i, pair[0], pair[1]})
			staffed = true
		}
		slices.SortStableFunc(spans, func(a, b interval) int { return strings.Compare(a.open, b.open) })
		for i := 1; i < len(spans); i++ {
			prev, next := spans[i-1], spans[i]
			if next.open < prev.close {
				return fmt.Sprintf("hours/%s/%d: overlaps the range %s-%s of the same day", day, next.index, prev.open, prev.close)
			}
		}
	}
	if !staffed {
		return "hours must include at least one staffed interval"
	}
	return ""
}
